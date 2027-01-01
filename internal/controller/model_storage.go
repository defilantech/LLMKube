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
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

// Model storage wiring. The controller has three paths for making a model
// visible to the inference pod: mount a pre-staged PVC, fetch through a
// shared cache PVC, or download into an ephemeral emptyDir. Each returns a
// modelStorageConfig that the deployment builder composes into pod spec.
// This file also owns provisioning of the shared cache PVC per namespace.

// ModelCachePVCName is the name of the shared, cluster-single model cache PVC.
// It is used in the default shared mode (ModelCacheModeShared); the opt-in
// per-InferenceService mode names each cache PVC after its InferenceService
// (see effectiveModelCache.pvcName).
const ModelCachePVCName = "llmkube-model-cache"

// Model cache provisioning modes. shared (the default) keeps a single,
// cluster-wide llmkube-model-cache PVC that the operator mounts and every
// InferenceService init container downloads into, giving cross-isvc dedup and a
// cache `llmkube cache list` can inspect. This is the proven default; on a
// multi-node cluster it needs an RWX storage class so any node can reach it.
// perService is the opt-in escape hatch for multi-node clusters WITHOUT RWX: it
// gives each InferenceService its own RWO, WaitForFirstConsumer cache PVC that
// binds on the node the serving pod schedules to, so the GPU pod and its cache
// co-locate even when the operator runs on a different node (#728), at the cost
// of cross-isvc dedup.
const (
	ModelCacheModePerService = "perService"
	ModelCacheModeShared     = "shared"
)

// ModelCachePrep is the operator-wide policy for the model-cache-prep init
// container (#2057). The prep chowns the cache mount root so the non-root
// downloader can write, which is the only root container in the model staging
// path and the only reason a cache-backed pod needs more than Pod Security
// `baseline`.
const (
	// ModelCachePrepAlways injects the prep into every cache-backed pod and
	// prefetch Job. It is the default: without it the cache only works on
	// storage where Kubernetes applies the pod fsGroup.
	ModelCachePrepAlways = "always"
	// ModelCachePrepNever never injects the prep. For storage that applies the
	// pod fsGroup itself (a CSI driver with fsGroupPolicy File, or an FSGroup
	// the operator set on an RWO volume), or a volume pre-provisioned with the
	// downloader's ownership.
	ModelCachePrepNever = "never"
)

// ValidateModelCachePrep rejects a policy value the operator does not know.
// An unrecognized value must fail startup rather than fall back: an operator
// asking for `never` and silently getting `always` would believe their cache
// is restricted-compliant when it is not.
func ValidateModelCachePrep(prep string) error {
	switch prep {
	case ModelCachePrepAlways, ModelCachePrepNever:
		return nil
	}
	return fmt.Errorf("unknown cache prep policy %q: must be %q or %q", prep, ModelCachePrepAlways, ModelCachePrepNever)
}

// DefaultInitContainerUser is the numeric uid under which the default init
// image runs: curlimages/curl:8.18.0 declares the named user curl_user, uid
// 101, gid 102 (`docker run --rm curlimages/curl:8.18.0 id`). It is the default
// of --init-container-user, which an operator mirroring a different
// --init-container-image sets to that image's uid. The operator cannot read an
// image's user without a registry call, so the fact is a flag, not a guess
// (#2204).
const DefaultInitContainerUser int64 = 101

// ValidateInitContainerUser rejects a uid the downloader cannot run as. The
// range is the one the API server accepts for runAsUser. 0 is rejected too: the
// value is also the runAsUser of the prefetch Job's containers under
// --model-cache-prep=never, next to runAsNonRoot, where uid 0 is refused by
// the kubelet at container start; and a downloader that runs as root needs no
// prep chown to write a root-owned cache root in the first place.
func ValidateInitContainerUser(uid int64) error {
	if uid < 1 || uid > math.MaxInt32 {
		return fmt.Errorf("init container user %d out of range: must be a non-root uid between 1 and %d", uid, math.MaxInt32)
	}
	return nil
}

// resolveInitContainerUser maps an unset reconciler field to
// DefaultInitContainerUser, so a reconciler built without it (a test literal,
// or any embedding that constructs one by hand) renders the flag's default.
func resolveInitContainerUser(uid int64) int64 {
	if uid <= 0 {
		return DefaultInitContainerUser
	}
	return uid
}

// downloaderUID is the uid the model-downloader in isvc's pod runs as: the
// runAsUser initContainerSecurityContext copies from the InferenceService's
// podSecurityContext when it sets one, otherwise the init image's own user
// (--init-container-user), since the downloader sets none of its own.
func downloaderUID(isvc *inferencev1alpha1.InferenceService, initContainerUser int64) int64 {
	if sc := initContainerSecurityContext(isvc); sc.RunAsUser != nil {
		return *sc.RunAsUser
	}
	return initContainerUser
}

// resolvedCacheFSGroup is the fsGroup the CSI applies to the cache claim: the
// service's own when it sets one, else the operator default. A value <= 0 means
// fsGroup is disabled, so the prep hands the cache root to the downloader's uid
// instead of a group.
func resolvedCacheFSGroup(isvc *inferencev1alpha1.InferenceService, defaultFSGroup int64) int64 {
	if isvc != nil && isvc.Spec.PodSecurityContext != nil && isvc.Spec.PodSecurityContext.FSGroup != nil {
		return *isvc.Spec.PodSecurityContext.FSGroup
	}
	return defaultFSGroup
}

// cachePrepIncluded reports whether the prep container belongs in a cache-backed
// pod. The empty value renders the prep because a reconciler built without the
// field (a test literal, or any embedding that constructs one by hand) must
// render what it rendered before the setting existed.
func cachePrepIncluded(prep string) bool {
	return prep != ModelCachePrepNever
}

// resolveCacheMode maps an unset mode to the default (shared). An empty string
// reaches the reconciler when the operator is run without --model-cache-mode
// (e.g. ad-hoc envtest), so callers must funnel through this rather than
// comparing the raw field.
func resolveCacheMode(mode string) string {
	if mode == ModelCacheModePerService {
		return ModelCacheModePerService
	}
	return ModelCacheModeShared
}

// warnIgnoredModelCacheClaim emits a ModelCacheClaimIgnored warning event when
// spec.modelCache.claimName is set but has no effect. The field targets the
// download-into-cache path, so it is meaningless whenever that path is
// inactive; warn in each such case instead of silently dropping the field:
//   - pvc:// sources are pre-staged (mounted read-only, no download);
//   - oci:// sources are pre-staged too (mounted read-only through a Kubernetes
//     ImageVolume, no download);
//   - with caching disabled on the operator, or a model without an effective
//     cache key (local file:// source, or a remote model whose fingerprint has
//     not landed in Status.CacheKey yet), the pod falls back to an ephemeral
//     emptyDir and re-downloads on every restart (this mirrors the useCache
//     gate in servingStorage).
func (r *InferenceServiceReconciler) warnIgnoredModelCacheClaim(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
) {
	if r.Recorder == nil || cache.claimName() == "" {
		return
	}
	switch {
	case isPVCSource(model.Spec.Source):
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCacheClaimIgnored", "Reconcile",
			"spec.modelCache.claimName is ignored: model source %q is a pre-staged pvc:// volume (read-only, no download)",
			model.Spec.Source)
	case isOCISource(model.Spec.Source):
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCacheClaimIgnored", "Reconcile",
			"spec.modelCache.claimName is ignored: model source %q is a pre-staged oci:// ImageVolume (read-only, no download)",
			model.Spec.Source)
	case r.ModelCachePath == "":
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCacheClaimIgnored", "Reconcile",
			"spec.modelCache.claimName is ignored: model caching is disabled on the operator "+
				"(--model-cache-path unset / chart modelCache.enabled=false); "+
				"the model downloads into an ephemeral emptyDir and re-downloads on every pod restart")
	case effectiveModelCacheKey(model) == "":
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCacheClaimIgnored", "Reconcile",
			"spec.modelCache.claimName is ignored: model %q has no cache key "+
				"(local source, or fingerprinting has not completed yet); "+
				"the model downloads into an ephemeral emptyDir and re-downloads on every pod restart",
			model.Name)
	}
}

// warnUnboundedEphemeralCache emits a warning when a service opts out of the
// cache but declares no ephemeral-storage budget, leaving the emptyDir the
// weights land in unbounded.
//
// Not a hard failure: refusing to reconcile would take down a workload that
// runs perfectly well on a node with room, and how much room a node has varies
// by an order of magnitude across distributions and machine types. But it is
// silent otherwise, and it is only visible once a node fills and the kubelet
// starts evicting by QoS class, potentially removing unrelated workloads first.
func (r *InferenceServiceReconciler) warnUnboundedEphemeralCache(
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
) {
	if r.Recorder == nil || !cache.isEphemeral() {
		return
	}
	if isvc.Spec.Resources != nil && isvc.Spec.Resources.EphemeralStorage != "" {
		return
	}
	r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "UnboundedEphemeralCache", "Reconcile",
		"modelCache.persistence is Ephemeral but spec.resources.ephemeralStorage is unset: "+
			"model weights download to node local disk with no size limit and no scheduler "+
			"accounting. Set spec.resources.ephemeralStorage above the model size so an "+
			"overrun evicts this pod rather than filling the node")
}

// warnIgnoredStorageClass emits a warning event (reason) that the class
// requested in field is ignored because the existing claim already has another.
// The class of an existing claim never changes (storageClassName is immutable
// once bound): for the model cache, in shared mode the first writer's class is
// final for the namespace, and in perService mode an edit against the
// service's own claim is ignored until the claim is deleted. Neither case may
// pass silently (#1963).
func (r *InferenceServiceReconciler) warnIgnoredStorageClass(
	isvc *inferencev1alpha1.InferenceService,
	requested string,
	existing *corev1.PersistentVolumeClaim,
	field, claimKind, reason string,
) {
	if r.Recorder == nil || requested == "" {
		return
	}
	existingClass := "the cluster default"
	if existing.Spec.StorageClassName != nil && *existing.Spec.StorageClassName != "" {
		existingClass = *existing.Spec.StorageClassName
	}
	if existingClass == requested {
		return
	}
	r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, reason, "Reconcile",
		"%s %q is ignored: %s %q already exists with class %q and the field is immutable once the claim is created; the existing class stays in effect until the claim is deleted",
		field, requested, claimKind, existing.Name, existingClass)
}

// warnIgnoredModelCacheSize emits a ModelCacheSizeIgnored warning event when
// modelCache.size is set in shared mode, whether on the service or inherited
// from its Model. The namespace has one claim that
// every service mounts, so no one service may size it; --model-cache-size
// does, and the field must not pass silently (#2448).
func (r *InferenceServiceReconciler) warnIgnoredModelCacheSize(
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
) {
	if r.Recorder == nil || cache.size() == "" {
		return
	}
	r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCacheSizeIgnored", "Reconcile",
		"modelCache.size %q is ignored: the operator runs the shared model cache, whose one claim %q every service in the namespace mounts is sized by --model-cache-size; the field applies only with --model-cache-mode=perService",
		cache.size(), ModelCachePVCName)
}

// growModelCachePVC raises the storage request of the service's own perService
// cache claim to spec.modelCache.size when the claim asks for less (#2448).
// Whether the volume actually grows is the StorageClass's call: the API server
// rejects the request for a class without allowVolumeExpansion, and that
// rejection is reported as a ModelCacheResizeRejected warning rather than an
// error, because the service runs fine on the claim it already has. The
// operator needs no StorageClass read for this.
func (r *InferenceServiceReconciler) growModelCachePVC(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
	pvc *corev1.PersistentVolumeClaim,
) error {
	requested := cache.size()
	if requested == "" {
		return nil
	}
	desired, err := resource.ParseQuantity(requested)
	if err != nil {
		return fmt.Errorf("invalid modelCache.size %q: %w", requested, err)
	}
	current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if desired.Cmp(current) <= 0 {
		return nil
	}
	// A claim with the perService name that the operator did not create for
	// this service is not the operator's to mutate.
	if !metav1.IsControlledBy(pvc, isvc) {
		if r.Recorder != nil {
			r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCacheSizeIgnored", "Reconcile",
				"modelCache.size %q is ignored: model cache PVC %q was not created by the operator for this service, so its %s request is left as it is",
				requested, pvc.Name, current.String())
		}
		return nil
	}
	return r.growOwnedPVC(ctx, isvc, pvc, requested, desired, modelCacheGrowth)
}

// pvcGrowth names one claim growOwnedPVC grows for a service: the field that
// sizes it, what its events call the claim, and the reasons they carry.
type pvcGrowth struct {
	field          string
	claimKind      string
	rejectedReason string
}

// modelCacheGrowth is how growOwnedPVC reports on the perService model cache
// claim.
var modelCacheGrowth = pvcGrowth{
	field:          "modelCache.size",
	claimKind:      "model cache PVC",
	rejectedReason: "ModelCacheResizeRejected",
}

// growOwnedPVC raises the storage request of a claim the operator created for
// isvc, which the caller has checked it controls, to desired (requested is the
// value as the user wrote it, for the events). A rejected patch is a warning,
// not an error.
//
// A Pending claim is left alone: its request is immutable until it binds, so
// a patch could only be rejected. The claim is grown on a reconcile after it
// binds (the serving pod's own events trigger one). A size at or below the
// current request is a no-op, so a smaller size never shrinks a claim.
func (r *InferenceServiceReconciler) growOwnedPVC(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	pvc *corev1.PersistentVolumeClaim,
	requested string,
	desired resource.Quantity,
	g pvcGrowth,
) error {
	current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if desired.Cmp(current) <= 0 {
		return nil
	}
	if pvc.Status.Phase != corev1.ClaimBound {
		return nil
	}

	patch := client.MergeFrom(pvc.DeepCopy())
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = desired
	if err := r.Patch(ctx, pvc, patch); err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			if r.Recorder != nil {
				r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, g.rejectedReason, "Reconcile",
					"%s %q is not applied: growing %s %q from %s was rejected (%v); the claim keeps its current size. One cause is a StorageClass without allowVolumeExpansion: true",
					g.field, requested, g.claimKind, pvc.Name, current.String(), err)
			}
			return nil
		}
		return fmt.Errorf("failed to grow %s %q: %w", g.claimKind, pvc.Name, err)
	}
	logf.FromContext(ctx).Info("Raised "+g.claimKind+" storage request",
		"namespace", pvc.Namespace, "name", pvc.Name, "from", current.String(), "to", desired.String())
	return nil
}

// modelNeedsCachePVC reports whether the operator should provision a model
// cache PVC for this reconcile. Caching must be enabled on the operator
// (modelCachePath set) and the model must have a cache key. It must NOT be a
// pvc:// or oci:// source: both are pre-staged and mounted read-only
// (buildModelStorageConfig dispatches them to buildPVCStorageConfig /
// buildOCIStorageConfig, never the cache), so provisioning a cache PVC for
// them only leaves an unused, ISVC-owned claim. Kept as its own predicate so
// the mount side (isPVCSource / isOCISource in buildModelStorageConfig) and
// the provisioning side agree on both pre-staged schemes.
func modelNeedsCachePVC(
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	modelCachePath string,
) bool {
	return modelWantsCacheVolume(model, cache, modelCachePath) &&
		!isPVCSource(model.Spec.Source) &&
		!isOCISource(model.Spec.Source)
}

// metalAgentServes reports whether the host metal-agent serves this service
// with no pod: a Metal model outside a multiNode group. reconcileWorkload checks
// multiNode before the Metal path, so a group runs member pods even for a Metal
// model. A service the agent serves needs no model cache claim, since nothing in
// the cluster mounts one (#2511).
func metalAgentServes(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) bool {
	return model != nil && isMetalModel(model) && (isvc == nil || isvc.Spec.MultiNode == nil)
}

// serviceNeedsCachePVC reports whether this reconcile should provision the
// service's model cache claim: the model, or a radiance additional Model that
// names no claim of its own and so downloads into the service's (radianceStorage),
// needs one, and the service runs pods that mount it, which a service the host
// metal-agent serves does not.
func (r *InferenceServiceReconciler) serviceNeedsCachePVC(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	additional ...*inferencev1alpha1.Model,
) bool {
	if metalAgentServes(isvc, model) {
		return false
	}
	return modelNeedsCachePVC(model, cache, r.ModelCachePath) ||
		slices.ContainsFunc(additional, func(m *inferencev1alpha1.Model) bool {
			return modelCacheClaimName(m) == "" && modelNeedsCachePVC(m, cache, r.ModelCachePath)
		})
}

// modelWantsCacheVolume reports whether this workload should download into the
// model cache volume rather than an ephemeral emptyDir. It is the MOUNT-side
// question, and modelNeedsCachePVC (the provisioning side) is defined in terms
// of it so the two cannot drift: a mount without a claim leaves the Pod Pending
// on a volume nobody creates, and a claim without a mount leaves an orphaned,
// ISVC-owned PVC behind.
//
// The pvc:// and oci:// exclusions live only on the provisioning side because
// those sources are dispatched to buildPVCStorageConfig / buildOCIStorageConfig,
// which never consult this.
func modelWantsCacheVolume(
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	modelCachePath string,
) bool {
	return modelCachePath != "" &&
		effectiveModelCacheKey(model) != "" &&
		!cache.isEphemeral()
}

// ephemeralCacheSizeLimit returns the sizeLimit to put on the emptyDir that
// backs an ephemeral model cache, or nil to leave it unbounded.
//
// Bounded is strongly preferred. An emptyDir with no sizeLimit is written to
// the node's ephemeral storage, where the kubelet will not charge it to this
// Pod alone: a multi-gigabyte model on a node with a small boot disk crosses
// the node's DiskPressure threshold, and eviction then proceeds by QoS class,
// which can remove unrelated workloads before this one. With a sizeLimit the
// kubelet evicts the Pod that actually overran.
//
// nil when the user declared no budget. Guessing is worse than not bounding:
// the model's size on disk is not reliably known (Status.Size comes from the
// GGUF metadata range read, which only runs for remote http(s) sources, so it
// is absent for s3:// among others), and a guess that lands under the real size
// evicts the Pod for exceeding a number nobody chose.
func ephemeralCacheSizeLimit(isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache) *resource.Quantity {
	if isvc == nil || !cache.isEphemeral() || isvc.Spec.Resources == nil {
		return nil
	}
	if isvc.Spec.Resources.EphemeralStorage == "" {
		return nil
	}
	q, err := resource.ParseQuantity(isvc.Spec.Resources.EphemeralStorage)
	if err != nil {
		// A CRD pattern rejects malformed values at admission, so this is not
		// reachable through the API. Handled rather than asserted anyway: an
		// unbounded emptyDir still serves, while panicking would take the
		// controller down for every workload.
		return nil
	}
	return &q
}

// isLocalModelSource delegates to the shared isLocalSource helper in source.go.
func isLocalModelSource(source string) bool {
	return isLocalSource(source)
}

