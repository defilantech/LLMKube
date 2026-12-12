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
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// #2533: spec.activeMember forces a chosen member into the pool's shared GPU
// slot. While it names a member the pool resolves, that member owns the slot
// and every other member drains; the force survives restarts because it lives
// in spec, and releases by being cleared or changed. The specs below drive the
// reconciler directly against envtest, reusing the member fixtures from
// modelpool_controller_test.go and the naming/cleanup pattern from
// modelpool_2533_test.go.
var _ = Describe("ModelPool #2533 forced resident member", func() {
	ctx := context.Background()

	var (
		seq             int
		poolName        string
		memberNames     []string
		idleReport      map[string]bool
		rec             *events.FakeRecorder
		lastReconcileOk bool
	)

	BeforeEach(func() {
		seq++
		idleReport = map[string]bool{}
		rec = events.NewFakeRecorder(64)
		poolName = fmt.Sprintf("fs2533-%d", seq)
		memberNames = nil
		lastReconcileOk = false
	})

	AfterEach(func() {
		for _, n := range memberNames {
			isvc := &inferencev1alpha1.InferenceService{}
			if k8sClient.Get(ctx, types.NamespacedName{Name: n, Namespace: "default"}, isvc) == nil {
				Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
			}
		}
		pool := &inferencev1alpha1.ModelPool{}
		if k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: "default"}, pool) == nil {
			Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		}
	})

	member := func(n string) *inferencev1alpha1.InferenceService {
		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: n, Namespace: "default"}, isvc)).To(Succeed())
		return isvc
	}
	pool := func() *inferencev1alpha1.ModelPool {
		p := &inferencev1alpha1.ModelPool{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: "default"}, p)).To(Succeed())
		return p
	}
	createMembers := func(replicas map[string]int32) {
		for n, r := range replicas {
			Expect(k8sClient.Create(ctx, modelPoolMemberFixture(n, r))).To(Succeed())
			memberNames = append(memberNames, n)
		}
	}
	createPool := func(members ...string) {
		refs := make([]inferencev1alpha1.ModelPoolMember, 0, len(members))
		for _, m := range members {
			refs = append(refs, inferencev1alpha1.ModelPoolMember{
				InferenceServiceRef: corev1.LocalObjectReference{Name: m},
			})
		}
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
			Spec:       inferencev1alpha1.ModelPoolSpec{GPU: 1, Members: refs},
		})).To(Succeed())
	}
	reconcileOnce := func() {
		r := &ModelPoolReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Recorder:  rec,
			IdleCheck: func(_ context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error) {
				if idle, ok := idleReport[isvc.Name]; ok {
					return idle, nil
				}
				return true, nil
			},
		}
		_, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: poolName, Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		lastReconcileOk = true
	}
	setActiveMember := func(name string) {
		p := pool()
		p.Spec.ActiveMember = name
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
	}
	drainEvents := func() []string {
		var out []string
		for {
			select {
			case e := <-rec.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}
	forcedSwapEvents := func(events []string) []string {
		var out []string
		for _, e := range events {
			if strings.Contains(e, eventReasonForcedSwap) {
				out = append(out, e)
			}
		}
		return out
	}

	It("forces a member onto the slot and drains every other member", func() {
		a, b, c := poolName+"-a", poolName+"-b", poolName+"-c"
		createMembers(map[string]int32{a: 1, b: 0, c: 0})
		createPool(a, b, c)

		// Establish a as the resident through the ordinary path.
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))
		Expect(pool().Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseReady))

		// The operator forces b into the slot.
		setActiveMember(b)
		reconcileOnce()
		Expect(pool().Status.PendingMember).To(Equal(b), "the forced member becomes the pending owner")
		Expect(replicasOf(member(a))).To(Equal(int32(0)), "the displaced resident is drained")
		Expect(drainedByPool(member(a))).To(BeTrue())
		Expect(replicasOf(member(b))).To(Equal(int32(1)), "the forced member loads")
		Expect(replicasOf(member(c))).To(Equal(int32(0)), "every other member is scaled down")

		// b becomes the resident.
		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b))
		Expect(pool().Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseReady))
		residentFlags := map[string]bool{}
		for _, ms := range pool().Status.Members {
			residentFlags[ms.Name] = ms.Resident
		}
		Expect(residentFlags[b]).To(BeTrue())
		Expect(residentFlags[a]).To(BeFalse())
		Expect(residentFlags[c]).To(BeFalse())
	})

	It("keeps the pinned resident serving when another member is activated", func() {
		a, b, c := poolName+"-a", poolName+"-b", poolName+"-c"
		createMembers(map[string]int32{a: 1, b: 0, c: 0})
		createPool(a, b, c)

		// Establish a as the resident, then pin b: b takes the slot and becomes
		// the resident.
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))
		setActiveMember(b)
		reconcileOnce()
		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b), "the pinned member is the resident")

		// The router activates c while b serves: c's Pod is present, so the
		// co-residence gate would hold a STARTING owner, but b is already the
		// recorded resident and keeps the slot (#2533).
		isvc := member(c)
		isvc.Spec.Replicas = ptr.To(int32(1))
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
		createMemberPodRunning(ctx, c)
		reconcileOnce()

		Expect(replicasOf(member(b))).To(Equal(int32(1)), "the pinned resident keeps serving")
		Expect(pool().Status.ResidentMember).To(Equal(b), "the pin is not churned by another member's activation")
		Expect(replicasOf(member(c))).To(Equal(int32(0)), "the activated member is drained back")
	})

	It("keeps a pinned resident group serving when another member is activated", func() {
		a, s, t := poolName+"-a", poolName+"-s", poolName+"-t"
		createMembers(map[string]int32{a: 1, s: 0, t: 0})
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{GPU: 1, Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: a}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: s}, Group: "pair"},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: t}, Group: "pair"},
			}},
		})).To(Succeed())

		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))

		// Pinning one member of the group brings the whole group in.
		setActiveMember(s)
		reconcileOnce()
		Expect(replicasOf(member(s))).To(Equal(int32(1)))
		Expect(replicasOf(member(t))).To(Equal(int32(1)), "pinning a grouped member loads its whole group")
		setMemberPhase(ctx, s, PhaseReady, 1)
		setMemberPhase(ctx, t, PhaseReady, 1)
		drainEvents()
		reconcileOnce()
		Expect(pool().Status.ResidentGroup).To(Equal("pair"))
		Expect(forcedSwapEvents(drainEvents())).To(HaveLen(1), "the group becoming resident is the forced-swap transition")

		// The router activates a while the group serves: a's Pod is present, so
		// the co-residence gate would hold a STARTING owner, but the group is
		// already the recorded resident and keeps the slot.
		isvc := member(a)
		isvc.Spec.Replicas = ptr.To(int32(1))
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
		createMemberPodRunning(ctx, a)
		reconcileOnce()

		Expect(replicasOf(member(s))).To(Equal(int32(1)), "the pinned group keeps serving")
		Expect(replicasOf(member(t))).To(Equal(int32(1)), "the pinned group keeps serving")
		Expect(pool().Status.ResidentGroup).To(Equal("pair"))
		Expect(replicasOf(member(a))).To(Equal(int32(0)), "the activated member is drained back")
	})

	It("reverts an activation of another member while pinned", func() {
		a, b, c := poolName+"-a", poolName+"-b", poolName+"-c"
		createMembers(map[string]int32{a: 1, b: 0, c: 0})
		createPool(a, b, c)

		// Establish a as the resident, then pin b and let the swap complete.
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		setActiveMember(b)
		reconcileOnce()
		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b))
		drainEvents() // setup events are not the claim

		// A request routed to c activates it; the pool reverts the activation on
		// the next pass while b keeps the slot. Reverting an activation is not a
		// forced-swap transition, so it raises no ForcedSwap event.
		isvc := member(c)
		isvc.Spec.Replicas = ptr.To(int32(1))
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
		reconcileOnce()
		Expect(replicasOf(member(c))).To(Equal(int32(0)), "the activation of a non-forced member is reverted")
		Expect(replicasOf(member(b))).To(Equal(int32(1)), "the pinned resident keeps the slot")
		Expect(pool().Status.ResidentMember).To(Equal(b))
		Expect(forcedSwapEvents(drainEvents())).To(BeEmpty(), "reverting an activation is not a forced-swap transition")
	})

	It("selects the owner of a cold pool ahead of spec.default", func() {
		d, t := poolName+"-d", poolName+"-t"
		createMembers(map[string]int32{d: 0, t: 0})
		p := &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{
				GPU:          1,
				Default:      d,
				ActiveMember: t,
				Members: []inferencev1alpha1.ModelPoolMember{
					{InferenceServiceRef: corev1.LocalObjectReference{Name: d}},
					{InferenceServiceRef: corev1.LocalObjectReference{Name: t}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())

		reconcileOnce()
		Expect(pool().Status.PendingMember).To(Equal(t), "the force outranks spec.default on a cold pool")
		Expect(replicasOf(member(t))).To(Equal(int32(1)))
		Expect(replicasOf(member(d))).To(Equal(int32(0)), "default waits while the force loads")

		setMemberPhase(ctx, t, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(t))
	})

	It("defers the forced swap while the incumbent is busy, then completes it", func() {
		a, b := poolName+"-a", poolName+"-b"
		createMembers(map[string]int32{a: 1, b: 0})
		createPool(a, b)
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))

		// a turns busy: the force defers rather than ripping the GPU away.
		idleReport[a] = false
		setActiveMember(b)
		reconcileOnce()
		Expect(replicasOf(member(a))).To(Equal(int32(1)), "a busy incumbent is not scaled down")
		Expect(pool().Status.PendingMember).To(Equal(b))
		deferred := apimeta.FindStatusCondition(pool().Status.Conditions, inferencev1alpha1.ConditionModelPoolSwapDeferred)
		Expect(deferred).NotTo(BeNil())
		Expect(deferred.Status).To(Equal(metav1.ConditionTrue))
		Expect(deferred.Reason).To(Equal(inferencev1alpha1.ReasonPodsBusy))

		// a goes idle: the deferred swap completes on a later pass.
		idleReport[a] = true
		reconcileOnce()
		Expect(replicasOf(member(a))).To(Equal(int32(0)), "the idle incumbent is drained")
		Expect(drainedByPool(member(a))).To(BeTrue())
		Expect(replicasOf(member(b))).To(Equal(int32(1)), "the forced member loads once the incumbent is idle")
		deferred = apimeta.FindStatusCondition(pool().Status.Conditions, inferencev1alpha1.ConditionModelPoolSwapDeferred)
		Expect(deferred.Status).To(Equal(metav1.ConditionFalse))
	})

	It("completes an in-flight forced swap when the force is cleared", func() {
		a, b := poolName+"-a", poolName+"-b"
		createMembers(map[string]int32{a: 1, b: 0})
		createPool(a, b)
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))

		// Force b while a is busy: the swap defers with b recorded as pending.
		idleReport[a] = false
		setActiveMember(b)
		reconcileOnce()
		Expect(pool().Status.PendingMember).To(Equal(b), "the forced member is the pending owner")

		// Clear the force mid-swap and let a go idle: releasing stops forcing but
		// does not cancel a swap already under way, so the in-flight swap completes
		// and the forced member takes the slot (#2533).
		setActiveMember("")
		idleReport[a] = true
		reconcileOnce()
		Expect(replicasOf(member(a))).To(Equal(int32(0)), "the previous resident drains as the swap completes")
		Expect(replicasOf(member(b))).To(Equal(int32(1)), "the forced member loads")
		Expect(pool().Status.PendingMember).To(Equal(b), "the swap continues toward the forced member")

		// The forced member becomes the reported resident.
		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b), "the forced member becomes the resident")
	})

	It("keeps the current resident when the force is cleared", func() {
		a, b := poolName+"-a", poolName+"-b"
		createMembers(map[string]int32{a: 1, b: 0})
		createPool(a, b)
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		setActiveMember(b)
		reconcileOnce()
		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b))

		// Clearing the force leaves the resident in place; normal selection resumes.
		setActiveMember("")
		reconcileOnce()
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b), "the forced resident is not churned on release")
		Expect(pool().Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseReady))
		Expect(replicasOf(member(b))).To(Equal(int32(1)))
		Expect(replicasOf(member(a))).To(Equal(int32(0)))
	})

	It("holds the forced member while the member list narrows around it", func() {
		a, b, c := poolName+"-a", poolName+"-b", poolName+"-c"
		createMembers(map[string]int32{a: 1, b: 0, c: 0})
		createPool(a, b, c)
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))

		// Pin b, then narrow the member list to the pinned member and its
		// sibling: admission keeps activeMember inside members on every write,
		// so narrowing must leave the pin resolvable; the force survives it.
		// The unresolvable-name fall-through itself (an object written past
		// validation) is pinned by TestResolveSlotOwnerActiveMember below.
		setActiveMember(b)
		p := pool()
		p.Spec.Members = []inferencev1alpha1.ModelPoolMember{
			{InferenceServiceRef: corev1.LocalObjectReference{Name: a}},
			{InferenceServiceRef: corev1.LocalObjectReference{Name: b}},
		}
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcileOnce()
		Expect(lastReconcileOk).To(BeTrue())
		Expect(pool().Status.PendingMember).To(Equal(b), "the force holds through the narrowed member list")
		Expect(replicasOf(member(b))).To(Equal(int32(1)))
		Expect(replicasOf(member(a))).To(Equal(int32(0)), "the displaced resident is drained")

		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(b))
	})

	Context("swap policies under a pin", func() {
		It("suppresses reclaim to the default while pinned", func() {
			d, a := poolName+"-d", poolName+"-a"
			createMembers(map[string]int32{a: 1, d: 0})
			p := &inferencev1alpha1.ModelPool{
				ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
				Spec: inferencev1alpha1.ModelPoolSpec{
					GPU:          1,
					Default:      d,
					SwapPolicy:   inferencev1alpha1.ModelPoolSwapPolicyReclaim,
					ReclaimAfter: &metav1.Duration{Duration: 20 * time.Millisecond},
					Members: []inferencev1alpha1.ModelPoolMember{
						{InferenceServiceRef: corev1.LocalObjectReference{Name: d}},
						{InferenceServiceRef: corev1.LocalObjectReference{Name: a}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())

			// a becomes the resident, then sits idle past reclaimAfter with the
			// slot pinned to a: no reclaim to d fires.
			reconcileOnce()
			setMemberPhase(ctx, a, PhaseReady, 1)
			reconcileOnce()
			Expect(pool().Status.ResidentMember).To(Equal(a))
			setActiveMember(a)
			time.Sleep(50 * time.Millisecond)
			reconcileOnce()
			reconcileOnce()
			Expect(pool().Status.ResidentMember).To(Equal(a), "the pin holds the slot past the reclaim window")
			Expect(pool().Status.ResidentIdleSince).To(BeNil(), "the idle clock resets while pinned")
			Expect(replicasOf(member(a))).To(Equal(int32(1)))

			// Releasing the force restarts the grace: a fresh idle window elapses,
			// then the slot reclaims to default.
			setActiveMember("")
			reconcileOnce() // first pass after release starts the fresh idle clock
			Expect(pool().Status.ResidentMember).To(Equal(a), "release alone does not churn the slot")
			time.Sleep(50 * time.Millisecond)
			reconcileOnce()
			Expect(pool().Status.PendingMember).To(Equal(d), "reclaim resumes once the force is released")
			Expect(replicasOf(member(d))).To(Equal(int32(1)))
			Expect(replicasOf(member(a))).To(Equal(int32(0)))
		})

		It("suppresses release-to-zero while pinned under reclaim-down", func() {
			a := poolName + "-a"
			createMembers(map[string]int32{a: 1})
			p := &inferencev1alpha1.ModelPool{
				ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
				Spec: inferencev1alpha1.ModelPoolSpec{
					GPU:          1,
					SwapPolicy:   inferencev1alpha1.ModelPoolSwapPolicyReclaimDown,
					ReclaimAfter: &metav1.Duration{Duration: 20 * time.Millisecond},
					Members: []inferencev1alpha1.ModelPoolMember{
						{InferenceServiceRef: corev1.LocalObjectReference{Name: a}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())

			reconcileOnce()
			setMemberPhase(ctx, a, PhaseReady, 1)
			reconcileOnce()
			Expect(pool().Status.ResidentMember).To(Equal(a))
			setActiveMember(a)
			// Two idle windows elapse across passes: without the pin the second
			// one would release the slot to zero.
			time.Sleep(50 * time.Millisecond)
			reconcileOnce()
			time.Sleep(50 * time.Millisecond)
			reconcileOnce()
			Expect(pool().Status.ResidentMember).To(Equal(a), "reclaim-down does not release a pinned slot")
			Expect(replicasOf(member(a))).To(Equal(int32(1)))
		})
	})

	It("raises exactly one ForcedSwap event per transition", func() {
		a, b := poolName+"-a", poolName+"-b"
		createMembers(map[string]int32{a: 1, b: 0})
		createPool(a, b)
		reconcileOnce()
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(pool().Status.ResidentMember).To(Equal(a))
		drainEvents() // setup events (an activation reads as an outside scale-up) are not the claim

		// A busy incumbent defers the swap: the SwapDeferred condition reports it,
		// no ForcedSwap event fires yet.
		idleReport[a] = false
		setActiveMember(b)
		reconcileOnce()
		Expect(forcedSwapEvents(drainEvents())).To(BeEmpty(), "a deferred swap raises no ForcedSwap event")

		// The idle pass completes the drain and loads b; the swap is not
		// announced until b is the reported resident.
		idleReport[a] = true
		reconcileOnce()
		Expect(forcedSwapEvents(drainEvents())).To(BeEmpty(), "a still-loading swap raises no ForcedSwap event")

		// The pass where b becomes the reported resident announces the
		// transition exactly once, naming the move.
		setMemberPhase(ctx, b, PhaseReady, 1)
		reconcileOnce()
		evs := forcedSwapEvents(drainEvents())
		Expect(evs).To(HaveLen(1))
		Expect(evs[0]).To(ContainSubstring(b))

		// Steady state raises no further events.
		reconcileOnce()
		Expect(forcedSwapEvents(drainEvents())).To(BeEmpty(), "steady-state passes raise no ForcedSwap event")
	})
})

var _ = Describe("ModelPool #2533 activeMember admission", func() {
	ctx := context.Background()

	It("rejects a member name that is not in spec.members", func() {
		name := "fs2533-admission"
		isvc := modelPoolMemberFixture(name+"-member", 0)
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-member", Namespace: "default"},
			})
		})

		bad := &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{
				Members: []inferencev1alpha1.ModelPoolMember{
					{InferenceServiceRef: corev1.LocalObjectReference{Name: name + "-member"}},
				},
				ActiveMember: "nobody-here",
			},
		}
		Expect(k8sClient.Create(ctx, bad)).To(MatchError(ContainSubstring("activeMember must name one of the pool's members")))

		good := bad.DeepCopy()
		good.Name = name + "-ok"
		good.Spec.ActiveMember = name + "-member"
		good.ResourceVersion = ""
		good.UID = ""
		good.CreationTimestamp = metav1.Time{}
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &inferencev1alpha1.ModelPool{
				ObjectMeta: metav1.ObjectMeta{Name: good.Name, Namespace: "default"},
			})
		})
		Expect(k8sClient.Create(ctx, good)).To(Succeed())

		// An empty ActiveMember means "no force" and is accepted.
		cleared := good.DeepCopy()
		cleared.Name = name + "-cleared"
		cleared.Spec.ActiveMember = ""
		cleared.ResourceVersion = ""
		cleared.UID = ""
		cleared.CreationTimestamp = metav1.Time{}
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &inferencev1alpha1.ModelPool{
				ObjectMeta: metav1.ObjectMeta{Name: cleared.Name, Namespace: "default"},
			})
		})
		Expect(k8sClient.Create(ctx, cleared)).To(Succeed())
	})
})

