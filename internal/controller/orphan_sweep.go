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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

// The orphan cache sweep (#2169): an opt-in pass that removes the cache
// directories no Model references, once they have been unreferenced for the
// grace period.
const (
	// AnnotationOrphanFirstSeen is the annotation on a cache claim that holds
	// the sweep's grace clock: a JSON object mapping a cache key to the time
	// it was first seen referenced by no Model. It is on the claim so that a
	// controller restart does not start the grace period over, and it goes
	// with the claim.
	AnnotationOrphanFirstSeen = "inference.llmkube.dev/orphan-cache-first-seen"
	// AnnotationOrphanLastLook is the annotation on a cache claim with the
	// time of the sweep's latest look at it. The grace clock counts only
	// while the sweep keeps looking: a Model can reference an entry and be
	// deleted again while nothing looks (the sweep turned off, the
	// controller down, a claim that could not be listed), and the entry
	// would then be removed on a time it was not orphaned for. When the
	// latest look is longer ago than three passes, every clock of the claim
	// starts over.
	AnnotationOrphanLastLook = "inference.llmkube.dev/orphan-cache-last-look"

	// ReasonOrphanCacheFound is the Normal event of a cache entry first seen
	// referenced by no Model.
	ReasonOrphanCacheFound = "OrphanCacheFound"
	// ReasonOrphanCacheReclaimed is the Normal event of an orphaned cache
	// entry the sweep removed.
	ReasonOrphanCacheReclaimed = "OrphanCacheReclaimed"
	// ReasonOrphanCacheWaiting is the Normal event of an orphaned cache entry
	// that is due but still in use.
	ReasonOrphanCacheWaiting = "OrphanCacheWaiting"
	// ReasonOrphanCacheLeftBehind is the Warning event of an orphaned cache
	// entry the sweep could not remove.
	ReasonOrphanCacheLeftBehind = "OrphanCacheLeftBehind"

	orphanSweepEventAction = "Sweep"

	// orphanListComponent labels the sweep's listing Job and its pod. The
	// removal Job carries reclaimComponent and the reclaim-paths annotation
	// instead, so a prefetch that would write a directory waits for it the
	// way it waits for a Model's cleanup Job (activeStager).
	orphanListComponent = "model-cache-sweep"
	// cacheClaimComponent is the component label of the operator's cache
	// claims.
	cacheClaimComponent = "model-cache"
	// labelOrphanSweep marks both of the sweep's Jobs and their pods.
	labelOrphanSweep = "inference.llmkube.dev/orphan-sweep"

	orphanListJobPrefix  = "llmkube-orphan-list-"
	orphanSweepJobPrefix = "llmkube-orphan-sweep-"

	orphanSweepMinInterval = time.Minute
	orphanSweepMaxInterval = time.Hour
	// orphanJobDeadline bounds one of the sweep's Jobs: a pod that never
	// starts, a claim that never mounts.
	orphanJobDeadline = 5 * time.Minute
	orphanJobPoll     = 2 * time.Second
	// orphanJobTTL removes a finished Job the controller did not get to
	// delete itself: one a restart left.
	orphanJobTTL = 10 * time.Minute
	// orphanLockedTimeout bounds the reads and the Job creation the sweep
	// does while it holds the Model controller's stager lock, so a call that
	// hangs cannot hold up every prefetch.
	orphanLockedTimeout = 30 * time.Second
	// orphanLookGaps is how many passes may be missed before the clocks of a
	// claim start over (AnnotationOrphanLastLook).
	orphanLookGaps = 3
	// orphanMaxClocks is how many entries of one claim the grace clock
	// holds: about 45 bytes each in an annotation, of which an object holds
	// 256 KiB in all. Entries beyond it get a clock when earlier ones are
	// gone.
	orphanMaxClocks = 2000
	// orphanEventListed is how many entries one event names.
	orphanEventListed = 5
)

// OrphanSweepInterval is how often the sweep runs for a grace period: a
// quarter of it, so an entry is removed at most that long after it is due,
// and never more often than once a minute or less often than once an hour.
func OrphanSweepInterval(grace time.Duration) time.Duration {
	interval := grace / 4
	if interval < orphanSweepMinInterval {
		return orphanSweepMinInterval
	}
	if interval > orphanSweepMaxInterval {
		return orphanSweepMaxInterval
	}
	return interval
}

