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
	"net/http"
	"slices"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
)

// modelPoolSwapRequeue is how long the reconciler waits before re-checking a
// pool that is mid-swap (draining an incumbent before loading the target). The
// member InferenceService watch also re-triggers reconciliation when a drained
// member reaches Stopped, so this is a backstop, not the primary signal.
const modelPoolSwapRequeue = 3 * time.Second

// modelPoolReclaimPoll bounds how often the reclaim policy re-probes the
// resident member's idle state. A request completing does not change the member
// InferenceService or its Pods, so neither watch fires when a busy resident goes
// idle; the reconciler must poll to notice it. Capped low enough that reclaim
// fires promptly after reclaimAfter elapses, high enough not to hammer /slots.
const modelPoolReclaimPoll = 30 * time.Second

// defaultReclaimAfter is used when SwapPolicy is "reclaim" or "reclaim-down"
// but spec.reclaimAfter is unset (the CRD default also supplies 300s; this
// guards direct API writes and unit construction).
const defaultReclaimAfter = 300 * time.Second

// eventReasonForcedSwap is the Normal event raised on the pool on the pass
// where the member pinned by spec.activeMember becomes the reported resident
// (#2533). One event per transition; a deferred or still-loading swap reports
// through the SwapDeferred condition and pendingMember instead.
const eventReasonForcedSwap = "ForcedSwap"

// ModelPoolReconciler enforces the exclusive-slot invariant for a ModelPool:
// at most one member InferenceService, or one group of members, is resident
// (Ready) at a time, and the incumbent is fully drained and unloaded (VRAM
// freed) before the next member loads. The router-proxy commits a swap
// decision by scaling a member's spec.replicas to 1; this reconciler makes
// that member (or its group) the sole slot owner.
//
// Drain-before-unload reuses the same /slots idleness contract as the
// InferenceService rollout drain (#1088): a busy incumbent is never scaled down,
// and an idle check that cannot establish idleness fails closed (incumbent stays
// resident). For a member that reports Ready, a refused probe is not ambiguity:
// it is decided together with the member's Pod state, so a member that is
// terminating, has no running container, or has a single Pod no longer listening
// is drained instead of holding the slot. A member that does not report Ready is
// not probed at all. Unlike a rollout, there is no idleTimeout force branch: the
// reconciler never force-unloads a resident member on a timer. The bound on a
// waiting request is the router's hold budget (503 + Retry-After), not a
// controller-side force.
type ModelPoolReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	Recorder   events.EventRecorder
	HTTPClient *http.Client

	// APIReader reads the ModelPool uncached. status.pendingMember is the only
	// record of an activation while its member is held at zero replicas, so a
	// reconcile that read it from a cache lagging the previous status patch
	// would hand the slot back to the incumbent (#2240). Nil falls back to the
	// cached client.
	APIReader client.Reader

	// RolloutIdleBaseURL overrides the member /slots base URL. Used in tests to
	// point the idle check at an httptest server; empty in production (the URL
	// is derived from the member Service).
	RolloutIdleBaseURL string

	// IdleCheck, when set, replaces the /slots HTTP probe. Tests inject a fake
	// keyed by member name so swap ordering is deterministic without a live
	// llama-server. Nil in production (the real /slots probe is used).
	IdleCheck func(ctx context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error)

	// ServerVersion is the control plane's gitVersion. spec.keepImagesPulled
	// mounts member images as image volumes, so a control plane below the
	// ImageVolume GA floor gets no puller. Empty leaves the gate open.
	ServerVersion string

	// ImagePullerImage is the container image the keepImagesPulled DaemonSets
	// run beside the member image they mount. Empty uses
	// DefaultImagePullerImage.
	ImagePullerImage string
}

// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=modelpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=modelpools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=modelpools/finalizers,verbs=update
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=inferenceservices,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=inferenceservices/status,verbs=get
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=models,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaims;resourceclaimtemplates;resourceslices;deviceclasses,verbs=get;list;watch

