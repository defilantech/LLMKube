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
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/defilantech/llmkube/pkg/metaljoin"
)

// The --service values.
const (
	metalAgentServiceLaunchd = "launchd"
	metalAgentServiceBrew    = "brew"
	metalAgentServiceSystemd = "systemd"
)

// metalAgentServiceUserDefault is the account a --system agent runs as.
const metalAgentServiceUserDefault = "_llmkube"

// Where a --system agent keeps its files, under metalHost.systemRoot.
const (
	// metalAgentSystemHome is the service account's home, which holds the
	// agent's state directory and model store.
	metalAgentSystemHome   = "/var/db/llmkube"
	metalAgentSystemLogDir = "/Library/Logs/llmkube"
	metalAgentDaemonsDir   = "/Library/LaunchDaemons"
)

// serviceUserPattern is a macOS short account name join will create or use.
var serviceUserPattern = regexp.MustCompile(`^[_a-z][a-z0-9_.-]{0,31}$`)

// checkMetalJoinService refuses --service, --system and --service-user values
// this host cannot use, before join looks at anything else.
func checkMetalJoinService(goos string, opts *metalJoinOptions) error {
	if goos == goosLinux {
		switch {
		case opts.service != "" && opts.service != metalAgentServiceSystemd:
			return fmt.Errorf("--service %s: on a Linux host the agent runs as a systemd user unit (--service %s)",
				opts.service, metalAgentServiceSystemd)
		case opts.system:
			return errors.New("--system is for a Mac; on a Linux host, lingering (sudo loginctl enable-linger " +
				"<user>) starts the agent's systemd user unit at boot")
		case opts.serviceUserSet:
			return errors.New("--service-user is for a Mac's --system join")
		}
		return nil
	}
	switch opts.service {
	case "", metalAgentServiceLaunchd, metalAgentServiceBrew:
	default:
		return fmt.Errorf("--service %s: want %s or %s", opts.service, metalAgentServiceLaunchd, metalAgentServiceBrew)
	}
	if opts.service == metalAgentServiceBrew && opts.agentBinary != "" {
		return fmt.Errorf("--agent-binary: brew services runs the %s formula's binary", metaljoin.BrewFormula)
	}
	if opts.serviceUserSet && !opts.system {
		return errors.New("--service-user needs --system: without it the agent runs as the user who joins")
	}
	if opts.system && (!serviceUserPattern.MatchString(opts.serviceUser) || opts.serviceUser == "root") {
		return fmt.Errorf("--service-user %q: want a short account name other than root, such as %s",
			opts.serviceUser, metalAgentServiceUserDefault)
	}
	return nil
}

// macAgentService is how join runs the agent on a Mac: what supervises it, in
// which launchd domain and as which account, and the files it writes.
type macAgentService struct {
	supervisor string
	system     bool
	// serviceUser names the account a system agent runs as.
	serviceUser string
	paths       metalAgentPaths
	// job is the launchd service that runs the agent, as domain/label.
	job    string
	domain string
	// file is what join writes for the agent and reads back on a re-join: the
	// plist, or the formula's config file. fileState is how join found it.
	file      agentServiceFile
	filePath  string
	backup    string
	fileState agentServiceState
	// defaults are agent flags join writes unless one is given or kept.
	defaults []agentArg
	agentBin string
	// home is the agent's HOME and working directory.
	home string
	// brew is the formula's service, for --service brew.
	brew brewAgentService
}

