//go:build !darwin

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
	"testing"

	"github.com/defilantech/llmkube/pkg/metalnode"
)

// TestKeepAwake_NoOpOffMacOS: off macOS the agent has no power assertion, so
// --keep-awake holds and reports nothing.
func TestKeepAwake_NoOpOffMacOS(t *testing.T) {
	if assertion := newPowerAssertion(); assertion != nil {
		t.Fatalf("newPowerAssertion() = %T, want nil off macOS", assertion)
	}
	a := NewMetalAgent(MetalAgentConfig{KeepAwake: metalnode.KeepAwakeAlways,
		MemoryProvider: &mockMemoryProvider{totalBytes: 1 << 30}})
	a.updateKeepAwake()
	if mode, prevented := a.keepAwakeReport(); mode != "" || prevented {
		t.Errorf("report = %q/%t off macOS, want empty/false", mode, prevented)
	}
}
