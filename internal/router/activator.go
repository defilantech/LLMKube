/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

// ErrHoldBudgetExceeded is returned by Activator.Acquire when the caller's
// hold budget elapses before its target member became resident. The proxy
// maps it to a 503 + Retry-After (the standards-correct "temporarily
// unavailable" signal), never a 429.
var ErrHoldBudgetExceeded = errors.New("model pool activation hold budget exceeded")

// ErrSwapDeadlineExceeded is returned by Activator.Acquire when the swap for
// its target was abandoned at the pool's swap deadline because the member never
// became resident. The proxy maps it to the same 503 + Retry-After as
// ErrHoldBudgetExceeded: it is the same transient, retryable condition.
var ErrSwapDeadlineExceeded = errors.New("model pool swap abandoned at its deadline")

// ErrIncumbentBusy is returned by Activator.AcquireWithMode under
// PoolActivationIfIdle when the target member is not resident and the
// resident member has in-flight requests. No swap is started and nothing is
// held; the caller falls through to its next backend.
var ErrIncumbentBusy = errors.New("model pool incumbent busy; swap not started")

// ErrPoolPinned is returned by Activator.Acquire, in every activation mode, when
// the pool's spec.activeMember forces another member into the slot. The pool
// reverts any activation of the target while the force is set, so nothing is
// held and no swap is started; the caller falls through to its next backend.
var ErrPoolPinned = errors.New("model pool slot is forced to another member")

// ErrNoResidentMember is returned by Activator.AcquireWithMode under
// PoolActivationAnyLoaded when the target member is not currently resident.
// No swap is started and nothing is held; the proxy skips the backend so it
// can serve another listed member that is resident, and only loads a member
// when none of the rule's backends is resident. It is internal to the proxy
// dispatch loop and never maps directly to a client error.
var ErrNoResidentMember = errors.New("model pool member not resident; no swap started")

// errSwapPinnedAway is the cancel cause of a swap whose target lost the slot to
// spec.activeMember while it was loading.
var errSwapPinnedAway = errors.New("model pool swap target lost the slot to spec.activeMember")

// MemberController is the slice of Kubernetes operations the Activator needs to
// drive a ModelPool swap. It is an interface so the swap policy is unit-testable
// without a live cluster: tests inject a fake, production injects the
// controller-runtime-backed implementation in activator_k8s.go.
type MemberController interface {
	// Activate commits a swap by making isvc the pool's desired owner (it
	// scales the member to one replica). The ModelPoolReconciler drains and
	// unloads the incumbent before the target loads. Activate must be
	// idempotent.
	Activate(ctx context.Context, namespace, isvc string) error

	// Deactivate scales isvc back to zero replicas. Called when a held request
	// gives up and no other caller still wants the member, and by the swap
	// goroutine to clean up a target after a deadline abandonment or a swap
	// failure with no waiters, so the pool does not keep a member scaled up for
	// nobody. Idempotent; scaling an already-zero member is a no-op.
	Deactivate(ctx context.Context, namespace, isvc string) error

	// WaitReady blocks until isvc is Serving or ctx is done.
	WaitReady(ctx context.Context, namespace, isvc, service string) error

	// Serving reports whether a request dispatched to isvc now reaches it: the
	// member reports the Ready phase and its Service routes to a ready
	// endpoint. service names that Service. Used to seed which member is
	// resident on a cold proxy start and to re-verify that belief.
	Serving(ctx context.Context, namespace, isvc, service string) (bool, error)

	// ActiveMember returns the member the pool's spec.activeMember forces into
	// the slot, or "" when the pool forces none.
	ActiveMember(ctx context.Context, namespace, pool string) (string, error)
}

// Activator owns the cross-pod sticky swap policy for every ModelPool the proxy
// fronts. It holds cross-model requests open while the incumbent drains and the
// target loads (the activator pattern) and coalesces same-model demand to avoid
// GPU ping-pong: a cross-model request flips the slot only once the incumbent
// is fully idle. All swaps for a pool are serialized so at most one unit (see
// poolRuntime.unitOf) is ever made resident at a time, mirroring the
// controller-side exclusive-slot invariant from the request path. A pool with
// resident sets (#2669) keeps the residents that share a set with a swap's
// target: the swap waits only for the others to go idle.
type Activator struct {
	ctrl    MemberController
	logger  *slog.Logger
	router  string
	baseCtx context.Context

	// resyncInterval bounds how stale the activator's belief about a pool's
	// resident member may be. reconcileResident re-checks whether members are
	// Serving at most once per interval per pool (the proxy's Kubernetes
	// client is direct, so a re-check is a live API call), trading a small
	// self-heal latency for not adding an API round-trip to the hot path.
	resyncInterval time.Duration

	// pinInterval bounds how stale the activator's view of a pool's
	// spec.activeMember may be: refreshPin reads it at most once per interval
	// per pool, and a held request looks again every interval.
	pinInterval time.Duration

	// pinReadTimeout bounds one such read, which runs under mu.
	pinReadTimeout time.Duration

	// beforePublishFailure, when non-nil, runs in the swap goroutine on a failed
	// swap just before it takes mu to record the outcome and wake the waiters.
	// It exists so a test can hold that window open and drive a request into it.
	// Always nil in production.
	beforePublishFailure func()

	mu    sync.Mutex
	pools map[string]*poolRuntime
}

// swapFailure is one failed swap's outcome. gen is the swapGen of the swap that
// produced it, so a caller can tell its own swap's outcome from one recorded
// before it registered. Guarded by Activator.mu.
type swapFailure struct {
	gen uint64
	err error
}

