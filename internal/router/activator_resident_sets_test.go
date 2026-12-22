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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

const setsPoolKey = "lab/gpu-slot"

// setsPool is the pool of #2669: large uses both GPUs and leaves room for the
// speech group; large-one-gpu, medium and speech fit together. swapDelay is
// long, so a swap that unloads a resident cannot start within a test.
func setsPool(member string) *BackendPool {
	return &BackendPool{
		Name:         "gpu-slot",
		Namespace:    "lab",
		Member:       member,
		Members:      []string{"large", "large-one-gpu", "medium", "stt", "tts"},
		Groups:       map[string][]string{"speech": {"stt", "tts"}},
		ResidentSets: [][]string{{"large", "speech"}, {"large-one-gpu", "medium", "speech"}},
		SwapDelay:    time.Minute,
	}
}

func residentsOf(a *Activator) (string, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pr := a.pools[setsPoolKey]
	var co []string
	for _, unit := range pr.residentUnits() {
		if unit != pr.resident {
			co = append(co, unit)
		}
	}
	return pr.resident, co
}

// acquireOrFail takes and returns a release for member, failing the test when
// the request is not served within a short budget.
func acquireOrFail(t *testing.T, a *Activator, member string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	rel, err := a.Acquire(ctx, setsPool(member))
	if err != nil {
		t.Fatalf("Acquire %s: %v", member, err)
	}
	return rel
}

// largeWithSpeech makes large resident and then speech beside it.
func largeWithSpeech(t *testing.T, a *Activator) {
	t.Helper()
	acquireOrFail(t, a, "large")()
	acquireOrFail(t, a, "stt")()
	if resident, co := residentsOf(a); resident != "speech" || len(co) != 1 || co[0] != "large" {
		t.Fatalf("residents = %q beside %v, want speech beside [large]", resident, co)
	}
}

// A request for a unit that shares a set with the resident loads it beside
// the resident at once: the resident is busy, but nothing has to leave, so
// neither its business nor swapDelay holds the request.
func TestActivatorResidentSetLoadsBesideBusyResident(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)

	acquireOrFail(t, a, "large")()
	busyLarge := acquireOrFail(t, a, "large")
	defer busyLarge()

	acquireOrFail(t, a, "stt")()
	if got := fake.activateCount("tts"); got != 1 {
		t.Errorf("tts activate count = %d, want 1 (the whole group loads)", got)
	}
	resident, co := residentsOf(a)
	if resident != "speech" || len(co) != 1 || co[0] != "large" {
		t.Errorf("residents = %q beside %v, want speech beside [large]", resident, co)
	}

	// large is still resident: a request for it is served without a swap.
	acquireOrFail(t, a, "large")()
	if got := fake.activateCount("large"); got != 1 {
		t.Errorf("large activate count = %d, want 1 (served on the kept resident)", got)
	}
}

// A swap waits only for the residents it unloads: a busy resident that shares
// a set with the target does not hold it, and a busy one that does not share
// one does.
func TestActivatorResidentSetBusyOnlyCountsUnloadedResidents(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)
	a.resyncInterval = time.Hour
	largeWithSpeech(t, a)

	// medium keeps speech and unloads large. speech serves a request; large
	// is idle.
	busySpeech := acquireOrFail(t, a, "tts")
	pool := setsPool("medium")
	pool.SwapDelay = 0
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	rel, err := a.AcquireWithMode(ctx, pool, PoolActivationIfIdle)
	if err != nil {
		t.Fatalf("IfIdle for medium while only the kept speech is busy: %v", err)
	}
	busySpeech()
	resident, co := residentsOf(a)
	if resident != "medium" || len(co) != 1 || co[0] != "speech" {
		t.Errorf("residents = %q beside %v, want medium beside [speech]", resident, co)
	}

	// large shares no set with medium, which is busy now.
	if _, err := a.AcquireWithMode(ctx, setsPool("large"), PoolActivationIfIdle); !errors.Is(err, ErrIncumbentBusy) {
		t.Fatalf("IfIdle for large while medium serves: err = %v, want ErrIncumbentBusy", err)
	}
	rel()
}

// A resident the swap in flight keeps is not torn down, so a request for it
// is served while the target loads instead of waiting the load out.
func TestActivatorResidentSetServesKeptResidentDuringSwap(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)
	a.resyncInterval = time.Hour
	largeWithSpeech(t, a)

	fake.mu.Lock()
	fake.activateGate = make(chan struct{})
	fake.mu.Unlock()
	pool := setsPool("medium")
	pool.SwapDelay = 0
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		rel, err := a.Acquire(ctx, pool)
		if err == nil {
			rel()
		}
		done <- err
	}()
	waitFor(t, "the swap to medium to start", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		pr := a.pools[setsPoolKey]
		return pr.swapping && pr.swapTarget == "medium"
	})

	acquireOrFail(t, a, "tts")()

	fake.mu.Lock()
	close(fake.activateGate)
	fake.activateGate = nil
	fake.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("Acquire medium: %v", err)
	}
}

// A proxy that starts cold adopts every unit that serves, not only the first,
// so a request for a unit resident beside another is served without a swap.
func TestActivatorResidentSetAdoptsEveryServingUnit(t *testing.T) {
	fake := newFakeMemberController()
	for _, m := range []string{"large", "stt", "tts"} {
		fake.setPhase(m, modelReadyPhase)
	}
	a := NewActivator(context.Background(), fake, "r", nil)

	acquireOrFail(t, a, "stt")()
	if got := fake.activateCount("stt"); got != 0 {
		t.Errorf("stt activate count = %d, want 0 (speech is already serving)", got)
	}
	resident, co := residentsOf(a)
	if resident != "large" || len(co) != 1 || co[0] != "speech" {
		t.Errorf("residents = %q beside %v, want large beside [speech]", resident, co)
	}
}

