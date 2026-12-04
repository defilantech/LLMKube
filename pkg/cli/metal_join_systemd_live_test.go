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
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestSystemdAgentUnitLive installs, starts and removes the agent's unit
// against this user's real systemd instance. It writes the real unit path, so
// it runs only with LLMKUBE_TEST_SYSTEMD_USER=1, on Linux, with an instance
// that answers and no unit of a real join in the way. The shell's
// XDG_CONFIG_HOME and XDG_DATA_HOME point elsewhere than the instance's: the
// unit must still be where systemd loads it. Drop-ins written without a
// daemon-reload must count as systemd will count them, and leave must stop the
// engines in the state directory on the running agent's command line, though
// a drop-in moves its XDG_DATA_HOME.
func TestSystemdAgentUnitLive(t *testing.T) {
	if os.Getenv("LLMKUBE_TEST_SYSTEMD_USER") != "1" {
		t.Skip("set LLMKUBE_TEST_SYSTEMD_USER=1 to run against this user's systemd instance")
	}
	if goruntime.GOOS != goosLinux {
		t.Skipf("systemd user units are Linux only, not %s", goruntime.GOOS)
	}
	shellConfig, dataHome, movedDataHome := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", shellConfig)
	t.Setenv("XDG_DATA_HOME", dataHome)
	host, err := newMetalHost()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	manager, err := readSystemdManager(ctx, host)
	if err != nil {
		t.Fatalf("LLMKUBE_TEST_SYSTEMD_USER=1 but no systemd user instance answers: %v", err)
	}
	unitDir, err := systemdUnitDir(host, manager)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(unitDir, shellConfig) {
		t.Fatalf("unit directory %s follows the shell's XDG_CONFIG_HOME, which systemd does not read", unitDir)
	}
	checkLiveProc(t, host)
	paths := newSystemdAgentPaths(host, unitDir)
	dropInDir := paths.Unit + ".d"
	if _, err := os.Stat(paths.Unit); err == nil {
		t.Skipf("%s exists; not touching a real join", paths.Unit)
	}
	if _, err := os.Stat(dropInDir); err == nil {
		t.Skipf("%s exists; not touching a real join", dropInDir)
	}

	dir := t.TempDir()
	stopped, ran := filepath.Join(dir, "stop-engines-args"), filepath.Join(dir, "agent-args")
	bin := filepath.Join(dir, metalAgentBinary)
	script := "#!/bin/sh\nif [ \"$1\" = stop-engines ]; then printf '%s\\n' \"$@\" > '" + stopped + "'; exit 0; fi\n" +
		"printf '%s\\n' \"$XDG_DATA_HOME\" \"$@\" > '" + ran + "'\nexec sleep 600\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = host.systemctl(context.Background(), "disable", "--now", systemdAgentUnit)
		_ = os.Remove(paths.Unit)
		_ = os.RemoveAll(dropInDir)
		_, _ = host.systemctl(context.Background(), "daemon-reload")
	})
	writeDropIn := func(name, body string) string {
		t.Helper()
		if err := os.MkdirAll(dropInDir, 0o755); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dropInDir, name)
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil { //nolint:gosec // G306: a drop-in
			t.Fatal(err)
		}
		return f
	}

	activeState := func() string {
		props, _ := showSystemdAgentUnit(ctx, host, "ActiveState")
		return strings.TrimSpace(props["ActiveState"])
	}
	namespace := `live 100% $HOME "q" back\slash`
	args := []string{bin, "--kubeconfig", paths.Kubeconfig, "--namespace", namespace, "--state-dir", paths.Dir}
	// A drop-in that moves XDG_DATA_HOME, written before join's reload.
	writeDropIn("data.conf", "[Service]\nEnvironment=XDG_DATA_HOME="+movedDataHome+"\n")
	if _, err := installSystemdAgent(ctx, host, paths, agentServiceState{}, args, io.Discard); err != nil {
		t.Fatalf("install: %v", err)
	}
	waitLiveAgent(t, ctx, host, ran, append([]string{movedDataHome}, args[1:]...))
	checkLiveDropIns(t, ctx, host, paths, args, writeDropIn)

	// leave from a shell with another data home still finds the agent's.
	host.xdgDataHome = ""
	var out, errOut bytes.Buffer
	if err := runSystemdLeave(ctx, host, &out, &errOut); err != nil {
		t.Fatalf("leave: %v\n%s%s", err, out.String(), errOut.String())
	}
	if _, err := os.Stat(paths.Unit); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s after leave: %v, want removed", paths.Unit, err)
	}
	if state := activeState(); state == "active" {
		t.Errorf("the unit is %s after leave", state)
	}
	got, err := os.ReadFile(stopped)
	if want := strings.Join([]string{"stop-engines", "--kubeconfig", paths.Kubeconfig, "--namespace", namespace,
		"--state-dir", paths.Dir}, "\n") + "\n"; err != nil || string(got) != want {
		t.Errorf("stop-engines ran with %q (%v), want %q", got, err, want)
	}
}

