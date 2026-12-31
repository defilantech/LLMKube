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

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestMetalJoinPreservesLaunchAgentPlistSymlink pins #2698: when the
// LaunchAgent plist is a symlink (including a relative or chained symlink to a
// dotfiles repository), join writes atomically through the symlink into its
// target, preserves the symlink entry itself, and leave unlinks only the
// symlink without deleting the dotfiles target.
func TestMetalJoinPreservesLaunchAgentPlistSymlink(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	mac := newFakeMac(t)
	paths := mac.paths()
	joinString, _ := issueJoinString(t, ns)

	dotfilesDir := filepath.Join(mac.home, "dotfiles", "macos")
	if err := os.MkdirAll(dotfilesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfilesDir, "com.llmkube.metal-agent.plist")
	// Seed a prior join-written plist with a custom --model-store so we verify
	// join reads through the symlink, preserves custom args, and writes back
	// through the symlink without needing --force.
	seed, err := renderMetalAgentPlist([]string{
		mac.agentBin,
		"--kubeconfig", paths.Kubeconfig,
		"--namespace", ns,
		"--node-name", "mac-a",
		"--model-store", "/Volumes/FastSSD/models",
	}, mac.home, paths.Log, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, seed, 0o644); err != nil { //nolint:gosec // G306: a plist
		t.Fatal(err)
	}

	// Chain through an intermediate relative symlink to verify multi-hop and
	// relative symlink resolution.
	intermediate := filepath.Join(mac.home, "dotfiles", "active.plist")
	if err := os.Symlink(filepath.Join("macos", "com.llmkube.metal-agent.plist"), intermediate); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Plist), 0o755); err != nil {
		t.Fatal(err)
	}
	relToIntermediate, err := filepath.Rel(filepath.Dir(paths.Plist), intermediate)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relToIntermediate, paths.Plist); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0")
	if err != nil {
		t.Fatalf("join with symlinked plist: %v\n%s", err, stderr)
	}

	// LaunchAgents entry must remain a symlink pointing to the exact same link target.
	linfo, err := os.Lstat(paths.Plist)
	if err != nil {
		t.Fatalf("lstat %s: %v", paths.Plist, err)
	}
	if linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s was replaced with a regular file (mode %v); want symlink preserved", paths.Plist, linfo.Mode())
	}
	if gotLink, err := os.Readlink(paths.Plist); err != nil || gotLink != relToIntermediate {
		t.Errorf("readlink %s = %q, %v; want %q", paths.Plist, gotLink, err, relToIntermediate)
	}

	// The dotfiles target must contain the newly written plist with preserved --model-store.
	gotRaw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read dotfiles target %s: %v", target, err)
	}
	if !isJoinPlist(gotRaw) {
		t.Errorf("dotfiles target missing join marker")
	}
	if !strings.Contains(string(gotRaw), "/Volumes/FastSSD/models") {
		t.Errorf("dotfiles target lost custom --model-store:\n%s", gotRaw)
	}

	// Log output should name the resolved target and no temp files should linger.
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, paths.Plist+" -> "+resolvedTarget) {
		t.Errorf("stderr did not note write-through target %s -> %s:\n%s", paths.Plist, resolvedTarget, stderr)
	}
	if entries, err := os.ReadDir(dotfilesDir); err != nil || len(entries) != 1 {
		t.Errorf("dotfiles dir entries = %v (err=%v); want only the target plist", entries, err)
	}
	if entries, err := os.ReadDir(filepath.Dir(paths.Plist)); err != nil || len(entries) != 1 {
		t.Errorf("LaunchAgents entries = %v (err=%v); want only the symlink", entries, err)
	}

	// leave must remove only the symlink in LaunchAgents and keep the dotfiles target intact.
	if _, _, err := runMetal(t, "leave"); err != nil {
		t.Fatalf("leave: %v", err)
	}
	if _, err := os.Lstat(paths.Plist); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("symlink %s after leave: %v, want removed", paths.Plist, err)
	}
	if afterLeave, err := os.ReadFile(target); err != nil || string(afterLeave) != string(gotRaw) {
		t.Errorf("dotfiles target after leave: err=%v, changed=%v; want untouched", err, string(afterLeave) != string(gotRaw))
	}
}

