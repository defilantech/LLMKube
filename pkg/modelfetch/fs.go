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
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// accessWrite is W_OK, which syscall does not export on every platform.
const accessWrite = 0x2

// lockFileName is the cache-wide lock the generated shell takes on fd 9. It
// must not end in .tmp, which the resume sweeps own.
const lockFileName = ".llmkube-download.lock"

// ErrCacheDirNotWritable reports that the cache directory admits no writer for
// this uid. The caller warns and stages without the lock, because a directory
// one uid cannot write cannot have two writers.
var ErrCacheDirNotWritable = errors.New("cache directory is not writable")

// CacheFS is the part of the filesystem the staging engine asks about. It is
// an interface so a test can present a FUSE cache on a host without one; the
// FUSE decision itself cannot be observed from a macOS test run.
type CacheFS interface {
	// IsFUSE reports whether dir is on a FUSE filesystem, and whether the
	// filesystem could be classified at all.
	IsFUSE(dir string) (isFUSE bool, known bool)
	// LockDir takes the cache directory's download lock, calling onContended
	// when another process holds it. The returned func releases it.
	LockDir(dir string, onContended func()) (unlock func(), err error)
}

// OSCacheFS is the host filesystem.
type OSCacheFS struct{}

// IsFUSE reports whether dir is on a FUSE filesystem.
func (OSCacheFS) IsFUSE(dir string) (bool, bool) { return isFUSEDir(dir) }

// LockDir takes the cache directory's download lock.
func (OSCacheFS) LockDir(dir string, onContended func()) (func(), error) {
	return lockDir(dir, onContended)
}

// lockDir serializes writers that share a cache directory. The lockfile is
// never unlinked: removing a held lockfile would let the next process lock a
// fresh inode, and every sweep here targets other names.
func lockDir(dir string, onContended func()) (func(), error) {
	if !isWritable(dir) {
		return nil, ErrCacheDirNotWritable
	}
	path := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644) //nolint:gosec // G302: the lockfile is shared, not secret
	if err != nil {
		return nil, fmt.Errorf("could not open %s: %w", path, err)
	}
	locked, err := flockTry(f)
	if err != nil {
		_ = f.Close()
		return nil, lockFailed(path, err)
	}
	if !locked {
		if onContended != nil {
			onContended()
		}
		if err := flockWait(f); err != nil {
			_ = f.Close()
			return nil, lockFailed(path, err)
		}
	}
	return func() { _ = f.Close() }, nil
}

// lockFailed is the refusal a cache volume that cannot lock reports.
func lockFailed(path string, err error) error {
	return fmt.Errorf("could not lock %s; the cache volume must support file locking "+
		"(NFS needs a lock daemon): %w", path, err)
}

// isWritable reports whether this uid may create a file in dir, the same test
// the generated shell makes with [ -w ].
func isWritable(dir string) bool { return accessWritable(dir) == nil }
