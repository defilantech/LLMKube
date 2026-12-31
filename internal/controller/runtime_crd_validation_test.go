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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// These specs run spec.runtime through the envtest apiserver, so they pin
// the generated CRD schema rather than the Go type. #783 made the metal-agent
// honor spec.runtime per CR (#525) but left the CRD enum and default alone:
// the API server rejected every Metal runtime and stamped "llamacpp" on every
// CR, so neither half of #525 could work and no unit test noticed.
var _ = Describe("InferenceService spec.runtime CRD validation", func() {
	ctx := context.Background()

	newISvc := func(name, runtime string) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "runtime-crd-model",
				Runtime:  runtime,
			},
		}
	}

	for _, rt := range []string{"mlx-server", "omlx", "vllm-swift", "ollama", "tensorfold"} {
		It("admits the metal-agent runtime "+rt, func() {
			isvc := newISvc("rt-metal-"+rt, rt)
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

			stored := &inferencev1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
			Expect(stored.Spec.Runtime).To(Equal(rt))
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	}

	// An unset runtime must stay unset in storage: the metal-agent reads ""
	// as "use my --runtime flag", and the controller reads it as llamacpp.
	It("stores an unset runtime as empty instead of defaulting it", func() {
		isvc := newISvc("rt-unset", "")
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

		stored := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
		Expect(stored.Spec.Runtime).To(BeEmpty())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("still rejects a runtime that is not a DNS label", func() {
		err := k8sClient.Create(ctx, newISvc("rt-bogus", "llama_server"))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.runtime"))
	})
})

// These specs exercise spec.vllmConfig.stallDetection through the envtest
// apiserver, pinning the generated CRD schema: the window bounds are enforced
// at apply time and the field admits without a window (the controller
// resolves the 120s default).
var _ = Describe("InferenceService spec.vllmConfig.stallDetection CRD validation", func() {
	ctx := context.Background()

	newStallISvc := func(name string, stall *inferencev1alpha1.VLLMStallDetection) *inferencev1alpha1.InferenceService {
		enabled := true
		stall.Enabled = &enabled
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "stall-crd-model",
				Runtime:  "vllm",
				VLLMConfig: &inferencev1alpha1.VLLMConfig{
					StallDetection: stall,
				},
			},
		}
	}

	It("rejects a windowSeconds below the minimum", func() {
		tooSmall := int32(5)
		err := k8sClient.Create(ctx, newStallISvc("stall-window-low",
			&inferencev1alpha1.VLLMStallDetection{WindowSeconds: &tooSmall}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("windowSeconds"))
	})

	It("rejects a windowSeconds above the maximum", func() {
		tooBig := int32(4000)
		err := k8sClient.Create(ctx, newStallISvc("stall-window-high",
			&inferencev1alpha1.VLLMStallDetection{WindowSeconds: &tooBig}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("windowSeconds"))
	})

	It("admits an enabled stall detection without a window", func() {
		isvc := newStallISvc("stall-no-window",
			&inferencev1alpha1.VLLMStallDetection{})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

		stored := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
		Expect(stored.Spec.VLLMConfig.StallDetection.WindowSeconds).To(BeNil())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})
})

// spec.sglangConfig.stallDetection carries the same schema bounds.
var _ = Describe("InferenceService spec.sglangConfig.stallDetection CRD validation", func() {
	ctx := context.Background()

	newSGLangStallISvc := func(name string, stall *inferencev1alpha1.SGLangStallDetection) *inferencev1alpha1.InferenceService {
		enabled := true
		stall.Enabled = &enabled
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef:     "stall-crd-model",
				Runtime:      "sglang",
				SGLangConfig: &inferencev1alpha1.SGLangConfig{StallDetection: stall},
			},
		}
	}

	It("rejects a windowSeconds below the minimum", func() {
		tooSmall := int32(5)
		err := k8sClient.Create(ctx, newSGLangStallISvc("sglang-stall-window-low",
			&inferencev1alpha1.SGLangStallDetection{WindowSeconds: &tooSmall}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("windowSeconds"))
	})

	It("rejects a windowSeconds above the maximum", func() {
		tooBig := int32(4000)
		err := k8sClient.Create(ctx, newSGLangStallISvc("sglang-stall-window-high",
			&inferencev1alpha1.SGLangStallDetection{WindowSeconds: &tooBig}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("windowSeconds"))
	})

	It("admits an enabled stall detection without a window", func() {
		isvc := newSGLangStallISvc("sglang-stall-no-window", &inferencev1alpha1.SGLangStallDetection{})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		_ = k8sClient.Delete(ctx, isvc)
	})
})

// These specs run spec.vllmConfig.kvCacheDtype and spec.sglangConfig.kvCacheDtype
// through the envtest apiserver, so they pin the generated CRD schema rather
// than the Go type. The Go type carries no enum: widening or narrowing the
// +kubebuilder:validation:Enum marker is invisible to every unit test, and only
// the schema decides what admission accepts (#2191).
//
// The rejections here are deliberate. vLLM accepts more cache types than the
// enum (fp8_ds_mla, fp8_inc, nvfp4, the turboquant_* family) but those are
// version- and hardware-specific and belong on kvCacheCustomDtype. SGLang's
// --kv-cache-dtype rejects fp8 and float16 outright, so its enum must not grow
// with vLLM's.
var _ = Describe("InferenceService vllmConfig.kvCacheDtype CRD validation", func() {
	ctx := context.Background()

	// kubeName turns a dtype into an RFC 1123 label: fp8_e4m3 carries
	// underscores, which object names reject.
	kubeName := func(dtype string) string {
		return strings.ReplaceAll(dtype, "_", "-")
	}

	newDtypeISvc := func(name, dtype string) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "kv-dtype-crd-model",
				Runtime:  "vllm",
				VLLMConfig: &inferencev1alpha1.VLLMConfig{
					KVCacheDtype: &dtype,
				},
			},
		}
	}

	for _, dt := range []string{"fp8", "float16", "bfloat16"} {
		It("admits kvCacheDtype="+dt, func() {
			isvc := newDtypeISvc("kv-dtype-"+dt, dt)
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

			stored := &inferencev1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
			Expect(stored.Spec.VLLMConfig.KVCacheDtype).NotTo(BeNil())
			Expect(*stored.Spec.VLLMConfig.KVCacheDtype).To(Equal(dt))
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	}

	for _, dt := range []string{"auto", "fp8_e5m2", "fp8_e4m3"} {
		It("still admits kvCacheDtype="+dt, func() {
			isvc := newDtypeISvc("kv-dtype-keep-"+kubeName(dt), dt)
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	}

	It("stores the auto default when kvCacheDtype is unset", func() {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "kv-dtype-unset", Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef:   "kv-dtype-crd-model",
				Runtime:    "vllm",
				VLLMConfig: &inferencev1alpha1.VLLMConfig{},
			},
		}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

		stored := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
		Expect(stored.Spec.VLLMConfig.KVCacheDtype).NotTo(BeNil())
		Expect(*stored.Spec.VLLMConfig.KVCacheDtype).To(Equal("auto"))
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	for _, dt := range []string{"fp8_ds_mla", "fp8_inc", "nvfp4", "turboquant_3bit_nc", "not-a-dtype"} {
		It("still rejects kvCacheDtype="+dt, func() {
			err := k8sClient.Create(ctx, newDtypeISvc("kv-dtype-bad-"+kubeName(dt), dt))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("kvCacheDtype"))
		})
	}

	// kvCacheCustomDtype stays a free string so a value the enum now carries
	// still works there, and an upstream value outside the enum still does.
	for _, custom := range []string{"fp8", "turboquant_3bit_nc"} {
		It("admits kvCacheCustomDtype="+custom+" unvalidated", func() {
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "kv-custom-" + kubeName(custom), Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					ModelRef: "kv-dtype-crd-model",
					Runtime:  "vllm",
					VLLMConfig: &inferencev1alpha1.VLLMConfig{
						KVCacheCustomDtype: custom,
					},
				},
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

			stored := &inferencev1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
			Expect(stored.Spec.VLLMConfig.KVCacheCustomDtype).To(Equal(custom))
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	}

	newSGLangDtypeISvc := func(name, dtype string) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef:     "kv-dtype-crd-model",
				Runtime:      "sglang",
				SGLangConfig: &inferencev1alpha1.SGLangConfig{KVCacheDtype: &dtype},
			},
		}
	}

	for _, dt := range []string{"fp8", "float16"} {
		It("still rejects sglangConfig.kvCacheDtype="+dt, func() {
			err := k8sClient.Create(ctx, newSGLangDtypeISvc("sglang-kv-dtype-bad-"+kubeName(dt), dt))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("kvCacheDtype"))
		})
	}

	It("still admits sglangConfig.kvCacheDtype=fp8_e4m3", func() {
		isvc := newSGLangDtypeISvc("sglang-kv-dtype-e4m3", "fp8_e4m3")
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})
})