// OrphanSweeper is the manager Runnable that runs the orphan cache sweep. It
// needs leader election: only the leader removes anything.
//
// For each operator-managed cache claim it lists the cache-key directories
// from a short Job in the claim's namespace, since the controller mounts at
// most one claim itself, and records on the claim when each orphaned one was
// first seen. An entry that has been orphaned for the whole grace period, and
// that no pod is using, is removed by a second Job running as
// --init-container-user, the uid that wrote the files. A claim an
// InferenceService or a Model brings with spec.modelCache.claimName is never
// swept: a second pod on a ReadWriteOnce claim the user owns can stall it.
type OrphanSweeper struct {
	Client client.Client
	// APIReader reads uncached, so a Model created a moment ago is seen
	// before anything is removed. Nil falls back to Client (tests).
	APIReader client.Reader
	Recorder  events.EventRecorder
	Log       logr.Logger

	// GracePeriod (--orphan-cache-grace-period) is how long an entry must
	// stay referenced by no Model before it is removed. The sweep is not
	// started with zero.
	GracePeriod time.Duration
	// Interval is the time between passes; zero means
	// OrphanSweepInterval(GracePeriod).
	Interval time.Duration

	// ControllerClaim is the claim the controller pod mounts at
	// ControllerCachePath (--model-cache-path), zero when it mounts none
	// there. The controller's copy of a local source is on it, keyed by the
	// source of a Model that can be in any namespace, so for this claim the
	// local-source Models of every namespace count as references, and what
	// the removal Job cannot remove there (the controller's own files) the
	// controller removes itself.
	//
	// It is read from ControllerPod, the controller's own pod, before the
	// first pass: the chart names the claim after the release, or takes an
	// existing one. Until that pod has been read no claim of its namespace is
	// swept, since any of them could be the one.
	ControllerClaim     types.NamespacedName
	ControllerCachePath string
	ControllerPod       types.NamespacedName

	InitContainerImage string
	InitContainerUser  int64
	DefaultFSGroup     int64

	// StagerStart is the lock the Model controller holds while it looks for a
	// writer of a cache directory and creates a prefetch or cleanup Job
	// (ModelReconciler.StagerStartLocker). The sweep holds it from its last
	// read of the Models to the creation of the removal Job: a prefetch then
	// either finds that Job and waits for it, or its Model was there to be
	// read. Nil takes no lock (tests).
	StagerStart sync.Locker
	// LocalCopyLock returns the Model controller's lock of its copy of the
	// local source with a cache key (ModelReconciler.LocalCopyLock). The
	// sweep takes it exclusively to remove such a copy, as the reclaim of a
	// deleted Model does. Nil takes no lock (tests).
	LocalCopyLock func(key string) *sync.RWMutex

	// Test seams.
	lockedTimeout time.Duration
	now           func() time.Time
	poll          time.Duration
	runJob        func(ctx context.Context, job *batchv1.Job) (string, error)

	// known holds, per claim, the orphaned entries this process has seen in
	// a listing before. An entry is removed only when it is one of them: the
	// look in which this process first sees an entry only records it, so a
	// restart by itself never removes anything.
	known map[types.NamespacedName]map[string]bool
	// pass counts the passes of this process, and looked holds the pass that
	// last recorded each claim: a claim this process looked at on its
	// previous pass has clocks that count, however long that pass took.
	pass   int
	looked map[types.NamespacedName]int
	// leftBefore holds, per claim, the entries a removal Job could not
	// remove. They are tried after the others, so that they never fill the
	// removal Jobs and keep the rest waiting.
	leftBefore map[types.NamespacedName]map[string]bool
	// claimRead is true once ControllerClaim has been read from ControllerPod.
	claimRead bool
	// resume holds, for a claim with more cache-key directories than one
	// listing reports, the last name the latest listing reached: the next
	// pass lists from there, so every entry is reached in turn.
	resume map[types.NamespacedName]string
}

// What the sweep calls. The Model and InferenceService controllers hold the
// same rules; they are named here so the sweep does not depend on theirs.
// +kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;patch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;create;delete
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=models;inferenceservices,verbs=list
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// NeedLeaderElection keeps the sweep on the leader: two controllers must not
// both run cleanup Jobs on one claim.
func (s *OrphanSweeper) NeedLeaderElection() bool { return true }

// Start runs a pass at once and then one every Interval, until ctx is done.
func (s *OrphanSweeper) Start(ctx context.Context) error {
	interval := s.interval()
	s.Log.Info("orphan cache sweep started", "gracePeriod", s.GracePeriod.String(), "interval", interval.String())
	s.Sweep(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.Sweep(ctx)
		}
	}
}

func (s *OrphanSweeper) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return OrphanSweepInterval(s.GracePeriod)
}

// maxLookGap is how long ago the latest look at a claim may be for its
// clocks to count.
func (s *OrphanSweeper) maxLookGap() time.Duration {
	return orphanLookGaps * s.interval()
}

// lockedFor is how long the step under the stager lock may take.
func (s *OrphanSweeper) lockedFor() time.Duration {
	if s.lockedTimeout > 0 {
		return s.lockedTimeout
	}
	return orphanLockedTimeout
}

func (s *OrphanSweeper) reader() client.Reader {
	if s.APIReader != nil {
		return s.APIReader
	}
	return s.Client
}

func (s *OrphanSweeper) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Sweep is one pass over every cache claim. A claim that fails is logged and
// tried again on the next pass; it does not hold the others.
func (s *OrphanSweeper) Sweep(ctx context.Context) {
	s.pass++
	claims, err := s.cacheClaims(ctx)
	if err != nil {
		s.Log.Error(err, "orphan cache sweep: listing the cache claims failed")
		return
	}
	unread := s.readControllerClaim(ctx)
	if unread != nil {
		s.Log.Error(unread, "orphan cache sweep: the claim the controller mounts is not known; its namespace is skipped",
			"namespace", s.ControllerPod.Namespace, "pod", s.ControllerPod.Name)
	}
	for i := range claims {
		if ctx.Err() != nil {
			return
		}
		if unread != nil && claims[i].Namespace == s.ControllerPod.Namespace {
			continue
		}
		if err := s.sweepClaim(ctx, &claims[i]); err != nil {
			s.Log.Error(err, "orphan cache sweep: claim skipped",
				"namespace", claims[i].Namespace, "claim", claims[i].Name)
		}
	}
}

// readControllerClaim sets ControllerClaim from the controller's own pod: the
// claim of the volume a container mounts at ControllerCachePath, or none when
// that volume is not a claim. It reads the pod until it has succeeded once.
func (s *OrphanSweeper) readControllerClaim(ctx context.Context) error {
	if s.claimRead || s.ControllerPod.Name == "" || s.ControllerCachePath == "" {
		return nil
	}
	pod := &corev1.Pod{}
	if err := s.reader().Get(ctx, s.ControllerPod, pod); err != nil {
		return err
	}
	volume := ""
	for _, c := range pod.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if filepath.Clean(m.MountPath) == filepath.Clean(s.ControllerCachePath) {
				volume = m.Name
			}
		}
	}
	s.ControllerClaim = types.NamespacedName{}
	for _, v := range pod.Spec.Volumes {
		if v.Name == volume && v.PersistentVolumeClaim != nil {
			s.ControllerClaim = types.NamespacedName{Namespace: pod.Namespace, Name: v.PersistentVolumeClaim.ClaimName}
		}
	}
	s.claimRead = true
	s.Log.Info("orphan cache sweep: the claim the controller mounts", "path", s.ControllerCachePath,
		"namespace", s.ControllerClaim.Namespace, "claim", s.ControllerClaim.Name)
	return nil
}

