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
	switch lingering, err := host.lingering(); {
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

// systemdUnitFileText is one file of a unit as systemctl cat prints it.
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
// reload units from disk and print the files it reads for the unit
// (systemctl cat), so a drop-in added or removed without a daemon-reload
// counts as systemd will count it at join's own daemon-reload.
func readSystemdAgentUnit(ctx context.Context, host metalHost, path string) (systemdAgentUnitState, error) {
	file, err := readAgentService(path, metalJoinUnitMarker)
	if err != nil {
		return systemdAgentUnitState{}, err
	}
	u := systemdAgentUnitState{agentServiceState: file}
	if _, err := host.systemctl(ctx, "daemon-reload"); err != nil {
		return systemdAgentUnitState{}, fmt.Errorf("reload this user's systemd units: %w", err)
	}
	out, err := host.systemctl(ctx, "cat", systemdAgentUnit)
	switch {
	case err != nil && strings.Contains(err.Error(), "No files found"):
		return u, nil
	case err != nil:
		return systemdAgentUnitState{}, fmt.Errorf("read %s as systemd does: %w", systemdAgentUnit, err)
	}
	u.files = splitSystemctlCat(out)
	return u, nil
}

// splitSystemctlCat splits systemctl cat's output into the files it prints,
// each after a "# <path>" line at the start or after a blank line.
func splitSystemctlCat(out string) []systemdUnitFileText {
	var files []systemdUnitFileText
	var body bytes.Buffer
	flush := func() {
		if len(files) > 0 {
			files[len(files)-1].body = append([]byte(nil), body.Bytes()...)
		}
		body.Reset()
	}
	prevBlank := true
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "# "); ok && prevBlank && filepath.IsAbs(p) &&
			(strings.HasSuffix(p, ".service") || strings.HasSuffix(p, ".conf")) {
			flush()
			files = append(files, systemdUnitFileText{path: p})
			prevBlank = false
			continue
		}
		body.WriteString(line + "\n")
		prevBlank = strings.TrimSpace(line) == ""
	}
	flush()
	return files
}