// poolRuntime is the per-pool swap state, guarded by Activator.mu.
type poolRuntime struct {
	namespace string
	pool      string
	members   []string

	// groups is the pool's member groups (BackendPool.Groups), refreshed from
	// the config on every Acquire.
	groups map[string][]string

	// residentSets is the pool's resident sets (BackendPool.ResidentSets),
	// refreshed from the config on every Acquire.
	residentSets [][]string

	// resident is the unit (see unitOf) the activator believes owns the slot,
	// or "" when the pool is cold. residentCheckedAt is when reconcileResident
	// last verified that belief against whether the unit's members are
	// Serving; the zero value means never (a cold pool, or a belief
	// invalidated by the dispatch-failure self-heal), which forces the next
	// Acquire to re-verify.
	resident          string
	residentCheckedAt time.Time

	// coResident holds the units resident beside resident because a resident
	// set lets them stay (#2669). reconcileResident verifies them with
	// resident.
	coResident map[string]bool

	// activeMember is the member spec.activeMember forces into the slot, or ""
	// when nothing is forced (#2533). pinCheckedAt is when refreshPin last read
	// it.
	activeMember string
	pinCheckedAt time.Time

	// swapping is true while a background goroutine is draining + loading a new
	// owner; swapTarget names that owner's unit. All callers wait until the swap
	// completes so no request is dispatched to a member that is being torn down.
	// The swap runs under the Activator's baseCtx, not any caller context, so a
	// client disconnecting mid-swap never aborts an in-progress load.
	swapping   bool
	swapTarget string

	// swapKeep names the residents the swap in flight keeps beside its target.
	// They are not torn down, so requests for them are served during the swap.
	swapKeep []string

	// swapGen identifies the swap that currently owns the fields above. A
	// cancelled swap's goroutine can wake up after a fresh swap for the same
	// pool has already started; without this generation it would clear the new
	// swap's swapping/swapTarget state and leave the pool believing nothing is
	// in flight while an activation is still running.
	swapGen uint64

	// swapAbort cancels the swap in flight, recording why.
	swapAbort context.CancelCauseFunc

	// swapErr records the outcome of the most recent failed swap, keyed by the
	// target unit. An entry is never consumed on read, only superseded by the
	// next failure for that unit: the generation it carries is what tells a
	// caller that waited on the failed swap from one that arrived afterwards.
	swapErr map[string]swapFailure

	// inflight counts in-flight blocking requests per member. waiting counts
	// callers currently held open for a member that is not yet resident.
	inflight map[string]int
	waiting  map[string]int

	// waitingSince is when the current run of held requests for a unit began:
	// set when the unit's held requests go from zero to one and cleared when
	// they return to zero. spec.swapDelay is timed from it, so a request that
	// arrives while an earlier one for the same unit is held inherits that
	// request's clock, and one that arrives after they all left starts afresh.
	waitingSince map[string]time.Time

	// change is closed and replaced on every state transition so waiters can
	// re-evaluate without a busy loop. Guarded by Activator.mu.
	change chan struct{}
}

// NewActivator constructs an Activator. baseCtx bounds swap operations
// (activate + wait-ready) and must outlive individual requests: a caller
// disconnecting mid-swap must not abort an in-progress load, so the swap runs
// under baseCtx, not the request context.
func NewActivator(baseCtx context.Context, ctrl MemberController, router string, logger *slog.Logger) *Activator {
	if logger == nil {
		logger = slog.Default()
	}
	if router == "" {
		router = "default"
	}
	return &Activator{
		ctrl:           ctrl,
		logger:         logger,
		router:         router,
		baseCtx:        baseCtx,
		resyncInterval: residentResyncInterval,
		pinInterval:    residentResyncInterval,
		pinReadTimeout: defaultPinReadTimeout,
		pools:          make(map[string]*poolRuntime),
	}
}

func (a *Activator) runtime(p *BackendPool) *poolRuntime {
	key := p.Namespace + "/" + p.Name
	pr, ok := a.pools[key]
	if !ok {
		pr = &poolRuntime{
			namespace:    p.Namespace,
			pool:         p.Name,
			members:      append([]string(nil), p.Members...),
			swapErr:      make(map[string]swapFailure),
			inflight:     make(map[string]int),
			waiting:      make(map[string]int),
			waitingSince: make(map[string]time.Time),
			coResident:   make(map[string]bool),
			change:       make(chan struct{}),
		}
		a.pools[key] = pr
	}
	return pr
}

// unitOf returns the slot unit member belongs to: its ModelPool member group
// (#2661), whose members are made resident together and swapped out together,
// or the member itself. Swap state (resident, swapTarget, swapErr,
// waitingSince) is kept per unit; request counts (inflight, waiting) stay per
// member. The controller rejects a group named like a member, so one string
// names a unit.
func (pr *poolRuntime) unitOf(member string) string {
	for group, names := range pr.groups {
		for _, n := range names {
			if n == member {
				return group
			}
		}
	}
	return member
}

// unitMembers returns the members of unit: the ones a swap to it activates and
// waits on, and the ones a swap away from it waits to go idle.
func (pr *poolRuntime) unitMembers(unit string) []string {
	if names, ok := pr.groups[unit]; ok && len(names) > 0 {
		return names
	}
	return []string{unit}
}

// pinnedAway reports whether spec.activeMember forces a unit other than unit
// into the slot. Forcing one member of a group forces the whole group, as the
// ModelPool controller does.
func (pr *poolRuntime) pinnedAway(unit string) bool {
	return pr.activeMember != "" && pr.unitOf(pr.activeMember) != unit
}

// holdError returns why a request held for unit cannot be served by waiting on,
// or nil. Caller holds mu.
func (pr *poolRuntime) holdError(unit string, arrivalGen uint64) error {
	// spec.activeMember was set while the request was held: the pool no longer
	// loads its member (#2533).
	if pr.pinnedAway(unit) {
		return ErrPoolPinned
	}
	// A swap the caller waited on may have failed. Every caller registered
	// before the failure gets it, so this read must not consume the entry; a
	// caller that arrived afterwards starts a fresh load instead.
	if f, ok := pr.swapErr[unit]; ok && f.gen >= arrivalGen {
		return f.err
	}
	return nil
}

// isResident reports whether unit owns the slot or is resident beside the
// unit that does.
func (pr *poolRuntime) isResident(unit string) bool {
	return unit != "" && (pr.resident == unit || pr.coResident[unit])
}

// availableResident reports whether unit is resident and not being torn down
// by a swap in flight. A resident the swap keeps (#2669) keeps serving.
func (pr *poolRuntime) availableResident(unit string) bool {
	return pr.isResident(unit) && (!pr.swapping || slices.Contains(pr.swapKeep, unit))
}

