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

package agent

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/controller"
)

func TestBuildLlamaServerArgs_LoraAdaptersParity(t *testing.T) {
	scale := 0.5
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime: "llamacpp",
			LoraAdapters: []inferencev1alpha1.LlamaCppLoRAAdapter{
				{Path: "/loras/a"},
				{Path: "/loras/b", Scale: &scale},
			},
		},
	}
	model := &inferencev1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}}
	metalArgs := buildLlamaServerArgs("/models/m", 8000, buildExecutorConfig(isvc, model, executorBaseConfig{}))
	controllerArgs := (&controller.LlamaCppBackend{}).BuildArgs(isvc, model, "/models/m", "", 8000)

	for name, args := range map[string][]string{"metal": metalArgs, "controller": controllerArgs} {
		if !containsFlagPair(args, "--lora", "/loras/a") {
			t.Errorf("%s missing --lora /loras/a: %v", name, args)
		}
		if !containsFlagPair(args, "--lora-scaled", "/loras/b:0.5") {
			t.Errorf("%s missing --lora-scaled /loras/b:0.5: %v", name, args)
		}
	}
	for _, flag := range []string{"--lora", "--lora-scaled"} {
		if !slices.Contains(metalArgs, flag) || !slices.Contains(controllerArgs, flag) {
			t.Errorf("%s must appear on both builders: metal=%v controller=%v", flag, metalArgs, controllerArgs)
		}
	}
}

func TestBuildLlamaServerArgs_LoraAdaptersExtraArgsGuard(t *testing.T) {
	scale := 0.5
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"--lora suppresses typed list", []string{"--lora", "/custom"}},
		{"--lora-scaled suppresses typed list", []string{"--lora-scaled", "/custom:0.5"}},
		{"inline --lora suppresses typed list", []string{"--lora=/custom"}},
		{"inline --lora-scaled suppresses typed list", []string{"--lora-scaled=/custom:0.5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:   "llamacpp",
					ExtraArgs: tc.extra,
					LoraAdapters: []inferencev1alpha1.LlamaCppLoRAAdapter{
						{Path: "/loras/op"},
						{Path: "/loras/op-scaled", Scale: &scale},
					},
				},
			}
			model := &inferencev1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}}
			args := buildLlamaServerArgs("/models/m", 8000, buildExecutorConfig(isvc, model, executorBaseConfig{}))
			if slices.Contains(args, "/loras/op") || slices.Contains(args, "/loras/op-scaled:0.5") {
				t.Fatalf("typed loraAdapters emitted despite extraArgs guard: %v", args)
			}
			if countFlagOccurrences(args, "--lora")+countFlagOccurrences(args, "--lora-scaled") != 1 {
				t.Fatalf("adapter flag count != 1, want only the user's extraArgs: %v", args)
			}
		})
	}
}

func countFlagOccurrences(args []string, flag string) int {
	n := 0
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			n++
		}
	}
	return n
}

func containsFlagPair(args []string, flag, value string) bool {
	if value == "" {
		return slices.Contains(args, flag)
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestComputeSpecHash_LoraAdaptersChangeHash(t *testing.T) {
	base := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp"},
	}
	withLoRA := base.DeepCopy()
	withLoRA.Spec.LoraAdapters = []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/loras/a"}}
	if computeSpecHash(base) == computeSpecHash(withLoRA) {
		t.Error("adding spec.loraAdapters did not change the metal spec hash")
	}

	scaleA := 0.5
	scaleB := 0.25
	a := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:      "llamacpp",
			LoraAdapters: []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/loras/a", Scale: &scaleA}},
		},
	}
	b := a.DeepCopy()
	b.Spec.LoraAdapters[0].Scale = &scaleB
	if computeSpecHash(a) == computeSpecHash(b) {
		t.Error("changing only scale did not change the metal spec hash")
	}
}
