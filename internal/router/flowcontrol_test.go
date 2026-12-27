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
	"sync"
	"testing"
	"time"
)

// waitQueued waits until the backend's queue holds want waiters.
func waitQueued(t *testing.T, b *flowBackend, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		b.mu.Lock()
		got := b.queued
		b.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued = %d, want %d", got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// enqueueGrant launches one admit call that records its id on admission and
// releases immediately. It returns a channel delivering the admit error, if
// any.
func enqueueGrant(ctx context.Context, b *flowBackend, wg *sync.WaitGroup, priority, tenant, id string, mu *sync.Mutex, order *[]string) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		release, err := b.admit(ctx, priority, tenant, 5*time.Second)
		if err != nil {
			return
		}
		mu.Lock()
		*order = append(*order, id)
		mu.Unlock()
		release()
	}()
}

func TestFlowSchedulerPriorityOrder(t *testing.T) {
	b := newFlowBackend("b", 1, 10, "unit-priority", newTenantLabelLimiter(100))
	hold, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("initial admit: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		order []string
	)
	// Enqueue lowest priority first so FIFO would serve batch first.
	for _, p := range []string{FlowPriorityBatch, FlowPriorityBackground, FlowPriorityInteractive, FlowPriorityCritical} {
		enqueueGrant(ctx, b, &wg, p, "", p, &mu, &order)
	}
	waitQueued(t, b, 4)
	hold()

	wg.Wait()
	cancel()
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	want := []string{FlowPriorityCritical, FlowPriorityInteractive, FlowPriorityBackground, FlowPriorityBatch}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("grant order = %v, want %v", got, want)
	}
}

func TestFlowSchedulerDRR(t *testing.T) {
	b := newFlowBackend("b", 1, 10, "unit-drr", newTenantLabelLimiter(100))
	hold, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("initial admit: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		order []string
	)
	// Tenant A floods four requests, tenant B sends two.
	for _, id := range []string{"a1", "a2", "a3", "a4"} {
		enqueueGrant(ctx, b, &wg, FlowPriorityInteractive, "team-a", id, &mu, &order)
	}
	waitQueued(t, b, 4)
	for _, id := range []string{"b1", "b2"} {
		enqueueGrant(ctx, b, &wg, FlowPriorityInteractive, "team-b", id, &mu, &order)
	}
	waitQueued(t, b, 6)
	hold()

	wg.Wait()
	cancel()
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	wantTeams := []string{"a", "b", "a", "b", "a", "a"}
	if len(got) != len(wantTeams) {
		t.Fatalf("admitted %d requests, want %d: %v", len(got), len(wantTeams), got)
	}
	for i, id := range got {
		if !strings.HasPrefix(id, wantTeams[i]) {
			t.Fatalf("admission order %v: position %d is %q, want tenant %q", got, i, id, wantTeams[i])
		}
	}
}

func TestFlowSchedulerEvictLowestPriorityNewest(t *testing.T) {
	b := newFlowBackend("b", 1, 3, "unit-evict", newTenantLabelLimiter(100))
	hold, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("initial admit: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		id  string
		err error
	}
	results := make(chan outcome, 8)
	start := func(priority, id string) {
		go func() {
			_, err := b.admit(ctx, priority, "", 5*time.Second)
			results <- outcome{id: id, err: err}
		}()
	}
	start(FlowPriorityBatch, "b1")
	waitQueued(t, b, 1)
	start(FlowPriorityBatch, "b2")
	waitQueued(t, b, 2)
	start(FlowPriorityInteractive, "i1")
	waitQueued(t, b, 3)

	// Queue is full. A critical request must evict the newest waiter in the
	// lowest queued tier (batch, newest b2), not i1 or b1.
	start(FlowPriorityCritical, "c1")
	select {
	case out := <-results:
		if out.id != "b2" {
			t.Fatalf("evicted %q, want b2", out.id)
		}
		var rej *flowRejectionError
		if !errors.As(out.err, &rej) {
			t.Fatalf("evicted error = %v, want flow rejection", out.err)
		}
		if rej.priority != FlowPriorityBatch || rej.reason != flowReasonEvicted || rej.outcome != flowControlShedOutcome {
			t.Fatalf("evicted rejection = %+v, want priority=batch reason=evicted outcome=flow_control_shed", rej)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no request was evicted")
	}

	// Clean up: cancel waiters and release the held slot.
	cancel()
	hold()
	for {
		select {
		case <-results:
			continue
		default:
			return
		}
	}
}

func TestFlowSchedulerTimeout(t *testing.T) {
	b := newFlowBackend("b", 1, 2, "unit-timeout", newTenantLabelLimiter(100))
	hold, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("initial admit: %v", err)
	}
	defer hold()

	_, err = b.admit(context.Background(), FlowPriorityInteractive, "tenant-x", 40*time.Millisecond)
	if !errors.Is(err, ErrFlowControlTimeout) {
		t.Fatalf("admit error = %v, want ErrFlowControlTimeout", err)
	}
	var rej *flowRejectionError
	if !errors.As(err, &rej) {
		t.Fatalf("error %v is not a flow rejection", err)
	}
	if rej.outcome != flowControlTimeoutOutcome || rej.reason != flowReasonTimeout {
		t.Fatalf("rejection = %+v, want timeout outcome/reason", rej)
	}
	waitQueued(t, b, 0)
}

