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

package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

// Flow-control priority tiers, highest to lowest.
const (
	FlowPriorityCritical    = "critical"
	FlowPriorityInteractive = "interactive"
	FlowPriorityBackground  = "background"
	FlowPriorityBatch       = "batch"

	// DefaultFlowPriority is the tier for requests that neither a rule nor
	// an opted-in priority header classifies.
	DefaultFlowPriority = FlowPriorityInteractive
)

// flowPriorityOrder lists the tiers from highest to lowest priority.
var flowPriorityOrder = [...]string{
	FlowPriorityCritical,
	FlowPriorityInteractive,
	FlowPriorityBackground,
	FlowPriorityBatch,
}

// IsFlowPriority reports whether p names a priority tier.
func IsFlowPriority(p string) bool {
	return flowPriorityRank(p) >= 0
}

// flowPriorityRank returns the tier's index in flowPriorityOrder (0 is
// highest priority), or -1 when p is not a tier.
func flowPriorityRank(p string) int {
	p = strings.ToLower(strings.TrimSpace(p))
	for i, name := range flowPriorityOrder {
		if p == name {
			return i
		}
	}
	return -1
}

// Flow-control rejection sentinels. They identify the dispatch error class so
// writeDispatchError maps each to its HTTP status and audit outcome.
var (
	ErrFlowControlShed    = errors.New("flow control: request shed")
	ErrFlowControlTimeout = errors.New("flow control: wait budget exceeded")
)

// Flow-control audit outcomes and rejection reasons.
const (
	flowControlShedOutcome    = "flow_control_shed"
	flowControlTimeoutOutcome = "flow_control_timeout"

	flowReasonQueueFull = "queue_full"
	flowReasonEvicted   = "evicted"
	flowReasonTimeout   = "timeout"

	// flowControlRetryAfterSeconds is the Retry-After value sent with a
	// flow-control rejection, matching the proxy's other transient hints.
	flowControlRetryAfterSeconds = "5"
)

const (
	// minFlowWait and maxFlowWait bound policy.flowControl.maxWait and
	// tiers[].maxWait, mirroring the rule/backend timeout bounds.
	minFlowWait = 100 * time.Millisecond
	maxFlowWait = 30 * time.Minute

	// maxFlowHeaderLen bounds policy.flowControl priorityHeader/tenantHeader.
	maxFlowHeaderLen = 64

	// maxFlowTenantLabels caps the distinct tenant label values the shed
	// counter emits per proxy, mirroring the team budget key cap.
	maxFlowTenantLabels = maxTeamKeys
)

// flowRequest is the flow-control classification of one request.
type flowRequest struct {
	priority string
	tenant   string
}

// classifyFlowRequest resolves a request's priority tier and fair-share
// tenant. Precedence is matched rule priority, then the explicitly configured
// priority header, then the policy default. The priority header is read only
// when policy.flowControl.priorityHeader is set, so an untrusted client
// cannot self-elevate unless the operator opted in.
func classifyFlowRequest(fc *FlowControl, dec *MatchResult, headers http.Header) flowRequest {
	req := flowRequest{priority: fc.defaultPriority()}
	if dec != nil && dec.Rule != nil && IsFlowPriority(dec.Rule.Priority) {
		req.priority = strings.ToLower(strings.TrimSpace(dec.Rule.Priority))
	} else if h := fc.priorityHeader(); h != "" {
		if v := strings.ToLower(strings.TrimSpace(headers.Get(h))); IsFlowPriority(v) {
			req.priority = v
		}
	}
	if h := fc.tenantHeader(); h != "" {
		req.tenant = normalizedTeamValue(headers.Get(h))
	}
	return req
}

// flowRejectionError carries a flow-control rejection's classification and
// reason so writeDispatchError reports the outcome and audit fields without
// re-deriving them.
type flowRejectionError struct {
	outcome  string
	priority string
	tenant   string
	reason   string
	backend  string
	sentinel error
}

