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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// issue2647RequestHeader tags a test request so the dial hook can tell whose
// dial it sees; the proxy forwards it upstream.
const issue2647RequestHeader = "X-Issue-2647-Request"

// issue2647SliceHook runs as the router lists a Service's EndpointSlices for
// the nth time, before the List is served.
type issue2647SliceHook func(ctx context.Context, cl client.WithWatch, service string, n int) error

// issue2647Cluster is the API server for the coder/judge pool in kmcNS as the
// router's kubeMemberController sees it. A member the router scales to one
// replica reports Ready at once, as its pod passes its readiness probe; when
// its Service lists the pod is up to onSliceList.
func issue2647Cluster(t *testing.T, onSliceList issue2647SliceHook, objs ...client.Object) client.Client {
	t.Helper()
	var mu sync.Mutex
	lists := map[string]int{}
	return fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := cl.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				isvc, ok := obj.(*inferencev1alpha1.InferenceService)
				if !ok || ptr.Deref(isvc.Spec.Replicas, 0) != 1 {
					return nil
				}
				isvc.Status.Phase = modelReadyPhase
				return cl.Update(ctx, isvc)
			},
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*discoveryv1.EndpointSliceList); ok && onSliceList != nil {
					lo := (&client.ListOptions{}).ApplyOptions(opts)
					var service string
					if lo.LabelSelector != nil {
						service, _ = lo.LabelSelector.RequiresExactMatch(discoveryv1.LabelServiceName)
					}
					mu.Lock()
					lists[service]++
					err := onSliceList(ctx, cl, service, lists[service])
					mu.Unlock()
					if err != nil {
						return err
					}
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
}

// issue2647Pool is a cluster with judge resident and routed and coder scaled
// to zero.
func issue2647Pool(t *testing.T, onSliceList issue2647SliceHook) client.Client {
	t.Helper()
	return issue2647Cluster(t, onSliceList,
		memberISVC("coder", ptr.To(int32(0)), "Stopped"),
		memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
		memberSlice("judge-slice", "judge", ptr.To(true)),
	)
}

// issue2647RouteOn makes service's EndpointSlice list a ready pod at its nth
// List, starting the pod's listener first when member is non-nil.
func issue2647RouteOn(service string, nth int, member *reviveBackend) issue2647SliceHook {
	return func(ctx context.Context, cl client.WithWatch, svc string, n int) error {
		if svc != service || n != nth {
			return nil
		}
		if member != nil {
			if err := member.start(); err != nil {
				return err
			}
		}
		return cl.Create(ctx, memberSlice(service+"-slice", service, ptr.To(true)))
	}
}

// issue2647Dials counts the dispatches to one member address, per request tag,
// and runs onDial before each is sent.
type issue2647Dials struct {
	next   http.RoundTripper
	host   string
	onDial func(tag string, n, total int)

	mu    sync.Mutex
	byTag map[string]int
	total int
}

func (d *issue2647Dials) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == d.host {
		tag := r.Header.Get(issue2647RequestHeader)
		d.mu.Lock()
		d.byTag[tag]++
		d.total++
		n, total := d.byTag[tag], d.total
		d.mu.Unlock()
		if d.onDial != nil {
			d.onDial(tag, n, total)
		}
	}
	return d.next.RoundTrip(r)
}

func (d *issue2647Dials) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.total
}

// issue2647Router is a proxy for cfg whose activator drives mc, with its
// dispatches to member counted. Requests are joined before the member's
// listener is drained.
type issue2647Router struct {
	t     *testing.T
	p     *Proxy
	act   *Activator
	mux   *http.ServeMux
	dials *issue2647Dials
	wg    sync.WaitGroup
}

