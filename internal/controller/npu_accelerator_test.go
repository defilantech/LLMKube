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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/apiutil"
)

const npuResource = corev1.ResourceName("npu.intel.com/accel")

// TestCheckAcceleratorAvailability_NPU pins #2605: npu is ready only when a
// node advertises the NPU plugin's resource, not nvidia.com/gpu.
func TestCheckAcceleratorAvailability_NPU(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		model *inferencev1alpha1.Model
		nodes []client.Object
		want  bool
	}{
		{
			"npu available when a node advertises npu.intel.com/accel",
			modelWithAccelerator("npu"),
			[]client.Object{nodeWithCapacity("layla", npuResource, "1")}, true,
		},
		{
			"npu unavailable when only an nvidia node exists",
			modelWithAccelerator("npu"),
			[]client.Object{nodeWithCapacity("gpu1", "nvidia.com/gpu", "1")}, false,
		},
		{
			"npu unavailable when only an Intel GPU node exists",
			modelWithAccelerator("npu"),
			[]client.Object{nodeWithCapacity("arc1", "gpu.intel.com/i915", "1")}, false,
		},
		{
			"npu unavailable when no node has an accelerator",
			modelWithAccelerator("npu"),
			[]client.Object{nodeWithCapacity("cpu1", "cpu", "8")}, false,
		},
		{
			"npu is case-insensitive",
			modelWithAccelerator("NPU"),
			[]client.Object{nodeWithCapacity("layla", npuResource, "1")}, true,
		},
		{
			"npu with resourceName override checks the override",
			modelWithGPUResource("npu", "example.com/npu"),
			[]client.Object{nodeWithCapacity("n1", "example.com/npu", "1")}, true,
		},
		{
			"npu with resourceName override ignores npu.intel.com/accel",
			modelWithGPUResource("npu", "example.com/npu"),
			[]client.Object{nodeWithCapacity("layla", npuResource, "1")}, false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelReconcilerWithNodes(t, tc.nodes...)
			if got := r.checkAcceleratorAvailability(ctx, tc.model); got != tc.want {
				t.Fatalf("checkAcceleratorAvailability() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestNPUResourceNameAgrees pins that the readiness check and the pod request
// resolve npu to the same resource, so the two cannot disagree.
func TestNPUResourceNameAgrees(t *testing.T) {
	cases := []struct {
		name string
		gpu  *inferencev1alpha1.GPUSpec
		want corev1.ResourceName
	}{
		{"no gpu block", nil, npuResource},
		{"a leftover intel vendor does not win", &inferencev1alpha1.GPUSpec{Vendor: "intel"}, npuResource},
		{"a leftover amd vulkan runtime does not win", &inferencev1alpha1.GPUSpec{Vendor: "amd", Runtime: "vulkan"}, npuResource},
		{"resourceName override still wins", &inferencev1alpha1.GPUSpec{ResourceName: "example.com/npu"}, "example.com/npu"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{
				Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "npu", GPU: tc.gpu},
			}}
			if got := apiutil.GPUResourceName(m); got != tc.want {
				t.Fatalf("apiutil.GPUResourceName() = %q, want %q", got, tc.want)
			}
			// The readiness path honours the override before it resolves a
			// name; without one it must land on the same resource.
			if tc.gpu == nil || tc.gpu.ResourceName == "" {
				if got := resolveGPUResourceName(m); got != tc.want {
					t.Fatalf("resolveGPUResourceName() = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestDetectInsufficientGPUResource_NPU(t *testing.T) {
	got, ok := detectInsufficientGPUResource("0/3 nodes are available: 3 Insufficient npu.intel.com/accel.")
	if !ok || got != npuResource {
		t.Fatalf("detectInsufficientGPUResource() = %q, %v; want %q, true", got, ok, npuResource)
	}
}

func npuGenericPod(t *testing.T, gpu *inferencev1alpha1.GPUSpec) corev1.PodSpec {
	t.Helper()
	skip := true
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "embed", Namespace: "default"},
		Spec: inferencev1alpha1.ModelSpec{
			Source:   "hf://OpenVINO/Qwen3-Embedding-0.6B-int8-ov",
			Format:   "custom",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "npu", GPU: gpu},
		},
		Status: inferencev1alpha1.ModelStatus{Phase: "Ready"},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "embed", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:      "embed",
			Runtime:       "generic",
			Image:         "openvino/model_server:2026.4.1-gpu",
			SkipModelInit: &skip,
		},
	}
	// A render GID is configured: an npu pod must still not pick it up.
	r := &InferenceServiceReconciler{DRIRenderGID: 109, DefaultFSGroup: 0}
	return r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 1, "", "").Spec.Template.Spec
}

// TestNPUPodRequestsOnlyTheNPU renders an npu + generic pod and pins that its
// only device request is one npu.intel.com/accel, with none of the GPU-only
// parts of the pod spec.
func TestNPUPodRequestsOnlyTheNPU(t *testing.T) {
	pod := npuGenericPod(t, nil)
	c := pod.Containers[0]

	var extended []corev1.ResourceName
	for name := range c.Resources.Limits {
		if name != corev1.ResourceCPU && name != corev1.ResourceMemory && name != corev1.ResourceEphemeralStorage {
			extended = append(extended, name)
		}
	}
	if len(extended) != 1 || extended[0] != npuResource {
		t.Fatalf("extended resource limits = %v, want only %s", extended, npuResource)
	}
	if q := c.Resources.Limits[npuResource]; q.Value() != 1 {
		t.Fatalf("%s limit = %s, want 1", npuResource, q.String())
	}
	for name := range c.Resources.Requests {
		if name == npuResource || name == nvidiaGPUResourceName || name == vulkanDRIResourceName {
			t.Fatalf("unexpected device request %s", name)
		}
	}
	if pod.SecurityContext != nil {
		for _, g := range pod.SecurityContext.SupplementalGroups {
			if g == 109 {
				t.Fatalf("npu pod carries the DRI render GID: %v", pod.SecurityContext.SupplementalGroups)
			}
		}
	}
	if len(pod.Tolerations) != 0 {
		t.Fatalf("npu pod tolerations = %v, want none", pod.Tolerations)
	}
	if len(pod.ResourceClaims) != 0 {
		t.Fatalf("npu pod resourceClaims = %v, want none", pod.ResourceClaims)
	}
	if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
		t.Fatal("npu pod is privileged; the device plugin should make that unnecessary")
	}
}

func TestNPUPodHonoursResourceNameOverride(t *testing.T) {
	pod := npuGenericPod(t, &inferencev1alpha1.GPUSpec{ResourceName: "example.com/npu"})
	limits := pod.Containers[0].Resources.Limits
	if q, ok := limits["example.com/npu"]; !ok || q.Value() != 1 {
		t.Fatalf("limits = %v, want example.com/npu: 1", limits)
	}
	if _, ok := limits[npuResource]; ok {
		t.Fatalf("limits = %v, want no %s when overridden", limits, npuResource)
	}
}

// TestNPUPodHonoursGPUCount pins that an explicit hardware.gpu.count on an npu
// Model is the device count: the pod asks for that many npu.intel.com/accel,
// and GPUQuota is charged the same number.
func TestNPUPodHonoursGPUCount(t *testing.T) {
	gpu := &inferencev1alpha1.GPUSpec{Count: 2}
	pod := npuGenericPod(t, gpu)
	limits := pod.Containers[0].Resources.Limits

	var extended []corev1.ResourceName
	for name := range limits {
		if name != corev1.ResourceCPU && name != corev1.ResourceMemory && name != corev1.ResourceEphemeralStorage {
			extended = append(extended, name)
		}
	}
	if len(extended) != 1 || extended[0] != npuResource {
		t.Fatalf("extended resource limits = %v, want only %s", extended, npuResource)
	}
	if q := limits[npuResource]; q.Value() != 2 {
		t.Fatalf("%s limit = %s, want 2", npuResource, q.String())
	}
	if len(pod.Tolerations) != 1 {
		t.Fatalf("npu pod with a count: tolerations = %v, want the device taint toleration", pod.Tolerations)
	}
	model := &inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{
		Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "npu", GPU: gpu},
	}}
	if got := apiutil.GPUCount(nil, model); got != 2 {
		t.Fatalf("apiutil.GPUCount() = %d, want 2 (the GPUQuota charge)", got)
	}
}

func TestCPUPodRequestsNoDevice(t *testing.T) {
	skip := true
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
		Spec: inferencev1alpha1.ModelSpec{
			Source:   "hf://x/y",
			Format:   "custom",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
		},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "m", Runtime: "generic", Image: "x", SkipModelInit: &skip},
	}
	r := &InferenceServiceReconciler{}
	limits := r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 1, "", "").Spec.Template.Spec.Containers[0].Resources.Limits
	if _, ok := limits[npuResource]; ok {
		t.Fatalf("cpu pod limits = %v, want no %s", limits, npuResource)
	}
}
