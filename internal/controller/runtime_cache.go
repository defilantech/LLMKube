/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// spec.modelCache.runtimeCache (#2117): the per-service directory, its mount
// path, the init container that creates it, and the reasons the field is
// declined.
const (
	// runtimeCacheMountPath is where the per-service cache directory is
	// mounted in the serving container by default, beside the read-only
	// /models mount; spec.modelCache.runtimeCache.mountPath overrides it
	// (#2636). The prep container always mounts the claim at this root, so
	// the paths it creates do not depend on where the serving container
	// mounts the per-service directory.
	runtimeCacheMountPath = "/runtime-cache"

	// runtimeCacheClaimDirName is the claim-root directory holding one
	// subdirectory per InferenceService.
	runtimeCacheClaimDirName = "_runtime-cache"

	// runtimeCacheVolumeName is the pod volume of the runtime cache's own claim
	// (spec.modelCache.runtimeCache.storage, #2635).
	runtimeCacheVolumeName = "runtime-cache"

	// runtimeCachePrepContainerName creates the per-service directory and the
	// runtime's cache directories with a controlled owner.
	runtimeCachePrepContainerName = "runtime-cache-prep"

	// ReasonRuntimeCacheUnsupported reports a runtimeCache request the serving
	// Pod cannot honor: no writable cache claim, a runtime without a persistent
	// cache, a Metal service with no serving container, or, for a claim of its
	// own, a service that can run more than one Pod or a claim name another
	// claim already holds.
	ReasonRuntimeCacheUnsupported = "RuntimeCacheUnsupported"

	// ReasonRuntimeCacheNeedsPrepare reports a runtimeCache request declined
	// because --model-cache-prep=never leaves nothing to create the directory,
	// on a Pod that gets no fsGroup.
	ReasonRuntimeCacheNeedsPrepare = "RuntimeCacheNeedsPrepare"

	// ReasonRuntimeCacheClaimReadOnly reports a runtimeCache request declined
	// because the cache claim offers no writable access mode, so the directory
	// the runtime would write could not be created on it.
	ReasonRuntimeCacheClaimReadOnly = "RuntimeCacheClaimReadOnly"

	// ReasonRuntimeCacheFSGroupMismatch reports a runtimeCache request declined
	// on a prefetched service whose own fsGroup differs from the group the
	// prefetch job writes the claim in: mounting the claim writable would make
	// kubelet re-own every staged file on each pod start.
	ReasonRuntimeCacheFSGroupMismatch = "RuntimeCacheFSGroupMismatch"
)

// runtimeCachePlan is one render's decision for spec.modelCache.runtimeCache:
// where the serving container mounts the per-service directory, the runtime's
// cache directories to point at it, and, when the request is declined, the
// reason and message behind its warning event. It is computed once and handed
// to everything that renders the feature, so the storage builder, the mount,
// the env, the prep container and the security context cannot disagree.
type runtimeCachePlan struct {
	// root is where the serving container mounts the per-service directory:
	// the runtimeCacheMountPath default, or the user's mountPath. The empty
	// root is the zero value and means the feature renders nothing, whether
	// the request was declined, taken over, or never made.
	root string
	dirs []RuntimeCacheDir
	// claim is the runtime cache's own claim (runtimeCache.storage, #2635),
	// which the pod mounts in place of the model cache claim. Nil when the
	// directory lives on the model cache claim.
	claim *runtimeCacheClaim
	// reason and message back the warning event when the request is declined.
	reason  string
	message string
	// requeueAfter re-checks a decline that cluster state outside the
	// service's spec decides, which no watch event maps to this service.
	requeueAfter time.Duration
}

// runtimeCacheClaim is the claim runtimeCache.storage asks the operator for.
type runtimeCacheClaim struct {
	name  string
	size  resource.Quantity
	class string
}

// applied reports whether the serving Pod gets the mount, the env and, unless
// --model-cache-prep=never, the prep.
// A runtime with no built-in cache list applies with no dirs: the mount is the
// whole feature there, and the user points the runtime at it (#2636).
func (p runtimeCachePlan) applied() bool { return p.root != "" }

// sharesWeightsVolume reports whether the applied cache lives on the model
// cache claim, whose prefetched volume source must then be writable. A claim
// of its own (#2635) leaves the weights volume read-only.
func (p runtimeCachePlan) sharesWeightsVolume() bool { return p.applied() && p.claim == nil }

