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

package modelfetch

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestVerifyPVC_Outcomes(t *testing.T) {
	body := []byte("pre-staged-weights")
	digest := digestOf(body)

	t.Run("a matching artifact verifies without writing", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "model.gguf")
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
		plan := Plan{Mode: ModeVerifyPVC, DestPath: path, SHA256: digest}
		stdout, _, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err != nil {
			t.Fatalf("verify failed: %v", err)
		}
		if !strings.Contains(stdout, "Model verified against spec.sha256") {
			t.Errorf("stdout = %q, want the verified line", stdout)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Errorf("the read-only mount gained %d sidecar(s)", len(entries)-1)
		}
	})

	t.Run("a missing artifact fails", func(t *testing.T) {
		plan := Plan{Mode: ModeVerifyPVC,
			DestPath: filepath.Join(t.TempDir(), "absent.gguf"), SHA256: digest}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("a missing pvc:// artifact must fail")
		}
		if !strings.Contains(stderr, "does not exist on the mounted volume") {
			t.Errorf("stderr = %q, want the missing-path line", stderr)
		}
	})

	t.Run("a directory fails", func(t *testing.T) {
		plan := Plan{Mode: ModeVerifyPVC, DestPath: t.TempDir(), SHA256: digest}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("a directory must fail")
		}
		if !strings.Contains(stderr, "is a directory, not a file") {
			t.Errorf("stderr = %q, want the directory line", stderr)
		}
	})

	t.Run("a mismatch fails without a marker", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "model.gguf")
		if err := os.WriteFile(path, []byte("other bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		plan := Plan{Mode: ModeVerifyPVC, DestPath: path, SHA256: digest}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("a digest mismatch must fail")
		}
		if !strings.Contains(stderr, "SHA256 mismatch for the pre-staged") {
			t.Errorf("stderr = %q, want the pre-staged mismatch line", stderr)
		}
		if _, err := os.Stat(RejectionMarkerPath(path, digest)); !os.IsNotExist(err) {
			t.Errorf("the verify wrote a rejection marker on a read-only mount (err %v)", err)
		}
	})

	t.Run("an unreadable artifact names the running uid", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-0000 file, so the unreadable branch cannot be reached")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "model.gguf")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // G302: a mode-000 file is the fixture, not a shipped file
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		plan := Plan{Mode: ModeVerifyPVC, DestPath: path, SHA256: digest}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("an unreadable artifact must fail")
		}
		if want := fmt.Sprintf("uid %d", os.Getuid()); !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", stderr, want)
		}
		if os.Getuid() != 101 && strings.Contains(stderr, "uid 101") {
			t.Errorf("stderr = %q; the message must name the running uid, not the shell's literal", stderr)
		}
	})
}

func TestFormatGroups(t *testing.T) {
	t.Run("the effective gid comes first", func(t *testing.T) {
		got := formatGroups(20, []int{12, 61})
		if len(got) != 3 || got[0] != "20" {
			t.Errorf("formatGroups = %v, want the effective gid first", got)
		}
	})
	t.Run("the effective gid is not repeated", func(t *testing.T) {
		got := formatGroups(20, []int{20, 12, 20})
		count := 0
		for _, g := range got {
			if g == "20" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("formatGroups = %v, want the effective gid once", got)
		}
		if len(got) != 2 {
			t.Errorf("formatGroups = %v, want 20 and 12", got)
		}
	})
}