// allowedCandidates filters candidates to those spec.activeMember allows in
// the slot, preserving their order. An empty pool force allows every candidate.
func (pr *poolRuntime) allowedCandidates(candidates []string) []string {
	if pr.activeMember == "" {
		return candidates
	}
	allowed := make([]string, 0, len(candidates))
	for _, member := range candidates {
		if !pr.pinnedAway(pr.unitOf(member)) {
			allowed = append(allowed, member)
		}
	}
	return allowed
}

// residentUnits returns every resident unit, the owner and those beside it, in
// the pool's member order.
func (pr *poolRuntime) residentUnits() []string {
	var units []string
	for _, m := range pr.members {
		unit := pr.unitOf(m)
		if pr.isResident(unit) && !slices.Contains(units, unit) {
			units = append(units, unit)
		}
	}
	// A believed resident the member list does not name (pr.members is taken
	// when the pool is first seen) still has to leave before a unit that
	// shares no set with it loads.
	var rest []string
	if pr.resident != "" && !slices.Contains(units, pr.resident) {
		rest = append(rest, pr.resident)
	}
	for unit := range pr.coResident {
		if !slices.Contains(units, unit) && !slices.Contains(rest, unit) {
			rest = append(rest, unit)
		}
	}
	sort.Strings(rest)
	return append(units, rest...)
}

// swapPlan splits the residents for a swap to target into those a resident
// set keeps beside it and those that must be unloaded first. It makes the
// choice the ModelPool controller makes (ResidentSetKeep), with in-flight and
// held requests as what makes a unit busy. Without resident sets every
// resident is unloaded. Caller holds mu.
func (pr *poolRuntime) swapPlan(target string) (keep, unload []string) {
	var residents []string
	for _, unit := range pr.residentUnits() {
		if unit != target {
			residents = append(residents, unit)
		}
	}
	keep = ResidentSetKeep(pr.residentSets, target, residents,
		func(u string) int { return len(pr.unitMembers(u)) },
		func(u string) bool { return !pr.unitsIdle([]string{u}) })
	for _, unit := range residents {
		if !slices.Contains(keep, unit) {
			unload = append(unload, unit)
		}
	}
	return keep, unload
}

// unitsIdle reports whether no member of units has a request in flight or
// held for it.
func (pr *poolRuntime) unitsIdle(units []string) bool {
	for _, u := range units {
		if pr.unitInflight(u) > 0 || pr.unitWaiting(u) > 0 {
			return false
		}
	}
	return true
}

// unitInflight sums the in-flight requests across unit's members.
func (pr *poolRuntime) unitInflight(unit string) int {
	n := 0
	for _, m := range pr.unitMembers(unit) {
		n += pr.inflight[m]
	}
	return n
}

// unitWaiting sums the held requests across unit's members.
func (pr *poolRuntime) unitWaiting(unit string) int {
	n := 0
	for _, m := range pr.unitMembers(unit) {
		n += pr.waiting[m]
	}
	return n
}

// notify wakes every waiter so it re-evaluates the pool state. Caller holds mu.
func (pr *poolRuntime) notify() {
	close(pr.change)
	pr.change = make(chan struct{})
}

// Acquire makes member the resident owner of its pool slot before the caller
// dispatches, holding the request open (coalescing behind same-model demand and
// draining the incumbent) until the swap is safe. It returns a release func the
// caller must invoke exactly once when the request completes. A non-nil error
// (ErrHoldBudgetExceeded, ErrSwapDeadlineExceeded, ErrPoolPinned, a swap
// failure, or a context error) means the caller should not dispatch; an
// in-progress load is never aborted by a caller giving up.
func (a *Activator) Acquire(ctx context.Context, p *BackendPool) (func(), error) {
	return a.AcquireWithMode(ctx, p, PoolActivationWait)
}

// AcquireWithMode is Acquire with an explicit pool activation mode. Under
// PoolActivationWait it behaves exactly like Acquire. Under
// PoolActivationIfIdle a cross-model request whose incumbent is busy returns
// ErrIncumbentBusy at once instead of being held: a swap is only ever started
// when the incumbent is idle, so the request can be served on whichever member
// is warm. Under PoolActivationAnyLoaded a target that is not resident returns
// ErrNoResidentMember at once without starting a swap, so the caller can serve
// another listed resident member; the load phase uses acquireAnyLoaded. A swap
// already in flight is waited on in Wait and IfIdle modes, because the
// incumbent is unloading and cannot serve the request either way.
func (a *Activator) AcquireWithMode(ctx context.Context, p *BackendPool, mode string) (func(), error) {
	return a.acquire(ctx, p, mode, false)
}

