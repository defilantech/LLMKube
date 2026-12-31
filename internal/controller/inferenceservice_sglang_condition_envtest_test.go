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
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// sglangToolParserFixture builds the reporter's object: an InferenceService on
// a GPU Model with runtime sglang and the given toolCallParser, so a reconcile
// renders --tool-call-parser exactly as a cluster would.
func sglangToolParserFixture(t *testing.T, c client.Client, name, parser string) *inferencev1alpha1.InferenceService {
	t.Helper()
	ctx := context.Background()
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-model", Namespace: testNS},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "hf://Qwen/Qwen3-8B",
			Hardware: &inferencev1alpha1.HardwareSpec{
				Accelerator: "cuda",
				GPU: &inferencev1alpha1.GPUSpec{
					Enabled: true,
					Count:   1,
					Vendor:  "nvidia",
				},
			},
		},
	}
	if err := c.Create(ctx, model); err != nil {
		t.Fatalf("create model: %v", err)
	}
	model.Status.Phase = PhaseReady
	if err := c.Status().Update(ctx, model); err != nil {
		t.Fatalf("mark model ready: %v", err)
	}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			Runtime:  RuntimeSGLANG,
			Replicas: ptrInt32(1),
			SGLangConfig: &inferencev1alpha1.SGLangConfig{
				ToolCallParser: parser,
			},
			// No node in envtest carries nvidia.com/gpu or the device taint.
			Tolerations:  []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists}},
			NodeSelector: map[string]string{"llmkube.dev/test-node-pool": "any"},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create inferenceservice: %v", err)
	}
	return isvc
}

// TestSGLangToolCallParserConditionThroughReconcile reproduces #2219: the enum
// admits qwen3 and functionary, SGLang exits at startup on both, and the
// stored object said nothing. Read back from the API server, not the
// in-memory copy, because the reporter read the object with kubectl.
func TestSGLangToolCallParserConditionThroughReconcile(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	newTestNamespace(t, c)

	cases := []struct {
		parser     string
		wantArg    string
		wantReason string
	}{
		{parser: "qwen3", wantArg: "qwen3", wantReason: "ToolCallParserUnsupported"},
		{parser: "functionary", wantArg: "functionary", wantReason: "ToolCallParserUnsupported"},
		{parser: "qwen", wantArg: "qwen", wantReason: ""},
		{parser: "qwen25", wantArg: "qwen", wantReason: ""},
		{parser: "glm45", wantArg: "glm", wantReason: ""},
	}

	for _, tc := range cases {
		t.Run(tc.parser, func(t *testing.T) {
			name := "sglang-tool-" + tc.parser
			isvc := sglangToolParserFixture(t, c, name, tc.parser)

			r := &InferenceServiceReconciler{
				Client:             c,
				Scheme:             c.Scheme(),
				InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			}
			if _, err := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: types.NamespacedName{Name: name, Namespace: testNS},
			}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			fresh := &inferencev1alpha1.InferenceService{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(isvc), fresh); err != nil {
				t.Fatalf("read back: %v", err)
			}

			// The flag still renders whatever the value (with deprecated v1.0
			// aliases translated to their canonical names), so the condition is
			// the only signal and the workload is never blocked.
			dep := &appsv1.Deployment{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(isvc), dep); err != nil {
				t.Fatalf("Deployment not created: %v", err)
			}
			var args []string
			for _, ct := range dep.Spec.Template.Spec.Containers {
				if ct.Name == "sglang" {
					args = ct.Args
				}
			}
			if !slices.Contains(args, "--tool-call-parser") || !slices.Contains(args, tc.wantArg) {
				t.Fatalf("rendered sglang args %v do not carry --tool-call-parser %s", args, tc.wantArg)
			}

			cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ConditionSGLangSpecValid)
			if tc.wantReason == "" {
				if cond != nil && cond.Status == metav1.ConditionFalse {
					t.Fatalf("SGLangSpecValid=False for registered parser %s: reason=%q message=%q",
						tc.parser, cond.Reason, cond.Message)
				}
				return
			}
			if cond == nil {
				t.Fatalf("no SGLangSpecValid condition on the stored InferenceService (got conditions %+v)", fresh.Status.Conditions)
			}
			if cond.Status != metav1.ConditionFalse || cond.Reason != tc.wantReason {
				t.Fatalf("SGLangSpecValid: got status=%q reason=%q message=%q, want status=False reason=%s",
					cond.Status, cond.Reason, cond.Message, tc.wantReason)
			}
		})
	}
}