// runtimeCacheReservedDirs are directories the per-service cache directory
// must never hide (#2636): the read-only weights mount, the device directory
// and pseudo filesystems the container runtime populates, the runtime
// directory that holds the shared-memory convention and the SGLang
// endpoint-key tmpfs, and the prefix a clashing draft model's weights are
// remounted under.
var runtimeCacheReservedDirs = []string{
	DefaultModelCachePath, "/dev", "/proc", "/sys", "/run", draftMountPathPrefix,
}

// runtimeCacheRootBlocked reports whether a cleaned root is a reserved
// directory or sits under one, and names what the Pod keeps there. Admission
// refuses these shapes, but the CEL rule is schema-side: a write that bypasses
// it, or a cluster whose CRD predates the rule, must still never get a pod
// whose second mount at /models or / the API server then rejects, or worse a
// serving container whose whole filesystem the cache hides.
func runtimeCacheRootBlocked(root string) (what string, blocked bool) {
	if root == "/" {
		return "the Pod filesystem root", true
	}
	for _, dir := range runtimeCacheReservedDirs {
		if root == dir || strings.HasPrefix(root, dir+"/") {
			return "or sits under " + dir + ", which the Pod reserves for its own mounts", true
		}
	}
	return "", false
}

// runtimeCachePlanFor decides the feature for one render, reading the claim it
// would write once. The read happens only for a request that would otherwise be
// applied, so a service without the field costs no API call.
func (r *InferenceServiceReconciler) runtimeCachePlanFor(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	backend RuntimeBackend,
) runtimeCachePlan {
	plan := r.runtimeCachePlan(isvc, model, cache, backend)
	if !plan.applied() {
		return plan
	}
	// A claim of its own is read once, by ensureRuntimeCachePVC.
	if plan.claim != nil {
		return plan
	}
	if modes, readOnly := r.runtimeCacheClaimAccessModes(ctx, isvc, cache); readOnly {
		return runtimeCachePlan{
			reason: ReasonRuntimeCacheClaimReadOnly,
			message: fmt.Sprintf(
				"spec.modelCache.runtimeCache.enabled is ignored: cache claim %q offers no writable access mode (%s), so the runtime's cache directory could not be written on it",
				cache.pvcName(r.ModelCacheMode), strings.Join(modes, ", ")),
		}
	}
	return plan
}

// runtimeCacheClaimAccessModes reads the claim the runtime cache would write and
// reports its access modes and whether none of them allows a write. An
// unreadable claim (no client, or a read error) reports no: a missing claim
// already fails the reconcile earlier, and a transient error must not decline a
// valid spec.
func (r *InferenceServiceReconciler) runtimeCacheClaimAccessModes(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
) (modes []string, readOnly bool) {
	if r.Client == nil {
		return nil, false
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Name: cache.pvcName(r.ModelCacheMode), Namespace: isvc.Namespace}, pvc); err != nil {
		return nil, false
	}
	writable := false
	modes = make([]string, 0, len(pvc.Spec.AccessModes))
	for _, m := range pvc.Spec.AccessModes {
		modes = append(modes, string(m))
		switch m {
		case corev1.ReadWriteOnce, corev1.ReadWriteOncePod, corev1.ReadWriteMany:
			writable = true
		}
	}
	return modes, len(modes) > 0 && !writable
}

