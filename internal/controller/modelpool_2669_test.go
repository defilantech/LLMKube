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
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/internal/router"
)

// #2669: spec.residentSets says which members and groups can be resident at
// the same time. A request for a member unloads only the residents that share
// no set with it.
var _ = Describe("ModelPool #2669 resident sets", func() {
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
	activate := func(n string) {
		GinkgoHelper()
		Expect(router.NewKubeMemberController(k8sClient, time.Millisecond).Activate(ctx, "default", n)).To(Succeed())
	}
	residentByName := func(pool string) map[string]bool {
		GinkgoHelper()
		resident := map[string]bool{}
		for _, ms := range poolOf(pool).Status.Members {
			resident[ms.Name] = ms.Resident
		}
		return resident
	}

	// slotPool is the pool of the issue: large uses all GPUs and leaves room
	// for the speech group, and large-one-gpu, medium and speech fit together.
	type slotPool struct {
		name, large, largeOne, medium, stt, tts string
	}
	newSlotPool := func(prefix string, mutate func(*inferencev1alpha1.ModelPoolSpec)) slotPool {
		GinkgoHelper()
		seq++
		name := fmt.Sprintf("x2669-%s-%d", prefix, seq)
		sp := slotPool{
			name: name, large: name + "-large", largeOne: name + "-large1",
			medium: name + "-medium", stt: name + "-stt", tts: name + "-tts",
		}
		for _, n := range []string{sp.large, sp.largeOne, sp.medium, sp.stt, sp.tts} {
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
		spec := inferencev1alpha1.ModelPoolSpec{
			GPU:     2,
			Default: sp.large,
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: sp.large}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: sp.largeOne}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: sp.medium}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: sp.stt}, Group: "speech"},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: sp.tts}, Group: "speech"},
			},
			ResidentSets: []inferencev1alpha1.ModelPoolResidentSet{
				{Names: []string{sp.large, "speech"}},
				{Names: []string{sp.largeOne, sp.medium, "speech"}},
			},
		}
		if mutate != nil {
			mutate(&spec)
		}
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       spec,
		})).To(Succeed())
		pools = append(pools, name)
		return sp
	}
	// warmLarge makes the default, large, resident.
	warmLarge := func(sp slotPool) {
		GinkgoHelper()
		reconcileOnce(sp.name)
		setPhase(sp.large, PhaseReady)
		reconcileOnce(sp.name)
		Expect(poolOf(sp.name).Status.ResidentMember).To(Equal(sp.large))
	}
	// loadSpeech activates the speech group and makes it Ready.
	loadSpeech := func(sp slotPool) {
		GinkgoHelper()
		activate(sp.stt)
		reconcileOnce(sp.name)
		setPhase(sp.stt, PhaseReady)
		setPhase(sp.tts, PhaseReady)
		reconcileOnce(sp.name)
		Expect(poolOf(sp.name).Status.ResidentGroup).To(Equal("speech"))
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

	It("keeps the residents that share a set with the requested member and unloads only the rest", func() {
		sp := newSlotPool("keep", nil)
		warmLarge(sp)

		// speech shares a set with large: it loads beside it.
		loadSpeech(sp)
		Expect(replicasOf(member(sp.large))).To(Equal(int32(1)))
		Expect(drainedByPool(member(sp.large))).To(BeFalse(), "large shares a set with speech and must stay")
		p := poolOf(sp.name)
		Expect(p.Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseReady))
		Expect(p.Status.CoResident).To(Equal([]string{sp.large}))
		Expect(residentByName(sp.name)).To(Equal(map[string]bool{
			sp.large: true, sp.largeOne: false, sp.medium: false, sp.stt: true, sp.tts: true,
		}))
		slot := apimeta.FindStatusCondition(p.Status.Conditions, inferencev1alpha1.ConditionModelPoolSlotAllocated)
		Expect(slot).NotTo(BeNil())
		Expect(slot.Message).To(ContainSubstring(sp.large))
		Expect(testutil.ToFloat64(llmkubemetrics.ModelPoolResident.WithLabelValues("default", sp.name, sp.large))).
			To(Equal(1.0), "a member kept beside the owner reports resident")

		// medium shares a set with speech but not with large: large leaves,
		// speech stays.
		activate(sp.medium)
		reconcileOnce(sp.name)
		Expect(replicasOf(member(sp.large))).To(Equal(int32(0)))
		Expect(drainedByPool(member(sp.large))).To(BeTrue())
		Expect(replicasOf(member(sp.stt))).To(Equal(int32(1)))
		Expect(replicasOf(member(sp.tts))).To(Equal(int32(1)))
		Expect(drainedByPool(member(sp.stt))).To(BeFalse())
		Expect(replicasOf(member(sp.medium))).To(Equal(int32(1)))
		setPhase(sp.large, "Stopped")
		setPhase(sp.medium, PhaseReady)
		reconcileOnce(sp.name)
		p = poolOf(sp.name)
		Expect(p.Status.ResidentMember).To(Equal(sp.medium))
		Expect(p.Status.CoResident).To(Equal([]string{"speech"}))
		Expect(residentByName(sp.name)).To(Equal(map[string]bool{
			sp.large: false, sp.largeOne: false, sp.medium: true, sp.stt: true, sp.tts: true,
		}))
	})

	It("prefers the set that does not unload a busy resident", func() {
		var a, b, t string
		sp := newSlotPool("busy", func(spec *inferencev1alpha1.ModelPoolSpec) {
			// Reuse the members as a, b and t: a and b fit together, and t
			// fits beside either one of them.
			a, b, t = spec.Members[0].InferenceServiceRef.Name, spec.Members[1].InferenceServiceRef.Name,
				spec.Members[2].InferenceServiceRef.Name
			spec.Default = a
			spec.ResidentSets = []inferencev1alpha1.ModelPoolResidentSet{
				{Names: []string{a, b}}, {Names: []string{t, a}}, {Names: []string{t, b}},
			}
		})
		warmLarge(sp)
		activate(b)
		reconcileOnce(sp.name)
		setPhase(b, PhaseReady)
		reconcileOnce(sp.name)
		Expect(poolOf(sp.name).Status.CoResident).To(Equal([]string{a}))

		// The first set that names t keeps a and unloads b, which is busy; the
		// second keeps b and unloads the idle a.
		setBusy(b, true)
		activate(t)
		reconcileOnce(sp.name)
		Expect(replicasOf(member(a))).To(Equal(int32(0)), "the idle resident leaves")
		Expect(drainedByPool(member(b))).To(BeFalse(), "the busy resident stays")
		Expect(replicasOf(member(b))).To(Equal(int32(1)))
		Expect(replicasOf(member(t))).To(Equal(int32(1)))
		deferred := apimeta.FindStatusCondition(poolOf(sp.name).Status.Conditions, inferencev1alpha1.ConditionModelPoolSwapDeferred)
		Expect(deferred).NotTo(BeNil())
		Expect(deferred.Status).To(Equal(metav1.ConditionFalse))
	})

	It("keeps recording a resident whose drain is deferred, so it does not displace the requested member", func() {
		sp := newSlotPool("defer", nil)
		warmLarge(sp)
		loadSpeech(sp)

		// medium unloads large, which is busy: the swap waits.
		setBusy(sp.large, true)
		activate(sp.medium)
		reconcileOnce(sp.name)
		p := poolOf(sp.name)
		Expect(p.Status.PendingMember).To(Equal(sp.medium))
		Expect(p.Status.CoResident).To(ContainElement(sp.large))
		Expect(replicasOf(member(sp.large))).To(Equal(int32(1)))

		// large, still scaled up and still busy, is the resident being waited
		// for, not a fresh request for the slot.
		reconcileOnce(sp.name)
		p = poolOf(sp.name)
		Expect(p.Status.PendingMember).To(Equal(sp.medium), "the requested member must stay the owner")
		Expect(p.Status.ResidentMember).To(BeEmpty(), "large must not take the slot")
		Expect(drainedByPool(member(sp.large))).To(BeFalse())

		setBusy(sp.large, false)
		reconcileOnce(sp.name)
		Expect(drainedByPool(member(sp.large))).To(BeTrue())
		Expect(replicasOf(member(sp.medium))).To(Equal(int32(1)))
		Expect(replicasOf(member(sp.stt))).To(Equal(int32(1)))
	})

	It("under reclaim times only the residents that cannot stay beside the default", func() {
		sp := newSlotPool("reclaim", func(spec *inferencev1alpha1.ModelPoolSpec) {
			spec.SwapPolicy = inferencev1alpha1.ModelPoolSwapPolicyReclaim
			spec.ReclaimAfter = &metav1.Duration{Duration: time.Millisecond}
		})
		warmLarge(sp)

		// medium unloads large; speech then loads beside medium, the set that
		// unloads nothing.
		activate(sp.medium)
		reconcileOnce(sp.name)
		setPhase(sp.large, "Stopped")
		setPhase(sp.medium, PhaseReady)
		reconcileOnce(sp.name)
		loadSpeech(sp)
		Expect(poolOf(sp.name).Status.CoResident).To(Equal([]string{sp.medium}))
		Expect(replicasOf(member(sp.large))).To(Equal(int32(0)))

		// The owner, speech, is idle, but medium, which cannot stay beside
		// large, serves a request: the slot is not reclaimed.
		setBusy(sp.medium, true)
		for range 3 {
			reconcileOnce(sp.name)
			time.Sleep(5 * time.Millisecond)
		}
		p := poolOf(sp.name)
		Expect(p.Status.PendingMember).To(BeEmpty())
		Expect(p.Status.ResidentIdleSince).To(BeNil())
		Expect(replicasOf(member(sp.large))).To(Equal(int32(0)))

		// medium goes idle while speech, which stays beside large, is busy:
		// the slot is reclaimed, and speech is kept.
		setBusy(sp.medium, false)
		setBusy(sp.stt, true)
		reconcileOnce(sp.name)
		time.Sleep(5 * time.Millisecond)
		reconcileOnce(sp.name)
		Expect(drainedByPool(member(sp.medium))).To(BeTrue())
		Expect(replicasOf(member(sp.large))).To(Equal(int32(1)))
		Expect(drainedByPool(member(sp.stt))).To(BeFalse())
		Expect(replicasOf(member(sp.stt))).To(Equal(int32(1)))
	})

	It("keeps only the member activeMember pins", func() {
		sp := newSlotPool("active", nil)
		warmLarge(sp)
		loadSpeech(sp)

		p := poolOf(sp.name)
		p.Spec.ActiveMember = sp.medium
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcileOnce(sp.name)
		Expect(drainedByPool(member(sp.stt))).To(BeTrue(), "the sets do not apply while activeMember is set")
		Expect(drainedByPool(member(sp.large))).To(BeTrue())
		Expect(replicasOf(member(sp.medium))).To(Equal(int32(1)))
	})

	It("does not unload a running owner when the pool turns invalid while a unit is resident beside it", func() {
		sp := newSlotPool("invalid-hold", nil)
		warmLarge(sp)
		loadSpeech(sp)
		createMemberPod(ctx, sp.large)
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sp.large + "-pod", Namespace: "default"}},
				client.GracePeriodSeconds(0))
		})

		p := poolOf(sp.name)
		p.Spec.ResidentSets = append(p.Spec.ResidentSets,
			inferencev1alpha1.ModelPoolResidentSet{Names: []string{sp.name + "-typo"}})
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcileOnce(sp.name)

		Expect(poolOf(sp.name).Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseDegraded))
		Expect(replicasOf(member(sp.stt))).To(Equal(int32(1)), "large's Pod is not an incumbent the owner waits for")
		Expect(replicasOf(member(sp.tts))).To(Equal(int32(1)))
		Expect(replicasOf(member(sp.large))).To(Equal(int32(1)))
	})

	It("under reclaim-down releases the slot only once every resident is idle", func() {
		sp := newSlotPool("release", func(spec *inferencev1alpha1.ModelPoolSpec) {
			spec.Default = ""
			spec.SwapPolicy = inferencev1alpha1.ModelPoolSwapPolicyReclaimDown
			spec.ReclaimAfter = &metav1.Duration{Duration: time.Millisecond}
		})
		activate(sp.large)
		reconcileOnce(sp.name)
		setPhase(sp.large, PhaseReady)
		reconcileOnce(sp.name)
		loadSpeech(sp)
		Expect(poolOf(sp.name).Status.CoResident).To(Equal([]string{sp.large}))

		// The owner, speech, is idle; large, beside it, serves a request.
		setBusy(sp.large, true)
		for range 3 {
			reconcileOnce(sp.name)
			time.Sleep(5 * time.Millisecond)
		}
		Expect(replicasOf(member(sp.stt))).To(Equal(int32(1)), "the slot is not released while a resident is busy")
		Expect(replicasOf(member(sp.large))).To(Equal(int32(1)))

		setBusy(sp.large, false)
		reconcileOnce(sp.name)
		time.Sleep(5 * time.Millisecond)
		reconcileOnce(sp.name)
		Expect(replicasOf(member(sp.stt))).To(Equal(int32(0)))
		Expect(replicasOf(member(sp.tts))).To(Equal(int32(0)))
		Expect(replicasOf(member(sp.large))).To(Equal(int32(0)))
	})

	It("does not report a GitOps sync of a unit resident beside the owner as an outside scale-up", func() {
		sp := newSlotPool("gitops", nil)
		warmLarge(sp)
		loadSpeech(sp)

		u := &unstructured.Unstructured{}
		u.SetAPIVersion(inferencev1alpha1.GroupVersion.String())
		u.SetKind("InferenceService")
		u.SetName(sp.large)
		u.SetNamespace("default")
		Expect(unstructured.SetNestedField(u.Object, int64(1), "spec", "replicas")).To(Succeed())
		Expect(k8sClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(u),
			client.FieldOwner("kustomize-controller"), client.ForceOwnership)).To(Succeed())
		reconcileOnce(sp.name)

		p := poolOf(sp.name)
		Expect(p.Status.ExternalScale).To(BeNil())
		Expect(apimeta.IsStatusConditionTrue(p.Status.Conditions,
			inferencev1alpha1.ConditionModelPoolExternallyScaled)).To(BeFalse())
		Expect(p.Status.ResidentGroup).To(Equal("speech"))
		Expect(p.Status.CoResident).To(Equal([]string{sp.large}))
	})

	DescribeTable("rejects a set that names no unit",
		func(name func(sp slotPool) string) {
			sp := newSlotPool("invalid", nil)
			bad := name(sp)
			p := poolOf(sp.name)
			p.Spec.ResidentSets = append(p.Spec.ResidentSets, inferencev1alpha1.ModelPoolResidentSet{Names: []string{bad}})
			Expect(k8sClient.Update(ctx, p)).To(Succeed())

			reconcileOnce(sp.name)
			p = poolOf(sp.name)
			Expect(p.Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseDegraded))
			valid := apimeta.FindStatusCondition(p.Status.Conditions, inferencev1alpha1.ConditionModelPoolMembersValid)
			Expect(valid).NotTo(BeNil())
			Expect(valid.Status).To(Equal(metav1.ConditionFalse))
			Expect(valid.Reason).To(Equal("InvalidResidentSet"))
			Expect(valid.Message).To(ContainSubstring(bad))
		},
		Entry("a member of a group", func(sp slotPool) string { return sp.stt }),
		Entry("an unknown name", func(sp slotPool) string { return sp.name + "-nope" }),
	)
})