// spec.tensorFoldConfig.unifiedMemory derives the engine's CUDA cap from the
// pod's memory, so the schema refuses it without one, and refuses the block on
// any other runtime, where nothing reads it.
var _ = Describe("InferenceService spec.tensorFoldConfig CRD validation", func() {
	ctx := context.Background()

	newTFISvc := func(name, runtime string, cfg *inferencev1alpha1.TensorFoldConfig, res *inferencev1alpha1.InferenceResourceRequirements) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef:         "tf-crd-model",
				Runtime:          runtime,
				TensorFoldConfig: cfg,
				Resources:        res,
			},
		}
	}
	admits := func(isvc *inferencev1alpha1.InferenceService) {
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	}

	It("admits unifiedMemory with resources.memory", func() {
		admits(newTFISvc("tf-um-memory", "tensorfold",
			&inferencev1alpha1.TensorFoldConfig{UnifiedMemory: true},
			&inferencev1alpha1.InferenceResourceRequirements{Memory: "100Gi"}))
	})

	It("admits unifiedMemory with resources.hostMemory", func() {
		admits(newTFISvc("tf-um-hostmemory", "tensorfold",
			&inferencev1alpha1.TensorFoldConfig{UnifiedMemory: true},
			&inferencev1alpha1.InferenceResourceRequirements{HostMemory: "100Gi"}))
	})

	It("rejects unifiedMemory without a memory size", func() {
		err := k8sClient.Create(ctx, newTFISvc("tf-um-nomemory", "tensorfold",
			&inferencev1alpha1.TensorFoldConfig{UnifiedMemory: true},
			&inferencev1alpha1.InferenceResourceRequirements{GPU: 1}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("tensorFoldConfig.unifiedMemory needs resources.memory"))
	})

	It("rejects tensorFoldConfig on another runtime", func() {
		err := k8sClient.Create(ctx, newTFISvc("tf-on-vllm", "vllm",
			&inferencev1alpha1.TensorFoldConfig{},
			nil))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("tensorFoldConfig is only used with runtime tensorfold"))
	})

	It("admits an empty tensorFoldConfig without resources", func() {
		admits(newTFISvc("tf-empty", "tensorfold", &inferencev1alpha1.TensorFoldConfig{}, nil))
	})
})

