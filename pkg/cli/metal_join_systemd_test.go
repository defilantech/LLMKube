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
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/defilantech/llmkube/pkg/datadir"
	"github.com/defilantech/llmkube/pkg/metaljoin"
)

// fakeLinux stands in for the Linux host join and leave run on: a temporary
// home, a llmkube-metal-agent on PATH, and a systemctl --user that records
// its calls and, like systemd, starts only a unit whose file is on disk and
// sees drop-ins only as of its last daemon-reload.
type fakeLinux struct {
	home, agentBin, llamaServer string
	xdgDataHome                 string
	// managerConfigHome is XDG_CONFIG_HOME in the user instance's
	// environment, and unitPath its UnitPath when set.
	managerConfigHome, unitPath string
	// dropIns are the drop-in files on disk; loadedDropIns are the ones
	// systemd loaded at its last daemon-reload.
	dropIns, loadedDropIns []string
	// listening is the ports each pid listens on, as /proc shows them.
	listening map[int][]int
	// procs is /proc/<pid>/<name> for the running agent.
	procs map[int]map[string][]byte
	calls []string
	// failOn fails the calls that start with it, after the first failSkip.
	failOn   string
	failSkip int
	// onStart runs when enable --now starts the agent.
	onStart func()
	active  bool
	// startedUnit is the unit file as systemd read it at enable --now.
	startedUnit string
	// stuck: the agent keeps running through stop and disable --now.
	stuck bool
	// noUserManager: systemctl --user cannot reach the user's instance.
	noUserManager bool
	// xdgRuntimeDir is the shell's XDG_RUNTIME_DIR.
	xdgRuntimeDir string
	// username is the user's name, "" when it cannot be found.
	username  string
	lingering bool
	lingerErr error
	uid       int
	pid       int
	onAgent   func(args []string) error
	busy      map[string]error
	holders   map[int][]portHolder
}

func newFakeLinux(t *testing.T) *fakeLinux {
	t.Helper()
	m := &fakeLinux{home: t.TempDir(), uid: 1000, username: "agent", xdgRuntimeDir: "/run/user/1000"}
	m.agentBin = filepath.Join(t.TempDir(), "bin", metalAgentBinary)
	if err := os.MkdirAll(filepath.Dir(m.agentBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.agentBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	m.llamaServer = filepath.Join(filepath.Dir(m.agentBin), "llama-server")
	if err := os.WriteFile(m.llamaServer, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	prev := newMetalHost
	newMetalHost = func() (metalHost, error) { return m.host(t), nil }
	prevNode := joinTestNode
	joinTestNode = "host-a"
	t.Cleanup(func() { newMetalHost, joinTestNode = prev, prevNode })
	return m
}

func (m *fakeLinux) host(t *testing.T) metalHost {
	return metalHost{
		goos:          goosLinux,
		home:          m.home,
		uid:           m.uid,
		username:      m.username,
		xdgDataHome:   m.xdgDataHome,
		xdgRuntimeDir: m.xdgRuntimeDir,
		lingering:     func(context.Context) (bool, error) { return m.lingering, m.lingerErr },
		procFile: func(pid int, name string) ([]byte, error) {
			if raw, ok := m.procs[pid][name]; ok {
				return raw, nil
			}
			return nil, os.ErrNotExist
		},
		launchctl: func(_ context.Context, args ...string) (string, error) {
			t.Errorf("launchctl %q on a Linux host", args)
			return "", errors.New("no launchctl on Linux")
		},
		systemctl: m.systemctl,
		lookPath: func(name string) (string, error) {
			if name == metalAgentBinary {
				return m.agentBin, nil
			}
			return "", exec.ErrNotFound
		},
		llamaServerPaths: []string{m.llamaServer},
		executable:       func() (string, error) { return filepath.Join(m.home, "llmkube"), nil },
		runAgent: func(_ context.Context, bin string, args []string, _, _ io.Writer) error {
			call := "agent " + bin + " " + strings.Join(args, " ")
			if m.active {
				call += " (while the agent runs)"
			}
			m.calls = append(m.calls, call)
			if m.onAgent != nil {
				return m.onAgent(args)
			}
			return nil
		},
		listen: func(_, address string) (net.Listener, error) {
			if err, ok := m.busy[address]; ok {
				return nil, err
			}
			return fakeListener{}, nil
		},
		portHolders: func(_ context.Context, port int) []portHolder { return m.holders[port] },
		pidListens: func(pid, port int) bool {
			for _, p := range m.listening[pid] {
				if p == port {
					return true
				}
			}
			return false
		},
	}
}

// unitDir is where the fake user instance loads units from.
func (m *fakeLinux) unitDir() string {
	if m.managerConfigHome != "" {
		return filepath.Join(m.managerConfigHome, "systemd", "user")
	}
	return filepath.Join(m.home, ".config", "systemd", "user")
}

// unitPathValue is the fake instance's UnitPath.
func (m *fakeLinux) unitPathValue() string {
	if m.unitPath != "" {
		return m.unitPath
	}
	return "/run/user/1000/systemd/transient " + m.unitDir() + " /etc/systemd/user /usr/lib/systemd/user"
}

func (m *fakeLinux) paths() metalAgentPaths {
	return newSystemdAgentPaths(metalHost{home: m.home, xdgDataHome: m.xdgDataHome}, m.unitDir())
}

// fragment is the agent unit file systemd finds first on its UnitPath.
func (m *fakeLinux) fragment() (string, []byte) {
	for _, dir := range strings.Fields(m.unitPathValue()) {
		path := filepath.Join(dir, systemdAgentUnit)
		if raw, err := os.ReadFile(path); err == nil {
			return path, raw
		}
	}
	return "", nil
}

// readOnlySystemctl reports whether a systemctl --user call leaves what
// systemd runs as it was.
func readOnlySystemctl(call string) bool {
	return call == "daemon-reload" || strings.HasPrefix(call, "show ")
}

const (
	fakeManagerShow   = "show --property=UnitPath --property=Environment"
	fakeUnitFilesShow = "show --property=FragmentPath --property=DropInPaths " + systemdAgentUnit
)

func (m *fakeLinux) systemctl(_ context.Context, args ...string) (string, error) {
	call := strings.Join(args, " ")
	m.calls = append(m.calls, call)
	if m.noUserManager {
		return "", errors.New("systemctl --user " + call + ": exit status 1: Failed to connect to user scope bus " +
			"via local transport: No such file or directory")
	}
	if m.failOn != "" && strings.HasPrefix(call, m.failOn) {
		if m.failSkip == 0 {
			return "", errors.New("systemctl --user " + call + " failed")
		}
		m.failSkip--
	}
	switch call {
	case fakeManagerShow:
		env := "HOME=" + m.home + " PATH=/usr/bin"
		if m.managerConfigHome != "" {
			env += ` "XDG_CONFIG_HOME=` + m.managerConfigHome + `"`
		}
		return "Environment=" + env + "\nUnitPath=" + m.unitPathValue() + "\n", nil
	case "daemon-reload":
		m.loadedDropIns = nil
		for _, d := range m.dropIns {
			if _, err := os.Stat(d); err == nil {
				m.loadedDropIns = append(m.loadedDropIns, d)
			}
		}
	case fakeUnitFilesShow:
		fragment, _ := m.fragment()
		return "FragmentPath=" + fragment + "\nDropInPaths=" + strings.Join(m.loadedDropIns, " ") + "\n", nil
	case "stop " + systemdAgentUnit:
		m.active = m.stuck
	case "enable --now " + systemdAgentUnit:
		_, raw := m.fragment()
		if raw == nil {
			return "", errors.New("Failed to enable unit: Unit file " + systemdAgentUnit + " does not exist.")
		}
		m.startedUnit, m.active = string(raw), true
		if m.onStart != nil {
			m.onStart()
		}
	case "disable --now " + systemdAgentUnit:
		m.active = m.stuck
	case "show --property=MainPID " + systemdAgentUnit:
		if m.active {
			return "MainPID=" + strconv.Itoa(m.pid) + "\n", nil
		}
		return "MainPID=0\n", nil
	case "show --property=ActiveState " + systemdAgentUnit:
		if m.active {
			return "ActiveState=active\n", nil
		}
		return "ActiveState=inactive\n", nil
	}
	return "", nil
}

// agentStartsOnEnable makes the agent join starts renew its Lease and get
// verified.
func (m *fakeLinux) agentStartsOnEnable(t *testing.T, c client.Client, ns string) {
	m.onStart = func() { markVerified(t, c, ns, time.Now()) }
}

func (m *fakeLinux) systemctlCalls() []string {
	var out []string
	for _, c := range m.calls {
		if !strings.HasPrefix(c, "agent ") {
			out = append(out, c)
		}
	}
	return out
}

func requireLinuxNothingWritten(t *testing.T, m *fakeLinux) {
	t.Helper()
	if entries, _ := os.ReadDir(m.home); len(entries) != 0 {
		t.Errorf("a refused join wrote %v", entries)
	}
	requireNoSystemdChange(t, m, "a refused join")
}

// requireNoSystemdChange fails when a call in m changed systemd's state.
func requireNoSystemdChange(t *testing.T, m *fakeLinux, what string) {
	t.Helper()
	for _, c := range m.systemctlCalls() {
		if !readOnlySystemctl(c) {
			t.Errorf("%s ran systemctl --user %s", what, c)
		}
	}
}

// unitExecStart is the command line systemd would run for the unit join
// started.
func unitExecStart(t *testing.T, unit string) []string {
	t.Helper()
	args, err := systemdUnitExecStart([]byte(unit))
	if err != nil {
		t.Fatalf("read ExecStart from the unit: %v\n%s", err, unit)
	}
	return args
}

// TestSystemdJoinSetsUpTheAgent runs token create and join end to end on a
// Linux host: the credentials land under ~/.local/share/llmkube/metal-agent,
// the join Secret is gone, and systemd starts the unit join wrote under
// ~/.config/systemd/user with the agent's arguments, after a daemon-reload.
func TestSystemdJoinSetsUpTheAgent(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	joinString, p := issueJoinString(t, ns)
	host.agentStartsOnEnable(t, c, ns)

	stdout, stderr, err := runMetal(t, "join", joinString, "--wait", "30s")
	if err != nil {
		t.Fatalf("join: %v\nstderr: %s", err, stderr)
	}
	paths := host.paths()
	if want := filepath.Join(host.home, ".local", "share", "llmkube", "metal-agent"); paths.Dir != want {
		t.Fatalf("state directory %s, want %s", paths.Dir, want)
	}
	if want := filepath.Join(host.home, ".config", "systemd", "user", systemdAgentUnit); paths.Unit != want {
		t.Fatalf("unit %s, want %s", paths.Unit, want)
	}
	for path, want := range map[string]os.FileMode{paths.Dir: 0o700, paths.Token: 0o600, paths.Kubeconfig: 0o600,
		paths.Unit: 0o644} {
		if got := fileMode(t, path); got != want {
			t.Errorf("%s mode %o, want %o", path, got, want)
		}
	}
	assertAgentKubeconfig(t, paths, p, ns)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "llmkube-metal-host-a-join"},
		&corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("join Secret after join: %v, want NotFound", err)
	}

	want := []string{host.agentBin, "--kubeconfig", paths.Kubeconfig, "--namespace", ns, "--metal-node", "host-a",
		"--renew-service-account-token", "--log-level", "info", "--llama-server", host.llamaServer,
		"--state-dir=" + paths.Dir}
	if got := unitExecStart(t, host.startedUnit); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("agent arguments %q, want %q", got, want)
	}
	for _, line := range []string{metalJoinUnitMarker, "Restart=on-failure", "KillMode=process",
		"WantedBy=default.target", "Documentation=https://llmkube.com/docs/guides/linux-host-agent",
		`Environment="XDG_DATA_HOME=` + filepath.Join(host.home, ".local", "share") + `"`} {
		if !strings.Contains(host.startedUnit, line+"\n") {
			t.Errorf("the unit has no %q line:\n%s", line, host.startedUnit)
		}
	}
	wantCalls := []string{fakeManagerShow, "daemon-reload", fakeUnitFilesShow, "daemon-reload",
		"stop " + systemdAgentUnit, "enable --now " + systemdAgentUnit}
	if got := host.systemctlCalls(); strings.Join(got, "; ") != strings.Join(wantCalls, "; ") {
		t.Errorf("systemctl --user calls %q, want %q", got, wantCalls)
	}
	if !strings.Contains(stdout, "Host host-a joined: the cluster reaches it at 100.64.0.2:9443 (log: "+
		systemdAgentLogs+")") {
		t.Errorf("join does not say where the cluster reaches the host and where its log is: %q", stdout)
	}
	if !strings.Contains(stderr, "sudo loginctl enable-linger agent") {
		t.Errorf("join without lingering does not say how to keep the agent running after logout: %q", stderr)
	}
	if !strings.Contains(stderr, "verify it can reach this host") {
		t.Errorf("join on Linux calls the host a Mac: %q", stderr)
	}
}

