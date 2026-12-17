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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/watchscope"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

// spec.reclaimPolicy values (#2454).
const (
	// ReclaimPolicyRetain leaves a deleted Model's cached files in place.
	ReclaimPolicyRetain = "Retain"
	// ReclaimPolicyDelete removes a deleted Model's cache directory from the
	// claims that can hold it, unless something else still uses it.
	ReclaimPolicyDelete = "Delete"
)

const (
	// ModelReclaimFinalizer holds a Model with reclaimPolicy Delete until its
	// cache directory is removed, or the reclaim deadline passes.
	ModelReclaimFinalizer = "inference.llmkube.dev/model-cache-reclaim"

	// DefaultModelReclaimTimeout is the --model-reclaim-timeout default: how
	// long after its deletion a Model is held for the reclaim.
	DefaultModelReclaimTimeout = 10 * time.Minute

	// ReasonModelCacheReclaimed is the Normal event of a finished reclaim.
	ReasonModelCacheReclaimed = "ModelCacheReclaimed"
	// ReasonModelCacheReclaimWaiting is the Normal event of a reclaim that
	// waits on a user of the directory or on a cleanup Job.
	ReasonModelCacheReclaimWaiting = "ModelCacheReclaimWaiting"
	// ReasonModelCacheLeftBehind is the Warning event of a Model released
	// with cache directories still on a claim.
	ReasonModelCacheLeftBehind = "ModelCacheLeftBehind"

	// labelComponent is the label that tells the operator's Jobs and pods
	// apart: a prefetch, a cleanup.
	labelComponent = "app.kubernetes.io/component"

	reclaimComponent     = "model-reclaim"
	reclaimContainer     = "reclaim"
	reclaimMountPath     = "/models"
	reclaimVolume        = "model-cache"
	reclaimPollInterval  = 10 * time.Second
	reclaimConflictRetry = time.Second
	reclaimEventAction   = "Reclaim"

	// annotationReclaimPaths lists, comma-separated, the cache directories a
	// cleanup Job and its pod remove, so a prefetch that would write one of
	// them waits for both (activeStager).
	annotationReclaimPaths = "inference.llmkube.dev/reclaim-paths"
)

// reclaimTarget is one cache claim a reclaim acts on, with the cache
// directories to remove from it, as absolute paths under the claim's mount.
type reclaimTarget struct {
	claim string
	paths []string
}

// reclaimTimeout is the reclaim deadline, counted from the Model's deletion.
func (r *ModelReconciler) reclaimTimeout() time.Duration {
	if r.ModelReclaimTimeout <= 0 {
		return DefaultModelReclaimTimeout
	}
	return r.ModelReclaimTimeout
}

// reclaimApplies reports whether the Model's files can be in a cache directory
// on a claim, the place a cleanup Job can reach. A metal or hailo:// Model
// keeps its files on the host, and a pvc:// or oci:// source is never copied
// into the cache. A local source is cached in two places: a serving pod copies
// it into its cache claim like a download, which a cleanup Job removes, and
// the controller keeps a copy of its own (controllerCopyDir), which the
// controller removes itself. Where the controller's cache volume is the
// namespace's own shared cache claim, the two are one directory.
func reclaimApplies(model *inferencev1alpha1.Model) bool {
	source := model.Spec.Source
	return !isMetalModel(model) && !strings.HasPrefix(source, "hailo://") &&
		!isPVCSource(source) && !isOCISource(source)
}

// deletedWithReclaim reports whether the Model is being deleted and asked for
// its files to be removed. Such a Model is not itself a reason to keep a
// directory it shares: see reclaimUsers. It writes nothing to the directory
// any more either: with the finalizer its reclaim stops its prefetch, and
// without it the Model is not reconciled (reconcileReclaim).
func deletedWithReclaim(model *inferencev1alpha1.Model) bool {
	return model.DeletionTimestamp != nil && model.Spec.ReclaimPolicy == ReclaimPolicyDelete
}