var _ = Describe("InferenceService spec.tensorFoldConfig.dropPageCacheBeforeBoot CRD validation", func() {
	It("admits dropPageCacheBeforeBoot on runtime tensorfold", func() {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "tf-dropcache", Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "tf-crd-model", Runtime: "tensorfold",
				TensorFoldConfig: &inferencev1alpha1.TensorFoldConfig{DropPageCacheBeforeBoot: true},
			},
		}
		Expect(k8sClient.Create(context.Background(), isvc)).To(Succeed())
		Expect(k8sClient.Delete(context.Background(), isvc)).To(Succeed())
	})
})

// These specs run runtime radiance and spec.radianceConfig through the envtest
// apiserver, so they pin the generated CRD schema: the enum value, the
// CEL rules on the spec and the bounds on RadianceConfig and RadianceModel.
var _ = Describe("InferenceService spec.radianceConfig CRD validation", func() {
	ctx := context.Background()

	newRadISvc := func(name string, mutate func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "rad-crd-model",
				Runtime:  "radiance",
				Image:    "example.com/radiance:test",
			},
		}
		mutate(&isvc.Spec)
		return isvc
	}

	// The expected value is copied before Create, which overwrites isvc with
	// the server's reply: comparing against isvc afterwards would compare the
	// stored object with itself.
	admitsRoundTrip := func(isvc *inferencev1alpha1.InferenceService) {
		want := isvc.Spec.RadianceConfig.DeepCopy()
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

		stored := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
		Expect(stored.Spec.Runtime).To(Equal("radiance"))
		Expect(stored.Spec.RadianceConfig).To(Equal(want))
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	}

	It("admits runtime radiance and stores radianceConfig as written", func() {
		admitsRoundTrip(newRadISvc("rad-config", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{
				Config: "models:\n  rad-crd-model:\n    aliases: [default]\n",
			}
		}))
	})

	It("admits runtime radiance with two additional models", func() {
		admitsRoundTrip(newRadISvc("rad-two-extra", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{
				Config: "scheduler:\n  warm-up: false\n",
				AdditionalModels: []inferencev1alpha1.RadianceModel{
					{Name: "qwen-3.8", ModelRef: "qwen38-27b"},
					{Name: "org/model-v1", ModelRef: "other-model"},
				},
			}
		}))
	})

	skip := true
	for _, tc := range []struct {
		desc, name string
		mutate     func(*inferencev1alpha1.InferenceServiceSpec)
		want       string
	}{
		{"radianceConfig on another runtime", "rad-on-vllm", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = "vllm"
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{Config: "x: 1"}
		}, "spec.radianceConfig is only used with runtime radiance"},
		{"extraArgs", "rad-extra-args", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.ExtraArgs = []string{"--foo"}
		}, "runtime radiance takes no command-line options besides --config"},
		{"args", "rad-args", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Args = []string{"--foo"}
		}, "runtime radiance takes no command-line options besides --config"},
		{"no image", "rad-no-image", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Image = ""
		}, "runtime radiance needs spec.image"},
		{"skipModelInit", "rad-skip-init", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.SkipModelInit = &skip
		}, "runtime radiance needs LLMKube to stage the .rad file"},
		{"an additional model named like spec.modelRef", "rad-extra-is-primary", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{AdditionalModels: []inferencev1alpha1.RadianceModel{
				{Name: "rad-crd-model", ModelRef: "other-model"},
			}}
		}, "spec.radianceConfig.additionalModels names must differ from spec.modelRef"},
		{"two additional models with one name", "rad-extra-dup", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{AdditionalModels: []inferencev1alpha1.RadianceModel{
				{Name: "qwen-3.8", ModelRef: "model-a"},
				{Name: "qwen-3.8", ModelRef: "model-b"},
			}}
		}, "spec.radianceConfig.additionalModels[1]: Duplicate value"},
		{"an additional model name outside the pattern", "rad-extra-bad-name", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{AdditionalModels: []inferencev1alpha1.RadianceModel{
				{Name: "-bad", ModelRef: "model-a"},
			}}
		}, "spec.radianceConfig.additionalModels[0].name in body should match"},
		// Radiance reserves a colon for base:adapter and refuses such an id at start.
		{"an additional model name with a colon", "rad-extra-colon", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{AdditionalModels: []inferencev1alpha1.RadianceModel{
				{Name: "qwen:27b", ModelRef: "model-a"},
			}}
		}, "spec.radianceConfig.additionalModels[0].name in body should match"},
		{"a config over 64 KiB", "rad-config-too-long", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.RadianceConfig = &inferencev1alpha1.RadianceConfig{Config: strings.Repeat("x", 65537)}
		}, "spec.radianceConfig.config: Too long"},
	} {
		It("rejects "+tc.desc, func() {
			err := k8sClient.Create(ctx, newRadISvc(tc.name, tc.mutate))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}
})

