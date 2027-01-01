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

package cli

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestQuarantineAttributeOnAFile sets com.apple.quarantine the way Homebrew
// and browsers do, without running the file, and checks join reads it and
// removes it through a symlink.
func TestQuarantineAttributeOnAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), metalAgentBinary)
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), metalAgentBinary)
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if got, err := readQuarantineAttribute(link); err != nil || got != "" {
		t.Fatalf("a fresh file: %q, %v; want no attribute", got, err)
	}
	const flag = "0381;6b35b2b4;;A911F887-7EA6-488A-9E37-27C4EEA4A939"
	if err := unix.Setxattr(file, quarantineAttribute, []byte(flag), 0); err != nil {
		t.Skipf("cannot set %s here: %v", quarantineAttribute, err)
	}
	if got, err := readQuarantineAttribute(link); err != nil || got != flag {
		t.Errorf("read %q, %v; want %q", got, err, flag)
	}
	if err := removeQuarantineAttribute(link); err != nil {
		t.Fatal(err)
	}
	if got, err := readQuarantineAttribute(file); err != nil || got != "" {
		t.Errorf("after removal: %q, %v", got, err)
	}
	if err := removeQuarantineAttribute(file); err != nil {
		t.Errorf("removing an attribute that is not there: %v", err)
	}
	uid, _, err := fileOwner(file)
	if err != nil || uid != os.Getuid() {
		t.Errorf("fileOwner: uid %d, %v; want %d", uid, err, os.Getuid())
	}
}