func newIssue2647Router(t *testing.T, mc MemberController, cfg *Config, member *reviveBackend,
	onDial func(tag string, n, total int)) *issue2647Router {
	t.Helper()
	t.Cleanup(member.drain)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	act := NewActivator(t.Context(), mc, "r", slog.Default())
	p := NewProxy(cfg, slog.Default(), WithActivator(act))
	p.memberRedialInterval = 5 * time.Millisecond
	// A member that never routes fails its test in 100 ms, not 5 s.
	p.memberRouteGrace = 100 * time.Millisecond
	dials := &issue2647Dials{next: p.disp.client.Transport, host: member.addr, onDial: onDial, byTag: map[string]int{}}
	p.disp.client.Transport = dials
	r := &issue2647Router{t: t, p: p, act: act, mux: http.NewServeMux(), dials: dials}
	p.Mount(r.mux)
	t.Cleanup(r.wg.Wait)
	return r
}

// onLog runs fn once, inside the proxy's logger, at the first record whose
// message starts with prefix.
func (r *issue2647Router) onLog(prefix string, fn func()) {
	r.p.logger = slog.New(&issue2647LogHook{Handler: slog.Default().Handler(), prefix: prefix, fn: fn})
}

type issue2647LogHook struct {
	slog.Handler
	prefix string
	fn     func()
	once   sync.Once
}

func (h *issue2647LogHook) Handle(ctx context.Context, rec slog.Record) error {
	if strings.HasPrefix(rec.Message, h.prefix) {
		h.once.Do(h.fn)
	}
	return h.Handler.Handle(ctx, rec)
}

// countDispatcherLogs counts the dispatcher's log records whose message
// starts with prefix.
func (r *issue2647Router) countDispatcherLogs(prefix string) *atomic.Int64 {
	n := &atomic.Int64{}
	r.p.disp.logger = slog.New(&issue2647LogCounter{Handler: slog.Default().Handler(), prefix: prefix, n: n})
	return n
}

type issue2647LogCounter struct {
	slog.Handler
	prefix string
	n      *atomic.Int64
}

func (h *issue2647LogCounter) Handle(ctx context.Context, rec slog.Record) error {
	if strings.HasPrefix(rec.Message, h.prefix) {
		h.n.Add(1)
	}
	return h.Handler.Handle(ctx, rec)
}

type issue2647Result struct {
	code int
	body string
	hdr  http.Header
}

// send posts a chat completion for model under ctx, tagged tag, and delivers
// its result.
func (r *issue2647Router) send(ctx context.Context, model, tag string) <-chan issue2647Result {
	raw, err := json.Marshal(map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		r.t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(issue2647RequestHeader, tag)
	done := make(chan issue2647Result, 1)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		rec := httptest.NewRecorder()
		r.mux.ServeHTTP(rec, req)
		done <- issue2647Result{code: rec.Code, body: rec.Body.String(), hdr: rec.Header()}
	}()
	return done
}

// serve sends n concurrent requests for model and returns their results.
func (r *issue2647Router) serve(model string, n int) []issue2647Result {
	chans := make([]<-chan issue2647Result, n)
	for i := range chans {
		chans[i] = r.send(r.t.Context(), model, "")
	}
	out := make([]issue2647Result, n)
	for i, c := range chans {
		out[i] = <-c
	}
	return out
}

// assertServed checks that every request was served by member's backend rb
// and that the backend is not left quarantined.
func (r *issue2647Router) assertServed(results []issue2647Result, member string, rb *reviveBackend) {
	r.t.Helper()
	for i, res := range results {
		if res.code != http.StatusOK {
			r.t.Errorf("request %d: status = %d (%s), want 200", i, res.code, strings.TrimSpace(res.body))
		}
	}
	if got := rb.calls.Load(); got != int64(len(results)) {
		r.t.Errorf("member handled %d requests, want %d", got, len(results))
	}
	if !r.p.Dispatcher().IsHealthy(member) {
		r.t.Errorf("%s is left quarantined", member)
	}
}