// cacheClaims returns the claims the sweep acts on, sorted: every claim with
// the operator's model-cache label and every shared cache claim by name (one
// that predates the label), less the claims an InferenceService or a Model
// names with spec.modelCache.claimName.
func (s *OrphanSweeper) cacheClaims(ctx context.Context) ([]corev1.PersistentVolumeClaim, error) {
	reader := s.reader()
	found := map[types.NamespacedName]corev1.PersistentVolumeClaim{}
	labeled := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, labeled, client.MatchingLabels{labelComponent: cacheClaimComponent}); err != nil {
		return nil, err
	}
	shared := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, shared, client.MatchingFieldsSelector{
		Selector: fields.OneTermEqualSelector("metadata.name", ModelCachePVCName),
	}); err != nil {
		return nil, err
	}
	for _, list := range []*corev1.PersistentVolumeClaimList{labeled, shared} {
		for i := range list.Items {
			pvc := list.Items[i]
			if pvc.DeletionTimestamp == nil {
				found[client.ObjectKeyFromObject(&pvc)] = pvc
			}
		}
	}

	services := &inferencev1alpha1.InferenceServiceList{}
	if err := reader.List(ctx, services); err != nil {
		return nil, err
	}
	for i := range services.Items {
		if mc := services.Items[i].Spec.ModelCache; mc != nil && mc.ClaimName != "" {
			delete(found, types.NamespacedName{Namespace: services.Items[i].Namespace, Name: mc.ClaimName})
		}
	}
	models := &inferencev1alpha1.ModelList{}
	if err := reader.List(ctx, models); err != nil {
		return nil, err
	}
	for i := range models.Items {
		if mc := models.Items[i].Spec.ModelCache; mc != nil && mc.ClaimName != "" {
			delete(found, types.NamespacedName{Namespace: models.Items[i].Namespace, Name: mc.ClaimName})
		}
	}

	claims := make([]corev1.PersistentVolumeClaim, 0, len(found))
	for _, pvc := range found {
		claims = append(claims, pvc)
	}
	sort.Slice(claims, func(i, j int) bool {
		if claims[i].Namespace != claims[j].Namespace {
			return claims[i].Namespace < claims[j].Namespace
		}
		return claims[i].Name < claims[j].Name
	})
	return claims, nil
}