func (e *flowRejectionError) Error() string {
	if e.sentinel == ErrFlowControlTimeout {
		return fmt.Sprintf("flow control: wait budget exceeded for backend %q", e.backend)
	}
	return fmt.Sprintf("flow control: request shed for backend %q", e.backend)
}

func (e *flowRejectionError) Unwrap() error { return e.sentinel }

// flowScheduler holds the per-backend flow-control state configured on a
// proxy. State is in memory and per replica.
type flowScheduler struct {
	cfg        *FlowControl
	routerName string
	backends   map[string]*flowBackend
	tenants    *tenantLabelLimiter
}

// newFlowScheduler builds the scheduler for cfg. It trusts Config.Validate:
// invalid backend entries are skipped rather than rejected again here.
func newFlowScheduler(cfg *FlowControl, routerName string) *flowScheduler {
	s := &flowScheduler{
		cfg:        cfg,
		routerName: routerName,
		backends:   make(map[string]*flowBackend, len(cfg.Backends)),
		tenants:    newTenantLabelLimiter(maxFlowTenantLabels),
	}
	for _, b := range cfg.Backends {
		if b.Name == "" || b.MaxConcurrent < 1 || b.MaxQueueDepth < 0 {
			continue
		}
		s.backends[b.Name] = newFlowBackend(b.Name, int(b.MaxConcurrent), int(b.MaxQueueDepth), routerName, s.tenants)
	}
	return s
}

// bounded reports whether the named backend has flow-control bounds.
func (s *flowScheduler) bounded(backend string) bool {
	_, ok := s.backends[backend]
	return ok
}

// admit acquires a concurrency slot for backend, waiting in the backend's
// priority queue up to the request's tier wait budget. On success the caller
// must invoke the returned release exactly once when the dispatch attempt
// ends.
func (s *flowScheduler) admit(ctx context.Context, backend, priority, tenant string) (func(), error) {
	b, ok := s.backends[backend]
	if !ok {
		return func() {}, nil
	}
	return b.admit(ctx, priority, tenant, s.cfg.waitFor(priority))
}

// tenantLabelLimiter bounds the distinct tenant label values a proxy emits on
// its shed counter. Values are normalized like team budget values; once the
// cap is reached, further new values share the overflow label. The set is
// never released, so the cap is per proxy process lifetime.
type tenantLabelLimiter struct {
	mu    sync.Mutex
	limit int
	seen  map[string]struct{}
}

func newTenantLabelLimiter(limit int) *tenantLabelLimiter {
	return &tenantLabelLimiter{limit: limit, seen: make(map[string]struct{})}
}