// runtimeCachePlan decides the feature without reading the claim. The request is
// the effective modelCache's, so a Model-level block reaches every service that
// references it.
func (r *InferenceServiceReconciler) runtimeCachePlan(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	backend RuntimeBackend,
) runtimeCachePlan {
	if !cache.runtimeCacheEnabled() {
		return runtimeCachePlan{}
	}
	if isMetalModel(model) {
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.enabled is ignored: Model %q runs on the metal-agent, which starts no serving container to keep a cache from",
			model.Name)}
	}
	// mountPath is where the user says the image keeps its state; the empty
	// mountPath leaves the operator's own root (#2636). The CRD schema
	// rejects the shapes below; the checks here are the backstop behind CEL,
	// for a CRD whose rules were stripped: admission compares the raw
	// string, the kubelet mounts the cleaned one, and neither a mount that
	// hides the Pod filesystem nor one that collides with a mount the
	// serving container owns may ever render.
	mountPath := cache.runtimeCacheMountPath()
	root := runtimeCacheMountPath
	if mountPath != "" {
		root = path.Clean(mountPath)
	}
	if !strings.HasPrefix(root, "/") {
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.mountPath %q is ignored: it must be an absolute path, so the serving container can mount the per-service cache directory there",
			mountPath)}
	}
	if what, blocked := runtimeCacheRootBlocked(root); blocked {
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.mountPath %q is ignored: after cleaning it is %s; the per-service cache directory cannot be mounted there",
			mountPath, what)}
	}
	dirs := runtimeCacheDirsFor(backend)
	if len(dirs) == 0 && mountPath == "" {
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.enabled is ignored: runtime %q keeps no compile or autotune cache; only vllm and sglang do, and llama.cpp needs none. Set spec.modelCache.runtimeCache.mountPath to mount the per-service cache directory where a runtime without built-in cache variables keeps its state",
			runtimeNameLabel(isvc))}
	}
	// A user mount at the operator's own path owns the feature, as with
	// /dev/shm (#2111). Nothing is injected and nothing is declined.
	if userMountsAt(isvc.Spec.ExtraVolumeMounts, root) {
		return runtimeCachePlan{}
	}
	// A claim of its own (#2635) does not depend on how the weights are
	// stored, so the declines below, which all come from the model cache
	// claim, do not apply to it.
	storage := cache.runtimeCacheStorage()
	switch {
	case storage != nil:
	case isvc.Spec.SkipModelInit != nil && *isvc.Spec.SkipModelInit:
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: "spec.modelCache.runtimeCache.enabled is ignored: spec.skipModelInit stages no model, so the Pod mounts no cache claim to keep the runtime's caches on"}
	case !operatorStagesModel(isvc, backend):
		// A runtime that stages nothing by itself (generic) reaches here when
		// the user set a mountPath without stageModel: there is no claim in
		// the Pod, but blaming skipModelInit would point at a field they
		// never set (#2636 review).
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.mountPath is ignored: runtime %q stages no model by itself, so set spec.stageModel: true to mount the cache claim the per-service cache directory lives on",
			runtimeNameLabel(isvc))}
	case isPVCSource(model.Spec.Source), isOCISource(model.Spec.Source):
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.enabled is ignored: model source %q is pre-staged read-only, so no cache claim is mounted",
			model.Spec.Source)}
	case r.ModelCachePath == "":
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: "spec.modelCache.runtimeCache.enabled is ignored: model caching is disabled on the operator (--model-cache-path unset / chart modelCache.enabled=false), so the Pod mounts an ephemeral emptyDir"}
	case cache.isEphemeral():
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: "spec.modelCache.runtimeCache.enabled is ignored: persistence is Ephemeral, so the Pod mounts an emptyDir that dies with it"}
	case effectiveModelCacheKey(model) == "":
		if model.Status.Phase != PhaseReady {
			// The key can still arrive while the Model is not Ready; a Ready
			// Model with no key never gets one and is declined below.
			return runtimeCachePlan{}
		}
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			"spec.modelCache.runtimeCache.enabled is ignored: model %q has no cache key (a source the runtime resolves itself, or a local source), so the Pod mounts no cache claim and the runtime's caches stay in the container's writable layer, which dies with the Pod",
			model.Name)}
	}
	// A user volume takes a cache over only when it is mounted at that cache's
	// own default directory. A mount above it (an emptyDir at /tmp for a
	// read-only root filesystem, or one at /root/.cache) leaves the cache where
	// the runtime writes it. When every cache is taken over the plan keeps no
	// directory, so nothing is injected.
	var kept []RuntimeCacheDir
	for _, d := range dirs {
		if d.Default != "" && userMountsAt(isvc.Spec.ExtraVolumeMounts, d.Default) {
			continue
		}
		kept = append(kept, d)
	}
	if len(dirs) > 0 && len(kept) == 0 {
		return runtimeCachePlan{}
	}
	var claim *runtimeCacheClaim
	if storage != nil {
		var declined *runtimeCachePlan
		if claim, declined = runtimeCacheOwnClaim(isvc, storage); declined != nil {
			return *declined
		}
	} else if declined, ok := r.runtimeCachePrefetchDecline(isvc, model, cache); ok {
		// The prefetched claim stays read-only beside a claim of its own, so
		// only the shared claim needs the group the prefetch wrote it in.
		return declined
	}
	// Under never kubelet creates the missing subPath directory itself. On the
	// storage never requires (one that applies the pod fsGroup) it takes the
	// volume root's group and setgid mode, so the pod can write it; without an
	// fsGroup it is root:root 0755 and it cannot. Checked last, so a takeover
	// or any decline above wins over it.
	if !cachePrepIncluded(r.ModelCachePrep) && !podGetsFSGroup(isvc, r.DefaultFSGroup) {
		return runtimeCachePlan{reason: ReasonRuntimeCacheNeedsPrepare, message: runtimeCacheNeedsPrepareMessage(isvc)}
	}
	return runtimeCachePlan{root: root, dirs: kept, claim: claim}
}

