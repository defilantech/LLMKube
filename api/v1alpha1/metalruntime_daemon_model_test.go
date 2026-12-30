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

package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMetalRuntimeDaemonModelID(t *testing.T) {
	for _, tc := range []struct {
		source string
		files  []string
		want   string
	}{
		{"hf://bartowski/Qwen-Test-GGUF/Qwen-Test-Q4_K_M.gguf", nil, "hf:bartowski/Qwen-Test-GGUF/Qwen-Test-Q4_K_M.gguf"},
		{"HF://bartowski/Qwen-Test-GGUF/Qwen-Test-Q4_K_M.gguf", nil, "hf:bartowski/Qwen-Test-GGUF/Qwen-Test-Q4_K_M.gguf"},
		{"hf://owner/repo/sub/dir/model-00001-of-00002.gguf", nil, "hf:owner/repo/sub/dir/model-00001-of-00002.gguf"},
		{"hf://owner/repo", []string{"model.Q4_K_M.gguf", "mmproj.gguf"}, "hf:owner/repo/model.Q4_K_M.gguf"},
		{"hf://owner/repo@0123abc", []string{"/model.gguf"}, "hf:owner/repo/model.gguf"},
		{"hf://owner//repo/model.gguf", nil, "hf:owner/repo/model.gguf"},
		{"hf://owner/repo", nil, "glimmer"},
		{"hf://owner", nil, "glimmer"},
		{"https://huggingface.co/owner/repo/resolve/main/model.gguf", nil, "glimmer"},
		{"/models/glimmer.gguf", nil, "glimmer"},
		{"", nil, "glimmer"},
	} {
		model := &Model{ObjectMeta: metav1.ObjectMeta{Name: "glimmer"}, Spec: ModelSpec{Source: tc.source, Files: tc.files}}
		if got := MetalRuntimeDaemonModelID(model); got != tc.want {
			t.Errorf("source %q files %q: daemon model id %q, want %q", tc.source, tc.files, got, tc.want)
		}
	}
	if got := MetalRuntimeDaemonModelID(nil); got != "" {
		t.Errorf("nil Model: %q, want empty", got)
	}
}