func TestVerifyPrefetch_Outcomes(t *testing.T) {
	t.Run("every staged file present", func(t *testing.T) {
		dir := setupPrefetchDir(t, map[string][]byte{
			"a.bin":             []byte("primary"),
			"shards/b.bin":      []byte("shard"),
			"shards/deep/c.bin": []byte("nested"),
		})
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m",
			Files: []FileSpec{{Path: "a.bin"}, {Path: "shards/b.bin"}, {Path: "shards/deep/c.bin"}}}
		stdout, _, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err != nil {
			t.Fatalf("verify failed: %v", err)
		}
		if !strings.Contains(stdout, "Prefetched model files present under "+dir) {
			t.Errorf("stdout = %q, want the present line", stdout)
		}
	})

	t.Run("a missing file says missing", func(t *testing.T) {
		dir := setupPrefetchDir(t, map[string][]byte{"a.bin": []byte("primary")})
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m",
			Files: []FileSpec{{Path: "a.bin"}, {Path: "absent.bin"}}}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("a missing staged file must fail")
		}
		if !strings.Contains(stderr, "PrefetchedFilesMissing") {
			t.Errorf("stderr = %q, want the missing token", stderr)
		}
	})

	t.Run("an unsearchable directory says unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root searches a mode-0000 directory")
		}
		dir := setupPrefetchDir(t, map[string][]byte{"shards/b.bin": []byte("shard")})
		blocked := filepath.Join(dir, "shards")
		//nolint:gosec // G302: a mode-000 directory is the fixture
		if err := os.Chmod(blocked, 0o000); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // G302: restoring the fixture's mode so the temp dir can be removed
		t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m",
			Files: []FileSpec{{Path: "shards/b.bin"}}}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("an unreadable staged file must fail")
		}
		if !strings.Contains(stderr, "PrefetchedFilesUnreadable") {
			t.Errorf("stderr = %q, want the unreadable token", stderr)
		}
		if !strings.Contains(stderr, "blocked at: ") || !strings.Contains(stderr, blocked) {
			t.Errorf("stderr = %q, want the blocking path %s", stderr, blocked)
		}
		// id -G lists the effective gid first, then the supplementary
		// groups; the message follows it and never repeats the egid.
		groups := groupList(t, stderr)
		if len(groups) == 0 || groups[0] != strconv.Itoa(os.Getegid()) {
			t.Errorf("groups = %v, want the effective gid %d first", groups, os.Getegid())
		}
		egid := strconv.Itoa(os.Getegid())
		occurrences := 0
		for _, g := range groups {
			if g == egid {
				occurrences++
			}
		}
		if occurrences != 1 {
			t.Errorf("groups = %v, want the effective gid %s once", groups, egid)
		}
	})

	t.Run("an unreadable file says unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-0000 file")
		}
		dir := setupPrefetchDir(t, map[string][]byte{"a.bin": []byte("primary")})
		path := filepath.Join(dir, "a.bin")
		//nolint:gosec // G302: a mode-000 file is the fixture
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		//nolint:gosec // G302: restoring the fixture's mode so the temp dir can be removed
		t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m",
			Files: []FileSpec{{Path: "a.bin"}}}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("an unreadable staged file must fail")
		}
		if !strings.Contains(stderr, "PrefetchedFilesUnreadable") {
			t.Errorf("stderr = %q, want the unreadable token", stderr)
		}
	})

	t.Run("a pinned primary verifies its digest", func(t *testing.T) {
		body := []byte("primary")
		dir := setupPrefetchDir(t, map[string][]byte{"a.bin": body})
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m",
			DestPath: filepath.Join(dir, "a.bin"), SHA256: digestOf(body),
			Files: []FileSpec{{Path: "a.bin"}}}
		stdout, _, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err != nil {
			t.Fatalf("verify failed: %v", err)
		}
		if !strings.Contains(stdout, "Prefetched model verified against spec.sha256") {
			t.Errorf("stdout = %q, want the digest-verified line", stdout)
		}
	})

	t.Run("a pinned primary with the wrong digest fails", func(t *testing.T) {
		dir := setupPrefetchDir(t, map[string][]byte{"a.bin": []byte("primary")})
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m",
			DestPath: filepath.Join(dir, "a.bin"), SHA256: digestOf([]byte("other")),
			Files: []FileSpec{{Path: "a.bin"}}}
		_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("a wrong prefetched digest must fail")
		}
		if !strings.Contains(stderr, "SHA256 mismatch for the prefetched") {
			t.Errorf("stderr = %q, want the prefetched mismatch line", stderr)
		}
	})

	t.Run("an empty file list fails", func(t *testing.T) {
		dir := setupPrefetchDir(t, nil)
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir, ModelName: "m"}
		_, _, err := runMultiPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("verify-prefetch with no files must fail")
		}
		if !strings.Contains(err.Error(), "at least one file") {
			t.Errorf("error = %v, want the empty-file-list message", err)
		}
	})

	t.Run("a plan without a model name fails", func(t *testing.T) {
		dir := setupPrefetchDir(t, nil)
		plan := Plan{Mode: ModeVerifyPrefetch, CacheDir: dir}
		if _, _, err := runMultiPlan(t, plan, &fakeFS{known: true}); err == nil {
			t.Fatal("a verify-prefetch plan without a model name must fail")
		}
	})
}

// groupList pulls the "(groups: a b c)" list out of a prefetch diagnostic.
func groupList(t *testing.T, stderr string) []string {
	t.Helper()
	const marker = "(groups: "
	start := strings.Index(stderr, marker)
	if start < 0 {
		return nil
	}
	rest := stderr[start+len(marker):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return nil
	}
	return strings.Fields(rest[:end])
}

// setupPrefetchDir builds a prefetch cache dir one level under its mount, the
// layout the controller produces.
func setupPrefetchDir(t *testing.T, files map[string][]byte) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "cache-key")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// prepFS records the ownership calls cache-prep makes.
type prepFS struct {
	fakeFS
	info      os.FileInfo
	chownPath string
	chownUID  int
	chownGID  int
	chmodPath string
	chmodMode os.FileMode
}

func (p *prepFS) Chown(path string, uid, gid int) error {
	p.chownPath, p.chownUID, p.chownGID = path, uid, gid
	return nil
}

func (p *prepFS) Chmod(path string, mode os.FileMode) error {
	p.chmodPath, p.chmodMode = path, mode
	return nil
}

func (p *prepFS) Stat(string) (os.FileInfo, error) { return p.info, nil }

// modeInfo is a FileInfo with a chosen mode, so a case can present the setgid
// bit a kubelet puts on an fsGroup volume's directories.
type modeInfo struct {
	os.FileInfo
	mode os.FileMode
}

