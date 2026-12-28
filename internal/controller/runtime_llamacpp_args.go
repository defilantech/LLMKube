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
	"errors"
	"fmt"
	"strconv"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/gguf"
)

// Argument builders for the llama.cpp runtime. Each helper takes the current
// args slice plus the relevant CRD field and returns the appended slice (or
// the unchanged slice when the field is unset or not applicable). Kept as
// free functions so they are trivially testable in isolation and can be
// composed in any order from the deployment builder.

// needsOffloadMemoryWarning returns true when llama.cpp hybrid-offload flags
// (MoeCPUOffload, NoKvOffload) are set but no host RAM budget has been given
// via resources.memory / resources.hostMemory. In that case the controller
// emits a warning event so users are not surprised by pods getting OOM-killed
// under offloaded weights.
func needsOffloadMemoryWarning(isvc *inferencev1alpha1.InferenceService) bool {
	needsRAM := (isvc.Spec.MoeCPUOffload != nil && *isvc.Spec.MoeCPUOffload) ||
		(isvc.Spec.NoKvOffload != nil && *isvc.Spec.NoKvOffload)
	memorySet := isvc.Spec.Resources != nil && (isvc.Spec.Resources.Memory != "" || isvc.Spec.Resources.HostMemory != "")
	return needsRAM && !memorySet
}

func appendContextSizeArgs(args []string, contextSize *int32) []string {
	if contextSize != nil && *contextSize > 0 {
		return append(args, "--ctx-size", fmt.Sprintf("%d", *contextSize))
	}
	return args
}

func appendRopeScalingArgs(args []string, rope *inferencev1alpha1.RopeScalingSpec, extraArgs []string) ([]string, error) {
	if rope == nil || rope.Type == "" {
		return args, nil
	}
	// extraArgs has precedence: if the user already pinned --rope-scaling,
	// defer the whole block so we never double-set or fight their override.
	if hasMatchingExtraArg(extraArgs, "rope-scaling") {
		return args, errors.New("spec.ropeScaling is set but `--rope-scaling` is already defined in spec.ExtraArgs, skipping")
	}
	args = append(args, "--rope-scaling", string(rope.Type))
	if rope.Factor != "" {
		args = append(args, "--rope-scale", rope.Factor)
	}
	if rope.OriginalContext != nil && *rope.OriginalContext > 0 {
		args = append(args, "--yarn-orig-ctx", fmt.Sprintf("%d", *rope.OriginalContext))
	}
	return args, nil
}

func appendParallelSlotsArgs(args []string, parallelSlots *int32, extraArgs []string) ([]string, error) {
	// NOTE(#339): extra args has precedence.
	if parallelSlots != nil && *parallelSlots >= 1 {
		if hasMatchingExtraArg(extraArgs, "parallel") {
			return args, errors.New("spec.parallelSlots is enabled but `--parallel` is already defined in spec.ExtraArgs, skipping")
		}
		return append(args, "--parallel", fmt.Sprintf("%d", *parallelSlots)), nil
	}
	return args, nil
}

func appendFlashAttentionArgs(args []string, flashAttention *bool, gpuPresent bool) []string {
	if gpuPresent && flashAttention != nil && *flashAttention {
		return append(args, "--flash-attn", "on")
	}
	return args
}

func appendJinjaArgs(args []string, jinja *bool) []string {
	if jinja != nil && *jinja {
		return append(args, "--jinja")
	}
	return args
}

func appendCacheTypeArgs(args []string, cacheTypeK string, cacheTypeV string) []string {
	if cacheTypeK != "" {
		args = append(args, "--cache-type-k", cacheTypeK)
	}
	if cacheTypeV != "" {
		args = append(args, "--cache-type-v", cacheTypeV)
	}
	return args
}

// resolveCacheType returns the custom cache type when set, otherwise the
// enum-validated standard value. Lets users opt into fork-specific cache types
// (TurboQuant turbo3/turbo4, etc.) without expanding the CRD enum, while
// keeping the standard fields discoverable for the common case.
func resolveCacheType(custom, standard string) string {
	if custom != "" {
		return custom
	}
	return standard
}

func appendMoeCPUOffloadArgs(args []string, moeCPUOffload *bool) []string {
	if moeCPUOffload != nil && *moeCPUOffload {
		return append(args, "--cpu-moe")
	}
	return args
}