// TestSystemdJoinFollowsXDGDirs: join writes the credentials under the
// shell's XDG_DATA_HOME and pins it in the unit, so the agent's default state
// directory is the one holding them, and writes the unit under the user
// instance's own XDG_CONFIG_HOME, where systemd loads it from.
func TestSystemdJoinFollowsXDGDirs(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	host.lingering = true
	host.xdgDataHome = filepath.Join(host.home, "data 100%")
	host.managerConfigHome = filepath.Join(host.home, "conf")
	joinString, _ := issueJoinString(t, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0")
	if err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	for _, f := range []string{filepath.Join(host.xdgDataHome, "llmkube", "metal-agent", "kubeconfig"),
		filepath.Join(host.managerConfigHome, "systemd", "user", systemdAgentUnit)} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("join did not write %s: %v", f, err)
		}
	}
	if want := `Environment="XDG_DATA_HOME=` + strings.ReplaceAll(host.xdgDataHome, "%", "%%") + `"`; !strings.Contains(
		host.startedUnit, want+"\n") {
		t.Errorf("the unit does not set %s:\n%s", want, host.startedUnit)
	}
	if got := unitExecStart(t, host.startedUnit); got[2] != paths.Kubeconfig {
		t.Errorf("agent --kubeconfig %q, want %s", got[2], paths.Kubeconfig)
	}
	if strings.Contains(stderr, "enable-linger") {
		t.Errorf("join suggests lingering where it is on: %q", stderr)
	}
}

// TestSystemdJoinWritesTheUnitWhereSystemdLoadsIt: the unit directory comes
// from the user instance, checked against its UnitPath. An XDG_CONFIG_HOME
// the instance has but does not search falls back to ~/.config, and with no
// directory on the UnitPath join refuses before it spends the string.
func TestSystemdJoinWritesTheUnitWhereSystemdLoadsIt(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	t.Run("the instance's XDG_CONFIG_HOME is not on its UnitPath", func(t *testing.T) {
		host := newFakeLinux(t)
		home := filepath.Join(host.home, ".config", "systemd", "user")
		host.managerConfigHome = filepath.Join(host.home, "conf")
		host.unitPath = "/etc/systemd/user " + home
		joinString, _ := issueJoinString(t, ns)
		if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
			t.Fatalf("join: %v\n%s", err, stderr)
		}
		if _, err := os.Stat(filepath.Join(home, systemdAgentUnit)); err != nil {
			t.Errorf("join did not write the unit in %s, on the UnitPath: %v", home, err)
		}
	})
	t.Run("a unit file ahead of join's on the UnitPath", func(t *testing.T) {
		host := newFakeLinux(t)
		ahead, behind := t.TempDir(), t.TempDir()
		for _, dir := range []string{ahead, behind} {
			if err := os.WriteFile(filepath.Join(dir, systemdAgentUnit), []byte("[Service]\nExecStart=/opt/agent\n"),
				0o600); err != nil {
				t.Fatal(err)
			}
		}
		host.unitPath = ahead + " " + host.unitDir() + " " + behind
		joinString, _ := issueJoinString(t, ns)
		_, _, err := runMetal(t, "join", joinString, "--wait", "0")
		if err == nil || !strings.Contains(err.Error(), "ahead of") {
			t.Errorf("join under a unit file systemd loads first: err = %v, want a refusal", err)
		}
		requireLinuxNothingWritten(t, host)
		requireJoinStringUnused(t, c, ns)

		// One systemd searches after join's directory is shadowed by join's.
		host.unitPath = host.unitDir() + " " + behind
		if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
			t.Errorf("join over a unit file behind its own: %v\n%s", err, stderr)
		}
	})
	t.Run("no candidate on the UnitPath", func(t *testing.T) {
		host := newFakeLinux(t)
		host.unitPath = "/etc/systemd/user /usr/lib/systemd/user"
		joinString, _ := issueJoinString(t, ns)
		_, _, err := runMetal(t, "join", joinString, "--wait", "0")
		if err == nil || !strings.Contains(err.Error(), "never loads") || !strings.Contains(err.Error(),
			"has not been used") {
			t.Errorf("join with no unit directory on the UnitPath: err = %v, want a refusal", err)
		}
		requireLinuxNothingWritten(t, host)
		requireJoinStringUnused(t, c, ns)
	})
}

