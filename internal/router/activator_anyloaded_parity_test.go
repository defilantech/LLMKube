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
	"testing"
	"time"
)

type parityObservation struct {
	err        string
	activate   map[string]int
	deactivate map[string]int
	resident   string
	swapping   bool
}

// TestAnyLoadedParityWithWaitAcquisition runs the same no-resident scenario
// through the existing Wait acquisition and through acquireAnyLoaded, treating
// Wait as the oracle. Any divergence outside the deliberate resident/skip
// differences fails the test.
func TestAnyLoadedParityWithWaitAcquisition(t *testing.T) {
	members := []string{"coder", "judge", "gemma"}
	type parityCase struct {
		name      string
		configure func(fake *fakeMemberController, pool func(string) *BackendPool, a *Activator) func()
		ctx       func() (context.Context, context.CancelFunc)
	}
	cases := []parityCase{
		{
			name: "cold",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "idle incumbent",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.setPhase("judge", modelReadyPhase)
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "idle incumbent delayed",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.setPhase("judge", modelReadyPhase)
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "busy incumbent hold deadline",
			configure: func(fake *fakeMemberController, pool func(string) *BackendPool, a *Activator) func() {
				fake.setPhase("judge", modelReadyPhase)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				rel, err := a.Acquire(ctx, pool("judge"))
				if err != nil {
					panic(err)
				}
				return rel
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 30*time.Millisecond)
			},
		},
		{
			name: "swap deadline",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.noAutoReady = true
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "swap failed",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.activateFail["coder"] = true
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "pin excludes candidates",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.setActiveMember("judge", nil)
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "pin matches candidate",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.setActiveMember("coder", nil)
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "group resident",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.setPhase("coder", modelReadyPhase)
				fake.setPhase("judge", modelReadyPhase)
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "resident set kept",
			configure: func(fake *fakeMemberController, _ func(string) *BackendPool, _ *Activator) func() {
				fake.setPhase("judge", modelReadyPhase)
				return nil
			},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 2*time.Second)
			},
		},
		{
			name: "context canceled with busy incumbent",
			configure: func(fake *fakeMemberController, pool func(string) *BackendPool, a *Activator) func() {
				fake.setPhase("judge", modelReadyPhase)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				rel, err := a.Acquire(ctx, pool("judge"))
				if err != nil {
					panic(err)
				}
				return rel
			},
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results := make([]parityObservation, 0, 2)
			for _, mode := range []string{"Wait", "AnyLoaded"} {
				fake := newFakeMemberController()
				pool := func(member string) *BackendPool {
					p := &BackendPool{
						Name:       "parity-slot",
						Namespace:  "lab",
						Member:     member,
						Members:    members,
						SwapBudget: 5 * time.Second,
					}
					switch tc.name {
					case "idle incumbent delayed":
						p.SwapDelay = 30 * time.Millisecond
					case "swap deadline":
						p.SwapBudget = 80 * time.Millisecond
					case "group resident":
						p.Groups = map[string][]string{"big": {"coder", "judge"}}
					case "resident set kept":
						p.ResidentSets = [][]string{{"coder", "judge"}}
					}
					return p
				}
				a := NewActivator(context.Background(), fake, fmt.Sprintf("r-parity-%s-%s", tc.name, mode), nil)
				var cleanup func()
				if tc.configure != nil {
					cleanup = tc.configure(fake, pool, a)
				}
				ctx, cancel := tc.ctx()
				var rel func()
				var err error
				if mode == "Wait" {
					rel, err = a.Acquire(ctx, pool("coder"))
				} else {
					_, rel, _, err = a.acquireAnyLoaded(ctx, pool("coder"), []string{"coder"})
				}
				// Let any error-path deactivate goroutine finish before observing.
				time.Sleep(30 * time.Millisecond)
				obs := parityObservation{
					err:        normalizeParityError(err),
					activate:   map[string]int{},
					deactivate: map[string]int{},
				}
				for _, m := range members {
					obs.activate[m] = fake.activateCount(m)
					obs.deactivate[m] = fake.deactivateCount(m)
				}
				a.mu.Lock()
				if pr, ok := a.pools["lab/parity-slot"]; ok {
					obs.resident = pr.resident
					obs.swapping = pr.swapping
				}
				a.mu.Unlock()
				if rel != nil {
					rel()
				}
				if cleanup != nil {
					cleanup()
				}
				cancel()
				results = append(results, obs)
			}
			if got, want := results[1], results[0]; !parityObservationEqual(got, want) {
				t.Errorf("AnyLoaded observation = %+v, want Wait oracle %+v", got, want)
			}
		})
	}
}

func normalizeParityError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrHoldBudgetExceeded):
		return "ErrHoldBudgetExceeded"
	case errors.Is(err, ErrSwapDeadlineExceeded):
		return "ErrSwapDeadlineExceeded"
	case errors.Is(err, ErrPoolPinned):
		return "ErrPoolPinned"
	case errors.Is(err, context.Canceled):
		return "context.Canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context.DeadlineExceeded"
	default:
		return err.Error()
	}
}

func parityObservationEqual(a, b parityObservation) bool {
	if a.err != b.err || a.resident != b.resident || a.swapping != b.swapping {
		return false
	}
	for _, m := range []string{"coder", "judge", "gemma"} {
		if a.activate[m] != b.activate[m] || a.deactivate[m] != b.deactivate[m] {
			return false
		}
	}
	return true
}
