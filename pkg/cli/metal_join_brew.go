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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/defilantech/llmkube/pkg/metaljoin"
)

// Homebrew's launchd labels for a formula's service: sh.brew.<formula> since
// Homebrew 7, homebrew.mxcl.<formula> before.
const (
	brewServiceLabelPrefix       = "sh.brew."
	brewServiceLegacyLabelPrefix = "homebrew.mxcl."
)

// brewInstallFormula is the command that installs the agent's formula.
const brewInstallFormula = "brew install defilantech/tap/" + metaljoin.BrewFormula

// brewPaths is where brew is when it is not on PATH, as under sudo: Apple
// Silicon, then Intel Homebrew.
var brewPaths = []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"}

// runBrew runs brew with args and returns its standard output; its standard
// error, where it prints warnings, is only in the error.
func runBrew(ctx context.Context, args ...string) (string, error) {
	candidates := append([]string(nil), brewPaths...)
	if p, err := exec.LookPath("brew"); err == nil {
		candidates = append([]string{p}, candidates...)
	}
	bin, ok := firstExecutable(candidates)
	if !ok {
		return "", fmt.Errorf("brew not found on PATH or in %s", strings.Join(brewPaths, ", "))
	}
	var stdout, stderr bytes.Buffer
	c := exec.CommandContext(ctx, bin, args...)
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("brew %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// brewAgentService is the formula's service, as brew services reports it.
type brewAgentService struct {
	prefix   string
	agentBin string
	// config is the file the service passes to the agent's --config.
	config string
	label  string
	log    string
}

// brewServiceInfo is the part of `brew services info --json` join reads.
type brewServiceInfo struct {
	Name        string `json:"name"`
	ServiceName string `json:"service_name"`
	LogPath     string `json:"log_path"`
	Command     string `json:"command"`
}

// readBrewAgentService asks Homebrew for the formula's service, and refuses
// before the join string is used when the formula is missing or its service
// does not run the agent with the config file join writes.
func readBrewAgentService(ctx context.Context, host metalHost) (brewAgentService, error) {
	prefixOut, err := host.brew(ctx, "--prefix")
	if err != nil {
		return brewAgentService{}, fmt.Errorf("--service brew needs Homebrew: %w; the join string has not been used", err)
	}
	prefix := strings.TrimSpace(prefixOut)
	notInstalled := fmt.Sprintf("install it with %s (a Mac with the cask first runs brew uninstall --cask %s, "+
		"without --zap, which deletes the agent's state)", brewInstallFormula, metaljoin.BrewFormula)
	infoOut, err := host.brew(ctx, "services", "info", "--json", metaljoin.BrewFormula)
	if err != nil {
		return brewAgentService{}, fmt.Errorf("brew services does not know the %s formula (%w); %s. The join "+
			"string has not been used", metaljoin.BrewFormula, err, notInstalled)
	}
	var infos []brewServiceInfo
	if err := json.Unmarshal([]byte(infoOut), &infos); err != nil || len(infos) != 1 {
		return brewAgentService{}, fmt.Errorf("read brew services info --json %s: want one service, got %q (%v); "+
			"the join string has not been used", metaljoin.BrewFormula, strings.TrimSpace(infoOut), err)
	}
	info := infos[0]
	b := brewAgentService{
		prefix:   prefix,
		agentBin: filepath.Join(prefix, "opt", metaljoin.BrewFormula, "bin", metalAgentBinary),
		config:   filepath.Join(prefix, metaljoin.BrewConfigFile),
		label:    info.ServiceName,
		log:      info.LogPath,
	}
	if _, ok := firstExecutable([]string{b.agentBin}); !ok {
		return brewAgentService{}, fmt.Errorf("%s is not installed (%s is missing); %s. The join string has "+
			"not been used", metaljoin.BrewFormula, b.agentBin, notInstalled)
	}
	if !strings.Contains(info.Command, "--config "+b.config) {
		return brewAgentService{}, fmt.Errorf("the installed %s formula's service runs %q, not the agent with "+
			"--config %s; upgrade it (brew upgrade %s). The join string has not been used", metaljoin.BrewFormula,
			info.Command, b.config, metaljoin.BrewFormula)
	}
	if b.label == "" {
		b.label = brewServiceLabelPrefix + metaljoin.BrewFormula
	}
	if b.log == "" {
		b.log = filepath.Join(prefix, "var", "log", "llmkube", "metal-agent.log")
	}
	return b, nil
}

// metalJoinConfigMarker marks a config file join wrote, as
// metalJoinPlistMarker marks its plist.
const metalJoinConfigMarker = "# Written by llmkube metal join; llmkube metal leave removes it."

var brewConfigFile = agentServiceFile{marker: metalJoinConfigMarker, kind: "config file", argsKey: "its flag list",
	what: "agent config", commandLine: metalAgentConfigCommandLine}

// renderMetalAgentConfig renders the agent's command line args, binary first,
// as the config file brew services starts it with. Every value is a quoted
// string; the agent reads the text either way.
func renderMetalAgentConfig(args []string) ([]byte, error) {
	parsed, err := parseAgentArgs(args[1:])
	if err != nil {
		return nil, err
	}
	flags := &yaml.Node{Kind: yaml.MappingNode}
	for _, a := range parsed {
		value := a.value
		if !a.hasValue {
			value = "true"
		}
		flags.Content = append(flags.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: a.name},
			&yaml.Node{Kind: yaml.ScalarNode, Value: value, Style: yaml.DoubleQuotedStyle})
	}
	body, err := yaml.Marshal(flags)
	if err != nil {
		return nil, fmt.Errorf("render the agent's config file: %w", err)
	}
	header := metalJoinConfigMarker + "\n" +
		"# The flags brew services starts " + metalAgentBinary + " with (its --config): each key is\n" +
		"# a flag without its dashes. A flag on the agent's command line overrides this file.\n"
	return append([]byte(header), body...), nil
}

// metalAgentConfigCommandLine reads a config file as the agent's command line,
// binary first and flags in the file's order. A bool flag set to true is the
// flag alone, as join writes it on a plist's command line.
func metalAgentConfigCommandLine(raw []byte) ([]string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	args := []string{metalAgentBinary}
	if len(doc.Content) == 0 {
		return args, nil
	}
	flags := doc.Content[0]
	if flags.Kind != yaml.MappingNode {
		return nil, errors.New("not a map of flag names to values")
	}
	for i := 0; i+1 < len(flags.Content); i += 2 {
		name, value := flags.Content[i].Value, flags.Content[i+1]
		if value.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s needs a single value", name)
		}
		if metalAgentFlags[name] == agentFlagBool && value.Value == "true" {
			args = append(args, "--"+name)
			continue
		}
		args = append(args, "--"+name+"="+value.Value)
	}
	return args, nil
}

