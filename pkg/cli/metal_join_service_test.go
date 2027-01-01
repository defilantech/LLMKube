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
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/defilantech/llmkube/pkg/metaljoin"
)

func TestCheckMetalJoinService(t *testing.T) {
	for _, tc := range []struct {
		name string
		goos string
		opts metalJoinOptions
		want string
	}{
		{name: "mac default", goos: "darwin"},
		{name: "mac launchd", goos: "darwin", opts: metalJoinOptions{service: "launchd"}},
		{name: "mac brew", goos: "darwin", opts: metalJoinOptions{service: "brew"}},
		{name: "mac system", goos: "darwin", opts: metalJoinOptions{system: true, serviceUser: "_llmkube"}},
		{name: "linux systemd", goos: goosLinux, opts: metalJoinOptions{service: "systemd"}},
		{name: "mac systemd", goos: "darwin", opts: metalJoinOptions{service: "systemd"}, want: "want launchd or brew"},
		{name: "linux brew", goos: goosLinux, opts: metalJoinOptions{service: "brew"}, want: "systemd user unit"},
		{name: "linux system", goos: goosLinux, opts: metalJoinOptions{system: true}, want: "enable-linger"},
		{name: "brew agent binary", goos: "darwin", opts: metalJoinOptions{service: "brew", agentBinary: "/x"},
			want: "formula's binary"},
		{name: "service user without system", goos: "darwin",
			opts: metalJoinOptions{serviceUser: "_x", serviceUserSet: true}, want: "needs --system"},
		{name: "root account", goos: "darwin", opts: metalJoinOptions{system: true, serviceUser: "root"},
			want: "other than root"},
		{name: "odd account", goos: "darwin", opts: metalJoinOptions{system: true, serviceUser: "a b"},
			want: "short account name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			err := checkMetalJoinService(tc.goos, &opts)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestMetalJoinSystemNeedsRootAndRootNeedsSystem(t *testing.T) {
	mac := newFakeMac(t)
	_, _, err := runMetal(t, "join", "not-a-join-string", "--system")
	if err == nil || !strings.Contains(err.Error(), "needs root") || !strings.Contains(err.Error(), "has not been used") {
		t.Errorf("--system as a user: %v, want it to need root", err)
	}
	mac.uid = 0
	_, _, err = runMetal(t, "join", "not-a-join-string")
	if err == nil || !strings.Contains(err.Error(), "not as root") || !strings.Contains(err.Error(), "--system") {
		t.Errorf("join as root: %v, want it to point at --system", err)
	}
	if len(mac.calls) != 0 {
		t.Errorf("join ran %q before refusing", mac.calls)
	}
}

func TestMetalAgentConfigRoundTrip(t *testing.T) {
	args := []string{"/opt/homebrew/opt/llmkube-metal-agent/bin/llmkube-metal-agent",
		"--kubeconfig", "/Users/a b/kubeconfig", "--namespace", "metal", "--renew-service-account-token",
		"--log-level", "info", "--memory-fraction=0.80", "--host-ip=192.168.1.50", "--allowed-download-hosts=a,b",
		"--eviction-enabled"}
	raw, err := renderMetalAgentConfig(args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), metalJoinConfigMarker+"\n") {
		t.Errorf("config does not start with join's marker:\n%s", raw)
	}
	var values map[string]string
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("the agent could not read the config: %v\n%s", err, raw)
	}
	want := map[string]string{"kubeconfig": "/Users/a b/kubeconfig", "namespace": "metal",
		"renew-service-account-token": "true", "log-level": "info", "memory-fraction": "0.80",
		"host-ip": "192.168.1.50", "allowed-download-hosts": "a,b", "eviction-enabled": "true"}
	for k, v := range want {
		if values[k] != v {
			t.Errorf("config %s = %q, want %q", k, values[k], v)
		}
	}
	back, err := metalAgentConfigCommandLine(raw)
	if err != nil {
		t.Fatal(err)
	}
	wantBack := []string{metalAgentBinary, "--kubeconfig=/Users/a b/kubeconfig", "--namespace=metal",
		"--renew-service-account-token", "--log-level=info", "--memory-fraction=0.80", "--host-ip=192.168.1.50",
		"--allowed-download-hosts=a,b", "--eviction-enabled"}
	if !slices.Equal(back, wantBack) {
		t.Errorf("config read back as %q, want %q", back, wantBack)
	}
}