// addCACertVolume appends the custom CA cert volume and volume mount to the
// given slices, and prefixes the command with a CURL_CA_BUNDLE export.
// No-op when caCertConfigMap is empty.
//
// The bundle is ADDITIVE: the system trust store is concatenated with the
// custom CA into a scratch file, and CURL_CA_BUNDLE points at that. Setting
// CURL_CA_BUNDLE to the custom cert alone REPLACES the system roots, so
// enabling this flag for one private endpoint silently breaks every public
// source on the fleet. Observed 2026-08-09: a Hugging Face pull failed with
// "unable to get local issuer certificate" while private-endpoint downloads
// kept working, which is what made it hard to spot.
//
// Written to /tmp rather than over /etc/ssl/certs: the init container may run
// read-only or as a non-root user, and a download command should not mutate
// the image's trust store. The system bundle is globbed rather than assumed,
// so an image that keeps its roots elsewhere still gets the custom CA.
func addCACertVolume(volumes *[]corev1.Volume, mounts *[]corev1.VolumeMount, cmd *string, caCertConfigMap string) {
	if caCertConfigMap == "" {
		return
	}
	*volumes = append(*volumes, corev1.Volume{
		Name: "custom-ca-cert",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: caCertConfigMap},
			},
		},
	})
	*mounts = append(*mounts, corev1.VolumeMount{
		Name:      "custom-ca-cert",
		MountPath: "/custom-certs",
		ReadOnly:  true,
	})
	// cat both into a scratch bundle; the || keeps a missing system store from
	// failing the download, since the custom CA alone is still better than none.
	const caPrelude = "export LLMKUBE_CA_BUNDLE=/tmp/llmkube-ca-bundle.crt && " +
		"cat /etc/ssl/certs/ca-certificates.crt /custom-certs/* > \"$LLMKUBE_CA_BUNDLE\" 2>/dev/null || " +
		"cat /custom-certs/* > \"$LLMKUBE_CA_BUNDLE\" && " +
		"export CURL_CA_BUNDLE=\"$LLMKUBE_CA_BUNDLE\" && "
	*cmd = caPrelude + *cmd
}

// hfAuthFn defines the shell helper every Hugging Face transfer goes through
// when the Model's source is on huggingface.co (#1750). It adds a bearer token
// from $HF_TOKEN, which reaches the container through the same
// spec.sourceSecretRef envFrom that already carries the AWS_* keys, and falls
// back to a plain curl when the key is absent so ungated repos keep working
// with no Secret at all.
//
// A function rather than an interpolated flag because the header value contains
// a space: `${HF_TOKEN:+-H "Authorization: Bearer $HF_TOKEN"}` word-splits into
// four arguments and sends a malformed header, and quoting it sends one empty
// argument when the token is unset.
//
// The caller decides whether this is used at all, gating on
// isHFAuthSourceForEndpoint, so the token cannot leak to another host. Redirects are safe to follow with -L:
// curl drops a caller-supplied Authorization header when a redirect crosses to
// a different host, which is exactly what the LFS handoff to the CDN needs, so
// --location-trusted must NOT be added here.
//
// The header reaches curl as config on stdin (-K -), not as an argument: a
// process's arguments are readable from /proc/<pid>/cmdline by anything in its
// PID namespace, and printf is a shell builtin, so the token is never in any
// process's argv (#2097). The command substitution strips the trailing newline
// a kubectl create secret --from-file Secret keeps, and [![:print:]] refuses
// any control character still inside the value: curl's config is line-based,
// ends a quoted value at a quote and treats a backslash as an escape. The
// never-in-argv guarantee rests on the image's /bin/sh having printf builtin,
// which ash, dash and bash all do.
const hfAuthBody = `if [ -n "${HF_TOKEN:-}" ]; then _llmkube_tok=$(printf '%s' "$HF_TOKEN"); case "$_llmkube_tok" in *'"'*|*'\'*|*[![:print:]]*) echo "ERROR: HF_TOKEN contains a character curl config cannot carry" >&2; return 1;; esac; printf 'header = "Authorization: Bearer %s"\n' "$_llmkube_tok" | curl -K - "$@"; else curl "$@"; fi`

const hfAuthFn = `hf_curl() { ` + hfAuthBody + `; }` + " && "

// s3AuthFn defines s3_curl, the helper every S3 transfer goes through. It
// signs with SigV4 using the spec.sourceSecretRef AWS_* keys, passed to curl
// as config on stdin for the reason hfAuthFn gives.
const s3AuthFn = `s3_curl() { _llmkube_id=$(printf '%s' "${AWS_ACCESS_KEY_ID:-}"); _llmkube_key=$(printf '%s' "${AWS_SECRET_ACCESS_KEY:-}"); case "${_llmkube_id}${_llmkube_key}" in *'"'*|*'\'*|*[![:print:]]*) echo "ERROR: AWS_ACCESS_KEY_ID or AWS_SECRET_ACCESS_KEY contains a character curl config cannot carry" >&2; return 1;; esac; printf 'user = "%s:%s"\n' "$_llmkube_id" "$_llmkube_key" | curl --aws-sigv4 "aws:amz:${AWS_REGION}:s3" -K - "$@"; }` + " && "

// downloadProgressFn defines download_with_progress, the shell helper every
// transfer runs under so kubectl logs -c model-downloader shows newline-
// terminated progress. A live curl meter redraws over itself with carriage
// returns, and Kubernetes records a log line only at a newline, so without this
// a multi-gigabyte download is indistinguishable from a stalled one until it
// finishes (#1895).
//
// It backgrounds the transfer and polls the partial's size every second,
// printing a line on each ${PROGRESS_INTERVAL:-10} tick. Interval is a positive
// integer of seconds, overridable through the init container's environment.
// `wait` returns the transfer's own exit status so a failed download still
// fails the init container.
//
// Every variable is _llmkube_-prefixed because download_with_progress is called
// inside buildMultiFileInitCommand's `while read` loop, whose dest, url, and
// remote_size must survive the call.
var downloadProgressFn = downloadProgressFnFor(false)

// downloadProgressLabeledFn is download_with_progress for concurrent multi-file
// staging. The workers' lines interleave, so each names its $rel, and the cap
// can hold the pool below spec.downloadConcurrency, so each carries the files
// in flight (llmkube_pool_label).
var downloadProgressLabeledFn = downloadProgressFnFor(true)

// downloadProgressFnFor builds both variants around one progress report. The
// serial one stays byte for byte what every existing pod template carries: the
// text is in the template hash, so moving it restarts the serving pods of every
// Model that stages on upgrade, even one whose files are already in place, and a
// single-replica service with no spare GPU serves nothing for its whole cold
// start. That is too high a price for its one-second poll, which is noise next
// to a real download.
//
// The labeled one inserts " of $rel" and appends the pool's label to each line,
// and polls in tenths so a worker's finished transfer ends at once instead of
// after a full second (#2386). It counts tenths so the heartbeat still fires on
// whole ${PROGRESS_INTERVAL} seconds. An init image whose sleep has no fractional
// argument falls back to a one-second poll and counts the whole second, so the
// rhythm and the text stay what they were.
func downloadProgressFnFor(labeled bool) string {
	of, label := "", ""
	if labeled {
		of, label = ` of $rel`, `$(llmkube_pool_label)`
	}
	const start = `download_with_progress() { _llmkube_dest="$1"; _llmkube_total="${2:-}"; shift 2; "$@" & _llmkube_pid=$!; `
	report := `_llmkube_have=$(stat -c %s "$_llmkube_dest" 2>/dev/null || echo 0); if [ -n "$_llmkube_total" ] && [ "$_llmkube_total" -gt 0 ] 2>/dev/null; then echo "Downloaded $((_llmkube_have / 1048576)) MiB of $((_llmkube_total / 1048576)) MiB` + of + ` ($((_llmkube_have * 100 / _llmkube_total))%)` + label + `"; else echo "Downloaded $((_llmkube_have / 1048576)) MiB` + of + label + `"; fi; `
	const end = `done; wait "$_llmkube_pid"; }` + " && "
	if !labeled {
		return start + `_llmkube_elapsed=0; while kill -0 "$_llmkube_pid" 2>/dev/null; do sleep 1; kill -0 "$_llmkube_pid" 2>/dev/null || break; _llmkube_elapsed=$((_llmkube_elapsed + 1)); [ $((_llmkube_elapsed % ${PROGRESS_INTERVAL:-10})) -eq 0 ] || continue; ` + report + end
	}
	return start + `_llmkube_tenths=0; while kill -0 "$_llmkube_pid" 2>/dev/null; do if sleep 0.1 2>/dev/null; then _llmkube_tenths=$((_llmkube_tenths + 1)); else sleep 1; _llmkube_tenths=$((_llmkube_tenths + 10)); fi; _llmkube_elapsed=$((_llmkube_tenths / 10)); if [ "$_llmkube_tenths" -ge 10 ] && [ $((_llmkube_tenths % 10)) -eq 0 ] && [ $((_llmkube_elapsed % ${PROGRESS_INTERVAL:-10})) -eq 0 ]; then ` + report + `fi; kill -0 "$_llmkube_pid" 2>/dev/null || break; ` + end
}

// multiFilePoolFns run the multi-file loop's per-file body, llmkube_stage_file,
// in up to $MODEL_DOWNLOAD_CONCURRENCY background workers (#2364). A worker is
// a subshell, so its exit fails only itself. The pool stops dispatching at the
// first failure, and llmkube_pool_join fails once the workers in flight finish,
// which leaves their partials for the next attempt to resume. A full pool polls
// its workers with kill -0: busybox's wait -n does not return the status of the
// worker it waited for.
//
// $MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES also caps the bytes the workers hold: a
// FUSE cache such as blobfuse2's keeps each open file on the node's disk. A
// file starts only while the bytes in flight plus its own size fit the cap.
// Files start in list order; a file that does not fit holds back the ones
// after it. llmkube_file_size, built per loop variant, gives each file's size,
// and llmkube_pool_clamp counts a size above the cap, or one too long to
// compare, as the cap: such a file starts once nothing else is in flight, and
// runs alone. Without a cap no size is probed.
//
// llmkube_pool_start sets the pool up in a directory under $TMPDIR. The
// workers are subshells, so the dispatcher publishes the count in flight there
// for llmkube_pool_label, refreshing it on every reap; llmkube_pool_join polls
// rather than waiting on each worker in turn, so the count stays current. Both
// polls run in tenths of a second, so a worker that finished frees its slot
// without a fixed second of latency; a shell whose sleep has no fractional
// argument falls back to one second. Each worker's stderr goes there too, and
// is printed when the worker ends: the workers still in flight keep logging
// after a failure, so join prints the failed workers' errors again as the last
// lines, where the termination message's tail and the transfer diagnosis find
// them. Without a writable
// $TMPDIR the lines omit the count and stderr is not held back.
const multiFilePoolFns = `llmkube_pool_start() { _llmkube_conc=${MODEL_DOWNLOAD_CONCURRENCY:-1}; case "$_llmkube_conc" in ''|*[!0-9]*|0) _llmkube_conc=1;; esac; ` +
	`_llmkube_cap=${MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES:-}; case "$_llmkube_cap" in *[!0-9]*) _llmkube_cap=;; esac; _llmkube_pids=; _llmkube_failed=; _llmkube_i=0; ` +
	`_llmkube_state=$(mktemp -d "${TMPDIR:-/tmp}/llmkube-pool.XXXXXX" 2>/dev/null) || _llmkube_state=; ` +
	`[ "${1:-}" = quiet ] && return 0; if [ -n "$_llmkube_cap" ]; then echo "Staging up to $_llmkube_conc files at once, up to $((_llmkube_cap / 1048576)) MiB in flight"; else echo "Staging up to $_llmkube_conc files at once"; fi; }; ` +
	`llmkube_pool_note() { [ -z "$_llmkube_state" ] || { printf '%s' "$1" > "$_llmkube_state/count.w" && mv "$_llmkube_state/count.w" "$_llmkube_state/count"; } 2>/dev/null; }; ` +
	`llmkube_pool_label() { _llmkube_c=$(cat "$_llmkube_state/count" 2>/dev/null) && [ -n "$_llmkube_c" ] && printf ' (concurrency: %s)' "$_llmkube_c"; }; ` +
	`llmkube_pool_clamp() { case "$1" in ''|*[!0-9]*) echo "$_llmkube_cap";; *) if [ "${#1}" -gt 18 ] || [ "$1" -gt "$_llmkube_cap" ]; then echo "$_llmkube_cap"; else echo "$1"; fi;; esac; }; ` +
	`llmkube_pool_reap() { _llmkube_live=; _llmkube_n=0; _llmkube_bytes=0; for _llmkube_w in $_llmkube_pids; do _llmkube_p=${_llmkube_w%%:*}; _llmkube_r=${_llmkube_w#*:}; ` +
	`if kill -0 "$_llmkube_p" 2>/dev/null; then _llmkube_live="$_llmkube_live $_llmkube_w"; _llmkube_n=$((_llmkube_n + 1)); _llmkube_bytes=$((_llmkube_bytes + ${_llmkube_r%%:*})); ` +
	`else wait "$_llmkube_p" || { _llmkube_failed=1; _llmkube_failed_ids="${_llmkube_failed_ids:-} ${_llmkube_r#*:}"; }; fi; done; _llmkube_pids=$_llmkube_live; llmkube_pool_note "$_llmkube_n"; }; ` +
	`llmkube_pool_fits() { [ "$_llmkube_n" -lt "$_llmkube_conc" ] || return 1; [ -n "$_llmkube_cap" ] || return 0; [ $((_llmkube_bytes + _llmkube_size)) -le "$_llmkube_cap" ]; }; ` +
	`llmkube_pool_dispatch() { _llmkube_size=0; [ -z "$_llmkube_cap" ] || _llmkube_size=$(llmkube_pool_clamp "$(llmkube_file_size)"); _llmkube_waited=; ` +
	`while :; do llmkube_pool_reap; [ -z "$_llmkube_failed" ] || return 1; llmkube_pool_fits && break; ` +
	`if [ -z "$_llmkube_waited" ] && [ "$_llmkube_n" -lt "$_llmkube_conc" ]; then echo "Waiting to start $rel: $((_llmkube_bytes / 1048576)) MiB in flight, $((_llmkube_size / 1048576)) MiB needed, $((_llmkube_cap / 1048576)) MiB allowed (concurrency: $_llmkube_n)"; _llmkube_waited=1; fi; ` +
	`sleep 0.1 2>/dev/null || sleep 1; done; _llmkube_i=$((_llmkube_i + 1)); ` +
	`if [ -n "$_llmkube_state" ]; then ( llmkube_stage_file 2>"$_llmkube_state/err.$_llmkube_i"; _llmkube_rc=$?; cat "$_llmkube_state/err.$_llmkube_i" >&2; exit "$_llmkube_rc" ) & else llmkube_stage_file & fi; ` +
	`_llmkube_pids="$_llmkube_pids $!:$_llmkube_size:$_llmkube_i"; llmkube_pool_note $((_llmkube_n + 1)); }; ` +
	`llmkube_pool_join() { while :; do llmkube_pool_reap; [ -n "$_llmkube_pids" ] || break; sleep 0.1 2>/dev/null || sleep 1; done; ` +
	`if [ -n "$_llmkube_failed" ] && [ -n "$_llmkube_state" ]; then for _llmkube_f in ${_llmkube_failed_ids:-}; do cat "$_llmkube_state/err.$_llmkube_f" >&2; done; fi; ` +
	`[ -z "$_llmkube_state" ] || rm -rf "$_llmkube_state"; [ -z "$_llmkube_failed" ]; }; `

// The HTTP transfers fill a content-keyed partial and mv onto "$MODEL_PATH"
// on success; the S3 and local-copy branches still fill "$MODEL_PATH.tmp".
// Two invariants the shape of the command exists to hold:
//
//   - Atomic publish. The cache guard accepts a cached file by existence (a
//     digest-pinned Model adds a stamp check), so publishing non-atomically
//     would let an interrupted transfer (OOM-kill, eviction, node reboot)
//     leave a truncated artifact every later restart treats as cached. Every branch therefore writes a partial and `mv`s it onto the
//     destination, never `-o` the live path (#1309, #1432). See
//     remoteRevalidateScript for the same pattern.
//   - Resume without splicing. The non-S3 HTTP transfers fetch a validator from
//     upstream (HEAD etag|content-length), key the partial on it
//     ("$MODEL_PATH.<sha256(validator)[:12]>.tmp"), and `curl -C -` into it, so
//     an interrupted download resumes where it stopped (#1765). The keep-one
//     sweep deletes every *.tmp in the destination dir except that partial: it
//     replaces both jobs the old unconditional `rm -f` did. It keeps the #1435
//     guarantee that debris does not accumulate on the shared cache PVC, and,
//     because a content change yields a different key and so an evicted partial,
//     it makes cross-version splicing impossible (a `curl -C -` / `Range` resume
//     sends no If-Range, so an abandoned partial from different bytes would
//     otherwise splice onto the new content). The IfNotPresent probe runs only
//     in the download branch, so a warm cache starts the pod with no network
//     request (#1765); the OnChange path probes unconditionally
//     by design, because the probe is what decides whether the cache is current.
//
// The s3:// and local `cp` branches still open with the plain
// `rm -f "$MODEL_PATH.tmp"`: sigv4 range signing is unverified and a local copy
// has nothing to resume, so they stay byte-for-byte as they were pre-resume.
//
// Every curl transfer is wrapped in download_with_progress, and the transfer's
// --no-progress-meter is placed at the END of its arguments so the existing
// `-C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE"` shape stays contiguous.
func buildModelInitCommand(isLocal, isS3, useCache, isHFAuth, withSHA256 bool, refreshPolicy string) string {
	// fns defines the verify helpers; pre refuses to run a gated downloader
	// whose MODEL_SHA256 did not reach it, then stops a pin already known to
	// be rejected before any sweep, probe or transfer; publish names the
	// publish step (the plain rename, or hash-then-rename when spec.sha256 is
	// set); frames wraps the cache probe, accepting an existing file outright
	// when unhashed and only on a passing stamp check when hashed. Every
	// fragment is empty-or-absent when withSHA256 is false, so the emitted
	// commands for unhashed Models stay byte-for-byte what they were (#1965):
	// the field on one Model must not churn the pod templates of every other
	// workload.
	fns := ""
	pre := ""
	if withSHA256 {
		fns = sha256VerifyFns
		// `|| exit 1`, not `&&`: the resume prologue separates its statements
		// with `;`, so an &&-chained guard would skip only the first
		// assignment and then sweep, probe and transfer anyway.
		//
		// The marker guard runs next: a rejection on file for this digest
		// means the upstream bytes did not match spec.sha256 on an earlier
		// start. With a cached copy that still verifies, keep and serve it
		// (RefreshPolicy=OnChange must tolerate an upstream that moved past
		// the pin); otherwise fail fast, so a wrong pin cannot re-download
		// the whole artifact on every kubelet backoff.
		pre = `llmkube_precheck_sha256 || exit 1; if llmkube_marker_hit_sha256 "$MODEL_PATH"; then if [ -f "$MODEL_PATH" ] && llmkube_check_sha256 "$MODEL_PATH"; then echo 'spec.sha256 no longer matches the upstream bytes; kept the pinned cached copy'; exit 0; fi; echo "ERROR: spec.sha256 mismatch: the bytes for $MODEL_PATH were rejected against $MODEL_SHA256; fix the Model or delete $MODEL_PATH.$MODEL_SHA256.sha256-rejected to retry" >&2; exit 1; fi; `
	}
	publish := func(partial string) string {
		if withSHA256 {
			return `llmkube_publish_sha256 "` + partial + `" "$MODEL_PATH"`
		}
		return `mv "` + partial + `" "$MODEL_PATH"`
	}
	frames := func(download, cachedMsg string) string {
		if withSHA256 {
			return `if [ -f "$MODEL_PATH" ] && llmkube_check_sha256 "$MODEL_PATH"; then echo '` + cachedMsg + `'; else ` + download + `; fi`
		}
		return `if [ ! -f "$MODEL_PATH" ]; then ` + download + `; else echo '` + cachedMsg + `'; fi`
	}

	if useCache {
		// The prologue takes the lock after the mkdir, which it needs, and
		// before any sweep or transfer; on FUSE a serving pod takes neither
		// and may only read a warm cache. See cacheStagingPrologue.
		mkcache := cacheStagingPrologue(cacheLockRemedy(isLocal))
		// Every transfer starts with this, so a serving pod on FUSE refuses
		// before it writes anything.
		staged := `llmkube_stage_allowed "${MODEL_PATH##*/}" || exit 1; `
		if isLocal {
			return fns + pre + mkcache + unlessFUSEReader(`rm -f "$MODEL_PATH.tmp"`) + frames(staged+`echo 'Copying model from local source...'; cp /host-model/model.gguf "$MODEL_PATH.tmp" && `+publish("$MODEL_PATH.tmp")+` && echo 'Model copied successfully'`, "Model already cached, skipping copy")
		}
		if isS3 {
			return fns + pre + mkcache + unlessFUSEReader(`rm -f "$MODEL_PATH.tmp"`) + frames(staged+`echo 'Downloading model from S3...'; `+downloadProgressFn+s3AuthFn+`download_with_progress "$MODEL_PATH.tmp" "" s3_curl -f -L -o "$MODEL_PATH.tmp" "${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}" --no-progress-meter && `+publish("$MODEL_PATH.tmp")+` && echo 'Model downloaded successfully'`, "Model already cached, skipping download")
		}
		if refreshPolicy == RefreshPolicyOnChange {
			return fns + pre + mkcache + unlessFUSEReader(debrisSweepCmd) + hfAuthPrefix(isHFAuth) + remoteRevalidateScript(isHFAuth, withSHA256, true)
		}
		return fns + pre + mkcache + downloadProgressFn + hfAuthPrefix(isHFAuth) + frames(staged+`echo 'Downloading model...'; `+resumePrologue(isHFAuth)+`download_with_progress "$MODEL_PARTIAL" "$remote_size" `+curlCmd(isHFAuth)+` -f -L -C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE" --no-progress-meter && `+partialSizeGuard+publish("$MODEL_PARTIAL")+` && echo 'Model downloaded successfully'`, "Model already cached, skipping download")
	}

	if isLocal {
		return `echo 'ERROR: Local model source requires model cache to be configured.'; exit 1`
	}
	if isS3 {
		return fns + pre + frames(`echo 'Downloading model from S3...'; `+downloadProgressFn+s3AuthFn+`download_with_progress "$MODEL_PATH.tmp" "" s3_curl -f -L -o "$MODEL_PATH.tmp" "${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}" --no-progress-meter && `+publish("$MODEL_PATH.tmp")+` && echo 'Model downloaded successfully'`, "Model already exists, skipping download")
	}
	if refreshPolicy == RefreshPolicyOnChange {
		return fns + pre + hfAuthPrefix(isHFAuth) + remoteRevalidateScript(isHFAuth, withSHA256, false)
	}
	return fns + pre + downloadProgressFn + hfAuthPrefix(isHFAuth) + frames(`echo 'Downloading model...'; `+resumePrologue(isHFAuth)+`download_with_progress "$MODEL_PARTIAL" "$remote_size" `+curlCmd(isHFAuth)+` -f -L -C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE" --no-progress-meter && `+partialSizeGuard+publish("$MODEL_PARTIAL")+` && echo 'Model downloaded successfully'`, "Model already exists, skipping download")
}

