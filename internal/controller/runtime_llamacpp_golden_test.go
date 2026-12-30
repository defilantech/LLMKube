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
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/gguf"
)

// The llama.cpp container's argv, byte for byte, for specs that set every
// field LlamaCppBackend.BuildArgs reads. The golden was written by the
// builder before it moved to pkg/enginecontainer, so a Pod's args stay
// exactly what they were. Regenerate with -update-llamacpp-args-golden only
// for an intended change to the argv.

var updateLlamaCppArgsGolden = flag.Bool("update-llamacpp-args-golden", false,
	"rewrite testdata/llamacpp_args.golden")

func TestLlamaCppBuildArgs_Golden(t *testing.T) {
	plainModel := &inferencev1alpha1.Model{}
	plainModel.Name, plainModel.Namespace = "qwen", "default"
	gpuModel := plainModel.DeepCopy()
	gpuModel.Spec.Hardware = &inferencev1alpha1.HardwareSpec{
		GPU: &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1, Layers: 40},
	}
	shardedModel := plainModel.DeepCopy()
	shardedModel.Spec.Hardware = &inferencev1alpha1.HardwareSpec{
		GPU: &inferencev1alpha1.GPUSpec{Enabled: true, Count: 2,
			Sharding: &inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"0-24", "25-39"}}},
	}
	rowModel := plainModel.DeepCopy()
	rowModel.Spec.Hardware = &inferencev1alpha1.HardwareSpec{
		GPU: &inferencev1alpha1.GPUSpec{Enabled: true, Count: 4, Sharding: &inferencev1alpha1.GPUShardingSpec{Strategy: "none"}},
	}
	mmprojModel := plainModel.DeepCopy()
	mmprojModel.Spec.Files = []string{"model.gguf"}
	mmprojModel.Spec.Mmproj = "mmproj-F16.gguf"
	embeddingModel := plainModel.DeepCopy()
	embeddingModel.Status.GGUF = &inferencev1alpha1.GGUFMetadata{PoolingType: gguf.PoolingTypeUnspecified, Architecture: "qwen3"}

	everyField := inferencev1alpha1.InferenceServiceSpec{
		ModelRef:               "qwen",
		ContextSize:            ptr.To[int32](8192),
		RopeScaling:            &inferencev1alpha1.RopeScalingSpec{Type: "yarn", Factor: "4", OriginalContext: ptr.To[int32](32768)},
		ParallelSlots:          ptr.To[int32](4),
		FlashAttention:         ptr.To(true),
		Jinja:                  ptr.To(true),
		CacheTypeK:             "q8_0",
		CacheTypeCustomV:       "turbo3",
		MoeCPUOffload:          ptr.To(true),
		MoeCPULayers:           ptr.To[int32](6),
		NoKvOffload:            ptr.To(true),
		TensorOverrides:        []string{"blk\\.[0-9]+\\.ffn_.*=CPU"},
		BatchSize:              ptr.To[int32](1024),
		UBatchSize:             ptr.To[int32](256),
		NoWarmup:               ptr.To(true),
		SpeculativeDecoding:    &inferencev1alpha1.SpeculativeDecodingSpec{Type: "draft", DraftModelRef: "qwen-draft", NDraftMax: ptr.To[int32](8), PMin: ptr.To(0.5)},
		ReasoningBudget:        ptr.To[int32](1024),
		ReasoningBudgetMessage: "stop thinking",
		MetadataOverrides:      []string{"qwen3.context_length=int:65536"},
		LoraAdapters:           []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/models/a.gguf"}, {Path: "/models/b.gguf", Scale: ptr.To(0.5)}},
		ExtraArgs:              []string{"--seed", "7"},
	}
	cases := []struct {
		name      string
		model     *inferencev1alpha1.Model
		spec      inferencev1alpha1.InferenceServiceSpec
		draftPath string
	}{
		{name: "defaults", model: plainModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen"}},
		{name: "every field on CPU", model: plainModel, spec: everyField, draftPath: "/models/qwen-draft/model.gguf"},
		{name: "every field on one GPU", model: gpuModel, spec: everyField, draftPath: "/models/qwen-draft/model.gguf"},
		{name: "two GPUs with a layer split", model: shardedModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen"}},
		{name: "four GPUs with split mode none", model: rowModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen"}},
		{name: "resources.gpu without a Model GPU", model: plainModel, spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "qwen", Resources: &inferencev1alpha1.InferenceResourceRequirements{GPU: 1}}},
		{name: "bind address", model: plainModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen", BindAddress: "0.0.0.0"}},
		{name: "extraArgs set host, alias, metrics, rope, parallel and lora", model: plainModel, spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:      "qwen",
			RopeScaling:   &inferencev1alpha1.RopeScalingSpec{Type: "linear"},
			ParallelSlots: ptr.To[int32](2),
			LoraAdapters:  []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/models/a.gguf"}},
			ExtraArgs: []string{"--host=127.0.0.1", "--alias", "mine", "--metrics", "--rope-scaling", "yarn",
				"--parallel", "1", "--lora", "/models/b.gguf"},
		}},
		{name: "mmproj staged with the model", model: mmprojModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen"}},
		{name: "embedding mode with unspecified GGUF pooling", model: embeddingModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen", Mode: "embedding"}},
		{name: "rerank mode", model: plainModel, spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen", Mode: "rerank"}},
	}

	var golden strings.Builder
	for _, tc := range cases {
		isvc := &inferencev1alpha1.InferenceService{Spec: tc.spec}
		isvc.Name, isvc.Namespace = "svc", "default"
		args := (&LlamaCppBackend{}).BuildArgs(isvc, tc.model, "/models/qwen/model.gguf", tc.draftPath, 8080)
		_, _ = fmt.Fprintf(&golden, "## %s\n%s\n\n", tc.name, strings.Join(args, "\n"))
	}

	path := filepath.Join("testdata", "llamacpp_args.golden")
	if *updateLlamaCppArgsGolden {
		if err := os.WriteFile(path, []byte(golden.String()), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s (generate with -update-llamacpp-args-golden): %v", path, err)
	}
	if golden.String() != string(want) {
		t.Errorf("llama.cpp args drifted from %s:\ngot:\n%s\nwant:\n%s", path, golden.String(), want)
	}
}