// ModelPool parity: a pool that never sets spec.activeMember behaves exactly
// as before #2533. This spec uses no new field and runs unchanged on base and
// on the branch (base parity).
var _ = Describe("ModelPool parity: pools without activeMember behave as before", func() {
	ctx := context.Background()
	seq := 0

	It("warms the default on a cold pool, swaps on activation, holds sticky residency, and reclaims after idle", func() {
		seq++
		poolName := fmt.Sprintf("parity2533-%d", seq)
		d, a := poolName+"-d", poolName+"-a"
		members := []string{d, a}
		DeferCleanup(func() {
			for _, n := range members {
				isvc := &inferencev1alpha1.InferenceService{}
				if k8sClient.Get(ctx, types.NamespacedName{Name: n, Namespace: "default"}, isvc) == nil {
					Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
				}
			}
			pool := &inferencev1alpha1.ModelPool{}
			if k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: "default"}, pool) == nil {
				Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
			}
		})

		createMembers := func(replicas map[string]int32) {
			for n, r := range replicas {
				Expect(k8sClient.Create(ctx, modelPoolMemberFixture(n, r))).To(Succeed())
			}
		}
		getPool := func() *inferencev1alpha1.ModelPool {
			p := &inferencev1alpha1.ModelPool{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: "default"}, p)).To(Succeed())
			return p
		}
		reconcileOnce := func() {
			r := &ModelPoolReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Scheme:    k8sClient.Scheme(),
				Recorder:  events.NewFakeRecorder(16),
				IdleCheck: func(context.Context, *inferencev1alpha1.InferenceService) (bool, error) {
					return true, nil
				},
			}
			_, err := r.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: poolName, Namespace: "default"},
			})
			Expect(err).NotTo(HaveOccurred())
		}

		createMembers(map[string]int32{d: 0, a: 0})
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{
				GPU:     1,
				Default: d,
				Members: []inferencev1alpha1.ModelPoolMember{
					{InferenceServiceRef: corev1.LocalObjectReference{Name: d}},
					{InferenceServiceRef: corev1.LocalObjectReference{Name: a}},
				},
			},
		})).To(Succeed())

		// Cold pool: the default warms on its own.
		reconcileOnce()
		Expect(getPool().Status.PendingMember).To(Equal(d))
		Expect(replicasOfMember(ctx, d)).To(Equal(int32(1)))

		// The default becomes resident and sticky keeps it.
		setMemberPhase(ctx, d, PhaseReady, 1)
		reconcileOnce()
		Expect(getPool().Status.ResidentMember).To(Equal(d))
		Expect(getPool().Status.Phase).To(Equal(inferencev1alpha1.ModelPoolPhaseReady))
		reconcileOnce()
		Expect(getPool().Status.ResidentMember).To(Equal(d), "sticky residency is stable across passes")

		// An activation of the other member takes the slot (ordinary request path).
		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: a, Namespace: "default"}, isvc)).To(Succeed())
		isvc.Spec.Replicas = ptr.To(int32(1))
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
		reconcileOnce()
		Expect(getPool().Status.PendingMember).To(Equal(a), "the activated member takes the slot")
		Expect(replicasOfMember(ctx, d)).To(Equal(int32(0)), "the displaced default is drained")
		setMemberPhase(ctx, a, PhaseReady, 1)
		reconcileOnce()
		Expect(getPool().Status.ResidentMember).To(Equal(a))

		// reclaim policy: the idle resident returns the slot to the default.
		p := getPool()
		p.Spec.SwapPolicy = inferencev1alpha1.ModelPoolSwapPolicyReclaim
		p.Spec.ReclaimAfter = &metav1.Duration{Duration: 20 * time.Millisecond}
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcileOnce() // first pass under reclaim starts the idle clock
		time.Sleep(50 * time.Millisecond)
		reconcileOnce() // the window elapsed: the slot reclaims to the default
		Expect(replicasOfMember(ctx, a)).To(Equal(int32(0)), "the idle resident is drained by the reclaim")
		Expect(replicasOfMember(ctx, d)).To(Equal(int32(1)), "the slot returns to the default")
		Expect(getPool().Status.ResidentMember).To(Equal(d))
	})
})