// TestIssue2647HeldUntilServiceRoutes is the issue's reproduction: a request
// for a member that is Ready while its Service still lists no ready endpoint,
// and so refuses connections, must be held until the Service does, whether the
// member is the target of a swap or a Ready default a cold router would adopt
// as resident. Each request is then dialed once. The Services are named
// apart from their members, so the router must read the ones the pool config
// names.
func TestIssue2647HeldUntilServiceRoutes(t *testing.T) {
	services := map[string]string{"coder": "coder-svc", "judge": "judge-svc"}
	for _, tc := range []struct {
		name   string
		member string
		setup  func(t *testing.T, rb *reviveBackend) (client.Client, *Config)
	}{
		{"swap to a non-resident member", "coder", func(t *testing.T, rb *reviveBackend) (client.Client, *Config) {
			c := issue2647Cluster(t, issue2647RouteOn("coder-svc", 2, rb),
				memberISVC("coder", ptr.To(int32(0)), "Stopped"),
				memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
				memberSlice("judge-slice", "judge-svc", ptr.To(true)),
			)
			return c, issue2579Config(false, rb.url(), newFakeBackend(t).URL(), 10*time.Second)
		}},
		{"Ready default on a cold router", "judge", func(t *testing.T, rb *reviveBackend) (client.Client, *Config) {
			c := issue2647Cluster(t, issue2647RouteOn("judge-svc", 2, rb),
				memberISVC("coder", ptr.To(int32(0)), "Stopped"),
				memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
			)
			cfg := issue2579Config(false, newFakeBackend(t).URL(), rb.url(), 10*time.Second)
			cfg.DefaultRoute = "judge"
			return c, cfg
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rb := newReviveBackend(t)
			c, cfg := tc.setup(t, rb)
			for i := range cfg.Backends {
				cfg.Backends[i].Pool.Services = services
			}
			r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond), cfg, rb, nil)

			r.assertServed(r.serve("work", 3), tc.member, rb)
			if got := r.dials.count(); got != 3 {
				t.Errorf("%s dialed %d times, want 3 (once per request, after its Service routes)", tc.member, got)
			}
		})
	}
}

// TestIssue2647HoldBudgetWhileServiceNeverRoutes: a member that is Ready but
// whose Service never lists it is not dialed, even though its pod would
// answer. The hold ends at swapBudget with 503 + Retry-After, and the swap
// scales the member back down.
func TestIssue2647HoldBudgetWhileServiceNeverRoutes(t *testing.T) {
	rb := newReviveBackend(t)
	if err := rb.start(); err != nil {
		t.Fatalf("start member: %v", err)
	}
	judge := newFakeBackend(t)
	c := issue2647Pool(t, nil)
	r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond),
		issue2579Config(false, rb.url(), judge.URL(), 150*time.Millisecond), rb, nil)

	res := <-r.send(t.Context(), "work", "")
	if res.code != http.StatusServiceUnavailable || res.hdr.Get("Retry-After") == "" {
		t.Errorf("status = %d, Retry-After = %q; want 503 with a Retry-After", res.code, res.hdr.Get("Retry-After"))
	}
	if got := r.dials.count(); got != 0 {
		t.Errorf("coder dialed %d times, want 0 (its Service never routed)", got)
	}
	// The swap goroutine scales the target down at its own deadline, which
	// can land just after the request's hold ran out.
	deadline := time.Now().Add(5 * time.Second)
	for liveReplicas(t, c, "coder") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("coder was not scaled back to zero after its swap ran out of budget")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestIssue2647EndpointSlicesForbidden: a router denied the EndpointSlice
// list, such as one pinned newer than the operator that renders its Role, goes
// by the member's phase as before #2647. A swap target is served once Ready
// and stays up, and a Ready default on a cold router is served instead of
// being taken for a failed swap and scaled to zero.
func TestIssue2647EndpointSlicesForbidden(t *testing.T) {
	forbidden := func(context.Context, client.WithWatch, string, int) error {
		return apierrors.NewForbidden(discoveryv1.Resource("endpointslices"), "", errors.New("no list verb"))
	}
	for _, tc := range []struct {
		name   string
		member string
		setup  func(t *testing.T, rb *reviveBackend) (client.Client, *Config)
	}{
		{"swap to a non-resident member", "coder", func(t *testing.T, rb *reviveBackend) (client.Client, *Config) {
			return issue2647Pool(t, forbidden), issue2579Config(false, rb.url(), newFakeBackend(t).URL(), 10*time.Second)
		}},
		{"Ready default on a cold router", "judge", func(t *testing.T, rb *reviveBackend) (client.Client, *Config) {
			c := issue2647Cluster(t, forbidden,
				memberISVC("coder", ptr.To(int32(0)), "Stopped"),
				memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
			)
			cfg := issue2579Config(false, newFakeBackend(t).URL(), rb.url(), 10*time.Second)
			cfg.DefaultRoute = "judge"
			return c, cfg
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rb := newReviveBackend(t)
			if err := rb.start(); err != nil {
				t.Fatalf("start member: %v", err)
			}
			c, cfg := tc.setup(t, rb)
			r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond), cfg, rb, nil)

			r.assertServed(r.serve("work", 3), tc.member, rb)
			if got := liveReplicas(t, c, tc.member); got != 1 {
				t.Errorf("%s replicas = %d, want 1 (still up after serving)", tc.member, got)
			}
		})
	}
}

