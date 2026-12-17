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

package router

import (
	"slices"
	"testing"
)

func TestResidentSetKeep(t *testing.T) {
	// The sets of #2669: large uses both GPUs and leaves room for speech;
	// large-one-gpu, medium and speech fit together.
	issueSets := [][]string{{"large", "speech"}, {"large-one-gpu", "medium", "speech"}}
	size := map[string]int{"speech": 2}

	tests := []struct {
		name      string
		sets      [][]string
		target    string
		residents []string
		busy      []string
		want      []string
		probes    bool
	}{
		{
			name:      "no sets unloads every resident",
			target:    "medium",
			residents: []string{"large"},
		},
		{
			name:      "a set naming target and resident keeps it",
			sets:      issueSets,
			target:    "speech",
			residents: []string{"large"},
			want:      []string{"large"},
			probes:    true,
		},
		{
			name:      "only the residents that share the set stay",
			sets:      issueSets,
			target:    "medium",
			residents: []string{"large", "speech"},
			want:      []string{"speech"},
		},
		{
			name:      "a target no set names keeps nothing",
			sets:      [][]string{{"a", "b"}},
			target:    "c",
			residents: []string{"a", "b"},
		},
		{
			name:      "the set unloading fewer members wins",
			sets:      [][]string{{"t", "a"}, {"t", "speech"}},
			target:    "t",
			residents: []string{"a", "speech"},
			want:      []string{"speech"},
			probes:    true,
		},
		{
			name:      "ties go to the first set",
			sets:      [][]string{{"t", "a"}, {"t", "b"}},
			target:    "t",
			residents: []string{"a", "b"},
			want:      []string{"a"},
			probes:    true,
		},
		{
			name:      "a set that unloads nothing busy beats a cheaper one",
			sets:      [][]string{{"t", "speech"}, {"t", "a"}},
			target:    "t",
			residents: []string{"a", "speech"},
			busy:      []string{"a"},
			want:      []string{"a"},
			probes:    true,
		},
		{
			name:      "when every set unloads something busy the fewest members still win",
			sets:      [][]string{{"t", "a"}, {"t", "speech"}},
			target:    "t",
			residents: []string{"a", "speech"},
			busy:      []string{"a", "speech"},
			want:      []string{"speech"},
			probes:    true,
		},
		{
			name:      "sets that unload the same residents are not probed",
			sets:      [][]string{{"t", "a"}, {"t", "a", "x"}},
			target:    "t",
			residents: []string{"a", "b"},
			want:      []string{"a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probed := false
			got := ResidentSetKeep(tt.sets, tt.target, tt.residents,
				func(u string) int {
					if n, ok := size[u]; ok {
						return n
					}
					return 1
				},
				func(u string) bool {
					probed = true
					return slices.Contains(tt.busy, u)
				})
			if !slices.Equal(got, tt.want) {
				t.Errorf("keep = %v, want %v", got, tt.want)
			}
			if probed != tt.probes {
				t.Errorf("busy probed = %v, want %v", probed, tt.probes)
			}
		})
	}
}
