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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/datadir"
	"github.com/defilantech/llmkube/pkg/metaljoin"
)

const (
	// systemdAgentUnit is the agent's systemd user unit on a Linux host.
	systemdAgentUnit = "llmkube-metal-agent.service"
	// systemdAgentLogs is where the unit's output goes: the user journal.
	systemdAgentLogs = "journalctl --user -u " + systemdAgentUnit
	// metalJoinUnitMarker marks a unit join wrote, as metalJoinPlistMarker
	// marks a plist.
	metalJoinUnitMarker = "# Written by llmkube metal join; llmkube metal leave removes it."
	// systemdStartHint starts the unit by hand once what failed is fixed.
	systemdStartHint = "systemctl --user daemon-reload && systemctl --user enable --now " + systemdAgentUnit
	// systemdRestartHint replaces a previous agent still running: enable
	// --now would leave it running with its old arguments.
	systemdRestartHint = "systemctl --user daemon-reload && systemctl --user enable " + systemdAgentUnit +
		" && systemctl --user restart " + systemdAgentUnit
)

var systemdUnitFile = agentServiceFile{marker: metalJoinUnitMarker, kind: "unit", argsKey: "ExecStart",
	what: "systemd unit", commandLine: systemdUnitExecStart}

// newSystemdAgentPaths are the files join writes on a Linux host: the state
// directory under the shell's data home, and the unit in unitDir
// (systemdUnitDir). joinedSystemdAgentPaths moves the state directory to the
// one a joined unit already names.
func newSystemdAgentPaths(host metalHost, unitDir string) metalAgentPaths {
	dir := filepath.Join(datadir.DirFor(goosLinux, host.home, host.xdgDataHome), "metal-agent")
	return metalAgentPaths{
		Dir:        dir,
		Kubeconfig: filepath.Join(dir, "kubeconfig"),
		Token:      filepath.Join(dir, "token"),
		Unit:       filepath.Join(unitDir, systemdAgentUnit),
		UnitBackup: filepath.Join(dir, systemdAgentUnit+".bak"),
	}
}

// joinedSystemdAgentPaths is paths with the state directory, kubeconfig,
// token and backup where a joined unit's command line args puts them: join
// writes the kubeconfig into the state directory and names it with
// --kubeconfig, whatever the data home of the shell join or leave runs in.
func joinedSystemdAgentPaths(paths metalAgentPaths, args []string) metalAgentPaths {
	if len(args) == 0 {
		return paths
	}
	kubeconfig := metaljoin.FlagValue(args[1:], "kubeconfig", "")
	if !filepath.IsAbs(kubeconfig) {
		return paths
	}
	dir := filepath.Dir(kubeconfig)
	paths.Dir, paths.Kubeconfig = dir, kubeconfig
	paths.Token = filepath.Join(dir, "token")
	paths.UnitBackup = filepath.Join(dir, systemdAgentUnit+".bak")
	return paths
}

// systemdDataHome is the data home the unit pins in XDG_DATA_HOME: the one
// the state directory dir is under (<data home>/llmkube/metal-agent), else
// the shell's.
func systemdDataHome(host metalHost, dir string) string {
	parent := filepath.Dir(dir)
	if filepath.Base(dir) == "metal-agent" && filepath.Base(parent) == "llmkube" {
		return filepath.Dir(parent)
	}
	return datadir.XDGDataHome(host.home, host.xdgDataHome)
}