// These specs run runtime dluth and spec.dluthConfig through the envtest
// apiserver, so they pin the generated CRD schema: the enum value, the CEL
// rules on the spec (dluthConfig gating, multiNode and apiKeySecretRef
// widening) and the bounds on DluthConfig.
var _ = Describe("InferenceService spec.dluthConfig CRD validation", func() {
	ctx := context.Background()

	newDluthISvc := func(name string, mutate func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "dl-crd-model",
				Runtime:  "dluth",
			},
		}
		mutate(&isvc.Spec)
		return isvc
	}

	// The expected value is copied before Create, which overwrites isvc with
	// the server's reply: comparing against isvc afterwards would compare the
	// stored object with itself.
	admitsRoundTrip := func(isvc *inferencev1alpha1.InferenceService) {
		want := isvc.Spec.DluthConfig.DeepCopy()
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())

		stored := &inferencev1alpha1.InferenceService{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
		Expect(stored.Spec.Runtime).To(Equal("dluth"))
		Expect(stored.Spec.DluthConfig).To(Equal(want))
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	}

	It("admits runtime dluth with a full dluthConfig", func() {
		admitsRoundTrip(newDluthISvc("dl-full", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{
				CacheMB:                 ptrInt32(4096),
				Queue:                   ptrInt32(16),
				Effort:                  "high",
				ThinkingBudget:          ptrInt32(2048),
				Comm:                    "rdma",
				RdmaTrafficClass:        ptrInt32(106),
				DropPageCacheBeforeBoot: true,
			}
		}))
	})

	It("admits an empty dluthConfig: every field lands on Dlúth's own default", func() {
		admitsRoundTrip(newDluthISvc("dl-empty", func(*inferencev1alpha1.InferenceServiceSpec) {}))
	})

	It("admits dluth with a multiNode group", func() {
		isvc := newDluthISvc("dl-multinode", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.MultiNode = &inferencev1alpha1.MultiNodeSpec{
				Members: []inferencev1alpha1.MultiNodeMember{
					{Node: "spark-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "192.168.1.28", IBHCA: "rocep1s0f0"}},
					{Node: "spark-2", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{IBHCA: "rocep1s0f0"}},
					{Node: "spark-3"},
				},
				RDMAResource:   "rdma/rdma_shared_device_a",
				IBGIDIndex:     ptrInt32(3),
				RendezvousPort: ptrInt32(29500),
				Memory:         &inferencev1alpha1.MultiNodeMemory{DropPageCacheBeforeBoot: true},
			}
			s.DluthConfig = &inferencev1alpha1.DluthConfig{Comm: "rdma", RdmaTrafficClass: ptrInt32(106)}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("admits dluth with endpoint.apiKeySecretRef", func() {
		isvc := newDluthISvc("dl-auth", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Endpoint = &inferencev1alpha1.EndpointSpec{
				APIKeySecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "dluth-api-key"},
					Key:                  "key",
				},
			}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	It("admits dluth with a DFlash2 draft model reference", func() {
		isvc := newDluthISvc("dl-draft", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.SpeculativeDecoding = &inferencev1alpha1.SpeculativeDecodingSpec{
				Type:          "draft-dflash",
				DraftModelRef: "qwen4-dflash2",
			}
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	for _, tc := range []struct {
		desc, name string
		mutate     func(*inferencev1alpha1.InferenceServiceSpec)
		want       string
	}{
		{"dluthConfig on another runtime", "dl-on-vllm", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = "vllm"
			s.DluthConfig = &inferencev1alpha1.DluthConfig{Queue: ptrInt32(8)}
		}, "dluthConfig is only used with runtime dluth"},
		{"multiNode on another runtime", "dl-multinode-generic", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Runtime = "generic"
			s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: []inferencev1alpha1.MultiNodeMember{
				{Node: "a", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "10.0.0.1"}}, {Node: "b"},
			}}
		}, "multiNode is supported for runtime vllm and dluth in this release"},
		{"an effort outside Dlúth's scale", "dl-effort-bad", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{Effort: "extreme"}
		}, "spec.dluthConfig.effort: Unsupported value"},
		{"a queue below 1", "dl-queue-zero", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{Queue: ptrInt32(0)}
		}, "spec.dluthConfig.queue"},
		{"a traffic class over Dlúth's u8 bound", "dl-tc-over", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{RdmaTrafficClass: ptrInt32(256)}
		}, "spec.dluthConfig.rdmaTrafficClass"},
		{"a transport outside auto, rdma and tcp", "dl-comm-bad", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{Comm: "nccl"}
		}, "spec.dluthConfig.comm: Unsupported value"},
		{"a negative cache budget", "dl-cache-negative", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{CacheMB: ptrInt32(-1)}
		}, "spec.dluthConfig.cacheMB"},
		{"a negative thinking budget", "dl-think-negative", func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.DluthConfig = &inferencev1alpha1.DluthConfig{ThinkingBudget: ptrInt32(-1)}
		}, "spec.dluthConfig.thinkingBudget"},
	} {
		It("rejects "+tc.desc, func() {
			err := k8sClient.Create(ctx, newDluthISvc(tc.name, tc.mutate))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}
})