func (l *tenantLabelLimiter) label(value string) string {
	value = normalizedTeamValue(value)
	if value == "" {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.seen[value]; ok {
		return value
	}
	if len(l.seen) >= l.limit {
		return teamOverflowValue
	}
	l.seen[value] = struct{}{}
	return value
}

// flowWaiterState tracks one queued request under the backend lock.
type flowWaiterState int

const (
	flowWaiterQueued flowWaiterState = iota
	flowWaiterGranted
	flowWaiterShed
	flowWaiterAbandoned
)

// flowWaitResult is delivered to a waiter's channel: a nil err means a slot
// was granted, non-nil means the request was shed.
type flowWaitResult struct {
	err *flowRejectionError
}

type flowWaiter struct {
	rank         int
	priorityName string
	tenant       string
	seq          uint64
	state        flowWaiterState
	shedErr      *flowRejectionError
	ch           chan flowWaitResult
	enqueued     time.Time
}

// flowBackend is one backend's concurrency limiter and bounded priority
// queue. All fields except the immutable configuration are guarded by mu.
type flowBackend struct {
	name       string
	limit      int
	maxQueue   int
	routerName string
	labels     *tenantLabelLimiter

	mu     sync.Mutex
	active int
	queued int
	seq    uint64
	tiers  [len(flowPriorityOrder)]flowTierQueue
	depth  [len(flowPriorityOrder)]int
}

// flowTierQueue holds the waiters of one priority tier, in per-tenant FIFO
// queues served round-robin (deficit round robin with equal quantum).
type flowTierQueue struct {
	tenants map[string]*flowTenantQueue
	order   []string
	cursor  int
}

type flowTenantQueue struct {
	waiters []*flowWaiter
}

func newFlowBackend(name string, limit, maxQueue int, routerName string, labels *tenantLabelLimiter) *flowBackend {
	return &flowBackend{
		name:       name,
		limit:      limit,
		maxQueue:   maxQueue,
		routerName: routerName,
		labels:     labels,
	}
}

// admit acquires a slot for a request, queueing it when the backend is at
// its concurrency limit.
func (b *flowBackend) admit(ctx context.Context, priorityName, tenant string, wait time.Duration) (func(), error) {
	priorityName = strings.ToLower(strings.TrimSpace(priorityName))
	rank := flowPriorityRank(priorityName)
	if rank < 0 {
		priorityName = DefaultFlowPriority
		rank = flowPriorityRank(priorityName)
	}

	b.mu.Lock()
	if b.active < b.limit {
		b.active++
		b.mu.Unlock()
		return b.releaseFunc(), nil
	}
	if b.maxQueue <= 0 {
		b.mu.Unlock()
		return nil, b.reject(priorityName, tenant, flowReasonQueueFull, ErrFlowControlShed)
	}
	if b.queued >= b.maxQueue && !b.evictLowerLocked(rank) {
		b.mu.Unlock()
		return nil, b.reject(priorityName, tenant, flowReasonQueueFull, ErrFlowControlShed)
	}
	w := &flowWaiter{
		rank:         rank,
		priorityName: priorityName,
		tenant:       tenant,
		seq:          b.nextSeqLocked(),
		state:        flowWaiterQueued,
		ch:           make(chan flowWaitResult, 1),
		enqueued:     time.Now(),
	}
	b.enqueueLocked(w)
	b.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	var (
		result   flowWaitResult
		ctxDone  bool
		timedOut bool
	)
	select {
	case result = <-w.ch:
	case <-ctx.Done():
		ctxDone = true
	case <-timer.C:
		timedOut = true
	}

	waited := time.Since(w.enqueued)
	if !ctxDone && !timedOut {
		b.observeWait(priorityName, waited)
		if result.err != nil {
			b.observeShed(result.err.priority, result.err.tenant, result.err.reason)
			return nil, result.err
		}
		return b.releaseFunc(), nil
	}

	b.mu.Lock()
	state := w.state
	switch state {
	case flowWaiterQueued:
		b.removeWaiterLocked(w)
		w.state = flowWaiterAbandoned
		b.mu.Unlock()
		b.observeWait(priorityName, waited)
		if ctxDone {
			return nil, ctx.Err()
		}
		return nil, b.reject(priorityName, tenant, flowReasonTimeout, ErrFlowControlTimeout)
	case flowWaiterGranted:
		b.active--
		w.state = flowWaiterAbandoned
		b.dispatchLocked()
		b.mu.Unlock()
		b.observeWait(priorityName, waited)
		if ctxDone {
			return nil, ctx.Err()
		}
		return nil, b.reject(priorityName, tenant, flowReasonTimeout, ErrFlowControlTimeout)
	case flowWaiterShed:
		shedErr := w.shedErr
		b.mu.Unlock()
		b.observeWait(priorityName, waited)
		if ctxDone {
			return nil, ctx.Err()
		}
		if shedErr != nil {
			b.observeShed(shedErr.priority, shedErr.tenant, shedErr.reason)
			return nil, shedErr
		}
		return nil, b.reject(priorityName, tenant, flowReasonTimeout, ErrFlowControlTimeout)
	default:
		b.mu.Unlock()
		b.observeWait(priorityName, waited)
		if ctxDone {
			return nil, ctx.Err()
		}
		return nil, b.reject(priorityName, tenant, flowReasonTimeout, ErrFlowControlTimeout)
	}
}

// releaseFunc returns a release that runs at most once.
func (b *flowBackend) releaseFunc() func() {
	var once sync.Once
	return func() { once.Do(b.release) }
}

// release frees one slot and grants it to the next waiter, if any.
func (b *flowBackend) release() {
	b.mu.Lock()
	if b.active > 0 {
		b.active--
	}
	b.dispatchLocked()
	b.mu.Unlock()
}

// reject builds the rejection error and counts the shed event once.
func (b *flowBackend) reject(priorityName, tenant, reason string, sentinel error) *flowRejectionError {
	b.observeShed(priorityName, tenant, reason)
	outcome := flowControlShedOutcome
	if sentinel == ErrFlowControlTimeout {
		outcome = flowControlTimeoutOutcome
	}
	return &flowRejectionError{
		outcome:  outcome,
		priority: priorityName,
		tenant:   tenant,
		reason:   reason,
		backend:  b.name,
		sentinel: sentinel,
	}
}

func (b *flowBackend) observeShed(priorityName, tenant, reason string) {
	label := tenant
	if b.labels != nil {
		label = b.labels.label(tenant)
	}
	prommetrics.RouterFlowControlShedTotal.WithLabelValues(b.routerName, b.name, priorityName, label, reason).Inc()
}

func (b *flowBackend) observeWait(priorityName string, waited time.Duration) {
	prommetrics.RouterFlowControlWaitSeconds.WithLabelValues(b.routerName, b.name, priorityName).Observe(waited.Seconds())
}

func (b *flowBackend) nextSeqLocked() uint64 {
	b.seq++
	return b.seq
}

// enqueueLocked appends w to its tier's tenant queue and updates depth.
func (b *flowBackend) enqueueLocked(w *flowWaiter) {
	tq := &b.tiers[w.rank]
	if tq.tenants == nil {
		tq.tenants = make(map[string]*flowTenantQueue)
	}
	tenantQ := tq.tenants[w.tenant]
	if tenantQ == nil {
		tenantQ = &flowTenantQueue{}
		tq.tenants[w.tenant] = tenantQ
		tq.order = append(tq.order, w.tenant)
	}
	tenantQ.waiters = append(tenantQ.waiters, w)
	b.queued++
	b.depth[w.rank]++
	b.setDepthGaugeLocked(w.rank)
}

// removeWaiterLocked removes a still-queued waiter from its tier queue.
func (b *flowBackend) removeWaiterLocked(w *flowWaiter) {
	tq := &b.tiers[w.rank]
	tenantQ := tq.tenants[w.tenant]
	if tenantQ == nil {
		return
	}
	for i, cand := range tenantQ.waiters {
		if cand == w {
			tenantQ.waiters[i] = nil
			tenantQ.waiters = append(tenantQ.waiters[:i], tenantQ.waiters[i+1:]...)
			b.queued--
			b.depth[w.rank]--
			b.dropTenantIfEmptyLocked(tq, w.tenant)
			b.setDepthGaugeLocked(w.rank)
			return
		}
	}
}

// popLocked removes the next waiter to grant: highest non-empty priority
// tier, then round robin across that tier's tenants.
func (b *flowBackend) popLocked() *flowWaiter {
	for rank := range flowPriorityOrder {
		if b.depth[rank] == 0 {
			continue
		}
		w := b.tiers[rank].pop()
		if w == nil {
			continue
		}
		b.queued--
		b.depth[rank]--
		b.setDepthGaugeLocked(rank)
		return w
	}
	return nil
}

// evictLowerLocked sheds the newest waiter in the lowest non-empty tier
// strictly lower than rank, freeing a queue slot. It reports whether a
// waiter was evicted.
func (b *flowBackend) evictLowerLocked(rank int) bool {
	for r := len(flowPriorityOrder) - 1; r > rank; r-- {
		if b.depth[r] == 0 {
			continue
		}
		w := b.tiers[r].popNewest()
		if w == nil {
			continue
		}
		b.queued--
		b.depth[r]--
		b.setDepthGaugeLocked(r)
		w.state = flowWaiterShed
		w.shedErr = &flowRejectionError{
			outcome:  flowControlShedOutcome,
			priority: w.priorityName,
			tenant:   w.tenant,
			reason:   flowReasonEvicted,
			backend:  b.name,
			sentinel: ErrFlowControlShed,
		}
		w.ch <- flowWaitResult{err: w.shedErr}
		return true
	}
	return false
}

// dispatchLocked grants free slots to queued waiters until either the slots
// or the waiters run out. Invariant: after it returns, no waiter remains
// while active < limit.
func (b *flowBackend) dispatchLocked() {
	for b.active < b.limit && b.queued > 0 {
		w := b.popLocked()
		if w == nil {
			break
		}
		b.active++
		w.state = flowWaiterGranted
		w.ch <- flowWaitResult{}
	}
}

func (b *flowBackend) setDepthGaugeLocked(rank int) {
	prommetrics.RouterFlowControlQueueDepth.WithLabelValues(
		b.routerName, b.name, flowPriorityOrder[rank],
	).Set(float64(b.depth[rank]))
}

// ---- flowTierQueue ----

// pop removes and returns the head waiter of the next tenant in the
// round-robin ring.
func (q *flowTierQueue) pop() *flowWaiter {
	n := len(q.order)
	if n == 0 {
		return nil
	}
	if q.cursor >= n {
		q.cursor = 0
	}
	idx := q.cursor
	tenant := q.order[idx]
	tenantQ := q.tenants[tenant]
	if tenantQ == nil || len(tenantQ.waiters) == 0 {
		q.removeTenantAt(idx)
		return q.pop()
	}
	w := tenantQ.waiters[0]
	tenantQ.waiters[0] = nil
	tenantQ.waiters = tenantQ.waiters[1:]
	if len(tenantQ.waiters) == 0 {
		delete(q.tenants, tenant)
		q.order = append(q.order[:idx], q.order[idx+1:]...)
		if len(q.order) == 0 {
			q.cursor = 0
		} else {
			q.cursor = idx % len(q.order)
		}
	} else {
		q.cursor = (idx + 1) % len(q.order)
	}
	return w
}

// popNewest removes and returns the most recently enqueued waiter across all
// tenants of the tier, or nil when the tier is empty.
func (q *flowTierQueue) popNewest() *flowWaiter {
	var newest *flowWaiter
	newestTenant := ""
	for tenant, tenantQ := range q.tenants {
		for _, w := range tenantQ.waiters {
			if newest == nil || w.seq > newest.seq {
				newest = w
				newestTenant = tenant
			}
		}
	}
	if newest == nil {
		return nil
	}
	tenantQ := q.tenants[newestTenant]
	for i, cand := range tenantQ.waiters {
		if cand == newest {
			tenantQ.waiters[i] = nil
			tenantQ.waiters = append(tenantQ.waiters[:i], tenantQ.waiters[i+1:]...)
			break
		}
	}
	if len(tenantQ.waiters) == 0 {
		delete(q.tenants, newestTenant)
		for i, k := range q.order {
			if k != newestTenant {
				continue
			}
			q.order = append(q.order[:i], q.order[i+1:]...)
			if i < q.cursor {
				q.cursor--
			}
			if q.cursor >= len(q.order) {
				q.cursor = 0
			}
			break
		}
	}
	return newest
}

func (q *flowTierQueue) removeTenantAt(idx int) {
	tenant := q.order[idx]
	delete(q.tenants, tenant)
	q.order = append(q.order[:idx], q.order[idx+1:]...)
	if len(q.order) == 0 {
		q.cursor = 0
	} else if idx < q.cursor {
		q.cursor--
	}
	if q.cursor >= len(q.order) {
		q.cursor = 0
	}
}

func (b *flowBackend) dropTenantIfEmptyLocked(tq *flowTierQueue, tenant string) {
	tenantQ := tq.tenants[tenant]
	if tenantQ == nil || len(tenantQ.waiters) > 0 {
		return
	}
	delete(tq.tenants, tenant)
	for i, k := range tq.order {
		if k != tenant {
			continue
		}
		tq.order = append(tq.order[:i], tq.order[i+1:]...)
		if i < tq.cursor {
			tq.cursor--
		}
		if tq.cursor >= len(tq.order) {
			tq.cursor = 0
		}
		break
	}
}