// runSystemdJoin is runMetalJoin on a Linux host, from after the join string
// is decoded: the same checks, redemption and wait, with the agent installed
// as a systemd user unit.
func runSystemdJoin(ctx context.Context, host metalHost, p metaljoin.Payload, opts *metalJoinOptions,
	given []metalJoinExtra, out, log io.Writer) error {
	agentBin, err := findMetalAgentBinary(host, opts.agentBinary)
	if err != nil {
		return err
	}
	llamaServer, missingLlama := findLlamaServer(host, opts.llamaServer)
	if missingLlama != nil && opts.llamaServer != "" {
		return missingLlama
	}
	manager, err := readSystemdManager(ctx, host)
	if err != nil {
		return fmt.Errorf("this user's systemd instance does not answer (%w). The Metal agent runs as a systemd "+
			"user unit, so join would use up the join string and then fail to start it. %s, and run join again; "+
			"the join string has not been used", err, systemdReachHint(host))
	}
	unitDir, err := systemdUnitDir(host, manager)
	if err != nil {
		return err
	}
	paths := newSystemdAgentPaths(host, unitDir)
	if err := checkServiceWriteTarget(paths.Unit); err != nil {
		return err
	}
	unit, err := readSystemdAgentUnit(ctx, host, paths.Unit)
	if err != nil {
		return err
	}
	if err := checkSystemdAgentUnit(paths, manager.unitPath, unit, opts.force); err != nil {
		return err
	}
	if unit.joined {
		if previous, err := systemdUnitExecStart(unit.raw); err == nil {
			paths = joinedSystemdAgentPaths(paths, previous)
		}
	}
	stateDir := agentArg{name: "state-dir", value: paths.Dir, hasValue: true}
	plan, err := planJoinAgentArgs(systemdUnitFile, unit.agentServiceState, paths.Unit, paths.UnitBackup,
		host.noun(), metalJoinSets(paths, p, llamaServer), []agentArg{stateDir}, given, log)
	if err != nil {
		return err
	}
	if err := checkSystemdAgentRuntimes(plan); err != nil {
		return err
	}
	if err := requireLlamaServer(plan, missingLlama, log); err != nil {
		return err
	}
	ports, err := metalAgentPorts(plan.extras)
	if err != nil {
		return err
	}
	if err := checkMetalAgentPorts(ctx, host, ports, log); err != nil {
		return err
	}
	if err := metalJoinSetup(ctx, p, opts.tokenLifetime, paths, log); err != nil {
		return err
	}
	args := metalAgentArgs(agentBin, paths, p, llamaServer, plan)
	started, err := installSystemdAgent(ctx, host, paths, unit.agentServiceState, args, log)
	if err != nil {
		return err
	}
	switch lingering, err := host.lingering(ctx); {
	case err != nil:
		_, _ = fmt.Fprintf(log, "could not tell whether lingering is on for this user (%v); without it the agent "+
			"runs only while this user is logged in. To keep it running after logout and start it at boot, an "+
			"admin runs: sudo loginctl enable-linger %s\n", err, host.lingerName())
	case !lingering:
		_, _ = fmt.Fprintf(log, "the agent runs while %s is logged in; to keep it running after logout and start "+
			"it at boot, an admin runs: sudo loginctl enable-linger %s\n", host.lingerName(), host.lingerName())
	}
	return finishMetalJoin(ctx, host, p, paths.Kubeconfig, started, opts.wait, systemdAgentLogs, out, log)
}