// runtimeCacheOwnClaim returns the claim runtimeCache.storage asks for, or the
// declined plan when the service cannot have it.
func runtimeCacheOwnClaim(
	isvc *inferencev1alpha1.InferenceService,
	storage *inferencev1alpha1.RuntimeCacheStorageSpec,
) (*runtimeCacheClaim, *runtimeCachePlan) {
	// The CRD requires a positive size; this is the backstop behind CEL,
	// so no pod ever waits on a claim the operator cannot create.
	size, err := resource.ParseQuantity(storage.Size)
	if err != nil || size.Sign() <= 0 {
		return nil, &runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: runtimeCacheOwnClaimDeclined + "storage.size must be a positive quantity"}
	}
	if why := runtimeCacheMultiPod(isvc); why != "" {
		return nil, &runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			runtimeCacheOwnClaimDeclined+"%s, and the ReadWriteOnce claim that runtimeCache.storage creates serves one Pod, so a second Pod on another node could not mount it",
			why)}
	}
	// The operator's volume beside a user volume of the same name would
	// make the API server reject the Deployment, as devShmVolume avoids.
	if slices.ContainsFunc(isvc.Spec.ExtraVolumes, func(v corev1.Volume) bool { return v.Name == runtimeCacheVolumeName }) {
		return nil, &runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			runtimeCacheOwnClaimDeclined+"spec.extraVolumes already has a volume named %q, the name of the volume the operator mounts the claim from; rename that volume",
			runtimeCacheVolumeName)}
	}
	return &runtimeCacheClaim{name: runtimeCacheClaimName(isvc), size: size, class: storage.StorageClassName}, nil
}

// runtimeCacheClaimName is the claim the operator creates for the runtime
// cache of one service (#2635).
func runtimeCacheClaimName(isvc *inferencev1alpha1.InferenceService) string {
	return isvc.Name + "-runtime-cache"
}

// runtimeCacheMultiPod names why the service can run more than one Pod, or
// returns "". spec.replicas is read rather than the post-suspend count, so a
// suspended service that would resume with two Pods provisions no claim either.
func runtimeCacheMultiPod(isvc *inferencev1alpha1.InferenceService) string {
	switch {
	case isvc.Spec.MultiNode != nil:
		return "spec.multiNode runs a group of Pods"
	case isvc.Spec.Replicas != nil && *isvc.Spec.Replicas > 1:
		return fmt.Sprintf("spec.replicas is %d", *isvc.Spec.Replicas)
	case isvc.Spec.Autoscaling != nil && isvc.Spec.Autoscaling.MaxReplicas > 1:
		return fmt.Sprintf("spec.autoscaling.maxReplicas is %d", isvc.Spec.Autoscaling.MaxReplicas)
	}
	return ""
}

// runtimeCacheOwnClaimDeclined starts the message of a decline that comes from
// runtimeCache.storage: the whole feature is dropped, since the directory never
// falls back to the model cache claim.
const runtimeCacheOwnClaimDeclined = "spec.modelCache.runtimeCache is ignored, with no fallback to the model cache claim: "

// runtimeCacheForeignClaimRequeueAfter re-checks a runtime cache claim name that
// another claim holds. Nothing maps that claim's events to this service (Owns
// maps only owned objects, and PVCs are not watched), so its deletion takes
// effect only on this timer. Same cadence as deploymentNameTakenRequeueAfter.
const runtimeCacheForeignClaimRequeueAfter = 2 * time.Minute