// newMacAgentService works out how join runs the agent for opts on host,
// without changing anything.
func newMacAgentService(ctx context.Context, host metalHost, opts *metalJoinOptions) (macAgentService, error) {
	svc := macAgentService{supervisor: opts.service, system: opts.system, serviceUser: opts.serviceUser,
		home: host.home}
	if svc.supervisor == "" {
		svc.supervisor = metalAgentServiceLaunchd
	}
	svc.domain = "gui/" + strconv.Itoa(host.uid)
	svc.paths = newMetalAgentPaths(host.home)
	if svc.system {
		svc.domain = "system"
		svc.home = filepath.Join(host.systemRoot, metalAgentSystemHome)
		svc.paths = newMetalDaemonPaths(host.systemRoot)
		svc.defaults = []agentArg{
			{name: "state-dir", value: svc.paths.Dir, hasValue: true},
			{name: "model-store", value: filepath.Join(svc.home, "models"), hasValue: true},
		}
	}
	if svc.supervisor == metalAgentServiceBrew {
		b, err := readBrewAgentService(ctx, host)
		if err != nil {
			return macAgentService{}, err
		}
		svc.brew = b
		svc.agentBin = b.agentBin
		svc.job = svc.domain + "/" + b.label
		svc.paths.Config = b.config
		svc.paths.ConfigBackup = filepath.Join(svc.paths.Dir, filepath.Base(b.config)+".bak")
		svc.paths.LogDir, svc.paths.Log = filepath.Dir(b.log), b.log
		svc.file, svc.filePath, svc.backup = brewConfigFile, svc.paths.Config, svc.paths.ConfigBackup
	} else {
		bin, err := findMetalAgentBinary(host, opts.agentBinary)
		if err != nil {
			return macAgentService{}, err
		}
		svc.agentBin = bin
		svc.job = svc.domain + "/" + metalAgentLabel
		svc.file, svc.filePath, svc.backup = launchAgentFile, svc.paths.Plist, svc.paths.PlistBackup
		if svc.system {
			svc.file.what = "LaunchDaemon"
		}
	}
	return svc, nil
}

// runMacJoin is runMetalJoin on a Mac, from after the join string is decoded.
func runMacJoin(ctx context.Context, host metalHost, p metaljoin.Payload, opts *metalJoinOptions,
	given []metalJoinExtra, out, log io.Writer) error {
	svc, err := newMacAgentService(ctx, host, opts)
	if err != nil {
		return err
	}
	host.launchdJob = svc.job
	llamaServer, missingLlama := findLlamaServer(host, opts.llamaServer)
	if missingLlama != nil && opts.llamaServer != "" {
		return missingLlama
	}
	if err := svc.checkFile(opts.force); err != nil {
		return err
	}
	if svc.fileState, err = readAgentService(svc.filePath, svc.file.marker); err != nil {
		return err
	}
	plan, err := planJoinAgentArgs(svc.file, svc.fileState, svc.filePath, svc.backup, host.noun(),
		metalJoinSets(svc.paths, p, llamaServer), svc.defaults, given, log)
	if err != nil {
		return err
	}
	if err := requireLlamaServer(plan, missingLlama, log); err != nil {
		return err
	}
	ports, err := metalAgentPorts(plan.extras)
	if err != nil {
		return err
	}
	if !svc.system {
		if err := checkMetalAgentGUISession(ctx, host); err != nil {
			return err
		}
	}
	if svc.system || svc.supervisor == metalAgentServiceBrew {
		if err := checkOtherMacAgentJobs(ctx, host, svc); err != nil {
			return err
		}
	}
	if err := checkMetalAgentPorts(ctx, host, ports, log); err != nil {
		return err
	}
	if err := checkMetalAgentQuarantine(ctx, host, svc.agentBin, log); err != nil {
		return err
	}
	var account macServiceAccount
	if svc.system {
		if account, err = ensureMacServiceAccount(ctx, host, svc.serviceUser, svc.home, log); err != nil {
			return err
		}
		if err := prepareMetalDaemonDirs(host, svc, account); err != nil {
			return err
		}
	}
	if err := metalJoinSetup(ctx, p, opts.tokenLifetime, svc.paths, log); err != nil {
		return err
	}
	if svc.system {
		if err := chownMetalAgentFiles(host, account, svc.paths.Token, svc.paths.Kubeconfig); err != nil {
			return err
		}
	}
	args := metalAgentArgs(svc.agentBin, svc.paths, p, llamaServer, plan)
	var started time.Time
	if svc.supervisor == metalAgentServiceBrew {
		started, err = installBrewAgent(ctx, host, svc, args, log)
	} else {
		started, err = installLaunchdAgent(ctx, host, svc, args, log)
	}
	if err != nil {
		return err
	}
	return finishMetalJoin(ctx, host, p, svc.paths.Kubeconfig, started, opts.wait, svc.paths.Log, out, log)
}