// reclaimTargets lists the claims that can hold the Model's cache directory:
// the claim spec.modelCache.claimName names, every claim status.prefetch
// records with the key it recorded there, and the shared cache when the Model
// names neither. It is the set `llmkube cache clear --model` acts on, less
// the claims of referencing services: a referencing service keeps the
// directory, so a reclaim that runs has none. Only a key of the form the
// operator writes (cachekey.IsKey) is turned into a path: the claims and keys
// come from the Model's status, and nothing read from there may name another
// directory of the claim.
func reclaimTargets(model *inferencev1alpha1.Model) []reclaimTarget {
	if !reclaimApplies(model) {
		return nil
	}
	own := effectiveModelCacheKey(model)
	byClaim := map[string][]string{}
	add := func(claim, key string) {
		if claim == "" || !cachekey.IsKey(key) {
			return
		}
		path := reclaimMountPath + "/" + key
		for _, have := range byClaim[claim] {
			if have == path {
				return
			}
		}
		byClaim[claim] = append(byClaim[claim], path)
	}
	add(modelCacheClaimName(model), own)
	for _, entry := range model.Status.Prefetch {
		key := entry.CacheKey
		if key == "" {
			key = own
		}
		add(entry.ClaimName, key)
	}
	if len(byClaim) == 0 {
		add(ModelCachePVCName, own)
	}
	targets := make([]reclaimTarget, 0, len(byClaim))
	for claim, paths := range byClaim {
		sort.Strings(paths)
		targets = append(targets, reclaimTarget{claim: claim, paths: paths})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].claim < targets[j].claim })
	return targets
}

// reclaimKeys is the set of cache keys the targets remove.
func reclaimKeys(targets []reclaimTarget) map[string]bool {
	keys := map[string]bool{}
	for _, t := range targets {
		for _, p := range t.paths {
			keys[strings.TrimPrefix(p, reclaimMountPath+"/")] = true
		}
	}
	return keys
}

// describeTargets names each target's directories for an event.
func describeTargets(targets []reclaimTarget, why string) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		out = append(out, fmt.Sprintf("%s on claim %s (%s)", strings.Join(t.paths, ", "), t.claim, why))
	}
	return out
}

// referencedModels lists every Model the service names: spec.modelRef,
// spec.speculativeDecoding.draftModelRef, spec.vllmConfig.speculative.model and
// each spec.radianceConfig.additionalModels modelRef. The Model watch and the
// reclaim check both read it, so a new field that resolves to a Model is added
// here once. The draft fields count whenever they are set, also when the block
// is switched off: a reference that is one edit away from live keeps the files.
func referencedModels(svc *inferencev1alpha1.InferenceService) []string {
	refs := []string{svc.Spec.ModelRef}
	if sd := svc.Spec.SpeculativeDecoding; sd != nil && sd.DraftModelRef != "" {
		refs = append(refs, sd.DraftModelRef)
	}
	if cfg := svc.Spec.VLLMConfig; cfg != nil && cfg.Speculative != nil && cfg.Speculative.Model != "" {
		refs = append(refs, cfg.Speculative.Model)
	}
	if cfg := svc.Spec.RadianceConfig; cfg != nil {
		for _, m := range cfg.AdditionalModels {
			refs = append(refs, m.ModelRef)
		}
	}
	return refs
}

// referencesModel reports whether the service names the Model named name.
func referencesModel(svc *inferencev1alpha1.InferenceService, name string) bool {
	return slices.Contains(referencedModels(svc), name)
}

// sharesCacheKey reports whether other can hold files under one of keys: by
// the key in its status, by a key one of its prefetch entries recorded, or by
// the key its source derives, which covers a Model the controller has not
// written a status for yet. A Model whose files are not in a cache claim (see
// reclaimApplies) shares nothing, whatever its source.
func sharesCacheKey(other *inferencev1alpha1.Model, keys map[string]bool) bool {
	if !reclaimApplies(other) {
		return false
	}
	if keys[effectiveModelCacheKey(other)] || keys[cachekey.ModelSourceKey(other)] {
		return true
	}
	for _, entry := range other.Status.Prefetch {
		if keys[entry.CacheKey] {
			return true
		}
	}
	return false
}