func appendMoeCPULayersArgs(args []string, moeCPULayers *int32) []string {
	if moeCPULayers != nil && *moeCPULayers > 0 {
		return append(args, "--n-cpu-moe", fmt.Sprintf("%d", *moeCPULayers))
	}
	return args
}

func appendNoKvOffloadArgs(args []string, noKvOffload *bool) []string {
	if noKvOffload != nil && *noKvOffload {
		return append(args, "--no-kv-offload")
	}
	return args
}

func appendTensorOverrideArgs(args []string, overrides []string) []string {
	for _, override := range overrides {
		args = append(args, "--override-tensor", override)
	}
	return args
}

func appendMetadataOverrideArgs(args []string, overrides []string) []string {
	for _, override := range overrides {
		args = append(args, "--override-kv", override)
	}
	return args
}

func appendBatchSizeArgs(args []string, batchSize *int32) []string {
	if batchSize != nil && *batchSize > 0 {
		return append(args, "--batch-size", fmt.Sprintf("%d", *batchSize))
	}
	return args
}

func appendUBatchSizeArgs(args []string, uBatchSize *int32) []string {
	if uBatchSize != nil && *uBatchSize > 0 {
		return append(args, "--ubatch-size", fmt.Sprintf("%d", *uBatchSize))
	}
	return args
}

func appendNoWarmupArgs(args []string, noWarmup *bool) []string {
	if noWarmup != nil && *noWarmup {
		return append(args, "--no-warmup")
	}
	return args
}

// appendLlamaCppLoraArgs emits --lora and --lora-scaled for each configured
// adapter. llama.cpp accepts repeated adapter flags and splits each value on
// comma (FNAME[,FNAME...]) and on colon (FNAME:SCALE), so paths cannot
// contain those characters. extraArgs owns the adapter flags when it already
// carries --lora or --lora-scaled.
func appendLlamaCppLoraArgs(args []string, adapters []inferencev1alpha1.LlamaCppLoRAAdapter, extraArgs []string) []string {
	if len(adapters) == 0 {
		return args
	}
	if hasMatchingExtraArg(extraArgs, "lora") || hasMatchingExtraArg(extraArgs, "lora-scaled") {
		return args
	}
	for _, adapter := range adapters {
		if adapter.Scale == nil {
			args = append(args, "--lora", adapter.Path)
			continue
		}
		args = append(args, "--lora-scaled",
			adapter.Path+":"+strconv.FormatFloat(*adapter.Scale, 'f', -1, 64))
	}
	return args
}

// appendModeArgs wires the llama.cpp flags for embedding and rerank serving.
// A reranker needs both --reranking and --embedding. Flags already in extraArgs
// win and are not duplicated, so hand-wired manifests are left untouched; chat
// (or empty) adds nothing.
//
// For embedding and rerank modes, --cache-ram 0 is appended because llama.cpp
// fills its host prompt cache up to --cache-ram (default 8 GiB) and never
// releases it, while the cache read path is gated to completion tasks.
// (#1406)
//
// Embedding pooling follows the GGUF's pooling_type. defaultPooling is the
// --pooling to add when the GGUF has none (embeddingPoolingDefault): llama.cpp
// would load it with pooling none, which /v1/embeddings rejects (#2580).
// A --pooling in extraArgs still wins.
func appendModeArgs(args []string, mode string, extraArgs []string, defaultPooling string) []string {
	switch mode {
	case servingModeRerank:
		if !hasMatchingExtraArg(extraArgs, "reranking") {
			args = append(args, "--reranking")
		}
		if !hasMatchingExtraArg(extraArgs, "embedding") {
			args = append(args, "--embedding")
		}
		if !hasMatchingExtraArg(extraArgs, "pooling") {
			args = append(args, "--pooling", "rank")
		}
		if !hasMatchingExtraArg(extraArgs, "cache-ram") {
			args = append(args, "--cache-ram", "0")
		}
	case servingModeEmbedding:
		if !hasMatchingExtraArg(extraArgs, "embedding") {
			args = append(args, "--embedding")
		}
		// Leave pooling to GGUF metadata, matching the other runtime arg
		// builder, unless the GGUF has none.
		if defaultPooling != "" && !hasMatchingExtraArg(extraArgs, "pooling") {
			args = append(args, "--pooling", defaultPooling)
		}
		if !hasMatchingExtraArg(extraArgs, "cache-ram") {
			args = append(args, "--cache-ram", "0")
		}
	}
	return args
}