// TestIssue2647RedialsWhileServiceLagsSlice: the EndpointSlice lists the pod
// as ready before the node's Service dataplane routes to it, so the dials
// after the swap are refused. The router redials the Serving member with the
// requests still held, and serves them once the Service routes.
func TestIssue2647RedialsWhileServiceLagsSlice(t *testing.T) {
	rb := newReviveBackend(t)
	judge := newFakeBackend(t)
	c := issue2647Pool(t, issue2647RouteOn("coder", 1, nil))
	// Each request is refused twice (the dial after the swap and the one
	// after its re-hold) before it redials, so the seventh dial is a redial.
	r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond),
		issue2579Config(false, rb.url(), judge.URL(), 10*time.Second), rb,
		func(_ string, _, total int) {
			if total == 7 {
				if err := rb.start(); err != nil {
					t.Errorf("start member: %v", err)
				}
			}
		})

	r.assertServed(r.serve("work", 3), "coder", rb)
}

// issue2695LogBlocker pauses the first log record with prefix until proceed is
// closed; later records pass through so a sibling request can run while the
// first one is paused.
type issue2695LogBlocker struct {
	slog.Handler
	prefix  string
	reached chan struct{}
	proceed chan struct{}
	mu      sync.Mutex
	paused  bool
}

func (h *issue2695LogBlocker) Handle(ctx context.Context, rec slog.Record) error {
	if strings.HasPrefix(rec.Message, h.prefix) {
		h.mu.Lock()
		pause := !h.paused
		h.paused = true
		h.mu.Unlock()
		if pause {
			close(h.reached)
			<-h.proceed
		}
	}
	return h.Handler.Handle(ctx, rec)
}

// TestIssue2695SiblingNotSkippedWhileFirstRetries: a pooled member's first
// refused dial is handed off to the retry instead of quarantining the backend
// for everyone, so a sibling request arriving before the first one re-holds
// the member reaches the hold too rather than failing as unhealthy.
func TestIssue2695SiblingNotSkippedWhileFirstRetries(t *testing.T) {
	rb := newReviveBackend(t)
	fmc := newFakeMemberController()
	fmc.setPhase("coder", modelReadyPhase)
	siblingRedialing := make(chan struct{})
	r := issue2647SlotRouter(t, fmc, rb, func(tag string, n, _ int) {
		switch {
		case tag == "sibling" && n == 2:
			close(siblingRedialing)
		case tag == "sibling" && n == 3:
			if err := rb.start(); err != nil {
				t.Errorf("start member: %v", err)
			}
		}
	})

	reached, proceed := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(open)
	r.p.logger = slog.New(&issue2695LogBlocker{
		Handler: slog.Default().Handler(),
		prefix:  "model pool member refused a dispatch before any request byte",
		reached: reached,
		proceed: proceed,
	})

	first := r.send(t.Context(), "work", "first")
	select {
	case <-reached:
	case res := <-first:
		t.Fatalf("first request answered %d (%s) without reaching its retry", res.code, res.body)
	}
	if !r.p.Dispatcher().IsHealthy("coder") {
		t.Fatal("coder quarantined while the first request is about to retry; a sibling would be skipped as unhealthy")
	}
	sibling := r.send(t.Context(), "work", "sibling")
	select {
	case <-siblingRedialing:
	case res := <-sibling:
		t.Fatalf("sibling request answered %d (%s) before redialing; want it held and retried too", res.code, res.body)
	}

	open()
	r.assertServed([]issue2647Result{<-first, <-sibling}, "coder", rb)
}