// runtimeCacheClaimGoneRequeueAfter re-checks a claim on its way out: a foreign
// claim being deleted (typically a recreated service's old claim, held by
// pvc-protection until its pod is gone), or one deleted between a create
// conflict and the re-read. Short, so the new claim usually lands before the
// new pod starts and the service rolls once.
const runtimeCacheClaimGoneRequeueAfter = 10 * time.Second

// ensureRuntimeCachePVC creates the runtime cache's own claim for a plan that
// applies it (#2635), or grows the existing one, and returns the plan to warn
// about and render. It runs only after the plan decided, so a declined,
// disabled or taken-over request never provisions a claim. A claim of that
// name this service does not control is never mounted or changed: the plan
// comes back declined, with a requeue.
func (r *InferenceServiceReconciler) ensureRuntimeCachePVC(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	plan runtimeCachePlan,
) (runtimeCachePlan, error) {
	claim := plan.claim
	if claim == nil {
		return plan, nil
	}
	key := types.NamespacedName{Name: claim.name, Namespace: isvc.Namespace}
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, key, pvc)
	if apierrors.IsNotFound(err) {
		newPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      claim.name,
				Namespace: isvc.Namespace,
				Labels: map[string]string{
					"app.kubernetes.io/name":       "llmkube",
					"app.kubernetes.io/component":  "runtime-cache",
					"app.kubernetes.io/managed-by": "llmkube-controller",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: claim.size},
				},
			},
		}
		if claim.class != "" {
			class := claim.class
			newPVC.Spec.StorageClassName = &class
		}
		if err := setControllerReferenceUnblocked(isvc, newPVC, r.Scheme); err != nil {
			return plan, fmt.Errorf("failed to set owner reference on runtime cache PVC: %w", err)
		}
		err = r.Create(ctx, newPVC)
		if err == nil {
			logf.FromContext(ctx).Info("Created runtime cache PVC", "namespace", isvc.Namespace, "name", claim.name)
			return plan, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return plan, fmt.Errorf("failed to create runtime cache PVC: %w", err)
		}
		// The cached read missed a claim that exists: the cache is behind,
		// whether the claim is this service's own from a previous pass or
		// another writer's, so the re-read goes to the API server.
		reader := client.Reader(r.Client)
		if r.APIReader != nil {
			reader = r.APIReader
		}
		err = reader.Get(ctx, key, pvc)
		if apierrors.IsNotFound(err) {
			// Deleted in between: nothing to mount or to blame yet, so
			// render without the cache and decide on the next pass.
			return runtimeCachePlan{requeueAfter: runtimeCacheClaimGoneRequeueAfter}, nil
		}
	}
	if err != nil {
		return plan, fmt.Errorf("failed to read runtime cache PVC %q: %w", claim.name, err)
	}
	if declined, foreign := runtimeCacheForeignClaim(isvc, pvc); foreign {
		return declined, nil
	}
	r.warnIgnoredStorageClass(isvc, claim.class, pvc, "spec.modelCache.runtimeCache.storage.storageClassName", "runtime cache PVC", "RuntimeCacheStorageClassIgnored")
	return plan, r.growOwnedPVC(ctx, isvc, pvc, claim.size.String(), claim.size, runtimeCacheGrowth)
}

// runtimeCacheForeignClaim returns the declined plan for a runtime cache claim
// this service does not control, or false for its own. A claim still being
// deleted (one a deleted service of the same name owned) is retried rather
// than blamed on the user.
func runtimeCacheForeignClaim(isvc *inferencev1alpha1.InferenceService, pvc *corev1.PersistentVolumeClaim) (runtimeCachePlan, bool) {
	if metav1.IsControlledBy(pvc, isvc) {
		return runtimeCachePlan{}, false
	}
	if pvc.DeletionTimestamp != nil {
		return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
			runtimeCacheOwnClaimDeclined+"PVC %q, which this service does not own, is being deleted; the operator retries every %s and creates the claim once it is gone",
			pvc.Name, runtimeCacheClaimGoneRequeueAfter), requeueAfter: runtimeCacheClaimGoneRequeueAfter}, true
	}
	return runtimeCachePlan{reason: ReasonRuntimeCacheUnsupported, message: fmt.Sprintf(
		runtimeCacheOwnClaimDeclined+"PVC %q already exists and was not created by the operator for this service, so it is left as it is; delete or rename it to let the operator create the claim (checked again every %s)",
		pvc.Name, runtimeCacheForeignClaimRequeueAfter), requeueAfter: runtimeCacheForeignClaimRequeueAfter}, true
}