func (r *ModelPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	pool := &inferencev1alpha1.ModelPool{}
	if err := r.poolReader().Get(ctx, req.NamespacedName, pool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Resolve every member InferenceService. Missing references are a spec
	// error the operator must fix. Autoscaled members are invalid too, and their
	// HPA-owned replicas stay untouched. An invalid pool drains nothing, but
	// for every reason it holds an incoming member at the Pod gate.
	members, missing, err := r.resolveMembers(ctx, pool)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Keeping member images pulled (#2648) is independent of who owns the slot,
	// so it runs on every path, an invalid or metal pool included, for the
	// members that resolve. A puller only saves a future swap its image pull:
	// its failure is reported in ImagesPulled and retried, and never holds up
	// the slot itself.
	pullCond, pullRetry, pullErr := r.reconcileImagePullers(ctx, pool, members)
	if pullErr != nil {
		log.Error(pullErr, "keep member images pulled", "pool", pool.Name)
		pullRetry = modelPoolImagePullerRetry
	}
	invalid, reason, messageFormat := validateMembers(pool, members, missing)
	if len(invalid) > 0 {
		res, err := r.markInvalidMembers(ctx, pool, members, invalid, reason, messageFormat, pullCond)
		res.RequeueAfter = soonerRequeue(res.RequeueAfter, pullRetry)
		return res, err
	}

	// Metal members have no device-plugin GPU gating, so the metal-agent (not
	// this reconciler) would have to enforce unload-before-load. That is a
	// follow-up; v1 is k8s-GPU-only. Detect metal-backed members and refuse to
	// manage the pool rather than silently risk two-resident on a Mac host.
	if metalMembers, err := r.metalMembers(ctx, pool, members); err != nil {
		return ctrl.Result{}, err
	} else if len(metalMembers) > 0 {
		res, err := r.markMetalUnsupported(ctx, pool, members, metalMembers, pullCond)
		res.RequeueAfter = soonerRequeue(res.RequeueAfter, pullRetry)
		return res, err
	}

	owner := resolveSlotOwner(pool, members)

	// Capture the status baseline before applyReclaimOwner mutates
	// status.ResidentIdleSince. updateStatus patches with MergeFrom against this
	// baseline; taken after the mutation it would diff the idle clock away, so
	// the clock would never persist and the reclaim would never fire.
	statusBefore := pool.DeepCopy()
	// After the baseline, before the reclaim logic reads the resident: a
	// departed resident must not be named, and must not hold a reclaim.
	clearDepartedResident(pool, members)
	// Report a member scaled up outside LLMKube (#2302). It reads the resident
	// as recorded, the same one resolveSlotOwner just weighed.
	externalScale, externalScaleRequeue := observeExternalScale(pool, members, time.Now())

	// Reclaim policy: once the resident non-default member has been idle for
	// spec.reclaimAfter, return the slot to spec.default. This overrides the
	// desired owner and then rides the ordinary drain-and-swap machinery below
	// (the idle resident is drained like any displaced incumbent). reclaimRequeue
	// keeps the reconciler polling idle state, which no InferenceService or Pod
	// event would otherwise surface.
	restartIdleClockOnReactivation(pool, members, owner)
	// Under reclaim-down the reclaim can release the slot outright: no owner,
	// so the drain below takes every member, the resident included, to zero.
	unreclaimedOwner := owner
	owner, reclaimRequeue := r.applyReclaimOwner(ctx, pool, members, owner)
	// spec.residentSets (#2669): the residents that share a set with the owner
	// stay, and only the rest is drained below.
	keep := r.keptResidents(ctx, pool, members, owner)

	// Drain every unit that neither owns the slot nor is kept beside the owner.
	// A non-owner that reports Ready could still be
	// serving, so it is the incumbent being displaced: idle-gate it through
	// memberIdleVerdict, which asks the shared /slots probe first and reads the
	// member's Pods only when the probe is refused, so an in-flight request
	// finishes before its VRAM is freed. A member that does not report Ready is
	// not serving at all (llama.cpp answers 503 on every path while it loads,
	// and a terminated one has no listener), so probing it could only establish
	// nothing and would hold the incumbent. A busy incumbent, or one whose
	// idleness cannot be established, is NEVER scaled down (fail-closed, no
	// force-unload); the swap simply defers. See drainUnit for a group.
	//
	// othersClear tracks whether every non-owner has fully released the GPU. It
	// gates on the incumbent's Pods being *gone*, not merely on the Stopped
	// phase: on a unified-memory node the device plugin frees the gpu:1 resource
	// when the Pod terminates, but the actual allocation is only released when
	// the incumbent's process exits. Gating the owner's start on Pod
	// termination (below) closes the reclaim-lag window where the scheduler
	// could otherwise admit the owner before the incumbent's process is gone and
	// briefly co-reside (OOM).
	deferReason := ""
	var deferred []string
	othersClear := true
	for _, unit := range slotUnits(pool) {
		if unit == owner || slices.Contains(keep, unit) {
			continue
		}
		reason, podsLeft, err := r.drainUnit(ctx, pool, members, unit)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason != "" {
			deferReason = reason
			deferred = append(deferred, unit)
		}
		if podsLeft {
			othersClear = false
		}
	}

	countRelease(pool, members, owner, unreclaimedOwner, deferred)

	// The owner is held at zero replicas until every incumbent's Pods are gone.
	// Only then is it scaled to one, so its Pod cannot start before the
	// incumbent's process (and its allocation) is released. This is a
	// controller-side gate rather than pure scheduler delegation, because on a
	// unified-memory node the device plugin can admit the owner in the
	// reclaim-lag window between the incumbent Pod terminating and its process
	// exiting. An owner the pool drained waits for its own Pods from before
	// the drain the same way (#2578).
	swapping := deferReason != ""
	ownerHeld := false
	if owner != "" {
		held, err := r.settleOwner(ctx, pool, statusBefore, members, owner, othersClear)
		if err != nil {
			return ctrl.Result{}, err
		}
		ownerHeld = held
		if held || !unitReady(pool, members, owner) {
			swapping = true
		}
	}

	result := ctrl.Result{}
	if swapping || (owner != "" && !unitReady(pool, members, owner)) {
		result.RequeueAfter = modelPoolSwapRequeue
	}
	// The reclaim poll is a low-frequency heartbeat; the swap requeue (when a
	// swap is in flight) is shorter and wins.
	if reclaimRequeue > 0 && (result.RequeueAfter == 0 || reclaimRequeue < result.RequeueAfter) {
		result.RequeueAfter = reclaimRequeue
	}
	result.RequeueAfter = soonerRequeue(result.RequeueAfter, externalScaleRequeue)
	result.RequeueAfter = soonerRequeue(result.RequeueAfter, pullRetry)
	statusOwner := reportedOwner(owner, unreclaimedOwner, deferReason)
	// A resident whose drain deferred still holds the slot, so status keeps
	// recording it: recorded nowhere, the next pass would read it, still scaled
	// up, as a fresh activation that outranks the owner it is waiting for.
	statusKeep := slices.Clone(keep)
	live := liveResidents(pool, members, "")
	for _, unit := range deferred {
		if slices.Contains(live, unit) && !slices.Contains(statusKeep, unit) {
			statusKeep = append(statusKeep, unit)
		}
	}
	if err := r.updateStatus(ctx, pool, statusBefore, members, statusOwner, statusKeep, ownerHeld, swapping, deferReason, pullCond); err != nil {
		if apierrors.IsConflict(err) {
			//nolint:staticcheck // SA1019: keep the rate-limited retry on a write conflict; RequeueAfter would swap backoff for a fixed delay.
			return ctrl.Result{Requeue: true}, nil
		}
		log.Error(err, "update ModelPool status")
		return ctrl.Result{}, err
	}
	r.reportForcedSwap(pool, statusBefore, members)
	r.reportExternalScale(pool, externalScale)
	return result, nil
}

// reportForcedSwap raises the one Normal ForcedSwap event for the pass in
// which the unit of the member pinned by spec.activeMember became the reported
// resident (#2533), so the audit trail names why the slot moved. A pinned
// member in a group makes its group resident, which status records in
// residentGroup, so the comparison is by unit, not by residentMember. A
// deferred or still-loading swap raises nothing (the SwapDeferred condition and
// pendingMember report those); the pass after the flip is silent because the
// baseline already names the resident.
func (r *ModelPoolReconciler) reportForcedSwap(
	pool, before *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
) {
	active := pool.Spec.ActiveMember
	if r.Recorder == nil || active == "" {
		return
	}
	resident, previous := residentUnit(pool), residentUnit(before)
	if resident != unitOf(pool, active) || previous == resident {
		return
	}
	note := fmt.Sprintf("Member %q owns the shared GPU slot: spec.activeMember names it", resident)
	if previous != "" {
		note = fmt.Sprintf("Member %q replaces %q as the resident named by spec.activeMember", resident, previous)
	}
	if isGroup(pool, resident) {
		note = fmt.Sprintf("Group %q owns the shared GPU slot: spec.activeMember names its member %q", resident, active)
		if previous != "" {
			note = fmt.Sprintf("Group %q replaces %q as the resident: spec.activeMember names its member %q",
				resident, previous, active)
		}
	}
	r.Recorder.Eventf(pool, members[active], corev1.EventTypeNormal,
		eventReasonForcedSwap, "Reconcile", "%s", note)
}

// resolveMembers loads the member InferenceServices, returning the resolved set
// keyed by name and the list of member names whose reference does not resolve.
func (r *ModelPoolReconciler) resolveMembers(ctx context.Context, pool *inferencev1alpha1.ModelPool) (map[string]*inferencev1alpha1.InferenceService, []string, error) {
	members := make(map[string]*inferencev1alpha1.InferenceService, len(pool.Spec.Members))
	var missing []string
	for _, m := range pool.Spec.Members {
		name := m.InferenceServiceRef.Name
		if name == "" {
			continue
		}
		isvc := &inferencev1alpha1.InferenceService{}
		err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: name}, isvc)
		switch {
		case apierrors.IsNotFound(err):
			missing = append(missing, name)
		case err != nil:
			return nil, nil, err
		default:
			members[name] = isvc
		}
	}
	return members, missing, nil
}

// autoscaledMembers returns members whose replica count is owned by an HPA.
// ModelPool must own that count to drain a member before loading another.
func autoscaledMembers(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService) []string {
	var names []string
	for _, m := range pool.Spec.Members {
		name := m.InferenceServiceRef.Name
		if isvc, ok := members[name]; ok && isvc.Spec.Autoscaling != nil {
			names = append(names, name)
		}
	}
	return names
}

func validateMembers(
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	missing []string,
) ([]string, string, string) {
	if len(missing) > 0 {
		return missing, "MissingMembers", "Member InferenceServices not found: %v"
	}
	if autoscaled := autoscaledMembers(pool, members); len(autoscaled) > 0 {
		return autoscaled, "MemberAutoscaling", "ModelPool members must not set spec.autoscaling: %v"
	}
	if conflicts := groupNameConflicts(pool); len(conflicts) > 0 {
		return conflicts, "GroupNameConflict", "ModelPool member groups must not share a name with a member: %v"
	}
	if invalid := invalidResidentSetNames(pool); len(invalid) > 0 {
		return invalid, "InvalidResidentSet",
			"ModelPool residentSets must name members without a group, or member groups: %v"
	}
	return nil, "", ""
}

