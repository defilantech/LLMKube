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
	"fmt"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const llamaCppRuntimeName = "llamacpp"

// loraAdapterRuntime names the runtime LoRAAdapter supports for isvc. An unset
// runtime is the in-cluster default llama.cpp.
func loraAdapterRuntime(isvc *inferencev1alpha1.InferenceService) string {
	if isvc == nil || isvc.Spec.Runtime == "" {
		return llamaCppRuntimeName
	}
	return isvc.Spec.Runtime
}

// llamaCppEffectiveLoraPaths returns the adapter path to scale map llama.cpp
// will be started with: extraArgs owns the adapter flags when it carries
// --lora or --lora-scaled; otherwise the typed spec.loraAdapters list applies.
func llamaCppEffectiveLoraPaths(isvc *inferencev1alpha1.InferenceService) map[string]*float64 {
	out := map[string]*float64{}
	if hasMatchingExtraArg(isvc.Spec.ExtraArgs, "lora") || hasMatchingExtraArg(isvc.Spec.ExtraArgs, "lora-scaled") {
		for _, p := range llamaCppExtraLoraPaths(isvc.Spec.ExtraArgs) {
			out[p] = nil
		}
		return out
	}
	for _, a := range isvc.Spec.LoraAdapters {
		out[a.Path] = a.Scale
	}
	return out
}

func llamaCppExtraLoraPaths(extraArgs []string) []string {
	var paths []string
	for i := 0; i < len(extraArgs); i++ {
		flag := extraArgs[i]
		value := ""
		switch flag {
		case "--lora", "--lora-scaled":
			if i+1 < len(extraArgs) {
				value = extraArgs[i+1]
				i++
			}
		default:
			if rest, ok := strings.CutPrefix(flag, "--lora="); ok {
				value = rest
			} else if rest, ok := strings.CutPrefix(flag, "--lora-scaled="); ok {
				value = rest
			} else {
				continue
			}
		}
		scaled := strings.HasPrefix(flag, "--lora-scaled")
		for _, item := range strings.Split(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if scaled {
				parts := strings.Split(item, ":")
				if len(parts) != 2 {
					continue
				}
				item = parts[0]
			}
			paths = append(paths, item)
		}
	}
	return paths
}

// reconcileLlamaCppLoad reports whether the adapter is configured as a
// llama.cpp startup adapter. llama.cpp cannot load adapters dynamically, so the
// CR records configuration rather than observing a running process.
func (r *LoRAAdapterReconciler) reconcileLlamaCppLoad(
	ctx context.Context,
	_ ctrlLog,
	adapter *inferencev1alpha1.LoRAAdapter,
	isvc *inferencev1alpha1.InferenceService,
) (ctrl.Result, error) {
	before := adapter.DeepCopy().Status
	paths := llamaCppEffectiveLoraPaths(isvc)
	if scale, ok := paths[adapter.Spec.Path]; ok {
		adapter.Status.LoadedPath = adapter.Spec.Path
		scaleText := ""
		if scale != nil {
			scaleText = fmt.Sprintf(" (scale %s)", strconv.FormatFloat(*scale, 'f', -1, 64))
		}
		r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionTrue, LoRAReasonReconcileSuccess, "InferenceService exists and is llamacpp")
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionTrue, LoRAReasonStartupLoad,
			fmt.Sprintf("configured as a llama.cpp startup adapter at %q%s; applied when the pods start", adapter.Spec.Path, scaleText))
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionFalse, LoRAReasonReconcileSuccess, "no error")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
	}
	adapter.Status.LoadedPath = ""
	msg := fmt.Sprintf("llama.cpp cannot hot-load LoRA adapters: add %q to spec.loraAdapters or --lora/--lora-scaled in spec.extraArgs on "+
		"InferenceService/%s/%s, then restart its pods", adapter.Spec.Path, isvc.Namespace, isvc.Name)
	r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionTrue, LoRAReasonStartupOnly, "InferenceService exists and is llamacpp")
	r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonStartupOnly, msg)
	r.setCondition(adapter, LoRAConditionError, metav1.ConditionFalse, LoRAReasonStartupOnly, "adapter is not configured for startup loading")
	return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
}
