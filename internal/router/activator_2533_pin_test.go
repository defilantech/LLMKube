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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// pinnedPool is a coder/judge ModelPool in kmcNS that forces active.
func pinnedPool(active string, conds ...metav1.Condition) *inferencev1alpha1.ModelPool {
	return &inferencev1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "heavy-slot", Namespace: kmcNS},
		Spec: inferencev1alpha1.ModelPoolSpec{
			ActiveMember: active,
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder"}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "judge"}},
			},
		},
		Status: inferencev1alpha1.ModelPoolStatus{Conditions: conds},
	}
}

// acquireWithin acquires p, failing the test if that takes longer than limit.
// The pools here have a far longer swapBudget, so a slow answer means the
// request was held.
func acquireWithin(t *testing.T, a *Activator, p *BackendPool, mode string, limit time.Duration) (func(), error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	rel, err := a.AcquireWithMode(ctx, p, mode)
	if d := time.Since(start); d > limit {
		t.Errorf("Acquire for %s took %s, want under %s", p.Member, d, limit)
	}
	return rel, err
}

// #2533: while spec.activeMember forces judge, a request for coder is refused
// at once in both modes, and the router scales nothing: not up, since the pool
// would revert it, and not down, since coder may still be serving a request
// under the pool's idle gate.
func TestActivatorPinnedPoolRefusesOtherMembers(t *testing.T) {
	for _, tc := range []struct{ name, serving string }{
		{"forced member resident", "judge"},
		{"displaced member still serving", "coder"},
		{"cold pool", ""},
	} {
		for _, mode := range []string{PoolActivationWait, PoolActivationIfIdle} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				mc := newFakeMemberController()
				if tc.serving != "" {
					mc.setPhase(tc.serving, modelReadyPhase)
				}
				mc.setActiveMember("judge", nil)
				a := NewActivator(t.Context(), mc, "r", nil)

				if _, err := acquireWithin(t, a, budgetPool("coder", 10*time.Second), mode, time.Second); !errors.Is(err, ErrPoolPinned) {
					t.Fatalf("Acquire coder = %v, want ErrPoolPinned", err)
				}
				// The scale-down of an unwanted member runs in its own goroutine.
				time.Sleep(20 * time.Millisecond)
				if up, down := mc.activateCount("coder"), mc.deactivateCount("coder"); up != 0 || down != 0 {
					t.Errorf("coder scaled up %d and down %d times, want neither", up, down)
				}

				rel, err := acquireWithin(t, a, budgetPool("judge", 10*time.Second), mode, time.Second)
				if err != nil {
					t.Fatalf("Acquire judge, the forced member: %v", err)
				}
				rel()
			})
		}
	}
}