// TestSGLangManagedAdminKeyThroughReconcile verifies through a real envtest
// control plane that LoRA-enabled SGLang services get an owned per-service
// SGLANG_ADMIN_API_KEY Secret wired into the Deployment, while plain SGLang
// services get neither (keeping SGLang v1.0.0+ admin routes disabled with 403).
func TestSGLangManagedAdminKeyThroughReconcile(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	newTestNamespace(t, c)
	ctx := context.Background()

	r := &InferenceServiceReconciler{
		Client:             c,
		Scheme:             c.Scheme(),
		InitContainerImage: "docker.io/curlimages/curl:8.18.0",
	}

	// 1. Plain SGLang service: no managed admin key Secret, no SGLANG_ADMIN_API_KEY env var.
	plain := sglangToolParserFixture(t, c, "sglang-plain", "qwen")
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(plain)}); err != nil {
		t.Fatalf("reconcile plain: %v", err)
	}
	plainSec := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: sglangAdminKeySecretName(plain.Name), Namespace: testNS}, plainSec); err == nil {
		t.Fatalf("plain SGLang service unexpectedly created admin key Secret %s", plainSec.Name)
	}
	plainDep := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(plain), plainDep); err != nil {
		t.Fatalf("get plain Deployment: %v", err)
	}
	if plainDep.Spec.Template.Spec.Containers[0].Image != sglangCUDAImage {
		t.Errorf("plain SGLang image = %q, want %q", plainDep.Spec.Template.Spec.Containers[0].Image, sglangCUDAImage)
	}
	for _, env := range plainDep.Spec.Template.Spec.Containers[0].Env {
		if env.Name == sglangAdminAPIKeyEnv {
			t.Errorf("plain SGLang Deployment unexpectedly sets %s", sglangAdminAPIKeyEnv)
		}
	}

	// 2. LoRA-enabled SGLang service: creates owned managed Secret and wires SGLANG_ADMIN_API_KEY.
	loraISVC := sglangToolParserFixture(t, c, "sglang-lora", "qwen")
	loraISVC.Spec.ExtraArgs = []string{"--enable-lora"}
	if err := c.Update(ctx, loraISVC); err != nil {
		t.Fatalf("update lora isvc: %v", err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(loraISVC)}); err != nil {
		t.Fatalf("reconcile lora: %v", err)
	}
	loraSec := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: sglangAdminKeySecretName(loraISVC.Name), Namespace: testNS}, loraSec); err != nil {
		t.Fatalf("expected managed admin key Secret for LoRA SGLang service: %v", err)
	}
	if !sglangAdminKeySecretManagedBy(loraSec, loraISVC) {
		t.Fatalf("managed Secret not owned/labeled properly: labels=%v owners=%v", loraSec.Labels, loraSec.OwnerReferences)
	}
	if len(loraSec.Data[sglangAdminAPIKeySecretKey]) != sglangAdminAPIKeyBytes*2 {
		t.Errorf("managed Secret key len = %d, want %d", len(loraSec.Data[sglangAdminAPIKeySecretKey]), sglangAdminAPIKeyBytes*2)
	}
	loraDep := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(loraISVC), loraDep); err != nil {
		t.Fatalf("get lora Deployment: %v", err)
	}
	foundAdminEnv := false
	for _, env := range loraDep.Spec.Template.Spec.Containers[0].Env {
		if env.Name == sglangAdminAPIKeyEnv && env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil &&
			env.ValueFrom.SecretKeyRef.Name == loraSec.Name && env.ValueFrom.SecretKeyRef.Key == sglangAdminAPIKeySecretKey {
			foundAdminEnv = true
		}
	}
	if !foundAdminEnv {
		t.Errorf("LoRA SGLang Deployment missing %s SecretKeyRef env var: %+v", sglangAdminAPIKeyEnv, loraDep.Spec.Template.Spec.Containers[0].Env)
	}
}
