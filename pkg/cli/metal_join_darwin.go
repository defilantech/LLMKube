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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const quarantineAttribute = "com.apple.quarantine"

// readQuarantineAttribute returns path's com.apple.quarantine attribute,
// following a symlink, or "" when it has none.
func readQuarantineAttribute(path string) (string, error) {
	buf := make([]byte, 1024)
	n, err := unix.Getxattr(path, quarantineAttribute, buf)
	if errors.Is(err, unix.ENOATTR) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s of %s: %w", quarantineAttribute, path, err)
	}
	return string(buf[:n]), nil
}

// removeQuarantineAttribute removes path's com.apple.quarantine attribute,
// following a symlink.
func removeQuarantineAttribute(path string) error {
	if err := unix.Removexattr(path, quarantineAttribute); err != nil && !errors.Is(err, unix.ENOATTR) {
		return fmt.Errorf("remove %s from %s: %w", quarantineAttribute, path, err)
	}
	return nil
}

// fileOwner returns the uid and gid that own path.
func fileOwner(path string) (int, int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("no owner for %s", path)
	}
	return int(st.Uid), int(st.Gid), nil
}

// runAgentAsAccount runs the agent binary bin with args as account, with the
// account's HOME, USER and LOGNAME and a PATH that finds Homebrew's programs.
func runAgentAsAccount(ctx context.Context, bin string, args []string, account macServiceAccount,
	stdout, stderr io.Writer) error {
	c := exec.CommandContext(ctx, bin, args...)
	c.Stdout, c.Stderr = stdout, stderr
	c.Dir = account.home
	c.Env = []string{"HOME=" + account.home, "USER=" + account.name, "LOGNAME=" + account.name,
		"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"}
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(account.uid), Gid: uint32(account.gid), //nolint:gosec // G115: ids from the local directory
	}}
	if err := c.Run(); err != nil {
		return fmt.Errorf("run %s as %s (uid %s): %w", bin, account.name, strconv.Itoa(account.uid), err)
	}
	return nil
}