func (m modeInfo) Mode() os.FileMode { return m.mode }
func (m modeInfo) IsDir() bool       { return m.mode.IsDir() }

func TestCachePrep_ChownAndChmod(t *testing.T) {
	dir, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a known fsGroup gets 0:group and the group bits", func(t *testing.T) {
		fs := &prepFS{fakeFS: fakeFS{known: true}, info: dir}
		plan := Plan{Mode: ModeCachePrep, PrepPath: "/models", PrepFSGroup: 7, PrepOwnerUID: 65532}
		if _, _, err := runMultiPlan(t, plan, fs); err != nil {
			t.Fatalf("cache-prep failed: %v", err)
		}
		if fs.chownPath != "/models" || fs.chownUID != 0 || fs.chownGID != 7 {
			t.Errorf("chown = %s %d:%d, want /models 0:7", fs.chownPath, fs.chownUID, fs.chownGID)
		}
		if fs.chmodPath != "/models" || fs.chmodMode != 0o775 {
			t.Errorf("chmod = %s %04o, want /models 0775", fs.chmodPath, fs.chmodMode)
		}
	})

	t.Run("no fsGroup gets the downloader's uid and 0770", func(t *testing.T) {
		fs := &prepFS{fakeFS: fakeFS{known: true}, info: dir}
		plan := Plan{Mode: ModeCachePrep, PrepPath: "/models", PrepOwnerUID: 65532}
		if _, _, err := runMultiPlan(t, plan, fs); err != nil {
			t.Fatalf("cache-prep failed: %v", err)
		}
		if fs.chownPath != "/models" || fs.chownUID != 65532 || fs.chownGID != 0 {
			t.Errorf("chown = %s %d:%d, want /models 65532:0", fs.chownPath, fs.chownUID, fs.chownGID)
		}
		if fs.chmodPath != "/models" || fs.chmodMode != 0o770 {
			t.Errorf("chmod = %s %04o, want /models 0770", fs.chmodPath, fs.chmodMode)
		}
	})

	t.Run("a plan without a path uses the mount root", func(t *testing.T) {
		fs := &prepFS{fakeFS: fakeFS{known: true}, info: dir}
		if _, _, err := runMultiPlan(t, Plan{Mode: ModeCachePrep, PrepOwnerUID: 1}, fs); err != nil {
			t.Fatalf("cache-prep failed: %v", err)
		}
		if fs.chownPath != defaultPrepPath {
			t.Errorf("chown path = %q, want %q", fs.chownPath, defaultPrepPath)
		}
	})

	t.Run("a setgid directory keeps the bit", func(t *testing.T) {
		// The kubelet mounts an fsGroup volume with S_ISGID on its
		// directories. The shell's chmod g+rwX only adds bits, so the
		// replacement must not rewrite the mode from its permission bits.
		info := modeInfo{FileInfo: dir, mode: os.ModeDir | os.ModeSetgid | 0o755}
		fs := &prepFS{fakeFS: fakeFS{known: true}, info: info}
		plan := Plan{Mode: ModeCachePrep, PrepPath: "/models", PrepFSGroup: 7, PrepOwnerUID: 65532}
		if _, _, err := runMultiPlan(t, plan, fs); err != nil {
			t.Fatalf("cache-prep failed: %v", err)
		}
		want := os.ModeSetgid | 0o775
		if fs.chmodMode != want {
			t.Errorf("chmod mode = %v (%04o), want %v (%04o); setgid was dropped",
				fs.chmodMode, fs.chmodMode.Perm(), want, want.Perm())
		}
	})
}

func TestHelperModes_DoneAndFail(t *testing.T) {
	t.Run("done prints the success line", func(t *testing.T) {
		stdout, stderr, err := runMultiPlan(t, Plan{Mode: ModeDone}, &fakeFS{known: true})
		if err != nil {
			t.Fatalf("done failed: %v", err)
		}
		if stdout != "prefetch complete\n" {
			t.Errorf("stdout = %q, want the success line", stdout)
		}
		if stderr != "" {
			t.Errorf("stderr = %q, want none", stderr)
		}
	})

	t.Run("fail prints the message verbatim and exits non-zero", func(t *testing.T) {
		message := "ERROR: InvalidFileSet - model spec.files/spec.mmproj configuration is invalid."
		stdout, stderr, err := runMultiPlan(t,
			Plan{Mode: ModeFail, FailMessage: message}, &fakeFS{known: true})
		if err == nil {
			t.Fatal("fail must return a non-nil error")
		}
		if stderr != message+"\n" {
			t.Errorf("stderr = %q, want exactly the message, once: %q", stderr, message)
		}
		if stdout != "" {
			t.Errorf("stdout = %q, want none", stdout)
		}
	})

	t.Run("fail without a message fails validation", func(t *testing.T) {
		if _, _, err := runMultiPlan(t, Plan{Mode: ModeFail}, &fakeFS{known: true}); err == nil {
			t.Fatal("a fail plan without a message must be rejected")
		}
	})
}