// referencedKeys is the set of cache keys something references on pvc:
// cachekey.ReferencedKeys of the namespace's Models, the rule the CLI's
// `cache clear --orphaned` uses, the other keys those Models can hold files
// under (addHeldKeys), and for the controller's own claim the keys of the
// local-source Models of every namespace as well.
func (s *OrphanSweeper) referencedKeys(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (map[string]bool, []inferencev1alpha1.Model, error) {
	models := &inferencev1alpha1.ModelList{}
	if err := s.reader().List(ctx, models, client.InNamespace(pvc.Namespace)); err != nil {
		return nil, nil, err
	}
	keys := cachekey.ReferencedKeys(models.Items)
	for i := range models.Items {
		addHeldKeys(keys, &models.Items[i])
	}
	if s.ControllerClaim.Name != "" && client.ObjectKeyFromObject(pvc) == s.ControllerClaim {
		all := &inferencev1alpha1.ModelList{}
		if err := s.reader().List(ctx, all); err != nil {
			return nil, nil, err
		}
		for i := range all.Items {
			if key := cachekey.LocalCopyKey(&all.Items[i]); key != "" {
				keys[key] = true
			}
		}
	}
	return keys, models.Items, nil
}

// addHeldKeys adds the keys model can hold files under beside the one it
// resolves to: the key its source derives, which covers a Model the
// controller has not written a status for yet, and the keys its prefetch
// entries recorded. The reclaim of a deleted Model counts the same keys
// (sharesCacheKey). The sweep so keeps more than `cache clear --orphaned`
// removes, never less.
func addHeldKeys(keys map[string]bool, model *inferencev1alpha1.Model) {
	if key := cachekey.ModelSourceKey(model); cachekey.IsKey(key) {
		keys[key] = true
	}
	for _, entry := range model.Status.Prefetch {
		if cachekey.IsKey(entry.CacheKey) {
			keys[entry.CacheKey] = true
		}
	}
}

// firstSeen reads the grace clock from the claim. An entry that does not
// parse is dropped: its clock starts over, which only keeps the entry longer.
// stale is true when there are clocks and the sweep's latest look at the
// claim is unknown or longer ago than maxGap (AnnotationOrphanLastLook).
func firstSeen(pvc *corev1.PersistentVolumeClaim, now time.Time, maxGap time.Duration) (seen map[string]time.Time, stale bool) {
	seen = map[string]time.Time{}
	raw := map[string]string{}
	if err := json.Unmarshal([]byte(pvc.Annotations[AnnotationOrphanFirstSeen]), &raw); err != nil {
		return seen, false
	}
	for key, at := range raw {
		if t, err := time.Parse(time.RFC3339, at); err == nil && cachekey.IsKey(key) {
			seen[key] = t
		}
	}
	looked, err := time.Parse(time.RFC3339, pvc.Annotations[AnnotationOrphanLastLook])
	return seen, len(seen) > 0 && (err != nil || now.Sub(looked) > maxGap)
}

// setFirstSeen writes the grace clock and the time of this look to the claim,
// or removes both annotations when there is nothing to remember.
func (s *OrphanSweeper) setFirstSeen(ctx context.Context, pvc *corev1.PersistentVolumeClaim, seen map[string]time.Time, now time.Time) error {
	value, looked := "", ""
	if len(seen) > 0 {
		raw := make(map[string]string, len(seen))
		for key, at := range seen {
			raw[key] = at.UTC().Format(time.RFC3339)
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		value, looked = string(encoded), now.UTC().Format(time.RFC3339)
	}
	if pvc.Annotations[AnnotationOrphanFirstSeen] == value && pvc.Annotations[AnnotationOrphanLastLook] == looked {
		return nil
	}
	base := pvc.DeepCopy()
	if pvc.Annotations == nil {
		pvc.Annotations = map[string]string{}
	}
	for name, v := range map[string]string{AnnotationOrphanFirstSeen: value, AnnotationOrphanLastLook: looked} {
		if v == "" {
			delete(pvc.Annotations, name)
		} else {
			pvc.Annotations[name] = v
		}
	}
	return s.Client.Patch(ctx, pvc, client.MergeFrom(base))
}

// clocks returns the grace clocks of pvc that count at now: none when the
// claim was not looked at for too long.
func (s *OrphanSweeper) clocks(pvc *corev1.PersistentVolumeClaim, now time.Time) map[string]time.Time {
	seen, stale := firstSeen(pvc, now, s.maxLookGap())
	if last, ok := s.looked[client.ObjectKeyFromObject(pvc)]; ok && last == s.pass-1 {
		// This process looked at the claim on its previous pass: nothing
		// was missed, however long the pass took.
		stale = false
	}
	if !stale {
		return seen
	}
	// The clocks are from before a gap and say nothing about what the
	// entries were during it.
	s.Log.Info("orphan cache sweep: the claim was not looked at for too long, its grace clocks start over",
		"namespace", pvc.Namespace, "claim", pvc.Name, "lastLook", pvc.Annotations[AnnotationOrphanLastLook],
		"limit", s.maxLookGap().String())
	return map[string]time.Time{}
}

// seenBefore notes that this pass recorded the claim id, and returns the due
// entries this process had seen orphaned in an earlier listing: only those
// are removed. The orphans of this listing that have a clock in next are
// known from now on.
func (s *OrphanSweeper) seenBefore(id types.NamespacedName, next map[string]time.Time, orphans, due []string) []string {
	if s.looked == nil {
		s.looked = map[types.NamespacedName]int{}
	}
	s.looked[id] = s.pass
	before := s.known[id]
	known := map[string]bool{}
	for key := range next {
		if before[key] {
			known[key] = true
		}
	}
	for _, key := range orphans {
		if _, clocked := next[key]; clocked {
			known[key] = true
		}
	}
	if s.known == nil {
		s.known = map[types.NamespacedName]map[string]bool{}
	}
	s.known[id] = known
	var ripe []string
	for _, key := range due {
		if before[key] {
			ripe = append(ripe, key)
		}
	}
	return ripe
}

// sweepClaim is one pass over one claim: list, record, and remove what is due.
func (s *OrphanSweeper) sweepClaim(ctx context.Context, pvc *corev1.PersistentVolumeClaim) error {
	if pvc.Status.Phase != corev1.ClaimBound {
		// A claim that is not bound holds nothing, and where the volume is
		// made for the first pod, a Job on it would make one.
		return nil
	}
	id := client.ObjectKeyFromObject(pvc)
	pods, err := s.claimPods(ctx, pvc)
	if err != nil {
		return err
	}
	node, ok := placement(pvc, pods)
	if !ok {
		// A ReadWriteOncePod claim with a pod on it admits no second pod.
		// It is looked at when it is free; by then its clocks may be older
		// than the look gap allows and start over.
		return nil
	}

	after := s.resume[id]
	message, err := s.run(ctx, s.buildListJob(pvc, node, after))
	if err != nil {
		return fmt.Errorf("listing the cache entries: %w", err)
	}
	names, more, ok := cachekey.ParseList(message)
	if !ok {
		return fmt.Errorf("listing the cache entries: the listing pod reported %q", message)
	}
	// The listing covers the names after `after`, up to its last one when it
	// was cut short and to the end otherwise.
	last := ""
	if more && len(names) > 0 {
		last = names[len(names)-1]
	}
	listed := func(key string) bool { return key > after && (last == "" || key <= last) }

	referenced, _, err := s.referencedKeys(ctx, pvc)
	if err != nil {
		return err
	}
	orphans, _ := cachekey.Orphaned(names, referenced)

	now := s.clock()
	seen := s.clocks(pvc, now)
	next := map[string]time.Time{}
	for key, at := range seen {
		// An entry this listing did not cover keeps its clock, unless a
		// Model references it again. One it covered and did not report is
		// gone from the claim, and so is its clock.
		if !listed(key) && !referenced[key] {
			next[key] = at
		}
	}
	var due, found []string
	for _, key := range orphans {
		at, known := seen[key]
		if !known {
			if len(next) >= orphanMaxClocks {
				continue
			}
			at = now
			found = append(found, key)
		}
		next[key] = at
		if now.Sub(at) >= s.GracePeriod {
			due = append(due, key)
		}
	}
	if err := s.setFirstSeen(ctx, pvc, next, now); err != nil {
		return fmt.Errorf("recording the orphaned entries: %w", err)
	}
	s.foundEvent(pvc, found)
	if s.resume == nil {
		s.resume = map[types.NamespacedName]string{}
	}
	if last != "" {
		s.resume[id] = last
	} else {
		delete(s.resume, id)
	}
	due = s.seenBefore(id, next, orphans, due)
	if len(due) == 0 {
		return nil
	}

	// What a removal that failed half way did remove is recorded all the same.
	removed, removeErr := s.remove(ctx, pvc, node, due)
	for _, key := range removed {
		delete(next, key)
	}
	return errors.Join(removeErr, s.setFirstSeen(ctx, pvc, next, now))
}

// someOf joins the first orphanEventListed of items and says how many more
// there are.
func someOf(items []string) string {
	named := strings.Join(items[:min(len(items), orphanEventListed)], ", ")
	if rest := len(items) - orphanEventListed; rest > 0 {
		named += fmt.Sprintf(" and %d more", rest)
	}
	return named
}

// foundEvent is the one Normal event of a pass for the entries of a claim
// first seen referenced by no Model. One event a pass and reason, not one an
// entry: Kubernetes folds events on one object that differ only in their
// text into the first of them.
func (s *OrphanSweeper) foundEvent(pvc *corev1.PersistentVolumeClaim, found []string) {
	switch {
	case len(found) == 0:
	case len(found) == 1:
		s.event(pvc, corev1.EventTypeNormal, ReasonOrphanCacheFound,
			"Cache entry %s on claim %s is referenced by no Model; it is removed after %s unless a Model references it again",
			found[0], pvc.Name, s.GracePeriod)
	default:
		s.event(pvc, corev1.EventTypeNormal, ReasonOrphanCacheFound,
			"%d cache entries on claim %s are referenced by no Model (%s); each is removed after %s unless a Model references it again",
			len(found), pvc.Name, someOf(found), s.GracePeriod)
	}
}

// sizeText is a size for an event, in whole binary units: the bytes the
// controller counts itself print like the kibibytes a Job reports.
func sizeText(bytes int64) string {
	return resource.NewQuantity((bytes+1023)/1024*1024, resource.BinarySI).String()
}

// removal is what one pass did with the due entries of a claim.
type removal struct {
	// gone are the keys that are no longer on the claim.
	gone []string
	// removed describes each entry that was removed, with its size; bytes is
	// their sum.
	removed []string
	bytes   int64
	// waiting describes each entry that is in use, with what uses it.
	waiting []string
	// left are the keys the removal Job could not remove.
	left []string
}

// took records the removal of the entry key with size bytes, by the Job or
// by the controller itself.
func (s *OrphanSweeper) took(r *removal, pvc *corev1.PersistentVolumeClaim, key string, size int64, by string) {
	r.gone = append(r.gone, key)
	r.bytes += size
	text := sizeText(size)
	if by == removedByController {
		text += ", by the controller"
	}
	r.removed = append(r.removed, key+" ("+text+")")
	metrics.ModelCacheOrphanReclaimedBytesTotal.WithLabelValues(pvc.Namespace, pvc.Name).Add(float64(size))
	// The log has a line per entry; the events of a pass name only some.
	s.Log.Info("orphan cache sweep: removed an orphaned cache entry",
		"namespace", pvc.Namespace, "claim", pvc.Name, "key", key, "bytes", size, "by", by)
}

const (
	removedByJob        = "job"
	removedByController = "controller"
)

// report sends the events of a pass over a claim: at most one for the
// entries it removed, one for those in use, one for those it could not
// remove.
func (s *OrphanSweeper) report(pvc *corev1.PersistentVolumeClaim, r *removal) {
	switch {
	case len(r.removed) == 1:
		s.event(pvc, corev1.EventTypeNormal, ReasonOrphanCacheReclaimed,
			"Removed orphaned cache entry %s from claim %s", r.removed[0], pvc.Name)
	case len(r.removed) > 1:
		s.event(pvc, corev1.EventTypeNormal, ReasonOrphanCacheReclaimed,
			"Removed %d orphaned cache entries (%s in all) from claim %s: %s", len(r.removed),
			sizeText(r.bytes), pvc.Name, someOf(r.removed))
	}
	switch {
	case len(r.waiting) == 1:
		s.event(pvc, corev1.EventTypeNormal, ReasonOrphanCacheWaiting,
			"Orphaned cache entry %s on claim %s is kept", r.waiting[0], pvc.Name)
	case len(r.waiting) > 1:
		s.event(pvc, corev1.EventTypeNormal, ReasonOrphanCacheWaiting,
			"%d orphaned cache entries on claim %s are kept: %s", len(r.waiting), pvc.Name, someOf(r.waiting))
	}
	const leftAdvice = "It runs as --init-container-user and removes what that user may; " +
		"`llmkube cache clear --orphaned -n %s` removes the rest"
	switch {
	case len(r.left) == 1:
		s.event(pvc, corev1.EventTypeWarning, ReasonOrphanCacheLeftBehind,
			"The cleanup Job could not remove orphaned cache entry %s from claim %s. "+leftAdvice,
			r.left[0], pvc.Name, pvc.Namespace)
	case len(r.left) > 1:
		s.event(pvc, corev1.EventTypeWarning, ReasonOrphanCacheLeftBehind,
			"The cleanup Job could not remove %d orphaned cache entries from claim %s (%s). "+leftAdvice,
			len(r.left), pvc.Name, someOf(r.left), pvc.Namespace)
	}
}

// remove removes the due entries that are still orphaned and not in use, and
// returns the keys that are gone, also when it fails after some were removed.
func (s *OrphanSweeper) remove(ctx context.Context, pvc *corev1.PersistentVolumeClaim, node string, due []string) ([]string, error) {
	// A removal Job left by an earlier pass goes first, outside the lock
	// below: its deletion can take as long as its pod does to stop.
	if err := s.clearJob(ctx, types.NamespacedName{
		Namespace: pvc.Namespace, Name: orphanJobName(orphanSweepJobPrefix, pvc.Name),
	}); err != nil {
		return nil, err
	}
	r := &removal{}
	err := s.removeDue(ctx, pvc, node, due, r)
	s.report(pvc, r)
	return r.gone, err
}

func (s *OrphanSweeper) removeDue(ctx context.Context, pvc *corev1.PersistentVolumeClaim, node string, due []string, r *removal) error {
	// Everything is read again, uncached, right before the removal: a Model
	// created since the listing references its entry again, and a pod or a
	// Job started since may read one. The reads, the controller's own
	// removals and the creation of the Job are one step against the Model
	// controller's start of a prefetch, and bounded, so a call that hangs
	// does not hold that lock.
	unlock := s.lockStagerStart()
	defer unlock()
	locked, cancel := context.WithTimeout(ctx, s.lockedFor())
	defer cancel()
	referenced, models, err := s.referencedKeys(locked, pvc)
	if err != nil {
		return err
	}
	pods, err := s.claimPods(locked, pvc)
	if err != nil {
		return err
	}
	jobs, err := s.claimJobs(locked, pvc)
	if err != nil {
		return err
	}
	id := client.ObjectKeyFromObject(pvc)
	ours := s.ControllerClaim.Name != "" && id == s.ControllerClaim
	// The entries a Job could not remove before go last: they are tried
	// again, but never in place of one that has not been tried.
	stuck := s.leftBefore[id]
	sort.SliceStable(due, func(i, j int) bool { return !stuck[due[i]] && stuck[due[j]] })
	defer func() {
		left := map[string]bool{}
		for key := range stuck {
			left[key] = true
		}
		for _, key := range r.gone {
			delete(left, key)
		}
		for _, key := range r.left {
			left[key] = true
		}
		if s.leftBefore == nil {
			s.leftBefore = map[types.NamespacedName]map[string]bool{}
		}
		s.leftBefore[id] = left
	}()
	var paths []string
	keyOf := map[string]string{}
	// One pass takes at most cachekey.MaxSwept entries of a claim, whoever
	// removes them: what the controller removes itself is under the lock.
	taken := 0
	for _, key := range due {
		if referenced[key] || taken == cachekey.MaxSwept {
			continue
		}
		if user := orphanUser(pods, jobs, models, key); user != "" {
			r.waiting = append(r.waiting, key+" ("+user+")")
			continue
		}
		if ours {
			// On the claim the controller mounts, the controller removes
			// what it can itself, under the lock of its copy, before any
			// Job: the entry may be its copy of a local source, which a
			// reconcile of a Model created a moment ago could be reading,
			// and no Job waits for that lock. What the controller cannot
			// remove is not its copy and goes to the Job.
			size, outcome := s.removeControllerCopy(locked, pvc, key)
			if outcome == copyRemoved {
				s.took(r, pvc, key, size, removedByController)
				taken++
			}
			if outcome != copyNotOurs {
				continue
			}
		}
		taken++
		entry := reclaimMountPath + "/" + key
		paths = append(paths, entry)
		keyOf[entry] = key
	}
	if len(paths) == 0 {
		return nil
	}

	job := s.buildSweepJob(pvc, node, paths)
	if err := s.startJob(locked, job); err != nil {
		// A create that failed here may have reached the server all the
		// same: no Job may run that nobody reads the report of.
		s.dropJob(job)
		return fmt.Errorf("removing the orphaned entries: %w", err)
	}
	unlock()
	// A Job that failed has still reported what it removed until then.
	message, jobErr := s.finishJob(ctx, job)
	result := cachekey.ParseSweep(message, paths)
	absent := map[string]bool{}
	for _, entry := range result.Absent {
		absent[entry] = true
	}
	for _, entry := range paths {
		if size, removed := result.Removed[entry]; removed {
			s.took(r, pvc, keyOf[entry], size, removedByJob)
		} else if absent[entry] {
			r.gone = append(r.gone, keyOf[entry])
		}
		// A path the pod did not report keeps its clock and is tried again.
	}
	for _, entry := range result.Left {
		r.left = append(r.left, keyOf[entry])
	}
	if jobErr != nil {
		return fmt.Errorf("removing the orphaned entries: %w", jobErr)
	}
	return nil
}

// What removeControllerCopy did.
const (
	copyNotOurs = iota
	copyKept
	copyRemoved
)

// removeControllerCopy removes <ControllerCachePath>/<key> on the claim the
// controller mounts there, and returns the bytes it held. The Models are read
// once more under the lock the Model controller holds while it reads or
// writes its copy of a local source: a Model created a moment ago keeps the
// copy (copyKept), and so does a copy a reconcile is working on. copyNotOurs
// is a directory the controller does not see or could not remove.
func (s *OrphanSweeper) removeControllerCopy(ctx context.Context, pvc *corev1.PersistentVolumeClaim, key string) (int64, int) {
	if s.ControllerCachePath == "" || !cachekey.IsKey(key) {
		return 0, copyNotOurs
	}
	dir := filepath.Join(s.ControllerCachePath, key)
	if _, err := os.Lstat(dir); err != nil {
		return 0, copyNotOurs
	}
	if s.LocalCopyLock != nil {
		lock := s.LocalCopyLock(key)
		if !lock.TryLock() {
			return 0, copyKept
		}
		defer lock.Unlock()
	}
	referenced, _, err := s.referencedKeys(ctx, pvc)
	if err != nil || referenced[key] {
		return 0, copyKept
	}
	size := treeSize(dir)
	if err := os.RemoveAll(dir); err != nil {
		return 0, copyNotOurs
	}
	return size, copyRemoved
}

// treeSize is the sum of the sizes of the files under dir, as far as they
// can be read.
func treeSize(dir string) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			size += info.Size()
		}
		return nil
	})
	return size
}