// resolveSlotOwner decides which unit (a member, or a member group; see
// modelpool_groups.go) should own the shared GPU slot. A scale-up of any
// member of a group asks for the whole group. The
// anti-thrash policy (coalesce until the incumbent is idle) lives in the
// router-proxy, which commits a flip by scaling its chosen member's
// spec.replicas to 1. This reconciler treats a scaled-up member that is not the
// current resident as a fresh activation and makes it the desired owner.
//
// Ownership cannot be inferred from replica counts alone: during a swap the
// reconciler holds the incoming owner at replicas 0 (until the incumbent's Pods
// are gone), which would erase the activation signal. The in-progress owner is
// therefore remembered in status.PendingMember and honored here even while it is
// held at zero, so a deferred swap does not revert to the incumbent.
//
// A pending owner is not always one the router is waiting for, though: the
// reconciler also loads spec.default into a cold pool and reclaims the slot for
// it, and the router may have given up on an earlier target. The router scales
// its target up once and then only waits, so a member it scaled up must not
// lose to such an owner: it would be drained and the held request would wait
// out spec.swapBudget for a member that never loads (#2533). routerTarget picks
// that member first.
func resolveSlotOwner(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService) string {
	resident := residentUnit(pool)
	pending := pendingUnit(pool)

	// A resident that left spec.members takes its residency with it: the pool
	// no longer resolves it, so members[resident] would be nil downstream, and
	// the slot resolves the way a cold pool resolves it (#2309).
	if resident != "" && !unitResolves(pool, members, resident) {
		resident = ""
	}

	// #2533: spec.activeMember pins the slot. While it names a member the pool
	// resolves, that member's unit owns the slot and every other unit drains,
	// giving operators a deterministic way to force a model resident for
	// experimentation or troubleshooting. Pinning one member of a group pins the
	// whole group, since its members are only ever resident together. The pin
	// outranks fresh activations, pending swaps, spec.default, and declaration
	// order; activations of other units are reverted on the next pass. An
	// unresolvable name (the member was removed from spec.members after
	// admission) falls through to the rules below.
	if active := pool.Spec.ActiveMember; active != "" {
		if _, ok := members[active]; ok {
			return unitOf(pool, active)
		}
	}

	// requested = units with a member currently scaled up, in declaration
	// order.
	var requested []string
	for _, unit := range slotUnits(pool) {
		if unitScaledUp(pool, members, unit) {
			requested = append(requested, unit)
		}
	}
	// newly = scaled-up units other than the current residents: a fresh proxy
	// activation that wants the slot. The residents are the recorded owner and
	// the units kept beside it under spec.residentSets (#2669), which stay at
	// replicas 1 without asking for anything. A resident counts too once this
	// reconciler has drained it and something scaled it back up: at replicas 1
	// it otherwise looks like steady state, and a pending swap away from it
	// (a reclaim) would strand the request that re-activated it (#1942).
	recorded := recordedResidents(pool)
	var newly []string
	for _, unit := range requested {
		if !recorded[unit] || unitReactivated(pool, members, unit) {
			newly = append(newly, unit)
		}
	}

	if resident == "" {
		// Cold pool (no member has become resident yet).
		// A member the router is holding a request for first, then continue an
		// in-progress swap, then honor a fresh activation, then spec.default,
		// then declaration order, else stay cold.
		if target := routerTarget(pool, pending, requested, members); target != "" {
			return target
		}
		if unitResolves(pool, members, pending) {
			return pending
		}
		if len(requested) == 0 {
			if def := defaultUnit(pool); unitResolves(pool, members, def) {
				return def
			}
			return ""
		}
		if def := defaultUnit(pool); def != "" {
			for _, name := range requested {
				if name == def {
					return def
				}
			}
		}
		return requested[0]
	}

	// Warm pool with a recorded resident.
	if len(newly) > 0 {
		// A fresh activation supersedes. A member the router is holding a
		// request for comes first; otherwise prefer the in-progress pending swap
		// when it is still among the scaled-up members, else the first newly
		// activated member.
		if target := routerTarget(pool, pending, newly, members); target != "" {
			return target
		}
		if pending != "" {
			for _, name := range newly {
				if name == pending {
					return pending
				}
			}
		}
		return newly[0]
	}
	// No fresh activation. Continue an in-progress swap (the pending owner is
	// held at zero during the incumbent drain), else keep the resident.
	if unitResolves(pool, members, pending) {
		return pending
	}
	return resident
}

// routerReplicaManagers are the field managers of the router-proxy's
// activation: the one it names since #2302, and the name the API server gave a
// build from before it, taken from its binary.
var routerReplicaManagers = map[string]bool{
	inferencev1alpha1.RouterProxyFieldManager: true,
	legacyRouterProxyFieldManager:             true,
}

// routerWrite reports whether isvc is scaled up and the router wrote its
// current spec.replicas, and when. The router writes with a merge patch, whose
// entry the API server times; an entry without a time (a scale subresource
// write) reads as the zero time and so sorts before any timed one. A
// write that changes the field takes it from every other manager, so the router
// still owning it means the pool has not drained or held the member since.
func routerWrite(isvc *inferencev1alpha1.InferenceService) (time.Time, bool) {
	if isvc == nil || replicasOf(isvc) < 1 {
		return time.Time{}, false
	}
	for _, entry := range isvc.ManagedFields {
		if routerReplicaManagers[entry.Manager] && ownsSpecReplicas(entry) {
			if entry.Time != nil {
				return entry.Time.Time, true
			}
			return time.Time{}, true
		}
	}
	return time.Time{}, false
}

// routerTarget returns the candidate unit the router last scaled a member of
// up, or "" when the router owns none of their replica counts. A member the
// pool loaded without a hold keeps the router's write, since the pool had no
// reason to write its replicas, so a member the router asked for earlier can
// still read as its request. A pooled ModelRouter runs one router-proxy replica (the deployment
// builder pins it), and its Activator drives one swap per pool at a time, so
// the latest write is the request that router holds now. Writes the API server
// timed to the same second cannot be ordered; the pending one keeps the slot
// among those, as between any two activations, else declaration order decides.
//
// Two router processes can still write: several ModelRouters fronting one pool,
// or the old and new proxy Pod overlapping in a rollout. Then the latest write
// wins and the other process's request waits out its swapBudget: with no
// coordination between them, one of the two requests waits either way.
func routerTarget(
	pool *inferencev1alpha1.ModelPool,
	pending string,
	candidates []string,
	members map[string]*inferencev1alpha1.InferenceService,
) string {
	best := ""
	var bestAt time.Time
	for _, name := range candidates {
		at, ok := unitRouterWrite(pool, members, name)
		switch {
		case !ok:
		case best == "", at.After(bestAt):
			best, bestAt = name, at
		case at.Equal(bestAt) && name == pending:
			best = name
		}
	}
	return best
}

// clearDepartedResident drops a resident that left spec.members. Status is the
// only record of the old owner, and the pool can no longer drain or scale a
// member it does not list, so status stops naming it (#2309). The caller must
// already have captured its patch baseline: a baseline taken after this call
// diffs the clear away.
func clearDepartedResident(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService) {
	if resident := residentUnit(pool); resident != "" && !unitResolves(pool, members, resident) {
		setResidentUnit(pool, "")
	}
}