// acquire is AcquireWithMode. skipSwapDelay lets this caller start a swap
// without waiting out spec.swapDelay: the proxy sets it when it re-holds a
// request whose dispatch was refused after its first hold. That request was
// already admitted, so it is not the probe the delay protects the resident
// from, and holding it for the delay again would only add latency.
func (a *Activator) acquire(ctx context.Context, p *BackendPool, mode string, skipSwapDelay bool) (func(), error) {
	member := p.Member

	a.mu.Lock()
	pr := a.runtime(p)
	pr.groups = p.Groups
	pr.residentSets = p.ResidentSets
	unit := pr.unitOf(member)
	a.refreshPin(ctx, pr)
	if pr.pinnedAway(unit) {
		// Refused before it registers: a registered request makes its member
		// busy, and a displaced resident that looks busy holds off the swap to
		// the forced member.
		a.mu.Unlock()
		return nil, ErrPoolPinned
	}
	if err := a.reconcileResident(ctx, pr, p); err != nil {
		// Reconciliation is best-effort: a failed status read just means we keep
		// the current belief (or treat the pool as cold) and let the next swap or
		// resync converge residency.
		a.logger.Warn("model pool resident reconcile failed", "pool", pr.pool, "error", err)
	}
	if mode == PoolActivationAnyLoaded && !pr.availableResident(unit) {
		// The member is not resident: skip it without registering a waiter,
		// swapping, or scheduling a deactivate. This branch sits before the
		// waiting registration and defer so the skip has no side effects.
		a.mu.Unlock()
		return nil, ErrNoResidentMember
	}

	if pr.unitWaiting(unit) == 0 {
		pr.waitingSince[unit] = time.Now()
	}
	pr.waiting[member]++
	a.observeWaiting(pr, member)
	// A swap away from an idle resident may start only once member's unit has
	// been wanted for spec.swapDelay. The run of held requests this one joined
	// cannot end while it is registered, so the time is fixed here.
	swapAllowedAt := pr.waitingSince[unit].Add(p.SwapDelay)
	if skipSwapDelay {
		swapAllowedAt = time.Time{}
	}
	var delayTimer *time.Timer
	var delayC <-chan time.Time
	defer func() {
		if delayTimer != nil {
			delayTimer.Stop()
		}
	}()
	pinTicker := time.NewTicker(a.pinInterval)
	defer pinTicker.Stop()
	// arrivalGen is the swap this caller will wait through, or the one it will
	// start itself. The comparison against a recorded failure is >= because a
	// caller waits through every swap that begins after it registers.
	arrivalGen := pr.swapGen
	if !pr.swapping {
		arrivalGen++
	}
	holdStart := time.Now()

	release := func() {
		a.mu.Lock()
		if pr.inflight[member] > 0 {
			pr.inflight[member]--
		}
		if pr.unitInflight(unit) == 0 {
			// The resident just went idle; wake waiters so a queued cross-model
			// request can flip the slot.
			pr.notify()
		}
		a.mu.Unlock()
	}

	defer func() {
		a.mu.Lock()
		pr.waiting[member]--
		if pr.unitWaiting(unit) == 0 {
			delete(pr.waitingSince, unit)
		}
		a.observeWaiting(pr, member)
		// A started swap keeps loading: a target that comes up is warm for the
		// retry, and spec.swapBudget is what bounds one that never does, so the
		// lone caller that gave up does not throw away a load already paid for.
		// Only a unit no activation claims is scaled back down.
		//
		// The deactivate stays asynchronous (it is a live API call and this is a
		// request goroutine), but it must re-check pool state under the lock
		// before patching: a request for the same member can arrive in this
		// window, start a swap and scale the member up, and a stale deactivate
		// landing afterwards would scale it back to zero.
		if pr.unitWaiting(unit) == 0 && !pr.isResident(unit) {
			a.mu.Unlock()
			go a.deactivateIfUnwanted(pr, unit)
			return
		}
		a.mu.Unlock()
	}()

	for {
		if err := pr.holdError(unit, arrivalGen); err != nil {
			a.mu.Unlock()
			return nil, err
		}

		// Fast path: our member's unit already owns the slot and no swap is
		// unwinding it. Coalesce onto it: same-model demand is always served on
		// the warm member and never triggers a swap. A cross-model request
		// cannot preempt the resident while it is busy; the flip happens only
		// once the resident is fully idle (the swap branch below). A resident
		// that the swap in flight keeps (#2669) is not being torn down, so it
		// keeps serving through the swap.
		if pr.availableResident(unit) {
			pr.inflight[member]++
			prommetrics.ModelPoolCoalescedTotal.WithLabelValues(a.router, pr.pool, member).Inc()
			a.mu.Unlock()
			return release, nil
		}

		// Start a swap to our member's unit when none is running and the
		// incumbent is idle (drain-before-swap; a busy incumbent is never
		// preempted). The swap itself runs in the background under baseCtx;
		// this caller just waits for it. An incumbent with requests still
		// registered for it is not idle either: right after a swap makes it
		// resident, the requests that waited for that swap are woken together
		// with everyone else's, and until they take the lock they show no
		// in-flight work. Swapping it out then would load the requested member
		// and throw it away before it served anything (#2533). Only the
		// residents the swap unloads must be idle: those a resident set keeps
		// beside our unit stay, busy or not (#2669).
		if !pr.swapping && !pr.isResident(unit) {
			keep, unload := pr.swapPlan(unit)
			if pr.unitsIdle(unload) {
				// spec.swapDelay: hold the swap until member has been wanted
				// for the delay, so a client that gives up sooner (a probe
				// with a short timeout) never unloads the resident. A cold
				// pool, or a swap that unloads nothing, has nothing to
				// protect and loads at once.
				if wait := time.Until(swapAllowedAt); len(unload) > 0 && wait > 0 {
					if delayTimer == nil {
						delayTimer = time.NewTimer(wait)
						delayC = delayTimer.C
					}
				} else {
					a.startSwap(pr, p, swapSource(pr.resident, unload), unit, keep, holdStart, p.SwapBudget)
				}
			} else if mode == PoolActivationIfIdle {
				prommetrics.ModelPoolBusySkipsTotal.WithLabelValues(a.router, pr.pool, member).Inc()
				a.mu.Unlock()
				return nil, ErrIncumbentBusy
			}
		}

		// Wait for a state change, bounded by the caller's hold budget (its
		// context deadline). A client disconnect (ctx canceled) drops this held
		// request without aborting any in-progress load.
		ch := pr.change
		a.mu.Unlock()
		select {
		case <-ch:
			a.mu.Lock()
		case <-delayC:
			// The timer fires once; later passes see the delay as elapsed.
			delayC = nil
			a.mu.Lock()
		case <-pinTicker.C:
			a.mu.Lock()
			a.refreshPin(ctx, pr)
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ErrHoldBudgetExceeded
			}
			return nil, ctx.Err()
		}
	}
}

// dedupeCandidateMembers preserves request order while dropping empty and
// repeated members.
func dedupeCandidateMembers(members []string) []string {
	candidates := make([]string, 0, len(members))
	seen := make(map[string]bool, len(members))
	for _, m := range members {
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		candidates = append(candidates, m)
	}
	return candidates
}

// stopAnyLoadedDelay releases the swapDelay timer owned by an AnyLoaded wait
// before it is replaced or finished.
func stopAnyLoadedDelay(delayTimer **time.Timer, delayC *<-chan time.Time) {
	if *delayTimer == nil {
		return
	}
	if !(*delayTimer).Stop() {
		select {
		case <-(*delayTimer).C:
		default:
		}
	}
	*delayTimer = nil
	*delayC = nil
}

// releaseAnyLoadedSlot returns member's in-flight count under a.mu and wakes
// waiters when its unit goes idle.
func (a *Activator) releaseAnyLoadedSlot(pr *poolRuntime, member string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if pr.inflight[member] > 0 {
		pr.inflight[member]--
	}
	if pr.unitInflight(pr.unitOf(member)) == 0 {
		pr.notify()
	}
}