// TestSystemdJoinRefusesAnExecStartDropIn: systemd would run a drop-in's
// ExecStart instead of join's, so join refuses before it spends the string.
// A drop-in that sets anything else does not stop it.
func TestSystemdJoinRefusesAnExecStartDropIn(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	dir := t.TempDir()
	override, env := filepath.Join(dir, "override.conf"), filepath.Join(dir, "env.conf")
	for f, raw := range map[string]string{override: "[Service]\nExecStart=\nExecStart=/opt/agent\n",
		env: "[Service]\nEnvironment=GOMAXPROCS=2\n"} {
		if err := os.WriteFile(f, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host := newFakeLinux(t)
	host.dropIns = []string{env, override}
	joinString, _ := issueJoinString(t, ns)
	_, _, err := runMetal(t, "join", joinString, "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), override) || !strings.Contains(err.Error(), "sets ExecStart") {
		t.Errorf("join under an ExecStart drop-in: err = %v, want a refusal naming %s", err, override)
	}
	requireLinuxNothingWritten(t, host)
	requireJoinStringUnused(t, c, ns)

	host.dropIns = []string{env}
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join under an Environment drop-in: %v\n%s", err, stderr)
	}
}

// TestSystemdJoinRefusesBeforeAnyChange: no reachable user instance, root,
// or no llama-server for the default runtime stop join before it writes a
// file, starts anything, or redeems the token.
func TestSystemdJoinRefusesBeforeAnyChange(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	joinString, _ := issueJoinString(t, ns)
	for _, tc := range []struct {
		name  string
		setup func(*fakeLinux)
		args  []string
		want  []string
	}{
		{"no systemd user instance", func(m *fakeLinux) { m.noUserManager = true }, nil,
			[]string{"systemd instance does not answer", "XDG_RUNTIME_DIR is /run/user/1000, so the instance must " +
				"be running", "loginctl enable-linger agent", "has not been used"}},
		{"no XDG_RUNTIME_DIR", func(m *fakeLinux) { m.noUserManager, m.xdgRuntimeDir = true, "" }, nil,
			[]string{"XDG_RUNTIME_DIR is not set", "export XDG_RUNTIME_DIR=/run/user/1000",
				"loginctl enable-linger agent", "has not been used"}},
		{"another user's XDG_RUNTIME_DIR", func(m *fakeLinux) { m.noUserManager, m.xdgRuntimeDir = true, "/run/user/0" },
			nil, []string{"XDG_RUNTIME_DIR is /run/user/0, not this user's /run/user/1000",
				"export XDG_RUNTIME_DIR=/run/user/1000", "has not been used"}},
		{"no user name", func(m *fakeLinux) { m.noUserManager, m.username = true, "" }, nil,
			[]string{"loginctl enable-linger 1000"}},
		{"root", func(m *fakeLinux) { m.uid = 0 }, nil, []string{"not as root or with sudo"}},
		{"no llama-server for the default runtime", func(m *fakeLinux) { _ = os.Remove(m.llamaServer) }, nil,
			[]string{"llama-server not found", "runtime=ollama", "distribution's llama.cpp package"}},
		{"no llama-server for --runtime llama-server", func(m *fakeLinux) { _ = os.Remove(m.llamaServer) },
			[]string{"--agent-arg", "runtime=llama-server"}, []string{"llama-server not found"}},
		{"a --llama-server that is not there", nil, []string{"--llama-server", "/nowhere/llama-server",
			"--agent-arg", "runtime=ollama"}, []string{"not an executable file"}},
		{"a macOS-only runtime", func(m *fakeLinux) { _ = os.Remove(m.llamaServer) },
			[]string{"--agent-arg", "runtime=omlx"}, []string{"runtime=omlx", "only on macOS", "has not been used"}},
		{"a macOS-only binary flag", nil, []string{"--agent-arg", "mlx-server-bin=/opt/mlx-server"},
			[]string{"mlx-server-bin", "only on macOS"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeLinux(t)
			if tc.setup != nil {
				tc.setup(host)
			}
			_, _, err := runMetal(t, append([]string{"join", joinString, "--wait", "0"}, tc.args...)...)
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("join: err = %v, want a refusal mentioning %q", err, want)
				}
			}
			requireLinuxNothingWritten(t, host)
		})
	}
	requireJoinStringUnused(t, c, ns)
}

// TestSystemdJoinWithoutLlamaServerForAnotherRuntime: the agent starts
// without llama-server when its runtime is another one, so join does too,
// and does not name a llama-server the agent would not find.
func TestSystemdJoinWithoutLlamaServerForAnotherRuntime(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	_ = os.Remove(host.llamaServer)
	joinString, _ := issueJoinString(t, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0", "--agent-arg", "runtime=ollama",
		"--agent-arg", "ollama-port=8000")
	if err != nil {
		t.Fatalf("join --agent-arg runtime=ollama without llama-server: %v\n%s", err, stderr)
	}
	got := unitExecStart(t, host.startedUnit)
	for _, a := range got {
		if strings.HasPrefix(a, "--llama-server") {
			t.Errorf("agent arguments %q name llama-server, which join did not find", got)
		}
	}
	if tail := strings.Join(got[len(got)-2:], " "); tail != "--runtime=ollama --ollama-port=8000" {
		t.Errorf("agent arguments end %q, want the given runtime and port", tail)
	}
	if !strings.Contains(stderr, "runs --runtime ollama without llama.cpp") {
		t.Errorf("join does not say the agent runs without llama.cpp: %q", stderr)
	}

	// A re-join keeps the runtime, so it still needs no llama-server.
	joinString, _ = issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("re-join keeping runtime=ollama: %v\n%s", err, stderr)
	}
	if got := unitExecStart(t, host.startedUnit); !strings.Contains(strings.Join(got, " "), "--runtime=ollama") {
		t.Errorf("re-join dropped the runtime: %q", got)
	}
}

// TestSystemdRejoinStopsThePreviousAgentFirst: a re-join keeps the previous
// unit's arguments, passes the ports the agent it replaces holds, and stops
// that agent before it starts the new one.
func TestSystemdRejoinStopsThePreviousAgentFirst(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0", "--agent-arg", "port=9091"); err != nil {
		t.Fatalf("first join: %v\n%s", err, stderr)
	}
	const agentPID = 4242
	host.pid, host.calls = agentPID, nil
	host.busy = map[string]error{"127.0.0.1:9091": addrInUse, ":9443": addrInUse}
	running := []portHolder{{pid: agentPID, command: metalAgentBinary}}
	host.holders = map[int][]portHolder{9091: running, 9443: running}

	joinString, _ = issueJoinString(t, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0")
	if err != nil {
		t.Fatalf("re-join over the running agent: %v\n%s", err, stderr)
	}
	for _, want := range []string{"keeping agent arguments from the previous join: --port=9091",
		"port 9443 is held by the agent this join replaces (pid 4242)"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("re-join does not say %q: %q", want, stderr)
		}
	}
	calls := strings.Join(host.systemctlCalls(), "; ")
	if !strings.HasSuffix(calls, "daemon-reload; stop "+systemdAgentUnit+"; enable --now "+systemdAgentUnit) {
		t.Errorf("systemctl --user calls %q, want the old agent stopped before the new one starts", calls)
	}

	// No lsof: /proc shows the running unit's main pid listening.
	host.holders = nil
	host.active = true
	host.listening = map[int][]int{agentPID: {9091, 9443}}
	joinString, _ = issueJoinString(t, ns)
	_, stderr, err = runMetal(t, "join", joinString, "--wait", "0")
	if err != nil {
		t.Fatalf("re-join over the running agent without lsof: %v\n%s", err, stderr)
	}
	if want := "port 9443 is held by the agent this join replaces (pid 4242)"; !strings.Contains(stderr, want) {
		t.Errorf("re-join without lsof does not say %q: %q", want, stderr)
	}

	// The port's holder is not the unit's main pid.
	host.active = true
	host.listening = map[int][]int{agentPID: {9091}}
	joinString, _ = issueJoinString(t, ns)
	_, _, err = runMetal(t, "join", joinString, "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), "port 9443") || !strings.Contains(err.Error(),
		"systemd would restart it") {
		t.Errorf("port held by another process: err = %v, want a refusal for 9443", err)
	}
	requireJoinStringUnused(t, c, ns)
}