// remoteRevalidateScript implements RefreshPolicy=OnChange for http/https
// sources fetched by the init container. It revalidates the cached artifact
// before transferring, so a warm cache skips the download entirely.
//
// Why not curl --etag-compare/--etag-save: HuggingFace serves LFS-backed
// weights via a 302 redirect to a signed CDN URL on a different host, and the
// If-None-Match conditional header is not forwarded across that redirect hop,
// so the CDN always streams the full body. A 304 is therefore unreachable for
// any LFS artifact, and --etag-compare can only ever short-circuit the small
// origin-served config files. On top of that, `curl -o "$dest"` truncates the
// cached file at request start, so a failed or full-200 transfer destroys the
// good cache before any decision is made.
//
// Strategy (works for both origin and CDN-served files):
//  1. HEAD the artifact once and read Content-Length, ETag and
//     Accept-Ranges in that same
//     request. This MUST use curl's -w '%header{...}' (curl 7.84+, satisfied by
//     curlimages/curl): a HEAD has no response body, so -w '%{size_download}'
//     would always report 0 and the skip branch below could never fire. -L makes
//     %header report the final CDN response's headers across HuggingFace's 302
//     redirect. Content-Length drives the skip decision (size-equality is a
//     truncation guard, not an integrity check); the whole probe string is the
//     validator that keys the resumable partial (validatorDeriveAndSweep), so a
//     change to either the length or the ETag changes the key. The two values
//     are read with a delimiter-free -w format ('CL...ET...') precisely so a "|"
//     inside a quoted ETag cannot corrupt the size/validator split. Accept-Ranges
//     is the third value: an upstream that does not advertise bytes cannot
//     resume, so the partial is dropped (see validatorDeriveAndSweep). If the HEAD
//     is rejected the probe yields its fallback and the script downloads into a
//     fresh partial.
//  2. If the local file exists and its size matches Content-Length (and, for
//     a digest-pinned Model, the stamp check accepts it), the cache is
//     current: log "revalidated" and skip the transfer.
//  3. Otherwise key a partial on the validator (validatorDeriveAndSweep), sweep
//     every other *.tmp in the destination dir, `curl -C -` into the partial so
//     an interrupted transfer resumes, and `mv` it onto "$dest" on success. The
//     resume never splices: a content change yields a different validator, so
//     the stale partial is swept instead of appended onto. The rename publishes
//     atomically.
//
// Robustness: the init container gates pod startup, so a transient network
// failure (air-gapped, upstream 5xx, DNS) must not take down an
// InferenceService on pod restart. If revalidation fails but a cached copy
// already exists, the script logs and exits 0, keeping the cached file. Only a
// genuinely-missing file (nothing cached and the fetch failed) fails the init
// container.
//
// cached is true on the cache volume, where cacheStagingPrologue defines
// llmkube_fuse_reader: a serving pod on FUSE never sweeps or transfers, keeps
// a cached copy that passes the local checks, and otherwise refuses with
// ModelCacheLockUnsupported (#2254).
func remoteRevalidateScript(isHFAuth, withSHA256, cached bool) string {
	c := curlCmd(isHFAuth)
	// The two hash gates on this path: the size-match skip is only a cache
	// hit once the stamp check agrees, and the offline "kept cached copy"
	// fallback must not serve bytes that fail the check either (hashing is
	// local, so an air-gapped restart still verifies). A rejected publish
	// leaves a digest-keyed marker; when one is on file the kept copy is the
	// pinned artifact the upstream moved past, so name that cause instead of
	// blaming reachability. The caller hoists the fail-closed guard to the
	// head of the command and prepends sha256VerifyFns when withSHA256 is
	// set.
	sizeHit := ""
	unchanged := `echo 'Model revalidated (unchanged, skipped download)'; `
	publish := `mv "$MODEL_PARTIAL" "$MODEL_PATH"`
	keepCached := `echo 'Revalidation unreachable; kept cached copy'; exit 0; `
	if withSHA256 {
		sizeHit = ` && llmkube_check_sha256 "$MODEL_PATH"`
		publish = `llmkube_publish_sha256 "$MODEL_PARTIAL" "$MODEL_PATH"`
		keepCached = `if llmkube_marker_hit_sha256 "$MODEL_PATH"; then echo 'spec.sha256 no longer matches the upstream bytes; kept the pinned cached copy'; exit 0; fi; if llmkube_check_sha256 "$MODEL_PATH"; then echo 'Revalidation unreachable; kept cached copy'; exit 0; else exit 1; fi; `
	}
	refresh := validatorDeriveAndSweep() +
		`if download_with_progress "$MODEL_PARTIAL" "$remote_size" ` + c + ` -fsSL -C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE" --no-progress-meter && ` + partialSizeGuard + publish + `; then ` +
		`echo 'Model revalidated (downloaded)'; ` +
		`elif [ -f "$MODEL_PATH" ]; then ` + keepCached +
		`else echo 'ERROR: model missing and revalidation failed'; exit 1; fi; `
	if cached {
		accept := `[ -f "$MODEL_PATH" ]`
		if withSHA256 {
			accept += ` && llmkube_check_sha256 "$MODEL_PATH"`
		}
		refresh = `if llmkube_fuse_reader; then if ` + accept + `; then ` + fuseKeptCachedEcho(`${MODEL_PATH##*/}`) +
			`else llmkube_stage_allowed "${MODEL_PATH##*/}"; exit 1; fi; else ` + refresh + `fi; `
	}
	return downloadProgressFn +
		`echo 'Revalidating model against upstream (RefreshPolicy=OnChange)...'; ` +
		`remote_head=$(` + c + ` -fsSL -I "$MODEL_SOURCE" -o /dev/null -w ` + headProbeFormat + ` 2>/dev/null || echo 'CL0ET'); ` +
		splitHeadProbe +
		`remote_size=${remote_validator#CL}; remote_size=${remote_size%%ET*}; ` +
		`if [ -f "$MODEL_PATH" ] && [ "$(stat -c %s "$MODEL_PATH" 2>/dev/null || echo 0)" = "$remote_size" ] && [ "$remote_size" != "0" ]` + sizeHit + `; then ` +
		unchanged +
		`else ` + refresh +
		`fi`
}

// fuseKeptCachedEcho is what an OnChange serving pod on FUSE logs when it keeps
// a cached file it may not refresh: the origin either did not answer (no size)
// or answered with a different size, and only the second is a change. name is
// a shell word naming the file.
func fuseKeptCachedEcho(name string) string {
	return `case "$remote_size" in ''|0) echo "Revalidation unreachable for ` + name + `; kept cached copy";; ` +
		`*) echo "Upstream changed for ` + name + `; a serving pod does not stage on a FUSE cache, so it kept the cached copy";; esac; `
}

// curlCmd names the transfer command for a source: the authenticating wrapper
// for huggingface.co, plain curl everywhere else. hfAuthPrefix emits the
// wrapper's definition, and must be prepended to any script that uses it.
func curlCmd(isHFAuth bool) string {
	if isHFAuth {
		return "hf_curl"
	}
	return "curl"
}

func hfAuthPrefix(isHFAuth bool) string {
	if isHFAuth {
		return hfAuthFn
	}
	return ""
}

// sha256VerifyFns defines the shell helpers a spec.sha256-pinned download
// runs through (#1965). Like hfAuthFn this must be prepended to any script
// that calls them, and a fail-closed precheck hoisted to the head of the
// command so a gated downloader whose MODEL_SHA256 did not reach it refuses
// to transfer unchecked.
//
// The invariants:
//   - Publish only after verifying: llmkube_publish_sha256 hashes the
//     assembled bytes and renames them onto the cache only on a match, so
//     unverified bytes never become the cache; a mismatch discards the
//     assembled partial and records a rejection marker.
//   - A cached file is never deleted on a re-hash mismatch. The cache
//     directory is keyed on the source alone, so two Models on one source
//     share it: deleting the file would let a mis-pinned Model destroy a
//     correct co-tenant's warm cache on every retry. The caller's download
//     branch replaces the bytes with a verified copy instead.
//   - A publish mismatch writes <file>.<sha256>.sha256-rejected. Keying the
//     marker on the expected digest keeps a co-tenant's successful publish
//     from clearing another Model's rejection, and leaves a superseded pin's
//     marker inert. The hoisted guard in buildModelInitCommand reads it: a
//     still-valid cached copy is kept and served, otherwise the start fails
//     before any transfer, so a wrong pin cannot re-download the whole
//     artifact on every kubelet backoff. This mirrors the metal agent's
//     digestMismatchMemo, minus its in-process lifetime.
//   - The stamp (<file>.sha256) attests to the exact bytes that were hashed:
//     it holds the verified hash, the file size and its mtime, and a hit
//     skips re-hashing only when all three still agree. A missing or stale
//     stamp re-hashes once and rewrites it. On a FUSE cache the mtime is not
//     the same on every mount: a blobfuse2 rename copies the blob, so other
//     nodes report the copy's Last-Modified, while the writing node's file
//     cache keeps reporting its local copy's time (#2393). There a stamp
//     whose digest and size agree is also a hit when the file's mtime lies
//     between the mtime the stamp recorded and the stamp file's own mtime,
//     both as this mount reports them: the file last changed before it was
//     stamped. A later replacement or rewrite moves the file's mtime past the
//     stamp's and misses. A hit never rewrites the stamp, so no stamp vouches
//     for bytes nobody hashed. The filesystem is classified from the file
//     itself into a variable the script clears first, so neither the pod's
//     environment nor the order of the cache prologue decides it. Stamps and
//     markers are written through a temp file and renamed so a concurrent
//     reader never sees a truncated one; mktemp leaves nothing matching the
//     *.tmp sweep. The stamp is the same format, under the same <file>.sha256
//     name, that pkg/agent/executor.go verifyCachedDigest writes and reads: a
//     digest+size+mtime triple, so a stamp from either writer is legible to
//     either reader (#1980). A bare-digest stamp from before #1980 is a miss
//     and is rewritten.
//
// Stamps and markers are deliberately not *.tmp: the resume sweeps in
// validatorDeriveAndSweep and debrisSweep must never remove them. Hash
// comparisons are plain string equality; MODEL_SHA256 is injected lowercased
// so it compares equal to sha256sum output.
const sha256HashFns = `llmkube_sha256_hash() { actual=$(sha256sum "$1" 2>/dev/null | cut -d" " -f1); if [ -z "$actual" ]; then echo "ERROR: could not compute the SHA256 of $1" >&2; return 1; fi; printf '%s' "$actual"; }; llmkube_precheck_sha256() { if [ -z "${MODEL_SHA256:-}" ]; then echo "ERROR: this downloader was built with SHA256 gates but MODEL_SHA256 is unset; refusing to transfer unchecked" >&2; return 1; fi; }; `

// atomicWriteFn defines llmkube_atomic_write, which writes a stamp, marker or
// size record through a temp file and a rename so a concurrent reader never
// sees a partial one. The temp file is named <dest>.llmkube-tmp.XXXXXX, a name
// no artifact has, so atomicWriteDebrisSweep can find one a dead pod left; it
// must not end in .tmp, which the resume sweeps own. A failed write removes
// its own temp file.
const atomicWriteFn = `llmkube_atomic_write() { _llmkube_tmp=$(mktemp "$1.llmkube-tmp.XXXXXX") || return 1; if printf '%s' "$2" > "$_llmkube_tmp" && mv "$_llmkube_tmp" "$1"; then return 0; fi; rm -f "$_llmkube_tmp"; return 1; }; `

// atomicWriteDebrisSweep removes the temp files llmkube_atomic_write leaves
// when a pod dies between its mktemp and its mv (#2255): the resume sweeps
// delete only *.tmp, so these would otherwise stay on the claim. It also
// takes the two unambiguous names the writer used before .llmkube-tmp
// (<file>.llmkube-size.XXXXXX and <marker>.sha256-rejected.XXXXXX). The old
// <file>.sha256.XXXXXX stamp temp is left alone: that pattern can match a
// file a repository ships.
//
// Only files older than ten minutes go. A write takes milliseconds, and a
// serving pod on FUSE writes stamps without the directory lock, so a young
// match may be another pod's write in flight. The sweep is best effort and
// never fails the start.
const atomicWriteDebrisSweep = `find "$CACHE_DIR" -type f \( -name '*.llmkube-tmp.??????' -o -name '*.llmkube-size.??????' -o -name '*.sha256-rejected.??????' \) -mmin +10 -delete 2>/dev/null; `

// sha256VerifyLogFns log each hash the download-time gates run: the file, the
// expected digest, then the computed digest with its size and hashing time.
// llmkube_verify_start takes the path it hashes and the path it names: a
// publish hashes the partial but reports the file it becomes. The success line
// must not contain "mismatch", which the transfer diagnosis matches.
const sha256VerifyLogFns = `llmkube_verify_start() { _llmkube_mib=$(($(stat -c %s "$1" 2>/dev/null || echo 0) / 1048576)); echo "Verifying the SHA256 of $2 against ${MODEL_DIGEST_FIELD:-spec.sha256} (expected $MODEL_SHA256)..."; _llmkube_t0=$(date +%s); }; ` +
	`llmkube_verify_ok() { echo "SHA256 OK for $1: $actual ($_llmkube_mib MiB in $(($(date +%s) - _llmkube_t0)) s)"; }; `

// sha256VerifyFns is the download-time gate set: sha256HashFns plus the
// atomic stamp/marker writers and the verify-then-publish pair. A stamp
// vouches for a file on its exact digest, size and mtime, or on a FUSE cache
// on its digest and size with the file's mtime between the recorded one and
// the stamp's own (llmkube_accept_stamp; see the list above).
// buildPVCVerifyCommand uses sha256HashFns alone, because a pvc:// mount is
// read-only and cannot carry a stamp.
var sha256VerifyFns = sha256VerifyFnsFor(false)

// sha256VerifyFnsFor builds the gate set, with or without its log lines. Only
// the concurrent multi-file command logs (sha256VerifyLogFns): the helpers are
// part of every pinned Model's init command, so logging there would change
// the pod template of every Model that pins a digest, and roll its pods on an
// operator upgrade (#1965).
func sha256VerifyFnsFor(logged bool) string {
	logFns, stampHit, checkStart, checkOK, publishStart, publishOK, published := "", "", "", "", "", "", ""
	if logged {
		logFns = sha256VerifyLogFns
		stampHit = `: $1`
		checkStart, checkOK = `llmkube_verify_start "$1" "$1"; `, `llmkube_verify_ok "$1"; `
		publishStart, publishOK = `llmkube_verify_start "$1" "$2"; `, `llmkube_verify_ok "$2"; _llmkube_t0=$(date +%s); `
		published = ` && echo "Published $2 (rename $(($(date +%s) - _llmkube_t0)) s)"`
	}
	return sha256HashFns + atomicWriteFn + logFns + `_llmkube_stamp_fs=; llmkube_stamp_sha256() { llmkube_atomic_write "$1.sha256" "$MODEL_SHA256 $(stat -c '%s %Y' "$1" 2>/dev/null)"; }; llmkube_accept_stamp() { _llmkube_now=$(stat -c '%s %Y' "$1" 2>/dev/null) || return 1; [ "$2" = "${MODEL_SHA256:-} $_llmkube_now" ] && return 0; [ -n "${MODEL_SHA256:-}" ] || return 1; [ -n "$_llmkube_stamp_fs" ] || _llmkube_stamp_fs=$(stat -f -c %t "$1" 2>/dev/null) || _llmkube_stamp_fs=unknown; [ "$_llmkube_stamp_fs" = ` + fuseSuperMagic + ` ] || return 1; case "$2" in "$MODEL_SHA256 "*) ;; *) return 1;; esac; _llmkube_rec=${2#"$MODEL_SHA256 "}; [ "${_llmkube_rec%% *}" = "${_llmkube_now%% *}" ] || return 1; _llmkube_rec=${_llmkube_rec#* }; _llmkube_now=${_llmkube_now#* }; _llmkube_stamped=$(stat -c %Y "$1.sha256" 2>/dev/null) || return 1; case "$_llmkube_rec$_llmkube_now$_llmkube_stamped" in *[!0-9]*|'') return 1;; esac; [ "$_llmkube_now" -ge "$_llmkube_rec" ] && [ "$_llmkube_now" -le "$_llmkube_stamped" ]; }; llmkube_marker_hit_sha256() { [ -f "$1.$MODEL_SHA256.sha256-rejected" ]; }; llmkube_check_sha256() { if llmkube_accept_stamp "$1" "$(cat "$1.sha256" 2>/dev/null)"; then echo "Model verified against ${MODEL_DIGEST_FIELD:-spec.sha256} (stamp hit, skipped re-hashing)` + stampHit + `"; return 0; fi; ` + checkStart + `actual=$(llmkube_sha256_hash "$1") || return 1; if [ "$actual" != "$MODEL_SHA256" ]; then echo "ERROR: ${MODEL_DIGEST_FIELD:-spec.sha256} mismatch for the cached $1: expected $MODEL_SHA256, computed $actual; leaving it in place (the cache dir may be shared); a fresh download replaces it" >&2; return 1; fi; ` + checkOK + `llmkube_stamp_sha256 "$1"; }; llmkube_publish_sha256() { ` + publishStart + `actual=$(llmkube_sha256_hash "$1") || return 1; if [ "$actual" != "$MODEL_SHA256" ]; then rm -f "$1"; llmkube_atomic_write "$2.$MODEL_SHA256.sha256-rejected" "$MODEL_SHA256"; echo "ERROR: ${MODEL_DIGEST_FIELD:-spec.sha256} mismatch: expected $MODEL_SHA256, computed $actual; discarded $1; recorded $2.$MODEL_SHA256.sha256-rejected" >&2; return 1; fi; ` + publishOK + `mv "$1" "$2" && llmkube_stamp_sha256 "$2" && rm -f "$2.$MODEL_SHA256.sha256-rejected"` + published + `; }` + " && "
}

