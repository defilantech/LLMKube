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
	"reflect"
	"slices"
	"testing"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/gguf"
)

// containsArg reports whether args has flag, followed by value unless value
// is "".
func containsArg(args []string, flag, value string) bool {
	for i, a := range args {
		if a != flag {
			continue
		}
		if value == "" {
			return true
		}
		if i+1 < len(args) && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestAppendSpeculativeDecodingArgs(t *testing.T) {
	n := func(i int32) *int32 { return &i }
	p := func(f float64) *float64 { return &f }

	cases := []struct {
		name      string
		spec      *inferencev1alpha1.SpeculativeDecodingSpec
		draftPath string
		want      []string
	}{
		{name: "nil spec emits nothing", spec: nil, want: nil},
		{
			name: "disabled alias emits nothing",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{Type: "disabled"},
			want: nil,
		},
		{
			name: "none emits nothing",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{Type: "none"},
			want: nil,
		},
		{
			name: "mtp alias resolves to draft-mtp and takes no -md",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{Type: "mtp"},
			want: []string{"--spec-type", "draft-mtp"},
		},
		{
			name: "draft alias resolves to draft-simple and takes -md",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{
				Type: "draft", DraftModelRef: "d",
			},
			draftPath: "/models/d/model.gguf",
			want:      []string{"--spec-type", "draft-simple", "-md", "/models/d/model.gguf"},
		},
		{
			name: "literal draft-dspark passes through with every knob",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{
				Type: "draft-dspark", DraftModelRef: "d", NDraftMax: n(3), PMin: p(0),
			},
			draftPath: "/models/d/model.gguf",
			want: []string{
				"--spec-type", "draft-dspark",
				"-md", "/models/d/model.gguf",
				"--spec-draft-n-max", "3",
				"--spec-draft-p-min", "0",
			},
		},
		{
			name: "ngram type passes through and takes no -md even if a path is present",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{
				Type: "ngram-cache", NDraftMax: n(2),
			},
			draftPath: "/models/stale/model.gguf",
			want:      []string{"--spec-type", "ngram-cache", "--spec-draft-n-max", "2"},
		},
		{
			name:      "mtp alias with no draft takes no -md",
			spec:      &inferencev1alpha1.SpeculativeDecodingSpec{Type: "mtp"},
			draftPath: "",
			want:      []string{"--spec-type", "draft-mtp"},
		},
		{
			name:      "literal draft-mtp with no draft takes no -md",
			spec:      &inferencev1alpha1.SpeculativeDecodingSpec{Type: "draft-mtp"},
			draftPath: "",
			want:      []string{"--spec-type", "draft-mtp"},
		},
		{
			name: "literal draft-mtp with a resolved draft emits -md",
			spec: &inferencev1alpha1.SpeculativeDecodingSpec{
				Type: "draft-mtp", DraftModelRef: "d",
			},
			draftPath: "/models/d/model.gguf",
			want:      []string{"--spec-type", "draft-mtp", "-md", "/models/d/model.gguf"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := appendSpeculativeDecodingArgs(nil, tc.spec, tc.draftPath)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("args = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppendModeArgs(t *testing.T) {
	t.Run("embedding leaves pooling to model metadata", func(t *testing.T) {
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeEmbedding, nil, "")
		if !containsArg(args, "--embedding", "") || slices.Contains(args, "--pooling") {
			t.Fatalf("expected --embedding without --pooling: %v", args)
		}
	})
	t.Run("embedding adds the default pooling it is given (#2580)", func(t *testing.T) {
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeEmbedding, nil, gguf.DefaultEmbeddingPooling)
		if !containsArg(args, "--pooling", "last") {
			t.Fatalf("expected --pooling last: %v", args)
		}
	})
	t.Run("extraArgs pooling wins over the default", func(t *testing.T) {
		for _, extra := range [][]string{{"--pooling", "mean"}, {"--pooling=cls"}} {
			args := appendModeArgs(nil, inferencev1alpha1.ServingModeEmbedding, extra, gguf.DefaultEmbeddingPooling)
			if slices.Contains(args, "--pooling") {
				t.Fatalf("extraArgs %v: expected no appended --pooling, got %v", extra, args)
			}
		}
	})
	t.Run("rerank keeps rank pooling whatever the default", func(t *testing.T) {
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeRerank, nil, gguf.DefaultEmbeddingPooling)
		if !containsArg(args, "--pooling", "rank") || containsArg(args, "--pooling", "last") {
			t.Fatalf("expected only --pooling rank: %v", args)
		}
	})
	t.Run("chat adds nothing whatever the default", func(t *testing.T) {
		if args := appendModeArgs(nil, inferencev1alpha1.ServingModeChat, nil, gguf.DefaultEmbeddingPooling); len(args) != 0 {
			t.Fatalf("chat mode should append nothing, got %v", args)
		}
	})
	t.Run("rerank adds --reranking, --embedding and rank pooling", func(t *testing.T) {
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeRerank, nil, "")
		if !containsArg(args, "--reranking", "") || !containsArg(args, "--embedding", "") ||
			!containsArg(args, "--pooling", "rank") {
			t.Fatalf("missing rerank flags: %v", args)
		}
	})
	t.Run("does not duplicate flags already in extraArgs", func(t *testing.T) {
		extra := []string{"--embedding", "--pooling", "cls", "--cache-ram", "0"}
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeEmbedding, extra, "")
		if len(args) != 0 {
			t.Fatalf("expected no appended flags when extraArgs already set them, got %v", args)
		}
	})
	t.Run("chat adds nothing", func(t *testing.T) {
		if args := appendModeArgs(nil, inferencev1alpha1.ServingModeChat, nil, ""); len(args) != 0 {
			t.Fatalf("chat mode should append nothing, got %v", args)
		}
	})
	t.Run("embedding sets --cache-ram 0", func(t *testing.T) {
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeEmbedding, nil, "")
		if !containsArg(args, "--cache-ram", "0") {
			t.Fatalf("embedding mode should set --cache-ram 0, got %v", args)
		}
	})
	t.Run("rerank sets --cache-ram 0", func(t *testing.T) {
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeRerank, nil, "")
		if !containsArg(args, "--cache-ram", "0") {
			t.Fatalf("rerank mode should set --cache-ram 0, got %v", args)
		}
	})
	t.Run("does not override user --cache-ram in extraArgs", func(t *testing.T) {
		extra := []string{"--cache-ram", "512"}
		args := appendModeArgs(nil, inferencev1alpha1.ServingModeEmbedding, extra, "")
		if containsArg(args, "--cache-ram", "0") {
			t.Fatalf("should not override user --cache-ram, got %v", args)
		}
	})
}