var _ = Describe("InferenceService LoRA CRD validation", func() {
	ctx := context.Background()

	newLoraISvc := func(name string, spec inferencev1alpha1.InferenceServiceSpec) *inferencev1alpha1.InferenceService {
		spec.ModelRef = "lora-crd-model"
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       spec,
		}
	}

	It("admits valid vLLM LoRA fields", func() {
		on := true
		rank := int32(64)
		maxLoras := int32(4)
		isvc := newLoraISvc("lora-vllm-valid", inferencev1alpha1.InferenceServiceSpec{
			Runtime: "vllm",
			VLLMConfig: &inferencev1alpha1.VLLMConfig{
				EnableLora: &on, MaxLoras: &maxLoras, MaxLoraRank: &rank,
			},
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	for _, tc := range []struct {
		name string
		spec inferencev1alpha1.InferenceServiceSpec
		want string
	}{
		{"rejects maxLoras below 1", inferencev1alpha1.InferenceServiceSpec{
			Runtime:    "vllm",
			VLLMConfig: &inferencev1alpha1.VLLMConfig{MaxLoras: ptrInt32(0)},
		}, "maxLoras"},
		{"rejects unsupported maxLoraRank", inferencev1alpha1.InferenceServiceSpec{
			Runtime:    "vllm",
			VLLMConfig: &inferencev1alpha1.VLLMConfig{MaxLoraRank: ptrInt32(7)},
		}, "maxLoraRank"},
		{"rejects a llama.cpp adapter path containing a comma", inferencev1alpha1.InferenceServiceSpec{
			Runtime:      "llamacpp",
			LoraAdapters: []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/loras/a,b"}},
		}, "loraAdapters"},
		{"rejects a scaled llama.cpp adapter path containing a colon", inferencev1alpha1.InferenceServiceSpec{
			Runtime:      "llamacpp",
			LoraAdapters: []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/loras/a:b", Scale: ptrFloat64(0.5)}},
		}, "loraAdapters"},
	} {
		It(tc.name, func() {
			err := k8sClient.Create(ctx, newLoraISvc(strings.ReplaceAll(tc.name, " ", "-"), tc.spec))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}

	It("admits valid llama.cpp adapter paths", func() {
		isvc := newLoraISvc("lora-llamacpp-valid", inferencev1alpha1.InferenceServiceSpec{
			Runtime: "llamacpp",
			LoraAdapters: []inferencev1alpha1.LlamaCppLoRAAdapter{
				{Path: "/loras/a"},
				{Path: "/loras/b", Scale: ptrFloat64(0.5)},
			},
		})
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})
})