// TestMetalJoinPreflightRejectsBadPlistSymlinks verifies that dangling,
// non-regular, and unwritable symlink targets fail during preflight before the
// single-use join Secret is consumed.
func TestMetalJoinPreflightRejectsBadPlistSymlinks(t *testing.T) {
	_, c, ns := metalEnvtest(t)

	t.Run("dangling symlink", func(t *testing.T) {
		mac := newFakeMac(t)
		paths := mac.paths()
		joinString, _ := issueJoinString(t, ns)

		if err := os.MkdirAll(filepath.Dir(paths.Plist), 0o755); err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(mac.home, "dotfiles", "missing.plist")
		if err := os.Symlink(missing, paths.Plist); err != nil {
			t.Fatal(err)
		}

		_, _, err := runMetal(t, "join", joinString, "--wait", "0")
		if err == nil || !strings.Contains(err.Error(), "dangling symlink") {
			t.Fatalf("join on dangling symlink: err = %v, want dangling symlink error", err)
		}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "llmkube-metal-mac-a-join"},
			&corev1.Secret{}); err != nil {
			t.Errorf("refused join consumed the join Secret: %v", err)
		}
		if _, err := os.Lstat(paths.Plist); err != nil {
			t.Errorf("dangling symlink should be left untouched: %v", err)
		}
	})

	t.Run("symlink to directory", func(t *testing.T) {
		mac := newFakeMac(t)
		paths := mac.paths()
		joinString, _ := issueJoinString(t, ns)

		targetDir := filepath.Join(mac.home, "dotfiles", "not-a-file")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(paths.Plist), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetDir, paths.Plist); err != nil {
			t.Fatal(err)
		}

		_, _, err := runMetal(t, "join", joinString, "--wait", "0")
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("join on symlink to directory: err = %v, want not a regular file error", err)
		}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "llmkube-metal-mac-a-join"},
			&corev1.Secret{}); err != nil {
			t.Errorf("refused join consumed the join Secret: %v", err)
		}
	})

	t.Run("symlink to read-only target directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permission bits")
		}
		mac := newFakeMac(t)
		paths := mac.paths()
		joinString, _ := issueJoinString(t, ns)

		roDir := filepath.Join(mac.home, "nix-store-mock")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		roFile := filepath.Join(roDir, "com.llmkube.metal-agent.plist")
		if err := os.WriteFile(roFile, []byte("<plist>ro</plist>"), 0o444); err != nil { //nolint:gosec // ro fixture
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil { //nolint:gosec // G302: read-only dir fixture
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) }) //nolint:gosec // G302: restore test dir for cleanup

		if err := os.MkdirAll(filepath.Dir(paths.Plist), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(roFile, paths.Plist); err != nil {
			t.Fatal(err)
		}

		_, _, err := runMetal(t, "join", joinString, "--wait", "0", "--force")
		if err == nil || !strings.Contains(err.Error(), "not writable") {
			t.Fatalf("join on read-only symlink target: err = %v, want not writable error", err)
		}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "llmkube-metal-mac-a-join"},
			&corev1.Secret{}); err != nil {
			t.Errorf("refused join consumed the join Secret: %v", err)
		}
	})
}

// TestSystemdJoinPreservesUnitSymlink verifies Linux parity: a symlinked
// systemd user unit is written through to its target without replacing the
// symlink, and leave unlinks only the symlink.
func TestSystemdJoinPreservesUnitSymlink(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	lin := newFakeLinux(t)
	paths := lin.paths()
	joinString, _ := issueJoinString(t, ns)

	dotfilesDir := filepath.Join(lin.home, "dotfiles", "systemd")
	if err := os.MkdirAll(dotfilesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfilesDir, systemdAgentUnit)
	const seedUnit = "[Unit]\nDescription=custom\n"
	if err := os.WriteFile(target, []byte(seedUnit), 0o644); err != nil { //nolint:gosec // G306: systemd unit
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, paths.Unit); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0", "--force")
	if err != nil {
		t.Fatalf("linux join --force with symlinked unit: %v\n%s", err, stderr)
	}

	linfo, err := os.Lstat(paths.Unit)
	if err != nil {
		t.Fatalf("lstat %s: %v", paths.Unit, err)
	}
	if linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s was replaced with a regular file; want symlink preserved", paths.Unit)
	}
	gotRaw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read dotfiles unit target: %v", err)
	}
	if !strings.Contains(string(gotRaw), metalJoinUnitMarker) {
		t.Errorf("dotfiles unit target missing join marker:\n%s", gotRaw)
	}

	// leave removes only the symlink and preserves the dotfiles target.
	if _, _, err := runMetal(t, "leave"); err != nil {
		t.Fatalf("linux leave: %v", err)
	}
	if _, err := os.Lstat(paths.Unit); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unit symlink after leave: %v, want removed", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("dotfiles unit target missing after leave: %v", err)
	}
}