// lockStagerStart takes StagerStart and returns what releases it, once.
func (s *OrphanSweeper) lockStagerStart() func() {
	if s.StagerStart == nil {
		return func() {}
	}
	s.StagerStart.Lock()
	var once sync.Once
	return func() { once.Do(s.StagerStart.Unlock) }
}

func (s *OrphanSweeper) event(pvc *corev1.PersistentVolumeClaim, eventType, reason, format string, args ...any) {
	if s.Recorder != nil {
		s.Recorder.Eventf(pvc, nil, eventType, reason, orphanSweepEventAction, format, args...)
	}
}

// claimPods returns the pods that have pvc mounted and have not stopped,
// without the sweep's own.
func (s *OrphanSweeper) claimPods(ctx context.Context, pvc *corev1.PersistentVolumeClaim) ([]corev1.Pod, error) {
	list := &corev1.PodList{}
	if err := s.reader().List(ctx, list, client.InNamespace(pvc.Namespace)); err != nil {
		return nil, err
	}
	var pods []corev1.Pod
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
			pod.Labels[labelOrphanSweep] != "" {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name {
				pods = append(pods, *pod)
				break
			}
		}
	}
	return pods, nil
}

// claimJobs returns the Jobs whose pods mount pvc and that may still have
// one running or to come, without the sweep's own: a Job counts before its
// pod exists.
func (s *OrphanSweeper) claimJobs(ctx context.Context, pvc *corev1.PersistentVolumeClaim) ([]batchv1.Job, error) {
	list := &batchv1.JobList{}
	if err := s.reader().List(ctx, list, client.InNamespace(pvc.Namespace)); err != nil {
		return nil, err
	}
	var jobs []batchv1.Job
	for i := range list.Items {
		job := &list.Items[i]
		if job.Labels[labelOrphanSweep] != "" || !prefetchJobActive(job) {
			continue
		}
		for _, v := range job.Spec.Template.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc.Name {
				jobs = append(jobs, *job)
				break
			}
		}
	}
	return jobs, nil
}