// A refused request never registers as waiting for its member: a displaced
// resident with requests waiting counts as busy, and holds off the swap to the
// forced member. Nor does it cost a check of the pool's members.
func TestActivatorPinRefusesBeforeRegistering(t *testing.T) {
	mc := newFakeMemberController()
	mc.setPhase("coder", modelReadyPhase)
	mc.setActiveMember("judge", nil)
	checks := 0
	mc.onServing = func(string) { checks++ }
	a := NewActivator(t.Context(), mc, "r", nil)

	if _, err := acquireWithin(t, a, budgetPool("coder", 10*time.Second), PoolActivationWait, time.Second); !errors.Is(err, ErrPoolPinned) {
		t.Fatalf("Acquire coder = %v, want ErrPoolPinned", err)
	}
	a.mu.Lock()
	_, registered := a.pools["lab/heavy-slot"].waiting["coder"]
	a.mu.Unlock()
	if registered {
		t.Error("the refused request registered as waiting for coder")
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if checks != 0 {
		t.Errorf("the refused request checked %d members, want 0", checks)
	}
}

// #2533: a force that lands while a swap to another member is loading used to
// leave that swap running to swapBudget, and requests for the forced member,
// already serving, waited behind it. The swap now stops.
func TestActivatorPinStopsSwapToOtherMember(t *testing.T) {
	mc := newFakeMemberController()
	mc.noAutoReady = true // the pool holds coder at zero, so it never loads
	mc.setPhase("judge", modelReadyPhase)
	a := NewActivator(t.Context(), mc, "r", nil)
	a.pinInterval = 10 * time.Millisecond

	coder := make(chan error, 1)
	go func() {
		_, err := a.Acquire(t.Context(), budgetPool("coder", 10*time.Second))
		coder <- err
	}()
	waitFor(t, "the swap to coder to start", func() bool { return mc.activateCount("coder") == 1 })

	mc.setActiveMember("judge", nil)
	rel, err := acquireWithin(t, a, budgetPool("judge", 10*time.Second), PoolActivationWait, 2*time.Second)
	if err != nil {
		t.Fatalf("Acquire judge, the forced member: %v", err)
	}
	rel()
	select {
	case err := <-coder:
		if !errors.Is(err, ErrPoolPinned) {
			t.Errorf("held coder request = %v, want ErrPoolPinned", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the held coder request was not released by the force")
	}
	time.Sleep(20 * time.Millisecond) // a scale-down runs in its own goroutine
	if got := mc.deactivateCount("coder"); got != 0 {
		t.Errorf("coder scaled down %d times by the router, want 0: the pool does it", got)
	}
}

// A held request notices the force by itself: no later request has to arrive.
func TestActivatorPinReleasesHeldRequest(t *testing.T) {
	mc := newFakeMemberController()
	a := NewActivator(t.Context(), mc, "r", nil)
	a.pinInterval = 10 * time.Millisecond
	rel, err := a.Acquire(t.Context(), budgetPool("judge", 10*time.Second))
	if err != nil {
		t.Fatalf("Acquire judge: %v", err)
	}
	defer rel() // judge stays busy, so coder is held without a swap

	coder := make(chan error, 1)
	go func() {
		_, err := a.Acquire(t.Context(), budgetPool("coder", 10*time.Second))
		coder <- err
	}()
	waitFor(t, "the coder request to be held", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.pools["lab/heavy-slot"].waiting["coder"] == 1
	})
	mc.setActiveMember("judge", nil)
	select {
	case err := <-coder:
		if !errors.Is(err, ErrPoolPinned) {
			t.Errorf("held coder request = %v, want ErrPoolPinned", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the held coder request was not released by the force")
	}
}

// Releasing the force lets other members load again, and a failed read of the
// pool changes nothing meanwhile.
func TestActivatorPinReleaseAndFailedRead(t *testing.T) {
	mc := newFakeMemberController()
	mc.setPhase("judge", modelReadyPhase)
	mc.setActiveMember("judge", nil)
	a := NewActivator(t.Context(), mc, "r", nil)
	a.pinInterval = time.Nanosecond

	for _, readErr := range []error{nil, errors.New("api server down")} {
		mc.setActiveMember("judge", nil)
		if readErr != nil {
			mc.setActiveMember("", readErr)
		}
		if _, err := acquireWithin(t, a, budgetPool("coder", 10*time.Second), PoolActivationWait, time.Second); !errors.Is(err, ErrPoolPinned) {
			t.Fatalf("Acquire coder with the pool read returning %v = %v, want ErrPoolPinned", readErr, err)
		}
	}

	mc.setActiveMember("", nil)
	rel, err := acquireWithin(t, a, budgetPool("coder", 10*time.Second), PoolActivationWait, time.Second)
	if err != nil {
		t.Fatalf("Acquire coder after the release: %v", err)
	}
	rel()
	if got := mc.activateCount("coder"); got != 1 {
		t.Errorf("coder activated %d times after the release, want 1", got)
	}
}

// A forced member that loads slower than swapBudget is left loading. Scaling it
// down, as for any other abandoned swap, would only have the pool scale it back
// up and start the load over, so it would never come up under steady requests.
func TestActivatorLeavesForcedMemberLoading(t *testing.T) {
	mc := newFakeMemberController()
	mc.noAutoReady = true
	mc.setActiveMember("judge", nil)
	a := NewActivator(t.Context(), mc, "r", nil)

	if _, err := a.Acquire(t.Context(), budgetPool("judge", 30*time.Millisecond)); !errors.Is(err, ErrSwapDeadlineExceeded) {
		t.Fatalf("Acquire judge = %v, want ErrSwapDeadlineExceeded", err)
	}
	time.Sleep(20 * time.Millisecond) // a scale-down can run in its own goroutine
	if got := mc.deactivateCount("judge"); got != 0 {
		t.Errorf("the forced member was scaled down %d times mid-load, want 0", got)
	}
}

// The pool read runs under the activator's lock, so an API server that does not
// answer must not hold it for a request's whole swapBudget, nor for every
// request in turn.
func TestActivatorPinReadIsBounded(t *testing.T) {
	mc := newFakeMemberController()
	mc.setPhase("judge", modelReadyPhase)
	mc.activeHangs = true
	a := NewActivator(t.Context(), mc, "r", nil)
	a.pinReadTimeout = 50 * time.Millisecond

	for range 5 {
		rel, err := acquireWithin(t, a, budgetPool("judge", 10*time.Second), PoolActivationWait, time.Second)
		if err != nil {
			t.Fatalf("Acquire judge with the pool read hanging: %v", err)
		}
		rel()
	}
	if mc.activeReads != 1 {
		t.Errorf("read the pool %d times, want 1: a timed-out read counts for the interval", mc.activeReads)
	}
}

// Forcing one member of a group forces the group, as the ModelPool does, so its
// other members are served.
func TestActivatorPinnedGroupServesEveryMember(t *testing.T) {
	mc := newFakeMemberController()
	mc.setActiveMember("stt", nil)
	a := NewActivator(t.Context(), mc, "r", nil)

	rel, err := acquireWithin(t, a, groupPool("tts"), PoolActivationWait, time.Second)
	if err != nil {
		t.Fatalf("Acquire tts with stt of its group forced: %v", err)
	}
	rel()
	if _, err := acquireWithin(t, a, groupPool("big"), PoolActivationWait, time.Second); !errors.Is(err, ErrPoolPinned) {
		t.Errorf("Acquire big = %v, want ErrPoolPinned", err)
	}
}

// The pool is read from the API server once per interval, not per request.
func TestActivatorPinReadIsRateLimited(t *testing.T) {
	mc := newFakeMemberController()
	mc.setPhase("judge", modelReadyPhase)
	a := NewActivator(t.Context(), mc, "r", nil)
	a.pinInterval = time.Hour
	for range 20 {
		rel, err := a.Acquire(t.Context(), budgetPool("judge", time.Second))
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		rel()
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if mc.activeReads != 1 {
		t.Errorf("read the pool %d times over 20 requests, want 1", mc.activeReads)
	}
}

func TestKubeMemberControllerActiveMember(t *testing.T) {
	condFalse := func(typ string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: metav1.ConditionFalse, Reason: "Test"}
	}
	for _, tc := range []struct {
		name string
		pool *inferencev1alpha1.ModelPool
		want string
	}{
		{"forced", pinnedPool("judge"), "judge"},
		{"not forced", pinnedPool(""), ""},
		{"names no member", pinnedPool("ghost"), ""},
		{"pool gone", nil, ""},
		// The pool selects no owner in these two, so it does not act on the force.
		{"invalid members", pinnedPool("judge", condFalse(inferencev1alpha1.ConditionModelPoolMembersValid)), ""},
		{"metal members", pinnedPool("judge", condFalse(inferencev1alpha1.ConditionModelPoolMetalSupported)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(kubeMCScheme(t))
			if tc.pool != nil {
				b = b.WithObjects(tc.pool)
			}
			got, err := NewKubeMemberController(b.Build(), 0).ActiveMember(t.Context(), kmcNS, "heavy-slot")
			if err != nil || got != tc.want {
				t.Errorf("ActiveMember = (%q, %v), want (%q, nil)", got, err, tc.want)
			}
		})
	}
}

// A proxy whose Role predates the ModelPool read keeps serving as if nothing
// were forced and names the missing permission once; any other error surfaces.
func TestKubeMemberControllerActiveMemberReadErrors(t *testing.T) {
	failing := func(err error) client.Client {
		return fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).WithObjects(pinnedPool("judge")).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return err
				},
			}).Build()
	}
	var logs bytes.Buffer
	gr := schema.GroupResource{Group: inferencev1alpha1.GroupVersion.Group, Resource: "modelpools"}
	k := NewKubeMemberController(failing(apierrors.NewForbidden(gr, "heavy-slot", errors.New("no get verb"))), 0)
	k.(*kubeMemberController).logger = slog.New(slog.NewTextHandler(&logs, nil))
	for range 3 {
		if got, err := k.ActiveMember(t.Context(), kmcNS, "heavy-slot"); got != "" || err != nil {
			t.Fatalf("ActiveMember with the read denied = (%q, %v), want (\"\", nil)", got, err)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("logged %d WARN lines over three reads, want 1:\n%s", n, logs.String())
	}
	for _, want := range []string{"verb=get", "resource=modelpools", "namespace=" + kmcNS} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("WARN does not name %s:\n%s", want, logs.String())
		}
	}

	k = NewKubeMemberController(failing(apierrors.NewInternalError(errors.New("etcd down"))), 0)
	if _, err := k.ActiveMember(t.Context(), kmcNS, "heavy-slot"); err == nil {
		t.Error("ActiveMember with the read failing = nil error, want the error")
	}
}

