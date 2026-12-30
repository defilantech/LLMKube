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
	"testing"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestCalculateTensorSplit(t *testing.T) {
	cases := []struct {
		name     string
		gpuCount int32
		sharding *inferencev1alpha1.GPUShardingSpec
		want     string
	}{
		{"single GPU", 1, nil, ""},
		{"zero GPUs", 0, nil, ""},
		{"2 GPUs", 2, nil, "1,1"},
		{"4 GPUs", 4, nil, "1,1,1,1"},
		{"8 GPUs", 8, nil, "1,1,1,1,1,1,1,1"},
		{"sharding without a layer split", 2, &inferencev1alpha1.GPUShardingSpec{Strategy: "layer"}, "1,1"},
		{"equal layer ranges", 2,
			&inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"0-19", "20-39"}}, "1,1"},
		{"unequal layer ranges", 2,
			&inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"0-24", "25-39"}}, "5,3"},
		{"three-way unequal split", 3,
			&inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"0-15", "16-31", "32-39"}}, "2,2,1"},
		{"layer split count differs from GPU count", 4,
			&inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"0-19", "20-39"}}, "1,1,1,1"},
		{"invalid range format", 2,
			&inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"invalid", "also-bad"}}, "1,1"},
		{"backwards range", 2,
			&inferencev1alpha1.GPUShardingSpec{Strategy: "layer", LayerSplit: []string{"20-0", "0-19"}}, "1,1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := calculateTensorSplit(tc.gpuCount, tc.sharding); got != tc.want {
				t.Fatalf("calculateTensorSplit(%d) = %q, want %q", tc.gpuCount, got, tc.want)
			}
		})
	}
}

func TestResolveSplitMode(t *testing.T) {
	cases := []struct {
		name     string
		sharding *inferencev1alpha1.GPUShardingSpec
		want     string
	}{
		{"nil sharding", nil, "layer"},
		{"empty strategy", &inferencev1alpha1.GPUShardingSpec{}, "layer"},
		{"layer strategy", &inferencev1alpha1.GPUShardingSpec{Strategy: "layer"}, "layer"},
		{"tensor strategy", &inferencev1alpha1.GPUShardingSpec{Strategy: "tensor"}, "row"},
		{"row strategy", &inferencev1alpha1.GPUShardingSpec{Strategy: "row"}, "row"},
		{"none strategy", &inferencev1alpha1.GPUShardingSpec{Strategy: "none"}, "none"},
		{"pipeline strategy", &inferencev1alpha1.GPUShardingSpec{Strategy: "pipeline"}, "layer"},
		{"unknown strategy", &inferencev1alpha1.GPUShardingSpec{Strategy: "bogus"}, "layer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveSplitMode(tc.sharding); got != tc.want {
				t.Fatalf("resolveSplitMode() = %q, want %q", got, tc.want)
			}
		})
	}
}
