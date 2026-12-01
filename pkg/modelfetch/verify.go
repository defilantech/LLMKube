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
)

// verifyPVC checks a pre-staged pvc:// artifact in place. The mount is
// read-only and belongs to the user's claim, so this writes no stamp: a retry
// is a new pod, not a re-download, and a sidecar would need a read-write mount.
func (f *fetcher) verifyPVC() error {
	path := f.plan.DestPath
	fi, err := f.fs.Stat(path)
	if err != nil {
		f.warn("ERROR: the pvc:// path %s does not exist on the mounted volume", path)
		return errReported
	}
	if fi.IsDir() {
		f.warn("ERROR: the pvc:// path %s is a directory, not a file", path)
		return errReported
	}
	if !readable(path) {
		f.warn("ERROR: the pvc:// file %s is not readable by the init container user (uid %d); "+
			"check its mode and ownership on the share", path, os.Geteuid())
		return errReported
	}
	actual, err := HashFile(path)
	if err != nil {
		f.warn("ERROR: could not compute the SHA256 of %s", path)
		return errReported
	}
	if actual != f.plan.SHA256 {
		f.warn("ERROR: SHA256 mismatch for the pre-staged %s: expected %s, computed %s",
			path, f.plan.SHA256, actual)
		return errReported
	}
	f.info("Model verified against spec.sha256")
	return nil
}

// verifyPrefetch checks every file a prefetch Job staged on the read-only cache
// mount. A file the pod's user cannot reach is reported as unreadable, not
// missing: a re-stage does not change who can read it.
func (f *fetcher) verifyPrefetch() error {
	p := f.plan
	root := filepath.Dir(p.CacheDir)
	// id -G lists the effective gid first, then the supplementary groups.
	var supplementary []int
	if ids, err := os.Getgroups(); err == nil {
		supplementary = ids
	}
	groups := formatGroups(os.Getegid(), supplementary)
	for _, spec := range p.Files {
		if err := f.verifyPrefetchedFile(root, spec.Path, strings.Join(groups, " ")); err != nil {
			return err
		}
	}
	if p.SHA256 != "" {
		actual, err := HashFile(p.DestPath)
		if err != nil {
			f.warn("ERROR: could not compute the SHA256 of %s", p.DestPath)
			return errReported
		}
		if actual != p.SHA256 {
			f.warn("ERROR: SHA256 mismatch for the prefetched %s: expected %s, computed %s",
				p.DestPath, p.SHA256, actual)
			return errReported
		}
		f.info("Prefetched model verified against spec.sha256")
	}
	f.info("Prefetched model files present under %s", p.CacheDir)
	return nil
}

// formatGroups lists the effective gid first, then the supplementary groups
// without repeating it. A container's real gid equals its effective gid, so
// this is the order id -G prints for every pod the operator renders.
func formatGroups(egid int, supplementary []int) []string {
	seen := make(map[int]struct{}, len(supplementary)+1)
	groups := make([]string, 0, len(supplementary)+1)
	add := func(gid int) {
		if _, dup := seen[gid]; dup {
			return
		}
		seen[gid] = struct{}{}
		groups = append(groups, strconv.Itoa(gid))
	}
	add(egid)
	for _, g := range supplementary {
		add(g)
	}
	return groups
}

// verifyPrefetchedFile reports one staged file as unreadable or missing.
func (f *fetcher) verifyPrefetchedFile(root, rel, groups string) error {
	dest := filepath.Join(f.plan.CacheDir, rel)
	if fi, err := f.fs.Stat(dest); err == nil && fi.Mode().IsRegular() && readable(dest) {
		return nil
	}
	blocked := f.blockedPath(root, f.plan.CacheDir, rel)
	if blocked == "" {
		if _, err := f.fs.Stat(dest); err == nil {
			blocked = dest
		}
	}
	if blocked != "" {
		fi, _ := f.fs.Stat(blocked)
		f.warn("ERROR: PrefetchedFilesUnreadable - uid %d (groups: %s) cannot read %s on the "+
			"cache claim; blocked at: %s. Model %s staged it there with its prefetch job; "+
			"a re-stage does not change who can read it.",
			os.Geteuid(), groups, dest, describePath(blocked, fi), f.plan.ModelName)
		return errReported
	}
	f.warn("ERROR: PrefetchedFilesMissing - %s is not on the cache claim. Model %s was "+
		"expected to be staged there by its prefetch job (see the Model status.prefetch); "+
		"not downloading on the serving node.", dest, f.plan.ModelName)
	return errReported
}

