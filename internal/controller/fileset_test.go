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
	"reflect"
	"testing"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestResolveFileSet(t *testing.T) {
	cases := []struct {
		name         string
		files        []string
		mmproj       string
		repoFiles    []string
		destinations map[string]inferencev1alpha1.CacheDestPath
		want         *StagingPlan
		wantErr      bool
	}{
		{name: "empty returns nil"},
		{
			name:      "single explicit file",
			files:     []string{"model.gguf"},
			repoFiles: []string{"model.gguf"},
			want:      &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf"}},
		},
		{
			name:      "subdirectory preserved",
			files:     []string{"MTP/weights.gguf"},
			repoFiles: []string{"MTP/weights.gguf"},
			want:      &StagingPlan{Primary: "MTP/weights.gguf", Files: []string{"MTP/weights.gguf"}},
		},
		{
			name:      "mmproj appended to union",
			files:     []string{"model.gguf"},
			mmproj:    "mmproj-F16.gguf",
			repoFiles: []string{"model.gguf", "mmproj-F16.gguf"},
			want:      &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf", "mmproj-F16.gguf"}, Mmproj: "mmproj-F16.gguf", MmprojDest: "mmproj-F16.gguf"},
		},
		{
			name:      "mmproj deduped",
			files:     []string{"model.gguf", "mmproj-F16.gguf"},
			mmproj:    "mmproj-F16.gguf",
			repoFiles: []string{"model.gguf", "mmproj-F16.gguf"},
			want:      &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf", "mmproj-F16.gguf"}, Mmproj: "mmproj-F16.gguf", MmprojDest: "mmproj-F16.gguf"},
		},
		{
			name:      "primary glob matches one",
			files:     []string{"model-00001*.gguf", "model-0000*-of-00004.gguf"},
			repoFiles: []string{"model-00001-of-00004.gguf", "model-00002-of-00004.gguf"},
			want:      &StagingPlan{Primary: "model-00001-of-00004.gguf", Files: []string{"model-00001-of-00004.gguf", "model-00002-of-00004.gguf"}},
		},
		{
			name:      "primary glob matches multiple",
			files:     []string{"model-*.gguf"},
			repoFiles: []string{"model-a.gguf", "model-b.gguf"},
			wantErr:   true,
		},
		{
			name:      "primary glob matches zero",
			files:     []string{"missing*.gguf"},
			repoFiles: []string{"model.gguf"},
			wantErr:   true,
		},
		{
			name:      "mmproj missing from repo list",
			files:     []string{"model.gguf"},
			mmproj:    "missing-mmproj.gguf",
			repoFiles: []string{"model.gguf"},
			wantErr:   true,
		},
		{
			name:    "rejects empty entry",
			files:   []string{""},
			wantErr: true,
		},
		{
			name:    "rejects absolute path",
			files:   []string{"/models/model.gguf"},
			wantErr: true,
		},
		{
			name:    "rejects path escape",
			files:   []string{"../model.gguf"},
			wantErr: true,
		},
		{
			name:      "rejects invalid glob pattern",
			files:     []string{"model[.gguf"},
			repoFiles: []string{"model[.gguf"},
			wantErr:   true,
		},
		// A secondary glob that matches zero repo files is not an error.
		// The user may declare a pattern that applies only to certain repos,
		// and the controller may validate before HF listing completes.
		{
			name:      "secondary glob matching zero is accepted",
			files:     []string{"model.gguf", "shard-*.gguf"},
			repoFiles: []string{"model.gguf"},
			want:      &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf"}},
		},
		// When repoFileList is nil or empty, existence validation is skipped
		// for exact paths. The controller may call ResolveFileSet without
		// an HF file listing.
		{
			name:  "nil repo list skips exact path validation",
			files: []string{"model.gguf"},
			want:  &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf"}},
		},
		{
			name:    "mmproj rejects absolute path",
			files:   []string{"model.gguf"},
			mmproj:  "/models/mmproj.gguf",
			wantErr: true,
		},
		{
			name:    "mmproj rejects path escape",
			files:   []string{"model.gguf"},
			mmproj:  "../mmproj.gguf",
			wantErr: true,
		},
		{
			name:      "mmproj accepts empty string with files set",
			files:     []string{"model.gguf"},
			mmproj:    "",
			repoFiles: []string{"model.gguf"},
			want:      &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf"}},
		},
		{
			name:    "glob rejected when repoFileList is nil (production path)",
			files:   []string{"*.gguf"},
			wantErr: true,
		},
		{
			name:    "glob bracket rejected when repoFileList is nil",
			files:   []string{"model-[0-9].gguf"},
			wantErr: true,
		},
		{
			name:    "glob question mark rejected when repoFileList is nil",
			files:   []string{"model-?.gguf"},
			wantErr: true,
		},
		{
			name:      "glob expands when repoFileList is provided",
			files:     []string{"model-??.gguf"},
			repoFiles: []string{"model-01.gguf", "mmproj.gguf"},
			want:      &StagingPlan{Primary: "model-01.gguf", Files: []string{"model-01.gguf"}},
		},
		// spec.fileDestinations (#2654): the destination replaces the derived
		// path, and the rename rides in Sources so the renderer can still
		// build the fetch URL from the original source path.
		{
			name:         "destination renames a repo file",
			files:        []string{"weights/model.gguf", "vision/mmproj.gguf"},
			mmproj:       "vision/mmproj.gguf",
			repoFiles:    []string{"weights/model.gguf", "vision/mmproj.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"weights/model.gguf": "model.gguf", "vision/mmproj.gguf": "mmproj.gguf"},
			want: &StagingPlan{
				Primary: "model.gguf", Files: []string{"model.gguf", "mmproj.gguf"},
				Sources: map[string]string{"model.gguf": "weights/model.gguf", "mmproj.gguf": "vision/mmproj.gguf"},
				Mmproj:  "vision/mmproj.gguf", MmprojDest: "mmproj.gguf",
			},
		},
		{
			name:         "destination equal to derived path keeps the plan identical",
			files:        []string{"model.gguf"},
			repoFiles:    []string{"model.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"model.gguf": "model.gguf"},
			want:         &StagingPlan{Primary: "model.gguf", Files: []string{"model.gguf"}},
		},
		{
			name:         "renamed URL entry stages under its destination",
			files:        []string{"https://huggingface.co/org/repo/resolve/main/vision/mmproj.gguf"},
			repoFiles:    nil,
			destinations: map[string]inferencev1alpha1.CacheDestPath{"https://huggingface.co/org/repo/resolve/main/vision/mmproj.gguf": "mmproj.gguf"},
			want: &StagingPlan{
				Primary: "mmproj.gguf", Files: []string{"mmproj.gguf"},
				Sources: map[string]string{"mmproj.gguf": "https://huggingface.co/org/repo/resolve/main/vision/mmproj.gguf"},
			},
		},
		{
			name:         "destination colliding with another file's derived path is rejected",
			files:        []string{"a/model.gguf", "b.gguf"},
			repoFiles:    []string{"a/model.gguf", "b.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"a/model.gguf": "b.gguf"},
			wantErr:      true,
		},
		{
			name:         "two destinations naming one path are rejected",
			files:        []string{"a.gguf", "b.gguf"},
			repoFiles:    []string{"a.gguf", "b.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"a.gguf": "same.gguf", "b.gguf": "same.gguf"},
			wantErr:      true,
		},
		{
			name:         "mmproj destination colliding with a file is rejected",
			files:        []string{"model.gguf"},
			mmproj:       "vision/mmproj.gguf",
			repoFiles:    []string{"model.gguf", "vision/mmproj.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"vision/mmproj.gguf": "model.gguf"},
			wantErr:      true,
		},
		{
			name:         "destination staging a file where another file needs a directory is rejected",
			files:        []string{"a.gguf", "sub/b.gguf"},
			repoFiles:    []string{"a.gguf", "sub/b.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"a.gguf": "sub"},
			wantErr:      true,
		},
		{
			name:      "file staged where another file's derived path needs a directory is rejected",
			files:     []string{"sub", "sub/b.gguf"},
			repoFiles: []string{"sub", "sub/b.gguf"},
			wantErr:   true,
		},
		{
			name:         "destination with traversal is rejected",
			files:        []string{"model.gguf"},
			repoFiles:    []string{"model.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"model.gguf": "../escape.gguf"},
			wantErr:      true,
		},
		{
			name:         "absolute destination is rejected",
			files:        []string{"model.gguf"},
			repoFiles:    []string{"model.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"model.gguf": "/models/model.gguf"},
			wantErr:      true,
		},
		{
			name:         "destination key that is not a staged file is rejected",
			files:        []string{"model.gguf"},
			repoFiles:    []string{"model.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"missing.gguf": "model.gguf"},
			wantErr:      true,
		},
		{
			name:         "glob entry with destinations is rejected",
			files:        []string{"model-*.gguf"},
			repoFiles:    []string{"model-01.gguf"},
			destinations: map[string]inferencev1alpha1.CacheDestPath{"model-*.gguf": "model.gguf"},
			wantErr:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveFileSet(tc.files, tc.mmproj, tc.repoFiles, tc.destinations)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ResolveFileSet() error = %v; wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ResolveFileSet() = %#v; want %#v", got, tc.want)
			}
		})
	}
}

func TestStagedCachePath(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"model.gguf", "/models/cache/model.gguf"},
		{"MTP/model.gguf", "/models/cache/MTP/model.gguf"},
	}
	for _, tc := range cases {
		if got := stagedCachePath("/models/cache", tc.input); got != tc.want {
			t.Fatalf("stagedCachePath(%q) = %q; want %q", tc.input, got, tc.want)
		}
	}
}

func TestResolveFileSet_MultipleRepositories(t *testing.T) {
	const external = "https://huggingface.co/Comfy-Org/gemma-4/resolve/main/text_encoders/encoder.safetensors"
	plan, err := ResolveFileSet([]string{"model.safetensors", external}, "", []string{"model.safetensors"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan.Files, []string{"model.safetensors", "text_encoders/encoder.safetensors"}) {
		t.Fatalf("staged files = %v", plan.Files)
	}
}

func TestStagingPlanFetchURL(t *testing.T) {
	const base = "https://huggingface.co/org/repo/resolve/main/"
	plan := &StagingPlan{
		Files: []string{"model.gguf", "mmproj.gguf", "encoder.safetensors"},
		Sources: map[string]string{
			"mmproj.gguf":         "vision/mmproj.gguf",
			"encoder.safetensors": "https://huggingface.co/other/repo/resolve/main/encoder.safetensors",
		},
	}
	cases := []struct{ name, file, want string }{
		{"no explicit source resolves against base", "model.gguf", base + "model.gguf"},
		{"renamed repo path resolves against base", "mmproj.gguf", base + "vision/mmproj.gguf"},
		{"absolute source is used as-is", "encoder.safetensors", "https://huggingface.co/other/repo/resolve/main/encoder.safetensors"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := plan.fetchURL(tc.file, base); got != tc.want {
				t.Fatalf("fetchURL(%q) = %q; want %q", tc.file, got, tc.want)
			}
		})
	}
}

func TestStagingPlanOriginNames(t *testing.T) {
	plan := &StagingPlan{
		Files: []string{"model.gguf", "mmproj.gguf", "encoder.safetensors", "plain.gguf"},
		Sources: map[string]string{
			"mmproj.gguf":         "vision/mmproj.gguf",
			"encoder.safetensors": "https://huggingface.co/org/repo/resolve/main/vision/encoder.safetensors",
		},
	}
	want := []string{"model.gguf", "vision/mmproj.gguf", "vision/encoder.safetensors", "plain.gguf"}
	if got := plan.originNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("originNames() = %v; want %v", got, want)
	}
}
