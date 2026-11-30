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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testDigest = "a1b2c3d4e5f60718293a4b5c6d7e8f901a2b3c4d5e6f708192a3b4c5d6e7f809"

// TestStampContract pins the cross-writer sidecar contract: the stamp triple
// the generated shell's llmkube_stamp_sha256 writes and llmkube_check_sha256
// reads (internal/controller/model_storage.go:943), its atomic write and the
// mode it applies, and the name of the staged-size record.
func TestStampContract(t *testing.T) {
	t.Run("format", func(t *testing.T) {
		file := writeTestFile(t, []byte("stamped-bytes"))
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		got := StampValue(strings.ToUpper(testDigest), fi)
		want := testDigest + " " + strconv.FormatInt(fi.Size(), 10) + " " + strconv.FormatInt(fi.ModTime().Unix(), 10)
		if got != want {
			t.Errorf("StampValue = %q, want %q", got, want)
		}
		if strings.HasSuffix(got, "\n") {
			t.Errorf("StampValue = %q, want no trailing newline", got)
		}
		if got := StampPath(file); got != file+".sha256" {
			t.Errorf("StampPath = %q, want %q", got, file+".sha256")
		}
	})

	t.Run("write-read-match", func(t *testing.T) {
		file := writeTestFile(t, []byte("stamped-bytes"))
		if err := WriteStamp(file, testDigest, 0o644); err != nil {
			t.Fatalf("WriteStamp: %v", err)
		}
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if got := ReadStamp(file); got != StampValue(testDigest, fi) {
			t.Errorf("ReadStamp = %q, want %q", got, StampValue(testDigest, fi))
		}
		if ok, err := StampMatchesExact(file, testDigest); err != nil || !ok {
			t.Errorf("StampMatchesExact = (%v, %v), want (true, nil)", ok, err)
		}
		// A case-variant pin still matches: the value is lowercased when written.
		if ok, err := StampMatchesExact(file, strings.ToUpper(testDigest)); err != nil || !ok {
			t.Errorf("StampMatchesExact(upper) = (%v, %v), want (true, nil)", ok, err)
		}
	})

	t.Run("mode", func(t *testing.T) {
		file := writeTestFile(t, []byte("stamped-bytes"))
		if err := WriteStamp(file, testDigest, 0o644); err != nil {
			t.Fatalf("WriteStamp: %v", err)
		}
		fi, err := os.Stat(StampPath(file))
		if err != nil {
			t.Fatalf("stat stamp: %v", err)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Errorf("shared stamp mode = %o, want 644", fi.Mode().Perm())
		}
		if err := WriteStamp(file, testDigest, 0o600); err != nil {
			t.Fatalf("WriteStamp: %v", err)
		}
		fi, err = os.Stat(StampPath(file))
		if err != nil {
			t.Fatalf("stat stamp: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("agent stamp mode = %o, want 600", fi.Mode().Perm())
		}
	})

	t.Run("paths", func(t *testing.T) {
		if got := SizeRecordPath("/cache/model.gguf"); got != "/cache/model.gguf.llmkube-size" {
			t.Errorf("SizeRecordPath = %q", got)
		}
	})
}

// TestStampMatchMisses pins the three ways a stamp must not be trusted: a
// different digest, a legacy bare-digest stamp, and a stale size or mtime.
func TestStampMatchMisses(t *testing.T) {
	file := writeTestFile(t, []byte("stamped-bytes"))
	if err := WriteStamp(file, testDigest, 0o600); err != nil {
		t.Fatalf("WriteStamp: %v", err)
	}
	if ok, _ := StampMatchesExact(file, strings.Repeat("0", 64)); ok {
		t.Error("StampMatchesExact matched a different digest")
	}
	// A bare-digest stamp from before #1980 is a miss.
	if err := os.WriteFile(StampPath(file), []byte(testDigest), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StampMatchesExact(file, testDigest); ok {
		t.Error("StampMatchesExact trusted a legacy bare-digest stamp")
	}
	// A size change invalidates the triple.
	if err := WriteStamp(file, testDigest, 0o600); err != nil {
		t.Fatalf("WriteStamp: %v", err)
	}
	if err := os.WriteFile(file, []byte("stamped-bytes-and-more"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StampMatchesExact(file, testDigest); ok {
		t.Error("StampMatchesExact trusted a stamp whose size no longer matches")
	}
	// An mtime change invalidates the triple.
	if err := os.WriteFile(file, []byte("stamped-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteStamp(file, testDigest, 0o600); err != nil {
		t.Fatalf("WriteStamp: %v", err)
	}
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(file, future, future); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StampMatchesExact(file, testDigest); ok {
		t.Error("StampMatchesExact trusted a stamp whose mtime no longer matches")
	}
	// A missing stamp is a miss, and so is a missing file (with an error).
	file2 := writeTestFile(t, []byte("no stamp here"))
	if ok, err := StampMatchesExact(file2, testDigest); err != nil || ok {
		t.Errorf("StampMatchesExact(no stamp) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := StampMatchesExact(filepath.Join(t.TempDir(), "absent"), testDigest); err == nil || ok {
		t.Errorf("StampMatchesExact(absent) = (%v, %v), want (false, error)", ok, err)
	}
}

// TestAtomicWrite pins the temp-and-rename write, the mode it applies, and
// the temp it removes when the rename fails.
func TestAtomicWrite(t *testing.T) {
	t.Run("publishes", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "model.gguf.sha256")
		if err := AtomicWrite(path, []byte("payload"), 0o640); err != nil {
			t.Fatalf("AtomicWrite: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "payload" {
			t.Errorf("content = %q (err %v), want %q", got, err, "payload")
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if fi.Mode().Perm() != 0o640 {
			t.Errorf("mode = %o, want 640", fi.Mode().Perm())
		}
		if debris := atomicDebrisIn(t, dir); len(debris) != 0 {
			t.Errorf("temp files left after a successful write: %v", debris)
		}
	})

	t.Run("cleans-up-on-failure", func(t *testing.T) {
		dir := t.TempDir()
		// The destination is a non-empty directory, so the rename fails after
		// the temp file exists.
		dest := filepath.Join(dir, "occupied")
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, "child"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := AtomicWrite(dest, []byte("payload"), 0o644); err == nil {
			t.Fatal("AtomicWrite onto a non-empty directory succeeded, want an error")
		}
		if debris := atomicDebrisIn(t, dir); len(debris) != 0 {
			t.Errorf("temp files left after a failed write: %v", debris)
		}
	})
}

// TestRejectionMarker pins the digest-keyed marker name and its file test.
func TestRejectionMarker(t *testing.T) {
	file := writeTestFile(t, []byte("bytes the origin served"))
	wantPath := file + "." + testDigest + ".sha256-rejected"
	if got := RejectionMarkerPath(file, strings.ToUpper(testDigest)); got != wantPath {
		t.Errorf("RejectionMarkerPath(upper) = %q, want %q", got, wantPath)
	}
	if HasRejectionMarker(file, testDigest) {
		t.Error("HasRejectionMarker true before the marker was written")
	}
	if err := WriteRejectionMarker(file, strings.ToUpper(testDigest), 0o644); err != nil {
		t.Fatalf("WriteRejectionMarker: %v", err)
	}
	if !HasRejectionMarker(file, testDigest) {
		t.Error("HasRejectionMarker false after writing the marker with an uppercase digest")
	}
	if HasRejectionMarker(file, strings.Repeat("f", 64)) {
		t.Error("HasRejectionMarker matched another digest's marker")
	}
	// A directory at the marker path is not a marker hit.
	other := writeTestFile(t, []byte("x"))
	if err := os.MkdirAll(RejectionMarkerPath(other, testDigest), 0o755); err != nil {
		t.Fatal(err)
	}
	if HasRejectionMarker(other, testDigest) {
		t.Error("HasRejectionMarker treated a directory as a marker")
	}
}

// TestDebrisSweep pins the age gate, the three swept names and the one name
// the sweep must leave alone so a shipped file is never deleted.
func TestDebrisSweep(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	mk := func(name string, when time.Time) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		return path
	}
	removed := []string{
		mk("model.gguf.llmkube-tmp.123", old),               // Go temp, short decimal suffix
		mk("model.gguf.sha256.llmkube-tmp.1234567890", old), // Go temp of a stamp
		mk("model.gguf.llmkube-size.abcdef", old),           // legacy size temp
		mk("model.gguf.aabb.sha256-rejected.abcdef", old),   // legacy marker temp
		mk("nested/deep/model.gguf.llmkube-tmp.987", old),   // recursive
	}
	kept := []string{
		mk("model.gguf.llmkube-tmp.4242", time.Now()), // young: a write in flight
		mk("model.gguf.sha256.abc123", old),           // old stamp temp: may be a shipped file
		mk("model.gguf.llmkube-size.abc", old),        // too short to be mktemp's suffix
		mk("model.gguf", old),                         // the artifact itself
		mk("model.gguf.sha256", old),                  // a real stamp
	}
	SweepAtomicDebris(dir, 10*time.Minute)
	for _, path := range removed {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived the sweep (err=%v), want it removed", path, err)
		}
	}
	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was removed by the sweep: %v", path, err)
		}
	}
}

func writeTestFile(t *testing.T, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return path
}

func atomicDebrisIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var out []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), atomicTempMarker) {
			out = append(out, entry.Name())
		}
	}
	return out
}