// embeddingPoolingDefault returns the --pooling an embedding service gets
// from its Model's GGUF metadata and its own metadataOverrides
// (gguf.EmbeddingPoolingDefault), or "" when the Model records no GGUF
// metadata (not a GGUF, not parsed yet, or a source the controller never
// reads).
func embeddingPoolingDefault(model *inferencev1alpha1.Model, metadataOverrides []string) string {
	if model == nil || model.Status.GGUF == nil {
		return ""
	}
	return gguf.EmbeddingPoolingDefault(model.Status.GGUF.PoolingType, model.Status.GGUF.Architecture, metadataOverrides)
}

// specTypeAliases maps the pre-#1528 friendly names onto llama.cpp's own
// --spec-type spellings. Literal values are passed through untouched.
var specTypeAliases = map[string]string{
	"mtp":      "draft-mtp",
	"draft":    "draft-simple",
	"disabled": "none",
}

// draftWeightSpecTypes are the resolved --spec-type values that can take a
// separate draft model on disk. draft-mtp is included because some MTP heads
// ship as a separate GGUF; whether -md is actually emitted is decided by the
// resolved draft being non-nil, not by membership here (see
// appendSpeculativeDecodingArgs).
var draftWeightSpecTypes = map[string]struct{}{
	"draft-simple": {},
	"draft-eagle3": {},
	"draft-dflash": {},
	"draft-dspark": {},
	"draft-mtp":    {},
}

// resolveSpecType maps an alias to its llama.cpp spelling, or returns the
// value unchanged when it is already literal.
func resolveSpecType(t inferencev1alpha1.SpeculativeDecodingType) string {
	if mapped, ok := specTypeAliases[string(t)]; ok {
		return mapped
	}
	return string(t)
}

// specTypeNeedsDraftWeights reports whether a resolved --spec-type value
// requires -md. Exported-shaped helper so the storage side (deployment
// builder) and the arg side cannot drift on the answer.
func specTypeNeedsDraftWeights(t inferencev1alpha1.SpeculativeDecodingType) bool {
	_, ok := draftWeightSpecTypes[resolveSpecType(t)]
	return ok
}

func appendSpeculativeDecodingArgs(
	args []string,
	spec *inferencev1alpha1.SpeculativeDecodingSpec,
	draftPath string,
) []string {
	if spec == nil || spec.Type == "" {
		return args
	}
	specType := resolveSpecType(spec.Type)
	if specType == "none" {
		return args
	}
	args = append(args, "--spec-type", specType)
	if specTypeNeedsDraftWeights(spec.Type) && draftPath != "" {
		args = append(args, "-md", draftPath)
	}
	if spec.NDraftMax != nil && *spec.NDraftMax > 0 {
		// --spec-draft-n-max, not --draft-n-max: llama.cpp has never accepted
		// the latter. Its removed aliases are --draft, --draft-n and
		// --draft-max, all of which now report "the argument has been removed.
		// use --spec-draft-n-max". Emitting the old spelling aborted the
		// server at startup, so any InferenceService setting nDraftMax
		// crashlooped (#1382).
		args = append(args, "--spec-draft-n-max", fmt.Sprintf("%d", *spec.NDraftMax))
	}
	if spec.PMin != nil {
		args = append(args, "--spec-draft-p-min", strconv.FormatFloat(*spec.PMin, 'g', -1, 64))
	}
	return args
}

func appendReasoningBudgetArgs(args []string, budget *int32, message string) []string {
	if budget == nil {
		return args
	}
	args = append(args, "--reasoning-budget", fmt.Sprintf("%d", *budget))
	if message != "" {
		args = append(args, "--reasoning-budget-message", message)
	}
	return args
}

func appendMmprojArgs(args []string, mmprojPath string, extraArgs []string) []string {
	if mmprojPath == "" {
		return args
	}
	if hasMatchingExtraArg(extraArgs, "mmproj") {
		return args
	}
	return append(args, "--mmproj", mmprojPath)
}
