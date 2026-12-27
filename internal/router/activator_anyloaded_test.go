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
	"strings"
	"testing"
	"time"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func anyLoadedPool(name, member string, members ...string) *BackendPool {
	return &BackendPool{
		Name:       name,
		Namespace:  "lab",
		Member:     member,
		Members:    members,
		SwapBudget: 5 * time.Second,
	}
}

func TestActivatorAnyLoadedSkipsNonResidentIdleAndBusy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		busy   bool
		router string
	}{
		{name: "idle", busy: false, router: "r-skip-idle"},
		{name: "busy", busy: true, router: "r-skip-busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeMemberController()
			fake.setPhase("judge", modelReadyPhase)
			a := NewActivator(context.Background(), fake, tc.router, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			var seedRelease func()
			if tc.busy {
				var err error
				seedRelease, err = a.Acquire(ctx, anyLoadedPool("skip-"+tc.name, "judge", "coder", "judge"))
				if err != nil {
					t.Fatalf("seed busy judge: %v", err)
				}
				defer func() {
					if seedRelease != nil {
						seedRelease()
					}
				}()
			}

			beforeBusy := testutil.ToFloat64(prommetrics.ModelPoolBusySkipsTotal.WithLabelValues(tc.router, "skip-"+tc.name, "coder"))
			beforeHeld := testutil.ToFloat64(prommetrics.ModelPoolHeldRequests.WithLabelValues(tc.router, "skip-"+tc.name, "coder"))
			rel, err := a.AcquireWithMode(ctx, anyLoadedPool("skip-"+tc.name, "coder", "coder", "judge"), PoolActivationAnyLoaded)
			if !errors.Is(err, ErrNoResidentMember) {
				t.Fatalf("AnyLoaded against non-resident: err = %v, want ErrNoResidentMember", err)
			}
			if rel != nil {
				t.Error("AnyLoaded skip returned a release func alongside an error")
			}
			if got := fake.activateCount("coder"); got != 0 {
				t.Errorf("coder activate count = %d, want 0", got)
			}
			time.Sleep(10 * time.Millisecond)
			if got := fake.deactivateCount("coder"); got != 0 {
				t.Errorf("coder deactivate count = %d, want 0 (skip has no side effects)", got)
			}
			if got := testutil.ToFloat64(prommetrics.ModelPoolBusySkipsTotal.WithLabelValues(tc.router, "skip-"+tc.name, "coder")); got != beforeBusy {
				t.Errorf("busy skips delta = %v, want 0", got-beforeBusy)
			}
			if got := testutil.ToFloat64(prommetrics.ModelPoolHeldRequests.WithLabelValues(tc.router, "skip-"+tc.name, "coder")); got != beforeHeld {
				t.Errorf("held requests gauge = %v, want unchanged %v", got, beforeHeld)
			}
			a.mu.Lock()
			pr := a.pools["lab/skip-"+tc.name]
			resident := pr.resident
			swapping := pr.swapping
			a.mu.Unlock()
			if resident != "judge" || swapping {
				t.Errorf("resident = %q swapping = %v after skip; want judge resident, no swap", resident, swapping)
			}
		})
	}
}

func TestActivatorAnyLoadedServesResident(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r-serve-resident", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool := func(member string) *BackendPool {
		return anyLoadedPool("serve-resident", member, "coder", "judge")
	}
	before := testutil.ToFloat64(prommetrics.ModelPoolCoalescedTotal.WithLabelValues("r-serve-resident", "serve-resident", "judge"))
	rel, err := a.AcquireWithMode(ctx, pool("judge"), PoolActivationAnyLoaded)
	if err != nil {
		t.Fatalf("AnyLoaded resident: %v", err)
	}
	if got := fake.activateCount("judge"); got != 0 {
		t.Errorf("judge activate count = %d, want 0", got)
	}
	if got := testutil.ToFloat64(prommetrics.ModelPoolCoalescedTotal.WithLabelValues("r-serve-resident", "serve-resident", "judge")) - before; got != 1 {
		t.Errorf("coalesced delta = %v, want 1", got)
	}
	rel()
	rel2, err := a.AcquireWithMode(ctx, pool("judge"), PoolActivationAnyLoaded)
	if err != nil {
		t.Fatalf("second AnyLoaded resident: %v", err)
	}
	rel2()
}