func TestSystemdJoinPreflightRejectsBadUnitSymlinks(t *testing.T) {
	_, c, ns := metalEnvtest(t)

	t.Run("dangling symlink", func(t *testing.T) {
		lin := newFakeLinux(t)
		paths := lin.paths()
		joinString, _ := issueJoinString(t, ns)

		if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(lin.home, "dotfiles", "missing.service"), paths.Unit); err != nil {
			t.Fatal(err)
		}

		_, _, err := runMetal(t, "join", joinString, "--wait", "0")
		if err == nil || !strings.Contains(err.Error(), "dangling symlink") {
			t.Fatalf("linux join on dangling unit symlink: err = %v, want dangling symlink error", err)
		}
		secretKey := types.NamespacedName{Namespace: ns, Name: "llmkube-metal-" + joinTestNode + "-join"}
		if err := c.Get(context.Background(), secretKey, &corev1.Secret{}); err != nil {
			t.Errorf("refused linux join consumed the join Secret: %v", err)
		}
	})

	t.Run("symlink to directory", func(t *testing.T) {
		lin := newFakeLinux(t)
		paths := lin.paths()
		joinString, _ := issueJoinString(t, ns)

		targetDir := filepath.Join(lin.home, "dotfiles", "not-a-unit")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetDir, paths.Unit); err != nil {
			t.Fatal(err)
		}

		_, _, err := runMetal(t, "join", joinString, "--wait", "0")
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("linux join on symlink to directory: err = %v, want not a regular file error", err)
		}
		secretKey := types.NamespacedName{Namespace: ns, Name: "llmkube-metal-" + joinTestNode + "-join"}
		if err := c.Get(context.Background(), secretKey, &corev1.Secret{}); err != nil {
			t.Errorf("refused linux join consumed the join Secret: %v", err)
		}
	})

	t.Run("symlink to read-only target directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permission bits")
		}
		lin := newFakeLinux(t)
		paths := lin.paths()
		joinString, _ := issueJoinString(t, ns)

		roDir := filepath.Join(lin.home, "nix-store-mock")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		roFile := filepath.Join(roDir, systemdAgentUnit)
		if err := os.WriteFile(roFile, []byte("[Unit]\n"), 0o444); err != nil { //nolint:gosec // ro fixture
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil { //nolint:gosec // G302: read-only dir fixture
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) }) //nolint:gosec // G302: restore test dir for cleanup

		if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(roFile, paths.Unit); err != nil {
			t.Fatal(err)
		}

		_, _, err := runMetal(t, "join", joinString, "--wait", "0", "--force")
		if err == nil || !strings.Contains(err.Error(), "not writable") {
			t.Fatalf("linux join on read-only symlink target: err = %v, want not writable error", err)
		}
		secretKey := types.NamespacedName{Namespace: ns, Name: "llmkube-metal-" + joinTestNode + "-join"}
		if err := c.Get(context.Background(), secretKey, &corev1.Secret{}); err != nil {
			t.Errorf("refused linux join consumed the join Secret: %v", err)
		}
	})
}

// TestSystemdLeaveOnDanglingUnitSymlinkRemovesCredentials pins that leave
// never requires the unit symlink target to exist or be writable: when the
// target is gone (e.g. a removed dotfiles file or GC'd store path), leave
// still cleans up the token and kubeconfig and leaves the dangling link alone.
func TestSystemdLeaveOnDanglingUnitSymlinkRemovesCredentials(t *testing.T) {
	lin := newFakeLinux(t)
	paths := lin.paths()

	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(lin.home, "dotfiles", "gone.service"), paths.Unit); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Token, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Kubeconfig, []byte("kc"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runMetal(t, "leave"); err != nil {
		t.Fatalf("linux leave with dangling unit symlink: %v\n%s", err, stderr)
	}
	for _, f := range []string{paths.Token, paths.Kubeconfig} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("credential %s after leave: %v, want removed", f, err)
		}
	}
	if _, err := os.Lstat(paths.Unit); err != nil {
		t.Errorf("dangling unit symlink after leave: %v, want still present", err)
	}
}