// placement says where a Job that mounts pvc has to run: on the node of a pod
// that already has a ReadWriteOnce claim mounted, anywhere ("") otherwise. ok
// is false for a ReadWriteOncePod claim a pod is on: no second pod can mount
// it.
func placement(pvc *corev1.PersistentVolumeClaim, pods []corev1.Pod) (node string, ok bool) {
	once, oncePod := false, false
	for _, mode := range pvc.Spec.AccessModes {
		switch mode {
		case corev1.ReadWriteOnce:
			once = true
		case corev1.ReadWriteOncePod:
			oncePod = true
		}
	}
	if oncePod && len(pods) > 0 {
		return "", false
	}
	if once {
		for i := range pods {
			if pods[i].Spec.NodeName != "" {
				return pods[i].Spec.NodeName, true
			}
		}
	}
	return "", true
}

// orphanUser names a pod that may read the orphaned entry key, or is "".
//
// A pod reads the entry when its spec names the key: the operator's serving
// and prefetch pods carry the cache directory in a command, an argument or an
// environment variable. An unfinished Job whose pod template names the key
// counts the same way, before it has a pod. A pod of a Model that no longer
// exists counts for every entry: it was started for a directory nobody can
// name any more. The pods of the namespace's Models read referenced entries,
// and a pod without the operator's Model label that mounts the claim and
// reads a directory by path is not seen, as for spec.reclaimPolicy.
func orphanUser(pods []corev1.Pod, jobs []batchv1.Job, models []inferencev1alpha1.Model, key string) string {
	exists := make(map[string]bool, len(models))
	for i := range models {
		exists[models[i].Name] = true
	}
	for i := range pods {
		pod := &pods[i]
		if pod.Labels[labelComponent] == reclaimComponent {
			continue
		}
		if podNames(&pod.Spec, key) {
			return "Pod " + pod.Name + " uses it"
		}
		if model := pod.Labels["inference.llmkube.dev/model"]; model != "" && !exists[model] {
			return "Pod " + pod.Name + " of the deleted Model " + model + " still has the claim mounted"
		}
	}
	for i := range jobs {
		job := &jobs[i]
		if job.Labels[labelComponent] != reclaimComponent && podNames(&job.Spec.Template.Spec, key) {
			return "Job " + job.Name + " uses it"
		}
	}
	return ""
}