func TestActivatorAnyLoadedPinned(t *testing.T) {
	fake := newFakeMemberController()
	fake.setActiveMember("judge", nil)
	a := NewActivator(context.Background(), fake, "r-pin-anyloaded", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := a.AcquireWithMode(ctx, anyLoadedPool("pin-anyloaded", "coder", "coder", "judge"), PoolActivationAnyLoaded); !errors.Is(err, ErrPoolPinned) {
		t.Fatalf("AnyLoaded for non-pinned coder: err = %v, want ErrPoolPinned", err)
	}
	rel, err := a.AcquireWithMode(ctx, anyLoadedPool("pin-anyloaded", "judge", "coder", "judge"), PoolActivationAnyLoaded)
	if errors.Is(err, ErrPoolPinned) {
		t.Fatalf("AnyLoaded for pinned judge refused: %v", err)
	}
	if rel != nil {
		rel()
	}
	if _, _, _, err := a.acquireAnyLoaded(ctx, anyLoadedPool("pin-anyloaded", "coder", "coder", "judge"), []string{"coder"}); !errors.Is(err, ErrPoolPinned) {
		t.Fatalf("acquireAnyLoaded with no allowed candidate: err = %v, want ErrPoolPinned", err)
	}
	chosen, rel, attempted, err := a.acquireAnyLoaded(ctx, anyLoadedPool("pin-anyloaded", "coder", "coder", "judge"), []string{"coder", "judge"})
	if err != nil {
		t.Fatalf("acquireAnyLoaded with pinned judge among candidates: err = %v", err)
	}
	if chosen != "judge" || attempted != "" {
		t.Errorf("chosen = %q attempted = %q, want judge and empty", chosen, attempted)
	}
	if rel != nil {
		rel()
	}
}

func TestActivatorAnyLoadedPinSkipsResidentReconcileWhenNoCandidateAllowed(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r-pin-no-reconcile", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool := anyLoadedPool("pin-no-reconcile", "coder", "coder", "judge")
	rel, err := a.Acquire(ctx, anyLoadedPool("pin-no-reconcile", "judge", "coder", "judge"))
	if err != nil {
		t.Fatalf("seed resident judge: %v", err)
	}
	rel()
	a.mu.Lock()
	pr := a.pools["lab/pin-no-reconcile"]
	pr.residentCheckedAt = time.Time{}
	pr.pinCheckedAt = time.Time{}
	a.mu.Unlock()
	fake.setActiveMember("judge", nil)
	servingReads := 0
	fake.onServing = func(string) { servingReads++ }
	if _, _, _, err := a.acquireAnyLoaded(ctx, pool, []string{"coder"}); !errors.Is(err, ErrPoolPinned) {
		t.Fatalf("acquireAnyLoaded with no allowed candidate: err = %v, want ErrPoolPinned", err)
	}
	fake.mu.Lock()
	got := servingReads
	fake.mu.Unlock()
	if got != 0 {
		t.Errorf("Serving read %d times before pin refusal, want 0", got)
	}
}

func TestAcquirePoolCandidatesServesResidentCandidateInOrder(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r-candidates-order", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool := anyLoadedPool("candidates-order", "coder", "coder", "judge")
	chosen, rel, attempted, err := a.acquireAnyLoaded(ctx, pool, []string{"coder", "judge"})
	if err != nil {
		t.Fatalf("acquireAnyLoaded: %v", err)
	}
	if chosen != "judge" || attempted != "" {
		t.Errorf("chosen = %q attempted = %q, want judge and empty", chosen, attempted)
	}
	if got := fake.activateCount("coder") + fake.activateCount("judge"); got != 0 {
		t.Errorf("activate count = %d, want 0", got)
	}
	if rel == nil {
		t.Fatal("acquireAnyLoaded returned nil release")
	}
	rel()

	fake.setPhase("coder", modelReadyPhase)
	poolSets := anyLoadedPool("candidates-order", "coder", "coder", "judge")
	poolSets.ResidentSets = [][]string{{"coder", "judge"}}
	// Force a recheck so the newly serving member is adopted beside judge.
	a.InvalidateResident(pool)
	chosen, rel, _, err = a.acquireAnyLoaded(ctx, poolSets, []string{"judge", "coder"})
	if err != nil {
		t.Fatalf("acquireAnyLoaded both resident: %v", err)
	}
	if chosen != "judge" {
		t.Errorf("chosen = %q, want judge (first resident in rule order)", chosen)
	}
	rel()
}

func TestAcquirePoolCandidatesLoadsFirstCandidateWhenNoneResident(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r-candidates-load", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool := anyLoadedPool("candidates-load", "coder", "coder", "judge")
	chosen, rel, attempted, err := a.acquireAnyLoaded(ctx, pool, []string{"coder", "judge"})
	if err != nil {
		t.Fatalf("acquireAnyLoaded cold: %v", err)
	}
	if chosen != "coder" || attempted != "" {
		t.Errorf("chosen = %q attempted = %q, want coder and empty", chosen, attempted)
	}
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
	if got := fake.activateCount("judge"); got != 0 {
		t.Errorf("judge activate count = %d, want 0", got)
	}
	rel()
}

func TestAcquirePoolCandidatesRedirectsOnConcurrentResidentSwap(t *testing.T) {
	fake := newFakeMemberController()
	gate := make(chan struct{})
	fake.activateGate = gate
	a := NewActivator(context.Background(), fake, "r-candidates-redirect", nil)
	pool := func(member string) *BackendPool {
		return anyLoadedPool("candidates-redirect", member, "coder", "judge")
	}

	judgeDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rel, err := a.Acquire(ctx, pool("judge"))
		if rel != nil {
			rel()
		}
		judgeDone <- err
	}()
	waitFor(t, "judge swap in flight", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		pr, ok := a.pools["lab/candidates-redirect"]
		return ok && pr.swapping && pr.swapTarget == "judge"
	})

	type result struct {
		chosen string
		rel    func()
		err    error
	}
	chosenDone := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		chosen, rel, _, err := a.acquireAnyLoaded(ctx, pool("coder"), []string{"coder", "judge"})
		chosenDone <- result{chosen: chosen, rel: rel, err: err}
	}()
	select {
	case got := <-chosenDone:
		t.Fatalf("acquireAnyLoaded returned %+v during an in-flight swap; must wait", got)
	case <-time.After(50 * time.Millisecond):
	}

	close(gate)
	select {
	case err := <-judgeDone:
		if err != nil {
			t.Fatalf("Wait request: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Wait request did not complete")
	}
	var got result
	select {
	case got = <-chosenDone:
	case <-time.After(3 * time.Second):
		t.Fatal("acquireAnyLoaded did not complete after swap")
	}
	if got.err != nil {
		t.Fatalf("acquireAnyLoaded after swap: %v", got.err)
	}
	if got.chosen != "judge" {
		t.Errorf("chosen = %q, want judge (concurrent swap made judge resident)", got.chosen)
	}
	if rel := got.rel; rel != nil {
		rel()
	}
	if c := fake.activateCount("coder"); c != 0 {
		t.Errorf("coder activate count = %d, want 0 (redirect must not swap away)", c)
	}
	if c := fake.activateCount("judge"); c != 1 {
		t.Errorf("judge activate count = %d, want 1", c)
	}
	if c := fake.deactivateCount("coder"); c != 0 {
		t.Errorf("coder deactivate count = %d, want 0 on redirect", c)
	}
	a.mu.Lock()
	pr := a.pools["lab/candidates-redirect"]
	judgeInflight, coderInflight := pr.inflight["judge"], pr.inflight["coder"]
	a.mu.Unlock()
	if judgeInflight != 0 || coderInflight != 0 {
		t.Errorf("inflight after release judge=%d coder=%d, want 0/0", judgeInflight, coderInflight)
	}
}

