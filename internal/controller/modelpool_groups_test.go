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

package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

// voicePool is a pool with a lone big member and a speech group of stt and tts
// (#2661). members are named, at the given replicas.
func voicePool(def string, replicas map[string]int32) (*inferencev1alpha1.ModelPool, map[string]*inferencev1alpha1.InferenceService) {
	pool := &inferencev1alpha1.ModelPool{
		Spec: inferencev1alpha1.ModelPoolSpec{
			Default: def,
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "big"}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "stt"}, Group: "speech"},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "tts"}, Group: "speech"},
			},
		},
	}
	members := map[string]*inferencev1alpha1.InferenceService{}
	for name, r := range replicas {
		members[name] = &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       inferencev1alpha1.InferenceServiceSpec{Replicas: ptr.To(r)},
		}
	}
	return pool, members
}

func TestResolveSlotOwnerGroups(t *testing.T) {
	tests := []struct {
		name     string
		def      string
		resident string
		replicas map[string]int32
		want     string
	}{
		{
			name:     "a cold pool warms a default group",
			def:      "speech",
			replicas: map[string]int32{"big": 0, "stt": 0, "tts": 0},
			want:     "speech",
		},
		{
			name:     "a default naming a grouped member warms its group",
			def:      "tts",
			replicas: map[string]int32{"big": 0, "stt": 0, "tts": 0},
			want:     "speech",
		},
		{
			name:     "a scale-up of one member asks for its whole group",
			resident: "big",
			replicas: map[string]int32{"big": 1, "stt": 1, "tts": 0},
			want:     "speech",
		},
		{
			name:     "a resident group with its members up is steady state",
			resident: "speech",
			replicas: map[string]int32{"big": 0, "stt": 1, "tts": 1},
			want:     "speech",
		},
		{
			name:     "a lone member scaled up beside the resident group takes the slot",
			resident: "speech",
			replicas: map[string]int32{"big": 1, "stt": 1, "tts": 1},
			want:     "big",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool, members := voicePool(tc.def, tc.replicas)
			setResidentUnit(pool, tc.resident)
			if got := resolveSlotOwner(pool, members); got != tc.want {
				t.Fatalf("resolveSlotOwner = %q, want %q", got, tc.want)
			}
		})
	}
}

// The group's reclaim idle clock runs only while every member of it is idle.
func TestApplyReclaimOwnerGroup(t *testing.T) {
	longAgo := metav1.NewTime(time.Now().Add(-time.Hour))
	reclaimingPool := func() (*inferencev1alpha1.ModelPool, map[string]*inferencev1alpha1.InferenceService) {
		pool, members := voicePool("big", map[string]int32{"big": 0, "stt": 1, "tts": 1})
		pool.Spec.SwapPolicy = inferencev1alpha1.ModelPoolSwapPolicyReclaim
		pool.Spec.ReclaimAfter = &metav1.Duration{Duration: time.Minute}
		setResidentUnit(pool, "speech")
		pool.Status.ResidentIdleSince = &longAgo
		for _, m := range members {
			m.Status.Phase = PhaseReady
		}
		return pool, members
	}
	busy := func(busyMember string) *ModelPoolReconciler {
		return &ModelPoolReconciler{IdleCheck: func(_ context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error) {
			return isvc.Name != busyMember, nil
		}}
	}

	t.Run("one busy member resets the clock", func(t *testing.T) {
		pool, members := reclaimingPool()
		owner, _ := busy("tts").applyReclaimOwner(context.Background(), pool, members, "speech")
		if owner != "speech" || pool.Status.ResidentIdleSince != nil {
			t.Fatalf("owner=%q idleSince=%v, want speech kept and the clock reset", owner, pool.Status.ResidentIdleSince)
		}
	})

	t.Run("every member idle past reclaimAfter reclaims to the default", func(t *testing.T) {
		pool, members := reclaimingPool()
		owner, _ := busy("").applyReclaimOwner(context.Background(), pool, members, "speech")
		if owner != "big" {
			t.Fatalf("owner=%q, want the default big", owner)
		}
	})

	t.Run("a group with a member not Ready is not reclaimed", func(t *testing.T) {
		pool, members := reclaimingPool()
		members["tts"].Status.Phase = PhaseCreating
		owner, _ := busy("").applyReclaimOwner(context.Background(), pool, members, "speech")
		if owner != "speech" || pool.Status.ResidentIdleSince != nil {
			t.Fatalf("owner=%q idleSince=%v, want speech kept and the clock reset", owner, pool.Status.ResidentIdleSince)
		}
	})
}

func TestUnitStatusFieldsNeverNameAGroupAsAMember(t *testing.T) {
	pool, _ := voicePool("", nil)
	setResidentUnit(pool, "speech")
	setPendingUnit(pool, "big")
	if pool.Status.ResidentGroup != "speech" || pool.Status.ResidentMember != "" {
		t.Errorf("resident group: member=%q group=%q, want group speech only",
			pool.Status.ResidentMember, pool.Status.ResidentGroup)
	}
	if pool.Status.PendingMember != "big" || pool.Status.PendingGroup != "" {
		t.Errorf("pending member: member=%q group=%q, want member big only",
			pool.Status.PendingMember, pool.Status.PendingGroup)
	}
	setResidentUnit(pool, "big")
	if pool.Status.ResidentGroup != "" || pool.Status.ResidentMember != "big" {
		t.Errorf("resident member: member=%q group=%q, want member big only",
			pool.Status.ResidentMember, pool.Status.ResidentGroup)
	}
}