// TestIssue2647NewcomerDuringLagServed: a request that arrives while another
// one is redialing a member whose Service does not route yet goes through the
// same steps and is served too, rather than skipped as unhealthy.
func TestIssue2647NewcomerDuringLagServed(t *testing.T) {
	rb := newReviveBackend(t)
	judge := newFakeBackend(t)
	c := issue2647Pool(t, issue2647RouteOn("coder", 1, nil))
	redialing := make(chan struct{})
	r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond),
		issue2579Config(false, rb.url(), judge.URL(), 10*time.Second), rb,
		func(tag string, n, _ int) {
			switch {
			case tag == "first" && n == 3:
				close(redialing)
			case tag == "newcomer" && n == 3:
				if err := rb.start(); err != nil {
					t.Errorf("start member: %v", err)
				}
			}
		})
	r.p.memberRouteGrace = 5 * time.Second

	first := r.send(t.Context(), "work", "first")
	select {
	case <-redialing:
	case res := <-first:
		t.Fatalf("first request answered %d (%s) before it redialed", res.code, res.body)
	}
	newcomer := r.send(t.Context(), "work", "newcomer")
	r.assertServed([]issue2647Result{<-first, <-newcomer}, "coder", rb)
}

// TestIssue2647RedialGraceExpires: a member whose Service keeps refusing is
// redialed only until memberRouteGrace or the swap budget, whichever ends
// first. The request then gets the dial error and the member stays
// quarantined, as any dead backend does. The refusals before the grace ends
// are handed off, so only the last one logs the quarantine.
func TestIssue2647RedialGraceExpires(t *testing.T) {
	const interval = 10 * time.Millisecond
	for _, tc := range []struct {
		name          string
		grace, budget time.Duration
	}{
		{"grace ends first", 100 * time.Millisecond, 2 * time.Second},
		{"swap budget ends first", 5 * time.Second, 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rb := newReviveBackend(t)
			judge := newFakeBackend(t)
			c := issue2647Pool(t, issue2647RouteOn("coder", 1, nil))
			r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond),
				issue2579Config(false, rb.url(), judge.URL(), tc.budget), rb, nil)
			r.p.memberRedialInterval = interval
			r.p.memberRouteGrace = tc.grace
			bound := min(tc.grace, tc.budget)
			quarantines := r.countDispatcherLogs("router quarantined upstream")

			start := time.Now()
			res := <-r.send(t.Context(), "work", "")
			elapsed := time.Since(start)
			if res.code != http.StatusBadGateway || !strings.Contains(res.body, "connection refused") {
				t.Errorf("status = %d, body = %s; want 502 with the refused dial", res.code, res.body)
			}
			if r.p.Dispatcher().IsHealthy("coder") {
				t.Error("coder is healthy after its redials ran out; want it quarantined")
			}
			if got := quarantines.Load(); got != 1 {
				t.Errorf("logged %d quarantines, want 1 (the last redial, once the grace ran out)", got)
			}
			// Two refusals before the redials, then at most one per interval.
			if got, most := r.dials.count(), 2+int(bound/interval); got < 3 || got > most {
				t.Errorf("coder dialed %d times, want 3..%d", got, most)
			}
			if elapsed > bound+time.Second {
				t.Errorf("request took %s, want about %s", elapsed, bound)
			}
		})
	}
}

