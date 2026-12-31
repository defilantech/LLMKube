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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// TestMemberPodCacheClaims covers which claim each rank mounts. The rows that
// name a claim, or run in shared mode, are the behavior groups had before the
// operator provided claims, and must not change under them.
func TestMemberPodCacheClaims(t *testing.T) {
	tests := []struct {
		name         string
		mode         string
		source       string
		serviceClaim string
		memberClaims [2]string
		want         [2]string
	}{
		{name: "perService gives every member its own claim", mode: ModelCacheModePerService,
			want: [2]string{"ring-mn-0-model-cache", "ring-mn-1-model-cache"}},
		{name: "a member's claimName overrides the operator's claim", mode: ModelCacheModePerService,
			memberClaims: [2]string{"", "mine"}, want: [2]string{"ring-mn-0-model-cache", "mine"}},
		{name: "a service claimName serves every member", mode: ModelCacheModePerService,
			serviceClaim: "rwx", want: [2]string{"rwx", "rwx"}},
		{name: "shared mode keeps the shared claim", mode: ModelCacheModeShared,
			want: [2]string{ModelCachePVCName, ModelCachePVCName}},
		{name: "a pvc:// source is not replaced", mode: ModelCacheModePerService, source: "pvc://staged/model",
			want: [2]string{"staged", "staged"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isvc, model := multiNodeFixture()
			isvc.Spec.ModelCache = nil
			if tt.serviceClaim != "" {
				isvc.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: tt.serviceClaim}
			}
			for i, claim := range tt.memberClaims {
				isvc.Spec.MultiNode.Members[i].ModelCache = nil
				if claim != "" {
					isvc.Spec.MultiNode.Members[i].ModelCache = &inferencev1alpha1.MultiNodeMemberCache{ClaimName: claim}
				}
			}
			if tt.source != "" {
				model.Spec.Source = tt.source
			}
			r := &InferenceServiceReconciler{ModelCachePath: "/models", ModelCacheMode: tt.mode}
			pods, _, err := r.memberPodsFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, "", "")
			if err != nil {
				t.Fatalf("constructMemberPods: %v", err)
			}
			for rank, pod := range pods {
				if got := pvcClaim(pod); got != tt.want[rank] {
					t.Errorf("rank %d mounts %q, want %q", rank, got, tt.want[rank])
				}
			}
		})
	}
}

