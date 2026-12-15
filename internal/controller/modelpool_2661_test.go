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
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

// #2661: members of a group own the slot together. A group is warmed and made
// resident as a whole, a request for one member brings up all of it, and a swap
// away from it waits until every member is idle before unloading any.
var _ = Describe("ModelPool #2661 member groups", func() {
	ctx := context.Background()

	var pools []string
	var created []string
	seq := 0

	var busyMu sync.Mutex
	busy := map[string]bool{}
	setBusy := func(n string, b bool) {
		busyMu.Lock()
		defer busyMu.Unlock()
		busy[n] = b
	}
	reconcileOnce := func(pool string) {
		GinkgoHelper()
		r := &ModelPoolReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  events.NewFakeRecorder(16),
			IdleCheck: func(_ context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error) {
				busyMu.Lock()
				defer busyMu.Unlock()
				return !busy[isvc.Name], nil
			},
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: pool, Namespace: "default"}})
		Expect(err).NotTo(HaveOccurred())
	}
	member := func(n string) *inferencev1alpha1.InferenceService {
		GinkgoHelper()
		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: n, Namespace: "default"}, isvc)).To(Succeed())
		return isvc
	}
	poolOf := func(pool string) *inferencev1alpha1.ModelPool {
		GinkgoHelper()
		p := &inferencev1alpha1.ModelPool{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pool, Namespace: "default"}, p)).To(Succeed())
		return p
	}
	setPhase := func(n, phase string) {
		GinkgoHelper()
		isvc := member(n)
		isvc.Status.Phase = phase
		Expect(k8sClient.Status().Update(ctx, isvc)).To(Succeed())
	}

	// newVoicePool creates a pool whose members are a lone big member and a
	// speech group of stt and tts, all at zero replicas.
	newVoicePool := func(prefix, def string) (pool, big, stt, tts string) {
		GinkgoHelper()
		seq++
		pool = fmt.Sprintf("x2661-%s-%d", prefix, seq)
		big, stt, tts = pool+"-big", pool+"-stt", pool+"-tts"
		for _, n := range []string{big, stt, tts} {
			Expect(k8sClient.Create(ctx, &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					ModelRef: "some-model",
					Replicas: ptr.To(int32(0)),
					Image:    "ghcr.io/ggml-org/llama.cpp:server",
				},
			})).To(Succeed())
			created = append(created, n)
		}
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: pool, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{
				GPU:     1,
				Default: def,
				Members: []inferencev1alpha1.ModelPoolMember{
					{InferenceServiceRef: corev1.LocalObjectReference{Name: big}},
					{InferenceServiceRef: corev1.LocalObjectReference{Name: stt}, Group: "speech"},
					{InferenceServiceRef: corev1.LocalObjectReference{Name: tts}, Group: "speech"},
				},
			},
		})).To(Succeed())
		pools = append(pools, pool)
		return pool, big, stt, tts
	}
	// makeGroupResident warms the speech group as the pool default.
	makeGroupResident := func(pool, stt, tts string) {
		GinkgoHelper()
		reconcileOnce(pool)
		setPhase(stt, PhaseReady)
		setPhase(tts, PhaseReady)
		reconcileOnce(pool)
		Expect(poolOf(pool).Status.ResidentGroup).To(Equal("speech"))
	}

	AfterEach(func() {
		for _, n := range created {
			_ = k8sClient.Delete(ctx, &inferencev1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"}})
		}
		for _, n := range pools {
			_ = k8sClient.Delete(ctx, &inferencev1alpha1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"}})
		}
		pools, created = nil, nil
		busyMu.Lock()
		busy = map[string]bool{}
		busyMu.Unlock()
	})

	It("warms a default group as a whole and reports it resident once every member is Ready", func() {
		pool, big, stt, tts := newVoicePool("warm", "speech")

		reconcileOnce(pool)
		Expect(replicasOf(member(stt))).To(Equal(int32(1)))
		Expect(replicasOf(member(tts))).To(Equal(int32(1)))
		Expect(replicasOf(member(big))).To(Equal(int32(0)))
		p := poolOf(pool)
		Expect(p.Status.PendingGroup).To(Equal("speech"))
		Expect(p.Status.PendingMember).To(BeEmpty(), "a group is never recorded as a member")

		// Half a group is not resident.
		setPhase(stt, PhaseReady)
		reconcileOnce(pool)
		p = poolOf(pool)
		Expect(p.Status.Phase).NotTo(Equal(inferencev1alpha1.ModelPoolPhaseReady))
		Expect(p.Status.ResidentGroup).To(BeEmpty())

		setPhase(tts, PhaseReady)
		reconcileOnce(pool)
		p = poolOf(pool)
		Expect(p.Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseReady))
		Expect(p.Status.ResidentGroup).To(Equal("speech"))
		Expect(p.Status.ResidentMember).To(BeEmpty())
		Expect(p.Status.PendingGroup).To(BeEmpty())
		resident := map[string]bool{}
		for _, ms := range p.Status.Members {
			resident[ms.Name] = ms.Resident
		}
		Expect(resident).To(Equal(map[string]bool{big: false, stt: true, tts: true}))
		slot := apimeta.FindStatusCondition(p.Status.Conditions, inferencev1alpha1.ConditionModelPoolSlotAllocated)
		Expect(slot).NotTo(BeNil())
		Expect(slot.Status).To(Equal(metav1.ConditionTrue))
		Expect(slot.Message).To(ContainSubstring(`Group "speech"`))
	})

	It("does not unload any member of a group while one of them is busy", func() {
		pool, big, stt, tts := newVoicePool("busy", "speech")
		makeGroupResident(pool, stt, tts)

		// A request for big arrives while tts serves one; stt is idle.
		setBusy(tts, true)
		Expect(router.NewKubeMemberController(k8sClient, time.Millisecond).Activate(ctx, "default", big)).To(Succeed())
		reconcileOnce(pool)

		Expect(replicasOf(member(stt))).To(Equal(int32(1)), "the idle member of a busy group must not be unloaded")
		Expect(replicasOf(member(tts))).To(Equal(int32(1)))
		Expect(replicasOf(member(big))).To(Equal(int32(0)), "big is held until the group is gone")
		p := poolOf(pool)
		Expect(p.Status.PendingMember).To(Equal(big))
		deferred := apimeta.FindStatusCondition(p.Status.Conditions, inferencev1alpha1.ConditionModelPoolSwapDeferred)
		Expect(deferred).NotTo(BeNil())
		Expect(deferred.Status).To(Equal(metav1.ConditionTrue))
		Expect(deferred.Reason).To(Equal(inferencev1alpha1.ReasonPodsBusy))

		// The group goes idle: every member is drained together, then big loads.
		setBusy(tts, false)
		reconcileOnce(pool)
		Expect(replicasOf(member(stt))).To(Equal(int32(0)))
		Expect(replicasOf(member(tts))).To(Equal(int32(0)))
		Expect(drainedByPool(member(stt))).To(BeTrue())
		Expect(drainedByPool(member(tts))).To(BeTrue())
		Expect(replicasOf(member(big))).To(Equal(int32(1)))
	})

	It("brings up a whole group when the router activates one member of it", func() {
		pool, big, stt, tts := newVoicePool("activate", "")
		Expect(router.NewKubeMemberController(k8sClient, time.Millisecond).Activate(ctx, "default", big)).To(Succeed())
		reconcileOnce(pool)
		setPhase(big, PhaseReady)
		reconcileOnce(pool)
		Expect(poolOf(pool).Status.ResidentMember).To(Equal(big))

		Expect(router.NewKubeMemberController(k8sClient, time.Millisecond).Activate(ctx, "default", stt)).To(Succeed())
		reconcileOnce(pool)
		Expect(replicasOf(member(big))).To(Equal(int32(0)))
		Expect(poolOf(pool).Status.PendingGroup).To(Equal("speech"))
		Expect(replicasOf(member(stt))).To(Equal(int32(1)))
		Expect(replicasOf(member(tts))).To(Equal(int32(1)), "the rest of the group is scaled up with it")
	})

	It("holds a group named like a member while that member's Pod runs", func() {
		pool, big, stt, tts := newVoicePool("conflict-hold", "")
		Expect(router.NewKubeMemberController(k8sClient, time.Millisecond).Activate(ctx, "default", big)).To(Succeed())
		reconcileOnce(pool)
		setPhase(big, PhaseReady)
		reconcileOnce(pool)
		Expect(poolOf(pool).Status.ResidentMember).To(Equal(big))
		createMemberPod(ctx, big)
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: big + "-pod", Namespace: "default"}},
				client.GracePeriodSeconds(0))
		})

		// The group takes big's name, which makes the pool invalid, and a
		// request for stt arrives. The invalid pool drains nothing, so it must
		// hold the group while big's Pod still holds the GPU.
		p := poolOf(pool)
		p.Spec.Members[1].Group = big
		p.Spec.Members[2].Group = big
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		Expect(router.NewKubeMemberController(k8sClient, time.Millisecond).Activate(ctx, "default", stt)).To(Succeed())
		reconcileOnce(pool)

		Expect(poolOf(pool).Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseDegraded))
		Expect(replicasOf(member(stt))).To(Equal(int32(0)), "the group must not start beside big's Pod")
		Expect(replicasOf(member(tts))).To(Equal(int32(0)))
	})

	It("rejects a group named like a member", func() {
		pool, big, _, _ := newVoicePool("conflict", "")
		p := poolOf(pool)
		p.Spec.Members[1].Group = big
		p.Spec.Members[2].Group = big
		Expect(k8sClient.Update(ctx, p)).To(Succeed())

		reconcileOnce(pool)
		p = poolOf(pool)
		Expect(p.Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseDegraded))
		valid := apimeta.FindStatusCondition(p.Status.Conditions, inferencev1alpha1.ConditionModelPoolMembersValid)
		Expect(valid).NotTo(BeNil())
		Expect(valid.Status).To(Equal(metav1.ConditionFalse))
		Expect(valid.Reason).To(Equal("GroupNameConflict"))
		Expect(valid.Message).To(ContainSubstring(big))
	})
})