func TestFlowSchedulerCancel(t *testing.T) {
	b := newFlowBackend("b", 1, 2, "unit-cancel", newTenantLabelLimiter(100))
	hold, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("initial admit: %v", err)
	}
	defer hold()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := b.admit(ctx, FlowPriorityInteractive, "", 5*time.Second)
		done <- err
	}()
	waitQueued(t, b, 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("admit error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled waiter did not leave the queue")
	}
	waitQueued(t, b, 0)

	// The cancelled waiter freed no slot and leaked no capacity: the held
	// request's release still hands the slot to a fresh request.
	hold()
	release, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("admit after cancel: %v", err)
	}
	release()
}

func TestFlowSchedulerCapacityZero(t *testing.T) {
	b := newFlowBackend("b", 1, 0, "unit-cap0", newTenantLabelLimiter(100))
	hold, err := b.admit(context.Background(), FlowPriorityInteractive, "", time.Second)
	if err != nil {
		t.Fatalf("initial admit: %v", err)
	}
	defer hold()

	start := time.Now()
	_, err = b.admit(context.Background(), FlowPriorityCritical, "", 5*time.Second)
	if !errors.Is(err, ErrFlowControlShed) {
		t.Fatalf("admit error = %v, want ErrFlowControlShed", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("capacity-zero shed took %s, want immediate", time.Since(start))
	}
	var rej *flowRejectionError
	if !errors.As(err, &rej) || rej.reason != flowReasonQueueFull {
		t.Fatalf("rejection = %+v, want reason queue_full", err)
	}
}

func TestFlowControlTenantLabelNormalizationAndOverflow(t *testing.T) {
	l := newTenantLabelLimiter(2)
	if got := l.label(""); got != "" {
		t.Errorf("empty tenant label = %q, want empty", got)
	}
	if got := l.label("team-a"); got != "team-a" {
		t.Errorf("first label = %q, want team-a", got)
	}
	if got := l.label("team-a"); got != "team-a" {
		t.Errorf("repeat label = %q, want team-a", got)
	}
	if got := l.label("team-b"); got != "team-b" {
		t.Errorf("second label = %q, want team-b", got)
	}
	if got := l.label("team-c"); got != teamOverflowValue {
		t.Errorf("overflow label = %q, want %q", got, teamOverflowValue)
	}
	long := strings.Repeat("x", maxTeamValueLen+1)
	got := newTenantLabelLimiter(10).label(long)
	if !strings.HasPrefix(got, "sha256:") || len(got) > 80 {
		t.Errorf("long tenant label = %q, want sha256 digest", got)
	}
	invalid := string([]byte{0xff, 0xfe})
	got = newTenantLabelLimiter(10).label(invalid)
	if !strings.HasPrefix(got, "sha256:") {
		t.Errorf("invalid UTF-8 tenant label = %q, want sha256 digest", got)
	}
}