// uncached reads from the API server when the reconciler has a direct
// reader: what uses a directory is decided on what exists now, not on a cache
// a just-created Model or service has not reached.
func (r *ModelReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// reclaimUsers names what still uses the Model's cache directory: the
// InferenceServices in the namespace that reference the Model, the other
// Models whose cache key maps to the same directory, and the pods of this
// Model that have a target claim mounted. A pod counts until it has stopped:
// the pods of a service deleted with the Model still read the files, or
// download them, while they terminate.
//
// A sharing Model that is itself being deleted with reclaimPolicy Delete is
// not a user: two such Models would otherwise wait on each other until the
// deadline and both leave the files. What that Model's own reclaim waits on
// still counts here, though: its services and pods read the same directory,
// so whichever of the two reclaims runs first removes it only once neither
// has a user left.
func (r *ModelReconciler) reclaimUsers(ctx context.Context, model *inferencev1alpha1.Model, targets []reclaimTarget) ([]string, error) {
	reader := r.uncached()
	keys := reclaimKeys(targets)
	var users []string
	models := &inferencev1alpha1.ModelList{}
	if err := reader.List(ctx, models, client.InNamespace(model.Namespace)); err != nil {
		return nil, err
	}
	// The Models whose services and pods use the directory: this one, and the
	// sharing ones being reclaimed with it.
	group := []string{model.Name}
	for i := range models.Items {
		other := &models.Items[i]
		if other.Name == model.Name || !sharesCacheKey(other, keys) {
			continue
		}
		if deletedWithReclaim(other) {
			group = append(group, other.Name)
			continue
		}
		users = append(users, "Model "+other.Name)
	}
	sort.Strings(group[1:])
	// of names the Model a user belongs to when it is not this one.
	of := func(name string) string {
		if name == model.Name {
			return ""
		}
		return " of Model " + name
	}
	services := &inferencev1alpha1.InferenceServiceList{}
	if err := reader.List(ctx, services, client.InNamespace(model.Namespace)); err != nil {
		return nil, err
	}
	for i := range services.Items {
		for _, name := range group {
			if referencesModel(&services.Items[i], name) {
				users = append(users, "InferenceService "+services.Items[i].Name+of(name))
				break
			}
		}
	}
	claims := map[string]bool{}
	for _, t := range targets {
		claims[t.claim] = true
	}
	for _, name := range group {
		pods := &corev1.PodList{}
		if err := reader.List(ctx, pods, client.InNamespace(model.Namespace),
			client.MatchingLabels{"inference.llmkube.dev/model": name}); err != nil {
			return nil, err
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
				pod.Labels[labelComponent] == reclaimComponent {
				continue
			}
			for _, v := range pod.Spec.Volumes {
				if v.PersistentVolumeClaim != nil && claims[v.PersistentVolumeClaim.ClaimName] {
					users = append(users, "Pod "+pod.Name+of(name))
					break
				}
			}
		}
	}
	// A prefetch of one of the other Models that has no pod yet: that Model's
	// own reclaim stops it, but this one may run first. This Model's own
	// prefetch Jobs are stopped before this is called.
	for _, name := range group[1:] {
		jobs := &batchv1.JobList{}
		if err := reader.List(ctx, jobs, client.InNamespace(model.Namespace), client.MatchingLabels{
			labelComponent:                "model-prefetch",
			"inference.llmkube.dev/model": name,
		}); err != nil {
			return nil, err
		}
		for i := range jobs.Items {
			if prefetchJobActive(&jobs.Items[i]) {
				users = append(users, "prefetch Job "+jobs.Items[i].Name+of(name))
			}
		}
	}
	sort.Strings(users)
	return users, nil
}

// controllerCopyDir is the directory the controller copied the Model's local
// source into, <--model-cache-path>/<key>, or "" for a Model that has none.
// It is on the controller pod's own cache volume: the chart's shared cache
// claim in the operator's namespace, or an emptyDir under
// modelCache.mode=perService. No Job in another namespace can mount it, and
// the files are the controller's, so the controller removes them itself. The
// key is computed here from the source, never read from the status: it is
// always the 16 hex characters of cachekey.Compute, one directory under the
// cache path.
func (r *ModelReconciler) controllerCopyDir(model *inferencev1alpha1.Model) string {
	key := cachekey.LocalCopyKey(model)
	if key == "" {
		return ""
	}
	root := r.StoragePath
	if root == "" {
		root = DefaultModelCachePath
	}
	return filepath.Join(root, key)
}

// controllerCopy is controllerCopyDir when the directory is there, else "":
// a copy that was never made, or is already removed, is nothing to act on.
func (r *ModelReconciler) controllerCopy(model *inferencev1alpha1.Model) string {
	dir := r.controllerCopyDir(model)
	if dir == "" {
		return ""
	}
	if _, statErr := os.Lstat(dir); os.IsNotExist(statErr) {
		return ""
	}
	return dir
}

// describeCopy names the controller's copy for an event, or is "" without one.
func describeCopy(dir, why string) string {
	if dir == "" {
		return ""
	}
	return fmt.Sprintf("the controller's copy %s (%s)", dir, why)
}

// localCopyLock is the lock of the controller's copy of the local source with
// this cache key, created on first use.
func (r *ModelReconciler) localCopyLock(key string) *sync.RWMutex {
	lock, _ := r.localCopyLocks.LoadOrStore(key, &sync.RWMutex{})
	return lock.(*sync.RWMutex)
}

// StagerStartLocker is the lock this controller holds while it looks for a
// writer of a cache directory and creates a prefetch or cleanup Job, for the
// orphan cache sweep (#2169), which creates a Job that removes cache
// directories: it has to read the Models and create that Job as one step
// against the start of a prefetch.
func (r *ModelReconciler) StagerStartLocker() sync.Locker { return &r.stagerStartMu }

// LocalCopyLock is localCopyLock for the orphan cache sweep, which removes
// the controller's copy of a local source no Model references any more.
func (r *ModelReconciler) LocalCopyLock(key string) *sync.RWMutex { return r.localCopyLock(key) }

// controllerCopySharers names what else uses the controller's copy in dir:
// the other Models, in any watched namespace, with the same local source, since the
// copy is keyed by the source alone. As in reclaimUsers, one that is being
// deleted with reclaimPolicy Delete does not count itself, but the services
// and pods that still use it do: where the controller's cache volume is that
// namespace's shared cache claim, they read this directory.
func (r *ModelReconciler) controllerCopySharers(ctx context.Context, model *inferencev1alpha1.Model, dir string) ([]string, error) {
	reader := r.uncached()
	// The uncached reader goes to the API server, so a namespace-scoped install
	// lists each watched namespace in turn: a list at cluster scope is forbidden
	// under its per-namespace Roles (#1600). A Model outside the list is not
	// served by this operator, so it cannot share the controller's copy.
	var models []inferencev1alpha1.Model
	for _, scope := range watchscope.ListScopes(r.WatchNamespaces) {
		list := &inferencev1alpha1.ModelList{}
		if err := reader.List(ctx, list, scope...); err != nil {
			return nil, err
		}
		models = append(models, list.Items...)
	}
	var sharers []string
	for i := range models {
		other := &models[i]
		if (other.Namespace == model.Namespace && other.Name == model.Name) || r.controllerCopyDir(other) != dir {
			continue
		}
		where := fmt.Sprintf(" in namespace %s", other.Namespace)
		if !deletedWithReclaim(other) {
			sharers = append(sharers, "Model "+other.Name+where)
			continue
		}
		of := where + " (of Model " + other.Name + ")"
		services := &inferencev1alpha1.InferenceServiceList{}
		if err := reader.List(ctx, services, client.InNamespace(other.Namespace)); err != nil {
			return nil, err
		}
		for j := range services.Items {
			if referencesModel(&services.Items[j], other.Name) {
				sharers = append(sharers, "InferenceService "+services.Items[j].Name+of)
			}
		}
		pods := &corev1.PodList{}
		if err := reader.List(ctx, pods, client.InNamespace(other.Namespace),
			client.MatchingLabels{"inference.llmkube.dev/model": other.Name}); err != nil {
			return nil, err
		}
		for j := range pods.Items {
			pod := &pods.Items[j]
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
				pod.Labels[labelComponent] == reclaimComponent {
				continue
			}
			sharers = append(sharers, "Pod "+pod.Name+of)
		}
	}
	sort.Strings(sharers)
	return sharers, nil
}

// reclaimControllerCopy removes the controller's own copy of a local source,
// dir, and records that at once: the Model may be held for its cleanup Jobs
// for several passes yet, and a later pass no longer finds a copy to report.
// A copy that stays is returned as left, with the reason, for the event of
// the release: something else uses it (controllerCopySharers), another
// Model's reconcile is reading or writing it right now, or the removal
// failed. The caller has made sure nothing in the Model's own namespace uses
// the Model's files.
func (r *ModelReconciler) reclaimControllerCopy(ctx context.Context, model *inferencev1alpha1.Model, dir string) (left string, err error) {
	if dir == "" {
		return "", nil
	}
	// Exclusive against the reconcile of a Model with the same source: one
	// created a moment ago is either in the list below, or finds the
	// directory gone and copies the source again.
	lock := r.localCopyLock(filepath.Base(dir))
	if !lock.TryLock() {
		return describeCopy(dir, "the controller is using it for another Model with the same source"), nil
	}
	defer lock.Unlock()
	sharers, err := r.controllerCopySharers(ctx, model, dir)
	if err != nil {
		return "", err
	}
	if len(sharers) > 0 {
		return describeCopy(dir, "still used by "+strings.Join(sharers, ", ")), nil
	}
	if rmErr := os.RemoveAll(dir); rmErr != nil {
		return describeCopy(dir, "the controller could not remove it: "+rmErr.Error()), nil
	}
	gone := "The cached files are gone: the controller's copy " + dir
	logf.FromContext(ctx).Info(gone, "model", model.Name)
	if r.Recorder != nil {
		r.Recorder.Eventf(model, nil, corev1.EventTypeNormal, ReasonModelCacheReclaimed, reclaimEventAction, "%s", gone)
	}
	return "", nil
}

// existingTargets drops the targets whose claim does not exist or is being
// deleted: there is nothing to remove there, and nothing to report.
func (r *ModelReconciler) existingTargets(ctx context.Context, model *inferencev1alpha1.Model, targets []reclaimTarget) ([]reclaimTarget, error) {
	var out []reclaimTarget
	for _, t := range targets {
		pvc := &corev1.PersistentVolumeClaim{}
		err := r.Get(ctx, types.NamespacedName{Name: t.claim, Namespace: model.Namespace}, pvc)
		if apierrors.IsNotFound(err) || (err == nil && pvc.DeletionTimestamp != nil) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// stopReclaimJobs deletes the Model's cleanup Jobs that have not finished. A
// user of the directory that appears after a Job was created (a service
// created against a Model that is being deleted) must find its files.
func (r *ModelReconciler) stopReclaimJobs(ctx context.Context, model *inferencev1alpha1.Model, targets []reclaimTarget) error {
	for _, t := range targets {
		job, err := ownedPrefetchJob(ctx, r.Client, model, reclaimJobName(model, t.claim))
		if err != nil {
			return err
		}
		if job == nil || jobSucceeded(job) || jobFailed(job) {
			continue
		}
		// Foreground: the Job's name stays taken until its pod is gone.
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// reconcileReclaim is the spec.reclaimPolicy step of a Model reconcile
// (#2454). On a live Model it keeps the finalizer in step with the policy. A
// pass that had to add or remove the finalizer ends there (handled=true): the
// patch is itself an event that reconciles the Model again, and going on here
// as well would have the two passes write the status against each other (a
// conflict error in the log for every Model created with Delete, seen on
// hardware). On a Model being deleted that carries the finalizer it runs the
// reclaim and returns handled=true. A Model being deleted with Delete that
// does not carry the finalizer is handled too, with nothing done: its reclaim
// is over and something else holds it (another finalizer, a foreground
// deletion waiting for the cleanup Jobs), or it got the policy after its
// deletion began and can no longer take a finalizer. Reconciling it further
// would copy or prefetch the files back. Otherwise handled=false: a Model
// whose finalizer already matches its policy, and a deleted Model with Retain,
// are left to the rest of the reconcile, as before the field existed.
func (r *ModelReconciler) reconcileReclaim(ctx context.Context, model *inferencev1alpha1.Model) (bool, ctrl.Result, error) {
	want := model.Spec.ReclaimPolicy == ReclaimPolicyDelete
	has := controllerutil.ContainsFinalizer(model, ModelReclaimFinalizer)
	if model.DeletionTimestamp.IsZero() {
		if want == has {
			return false, ctrl.Result{}, nil
		}
		result, err := r.setReclaimFinalizer(ctx, model, want)
		return true, result, err
	}
	if !has {
		return want, ctrl.Result{}, nil
	}
	if !want {
		// The policy went back to Retain after the deletion started.
		result, err := r.setReclaimFinalizer(ctx, model, false)
		return true, result, err
	}
	result, err := r.reclaimModelCache(ctx, model)
	return true, result, err
}

// setReclaimFinalizer adds or removes the reclaim finalizer with a patch that
// carries the resourceVersion: a merge patch replaces the whole finalizers
// list, and without the lock it would drop a finalizer another controller
// added since the read. A conflict means the read was stale, which a cached
// read often is right after this controller's own status write: the pass
// ends and the Model is reconciled again shortly, without the error log and
// the backoff a returned error would bring.
func (r *ModelReconciler) setReclaimFinalizer(ctx context.Context, model *inferencev1alpha1.Model, present bool) (ctrl.Result, error) {
	base := model.DeepCopy()
	if present {
		controllerutil.AddFinalizer(model, ModelReclaimFinalizer)
	} else {
		controllerutil.RemoveFinalizer(model, ModelReclaimFinalizer)
	}
	err := r.Patch(ctx, model, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		logf.FromContext(ctx).V(1).Info("The Model changed since it was read; trying the finalizer again", "model", model.Name)
		return ctrl.Result{RequeueAfter: reclaimConflictRetry}, nil
	}
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// reclaimModelCache runs one pass of the reclaim of a Model being deleted.
// The Model's own prefetch Jobs are stopped; the files are kept while
// anything uses them; then the controller removes its own copy of a local
// source and a cleanup Job per claim removes the cache directory. Past the
// deadline the Model is released whatever is left, with an event naming it,
// so a Model is never stuck deleting.
func (r *ModelReconciler) reclaimModelCache(ctx context.Context, model *inferencev1alpha1.Model) (ctrl.Result, error) {
	targets, err := r.existingTargets(ctx, model, reclaimTargets(model))
	if err != nil {
		return ctrl.Result{}, err
	}
	copyDir := r.controllerCopy(model)
	if len(targets) == 0 && copyDir == "" {
		return r.setReclaimFinalizer(ctx, model, false)
	}
	remaining := time.Until(model.DeletionTimestamp.Add(r.reclaimTimeout()))
	expired := remaining <= 0

	// The same lock a prefetch takes to check for a writer and create its
	// Job: a prefetch into this directory and its removal never start from
	// the same view.
	r.stagerStartMu.Lock()
	defer r.stagerStartMu.Unlock()

	// The Model's own prefetch is stopped first, whatever else uses the
	// directory: its pod mounts the claim, so it would otherwise count as a
	// user and hold the Model until the deadline.
	writers, err := r.stopOwnPrefetchJobs(ctx, model)
	if err != nil {
		return ctrl.Result{}, err
	}
	users, err := r.reclaimUsers(ctx, model, targets)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(users) > 0 {
		if err := r.stopReclaimJobs(ctx, model, targets); err != nil {
			return ctrl.Result{}, err
		}
		why := "still used by " + strings.Join(users, ", ")
		if expired {
			return r.releaseModel(ctx, model, nil, describeTargets(targets, why), describeCopy(copyDir, why))
		}
		return r.reclaimWait(model, remaining, "the cache directory is "+why), nil
	}

	if len(writers) > 0 {
		why := "prefetch Job " + strings.Join(writers, ", ") + " has not stopped"
		if expired {
			return r.releaseModel(ctx, model, nil, describeTargets(targets, why), describeCopy(copyDir, why))
		}
		return r.reclaimWait(model, remaining, why), nil
	}

	// Nothing in the namespace uses the files. The controller's copy goes
	// first: where it is the claim's own directory, the cleanup Job then
	// finds it gone, where a Job that ran first could fail on files the
	// controller's uid wrote.
	copyLeft, err := r.reclaimControllerCopy(ctx, model, copyDir)
	if err != nil {
		return ctrl.Result{}, err
	}

	var removed, left, pending []string
	for _, t := range targets {
		state, detail, err := r.reconcileReclaimJob(ctx, model, t, remaining)
		if err != nil {
			return ctrl.Result{}, err
		}
		switch {
		case state == reclaimDone:
			removed = append(removed, fmt.Sprintf("%s on claim %s", strings.Join(t.paths, ", "), t.claim))
		case state == reclaimFailed || expired:
			left = append(left, describeTargets([]reclaimTarget{t}, detail)...)
		default:
			pending = append(pending, fmt.Sprintf("claim %s: %s", t.claim, detail))
		}
	}
	if len(pending) > 0 {
		return r.reclaimWait(model, remaining, strings.Join(pending, "; ")), nil
	}
	return r.releaseModel(ctx, model, removed, left, copyLeft)
}

// reclaimWait records why the reclaim has not finished and asks for the next
// pass: at the poll interval, or at the deadline when that is sooner.
func (r *ModelReconciler) reclaimWait(model *inferencev1alpha1.Model, remaining time.Duration, why string) ctrl.Result {
	if r.Recorder != nil {
		r.Recorder.Eventf(model, nil, corev1.EventTypeNormal, ReasonModelCacheReclaimWaiting, reclaimEventAction,
			"Waiting to remove the cached files: %s", why)
	}
	after := reclaimPollInterval
	if remaining > 0 && remaining < after {
		after = remaining
	}
	return ctrl.Result{RequeueAfter: after}
}

// releaseModel records what the reclaim did and removes the finalizer.
// removed and left are the cache claims' directories, copyLeft the
// controller's copy of a local source when that stays.
func (r *ModelReconciler) releaseModel(ctx context.Context, model *inferencev1alpha1.Model, removed, left []string, copyLeft string) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)
	if len(left) > 0 || copyLeft != "" {
		msg := "Released with cached files left behind: "
		if len(left) > 0 {
			msg += fmt.Sprintf("%s. Once nothing uses them, "+
				"`llmkube cache clear --orphaned -n %s` removes them from the shared and per-service cache claims; "+
				"on a claim named with modelCache.claimName, remove the directory by hand.",
				strings.Join(left, "; "), model.Namespace)
		}
		if copyLeft != "" {
			if len(left) > 0 {
				msg += " Also left: "
			}
			msg += copyLeft + "."
		}
		logger.Info(msg, "model", model.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(model, nil, corev1.EventTypeWarning, ReasonModelCacheLeftBehind, reclaimEventAction, "%s", msg)
		}
	}
	if len(removed) > 0 {
		msg := "The cached files are gone: " + strings.Join(removed, "; ")
		logger.Info(msg, "model", model.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(model, nil, corev1.EventTypeNormal, ReasonModelCacheReclaimed, reclaimEventAction, "%s", msg)
		}
	}
	return r.setReclaimFinalizer(ctx, model, false)
}

// stopOwnPrefetchJobs deletes the Model's prefetch Jobs that may still have a
// writer, and names the ones that have not gone yet: a downloader that
// outlives the removal would write the directory back.
func (r *ModelReconciler) stopOwnPrefetchJobs(ctx context.Context, model *inferencev1alpha1.Model) ([]string, error) {
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(model.Namespace), client.MatchingLabels{
		labelComponent:                "model-prefetch",
		"inference.llmkube.dev/model": model.Name,
	}); err != nil {
		return nil, err
	}
	var active []string
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if !metav1.IsControlledBy(job, model) || !prefetchJobActive(job) {
			continue
		}
		active = append(active, job.Name)
		if job.DeletionTimestamp != nil {
			continue
		}
		// Foreground: the Job's name, and so this check, outlive its pods.
		if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	sort.Strings(active)
	return active, nil
}

type reclaimJobState int

const (
	reclaimPending reclaimJobState = iota
	reclaimDone
	reclaimFailed
)

// reclaimJobName is the cleanup Job's name for a claim: one Job per claim,
// named by the claim's hash like a prefetch target's Job.
func reclaimJobName(model *inferencev1alpha1.Model, claim string) string {
	sum := sha256.Sum256([]byte(claim))
	return prefetchJobNameFor(model.Name, "-reclaim-"+hex.EncodeToString(sum[:])[:8])
}

// reconcileReclaimJob drives the cleanup Job of one claim and reports where
// it stands, with a detail for the event: why it is pending, or why it
// failed. Only a read error is returned as an error: a Job that cannot be
// created is a reason to wait, so the reclaim deadline still ends it, where a
// returned error would hand the Model to the workqueue's backoff.
func (r *ModelReconciler) reconcileReclaimJob(ctx context.Context, model *inferencev1alpha1.Model, t reclaimTarget, remaining time.Duration) (reclaimJobState, string, error) {
	name := reclaimJobName(model, t.claim)
	job, err := ownedPrefetchJob(ctx, r.Client, model, name)
	if err != nil {
		return reclaimPending, "", err
	}
	if job == nil {
		if remaining <= 0 {
			return reclaimPending, "no cleanup Job ran before the reclaim deadline", nil
		}
		return r.createReclaimJob(ctx, model, t, remaining)
	}
	switch {
	case job.DeletionTimestamp != nil:
		return reclaimPending, "cleanup Job " + name + " was stopped and is being replaced", nil
	case jobSucceeded(job):
		return reclaimDone, "", nil
	case jobFailed(job):
		return reclaimFailed, "cleanup Job " + name + " failed: " + r.reclaimJobDetail(ctx, job), nil
	default:
		return reclaimPending, "cleanup Job " + name + " has not finished: " + r.reclaimJobDetail(ctx, job), nil
	}
}

// createReclaimJob creates the cleanup Job of one claim.
func (r *ModelReconciler) createReclaimJob(ctx context.Context, model *inferencev1alpha1.Model, t reclaimTarget, remaining time.Duration) (reclaimJobState, string, error) {
	job := r.buildReclaimJob(model, t, remaining)
	if err := controllerutil.SetControllerReference(model, job, r.Scheme); err != nil {
		return reclaimPending, "", err
	}
	err := r.Create(ctx, job)
	switch {
	case err == nil:
		return reclaimPending, "cleanup Job " + job.Name + " created", nil
	case apierrors.IsAlreadyExists(err):
		// The cache has not seen a Job this controller just created, or the
		// name is taken by a Job that is not this Model's.
		existing := &batchv1.Job{}
		getErr := r.uncached().Get(ctx, client.ObjectKeyFromObject(job), existing)
		if getErr == nil && !metav1.IsControlledBy(existing, model) {
			return reclaimFailed, "a Job named " + job.Name + " that this Model does not own is in the way", nil
		}
		return reclaimPending, "cleanup Job " + job.Name + " created", nil
	case apierrors.IsInvalid(err):
		// The same template is refused again on every try.
		return reclaimFailed, "cleanup Job " + job.Name + " was refused: " + err.Error(), nil
	default:
		logf.FromContext(ctx).Info("Could not create the cleanup Job; trying again", "job", job.Name, "error", err.Error())
		return reclaimPending, "cleanup Job " + job.Name + " could not be created: " + err.Error(), nil
	}
}

// reclaimJobDetail says what the cleanup Job's pod reported: the termination
// message of a failed container, or what holds a pod that has not run.
func (r *ModelReconciler) reclaimJobDetail(ctx context.Context, job *batchv1.Job) string {
	detail := ""
	pods, err := r.fileListingPods(ctx, job)
	if err != nil {
		return "its pod could not be read"
	}
	for i := range pods {
		for _, s := range pods[i].Status.ContainerStatuses {
			if t := s.State.Terminated; t != nil && t.ExitCode != 0 {
				if msg := strings.TrimSpace(t.Message); msg != "" {
					return msg
				}
				return fmt.Sprintf("its pod exited %d (%s)", t.ExitCode, t.Reason)
			}
			if w := s.State.Waiting; w != nil && w.Reason != "" {
				detail = strings.TrimSpace(w.Reason + " " + w.Message)
			}
		}
		for _, c := range pods[i].Status.Conditions {
			if detail == "" && c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
				detail = strings.TrimSpace(c.Reason + " " + c.Message)
			}
		}
	}
	if detail == "" {
		for _, c := range job.Status.Conditions {
			if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
				detail = strings.TrimSpace(c.Reason + " " + c.Message)
			}
		}
	}
	if detail == "" {
		detail = "its pod has not reported"
	}
	return detail
}

// buildReclaimJob builds the Job that removes the target's cache directories
// from its claim. Every field the restricted Pod Security profile asks for is
// set, whatever --model-cache-prep says: nothing here needs root. It runs as
// the init image's uid, the owner of what the prefetch Job and a default
// serving pod's downloader wrote, so files a service wrote under its own
// runAsUser are not removable and end in the left-behind event. The Job's
// deadline is what is left of the reclaim deadline, which bounds a pod that
// never starts or a claim that never mounts.
func (r *ModelReconciler) buildReclaimJob(model *inferencev1alpha1.Model, t reclaimTarget, remaining time.Duration) *batchv1.Job {
	image := r.InitContainerImage
	if image == "" {
		image = defaultPrefetchImage
	}
	security := restrictedPrefetchSecurityContext(resolveInitContainerUser(r.InitContainerUser))
	security.ReadOnlyRootFilesystem = boolPtr(true)
	podSecurity := &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if r.DefaultFSGroup > 0 {
		fs := r.DefaultFSGroup
		podSecurity.FSGroup = &fs
		podSecurity.FSGroupChangePolicy = fsGroupChangeOnRootMismatch()
	}
	deadline := int64(remaining / time.Second)
	if deadline < 1 {
		deadline = 1
	}
	backoff := int32(0)
	// The paths go on the pod as well: a pod can outlive its Job, and a
	// prefetch has to see what that pod removes (activeStager).
	paths := map[string]string{annotationReclaimPaths: strings.Join(t.paths, ",")}
	labels := map[string]string{
		"app.kubernetes.io/name":       "llmkube",
		labelComponent:                 reclaimComponent,
		"app.kubernetes.io/managed-by": "llmkube-controller",
		"inference.llmkube.dev/model":  model.Name,
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        reclaimJobName(model, t.claim),
			Namespace:   model.Namespace,
			Labels:      labels,
			Annotations: paths,
		},
		Spec: batchv1.JobSpec{
			// One attempt: a removal that failed on permissions fails again.
			// No TTL: the Model owns the Job, so the Job goes when the Model
			// is released.
			BackoffLimit:          &backoff,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						labelComponent:                reclaimComponent,
						"inference.llmkube.dev/model": model.Name,
					},
					Annotations: paths,
				},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: boolPtr(false),
					SecurityContext:              podSecurity,
					// A node-pinned claim is reachable only where the prefetch
					// was allowed to run, so the cleanup takes its placement.
					NodeSelector: model.Spec.PrefetchNodeSelector,
					Tolerations:  model.Spec.PrefetchTolerations,
					Affinity:     model.Spec.PrefetchAffinity,
					Containers: []corev1.Container{{
						Name:    reclaimContainer,
						Image:   image,
						Command: []string{"sh", "-c", cachekey.ReclaimScript(t.paths)},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
						SecurityContext:          security,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						VolumeMounts:             []corev1.VolumeMount{{Name: reclaimVolume, MountPath: reclaimMountPath}},
					}},
					Volumes: []corev1.Volume{{Name: reclaimVolume, VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: t.claim},
					}}},
				},
			},
		},
	}
}

// reclaimRemoves reports whether a cleanup Job or pod with these annotations
// removes cacheDir.
func reclaimRemoves(annotations map[string]string, cacheDir string) bool {
	for _, path := range strings.Split(annotations[annotationReclaimPaths], ",") {
		if path == cacheDir {
			return true
		}
	}
	return false
}