// blockedPath walks from the cache mount's parent down to the file and returns
// the first directory this user cannot search, or "" when none blocks the way.
func (f *fetcher) blockedPath(root, cacheDir, rel string) string {
	dir := root
	rest := filepath.Base(cacheDir) + "/" + rel
	for {
		if fi, err := f.fs.Stat(dir); err == nil && fi.IsDir() && !searchable(dir) {
			return dir
		}
		idx := strings.IndexByte(rest, '/')
		if idx < 0 {
			return ""
		}
		dir = filepath.Join(dir, rest[:idx])
		rest = rest[idx+1:]
	}
}

// describePath names a blocked path's mode and owner, the detail ls -ldn would
// show in the generated shell's message.
func describePath(path string, fi os.FileInfo) string {
	if fi == nil {
		return path
	}
	uid, gid := ownerIDs(fi)
	return fmt.Sprintf("%s %d:%d %s", fi.Mode(), uid, gid, path)
}

// cachePrep takes ownership of the cache mount root, replacing the root-run
// chown/chmod init container. It runs in this process rather than through an
// exec'd child, because a non-root child would lose its capabilities across
// execve and a root child is what the init container already was.
func (f *fetcher) cachePrep() error {
	p := f.plan
	path := p.PrepPath
	if path == "" {
		path = defaultPrepPath
	}
	if p.PrepFSGroup > 0 {
		if err := f.fs.Chown(path, 0, int(p.PrepFSGroup)); err != nil {
			return fmt.Errorf("chown 0:%d %s: %w", p.PrepFSGroup, path, err)
		}
		fi, err := f.fs.Stat(path)
		if err != nil {
			return err
		}
		// chmod g+rwX only adds bits, so the setgid (and setuid, sticky) bits
		// the volume arrived with survive; the kubelet sets S_ISGID on an
		// fsGroup volume's directories.
		mode := fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		mode |= 0o060
		if fi.IsDir() || fi.Mode().Perm()&0o111 != 0 {
			mode |= 0o010
		}
		if err := f.fs.Chmod(path, mode); err != nil {
			return fmt.Errorf("chmod %s %s: %w", octalMode(mode), path, err)
		}
		return nil
	}
	if err := f.fs.Chown(path, int(p.PrepOwnerUID), 0); err != nil {
		return fmt.Errorf("chown %d:0 %s: %w", p.PrepOwnerUID, path, err)
	}
	if err := f.fs.Chmod(path, 0o770); err != nil {
		return fmt.Errorf("chmod 0770 %s: %w", path, err)
	}
	return nil
}

// octalMode prints a mode the way chmod does, moving Go's special-bit flags
// into the leading octal digit.
func octalMode(mode os.FileMode) string {
	bits := mode.Perm()
	if mode&os.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&os.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&os.ModeSticky != 0 {
		bits |= 0o1000
	}
	return fmt.Sprintf("%04o", bits)
}

// done is the prefetch Job's success container.
func (f *fetcher) done() error {
	f.info("prefetch complete")
	return nil
}

// fail prints the controller's fail-closed message verbatim, so the line reads
// exactly as the init container it replaces, and fails the container.
func (f *fetcher) fail() error {
	f.stderr.line("%s", f.plan.FailMessage)
	return errReported
}

// readable reports whether this user may read path, the way [ -r ] tests it.
func readable(path string) bool { return accessReadable(path) == nil }

// searchable reports whether this user may search path, the way [ -x ] tests it.
func searchable(path string) bool { return accessExecutable(path) == nil }
