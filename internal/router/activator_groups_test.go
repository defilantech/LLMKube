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
)

// groupPool is a pool whose speech members (stt, tts) form one group and
// whose big member owns the slot alone (#2661).
func groupPool(member string) *BackendPool {
	return &BackendPool{
		Name:      "voice-slot",
		Namespace: "lab",
		Member:    member,
		Members:   []string{"big", "stt", "tts"},
		Groups:    map[string][]string{"speech": {"stt", "tts"}},
	}
}

func residentOf(a *Activator, pool string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pools[pool].resident
}

// A request for one member of a group loads the whole group, and a request
// for another member of it is then served without a swap.
func TestActivatorGroupSwapLoadsEveryMemberAndCoalesces(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	rel, err := a.Acquire(ctx, groupPool("stt"))
	if err != nil {
		t.Fatalf("Acquire stt: %v", err)
	}
	rel()
	if got := fake.activateCount("stt"); got != 1 {
		t.Errorf("stt activate count = %d, want 1", got)
	}
	if got := fake.activateCount("tts"); got != 1 {
		t.Errorf("tts activate count = %d, want 1 (a swap to a group loads every member)", got)
	}
	if got := fake.activateCount("big"); got != 0 {
		t.Errorf("big activate count = %d, want 0", got)
	}
	if got := residentOf(a, "lab/voice-slot"); got != "speech" {
		t.Errorf("resident = %q, want the group speech", got)
	}

	rel, err = a.Acquire(ctx, groupPool("tts"))
	if err != nil {
		t.Fatalf("Acquire tts: %v", err)
	}
	rel()
	if got := fake.activateCount("tts"); got != 1 {
		t.Errorf("tts activate count = %d after a request for it, want 1 (served on the resident group, no swap)", got)
	}
}

// The group is the incumbent: a request for one member is served while
// another member is busy, and a swap away from the group does not start while
// any member of it serves a request, even once the first one is idle.
func TestActivatorGroupBusyMemberHoldsSwap(t *testing.T) {
	fake := newFakeMemberController()
	a := NewActivator(context.Background(), fake, "r", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sttRel, err := a.Acquire(ctx, groupPool("stt"))
	if err != nil {
		t.Fatalf("Acquire stt: %v", err)
	}
	short, scancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer scancel()
	ttsRel, err := a.Acquire(short, groupPool("tts"))
	if err != nil {
		t.Fatalf("Acquire tts while stt serves: %v, want it served on the resident group", err)
	}
	sttRel()

	if _, err := a.AcquireWithMode(ctx, groupPool("big"), PoolActivationIfIdle); !errors.Is(err, ErrIncumbentBusy) {
		t.Fatalf("IfIdle for big while tts serves: err = %v, want ErrIncumbentBusy", err)
	}
	if got := fake.activateCount("big"); got != 0 {
		t.Errorf("big activate count = %d while the group is busy, want 0", got)
	}

	ttsRel()
	rel, err := a.AcquireWithMode(ctx, groupPool("big"), PoolActivationIfIdle)
	if err != nil {
		t.Fatalf("IfIdle for big once the group is idle: %v", err)
	}
	rel()
	if got := residentOf(a, "lab/voice-slot"); got != "big" {
		t.Errorf("resident = %q, want big", got)
	}
}

// A failed swap to a group scales every member it activated back down, not
// only the one the request named.
func TestActivatorGroupFailedSwapDeactivatesEveryMember(t *testing.T) {
	fake := newFakeMemberController()
	fake.activateFail["tts"] = true
	a := NewActivator(context.Background(), fake, "r", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, err := a.Acquire(ctx, groupPool("stt")); err == nil {
		t.Fatal("Acquire stt succeeded, want the group swap's failure")
	}
	waitFor(t, "every group member to be scaled back down", func() bool {
		return fake.deactivateCount("stt") >= 1 && fake.deactivateCount("tts") >= 1
	})
	if got := fake.replicaCount("stt"); got != 0 {
		t.Errorf("stt replicas = %d after the failed swap, want 0", got)
	}
}

// A group counts as resident only when every member of it is Ready: with one
// member down, a request for the group drives a swap that brings it back.
func TestActivatorAdoptsGroupOnlyWhenEveryMemberReady(t *testing.T) {
	fake := newFakeMemberController()
	fake.setPhase("stt", modelReadyPhase)
	a := NewActivator(context.Background(), fake, "r", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	rel, err := a.Acquire(ctx, groupPool("stt"))
	if err != nil {
		t.Fatalf("Acquire stt: %v", err)
	}
	rel()
	if got := fake.activateCount("tts"); got != 1 {
		t.Errorf("tts activate count = %d, want 1 (half a group is not resident)", got)
	}

	b := NewActivator(context.Background(), fake, "r", nil)
	rel, err = b.Acquire(ctx, groupPool("tts"))
	if err != nil {
		t.Fatalf("Acquire tts on a fresh activator: %v", err)
	}
	rel()
	if got := fake.activateCount("tts"); got != 1 {
		t.Errorf("tts activate count = %d, want still 1 (a fully Ready group is adopted, no swap)", got)
	}
	if got := residentOf(b, "lab/voice-slot"); got != "speech" {
		t.Errorf("adopted resident = %q, want the group speech", got)
	}
}
