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

package cachekey

import (
	"reflect"
	"testing"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestReferencedKeys(t *testing.T) {
	metal := inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{
		Source:   "hf://org/metal",
		Files:    []string{"a.gguf"},
		Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "metal"},
	}}
	singleFile := inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{Source: "hf://org/single"}}
	multiFile := inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{
		Source: "hf://org/repo", Files: []string{"a.gguf", "b.gguf"},
	}}
	sameSource := *multiFile.DeepCopy()
	fromStatus := inferencev1alpha1.Model{
		Spec:   inferencev1alpha1.ModelSpec{Source: "https://example.com/m.gguf"},
		Status: inferencev1alpha1.ModelStatus{CacheKey: "0123456789abcdef"},
	}

	got := ReferencedKeys([]inferencev1alpha1.Model{metal, singleFile, multiFile, sameSource, fromStatus})
	want := map[string]bool{Compute("hf://org/repo"): true, "0123456789abcdef": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReferencedKeys = %v, want %v", got, want)
	}
	if got := ReferencedKeys(nil); len(got) != 0 {
		t.Errorf("ReferencedKeys(nil) = %v, want empty", got)
	}
}

func TestOrphaned(t *testing.T) {
	live := Compute("hf://org/live")
	gone := Compute("hf://org/gone")
	other := Compute("hf://org/other")
	names := []string{"_runtime-cache", gone, live, "lost+found", "0123456789ABCDEF", other, "abc"}

	orphans, skipped := Orphaned(names, map[string]bool{live: true})
	if want := []string{gone, other}; !reflect.DeepEqual(orphans, want) {
		t.Errorf("orphans = %v, want %v", orphans, want)
	}
	if want := []string{"_runtime-cache", "lost+found", "0123456789ABCDEF", "abc"}; !reflect.DeepEqual(skipped, want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}

	// With no Model at all every cache-key directory is orphaned, and what is
	// not a cache-key directory is still left alone.
	orphans, skipped = Orphaned(names, nil)
	if want := []string{gone, live, other}; !reflect.DeepEqual(orphans, want) {
		t.Errorf("orphans with no Models = %v, want %v", orphans, want)
	}
	if len(skipped) != 4 {
		t.Errorf("skipped with no Models = %v, want 4 names", skipped)
	}

	if orphans, skipped := Orphaned(nil, map[string]bool{live: true}); orphans != nil || skipped != nil {
		t.Errorf("Orphaned(nil) = %v, %v, want nil, nil", orphans, skipped)
	}
}

func TestLocalCopyKey(t *testing.T) {
	model := func(source, accelerator string) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{Source: source}}
		if accelerator != "" {
			m.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: accelerator}
		}
		return m
	}
	for name, tc := range map[string]struct {
		model *inferencev1alpha1.Model
		want  string
	}{
		"absolute path":      {model("/models/a.gguf", ""), Compute("/models/a.gguf")},
		"file URL":           {model("file:///models/a.gguf", "cuda"), Compute("file:///models/a.gguf")},
		"file URL, any case": {model("FILE:///models/a.gguf", ""), Compute("FILE:///models/a.gguf")},
		"remote":             {model("https://example.com/a.gguf", ""), ""},
		"hf repo":            {model("hf://org/repo", ""), ""},
		"relative path":      {model("models/a.gguf", ""), ""},
		"metal":              {model("/models/a.gguf", "metal"), ""},
		"nil":                {nil, ""},
	} {
		if got := LocalCopyKey(tc.model); got != tc.want {
			t.Errorf("%s: LocalCopyKey = %q, want %q", name, got, tc.want)
		}
	}
}
