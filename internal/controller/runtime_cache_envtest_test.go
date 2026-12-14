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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// The warning wiring for spec.modelCache.runtimeCache (#2117): the reconciler
// has to say why a request was refused instead of dropping the field silently.
// The pod rendering itself is covered without the apiserver in
// runtime_cache_test.go.
var _ = Describe("runtimeCache warning wiring (#2117)", func() {
	var (
		ctx        context.Context
		ns         string
		key        types.NamespacedName
		recorder   *events.FakeRecorder
		reconciler *InferenceServiceReconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "llmkube-2117-"}}
		Expect(k8sClient.Create(ctx, nsObj)).To(Succeed())
		ns = nsObj.Name
		key = types.NamespacedName{Name: "rc-svc", Namespace: ns}

		recorder = events.NewFakeRecorder(50)
		reconciler = &InferenceServiceReconciler{
			Client:             k8sClient,
			Scheme:             k8sClient.Scheme(),
			Recorder:           recorder,
			ModelCachePath:     "/models",
			ModelCacheMode:     ModelCacheModePerService,
			InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			DefaultFSGroup:     102,
		}
	})

	AfterEach(func() {
		for _, obj := range []client.Object{
			&inferencev1alpha1.InferenceService{},
			&inferencev1alpha1.Model{},
			&appsv1.Deployment{},
			&corev1.PersistentVolumeClaim{},
		} {
			Expect(client.IgnoreNotFound(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(ns)))).To(Succeed())
		}
	})

	createService := func(runtime, image string) {
		GinkgoHelper()
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: "rc-model", Namespace: ns},
			Spec: inferencev1alpha1.ModelSpec{
				Source:   "https://example.com/models/llama.gguf",
				Format:   "gguf",
				Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
			},
		}
		Expect(k8sClient.Create(ctx, model)).To(Succeed())
		model.Status.Phase = PhaseReady
		model.Status.CacheKey = computeCacheKey(model.Spec.Source)
		Expect(k8sClient.Status().Update(ctx, model)).To(Succeed())

		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "rc-model",
				Runtime:  runtime,
				Image:    image,
				ModelCache: &inferencev1alpha1.ModelCacheSpec{
					RuntimeCache: &inferencev1alpha1.RuntimeCacheSpec{Enabled: true},
				},
			},
		}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
	}

	reconcileOnce := func() {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}

	It("reports a runtime that keeps no compile cache", func() {
		createService("llamacpp", "ghcr.io/ggml-org/llama.cpp:server")

		reconcileOnce()

		Expect(drainEvents(recorder)).To(ContainElement(SatisfyAll(
			ContainSubstring("Warning"),
			ContainSubstring(ReasonRuntimeCacheUnsupported),
			ContainSubstring("llamacpp"),
		)))
	})

	It("reports --model-cache-prep=never declining the feature for a pod with no fsGroup", func() {
		reconciler.ModelCachePrep = ModelCachePrepNever
		reconciler.DefaultFSGroup = 0
		createService(RuntimeVLLM, "vllm/vllm-openai:v0.32.0")

		reconcileOnce()

		Expect(drainEvents(recorder)).To(ContainElement(SatisfyAll(
			ContainSubstring("Warning"),
			ContainSubstring(ReasonRuntimeCacheNeedsPrepare),
			ContainSubstring("--model-cache-prep=never"),
			ContainSubstring("--default-fsgroup 0"),
		)))
	})

	It("does not decline the feature under --model-cache-prep=never for a pod with an fsGroup", func() {
		reconciler.ModelCachePrep = ModelCachePrepNever
		createService(RuntimeVLLM, "vllm/vllm-openai:v0.32.0")

		reconcileOnce()

		Expect(drainEvents(recorder)).NotTo(ContainElement(ContainSubstring(ReasonRuntimeCacheNeedsPrepare)))
	})
})