// applyReclaimOwner implements the "reclaim" and "reclaim-down" swap policies.
// When a non-default member has held the slot and been continuously idle for
// spec.reclaimAfter, it overrides owner with spec.default so the ordinary
// drain-and-swap machinery returns the slot to the background model. Under
// reclaim-down (no spec.default) it overrides owner with "" instead: every
// member, the idle resident included, is drained to zero and the slot is
// released until a request activates a member. It returns the (possibly overridden)
// owner and a requeue interval that keeps the reconciler polling idle state
// while a non-default member is resident (no watch fires on a busy->idle
// transition). Idle-probe failure is fail-closed: the clock holds its value and
// the slot is not reclaimed on that poll. The idle clock lives in
// status.ResidentIdleSince, which updateStatus persists untouched; it
// self-clears once the default is resident, or once a released pool is cold.
func (r *ModelPoolReconciler) applyReclaimOwner(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	owner string,
) (string, time.Duration) {
	log := logf.FromContext(ctx)

	// #2533: a pinned slot is not reclaimed: the force holds the slot until the
	// operator moves or clears it. The idle clock resets so that releasing the
	// force starts a fresh reclaim grace rather than reclaiming on the first
	// poll after release.
	if active := pool.Spec.ActiveMember; active != "" {
		if _, ok := members[active]; ok {
			pool.Status.ResidentIdleSince = nil
			return owner, 0
		}
	}

	def := defaultUnit(pool)
	// Releasing to zero is an explicit opt-in (#1896): reclaim with no default
	// keeps the resident, as it always has. Admission rejects reclaim-down with a
	// default; one admitted without the rule reclaims to it rather than
	// releasing a slot the cold-pool default would warm straight back up.
	toZero := false
	switch pool.Spec.SwapPolicy {
	case inferencev1alpha1.ModelPoolSwapPolicyReclaim:
		if def == "" {
			pool.Status.ResidentIdleSince = nil
			return owner, 0
		}
	case inferencev1alpha1.ModelPoolSwapPolicyReclaimDown:
		toZero = def == ""
	default:
		pool.Status.ResidentIdleSince = nil
		return owner, 0
	}

	// Reclaim only applies to a pool that is settled on a non-default resident:
	// resolveSlotOwner returned that same resident (no cross-model activation is
	// already redirecting the slot), the resident is Ready, and, under reclaim,
	// spec.default is still a member to reclaim to. Under reclaim-down there is
	// no default, so any settled resident qualifies. Any other shape means a real
	// swap is already in motion or there is nothing to reclaim.
	resident := residentUnit(pool)
	if owner == "" || owner != resident || (!toZero && resident == def) {
		pool.Status.ResidentIdleSince = nil
		return owner, 0
	}
	if toZero && unitReleased(pool, members, resident) {
		// The pool already drained the resident to release the slot, but status
		// still names it: the release pass's status write was lost, or this pass
		// read a stale member. No one has scaled it back up (that would read
		// replicas 1), so keep releasing. Treating it as the owner would scale
		// it straight back up once it stops reporting Ready.
		return "", 0
	}
	if !unitReady(pool, members, resident) {
		pool.Status.ResidentIdleSince = nil
		return owner, 0
	}
	if !toZero && !unitResolves(pool, members, def) {
		pool.Status.ResidentIdleSince = nil
		return owner, 0
	}
	// #2669: spec.default may already be resident beside the owner.
	if !toZero && slices.Contains(liveResidents(pool, members, resident), def) {
		pool.Status.ResidentIdleSince = nil
		return owner, 0
	}

	// A group is idle only while every member of it is: one busy member resets
	// the clock, and one whose probe fails holds it. Only the residents the
	// reclaim would unload are timed: a resident that spec.residentSets lets
	// stay beside the default keeps serving through it.
	busy, probeFailed := false, false
	for _, unit := range r.reclaimUnloads(ctx, pool, members, resident, def, toZero) {
		for _, name := range unitMembers(pool, unit) {
			// The owner is Ready (checked above); a kept resident's member
			// that is not serves nothing and is not probed.
			if unit != resident && !memberReady(members[name]) {
				continue
			}
			idle, err := r.memberIdle(ctx, members[name])
			switch {
			case err != nil:
				log.Info("reclaim idle check failed; holding idle clock", "member", name, "error", err)
				probeFailed = true
			case !idle:
				busy = true
			}
		}
	}
	if busy {
		// Busy: a request is in flight. Reset the clock and keep polling so the
		// next busy->idle transition is noticed (no watch fires for it).
		pool.Status.ResidentIdleSince = nil
		return owner, modelPoolReclaimPoll
	}
	if probeFailed {
		// Fail closed: an unestablished idle state never reclaims. The clock is
		// held rather than reset because this returns before the elapsed check,
		// so a reclaim still only fires on a reconcile whose probe answered
		// idle, and the drain that follows probes again before unloading.
		return owner, modelPoolReclaimPoll
	}

	reclaimAfter := reclaimAfterDuration(pool)
	now := time.Now()
	if pool.Status.ResidentIdleSince == nil {
		t := metav1.NewTime(now)
		pool.Status.ResidentIdleSince = &t
		return owner, pollWithin(reclaimAfter)
	}
	if elapsed := now.Sub(pool.Status.ResidentIdleSince.Time); elapsed >= reclaimAfter {
		if toZero {
			log.Info("releasing pool slot to zero after idle",
				"pool", pool.Name, "from", resident, "idleFor", elapsed.String())
		} else {
			log.Info("reclaiming pool slot to default after idle",
				"pool", pool.Name, "from", resident, "to", def, "idleFor", elapsed.String())
		}
		// A release is counted by countRelease once its drain is carried out: the
		// drain probes again and can defer it, and this decision is then retaken
		// on the next pass. A reclaim to the default is counted here, once, since
		// the pending default keeps later passes out of this branch.
		if !toZero {
			llmkubemetrics.ModelPoolReclaimsTotal.WithLabelValues(pool.Namespace, pool.Name, resident, def).Inc()
		}
		// Leave ResidentIdleSince set; it clears on the next reconcile once the
		// default is resident (owner == resident == def branch above), or once a
		// released pool is cold (owner == "" branch).
		return def, 0
	}
	return owner, pollWithin(reclaimAfter)
}

// reclaimUnloads returns the residents a reclaim from resident would unload:
// under reclaim-down every live resident, and under reclaim those that
// spec.residentSets does not let stay beside def (#2669). Without sets that is
// resident alone, as it always was.
func (r *ModelPoolReconciler) reclaimUnloads(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	resident, def string,
	toZero bool,
) []string {
	residents := append([]string{resident}, liveResidents(pool, members, resident)...)
	if toZero {
		return residents
	}
	keep := r.residentSetKeep(ctx, pool, members, def)
	var unloads []string
	for _, unit := range residents {
		if !slices.Contains(keep, unit) {
			unloads = append(unloads, unit)
		}
	}
	return unloads
}

// countRelease counts a reclaim-down release in llmkube_modelpool_reclaims_total
// (to="", since no member is named "") on the pass whose drain scales the
// resident down. Not when the drain deferred the resident: the release is
// retaken, and counted, on a later pass. Not when the resident was already
// drained at zero before this pass either: that is applyReclaimOwner keeping
// an earlier, already counted release going.
func countRelease(
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	owner, unreclaimedOwner string,
	deferred []string,
) {
	if owner != "" || unreclaimedOwner == "" || slices.Contains(deferred, unreclaimedOwner) {
		return
	}
	// members holds the state read at the start of the pass; drainMember
	// patches a copy.
	if !unitResolves(pool, members, unreclaimedOwner) || unitReleased(pool, members, unreclaimedOwner) {
		return
	}
	llmkubemetrics.ModelPoolReclaimsTotal.WithLabelValues(pool.Namespace, pool.Name, unreclaimedOwner, "").Inc()
}

