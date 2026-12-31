//go:build darwin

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
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// processAssertionTypes is the assertion types `pmset -g assertions` lists
// for this process under name.
func processAssertionTypes(t *testing.T, name string) []string {
	t.Helper()
	out, err := exec.Command("pmset", "-g", "assertions").Output()
	if err != nil {
		t.Fatalf("pmset -g assertions: %v", err)
	}
	owner := fmt.Sprintf("pid %d(", os.Getpid())
	suffix := fmt.Sprintf(" named: %q", name)
	var assertionTypes []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, owner) || !strings.HasSuffix(line, suffix) {
			continue
		}
		fields := strings.Fields(strings.TrimSuffix(line, suffix))
		assertionTypes = append(assertionTypes, fields[len(fields)-1])
	}
	slices.Sort(assertionTypes)
	return assertionTypes
}

// TestIOKitPowerAssertionHoldRenameRelease takes real IOKit assertions and
// reads them back from powerd: both types under the name given, renamed in
// place, and gone after Release.
func TestIOKitPowerAssertionHoldRenameRelease(t *testing.T) {
	assertion := newPowerAssertion()
	t.Cleanup(func() { _ = assertion.Release() })
	want := []string{"PreventSystemSleep", "PreventUserIdleSystemSleep"}

	first := fmt.Sprintf("llmkube-metal-agent test %d: serving 1 model", os.Getpid())
	if err := assertion.Hold(first); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if got := processAssertionTypes(t, first); !slices.Equal(got, want) {
		t.Fatalf("assertions named %q = %v, want %v", first, got, want)
	}

	second := fmt.Sprintf("llmkube-metal-agent test %d: serving 2 models", os.Getpid())
	if err := assertion.Hold(second); err != nil {
		t.Fatalf("Hold (rename): %v", err)
	}
	if got := processAssertionTypes(t, second); !slices.Equal(got, want) {
		t.Errorf("assertions named %q after the rename = %v, want %v", second, got, want)
	}
	if got := processAssertionTypes(t, first); len(got) != 0 {
		t.Errorf("assertions still named %q after the rename: %v", first, got)
	}

	if err := assertion.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if got := processAssertionTypes(t, second); len(got) != 0 {
		t.Errorf("assertions named %q after Release: %v, want none", second, got)
	}
	if err := assertion.Release(); err != nil {
		t.Errorf("Release with none held: %v", err)
	}
}