// sha256MultiFileFns defines the per-file verify helpers the multi-file loop
// runs through (#1978). It is appended to sha256VerifyFns so the loop can set
// MODEL_SHA256 per iteration and reuse llmkube_check_sha256 /
// llmkube_publish_sha256, which name MODEL_DIGEST_FIELD in their messages
// (set to spec.fileSha256 for this loop). A pinned file's stamp is accepted
// the way llmkube_accept_stamp accepts it.
//
// A file with no digest in $MODEL_FILE_SHA256 gets an empty MODEL_SHA256, and
// llmkube_accept_file / llmkube_publish_file fall back to existence and a plain
// rename; the caller applies the origin-size check for unpinned cache hits.
// $MODEL_FILE_SHA256 is newline-delimited "<digest> <repo-relative
// path>"; the digest comes first so a path containing spaces survives the
// read. A command built with these gates aborts when MODEL_FILE_SHA256 did not
// reach the container, matching the single-file precheck's fail-closed rule.
// The precheck also aborts when a declared path is not one of $MODEL_FILES, so
// a mangled key cannot silently downgrade a pinned file to unpinned.
const sha256MultiFileFns = `llmkube_file_digest() { printf '%s\n' "${MODEL_FILE_SHA256:-}" | while IFS=' ' read -r _llmkube_d _llmkube_p; do [ "$_llmkube_p" = "$1" ] && { printf '%s' "$_llmkube_d"; return 0; }; done; }; llmkube_precheck_file_sha256() { if [ -z "${MODEL_FILE_SHA256:-}" ]; then echo "ERROR: this multi-file downloader was built with SHA256 gates but MODEL_FILE_SHA256 is unset; refusing to transfer unchecked" >&2; return 1; fi; _llmkube_padded=$(printf '%s\n' "$MODEL_FILE_SHA256" | while IFS= read -r _llmkube_entry; do [ -n "$_llmkube_entry" ] || continue; case "${_llmkube_entry#* }" in [[:space:]]*|*[[:space:]]) printf '[%s] ' "${_llmkube_entry#* }";; esac; done); if [ -n "$_llmkube_padded" ]; then echo "ERROR: MODEL_FILE_SHA256 has keys with leading or trailing whitespace: $_llmkube_padded; refusing to treat them as unpinned" >&2; return 1; fi; _llmkube_orphans=$(printf '%s\n' "$MODEL_FILE_SHA256" | while IFS= read -r _llmkube_entry; do [ -n "$_llmkube_entry" ] || continue; _llmkube_entry_path="${_llmkube_entry#* }"; if [ "$_llmkube_entry_path" = "$_llmkube_entry" ] || ! printf '%s\n' "$MODEL_FILES" | grep -Fqx -- "$_llmkube_entry_path"; then printf '%s ' "$_llmkube_entry_path"; fi; done); if [ -n "$_llmkube_orphans" ]; then echo "ERROR: MODEL_FILE_SHA256 names paths that are not staged files: $_llmkube_orphans; refusing to treat them as unpinned" >&2; return 1; fi; }; llmkube_accept_file() { if [ -n "${MODEL_SHA256:-}" ]; then llmkube_check_sha256 "$1"; else [ -f "$1" ]; fi; }; llmkube_publish_file() { if [ -n "${MODEL_SHA256:-}" ]; then llmkube_publish_sha256 "$1" "$2"; else mv "$1" "$2"; fi; }` + " && "

// validatorDeriveAndSweep is the shell fragment that turns $remote_validator (an
// upstream validator string: an ETag, or Content-Length when the origin sends no
// ETag) into a content-keyed $MODEL_PARTIAL, then removes every other *.tmp in
// the destination directory.
//
// It also drops $MODEL_PARTIAL when the upstream did not advertise
// Accept-Ranges: bytes. Such a server cannot honour `curl -C -` (it answers 200
// to a Range request and curl exits 33, "HTTP server doesn't seem to support
// byte ranges"), so a pre-existing partial would fail every restart and leave
// the pod in CrashLoop until someone deleted the file by hand. With the partial
// gone the same `curl -C -` is an ordinary transfer from byte 0. This is exactly
// the case a Hugging Face mirror can present: JFrog's huggingfaceml endpoint
// answers every range request with the whole file and advertises no
// Accept-Ranges, so the mirror path this gate now authenticates would otherwise
// be unusable after one interruption. $accept_ranges is set by splitHeadProbe at
// every probe site; an empty value (a failed probe, a server that advertises
// something else) also drops the partial, which is the safe direction.
//
// The partial name is computed at run time, not in Go, because the validator is
// only knowable after the upstream probe. Keying on the validator (not the
// source URL) is what makes the resume splice-safe: a content change yields a
// different validator, hence a different partial name, so the keep-one predicate
// below evicts the abandoned partial instead of `curl -C -` appending new bytes
// onto it.
//
// The sweep targets $(dirname "$MODEL_PATH"), never $CACHE_DIR: the emptyDir
// branches have CACHE_DIR="" and `find ""` fails with "No such file or
// directory", which would hard-fail the whole init script through the && chain.
// dirname is correct on both the cached and the uncached path. The sweep keeps
// the #1435 guarantee (debris is still removed every attempt) while preserving
// the resumable partial (#1765).
func validatorDeriveAndSweep() string {
	return validatorDeriveAndSweepMatching(`'*.tmp'`, `"$(basename "$MODEL_PARTIAL")"`)
}

// validatorDeriveAndSweepOwn sweeps only this file's stale partials, the
// <file>.<12-character key>.tmp names. Concurrent workers share a directory,
// and the directory-wide sweep would delete another worker's partial in the
// middle of its transfer. The sweep after the loop still takes the rest. The
// name is escaped for find: a [, * or ? in it would match other files'
// partials, and would stop the exclusion from matching its own.
func validatorDeriveAndSweepOwn() string {
	return validatorDeriveAndSweepMatching(`"`+findEscapedBasename("$MODEL_PATH")+`.????????????.tmp"`,
		`"`+findEscapedBasename("$MODEL_PARTIAL")+`"`)
}

// findEscapedBasename is the shell for a path's basename with find -name's
// pattern characters backslash-escaped.
func findEscapedBasename(path string) string {
	return `$(basename "` + path + `" | sed 's/[][*?\\]/\\&/g')`
}

func validatorDeriveAndSweepMatching(pattern, own string) string {
	return `key=$(printf '%s' "$remote_validator" | sha256sum | cut -c1-12); ` +
		`MODEL_PARTIAL="$MODEL_PATH.$key.tmp"; ` +
		`find "$(dirname "$MODEL_PATH")" -maxdepth 1 -name ` + pattern + ` ! -name ` + own + ` -delete; ` +
		`[ "$accept_ranges" = bytes ] || rm -f "$MODEL_PARTIAL"; `
}

// cacheDirLock serializes downloaders that share "$CACHE_DIR" (#2110). Two
// `curl -C -` writers on one partial each append from their own offset, and a
// terminating pod's curl keeps writing through its grace period while the
// replacement starts. The lock is on fd 9, which every child inherits, so it is
// held until the last process holding it, curl included, exits, and the kernel
// drops it if that process dies. Every sweep, probe, transfer and publish runs
// under it. The lockfile must not match *.tmp and is never deleted: unlinking
// a held lockfile lets the next pod lock a fresh inode. A directory this uid
// cannot write cannot have two writers, so the lock is skipped there; `command`
// stops a failed exec redirection from exiting the shell.
const cacheDirLock = `if [ -w "$CACHE_DIR" ]; then ` +
	`command -v flock >/dev/null 2>&1 || { echo "ERROR: the init image must provide flock to lock $CACHE_DIR" >&2; exit 1; }; ` +
	`command exec 9>"$CACHE_DIR/.llmkube-download.lock" || { echo "ERROR: could not open $CACHE_DIR/.llmkube-download.lock" >&2; exit 1; }; ` +
	`if ! flock -n 9; then echo 'Waiting for the download lock held by another pod...'; ` +
	`flock 9 || { echo "ERROR: could not lock $CACHE_DIR/.llmkube-download.lock; the cache volume must support file locking (NFS needs a lock daemon)" >&2; exit 1; }; fi; ` +
	`else echo "WARNING: $CACHE_DIR is not writable by uid $(id -u); skipping the download lock" >&2; fi; `

// fuseSuperMagic is Linux FUSE_SUPER_MAGIC as stat -f -c %t prints it. BusyBox
// stat reports the filesystem name as UNKNOWN, so the magic is what is
// compared. It also covers virtiofs (including Kata Containers volumes).
const fuseSuperMagic = "65735546"

// cacheStagingPrologue opens every cache-backed downloader, single-file and
// multi-file alike, so both decide the same way where staging may run (#2254).
//
// flock does not exclude across nodes on a FUSE cache (BlobFuse lists it as
// unsupported), so cacheDirLock cannot keep two nodes' `curl -C -` writers off
// one partial there (#2158). On FUSE only the prefetch stager may write: it
// creates the directory and stages without the lock, and the controller runs
// one stager at a time per cache directory and claim (activeStager, #2250). A
// serving pod on FUSE takes no lock, creates nothing, and sweeps nothing; it
// may use a warm cache, and llmkube_stage_allowed refuses any transfer with
// ModelCacheLockUnsupported and the remedy for the source kind. Other
// filesystems keep the directory lock.
//
// An init image whose stat has no -f cannot tell, so it stages under the lock
// as it did before FUSE detection, with a warning, instead of failing on every
// filesystem under a remedy (prefetch) that hits the same stat (#2253).
//
// LLMKUBE_PREFETCH_STAGER is set explicitly on every cache-backed downloader
// ("false" on serving pods, "true" only by buildPrefetchJob), and explicit Env
// wins over EnvFrom, so source credentials cannot turn a serving pod into a
// stager.
func cacheStagingPrologue(remedy string) string {
	return `cache_fs=$(stat -f -c %t "$CACHE_DIR" 2>/dev/null || stat -f -c %t "$(dirname "$CACHE_DIR")") || { echo "WARNING: cannot determine the cache filesystem: this init image's stat has no -f; staging under the directory lock, which does not exclude pods on other nodes on a FUSE cache" >&2; cache_fs=unknown; }; ` +
		`llmkube_fuse_reader() { [ "$cache_fs" = ` + fuseSuperMagic + ` ] && [ "${LLMKUBE_PREFETCH_STAGER:-false}" != true ]; }; ` +
		`llmkube_stage_allowed() { if llmkube_fuse_reader; then echo "ERROR: ModelCacheLockUnsupported: FUSE cache cannot guarantee cross-node file locking for staging $1; ` + remedy + `" >&2; return 1; fi; }; ` +
		`if [ "$cache_fs" != ` + fuseSuperMagic + ` ]; then mkdir -p "$CACHE_DIR" || exit 1; ` + cacheDirLock + atomicWriteDebrisSweep +
		`elif [ "${LLMKUBE_PREFETCH_STAGER:-false}" = true ]; then mkdir -p "$CACHE_DIR" || exit 1; ` + atomicWriteDebrisSweep + `fi; `
}

// unlessFUSEReader runs cmd, a cache write that is not a transfer (a sweep),
// in every pod except a serving pod on FUSE, and chains on with &&. It needs
// cacheStagingPrologue.
func unlessFUSEReader(cmd string) string {
	return `{ llmkube_fuse_reader || ` + cmd + `; } && `
}

// The ModelCacheLockUnsupported remedies, one per source kind. The init script
// prints the one for its source, and the transfer diagnosis takes the remedy
// for the ModelTransferHealthy condition from that output (cacheLockRemedyIn),
// so the pod log and the condition cannot give different instructions
// (#2251). A remedy must not contain another as a substring.
const (
	cacheLockRemedyPrefetch = "set spec.modelCache.prefetch: true on every InferenceService using this claim, or use storage with cross-node flock support"
	cacheLockRemedyLocal    = "local sources do not support prefetch; use storage with cross-node flock support, or pre-stage the file and use a pvc:// source"
)

// cacheLockRemedies lists every remedy cacheLockRemedy can return.
var cacheLockRemedies = []string{cacheLockRemedyPrefetch, cacheLockRemedyLocal}

// cacheLockRemedyFallback is the condition's remedy when the termination
// message does not carry one of cacheLockRemedies (a log tail cut before it).
const cacheLockRemedyFallback = "the model-downloader log names the remedy for this source"

// cacheLockRemedy returns the remedy an init script prints when it refuses to
// stage on a FUSE cache.
func cacheLockRemedy(isLocal bool) string {
	if isLocal {
		return cacheLockRemedyLocal
	}
	return cacheLockRemedyPrefetch
}

// cacheLockRemedyIn returns the remedy the init script printed in msg.
func cacheLockRemedyIn(msg string) string {
	for _, r := range cacheLockRemedies {
		if strings.Contains(msg, r) {
			return r
		}
	}
	return cacheLockRemedyFallback
}

// partialSizeGuard fails a resumable transfer whose partial does not match the
// advertised Content-Length, and deletes the partial so the next start begins
// from byte 0. It cannot catch an interleave of equal size; cacheDirLock is
// what prevents that.
const partialSizeGuard = `case "$remote_size" in ''|0) ;; *) if [ "$(stat -c %s "$MODEL_PARTIAL" 2>/dev/null || echo 0)" != "$remote_size" ]; then ` +
	`echo "ERROR: $MODEL_PARTIAL is $(stat -c %s "$MODEL_PARTIAL" 2>/dev/null || echo 0) bytes but the origin advertised $remote_size; discarded it" >&2; rm -f "$MODEL_PARTIAL"; false; fi;; esac && `

// headProbeFormat is the curl -w write-out both resume probes emit. Line 1 is
// the validator the partial is keyed on, line 2 is the server's Accept-Ranges,
// which validatorDeriveAndSweep reads to decide whether a resume is possible.
// Line 1 is delimiter-free ('CL...ET...') precisely so a "|" inside a quoted
// ETag cannot corrupt the size/validator split; the newline is what separates
// the two values.
const headProbeFormat = `'CL%header{content-length}ET%header{etag}\n%header{accept-ranges}'`

// splitHeadProbe reads the two lines headProbeFormat emits into
// $remote_validator and $accept_ranges. It must be emitted after the probe and
// before validatorDeriveAndSweep at every probe site.
const splitHeadProbe = `remote_validator=$(printf '%s\n' "$remote_head" | sed -n 1p); ` +
	`accept_ranges=$(printf '%s\n' "$remote_head" | sed -n 2p); `

// debrisSweepCmd is the unconditional #1435 sweep of every *.tmp in the destination
// directory (targeted at $(dirname "$MODEL_PATH") so the emptyDir branches, whose
// CACHE_DIR is empty, do not fail `find ""`). The OnChange path runs it before
// the revalidation probe: when the cached file is already current the script
// short-circuits without ever computing a partial name, and the sweep still has
// to run to keep debris from accumulating. The derive-and-sweep inside the
// download branch then re-sweeps with a keep-one predicate once the partial is
// known.
//
// The cached OnChange path is its only caller, which wraps it in
// unlessFUSEReader.
const debrisSweepCmd = `find "$(dirname "$MODEL_PATH")" -maxdepth 1 -name '*.tmp' -delete`

// resumePrologue is the cached and uncached IfNotPresent resume sequence: a
// validator probe (HEAD reading Etag + Content-Length + Accept-Ranges) that
// sets $remote_validator and $accept_ranges, then the derive-and-sweep that
// names $MODEL_PARTIAL. The caller follows it with `curl -C -` into
// $MODEL_PARTIAL and an mv onto $MODEL_PATH.
//
// The caller places it inside the `[ ! -f "$MODEL_PATH" ]` branch, so a warm
// cache makes no request: the cache check short-circuits before the probe, and
// nothing has to be swept because nothing is downloading.
//
// The probe runs through the same auth wrapper as the body transfer: on an
// huggingface.co source a gated repo 401s on an anonymous HEAD, and the probe
// must never issue an unauthenticated request to an HF host. A probe that fails
// (an offline or rejecting origin, a gated repo with no token) yields an empty
// validator and an empty $accept_ranges: the key is fixed and the transfer
// downloads into a fresh partial instead of resuming blindly.
func resumePrologue(isHFAuth bool) string {
	return resumeProbe(isHFAuth) + validatorDeriveAndSweep()
}

func resumeProbe(isHFAuth bool) string {
	return `remote_head=$(` + curlCmd(isHFAuth) + ` -fsSL -I "$MODEL_SOURCE" -o /dev/null -w ` + headProbeFormat + ` 2>/dev/null || echo ''); ` +
		splitHeadProbe +
		// remote_size feeds download_with_progress the total for a percent line;
		// it is empty when the probe failed, and the heartbeat then prints bytes.
		`remote_size=${remote_validator#CL}; remote_size=${remote_size%%ET*}; `
}

// modelInitEnvVars builds the downloader env. sha256 (Model.spec.sha256) is
// injected as MODEL_SHA256 lowercased, so the shell's string comparison
// against sha256sum output is exact. The verify fragments are emitted exactly
// when this env var is, and every gate fails closed if the value is absent
// (#1965).
func modelInitEnvVars(source, cacheDir, modelPath, sha256 string) []corev1.EnvVar {
	envs := []corev1.EnvVar{
		{Name: "MODEL_SOURCE", Value: source},
		{Name: "CACHE_DIR", Value: cacheDir},
		{Name: "MODEL_PATH", Value: modelPath},
	}
	if sha256 != "" {
		envs = append(envs, corev1.EnvVar{Name: "MODEL_SHA256", Value: strings.ToLower(sha256)})
	}
	if isS3Source(source) {
		bucket, key, err := parseS3Source(source)
		if err == nil {
			envs = append(envs, corev1.EnvVar{Name: "S3_BUCKET", Value: bucket}, corev1.EnvVar{Name: "S3_KEY", Value: key})
		}
	}
	return envs
}

// modelEnvFrom returns EnvFrom entries for the model-downloader init container.
// When the model has a SourceSecretRef, it pulls AWS_* env vars (credentials,
// endpoint, region) from the referenced Secret. Returns nil when no secret ref
// is configured.
func modelEnvFrom(model *inferencev1alpha1.Model) []corev1.EnvFromSource {
	if model.Spec.SourceSecretRef == nil {
		return nil
	}
	return []corev1.EnvFromSource{
		{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: *model.Spec.SourceSecretRef,
			},
		},
	}
}

// hfEndpointFromSecret returns the HF_ENDPOINT host named by the Model's
// sourceSecretRef, or "" when there is none. It decides whether a non-Hugging
// Face source is treated as a mirror for the bearer-token gate
// (isHFAuthSourceForEndpoint), so it must never fail a reconcile: an absent
// Secret, a missing key, a nil client (unit tests), and a refused Get all mean
// "no mirror", which is exactly the ungated download that worked before #1900.
//
// This mirrors s3Credentials (model_controller.go), the controller's other
// sourceSecretRef read, except that the S3 keys are mandatory and this one is
// optional: an ungated repository is the common case and carries no Secret.
func hfEndpointFromSecret(ctx context.Context, c client.Client, model *inferencev1alpha1.Model) string {
	if c == nil || model == nil || model.Spec.SourceSecretRef == nil || model.Spec.SourceSecretRef.Name == "" {
		return ""
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: model.Spec.SourceSecretRef.Name, Namespace: model.Namespace}, secret); err != nil {
		return ""
	}
	// Trimmed because an env-projected Secret routinely carries a trailing
	// newline (kubectl --from-file, a base64 taken from echo output), and a
	// value with a control character parses as no URL at all: the gate would
	// then close silently and the mirror would answer 401.
	return strings.TrimSpace(string(secret.Data["HF_ENDPOINT"]))
}