// finishAnyLoadedWait returns target's waiting count under a.mu and schedules
// a scale-down only when no candidate was chosen and nothing remains held.
func (a *Activator) finishAnyLoadedWait(pr *poolRuntime, target, targetUnit, chosen string) {
	a.mu.Lock()
	pr.waiting[target]--
	if pr.unitWaiting(targetUnit) == 0 {
		delete(pr.waitingSince, targetUnit)
	}
	a.observeWaiting(pr, target)
	if chosen == "" && pr.unitWaiting(targetUnit) == 0 && !pr.isResident(targetUnit) {
		a.mu.Unlock()
		go a.deactivateIfUnwanted(pr, targetUnit)
		return
	}
	a.mu.Unlock()
}

// switchAnyLoadedTarget transfers the held request's waiting registration
// under a.mu when spec.activeMember removes the current target from the
// allowed candidates, preserving the delay clock when both share a unit.
func (a *Activator) switchAnyLoadedTarget(
	pr *poolRuntime,
	target, targetUnit *string,
	swapAllowedAt *time.Time,
	next string,
	delay time.Duration,
	delayTimer **time.Timer,
	delayC *<-chan time.Time,
) {
	nextUnit := pr.unitOf(next)
	sameUnit := nextUnit == *targetUnit
	pr.waiting[*target]--
	if !sameUnit && pr.unitWaiting(*targetUnit) == 0 {
		delete(pr.waitingSince, *targetUnit)
	}
	a.observeWaiting(pr, *target)
	if !sameUnit && pr.unitWaiting(nextUnit) == 0 {
		pr.waitingSince[nextUnit] = time.Now()
	}
	pr.waiting[next]++
	a.observeWaiting(pr, next)
	*target = next
	*targetUnit = nextUnit
	*swapAllowedAt = pr.waitingSince[nextUnit].Add(delay)
	stopAnyLoadedDelay(delayTimer, delayC)
}

// takeAnyLoadedResident claims the first allowed resident member's slot under
// a.mu and counts the coalesced request.
func (a *Activator) takeAnyLoadedResident(pr *poolRuntime, allowed []string) (string, bool) {
	for _, m := range allowed {
		if pr.availableResident(pr.unitOf(m)) {
			pr.inflight[m]++
			prommetrics.ModelPoolCoalescedTotal.WithLabelValues(a.router, pr.pool, m).Inc()
			return m, true
		}
	}
	return "", false
}

// maybeStartAnyLoadedSwap starts the target load under a.mu only after its
// unload set is idle and its swapDelay has elapsed.
func (a *Activator) maybeStartAnyLoadedSwap(
	pr *poolRuntime,
	p *BackendPool,
	targetUnit string,
	swapAllowedAt time.Time,
	holdStart time.Time,
	delayTimer **time.Timer,
	delayC *<-chan time.Time,
) {
	if pr.swapping || pr.isResident(targetUnit) {
		return
	}
	keep, unload := pr.swapPlan(targetUnit)
	if !pr.unitsIdle(unload) {
		return
	}
	if wait := time.Until(swapAllowedAt); len(unload) > 0 && wait > 0 {
		if *delayTimer == nil {
			*delayTimer = time.NewTimer(wait)
			*delayC = (*delayTimer).C
		}
		return
	}
	a.startSwap(pr, p, swapSource(pr.resident, unload), targetUnit, keep, holdStart, p.SwapBudget)
}

// acquireAnyLoaded is the load phase for PoolActivationAnyLoaded. It serves
// the request from the first candidate member that is resident, and otherwise
// holds the request for the first allowed candidate under the same idle gate,
// swapDelay, and swapBudget rules as Acquire. While it waits it re-evaluates
// the resident candidates, so a swap that another request starts for a
// candidate serves this request instead of swapping away from it.
//
// Members all belong to p's pool. attempted names the member whose load
// failed or was refused when err is non-nil, or "" when no candidate was
// allowed or none failed.
func (a *Activator) acquireAnyLoaded(ctx context.Context, p *BackendPool, members []string) (chosen string, release func(), attempted string, err error) {
	candidates := dedupeCandidateMembers(members)
	if len(candidates) == 0 {
		return "", nil, "", ErrPoolPinned
	}

	a.mu.Lock()
	pr := a.runtime(p)
	pr.groups = p.Groups
	pr.residentSets = p.ResidentSets
	a.refreshPin(ctx, pr)
	allowed := pr.allowedCandidates(candidates)
	if len(allowed) == 0 {
		a.mu.Unlock()
		return "", nil, "", ErrPoolPinned
	}
	if rerr := a.reconcileResident(ctx, pr, p); rerr != nil {
		a.logger.Warn("model pool resident reconcile failed", "pool", pr.pool, "error", rerr)
	}
	target := allowed[0]
	targetUnit := pr.unitOf(target)
	if pr.unitWaiting(targetUnit) == 0 {
		pr.waitingSince[targetUnit] = time.Now()
	}
	pr.waiting[target]++
	a.observeWaiting(pr, target)
	swapAllowedAt := pr.waitingSince[targetUnit].Add(p.SwapDelay)
	var delayTimer *time.Timer
	var delayC <-chan time.Time
	defer stopAnyLoadedDelay(&delayTimer, &delayC)
	pinTicker := time.NewTicker(a.pinInterval)
	defer pinTicker.Stop()
	arrivalGen := pr.swapGen
	if !pr.swapping {
		arrivalGen++
	}
	holdStart := time.Now()

	release = func() {
		a.releaseAnyLoadedSlot(pr, chosen)
	}
	defer func() {
		a.finishAnyLoadedWait(pr, target, targetUnit, chosen)
	}()

	for {
		allowed = pr.allowedCandidates(candidates)
		if len(allowed) == 0 {
			attempted = ""
			a.mu.Unlock()
			return "", nil, attempted, ErrPoolPinned
		}
		if !slices.Contains(allowed, target) {
			a.switchAnyLoadedTarget(pr, &target, &targetUnit, &swapAllowedAt, allowed[0],
				p.SwapDelay, &delayTimer, &delayC)
		}
		if m, ok := a.takeAnyLoadedResident(pr, allowed); ok {
			chosen = m
			attempted = ""
			a.mu.Unlock()
			return m, release, attempted, nil
		}
		if herr := pr.holdError(targetUnit, arrivalGen); herr != nil {
			attempted = target
			a.mu.Unlock()
			return "", nil, attempted, herr
		}
		a.maybeStartAnyLoadedSwap(pr, p, targetUnit, swapAllowedAt, holdStart, &delayTimer, &delayC)
		ch := pr.change
		a.mu.Unlock()
		select {
		case <-ch:
			a.mu.Lock()
		case <-delayC:
			delayC = nil
			a.mu.Lock()
		case <-pinTicker.C:
			a.mu.Lock()
			a.refreshPin(ctx, pr)
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", nil, target, ErrHoldBudgetExceeded
			}
			return "", nil, target, ctx.Err()
		}
	}
}

