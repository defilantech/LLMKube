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
	"syscall"
)

// fuseSuperMagic is Linux's FUSE_SUPER_MAGIC. It also covers virtiofs
// (including Kata Containers volumes) and blobfuse, which is what a shared
// model cache on FUSE reports.
const fuseSuperMagic = 0x65735546

// isFUSEDir classifies dir, falling back to its parent because a cache
// directory that does not exist yet is created on the filesystem it will live
// on. A failure in both is reported as unknown, which the caller logs before
// staging under the directory lock.
func isFUSEDir(dir string) (bool, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		if err := syscall.Statfs(filepath.Dir(dir), &st); err != nil {
			return false, false
		}
	}
	return uint64(st.Type) == fuseSuperMagic, true //nolint:gosec // G115: the filesystem magic is a positive 32-bit value
}

// accessWritable reports whether dir admits a new file for this uid.
func accessWritable(dir string) error { return syscall.Access(dir, accessWrite) }

// accessReadable reports whether path admits a read for this uid, the test the
// generated shell makes with [ -r ]. It checks the real uid, so it is exact
// because every rendered pod runs with real and effective ids equal.
func accessReadable(path string) error { return syscall.Access(path, accessRead) }

// accessExecutable reports whether path admits a search for this uid, the test
// the generated shell makes with [ -x ].
func accessExecutable(path string) error { return syscall.Access(path, accessExec) }

// ownerIDs reports the owner and group a stat carries, or -1 when the platform
// does not expose them.
func ownerIDs(fi os.FileInfo) (int, int) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return -1, -1
	}
	return int(st.Uid), int(st.Gid)
}

// flockTry takes the exclusive lock without blocking, reporting whether it got
// it. A contended lock is not an error.
func flockTry(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// flockWait blocks until it holds the exclusive lock.
func flockWait(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}
