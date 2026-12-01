//go:build darwin || dragonfly || freebsd || netbsd || openbsd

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
	"syscall"
)

// isFUSEDir reports a non-FUSE filesystem on a host that has no FUSE cache to
// classify. The in-cluster downloader runs on Linux, where fs_linux.go decides;
// a macOS or BSD host runs the same code with FUSE detection switched off, and
// the tests that need a FUSE cache inject a CacheFS.
func isFUSEDir(string) (bool, bool) { return false, true }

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
