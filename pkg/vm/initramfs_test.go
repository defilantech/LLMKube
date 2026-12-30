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
	"bytes"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/defilantech/llmkube/pkg/vm/guestrun"
)

// tarMember is one entry of a test image layer.
type tarMember struct {
	header tar.Header
	body   string
}

func testLayer(t *testing.T, members ...tarMember) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, m := range members {
		h := m.header
		h.Size = int64(len(m.body))
		h.ModTime = time.Unix(1_700_000_000, 0)
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

// cpioMember is a parsed cpio newc entry.
type cpioMember struct {
	mode, inode, links uint32
	body               string
}

// parseCPIO reads a newc archive the way the kernel's initramfs unpacker
// does, in order, up to the trailer.
func parseCPIO(t *testing.T, archive []byte) (map[string]cpioMember, []string) {
	t.Helper()
	members := map[string]cpioMember{}
	var order []string
	off := 0
	align := func() { off = (off + 3) &^ 3 }
	field := func(i int) uint32 {
		v, err := strconv.ParseUint(string(archive[off+6+i*8:off+14+i*8]), 16, 32)
		if err != nil {
			t.Fatalf("cpio header at %d: %v", off, err)
		}
		return uint32(v)
	}
	for {
		if string(archive[off:off+6]) != "070701" {
			t.Fatalf("cpio magic at %d: %q", off, archive[off:off+6])
		}
		inode, mode, links, size, nameSize := field(0), field(1), field(4), field(6), field(11)
		nameStart := off + 110
		name := string(archive[nameStart : nameStart+int(nameSize)-1])
		off = nameStart + int(nameSize)
		align()
		body := string(archive[off : off+int(size)])
		off += int(size)
		align()
		if name == "TRAILER!!!" {
			return members, order
		}
		members[name] = cpioMember{mode: mode, inode: inode, links: links, body: body}
		order = append(order, name)
	}
}

func TestWriteInitramfs(t *testing.T) {
	lower := testLayer(t,
		tarMember{header: tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0o755}},
		tarMember{header: tar.Header{Name: "usr/bin/tool", Typeflag: tar.TypeReg, Mode: 0o4755}, body: "#!tool"},
		tarMember{header: tar.Header{Name: "usr/bin/tool-alias", Typeflag: tar.TypeLink, Linkname: "usr/bin/tool"}},
		tarMember{header: tar.Header{Name: "lib/libx.so", Typeflag: tar.TypeSymlink, Linkname: "libx.so.1"}},
		tarMember{header: tar.Header{Name: "etc/removed", Typeflag: tar.TypeReg}, body: "gone"},
		tarMember{header: tar.Header{Name: "./deep/nested/file", Typeflag: tar.TypeReg}, body: "deep"},
		tarMember{header: tar.Header{Name: "terminfo/E/Eterm", Typeflag: tar.TypeReg}, body: "upper"},
		tarMember{header: tar.Header{Name: "terminfo/e/eterm", Typeflag: tar.TypeReg}, body: "lower"},
	)
	upper := testLayer(t, tarMember{header: tar.Header{Name: "etc/.wh.removed", Typeflag: tar.TypeReg}})
	img, err := mutate.AppendLayers(empty.Image, lower, upper)
	if err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	if err := writeInitramfs(&archive, img, []byte("init-binary")); err != nil {
		t.Fatalf("writeInitramfs: %v", err)
	}
	members, order := parseCPIO(t, archive.Bytes())

	seen := map[string]bool{}
	for _, name := range order {
		if dir := path.Dir(name); dir != "." && !seen[dir] {
			t.Errorf("%s precedes its directory %s", name, dir)
		}
		seen[name] = true
	}
	tool, alias := members["usr/bin/tool"], members["usr/bin/tool-alias"]
	if tool.mode != cpioModeRegular|0o4755 || tool.body != "#!tool" || tool.links != 2 {
		t.Errorf("usr/bin/tool = %+v, want a setuid regular file with its body and 2 links", tool)
	}
	if alias.inode != tool.inode || alias.links != 2 || alias.body != "" {
		t.Errorf("hard link = %+v, want tool's inode %d, 2 links and no body", alias, tool.inode)
	}
	if link := members["lib/libx.so"]; link.mode != cpioModeSymlink|0o777 || link.body != "libx.so.1" {
		t.Errorf("symlink = %+v, want target libx.so.1", link)
	}
	if _, ok := members["etc/removed"]; ok {
		t.Error("a whiteout's target is in the initramfs")
	}
	if members["deep/nested/file"].body != "deep" || members["deep/nested"].mode&cpioModeDirectory == 0 {
		t.Errorf("deep/nested/file or its implicit parents are missing: %+v", members["deep/nested"])
	}
	if members["terminfo/E/Eterm"].body != "upper" || members["terminfo/e/eterm"].body != "lower" {
		t.Error("names differing only in case collapsed; the root filesystem must be case-sensitive")
	}
	init := members[guestrun.InitPath[1:]]
	if init.mode != cpioModeRegular|0o755 || init.body != "init-binary" {
		t.Errorf("guest init = %+v, want an executable at %s", init, guestrun.InitPath)
	}
}

func TestEnsureInitramfsCachesByImageAndInit(t *testing.T) {
	layer := testLayer(t, tarMember{header: tar.Header{Name: "a", Typeflag: tar.TypeReg}, body: "a"})
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	first, err := ensureInitramfs(store, img, []byte("init-1"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := ensureInitramfs(store, img, []byte("init-1"))
	if err != nil || again != first {
		t.Fatalf("second ensureInitramfs = %q, %v; want the cached %q", again, err, first)
	}
	other, err := ensureInitramfs(store, img, []byte("init-2"))
	if err != nil || other == first {
		t.Fatalf("a new guest init reused %q (%v); the initramfs carries the init", other, err)
	}
	entries, err := os.ReadDir(path.Dir(first))
	if err != nil || len(entries) != 2 {
		t.Fatalf("initramfs dir holds %d entries (%v), want 2 and no temporary files", len(entries), err)
	}
}

func TestEngineArgv(t *testing.T) {
	config := v1.Config{Entrypoint: []string{"/app/llama-server"}, Cmd: []string{"--help"}}
	cases := []struct {
		name          string
		command, args []string
		want          []string
	}{
		{"image entrypoint and cmd", nil, nil, []string{"/app/llama-server", "--help"}},
		{"args replace cmd", nil, []string{"--model", "m"}, []string{"/app/llama-server", "--model", "m"}},
		{"command replaces entrypoint and drops cmd", []string{"/bin/sh"}, nil, []string{"/bin/sh"}},
		{"command and args", []string{"/bin/sh", "-c"}, []string{"x"}, []string{"/bin/sh", "-c", "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := engineArgv(config, tc.command, tc.args); !slices.Equal(got, tc.want) {
				t.Errorf("engineArgv = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEngineEnvServiceOverridesImageByName(t *testing.T) {
	got := engineEnv([]string{"PATH=/bin", "LD_LIBRARY_PATH=/app"}, []string{"PATH=/opt/bin", "HF_HUB_OFFLINE=1"})
	want := []string{"PATH=/opt/bin", "LD_LIBRARY_PATH=/app", "HF_HUB_OFFLINE=1"}
	if !slices.Equal(got, want) {
		t.Errorf("engineEnv = %q, want %q", got, want)
	}
}