// reportedOwner is the owner the pool's status reports. A release to zero
// (owner "" where the reclaim started from a resident) that the drain deferred
// left the resident serving: keep reporting it as the resident rather than a
// cold pool. The next pass probes it again and retries the release.
func reportedOwner(owner, unreclaimedOwner, deferReason string) string {
	if owner == "" && unreclaimedOwner != "" && deferReason != "" {
		return unreclaimedOwner
	}
	return owner
}

// pollWithin returns how long to wait before re-checking a running idle clock:
// the shorter of the reclaim window and the poll cap, so a small reclaimAfter
// still fires promptly while a large one polls at a steady cadence.
func pollWithin(reclaimAfter time.Duration) time.Duration {
	if reclaimAfter < modelPoolReclaimPoll {
		return reclaimAfter
	}
	return modelPoolReclaimPoll
}

// reclaimAfterDuration is spec.reclaimAfter, or defaultReclaimAfter when unset
// or non-positive.
func reclaimAfterDuration(pool *inferencev1alpha1.ModelPool) time.Duration {
	if pool.Spec.ReclaimAfter != nil && pool.Spec.ReclaimAfter.Duration > 0 {
		return pool.Spec.ReclaimAfter.Duration
	}
	return defaultReclaimAfter
}

// ensureReplicas patches the member InferenceService's spec.replicas when it
// differs from the desired value. The reconciler is the sole owner of a pooled
// member's replica count; the proxy's scale-up is only the activation trigger.
// poolReader returns the uncached reader when one is wired, so resolveSlotOwner
// always sees the newest status.pendingMember.
func (r *ModelPoolReconciler) poolReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// recordPendingOwner persists owner as status.pendingMember before the caller
// holds it at zero replicas. Until then the owner's replica count is the only
// record of the activation, so erasing it first would lose the activation if
// this write failed (#2240). It patches a copy: pool carries status changes
// (the reclaim idle clock) that updateStatus diffs against its own baseline.
func (r *ModelPoolReconciler) recordPendingOwner(ctx context.Context, pool *inferencev1alpha1.ModelPool, owner string) error {
	if pendingUnit(pool) == owner {
		return nil
	}
	recorded := pool.DeepCopy()
	setPendingUnit(recorded, owner)
	if err := r.Status().Patch(ctx, recorded, client.MergeFrom(pool)); err != nil {
		return fmt.Errorf("record pending owner %q: %w", owner, err)
	}
	return nil
}

func (r *ModelPoolReconciler) ensureReplicas(ctx context.Context, isvc *inferencev1alpha1.InferenceService, desired int32) error {
	if replicasOf(isvc) == desired {
		return nil
	}
	patched := isvc.DeepCopy()
	patched.Spec.Replicas = ptr.To(desired)
	return r.Patch(ctx, patched, client.MergeFrom(isvc), client.FieldOwner(inferencev1alpha1.ModelPoolFieldManager))
}

// annotationModelPoolDrained marks a member this reconciler scaled to zero to
// release the slot. Replicas alone cannot tell the resident's steady state from
// a re-activation of it after a drain: both read replicas 1. The mark is set in
// the same patch as the scale-down and cleared in the same patch as the
// owner's scale-up, so a marked member at replicas 1 was scaled up by someone
// else, the router's activation, since the drain (#1942).
const annotationModelPoolDrained = "inference.llmkube.dev/modelpool-drained"

func drainedByPool(isvc *inferencev1alpha1.InferenceService) bool {
	return isvc != nil && isvc.Annotations[annotationModelPoolDrained] == "true"
}

// restartIdleClockOnReactivation clears the reclaim idle clock when the owner
// is a resident re-activated after the pool drained it. It is serving a fresh
// request, so the idle time that led to the drain no longer counts; left
// running, the clock would reclaim the slot again on the same pass (#1942).
func restartIdleClockOnReactivation(pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, owner string) {
	if res := residentUnit(pool); owner != "" && owner == res && unitDrained(pool, members, res) {
		pool.Status.ResidentIdleSince = nil
	}
}

// drainMember scales a displaced member to zero and marks it drained.
func (r *ModelPoolReconciler) drainMember(ctx context.Context, isvc *inferencev1alpha1.InferenceService) error {
	if replicasOf(isvc) == 0 && drainedByPool(isvc) {
		return nil
	}
	patched := isvc.DeepCopy()
	patched.Spec.Replicas = ptr.To(int32(0))
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	patched.Annotations[annotationModelPoolDrained] = "true"
	return r.Patch(ctx, patched, client.MergeFrom(isvc), client.FieldOwner(inferencev1alpha1.ModelPoolFieldManager))
}

// scaleOwner sets the replicas of every member of the slot owner unit.
func (r *ModelPoolReconciler) scaleOwner(
	ctx context.Context,
	base *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	owner string,
	desired int32,
) error {
	for _, name := range unitMembers(base, owner) {
		isvc, ok := members[name]
		if !ok {
			continue
		}
		if err := r.scaleOwnerMember(ctx, base, isvc, owner, desired); err != nil {
			return err
		}
	}
	return nil
}

// scaleOwnerMember sets one owner member's replicas. Scaling it up also clears
// its drained mark, in the same patch, so the activation it answers is not
// read as a fresh one again. Holding it at zero during a swap leaves the mark:
// the hold is not a drain.
func (r *ModelPoolReconciler) scaleOwnerMember(
	ctx context.Context,
	base *inferencev1alpha1.ModelPool,
	isvc *inferencev1alpha1.InferenceService,
	owner string,
	desired int32,
) error {
	if desired == 0 {
		return r.ensureReplicas(ctx, isvc, 0)
	}
	if replicasOf(isvc) == desired && !drainedByPool(isvc) {
		return nil
	}
	if err := r.persistReactivation(ctx, base, isvc, owner); err != nil {
		return err
	}
	patched := isvc.DeepCopy()
	patched.Spec.Replicas = ptr.To(desired)
	delete(patched.Annotations, annotationModelPoolDrained)
	return r.Patch(ctx, patched, client.MergeFrom(isvc), client.FieldOwner(inferencev1alpha1.ModelPoolFieldManager))
}

// persistReactivation writes a re-activated resident's cancellation of the
// pending swap (pendingMember cleared, idle clock restarted) to status before
// scaleOwner clears the drained mark. The mark is the only record of the
// re-activation: if the status write at the end of the pass failed after the
// mark was gone, the retry would read the old pendingMember and the old idle
// clock and drain the resident again.
func (r *ModelPoolReconciler) persistReactivation(
	ctx context.Context, base *inferencev1alpha1.ModelPool, isvc *inferencev1alpha1.InferenceService, owner string,
) error {
	if owner != residentUnit(base) || !drainedByPool(isvc) {
		return nil
	}
	if pendingUnit(base) == "" && base.Status.ResidentIdleSince == nil {
		return nil
	}
	recorded := base.DeepCopy()
	setPendingUnit(recorded, "")
	recorded.Status.ResidentIdleSince = nil
	if err := r.Status().Patch(ctx, recorded, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record re-activation of %q: %w", owner, err)
	}
	return nil
}

// memberNames returns the pool's member names in declaration order, giving the
// drain loop a deterministic iteration (map order is not stable).
func memberNames(pool *inferencev1alpha1.ModelPool) []string {
	names := make([]string, 0, len(pool.Spec.Members))
	for _, m := range pool.Spec.Members {
		names = append(names, m.InferenceServiceRef.Name)
	}
	return names
}