// resolveHFSourceURL converts hf://repo-id sources to their huggingface.co
// HTTPS equivalent for init container env vars. Non-hf:// sources pass through unchanged.
// This is now a thin wrapper around normalizeHFSource for backward compatibility.
func resolveHFSourceURL(source string) string {
	return normalizeHFSource(source)
}

// hasMultiFileStaging reports whether the model uses multi-file staging via
// spec.files or spec.mmproj.
func hasMultiFileStaging(model *inferencev1alpha1.Model) bool {
	return model != nil && (len(model.Spec.Files) > 0 || model.Spec.Mmproj != "")
}

// effectiveModelCacheKey returns the key used to namespace a model's
// files inside the cache PVC, and is the single source of truth for
// whether the in-cluster serving pod should use the cache (non-empty)
// or an emptyDir (empty). It delegates to cachekey.EffectiveKey so the
// controller and the CLI can never disagree about caching.
func effectiveModelCacheKey(model *inferencev1alpha1.Model) string {
	return cachekey.EffectiveKey(model)
}

// singleFileStagedBasename is the name a single-file Model is staged under
// in its cache directory. It matches the basename the Model controller
// renames the file to after parsing GGUF metadata: Status.Path when the
// controller populated it, so a cache hit lands on the same file, else the
// canonical basename, so an init container creates the file at the path the
// controller would.
func singleFileStagedBasename(model *inferencev1alpha1.Model) string {
	if model.Status.Path != "" {
		return filepath.Base(model.Status.Path)
	}
	return canonicalModelBasename(model)
}

// prefetchStagedFileNames is stagedFileNamesFromPlan for a Model whose plan
// is resolved here, with that plan; an unresolvable plan yields the
// single-file name and a nil plan.
func prefetchStagedFileNames(model *inferencev1alpha1.Model) ([]string, *StagingPlan) {
	plan, err := modelStagingPlan(model)
	if err != nil {
		plan = nil
	}
	return stagedFileNamesFromPlan(model, plan), plan
}

// stagedFileNamesFromPlan lists the cache-relative names a Model's files are
// staged under, primary first: the plan's files for a multi-file Model, or
// the single-file basename. plan is modelStagingPlan's result, nil for a
// single file.
func stagedFileNamesFromPlan(model *inferencev1alpha1.Model, plan *StagingPlan) []string {
	if plan != nil {
		return append([]string(nil), plan.Files...)
	}
	return []string{singleFileStagedBasename(model)}
}

// modelStagingPlan resolves the model's declared files into a staging plan.
// Returns nil when there is no multi-file staging. Returns an error when
// multi-file fields are set but resolution fails (fail-closed).
func modelStagingPlan(model *inferencev1alpha1.Model) (*StagingPlan, error) {
	if !hasMultiFileStaging(model) {
		return nil, nil
	}
	files, err := stagedFileEntries(model)
	if err != nil {
		return nil, fmt.Errorf("invalid fileset: %w", err)
	}
	plan, err := ResolveFileSet(files, model.Spec.Mmproj, nil, model.Spec.FileDestinations)
	if err != nil {
		return nil, fmt.Errorf("invalid fileset: %w", err)
	}
	if plan == nil || plan.Primary == "" {
		return nil, nil
	}
	return plan, nil
}

// errStagedFilesNotCurrent reports a glob in spec.files whose expansion the
// Model controller has not recorded for the current generation. It is the one
// staging error whose cause is not in spec.files, so the generated init
// container names the Model's status instead of blaming the file list.
var errStagedFilesNotCurrent = errors.New("staged files are not current for the Model's generation")

// stagedFileEntries returns the file entries to stage: spec.files as written,
// or, when it holds a glob, the expansion the Model controller recorded in
// status.stagedFiles. The expansion is trusted only for the current generation;
// one written for an older spec would stage the wrong set.
func stagedFileEntries(model *inferencev1alpha1.Model) ([]string, error) {
	if !filesHaveGlob(model.Spec.Files) {
		return model.Spec.Files, nil
	}
	gen, ok := availableObservedGeneration(model)
	if len(model.Status.StagedFiles) == 0 || !ok || gen != model.Generation {
		return nil, fmt.Errorf("%w: spec.files has a glob and the Model has not recorded its expansion for generation %d",
			errStagedFilesNotCurrent, model.Generation)
	}
	entries := append([]string(nil), model.Status.StagedFiles...)
	for _, entry := range model.Spec.Files {
		if !strings.Contains(entry, "://") {
			continue
		}
		name, err := fileEntryPath(entry)
		if err != nil {
			return nil, err
		}
		for i, staged := range entries {
			if staged == name {
				entries[i] = entry
			}
		}
	}
	return entries, nil
}

// invalidFileSetInitContainer returns an init container that immediately exits
// with a clear error message when multi-file staging is requested but
// ResolveFileSet fails. This prevents silent fallback to legacy single-file
// mode when the user's config is wrong.
func invalidFileSetInitContainer(initImage string) corev1.Container {
	return corev1.Container{
		Name:    "model-downloader",
		Image:   initImage,
		Command: []string{"sh", "-c", `echo "` + msgInvalidFileSet + `"; exit 1`},
	}
}

// staleStagedFilesInitContainer returns the fail-closed init container for a
// Model whose spec.files glob has no expansion recorded for its current
// generation. The reader is someone looking at the pod, not the file list, and
// the cause is in the Model's status (a listing that failed, a spec change the
// controller has not re-resolved yet), so the message sends them there. It
// keeps the model-downloader name so the init-container diagnosis sees it.
//
// The message is a printf template with the name passed as an argument from
// MODEL_NAME, never interpolated into the shell: the Model name comes from the
// API and must not be able to run anything or truncate the message.
func staleStagedFilesInitContainer(initImage, modelName string) corev1.Container {
	return corev1.Container{
		Name:  "model-downloader",
		Image: initImage,
		Command: []string{"sh", "-c",
			`printf '` + msgStagedFilesNotCurrent + `\n' "$MODEL_NAME" "$MODEL_NAME"; exit 1`},
		Env: []corev1.EnvVar{{Name: "MODEL_NAME", Value: modelName}},
	}
}

// modelStagingErrorInitContainer names the cause when multi-file staging
// cannot be planned. A glob whose expansion is missing is a controller-state
// problem, so it says so; every other failure (a malformed file set, a
// directory escape, a glob that matched nothing) keeps the InvalidFileSet
// message, which correctly points at spec.files.
func modelStagingErrorInitContainer(err error, model *inferencev1alpha1.Model, initImage string) corev1.Container {
	if errors.Is(err, errStagedFilesNotCurrent) {
		return staleStagedFilesInitContainer(initImage, model.Name)
	}
	return invalidFileSetInitContainer(initImage)
}

// cachePrepInitContainer returns the root-run prep init container that runs
// BEFORE model-downloader in the cache-backed path. Whether Kubernetes applies
// the pod fsGroup to a volume is decided by the CSI driver's fsGroupPolicy:
// None never applies it, so the PVC root stays root:root 0755 and the non-root
// downloader (uid 101 in the default image) gets "permission denied" on mkdir;
// an unset policy follows the ReadWriteOnceWithFSType default, which skips
// ReadWriteMany volumes. File (ceph-csi's default) applies it and the prep only
// re-asserts what kubelet already did. The prep chowns/chmods the mount root so
// the downloader can write, without recursing over /models.
//
// The operator-wide --model-cache-prep=never policy (cachePrepIncluded) skips
// this container entirely, which is how an operator on storage that applies
// fsGroup, or a volume pre-provisioned with the downloader's ownership, runs
// the cache under Pod Security restricted.
//
// When resolvedFSGroup > 0 the prep chowns to 0:<fsGroup> and grants group
// rw on existing and future files/dirs (g+rwX). When resolvedFSGroup <= 0
// (fsGroup disabled, e.g. the OpenShift preset) there is no group the pod is
// known to share, so the prep chowns to <ownerUID>:0 and sets 770, where
// ownerUID is the uid the downloader actually runs as (downloaderUID). The
// owner bits let that downloader write. Group 0 is the group OpenShift runs
// arbitrary uids under: a container whose uid the SCC assigns from the
// namespace range has primary gid 0, so the group bits keep the root
// reachable for such a downloader or serving container without the operator
// knowing the uid. 770 keeps the mode the old 100:100 prep set, so an upgrade
// changes only the owner of an existing cache root, and nothing outside the
// owner and group 0 gains access. The chown is not recursive: what the
// downloader already wrote under the root keeps its owner (#2204).
//
// Security: the prep runs as root (uid 0) with ALL capabilities dropped and
// only CHOWN+FOWNER added, and is NOT privileged. Root is required, not
// optional: the container runs `sh -c "chown ... && chmod ..."`, and in
// containerd a non-root process clears its capabilities across execve (there
// are no ambient capabilities in the Kubernetes securityContext), so the
// `chown` the shell execs would run with an empty effective set and fail with
// EPERM. Root retains its capabilities across exec, so chown/chmod succeed.
// Running this init non-root broke model-cache-prep on fsGroupPolicy=None CSIs
// in 0.8.20; see the regression note below. It still cannot satisfy PSA
// "restricted" (which forbids adding any capability except NET_BIND_SERVICE,
// and the chown of an unowned mount fundamentally needs CHOWN), which is why
// an operator whose storage does not need it sets --model-cache-prep=never
// instead; see docs/MODEL-CACHE.md "PSA restricted".
//
// The prep reuses the configurable initContainerImage (no hardcoded busybox)
// so air-gapped clusters that mirror initContainerImage are covered.
func cachePrepInitContainer(initImage string, resolvedFSGroup, ownerUID int64) corev1.Container {
	var cmd string
	if resolvedFSGroup > 0 {
		cmd = fmt.Sprintf("chown 0:%d /models && chmod g+rwX /models", resolvedFSGroup)
	} else {
		cmd = fmt.Sprintf("chown %d:0 /models && chmod 770 /models", ownerUID)
	}
	return corev1.Container{
		Name:    "model-cache-prep",
		Image:   initImage,
		Command: []string{"sh", "-c", cmd},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "model-cache", MountPath: "/models"},
		},
		SecurityContext: cachePrepSecurityContext(),
	}
}

// cachePrepSecurityContext is the security context model-cache-prep runs under.
func cachePrepSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		// Root (uid 0), required for the exec'd chown to keep CAP_CHOWN.
		// Non-root + capabilities.add does NOT work here: containerd does
		// not set ambient caps, so caps are cleared when sh execs chown
		// (EPERM). Not privileged: ALL caps dropped, only CHOWN+FOWNER
		// added, no privilege escalation. See the doc comment above.
		RunAsUser:                int64Ptr(0),
		AllowPrivilegeEscalation: boolPtr(false),
		ReadOnlyRootFilesystem:   boolPtr(true),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add:  []corev1.Capability{"CHOWN", "FOWNER"},
		},
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
}

// runtimeCachePrepSecurityContext is cachePrepSecurityContext with group 0 of
// its own. With --default-fsgroup=0 the cache root is <uid>:0 mode 770, which
// admits only that uid and group 0; without this a prep that inherited the
// pod's runAsGroup is neither, and its mkdir is refused.
func runtimeCachePrepSecurityContext() *corev1.SecurityContext {
	sc := cachePrepSecurityContext()
	sc.RunAsGroup = int64Ptr(0)
	return sc
}

// multiFileInitEnvVars returns env vars for a multi-file init container.
// MODEL_SOURCE is normalized (hf:// -> https://huggingface.co/), and
// MODEL_FILES is newline-delimited. For s3:// sources, S3_BUCKET and
// S3_PREFIX are emitted (the key prefix from the s3:// source); per-file
// object keys are constructed as "${S3_PREFIX}/$rel" in the shell command.
//
// digests, when non-empty, adds MODEL_FILE_SHA256: one "<digest> <path>" line
// per pinned file, digest first so a path with spaces survives the shell read.
// It is emitted only for resolvable entries, in files order, so the env is
// deterministic and the command's per-file gates see only declared digests.
func multiFileInitEnvVars(source, cacheDir string, files []string, digests map[string]inferencev1alpha1.SHA256Digest) []corev1.EnvVar {
	normalized := resolveHFSourceURL(source)
	envs := []corev1.EnvVar{
		{Name: "MODEL_SOURCE", Value: normalized},
		{Name: "CACHE_DIR", Value: cacheDir},
		{Name: "MODEL_FILES", Value: strings.Join(files, "\n")},
	}
	if len(digests) > 0 {
		var b strings.Builder
		for _, f := range files {
			d, ok := digests[f]
			if !ok {
				continue
			}
			b.WriteString(strings.ToLower(string(d)))
			b.WriteString(" ")
			b.WriteString(f)
			b.WriteString("\n")
		}
		if b.Len() > 0 {
			envs = append(envs, corev1.EnvVar{Name: "MODEL_FILE_SHA256", Value: strings.TrimSuffix(b.String(), "\n")})
			envs = append(envs, corev1.EnvVar{Name: "MODEL_DIGEST_FIELD", Value: "spec.fileSha256"})
		}
	}
	if isS3Source(source) {
		bucket, key, err := parseS3Source(source)
		if err == nil {
			envs = append(envs, corev1.EnvVar{Name: "S3_BUCKET", Value: bucket}, corev1.EnvVar{Name: "S3_PREFIX", Value: key})
		}
	}
	return envs
}

// stagesConcurrently reports whether a Model's files go through the worker
// pool. At 1 or unset they stage serially, from the unchanged serial command.
func stagesConcurrently(model *inferencev1alpha1.Model) bool {
	return model.Spec.DownloadConcurrency > 1
}

// downloadConcurrencyEnv sizes the worker pool and its byte cap. It is set
// only with the concurrent command, so a serial downloader's env is unchanged
// too. Admission's pattern makes every admitted cap parse to a positive size.
func downloadConcurrencyEnv(model *inferencev1alpha1.Model) []corev1.EnvVar {
	if !stagesConcurrently(model) {
		return nil
	}
	env := []corev1.EnvVar{{Name: "MODEL_DOWNLOAD_CONCURRENCY", Value: strconv.Itoa(int(model.Spec.DownloadConcurrency))}}
	if limit := model.Spec.DownloadMaxInFlightSize; limit != "" {
		if q, err := resource.ParseQuantity(limit); err == nil && q.Value() > 0 {
			env = append(env, corev1.EnvVar{Name: "MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES", Value: strconv.FormatInt(q.Value(), 10)})
		}
	}
	return env
}

// serialMultiFileLoop runs perFile inline for each entry head reads: the loop
// every Model that leaves spec.downloadConcurrency unset keeps.
func serialMultiFileLoop(head, perFile string) string {
	return head + `[ -n "$rel" ] || continue; ` + perFile + `done`
}

// concurrentMultiFileLoop runs perFile as llmkube_stage_file in the worker pool
// of multiFilePoolFns, dispatching one worker per entry list and read give it.
// probe prints the origin's Content-Length for $rel; the pool sizes a file
// with it only under a byte cap. An IfNotPresent present
// file is sized from disk without a request when its size record vouches for
// it, since it is then kept as it is; otherwise it may be replaced in full, so
// it counts the whole cap. OnChange probes every file: the worker does too, and
// a changed file is replaced at the origin's size.
func concurrentMultiFileLoop(perFile, probe, start, refreshPolicy, list, read string) string {
	present := `if [ -f "$_llmkube_dest" ]; then _llmkube_l=$(stat -c %s "$_llmkube_dest" 2>/dev/null) && [ "$(cat "$_llmkube_dest.llmkube-size" 2>/dev/null)" = "$_llmkube_l" ] && { echo "$_llmkube_l"; return 0; }; echo "$_llmkube_cap"; return 0; fi; `
	if refreshPolicy == RefreshPolicyOnChange {
		present = ""
	}
	return `llmkube_file_size() { _llmkube_dest="$CACHE_DIR/$rel"; ` + present +
		`_llmkube_s=$(` + probe + ` 2>/dev/null) || _llmkube_s=; echo "$_llmkube_s"; }; ` +
		`llmkube_stage_file() { ` + perFile + `}; ` +
		list + `{ ` + start + `while ` + read + `; do ` +
		`[ -n "$rel" ] || continue; llmkube_pool_dispatch || break; done; llmkube_pool_join; }`
}

// buildMultiFileInitCommand returns a shell command that downloads each file
// listed in $MODEL_FILES from the normalized $MODEL_SOURCE. For cached storage
// (useCache=true), it creates $CACHE_DIR first. For emptyDir (useCache=false),
// it creates /models. The command uses env vars only, never embedding user
// values directly in the script. When isS3 is true, the curl command is signed
// with --aws-sigv4 and uses ${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_PREFIX}/$rel
// as the per-file URL (S3_PREFIX may be empty for bare-bucket sources).
//
// The HTTP branches resume per file with the same content-keyed partial as the
// single-file path (resumePrologue, validatorDeriveAndSweep), so they cannot
// sweep every *.tmp up front. They sweep after the loop instead: a completed
// loop has published every listed file, so any *.tmp left is debris (#1435),
// including the partial of a file since dropped from the manifest. A failed
// loop keeps its partial for the next attempt. The loop body assigns
// MODEL_PATH and MODEL_SOURCE per file for those helpers; the loop runs in a
// pipeline subshell, so the assignments do not leak.
//
// concurrent runs the per-file body in the worker pool of multiFilePoolFns
// instead of inline (spec.downloadConcurrency above 1). Off, the command keeps
// the serial per-file loop body unchanged, so what the field adds is the pool;
// the downloader helper both share is not part of that difference.
func buildMultiFileInitCommand(useCache, isS3, isHFAuth, withSHA256, concurrent bool, refreshPolicy string) string {
	return multiFileInitCommand(useCache, isS3, isHFAuth, withSHA256, concurrent, refreshPolicy, false)
}