// checkLiveProc checks join's /proc reads against this process: a listening
// socket, IPv4 and IPv6, and its environment.
func checkLiveProc(t *testing.T, host metalHost) {
	t.Helper()
	for _, addr := range []string{"127.0.0.1:0", ":0"} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if !host.pidListens(os.Getpid(), port) {
			t.Errorf("/proc does not show this process listening on %s (port %d)", addr, port)
		}
		_ = ln.Close()
	}
	if environ, err := host.procFile(os.Getpid(), "environ"); err != nil ||
		!slices.Contains(splitProcList(environ), "LLMKUBE_TEST_SYSTEMD_USER=1") {
		t.Errorf("/proc environ of this process: %v, want LLMKUBE_TEST_SYSTEMD_USER=1 in it", err)
	}
}

// waitLiveAgent waits for the unit to run and for the fake agent to write
// want (its XDG_DATA_HOME, then its arguments) to ran.
func waitLiveAgent(t *testing.T, ctx context.Context, host metalHost, ran string, want []string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for systemdAgentMainPID(ctx, host) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the unit has no main pid, want it running")
		}
		time.Sleep(200 * time.Millisecond)
	}
	for {
		got, err := os.ReadFile(ran)
		if err == nil && string(got) == strings.Join(want, "\n")+"\n" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("systemd started the agent with %q (%v), want XDG_DATA_HOME and arguments %q", got, err, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// checkLiveDropIns reads the running unit from the files systemd lists for
// it: its command line args and Environment drop-in, an ExecStart drop-in
// written without a daemon-reload, and one removed without a daemon-reload.
func checkLiveDropIns(t *testing.T, ctx context.Context, host metalHost, paths metalAgentPaths, args []string,
	writeDropIn func(name, body string) string) {
	t.Helper()
	unit, err := readSystemdAgentUnit(ctx, host, paths.Unit)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := unit.commandLine(); err != nil || strings.Join(got, "\x00") != strings.Join(args, "\x00") {
		t.Errorf("the unit's files give the command line %q (%v), want %q", got, err, args)
	}
	if len(unit.files) != 2 || unit.fragment() != paths.Unit || unit.execStartDropIn() != "" {
		t.Errorf("systemd lists files %+v, want the unit and its Environment drop-in", unit.files)
	}
	override := writeDropIn("exec.conf", "[Service]\nExecStart=\nExecStart=/bin/true\n")
	if unit, err = readSystemdAgentUnit(ctx, host, paths.Unit); err != nil || unit.execStartDropIn() != override {
		t.Errorf("unreloaded ExecStart drop-in: %q, %v; want %s", unit.execStartDropIn(), err, override)
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if unit, err = readSystemdAgentUnit(ctx, host, paths.Unit); err != nil || unit.execStartDropIn() != "" {
		t.Errorf("after removing the drop-in without a daemon-reload: %q, %v; want none", unit.execStartDropIn(), err)
	}
}

// TestSystemdEnvironmentMatchesSystemdLive: an Environment= setting with
// specifiers, quotes and escapes reads the same through
// splitSystemdEnvironment as through systemd's own parser
// (systemctl show --property=Environment), the home included, spaces and
// all. Opted into like TestSystemdAgentUnitLive.
func TestSystemdEnvironmentMatchesSystemdLive(t *testing.T) {
	if os.Getenv("LLMKUBE_TEST_SYSTEMD_USER") != "1" {
		t.Skip("set LLMKUBE_TEST_SYSTEMD_USER=1 to run against this user's systemd instance")
	}
	if goruntime.GOOS != goosLinux {
		t.Skipf("systemd user units are Linux only, not %s", goruntime.GOOS)
	}
	host, err := newMetalHost()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	manager, err := readSystemdManager(ctx, host)
	if err != nil {
		t.Fatalf("LLMKUBE_TEST_SYSTEMD_USER=1 but no systemd user instance answers: %v", err)
	}
	unitDir, err := systemdUnitDir(host, manager)
	if err != nil {
		t.Fatal(err)
	}
	const unit = "llmkube-env-probe.service"
	const setting = `XDG_DATA_HOME=%h/data "Q=a b" 'R=%%u\x41' S=$HOME/x`
	path := filepath.Join(unitDir, unit)
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[Service]\nExecStart=/bin/true\nEnvironment="+setting+"\n"),
		0o644); err != nil { //nolint:gosec // G306: a unit
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(path)
		_, _ = host.systemctl(context.Background(), "daemon-reload")
	})
	if _, err := host.systemctl(ctx, "daemon-reload"); err != nil {
		t.Fatal(err)
	}
	out, err := host.systemctl(ctx, "show", "--property=Environment", unit)
	if err != nil {
		t.Fatal(err)
	}
	theirs := splitShowWords(strings.TrimSpace(parseSystemctlShow(out)["Environment"]))
	ours, err := splitSystemdEnvironment(setting, systemdSpecifiers(host))
	if err != nil || strings.Join(ours, "\x00") != strings.Join(theirs, "\x00") {
		t.Errorf("Environment=%s: ours %q (%v), systemd's %q (home %q)", setting, ours, err, theirs, host.home)
	}
}

// TestUserLingersByUIDLive: loginctl show-user <uid> --property=Linger
// --value, which join asks when it knows no user name, gives the same answer
// as logind's linger file for the user. Opted into like
// TestSystemdAgentUnitLive; the workflow that runs it turns lingering on.
func TestUserLingersByUIDLive(t *testing.T) {
	if os.Getenv("LLMKUBE_TEST_SYSTEMD_USER") != "1" {
		t.Skip("set LLMKUBE_TEST_SYSTEMD_USER=1 to run against this user's systemd instance")
	}
	if goruntime.GOOS != goosLinux {
		t.Skipf("loginctl is Linux only, not %s", goruntime.GOOS)
	}
	name := currentUsername()
	if name == "" {
		t.Skip("this user has no name to read logind's linger file by")
	}
	byName, err := userLingers(name, os.Getuid(), nil)
	if err != nil {
		t.Fatalf("linger file for %s: %v", name, err)
	}
	byUID, err := userLingers("", os.Getuid(), func(args ...string) (string, error) {
		return runLoginctl(context.Background(), "loginctl", args...)
	})
	if err != nil || byUID != byName {
		t.Errorf("loginctl show-user %d: lingering %t, %v; want %t, as logind's linger file says",
			os.Getuid(), byUID, err, byName)
	}
}

// TestSystemdUserManagerWithoutXDGRuntimeDirLive: with XDG_RUNTIME_DIR
// unset, as in a shell from sudo -u, systemctl --user cannot reach a running
// instance even with DBUS_SESSION_BUS_ADDRESS set, and leave refuses, says
// to export XDG_RUNTIME_DIR and removes nothing. Opted into like
// TestSystemdAgentUnitLive.
func TestSystemdUserManagerWithoutXDGRuntimeDirLive(t *testing.T) {
	if os.Getenv("LLMKUBE_TEST_SYSTEMD_USER") != "1" {
		t.Skip("set LLMKUBE_TEST_SYSTEMD_USER=1 to run against this user's systemd instance")
	}
	if goruntime.GOOS != goosLinux {
		t.Skipf("systemd user units are Linux only, not %s", goruntime.GOOS)
	}
	for _, bus := range []string{"", "unix:path=/run/user/" + strconv.Itoa(os.Getuid()) + "/bus"} {
		t.Setenv("XDG_RUNTIME_DIR", "")
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", bus)
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		host, err := newMetalHost()
		if err != nil {
			t.Fatal(err)
		}
		paths := newSystemdAgentPaths(host, t.TempDir())
		if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.Token, []byte("token"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		err = runSystemdLeave(context.Background(), host, &out, &errOut)
		want := "export XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(os.Getuid())
		if err == nil || !strings.Contains(err.Error(), "removed nothing") || !strings.Contains(err.Error(), want) {
			t.Errorf("leave without XDG_RUNTIME_DIR (DBUS_SESSION_BUS_ADDRESS=%q): err = %v, want it to say %q",
				bus, err, want)
		}
		if _, err := os.Stat(paths.Token); err != nil {
			t.Errorf("leave without XDG_RUNTIME_DIR removed %s: %v", paths.Token, err)
		}
	}
}
