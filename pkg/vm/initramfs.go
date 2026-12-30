//go:build darwin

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
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"

	"github.com/defilantech/llmkube/pkg/vm/guestrun"
)

// The VM's root filesystem is an initramfs: the image's flattened layers
// plus the guest init, unpacked by the kernel into a fresh tmpfs on every
// boot. That keeps the root case-sensitive on a case-insensitive APFS host
// and leaves nothing from one run in the next.

// initramfsPath is the cached initramfs for imageDigest booted with the
// guest init whose sha256 is initDigest.
func initramfsPath(imageStore string, imageDigest v1.Hash, initDigest string) string {
	return filepath.Join(imageStore, "initramfs", imageDigest.Hex+"-"+initDigest[:16]+".cpio")
}

// ensureInitramfs returns the initramfs for img and guestInit, writing it
// to the image store first when it is not there yet.
func ensureInitramfs(imageStore string, img v1.Image, guestInit []byte) (string, error) {
	imageDigest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("image digest: %w", err)
	}
	initSum := sha256.Sum256(guestInit)
	target := initramfsPath(imageStore, imageDigest, hex.EncodeToString(initSum[:]))
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".initramfs-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	buffered := bufio.NewWriterSize(tmp, 1<<20)
	if err := writeInitramfs(buffered, img, guestInit); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := buffered.Flush(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return "", err
	}
	return target, nil
}

// writeInitramfs writes img's flattened filesystem and guestInit at
// guestrun.InitPath as a cpio newc archive.
func writeInitramfs(w io.Writer, img v1.Image, guestInit []byte) error {
	hardLinkTargets, err := imageHardLinkTargets(img)
	if err != nil {
		return err
	}
	archive := newCPIOWriter(w)
	tree := &initramfsTree{archive: archive, inodes: map[string]uint32{}, directories: map[string]bool{}}

	flattened := mutate.Extract(img)
	defer func() { _ = flattened.Close() }()
	reader := tar.NewReader(flattened)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read image layers: %w", err)
		}
		if err := tree.add(header, reader, hardLinkTargets); err != nil {
			return err
		}
	}
	initName := strings.TrimPrefix(guestrun.InitPath, "/")
	if err := tree.parents(initName); err != nil {
		return err
	}
	if err := archive.WriteEntry(cpioEntry{
		Name: initName, Mode: cpioModeRegular | 0o755, Inode: tree.nextInode(), Size: int64(len(guestInit)),
	}, bytes.NewReader(guestInit)); err != nil {
		return err
	}
	return archive.Close()
}

// imageHardLinkTargets is the set of paths some hard link in img's
// flattened filesystem points at.
func imageHardLinkTargets(img v1.Image) (map[string]bool, error) {
	flattened := mutate.Extract(img)
	defer func() { _ = flattened.Close() }()
	reader := tar.NewReader(flattened)
	targets := map[string]bool{}
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return targets, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read image layers: %w", err)
		}
		if header.Typeflag == tar.TypeLink {
			targets[cleanArchiveName(header.Linkname)] = true
		}
	}
}

// initramfsTree tracks what has been written so parents precede children
// and hard links reuse their target's inode.
type initramfsTree struct {
	archive     *cpioWriter
	inodes      map[string]uint32
	directories map[string]bool
	lastInode   uint32
}

func (t *initramfsTree) nextInode() uint32 {
	t.lastInode++
	return t.lastInode
}

// parents writes any missing directory above name.
func (t *initramfsTree) parents(name string) error {
	dir := path.Dir(name)
	if dir == "." || dir == "/" || t.directories[dir] {
		return nil
	}
	if err := t.parents(dir); err != nil {
		return err
	}
	t.directories[dir] = true
	return t.archive.WriteEntry(cpioEntry{Name: dir, Mode: cpioModeDirectory | 0o755, Inode: t.nextInode(), Links: 2}, nil)
}