// podNames reports whether a container of the pod carries key in its
// command, arguments or environment.
func podNames(spec *corev1.PodSpec, key string) bool {
	containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
	for i := range containers {
		c := &containers[i]
		for _, word := range append(append([]string{}, c.Command...), c.Args...) {
			if strings.Contains(word, key) {
				return true
			}
		}
		for _, env := range c.Env {
			if strings.Contains(env.Value, key) {
				return true
			}
		}
	}
	return false
}

// orphanJobName is the name of one of the sweep's Jobs for a claim: the
// prefix and a hash of the claim's name, so any claim name fits.
func orphanJobName(prefix, claim string) string {
	sum := sha256.Sum256([]byte(claim))
	return prefix + hex.EncodeToString(sum[:])[:10]
}

// buildListJob builds the listing Job of pvc, for the names after `after`.
func (s *OrphanSweeper) buildListJob(pvc *corev1.PersistentVolumeClaim, node, after string) *batchv1.Job {
	return s.buildJob(pvc, node, orphanJobName(orphanListJobPrefix, pvc.Name), orphanListComponent,
		cachekey.ListScript(reclaimMountPath, after), nil, true)
}

func (s *OrphanSweeper) buildSweepJob(pvc *corev1.PersistentVolumeClaim, node string, paths []string) *batchv1.Job {
	return s.buildJob(pvc, node, orphanJobName(orphanSweepJobPrefix, pvc.Name), reclaimComponent,
		cachekey.SweepScript(paths), map[string]string{annotationReclaimPaths: strings.Join(paths, ",")}, false)
}

