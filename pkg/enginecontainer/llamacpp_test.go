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

package enginecontainer

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestLlamaCppArgs_UnixSocketListenerReplacesPortAndHost(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{
		ModelRef: "qwen", BindAddress: "0.0.0.0", ContextSize: ptr.To[int32](4096),
	}}
	model := &inferencev1alpha1.Model{}
	model.Name = "qwen"

	args, warnings := LlamaCppArgs(isvc, model, "/models/qwen.gguf", "", "", GPU{Present: true, Count: 1},
		Listener{UnixSocketPath: VMGuestSocketPath})
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	want := []string{"--model", "/models/qwen.gguf", "--host", VMGuestSocketPath, "--alias", "qwen",
		"--n-gpu-layers", "99", "--ctx-size", "4096", "--metrics"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
}

func TestLlamaCppArgs_WarnsForSpecFieldsExtraArgsOverride(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{
		RopeScaling:   &inferencev1alpha1.RopeScalingSpec{Type: "yarn"},
		ParallelSlots: ptr.To[int32](2),
		ExtraArgs:     []string{"--rope-scaling", "linear", "--parallel=4"},
	}}
	_, warnings := LlamaCppArgs(isvc, &inferencev1alpha1.Model{}, "/m.gguf", "", "", GPU{}, Listener{Port: 8080})
	if len(warnings) != 2 || !strings.Contains(warnings[0].Error(), "ropeScaling") ||
		!strings.Contains(warnings[1].Error(), "parallelSlots") {
		t.Fatalf("warnings = %v, want the ropeScaling and parallelSlots skips", warnings)
	}
}

func TestCommandAndArgs(t *testing.T) {
	built := []string{"--model", "/m.gguf"}
	cases := []struct {
		name         string
		spec         inferencev1alpha1.InferenceServiceSpec
		builtCommand []string
		wantCommand  []string
		wantArgs     []string
	}{
		{name: "no command keeps the image entrypoint", wantArgs: built},
		{name: "spec.command replaces only the entrypoint of a runtime that builds none",
			spec: inferencev1alpha1.InferenceServiceSpec{
				Command: []string{"/app/llama-server"}, Args: []string{"ignored"},
			},
			wantCommand: []string{"/app/llama-server"}, wantArgs: built},
		{name: "a runtime's own command", builtCommand: []string{"vllm", "serve"},
			wantCommand: []string{"vllm", "serve"}, wantArgs: built},
		{name: "spec.command over a runtime's command takes spec.args and spec.extraArgs verbatim",
			spec: inferencev1alpha1.InferenceServiceSpec{Command: []string{"/launch"}, Args: []string{"a"},
				ExtraArgs: []string{"--x"}},
			builtCommand: []string{"vllm", "serve"},
			wantCommand:  []string{"/launch"}, wantArgs: []string{"a", "--x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			command, args := CommandAndArgs(&inferencev1alpha1.InferenceService{Spec: tc.spec}, tc.builtCommand, built)
			if !slices.Equal(command, tc.wantCommand) || !slices.Equal(args, tc.wantArgs) {
				t.Fatalf("CommandAndArgs = %v %v, want %v %v", command, args, tc.wantCommand, tc.wantArgs)
			}
		})
	}
}

func TestHasFlag(t *testing.T) {
	args := []string{"--host=::", "-sc", "x", "--alias", "a"}
	for _, tc := range []struct {
		names []string
		want  bool
	}{
		{[]string{"host"}, true},
		{[]string{"alias"}, true},
		{[]string{"speculative-config", "-sc"}, true},
		{[]string{"port"}, false},
		{[]string{"ho"}, false},
	} {
		if got := HasFlag(args, tc.names...); got != tc.want {
			t.Errorf("HasFlag(%v) = %v, want %v", tc.names, got, tc.want)
		}
	}
}