// TestSystemdJoinKeepsAUnitItDidNotWrite: a host whose agent runs from a unit
// written by hand keeps it unless --force, which keeps a copy outside the
// unit directories for leave to point back to.
func TestSystemdJoinKeepsAUnitItDidNotWrite(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	paths := host.paths()
	const own = "[Service]\nExecStart=/opt/agent --namespace edge\n"
	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Unit, []byte(own), 0o644); err != nil { //nolint:gosec // G306: a unit
		t.Fatal(err)
	}
	joinString, _ := issueJoinString(t, ns)
	_, _, err := runMetal(t, "join", joinString, "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), "did not install") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("join over another unit: err = %v, want a refusal naming --force", err)
	}
	if got, _ := os.ReadFile(paths.Unit); string(got) != own {
		t.Errorf("a refused join left the unit %q", got)
	}
	requireNoSystemdChange(t, host, "a refused join")
	requireJoinStringUnused(t, c, ns)

	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0", "--force")
	if err != nil {
		t.Fatalf("join --force: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "join does not keep the arguments of the systemd unit it replaces") {
		t.Errorf("join --force does not say the replaced unit's arguments are not kept: %q", stderr)
	}
	if kept, err := os.ReadFile(paths.UnitBackup); err != nil || string(kept) != own {
		t.Errorf("backup %s = %q, %v; want the replaced unit", paths.UnitBackup, kept, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(paths.Unit)); len(entries) != 1 {
		t.Errorf("the unit directory holds %d files, want only join's unit", len(entries))
	}
	stdout, _, err := runMetal(t, "leave")
	if err != nil {
		t.Fatalf("leave: %v", err)
	}
	if !strings.Contains(stdout, "cp \""+paths.UnitBackup+"\" \""+paths.Unit+"\" && "+systemdStartHint) {
		t.Errorf("leave does not say how to restore the replaced unit: %q", stdout)
	}
}

// TestSystemdLeaveUndoesJoin: leave stops and disables the unit, runs the
// agent's stop-engines once it has stopped and before the credentials go,
// removes the unit and the credentials, reloads systemd, and keeps the rest
// of the state directory.
func TestSystemdLeaveUndoesJoin(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	script := []byte("#!/bin/sh\n# usage: llmkube-metal-agent " + metaljoin.StopEnginesCommand + " [flags]\n")
	if err := os.WriteFile(host.agentBin, script, 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	identity := filepath.Join(paths.Dir, "ingress", "ingress-key.pem")
	if err := os.MkdirAll(filepath.Dir(identity), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	host.calls = nil
	credentialsPresent := false
	host.onAgent = func([]string) error {
		_, errKC := os.Stat(paths.Kubeconfig)
		credentialsPresent = errKC == nil
		return nil
	}

	stdout, _, err := runMetal(t, "leave")
	if err != nil {
		t.Fatalf("leave: %v", err)
	}
	for _, f := range []string{paths.Unit, paths.Kubeconfig, paths.Token} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after leave: %v, want removed", f, err)
		}
	}
	requireExist(t, "leave", identity)
	wantCalls := []string{fakeManagerShow, "daemon-reload", fakeUnitFilesShow,
		"disable --now " + systemdAgentUnit,
		"show --property=ActiveState " + systemdAgentUnit,
		"agent " + host.agentBin + " " + strings.Join(metaljoin.StopEnginesArgs(
			[]string{"--kubeconfig", paths.Kubeconfig, "--namespace", ns, "--state-dir", paths.Dir},
			paths.Kubeconfig), " "),
		"daemon-reload"}
	if strings.Join(host.calls, "; ") != strings.Join(wantCalls, "; ") {
		t.Errorf("leave calls %q, want %q", host.calls, wantCalls)
	}
	if !credentialsPresent {
		t.Error("stop-engines ran after leave removed the kubeconfig it withdraws endpoints with")
	}
	if !strings.Contains(stdout, "left the cluster on this host") ||
		!strings.Contains(stdout, "llmkube metal remove host-a -n "+ns) {
		t.Errorf("leave does not say how to revoke the host: %q", stdout)
	}

	stdout, _, err = runMetal(t, "leave")
	if err != nil || !strings.Contains(stdout, "this host has not joined") {
		t.Errorf("second leave: %q, %v; want nothing to remove", stdout, err)
	}
}

// TestSystemdLeaveRemovesNothingWhileTheAgentRuns: an agent still running
// after disable --now could start an engine after stop-engines, and one
// leave cannot reach systemd to stop may be running, so leave stops there.
func TestSystemdLeaveRemovesNothingWhileTheAgentRuns(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	for _, tc := range []struct {
		name  string
		setup func()
		want  string
	}{
		{"still active", func() { host.stuck = true }, "the agent is not stopped"},
		{"no systemd user instance", func() { host.stuck, host.noUserManager = false, true }, "removed nothing"},
		{"no XDG_RUNTIME_DIR", func() { host.xdgRuntimeDir = "" }, "export XDG_RUNTIME_DIR=/run/user/1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			host.calls = nil
			_, _, err := runMetal(t, "leave")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("leave: err = %v, want %q", err, tc.want)
			}
			requireExist(t, "a refused leave", paths.Unit, paths.Kubeconfig, paths.Token)
			if runs := agentRuns(host.calls); len(runs) != 0 {
				t.Errorf("a refused leave ran %q", runs)
			}
		})
	}
}

// TestSystemdLeaveRemovesNothingWithoutTheInstance: without the user's
// systemd instance leave cannot tell where join put the unit, here outside
// ~/.config, so it removes nothing rather than the credentials of an agent it
// did not find.
func TestSystemdLeaveRemovesNothingWithoutTheInstance(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	host.managerConfigHome = filepath.Join(host.home, "conf")
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	host.noUserManager = true
	_, _, err := runMetal(t, "leave")
	if err == nil || !strings.Contains(err.Error(), "removed nothing") {
		t.Errorf("leave without the instance: err = %v, want a refusal", err)
	}
	requireExist(t, "leave without the instance", paths.Unit, paths.Kubeconfig, paths.Token)
}

// joinWithStateDirlessDropIn joins host and adds a drop-in whose ExecStart
// names no --state-dir, with the extra [Service] lines env.
func joinWithStateDirlessDropIn(t *testing.T, host *fakeLinux, ns, env string) metalAgentPaths {
	t.Helper()
	if err := os.WriteFile(host.agentBin, []byte("#!/bin/sh\n# "+metaljoin.StopEnginesCommand+"\n"),
		0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	dropIn := filepath.Join(t.TempDir(), "override.conf")
	if err := os.WriteFile(dropIn, []byte("[Service]\nExecStart=\nExecStart="+host.agentBin+" --kubeconfig "+
		paths.Kubeconfig+" --namespace "+ns+"\n"+env), 0o600); err != nil {
		t.Fatal(err)
	}
	host.dropIns = []string{dropIn}
	return paths
}

// TestSystemdLeaveUsesTheUnitsDataHome: with an ExecStart that names no
// --state-dir and no agent running, stop-engines gets the default state
// directory under the XDG_DATA_HOME the unit's Environment= settings give
// the agent, the last one winning, read as systemd reads Environment=:
// quotes and C escapes undone, %h and %% expanded, $ literal. leave says
// which directory it used, and refuses a specifier it does not expand.
func TestSystemdLeaveUsesTheUnitsDataHome(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	for _, tc := range []struct {
		name, env, want, refusal string
	}{
		{"quoted", `Environment="XDG_DATA_HOME=/srv/data"` + "\n", "/srv/data/llmkube/metal-agent", ""},
		{"home and percent specifiers", "Environment=XDG_DATA_HOME=%h/data%%\n", "/data%/llmkube/metal-agent", ""},
		{"a dollar sign and an escape", `Environment='XDG_DATA_HOME=/srv/$x\x41'` + "\n", "/srv/$xA/llmkube/metal-agent", ""},
		{"an unknown specifier", "Environment=XDG_DATA_HOME=%Z/data\n", "", "specifier %Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeLinux(t)
			paths := joinWithStateDirlessDropIn(t, host, ns, tc.env)
			want := tc.want
			if strings.HasPrefix(want, "/data") {
				want = host.home + want
			}
			host.active, host.calls = false, nil
			stdout, _, err := runMetal(t, "leave")
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Errorf("leave: err = %v, want a refusal naming %q", err, tc.refusal)
				}
				requireExist(t, "a refused leave", paths.Unit, paths.Kubeconfig, paths.Token)
				return
			}
			if err != nil {
				t.Fatalf("leave: %v", err)
			}
			if runs := agentRuns(host.calls); len(runs) != 1 || !strings.Contains(runs[0], "--state-dir "+want) {
				t.Errorf("stop-engines runs %q, want one with --state-dir %s", runs, want)
			}
			if !strings.Contains(stdout, "using the state directory "+want) {
				t.Errorf("leave does not say which state directory it used: %q", stdout)
			}
			for _, f := range []string{paths.Unit, paths.Kubeconfig, paths.Token} {
				if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s after leave: %v, want removed", f, err)
				}
			}
		})
	}
}

