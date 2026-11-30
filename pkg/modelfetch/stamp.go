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

// Package modelfetch holds the on-disk and on-the-wire contracts a model
// download shares between the metal agent and the in-cluster Go downloader:
// the SHA256 stamp triple, the rejection marker, the staged-size record, the
// atomic sidecar write and its debris sweep, the resume validator and partial
// key, the Hugging Face redirect rule, custom CA loading, and AWS SigV4
// signing. Both writers read and write the same shapes, so the shapes live
// here once (#2616).
package modelfetch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// stampSuffix names the sidecar a verified download's digest is stamped into:
// <file>.sha256. The name and the digest+size+mtime format are shared with the
// controller's model-downloader init container (#1980); a legacy bare-digest
// stamp is a miss, not a hit.
const stampSuffix = ".sha256"

// sizeRecordSuffix names the sidecar a multi-file staging run writes the
// published size into: <file>.llmkube-size.
const sizeRecordSuffix = ".llmkube-size"

// rejectionSuffix names the marker a digest mismatch leaves beside a file:
// <file>.<digest>.sha256-rejected.
const rejectionSuffix = ".sha256-rejected"

// atomicTempMarker is the infix of AtomicWrite's temp file. It must not end in
// .tmp, which the resume sweeps own, and no artifact carries it, so
// SweepAtomicDebris can find one a dead process left.
const atomicTempMarker = ".llmkube-tmp."

// StampPath names the sidecar a verified download's digest is stamped into.
func StampPath(filePath string) string {
	return filePath + stampSuffix
}

// SizeRecordPath names the sidecar that records a staged file's published size.
func SizeRecordPath(filePath string) string {
	return filePath + sizeRecordSuffix
}

// RejectionMarkerPath names the marker that records a mismatch between the
// pinned digest and the bytes the origin served for filePath. The digest is
// lowercased so a case-variant pin still finds its own marker.
func RejectionMarkerPath(filePath, digest string) string {
	return filePath + "." + strings.ToLower(digest) + rejectionSuffix
}

// HashFile streams path through SHA256 and returns the lowercase hex digest.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// StampValue renders the sidecar's contents: the lowercase digest, the file
// size and its mtime in Unix seconds, space separated. It is the same triple
// the init container's llmkube_stamp_sha256 writes, so either writer's stamp is
// legible to either reader (#1980). A bare-digest stamp from an older release
// does not compare equal, so it is a miss that hashes once and is rewritten
// rather than a trust decision.
func StampValue(digest string, fi os.FileInfo) string {
	return fmt.Sprintf("%s %d %d", strings.ToLower(digest), fi.Size(), fi.ModTime().Unix())
}

// ReadStamp reads and trims filePath's stamp, returning "" (never an error)
// when it is missing or unreadable: an absent stamp just means the caller must
// hash the file itself.
func ReadStamp(filePath string) string {
	data, err := os.ReadFile(StampPath(filePath))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// StampMatchesExact reports whether filePath's stamp is the exact
// digest+size+mtime triple expectedDigest implies for the file on disk. A
// missing, stale or bare-digest stamp is a miss, never a trust decision.
func StampMatchesExact(filePath, expectedDigest string) (bool, error) {
	fi, err := os.Stat(filePath)
	if err != nil {
		return false, err
	}
	stamp := ReadStamp(filePath)
	return stamp != "" && strings.EqualFold(stamp, StampValue(expectedDigest, fi)), nil
}

// AtomicWrite writes data to path through a temp file in the same directory and
// a rename, so a concurrent reader never sees a truncated sidecar. The temp
// name is <dest>.llmkube-tmp.<random>, a name no artifact has, so a process
// killed between the create and the rename leaves something SweepAtomicDebris
// can find and remove. perm is applied explicitly because os.CreateTemp creates
// 0600 while an in-cluster sidecar must be readable by other pods.
func AtomicWrite(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+atomicTempMarker+"*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

// WriteStamp records filePath's verified digest as a digest+size+mtime triple
// in its sidecar, so a later cache hit can skip re-hashing only while the stamp
// still describes the file on disk. It stats the file after the caller has
// published it, because a FUSE mount may report a different mtime to a later
// reader than to the writer.
func WriteStamp(filePath, digest string, perm os.FileMode) error {
	fi, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("stat %s for SHA256 stamp: %w", filePath, err)
	}
	return AtomicWrite(StampPath(filePath), []byte(StampValue(digest, fi)), perm)
}

// WriteRejectionMarker records that the origin served bytes for filePath that
// do not match digest, so a retry can fail fast instead of re-downloading.
func WriteRejectionMarker(filePath, digest string, perm os.FileMode) error {
	return AtomicWrite(RejectionMarkerPath(filePath, digest), []byte(digest), perm)
}

// HasRejectionMarker reports whether the marker for this exact digest is
// present as a regular file, the way the init container's
// llmkube_marker_hit_sha256 tests it.
func HasRejectionMarker(filePath, digest string) bool {
	fi, err := os.Stat(RejectionMarkerPath(filePath, digest))
	return err == nil && fi.Mode().IsRegular()
}

// SweepAtomicDebris removes temp files AtomicWrite left in dir's tree when a
// process died between its create and its rename, once they are older than
// olderThan. The age gate exists because a young match may be a writer still in
// flight. It also takes the two unambiguous names the writer used before
// atomicTempMarker, <file>.llmkube-size.XXXXXX and
// <marker>.sha256-rejected.XXXXXX. The old <file>.sha256.XXXXXX stamp temp is
// left alone: that pattern can match a file a repository ships. The sweep is
// best effort and never reports an error.
func SweepAtomicDebris(dir string, olderThan time.Duration) {
	cutoff := time.Now().Add(-olderThan)
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || !isAtomicDebrisName(d.Name()) {
			return nil
		}
		fi, statErr := d.Info()
		if statErr != nil || !fi.ModTime().Before(cutoff) {
			return nil
		}
		_ = os.Remove(path)
		return nil
	})
}

// isAtomicDebrisName reports whether name is one of the temp names the writers
// leave behind. The suffix after atomicTempMarker is whatever os.CreateTemp
// appended, always decimal digits of a length it does not fix, so any
// digits-only suffix counts. The two legacy names carry a six-character mktemp
// suffix, which is what the generated shell sweeps.
func isAtomicDebrisName(name string) bool {
	for _, marker := range []string{atomicTempMarker, sizeRecordSuffix + ".", rejectionSuffix + "."} {
		idx := strings.LastIndex(name, marker)
		if idx < 0 {
			continue
		}
		suffix := name[idx+len(marker):]
		if suffix == "" {
			continue
		}
		if strings.HasPrefix(marker, atomicTempMarker) && decimalDigits(suffix) {
			return true
		}
		if len(suffix) >= 6 {
			return true
		}
	}
	return false
}

// decimalDigits reports whether s is one or more ASCII digits.
func decimalDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
