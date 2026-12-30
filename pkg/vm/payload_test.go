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

package vm

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func testKernel(t *testing.T, contents string) *EmbeddedFile {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write([]byte(contents)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := NewEmbeddedFile(guestKernelName, 0o400, buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestEnsureExtracted(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	kernel := testKernel(t, "Image-v1")
	path, err := kernel.EnsureExtracted(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "Image-v1" {
		t.Fatalf("extracted %q, %v", got, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Errorf("extracted mode = %v, %v; want 0400", info.Mode(), err)
	}
	if dirInfo, err := os.Stat(dir); err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, %v; want 0700", dirInfo.Mode(), err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, err := kernel.EnsureExtracted(dir); err != nil || again != path {
		t.Fatalf("re-extract = %q, %v", again, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "Image-v1" {
		t.Errorf("tampered kernel not re-extracted: %q", got)
	}
}

func TestRemoveStaleKernels(t *testing.T) {
	dir := t.TempDir()
	old, current := testKernel(t, "old"), testKernel(t, "current")
	oldPath, _ := old.EnsureExtracted(dir)
	currentPath, _ := current.EnsureExtracted(dir)
	unrelated := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(unrelated, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if errs := RemoveStaleKernels(dir, current); len(errs) != 0 {
		t.Fatal(errs)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("stale kernel kept: %v", err)
	}
	for _, kept := range []string{currentPath, unrelated} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s removed: %v", kept, err)
		}
	}
}