// swapSource names the unit a swap moves the slot away from, for its metrics
// and logs: the owner when the swap unloads it, else the first unit it
// unloads, else none, for a load beside the residents (#2669).
func swapSource(owner string, unload []string) string {
	switch {
	case len(unload) == 0:
		return ""
	case slices.Contains(unload, owner):
		return owner
	default:
		return unload[0]
	}
}

// startSwap launches a background goroutine that drains the incumbent unit and
// loads every member of the target unit under the Activator's baseCtx, then
// publishes the result. Caller holds mu; startSwap sets the swapping flag and
// returns immediately so the caller can wait on the change channel. Running the
// swap off the caller goroutine is what lets a caller give up (budget exceeded /
// disconnect) without aborting the in-progress model load.
//
// budget bounds the whole swap (activate + wait-ready) and is its only exit, so
// a target that never becomes Ready is abandoned at the deadline and the
// resident's fast path reopens. A caller giving up does not end the swap: the
// load keeps running so the target can come up warm for the retry.
//
// keep names the residents that stay beside target: they serve through the
// swap and are resident beside it once it completes.
func (a *Activator) startSwap(pr *poolRuntime, p *BackendPool, incumbent, target string, keep []string,
	holdStart time.Time, budget time.Duration) {
	abortCtx, abort := context.WithCancelCause(a.baseCtx)
	swapCtx, cancel := context.WithTimeout(abortCtx, resolveSwapDeadline(budget))
	pr.swapAbort = abort
	pr.swapping = true
	pr.swapTarget = target
	pr.swapKeep = keep
	pr.swapGen++
	gen := pr.swapGen
	// A recorded failure stays: it belongs to an earlier swap whose waiters may
	// not have read it yet, and its generation keeps this swap's callers from
	// taking it as their own.
	pr.notify()
	// Resolved under mu: the goroutine runs without it, and a unit's members
	// are pool state once groups can map several members to one unit. Each
	// member is waited on through its own Service.
	targets := pr.unitMembers(target)
	services := make([]string, len(targets))
	for i, m := range targets {
		services[i] = p.MemberService(m)
	}

	go func() {
		defer abort(nil)
		defer cancel()
		swapStart := time.Now()
		// Activate every member before waiting on any, so a unit's members load
		// side by side rather than one after another.
		var err error
		for _, m := range targets {
			if err = a.ctrl.Activate(swapCtx, pr.namespace, m); err != nil {
				break
			}
		}
		if err == nil {
			for i, m := range targets {
				if err = a.ctrl.WaitReady(swapCtx, pr.namespace, m, services[i]); err != nil {
					break
				}
			}
		}

		if err != nil && a.beforePublishFailure != nil {
			a.beforePublishFailure()
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if pr.swapGen != gen {
			// Superseded: a newer swap for this pool owns the swap state now.
			// Touching it here would strand that swap's waiters.
			pr.notify()
			return
		}
		kept := pr.swapKeep
		pr.swapping = false
		pr.swapTarget = ""
		pr.swapKeep = nil
		if err != nil {
			// spec.activeMember took the slot from the target. The pool scales
			// the target down itself. It may have begun unloading the residents
			// for this swap, so none is trusted: the next request for the forced
			// member confirms it is Serving, or waits for it to load.
			if errors.Is(context.Cause(swapCtx), errSwapPinnedAway) {
				a.logger.Info("model pool swap stopped: spec.activeMember forces another member",
					"pool", pr.pool, "from", incumbent, "to", target, "activeMember", pr.activeMember)
				pr.resident = ""
				clear(pr.coResident)
				pr.residentCheckedAt = time.Time{}
				a.observeResident(pr)
				pr.notify()
				return
			}
			// A cancelled swap is not a failure: only the Activator's baseCtx
			// being cancelled reaches here (the swap context derives from it and
			// the deadline case is handled below), so just clear the swap state
			// and wake any waiters.
			if swapCtx.Err() != nil && !errors.Is(swapCtx.Err(), context.DeadlineExceeded) {
				pr.notify()
				return
			}
			if errors.Is(swapCtx.Err(), context.DeadlineExceeded) {
				elapsed := time.Since(swapStart)
				a.logger.Error("model pool swap abandoned", "pool", pr.pool,
					"from", incumbent, "to", target, "elapsed", elapsed.String())
				prommetrics.ModelPoolSwapFailuresTotal.
					WithLabelValues(a.router, pr.pool, target, "deadline").Inc()
				pr.swapErr[target] = swapFailure{gen: gen, err: fmt.Errorf("%w: member %s not resident after %s",
					ErrSwapDeadlineExceeded, target, elapsed)}
				// Scale the abandoned target back down. Done while still holding
				// mu, so a waiter that is about to start a fresh swap for the
				// same member cannot have its Activate undone by this patch.
				a.deactivateUnit(pr, target, "model pool deactivate after abandoned swap failed")
				pr.notify()
				return
			}
			a.logger.Error("model pool swap failed", "pool", pr.pool,
				"from", incumbent, "to", target, "error", err)
			prommetrics.ModelPoolSwapFailuresTotal.
				WithLabelValues(a.router, pr.pool, target, "error").Inc()
			pr.swapErr[target] = swapFailure{gen: gen,
				err: errors.New("model pool swap failed for member " + target + ": " + err.Error())}
			// The target may already be scaled up: Activate patches replicas
			// before WaitReady runs. Nothing cancels the swap any more, so a
			// failed swap whose callers have all left would keep the slot with
			// no traffic. Scale it back down here, symmetric with the deadline
			// branch above, and because this is the call that is guaranteed to
			// land: the scale-down a waiter schedules when it leaves is skipped
			// whenever another caller registers for the member in between.
			a.deactivateUnit(pr, target, "model pool deactivate after failed swap failed")
			pr.notify()
			return
		}
		pr.resident = target
		pr.coResident = make(map[string]bool, len(kept))
		for _, unit := range kept {
			pr.coResident[unit] = true
		}
		// The swap just found target Serving, so the belief is fresh: record
		// the check so reconcileResident does not immediately re-check it.
		pr.residentCheckedAt = time.Now()
		prommetrics.ModelPoolSwapsTotal.WithLabelValues(a.router, pr.pool, incumbent, target).Inc()
		prommetrics.ModelPoolSwapDuration.WithLabelValues(a.router, pr.pool).Observe(time.Since(swapStart).Seconds())
		prommetrics.ModelPoolHoldDuration.WithLabelValues(a.router, pr.pool, target).Observe(time.Since(holdStart).Seconds())
		a.observeResident(pr)
		pr.notify()
	}()
}

// resolveSwapDeadline returns the wall-clock bound for one swap. The pool's own
// swapBudget is the operator's statement of how long a cold load may take, so it
// is the natural cap. When a pool carries no explicit budget the proxy holds
// requests for its response-header timeout instead; twice that is used here so
// the bound is never tighter than a single caller's hold, and a swap that is
// merely slow still completes and warms the member for the next request.
func resolveSwapDeadline(budget time.Duration) time.Duration {
	if budget > 0 {
		return budget
	}
	return defaultSwapDeadline
}

// defaultSwapDeadline bounds a swap for a pool that declares no swapBudget.
const defaultSwapDeadline = 2 * defaultResponseHeaderTimeout

// deactivateIfUnwanted scales unit's members back to zero unless the pool has
// since decided it wants that unit after all: a new waiter arrived for one of
// its members, the unit became resident, or an in-flight swap is activating it
// right now. The re-check and the patch both happen under a.mu, and every path
// that issues an Activate sets its swap state under a.mu before its goroutine
// calls the controller, so a deactivate can only ever land on a member no
// activation claims. Caller must not hold a.mu.
func (a *Activator) deactivateIfUnwanted(pr *poolRuntime, unit string) {
	if a.ctrl == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if pr.unitWaiting(unit) > 0 || pr.isResident(unit) ||
		(pr.swapping && pr.swapTarget == unit) {
		return
	}
	a.deactivateUnit(pr, unit, "model pool deactivate failed")
}

// deactivateUnit scales every member of unit to zero, logging msg for each
// member whose patch fails. A failure does not stop the rest: a member left
// scaled up for nobody holds the slot. While spec.activeMember is set the pool
// alone decides every member's replicas, so nothing is scaled: it drains the
// displaced members behind its idle gate, and would scale the forced one
// straight back up, restarting its load (#2533). Caller holds a.mu.
func (a *Activator) deactivateUnit(pr *poolRuntime, unit, msg string) {
	if a.ctrl == nil || pr.activeMember != "" {
		return
	}
	for _, m := range pr.unitMembers(unit) {
		if err := a.ctrl.Deactivate(a.baseCtx, pr.namespace, m); err != nil {
			a.logger.Warn(msg, "pool", pr.pool, "member", m, "error", err)
		}
	}
}

// refreshPin re-reads which member the pool's spec.activeMember forces into the
// slot, at most once per pinInterval per pool: the proxy's Kubernetes client is
// direct, so each read is a live API call. The router reads the pool instead of
// having the force compiled into its config because a config change replaces the
// proxy Pod. A force that appears wakes the held requests, and stops a swap
// loading a unit it displaces: the pool holds that unit at zero, so the swap
// could only run out swapBudget while every other request for the pool, those
// for the forced member included, waited behind it (#2533). A failed read keeps
// the last known value. Caller holds mu.
func (a *Activator) refreshPin(ctx context.Context, pr *poolRuntime) {
	if !pr.pinCheckedAt.IsZero() && time.Since(pr.pinCheckedAt) < a.pinInterval {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, a.pinReadTimeout)
	defer cancel()
	active, err := a.ctrl.ActiveMember(readCtx, pr.namespace, pr.pool)
	if ctx.Err() != nil {
		// The caller gave up mid-read. That says nothing about the pool, so the
		// next request reads it again.
		return
	}
	pr.pinCheckedAt = time.Now()
	if err != nil {
		a.logger.Warn("model pool activeMember read failed", "pool", pr.pool, "error", err)
		return
	}
	if active == pr.activeMember {
		return
	}
	pr.activeMember = active
	if pr.swapping && pr.pinnedAway(pr.swapTarget) {
		pr.swapAbort(errSwapPinnedAway)
	}
	pr.notify()
}

// reconcileResident refreshes the activator's belief about which member owns a
// pool's slot against whether each member is Serving. It subsumes the
// cold-start seed (spec.default warmed by the controller) and, crucially,
// self-heals after an out-of-band residency change the activator did not
// drive: a resident pod rolled by a spec edit, an OOM-kill, a node drain, or a
// controller fallback to spec.default. Without it the fast path would keep
// dispatching to a member whose pod is gone, returning instant 502s until the
// proxy restarts.
//
// The proxy's Kubernetes client is direct (uncached), so a Serving check makes
// live API calls; reconcileResident therefore verifies at most once per
// resyncInterval per pool. A zero residentCheckedAt (a cold pool, or a belief
// invalidated by InvalidateResident after a dispatch failure) forces an
// immediate recheck. Caller holds mu.
func (a *Activator) reconcileResident(ctx context.Context, pr *poolRuntime, p *BackendPool) error {
	// A swap the activator itself is driving owns pr.resident; its goroutine
	// publishes the new owner on completion, so never second-guess it mid-flight.
	if pr.swapping {
		return nil
	}
	// Trust the current belief between rechecks so a busy resident does not incur
	// an API call per request.
	if !pr.residentCheckedAt.IsZero() && time.Since(pr.residentCheckedAt) < a.resyncInterval {
		return nil
	}
	pr.residentCheckedAt = time.Now()

	// A residency change made here, without a swap, must wake the held
	// requests: those for the new resident can take it now, and left asleep
	// they would count as waiting for it and hold off every other member's
	// swap until their budget ran out (#2533).
	before := pr.residency()
	defer func() {
		if pr.residency() != before {
			a.observeResident(pr)
			pr.notify()
		}
	}()

	// Verify the believed residents still hold the slot. A resident unit with
	// a member whose pod is gone (not Serving) is stale; drop the belief so it
	// is re-derived below and the next request drives a corrective swap. A
	// unit resident beside the owner (#2669) that stopped serving is dropped
	// alone; when the owner stopped, every belief is re-derived.
	// Every check is made before the belief changes, so a failed read leaves
	// it whole rather than units beside an owner that was dropped.
	var stopped []string
	for _, unit := range pr.residentUnits() {
		serving, err := a.unitServing(ctx, pr, p, unit)
		if err != nil {
			return err
		}
		if !serving {
			stopped = append(stopped, unit)
		}
	}
	for _, unit := range stopped {
		if pr.resident == unit {
			pr.resident = ""
		}
		delete(pr.coResident, unit)
	}
	if pr.resident != "" {
		return nil
	}
	clear(pr.coResident)
	// No trusted resident: adopt the first unit whose members are all Serving
	// (for example spec.default warmed after a fallback) so a request for it
	// coalesces instead of needlessly swapping. A member that is Ready but not
	// yet routed to is not adopted: a request for it is held by a swap whose
	// WaitReady covers the gap (#2647). Each unit is checked once, however
	// many of its members appear in p.Members: the checks go to the proxy's
	// uncached client. A pool with resident sets can have several units
	// serving at once (#2669): the first is adopted as the owner, and each
	// later one beside it only when one set names it with every unit already
	// adopted. A serving unit no set lets stay is one the controller is
	// draining.
	seen := make(map[string]bool, len(p.Members))
	for _, m := range p.Members {
		unit := pr.unitOf(m)
		if seen[unit] {
			continue
		}
		seen[unit] = true
		serving, err := a.unitServing(ctx, pr, p, unit)
		if err != nil {
			return err
		}
		if !serving {
			continue
		}
		if pr.resident == "" {
			pr.resident = unit
			if len(p.ResidentSets) == 0 {
				break
			}
			continue
		}
		if residentSetHolds(p.ResidentSets, append(pr.residentUnits(), unit)) {
			pr.coResident[unit] = true
		}
	}
	a.observeResident(pr)
	return nil
}

// residency renders the believed residents as one comparable string. Caller
// holds mu.
func (pr *poolRuntime) residency() string {
	units := make([]string, 0, len(pr.coResident))
	for unit := range pr.coResident {
		units = append(units, unit)
	}
	sort.Strings(units)
	return pr.resident + "|" + strings.Join(units, ",")
}

// unitServing reports whether every member of unit is Serving. It stops at
// the first member that is not, so a unit of one costs one check. Caller holds
// mu.
func (a *Activator) unitServing(ctx context.Context, pr *poolRuntime, p *BackendPool, unit string) (bool, error) {
	for _, m := range pr.unitMembers(unit) {
		serving, err := a.ctrl.Serving(ctx, pr.namespace, m, p.MemberService(m))
		if err != nil {
			return false, err
		}
		if !serving {
			return false, nil
		}
	}
	return true, nil
}

// InvalidateResident forces the next Acquire for p's pool to re-verify which
// member owns the slot instead of trusting the cached belief. The proxy calls
// it when a dispatch to a pooled backend fails at the connection level: a
// believed-resident member that refuses connections has almost certainly lost
// its pod out of band, so the belief must be rechecked immediately rather than
// waiting up to resyncInterval for the periodic recheck. A swap the activator
// is driving is left untouched; its goroutine owns residency.
func (a *Activator) InvalidateResident(p *BackendPool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pr, ok := a.pools[p.Namespace+"/"+p.Name]
	if !ok {
		return
	}
	if pr.swapping {
		// A resident the swap keeps (#2669) is served while the swap runs. One
		// that refused a dispatch is no longer believed resident: its requests
		// wait the swap out, and the resync after it re-derives the belief.
		unit := pr.unitOf(p.Member)
		if slices.Contains(pr.swapKeep, unit) {
			pr.swapKeep = slices.DeleteFunc(slices.Clone(pr.swapKeep), func(u string) bool { return u == unit })
			delete(pr.coResident, unit)
			if pr.resident == unit {
				pr.resident = ""
			}
		}
		return
	}
	pr.residentCheckedAt = time.Time{}
}

// residentResyncInterval bounds how long a pool may serve a stale resident
// belief before reconcileResident re-verifies it. Kept short so an out-of-band
// residency change self-heals quickly while still coalescing the common
// same-member request stream onto one API read per interval.
const residentResyncInterval = 5 * time.Second

// defaultPinReadTimeout bounds one read of a pool's spec.activeMember. The read
// holds the activator's lock, so an API server that does not answer must not
// stall every pooled request for a hold budget.
const defaultPinReadTimeout = 2 * time.Second

// modelReadyPhase is the InferenceService status.phase value that means a member
// is serving. Duplicated here (rather than importing the controller package) to
// keep the proxy free of controller/kubebuilder deps in the request path.
const modelReadyPhase = "Ready"

func (a *Activator) observeWaiting(pr *poolRuntime, member string) {
	prommetrics.ModelPoolHeldRequests.WithLabelValues(a.router, pr.pool, member).Set(float64(pr.waiting[member]))
}

func (a *Activator) observeResident(pr *poolRuntime) {
	for _, m := range pr.members {
		val := 0.0
		if pr.resident != "" && pr.unitOf(m) == pr.resident {
			val = 1.0
		}
		prommetrics.ModelPoolResident.WithLabelValues(pr.namespace, pr.pool, m).Set(val)
	}
	for _, unit := range pr.residentUnits() {
		for _, m := range pr.unitMembers(unit) {
			prommetrics.ModelPoolResident.WithLabelValues(pr.namespace, pr.pool, m).Set(1.0)
		}
	}
}
