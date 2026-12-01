//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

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
	"os"
)

// This file keeps the package building for a platform with neither FUSE nor
// flock, so the controller binary still cross-compiles for every GOOS the
// release tooling builds. Staging on such a host fails closed: a cache that
// cannot be locked must not be written by two downloaders.

// isFUSEDir reports a non-FUSE filesystem: there is no FUSE cache to classify.
func isFUSEDir(string) (bool, bool) { return false, true }

// accessWritable reports that writability is left to the open that follows.
func accessWritable(string) error { return nil }

// accessReadable reports that readability is left to the open that follows.
func accessReadable(string) error { return nil }

// accessExecutable reports that search permission is left to the open that
// follows.
func accessExecutable(string) error { return nil }

// ownerIDs reports no owner, because this platform cannot name one.
func ownerIDs(os.FileInfo) (int, int) { return -1, -1 }

// errNoFlock is the refusal a platform without flock reports.
var errNoFlock = errors.New("file locking is unsupported on this platform")

// flockTry reports that the platform cannot lock at all.
func flockTry(*os.File) (bool, error) { return false, errNoFlock }

// flockWait reports that the platform cannot lock at all.
func flockWait(*os.File) error { return errNoFlock }