func TestRenderMetalAgentPlistForALaunchDaemon(t *testing.T) {
	raw, err := renderMetalAgentPlist([]string{"/opt/homebrew/bin/llmkube-metal-agent", "--namespace", "metal"},
		"/var/db/llmkube", "/Library/Logs/llmkube/metal-agent.log", "_llmkube")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<key>UserName</key>\n    <string>_llmkube</string>",
		"<key>HOME</key>\n        <string>/var/db/llmkube</string>",
		"<key>WorkingDirectory</key>\n    <string>/var/db/llmkube</string>"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("LaunchDaemon plist lacks %q:\n%s", want, raw)
		}
	}
	agent, err := renderMetalAgentPlist([]string{"/a"}, "/Users/a", "/Users/a/l.log", "")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(agent, []byte("UserName")) || bytes.Contains(agent, []byte("<key>HOME</key>")) {
		t.Errorf("a LaunchAgent plist names an account:\n%s", agent)
	}
	if plutil, err := exec.LookPath("plutil"); err == nil {
		path := filepath.Join(t.TempDir(), metalAgentLabel+".plist")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(plutil, "-lint", path).CombinedOutput(); err != nil {
			t.Errorf("plutil -lint: %v: %s", err, out)
		}
	}
}

func TestCheckMetalAgentQuarantine(t *testing.T) {
	bin := filepath.Join(t.TempDir(), metalAgentBinary)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), metalAgentBinary)
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	notarized := resolved + ": accepted\nsource=Notarized Developer ID\norigin=Developer ID Application: X\n"
	for _, tc := range []struct {
		name, spctl, wantErr, wantLog string
		quarantined, removed          bool
	}{
		{name: "not quarantined"},
		{name: "notarized", quarantined: true, spctl: notarized, removed: true,
			wantLog: "removed com.apple.quarantine from " + resolved},
		{name: "ad-hoc", quarantined: true, spctl: resolved + ": rejected\n",
			wantErr: "xattr -d com.apple.quarantine"},
		{name: "developer ID without notarization", quarantined: true,
			spctl: resolved + ": accepted\nsource=Developer ID\n", wantErr: brewInstallFormula},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed := false
			host := metalHost{
				goos: "darwin",
				quarantine: func(path string) (string, error) {
					if path != resolved {
						t.Errorf("read the attribute of %s, not of the file the symlink names", path)
					}
					if tc.quarantined {
						return "0381;6b35b2b4;;", nil
					}
					return "", nil
				},
				spctl: func(context.Context, ...string) (string, error) {
					if !strings.Contains(tc.spctl, "accepted") {
						return tc.spctl, errors.New("exit status 3")
					}
					return tc.spctl, nil
				},
				removeQuarantine: func(string) error { removed = true; return nil },
			}
			var log bytes.Buffer
			err := checkMetalAgentQuarantine(context.Background(), host, link, &log)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatal(err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) ||
				!strings.Contains(err.Error(), "has not been used")):
				t.Errorf("error %v, want it to contain %q and keep the join string", err, tc.wantErr)
			}
			if removed != tc.removed {
				t.Errorf("removed the attribute: %t, want %t", removed, tc.removed)
			}
			if !strings.Contains(log.String(), tc.wantLog) {
				t.Errorf("log %q, want %q", log.String(), tc.wantLog)
			}
		})
	}
	if err := checkMetalAgentQuarantine(context.Background(), metalHost{goos: goosLinux}, bin, nil); err != nil {
		t.Errorf("on Linux: %v", err)
	}
}