var _ = Describe("multiNode member cache claims (#1752)", func() {
	const (
		modelName = "mnc-model"
		isvcName  = "mnc"
		claim0    = "mnc-mn-0-model-cache"
		claim1    = "mnc-mn-1-model-cache"
	)
	var (
		ctx    context.Context
		ns     string
		isvcs  *InferenceServiceReconciler
		models *ModelReconciler
		key    types.NamespacedName
	)

	reconcileService := func() reconcile.Result {
		res, err := isvcs.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	reconcileModel := func() {
		_, err := models.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: modelName, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
	}
	service := func() *inferencev1alpha1.InferenceService {
		got := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	updateService := func(mutate func(*inferencev1alpha1.InferenceService)) {
		got := service()
		mutate(got)
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
	}
	model := func() *inferencev1alpha1.Model {
		got := &inferencev1alpha1.Model{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: modelName, Namespace: ns}, got)).To(Succeed())
		return got
	}
	pvc := func(name string) *corev1.PersistentVolumeClaim {
		got := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, got)).To(Succeed())
		return got
	}
	pods := func(label string) map[string]corev1.Pod {
		var list corev1.PodList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(ns), client.MatchingLabels{label: isvcName})).To(Succeed())
		out := map[string]corev1.Pod{}
		for _, p := range list.Items {
			if p.DeletionTimestamp == nil {
				out[p.Name] = p
			}
		}
		return out
	}
	members := func() map[string]corev1.Pod { return pods(LabelMultiNodeGroup) }
	binders := func() map[string]corev1.Pod { return pods(labelMemberClaimBinder) }
	// bind plays the PV controller, which envtest does not run.
	bind := func(name string) {
		p := pvc(name)
		p.Status.Phase = corev1.ClaimBound
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
	}
	// deleteClaim plays a user deleting a claim no pod uses.
	deleteClaim := func(name string) { removeCachePVC(ctx, ns, name) }
	pinnedNode := func(spec *corev1.PodSpec) string {
		Expect(spec.Affinity).NotTo(BeNil())
		terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		Expect(terms).To(HaveLen(1))
		Expect(terms[0].MatchFields).To(HaveLen(1))
		Expect(terms[0].MatchFields[0].Key).To(Equal("metadata.name"))
		return terms[0].MatchFields[0].Values[0]
	}
	jobs := func() map[string]batchv1.Job {
		var list batchv1.JobList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(ns))).To(Succeed())
		out := map[string]batchv1.Job{}
		for _, j := range list.Items {
			if j.DeletionTimestamp == nil {
				out[cacheClaimOf(&j.Spec.Template.Spec)] = j
			}
		}
		return out
	}
	completeJob := func(claim string) {
		job, ok := jobs()[claim]
		Expect(ok).To(BeTrue(), "no prefetch job stages %s", claim)
		markJobComplete(ctx, types.NamespacedName{Name: job.Name, Namespace: ns})
	}

	BeforeEach(func() {
		ctx = context.Background()
		nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "mn-cache-"}}
		Expect(k8sClient.Create(ctx, nsObj)).To(Succeed())
		ns = nsObj.Name
		key = types.NamespacedName{Name: isvcName, Namespace: ns}
		pc := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "llmkube-normal"}, Value: 1000}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, pc))).To(Succeed())

		isvcs = &InferenceServiceReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			ModelCachePath: "/models", ModelCacheMode: ModelCacheModePerService, ModelCacheSize: "10Gi",
		}
		models = &ModelReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			ModelCachePath: "/models", ModelCacheMode: ModelCacheModePerService, ModelCacheSize: "10Gi",
		}

		m := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: ns},
			Spec: inferencev1alpha1.ModelSpec{
				Source: "https://example.com/models/ring.gguf",
				// A placement that names no member node: the pin must win.
				PrefetchNodeSelector: map[string]string{"pool": "download"},
				Hardware:             &inferencev1alpha1.HardwareSpec{Accelerator: "cuda", GPU: &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1, Vendor: "nvidia"}},
			},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		seedPrefetchCacheKey(m)
		m.Status.Phase = PhaseReady
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

		Expect(k8sClient.Create(ctx, &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: isvcName, Namespace: ns},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				Runtime: "vllm", ModelRef: modelName,
				Resources:  &inferencev1alpha1.InferenceResourceRequirements{GPU: 1},
				ModelCache: &inferencev1alpha1.ModelCacheSpec{Size: "20Gi", StorageClassName: "fast"},
				MultiNode: &inferencev1alpha1.MultiNodeSpec{Members: []inferencev1alpha1.MultiNodeMember{
					{Node: "node-a", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "10.0.0.1"}},
					{Node: "node-b"},
				}},
			},
		})).To(Succeed())
	})

	// Load-bearing: federation_edge_controller.go lists Models and
	// InferenceServices across all namespaces of the shared envtest API server,
	// and its spec asserts absolute counts.
	AfterEach(func() {
		Expect(k8sClient.DeleteAllOf(ctx, &inferencev1alpha1.InferenceService{}, client.InNamespace(ns))).To(Succeed())
		Expect(k8sClient.DeleteAllOf(ctx, &inferencev1alpha1.Model{}, client.InNamespace(ns))).To(Succeed())
		var services inferencev1alpha1.InferenceServiceList
		Expect(k8sClient.List(ctx, &services, client.InNamespace(ns))).To(Succeed())
		Expect(services.Items).To(BeEmpty())
		var left inferencev1alpha1.ModelList
		Expect(k8sClient.List(ctx, &left, client.InNamespace(ns))).To(Succeed())
		Expect(left.Items).To(BeEmpty())
	})

	It("creates a claim per member, binds each on its node, then starts the group", func() {
		res := reconcileService()

		for name, node := range map[string]string{claim0: "node-a", claim1: "node-b"} {
			p := pvc(name)
			Expect(metav1.IsControlledBy(p, service())).To(BeTrue(), "%s is garbage-collected with the service", name)
			Expect(p.Spec.Resources.Requests.Storage().String()).To(Equal("20Gi"))
			Expect(*p.Spec.StorageClassName).To(Equal("fast"))
			Expect(p.Spec.AccessModes).To(ConsistOf(corev1.ReadWriteOnce))
			Expect(p.Annotations).To(HaveKeyWithValue(annotationMemberClaimNode, node))
		}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: isvcName + "-model-cache", Namespace: ns}, &corev1.PersistentVolumeClaim{})
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).To(HaveOccurred(), "no member mounts the service claim, so it must not be provisioned")

		// Members set spec.nodeName, so nothing would ever bind their claims.
		Expect(members()).To(BeEmpty(), "no member may hold a GPU while its claim is unbound")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "claims are not watched")
		got := binders()
		Expect(got).To(HaveLen(2))
		for name, want := range map[string][2]string{"mnc-mn-0-bind": {claim0, "node-a"}, "mnc-mn-1-bind": {claim1, "node-b"}} {
			b := got[name]
			Expect(podMountsClaim(&b.Spec, want[0])).To(BeTrue())
			Expect(b.Spec.NodeName).To(BeEmpty(), "a binder must go through the scheduler")
			Expect(pinnedNode(&b.Spec)).To(Equal(want[1]))
			Expect(b.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
		}
		cond := meta.FindStatusCondition(service().Status.Conditions, ConditionMultiNodeGroupReady)
		Expect(cond.Reason).To(Equal(multiNodeReasonBindingClaims))
		Expect(cond.Message).To(ContainSubstring(claim1))

		bind(claim0)
		reconcileService()
		Expect(members()).To(BeEmpty(), "the group starts whole")

		bind(claim1)
		reconcileService()
		Expect(binders()).To(BeEmpty())
		group := members()
		Expect(group).To(HaveLen(2))
		for name, claim := range map[string]string{"mnc-mn-0": claim0, "mnc-mn-1": claim1} {
			p := group[name]
			Expect(cacheClaimOf(&p.Spec)).To(Equal(claim))
			Expect(initContainerNames(&p.Spec)).To(ContainElement("model-downloader"), "%s stages its own weights", name)
		}
	})

	It("does not start members on a claim that is being deleted", func() {
		reconcileService()
		bind(claim0)
		bind(claim1)
		// The pvc-protection finalizer keeps the claim, still Bound, as it does
		// while a pod uses it.
		Expect(k8sClient.Delete(ctx, pvc(claim1))).To(Succeed())
		Expect(pvc(claim1).DeletionTimestamp).NotTo(BeNil())

		reconcileService()
		Expect(members()).To(BeEmpty(), "a member on this claim would block its deletion for good")
		cond := meta.FindStatusCondition(service().Status.Conditions, ConditionMultiNodeGroupReady)
		Expect(cond.Message).To(And(ContainSubstring(claim1), ContainSubstring("being deleted")))
	})

	It("maps a member claim, and no other claim, to the Model staged into it", func() {
		reconcileService()
		Expect(models.findModelForMemberClaim(ctx, pvc(claim1))).To(Equal([]reconcile.Request{
			{NamespacedName: types.NamespacedName{Name: modelName, Namespace: ns}}}))
		createCachePVC(ctx, ns, "user-claim")
		Expect(models.findModelForMemberClaim(ctx, pvc("user-claim"))).To(BeEmpty())
	})

	It("keeps a member Job's node pin when another service names the same claim", func() {
		updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.ModelCache.Prefetch = true })
		m := model()
		borrower := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "zz-borrower", Namespace: ns},
			Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: modelName,
				ModelCache: &inferencev1alpha1.ModelCacheSpec{ClaimName: claim1, Prefetch: true}},
		}
		Expect(k8sClient.Create(ctx, borrower)).To(Succeed())
		services, err := models.referencingServices(ctx, m)
		Expect(err).NotTo(HaveOccurred())
		targets, _ := models.prefetchTargets(m, services, nil, "")
		nodes := map[string]string{}
		for _, t := range targets {
			nodes[t.claim] = t.node
		}
		Expect(nodes).To(Equal(map[string]string{claim0: "node-a", claim1: "node-b"}))
	})

	It("reports why a binder cannot be scheduled, and removes binders on suspend", func() {
		reconcileService()
		b := binders()["mnc-mn-1-bind"]
		b.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available"}}
		Expect(k8sClient.Status().Update(ctx, &b)).To(Succeed())

		reconcileService()
		cond := meta.FindStatusCondition(service().Status.Conditions, ConditionMultiNodeGroupReady)
		Expect(cond.Message).To(ContainSubstring("0/3 nodes are available"))

		updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.Suspend = true })
		reconcileService()
		Expect(binders()).To(BeEmpty())
	})

	It("refuses to move a rank off its claim's node until the claim is deleted", func() {
		reconcileService()
		updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.MultiNode.Members[1].Node = "node-c" })
		res := reconcileService()
		got := service()
		Expect(got.Status.Phase).To(Equal(PhaseFailed))
		Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionDegraded).Message).To(And(
			ContainSubstring(claim1), ContainSubstring(`"node-b"`), ContainSubstring(`"node-c"`)))
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "deleting the claim sends the service no event")
		Expect(pvc(claim1).DeletionTimestamp).To(BeNil(), "the operator must not delete the weights")

		// The remedy the message names has to work: suspending is not refused.
		updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.Suspend = true })
		reconcileService()
		Expect(service().Status.Phase).To(Equal(PhaseSuspended))
		deleteClaim(claim1)
		updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.Suspend = false })
		reconcileService()
		Expect(pvc(claim1).Annotations).To(HaveKeyWithValue(annotationMemberClaimNode, "node-c"))
		b := binders()["mnc-mn-1-bind"]
		Expect(pinnedNode(&b.Spec)).To(Equal("node-c"))
	})

	It("refuses a member claim that another service controls", func() {
		// <isvc>-model-cache of a service named mnc-mn-0 is this group's rank 0 claim.
		other := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "mnc-mn-0", Namespace: ns},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: modelName},
		}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		Expect(isvcs.ensureModelCachePVC(ctx, other, resolveEffectiveModelCache(other, nil))).To(Succeed())

		reconcileService()
		got := service()
		Expect(got.Status.Phase).To(Equal(PhaseFailed))
		Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionDegraded).Message).To(ContainSubstring(`belongs to InferenceService "mnc-mn-0"`))
		Expect(members()).To(BeEmpty())

		// A claim on its way out is a wait, not a naming conflict: a service
		// deleted and created again meets its own old claim here.
		Expect(k8sClient.Delete(ctx, pvc(claim0))).To(Succeed())
		reconcileService()
		Expect(meta.FindStatusCondition(service().Status.Conditions, ConditionDegraded).Message).To(ContainSubstring("still being deleted"))
	})

	Context("with modelCache.prefetch", func() {
		BeforeEach(func() {
			updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.ModelCache.Prefetch = true })
			reconcileService()
			reconcileModel()
		})
		AfterEach(func() { collectPrefetchJobs(ctx, ns) })

		It("stages every member with a Job on its node and holds the group for all of them", func() {
			staging := jobs()
			Expect(staging).To(HaveLen(2))
			for claim, node := range map[string]string{claim0: "node-a", claim1: "node-b"} {
				job := staging[claim]
				Expect(pinnedNode(&job.Spec.Template.Spec)).To(Equal(node))
				Expect(job.Spec.Template.Spec.NodeSelector).To(BeEmpty(), "the Model's own placement would keep the Job off the member")
			}
			Expect(binders()).To(BeEmpty(), "the Job is what binds the claim")

			completeJob(claim0)
			reconcileModel()
			reconcileService()
			Expect(members()).To(BeEmpty(), "rank 1 is not staged yet")
			cond := meta.FindStatusCondition(service().Status.Conditions, ConditionModelPrefetched)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Message).To(ContainSubstring(claim1))

			completeJob(claim1)
			reconcileModel()
			bind(claim0)
			bind(claim1)
			reconcileService()
			group := members()
			Expect(group).To(HaveLen(2))
			for _, p := range group {
				Expect(initContainerNames(&p.Spec)).To(Equal([]string{"model-verify"}))
			}
		})

		It("reports a failed member claim ahead of one still staging", func() {
			job := jobs()[claim1]
			markJobFailed(ctx, types.NamespacedName{Name: job.Name, Namespace: ns})
			reconcileModel()
			reconcileService()
			got := service()
			Expect(got.Status.Phase).To(Equal(PhaseFailed))
			Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionModelPrefetched).Message).To(ContainSubstring(claim1))
		})

		It("stages a claim again when it was recreated empty on another node", func() {
			completeJob(claim0)
			completeJob(claim1)
			reconcileModel()
			Expect(findPrefetchStatus(model(), claim1).Phase).To(Equal(inferencev1alpha1.PrefetchPhaseSucceeded))
			old := jobs()[claim1]

			deleteClaim(claim1)
			time.Sleep(1100 * time.Millisecond) // creation timestamps have one-second resolution
			updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.MultiNode.Members[1].Node = "node-c" })
			reconcileService()
			reconcileModel()
			Expect(findPrefetchStatus(model(), claim1).Phase).NotTo(Equal(inferencev1alpha1.PrefetchPhaseSucceeded),
				"an empty claim must not pass as staged")
			finishJobDeletion(ctx, types.NamespacedName{Name: old.Name, Namespace: ns})
			reconcileModel()

			job, ok := jobs()[claim1]
			Expect(ok).To(BeTrue())
			Expect(job.UID).NotTo(Equal(old.UID))
			Expect(pinnedNode(&job.Spec.Template.Spec)).To(Equal("node-c"))
			Expect(findPrefetchStatus(model(), claim0).Phase).To(Equal(inferencev1alpha1.PrefetchPhaseSucceeded), "rank 0 did not move")
		})

		It("starts no Job on the old claim of a rank that moved, until that claim is replaced", func() {
			old := jobs()[claim1] // still downloading on node-b
			updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.MultiNode.Members[1].Node = "node-c" })
			reconcileModel()
			finishJobDeletion(ctx, types.NamespacedName{Name: old.Name, Namespace: ns})
			reconcileModel()
			reconcileModel()
			Expect(jobs()).NotTo(HaveKey(claim1), "a Job here would hold the claim the user has to delete")
			Expect(jobs()).To(HaveKey(claim0), "rank 0 did not move")
			entry := findPrefetchStatus(model(), claim1)
			Expect(entry.Phase).To(Equal(inferencev1alpha1.PrefetchPhasePending))
			Expect(entry.Message).To(And(ContainSubstring(`"node-b"`), ContainSubstring(`"node-c"`)))

			// The documented remedy, with the claim deleted before the resume.
			updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.Suspend = true })
			reconcileService()
			reconcileModel()
			Expect(jobs()).NotTo(HaveKey(claim1))
			deleteClaim(claim1)
			updateService(func(s *inferencev1alpha1.InferenceService) { s.Spec.Suspend = false })
			reconcileService()
			reconcileModel()
			job, ok := jobs()[claim1]
			Expect(ok).To(BeTrue())
			Expect(pinnedNode(&job.Spec.Template.Spec)).To(Equal("node-c"))
		})

		It("gets its unfinished Job off a claim that is being deleted, and starts no other", func() {
			completeJob(claim0)
			reconcileModel()
			// pvc-protection keeps a claim while a scheduled pod mounts it.
			Expect(k8sClient.Delete(ctx, pvc(claim0))).To(Succeed())
			Expect(k8sClient.Delete(ctx, pvc(claim1))).To(Succeed())
			Expect(pvc(claim1).DeletionTimestamp).NotTo(BeNil())
			running := jobs()[claim1]
			reconcileModel()
			finishJobDeletion(ctx, types.NamespacedName{Name: running.Name, Namespace: ns})
			reconcileModel()
			Expect(jobs()).NotTo(HaveKey(claim1), "the claim could never finish deleting")
			entry := findPrefetchStatus(model(), claim1)
			Expect(entry.Phase).To(Equal(inferencev1alpha1.PrefetchPhasePending))
			Expect(entry.Message).To(ContainSubstring("being deleted"))
			Expect(jobs()).To(HaveKey(claim0), "a finished Job holds nothing")

			removeCachePVC(ctx, ns, claim1) // pvc-protection lets go
			reconcileService()
			reconcileModel()
			Expect(jobs()).To(HaveKey(claim1))
		})

		It("does not take an expired Job's record for a recreated claim", func() {
			completeJob(claim0)
			completeJob(claim1)
			reconcileModel()
			collectPrefetchJobs(ctx, ns) // the Jobs' TTL
			deleteClaim(claim1)
			time.Sleep(1100 * time.Millisecond)
			reconcileService()
			reconcileModel()

			job, ok := jobs()[claim1]
			Expect(ok).To(BeTrue())
			Expect(job.Annotations).NotTo(HaveKey(annotationPrefetchReverify))
			Expect(findPrefetchStatus(model(), claim1).Phase).To(Equal(inferencev1alpha1.PrefetchPhaseRunning))
		})
	})

	It("starts no prefetch Job on a user's claim that is being deleted", func() {
		createCachePVC(ctx, ns, "user-claim")
		updateService(func(s *inferencev1alpha1.InferenceService) {
			s.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: "user-claim", Prefetch: true}
		})
		Expect(k8sClient.Delete(ctx, pvc("user-claim"))).To(Succeed())
		Expect(pvc("user-claim").DeletionTimestamp).NotTo(BeNil())
		reconcileModel()
		Expect(jobs()).To(BeEmpty())
		Expect(findPrefetchStatus(model(), "user-claim").Message).To(ContainSubstring("being deleted"))
	})

	It("names every member claim a prefetched Model was not staged into", func() {
		m := model()
		m.Spec.Prefetch = true
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		reconcileService()
		reconcileModel()
		cond := meta.FindStatusCondition(model().Status.Conditions, ConditionPrefetchTargetMismatch)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(And(ContainSubstring(claim0), ContainSubstring(claim1)))
		collectPrefetchJobs(ctx, ns)
	})
})