// buildJob builds one of the sweep's Jobs on pvc. Like a Model's cleanup Job
// it sets every field the restricted Pod Security profile asks for and runs
// as the init image's uid. The claim owns it, so it goes with the claim.
func (s *OrphanSweeper) buildJob(pvc *corev1.PersistentVolumeClaim, node, name, component, script string, annotations map[string]string, readOnly bool) *batchv1.Job {
	image := s.InitContainerImage
	if image == "" {
		image = defaultPrefetchImage
	}
	security := restrictedPrefetchSecurityContext(resolveInitContainerUser(s.InitContainerUser))
	security.ReadOnlyRootFilesystem = boolPtr(true)
	podSecurity := &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if s.DefaultFSGroup > 0 {
		// The listing Job gets the group too: it has to read what the
		// removal Job may remove.
		group := s.DefaultFSGroup
		podSecurity.FSGroup = &group
		podSecurity.FSGroupChangePolicy = fsGroupChangeOnRootMismatch()
	}
	labels := map[string]string{
		"app.kubernetes.io/name":       "llmkube",
		labelComponent:                 component,
		"app.kubernetes.io/managed-by": "llmkube-controller",
		labelOrphanSweep:               "true",
	}
	deadline := int64(orphanJobDeadline / time.Second)
	ttl := int32(orphanJobTTL / time.Second)
	backoff := int32(0)
	spec := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: boolPtr(false),
		SecurityContext:              podSecurity,
		Containers: []corev1.Container{{
			Name:    reclaimContainer,
			Image:   image,
			Command: []string{"sh", "-c", script},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
			},
			SecurityContext:          security,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			VolumeMounts:             []corev1.VolumeMount{{Name: reclaimVolume, MountPath: reclaimMountPath, ReadOnly: readOnly}},
		}},
		Volumes: []corev1.Volume{{Name: reclaimVolume, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name, ReadOnly: readOnly},
		}}},
	}
	if node != "" {
		// The claim is attached on this node, so the pod runs there whatever
		// the node is tainted for: it reads a directory listing or removes
		// files, and needs none of what the taints reserve.
		// By the node's name, not its hostname label: the two can differ.
		spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{
					Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node},
				}}}},
			},
		}}
		spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   pvc.Namespace,
			Labels:      labels,
			Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: pvc.Name, UID: pvc.UID,
			}},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations},
				Spec:       spec,
			},
		},
	}
}

// run runs job to its end and returns what its pod reported.
func (s *OrphanSweeper) run(ctx context.Context, job *batchv1.Job) (string, error) {
	if s.runJob != nil {
		return s.runJob(ctx, job)
	}
	message, err := s.runToCompletion(ctx, job)
	if err != nil {
		// Only a Job that succeeded is believed about what a claim holds.
		return "", err
	}
	return message, nil
}

// runToCompletion replaces a Job of the same name left by an earlier pass,
// waits for the new one to finish, returns the termination message of its
// container and deletes it.
func (s *OrphanSweeper) runToCompletion(ctx context.Context, job *batchv1.Job) (string, error) {
	if err := s.clearJob(ctx, client.ObjectKeyFromObject(job)); err != nil {
		return "", err
	}
	if err := s.startJob(ctx, job); err != nil {
		return "", err
	}
	return s.finishJob(ctx, job)
}

// wait polls done until it is true, fails, the Job's time is up or ctx is
// done.
func (s *OrphanSweeper) wait(ctx context.Context, name string, done func() (bool, error)) error {
	deadline := time.NewTimer(orphanJobDeadline + time.Minute)
	defer deadline.Stop()
	poll := s.poll
	if poll <= 0 {
		poll = orphanJobPoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if ok, err := done(); err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("timed out waiting for Job " + name)
		case <-ticker.C:
		}
	}
}

// Foreground: the Job's name stays taken until its pod is gone, so the Job
// that replaces it never runs beside the pod of the one before.
var orphanJobGone = client.PropagationPolicy(metav1.DeletePropagationForeground)

// dropJob deletes job, also on shutdown.
func (s *OrphanSweeper) dropJob(job *batchv1.Job) {
	if s.runJob != nil {
		return
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.Client.Delete(cleanup, job, orphanJobGone)
}

// clearJob deletes the Job with key, if an earlier pass left one, and waits
// until it is gone.
func (s *OrphanSweeper) clearJob(ctx context.Context, key types.NamespacedName) error {
	if s.runJob != nil {
		return nil
	}
	stale := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	if err := s.Client.Delete(ctx, stale, orphanJobGone); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return s.wait(ctx, key.Name, func() (bool, error) {
		err := s.reader().Get(ctx, key, &batchv1.Job{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
}

// startJob creates job.
func (s *OrphanSweeper) startJob(ctx context.Context, job *batchv1.Job) error {
	if s.runJob != nil {
		return nil
	}
	return s.Client.Create(ctx, job)
}

// finishJob waits for the started job to finish, returns the termination
// message of its container and deletes the Job, whatever the outcome. The
// message comes back with the error of a Job that did not succeed: a removal
// stopped half way has reported what it removed.
func (s *OrphanSweeper) finishJob(ctx context.Context, job *batchv1.Job) (string, error) {
	if s.runJob != nil {
		return s.runJob(ctx, job)
	}
	key := client.ObjectKeyFromObject(job)
	defer s.dropJob(job)

	live := &batchv1.Job{}
	if err := s.wait(ctx, job.Name, func() (bool, error) {
		if err := s.reader().Get(ctx, key, live); err != nil {
			return false, err
		}
		return jobSucceeded(live) || jobFailed(live), nil
	}); err != nil {
		return "", err
	}

	pods := &corev1.PodList{}
	if err := s.reader().List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return "", err
	}
	for i := range pods.Items {
		if !metav1.IsControlledBy(&pods.Items[i], live) {
			continue
		}
		for _, status := range pods.Items[i].Status.ContainerStatuses {
			if t := status.State.Terminated; t != nil && t.ExitCode == 0 {
				return t.Message, nil
			} else if t != nil {
				return t.Message, jobFailure(live)
			}
		}
	}
	return "", jobFailure(live)
}

// jobFailure is the error of a Job of the sweep that did not succeed, with
// the reason the Job controller gave: the Job is deleted right after, so the
// error is where the reason stays.
func jobFailure(job *batchv1.Job) error {
	text := "Job " + job.Name + " did not succeed"
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue && c.Reason != "" {
			text += " (" + c.Reason + ": " + c.Message + ")"
		}
	}
	return errors.New(text)
}