// TestMetalJoinClearsTheQuarantineBeforeTheAgentStarts runs join with a
// quarantined agent binary: one Gatekeeper does not accept as notarized is
// refused before the string is used, and once it is, join removes the flag
// before launchd first starts the agent.
func TestMetalJoinClearsTheQuarantineBeforeTheAgentStarts(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	mac := newFakeMac(t)
	agentBin, err := filepath.EvalSymlinks(mac.agentBin)
	if err != nil {
		t.Fatal(err)
	}
	mac.quarantined = map[string]string{agentBin: "0381;6b35b2b4;;"}
	mac.spctl = agentBin + ": rejected\n"
	joinString, _ := issueJoinString(t, ns)

	_, _, err = runMetal(t, "join", joinString, "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), "quarantined") || !strings.Contains(err.Error(), "has not been used") {
		t.Fatalf("join with a quarantined binary Gatekeeper rejects: %v", err)
	}
	if entries, _ := os.ReadDir(mac.home); len(entries) != 0 {
		t.Errorf("a refused join wrote %v", entries)
	}
	for _, call := range mac.calls {
		if strings.HasPrefix(call, "bootstrap ") || strings.HasPrefix(call, "remove quarantine ") {
			t.Errorf("a refused join ran %s", call)
		}
	}
	requireJoinStringUnused(t, c, ns)

	mac.calls = nil
	mac.spctl = agentBin + ": accepted\n" + spctlNotarizedSource + "\n"
	mac.agentStartsOnBootstrap(t, c, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--wait", "30s")
	if err != nil {
		t.Fatalf("join with a quarantined, notarized binary: %v\nstderr: %s", err, stderr)
	}
	if _, still := mac.quarantined[agentBin]; still {
		t.Errorf("join left com.apple.quarantine on %s", agentBin)
	}
	if !strings.Contains(stderr, "removed com.apple.quarantine from "+agentBin) {
		t.Errorf("join does not say it removed the flag: %q", stderr)
	}
	removed, bootstrapped := -1, -1
	for i, call := range mac.calls {
		switch {
		case call == "remove quarantine "+agentBin:
			removed = i
		case strings.HasPrefix(call, "bootstrap "):
			bootstrapped = i
		}
	}
	if removed < 0 || bootstrapped < 0 || removed > bootstrapped {
		t.Errorf("calls %q: want the flag removed before launchctl bootstrap", mac.calls)
	}
}

// fakeBrew makes mac a Mac with Homebrew at prefix and the agent's formula
// installed, whose service brew services starts as the agent.
func (m *fakeMac) fakeBrew(t *testing.T, onStart func()) (prefix, agentBin string) {
	t.Helper()
	prefix = t.TempDir()
	agentBin = filepath.Join(prefix, "opt", metaljoin.BrewFormula, "bin", metalAgentBinary)
	if err := os.MkdirAll(filepath.Dir(agentBin), 0o755); err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/sh\n# usage: llmkube-metal-agent " + metaljoin.StopEnginesCommand + " [flags]\n")
	if err := os.WriteFile(agentBin, script, 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	config := filepath.Join(prefix, metaljoin.BrewConfigFile)
	info, err := json.Marshal([]brewServiceInfo{{Name: metaljoin.BrewFormula,
		ServiceName: brewServiceLabelPrefix + metaljoin.BrewFormula,
		LogPath:     filepath.Join(prefix, "var", "log", "llmkube", "metal-agent.log"),
		Command:     agentBin + " --config " + config}})
	if err != nil {
		t.Fatal(err)
	}
	m.brew = func(args []string) (string, error) {
		switch strings.Join(args, " ") {
		case "--prefix":
			return prefix + "\n", nil
		case "services info --json " + metaljoin.BrewFormula:
			return string(info), nil
		case "services stop " + metaljoin.BrewFormula:
			m.loaded = false
			return "", nil
		}
		if len(args) >= 2 && args[0] == "services" && args[1] == "start" {
			m.loaded = true
			if onStart != nil {
				onStart()
			}
			return "", nil
		}
		return "", errors.New("unexpected brew " + strings.Join(args, " "))
	}
	return prefix, agentBin
}

// TestMetalJoinWithBrewServices runs join --service brew end to end: the
// agent's flags go to the formula's config file, brew services starts it,
// a rejoin keeps a flag added by hand, and leave stops the service and its
// engines and removes what join wrote.
func TestMetalJoinWithBrewServices(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	mac := newFakeMac(t)
	mac.job = "gui/501/" + brewServiceLabelPrefix + metaljoin.BrewFormula
	joinString, _ := issueJoinString(t, ns)
	mac.agentStartsOnBootstrap(t, c, ns)
	prefix, agentBin := mac.fakeBrew(t, func() { mac.onBootstrap() })

	if _, stderr, err := runMetal(t, "join", joinString, "--service", "brew", "--wait", "30s"); err != nil {
		t.Fatalf("join: %v\nstderr: %s", err, stderr)
	}
	paths := mac.paths()
	config := filepath.Join(prefix, metaljoin.BrewConfigFile)
	raw, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	args, err := metalAgentConfigCommandLine(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{metalAgentBinary, "--kubeconfig=" + paths.Kubeconfig, "--namespace=" + ns,
		"--metal-node=mac-a", "--renew-service-account-token", "--log-level=info",
		"--llama-server=" + mac.llamaServer}
	if !slices.Equal(args, want) {
		t.Errorf("config holds %q, want %q", args, want)
	}
	if _, err := os.Stat(paths.Plist); !os.IsNotExist(err) {
		t.Errorf("join --service brew wrote the LaunchAgent too (%v)", err)
	}
	for _, want := range []string{"brew services start " + metaljoin.BrewFormula, "bootout " + mac.job} {
		if !slices.Contains(mac.calls, want) {
			t.Errorf("calls %q lack %q", mac.calls, want)
		}
	}
	if slices.Contains(mac.calls, "bootstrap gui/501 "+paths.Plist) {
		t.Error("join bootstrapped the LaunchAgent under --service brew")
	}

	// A rejoin keeps a flag added to the config file by hand.
	if err := os.WriteFile(config, append(raw, []byte("memory-fraction: \"0.8\"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	joinString, _ = issueJoinString(t, ns)
	_, stderr, err := runMetal(t, "join", joinString, "--service", "brew", "--wait", "0")
	if err != nil {
		t.Fatalf("rejoin: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "keeping agent arguments from the previous join: --memory-fraction=0.8") {
		t.Errorf("rejoin does not say it keeps the hand-added flag: %s", stderr)
	}
	if raw, _ := os.ReadFile(config); !strings.Contains(string(raw), `memory-fraction: "0.8"`) {
		t.Errorf("rejoin dropped the hand-added flag:\n%s", raw)
	}

	mac.calls = nil
	stdout, stderr, err := runMetal(t, "leave")
	if err != nil {
		t.Fatalf("leave: %v\n%s", err, stderr)
	}
	stop := "agent " + agentBin + " stop-engines --kubeconfig " + paths.Kubeconfig + " --namespace " + ns
	if !slices.Contains(mac.calls, stop) {
		t.Errorf("leave calls %q, want %q", mac.calls, stop)
	}
	brewStop := slices.Index(mac.calls, "brew services stop "+metaljoin.BrewFormula)
	if brewStop < 0 || brewStop > slices.Index(mac.calls, stop) {
		t.Errorf("leave calls %q: want brew services stop before stop-engines", mac.calls)
	}
	for _, f := range []string{config, paths.Kubeconfig, paths.Token} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("leave kept %s (%v)", f, err)
		}
	}
	if !strings.Contains(stdout, "left the cluster") {
		t.Errorf("leave output: %s", stdout)
	}
}

// TestMetalJoinRefusesBrewWhileTheLaunchAgentRuns: two agents would contend
// for the same ports, so a join --service brew refuses while the LaunchAgent
// is loaded, before it spends the join string.
func TestMetalJoinRefusesBrewWhileTheLaunchAgentRuns(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	mac := newFakeMac(t)
	mac.fakeBrew(t, nil)
	mac.loaded = true
	joinString, _ := issueJoinString(t, ns)
	_, _, err := runMetal(t, "join", joinString, "--service", "brew", "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), "already runs as the launchd service gui/501/"+metalAgentLabel) ||
		!strings.Contains(err.Error(), "llmkube metal leave") {
		t.Fatalf("join --service brew with the LaunchAgent loaded: %v", err)
	}
	if _, err := os.Stat(mac.paths().Token); !os.IsNotExist(err) {
		t.Errorf("join wrote the token before refusing (%v)", err)
	}
}

func TestMetalJoinBrewNeedsTheFormula(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	mac := newFakeMac(t)
	mac.brew = func(args []string) (string, error) {
		if args[0] == "--prefix" {
			return "/opt/homebrew\n", nil
		}
		return "", errors.New("Error: No available formula with the name \"llmkube-metal-agent\"")
	}
	joinString, _ := issueJoinString(t, ns)
	_, _, err := runMetal(t, "join", joinString, "--service", "brew")
	if err == nil || !strings.Contains(err.Error(), brewInstallFormula) || !strings.Contains(err.Error(), "--zap") {
		t.Errorf("join --service brew without the formula: %v", err)
	}
}

// systemMac is a Mac joined as root with --system, with a dscl that has no
// _llmkube account yet, and 300 and 301 taken.
func systemMac(t *testing.T) *fakeMac {
	t.Helper()
	mac := newFakeMac(t)
	mac.uid = 0
	mac.job = "system/" + metalAgentLabel
	mac.dscl = func(args []string) (string, error) {
		switch args[0] {
		case "-read":
			return "", errors.New("DS Error: -14136 (" + dsRecordNotFound + ")")
		case "-list":
			if args[1] == "/Users" {
				return "_amavisd 83\n_taken 300\nroot 0\n", nil
			}
			return "_taken 301\nwheel 0\n", nil
		case "-create":
			return "", nil
		case "-search":
			return "_llmkube\t\tUniqueID = (\n    302\n)\n", nil
		}
		return "", errors.New("unexpected dscl " + strings.Join(args, " "))
	}
	return mac
}

// TestMetalJoinSystemInstallsALaunchDaemon runs join --system as root: it
// creates the _llmkube account on a free id, gives it the agent's
// directories and credentials, and starts a LaunchDaemon that runs as it,
// without asking for a GUI session.
func TestMetalJoinSystemInstallsALaunchDaemon(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	mac := systemMac(t)
	var created []string
	dscl := mac.dscl
	mac.dscl = func(args []string) (string, error) {
		if args[0] == "-create" {
			created = append(created, strings.Join(args[1:], " "))
		}
		return dscl(args)
	}
	joinString, _ := issueJoinString(t, ns)
	mac.agentStartsOnBootstrap(t, c, ns)

	_, stderr, err := runMetal(t, "join", joinString, "--system", "--wait", "30s")
	if err != nil {
		t.Fatalf("join --system: %v\nstderr: %s", err, stderr)
	}
	paths := newMetalDaemonPaths(mac.systemRoot)
	home := filepath.Join(mac.systemRoot, metalAgentSystemHome)
	for _, want := range []string{"/Users/_llmkube UniqueID 302", "/Users/_llmkube PrimaryGroupID 302",
		"/Groups/_llmkube PrimaryGroupID 302", "/Users/_llmkube UserShell /usr/bin/false",
		"/Users/_llmkube NFSHomeDirectory " + home, "/Users/_llmkube Password *"} {
		if !slices.Contains(created, want) {
			t.Errorf("dscl -create calls %q lack %q", created, want)
		}
	}
	for _, path := range []string{home, paths.Dir, filepath.Join(home, "models"), paths.LogDir, paths.Token,
		paths.Kubeconfig} {
		if !slices.Contains(mac.chowned, path+" 302:302") {
			t.Errorf("chown calls %q do not give %s to _llmkube", mac.chowned, path)
		}
	}
	raw, err := os.ReadFile(paths.Plist)
	if err != nil {
		t.Fatal(err)
	}
	args, err := metalAgentPlistArgs(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--state-dir=" + paths.Dir, "--model-store=" + filepath.Join(home, "models"),
		"--kubeconfig"} {
		if !slices.Contains(args, want) {
			t.Errorf("LaunchDaemon arguments %q lack %q", args, want)
		}
	}
	if !bytes.Contains(raw, []byte("<string>_llmkube</string>")) {
		t.Errorf("LaunchDaemon does not run as _llmkube:\n%s", raw)
	}
	if slices.Contains(mac.calls, "print gui/0") {
		t.Error("join --system checked for a GUI session")
	}
	if !slices.Contains(mac.calls, "bootstrap system "+paths.Plist) {
		t.Errorf("launchctl calls %q lack bootstrap system %s", mac.calls, paths.Plist)
	}

	// leave --system stops the engines as the account and keeps it.
	mac.owners = map[string][2]int{paths.Dir: {302, 302}}
	script := []byte("#!/bin/sh\n# usage: llmkube-metal-agent " + metaljoin.StopEnginesCommand + " [flags]\n")
	if err := os.WriteFile(mac.agentBin, script, 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	mac.calls = nil
	stdout, stderr, err := runMetal(t, "leave", "--system")
	if err != nil {
		t.Fatalf("leave --system: %v\n%s", err, stderr)
	}
	var stops []string
	for _, call := range mac.calls {
		if strings.HasPrefix(call, "agent ") {
			stops = append(stops, call)
		}
	}
	if len(stops) != 1 || !strings.HasPrefix(stops[0], "agent as _llmkube(302) "+mac.agentBin+" stop-engines") ||
		!strings.Contains(stops[0], "--state-dir "+paths.Dir) {
		t.Errorf("leave --system ran %q, want stop-engines as _llmkube with the agent's state directory", stops)
	}
	for _, f := range []string{paths.Plist, paths.Kubeconfig, paths.Token} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("leave --system kept %s (%v)", f, err)
		}
	}
	if !strings.Contains(stdout, "kept the account _llmkube") {
		t.Errorf("leave --system does not say what it keeps: %s", stdout)
	}
}

// TestMetalJoinSystemWithBrewServices runs join --system --service brew: the
// formula's config gets the system paths, and sudo brew services starts it
// as the account.
func TestMetalJoinSystemWithBrewServices(t *testing.T) {
	_, c, ns := metalEnvtest(t)
	mac := systemMac(t)
	mac.job = "system/" + brewServiceLabelPrefix + metaljoin.BrewFormula
	joinString, _ := issueJoinString(t, ns)
	mac.agentStartsOnBootstrap(t, c, ns)
	prefix, _ := mac.fakeBrew(t, mac.onBootstrap)
	mac.owners = map[string][2]int{filepath.Join(prefix, "etc"): {501, 20}}

	if _, stderr, err := runMetal(t, "join", joinString, "--system", "--service", "brew", "--wait", "30s"); err != nil {
		t.Fatalf("join: %v\nstderr: %s", err, stderr)
	}
	if !slices.Contains(mac.calls, "brew services start --sudo-service-user=_llmkube "+metaljoin.BrewFormula) {
		t.Errorf("calls %q do not start the service as _llmkube", mac.calls)
	}
	paths := newMetalDaemonPaths(mac.systemRoot)
	raw, err := os.ReadFile(filepath.Join(prefix, metaljoin.BrewConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	args, err := metalAgentConfigCommandLine(raw)
	if err != nil {
		t.Fatal(err)
	}
	if metaljoin.FlagValue(args, "kubeconfig", "") != paths.Kubeconfig ||
		metaljoin.FlagValue(args, "state-dir", "") != paths.Dir {
		t.Errorf("config %q does not hold the system paths", args)
	}
	if !slices.Contains(mac.chowned, filepath.Join(prefix, "etc", "llmkube")+" 501:20") {
		t.Errorf("chown calls %q do not give the new config directory to the prefix's owner", mac.chowned)
	}
	logDir := filepath.Join(prefix, "var", "log", "llmkube")
	if !slices.Contains(mac.chowned, logDir+" 302:302") {
		t.Errorf("chown calls %q do not give %s to _llmkube", mac.chowned, logDir)
	}
}

// TestMetalJoinRefusesBrewOverAnUnloadedLaunchAgent: a LaunchAgent join wrote
// starts again at the next login even while it is not loaded, so a join
// --service brew refuses until leave has removed it.
func TestMetalJoinRefusesBrewOverAnUnloadedLaunchAgent(t *testing.T) {
	_, _, ns := metalEnvtest(t)
	mac := newFakeMac(t)
	joinString, _ := issueJoinString(t, ns)
	if _, stderr, err := runMetal(t, "join", joinString, "--wait", "0"); err != nil {
		t.Fatalf("join: %v\n%s", err, stderr)
	}
	mac.loaded = false
	mac.fakeBrew(t, nil)
	joinString, _ = issueJoinString(t, ns)
	_, _, err := runMetal(t, "join", joinString, "--service", "brew", "--wait", "0")
	if err == nil || !strings.Contains(err.Error(), mac.paths().Plist) || !strings.Contains(err.Error(), "next login") {
		t.Errorf("join --service brew over the LaunchAgent: %v", err)
	}
}