func multiFileInitCommand(useCache, isS3, isHFAuth, withSHA256, concurrent bool, refreshPolicy string, mixed bool) string {
	// See cacheStagingPrologue: a serving pod on FUSE only reads a warm
	// cache, and llmkube_prepare_download refuses its transfers.
	prefix := cacheStagingPrologue(cacheLockRemedy(false)) +
		`llmkube_prepare_download() { llmkube_stage_allowed "$rel" || return 1; mkdir -p "$(dirname "$dest")"; }; `
	sweep := `if ! llmkube_fuse_reader; then find "$CACHE_DIR" -name '*.tmp' -delete; fi`
	if !useCache {
		prefix = `mkdir -p /models && llmkube_prepare_download() { mkdir -p "$(dirname "$dest")"; }; `
		sweep = `find /models -name '*.tmp' -delete`
	}
	// Every branch transfers per file, so the heartbeat helper rides the prefix
	// once rather than being concatenated at each call site.
	httpURL := `url="${SOURCE%/}/$rel"; `
	s3URL := `key="${S3_PREFIX:+${S3_PREFIX}/}$rel"; url="${AWS_ENDPOINT_URL}/${S3_BUCKET}/${key}"; `
	headLength := ` -fsSL -I "$url" -o /dev/null -w '%header{content-length}'`
	// list and read feed the loop its files. A mixed set reads $MODEL_DOWNLOADS,
	// each line a file's destination, URL and auth; it takes the HTTP branches,
	// since stagingDownloadConfig builds it with per-file auth, never isS3.
	list, read := `printf '%s\n' "$MODEL_FILES" | `, `IFS= read -r rel`
	sourceAssign := httpURL
	authPrefix := hfAuthPrefix(isHFAuth)
	if mixed && !isS3 {
		list, read = `printf '%s\n' "$MODEL_DOWNLOADS" | `, `IFS="$(printf '\t')" read -r rel url auth`
		sourceAssign = `case "$auth" in s3) url="${AWS_ENDPOINT_URL%/}/${url#s3://}";; esac; `
		// Auth is selected per destination in Go, never from a Secret-provided URL.
		authPrefix = s3AuthFn + `hf_curl() { case "$auth" in s3) s3_curl "$@";; hf) ` + hfAuthBody + `;; *) curl "$@";; esac; } && `
	}
	loop := func(perFile string) string { return serialMultiFileLoop(list+`while `+read+`; do `, perFile) }
	deriveAndSweep, skip := validatorDeriveAndSweep(), "continue"
	if concurrent {
		prefix = downloadProgressLabeledFn + multiFilePoolFns + prefix
		// Workers share the destination directory; see validatorDeriveAndSweepOwn.
		deriveAndSweep = validatorDeriveAndSweepOwn()
		// A worker is a function call, so it skips a file with return.
		skip = "return 0"
		// A serving pod on FUSE only checks a warm cache, so it stages nothing
		// and announces no pool.
		start := `llmkube_pool_start; `
		if useCache {
			start = `if llmkube_fuse_reader; then llmkube_pool_start quiet; else llmkube_pool_start; fi; `
		}
		// A mixed set's dispatcher has the file's URL and auth from its line, so
		// the probe goes where the worker's transfer will.
		url, curl := sourceAssign, curlCmd(isHFAuth)
		if isS3 {
			url, curl = s3URL, `s3_curl`
		}
		// The probe is bounded: the dispatcher starts nothing while it waits, and
		// a size it cannot learn counts as the whole cap. 30s is what every
		// shipped pod gets; MODEL_SIZE_PROBE_TIMEOUT lets a test drive the
		// give-up branch without waiting the default out, as PROGRESS_INTERVAL
		// does for the heartbeat.
		probe := url + curl + ` --connect-timeout 10 --max-time ${MODEL_SIZE_PROBE_TIMEOUT:-30}` + headLength
		loop = func(perFile string) string {
			return concurrentMultiFileLoop(perFile, probe, start, refreshPolicy, list, read)
		}
	} else {
		prefix = downloadProgressFn + prefix
	}
	if isS3 {
		prefix = s3AuthFn + prefix
	}

	normalizeFn := `normalize_hf_source() { case "$1" in hf://*) src="${1#hf://}"; rev="${src#*@}"; if [ "$rev" != "$src" ]; then echo "https://huggingface.co/${src%%@*}/resolve/$rev/"; else echo "https://huggingface.co/$src/resolve/main/"; fi ;; *) echo "$1" ;; esac; }` + " && "

	// Per-file verify gates (#1978) are omitted when withSHA256 is false.
	fns := atomicWriteFn
	pre := ""
	digestAssign := ""
	markerGuard := ""
	sizeHit := ""
	keepCachedTail := `elif [ -f "$dest" ] && llmkube_cached_size_matches; then echo "Revalidation unreachable for $rel; kept cached copy"; ` +
		`else echo "ERROR: model artifact $rel could not be validated or downloaded"; exit 1; fi; `
	if withSHA256 {
		fns = sha256VerifyFnsFor(concurrent) + sha256MultiFileFns
		pre = `llmkube_precheck_file_sha256 || exit 1; `
		digestAssign = `MODEL_SHA256=$(llmkube_file_digest "$rel"); `
		markerGuard = `if [ -n "${MODEL_SHA256:-}" ] && llmkube_marker_hit_sha256 "$dest"; then if llmkube_accept_file "$dest"; then echo "the origin served bytes for $rel that do not match the pinned spec.fileSha256; kept the pinned cached copy; fix the upload, then delete $dest.$MODEL_SHA256.sha256-rejected to retry"; ` + skip + `; else echo "ERROR: spec.fileSha256 mismatch for $rel; the origin served bytes that do not match the pinned digest; fix the Model or the upload, then delete $dest.$MODEL_SHA256.sha256-rejected to retry" >&2; exit 1; fi; fi; `
		sizeHit = ` && llmkube_accept_file "$dest"`
		// The unreachable-origin fallback is part of the per-file gate: keep a
		// cached copy only if it still passes the gate (stamp hit or a local
		// hash match), otherwise fail the init. Mirrors remoteRevalidateScript's
		// keepCached, so an Offline restart cannot serve bytes that fail the
		// pin. An unpinned file is kept unless its size is known to be wrong.
		keepCachedTail = `elif [ -f "$dest" ] && { if [ -n "${MODEL_SHA256:-}" ]; then llmkube_accept_file "$dest"; else llmkube_cached_size_matches; fi; }; then if llmkube_marker_hit_sha256 "$dest"; then echo "Model artifact $rel: the origin served bytes that do not match the pinned spec.fileSha256; kept the pinned cached copy"; else echo "Revalidation unreachable for $rel; kept cached copy"; fi; ` +
			`else echo "ERROR: model artifact $rel missing and revalidation failed"; exit 1; fi; `
	}
	publishFile := func(partial string) string {
		publish := `mv "` + partial + `" "$dest"`
		if withSHA256 {
			publish = `llmkube_publish_file "` + partial + `" "$dest"`
		}
		// Object-backed filesystems may implement rename as copy/delete. Check
		// the published file too, before a prefetch Job can report success.
		return `{ published_size=$(stat -c %s "` + partial + `") && ` + publish + ` && ` +
			`{ [ "$(stat -c %s "$dest")" = "$published_size" ] || { ` +
			`rm -f "$dest" "$dest.sha256" "$dest.llmkube-size"; echo "ERROR: published artifact $rel has the wrong size" >&2; false; }; } && ` +
			`{ llmkube_atomic_write "$dest.llmkube-size" "$published_size" || echo "WARNING: could not record staged size for $rel" >&2; }; }`
	}
	// A mutable origin's size only proves staleness, not local corruption.
	// Preserve legacy caches without probing the origin. Backfill their local
	// baseline under IfNotPresent, except from a serving pod on FUSE, which
	// must not write there. The prefetch stager is the pod that may write a
	// FUSE cache, so it backfills one staged before size records existed;
	// otherwise that cache would warn on every start (#2255).
	backfill := ""
	if refreshPolicy != RefreshPolicyOnChange {
		writer := `if [ "${cache_fs:-}" != ` + fuseSuperMagic + ` ]; then `
		if useCache {
			writer = `if ! llmkube_fuse_reader; then `
		}
		backfill = writer + `llmkube_atomic_write "$dest.llmkube-size" "$_llmkube_local_size" || echo "WARNING: could not record cached size for $rel" >&2; fi; `
	}
	sizeCheck := `llmkube_cached_size_matches() { ` +
		`_llmkube_local_size=$(stat -c %s "$dest" 2>/dev/null) || return 1; ` +
		`if [ -f "$dest.llmkube-size" ]; then _llmkube_size=$(cat "$dest.llmkube-size" 2>/dev/null); ` +
		`case "$_llmkube_size" in ''|*[!0-9]*) ;; *) [ "$_llmkube_local_size" = "$_llmkube_size" ]; return $?;; esac; fi; ` +
		`echo "WARNING: no valid size record for $rel; keeping cached copy without size validation" >&2; ` +
		backfill + `return 0; }; `
	prefix += sizeCheck
	accept := `llmkube_cached_size_matches`
	if withSHA256 {
		accept = `{ if [ -n "${MODEL_SHA256:-}" ]; then llmkube_accept_file "$dest"; else llmkube_cached_size_matches; fi; }`
	}
	downloadOrCached := func(download, cachedEcho string) string {
		return `if [ -f "$dest" ] && ` + accept + `; then ` + cachedEcho + `; else ` + download + `fi; `
	}
	// An OnChange serving pod on FUSE that cannot keep the file as it is has
	// nothing to fall back to: it keeps a cached copy that passes the local
	// checks and says why (the origin changed, or did not answer), or refuses.
	// Without this it ran into llmkube_prepare_download's refusal and then
	// logged the kept copy as an unreachable revalidation (#2255).
	onChangeRefresh := `if `
	if useCache {
		onChangeRefresh = `if llmkube_fuse_reader; then if [ -f "$dest" ] && ` + accept + `; then ` + fuseKeptCachedEcho(`$rel`) +
			`else llmkube_stage_allowed "$rel"; exit 1; fi; elif `
	}

	if isS3 {
		if refreshPolicy == RefreshPolicyOnChange {
			body := normalizeFn +
				`SOURCE="$(normalize_hf_source "$MODEL_SOURCE")" && ` + loop(
				`dest="$CACHE_DIR/$rel"; `+
					digestAssign+markerGuard+
					s3URL+
					`remote_size=$(s3_curl`+headLength+` 2>/dev/null) || remote_size=; `+
					`if [ -f "$dest" ] && [ "$(stat -c %s "$dest" 2>/dev/null || echo 0)" = "$remote_size" ] && [ "$remote_size" != "0" ]`+sizeHit+`; then `+
					`echo "Model artifact $rel revalidated (unchanged, skipped download)"; `+
					`else `+
					onChangeRefresh+`llmkube_prepare_download && download_with_progress "$dest.tmp" "" s3_curl -f -L -o "$dest.tmp" "$url" --no-progress-meter && `+publishFile("$dest.tmp")+`; then `+
					`echo "Model artifact $rel revalidated (downloaded)"; `+
					keepCachedTail+
					`fi; `)
			return fns + pre + prefix + sweep + " && " + body
		}

		download := `llmkube_prepare_download || exit 1; echo "Downloading model artifact $rel..."; ` +
			`download_with_progress "$dest.tmp" "" s3_curl -f -L -o "$dest.tmp" "$url" --no-progress-meter && ` + publishFile("$dest.tmp") + ` || { echo "ERROR: failed to download $rel"; exit 1; }; `
		body := normalizeFn +
			`SOURCE="$(normalize_hf_source "$MODEL_SOURCE")" && ` + loop(
			`dest="$CACHE_DIR/$rel"; `+
				digestAssign+markerGuard+
				s3URL+
				downloadOrCached(download, `echo "Model artifact $rel already cached, skipping download"`))
		return fns + pre + prefix + sweep + " && " + body
	}

	if refreshPolicy == RefreshPolicyOnChange {
		body := normalizeFn + authPrefix +
			`SOURCE="$(normalize_hf_source "$MODEL_SOURCE")" && ` + loop(
			`dest="$CACHE_DIR/$rel"; `+
				digestAssign+markerGuard+
				sourceAssign+
				`MODEL_PATH="$dest"; MODEL_SOURCE="$url"; `+
				`remote_head=$(`+curlCmd(isHFAuth)+` -fsSL -I "$url" -o /dev/null -w `+headProbeFormat+` 2>/dev/null) || remote_head='CLET'; `+
				splitHeadProbe+
				`remote_size=${remote_validator#CL}; remote_size=${remote_size%%ET*}; `+
				`if [ -f "$dest" ] && [ "$(stat -c %s "$dest" 2>/dev/null || echo 0)" = "$remote_size" ] && [ "$remote_size" != "0" ]`+sizeHit+`; then `+
				`echo "Model artifact $rel revalidated (unchanged, skipped download)"; `+
				`else `+
				onChangeRefresh+`llmkube_prepare_download && { `+deriveAndSweep+
				`download_with_progress "$MODEL_PARTIAL" "$remote_size" `+curlCmd(isHFAuth)+` -fsSL -C - -o "$MODEL_PARTIAL" "$url" --no-progress-meter && `+partialSizeGuard+publishFile("$MODEL_PARTIAL")+`; }; then `+
				`echo "Model artifact $rel revalidated (downloaded)"; `+
				keepCachedTail+
				`fi; `)
		return fns + pre + prefix + body + " && " + sweep
	}

	download := `llmkube_prepare_download || exit 1; echo "Downloading model artifact $rel..."; ` +
		`MODEL_PATH="$dest"; MODEL_SOURCE="$url"; ` + resumeProbe(isHFAuth) + deriveAndSweep +
		`download_with_progress "$MODEL_PARTIAL" "$remote_size" ` + curlCmd(isHFAuth) + ` -f -L -C - -o "$MODEL_PARTIAL" "$url" --no-progress-meter && ` + partialSizeGuard + publishFile("$MODEL_PARTIAL") + ` || { echo "ERROR: failed to download $rel"; exit 1; }; `
	body := normalizeFn + authPrefix +
		`SOURCE="$(normalize_hf_source "$MODEL_SOURCE")" && ` + loop(
		`dest="$CACHE_DIR/$rel"; `+
			digestAssign+markerGuard+
			sourceAssign+
			downloadOrCached(download, `echo "Model artifact $rel already cached, skipping download"`))
	return fns + pre + prefix + body + " && " + sweep
}

type modelStorageConfig struct {
	modelPath      string
	stagedDir      string // staged model directory for multi-file staging; empty for single-file/GGUF
	initContainers []corev1.Container
	volumes        []corev1.Volume
	volumeMounts   []corev1.VolumeMount
	// readsPrefetchedCache marks a pod that mounts a prefetched cache
	// read-only (buildPrefetchedStorageConfig): it gets the prefetch Job's
	// group (withPrefetchGroup, #2450).
	readsPrefetchedCache bool
}

// applyInitContainerDiagnostics makes every generated init container report its
// own fatal error, mirroring what #1425 did for the runtime container.
//
// On a fresh deploy the downloader is the container most likely to fail (bad
// credentials, a 404, a full disk, eviction for exceeding an emptyDir
// sizeLimit) and it wrote nothing to the termination message, so the failure
// surfaced only as a non-zero exit code. FallbackToLogsOnError makes the log
// tail the termination message on failure.
//
// Applying it to every container the operator generates also removes the
// asymmetry that forced normalizeContainers to strip the field: when the
// operator sets it everywhere, desired and live agree and there is nothing to
// normalise away.
func applyInitContainerDiagnostics(containers []corev1.Container) {
	for i := range containers {
		containers[i].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	}
}

// The fail-closed messages a downloader container prints and exits on. Go mode
// carries the same text in its plan, so every copy lives here: a caller
// building a shell command quotes it, and so does the ModeFail plan.
const (
	msgSourceNotAllowed = "ERROR: SourceNotAllowed - the model's local/hostPath source is not within the operator's --allowed-host-path-roots (GHSA-jw3m-8q7m-f35r)."
	msgInvalidOCISource = "ERROR: InvalidOCISource - the model source is not a valid oci://registry/repo reference."
	msgInvalidFileSet   = "ERROR: InvalidFileSet - model spec.files/spec.mmproj configuration is invalid. Check file paths, directory escapes, and glob patterns."
	// msgStagedFilesNotCurrent takes the Model name twice: the shell passes it as
	// MODEL_NAME, never interpolated into the script, and Go mode formats it.
	msgStagedFilesNotCurrent = "ERROR: StagedFilesNotCurrent - Model %s has no spec.files glob expansion recorded for its current generation. " +
		"The controller expands globs from the source repository listing; run kubectl describe model %s to see the cause."
)

// buildModelStorageConfig renders a storage config for the generated shell
// downloader. It takes no downloader mode: buildStorageConfig calls it for shell
// mode, and the storage tests call it directly, so a shell pod cannot depend on
// the flag.
//
//nolint:unparam // initContainerUser stays in the signature: this is the shell entry point the storage tests pass every flag to, not a wrapper this change may reshape.
func buildModelStorageConfig(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, namespace string, useCache bool, cacheMode string, caCertConfigMap string, initContainerImage string, defaultFSGroup int64, prep string, initContainerUser int64, allowedHostPathRoots []string, hfEndpoint string) (cfg modelStorageConfig) {
	// Stamp crash diagnostics on whatever the branches below return. Done
	// once here rather than at each construction site so a future storage
	// path cannot be added without it (#1437).
	defer func() { applyInitContainerDiagnostics(cfg.initContainers) }()
	// Host-path allowlist gate (GHSA-jw3m-8q7m-f35r), belt-and-suspenders to
	// the upfront check in the InferenceService reconcile: a local source
	// outside the allowed roots must never yield a HostPathVolumeSource, even
	// if a future caller forgets the reconcile-time validation. Fail loudly
	// with an init container that exits instead of silently serving nothing.
	if err := validateLocalSourceAllowed(model.Spec.Source, allowedHostPathRoots); err != nil {
		return disallowedLocalSourceStorageConfig(initContainerImage)
	}
	// Source validation belongs at the download boundary: runtime arg builders
	// also resolve staged paths without needing the original download source.
	if hasMultiFileStaging(model) {
		if err := validateExplicitFileSources(model); err != nil {
			return invalidFileSetStorageConfig(initContainerImage)
		}
	}
	if isPVCSource(model.Spec.Source) {
		return buildPVCStorageConfig(model, isvc, initContainerImage)
	}
	// OCI sources are pre-staged and read-only too, but delivered by a
	// Kubernetes ImageVolume rather than a user PVC (#1379). Dispatched here,
	// before the cache paths, so an oci:// model never gets a downloader init
	// container or a cache PVC.
	if isOCISource(model.Spec.Source) {
		return buildOCIStorageConfig(model, initContainerImage)
	}
	if useCache {
		return buildCachedStorageConfig(model, isvc, cache, cacheMode, caCertConfigMap, initContainerImage, defaultFSGroup, prep, initContainerUser, hfEndpoint)
	}
	return buildEmptyDirStorageConfig(model, isvc, cache, namespace, caCertConfigMap, initContainerImage, hfEndpoint)
}

// disallowedLocalSourceStorageConfig returns a storage config whose init
// container immediately exits with a clear error, and which mounts no volumes
// beyond an ephemeral emptyDir. Used when the model's local source fails the
// host-path allowlist (GHSA-jw3m-8q7m-f35r) so that no HostPathVolumeSource is
// ever emitted for a disallowed source.
func disallowedLocalSourceStorageConfig(initImage string) modelStorageConfig {
	return modelStorageConfig{
		modelPath: "/models/model.gguf",
		initContainers: []corev1.Container{
			{
				Name:  "model-downloader",
				Image: initImage,
				Command: []string{"sh", "-c",
					`echo "` + msgSourceNotAllowed + `"; exit 1`},
			},
		},
		volumes: []corev1.Volume{
			{Name: "model-storage", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
		volumeMounts: []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models", ReadOnly: true}},
	}
}

// buildPVCStorageConfig mounts the user's PVC directly as a read-only volume.
// The model is already staged, so no download runs; but when the Model sets
// spec.sha256 an init container hashes the mounted file once and fails the pod
// on a mismatch (#1979).
//
// The mount is read-only, so the verify step cannot write a <file>.sha256
// stamp beside the artifact. It therefore re-hashes on every pod start rather
// than recording a stamp: writing a sidecar would require mounting the user's
// PVC read-write (a posture change that also fails on ReadOnlyMany storage),
// and a stamp in a per-pod emptyDir would not survive the next pod anyway.
func buildPVCStorageConfig(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, initContainerImage string) modelStorageConfig {
	claimName, modelFilePath, _ := parsePVCSource(model.Spec.Source)

	modelPath := fmt.Sprintf("/model-source/%s", modelFilePath)

	var initContainers []corev1.Container
	if model.Spec.SHA256 != "" {
		initContainers = []corev1.Container{{
			Name:    "model-downloader",
			Image:   initContainerImage,
			Command: []string{"sh", "-c", buildPVCVerifyCommand()},
			Env: []corev1.EnvVar{
				{Name: "MODEL_PATH", Value: modelPath},
				{Name: "MODEL_SHA256", Value: strings.ToLower(model.Spec.SHA256)},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "model-source", MountPath: "/model-source", ReadOnly: true},
			},
			SecurityContext: initContainerSecurityContext(isvc),
		}}
	}

	return modelStorageConfig{
		modelPath:      modelPath,
		initContainers: initContainers,
		volumes: []corev1.Volume{
			{
				Name: "model-source",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: claimName,
						ReadOnly:  true,
					},
				},
			},
		},
		volumeMounts: []corev1.VolumeMount{
			{Name: "model-source", MountPath: "/model-source", ReadOnly: true},
		},
	}
}