// TestResolveSlotOwnerActiveMember pins the #2533 pin branch of
// resolveSlotOwner at the helper level: a resolvable spec.activeMember takes
// the slot from whatever the normal rules would pick, and an unresolvable or
// empty value falls through to them unchanged. The envtest specs drive the
// same branches through Reconcile; this table also covers the defensive
// unresolvable-name case, which admission normally prevents (the CEL rule
// keeps activeMember inside members on every write).
func TestResolveSlotOwnerActiveMember(t *testing.T) {
	tests := []struct {
		name    string
		active  string
		pool    *inferencev1alpha1.ModelPool
		members map[string]*inferencev1alpha1.InferenceService
		want    string
	}{
		{
			name:    "a resolvable pin takes the slot from the resident",
			active:  "judge",
			pool:    mpoolFor("coder", "", "coder", "coder", "judge"),
			members: membersMap(map[string]int32{"coder": 1, "judge": 0}),
			want:    "judge",
		},
		{
			name:    "a resolvable pin outranks spec.default on a cold pool",
			active:  "judge",
			pool:    mpoolFor("", "", "coder", "coder", "judge"),
			members: membersMap(map[string]int32{"coder": 0, "judge": 0}),
			want:    "judge",
		},
		{
			name:    "an unresolvable pin falls through to the normal rules",
			active:  "ghost",
			pool:    mpoolFor("", "", "coder", "coder", "judge"),
			members: membersMap(map[string]int32{"coder": 0, "judge": 0}),
			want:    "coder",
		},
		{
			name:    "an empty pin leaves selection untouched",
			active:  "",
			pool:    mpoolFor("coder", "", "", "coder", "judge"),
			members: membersMap(map[string]int32{"coder": 1, "judge": 0}),
			want:    "coder",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.pool.Spec.ActiveMember = tc.active
			if got := resolveSlotOwner(tc.pool, tc.members); got != tc.want {
				t.Errorf("resolveSlotOwner() = %q, want %q", got, tc.want)
			}
		})
	}
}