// checkSystemdAgentRuntimes refuses, before join spends the join string, a
// runtime or binary flag in plan that the agent refuses at startup off macOS
// (cmd/metal-agent checkHostRuntimes, from the same metaljoin table).
func checkSystemdAgentRuntimes(plan metalJoinArgPlan) error {
	rt := planRuntime(plan)
	var refused []string
	if inferencev1alpha1.IsMacOSOnlyRuntime(rt) {
		refused = append(refused, "runtime="+rt)
	}
	values := map[string]string{}
	for _, a := range plan.extras {
		values[a.name] = a.value
	}
	for _, b := range metaljoin.MacOSOnlyBinFlags {
		if values[b.Flag] != "" && b.Runtime != rt {
			refused = append(refused, b.Flag)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return fmt.Errorf("agent argument %s: only on macOS with Apple Silicon; on Linux the agent serves "+
		"runtime=llama-server (llama.cpp) and runtime=ollama; the join string has not been used",
		strings.Join(refused, ", "))
}

// systemdUnitFileText is one file systemd reads for a unit.
type systemdUnitFileText struct {
	path string
	body []byte
}

// systemdAgentUnitState is the agent's unit as join and leave found it: the
// unit file join writes, and the files systemd reads for the unit.
type systemdAgentUnitState struct {
	agentServiceState
	// files are the unit's fragment (a .service file) and its drop-ins
	// (.conf files), in the order systemd reads them after a daemon-reload;
	// none when systemd has no such unit.
	files []systemdUnitFileText
}

// fragment is the path of the unit file systemd loads, or "".
func (u systemdAgentUnitState) fragment() string {
	for _, f := range u.files {
		if strings.HasSuffix(f.path, ".service") {
			return f.path
		}
	}
	return ""
}

// execStartDropIn is the first drop-in that sets ExecStart, or "".
func (u systemdAgentUnitState) execStartDropIn() string {
	for _, f := range u.files {
		if strings.HasSuffix(f.path, ".conf") && len(systemdServiceValues(f.body, "ExecStart")) > 0 {
			return f.path
		}
	}
	return ""
}

// commandLine is the ExecStart systemd runs: each file's [Service] values in
// systemd's order, the last one winning.
func (u systemdAgentUnitState) commandLine() ([]string, error) {
	values := make([]string, 0, len(u.files))
	for _, f := range u.files {
		values = append(values, systemdServiceValues(f.body, "ExecStart")...)
	}
	return execStartWords(values)
}

// readSystemdAgentUnit reads the unit file at path once, then has systemd
// reload units from disk, so a drop-in added or removed without a
// daemon-reload counts as systemd will count it at join's own daemon-reload,
// and reads the files systemd reads for the unit: the FragmentPath and
// DropInPaths it reports, as systemctl cat does.
func readSystemdAgentUnit(ctx context.Context, host metalHost, path string) (systemdAgentUnitState, error) {
	file, err := readAgentService(path, metalJoinUnitMarker)
	if err != nil {
		return systemdAgentUnitState{}, err
	}
	u := systemdAgentUnitState{agentServiceState: file}
	if _, err := host.systemctl(ctx, "daemon-reload"); err != nil {
		return systemdAgentUnitState{}, fmt.Errorf("reload this user's systemd units: %w", err)
	}
	props, err := showSystemdAgentUnit(ctx, host, "FragmentPath", "DropInPaths")
	if err != nil {
		return systemdAgentUnitState{}, fmt.Errorf("read which files systemd loads %s from: %w", systemdAgentUnit, err)
	}
	var paths []string
	if f := strings.TrimSpace(props["FragmentPath"]); f != "" {
		paths = append(paths, f)
	}
	paths = append(paths, splitShowWords(strings.TrimSpace(props["DropInPaths"]))...)
	for _, p := range paths {
		body, err := os.ReadFile(p)
		if err != nil {
			return systemdAgentUnitState{}, fmt.Errorf("read %s as systemd does: %w", systemdAgentUnit, err)
		}
		u.files = append(u.files, systemdUnitFileText{path: p, body: body})
	}
	return u, nil
}

// checkSystemdAgentUnit refuses, before join changes anything: a unit file
// in a directory systemd searches ahead of the one join writes to
// (unitPath), a unit whose ExecStart a drop-in overrides, since systemd
// would not run the command line join writes in either case, and a unit join
// did not write, unless force.
func checkSystemdAgentUnit(paths metalAgentPaths, unitPath []string, unit systemdAgentUnitState, force bool) error {
	if f := unit.fragment(); f != "" && f != paths.Unit &&
		unitPathBefore(unitPath, filepath.Dir(f), filepath.Dir(paths.Unit)) {
		return fmt.Errorf("systemd loads %s from %s, ahead of %s where join writes it; remove that file and run "+
			"join again; the join string has not been used", systemdAgentUnit, f, paths.Unit)
	}
	if d := unit.execStartDropIn(); d != "" {
		return fmt.Errorf("the drop-in %s sets ExecStart for %s, so systemd would run its command line instead "+
			"of the one join writes; remove its ExecStart lines and run join again; the join string has not "+
			"been used", d, systemdAgentUnit)
	}
	if !unit.exists || unit.joined || force {
		return nil
	}
	return fmt.Errorf("%s runs a Metal agent that llmkube metal join did not install, with this host's own "+
		"arguments; join would replace it. Pass --force to replace it (join keeps it as %s), or join another host",
		paths.Unit, paths.UnitBackup)
}

// unitPathBefore reports whether dir comes before other on unitPath, or
// other is not on it.
func unitPathBefore(unitPath []string, dir, other string) bool {
	i, j := slices.Index(unitPath, dir), slices.Index(unitPath, other)
	return j < 0 || i >= 0 && i < j
}

// systemdManager is what join and leave read from this user's systemd
// instance in one call.
type systemdManager struct {
	// unitPath is the directories it loads units from, in order. systemctl
	// show quotes one with a space, such as a home with a space in it.
	unitPath []string
	// env is its environment.
	env map[string]string
}

// readSystemdManager reads the user instance's UnitPath and environment. An
// error means systemctl --user could not reach it.
func readSystemdManager(ctx context.Context, host metalHost) (systemdManager, error) {
	out, err := host.systemctl(ctx, "show", "--property=UnitPath", "--property=Environment")
	if err != nil {
		return systemdManager{}, err
	}
	props := parseSystemctlShow(out)
	m := systemdManager{unitPath: splitShowWords(strings.TrimSpace(props["UnitPath"])), env: map[string]string{}}
	for _, w := range splitShowWords(props["Environment"]) {
		if k, v, ok := strings.Cut(w, "="); ok {
			m.env[k] = v
		}
	}
	return m, nil
}

// parseSystemctlShow reads systemctl show's Key=Value lines.
func parseSystemctlShow(out string) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	return props
}

// splitShowWords splits a space-separated systemctl show list, in which a
// word with spaces or special characters is in double quotes with
// backslash escapes.
func splitShowWords(s string) []string {
	var words []string
	var w strings.Builder
	inWord, quoted := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quoted && c == '\\' && i+1 < len(s):
			i++
			w.WriteByte(s[i])
		case c == '"':
			quoted, inWord = !quoted, true
		case c == ' ' && !quoted:
			if inWord {
				words = append(words, w.String())
				w.Reset()
				inWord = false
			}
		default:
			w.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, w.String())
	}
	return words
}

// systemdReachHint says how to let systemctl --user reach this user's
// instance. systemctl --user reaches it through $XDG_RUNTIME_DIR, which a
// login session sets to /run/user/<uid>; a shell from sudo -u or su does not
// set it, sudo -E keeps the caller's, and lingering keeps the instance
// running but sets neither.
func systemdReachHint(host metalHost) string {
	own := "/run/user/" + strconv.Itoa(host.uid)
	running := "the instance must be running, which a login session of this user or lingering " +
		"(sudo loginctl enable-linger " + host.lingerName() + ") ensures"
	switch host.xdgRuntimeDir {
	case "":
		return "XDG_RUNTIME_DIR is not set in this shell (a shell from sudo -u or su does not set it, and " +
			"lingering does not either), and systemctl --user reaches the instance through it: export " +
			"XDG_RUNTIME_DIR=" + own + " first; " + running
	case own:
		return "XDG_RUNTIME_DIR is " + own + ", so " + running
	default:
		return "XDG_RUNTIME_DIR is " + host.xdgRuntimeDir + ", not this user's " + own + " (sudo -E keeps the " +
			"caller's), and systemctl --user reaches the instance through it: export XDG_RUNTIME_DIR=" + own +
			" first; " + running
	}
}