// buildPVCVerifyCommand is the verify-only command for a pre-staged pvc://
// artifact. It reuses llmkube_sha256_hash but deliberately does not call
// llmkube_check_sha256, which would try to stamp the read-only mount. A
// mismatch fails the init container; there is no marker, because the bytes
// live on the user's PVC and a retry is a new pod, not a re-download.
func buildPVCVerifyCommand() string {
	return sha256HashFns +
		`llmkube_precheck_sha256 || exit 1; ` +
		`if [ ! -e "$MODEL_PATH" ]; then echo "ERROR: the pvc:// path $MODEL_PATH does not exist on the mounted volume" >&2; exit 1; fi; ` +
		`if [ -d "$MODEL_PATH" ]; then echo "ERROR: the pvc:// path $MODEL_PATH is a directory, not a file" >&2; exit 1; fi; ` +
		`if [ ! -r "$MODEL_PATH" ]; then echo "ERROR: the pvc:// file $MODEL_PATH is not readable by the init container user (uid 101 with the default image); check its mode and ownership on the share" >&2; exit 1; fi; ` +
		`actual=$(llmkube_sha256_hash "$MODEL_PATH") || exit 1; ` +
		`if [ "$actual" != "$MODEL_SHA256" ]; then echo "ERROR: SHA256 mismatch for the pre-staged $MODEL_PATH: expected $MODEL_SHA256, computed $actual" >&2; exit 1; fi; ` +
		`echo "Model verified against spec.sha256"`
}

// buildOCIStorageConfig mounts a model delivered as an OCI image through a
// Kubernetes ImageVolume (#1379). The artifact is mounted read-only at
// /model-source, the same contract buildPVCStorageConfig uses, so the serving
// container, its args, and servedModelPath need no source-specific knowledge.
//
// No init container and no cache PVC: the kubelet and the node runtime pull and
// mount the artifact, so there is nothing to download and no claim to
// provision. The reference is user-pinned (digest recommended, see
// parseOCISource); pull credentials come from the pod's image pull secrets
// (InferenceService.spec.imagePullSecrets), unchanged.
//
// Cluster requirement: ImageVolume is GA in Kubernetes 1.36 and needs
// containerd >= 2.1.0 or CRI-O >= 1.31 on the serving node. The Model
// reconciler refuses a control plane below that floor with a clear condition
// (ociSourceSupported); a node whose runtime cannot serve the volume fails the
// pod, which surfaces through the InferenceService status.
func buildOCIStorageConfig(model *inferencev1alpha1.Model, initContainerImage string) modelStorageConfig {
	ref, primary, failure := ociArtifact(model)
	if failure != "" {
		return ociFailureStorageConfig(failure, initContainerImage)
	}

	modelPath := fmt.Sprintf("/model-source/%s", primary)
	return modelStorageConfig{
		modelPath: modelPath,
		volumes: []corev1.Volume{
			{
				Name: "model-source",
				VolumeSource: corev1.VolumeSource{
					Image: &corev1.ImageVolumeSource{
						// IfNotPresent: the reference is expected to be an
						// immutable tag or digest, so re-pulling on every pod
						// start buys nothing and costs a registry round trip.
						Reference:  ref,
						PullPolicy: corev1.PullIfNotPresent,
					},
				},
			},
		},
		volumeMounts: []corev1.VolumeMount{
			{Name: "model-source", MountPath: "/model-source", ReadOnly: true},
		},
	}
}

// ociPrimaryFile returns the path of the model's primary file inside the
// mounted OCI artifact tree. Multi-file staging names it through spec.files /
// spec.mmproj; a single-file model falls back to the canonical basename. Both
// the storage config and the Model reconciler use this so Status.Path and the
// serving pod's model path agree.
//
// A glob in spec.files cannot be expanded for an OCI source: the artifact
// provides no file listing, so ResolveFileSet rejects it with a clear error
// and the Model fails loudly rather than serving a wrong path.
func ociPrimaryFile(model *inferencev1alpha1.Model) (string, error) {
	plan, err := modelStagingPlan(model)
	if err != nil {
		return "", err
	}
	if plan != nil && plan.Primary != "" {
		return plan.Primary, nil
	}
	return canonicalModelBasename(model), nil
}

// ociArtifact resolves an oci:// source into the image reference to mount and
// the path of the primary file inside the mounted tree, or the fail-closed
// message when the source cannot be served. Both failure conditions live here so
// the shell and Go storage builders cannot disagree about which one fires.
//
// The primary path comes from multi-file staging's spec.files / spec.mmproj
// (the artifact already carries every file, so nothing is fetched per file); a
// single-file model falls back to the canonical basename. A glob in spec.files
// cannot be expanded against an OCI artifact, which provides no file listing, so
// ociPrimaryFile reports the file set and the pod fails loudly instead of
// serving a wrong path.
func ociArtifact(model *inferencev1alpha1.Model) (ref, primary, failure string) {
	ref, err := parseOCISource(model.Spec.Source)
	if err != nil {
		return "", "", msgInvalidOCISource
	}
	primary, err = ociPrimaryFile(model)
	if err != nil {
		return "", "", msgInvalidFileSet
	}
	return ref, primary, ""
}

// ociFailureStorageConfig returns a storage config whose init container exits
// with message. parseOCISource is enforced by the Model reconciler, so reaching
// here means a malformed reference or file set slipped through (a stale spec);
// failing loudly beats mounting an empty volume and serving nothing.
//
// The message is deliberately static rather than interpolating the parse error:
// the error carries user-controlled source text, and this command is rendered
// into a shell, so interpolating it would be a command-injection surface. The
// reconciler already records the specific error in the Model's condition.
func ociFailureStorageConfig(message, initImage string) modelStorageConfig {
	return modelStorageConfig{
		modelPath: "/model-source/model.gguf",
		initContainers: []corev1.Container{
			{
				Name:  "model-downloader",
				Image: initImage,
				Command: []string{"sh", "-c",
					`echo "` + message + `"; exit 1`},
			},
		},
		volumes: []corev1.Volume{
			{Name: "model-source", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
		volumeMounts: []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source", ReadOnly: true}},
	}
}

// invalidFileSetStorageConfig returns a storage config whose init container
// exits with the InvalidFileSet message.
func invalidFileSetStorageConfig(initImage string) modelStorageConfig {
	return modelStorageConfig{
		modelPath: "/model-source/model.gguf",
		initContainers: []corev1.Container{
			invalidFileSetInitContainer(initImage),
		},
		volumes: []corev1.Volume{
			{Name: "model-source", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
		volumeMounts: []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source", ReadOnly: true}},
	}
}

func buildCachedStorageConfig(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, cacheMode string, caCertConfigMap string, initContainerImage string, defaultFSGroup int64, prep string, initContainerUser int64, hfEndpoint string) modelStorageConfig {
	cacheDir := fmt.Sprintf("/models/%s", effectiveModelCacheKey(model))

	// Resolve the fsGroup that the CSI will actually apply to the volume.
	// When the InferenceService sets its own FSGroup, that wins over the
	// operator default (see inferPodSecurityContext in deployment_builder.go);
	// chown'ing to the wrong GID would leave the downloader unable to write.
	// A value <= 0 means the operator disabled fsGroup (e.g. OpenShift), so
	// the prep must chown to the downloader's own UID instead (prepOwner).
	resolvedFSGroup := resolvedCacheFSGroup(isvc, defaultFSGroup)
	prepOwner := downloaderUID(isvc, initContainerUser)

	// Multi-file staging branch: when spec.files or spec.mmproj are set, use
	// the staging plan to download all artifacts. Returns early.
	plan, err := modelStagingPlan(model)
	if err != nil {
		return modelStorageConfig{
			modelPath: stagedCachePath(cacheDir, "model.gguf"),
			initContainers: []corev1.Container{
				modelStagingErrorInitContainer(err, model, initContainerImage),
			},
			volumes: []corev1.Volume{
				{
					Name: "model-cache",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: cache.pvcName(cacheMode),
							ReadOnly:  false,
						},
					},
				},
			},
			volumeMounts: []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models", ReadOnly: true}},
		}
	}
	if plan != nil {
		modelPath := stagedCachePath(cacheDir, plan.Primary)
		base := stagingRepoBase(model.Spec.Source, hfEndpoint)
		cmd, env := stagingDownloadConfig(model, plan, base, cacheDir, hfEndpoint, true)
		// Explicit Env wins over EnvFrom, so source credentials cannot enable
		// the prefetch-only FUSE bypass in a serving pod.
		env = append(env, corev1.EnvVar{Name: "LLMKUBE_PREFETCH_STAGER", Value: "false"})

		initVolumeMounts := []corev1.VolumeMount{
			{Name: "model-cache", MountPath: "/models"},
		}
		volumes := []corev1.Volume{
			{
				Name: "model-cache",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: cache.pvcName(cacheMode),
						ReadOnly:  false,
					},
				},
			},
		}

		addCACertVolume(&volumes, &initVolumeMounts, &cmd, caCertConfigMap)

		initContainers := []corev1.Container{}
		if cachePrepIncluded(prep) {
			initContainers = append(initContainers, cachePrepInitContainer(initContainerImage, resolvedFSGroup, prepOwner))
		}
		initContainers = append(initContainers, corev1.Container{
			Name:            "model-downloader",
			Image:           initContainerImage,
			Command:         []string{"sh", "-c", cmd},
			Env:             env,
			EnvFrom:         modelEnvFrom(model),
			VolumeMounts:    initVolumeMounts,
			SecurityContext: initContainerSecurityContext(isvc),
		})

		return modelStorageConfig{
			modelPath:      modelPath,
			stagedDir:      cacheDir,
			initContainers: initContainers,
			volumes:        volumes,
			volumeMounts:   []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models", ReadOnly: true}},
		}
	}

	basename := singleFileStagedBasename(model)
	modelPath := fmt.Sprintf("%s/%s", cacheDir, basename)

	initVolumeMounts := []corev1.VolumeMount{
		{Name: "model-cache", MountPath: "/models"},
	}

	volumes := []corev1.Volume{
		{
			Name: "model-cache",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: cache.pvcName(cacheMode),
					ReadOnly:  false,
				},
			},
		},
	}

	if isLocalModelSource(model.Spec.Source) {
		localPath := getLocalPath(model.Spec.Source)
		volumes = append(volumes, corev1.Volume{
			Name: "host-model",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: localPath,
					Type: func() *corev1.HostPathType { t := corev1.HostPathFile; return &t }(),
				},
			},
		})
		initVolumeMounts = append(initVolumeMounts, corev1.VolumeMount{
			Name:      "host-model",
			MountPath: "/host-model/model.gguf",
			ReadOnly:  true,
		})
	}

	cmd := buildModelInitCommand(isLocalModelSource(model.Spec.Source), isS3Source(model.Spec.Source), true, isHFAuthSourceForEndpoint(model.Spec.Source, hfEndpoint), model.Spec.SHA256 != "", model.Spec.RefreshPolicy)
	env := modelInitEnvVars(model.Spec.Source, cacheDir, modelPath, model.Spec.SHA256)
	// As on the multi-file branch: explicit Env wins over EnvFrom, so source
	// credentials cannot enable the prefetch-only FUSE bypass in a serving pod.
	env = append(env, corev1.EnvVar{Name: "LLMKUBE_PREFETCH_STAGER", Value: "false"})
	addCACertVolume(&volumes, &initVolumeMounts, &cmd, caCertConfigMap)

	initContainers := []corev1.Container{}
	if cachePrepIncluded(prep) {
		initContainers = append(initContainers, cachePrepInitContainer(initContainerImage, resolvedFSGroup, prepOwner))
	}
	initContainers = append(initContainers, corev1.Container{
		Name:            "model-downloader",
		Image:           initContainerImage,
		Command:         []string{"sh", "-c", cmd},
		Env:             env,
		EnvFrom:         modelEnvFrom(model),
		VolumeMounts:    initVolumeMounts,
		SecurityContext: initContainerSecurityContext(isvc),
	})

	return modelStorageConfig{
		modelPath:      modelPath,
		initContainers: initContainers,
		volumes:        volumes,
		volumeMounts:   []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models", ReadOnly: true}},
	}
}

func buildEmptyDirStorageConfig(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, namespace string, caCertConfigMap string, initContainerImage string, hfEndpoint string) modelStorageConfig {
	// Multi-file staging branch for emptyDir storage.
	plan, err := modelStagingPlan(model)
	if err != nil {
		return modelStorageConfig{
			modelPath: fmt.Sprintf("/models/%s-%s/model.gguf", namespace, model.Name),
			initContainers: []corev1.Container{
				modelStagingErrorInitContainer(err, model, initContainerImage),
			},
			volumes: []corev1.Volume{
				{Name: "model-storage", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
			volumeMounts: []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models", ReadOnly: true}},
		}
	}
	if plan != nil {
		stagedDir := fmt.Sprintf("/models/%s-%s", namespace, model.Name)
		modelPath := fmt.Sprintf("%s/%s", stagedDir, plan.Primary)
		base := stagingRepoBase(model.Spec.Source, hfEndpoint)
		cmd, env := stagingDownloadConfig(model, plan, base, stagedDir, hfEndpoint, false)

		initVolumeMounts := []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models"}}
		volumes := []corev1.Volume{
			{
				Name: "model-storage",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: ephemeralCacheSizeLimit(isvc, cache),
				}},
			},
		}

		addCACertVolume(&volumes, &initVolumeMounts, &cmd, caCertConfigMap)

		return modelStorageConfig{
			modelPath: modelPath,
			stagedDir: stagedDir,
			initContainers: []corev1.Container{{
				Name:            "model-downloader",
				Image:           initContainerImage,
				Command:         []string{"sh", "-c", cmd},
				Env:             env,
				EnvFrom:         modelEnvFrom(model),
				VolumeMounts:    initVolumeMounts,
				SecurityContext: initContainerSecurityContext(isvc),
			}},
			volumes:      volumes,
			volumeMounts: []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models", ReadOnly: true}},
		}
	}

	modelFileName := fmt.Sprintf("%s-%s.gguf", namespace, model.Name)
	modelPath := fmt.Sprintf("/models/%s", modelFileName)

	initVolumeMounts := []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models"}}
	volumes := []corev1.Volume{
		{
			Name: "model-storage",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				SizeLimit: ephemeralCacheSizeLimit(isvc, cache),
			}},
		},
	}

	cmd := buildModelInitCommand(isLocalModelSource(model.Spec.Source), isS3Source(model.Spec.Source), false, isHFAuthSourceForEndpoint(model.Spec.Source, hfEndpoint), model.Spec.SHA256 != "", model.Spec.RefreshPolicy)
	env := modelInitEnvVars(model.Spec.Source, "", modelPath, model.Spec.SHA256)
	addCACertVolume(&volumes, &initVolumeMounts, &cmd, caCertConfigMap)

	return modelStorageConfig{
		modelPath: modelPath,
		initContainers: []corev1.Container{
			{
				Name:            "model-downloader",
				Image:           initContainerImage,
				Command:         []string{"sh", "-c", cmd},
				Env:             env,
				EnvFrom:         modelEnvFrom(model),
				VolumeMounts:    initVolumeMounts,
				SecurityContext: initContainerSecurityContext(isvc),
			},
		},
		volumes:      volumes,
		volumeMounts: []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models", ReadOnly: true}},
	}
}

// Namespacing applied to a draft model's pod resources when they would
// otherwise collide with the target model's. See mergeStorageConfigs.
const (
	draftResourcePrefix  = "draft-"
	draftMountPathPrefix = "/draft"
)

// pathRewrite records that everything under `from` in the draft's own view of
// its storage is reachable at `to` in the merged pod.
type pathRewrite struct {
	from string
	to   string
}

// rewritePath maps a path produced by a storage builder onto where it lands in
// the merged pod. The longest matching rewrite wins so a nested mount cannot be
// rewritten by its parent. An empty path (no staged directory) passes through.
func rewritePath(p string, rewrites []pathRewrite) string {
	if p == "" {
		return p
	}
	from, to := "", ""
	for _, rw := range rewrites {
		if p != rw.from && !strings.HasPrefix(p, rw.from+"/") {
			continue
		}
		if len(rw.from) > len(from) {
			from, to = rw.from, rw.to
		}
	}
	if from == "" {
		return p
	}
	return to + p[len(from):]
}

// uniqueName returns candidate, or candidate with the lowest numeric suffix
// that is not already taken.
func uniqueName(candidate string, taken map[string]struct{}) string {
	if _, dup := taken[candidate]; !dup {
		return candidate
	}
	for i := 2; ; i++ {
		next := fmt.Sprintf("%s-%d", candidate, i)
		if _, dup := taken[next]; !dup {
			return next
		}
	}
}

// hasEquivalentContainer reports whether existing already contains a container
// that differs from c only in its name.
func hasEquivalentContainer(existing []corev1.Container, c corev1.Container) bool {
	probe := c
	for _, e := range existing {
		probe.Name = e.Name
		if apiequality.Semantic.DeepEqual(e, probe) {
			return true
		}
	}
	return false
}

// mergeStorageConfigs folds a draft model's storage into the target model's so
// one pod can carry both sets of weights. It returns the merged pod-level
// config and the draft's own config REWRITTEN to describe where its weights
// actually land in that pod. Callers must read the draft's path from the
// second return value, never from the config they passed in.
//
// The draft shares the target's resources exactly where sharing is correct and
// gets its own namespace everywhere else:
//
//   - A volume is shared only when the target has one of the same name AND the
//     two VolumeSources are semantically identical. That is the design's
//     central case: both models on the same cache PVC resolve to one
//     "model-cache" volume, mounted once at /models, with the models already
//     separated by effectiveModelCacheKey subdirectories. Name-only dedup would
//     also collapse two DIFFERENT claims that both arrive as "model-source"
//     (every pvc:// model does), silently pointing -md into the target's claim.
//   - Mount paths must be unique within a container, so a draft mount landing
//     on a path the target already occupies (a non-cached draft's emptyDir at
//     /models under a cached target) is remounted under /draft, and the draft's
//     modelPath and stagedDir are rewritten to match. Remounting without
//     rewriting the path would trade a rejected pod for one that quietly loads
//     the wrong weights.
//   - Container names must be unique across initContainers and containers, and
//     both storage builders emit FIXED names ("model-cache-prep",
//     "model-downloader"), so the draft's are prefixed. A draft init container
//     that is identical to one the target already runs (the shared cache's
//     prep, an idempotent chown of the same mount) is dropped rather than run
//     twice. Init containers each have their own mount namespace, so their
//     mount PATHS are left alone (the download commands bake them in), and
//     only volume NAMES are rewritten, to follow a renamed volume.
//
// Neither input is mutated: every appended or rewritten value is a copy.
func mergeStorageConfigs(target, draft modelStorageConfig) (modelStorageConfig, modelStorageConfig) {
	return mergeStorageConfigsAs(target, draft, draftResourcePrefix, draftMountPathPrefix)
}