// checkSystemdAgentUnit refuses, before join changes anything: a unit file
// in a directory systemd searches ahead of the one join writes to
// (unitPath), a unit whose ExecStart a drop-in overrides, since systemd
// would not run the command line join writes in either case, and a unit join
// did not write, unless force.
func checkSystemdAgentUnit(paths metalAgentPaths, unitPath string, unit systemdAgentUnitState, force bool) error {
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

// unitPathBefore reports whether dir comes before other on the
// space-separated unitPath, or other is not on it.
func unitPathBefore(unitPath, dir, other string) bool {
	searched := " " + strings.TrimSpace(unitPath) + " "
	i, j := strings.Index(searched, " "+dir+" "), strings.Index(searched, " "+other+" ")
	return j < 0 || i >= 0 && i < j
}

// systemdManager is what join and leave read from this user's systemd
// instance in one call.
type systemdManager struct {
	// unitPath is the directories it loads units from, space-separated.
	unitPath string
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
	m := systemdManager{unitPath: props["UnitPath"], env: map[string]string{}}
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
	searched := " " + strings.TrimSpace(manager.unitPath) + " "
	for _, c := range candidates {
		if strings.Contains(searched, " "+c+" ") {
			return c, nil
		}
	}
	return "", fmt.Errorf("this user's systemd instance loads units from %s, which includes none of %s; "+
		"join would write a unit systemd never loads. The join string has not been used",
		strings.TrimSpace(manager.unitPath), strings.Join(candidates, ", "))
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
	if err := writeFileAtomic(paths.Unit, unit, 0o644); err != nil {
		return time.Time{}, fmt.Errorf("write %s: %w", paths.Unit, err)
	}
	startErr := func(err error) error {
		return fmt.Errorf("start the agent: %w; the join string is used up but the agent's credentials are in "+
			"place, so once that is fixed start it with: %s", err, systemdStartHint)
	}
	if _, err := host.systemctl(ctx, "daemon-reload"); err != nil {
		return time.Time{}, startErr(err)
	}
	// stop returns once the previous agent has exited; a unit that is not
	// running is not an error.
	_, _ = host.systemctl(ctx, "stop", systemdAgentUnit)
	// Truncated to the Lease's renewTime precision, so a renewal in the
	// same microsecond still counts as the new agent's.
	started := time.Now().Truncate(time.Microsecond)
	if _, err := host.systemctl(ctx, "enable", "--now", systemdAgentUnit); err != nil {
		return time.Time{}, startErr(err)
	}
	_, _ = fmt.Fprintf(log, "started the %s systemd user unit (%s)\n", systemdAgentUnit, paths.Unit)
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
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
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
	t := expanded.String()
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
				return nil, err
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
		return nil, errors.New("ExecStart has an unterminated quote")
	}
	if inWord {
		words = append(words, word.String())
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
		return "", 0, errors.New("ExecStart ends in a backslash")
	}
	simple := map[byte]string{'a': "\a", 'b': "\b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v",
		'\\': `\`, '"': `"`, '\'': "'", 's': " "}
	if v, ok := simple[rest[0]]; ok {
		return v, 1, nil
	}
	// parse reads n digits in base (8 or 16) from digits.
	parse := func(digits string, base rune, n int) (rune, error) {
		if len(digits) < n {
			return 0, fmt.Errorf("ExecStart has a short escape \\%.9s", rest)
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
				return 0, fmt.Errorf("ExecStart has an invalid escape \\%.9s", rest)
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
		return "", 0, fmt.Errorf("ExecStart has an unknown escape \\%c", rest[0])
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
		return "", 0, fmt.Errorf("ExecStart has an out of range escape \\%.3s", rest)
	case n <= 3:
		return string([]byte{byte(v)}), took, nil //nolint:gosec // G115: v is at most 0xff
	case !utf8.ValidRune(v):
		return "", 0, fmt.Errorf("ExecStart has an invalid escape \\%.9s", rest)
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
// credentials and state directory on the agent's command line.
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
		paths = joinedSystemdAgentPaths(paths, agent.args)
	}
	// Read which host this was before the kubeconfig goes, for the hint.
	node, namespace := metalLeaveTarget(paths.Kubeconfig)
	files := []string{paths.Kubeconfig, paths.Token}
	switch {
	case unit.joined:
		if _, err := host.systemctl(ctx, "disable", "--now", systemdAgentUnit); err != nil {
			_, _ = fmt.Fprintf(errOut, "the agent was not running (%v)\n", err)
		}
		if err := stopSystemdAgentEngines(ctx, host, paths, agent, out, errOut); err != nil {
			return err
		}
		files = append([]string{paths.Unit}, files...)
	case unit.exists:
		_, _ = fmt.Fprintf(out, "left %s running: llmkube metal join did not install it\n", paths.Unit)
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
}

// readSystemdRunningAgent reads the joined agent's command line from the unit
// as systemd reads it, drop-ins included, and its state directory: the
// command line's --state-dir, which join writes, else the running agent's
// default from its environment in /proc. Without either, leave cannot tell
// which engines the agent started, so it refuses.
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
	env := map[string]string{}
	if pid := systemdAgentMainPID(ctx, host); pid > 0 {
		if environ, err := host.procFile(pid, "environ"); err == nil {
			for _, kv := range splitProcList(environ) {
				if k, v, ok := strings.Cut(kv, "="); ok {
					env[k] = v
				}
			}
		}
	}
	if filepath.IsAbs(env["XDG_DATA_HOME"]) || filepath.IsAbs(env["HOME"]) {
		agent.stateDir = filepath.Join(datadir.DirFor(goosLinux, env["HOME"], env["XDG_DATA_HOME"]), "metal-agent")
	}
	if agent.stateDir == "" {
		return agent, fmt.Errorf("the agent's command line in %s names no --state-dir and the agent is not "+
			"running, so leave cannot tell where the records of the engines it started are; add --state-dir to "+
			"its ExecStart, or start it (systemctl --user start %s), and run llmkube metal leave again",
			systemdAgentUnit, systemdAgentUnit)
	}
	return agent, nil
}

// splitProcList splits a NUL-separated /proc list, such as environ.
func splitProcList(raw []byte) []string {
	raw = bytes.TrimSuffix(raw, []byte{0})
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(string(raw), "\x00")
}

// stopSystemdAgentEngines is stopMetalEngines for the unit: it refuses
// unless the agent has stopped, then runs the agent's stop-engines with its
// state directory.
func stopSystemdAgentEngines(ctx context.Context, host metalHost, paths metalAgentPaths, agent systemdRunningAgent,
	out, errOut io.Writer) error {
	props, err := showSystemdAgentUnit(ctx, host, "ActiveState")
	state := strings.TrimSpace(props["ActiveState"])
	if err != nil {
		state = err.Error()
	}
	if state != "inactive" && state != "failed" {
		return fmt.Errorf("the agent is not stopped after systemctl --user disable --now (%s), so its engines were "+
			"not stopped and nothing was removed; run llmkube metal leave again once systemctl --user is-active %s "+
			"says inactive", state, systemdAgentUnit)
	}
	args := append(append([]string(nil), agent.args...), "--state-dir", agent.stateDir)
	return runAgentStopEngines(ctx, host, paths, args, out, errOut)
}