// systemdUnitDir is the directory the user's systemd instance loads the
// agent's unit from: its own $XDG_CONFIG_HOME/systemd/user, else
// $HOME/.config/systemd/user, from the instance's environment. The shell's
// XDG_CONFIG_HOME does not count: the instance reads its own. The directory
// must be on the instance's UnitPath, so a unit join writes is one systemd
// loads.
func systemdUnitDir(host metalHost, manager systemdManager) (string, error) {
	var candidates []string
	if v := manager.env["XDG_CONFIG_HOME"]; filepath.IsAbs(v) {
		candidates = append(candidates, filepath.Join(v, "systemd", "user"))
	}
	if v := manager.env["HOME"]; filepath.IsAbs(v) {
		candidates = append(candidates, filepath.Join(v, ".config", "systemd", "user"))
	}
	candidates = append(candidates, filepath.Join(host.home, ".config", "systemd", "user"))
	for _, c := range candidates {
		if slices.Contains(manager.unitPath, c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("this user's systemd instance loads units from %s, which includes none of %s; "+
		"join would write a unit systemd never loads. The join string has not been used",
		strings.Join(manager.unitPath, " "), strings.Join(candidates, ", "))
}

// showSystemdAgentUnit reads properties of the agent's unit in one call.
func showSystemdAgentUnit(ctx context.Context, host metalHost, props ...string) (map[string]string, error) {
	args := make([]string, 0, len(props)+2)
	args = append(args, "show")
	for _, p := range props {
		args = append(args, "--property="+p)
	}
	out, err := host.systemctl(ctx, append(args, systemdAgentUnit)...)
	if err != nil {
		return nil, err
	}
	return parseSystemctlShow(out), nil
}

// systemdAgentMainPID is the pid of the running unit, or 0.
func systemdAgentMainPID(ctx context.Context, host metalHost) int {
	props, err := showSystemdAgentUnit(ctx, host, "MainPID")
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(props["MainPID"]))
	if err != nil {
		return 0
	}
	return pid
}

// installSystemdAgent writes the unit and (re)starts it. A unit join did not
// write, prev, is kept as paths.UnitBackup; an earlier join's is not. It
// returns when the old agent had stopped: the new agent's status is newer
// than that.
func installSystemdAgent(ctx context.Context, host metalHost, paths metalAgentPaths, prev agentServiceState,
	args []string, log io.Writer) (time.Time, error) {
	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o755); err != nil {
		return time.Time{}, fmt.Errorf("create %s: %w", filepath.Dir(paths.Unit), err)
	}
	if prev.exists && !prev.joined {
		if err := os.MkdirAll(filepath.Dir(paths.UnitBackup), 0o700); err != nil {
			return time.Time{}, fmt.Errorf("create %s: %w", filepath.Dir(paths.UnitBackup), err)
		}
		if err := writeFileAtomic(paths.UnitBackup, prev.raw, 0o600); err != nil {
			return time.Time{}, fmt.Errorf("keep the previous unit as %s: %w", paths.UnitBackup, err)
		}
		_, _ = fmt.Fprintf(log, "kept the previous unit as %s\n", paths.UnitBackup)
	}
	unit := renderSystemdAgentUnit(args, systemdDataHome(host, paths.Dir))
	writeTarget, viaSymlink, err := resolveServiceWriteTarget(paths.Unit)
	if err != nil {
		return time.Time{}, err
	}
	if err := writeFileAtomic(writeTarget, unit, 0o644); err != nil {
		return time.Time{}, fmt.Errorf("write %s: %w", writeTarget, err)
	}
	startErrWith := func(err error, hint string) error {
		return fmt.Errorf("start the agent: %w; the join string is used up but the agent's credentials are in "+
			"place, so once that is fixed start it with: %s", err, hint)
	}
	startErr := func(err error) error { return startErrWith(err, systemdStartHint) }
	if _, err := host.systemctl(ctx, "daemon-reload"); err != nil {
		return time.Time{}, startErr(err)
	}
	// stop returns once the previous agent has exited; a unit that is not
	// running is not an error. One still active would make enable --now a
	// no-op, leaving the old agent running with its old arguments, so after
	// a failed stop the hint restarts it.
	if _, err := host.systemctl(ctx, "stop", systemdAgentUnit); err != nil {
		return time.Time{}, startErrWith(err, systemdRestartHint)
	}
	// Truncated to the Lease's renewTime precision, so a renewal in the
	// same microsecond still counts as the new agent's.
	started := time.Now().Truncate(time.Microsecond)
	if _, err := host.systemctl(ctx, "enable", "--now", systemdAgentUnit); err != nil {
		return time.Time{}, startErr(err)
	}
	if viaSymlink {
		_, _ = fmt.Fprintf(log, "started the %s systemd user unit (%s -> %s)\n", systemdAgentUnit, paths.Unit, writeTarget)
	} else {
		_, _ = fmt.Fprintf(log, "started the %s systemd user unit (%s)\n", systemdAgentUnit, paths.Unit)
	}
	return started, nil
}

