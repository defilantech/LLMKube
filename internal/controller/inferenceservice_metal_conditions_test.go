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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// A Metal service's conditions must follow its current phase: a pass that
// wrote Available=False/Suspended must not outlive spec.suspend while the
// agent refuses or fails the start.
var _ = Describe("Metal InferenceService conditions after the cause clears", func() {
	var (
		ctx        context.Context
		reconciler *InferenceServiceReconciler
		namespace  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		reconciler = &InferenceServiceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "metal-conditions-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name
	})

	// envtest deletes neither namespaces nor owned objects, so every object a
	// spec or its reconciles create is removed by name.
	deleteLater := func(obj client.Object) {
		DeferCleanup(func() { _ = k8sClient.Delete(context.Background(), obj) })
	}
	create := func(obj client.Object) {
		obj.SetNamespace(namespace)
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		deleteLater(obj)
	}
	createReadyMetalModel := func(name string) {
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: inferencev1alpha1.ModelSpec{
				Source:   "https://example.com/model.gguf",
				Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "metal"},
			},
		}
		create(model)
		model.Status.Phase = PhaseReady
		Expect(k8sClient.Status().Update(ctx, model)).To(Succeed())
	}
	createService := func(name, modelRef string, suspend bool) types.NamespacedName {
		replicas := int32(1)
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: modelRef,
				Replicas: &replicas,
				Suspend:  suspend,
			},
		}
		create(isvc)
		deleteLater(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}})
		return client.ObjectKeyFromObject(isvc)
	}
	reconcileISVC := func(key types.NamespacedName) *inferencev1alpha1.InferenceService {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		got := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	// agentWritesSchedulingStatus is the agent's refuseStart or failStart:
	// it writes only the scheduling status fields.
	agentWritesSchedulingStatus := func(key types.NamespacedName, reason, message string) {
		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, isvc)).To(Succeed())
		isvc.Status.SchedulingStatus = reason
		isvc.Status.SchedulingMessage = message
		Expect(k8sClient.Status().Update(ctx, isvc)).To(Succeed())
	}

	It("replaces Available=False/Suspended with the agent's failed start once spec.suspend is cleared", func() {
		const (
			name            = "resumed"
			startFailureMsg = "engine exited while loading the model: exit status 1"
		)
		createReadyMetalModel(name + "-model")
		key := createService(name, name+"-model", true)

		suspended := reconcileISVC(key)
		available := meta.FindStatusCondition(suspended.Status.Conditions, "Available")
		Expect(available).NotTo(BeNil())
		Expect(available.Reason).To(Equal("Suspended"))

		resumed := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, resumed)).To(Succeed())
		resumed.Spec.Suspend = false
		Expect(k8sClient.Update(ctx, resumed)).To(Succeed())
		agentWritesSchedulingStatus(key, inferencev1alpha1.ReasonStartFailed, startFailureMsg)

		got := reconcileISVC(key)
		Expect(got.Status.Phase).To(Equal(PhaseCreating))
		available = meta.FindStatusCondition(got.Status.Conditions, "Available")
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionFalse))
		Expect(available.Reason).To(Equal(inferencev1alpha1.ReasonStartFailed))
		Expect(available.Message).To(Equal(startFailureMsg))
		Expect(meta.IsStatusConditionFalse(got.Status.Conditions, "Suspended")).To(BeTrue())
	})

	It("replaces Available=False/Suspended with NoReadyReplicas while the agent has not reported", func() {
		const name = "resumed-waiting"
		createReadyMetalModel(name + "-model")
		key := createService(name, name+"-model", true)
		reconcileISVC(key)

		resumed := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, resumed)).To(Succeed())
		resumed.Spec.Suspend = false
		Expect(k8sClient.Update(ctx, resumed)).To(Succeed())

		got := reconcileISVC(key)
		available := meta.FindStatusCondition(got.Status.Conditions, "Available")
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionFalse))
		Expect(available.Reason).To(Equal("NoReadyReplicas"))
	})
})