// TestSystemdLeaveRefusesARunningAgentItCannotRead: an agent that runs but
// whose environment cannot be read, or sets neither HOME nor XDG_DATA_HOME,
// is refused, saying it runs, rather than given the unit's XDG_DATA_HOME.
func TestSystemdLeaveRefusesARunningAgentItCannotRead(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	const pid = 4242
	for name, procs := range map[string]map[string][]byte{
		"environ unreadable": {},
		"no HOME":            {"environ": []byte("PATH=/usr/bin\x00")},
	} {
		t.Run(name, func(t *testing.T) {
			host := newFakeLinux(t)
			paths := joinWithStateDirlessDropIn(t, host, ns, "")
			host.active, host.pid, host.calls = true, pid, nil
			host.procs = map[int]map[string][]byte{pid: procs}
			stdout, _, err := runMetal(t, "leave")
			if err == nil || !strings.Contains(err.Error(), "the agent is running (PID 4242)") {
				t.Errorf("leave: err = %v, want a refusal saying the agent runs", err)
			}
			if strings.Contains(stdout, "is not running") {
				t.Errorf("leave says the running agent is not running: %q", stdout)
			}
			requireExist(t, "a refused leave", paths.Unit, paths.Kubeconfig, paths.Token)
			if runs := agentRuns(host.calls); len(runs) != 0 {
				t.Errorf("a refused leave ran %q", runs)
			}
		})
	}
}

// TestSystemdUnitDirWithASpacedHome: systemctl show quotes a UnitPath entry
// with a space, as systemd 257 prints it for a home of "/home/a b", and the
// unit directory and search order come out of the quoted entries.
func TestSystemdUnitDirWithASpacedHome(t *testing.T) {
	const show = "UnitPath=\"/home/a b/.config/systemd/user.control\" /run/user/1001/systemd/transient " +
		"\"/home/a b/.config/systemd/user\" /etc/systemd/user /usr/lib/systemd/user\n" +
		"Environment=\"HOME=/home/a b\" LANG=C.UTF-8\n"
	host := metalHost{home: "/home/a b", systemctl: func(context.Context, ...string) (string, error) {
		return show, nil
	}}
	manager, err := readSystemdManager(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := systemdUnitDir(host, manager)
	if err != nil || dir != "/home/a b/.config/systemd/user" {
		t.Fatalf("unit directory %q, %v; want /home/a b/.config/systemd/user", dir, err)
	}
	if !unitPathBefore(manager.unitPath, "/run/user/1001/systemd/transient", dir) ||
		unitPathBefore(manager.unitPath, "/etc/systemd/user", dir) {
		t.Errorf("search order of %q is wrong around %s", manager.unitPath, dir)
	}
}

func TestSplitSystemdEnvironment(t *testing.T) {
	specs := systemdSpecifiers(metalHost{home: "/home/u", username: "u", uid: 1000})
	for in, want := range map[string]string{
		`A=1 "B=two words" C=$D`:   "A=1|B=two words|C=$D",
		`X=%h:%u:%U:%t:%%`:         "X=/home/u:u:1000:/run/user/1000:%",
		`'Y=\x41\n'`:               "Y=A\n",
		`Z="a\"b"`:                 `Z=a"b`,
		`XDG_DATA_HOME=/srv/$HOME`: "XDG_DATA_HOME=/srv/$HOME",
	} {
		got, err := splitSystemdEnvironment(in, specs)
		if err != nil || strings.Join(got, "|") != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
	for in, want := range map[string]string{"X=%Z": "specifier %Z", "X=%": "lone %", `X="a`: "unterminated"} {
		if _, err := splitSystemdEnvironment(in, specs); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", in, err, want)
		}
	}
	if _, err := splitSystemdEnvironment("X=%u", systemdSpecifiers(metalHost{uid: 1000})); err == nil {
		t.Error("%u with no user name: want an error")
	}

	// systemd splits and unquotes first, then expands each word's
	// specifiers, so a home with a space stays one value.
	spaced := systemdSpecifiers(metalHost{home: "/home/a b", username: "ab", uid: 1000})
	got, err := splitSystemdEnvironment("XDG_DATA_HOME=%h/data Y=1", spaced)
	if err != nil || strings.Join(got, "|") != "XDG_DATA_HOME=/home/a b/data|Y=1" {
		t.Errorf("%%h with a space: %q, %v; want XDG_DATA_HOME=/home/a b/data and Y=1", got, err)
	}
}

// TestSystemdLeaveSaysWhatDisableDid: a leave that stops short after
// disable --now says the unit is disabled, and stopped when it is, and that
// the engines and files were left alone.
func TestSystemdLeaveSaysWhatDisableDid(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	if err := os.WriteFile(host.agentBin, []byte("#!/bin/sh\n# "+metaljoin.StopEnginesCommand+"\n"),
		0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	for _, tc := range []struct {
		name  string
		setup func()
		want  []string
	}{
		{"still active", func() { host.stuck = true }, []string{
			"disable --now disabled " + systemdAgentUnit, "the agent is not stopped (active)",
			"left its engines running and the unit, kubeconfig and token in place"}},
		{"stop-engines fails", func() {
			host.stuck = false
			host.onAgent = func([]string) error { return errors.New("exit status 1") }
		}, []string{"the agent is stopped and " + systemdAgentUnit + " disabled",
			"could not stop all its engines and left the unit, kubeconfig and token in place"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			_, _, err := runMetal(t, "leave")
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("leave: err = %v, want %q", err, want)
				}
			}
			if err != nil && strings.Contains(err.Error(), "nothing was stopped") {
				t.Errorf("leave says nothing was stopped after disable --now: %v", err)
			}
			requireExist(t, "a refused leave", paths.Unit, paths.Kubeconfig, paths.Token)
		})
	}
}