// renderSystemdAgentUnit renders the agent's unit. Restart and RestartSec
// match the LaunchAgent's KeepAlive and ThrottleInterval. KillMode=process
// stops only the agent, as launchd does: engines outlive it (#2079), the
// agent adopts them when it starts again, and leave's stop-engines stops them.
// XDG_DATA_HOME is dataHome, where join wrote the credentials, so the agent's
// default model store follows it rather than the instance's environment.
func renderSystemdAgentUnit(args []string, dataHome string) []byte {
	var b strings.Builder
	b.WriteString(metalJoinUnitMarker + `
[Unit]
Description=LLMKube Metal agent
Documentation=https://llmkube.com/docs/guides/linux-host-agent

[Service]
Type=simple
ExecStart=`)
	for i, a := range args {
		if i > 0 {
			b.WriteString(" \\\n    ")
		}
		b.WriteString(systemdQuote(a, true))
	}
	b.WriteString("\n")
	b.WriteString("Environment=" + systemdQuote("XDG_DATA_HOME="+dataHome, false) + "\n")
	b.WriteString(`WorkingDirectory=~
Restart=on-failure
RestartSec=30
KillMode=process
SyslogIdentifier=llmkube-metal-agent

[Install]
WantedBy=default.target
`)
	return []byte(b.String())
}

