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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The guest kernel and the guest init are Linux files the darwin/arm64
// agent carries (payload_embed.go), built by make build-metal-agent-vm or
// the release workflow and never committed.

// guestKernelName prefixes the extracted kernel's file name.
const guestKernelName = "llmkube-vm-kernel"

// ErrNotEmbedded is what an agent built without the llmkube_vm_embed tag
// reports for spec.executor vz.
var ErrNotEmbedded = errors.New("this metal-agent was built without the VM guest kernel and init, which the " +
	"darwin/arm64 release builds carry; install a release build, or build one with make build-metal-agent-vm")

// EmbeddedFile is one gzip-compressed file the agent carries, with the
// sha256 of its decompressed contents.
type EmbeddedFile struct {
	name    string
	mode    os.FileMode
	gzipped []byte
	// SHA256 is the decompressed contents' hex digest.
	SHA256 string
}

// NewEmbeddedFile is gzipped's decompressed contents as name, extracted
// with mode.
func NewEmbeddedFile(name string, mode os.FileMode, gzipped []byte) (*EmbeddedFile, error) {
	f := &EmbeddedFile{name: name, mode: mode, gzipped: gzipped}
	sum := sha256.New()
	if err := f.decompress(sum); err != nil {
		return nil, err
	}
	f.SHA256 = hex.EncodeToString(sum.Sum(nil))
	return f, nil
}

func (f *EmbeddedFile) decompress(w io.Writer) error {
	r, err := gzip.NewReader(bytes.NewReader(f.gzipped))
	if err != nil {
		return fmt.Errorf("embedded %s: %w", f.name, err)
	}
	if _, err := io.Copy(w, r); err != nil { //nolint:gosec // G110: the agent's own embedded build output
		return fmt.Errorf("embedded %s: %w", f.name, err)
	}
	return r.Close()
}

// Bytes is the decompressed contents.
func (f *EmbeddedFile) Bytes() ([]byte, error) {
	var b bytes.Buffer
	if err := f.decompress(&b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// extractedPath is the file's name and hash, so files from two agent
// versions sit side by side.
func (f *EmbeddedFile) extractedPath(dir string) string {
	return filepath.Join(dir, f.name+"-"+f.SHA256)
}

// EnsureExtracted returns the extracted file's path in dir after checking
// its sha256, writing it again when it is missing or its contents changed.
// The write goes to a temporary file in dir that is synced and renamed over
// the path, so a reader never sees a partial file.
func (f *EmbeddedFile) EnsureExtracted(dir string) (string, error) {
	path := f.extractedPath(dir)
	if sum, err := fileSHA256(path); err == nil && sum == f.SHA256 {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs its execute bit
		return "", fmt.Errorf("restrict %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+f.name+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("extract %s: %w", f.name, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	err = f.decompress(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		err = tmp.Chmod(f.mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return "", fmt.Errorf("extract %s to %s: %w", f.name, path, err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return path, nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// RemoveStaleKernels deletes extracted kernels in dir other than current's:
// a VM reads its kernel only when it boots, so a running VM never needs
// one.
func RemoveStaleKernels(dir string, current *EmbeddedFile) []error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []error{err}
	}
	keep := current.extractedPath(dir)
	var errs []error
	for _, entry := range entries {
		if !strings.HasPrefix(strings.TrimPrefix(entry.Name(), "."), guestKernelName+"-") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if path == keep {
			continue
		}
		if err := os.Remove(path); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