// End to end through the proxy, with the force read from a ModelPool object: a
// rule that also lists the forced member falls through to it, and one that does
// not answers 503 + Retry-After at once instead of holding for swapBudget.
func TestProxyPinnedPool(t *testing.T) {
	coder, judge := newFakeBackend(t), newFakeBackend(t)
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).WithObjects(
		pinnedPool("judge"),
		memberISVC("coder", ptr.To(int32(0)), "Stopped"),
		memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
		memberSlice("judge-slice", "judge", ptr.To(true)),
	).Build()
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coder.URL(), InferenceService: "coder", Pool: budgetPool("coder", 10*time.Second)},
			{Name: "judge", Tier: "local", Address: judge.URL(), InferenceService: "judge", Pool: budgetPool("judge", 10*time.Second)},
		},
		Rules: []Rule{
			{Name: "any", Match: RuleMatch{Models: []string{"any"}}, Route: RuleRoute{Backends: []string{"coder", "judge"}}},
			{Name: "coder-only", Match: RuleMatch{Models: []string{"coder-only"}}, Route: RuleRoute{Backends: []string{"coder"}}},
		},
		DefaultRoute: "judge",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	act := NewActivator(t.Context(), NewKubeMemberController(c, time.Millisecond), "r", slog.Default())
	mux := http.NewServeMux()
	NewProxy(cfg, slog.Default(), WithActivator(act)).Mount(mux)
	post := func(model string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		start := time.Now()
		mux.ServeHTTP(rec, req)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("request for %q took %s, want it not held", model, d)
		}
		return rec
	}

	if rec := post("coder-only"); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("coder-only = %d, Retry-After %q, want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if rec := post("any"); rec.Code != http.StatusOK {
		t.Errorf("any = %d, want 200 from the forced member", rec.Code)
	}
	if coder.calls.Load() != 0 || judge.calls.Load() != 1 {
		t.Errorf("calls: coder %d, judge %d, want 0 and 1", coder.calls.Load(), judge.calls.Load())
	}
	if got := liveReplicas(t, c, "coder"); got != 0 {
		t.Errorf("coder replicas = %d, want 0: the router must not activate it", got)
	}
}