// checkFile refuses, before join changes anything, a file join would write
// through a broken or unwritable symlink, or one it did not write, unless
// force.
func (svc macAgentService) checkFile(force bool) error {
	if svc.supervisor != metalAgentServiceBrew {
		return checkMetalAgentPlist(svc.paths, force)
	}
	if err := checkServiceWriteTarget(svc.filePath); err != nil {
		return err
	}
	state, err := readAgentService(svc.filePath, svc.file.marker)
	if err != nil || !state.exists || state.joined || force {
		return err
	}
	return fmt.Errorf("%s holds agent flags llmkube metal join did not write; join would replace them. Pass --force "+
		"to replace it (join keeps it as %s)", svc.filePath, svc.backup)
}

// macAgentJobs are the launchd services an agent join installed can run as,
// in domain: the LaunchAgent or LaunchDaemon join writes, and the formula's
// service under the label Homebrew gives it now and the one it gave before.
func macAgentJobs(domain string) []string {
	return []string{domain + "/" + metalAgentLabel, domain + "/" + brewServiceLabelPrefix + metaljoin.BrewFormula,
		domain + "/" + brewServiceLegacyLabelPrefix + metaljoin.BrewFormula}
}

// checkOtherMacAgentJobs refuses while an agent is loaded as a launchd service
// other than svc's, in the system domain or in the GUI domain of the user who
// joins (or ran sudo): two agents would contend for the same ports, and the
// one svc replaces must be left with llmkube metal leave, which stops its
// engines.
func checkOtherMacAgentJobs(ctx context.Context, host metalHost, svc macAgentService) error {
	jobs := macAgentJobs("system")
	switch {
	case host.uid != 0:
		jobs = append(jobs, macAgentJobs("gui/"+strconv.Itoa(host.uid))...)
	case host.sudoUID > 0:
		jobs = append(jobs, macAgentJobs("gui/"+strconv.Itoa(host.sudoUID))...)
	}
	for _, plist := range otherJoinPlists(host, svc) {
		state, err := readAgentService(plist.path, metalJoinPlistMarker)
		if err != nil {
			return err
		}
		if state.joined {
			return fmt.Errorf("%s is the agent an earlier join installed, which launchd starts again %s; run %s "+
				"first, then join again (it stops that agent's engines). The join string has not been used",
				plist.path, plist.when, plist.leave)
		}
	}
	for _, job := range jobs {
		if job == svc.job {
			continue
		}
		if _, err := host.launchctl(ctx, "print", job); err != nil {
			continue
		}
		leave := "llmkube metal leave"
		if !isGUIJob(job) {
			leave = "sudo llmkube metal leave --system"
		}
		return fmt.Errorf("the agent already runs as the launchd service %s; run %s first, then join again "+
			"(it stops that agent's engines). The join string has not been used", job, leave)
	}
	return nil
}

func isGUIJob(job string) bool { return strings.HasPrefix(job, "gui/") }

// joinPlist is a plist an earlier join may have written, which launchd loads
// when, and the leave that removes it.
type joinPlist struct {
	path, when, leave string
}

// otherJoinPlists are the plists of the other kinds of join that launchd
// would load next to svc's agent, even while they are not loaded now.
func otherJoinPlists(host metalHost, svc macAgentService) []joinPlist {
	launchAgent := joinPlist{path: newMetalAgentPaths(host.home).Plist, when: "at the next login",
		leave: "llmkube metal leave"}
	launchDaemon := joinPlist{path: newMetalDaemonPaths(host.systemRoot).Plist, when: "at boot",
		leave: "sudo llmkube metal leave --system"}
	switch {
	case svc.system && svc.supervisor == metalAgentServiceBrew:
		return []joinPlist{launchDaemon}
	case svc.system:
		return nil
	case svc.supervisor == metalAgentServiceBrew:
		return []joinPlist{launchAgent, launchDaemon}
	}
	return nil
}

// agentJob is the launchd service that runs the agent on a Mac.
func (h metalHost) agentJob() string {
	if h.launchdJob != "" {
		return h.launchdJob
	}
	return "gui/" + strconv.Itoa(h.uid) + "/" + metalAgentLabel
}