// runtimeCacheGrowth is how growOwnedPVC reports on the runtime cache claim.
var runtimeCacheGrowth = pvcGrowth{
	field:          "modelCache.runtimeCache.storage.size",
	claimKind:      "runtime cache PVC",
	rejectedReason: "RuntimeCacheResizeRejected",
}

// runtimeCachePrefetchDecline declines the runtime cache on a prefetched claim
// whose group the pod cannot share. A prefetched claim is written by the Job in
// the operator's group, so a service whose own fsGroup differs would make
// kubelet walk and re-own every staged file on each pod start, because the
// runtime cache mounts that claim writable. With the operator's own default
// disabled there is no group the prefetch writes in, and the group-0 prep's
// chmod 770 clears the setgid bit that skip requires, so any fsGroup of the
// service's own is declined too.
func (r *InferenceServiceReconciler) runtimeCachePrefetchDecline(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
) (runtimeCachePlan, bool) {
	if g := r.prefetchGate(isvc, model, cache); !g.applies || !g.satisfied {
		return runtimeCachePlan{}, false
	}
	// Under never the pod needs an fsGroup and the prefetched claim allows
	// only the operator's own, so with none there is no fsGroup that works.
	if !cachePrepIncluded(r.ModelCachePrep) && r.DefaultFSGroup <= 0 {
		return runtimeCachePlan{reason: ReasonRuntimeCacheNeedsPrepare, message: "spec.modelCache.runtimeCache.enabled is ignored: on a prefetched cache under --model-cache-prep=never the runtime cache needs the operator's own fsGroup (--default-fsgroup above 0): the prefetch writes the claim in no group, so a podSecurityContext.fsGroup would make kubelet re-own every staged file on each pod start, and without one the per-service directory kubelet creates stays root-owned"}, true
	}
	if psc := isvc.Spec.PodSecurityContext; psc != nil && psc.FSGroup != nil &&
		(r.DefaultFSGroup <= 0 || *psc.FSGroup != r.DefaultFSGroup) {
		return runtimeCachePlan{reason: ReasonRuntimeCacheFSGroupMismatch, message: runtimeCacheFSGroupMismatchMessage(*psc.FSGroup, r.DefaultFSGroup)}, true
	}
	return runtimeCachePlan{}, false
}

// podGetsFSGroup reports whether the serving Pod carries an fsGroup: the one
// inferPodSecurityContext renders, so a supplied podSecurityContext without an
// fsGroup gets none even when --default-fsgroup is set. A group <= 0 counts as
// none, as it does for the operator's default and for the prep.
func podGetsFSGroup(isvc *inferencev1alpha1.InferenceService, defaultFSGroup int64) bool {
	psc := inferPodSecurityContext(isvc, defaultFSGroup, 0, false)
	return psc.FSGroup != nil && *psc.FSGroup > 0
}

// runtimeCacheNeedsPrepareMessage explains the never decline, naming the
// setting that leaves the Pod without an fsGroup.
func runtimeCacheNeedsPrepareMessage(isvc *inferencev1alpha1.InferenceService) string {
	cause := "the operator sets no fsGroup of its own (--default-fsgroup 0)"
	if psc := isvc.Spec.PodSecurityContext; psc != nil && psc.FSGroup != nil {
		cause = fmt.Sprintf("spec.podSecurityContext.fsGroup is %d, which the operator treats as none", *psc.FSGroup)
	} else if psc != nil {
		cause = "spec.podSecurityContext sets none, and a supplied context replaces the operator's default"
	}
	return fmt.Sprintf(
		"spec.modelCache.runtimeCache.enabled is ignored: --model-cache-prep=never omits the init container that creates the per-service cache directory, and the Pod gets no fsGroup because %s, so the directory kubelet creates stays root-owned and the serving container cannot write it; set spec.podSecurityContext.fsGroup above 0",
		cause)
}