func TestAcquirePoolCandidatesFailureBranches(t *testing.T) {
	t.Run("context deadline while incumbent busy", func(t *testing.T) {
		fake := newFakeMemberController()
		fake.setPhase("judge", modelReadyPhase)
		a := NewActivator(context.Background(), fake, "r-branch-deadline", nil)
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer seedCancel()
		rel, err := a.Acquire(seedCtx, anyLoadedPool("branch-deadline", "judge", "coder", "judge"))
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		defer rel()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		chosen, getRel, attempted, err := a.acquireAnyLoaded(ctx, anyLoadedPool("branch-deadline", "coder", "coder", "judge"), []string{"coder"})
		if !errors.Is(err, ErrHoldBudgetExceeded) {
			t.Fatalf("err = %v, want ErrHoldBudgetExceeded", err)
		}
		if chosen != "" || attempted != "coder" || getRel != nil {
			t.Errorf("chosen=%q attempted=%q release=%v, want empty/coder/nil", chosen, attempted, getRel != nil)
		}
		if got := fake.activateCount("coder"); got != 0 {
			t.Errorf("coder activate count = %d, want 0", got)
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		fake := newFakeMemberController()
		a := NewActivator(context.Background(), fake, "r-branch-cancel", nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		chosen, rel, attempted, err := a.acquireAnyLoaded(ctx, anyLoadedPool("branch-cancel", "coder", "coder", "judge"), []string{"coder"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if chosen != "" || attempted != "coder" || rel != nil {
			t.Errorf("chosen=%q attempted=%q release=%v, want empty/coder/nil", chosen, attempted, rel != nil)
		}
	})

	t.Run("swap deadline abandoned", func(t *testing.T) {
		fake := newFakeMemberController()
		fake.noAutoReady = true
		a := NewActivator(context.Background(), fake, "r-branch-swapdeadline", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		pool := anyLoadedPool("branch-swapdeadline", "coder", "coder")
		pool.SwapBudget = 100 * time.Millisecond
		chosen, _, attempted, err := a.acquireAnyLoaded(ctx, pool, []string{"coder"})
		if !errors.Is(err, ErrSwapDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrSwapDeadlineExceeded", err)
		}
		if chosen != "" || attempted != "coder" {
			t.Errorf("chosen=%q attempted=%q, want empty/coder", chosen, attempted)
		}
		if got := fake.activateCount("coder"); got != 1 {
			t.Errorf("coder activate count = %d, want 1", got)
		}
	})

	t.Run("swap failed", func(t *testing.T) {
		fake := newFakeMemberController()
		fake.activateFail["coder"] = true
		a := NewActivator(context.Background(), fake, "r-branch-swapfail", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		chosen, _, attempted, err := a.acquireAnyLoaded(ctx, anyLoadedPool("branch-swapfail", "coder", "coder"), []string{"coder"})
		if err == nil || !strings.Contains(err.Error(), "model pool swap failed") {
			t.Fatalf("err = %v, want swap failed error", err)
		}
		if chosen != "" || attempted != "coder" {
			t.Errorf("chosen=%q attempted=%q, want empty/coder", chosen, attempted)
		}
	})

	t.Run("pin excludes all candidates", func(t *testing.T) {
		fake := newFakeMemberController()
		fake.setActiveMember("judge", nil)
		a := NewActivator(context.Background(), fake, "r-branch-pinaway", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		chosen, _, attempted, err := a.acquireAnyLoaded(ctx, anyLoadedPool("branch-pinaway", "coder", "coder", "judge"), []string{"coder"})
		if !errors.Is(err, ErrPoolPinned) {
			t.Fatalf("err = %v, want ErrPoolPinned", err)
		}
		if chosen != "" || attempted != "" {
			t.Errorf("chosen=%q attempted=%q, want empty", chosen, attempted)
		}
		if got := fake.activateCount("coder") + fake.activateCount("judge"); got != 0 {
			t.Errorf("activate count = %d, want 0", got)
		}
	})

	t.Run("pin selects matching candidate", func(t *testing.T) {
		fake := newFakeMemberController()
		fake.setActiveMember("coder", nil)
		a := NewActivator(context.Background(), fake, "r-branch-pinmatch", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		chosen, rel, _, err := a.acquireAnyLoaded(ctx, anyLoadedPool("branch-pinmatch", "coder", "coder", "judge"), []string{"coder", "judge"})
		if err != nil {
			t.Fatalf("acquireAnyLoaded pinned candidate: %v", err)
		}
		if chosen != "coder" {
			t.Errorf("chosen = %q, want coder", chosen)
		}
		if rel != nil {
			rel()
		}
	})
}

func TestAcquirePoolCandidatesPinAppearsWhileHeld(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r-branch-pinchange", nil)
	a.pinInterval = 10 * time.Millisecond
	seedCtx, seedCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer seedCancel()
	rel, err := a.Acquire(seedCtx, anyLoadedPool("branch-pinchange", "judge", "coder", "judge"))
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	defer rel()

	// Start the request behind the busy judge, then force judge into the slot.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := a.acquireAnyLoaded(ctx, anyLoadedPool("branch-pinchange", "coder", "coder", "judge"), []string{"coder"})
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	fake.setActiveMember("judge", nil)
	select {
	case err := <-done:
		if !errors.Is(err, ErrPoolPinned) {
			t.Fatalf("err = %v, want ErrPoolPinned after pin appeared", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("acquireAnyLoaded did not observe the pin")
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
}

func TestAcquirePoolCandidatesPinSwitchesTargetWhileHeld(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("gemma", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r-pin-switch", nil)
	a.pinInterval = 10 * time.Millisecond
	pool := func(member string) *BackendPool {
		return anyLoadedPool("pin-switch", member, "coder", "judge", "gemma")
	}
	seedCtx, seedCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer seedCancel()
	gemmaRel, err := a.Acquire(seedCtx, pool("gemma"))
	if err != nil {
		t.Fatalf("seed busy gemma: %v", err)
	}
	seedReleased := false
	defer func() {
		if !seedReleased {
			gemmaRel()
		}
	}()

	beforeCoder := testutil.ToFloat64(prommetrics.ModelPoolHeldRequests.WithLabelValues("r-pin-switch", "pin-switch", "coder"))
	beforeJudge := testutil.ToFloat64(prommetrics.ModelPoolHeldRequests.WithLabelValues("r-pin-switch", "pin-switch", "judge"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type anyLoadedResult struct {
		chosen string
		rel    func()
		err    error
	}
	done := make(chan anyLoadedResult, 1)
	go func() {
		chosen, rel, _, err := a.acquireAnyLoaded(ctx, pool("coder"), []string{"coder", "judge"})
		done <- anyLoadedResult{chosen: chosen, rel: rel, err: err}
	}()
	waitFor(t, "coder held", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		pr := a.pools["lab/pin-switch"]
		return pr != nil && pr.waiting["coder"] == 1
	})
	fake.setActiveMember("judge", nil)
	waitFor(t, "target switched to judge", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		pr := a.pools["lab/pin-switch"]
		return pr != nil && pr.waiting["judge"] == 1 && pr.waiting["coder"] == 0
	})
	gemmaRel()
	seedReleased = true
	var res anyLoadedResult
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("acquireAnyLoaded did not complete after incumbent drained")
	}
	if res.err != nil {
		t.Fatalf("acquireAnyLoaded: %v", res.err)
	}
	if res.chosen != "judge" {
		t.Errorf("chosen = %q, want judge", res.chosen)
	}
	if res.rel != nil {
		res.rel()
	} else {
		t.Error("acquireAnyLoaded returned nil release")
	}
	if got := fake.activateCount("judge"); got != 1 {
		t.Errorf("judge activate count = %d, want 1", got)
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
	a.mu.Lock()
	pr := a.pools["lab/pin-switch"]
	inflight := pr.inflight["judge"]
	waiting := pr.waiting["judge"]
	a.mu.Unlock()
	if inflight != 0 || waiting != 0 {
		t.Errorf("after release inflight=%d waiting=%d, want 0/0", inflight, waiting)
	}
	if got := testutil.ToFloat64(prommetrics.ModelPoolHeldRequests.WithLabelValues("r-pin-switch", "pin-switch", "coder")); got != beforeCoder {
		t.Errorf("coder held requests = %v, want %v", got, beforeCoder)
	}
	if got := testutil.ToFloat64(prommetrics.ModelPoolHeldRequests.WithLabelValues("r-pin-switch", "pin-switch", "judge")); got != beforeJudge {
		t.Errorf("judge held requests = %v, want %v", got, beforeJudge)
	}
}

func TestSwitchAnyLoadedTargetSameUnitPreservesDelayClock(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r-switch-same", nil)
	pool := anyLoadedPool("switch-same", "coder", "coder", "judge")
	pool.Groups = map[string][]string{"speech": {"coder", "judge"}}
	a.mu.Lock()
	defer a.mu.Unlock()
	pr := a.runtime(pool)
	pr.groups = pool.Groups
	clock := time.Now().Add(-time.Minute)
	pr.waiting["coder"] = 1
	pr.waitingSince["speech"] = clock
	target, targetUnit := "coder", "speech"
	var swapAllowedAt time.Time
	var delayTimer *time.Timer
	var delayC <-chan time.Time
	a.switchAnyLoadedTarget(pr, &target, &targetUnit, &swapAllowedAt, "judge", time.Second, &delayTimer, &delayC)
	if target != "judge" || targetUnit != "speech" {
		t.Fatalf("target=%q unit=%q, want judge/speech", target, targetUnit)
	}
	if pr.waiting["coder"] != 0 || pr.waiting["judge"] != 1 {
		t.Errorf("waiting coder=%d judge=%d, want 0/1", pr.waiting["coder"], pr.waiting["judge"])
	}
	gotClock, ok := pr.waitingSince["speech"]
	if !ok || !gotClock.Equal(clock) {
		t.Errorf("waitingSince = %v (present=%v), want unchanged %v", gotClock, ok, clock)
	}
	if want := clock.Add(time.Second); !swapAllowedAt.Equal(want) {
		t.Errorf("swapAllowedAt = %v, want %v", swapAllowedAt, want)
	}
}

func TestActivatorAnyLoadedGroupsAndResidentSets(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("coder", modelReadyPhase)
	fake.setPhase("judge", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r-groups-anyloaded", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool := func(member string) *BackendPool {
		p := anyLoadedPool("groups-anyloaded", member, "coder", "judge")
		p.Groups = map[string][]string{"big": {"coder", "judge"}}
		return p
	}
	rel, err := a.AcquireWithMode(ctx, pool("coder"), PoolActivationAnyLoaded)
	if err != nil {
		t.Fatalf("AnyLoaded for member of resident group: %v", err)
	}
	if got := fake.activateCount("coder") + fake.activateCount("judge"); got != 0 {
		t.Errorf("activate count = %d, want 0", got)
	}
	rel()

	chosen, getRel, _, err := a.acquireAnyLoaded(ctx, pool("coder"), []string{"coder", "judge"})
	if err != nil {
		t.Fatalf("acquireAnyLoaded group candidate: %v", err)
	}
	if chosen != "coder" {
		t.Errorf("chosen = %q, want coder", chosen)
	}
	if getRel != nil {
		getRel()
	}

	t.Run("swapKeep resident serves during swap", func(t *testing.T) {
		fake := newFakeMemberController()
		fake.setPhase("judge", modelReadyPhase)
		gate := make(chan struct{})
		fake.activateGate = gate
		a := NewActivator(context.Background(), fake, "r-swapkeep-anyloaded", nil)
		pool := func(member string) *BackendPool {
			p := anyLoadedPool("swapkeep-anyloaded", member, "coder", "judge")
			p.ResidentSets = [][]string{{"coder", "judge"}}
			return p
		}
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer seedCancel()
		seedRel, err := a.Acquire(seedCtx, pool("judge"))
		if err != nil {
			t.Fatalf("seed judge: %v", err)
		}
		seedRel()

		swapDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			rel, err := a.Acquire(ctx, pool("coder"))
			if rel != nil {
				rel()
			}
			swapDone <- err
		}()
		waitFor(t, "swap keeps judge", func() bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			pr, ok := a.pools["lab/swapkeep-anyloaded"]
			return ok && pr.swapping && len(pr.swapKeep) > 0 && pr.swapKeep[0] == "judge"
		})
		rel, err := a.AcquireWithMode(ctx, pool("judge"), PoolActivationAnyLoaded)
		if err != nil {
			t.Fatalf("AnyLoaded for kept resident during swap: %v", err)
		}
		if rel != nil {
			rel()
		}
		close(gate)
		select {
		case err := <-swapDone:
			if err != nil {
				t.Fatalf("swap request: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("swap request did not complete")
		}
	})
}

func TestAcquirePoolCandidatesRequestLeavesWhileSwapRuns(t *testing.T) {
	fake := newFakeMemberController()
	gate := make(chan struct{})
	fake.activateGate = gate
	a := NewActivator(context.Background(), fake, "r-leaves-swap", nil)
	pool := anyLoadedPool("leaves-swap", "coder", "coder")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, rel, attempted, err := a.acquireAnyLoaded(ctx, pool, []string{"coder"})
	if !errors.Is(err, ErrHoldBudgetExceeded) {
		t.Fatalf("err = %v, want ErrHoldBudgetExceeded", err)
	}
	if rel != nil || attempted != "coder" {
		t.Errorf("release=%v attempted=%q, want nil/coder", rel != nil, attempted)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Errorf("returned after %v before hold budget", elapsed)
	}
	close(gate)
	waitFor(t, "swap completes after caller left", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		pr, ok := a.pools["lab/leaves-swap"]
		return ok && pr.resident == "coder"
	})
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
}
