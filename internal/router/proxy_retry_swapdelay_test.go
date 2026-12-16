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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRefusedDispatchRetrySkipsSwapDelay: a request held for a member the
// router believed resident, whose dispatch was refused because the controller
// had drained it, is re-held for the member. That request already passed its
// hold, so it is not a probe that spec.swapDelay protects the resident from:
// the re-hold starts the swap at once instead of waiting out the delay again.
func TestRefusedDispatchRetrySkipsSwapDelay(t *testing.T) {
	rb, rev, act := issue2579Drained(t)
	judge := newFakeBackend(t)

	const delay = 5 * time.Second
	cfg := issue2579Config(false, rb.url(), judge.URL(), 10*time.Minute)
	for i := range cfg.Backends {
		cfg.Backends[i].Pool.SwapDelay = delay
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	proxy := NewProxy(cfg, slog.Default(), WithActivator(act))
	rb.gateDispatcher(t, proxy.Dispatcher())
	mux := http.NewServeMux()
	proxy.Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", issue2579Body(t))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan int, 1)
	go func() {
		mux.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	start := time.Now()
	select {
	case <-rev.started:
	case code := <-done:
		t.Fatalf("request answered with %d before the drained member was re-activated", code)
	case <-time.After(delay / 2):
		t.Fatalf("no swap %v after the refused dispatch: the retry waited out swapDelay (%v) again", delay/2, delay)
	}
	if waited := time.Since(start); waited >= delay {
		t.Fatalf("swap started after %v, want well under swapDelay %v", waited, delay)
	}
	close(rev.gate)

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200 from the re-activated member", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete after the member became resident")
	}
	if got := rb.calls.Load(); got != 1 {
		t.Errorf("member handled %d requests, want 1", got)
	}
	if got := rev.activations.Load(); got != 1 {
		t.Errorf("coder activated %d times, want 1", got)
	}
}

// TestFirstHoldKeepsSwapDelay pins the other side: a request whose first hold
// finds another member resident and idle still waits out spec.swapDelay before
// the router starts a swap. Only the re-hold after a refused dispatch skips it.
func TestFirstHoldKeepsSwapDelay(t *testing.T) {
	rb := newReviveBackend(t)
	t.Cleanup(rb.drain)
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	rev := &revivingMemberController{
		fakeMemberController: fake,
		member:               "coder",
		backend:              rb,
		started:              make(chan struct{}),
		gate:                 make(chan struct{}),
	}
	act := NewActivator(context.Background(), rev, "r", slog.Default())
	rel, err := act.Acquire(context.Background(), issue2579Pool("judge"))
	if err != nil {
		t.Fatalf("seed resident judge: %v", err)
	}
	rel()
	judge := newFakeBackend(t)

	const delay = 400 * time.Millisecond
	cfg := issue2579Config(false, rb.url(), judge.URL(), 10*time.Minute)
	for i := range cfg.Backends {
		cfg.Backends[i].Pool.SwapDelay = delay
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	proxy := NewProxy(cfg, slog.Default(), WithActivator(act))
	rb.gateDispatcher(t, proxy.Dispatcher())
	mux := http.NewServeMux()
	proxy.Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", issue2579Body(t))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan int, 1)
	go func() {
		mux.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	start := time.Now()
	select {
	case <-rev.started:
		t.Fatalf("swap started after %v, before swapDelay %v", time.Since(start), delay)
	case code := <-done:
		t.Fatalf("request answered with %d while it should be held", code)
	case <-time.After(delay / 2):
	}
	select {
	case <-rev.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no swap after swapDelay")
	}
	close(rev.gate)
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete after the swap")
	}
}