func (t *initramfsTree) add(header *tar.Header, data io.Reader, hardLinkTargets map[string]bool) error {
	name := cleanArchiveName(header.Name)
	if name == "" {
		return nil
	}
	if err := t.parents(name); err != nil {
		return err
	}
	permissions := uint32(header.Mode & 0o7777) //nolint:gosec // G115: masked to 12 bits
	entry := cpioEntry{
		Name:  name,
		UID:   uint32(header.Uid), //nolint:gosec // G115: Linux uids and gids are 32 bits
		GID:   uint32(header.Gid), //nolint:gosec // G115: Linux uids and gids are 32 bits
		Mtime: header.ModTime.Unix(),
		Links: 1,
	}
	switch header.Typeflag {
	case tar.TypeDir:
		if t.directories[name] {
			return nil
		}
		t.directories[name] = true
		entry.Mode = cpioModeDirectory | permissions
		entry.Links = 2
	case tar.TypeReg:
		entry.Mode = cpioModeRegular | permissions
		entry.Size = header.Size
		if hardLinkTargets[name] {
			entry.Links = 2
		}
	case tar.TypeSymlink:
		entry.Mode = cpioModeSymlink | 0o777
		entry.Size = int64(len(header.Linkname))
		data = strings.NewReader(header.Linkname)
	case tar.TypeLink:
		target := cleanArchiveName(header.Linkname)
		inode, ok := t.inodes[target]
		if !ok {
			// The target is not a regular file written earlier: keep the path
			// resolvable.
			entry.Mode = cpioModeSymlink | 0o777
			entry.Size = int64(len("/" + target))
			data = strings.NewReader("/" + target)
			break
		}
		entry.Mode = cpioModeRegular | permissions
		entry.Inode = inode
		entry.Links = 2
		return t.archive.WriteEntry(entry, nil)
	case tar.TypeChar:
		entry.Mode = cpioModeCharDevice | permissions
		entry.DeviceMajor, entry.DeviceMinor = deviceNumbers(header)
	case tar.TypeBlock:
		entry.Mode = cpioModeBlockDevice | permissions
		entry.DeviceMajor, entry.DeviceMinor = deviceNumbers(header)
	case tar.TypeFifo:
		entry.Mode = cpioModeFIFO | permissions
	default:
		return nil
	}
	entry.Inode = t.nextInode()
	if header.Typeflag == tar.TypeReg && entry.Links == 2 {
		t.inodes[name] = entry.Inode
	}
	return t.archive.WriteEntry(entry, data)
}

// deviceNumbers is a device node's major and minor, which Linux keeps in 32
// bits each.
func deviceNumbers(header *tar.Header) (major, minor uint32) {
	return uint32(header.Devmajor), uint32(header.Devminor) //nolint:gosec // G115: Linux device numbers are 32 bits
}

// cleanArchiveName is a tar member name relative to the root, or "" for the
// root itself.
func cleanArchiveName(name string) string {
	cleaned := path.Clean("/" + name)
	if cleaned == "/" {
		return ""
	}
	return strings.TrimPrefix(cleaned, "/")
}

// engineArgv is the engine's command line from the image config and the
// service's command and args, as a kubelet builds a container's: command
// replaces the entrypoint and drops the image's cmd; args replace the cmd.
func engineArgv(config v1.Config, command, args []string) []string {
	var argv []string
	if len(command) > 0 {
		argv = append(argv, command...)
		return append(argv, args...)
	}
	argv = append(argv, config.Entrypoint...)
	if len(args) > 0 {
		return append(argv, args...)
	}
	return append(argv, config.Cmd...)
}

// engineEnv is the image's environment with the service's entries applied
// on top, by name.
func engineEnv(imageEnv, serviceEnv []string) []string {
	index := map[string]int{}
	var env []string
	for _, entry := range append(append([]string{}, imageEnv...), serviceEnv...) {
		name, _, _ := strings.Cut(entry, "=")
		if i, ok := index[name]; ok {
			env[i] = entry
			continue
		}
		index[name] = len(env)
		env = append(env, entry)
	}
	return env
}