// TestIssue2647ClientLeavesDuringRedial: a client that goes away while its
// request waits to redial ends the wait at once and gives the pool slot back.
// Its leaving says nothing about the member, so residency is not invalidated.
func TestIssue2647ClientLeavesDuringRedial(t *testing.T) {
	rb := newReviveBackend(t)
	judge := newFakeBackend(t)
	c := issue2647Pool(t, issue2647RouteOn("coder", 1, nil))
	r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond),
		issue2579Config(false, rb.url(), judge.URL(), 30*time.Second), rb, nil)
	r.p.memberRedialInterval = 5 * time.Second
	r.p.memberRouteGrace = 10 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var left time.Time
	r.onLog("model pool member is Serving but its Service refused", func() {
		left = time.Now()
		cancel()
	})

	<-r.send(ctx, "work", "")
	if took := time.Since(left); left.IsZero() || took > time.Second {
		t.Errorf("request returned %s after its client left (left = %v), want at once", took, !left.IsZero())
	}
	if got := r.dials.count(); got != 2 {
		t.Errorf("coder dialed %d times, want 2 (no redial after the client left)", got)
	}
	r.act.mu.Lock()
	pr := r.act.pools["lab/heavy-slot"]
	inflight, invalidated := pr.inflight["coder"], pr.residentCheckedAt.IsZero()
	r.act.mu.Unlock()
	if inflight != 0 {
		t.Errorf("coder in-flight = %d after the request returned, want 0", inflight)
	}
	if invalidated {
		t.Error("residency was invalidated by a client leaving")
	}
	if !r.p.Dispatcher().IsHealthy("coder") {
		t.Error("coder quarantined by a client leaving")
	}
}

// slotKeepingMemberController reports how many requests coder had served when
// a swap to judge began.
type slotKeepingMemberController struct {
	*fakeMemberController
	coder          *reviveBackend
	judgeActivated chan int64
}

func (s *slotKeepingMemberController) Activate(ctx context.Context, namespace, isvc string) error {
	if isvc == "judge" {
		select {
		case s.judgeActivated <- s.coder.calls.Load():
		default:
		}
	}
	return s.fakeMemberController.Activate(ctx, namespace, isvc)
}

// issue2647SlotRouter routes "work" to coder (served by rb) and "judge" to
// judge, over the in-memory member controller mc.
func issue2647SlotRouter(t *testing.T, mc MemberController, rb *reviveBackend, onDial func(tag string, n, total int)) *issue2647Router {
	t.Helper()
	cfg := issue2579Config(false, rb.url(), newFakeBackend(t).URL(), 10*time.Second)
	cfg.Rules = []Rule{{
		Name:  "judge",
		Match: RuleMatch{Models: []string{"judge"}},
		Route: RuleRoute{Backends: []string{"judge"}},
	}}
	r := newIssue2647Router(t, mc, cfg, rb, onDial)
	r.p.memberRouteGrace = 5 * time.Second
	return r
}

// queueJudge sends a request for judge and returns once it is held on the
// pool, failing the test if it got to swap coder out first.
func (r *issue2647Router) queueJudge(mc *slotKeepingMemberController) <-chan issue2647Result {
	r.t.Helper()
	other := r.send(r.t.Context(), "judge", "judge")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		select {
		case served := <-mc.judgeActivated:
			r.t.Fatalf("judge activated while coder had served %d requests", served)
		default:
		}
		r.act.mu.Lock()
		pr := r.act.pools["lab/heavy-slot"]
		held, swapping := pr.waiting["judge"] == 1, pr.swapping
		r.act.mu.Unlock()
		if held {
			if swapping {
				r.t.Fatal("a swap started as judge's request registered, while coder had served nothing")
			}
			return other
		}
		if time.Now().After(deadline) {
			r.t.Fatal("the judge request never registered on the pool")
		}
	}
}

// assertJudgeAfterCoder checks both requests were served, judge only after
// coder had served its own.
func assertJudgeAfterCoder(t *testing.T, mc *slotKeepingMemberController, coder, judge <-chan issue2647Result) {
	t.Helper()
	for name, done := range map[string]<-chan issue2647Result{"coder": coder, "judge": judge} {
		if res := <-done; res.code != http.StatusOK {
			t.Errorf("%s request = %d (%s), want 200", name, res.code, res.body)
		}
	}
	select {
	case got := <-mc.judgeActivated:
		if got != 1 {
			t.Errorf("judge activated after coder served %d requests, want 1", got)
		}
	default:
		t.Error("judge was never activated")
	}
}