// runtimeCacheFSGroupMismatchMessage explains the prefetched-fsGroup decline.
// With the operator's fsGroup disabled there is no group to set the service's
// own to, so that message offers removal only.
func runtimeCacheFSGroupMismatchMessage(fsGroup, defaultFSGroup int64) string {
	if defaultFSGroup <= 0 {
		return fmt.Sprintf(
			"spec.modelCache.runtimeCache.enabled is ignored: podSecurityContext.fsGroup %d is set while the operator sets no fsGroup of its own (--default-fsgroup %d), and the runtime cache mounts the prefetched claim writable, so kubelet would re-own every staged file on each pod start; remove podSecurityContext.fsGroup",
			fsGroup, defaultFSGroup)
	}
	return fmt.Sprintf(
		"spec.modelCache.runtimeCache.enabled is ignored: podSecurityContext.fsGroup %d differs from the group the prefetch writes the cache claim in (--default-fsgroup %d), and the runtime cache mounts that claim writable, so kubelet would re-own every staged file on each pod start; remove podSecurityContext.fsGroup or set it to %d",
		fsGroup, defaultFSGroup, defaultFSGroup)
}

// runtimeCacheClaimDir returns the per-service directory on the cache claim.
// The namespace is part of it because shared mode gives every namespace the
// same claim.
func runtimeCacheClaimDir(isvc *inferencev1alpha1.InferenceService) string {
	return path.Join(runtimeCacheClaimDirName, isvc.Namespace, isvc.Name)
}

// runtimeCacheDirsFor returns the runtime's cache directories, or nil when the
// runtime has no cache worth keeping.
func runtimeCacheDirsFor(backend RuntimeBackend) []RuntimeCacheDir {
	p, ok := backend.(RuntimeCacheProvider)
	if !ok {
		return nil
	}
	return p.RuntimeCacheDirs()
}

// modelCacheVolumeFor returns the name of the volume the pod mounts at /models,
// when that volume is the resolved cache claim. Empty otherwise, which is how
// a service that stages into an emptyDir or a pre-staged source a future
// storage path does not mount as the cache is declined.
func modelCacheVolumeFor(sc modelStorageConfig, cache effectiveModelCache, mode string) string {
	for _, m := range sc.volumeMounts {
		if path.Clean(m.MountPath) != DefaultModelCachePath {
			continue
		}
		for _, v := range sc.volumes {
			if v.Name != m.Name || v.PersistentVolumeClaim == nil {
				continue
			}
			if v.PersistentVolumeClaim.ClaimName == cache.pvcName(mode) {
				return v.Name
			}
		}
	}
	return ""
}

// runtimeCacheRender returns what an applied plan adds to the pod: the serving
// container's mount and env, the prep container (nil under
// --model-cache-prep=never), and the volume of the runtime cache's own claim
// (none when the directory lives on the model cache claim). A nil mount means
// nothing is added: the plan declines, or the pod mounts no cache claim.
func (r *InferenceServiceReconciler) runtimeCacheRender(
	isvc *inferencev1alpha1.InferenceService,
	plan runtimeCachePlan,
	sc modelStorageConfig,
	cache effectiveModelCache,
) (*corev1.VolumeMount, []corev1.EnvVar, *corev1.Container, []corev1.Volume) {
	if !plan.applied() {
		return nil, nil, nil, nil
	}
	var own []corev1.Volume
	var volume string
	if plan.claim != nil {
		volume = runtimeCacheVolumeName
		own = []corev1.Volume{{
			Name: volume,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: plan.claim.name},
			},
		}}
	} else {
		volume = modelCacheVolumeFor(sc, cache, r.ModelCacheMode)
	}
	if volume == "" {
		return nil, nil, nil, nil
	}
	return runtimeCacheMount(isvc, volume, plan.root), runtimeCacheEnvVars(plan.root, plan.dirs),
		r.runtimeCachePrepFor(isvc, volume, plan.dirs), own
}

// runtimeCacheMount returns the mount that puts the per-service directory at
// root. It mounts volume (the weights volume, or the runtime cache's own claim)
// through a subPath, so the pod never sees a sibling service's cache directory.
func runtimeCacheMount(isvc *inferencev1alpha1.InferenceService, volume, root string) *corev1.VolumeMount {
	return &corev1.VolumeMount{
		Name:      volume,
		MountPath: root,
		SubPath:   runtimeCacheClaimDir(isvc),
	}
}