// installBrewAgent writes the config file for the agent command line args and
// (re)starts the formula's service with brew services, as svc.serviceUser for
// a system svc. A config file join did not write is kept as
// svc.paths.ConfigBackup.
func installBrewAgent(ctx context.Context, host metalHost, svc macAgentService, args []string,
	log io.Writer) (time.Time, error) {
	paths := svc.paths
	config, err := renderMetalAgentConfig(args)
	if err != nil {
		return time.Time{}, err
	}
	if err := ensureBrewConfigDir(host, filepath.Dir(paths.Config)); err != nil {
		return time.Time{}, err
	}
	if svc.fileState.exists && !svc.fileState.joined {
		if err := writeFileAtomic(paths.ConfigBackup, svc.fileState.raw, 0o600); err != nil {
			return time.Time{}, fmt.Errorf("keep the previous config file as %s: %w", paths.ConfigBackup, err)
		}
		_, _ = fmt.Fprintf(log, "kept the previous config file as %s\n", paths.ConfigBackup)
	}
	writeTarget, _, err := resolveServiceWriteTarget(paths.Config)
	if err != nil {
		return time.Time{}, err
	}
	// 0644: it holds paths and flags, no credentials, and a system agent reads
	// it as its own account.
	if err := writeFileAtomic(writeTarget, config, 0o644); err != nil {
		return time.Time{}, fmt.Errorf("write %s: %w", writeTarget, err)
	}
	_, _ = fmt.Fprintf(log, "wrote the agent's flags to %s\n", paths.Config)

	// brew services start does not restart a loaded service, and a bootstrap
	// right after a bootout can fail while launchd still unloads it.
	_, _ = host.launchctl(ctx, "bootout", svc.job)
	_ = waitMetalAgentUnloaded(ctx, host, svc.job)
	start := brewServicesStartArgs(svc)
	started := time.Now().Truncate(time.Microsecond)
	if _, err := host.brew(ctx, start...); err != nil {
		sudo := ""
		if svc.system {
			sudo = "sudo "
		}
		return time.Time{}, fmt.Errorf("start the agent: %w; the join string is used up but the agent's "+
			"credentials and flags are in place, so once that is fixed start it with: %sbrew %s",
			err, sudo, strings.Join(start, " "))
	}
	_, _ = fmt.Fprintf(log, "started the %s service (%s) with brew services\n", metaljoin.BrewFormula, svc.job)
	return started, nil
}

