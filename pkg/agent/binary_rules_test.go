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
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/defilantech/llmkube/pkg/agent/policy"
)

// systemShell is /bin/sh resolved, a program in a system binary directory
// on every host the tests run on.
func systemShell(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Skipf("no /bin/sh: %v", err)
	}
	return resolved
}

func TestRefusedBinaryDirectories(t *testing.T) {
	linux := refusedBinaryDirectories("linux")
	if !slices.Equal(linux, []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin"}) {
		t.Errorf("linux refused directories = %v", linux)
	}
	darwin := refusedBinaryDirectories("darwin")
	if !slices.Equal(darwin, []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin", "/System", "/Library/Apple"}) {
		t.Errorf("darwin refused directories = %v", darwin)
	}
}

func TestBinaryRules_ResolvesOnPath(t *testing.T) {
	rules, dir := fakeProgramRules(t, "strata")
	got, err := rules.resolve("strata")
	want, _ := filepath.EvalSymlinks(filepath.Join(dir, "strata"))
	if err != nil || got != want {
		t.Fatalf("resolve(strata) = %q, %v; want %q", got, err, want)
	}
	if _, err := rules.resolve("missing"); !errors.Is(err, errBinaryNotOnPath) {
		t.Errorf("resolve(missing) = %v, want errBinaryNotOnPath", err)
	}
}

func TestBinaryRules_RefusesASystemDirectory(t *testing.T) {
	shell := systemShell(t)
	rules := newBinaryRules(goruntime.GOOS, policy.Roots{})
	rules.lookPath = func(string) (string, error) { return "/bin/sh", nil }
	_, err := rules.resolve("sh")
	var refused *BinaryRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("resolve(sh) = %v, want a BinaryRefusedError", err)
	}
	if refused.Binary != "sh" || refused.ResolvedPath != shell ||
		!strings.Contains(err.Error(), `binary "sh" resolves to `+shell) ||
		!strings.Contains(err.Error(), "--allowed-binary-roots") {
		t.Errorf("refusal %q, want it to name the binary, the path %s and the flag", err, shell)
	}
}

// TestBinaryRules_FollowsSymlinksIntoASystemDirectory: a program outside the
// system directories that links into one is refused by where it resolves.
func TestBinaryRules_FollowsSymlinksIntoASystemDirectory(t *testing.T) {
	systemShell(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "engine")
	if err := os.Symlink("/bin/sh", link); err != nil {
		t.Fatal(err)
	}
	rules := newBinaryRules(goruntime.GOOS, policy.Roots{})
	rules.lookPath = func(string) (string, error) { return link, nil }
	var refused *BinaryRefusedError
	if _, err := rules.resolve("engine"); !errors.As(err, &refused) {
		t.Fatalf("resolve(engine -> /bin/sh) = %v, want a BinaryRefusedError", err)
	}
}

func TestBinaryRules_AllowedRootsAddADirectoryBack(t *testing.T) {
	shell := systemShell(t)
	roots, err := ParseAllowedBinaryRoots([]string{filepath.Dir(shell)}, goruntime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	rules := newBinaryRules(goruntime.GOOS, roots)
	rules.lookPath = func(string) (string, error) { return "/bin/sh", nil }
	if got, err := rules.resolve("sh"); err != nil || got != shell {
		t.Fatalf("resolve(sh) with %s allowed = %q, %v; want %s", filepath.Dir(shell), got, err, shell)
	}
}

func TestBinaryRules_ZeroValueRefusesSystemDirectories(t *testing.T) {
	systemShell(t)
	var rules binaryRules
	rules.lookPath = func(string) (string, error) { return "/bin/sh", nil }
	var refused *BinaryRefusedError
	if _, err := rules.resolve("sh"); !errors.As(err, &refused) {
		t.Fatalf("zero-value rules resolve(sh) = %v, want a BinaryRefusedError", err)
	}
}

func TestBinaryRules_RefusesANameWithADirectory(t *testing.T) {
	rules, _ := fakeProgramRules(t, "strata")
	for _, name := range []string{"/usr/bin/sh", "./strata", "bin/strata", "{modelPath}", ""} {
		if _, err := rules.resolve(name); err == nil || !strings.Contains(err.Error(), "bare program name") {
			t.Errorf("resolve(%q) = %v, want a bare program name refusal", name, err)
		}
	}
}

// TestBinaryRules_AgentBinaryIsItself: the agent's own name resolves to the
// running binary, whatever $PATH holds, and runs only as its probe command.
func TestBinaryRules_AgentBinaryIsItself(t *testing.T) {
	rules, dir := fakeProgramRules(t)
	rules.lookPath = func(string) (string, error) { return "/bin/sh", nil }
	got, err := rules.checkCommand([]string{agentBinaryName, ProbeCommand, ProbeChatCommand})
	if err != nil || got != filepath.Join(dir, "agent-self") {
		t.Fatalf("checkCommand(agent probe chat) = %q, %v; want the agent's own binary", got, err)
	}
	for _, command := range [][]string{{agentBinaryName}, {agentBinaryName, "stop-engines"}} {
		if _, err := rules.checkCommand(command); err == nil ||
			!strings.Contains(err.Error(), "only as \"llmkube-metal-agent probe\"") {
			t.Errorf("checkCommand(%q) = %v, want the probe-only refusal", command, err)
		}
	}
}

func TestParseAllowedBinaryRoots(t *testing.T) {
	shell := systemShell(t)
	if _, err := ParseAllowedBinaryRoots([]string{filepath.Dir(shell), " "}, goruntime.GOOS); err != nil {
		t.Errorf("a system directory was refused: %v", err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ entry, want string }{
		{"usr/bin", "must be an absolute path"},
		{"/no/such/dir", "no such file or directory"},
		{file, "is not a directory"},
		{t.TempDir(), "is outside the system binary directories"},
	} {
		if _, err := ParseAllowedBinaryRoots([]string{tc.entry}, goruntime.GOOS); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParseAllowedBinaryRoots(%q) = %v, want %q", tc.entry, err, tc.want)
		}
	}
}

// TestRefusedDirectory_LinuxHostAgent: on a Linux host agent (a Raspberry Pi
// whose user manager puts ~/.local/bin first on $PATH), a program under the
// user's home or /usr/local/bin is outside the system directories, and one
// under /usr/bin or /bin is not.
func TestRefusedDirectory_LinuxHostAgent(t *testing.T) {
	rules := binaryRules{refusedDirectories: refusedBinaryDirectories("linux")}
	for _, program := range []string{"/home/pi/.local/bin/laya-hailo10h", "/usr/local/bin/laya-hailo10h",
		"/usr/binaries/engine", "/opt/bin/engine"} {
		if dir := rules.refusedDirectory(program); dir != "" {
			t.Errorf("%s is refused as inside %s", program, dir)
		}
	}
	for program, want := range map[string]string{"/usr/bin/python3": "/usr/bin", "/bin/sh": "/bin",
		"/usr/sbin/sshd": "/usr/sbin", "/sbin/init": "/sbin"} {
		if dir := rules.refusedDirectory(program); dir != want {
			t.Errorf("%s: refused directory %q, want %q", program, dir, want)
		}
	}
}