// TestSystemdLeaveStopsTheRunningAgentsEngines: with a drop-in's ExecStart
// that names no --state-dir, stop-engines gets the state directory the
// running agent's environment in /proc gives it, here moved by a drop-in;
// with neither that nor an XDG_DATA_HOME in the unit, leave refuses.
func TestSystemdLeaveStopsTheRunningAgentsEngines(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	if err := os.WriteFile(host.agentBin, []byte("#!/bin/sh\n# "+metaljoin.StopEnginesCommand+"\n"),
		0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	dropIn := filepath.Join(t.TempDir(), "override.conf")
	if err := os.WriteFile(dropIn, []byte("[Service]\nExecStart=\nExecStart="+host.agentBin+" --kubeconfig "+
		paths.Kubeconfig+" --namespace "+ns+"\nEnvironment=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host.dropIns = []string{dropIn}

	// Not running, and the drop-in clears the unit's XDG_DATA_HOME: nothing
	// says where the engine records are.
	host.active, host.calls = false, nil
	_, _, err := runMetal(t, "leave")
	if err == nil || !strings.Contains(err.Error(), "names no --state-dir") {
		t.Errorf("leave with no --state-dir and no running agent: err = %v, want a refusal", err)
	}
	requireExist(t, "a refused leave", paths.Unit, paths.Kubeconfig, paths.Token)

	// Running, with a drop-in that moved XDG_DATA_HOME.
	const pid = 4242
	host.active, host.pid, host.calls = true, pid, nil
	host.procs = map[int]map[string][]byte{pid: {
		"environ": []byte("HOME=" + host.home + "\x00XDG_DATA_HOME=/mnt/ssd\x00"),
	}}
	if _, _, err := runMetal(t, "leave"); err != nil {
		t.Fatalf("leave: %v", err)
	}
	if runs := agentRuns(host.calls); len(runs) != 1 ||
		!strings.Contains(runs[0], "--state-dir /mnt/ssd/llmkube/metal-agent") {
		t.Errorf("stop-engines runs %q, want the running agent's state directory", runs)
	}
}

// TestSystemdRejoinKeepsTheCredentialDirectory: a re-join from a shell with
// another XDG_DATA_HOME keeps the credentials where the unit names them, so
// leave finds every token join wrote.
func TestSystemdRejoinKeepsTheCredentialDirectory(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	first := host.paths()
	host.xdgDataHome = filepath.Join(host.home, "data")
	joinString, _ = issueJoinString(t, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0")
	if err != nil {
		t.Fatalf("re-join: %v\n%s", err, stderr)
	}
	if got := unitExecStart(t, host.startedUnit); got[2] != first.Kubeconfig {
		t.Errorf("re-join's --kubeconfig %s, want the first join's %s", got[2], first.Kubeconfig)
	}
	if _, err := os.Stat(host.xdgDataHome); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("re-join wrote under the shell's XDG_DATA_HOME %s: %v", host.xdgDataHome, err)
	}
	if strings.Contains(stderr, "keeping agent arguments") {
		t.Errorf("re-join calls its own --state-dir kept from the previous join: %q", stderr)
	}
	if want := `Environment="XDG_DATA_HOME=` + filepath.Join(host.home, ".local", "share") + `"`; !strings.Contains(
		host.startedUnit, want+"\n") {
		t.Errorf("re-join's unit does not pin %s:\n%s", want, host.startedUnit)
	}
}

// TestSystemdJoinSeesDropInsWithoutADaemonReload: join reloads systemd before
// it reads the unit, so an ExecStart drop-in written without a daemon-reload
// is refused, and one removed without a daemon-reload stops nothing.
func TestSystemdJoinSeesDropInsWithoutADaemonReload(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	override := filepath.Join(t.TempDir(), "override.conf")
	if err := os.WriteFile(override, []byte("[Service]\nExecStart=\nExecStart=/opt/agent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host.dropIns = []string{override}
	joinString, _ := issueJoinString(t, ns)
	_, _, err := runMetal(t, "join", joinString, "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), "sets ExecStart") {
		t.Errorf("join with an unreloaded ExecStart drop-in: err = %v, want a refusal", err)
	}
	requireJoinStringUnused(t, c, ns)

	// Loaded at the last reload, then removed from disk.
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Errorf("join after the drop-in was removed without a daemon-reload: %v\n%s", err, stderr)
	}
}

// TestSystemdReachHint names the fix for each XDG_RUNTIME_DIR.
func TestSystemdReachHint(t *testing.T) {
	for _, tc := range []struct {
		dir, want, notWant string
	}{
		{"", "XDG_RUNTIME_DIR is not set in this shell", "is /run/user"},
		{"/run/user/1000", "XDG_RUNTIME_DIR is /run/user/1000, so the instance must be running", "export"},
		{"/run/user/0", "XDG_RUNTIME_DIR is /run/user/0, not this user's /run/user/1000", "is not set"},
	} {
		got := systemdReachHint(metalHost{uid: 1000, username: "agent", xdgRuntimeDir: tc.dir})
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.notWant) {
			t.Errorf("XDG_RUNTIME_DIR=%q: %q, want %q and not %q", tc.dir, got, tc.want, tc.notWant)
		}
		if tc.dir != "/run/user/1000" && !strings.Contains(got, "export XDG_RUNTIME_DIR=/run/user/1000") {
			t.Errorf("XDG_RUNTIME_DIR=%q: %q does not give the export", tc.dir, got)
		}
	}
}

// TestUserLingersReadsTheLingerFile: logind's file for the user means
// lingering is on, no file means off, and any other failure to read it means
// it cannot tell.
func TestUserLingersReadsTheLingerFile(t *testing.T) {
	prev := lingerDir
	t.Cleanup(func() { lingerDir = prev })
	noLoginctl := func(...string) (string, error) {
		t.Error("loginctl asked for a user whose name is known")
		return "", nil
	}

	lingerDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(lingerDir, "agent"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if on, err := userLingers("agent", 1000, noLoginctl); !on || err != nil {
		t.Errorf("linger file present: %t, %v; want true", on, err)
	}
	if on, err := userLingers("other", 1001, noLoginctl); on || err != nil {
		t.Errorf("no linger file: %t, %v; want false", on, err)
	}

	// A file where the directory should be: stat fails with ENOTDIR, which
	// says nothing about lingering.
	lingerDir = filepath.Join(lingerDir, "agent")
	if on, err := userLingers("agent", 1000, noLoginctl); on || err == nil {
		t.Errorf("unreadable linger directory: %t, %v; want an error", on, err)
	}
}

// TestRunLoginctlTimesOut: a loginctl that does not answer gives up after
// loginctlTimeout with an error, which join reports as "could not tell".
func TestRunLoginctlTimesOut(t *testing.T) {
	prev := loginctlTimeout
	loginctlTimeout = 200 * time.Millisecond
	t.Cleanup(func() { loginctlTimeout = prev })
	bin := filepath.Join(t.TempDir(), "loginctl")
	hang := []byte("#!/bin/sh\nexec sleep 30\n")
	if err := os.WriteFile(bin, hang, 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	start := time.Now()
	on, err := userLingers("", 1000, func(args ...string) (string, error) {
		return runLoginctl(context.Background(), bin, args...)
	})
	if on || err == nil || !strings.Contains(err.Error(), "did not answer within") {
		t.Errorf("a loginctl that hangs: %t, %v; want an error that it did not answer", on, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("gave up after %s, want about %s", took, loginctlTimeout)
	}
}

// TestRunLoginctlReportsTheCallersContext: a caller's context that ends
// first, cancelled or with a shorter deadline, is reported as itself, not as
// loginctl not answering.
func TestRunLoginctlReportsTheCallersContext(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "loginctl")
	hang := []byte("#!/bin/sh\nexec sleep 30\n")
	if err := os.WriteFile(bin, hang, 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	short, cancelShort := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelShort()
	for name, tc := range map[string]struct {
		ctx  context.Context
		want error
	}{
		"cancelled":        {cancelled, context.Canceled},
		"shorter deadline": {short, context.DeadlineExceeded},
	} {
		_, err := runLoginctl(tc.ctx, bin, "show-user", "1000")
		if !errors.Is(err, tc.want) || strings.Contains(fmt.Sprint(err), "did not answer within") {
			t.Errorf("%s: err = %v, want %v and not a timeout of loginctl", name, err, tc.want)
		}
	}
}

// TestUserLingers: with the user's name, lingering is logind's linger file;
// without it, loginctl answers by uid, and a failure is "cannot tell", which
// join says rather than warning that lingering is off.
func TestUserLingers(t *testing.T) {
	var asked []string
	loginctl := func(out string, err error) func(...string) (string, error) {
		return func(args ...string) (string, error) {
			asked = args
			return out, err
		}
	}
	if on, err := userLingers("", 1000, loginctl("yes\n", nil)); !on || err != nil ||
		strings.Join(asked, " ") != "show-user 1000 --property=Linger --value" {
		t.Errorf("no name, loginctl yes: %t, %v (asked %q); want true", on, err, asked)
	}
	if on, err := userLingers("", 1000, loginctl("", errors.New("exit status 1"))); on || err == nil {
		t.Errorf("no name, loginctl fails: %t, %v; want an error", on, err)
	}

	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	host.username, host.lingerErr = "", errors.New("loginctl failed")
	joinString, _ := issueJoinString(t, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--wait", "0")
	if err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "could not tell whether lingering is on") ||
		!strings.Contains(stderr, "enable-linger 1000") || strings.Contains(stderr, "the agent runs while") {
		t.Errorf("join that cannot tell lingering: %q", stderr)
	}
}

// TestReadSystemdAgentUnitReadsTheFilesSystemdLists: the unit is the files
// systemd names in FragmentPath and DropInPaths, so a comment in the unit
// shaped like a drop-in's header stays part of the unit, and a drop-in's
// lines before its own section header do not join the unit's [Service].
func TestReadSystemdAgentUnitReadsTheFilesSystemdLists(t *testing.T) {
	host := newFakeLinux(t)
	paths := host.paths()
	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
		t.Fatal(err)
	}
	fragment := "[Service]\nExecStart=/a\n\n# /home/agent/notes.conf\n[Service]\nExecStart=/a --extra\n"
	if err := os.WriteFile(paths.Unit, []byte(fragment), 0o644); err != nil { //nolint:gosec // G306: a unit
		t.Fatal(err)
	}
	dropIn := filepath.Join(t.TempDir(), "env.conf")
	if err := os.WriteFile(dropIn, []byte("ExecStart=/ignored\n[Service]\nEnvironment=X=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host.dropIns = []string{dropIn}

	u, err := readSystemdAgentUnit(context.Background(), host.host(t), paths.Unit)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.files) != 2 || u.files[0].path != paths.Unit || u.files[1].path != dropIn {
		t.Fatalf("files %+v, want the unit and its drop-in", u.files)
	}
	if got, err := u.commandLine(); err != nil || strings.Join(got, " ") != "/a --extra" {
		t.Errorf("command line %q, %v; want the unit's last ExecStart, /a --extra", got, err)
	}
	if d := u.execStartDropIn(); d != "" {
		t.Errorf("a drop-in sets ExecStart: %s; want none", d)
	}
}

// TestSystemdLeaveLeavesAUnitJoinDidNotWrite: leave neither stops nor
// removes a unit written another way, nor the kubeconfig and token in the
// default state directory, which the agent it runs may use, and says so.
func TestSystemdLeaveLeavesAUnitJoinDidNotWrite(t *testing.T) {
	host := newFakeLinux(t)
	paths := host.paths()
	const own = "[Service]\nExecStart=/opt/agent\n"
	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Unit, []byte(own), 0o644); err != nil { //nolint:gosec // G306: a unit
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{paths.Kubeconfig, paths.Token} {
		if err := os.WriteFile(f, []byte("in use"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stdout, _, err := runMetal(t, "leave")
	if err != nil {
		t.Fatalf("leave: %v", err)
	}
	if got, _ := os.ReadFile(paths.Unit); string(got) != own {
		t.Errorf("leave left the unit %q; want it untouched", got)
	}
	requireExist(t, "leave of a unit join did not write", paths.Kubeconfig, paths.Token)
	requireNoSystemdChange(t, host, "leave")
	if !strings.Contains(stdout, "did not install it") {
		t.Errorf("leave does not say why it left the agent: %q", stdout)
	}
	for _, f := range []string{paths.Kubeconfig, paths.Token} {
		if !strings.Contains(stdout, "left "+f) {
			t.Errorf("leave does not say it left %s: %q", f, stdout)
		}
	}
}

// TestSystemdLeaveFindsWhatJoinWrote: leave finds the unit where the user
// instance loads it and the credentials where the unit's --kubeconfig names
// them, whatever the XDG_DATA_HOME of the shell it runs in, and runs
// stop-engines with that state directory.
func TestSystemdLeaveFindsWhatJoinWrote(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	if err := os.WriteFile(host.agentBin, []byte("#!/bin/sh\n# "+metaljoin.StopEnginesCommand+"\n"),
		0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	host.xdgDataHome = filepath.Join(host.home, "data")
	host.managerConfigHome = filepath.Join(host.home, "conf")
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	joined := host.paths()
	host.xdgDataHome, host.calls = "", nil
	if _, _, err := runMetal(t, "leave"); err != nil {
		t.Fatalf("leave from a shell without XDG_DATA_HOME: %v", err)
	}
	for _, f := range []string{joined.Unit, joined.Kubeconfig, joined.Token} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after leave: %v, want removed", f, err)
		}
	}
	if runs := agentRuns(host.calls); len(runs) != 1 || !strings.Contains(runs[0], "--state-dir "+joined.Dir) {
		t.Errorf("stop-engines runs %q, want one with --state-dir %s", runs, joined.Dir)
	}
}

// TestSystemdLeaveRunsTheDropInsExecStart: systemd ran the command line of a
// drop-in's ExecStart, so leave stops that agent's engines.
func TestSystemdLeaveRunsTheDropInsExecStart(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	if err := os.WriteFile(host.agentBin, []byte("#!/bin/sh\n# "+metaljoin.StopEnginesCommand+"\n"),
		0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	dropIn := filepath.Join(t.TempDir(), "override.conf")
	raw := "[Service]\nExecStart=\nExecStart=" + host.agentBin + " --kubeconfig " + paths.Kubeconfig +
		" --namespace drop-in --state-dir /srv/agent --ollama-port 8000\n"
	if err := os.WriteFile(dropIn, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	host.dropIns, host.calls = []string{dropIn}, nil
	if _, _, err := runMetal(t, "leave"); err != nil {
		t.Fatalf("leave: %v", err)
	}
	runs := agentRuns(host.calls)
	if len(runs) != 1 || !strings.Contains(runs[0], "--namespace drop-in --state-dir /srv/agent --ollama-port 8000") {
		t.Errorf("stop-engines runs %q, want the drop-in's namespace and Ollama port", runs)
	}
}

// TestSystemdLeaveReloadsAfterAFailedRemoval: once the unit is gone, leave
// reloads systemd even when removing a later file fails.
func TestSystemdLeaveReloadsAfterAFailedRemoval(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	host := newFakeLinux(t)
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	paths := host.paths()
	// A directory with a file in it cannot be removed with os.Remove.
	if err := os.Remove(paths.Token); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(paths.Token, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	host.calls = nil
	_, _, err := runMetal(t, "leave")
	if err == nil || !strings.Contains(err.Error(), "remove "+paths.Token) {
		t.Errorf("leave with a token it cannot remove: err = %v, want a removal error", err)
	}
	if _, err := os.Stat(paths.Unit); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s after leave: %v, want removed", paths.Unit, err)
	}
	if calls := host.systemctlCalls(); len(calls) == 0 || calls[len(calls)-1] != "daemon-reload" {
		t.Errorf("leave calls %q, want a daemon-reload once the unit is gone", calls)
	}
}

// TestSystemdJoinSaysHowToStartAfterSystemctlFails: the string is used up
// by then, so the error must say how to start the agent without a new one. A
// failed stop fails join before enable --now, which would be a no-op on a
// unit still active, and its hint restarts the unit instead.
func TestSystemdJoinSaysHowToStartAfterSystemctlFails(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	for step, hint := range map[string]string{"daemon-reload": systemdStartHint, "stop": systemdRestartHint,
		"enable": systemdStartHint} {
		t.Run(step, func(t *testing.T) {
			host := newFakeLinux(t)
			// The first daemon-reload is the one before join reads the unit.
			host.failOn, host.failSkip = step, strings.Count(step, "daemon-reload")
			joinString, _ := issueJoinString(t, ns)
			_, _, err := runMetal(t, "join", joinString, "--wait", "0")
			if err == nil || !strings.Contains(err.Error(), "start it with: "+hint) {
				t.Errorf("join with a failing %s: err = %v, want it to say %s", step, err, hint)
			}
			if _, err := os.Stat(host.paths().Unit); err != nil {
				t.Errorf("the unit to start by hand is gone: %v", err)
			}
			if step == "stop" && slices.Contains(host.systemctlCalls(), "enable --now "+systemdAgentUnit) {
				t.Errorf("join ran enable --now after a failed stop: %q", host.systemctlCalls())
			}
		})
	}
}

func TestSystemdUnitQuotingRoundTrips(t *testing.T) {
	args := []string{"/home/u/R&D <bin>/" + metalAgentBinary, "--model-store=/home/u/models 100%",
		`--allowlist=a"b`, `--x=back\slash`, "--y=$HOME and $$", "--z=it's", "--w=line\nbreak\ttab\x01"}
	unit := renderSystemdAgentUnit(args, "")
	got, err := systemdUnitExecStart(unit)
	if err != nil {
		t.Fatalf("read back: %v\n%s", err, unit)
	}
	if strings.Join(got, "\x00") != strings.Join(args, "\x00") {
		t.Errorf("round trip %q, want %q\n%s", got, args, unit)
	}
	for _, escaped := range []string{"100%%", "$$HOME and $$$$", `a\"b`, `back\\slash`, `line\nbreak`} {
		if !strings.Contains(string(unit), escaped) {
			t.Errorf("the unit does not escape %q as systemd needs:\n%s", escaped, unit)
		}
	}
	if path, err := exec.LookPath("systemd-analyze"); err == nil {
		dir := t.TempDir()
		bin := filepath.Join(dir, metalAgentBinary)
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: an executable
			t.Fatal(err)
		}
		file := filepath.Join(dir, systemdAgentUnit)
		if err := os.WriteFile(file, renderSystemdAgentUnit(append([]string{bin}, args[1:]...), ""), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(path, "verify", "--user", file).CombinedOutput(); err != nil &&
			strings.Contains(string(out), systemdAgentUnit) {
			t.Errorf("systemd-analyze verify: %v: %s", err, out)
		}
	}
}

func TestSystemdUnitExecStartReadsHandEdits(t *testing.T) {
	for _, tc := range []struct {
		name, unit string
		want       []string
		err        string
	}{
		{"unquoted words over continuation lines with a comment",
			"[Service]\nExecStart=/opt/agent \\\n# a comment\n  --namespace edge \\\n  'single quoted'\n",
			[]string{"/opt/agent", "--namespace", "edge", "single quoted"}, ""},
		{"the last ExecStart in [Service] wins, prefixes stripped",
			"[Unit]\nExecStart=/not/this\n[Service]\nExecStart=/first\nExecStart=-/opt/agent --a=b\n[Install]\n",
			[]string{"/opt/agent", "--a=b"}, ""},
		{"escapes", `[Service]` + "\n" + `ExecStart=/opt/agent "--x=\x41\101\u00e9\s"` + "\n",
			[]string{"/opt/agent", "--x=AAé "}, ""},
		{"an escaped trailing backslash ends the line",
			"[Service]\nExecStart=/opt/agent --x=a\\\\\n[Install]\nWantedBy=default.target\n",
			[]string{"/opt/agent", `--x=a\`}, ""},
		{"an odd run of trailing backslashes continues the line",
			"[Service]\nExecStart=/opt/agent --x=a\\\\\\\n  --y\n",
			[]string{"/opt/agent", `--x=a\`, "--y"}, ""},
		{"an empty ExecStart resets it", "[Service]\nExecStart=/opt/agent\nExecStart=\n", nil, "no ExecStart"},
		{"a specifier", "[Service]\nExecStart=%h/bin/agent\n", nil, "specifier"},
		{"an environment variable", "[Service]\nExecStart=/opt/agent --home=$HOME\n", nil, "environment variable"},
		{"an unterminated quote", "[Service]\nExecStart=/opt/agent \"--a\n", nil, "unterminated"},
		{"an unknown escape", "[Service]\nExecStart=/opt/agent \\q\n", nil, "unknown escape"},
		{"a hex escape with a bad digit", "[Service]\nExecStart=/opt/agent \\xzz\n", nil, "invalid escape"},
		{"an octal escape past a byte", "[Service]\nExecStart=/opt/agent \\777\n", nil, "out of range"},
		{"a short escape", "[Service]\nExecStart=/opt/agent \\u00\n", nil, "short escape"},
		{"argv[0] apart from the binary", "[Service]\nExecStart=@/opt/agent agent\n", nil, "argv[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := systemdUnitExecStart([]byte(tc.unit))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("err = %v (args %q), want %q", err, got, tc.err)
				}
				return
			}
			if err != nil || strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
				t.Errorf("= %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// TestSystemdAgentPathsMatchTheAgent: join's state directory is the agent's
// --state-dir default (datadir.Dir), where it looks for the ingress identity
// and engine records next to the kubeconfig, and the unit is in unitDir.
func TestSystemdAgentPathsMatchTheAgent(t *testing.T) {
	for _, xdg := range []string{"", "/srv/data", "relative/ignored"} {
		paths := newSystemdAgentPaths(metalHost{home: "/home/u", xdgDataHome: xdg}, "/etc/u/systemd/user")
		want := filepath.Join("/home/u", ".local", "share", "llmkube", "metal-agent")
		if filepath.IsAbs(xdg) {
			want = filepath.Join(xdg, "llmkube", "metal-agent")
		}
		if paths.Dir != want {
			t.Errorf("XDG_DATA_HOME=%q: state directory %s, want %s", xdg, paths.Dir, want)
		}
		if goruntime.GOOS != "darwin" {
			t.Setenv("XDG_DATA_HOME", xdg)
			if agentDir := filepath.Join(datadir.Dir("/home/u"), "metal-agent"); paths.Dir != agentDir {
				t.Errorf("XDG_DATA_HOME=%q: join writes %s, the agent reads %s", xdg, paths.Dir, agentDir)
			}
		}
		if paths.Unit != "/etc/u/systemd/user/"+systemdAgentUnit {
			t.Errorf("unit %s, want it in the unit directory", paths.Unit)
		}
	}
}

// TestProcPIDListens reads /proc as Linux lays it out: the listening
// sockets' inodes in net/tcp and net/tcp6, and a process's open sockets in
// <pid>/fd.
func TestProcPIDListens(t *testing.T) {
	proc := t.TempDir()
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	tables := map[string]string{
		// 127.0.0.1:9090 listening (inode 111), 0.0.0.0:9999 established (inode 222).
		"tcp": header +
			"   0: 0100007F:2382 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 111 1\n" +
			"   1: 00000000:270F 0100007F:9C40 01 00000000:00000000 00:00000000 00000000  1000        0 222 1\n",
		// [::]:9443 listening (inode 333).
		"tcp6": header +
			"   0: 00000000000000000000000000000000:24E3 00000000000000000000000000000000:0000 0A " +
			"00000000:00000000 00:00000000 00000000  1000        0 333 1\n",
	}
	if err := os.MkdirAll(filepath.Join(proc, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, raw := range tables {
		if err := os.WriteFile(filepath.Join(proc, "net", name), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fd := filepath.Join(proc, "42", "fd")
	if err := os.MkdirAll(fd, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"3": "socket:[111]", "4": "socket:[333]", "5": "socket:[222]",
		"6": "/dev/null"} {
		if err := os.Symlink(target, filepath.Join(fd, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		pid, port int
		want      bool
	}{
		{42, 9090, true}, {42, 9443, true}, {42, 9999, false}, {42, 9091, false}, {43, 9090, false},
	} {
		if got := procPIDListens(proc, tc.pid, tc.port); got != tc.want {
			t.Errorf("pid %d listens on %d = %t, want %t", tc.pid, tc.port, got, tc.want)
		}
	}
}

// TestLinuxInstallHints: on Linux, join points at the release archive and
// the distribution's llama.cpp, not Homebrew, and says that a llama-server in
// its search paths needs no --llama-server.
func TestLinuxInstallHints(t *testing.T) {
	host := newFakeLinux(t).host(t)
	host.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	host.executable = func() (string, error) { return filepath.Join(t.TempDir(), "llmkube"), nil }
	host.llamaServerPaths = []string{filepath.Join(t.TempDir(), "llama-server")}
	_, agentErr := findMetalAgentBinary(host, "")
	_, llamaErr := findLlamaServer(host, "")
	for _, tc := range []struct {
		err       error
		want      []string
		forbidden string
	}{
		{agentErr, []string{"linux archive", "build it", "linux-host-agent"}, "brew"},
		{llamaErr, []string{"install it there (your distribution's llama.cpp package", "runtime=ollama"}, "brew"},
		{llamaErr, []string{"pass --llama-server for one elsewhere"}, "and pass --llama-server"},
	} {
		if tc.err == nil {
			t.Fatal("found a binary that is not there")
		}
		for _, w := range tc.want {
			if !strings.Contains(tc.err.Error(), w) {
				t.Errorf("%v: want %q", tc.err, w)
			}
		}
		if strings.Contains(tc.err.Error(), tc.forbidden) {
			t.Errorf("%v: says %q", tc.err, tc.forbidden)
		}
	}
}