// A unit resident beside the owner that stops serving is dropped alone, and
// when the owner stops, the unit beside it takes its place.
func TestActivatorResidentSetResyncDropsStoppedUnits(t *testing.T) {
	t.Run("a unit beside the owner", func(t *testing.T) {
		fake := newFakeMemberController()
		a := NewActivator(context.Background(), fake, "r", nil)
		a.resyncInterval = 0
		largeWithSpeech(t, a)

		fake.setPhase("large", "")
		acquireOrFail(t, a, "stt")()
		if resident, co := residentsOf(a); resident != "speech" || len(co) != 0 {
			t.Errorf("after large stopped: residents = %q beside %v, want speech alone", resident, co)
		}
	})
	t.Run("the owner", func(t *testing.T) {
		fake := newFakeMemberController()
		a := NewActivator(context.Background(), fake, "r", nil)
		a.resyncInterval = 0
		largeWithSpeech(t, a)

		fake.setPhase("tts", "")
		acquireOrFail(t, a, "large")()
		if resident, co := residentsOf(a); resident != "large" || len(co) != 0 {
			t.Errorf("after speech stopped: residents = %q beside %v, want large alone", resident, co)
		}
		if got := fake.activateCount("large"); got != 1 {
			t.Errorf("large activate count = %d, want 1 (it takes the owner's place without a swap)", got)
		}
	})
}

// A serving unit that shares no set with the adopted owner is one the
// controller is draining: a cold proxy does not adopt it beside the owner.
func TestActivatorResidentSetDoesNotAdoptUnitNoSetAllows(t *testing.T) {
	fake := newFakeMemberController()
	for _, m := range []string{"large", "medium"} {
		fake.setPhase(m, modelReadyPhase)
	}
	a := NewActivator(context.Background(), fake, "r", nil)

	acquireOrFail(t, a, "large")()
	if resident, co := residentsOf(a); resident != "large" || len(co) != 0 {
		t.Errorf("residents = %q beside %v, want large alone (no set names large with medium)", resident, co)
	}
}

// A kept resident that refuses a dispatch during a swap is no longer served
// on the fast path: its requests wait the swap out instead of failing again.
func TestActivatorResidentSetInvalidateDuringSwapStopsServingKeptUnit(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)
	a.resyncInterval = time.Hour
	largeWithSpeech(t, a)

	fake.mu.Lock()
	fake.activateGate = make(chan struct{})
	fake.mu.Unlock()
	pool := setsPool("medium")
	pool.SwapDelay = 0
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		rel, err := a.Acquire(ctx, pool)
		if err == nil {
			rel()
		}
		done <- err
	}()
	waitFor(t, "the swap to medium to start", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		pr := a.pools[setsPoolKey]
		return pr.swapping && pr.swapTarget == "medium"
	})

	a.InvalidateResident(setsPool("tts"))
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := a.Acquire(short, setsPool("tts")); !errors.Is(err, ErrHoldBudgetExceeded) {
		t.Errorf("Acquire tts after its dispatch failed mid-swap: err = %v, want it held", err)
	}

	fake.mu.Lock()
	close(fake.activateGate)
	fake.activateGate = nil
	fake.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("Acquire medium: %v", err)
	}
	if resident, co := residentsOf(a); resident != "medium" || len(co) != 0 {
		t.Errorf("residents = %q beside %v, want medium alone", resident, co)
	}
}

// A failed Serving read leaves the belief whole: no unit is left believed
// resident beside an owner that was dropped.
func TestActivatorResidentSetResyncErrorKeepsBelief(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)
	acquireOrFail(t, a, "stt")()
	acquireOrFail(t, a, "large")()
	if resident, co := residentsOf(a); resident != "large" || len(co) != 1 || co[0] != "speech" {
		t.Fatalf("residents = %q beside %v, want large beside [speech]", resident, co)
	}

	fake.setPhase("large", "")
	fake.mu.Lock()
	fake.servingErr["stt"] = errors.New("api down")
	fake.mu.Unlock()
	a.mu.Lock()
	pr := a.pools[setsPoolKey]
	pr.residentCheckedAt = time.Time{}
	err := a.reconcileResident(context.Background(), pr, setsPool("large"))
	a.mu.Unlock()
	if err == nil {
		t.Fatal("reconcileResident succeeded, want the Serving error")
	}
	if resident, co := residentsOf(a); resident != "large" || len(co) != 1 || co[0] != "speech" {
		t.Errorf("residents = %q beside %v after a failed read, want the belief unchanged", resident, co)
	}
}

// A load beside the residents moves the slot away from nothing: the swap
// metric does not count it as a swap away from the owner.
func TestActivatorResidentSetSwapMetricNamesUnloadedUnit(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r-2669-metric", nil)
	largeWithSpeech(t, a)

	swaps := func(from, to string) float64 {
		return testutil.ToFloat64(prommetrics.ModelPoolSwapsTotal.WithLabelValues("r-2669-metric", "gpu-slot", from, to))
	}
	if got := swaps("large", "speech"); got != 0 {
		t.Errorf("swaps from large to speech = %v, want 0 (large stayed)", got)
	}
	if got := swaps("", "speech"); got != 1 {
		t.Errorf("swaps from nothing to speech = %v, want 1", got)
	}
}