func brewServicesStartArgs(svc macAgentService) []string {
	args := []string{"services", "start"}
	if svc.system {
		args = append(args, "--sudo-service-user="+svc.serviceUser)
	}
	return append(args, metaljoin.BrewFormula)
}

// ensureBrewConfigDir creates dir, the config file's directory under the
// Homebrew prefix. As root it gives a new one to the owner of its parent, so
// the prefix's owner can still write there.
func ensureBrewConfigDir(host metalHost, dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	if host.uid != 0 {
		return nil
	}
	uid, gid, err := host.fileOwner(filepath.Dir(dir))
	if err == nil {
		err = host.chown(dir, uid, gid)
	}
	if err != nil {
		return fmt.Errorf("give %s to the owner of %s: %w", dir, filepath.Dir(dir), err)
	}
	return nil
}

// brewJoinedConfig is the config file a --service brew join wrote, with the
// command line it holds; nil when there is none.
type brewJoinedConfig struct {
	service brewAgentService
	args    []string
}

// readBrewJoinedConfig finds the config file a --service brew join wrote. It
// reports none when Homebrew or the formula is missing, or when the file is not
// join's.
func readBrewJoinedConfig(ctx context.Context, host metalHost) (*brewJoinedConfig, error) {
	b, err := readBrewAgentService(ctx, host)
	if err != nil {
		return nil, nil //nolint:nilerr // no formula, nothing of a brew join to leave
	}
	state, err := readAgentService(b.config, metalJoinConfigMarker)
	if err != nil || !state.joined {
		return nil, err
	}
	args, err := metalAgentConfigCommandLine(state.raw)
	if err != nil {
		return nil, fmt.Errorf("read the agent's flags in %s: %w", b.config, err)
	}
	return &brewJoinedConfig{service: b, args: args[1:]}, nil
}

// leaveBrewAgent is leave for an agent a --service brew join started in
// domain: it stops and unregisters the formula's service, stops the engines
// as host.runAgent runs the agent, and removes the config file and the files
// in paths. It returns how many files it removed.
func leaveBrewAgent(ctx context.Context, host metalHost, joined *brewJoinedConfig, domain string,
	paths metalAgentPaths, out, errOut io.Writer) (int, error) {
	job := domain + "/" + joined.service.label
	if _, err := host.brew(ctx, "services", "stop", metaljoin.BrewFormula); err != nil {
		_, _ = fmt.Fprintf(errOut, "brew services stop %s: %v\n", metaljoin.BrewFormula, err)
	}
	if !waitMetalAgentUnloaded(ctx, host, job) {
		return 0, fmt.Errorf("the agent is still running %s after brew services stop, so its engines were not "+
			"stopped and nothing was removed; run llmkube metal leave again once launchctl print %s no longer "+
			"finds it", metalAgentUnloadTimeout, job)
	}
	args := append([]string{joined.service.agentBin}, joined.args...)
	if err := runAgentStopEngines(ctx, host, paths, args, out, errOut); err != nil {
		return 0, err
	}
	return removeMetalJoinFiles([]string{joined.service.config, paths.Kubeconfig, paths.Token}, out)
}