// memberIdle reports whether a serving member has no in-flight requests, using
// the same runtime idle-probe abstraction (IdleDetector) as the InferenceService
// rollout drain. A test hook (IdleCheck) overrides the probe; otherwise the
// member's backend probe polls its Service URL. Any error is returned so the
// caller fails closed (keeps the incumbent resident) rather than force-unloading
// a possibly-busy model.
func (r *ModelPoolReconciler) memberIdle(ctx context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error) {
	if r.IdleCheck != nil {
		return r.IdleCheck(ctx, isvc)
	}
	backend := resolveBackend(isvc)
	detector, ok := backend.(IdleDetector)
	if !ok {
		return false, errIdleUnsupported
	}
	baseURL := r.RolloutIdleBaseURL
	if baseURL == "" {
		port := int32(8080)
		if isvc.Spec.Endpoint != nil && isvc.Spec.Endpoint.Port > 0 {
			port = isvc.Spec.Endpoint.Port
		} else if isvc.Spec.ContainerPort != nil {
			port = *isvc.Spec.ContainerPort
		}
		baseURL = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", sanitizeDNSName(isvc.Name), isvc.Namespace, port)
	}
	// HTTPClient is optional on the struct and is not wired at any construction
	// site, so it is nil in the running operator. Passing nil straight through
	// panics inside net/http.(*Client).do the first time a swap needs an idle
	// check, which takes the whole reconcile down and wedges the pool in
	// Swapping: every request against it then burns the full swapBudget and
	// returns 503.
	//
	// It also defeats the fail-closed contract this function documents. The
	// probe cannot defer a swap if it panics before it can return an error.
	//
	// Same guard the rollout drain already uses (drain_before_rollout.go), and
	// the same default timeout, so both users of this probe behave alike.
	httpClient := r.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	return detector.IdleProbe(isvc, httpClient)(ctx, baseURL)
}

// metalMembers returns the names of members whose referenced Model targets a
// metal accelerator. Metal hosts have no device-plugin GPU gating, so v1 refuses
// to manage such pools (see markMetalUnsupported).
func (r *ModelPoolReconciler) metalMembers(ctx context.Context, pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService) ([]string, error) {
	var metal []string
	for _, name := range memberNames(pool) {
		isvc, ok := members[name]
		if !ok || isvc.Spec.ModelRef == "" {
			continue
		}
		model := &inferencev1alpha1.Model{}
		err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: isvc.Spec.ModelRef}, model)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if model.Spec.Hardware != nil && model.Spec.Hardware.Accelerator == acceleratorMetal {
			metal = append(metal, name)
		}
	}
	sort.Strings(metal)
	return metal, nil
}

// markMetalUnsupported reports a pool as unmanageable because one or more members
// are metal-backed. The reconciler makes no replica changes in this state, so it
// cannot cause a two-resident situation on a host it cannot GPU-gate.
func (r *ModelPoolReconciler) markMetalUnsupported(ctx context.Context, pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, metal []string, pullCond *metav1.Condition) (ctrl.Result, error) {
	before := pool.DeepCopy()

	memberStatuses := make([]inferencev1alpha1.ModelPoolMemberStatus, 0, len(pool.Spec.Members))
	for _, m := range pool.Spec.Members {
		name := m.InferenceServiceRef.Name
		ms := inferencev1alpha1.ModelPoolMemberStatus{Name: name}
		if isvc, ok := members[name]; ok {
			ms.Phase = isvc.Status.Phase
		}
		memberStatuses = append(memberStatuses, ms)
	}
	pool.Status.Members = memberStatuses
	pool.Status.Phase = inferencev1alpha1.ModelPoolPhaseDegraded
	pool.Status.ObservedGeneration = pool.Generation

	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               inferencev1alpha1.ConditionModelPoolMetalSupported,
		Status:             metav1.ConditionFalse,
		Reason:             "MetalMembersUnsupported",
		Message:            fmt.Sprintf("Metal-backed members are not supported in v1 (k8s GPU gating only): %v", metal),
		ObservedGeneration: pool.Generation,
	})
	setImagesPulledCondition(pool, pullCond)

	if apiequality.Semantic.DeepEqual(before.Status, pool.Status) {
		return ctrl.Result{}, nil
	}
	if err := r.Status().Patch(ctx, pool, client.MergeFrom(before)); err != nil {
		if apierrors.IsConflict(err) {
			//nolint:staticcheck // SA1019: keep the rate-limited retry on a write conflict; RequeueAfter would swap backoff for a fixed delay.
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// updateStatus patches the pool's status with MergeFrom(before). The caller
// must capture before BEFORE applyReclaimOwner runs: applyReclaimOwner mutates
// status.ResidentIdleSince, and a baseline taken after that mutation diffs the
// idle clock out of the patch, so it never persists and the reclaim never fires
// (the clock resets every reconcile). See the Reconcile call site.
//
// ownerHeld says this pass held the owner at zero replicas: it is not serving,
// whatever its own status still reports from before a drain, so the pool
// reports it pending rather than resident, and the activation the hold
// deferred stays recorded (#2578).
//
// keep names the residents kept beside the owner under spec.residentSets
// (#2669). They serve whatever state the owner is in, so a Ready member of one
// is reported resident, and they are recorded in status.coResident.
func (r *ModelPoolReconciler) updateStatus(ctx context.Context, pool, before *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, owner string, keep []string, ownerHeld, swapping bool, deferReason string, pullCond *metav1.Condition) error {
	memberStatuses := make([]inferencev1alpha1.ModelPoolMemberStatus, 0, len(pool.Spec.Members))
	for _, m := range pool.Spec.Members {
		name := m.InferenceServiceRef.Name
		ms := inferencev1alpha1.ModelPoolMemberStatus{Name: name}
		if isvc, ok := members[name]; ok {
			ms.Phase = isvc.Status.Phase
			unit := unitOf(pool, name)
			ownerServes := owner != "" && unit == owner && !ownerHeld
			ms.Resident = (ownerServes || slices.Contains(keep, unit)) && memberReady(isvc)
		}
		memberStatuses = append(memberStatuses, ms)
	}
	pool.Status.Members = memberStatuses

	ownerReady := !ownerHeld && unitReady(pool, members, owner)
	switch {
	case ownerReady:
		pool.Status.Phase = inferencev1alpha1.ModelPoolPhaseReady
		setResidentUnit(pool, owner)
		setPendingUnit(pool, "")
	case owner != "":
		if swapping {
			pool.Status.Phase = inferencev1alpha1.ModelPoolPhaseSwapping
		} else {
			pool.Status.Phase = inferencev1alpha1.ModelPoolPhasePending
		}
		setPendingUnit(pool, owner)
	default:
		pool.Status.Phase = inferencev1alpha1.ModelPoolPhasePending
		setResidentUnit(pool, "")
		setPendingUnit(pool, "")
	}
	pool.Status.CoResident = coResidentStatus(keep, residentUnit(pool))

	slotStatus := metav1.ConditionFalse
	slotReason := "Swapping"
	slotMsg := "No member resident yet"
	if ownerReady {
		slotStatus = metav1.ConditionTrue
		slotReason = "Resident"
		slotMsg = fmt.Sprintf("Member %q owns the shared GPU slot", owner)
		if isGroup(pool, owner) {
			slotMsg = fmt.Sprintf("Group %q owns the shared GPU slot", owner)
		}
		if co := pool.Status.CoResident; len(co) > 0 {
			slotMsg += fmt.Sprintf(", with %v resident beside it", co)
		}
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               inferencev1alpha1.ConditionModelPoolSlotAllocated,
		Status:             slotStatus,
		Reason:             slotReason,
		Message:            slotMsg,
		ObservedGeneration: pool.Generation,
	})
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               inferencev1alpha1.ConditionModelPoolMembersValid,
		Status:             metav1.ConditionTrue,
		Reason:             "AllResolved",
		Message:            "All member references resolve",
		ObservedGeneration: pool.Generation,
	})

	// SwapDeferred surfaces a held swap: the incumbent is still serving
	// (PodsBusy) or its idleness cannot be established (IdleCheckFailed). There
	// is no force-unload timeout, so this stays True until the incumbent is
	// genuinely idle.
	if deferReason != "" {
		msg := "Swap deferred: incumbent still serving in-flight requests"
		if deferReason == inferencev1alpha1.ReasonIdleCheckFailed {
			msg = "Swap deferred: incumbent idleness could not be established (fail-closed)"
		}
		apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
			Type:               inferencev1alpha1.ConditionModelPoolSwapDeferred,
			Status:             metav1.ConditionTrue,
			Reason:             deferReason,
			Message:            msg,
			ObservedGeneration: pool.Generation,
		})
	} else {
		apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
			Type:               inferencev1alpha1.ConditionModelPoolSwapDeferred,
			Status:             metav1.ConditionFalse,
			Reason:             "NotDeferred",
			Message:            "No swap is being deferred",
			ObservedGeneration: pool.Generation,
		})
	}

	// A managed (non-metal) pool always reports MetalSupported=True; the
	// metal-unsupported path is handled separately in markMetalUnsupported.
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               inferencev1alpha1.ConditionModelPoolMetalSupported,
		Status:             metav1.ConditionTrue,
		Reason:             "KubernetesGPU",
		Message:            "All members are k8s GPU-gated",
		ObservedGeneration: pool.Generation,
	})
	setImagesPulledCondition(pool, pullCond)

	pool.Status.ObservedGeneration = pool.Generation
	r.observeResidency(pool, owner)

	if apiequality.Semantic.DeepEqual(before.Status, pool.Status) {
		return nil
	}
	return r.Status().Patch(ctx, pool, client.MergeFrom(before))
}

