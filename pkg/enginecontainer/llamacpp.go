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

// Package enginecontainer builds the container an InferenceService's engine
// runs in: its image, command, args and env. The controller renders it into
// a Pod's serving container and the metal-agent runs it in a VM
// (spec.executor: vz), so both import it rather than keeping two copies.
package enginecontainer

import (
	"fmt"
	"strings"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// Listener is where the engine accepts connections.
type Listener struct {
	// Port is the TCP port, bound on spec.bindAddress ("::" when unset).
	Port int32
	// UnixSocketPath, when set, replaces the TCP listener: llama-server
	// listens on a --host that ends in .sock.
	UnixSocketPath string
}

// GPU is the GPU the engine container gets.
type GPU struct {
	// Present is true when the container has a GPU, through a device-plugin
	// count, DRA resource claims or the VM's Metal device.
	Present bool
	// Count is the number of GPUs the layers are split across.
	Count int32
}

// LlamaCppArgs renders llama-server's argv. modelPath, draftPath and
// mmprojPath are paths inside the container; "" omits the draft and the
// projector. Warnings name spec fields that were skipped because
// spec.extraArgs already sets their flag.
func LlamaCppArgs(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	modelPath, draftPath, mmprojPath string,
	gpu GPU,
	listener Listener,
) (args []string, warnings []error) {
	args = []string{"--model", modelPath}

	// BindAddress: default "::" (dual-stack wildcard, #972/#973). Skip if
	// user already set --host in extraArgs (extraArgs wins).
	if listener.UnixSocketPath == "" {
		args = append(args, "--port", fmt.Sprintf("%d", listener.Port))
	}
	if !HasFlag(isvc.Spec.ExtraArgs, "host") {
		host := listener.UnixSocketPath
		if host == "" {
			host = "::"
			if isvc.Spec.BindAddress != "" {
				host = isvc.Spec.BindAddress
			}
		}
		args = append(args, "--host", host)
	}

	// --alias: report a clean model ID from /v1/models instead of the on-disk
	// path, matching the SGLang backend's --served-model-name (#1894). Without
	// it llama.cpp reports the namespaced file path, which Open WebUI and other
	// OpenAI clients show verbatim, and which changes when a service moves
	// namespace. Skip if the user already set --alias in extraArgs.
	if servedName := ServedModelName(isvc, model); servedName != "" && !HasFlag(isvc.Spec.ExtraArgs, "alias") {
		args = append(args, "--alias", servedName)
	}

	if gpu.Present {
		layers := int32(99)
		if model.Spec.Hardware != nil && model.Spec.Hardware.GPU != nil && model.Spec.Hardware.GPU.Layers > 0 {
			layers = model.Spec.Hardware.GPU.Layers
		}
		args = append(args, "--n-gpu-layers", fmt.Sprintf("%d", layers))

		if gpu.Count > 1 {
			var sharding *inferencev1alpha1.GPUShardingSpec
			if model.Spec.Hardware != nil && model.Spec.Hardware.GPU != nil {
				sharding = model.Spec.Hardware.GPU.Sharding
			}
			splitMode := resolveSplitMode(sharding)
			args = append(args, "--split-mode", splitMode)

			// --tensor-split ratios only apply to layer/row modes, not none.
			if splitMode != splitModeNone {
				args = append(args, "--tensor-split", calculateTensorSplit(gpu.Count, sharding))
			}
		}
	}

	var err error
	args = appendContextSizeArgs(args, isvc.Spec.ContextSize)
	if args, err = appendRopeScalingArgs(args, isvc.Spec.RopeScaling, isvc.Spec.ExtraArgs); err != nil {
		warnings = append(warnings, err)
	}
	if args, err = appendParallelSlotsArgs(args, isvc.Spec.ParallelSlots, isvc.Spec.ExtraArgs); err != nil {
		warnings = append(warnings, err)
	}
	args = appendFlashAttentionArgs(args, isvc.Spec.FlashAttention, gpu.Present)
	args = appendJinjaArgs(args, isvc.Spec.Jinja)
	args = appendCacheTypeArgs(args,
		ResolveCacheType(isvc.Spec.CacheTypeCustomK, isvc.Spec.CacheTypeK),
		ResolveCacheType(isvc.Spec.CacheTypeCustomV, isvc.Spec.CacheTypeV))
	args = appendMoeCPUOffloadArgs(args, isvc.Spec.MoeCPUOffload)
	args = appendMoeCPULayersArgs(args, isvc.Spec.MoeCPULayers)
	args = appendNoKvOffloadArgs(args, isvc.Spec.NoKvOffload)
	args = appendTensorOverrideArgs(args, isvc.Spec.TensorOverrides)
	args = appendBatchSizeArgs(args, isvc.Spec.BatchSize)
	args = appendUBatchSizeArgs(args, isvc.Spec.UBatchSize)
	args = appendNoWarmupArgs(args, isvc.Spec.NoWarmup)
	args = appendSpeculativeDecodingArgs(args, isvc.Spec.SpeculativeDecoding, draftPath)
	args = appendReasoningBudgetArgs(args, isvc.Spec.ReasoningBudget, isvc.Spec.ReasoningBudgetMessage)
	args = appendMmprojArgs(args, mmprojPath, isvc.Spec.ExtraArgs)
	args = appendMetadataOverrideArgs(args, isvc.Spec.MetadataOverrides)
	args = appendModeArgs(args, isvc.Spec.Mode, isvc.Spec.ExtraArgs,
		embeddingPoolingDefault(model, isvc.Spec.MetadataOverrides))
	args = appendLlamaCppLoraArgs(args, isvc.Spec.LoraAdapters, isvc.Spec.ExtraArgs)
	if len(isvc.Spec.ExtraArgs) > 0 {
		args = append(args, isvc.Spec.ExtraArgs...)
	}

	// Enable Prometheus metrics endpoint on llama.cpp, unless the user already
	// asked for it in ExtraArgs. Appending unconditionally emitted
	// "--metrics --metrics" (#1384); llama.cpp tolerates the repeat, but the
	// operator should not be delegating its own flag decisions to the
	// runtime's last-flag-wins semantics.
	if !HasFlag(isvc.Spec.ExtraArgs, "metrics") {
		args = append(args, "--metrics")
	}

	return args, warnings
}

// ServedModelName is the model ID the engine reports: spec.modelRef, else the
// Model's name, else "".
func ServedModelName(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) string {
	if isvc.Spec.ModelRef != "" {
		return isvc.Spec.ModelRef
	}
	if model != nil {
		return model.Name
	}
	return ""
}

// HasFlag reports whether args carry any of the named flags, in either the
// "--name value" or "--name=value" form. A name without a leading "-" gets
// "--".
func HasFlag(args []string, names ...string) bool {
	for _, name := range names {
		flag := name
		if !strings.HasPrefix(flag, "-") {
			flag = "--" + flag
		}
		for _, v := range args {
			if v == flag || strings.HasPrefix(v, flag+"=") {
				return true
			}
		}
	}
	return false
}