// spec.activeMember names a member (#2533); pinning one member of a group pins
// the group, so its siblings stay resident with it instead of draining.
func TestActiveMemberPinsItsGroup(t *testing.T) {
	tests := []struct {
		name     string
		active   string
		resident string
		replicas map[string]int32
		want     string
	}{
		{
			name:     "pinning a grouped member takes the slot for its group",
			active:   "tts",
			resident: "big",
			replicas: map[string]int32{"big": 1, "stt": 0, "tts": 0},
			want:     "speech",
		},
		{
			name:     "a pinned group keeps the slot against a lone member's activation",
			active:   "stt",
			resident: "speech",
			replicas: map[string]int32{"big": 1, "stt": 1, "tts": 1},
			want:     "speech",
		},
		{
			name:     "pinning a lone member while a group is resident takes the slot",
			active:   "big",
			resident: "speech",
			replicas: map[string]int32{"big": 0, "stt": 1, "tts": 1},
			want:     "big",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool, members := voicePool("", tc.replicas)
			pool.Spec.ActiveMember = tc.active
			setResidentUnit(pool, tc.resident)
			if got := resolveSlotOwner(pool, members); got != tc.want {
				t.Fatalf("resolveSlotOwner = %q, want %q", got, tc.want)
			}
		})
	}
}

// The ForcedSwap event fires when the pinned member's group becomes resident,
// though status then names the group and leaves residentMember empty.
func TestReportForcedSwapForAGroup(t *testing.T) {
	pool, members := voicePool("", map[string]int32{"big": 0, "stt": 1, "tts": 1})
	pool.Spec.ActiveMember = "tts"
	before := pool.DeepCopy()
	setResidentUnit(before, "big")
	setResidentUnit(pool, "speech")
	rec := events.NewFakeRecorder(4)
	r := &ModelPoolReconciler{Recorder: rec}

	r.reportForcedSwap(pool, before, members)
	select {
	case e := <-rec.Events:
		if !strings.Contains(e, eventReasonForcedSwap) || !strings.Contains(e, `"speech"`) || !strings.Contains(e, `"big"`) {
			t.Fatalf("event = %q, want a ForcedSwap naming group speech replacing big", e)
		}
	default:
		t.Fatal("no ForcedSwap event when the pinned member's group became resident")
	}

	// The next pass starts from a baseline that already names the group.
	r.reportForcedSwap(pool, pool.DeepCopy(), members)
	select {
	case e := <-rec.Events:
		t.Fatalf("steady state raised %q, want no event", e)
	default:
	}
}

func TestGroupNameConflicts(t *testing.T) {
	pool, _ := voicePool("", nil)
	if got := groupNameConflicts(pool); len(got) != 0 {
		t.Fatalf("conflicts = %v, want none", got)
	}
	pool.Spec.Members[1].Group = "big"
	if got := groupNameConflicts(pool); !slices.Equal(got, []string{"big"}) {
		t.Fatalf("conflicts = %v, want [big]", got)
	}
}

// readyOnActivate is a router.MemberController whose members are Serving as
// soon as they are activated. It records the activations.
type readyOnActivate struct {
	mu        sync.Mutex
	activated []string
	ready     map[string]bool
}

func (c *readyOnActivate) Activate(_ context.Context, _, isvc string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activated = append(c.activated, isvc)
	c.ready[isvc] = true
	return nil
}

func (c *readyOnActivate) Deactivate(_ context.Context, _, isvc string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready[isvc] = false
	return nil
}

func (c *readyOnActivate) WaitReady(ctx context.Context, ns, isvc, service string) error {
	for {
		if serving, _ := c.Serving(ctx, ns, isvc, service); serving {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func (c *readyOnActivate) Serving(_ context.Context, _, isvc, _ string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready[isvc], nil
}

func (c *readyOnActivate) ActiveMember(context.Context, string, string) (string, error) {
	return "", nil
}

// The groups the controller compiles into the router config are the ones the
// router's activator swaps by: the compiled JSON, decoded the way the proxy
// decodes it, drives a swap that activates every member of the group.
func TestCompiledPoolGroupsDriveTheActivator(t *testing.T) {
	mr := canonicalModelRouter()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	pool := modelPoolFor("heavy-slot", "big", "qwen3-coder", "gemma-judge")
	pool.Spec.Members[1].Group = "pair"
	pool.Spec.Members[2].Group = "pair"
	r := newRouterReconcilerForTest(t, mr, isvc, secret, pool)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	bp := cfg.Backends[0].Pool
	if bp == nil {
		t.Fatal("backend Pool = nil, want the compiled BackendPool")
	}
	if want := map[string][]string{"pair": {"qwen3-coder", "gemma-judge"}}; !reflect.DeepEqual(bp.Groups, want) {
		t.Fatalf("Pool.Groups = %v, want %v", bp.Groups, want)
	}

	mc := &readyOnActivate{ready: map[string]bool{}}
	a := router.NewActivator(context.Background(), mc, "r", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := a.Acquire(ctx, bp)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	release()
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if got := mc.activated; !slices.Equal(got, []string{"qwen3-coder", "gemma-judge"}) {
		t.Fatalf("activated %v, want the whole group [qwen3-coder gemma-judge]", got)
	}
}
