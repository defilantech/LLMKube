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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// These specs exercise the InferenceService CRD rules for scale-to-zero and
// sleep mode against the envtest apiserver.
var _ = Describe("InferenceService scale-to-zero and sleepMode CRD validation", func() {
	ctx := context.Background()

	i32 := func(v int32) *int32 { return &v }
	dur := func(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

	newISvc := func(name string, mutate func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
		spec := inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "scale-sleep-cel-model",
			Runtime:  "vllm",
		}
		if mutate != nil {
			mutate(&spec)
		}
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       spec,
		}
	}

	scaleToZero := func(idle, wake *metav1.Duration) *inferencev1alpha1.AutoscalingSpec {
		return &inferencev1alpha1.AutoscalingSpec{
			MinReplicas: i32(0),
			MaxReplicas: 1,
			IdleTimeout: idle,
			WakeTimeout: wake,
		}
	}

	validMultiNode := func() *inferencev1alpha1.MultiNodeSpec {
		return &inferencev1alpha1.MultiNodeSpec{
			Members: []inferencev1alpha1.MultiNodeMember{
				{Node: "node-a", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "10.0.0.1"}},
			},
		}
	}

	newISvcWithSleepEnabled := func(name string, enabled *bool, mutate func(*inferencev1alpha1.InferenceServiceSpec)) *unstructured.Unstructured {
		isvc := newISvc(name, func(s *inferencev1alpha1.InferenceServiceSpec) {
			if s.SleepMode == nil {
				s.SleepMode = &inferencev1alpha1.SleepModeSpec{}
			}
			if mutate != nil {
				mutate(s)
			}
		})
		obj := &unstructured.Unstructured{}
		converted, err := kruntime.DefaultUnstructuredConverter.ToUnstructured(isvc)
		Expect(err).NotTo(HaveOccurred())
		obj.Object = converted
		obj.SetAPIVersion("inference.llmkube.dev/v1alpha1")
		obj.SetKind("InferenceService")
		spec, ok := obj.Object["spec"].(map[string]any)
		Expect(ok).To(BeTrue())
		mode, ok := spec["sleepMode"].(map[string]any)
		if !ok {
			mode = map[string]any{}
			spec["sleepMode"] = mode
		}
		if enabled == nil {
			delete(mode, "enabled")
		} else {
			mode["enabled"] = *enabled
		}
		return obj
	}

	It("admits scale-to-zero with idle and wake timeouts", func() {
		isvc := newISvc("ss-valid", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = scaleToZero(dur(5*time.Minute), dur(10*time.Minute))
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("admits scale-to-zero with timeouts unset", func() {
		isvc := newISvc("ss-valid-no-timeouts", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = scaleToZero(nil, nil)
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("rejects scale-to-zero with maxReplicas above 1", func() {
		isvc := newISvc("ss-invalid-max", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = &inferencev1alpha1.AutoscalingSpec{MinReplicas: i32(0), MaxReplicas: 2}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("scale-to-zero (minReplicas 0) requires maxReplicas 1"))
	})

	It("rejects scale-to-zero with replicas above 1", func() {
		isvc := newISvc("ss-invalid-replicas", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(2)
			s.Autoscaling = scaleToZero(nil, nil)
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("scale-to-zero (minReplicas 0) requires spec.replicas 1 or less"))
	})

	It("admits scale-to-zero with replicas 0 or 1", func() {
		for _, replicas := range []int32{0, 1} {
			name := "ss-valid-replicas-0"
			if replicas == 1 {
				name = "ss-valid-replicas-1"
			}
			isvc := newISvc(name, func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.Replicas = i32(replicas)
				s.Autoscaling = scaleToZero(nil, nil)
			})
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed(), "replicas %d", replicas)
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		}
	})

	It("rejects idleTimeout without minReplicas 0", func() {
		isvc := newISvc("ss-invalid-idle", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = &inferencev1alpha1.AutoscalingSpec{
				MinReplicas: i32(1),
				MaxReplicas: 2,
				IdleTimeout: dur(5 * time.Minute),
			}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("idleTimeout is only valid when minReplicas is 0"))
	})

	It("rejects wakeTimeout without minReplicas 0", func() {
		isvc := newISvc("ss-invalid-wake", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = &inferencev1alpha1.AutoscalingSpec{
				MinReplicas: i32(1),
				MaxReplicas: 2,
				WakeTimeout: dur(5 * time.Minute),
			}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("wakeTimeout is only valid when minReplicas is 0"))
	})

	It("rejects a zero idleTimeout", func() {
		isvc := newISvc("ss-invalid-idle-zero", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = scaleToZero(dur(0), nil)
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("idleTimeout must be a positive duration"))
	})

	It("rejects a negative wakeTimeout", func() {
		isvc := newISvc("ss-invalid-wake-neg", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = scaleToZero(nil, dur(-time.Minute))
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("wakeTimeout must be a positive duration"))
	})

	It("rejects negative minReplicas", func() {
		isvc := newISvc("ss-invalid-min", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Autoscaling = &inferencev1alpha1.AutoscalingSpec{MinReplicas: i32(-1), MaxReplicas: 1}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.autoscaling.minReplicas"))
	})

	It("rejects scale-to-zero with multiNode", func() {
		isvc := newISvc("ss-invalid-multinode", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.MultiNode = validMultiNode()
			s.Autoscaling = scaleToZero(nil, nil)
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("scale-to-zero (minReplicas 0) is not supported with multiNode"))
	})

	It("admits sleepMode on vLLM with a level and idle timeout", func() {
		isvc := newISvc("sleep-valid-vllm", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{
				Enabled:     true,
				Level:       i32(1),
				IdleTimeout: dur(5 * time.Minute),
			}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("admits sleepMode on vLLM with replicas omitted", func() {
		isvc := newISvc("sleep-valid-vllm-default-replicas", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("admits sleepMode on SGLang without a level", func() {
		isvc := newISvc("sleep-valid-sglang", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = "sglang"
			s.Replicas = i32(1)
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("admits disabled sleepMode on vLLM", func() {
		disabled := false
		obj := newISvcWithSleepEnabled("sleep-valid-disabled", &disabled, nil)
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
	})

	It("admits sleepMode with enabled omitted on vLLM", func() {
		isvc := newISvc("sleep-valid-enabled-omitted", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("rejects sleepMode on an unsupported runtime", func() {
		isvc := newISvc("sleep-invalid-runtime", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = "llamacpp"
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode is supported for runtime vllm and sglang only"))
	})

	It("rejects sleepMode with no runtime set", func() {
		isvc := newISvc("sleep-invalid-runtime-unset", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = ""
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode is supported for runtime vllm and sglang only"))
	})

	It("rejects sleepMode.level on SGLang", func() {
		isvc := newISvc("sleep-invalid-sglang-level", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = "sglang"
			s.Replicas = i32(1)
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true, Level: i32(1)}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode.level is vLLM only"))
	})

	It("rejects sleepMode with multiNode", func() {
		isvc := newISvc("sleep-invalid-multinode", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.MultiNode = validMultiNode()
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode is not supported with multiNode"))
	})

	It("rejects sleepMode with spec.command", func() {
		isvc := newISvc("sleep-invalid-command", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.Command = []string{"/bin/sh", "-c", "serve"}
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode cannot be combined with spec.command"))
	})

	It("rejects sleepMode with autoscaling", func() {
		isvc := newISvc("sleep-invalid-autoscaling", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.Autoscaling = &inferencev1alpha1.AutoscalingSpec{MinReplicas: i32(1), MaxReplicas: 2}
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode cannot be combined with spec.autoscaling"))
	})

	It("rejects sleepMode with replicas above 1", func() {
		isvc := newISvc("sleep-invalid-replicas", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(2)
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("sleepMode supports at most 1 replica"))
	})

	It("rejects sleepMode.level outside 1 and 2", func() {
		isvc := newISvc("sleep-invalid-level", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true, Level: i32(3)}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.sleepMode.level"))
	})

	It("rejects incompatible sleepMode fields regardless of enabled", func() {
		disabled := false
		for _, mode := range []struct {
			label   string
			enabled *bool
		}{
			{label: "false", enabled: &disabled},
			{label: "omitted", enabled: nil},
		} {
			for _, tc := range []struct {
				name   string
				mutate func(*inferencev1alpha1.InferenceServiceSpec)
				want   string
			}{
				{
					name: "runtime",
					mutate: func(s *inferencev1alpha1.InferenceServiceSpec) {
						s.Runtime = "llamacpp"
					},
					want: "sleepMode is supported for runtime vllm and sglang only",
				},
				{
					name: "sglang-level",
					mutate: func(s *inferencev1alpha1.InferenceServiceSpec) {
						s.Runtime = "sglang"
						s.Replicas = i32(1)
						s.SleepMode = &inferencev1alpha1.SleepModeSpec{Level: i32(1)}
					},
					want: "sleepMode.level is vLLM only",
				},
				{
					name: "multinode",
					mutate: func(s *inferencev1alpha1.InferenceServiceSpec) {
						s.Replicas = i32(1)
						s.MultiNode = validMultiNode()
					},
					want: "sleepMode is not supported with multiNode",
				},
				{
					name: "command",
					mutate: func(s *inferencev1alpha1.InferenceServiceSpec) {
						s.Replicas = i32(1)
						s.Command = []string{"serve"}
					},
					want: "sleepMode cannot be combined with spec.command",
				},
				{
					name: "autoscaling",
					mutate: func(s *inferencev1alpha1.InferenceServiceSpec) {
						s.Replicas = i32(1)
						s.Autoscaling = &inferencev1alpha1.AutoscalingSpec{MinReplicas: i32(1), MaxReplicas: 2}
					},
					want: "sleepMode cannot be combined with spec.autoscaling",
				},
				{
					name: "replicas",
					mutate: func(s *inferencev1alpha1.InferenceServiceSpec) {
						s.Replicas = i32(2)
					},
					want: "sleepMode supports at most 1 replica",
				},
			} {
				obj := newISvcWithSleepEnabled("sleep-"+mode.label+"-"+tc.name, mode.enabled, tc.mutate)
				err := k8sClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred(), "sleepMode %s %s", mode.label, tc.name)
				Expect(err.Error()).To(ContainSubstring(tc.want), "sleepMode %s %s", mode.label, tc.name)
			}
		}
	})

	It("rejects a zero sleepMode idleTimeout", func() {
		isvc := newISvc("sleep-invalid-idle-zero", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Replicas = i32(1)
			s.SleepMode = &inferencev1alpha1.SleepModeSpec{Enabled: true, IdleTimeout: dur(0)}
		})
		err := k8sClient.Create(ctx, isvc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("idleTimeout must be a positive duration"))
	})
})