// mergeStorageConfigsAs is mergeStorageConfigs with the namespace for the
// extra model's colliding resources chosen by the caller: "draft-" and
// "/draft" for a draft model, "radiance-m<i>-" and "/radiance-m<i>" for the
// i-th Radiance additional model, so several extras merged in turn never land
// on one another's names or paths. The merged pod reads a prefetched cache when either side does, so it
// gets the prefetch Job's group (withPrefetchGroup) for an extra mounted from
// its own prefetched claim.
func mergeStorageConfigsAs(target, draft modelStorageConfig, resourcePrefix, mountPathPrefix string) (modelStorageConfig, modelStorageConfig) {
	merged := target
	placed := draft
	merged.readsPrefetchedCache = target.readsPrefetchedCache || draft.readsPrefetchedCache

	// Volumes: share the identical ones, rename the colliding ones.
	targetVolumes := make(map[string]corev1.Volume, len(target.volumes))
	volumeNames := make(map[string]struct{}, len(target.volumes))
	for _, v := range target.volumes {
		targetVolumes[v.Name] = v
		volumeNames[v.Name] = struct{}{}
	}
	renamedVolumes := make(map[string]string)
	merged.volumes = append([]corev1.Volume{}, target.volumes...)
	placed.volumes = make([]corev1.Volume, 0, len(draft.volumes))
	for _, v := range draft.volumes {
		if tv, ok := targetVolumes[v.Name]; ok && apiequality.Semantic.DeepEqual(tv.VolumeSource, v.VolumeSource) {
			placed.volumes = append(placed.volumes, tv)
			continue
		}
		name := v.Name
		if _, clash := volumeNames[name]; clash {
			name = uniqueName(resourcePrefix+v.Name, volumeNames)
			renamedVolumes[v.Name] = name
		}
		volumeNames[name] = struct{}{}
		nv := *v.DeepCopy()
		nv.Name = name
		merged.volumes = append(merged.volumes, nv)
		placed.volumes = append(placed.volumes, nv)
	}

	// Serving mounts: follow the renames, then move any path collision under
	// mountPathPrefix and record the move so the draft's paths can follow it.
	mountPaths := make(map[string]struct{}, len(target.volumeMounts))
	mountKeys := make(map[string]struct{}, len(target.volumeMounts))
	mountKey := func(m corev1.VolumeMount) string { return m.Name + "\x00" + m.MountPath }
	for _, m := range target.volumeMounts {
		mountPaths[m.MountPath] = struct{}{}
		mountKeys[mountKey(m)] = struct{}{}
	}
	var rewrites []pathRewrite
	merged.volumeMounts = append([]corev1.VolumeMount{}, target.volumeMounts...)
	placed.volumeMounts = make([]corev1.VolumeMount, 0, len(draft.volumeMounts))
	for _, m := range draft.volumeMounts {
		nm := m
		if name, ok := renamedVolumes[nm.Name]; ok {
			nm.Name = name
		}
		if _, dup := mountKeys[mountKey(nm)]; dup {
			// Same volume, same path: the target already mounts it.
			placed.volumeMounts = append(placed.volumeMounts, nm)
			continue
		}
		if _, clash := mountPaths[nm.MountPath]; clash {
			to := uniqueName(mountPathPrefix+nm.MountPath, mountPaths)
			rewrites = append(rewrites, pathRewrite{from: nm.MountPath, to: to})
			nm.MountPath = to
		}
		mountPaths[nm.MountPath] = struct{}{}
		mountKeys[mountKey(nm)] = struct{}{}
		merged.volumeMounts = append(merged.volumeMounts, nm)
		placed.volumeMounts = append(placed.volumeMounts, nm)
	}
	placed.modelPath = rewritePath(draft.modelPath, rewrites)
	placed.stagedDir = rewritePath(draft.stagedDir, rewrites)

	// Init containers: unique names, volume references following the renames.
	initNames := make(map[string]struct{}, len(target.initContainers))
	for _, c := range target.initContainers {
		initNames[c.Name] = struct{}{}
	}
	merged.initContainers = append([]corev1.Container{}, target.initContainers...)
	placed.initContainers = make([]corev1.Container, 0, len(draft.initContainers))
	for _, c := range draft.initContainers {
		nc := *c.DeepCopy()
		for i := range nc.VolumeMounts {
			if name, ok := renamedVolumes[nc.VolumeMounts[i].Name]; ok {
				nc.VolumeMounts[i].Name = name
			}
		}
		if hasEquivalentContainer(merged.initContainers, nc) {
			continue
		}
		nc.Name = uniqueName(resourcePrefix+c.Name, initNames)
		initNames[nc.Name] = struct{}{}
		merged.initContainers = append(merged.initContainers, nc)
		placed.initContainers = append(placed.initContainers, nc)
	}

	return merged, placed
}

// ensureModelCachePVC creates the model cache PVC for an InferenceService if it
// does not already exist.
//
// In the default shared mode the single cluster-wide llmkube-model-cache PVC is
// created (no owner reference, since it outlives any one InferenceService) so
// every InferenceService shares one cache (cross-isvc dedup) and `cache list`
// can inspect it. On a multi-node cluster this needs an RWX storage class so any
// node can reach it.
//
// In the opt-in perService mode the PVC is named "<isvc>-model-cache", is RWO,
// uses the cluster default storage class (which is WaitForFirstConsumer in the
// common topology-aware case) unless an explicit class is configured, and is
// owner-ref'd to the InferenceService so it is garbage-collected with it. RWO +
// WaitForFirstConsumer is the #728 path: the PVC binds on the node the serving
// pod schedules to (the GPU node), co-locating download and serve instead of
// pinning the cache to the operator's node. Use it on multi-node clusters that
// have no RWX storage class.
// ensureSharedModelCachePVC creates the namespace's shared llmkube-model-cache
// PVC if absent. Extracted from the InferenceService reconciler's shared-mode
// branch so the Model prefetch path (#904) can guarantee the same PVC exists
// before its download Job mounts it. No owner reference: the shared cache
// outlives any one consumer.
func ensureSharedModelCachePVC(ctx context.Context, c client.Client, namespace, size, class, accessModeCfg string) error {
	pvc := &corev1.PersistentVolumeClaim{}
	err := c.Get(ctx, types.NamespacedName{Name: ModelCachePVCName, Namespace: namespace}, pvc)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check for existing PVC: %w", err)
	}

	accessMode := corev1.ReadWriteOnce
	if accessModeCfg == "ReadWriteMany" {
		accessMode = corev1.ReadWriteMany
	}
	if size == "" {
		size = "100Gi"
	}
	storageSize, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("invalid cache size %q: %w", size, err)
	}

	newPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ModelCachePVCName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "llmkube",
				"app.kubernetes.io/component":  "model-cache",
				"app.kubernetes.io/managed-by": "llmkube-controller",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{accessMode},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: storageSize},
			},
		},
	}
	if class != "" {
		newPVC.Spec.StorageClassName = &class
	}
	if err := c.Create(ctx, newPVC); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create shared model cache PVC: %w", err)
	}
	return nil
}

// checkUserCacheClaim verifies a user-owned cache claim (field names where it
// was set) exists. A missing one is an error plus a ModelCachePVCNotFound event,
// so the service fails with a reason instead of a pod stuck Pending.
func (r *InferenceServiceReconciler) checkUserCacheClaim(ctx context.Context, isvc *inferencev1alpha1.InferenceService, claim, field string) error {
	err := r.Get(ctx, types.NamespacedName{Name: claim, Namespace: isvc.Namespace}, &corev1.PersistentVolumeClaim{})
	if err == nil {
		return nil
	}
	if apierrors.IsNotFound(err) {
		if r.Recorder != nil {
			r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, "ModelCachePVCNotFound", "Reconcile",
				"%s %q does not exist in namespace %q; create the PVC or remove the field",
				field, claim, isvc.Namespace)
		}
		return fmt.Errorf(
			"model cache PVC %q (%s) not found in namespace %q: the claim is user-owned and must be created before use",
			claim, field, isvc.Namespace)
	}
	return fmt.Errorf("failed to check user model cache PVC %q: %w", claim, err)
}

func (r *InferenceServiceReconciler) ensureModelCachePVC(ctx context.Context, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache) error {
	// Bring-your-own cache PVC (#928): spec.modelCache.claimName names a
	// user-owned claim, so the operator never creates, mutates, or deletes
	// it — it only verifies the claim exists. A missing claim is surfaced as
	// an error (-> Degraded condition + event) rather than silently falling
	// back to the shared cache.
	if claim := cache.claimName(); claim != "" {
		return r.checkUserCacheClaim(ctx, isvc, claim, "spec.modelCache.claimName")
	}

	// A group's members sit on different nodes, which one ReadWriteOnce claim
	// cannot serve, so each gets its own (#1752).
	if managesMemberClaims(isvc, cache, r.ModelCacheMode) {
		return r.ensureMemberCachePVCs(ctx, isvc, cache)
	}
	return r.ensureOperatorCachePVC(ctx, isvc, cache, cache.pvcName(r.ModelCacheMode), nil)
}

// ensureOperatorCachePVC creates the cache claim pvcName for a service if it is
// absent, and grows a perService one to a raised modelCache.size.
func (r *InferenceServiceReconciler) ensureOperatorCachePVC(ctx context.Context, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, pvcName string, annotations map[string]string) error {
	log := logf.FromContext(ctx)
	shared := resolveCacheMode(r.ModelCacheMode) == ModelCacheModeShared
	namespace := isvc.Namespace
	if shared {
		r.warnIgnoredModelCacheSize(isvc, cache)
	}

	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, types.NamespacedName{Name: pvcName, Namespace: namespace}, pvc)
	if err == nil {
		r.warnIgnoredStorageClass(isvc, cache.storageClassName(), pvc,
			"spec.modelCache.storageClassName", "model cache PVC", "ModelCacheStorageClassIgnored")
		if !shared {
			return r.growModelCachePVC(ctx, isvc, cache, pvc)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check for existing PVC: %w", err)
	}

	log.Info("Creating model cache PVC", "namespace", namespace, "name", pvcName, "mode", r.ModelCacheMode)

	// Per-isvc caches are RWO so they can bind WaitForFirstConsumer on the
	// serving node. Only the shared cache honors the RWX opt-in.
	accessMode := corev1.ReadWriteOnce
	if shared && r.ModelCacheAccessMode == "ReadWriteMany" {
		accessMode = corev1.ReadWriteMany
	}

	// A per-service spec.modelCache.size overrides the operator-global flag
	// for the perService claim created here (#2448); the shared claim is
	// sized by the flag alone, which warnIgnoredModelCacheSize surfaces.
	size := "100Gi"
	if r.ModelCacheSize != "" {
		size = r.ModelCacheSize
	}
	if s := cache.size(); s != "" && !shared {
		size = s
	}
	storageSize, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("invalid cache size %q: %w", size, err)
	}

	newPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        pvcName,
			Namespace:   namespace,
			Annotations: annotations,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "llmkube",
				"app.kubernetes.io/component":  "model-cache",
				"app.kubernetes.io/managed-by": "llmkube-controller",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{accessMode},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: storageSize,
				},
			},
		},
	}

	// Do NOT set volumeBindingMode here; that is a StorageClass property, not a
	// PVC one. Leaving StorageClassName unset uses the cluster default class,
	// whose binding mode (WaitForFirstConsumer for topology-aware provisioners
	// like GKE PD, EBS, local-path) defers binding to first pod schedule. An
	// explicitly-configured class is honored as-is.
	// A per-service spec.modelCache.storageClassName overrides the
	// operator-global flag for the claim created here (#1963); the class of an
	// already-existing claim is never changed, immutability aside, which is
	// what warnIgnoredStorageClass surfaces in both cache modes.
	effectiveClass := cache.storageClassName()
	if effectiveClass == "" {
		effectiveClass = r.ModelCacheClass
	}
	if effectiveClass != "" {
		newPVC.Spec.StorageClassName = &effectiveClass
	}

	// Owner-ref per-isvc caches to their InferenceService so they are
	// garbage-collected with it (no leaked caches). The shared cache is not
	// owner-ref'd: it intentionally outlives any single InferenceService.
	if !shared {
		if err := setControllerReferenceUnblocked(isvc, newPVC, r.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference on model cache PVC: %w", err)
		}
	}

	if err := r.Create(ctx, newPVC); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create PVC: %w", err)
	}

	log.Info("Created model cache PVC", "namespace", namespace, "name", pvcName)
	return nil
}

// buildPrefetchedStorageConfig renders the storage of a pod whose weights a
// prefetch Job already staged: the cache claim mounted at the same paths the
// download path uses, read-only at /models (the volume source is writable only
// when the runtime cache needs it, below), with a single init container that
// checks the staged files are present (and the primary file's spec.sha256 when
// one is pinned) and fails naming the cause. No cache-prep (the Job prepared
// the claim) and no downloader: a pod that would download on the serving node
// is the failure this exists to prevent.
//
// staged is the file list the Job recorded on the Model's entry. It is
// authoritative over anything derived from the Model now: a single-file
// name is derived from GGUF metadata the Model may have parsed only after
// the Job ran, and the Job wrote the name it had then.
//
// writableCache makes the volume source writable, which
// spec.modelCache.runtimeCache needs: a second mount of a ReadOnly volume
// source cannot be written, whatever the mount says. The /models mount stays
// read-only either way, so the serving container still cannot change the
// staged weights.
func buildPrefetchedStorageConfig(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, cacheMode string, initContainerImage string, staged []string, writableCache bool) (cfg modelStorageConfig) {
	defer func() {
		cfg.readsPrefetchedCache = true
		applyInitContainerDiagnostics(cfg.initContainers)
	}()
	cacheDir := fmt.Sprintf("/models/%s", effectiveModelCacheKey(model))
	volumes := []corev1.Volume{{
		Name: "model-cache",
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: cache.pvcName(cacheMode),
				ReadOnly:  !writableCache,
			},
		},
	}}
	mounts := []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models", ReadOnly: true}}

	plan, err := modelStagingPlan(model)
	if err != nil {
		return modelStorageConfig{
			modelPath:      stagedCachePath(cacheDir, "model.gguf"),
			initContainers: []corev1.Container{modelStagingErrorInitContainer(err, model, initContainerImage)},
			volumes:        volumes,
			volumeMounts:   mounts,
		}
	}
	var (
		modelPath string
		stagedDir string
		files     []string
	)
	files = staged
	if len(files) == 0 {
		files = stagedFileNamesFromPlan(model, plan)
	}
	modelPath = stagedCachePath(cacheDir, files[0])
	if plan != nil {
		stagedDir = cacheDir
	}

	env := []corev1.EnvVar{
		{Name: "CACHE_DIR", Value: cacheDir},
		{Name: "MODEL_FILES", Value: strings.Join(files, "\n")},
		{Name: "MODEL_NAME", Value: model.Name},
	}
	// A pinned single-file digest is enforced here as it is on a pvc://
	// mount (#1979): the downloader that would have checked it did not run
	// in this pod. Per-file digests of a multi-file set were checked by the
	// Job as it staged each file.
	digest := ""
	if plan == nil && model.Spec.SHA256 != "" {
		digest = strings.ToLower(model.Spec.SHA256)
		env = append(env, corev1.EnvVar{Name: "MODEL_PATH", Value: modelPath}, corev1.EnvVar{Name: "MODEL_SHA256", Value: digest})
	}

	return modelStorageConfig{
		modelPath: modelPath,
		stagedDir: stagedDir,
		initContainers: []corev1.Container{{
			Name:            "model-verify",
			Image:           initContainerImage,
			Command:         []string{"sh", "-c", buildPrefetchVerifyCommand(digest != "")},
			Env:             env,
			VolumeMounts:    mounts,
			SecurityContext: initContainerSecurityContext(isvc),
		}},
		volumes:      volumes,
		volumeMounts: mounts,
	}
}

// buildPrefetchVerifyCommand checks every staged file is present and readable
// on the read-only cache mount, and with verifyDigest hashes the primary file
// against MODEL_SHA256 as buildPVCVerifyCommand does (no stamp: the mount is
// read-only). The file list and the Model name arrive through env and are
// printed as printf arguments, never interpolated into the shell. The loop
// runs in a pipeline subshell, so a failed file exits that subshell and the
// trailing `|| exit 1` fails the container.
//
// A file the pod's user cannot reach (a directory on its path it cannot enter,
// from the cache root down, or the file it cannot read) is reported as
// PrefetchedFilesUnreadable, with the uid, the groups and the blocking path's
// owner and mode, not as missing: a missing file asks for a re-stage, and a
// re-stage does not change who can read the files (#2450).
func buildPrefetchVerifyCommand(verifyDigest bool) string {
	cmd := `root="${CACHE_DIR%/*}"; ` +
		`printf '%s\n' "$MODEL_FILES" | while IFS= read -r rel; do ` +
		`[ -n "$rel" ] || continue; ` +
		`f="$CACHE_DIR/$rel"; ` +
		`if [ -f "$f" ] && [ -r "$f" ]; then continue; fi; ` +
		`blocked=""; d="$root"; rest="${CACHE_DIR##*/}/$rel"; ` +
		`while :; do ` +
		`if [ -d "$d" ] && [ ! -x "$d" ]; then blocked="$d"; break; fi; ` +
		`[ "${rest#*/}" != "$rest" ] || break; ` +
		`d="$d/${rest%%/*}"; rest="${rest#*/}"; done; ` +
		`if [ -z "$blocked" ] && [ -e "$f" ]; then blocked="$f"; fi; ` +
		`if [ -n "$blocked" ]; then ` +
		`printf 'ERROR: PrefetchedFilesUnreadable - uid %s (groups: %s) cannot read %s on the cache claim; blocked at: %s. Model %s staged it there with its prefetch job; a re-stage does not change who can read it.\n' "$(id -u 2>/dev/null)" "$(id -G 2>/dev/null)" "$f" "$(ls -ldn "$blocked" 2>&1)" "$MODEL_NAME" >&2; ` +
		`exit 1; fi; ` +
		`printf 'ERROR: PrefetchedFilesMissing - %s is not on the cache claim. Model %s was expected to be staged there by its prefetch job (see the Model status.prefetch); not downloading on the serving node.\n' "$f" "$MODEL_NAME" >&2; ` +
		`exit 1; done || exit 1; `
	if verifyDigest {
		cmd = sha256HashFns + cmd +
			`llmkube_precheck_sha256 || exit 1; ` +
			`actual=$(llmkube_sha256_hash "$MODEL_PATH") || exit 1; ` +
			`if [ "$actual" != "$MODEL_SHA256" ]; then echo "ERROR: SHA256 mismatch for the prefetched $MODEL_PATH: expected $MODEL_SHA256, computed $actual" >&2; exit 1; fi; ` +
			`echo "Prefetched model verified against spec.sha256"; `
	}
	return cmd + `echo "Prefetched model files present under $CACHE_DIR"`
}

// stagingDownloadConfig keeps legacy single-source staging unchanged. A mixed
// set uses the same cache, resume, and integrity gates with per-file URLs/auth.
func stagingDownloadConfig(model *inferencev1alpha1.Model, plan *StagingPlan, base, dir, hfEndpoint string, useCache bool) (string, []corev1.EnvVar) {
	digests := make(map[string]inferencev1alpha1.SHA256Digest, len(model.Spec.FileSHA256))
	for entry, digest := range model.Spec.FileSHA256 {
		// Keyed by destination: the shell looks a pinned digest up by the
		// file's $rel, which a spec.fileDestinations entry renames (#2654).
		digests[stagedNameFor(model, entry)] = digest
	}
	env := append(multiFileInitEnvVars(base, dir, plan.Files, digests), downloadConcurrencyEnv(model)...)
	if len(plan.Sources) == 0 {
		return buildMultiFileInitCommand(useCache, isS3Source(base), isHFAuthSourceForEndpoint(base, hfEndpoint), len(digests) > 0, stagesConcurrently(model), model.Spec.RefreshPolicy), env
	}
	var manifest strings.Builder
	for _, name := range plan.Files {
		// fetchURL resolves a renamed entry's source path against base, so a
		// destination the repository never spelled still fetches its bytes.
		source := plan.fetchURL(name, base)
		auth := "plain"
		if isS3Source(source) {
			auth = "s3"
			source = "s3://" + source[len("s3://"):]
		} else if isHFAuthSourceForEndpoint(source, hfEndpoint) {
			auth = "hf"
		}
		fmt.Fprintf(&manifest, "%s\t%s\t%s\n", name, source, auth)
	}
	env = append(env, corev1.EnvVar{Name: "MODEL_DOWNLOADS", Value: manifest.String()})
	return multiFileInitCommand(useCache, false, true, len(digests) > 0, stagesConcurrently(model), model.Spec.RefreshPolicy, true), env
}