func (r *ModelPoolReconciler) markInvalidMembers(ctx context.Context, pool *inferencev1alpha1.ModelPool, members map[string]*inferencev1alpha1.InferenceService, invalid []string, reason, messageFormat string, pullCond *metav1.Condition) (ctrl.Result, error) {
	before := pool.DeepCopy()
	// Hold for every reason: an invalid pool drains nothing, so a router
	// activation scaled up here would otherwise start next to the resident
	// (#2351).
	if err := r.holdOwnerUntilOthersClear(ctx, before, members); err != nil {
		return ctrl.Result{}, err
	}

	memberStatuses := make([]inferencev1alpha1.ModelPoolMemberStatus, 0, len(pool.Spec.Members))
	for _, m := range pool.Spec.Members {
		name := m.InferenceServiceRef.Name
		ms := inferencev1alpha1.ModelPoolMemberStatus{Name: name}
		if isvc, ok := members[name]; ok {
			ms.Phase = isvc.Status.Phase
		}
		memberStatuses = append(memberStatuses, ms)
	}
	pool.Status.Members = memberStatuses
	pool.Status.Phase = inferencev1alpha1.ModelPoolPhaseDegraded
	pool.Status.ObservedGeneration = pool.Generation

	sort.Strings(invalid)
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               inferencev1alpha1.ConditionModelPoolMembersValid,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            fmt.Sprintf(messageFormat, invalid),
		ObservedGeneration: pool.Generation,
	})
	setImagesPulledCondition(pool, pullCond)

	if apiequality.Semantic.DeepEqual(before.Status, pool.Status) {
		return ctrl.Result{RequeueAfter: modelPoolSwapRequeue}, nil
	}
	if err := r.Status().Patch(ctx, pool, client.MergeFrom(before)); err != nil {
		if apierrors.IsConflict(err) {
			//nolint:staticcheck // SA1019: keep the rate-limited retry on a write conflict; RequeueAfter would swap backoff for a fixed delay.
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: modelPoolSwapRequeue}, nil
}

func (r *ModelPoolReconciler) holdOwnerUntilOthersClear(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
) error {
	owner := resolveSlotOwner(pool, members)
	if !unitResolves(pool, members, owner) {
		return nil
	}
	for _, name := range unitMembers(pool, owner) {
		if isvc, ok := members[name]; ok && isvc.Spec.Autoscaling != nil {
			return nil
		}
	}

	// Skip exactly the owner's members. This path also runs for a pool whose
	// group is named like a member, where unitOf cannot tell the two apart.
	ownerMembers := unitMembers(pool, owner)
	// A running owner keeps the slot beside the units recorded resident with it
	// under spec.residentSets (#2669): their Pods are not an incumbent it waits
	// for, and holding it would unload it with no idle check.
	running := residentUnit(pool) == owner &&
		unitReady(pool, members, owner) && !unitDrained(pool, members, owner)
	var beside []string
	if running {
		beside = liveResidents(pool, members, owner)
	}
	desired := int32(1)
	for _, name := range memberNames(pool) {
		if slices.Contains(ownerMembers, name) || slices.Contains(beside, unitOf(pool, name)) {
			continue
		}
		member, ok := members[name]
		if !ok {
			if name == "" {
				continue
			}
			// A member deleted while still listed leaves Pods that hold the
			// GPU until they exit. Its Pods are found by name alone (#2351).
			member = &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pool.Namespace},
			}
		}
		if member.Spec.Autoscaling != nil {
			// Autoscaling can recreate a missing Pod after this reconcile.
			desired = 0
			break
		}
		pods, err := r.memberPods(ctx, member)
		if err != nil {
			return err
		}
		if len(pods) > 0 {
			desired = 0
			break
		}
	}

	if desired == 1 {
		ownClear, err := r.unitDrainedPodsGone(ctx, pool, members, owner)
		if err != nil {
			return err
		}
		if !ownClear {
			desired = 0
		}
	}

	if desired == 0 && unitScaledUp(pool, members, owner) {
		if err := r.recordPendingOwner(ctx, pool, owner); err != nil {
			return err
		}
	}
	return r.scaleOwner(ctx, pool, members, owner, desired)
}

// settleOwner scales the slot owner to one, or holds it at zero while an
// incumbent's Pods (othersClear false) or its own Pods from a drain are still
// present, and reports whether it held. A held owner that something already
// scaled up is recorded as status.pendingMember first, so the activation the
// hold erases is not lost (#2240).
func (r *ModelPoolReconciler) settleOwner(
	ctx context.Context,
	pool, statusBefore *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	owner string,
	othersClear bool,
) (bool, error) {
	ownClear, err := r.unitDrainedPodsGone(ctx, pool, members, owner)
	if err != nil {
		return false, err
	}
	// The co-residence gate exists for an owner that is starting: it waits for
	// the incumbent's Pods to clear before scaling up. An owner already serving
	// as the recorded resident is not starting, so it keeps the slot even while
	// another member's Pods are still present (#2533). The owner is a unit, so
	// a resident group counts once all of it serves and none of it is drained.
	runningOwner := residentUnit(pool) == owner &&
		unitReady(pool, members, owner) && !unitDrained(pool, members, owner)
	if (othersClear || runningOwner) && ownClear {
		return false, r.scaleOwner(ctx, statusBefore, members, owner, 1)
	}
	if unitScaledUp(pool, members, owner) {
		if err := r.recordPendingOwner(ctx, pool, owner); err != nil {
			return false, err
		}
	}
	return true, r.scaleOwner(ctx, statusBefore, members, owner, 0)
}