// systemdQuote quotes s as one word of a unit setting: systemd expands %
// specifiers in the raw line, undoes C escapes in quoted words, and in
// ExecStart (exec) expands $VARIABLE references.
func systemdQuote(s string, exec bool) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' || c == '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '%':
			b.WriteString("%%")
		case c == '$' && exec:
			b.WriteString("$$")
		case c == '\n':
			b.WriteString(`\n`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// systemdUnitExecStart is the command line of a unit's ExecStart, read the
// way systemd reads it: continuation lines joined, the last ExecStart in
// [Service] winning, %% and $$ unescaped, quotes and C escapes undone. A
// specifier other than %%, or a $VARIABLE reference, is refused: its value
// depends on systemd.
func systemdUnitExecStart(raw []byte) ([]string, error) {
	return execStartWords(systemdServiceValues(raw, "ExecStart"))
}

// execStartWords is the command line of the last of the ExecStart values,
// in the order systemd reads them.
func execStartWords(values []string) ([]string, error) {
	if len(values) == 0 || values[len(values)-1] == "" {
		return nil, errors.New("no ExecStart")
	}
	words, err := splitSystemdCommandLine(values[len(values)-1])
	if err == nil && len(words) == 0 {
		err = errors.New("ExecStart is empty")
	}
	return words, err
}

// systemdServiceValues is every value of key in raw's [Service] sections, in
// order, with continuation lines joined and comments skipped.
func systemdServiceValues(raw []byte, key string) []string {
	var values []string
	section := ""
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		for continuesLine(line) && i+1 < len(lines) {
			i++
			next := strings.TrimSpace(lines[i])
			if strings.HasPrefix(next, "#") || strings.HasPrefix(next, ";") {
				continue
			}
			line = strings.TrimSuffix(line, `\`) + " " + next
		}
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
		case line[0] == '[':
			section = line
		case section == "[Service]":
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
				values = append(values, strings.TrimSpace(v))
			}
		}
	}
	return values
}

// continuesLine reports whether a unit file line continues on the next one:
// it ends in an odd number of backslashes, as systemd counts them, since an
// even run is escaped backslashes.
func continuesLine(line string) bool {
	n := len(line) - len(strings.TrimRight(line, `\`))
	return n%2 == 1
}

// splitSystemdWords splits a unit setting's value, after its specifiers are
// expanded, into words: separated by spaces or tabs, with single and double
// quotes removed and C escapes undone. key names the setting in errors.
func splitSystemdWords(t, key string) ([]string, error) {
	var (
		words  []string
		word   strings.Builder
		inWord bool
		quote  byte
	)
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			quote, inWord = c, true
		case quote == 0 && (c == ' ' || c == '\t'):
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case c == '\\':
			r, n, err := systemdUnescape(t[i+1:])
			if err != nil {
				return nil, fmt.Errorf("%s has %w", key, err)
			}
			word.WriteString(r)
			i += n
			inWord = true
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("%s has an unterminated quote", key)
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

// splitSystemdCommandLine splits an ExecStart value into its words.
func splitSystemdCommandLine(s string) ([]string, error) {
	s = strings.TrimLeft(s, "-:+!|")
	if strings.HasPrefix(s, "@") {
		return nil, errors.New("ExecStart with @ names argv[0] apart from the binary, which join does not read")
	}
	var expanded strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			expanded.WriteByte(s[i])
			continue
		}
		if i+1 >= len(s) || s[i+1] != '%' {
			return nil, fmt.Errorf("ExecStart uses a %% specifier (%.2q), which join does not expand", s[i:])
		}
		expanded.WriteByte('%')
		i++
	}
	words, err := splitSystemdWords(expanded.String(), "ExecStart")
	if err != nil {
		return nil, err
	}
	for i, w := range words {
		v, err := systemdUnescapeDollars(w)
		if err != nil {
			return nil, err
		}
		words[i] = v
	}
	return words, nil
}

// systemdUnescape undoes the C escape at the start of rest, which follows a
// backslash, and returns its value and how many bytes of rest it took.
func systemdUnescape(rest string) (string, int, error) {
	if rest == "" {
		return "", 0, errors.New("a trailing backslash")
	}
	simple := map[byte]string{'a': "\a", 'b': "\b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v",
		'\\': `\`, '"': `"`, '\'': "'", 's': " "}
	if v, ok := simple[rest[0]]; ok {
		return v, 1, nil
	}
	// parse reads n digits in base (8 or 16) from digits.
	parse := func(digits string, base rune, n int) (rune, error) {
		if len(digits) < n {
			return 0, fmt.Errorf("a short escape \\%.9s", rest)
		}
		var v rune
		for _, d := range digits[:n] {
			var x rune
			switch {
			case d >= '0' && d <= '9':
				x = d - '0'
			case d >= 'a' && d <= 'f':
				x = d - 'a' + 10
			case d >= 'A' && d <= 'F':
				x = d - 'A' + 10
			default:
				x = base
			}
			if x >= base {
				return 0, fmt.Errorf("an invalid escape \\%.9s", rest)
			}
			v = v*base + x
		}
		return v, nil
	}
	n, base := 0, rune(16)
	switch rest[0] {
	case 'x':
		n = 2
	case 'u':
		n = 4
	case 'U':
		n = 8
	case '0', '1', '2', '3', '4', '5', '6', '7':
		n, base = 3, 8
	default:
		return "", 0, fmt.Errorf("an unknown escape \\%c", rest[0])
	}
	digits, took := rest[1:], n+1
	if base == 8 {
		digits, took = rest, n
	}
	v, err := parse(digits, base, n)
	switch {
	case err != nil:
		return "", 0, err
	case n <= 3 && v > 0xff:
		return "", 0, fmt.Errorf("an out of range escape \\%.3s", rest)
	case n <= 3:
		return string([]byte{byte(v)}), took, nil //nolint:gosec // G115: v is at most 0xff
	case !utf8.ValidRune(v):
		return "", 0, fmt.Errorf("an invalid escape \\%.9s", rest)
	}
	return string(v), took, nil
}

// systemdUnescapeDollars undoes $$ in an ExecStart word and refuses any
// other $.
func systemdUnescapeDollars(w string) (string, error) {
	if !strings.Contains(w, "$") {
		return w, nil
	}
	var b strings.Builder
	for i := 0; i < len(w); i++ {
		if w[i] != '$' {
			b.WriteByte(w[i])
			continue
		}
		if i+1 >= len(w) || w[i+1] != '$' {
			return "", fmt.Errorf("ExecStart word %q refers to an environment variable, which join does not expand", w)
		}
		b.WriteByte('$')
		i++
	}
	return b.String(), nil
}

// runSystemdLeave is runMetalLeave on a Linux host: it stops, disables and
// removes the unit join installed, stops the agent's engines, and removes the
// agent's kubeconfig and token. It finds the unit as join does, so it removes
// nothing while this user's systemd instance cannot be reached, and finds the
// credentials and state directory on the agent's command line. A unit join
// did not write is left running, with the credentials at the default paths.
func runSystemdLeave(ctx context.Context, host metalHost, out, errOut io.Writer) error {
	manager, err := readSystemdManager(ctx, host)
	if err != nil {
		return fmt.Errorf("this user's systemd instance does not answer (%w), so leave cannot tell whether join "+
			"installed the agent here and removed nothing. %s, and run llmkube metal leave again",
			err, systemdReachHint(host))
	}
	unitDir, err := systemdUnitDir(host, manager)
	if err != nil {
		return err
	}
	paths := newSystemdAgentPaths(host, unitDir)
	if err := checkServiceWriteTarget(paths.Unit); err != nil {
		return err
	}
	unit, err := readSystemdAgentUnit(ctx, host, paths.Unit)
	if err != nil {
		return err
	}
	var agent systemdRunningAgent
	if unit.joined {
		agent, err = readSystemdRunningAgent(ctx, host, unit)
		if err != nil {
			return fmt.Errorf("%w; nothing was stopped or removed", err)
		}
		if agent.pinnedDataHome != "" {
			_, _ = fmt.Fprintf(out, "the agent's command line names no --state-dir and the agent is not running; "+
				"using the state directory %s, the default under the unit's XDG_DATA_HOME=%s\n",
				agent.stateDir, agent.pinnedDataHome)
		}
		paths = joinedSystemdAgentPaths(paths, agent.args)
	}
	// Read which host this was before the kubeconfig goes, for the hint.
	node, namespace := metalLeaveTarget(paths.Kubeconfig)
	files := []string{paths.Kubeconfig, paths.Token}
	switch {
	case unit.joined:
		_, disableErr := host.systemctl(ctx, "disable", "--now", systemdAgentUnit)
		if disableErr != nil {
			_, _ = fmt.Fprintf(errOut, "the agent was not running (%v)\n", disableErr)
		}
		if err := stopSystemdAgentEngines(ctx, host, paths, agent, disableErr == nil, out, errOut); err != nil {
			return err
		}
		files = append([]string{paths.Unit}, files...)
	case unit.exists:
		// The agent that unit runs may keep its credentials in the default
		// state directory, so leave removes neither.
		_, _ = fmt.Fprintf(out, "left %s running: llmkube metal join did not install it\n", paths.Unit)
		for _, f := range files {
			if _, err := os.Stat(f); err == nil {
				_, _ = fmt.Fprintf(out, "left %s, which the agent that unit runs may use\n", f)
			}
		}
		return nil
	}
	removed, removeErr := removeMetalJoinFiles(files, out)
	if _, err := os.Stat(paths.Unit); unit.joined && errors.Is(err, os.ErrNotExist) {
		if _, err := host.systemctl(ctx, "daemon-reload"); err != nil {
			_, _ = fmt.Fprintf(errOut, "warning: %v; systemd forgets %s at its next reload\n", err, systemdAgentUnit)
		}
	}
	if removeErr != nil {
		return removeErr
	}
	if !reportMetalLeave(out, host.noun(), removed, node, namespace) {
		return nil
	}
	if _, err := os.Stat(paths.UnitBackup); unit.joined && err == nil {
		_, _ = fmt.Fprintf(out, "join had replaced a systemd unit; to start it again: cp %q %q && %s\n",
			paths.UnitBackup, paths.Unit, systemdStartHint)
	}
	return nil
}

// systemdRunningAgent is the agent leave stops: its command line and the
// state directory where its engine records are.
type systemdRunningAgent struct {
	args     []string
	stateDir string
	// pinnedDataHome is the unit's XDG_DATA_HOME when stateDir is the
	// default under it, taken with neither --state-dir nor a running agent.
	pinnedDataHome string
}

// systemdSpecifiers are the specifiers leave expands in a user unit's
// Environment=, with the values the user's systemd instance gives them: %h
// the user's home, %u its name, %U its uid, %t its runtime directory, and %%
// a percent sign. One whose value leave does not know is left out.
func systemdSpecifiers(host metalHost) map[byte]string {
	specs := map[byte]string{'%': "%", 'U': strconv.Itoa(host.uid), 't': "/run/user/" + strconv.Itoa(host.uid)}
	if host.home != "" {
		specs['h'] = host.home
	}
	if host.username != "" {
		specs['u'] = host.username
	}
	return specs
}

// splitSystemdEnvironment splits an Environment= value as systemd does
// (config_parse_environ): into words with quotes removed and C escapes
// undone, then each word's specifiers expanded from specs, so an expansion
// with a space stays in its word. $ is taken literally. A specifier not in
// specs is an error: leave cannot tell what systemd makes of it.
func splitSystemdEnvironment(value string, specs map[byte]string) ([]string, error) {
	words, err := splitSystemdWords(value, "Environment=")
	if err != nil {
		return nil, err
	}
	for i, w := range words {
		if words[i], err = expandSystemdSpecifiers(w, specs); err != nil {
			return nil, err
		}
	}
	return words, nil
}

// expandSystemdSpecifiers expands the specifiers in one word from specs.
func expandSystemdSpecifiers(word string, specs map[byte]string) (string, error) {
	var expanded strings.Builder
	for i := 0; i < len(word); i++ {
		if word[i] != '%' {
			expanded.WriteByte(word[i])
			continue
		}
		if i+1 >= len(word) {
			return "", errors.New("Environment= ends in a lone %")
		}
		v, ok := specs[word[i+1]]
		if !ok {
			return "", fmt.Errorf("Environment= uses the specifier %%%c, which leave does not expand", word[i+1])
		}
		expanded.WriteString(v)
		i++
	}
	return expanded.String(), nil
}

// dataHome is the absolute XDG_DATA_HOME the unit's Environment= settings
// give the agent, in systemd's order: the last assignment wins and an empty
// Environment= clears the earlier ones. It is "" when none sets an absolute
// one, and an error names the setting leave cannot read.
func (u systemdAgentUnitState) dataHome(specs map[byte]string) (string, error) {
	v := ""
	for _, f := range u.files {
		for _, setting := range systemdServiceValues(f.body, "Environment") {
			if setting == "" {
				v = ""
				continue
			}
			words, err := splitSystemdEnvironment(setting, specs)
			if err != nil {
				return "", fmt.Errorf("%s: %w", f.path, err)
			}
			for _, w := range words {
				if k, x, ok := strings.Cut(w, "="); ok && k == "XDG_DATA_HOME" {
					v = x
				}
			}
		}
	}
	if !filepath.IsAbs(v) {
		return "", nil
	}
	return v, nil
}

// readSystemdRunningAgent reads the joined agent's command line from the unit
// as systemd reads it, drop-ins included, and its state directory: the
// command line's --state-dir, which join writes; else, while the agent runs,
// its default from its environment in /proc; else, while it does not, the
// default under the XDG_DATA_HOME the unit sets, which join pins and which the
// agent's default follows. A running agent whose environment it cannot read
// is refused rather than given the unit's: a unit edited since the agent
// started gives another directory, and leave would miss its engines. Without
// any of them, leave cannot tell which engines the agent started, so it
// refuses.
func readSystemdRunningAgent(ctx context.Context, host metalHost, unit systemdAgentUnitState) (
	systemdRunningAgent, error) {
	var agent systemdRunningAgent
	args, err := unit.commandLine()
	if err != nil {
		return agent, fmt.Errorf("read the agent's command line from %s and its drop-ins: %w", systemdAgentUnit, err)
	}
	agent.args = args
	agent.stateDir = metaljoin.FlagValue(agent.args[1:], "state-dir", "")
	if agent.stateDir != "" {
		return agent, nil
	}
	if pid := systemdAgentMainPID(ctx, host); pid > 0 {
		dir, err := runningAgentStateDir(host, pid)
		if err != nil {
			return agent, fmt.Errorf("the agent's command line in %s names no --state-dir and the agent is running "+
				"(PID %d), but %v, so leave cannot tell where the records of the engines it started are; stop it "+
				"(systemctl --user stop %s) and run llmkube metal leave again, which then uses the XDG_DATA_HOME "+
				"the unit sets", systemdAgentUnit, pid, err, systemdAgentUnit)
		}
		agent.stateDir = dir
		return agent, nil
	}
	dataHome, err := unit.dataHome(systemdSpecifiers(host))
	if err != nil {
		return agent, fmt.Errorf("the agent's command line in %s names no --state-dir and the agent is not "+
			"running, and leave cannot read the XDG_DATA_HOME the unit sets (%v), so it cannot tell where the "+
			"records of the engines it started are; add --state-dir to its ExecStart and run llmkube metal leave "+
			"again", systemdAgentUnit, err)
	}
	if dataHome != "" {
		agent.stateDir = filepath.Join(datadir.DirFor(goosLinux, "", dataHome), "metal-agent")
		agent.pinnedDataHome = dataHome
		return agent, nil
	}
	return agent, fmt.Errorf("the agent's command line in %s names no --state-dir, the unit pins no "+
		"XDG_DATA_HOME and the agent is not running, so leave cannot tell where the records of the engines it "+
		"started are; add --state-dir to its ExecStart, or start it (systemctl --user start %s), and run "+
		"llmkube metal leave again", systemdAgentUnit, systemdAgentUnit)
}

// runningAgentStateDir is the default state directory of the running agent
// pid, from the HOME and XDG_DATA_HOME in its environment.
func runningAgentStateDir(host metalHost, pid int) (string, error) {
	environ, err := host.procFile(pid, "environ")
	if err != nil {
		return "", fmt.Errorf("its environment cannot be read (%w)", err)
	}
	env := map[string]string{}
	for _, kv := range splitProcList(environ) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	if !filepath.IsAbs(env["XDG_DATA_HOME"]) && !filepath.IsAbs(env["HOME"]) {
		return "", errors.New("its environment sets neither XDG_DATA_HOME nor HOME")
	}
	return filepath.Join(datadir.DirFor(goosLinux, env["HOME"], env["XDG_DATA_HOME"]), "metal-agent"), nil
}

// splitProcList splits a NUL-separated /proc list, such as environ.
func splitProcList(raw []byte) []string {
	raw = bytes.TrimSuffix(raw, []byte{0})
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(string(raw), "\x00")
}

// stopSystemdAgentEngines is stopMetalEngines for the unit, after leave's
// disable --now (disabled: whether it succeeded): it refuses unless the agent
// has stopped, then runs the agent's stop-engines with its state directory.
// Its errors say what the disable did and that the engines and files were
// left alone.
func stopSystemdAgentEngines(ctx context.Context, host metalHost, paths metalAgentPaths, agent systemdRunningAgent,
	disabled bool, out, errOut io.Writer) error {
	unitState := "the agent is stopped"
	if disabled {
		unitState += " and " + systemdAgentUnit + " disabled"
	}
	props, err := showSystemdAgentUnit(ctx, host, "ActiveState")
	state := strings.TrimSpace(props["ActiveState"])
	if err != nil {
		state = err.Error()
	}
	if state != "inactive" && state != "failed" {
		did := "systemctl --user disable --now failed"
		if disabled {
			did = "systemctl --user disable --now disabled " + systemdAgentUnit
		}
		return fmt.Errorf("%s, but the agent is not stopped (%s), so leave left its engines running and the unit, "+
			"kubeconfig and token in place; run llmkube metal leave again once systemctl --user is-active %s "+
			"says inactive", did, state, systemdAgentUnit)
	}
	args := append(append([]string(nil), agent.args...), "--state-dir", agent.stateDir)
	if err := runAgentStopEngines(ctx, host, paths, args, out, errOut); err != nil {
		return fmt.Errorf("%s, but leave could not stop all its engines and left the unit, kubeconfig and token "+
			"in place: %w", unitState, err)
	}
	return nil
}
