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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateSegment(t *testing.T) {
	for _, key := range []string{"a3b8c9d4e5f67890", "a", "A.b_c-d", strings.Repeat("a", 63)} {
		if err := ValidateSegment(key); err != nil {
			t.Errorf("ValidateSegment(%q) = %v, want nil", key, err)
		}
	}
	invalid := []string{
		"", ".", "..", "../etc", "a/b", "/models/abc", "-rf", ".hidden", "a b", "a'b", "a\nb", strings.Repeat("a", 64),
	}
	for _, key := range invalid {
		if err := ValidateSegment(key); err == nil {
			t.Errorf("ValidateSegment(%q) = nil, want an error", key)
		}
	}
}

func TestIsKey(t *testing.T) {
	if key := Compute("https://example.com/model.gguf"); !IsKey(key) {
		t.Errorf("IsKey(%q) = false for a key Compute made", key)
	}
	// Each is a valid path segment, and none is a key the operator writes.
	notKeys := []string{"", "models", "lost+found", "ABCDEF0123456789", "0123456789abcde", "0123456789abcdef0", ".."}
	for _, key := range notKeys {
		if IsKey(key) {
			t.Errorf("IsKey(%q) = true", key)
		}
	}
}

// runScript runs a script under sh with the given PATH prefix and the
// termination message redirected to a file the test can read.
func runScript(t *testing.T, script, pathPrefix string) (out, message string, code int) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	msgFile := filepath.Join(t.TempDir(), "termination-log")
	cmd := exec.Command(sh, "-c", strings.ReplaceAll(script, "/dev/termination-log", msgFile))
	if pathPrefix != "" {
		cmd.Env = append(os.Environ(), "PATH="+pathPrefix+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	raw, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("run script: %v", err)
	}
	msg, _ := os.ReadFile(msgFile)
	return string(raw), string(msg), code
}

// cacheDir makes a cache directory with a file and a subdirectory in it.
func cacheDir(t *testing.T, root, key string) string {
	t.Helper()
	dir := filepath.Join(root, key)
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "model.gguf"), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(dir)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The reclaim Job's script removes each directory it is given and nothing
// else, and a directory that is already gone is not a failure.
func TestReclaimScriptRemovesOnlyTheGivenDirectories(t *testing.T) {
	root := t.TempDir()
	first, second, kept := cacheDir(t, root, "aaaa"), cacheDir(t, root, "bbbb"), cacheDir(t, root, "cccc")
	absent := filepath.ToSlash(filepath.Join(root, "dddd"))

	out, message, code := runScript(t, ReclaimScript([]string{first, absent, second}), "")
	if code != 0 || message != "" {
		t.Fatalf("exit %d, message %q, want a clean exit; output:\n%s", code, message, out)
	}
	if exists(first) || exists(second) {
		t.Errorf("a given directory survived; output:\n%s", out)
	}
	if !exists(kept) || !exists(root) {
		t.Errorf("the script removed a directory it was not given")
	}
	for _, want := range []string{"gone " + first, "gone " + absent, "gone " + second} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// When a directory cannot be removed (files another uid owns) the script goes
// on to the others, exits 1, and leaves what is left in the termination
// message. An rm that does nothing stands in for the permission error.
func TestReclaimScriptReportsWhatItCouldNotRemove(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on this machine")
	}
	root := t.TempDir()
	stuck := cacheDir(t, root, "aaaa")
	bin := fakeRmDir(t)
	absent := filepath.ToSlash(filepath.Join(root, "bbbb"))

	out, message, code := runScript(t, ReclaimScript([]string{stuck, absent}), bin)
	if code != 1 {
		t.Fatalf("exit %d, want 1; output:\n%s", code, out)
	}
	if message != "left behind: "+stuck {
		t.Errorf("termination message = %q, want %q", message, "left behind: "+stuck)
	}
	for _, want := range []string{"still " + stuck, "gone " + absent, "Permission denied"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// fakeRmDir is a directory holding an rm that fails without removing
// anything, to put first on PATH: it stands in for a permission error, which
// a test running as root cannot produce with file modes.
func fakeRmDir(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	fakeRm := "#!/bin/sh\necho 'rm: Permission denied' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "rm"), []byte(fakeRm), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// The CLI's remove script stops with exit 1 at a path rm could not remove and
// does not report it removed.
func TestRemoveScriptFailsWhenRmFails(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on this machine")
	}
	stuck := cacheDir(t, t.TempDir(), "aaaa")
	out, _, code := runScript(t, RemoveScript([]string{stuck}), fakeRmDir(t))
	if code != 1 || strings.Contains(out, "removed "+stuck) {
		t.Errorf("exit %d, output %q; want exit 1 and no removed line", code, out)
	}
}

// The CLI's two scripts keep the output the CLI parses.
func TestRemoveAndStillPresentScripts(t *testing.T) {
	root := t.TempDir()
	there := cacheDir(t, root, "aaaa")
	absent := filepath.ToSlash(filepath.Join(root, "bbbb"))

	out, _, code := runScript(t, StillPresentScript([]string{there, absent}), "")
	if code != 0 || strings.TrimSpace(out) != "still "+there {
		t.Errorf("StillPresentScript: exit %d, output %q, want %q", code, out, "still "+there)
	}
	out, _, code = runScript(t, RemoveScript([]string{there, absent}), "")
	if code != 0 || !strings.Contains(out, "removed "+there) || !strings.Contains(out, "absent "+absent) || exists(there) {
		t.Errorf("RemoveScript: exit %d, output %q, directory exists=%v", code, out, exists(there))
	}
}