// drainUnit drains every member of a unit that does not own the slot, and
// returns the reason it deferred instead ("" when it did not) and whether any
// of the unit's Pods are still present. One Pod list per member answers both:
// a Terminating Pod counts as present (its allocation is not released yet)
// and is not serving for the idle verdict.
//
// A unit is drained all at once or not at all. When any member of a group is
// busy or its idleness cannot be established, none of the group is drained:
// unloading the idle members would break the group for its clients while the
// busy one still holds the GPU, and the swap would wait all the same.
func (r *ModelPoolReconciler) drainUnit(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	unit string,
) (string, bool, error) {
	log := logf.FromContext(ctx)
	deferReason := ""
	podsLeft := false
	var targets []*inferencev1alpha1.InferenceService
	for _, name := range unitMembers(pool, unit) {
		isvc, ok := members[name]
		if !ok {
			continue
		}
		pods, err := r.memberPods(ctx, isvc)
		if err != nil {
			return "", false, err
		}
		if len(pods) > 0 {
			// Scaled to zero but its Pods (and the GPU/unified-memory
			// allocation) are not yet released; the owner must wait so the two
			// never co-reside.
			podsLeft = true
		}
		if memberReady(isvc) {
			switch r.memberIdleVerdict(ctx, isvc, pods) {
			case idleVerdictIdle:
			case idleVerdictBusy:
				// Busy: let the in-flight request finish; do not unload.
				deferReason = inferencev1alpha1.ReasonPodsBusy
			default:
				// Fail closed: keep the incumbent resident.
				log.Info("member idleness unestablished; deferring swap", "member", name)
				deferReason = inferencev1alpha1.ReasonIdleCheckFailed
			}
		}
		targets = append(targets, isvc)
	}
	if deferReason != "" {
		return deferReason, true, nil
	}
	for _, isvc := range targets {
		if err := r.drainMember(ctx, isvc); err != nil {
			return "", false, err
		}
	}
	return "", podsLeft, nil
}

// unitDrainedPodsGone is drainedPodsGone for every member of unit.
func (r *ModelPoolReconciler) unitDrainedPodsGone(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
	unit string,
) (bool, error) {
	for _, name := range unitMembers(pool, unit) {
		isvc, ok := members[name]
		if !ok {
			continue
		}
		gone, err := r.drainedPodsGone(ctx, isvc)
		if err != nil || !gone {
			return false, err
		}
	}
	return true, nil
}

// drainedPodsGone reports whether a member the pool drained has no Pod left
// terminating. Re-activated before its old Pod is gone, the member's
// Deployment would start a second Pod beside one whose process can still hold
// the memory, the co-residence the drain gate exists to prevent (#2578). The
// drained mark limits the wait to a member coming back from a drain: a
// resident the pool never released is not held for its own rollout or an
// evicted Pod, so it keeps serving through them.
func (r *ModelPoolReconciler) drainedPodsGone(ctx context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error) {
	if !drainedByPool(isvc) {
		return true, nil
	}
	pods, err := r.memberPods(ctx, isvc)
	if err != nil {
		return false, err
	}
	for i := range pods {
		if pods[i].DeletionTimestamp != nil {
			return false, nil
		}
	}
	return true, nil
}

func (r *ModelPoolReconciler) observeResidency(pool *inferencev1alpha1.ModelPool, owner string) {
	// A member kept beside the owner (#2669) serves while the owner loads, so it
	// counts as resident whenever status reports it so.
	kept := map[string]bool{}
	for _, ms := range pool.Status.Members {
		if ms.Resident && unitOf(pool, ms.Name) != owner {
			kept[ms.Name] = true
		}
	}
	for _, m := range pool.Spec.Members {
		name := m.InferenceServiceRef.Name
		val := 0.0
		if owner != "" && unitOf(pool, name) == owner && pool.Status.Phase == inferencev1alpha1.ModelPoolPhaseReady {
			val = 1.0
		}
		if kept[name] {
			val = 1.0
		}
		llmkubemetrics.ModelPoolResident.WithLabelValues(pool.Namespace, pool.Name, name).Set(val)
	}
}

func (r *ModelPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&inferencev1alpha1.ModelPool{}).
		Watches(
			&inferencev1alpha1.InferenceService{},
			handler.EnqueueRequestsFromMapFunc(r.findModelPoolsForInferenceService),
		).
		// keepImagesPulled (#2648): a puller's rollout reports through
		// ImagesPulled, and a member Deployment re-rendered with a new image
		// re-renders its puller. Only a spec change can re-render one, so the
		// Deployment's status churn during a swap is filtered out.
		Owns(&appsv1.DaemonSet{}).
		Watches(
			&appsv1.Deployment{},
			handler.EnqueueRequestsFromMapFunc(r.findModelPoolsForDeployment),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		// A puller is pinned to the nodes that advertise its member's device
		// resource, so a GPU node that joins, leaves, or changes what it
		// advertises re-pins it. Node status heartbeats are filtered out.
		Watches(
			&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.findModelPoolsKeepingImages),
			builder.WithPredicates(nodeAllocatableChanged),
		)
	// A DRA member's puller is pinned to the nodes publishing a device its
	// claims can use, and a driver publishes its slices after the Node joins.
	// A watch on a kind the API server does not serve keeps the controller
	// from starting, so a cluster without DRA gets none; its members cannot
	// use claims anyway.
	if _, err := mgr.GetRESTMapper().RESTMapping(resourcev1.SchemeGroupVersion.WithKind("ResourceSlice").GroupKind(),
		resourcev1.SchemeGroupVersion.Version); err == nil {
		b = b.Watches(
			&resourcev1.ResourceSlice{},
			handler.EnqueueRequestsFromMapFunc(r.findModelPoolsKeepingImages),
			builder.WithPredicates(resourceSliceSpecChanged),
		)
	} else if !apimeta.IsNoMatchError(err) {
		return fmt.Errorf("look up ResourceSlice API: %w", err)
	}
	return b.Named("modelpool").Complete(r)
}

// findModelPoolsForInferenceService enqueues every ModelPool in the changed
// InferenceService's namespace that lists it as a member. Pools do not own
// their members (members are independent, user-managed InferenceServices), so a
// mapfunc watch replaces owner-reference propagation.
func (r *ModelPoolReconciler) findModelPoolsForInferenceService(ctx context.Context, obj client.Object) []reconcile.Request {
	isvc, ok := obj.(*inferencev1alpha1.InferenceService)
	if !ok {
		return nil
	}
	pools := &inferencev1alpha1.ModelPoolList{}
	if err := r.List(ctx, pools, client.InNamespace(isvc.Namespace)); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range pools.Items {
		for _, m := range pools.Items[i].Spec.Members {
			if m.InferenceServiceRef.Name == isvc.Name {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Name:      pools.Items[i].Name,
						Namespace: pools.Items[i].Namespace,
					},
				})
				break
			}
		}
	}
	return requests
}

// replicasOf returns the member's desired replica count, treating an unset
// spec.replicas as 1 (the InferenceService default).
func replicasOf(isvc *inferencev1alpha1.InferenceService) int32 {
	if isvc.Spec.Replicas == nil {
		return 1
	}
	return *isvc.Spec.Replicas
}

// memberReady reports whether a member InferenceService is serving.
func memberReady(isvc *inferencev1alpha1.InferenceService) bool {
	return isvc != nil && isvc.Status.Phase == PhaseReady
}
