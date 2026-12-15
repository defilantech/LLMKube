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
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// #2648: spec.keepImagesPulled keeps each member's runtime image pulled on the
// nodes its Pod can schedule to, including while the member is at zero
// replicas, so a swap does not spend swapBudget on an image pull.
var _ = Describe("ModelPool #2648 keepImagesPulled", func() {
	ctx := context.Background()
	const poolName = "repro-2648"
	memberA, memberB := poolName+"-flash", poolName+"-sglang"
	imageA, imageB := "ghcr.io/ggml-org/llama.cpp:server-cuda", "lmsysorg/sglang:v0.5.0"
	// A mixed cluster: one node advertises the GPU the members request, one is
	// an untainted CPU node a puller must stay off.
	gpuNode, cpuNode := poolName+"-gpu-node", poolName+"-cpu-node"

	reconcileWith := func(serverVersion string) reconcile.Result {
		r := &ModelPoolReconciler{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        k8sClient.Scheme(),
			ServerVersion: serverVersion,
			IdleCheck: func(context.Context, *inferencev1alpha1.InferenceService) (bool, error) {
				return true, nil
			},
		}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: poolName, Namespace: "default"}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	reconcileOnce := func() { reconcileWith("") }
	pool := func() *inferencev1alpha1.ModelPool {
		p := &inferencev1alpha1.ModelPool{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: "default"}, p)).To(Succeed())
		return p
	}
	puller := func(member string) (*appsv1.DaemonSet, error) {
		ds := &appsv1.DaemonSet{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: imagePullerName(poolName, member), Namespace: "default"}, ds)
		return ds, err
	}
	pulledImage := func(member string) string {
		ds, err := puller(member)
		Expect(err).NotTo(HaveOccurred())
		Expect(ds.Spec.Template.Spec.Volumes).To(HaveLen(1))
		Expect(ds.Spec.Template.Spec.Volumes[0].Image).NotTo(BeNil())
		return ds.Spec.Template.Spec.Volumes[0].Image.Reference
	}
	imagesPulled := func() *metav1.Condition {
		return apimeta.FindStatusCondition(pool().Status.Conditions, inferencev1alpha1.ConditionModelPoolImagesPulled)
	}
	// renderMember stands in for the InferenceService controller: a stopped
	// member keeps a Deployment at zero replicas, controlled by the member.
	renderMember := func(name, image string) {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "some-model",
				Replicas: ptr.To(int32(0)),
				Image:    image,
			},
		}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		labels := map[string]string{"app": name, "inference.llmkube.dev/service": name}
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(0)),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{
						NodeSelector:     map[string]string{"llmkube.dev/gpu-node": "pro2000"},
						Tolerations:      []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
						ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry-creds"}},
						Containers: []corev1.Container{{
							Name:  resolveBackend(isvc).ContainerName(),
							Image: image,
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
							},
						}},
					},
				},
			},
		}
		Expect(controllerutil.SetControllerReference(isvc, deploy, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, deploy)).To(Succeed())
	}
	setDeploymentImage := func(name, image string) {
		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, deploy)).To(Succeed())
		deploy.Spec.Template.Spec.Containers[0].Image = image
		Expect(k8sClient.Update(ctx, deploy)).To(Succeed())
	}
	// rollOut stands in for the DaemonSet controller, which envtest does not
	// run: the puller's Pods are up on the one node that matches.
	rollOut := func(member string) {
		ds, err := puller(member)
		Expect(err).NotTo(HaveOccurred())
		ds.Status = appsv1.DaemonSetStatus{
			ObservedGeneration:     ds.Generation,
			DesiredNumberScheduled: 1,
			CurrentNumberScheduled: 1,
			UpdatedNumberScheduled: 1,
			NumberReady:            1,
			NumberAvailable:        1,
		}
		Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())
	}
	// setAllocatable stands in for the kubelet and device plugin.
	setAllocatable := func(name string, allocatable corev1.ResourceList) {
		node := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, node)).To(Succeed())
		node.Status.Allocatable = allocatable
		node.Status.Capacity = allocatable
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
	}
	cpuAllocatable := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("16"),
		corev1.ResourceMemory: resource.MustParse("64Gi"),
	}
	gpuAllocatable := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("16"),
		corev1.ResourceMemory: resource.MustParse("64Gi"),
		"nvidia.com/gpu":      resource.MustParse("1"),
	}
	// pinnedNodes returns the nodes the member's puller may run on, read from
	// its required node affinity. Terms are ORed, so a term without a node
	// pin would let the puller onto any node: every term must carry exactly
	// one.
	pinnedNodes := func(member string) []string {
		ds, err := puller(member)
		Expect(err).NotTo(HaveOccurred())
		aff := ds.Spec.Template.Spec.Affinity
		Expect(aff).NotTo(BeNil())
		Expect(aff.NodeAffinity).NotTo(BeNil())
		Expect(aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution).NotTo(BeNil())
		terms := aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		Expect(terms).NotTo(BeEmpty())
		names := make([]string, 0, len(terms))
		for _, term := range terms {
			var pins []string
			for _, f := range term.MatchFields {
				if f.Key == metav1.ObjectNameField && f.Operator == corev1.NodeSelectorOpIn {
					pins = append(pins, f.Values...)
				}
			}
			Expect(pins).To(HaveLen(1), "term %+v is not pinned to one node", term)
			names = append(names, pins...)
		}
		return names
	}
	createPool := func(keep bool, members ...string) {
		p := &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{
				GPU:              1,
				SwapPolicy:       inferencev1alpha1.ModelPoolSwapPolicyReclaimDown,
				KeepImagesPulled: keep,
			},
		}
		for _, m := range members {
			p.Spec.Members = append(p.Spec.Members, inferencev1alpha1.ModelPoolMember{
				InferenceServiceRef: corev1.LocalObjectReference{Name: m},
			})
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
	}

	BeforeEach(func() {
		for _, n := range []string{gpuNode, cpuNode} {
			Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}})).To(Succeed())
		}
		setAllocatable(gpuNode, gpuAllocatable)
		setAllocatable(cpuNode, cpuAllocatable)
	})

	AfterEach(func() {
		for _, n := range []string{gpuNode, cpuNode} {
			_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}})
		}
		_ = k8sClient.Delete(ctx, &inferencev1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Name: poolName + "-model", Namespace: "default"}})
		// envtest runs no garbage collector, so owned objects go by hand.
		dsList := &appsv1.DaemonSetList{}
		Expect(k8sClient.List(ctx, dsList, client.InNamespace("default"))).To(Succeed())
		for i := range dsList.Items {
			if strings.HasPrefix(dsList.Items[i].Name, poolName) {
				_ = k8sClient.Delete(ctx, &dsList.Items[i])
			}
		}
		_ = k8sClient.Delete(ctx, &inferencev1alpha1.ModelPool{ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"}})
		for _, name := range []string{memberA, memberB} {
			_ = k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}})
			_ = k8sClient.Delete(ctx, &inferencev1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}})
		}
	})

	It("pulls every stopped member's image on the member's nodes and follows an image change", func() {
		renderMember(memberA, imageA)
		renderMember(memberB, imageB)
		createPool(true, memberA, memberB)

		reconcileOnce()

		Expect(pulledImage(memberA)).To(Equal(imageA))
		Expect(pulledImage(memberB)).To(Equal(imageB))

		ds, err := puller(memberB)
		Expect(err).NotTo(HaveOccurred())
		Expect(metav1.IsControlledBy(ds, pool())).To(BeTrue(), "the pool owns its pullers, so deleting it removes them")
		spec := ds.Spec.Template.Spec
		Expect(spec.NodeSelector).To(Equal(map[string]string{"llmkube.dev/gpu-node": "pro2000"}))
		Expect(pinnedNodes(memberB)).To(ConsistOf(gpuNode), "the GPU request narrows the puller on top of the copied selector")
		Expect(spec.Tolerations).To(ContainElement(HaveField("Key", "nvidia.com/gpu")))
		Expect(spec.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{{Name: "registry-creds"}}))
		Expect(spec.Containers).To(HaveLen(1))
		Expect(spec.Containers[0].Image).To(Equal(DefaultImagePullerImage))
		Expect(spec.Containers[0].Resources.Limits).NotTo(HaveKey(corev1.ResourceName("nvidia.com/gpu")),
			"the puller must never take the GPU slot it is warming")

		cond := imagesPulled()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("Pulling"))

		rollOut(memberA)
		rollOut(memberB)
		reconcileOnce()
		cond = imagesPulled()
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("Pulled"))

		// A new spec.image or operator default re-renders the member's
		// Deployment while it is stopped; the puller follows it.
		const newImage = "lmsysorg/sglang:v0.5.1"
		setDeploymentImage(memberB, newImage)
		reconcileOnce()
		Expect(pulledImage(memberB)).To(Equal(newImage))
		Expect(pulledImage(memberA)).To(Equal(imageA))
		cond = imagesPulled()
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(ContainSubstring(memberB))
	})

	It("deletes a departed member's puller, and every puller when turned off", func() {
		renderMember(memberA, imageA)
		renderMember(memberB, imageB)
		createPool(true, memberA, memberB)
		reconcileOnce()
		_, err := puller(memberB)
		Expect(err).NotTo(HaveOccurred())

		p := pool()
		p.Spec.Members = p.Spec.Members[:1]
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcileOnce()
		_, err = puller(memberB)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a member that left the pool keeps no puller")
		_, err = puller(memberA)
		Expect(err).NotTo(HaveOccurred())

		p = pool()
		p.Spec.KeepImagesPulled = false
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcileOnce()
		_, err = puller(memberA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(imagesPulled()).To(BeNil())
	})

	It("creates no puller when the option is off", func() {
		renderMember(memberA, imageA)
		createPool(false, memberA)
		reconcileOnce()
		_, err := puller(memberA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(imagesPulled()).To(BeNil())
	})

	It("creates no puller below the ImageVolume floor and says why", func() {
		renderMember(memberA, imageA)
		createPool(true, memberA)
		reconcileWith("v1.35.4")
		_, err := puller(memberA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		cond := imagesPulled()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ImageVolumeUnsupported"))
	})

	It("never overwrites a same-named DaemonSet it does not own", func() {
		renderMember(memberA, imageA)
		labels := map[string]string{"app": "someone-else"}
		foreign := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: imagePullerName(poolName, memberA), Namespace: "default"},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/app:1"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		createPool(true, memberA)

		reconcileOnce()

		ds, err := puller(memberA)
		Expect(err).NotTo(HaveOccurred())
		Expect(ds.Spec.Template.Spec.Containers[0].Image).To(Equal("example.com/app:1"))
		cond := imagesPulled()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("DaemonSetNameTaken"))
	})

	// The puller only saves a future swap its pull: a refused DaemonSet create
	// (a policy engine denying it, say) must not stop the pool from managing
	// its slot. A ClusterRole without daemonsets list/watch is not covered:
	// the DaemonSet informer behind Owns never syncs, and the ModelPool
	// controller does not start at all.
	It("keeps managing the slot when a puller cannot be created", func() {
		renderMember(memberA, imageA)
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.ModelPool{
			ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: "default"},
			Spec: inferencev1alpha1.ModelPoolSpec{
				GPU:              1,
				Default:          memberA,
				KeepImagesPulled: true,
				Members: []inferencev1alpha1.ModelPoolMember{
					{InferenceServiceRef: corev1.LocalObjectReference{Name: memberA}},
				},
			},
		})).To(Succeed())

		base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		refusing := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*appsv1.DaemonSet); ok {
					return apierrors.NewForbidden(appsv1.Resource("daemonsets"), obj.GetName(), errors.New("denied by policy"))
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		r := &ModelPoolReconciler{
			Client:    refusing,
			APIReader: refusing,
			Scheme:    k8sClient.Scheme(),
			IdleCheck: func(context.Context, *inferencev1alpha1.InferenceService) (bool, error) {
				return true, nil
			},
		}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: poolName, Namespace: "default"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0), "the refused puller is retried")

		isvc := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: memberA, Namespace: "default"}, isvc)).To(Succeed())
		Expect(replicasOf(isvc)).To(Equal(int32(1)), "the cold pool still loads its default member")
		cond := imagesPulled()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ReconcileFailed"))
		Expect(cond.Message).To(ContainSubstring("denied by policy"))
	})

	It("waits for a member whose Deployment is not rendered yet", func() {
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: memberA, Namespace: "default"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "some-model", Replicas: ptr.To(int32(0)), Image: imageA},
		})).To(Succeed())
		createPool(true, memberA)
		reconcileOnce()
		_, err := puller(memberA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(imagesPulled().Reason).To(Equal("MemberNotRendered"))
	})

	// A default GPU member, as the InferenceService controller renders it,
	// has the GPU toleration and limit but no node selector: only its GPU
	// request keeps it off CPU nodes. The puller requests no GPU, so it must
	// be pinned to the nodes that advertise one.
	It("pins a default GPU member's puller to the nodes that advertise the GPU", func() {
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: poolName + "-model", Namespace: "default"},
			Spec: inferencev1alpha1.ModelSpec{
				Source: "https://example.com/model.gguf",
				Format: "gguf",
				Hardware: &inferencev1alpha1.HardwareSpec{
					Accelerator: "cuda",
					GPU:         &inferencev1alpha1.GPUSpec{Count: 1, Vendor: "nvidia"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, model)).To(Succeed())
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: memberA, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: model.Name,
				Replicas: ptr.To(int32(0)),
				Runtime:  "llamacpp",
			},
		}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		builder := &InferenceServiceReconciler{ModelCachePath: "/models", ModelCacheMode: ModelCacheModePerService, InitContainerImage: "docker.io/curlimages/curl:8.18.0"}
		deploy := builder.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 0, "", "")
		// The shape the bug needs, read from the real builder.
		Expect(deploy.Spec.Template.Spec.NodeSelector).To(BeEmpty())
		runtime, ok := runtimeContainer(isvc, deploy.Spec.Template.Spec.Containers)
		Expect(ok).To(BeTrue())
		Expect(runtime.Resources.Limits).To(HaveKey(corev1.ResourceName("nvidia.com/gpu")))
		Expect(controllerutil.SetControllerReference(isvc, deploy, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, deploy)).To(Succeed())
		createPool(true, memberA)

		reconcileOnce()

		nodes := pinnedNodes(memberA)
		Expect(nodes).To(ContainElement(gpuNode))
		Expect(nodes).NotTo(ContainElement(cpuNode), "the puller must stay off nodes the member cannot schedule to")

		// A Node event reaches the pool, and a node that starts advertising
		// a GPU later is added to the pin.
		reqs := (&ModelPoolReconciler{Client: k8sClient}).findModelPoolsKeepingImages(ctx, &corev1.Node{})
		Expect(reqs).To(ContainElement(reconcile.Request{NamespacedName: types.NamespacedName{Name: poolName, Namespace: "default"}}))
		setAllocatable(cpuNode, gpuAllocatable)
		reconcileOnce()
		Expect(pinnedNodes(memberA)).To(ContainElements(gpuNode, cpuNode))
	})

	It("deletes the puller and says why when no node advertises the member's device", func() {
		renderMember(memberA, imageA)
		createPool(true, memberA)
		reconcileOnce()
		_, err := puller(memberA)
		Expect(err).NotTo(HaveOccurred())

		setAllocatable(gpuNode, cpuAllocatable)
		reconcileOnce()
		_, err = puller(memberA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a puller with no device node would land on every untainted node")
		cond := imagesPulled()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("NoSchedulableNode"))
		Expect(cond.Message).To(ContainSubstring("no node advertises nvidia.com/gpu"))
	})

	It("names a metal member as unsupported rather than waiting on it", func() {
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: poolName + "-model", Namespace: "default"},
			Spec: inferencev1alpha1.ModelSpec{
				Source:   "https://example.com/model.gguf",
				Format:   "gguf",
				Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "metal"},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: memberA, Namespace: "default"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: poolName + "-model", Replicas: ptr.To(int32(0))},
		})).To(Succeed())
		createPool(true, memberA)
		reconcileOnce()
		_, err := puller(memberA)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		cond := imagesPulled()
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("MemberTypeUnsupported"))
		Expect(cond.Message).To(ContainSubstring(memberA))
		Expect(cond.Message).NotTo(ContainSubstring("yet"))
	})

	// #2648 review: a member that gets its GPU from a DRA claim requests no
	// extended resource, and as the builder renders it has the GPU toleration
	// but no node selector. Left to the copied placement, its puller ran on
	// every node the toleration admits, control planes included, each keeping
	// a 10-16 GB image. It must follow the nodes that publish a device the
	// claim's device class accepts.
	Context("with a member whose GPU comes from a DRA claim", func() {
		const gpuDriver = "gpu.nvidia.com"
		className := poolName + "-gpu"
		claimName := poolName + "-pro2000"
		controlPlane := poolName + "-control-plane"
		claimSpec := resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{
			Requests: []resourcev1.DeviceRequest{{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: className}}},
		}}
		// publish stands in for a DRA driver's kubelet plugin.
		publish := func(name, driver, node string) {
			slice := &resourcev1.ResourceSlice{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: resourcev1.ResourceSliceSpec{
					Driver:   driver,
					Pool:     resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1},
					NodeName: ptr.To(node),
					Devices:  []resourcev1.Device{{Name: "dev-0"}},
				},
			}
			Expect(k8sClient.Create(ctx, slice)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, slice) })
		}
		// renderDRAMember renders the member with the real builder from a
		// Model whose GPU comes from the given claim.
		renderDRAMember := func(claim corev1.PodResourceClaim) {
			model := &inferencev1alpha1.Model{
				ObjectMeta: metav1.ObjectMeta{Name: poolName + "-model", Namespace: "default"},
				Spec: inferencev1alpha1.ModelSpec{
					Source: "https://example.com/model.gguf",
					Format: "gguf",
					Hardware: &inferencev1alpha1.HardwareSpec{
						Accelerator: "cuda",
						GPU: &inferencev1alpha1.GPUSpec{
							Count: 1, Vendor: "nvidia",
							ResourceClaims: []corev1.PodResourceClaim{claim},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, model)).To(Succeed())
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: memberA, Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					ModelRef: model.Name,
					Replicas: ptr.To(int32(0)),
					Runtime:  "llamacpp",
				},
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			builder := &InferenceServiceReconciler{ModelCachePath: "/models", ModelCacheMode: ModelCacheModePerService, InitContainerImage: "docker.io/curlimages/curl:8.18.0"}
			deploy := builder.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 0, "", "")
			// The shape the bug needs, read from the real builder.
			Expect(deploy.Spec.Template.Spec.NodeSelector).To(BeEmpty())
			Expect(deploy.Spec.Template.Spec.ResourceClaims).To(HaveLen(1))
			runtime, ok := runtimeContainer(isvc, deploy.Spec.Template.Spec.Containers)
			Expect(ok).To(BeTrue())
			Expect(extendedResourceRequests(runtime)).To(BeEmpty())
			Expect(controllerutil.SetControllerReference(isvc, deploy, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, deploy)).To(Succeed())
		}

		BeforeEach(func() {
			cp := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: controlPlane}}
			Expect(k8sClient.Create(ctx, cp)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, cp) })
			// A DRA-only cluster: no node advertises a device-plugin GPU.
			setAllocatable(gpuNode, cpuAllocatable)

			class := &resourcev1.DeviceClass{
				ObjectMeta: metav1.ObjectMeta{Name: className},
				Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{
					Expression: `device.driver == "gpu.nvidia.com" && device.attributes["gpu.nvidia.com"].type == "gpu"`,
				}}}},
			}
			Expect(k8sClient.Create(ctx, class)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, class) })
			claim := &resourcev1.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: "default"},
				Spec:       claimSpec,
			}
			Expect(k8sClient.Create(ctx, claim)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, claim) })

			publish(gpuNode+"-gpu", gpuDriver, gpuNode)
			// Another driver's devices on the control plane must not count.
			publish(controlPlane+"-nic", "nic.example.com", controlPlane)
		})

		It("pins a shared claim's puller to the nodes that publish a device its class accepts", func() {
			renderDRAMember(corev1.PodResourceClaim{Name: "gpu", ResourceClaimName: ptr.To(claimName)})
			createPool(true, memberA)

			reconcileOnce()

			Expect(pinnedNodes(memberA)).To(ConsistOf(gpuNode),
				"the puller must stay off nodes that publish no device the claim can be allocated from")

			// A ResourceSlice event reaches the pool, and a node whose driver
			// publishes a matching device later is added to the pin.
			reqs := (&ModelPoolReconciler{Client: k8sClient}).findModelPoolsKeepingImages(ctx, &resourcev1.ResourceSlice{})
			Expect(reqs).To(ContainElement(reconcile.Request{NamespacedName: types.NamespacedName{Name: poolName, Namespace: "default"}}))
			publish(cpuNode+"-gpu", gpuDriver, cpuNode)
			reconcileOnce()
			Expect(pinnedNodes(memberA)).To(ConsistOf(gpuNode, cpuNode))
		})

		It("pins a claim template's puller the same way", func() {
			tmpl := &resourcev1.ResourceClaimTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: claimName + "-tmpl", Namespace: "default"},
				Spec:       resourcev1.ResourceClaimTemplateSpec{Spec: claimSpec},
			}
			Expect(k8sClient.Create(ctx, tmpl)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tmpl) })
			renderDRAMember(corev1.PodResourceClaim{Name: "gpu", ResourceClaimTemplateName: ptr.To(tmpl.Name)})
			createPool(true, memberA)

			reconcileOnce()

			Expect(pinnedNodes(memberA)).To(ConsistOf(gpuNode))
		})

		// #2679 review: the pool watches ResourceSlices but not claims,
		// claim templates or device classes, so when one apply creates the
		// pool before the claim it names, only a requeue brings the puller.
		It("requeues while the claim it names does not exist yet, and pins once it does", func() {
			const lateClaim = poolName + "-late"
			renderDRAMember(corev1.PodResourceClaim{Name: "gpu", ResourceClaimName: ptr.To(lateClaim)})
			createPool(true, memberA)

			res := reconcileWith("")

			_, err := puller(memberA)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			cond := imagesPulled()
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("NoSchedulableNode"))
			Expect(cond.Message).To(ContainSubstring("ResourceClaim " + lateClaim + " not found"))
			Expect(res.RequeueAfter).To(BeNumerically(">", 0),
				"no watch sees the claim arrive, so without a requeue the pool waits on an unrelated event")
			Expect(res.RequeueAfter).To(BeNumerically("<=", modelPoolImagePullerRetry))

			claim := &resourcev1.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: lateClaim, Namespace: "default"},
				Spec:       claimSpec,
			}
			Expect(k8sClient.Create(ctx, claim)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, claim) })
			reconcileOnce()
			Expect(pinnedNodes(memberA)).To(ConsistOf(gpuNode))
		})

		It("deletes the puller and says why when no node publishes a device the claim can use", func() {
			renderDRAMember(corev1.PodResourceClaim{Name: "gpu", ResourceClaimName: ptr.To(claimName)})
			createPool(true, memberA)
			reconcileOnce()
			_, err := puller(memberA)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Delete(ctx, &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: gpuNode + "-gpu"}})).To(Succeed())
			reconcileOnce()
			_, err = puller(memberA)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "an unpinned puller would land on every node the toleration admits")
			cond := imagesPulled()
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("NoSchedulableNode"))
			Expect(cond.Message).To(ContainSubstring("no node publishes a DRA device"))
		})
	})
})