// spec.modelCache.runtimeCache.storage (#2635): the reconcile creates and grows
// the runtime cache's own claim only for a plan that applies it, and never
// touches a claim of that name it did not create.
var _ = Describe("runtimeCache.storage claim (#2635)", func() {
	var (
		ctx        context.Context
		ns         string
		key        types.NamespacedName
		recorder   *events.FakeRecorder
		reconciler *InferenceServiceReconciler
		expandable string
		fixed      string
	)

	BeforeEach(func() {
		ctx = context.Background()
		nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "llmkube-2635-"}}
		Expect(k8sClient.Create(ctx, nsObj)).To(Succeed())
		ns = nsObj.Name
		key = types.NamespacedName{Name: "rcs-svc", Namespace: ns}
		expandable = ns + "-expandable"
		fixed = ns + "-fixed"
		for name, allow := range map[string]bool{expandable: true, fixed: false} {
			Expect(k8sClient.Create(ctx, &storagev1.StorageClass{
				ObjectMeta:           metav1.ObjectMeta{Name: name},
				Provisioner:          "example.com/test",
				AllowVolumeExpansion: &allow,
			})).To(Succeed())
		}

		recorder = events.NewFakeRecorder(50)
		reconciler = &InferenceServiceReconciler{
			Client:             k8sClient,
			Scheme:             k8sClient.Scheme(),
			Recorder:           recorder,
			ModelCachePath:     "/models",
			ModelCacheMode:     ModelCacheModePerService,
			InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			DefaultFSGroup:     102,
		}
	})

	AfterEach(func() {
		for _, obj := range []client.Object{
			&inferencev1alpha1.InferenceService{},
			&inferencev1alpha1.Model{},
			&appsv1.Deployment{},
		} {
			Expect(client.IgnoreNotFound(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(ns)))).To(Succeed())
		}
		pvcs := &corev1.PersistentVolumeClaimList{}
		Expect(k8sClient.List(ctx, pvcs, client.InNamespace(ns))).To(Succeed())
		for i := range pvcs.Items {
			pvc := &pvcs.Items[i]
			if len(pvc.Finalizers) > 0 {
				pvc.Finalizers = nil
				_ = k8sClient.Update(ctx, pvc)
			}
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pvc))
		}
		for _, name := range []string{expandable, fixed} {
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}}))
		}
	})

	storageOf := func(size, class string) *inferencev1alpha1.RuntimeCacheStorageSpec {
		return &inferencev1alpha1.RuntimeCacheStorageSpec{Size: size, StorageClassName: class}
	}

	createService := func(rc *inferencev1alpha1.RuntimeCacheSpec, mutate func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
		GinkgoHelper()
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: "rcs-model", Namespace: ns},
			Spec: inferencev1alpha1.ModelSpec{
				Source:   "https://example.com/models/llama.gguf",
				Format:   "gguf",
				Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
			},
		}
		Expect(k8sClient.Create(ctx, model)).To(Succeed())
		model.Status.Phase = PhaseReady
		model.Status.CacheKey = computeCacheKey(model.Spec.Source)
		Expect(k8sClient.Status().Update(ctx, model)).To(Succeed())

		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef:   "rcs-model",
				Runtime:    RuntimeVLLM,
				Image:      "vllm/vllm-openai:v0.32.0",
				ModelCache: &inferencev1alpha1.ModelCacheSpec{RuntimeCache: rc},
			},
		}
		if mutate != nil {
			mutate(&isvc.Spec)
		}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		return isvc
	}

	reconcileOnce := func() reconcile.Result {
		GinkgoHelper()
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	updateService := func(mutate func(*inferencev1alpha1.InferenceServiceSpec)) {
		GinkgoHelper()
		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, isvc)).To(Succeed())
		mutate(&isvc.Spec)
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
	}

	expectNoRuntimeCacheVolume := func() {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Volumes).NotTo(ContainElement(HaveField("Name", runtimeCacheVolumeName)))
	}

	claimKey := func() types.NamespacedName {
		return types.NamespacedName{Name: key.Name + "-runtime-cache", Namespace: ns}
	}

	getClaim := func() *corev1.PersistentVolumeClaim {
		GinkgoHelper()
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, claimKey(), pvc)).To(Succeed())
		return pvc
	}

	requestOf := func() string {
		GinkgoHelper()
		q := getClaim().Spec.Resources.Requests[corev1.ResourceStorage]
		return q.String()
	}

	// markBound stands in for the PV controller, which envtest does not run.
	markBound := func() {
		GinkgoHelper()
		pvc := getClaim()
		pvc.Status.Phase = corev1.ClaimBound
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
	}

	setSize := func(size string) {
		GinkgoHelper()
		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, key, isvc)).To(Succeed())
		isvc.Spec.ModelCache.RuntimeCache.Storage.Size = size
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
	}

	expectNoClaim := func() {
		GinkgoHelper()
		err := k8sClient.Get(ctx, claimKey(), &corev1.PersistentVolumeClaim{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "want no %s claim, got err %v", claimKey().Name, err)
	}

	It("creates the claim, owned by the service, and mounts it", func() {
		isvc := createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("2Gi", expandable)}, nil)

		reconcileOnce()

		pvc := getClaim()
		Expect(pvc.Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}))
		Expect(requestOf()).To(Equal("2Gi"))
		Expect(pvc.Spec.StorageClassName).To(HaveValue(Equal(expandable)))
		Expect(metav1.IsControlledBy(pvc, isvc)).To(BeTrue(), "owner references %+v", pvc.OwnerReferences)

		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.Volumes).To(ContainElement(SatisfyAll(
			HaveField("Name", runtimeCacheVolumeName),
			HaveField("PersistentVolumeClaim.ClaimName", claimKey().Name),
		)))
		Expect(dep.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(SatisfyAll(
			HaveField("Name", runtimeCacheVolumeName),
			HaveField("MountPath", runtimeCacheMountPath),
			HaveField("SubPath", "_runtime-cache/"+ns+"/"+key.Name),
		)))
	})

	It("leaves the class to the cluster default when none is set", func() {
		createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", "")}, nil)

		reconcileOnce()

		Expect(getClaim().Spec.StorageClassName).To(BeNil())
	})

	It("grows a Bound claim and never shrinks it", func() {
		createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", expandable)}, nil)
		reconcileOnce()
		markBound()

		setSize("3Gi")
		reconcileOnce()
		Expect(requestOf()).To(Equal("3Gi"))

		setSize("1Gi")
		reconcileOnce()
		Expect(requestOf()).To(Equal("3Gi"))
		Expect(drainEvents(recorder)).NotTo(ContainElement(ContainSubstring("RuntimeCacheResizeRejected")))
	})

	It("warns, and keeps the service reconciling, when the grow is rejected", func() {
		createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", fixed)}, nil)
		reconcileOnce()
		markBound()

		setSize("3Gi")
		reconcileOnce()

		Expect(requestOf()).To(Equal("1Gi"))
		Expect(drainEvents(recorder)).To(ContainElement(SatisfyAll(
			ContainSubstring("Warning"),
			ContainSubstring("RuntimeCacheResizeRejected"),
			ContainSubstring("3Gi"),
			ContainSubstring(claimKey().Name),
		)))
	})

	DescribeTable("provisions no claim when the plan does not apply it",
		func(rc *inferencev1alpha1.RuntimeCacheSpec, mutate func(*inferencev1alpha1.InferenceServiceSpec)) {
			createService(rc, mutate)

			reconcileOnce()

			expectNoClaim()
		},
		Entry("disabled", &inferencev1alpha1.RuntimeCacheSpec{Enabled: false, Storage: storageOf("1Gi", "")}, nil),
		Entry("taken over by a user mount",
			&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", "")},
			func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.ExtraVolumes = []corev1.Volume{{Name: "mine", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
				s.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "mine", MountPath: runtimeCacheMountPath}}
			}),
		Entry("declined for two replicas while suspended",
			&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", "")},
			func(s *inferencev1alpha1.InferenceServiceSpec) { two := int32(2); s.Replicas = &two; s.Suspend = true }),
		Entry("declined for a runtime with no cache and no mountPath",
			&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", "")},
			func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.Runtime = "llamacpp"
				s.Image = "ghcr.io/ggml-org/llama.cpp:server"
			}),
	)

	It("neither mounts nor changes a claim of that name it did not create", func() {
		className := expandable
		byHand := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimKey().Name, Namespace: ns},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
				StorageClassName: &className,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, byHand)).To(Succeed())
		markBound()
		createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("5Gi", expandable)}, nil)

		res := reconcileOnce()

		pvc := getClaim()
		Expect(requestOf()).To(Equal("1Gi"))
		Expect(pvc.OwnerReferences).To(BeEmpty())
		Expect(drainEvents(recorder)).To(ContainElement(SatisfyAll(
			ContainSubstring("Warning"),
			ContainSubstring(ReasonRuntimeCacheUnsupported),
			ContainSubstring(claimKey().Name),
			ContainSubstring("delete or rename it"),
		)))
		expectNoRuntimeCacheVolume()
		// Nothing watches the foreign claim, so its removal is picked up on
		// a bounded timer.
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", runtimeCacheForeignClaimRequeueAfter))
	})

	It("retries a foreign claim that is being deleted, and says so", func() {
		held := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimKey().Name, Namespace: ns, Finalizers: []string{"example.com/hold"}},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, held)).To(Succeed())
		Expect(k8sClient.Delete(ctx, held)).To(Succeed())
		createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", "")}, nil)

		res := reconcileOnce()

		Expect(drainEvents(recorder)).To(ContainElement(SatisfyAll(
			ContainSubstring(ReasonRuntimeCacheUnsupported),
			ContainSubstring("is being deleted"),
			ContainSubstring("retries every 10s"),
			Not(ContainSubstring("delete or rename it")),
		)))
		expectNoRuntimeCacheVolume()
		// A short retry, so the new claim usually lands before the new pod.
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", runtimeCacheClaimGoneRequeueAfter))
	})

	It("warns that a changed class leaves the existing claim as it is", func() {
		createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", expandable)}, nil)
		reconcileOnce()

		updateService(func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.ModelCache.RuntimeCache.Storage.StorageClassName = fixed
		})
		reconcileOnce()

		Expect(getClaim().Spec.StorageClassName).To(HaveValue(Equal(expandable)))
		Expect(drainEvents(recorder)).To(ContainElement(SatisfyAll(
			ContainSubstring("Warning"),
			ContainSubstring("RuntimeCacheStorageClassIgnored"),
			ContainSubstring(fixed),
			ContainSubstring(claimKey().Name),
		)))
	})

	DescribeTable("unmounts, and leaves alone, an existing claim the plan no longer applies",
		func(mutate func(*inferencev1alpha1.InferenceServiceSpec)) {
			createService(&inferencev1alpha1.RuntimeCacheSpec{Enabled: true, Storage: storageOf("1Gi", expandable)}, nil)
			reconcileOnce()
			markBound()

			updateService(mutate)
			reconcileOnce()

			expectNoRuntimeCacheVolume()
			Expect(requestOf()).To(Equal("1Gi"))
		},
		Entry("two replicas with a larger size", func(s *inferencev1alpha1.InferenceServiceSpec) {
			two := int32(2)
			s.Replicas = &two
			s.ModelCache.RuntimeCache.Storage.Size = "3Gi"
		}),
		Entry("storage removed", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.ModelCache.RuntimeCache.Storage = nil
		}),
	)
})