func TestEmbeddingPoolingDefault(t *testing.T) {
	model := func(pooling, arch string) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{}
		m.Status.GGUF = &inferencev1alpha1.GGUFMetadata{PoolingType: pooling, Architecture: arch}
		return m
	}
	for _, tc := range []struct {
		name      string
		model     *inferencev1alpha1.Model
		overrides []string
		want      string
	}{
		{"GGUF without pooling_type", model(gguf.PoolingTypeUnspecified, "qwen3"), nil, "last"},
		{"recorded mean", model("mean", "bert"), nil, ""},
		{"recorded none", model("none", "llama"), nil, ""},
		{"metadata from an older controller", model("", "llama"), nil, ""},
		{"no GGUF metadata", &inferencev1alpha1.Model{}, nil, ""},
		{"no Model", nil, nil, ""},
		{"an override sets this architecture's pooling_type", model(gguf.PoolingTypeUnspecified, "bert"),
			[]string{"bert.pooling_type=int:1"}, ""},
		{"an override names another architecture", model(gguf.PoolingTypeUnspecified, "bert"),
			[]string{"llama.pooling_type=int:1"}, "last"},
		{"an override only sets the classifier's pooling", model(gguf.PoolingTypeUnspecified, "bert"),
			[]string{"bert.classifier.pooling_type=int:2"}, "last"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := embeddingPoolingDefault(tc.model, tc.overrides); got != tc.want {
				t.Errorf("embeddingPoolingDefault = %q, want %q", got, tc.want)
			}
		})
	}
}