// runtimeCacheEnvVars points each cache the plan keeps at the per-service
// directory under root.
func runtimeCacheEnvVars(root string, dirs []RuntimeCacheDir) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(dirs))
	for _, d := range dirs {
		value := root
		if d.Value != "" {
			value = path.Join(root, d.Value)
		}
		env = append(env, corev1.EnvVar{Name: d.Env, Value: value})
	}
	return env
}

// userMountsAt reports whether the user mounts a volume exactly at p.
func userMountsAt(mounts []corev1.VolumeMount, p string) bool {
	p = path.Clean(p)
	for _, m := range mounts {
		if path.Clean(m.MountPath) == p {
			return true
		}
	}
	return false
}

// runtimeCachePrepCommand creates the per-service directory and every declared
// cache directory, then hands them to the pod's group (or to the downloader's
// uid when fsGroup is disabled), mirroring cachePrepInitContainer. The chown
// and chmod are deliberately not recursive, for the same reason there: what the
// runtime already wrote keeps its owner.
func runtimeCachePrepCommand(claimDir string, dirs []RuntimeCacheDir, fsGroup, ownerUID int64) string {
	root := path.Join(runtimeCacheMountPath, claimDir)
	paths := []string{root}
	for _, d := range dirs {
		if d.Dir == "" {
			continue
		}
		paths = append(paths, path.Join(root, d.Dir))
	}
	joined := strings.Join(paths, " ")
	var owner string
	if fsGroup > 0 {
		owner = fmt.Sprintf("chown 0:%d %s && chmod g+rwX %s", fsGroup, joined, joined)
	} else {
		owner = fmt.Sprintf("chown %d:0 %s && chmod 770 %s", ownerUID, joined, joined)
	}
	return fmt.Sprintf("mkdir -p %s && %s", joined, owner)
}

// runtimeCachePrepInitContainer renders the container that creates the
// per-service directory. It mounts the claim whole at the default root, so
// claimDir is created under it rather than mounted as a subPath that does not
// exist yet. The serving container may mount claimDir at another root
// (mountPath); that does not change where the prep writes.
func runtimeCachePrepInitContainer(initImage, claimDir, volume string, dirs []RuntimeCacheDir, fsGroup, ownerUID int64) corev1.Container {
	return corev1.Container{
		Name:    runtimeCachePrepContainerName,
		Image:   initImage,
		Command: []string{"sh", "-c", runtimeCachePrepCommand(claimDir, dirs, fsGroup, ownerUID)},
		VolumeMounts: []corev1.VolumeMount{
			{Name: volume, MountPath: runtimeCacheMountPath},
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext:          runtimeCachePrepSecurityContext(),
	}
}

// runtimeCachePrepFor returns nil under --model-cache-prep=never; see runtimeCachePlan.
func (r *InferenceServiceReconciler) runtimeCachePrepFor(isvc *inferencev1alpha1.InferenceService, volume string, dirs []RuntimeCacheDir) *corev1.Container {
	if !cachePrepIncluded(r.ModelCachePrep) {
		return nil
	}
	prep := runtimeCachePrepInitContainer(r.InitContainerImage, runtimeCacheClaimDir(isvc), volume,
		dirs, resolvedCacheFSGroup(isvc, r.DefaultFSGroup), downloaderUID(isvc, resolveInitContainerUser(r.InitContainerUser)))
	return &prep
}

// warnRuntimeCacheNotApplied emits the warning a service gets when it asks for
// a persistent runtime cache it cannot have. Only a service that sets the field
// itself is warned: a Model-level block reaches every service that references
// the Model, and warning each of those about a block nobody wrote on the
// service is noise.
func (r *InferenceServiceReconciler) warnRuntimeCacheNotApplied(
	isvc *inferencev1alpha1.InferenceService,
	plan runtimeCachePlan,
) {
	if r.Recorder == nil {
		return
	}
	if isvc.Spec.ModelCache == nil || isvc.Spec.ModelCache.RuntimeCache == nil {
		return
	}
	if plan.applied() || plan.reason == "" {
		return
	}
	r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, plan.reason, "Reconcile", "%s", plan.message)
}