// TestIssue2647RetryKeepsPoolSlot: a request refused on its first dial keeps
// its member's pool slot while it is held again, so a request queued for the
// other member in that window cannot swap this one out before it served
// anything (#2533). The proxy's log record for the retry holds the window open
// until the queued request has registered.
func TestIssue2647RetryKeepsPoolSlot(t *testing.T) {
	rb := newReviveBackend(t)
	fmc := newFakeMemberController()
	fmc.setPhase("coder", modelReadyPhase)
	mc := &slotKeepingMemberController{fakeMemberController: fmc, coder: rb, judgeActivated: make(chan int64, 1)}
	r := issue2647SlotRouter(t, mc, rb, func(tag string, n, _ int) {
		if tag == "coder" && n == 3 {
			if err := rb.start(); err != nil {
				t.Errorf("start member: %v", err)
			}
		}
	})
	reached, proceed := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(open)
	r.onLog("model pool member refused a dispatch before any request byte", func() {
		close(reached)
		<-proceed
	})

	coder := r.send(t.Context(), "work", "coder")
	select {
	case <-reached:
	case res := <-coder:
		t.Fatalf("coder request answered %d (%s) without being held again", res.code, res.body)
	}
	other := r.queueJudge(mc)
	open()
	assertJudgeAfterCoder(t, mc, coder, other)
}

// TestIssue2647FailedRetryReleasesPoolSlot: a request refused on its first
// dial keeps its member's pool slot while it is held again, and gives it back
// when that hold runs out of swapBudget. The member stops being Serving as the
// retry starts, so the hold has to activate it and never sees it Ready.
func TestIssue2647FailedRetryReleasesPoolSlot(t *testing.T) {
	rb := newReviveBackend(t)
	fmc := newFakeMemberController()
	fmc.noAutoReady = true
	fmc.setPhase("coder", modelReadyPhase)
	r := newIssue2647Router(t, fmc, issue2579Config(false, rb.url(), newFakeBackend(t).URL(), 150*time.Millisecond), rb, nil)
	inflight := func() int {
		r.act.mu.Lock()
		defer r.act.mu.Unlock()
		return r.act.pools["lab/heavy-slot"].inflight["coder"]
	}
	var held int
	r.onLog("model pool member refused a dispatch before any request byte", func() {
		fmc.setPhase("coder", "")
		held = inflight()
	})

	res := <-r.send(t.Context(), "work", "")
	if res.code != http.StatusServiceUnavailable {
		t.Errorf("status = %d (%s), want 503", res.code, res.body)
	}
	if held != 1 {
		t.Errorf("coder in-flight while held again = %d, want 1", held)
	}
	if got := inflight(); got != 0 {
		t.Errorf("coder in-flight after the hold ran out = %d, want 0", got)
	}
	if got := r.dials.count(); got != 1 {
		t.Errorf("coder dialed %d times, want 1", got)
	}
}

// TestIssue2647RedialKeepsPoolSlot: while a request redials a member whose
// Service does not route yet, it keeps the member's pool slot, so a request
// queued for the other member cannot swap this one out before it served
// anything (#2533).
func TestIssue2647RedialKeepsPoolSlot(t *testing.T) {
	rb := newReviveBackend(t)
	fmc := newFakeMemberController()
	fmc.setPhase("judge", modelReadyPhase)
	mc := &slotKeepingMemberController{fakeMemberController: fmc, coder: rb, judgeActivated: make(chan int64, 1)}
	redialing := make(chan struct{})
	r := issue2647SlotRouter(t, mc, rb, func(tag string, n, _ int) {
		if tag == "coder" && n == 3 {
			close(redialing)
		}
	})

	coder := r.send(t.Context(), "work", "coder")
	select {
	case <-redialing:
	case res := <-coder:
		t.Fatalf("coder request answered %d (%s) before it redialed", res.code, res.body)
	}
	other := r.queueJudge(mc)
	if err := rb.start(); err != nil {
		t.Fatalf("start member: %v", err)
	}
	assertJudgeAfterCoder(t, mc, coder, other)
}
