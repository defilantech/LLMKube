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
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/metaljoin"
	"github.com/defilantech/llmkube/pkg/metalnode"
)

const (
	// metalAgentLabel is the agent's launchd label, as in
	// deployment/macos/com.llmkube.metal-agent.plist.
	metalAgentLabel = "com.llmkube.metal-agent"
	// metalAgentBinary is the agent's file name in a release and in Homebrew.
	metalAgentBinary = "llmkube-metal-agent"
	// metalAgentTokenLifetimeDefault is the agent token join requests. The
	// agent renews it at half its lifetime, so a host that is off for longer
	// than that needs a new join string.
	metalAgentTokenLifetimeDefault = 7 * 24 * time.Hour
	metalJoinWaitDefault           = 3 * time.Minute
	metalJoinPollInterval          = 2 * time.Second
	metalJoinRequestTimeout        = 30 * time.Second
)

// defaultLlamaServerPaths mirrors the agent's search list
// (cmd/metal-agent defaultLlamaServerPaths): Apple Silicon, then Intel
// Homebrew.
var defaultLlamaServerPaths = []string{"/opt/homebrew/bin/llama-server", "/usr/local/bin/llama-server"}

const goosLinux = "linux"

// metalHost is what join and leave need from the Mac or Linux host. Tests
// replace it.
type metalHost struct {
	goos string
	home string
	uid  int
	// launchctl runs /bin/launchctl with args and returns its output.
	launchctl func(ctx context.Context, args ...string) (string, error)
	// systemctl runs systemctl --user with args and returns its output.
	systemctl func(ctx context.Context, args ...string) (string, error)
	// xdgDataHome is $XDG_DATA_HOME.
	xdgDataHome string
	// xdgRuntimeDir is $XDG_RUNTIME_DIR, through which systemctl --user
	// reaches this user's instance.
	xdgRuntimeDir string
	// username names this user in the loginctl enable-linger hint; empty when
	// it cannot be found.
	username string
	// lingering reports whether systemd keeps this user's instance running
	// without a login session, or an error when it cannot tell.
	lingering func(ctx context.Context) (bool, error)
	// procFile reads /proc/<pid>/<name>.
	procFile func(pid int, name string) ([]byte, error)
	// lookPath finds a program on PATH.
	lookPath func(string) (string, error)
	// llamaServerPaths are where the agent looks for llama-server.
	llamaServerPaths []string
	// executable is this llmkube binary's path.
	executable func() (string, error)
	// runAgent runs the Metal agent binary bin with args, streaming its
	// output to stdout and stderr.
	runAgent func(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) error
	// listen binds a TCP address, for join's check that the agent's ports
	// are free; the caller closes it.
	listen func(network, address string) (net.Listener, error)
	// portHolders lists the processes listening on a TCP port, best effort.
	portHolders func(ctx context.Context, port int) []portHolder
	// pidListens reports whether process pid listens on a TCP port, without
	// lsof; nil where the host cannot tell.
	pidListens func(pid, port int) bool
	// launchdJob is the launchd service that runs the agent, as domain/label;
	// empty means the LaunchAgent, gui/<uid>/com.llmkube.metal-agent.
	launchdJob string
	// brew runs Homebrew's brew with args and returns its output.
	brew func(ctx context.Context, args ...string) (string, error)
	// dscl runs dscl with args on the local directory and returns its output.
	dscl func(ctx context.Context, args ...string) (string, error)
	// spctl runs spctl with args and returns its combined output.
	spctl func(ctx context.Context, args ...string) (string, error)
	// quarantine returns a file's com.apple.quarantine attribute, "" when the
	// file has none.
	quarantine func(path string) (string, error)
	// removeQuarantine removes a file's com.apple.quarantine attribute.
	removeQuarantine func(path string) error
	// chown sets the owner of path without following a symlink.
	chown func(path string, uid, gid int) error
	// fileOwner returns the uid and gid that own path.
	fileOwner func(path string) (uid, gid int, err error)
	// systemRoot is the directory the paths of a --system join are under: /
	// outside tests.
	systemRoot string
	// sudoUID is the uid of the user who ran sudo, from $SUDO_UID; -1 without.
	sudoUID int
	// runAgentAs runs the Metal agent binary bin with args as account,
	// streaming its output to stdout and stderr.
	runAgentAs func(ctx context.Context, bin string, args []string, account macServiceAccount,
		stdout, stderr io.Writer) error
}

var newMetalHost = func() (metalHost, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return metalHost{}, fmt.Errorf("find the home directory: %w", err)
	}
	h := metalHost{
		goos: runtime.GOOS,
		home: home,
		uid:  os.Getuid(),
		launchctl: func(ctx context.Context, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("launchctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return string(out), nil
		},
		systemctl: func(ctx context.Context, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err,
					strings.TrimSpace(string(out)))
			}
			return string(out), nil
		},
		xdgDataHome:      os.Getenv("XDG_DATA_HOME"),
		xdgRuntimeDir:    os.Getenv("XDG_RUNTIME_DIR"),
		username:         currentUsername(),
		lookPath:         exec.LookPath,
		llamaServerPaths: defaultLlamaServerPaths,
		executable:       os.Executable,
		runAgent: func(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) error {
			c := exec.CommandContext(ctx, bin, args...)
			c.Stdout, c.Stderr = stdout, stderr
			return c.Run()
		},
		listen:      net.Listen,
		portHolders: lsofPortHolders,
		brew:        runBrew,
		dscl: func(ctx context.Context, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, "/usr/bin/dscl", append([]string{"."}, args...)...).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("dscl . %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return string(out), nil
		},
		spctl: func(ctx context.Context, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, "/usr/sbin/spctl", args...).CombinedOutput()
			return string(out), err
		},
		quarantine:       readQuarantineAttribute,
		removeQuarantine: removeQuarantineAttribute,
		chown:            os.Lchown,
		fileOwner:        fileOwner,
		systemRoot:       "/",
		sudoUID:          sudoUIDFromEnv(),
		runAgentAs:       runAgentAsAccount,
	}
	h.lingering = func(ctx context.Context) (bool, error) {
		return userLingers(h.username, h.uid, func(args ...string) (string, error) {
			return runLoginctl(ctx, "loginctl", args...)
		})
	}
	h.procFile = func(pid int, name string) ([]byte, error) {
		return os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), name))
	}
	if h.goos == goosLinux {
		h.llamaServerPaths = metaljoin.LlamaServerPaths
		// Distributions install lsof on PATH, not at /usr/sbin/lsof.
		h.portHolders = func(ctx context.Context, port int) []portHolder { return lsofPortHoldersWith(ctx, "lsof", port) }
		h.pidListens = func(pid, port int) bool { return procPIDListens("/proc", pid, port) }
	}
	return h, nil
}

// lingerDir is where logind marks each user that lingers, with a file named
// after the user.
var lingerDir = "/var/lib/systemd/linger"

// loginctlTimeout bounds one loginctl call. Join asks after it has spent the
// join string, so a logind that does not answer must not hang it.
var loginctlTimeout = 5 * time.Second

// runLoginctl runs the loginctl at bin with args and returns its output,
// giving up after loginctlTimeout.
// A parent ctx that ends first (cancelled, or a shorter deadline) is
// reported as its own error.
func runLoginctl(ctx context.Context, bin string, args ...string) (string, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, loginctlTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	call := bin + " " + strings.Join(args, " ")
	switch {
	case parent.Err() != nil:
		return "", fmt.Errorf("%s: %w", call, parent.Err())
	case ctx.Err() != nil:
		return "", fmt.Errorf("%s did not answer within %s", call, loginctlTimeout)
	}
	return string(out), err
}

// userLingers reports whether lingering is on for the user with username and
// uid: from logind's linger file under lingerDir when the name is known, else
// from loginctl show-user <uid>, which logind answers by uid. An error means
// it cannot tell.
func userLingers(username string, uid int, loginctl func(args ...string) (string, error)) (bool, error) {
	if username != "" {
		_, err := os.Stat(filepath.Join(lingerDir, username))
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, os.ErrNotExist):
			return false, nil
		}
		return false, fmt.Errorf("read logind's linger file: %w", err)
	}
	out, err := loginctl("show-user", strconv.Itoa(uid), "--property=Linger", "--value")
	if err != nil {
		return false, fmt.Errorf("this user's name is unknown and loginctl show-user %d failed: %w", uid, err)
	}
	return strings.TrimSpace(out) == "yes", nil
}

// lingerName names this user to loginctl enable-linger: its name, else its
// uid, which loginctl also takes.
func (h metalHost) lingerName() string {
	if h.username != "" {
		return h.username
	}
	return strconv.Itoa(h.uid)
}

func currentUsername() string {
	if u, err := osuser.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

// metalAgentPaths are the files join writes on the host.
type metalAgentPaths struct {
	// Dir is the agent's state directory (its --state-dir default), which
	// also holds the ingress identity.
	Dir        string
	Kubeconfig string
	Token      string
	Plist      string
	// PlistBackup keeps the plist join replaced. It is not next to the
	// plist: launchd reads LaunchAgents at login, and a copy there with the
	// same Label could start the agent with the old arguments, even after
	// llmkube metal leave.
	PlistBackup string
	LogDir      string
	Log         string
	// Unit and UnitBackup are the Linux counterparts of Plist and
	// PlistBackup: the systemd user unit, and the unit join replaced, kept
	// outside every directory systemd loads units from.
	Unit       string
	UnitBackup string
	// Config and ConfigBackup are what Plist and PlistBackup are for
	// --service brew: the formula's config file join writes the agent's flags
	// to, and the one join replaced.
	Config       string
	ConfigBackup string
}

func newMetalAgentPaths(home string) metalAgentPaths {
	dir := filepath.Join(home, "Library", "Application Support", "llmkube", "metal-agent")
	logDir := filepath.Join(home, "Library", "Logs", "llmkube")
	return metalAgentPaths{
		Dir:         dir,
		Kubeconfig:  filepath.Join(dir, "kubeconfig"),
		Token:       filepath.Join(dir, "token"),
		Plist:       filepath.Join(home, "Library", "LaunchAgents", metalAgentLabel+".plist"),
		PlistBackup: filepath.Join(dir, metalAgentLabel+".plist.bak"),
		LogDir:      logDir,
		Log:         filepath.Join(logDir, "metal-agent.log"),
	}
}

type metalJoinOptions struct {
	agentBinary   string
	llamaServer   string
	tokenLifetime time.Duration
	wait          time.Duration
	force         bool
	hostIP        string
	allowlist     string
	agentArgs     []string
	// hostIPSet and allowlistSet: the flag was given, so an empty value drops
	// the one a previous join's LaunchAgent carries.
	hostIPSet    bool
	allowlistSet bool
	// service is what runs the agent: launchd or brew on a Mac, systemd on
	// Linux; empty is the host's own.
	service string
	// system runs the agent at boot as the account serviceUser names.
	system         bool
	serviceUser    string
	serviceUserSet bool
}

func newMetalJoinCommand() *cobra.Command {
	opts := &metalJoinOptions{}
	cmd := &cobra.Command{
		Use:   "join <join-string>",
		Short: "Join this host to the cluster with a join string",
		Long: `Set up the Metal agent on this host with the join string an admin created
with 'llmkube metal token create <name>'.

join trusts only the CA in the join string (no system roots) and prints its
pin: compare it with the pin token create printed. It then mints the agent's
own token for the host's ServiceAccount, writes it and a kubeconfig that reads
it (both 0600) under ~/Library/Application Support/llmkube/metal-agent,
deletes the join Secret so the string cannot be used again, installs and
starts the com.llmkube.metal-agent LaunchAgent, and waits until the cluster
reports the host's MetalNode Reachable.

The agent renews its token at half its lifetime (--token-lifetime, 7 days by
default). A host that is off for longer needs a new join string. Running join
again replaces the earlier setup; 'llmkube metal leave' removes it.

--host-ip and --allowlist set the agent's --host-ip and
--inference-service-allowlist, and --agent-arg <flag>=<value> (repeatable)
passes any other agent flag, such as --agent-arg port=9091. A re-join keeps
every agent argument the previous join's LaunchAgent has that join does not
set itself, hand edits included, and prints them; a flag given now replaces
a kept value, and an empty --host-ip or --allowlist drops it.

join refuses to replace a com.llmkube.metal-agent LaunchAgent it did not
write (make install-metal-agent, a playbook), since that one carries the
Mac's own arguments; --force replaces it, without its arguments, and keeps a
copy for leave to point back to.

--service brew runs the agent with brew services, from the
llmkube-metal-agent formula: join writes the agent's flags to the formula's
config file, $(brew --prefix)/etc/llmkube/metal-agent.yaml, and starts its
service. Like the LaunchAgent, it runs in this user's login session.

--system runs the agent at boot, with nobody logged in, as an account of its
own (--service-user, _llmkube by default), which join creates without a
password or login shell when it is missing. Run join with sudo. The agent
keeps its state in /var/db/llmkube/agent and its models in
/var/db/llmkube/models, logs to /Library/Logs/llmkube, and starts from the
com.llmkube.metal-agent LaunchDaemon join writes, or with --service brew,
from sudo brew services --sudo-service-user. 'sudo llmkube metal leave
--system' removes it. join refuses --system while the agent runs as another
kind of service; leave that one first.

Before it uses the join string, join refuses to run as root (except with
--system, which needs it), checks that this user is logged in at the Mac (a
LaunchAgent runs only in a GUI login session; not with --system), and checks
that the ports the agent binds (--port 9090 and --client-port 9999 on
127.0.0.1, --ingress-port 9443) are free or held by the agent it replaces. It
also removes com.apple.quarantine from an agent binary Gatekeeper accepts as
notarized, and refuses one it does not accept: a quarantined agent that
launchd starts with nobody at the screen waits for a prompt nobody can
answer.

A missing llama-server stops join only for an explicit --llama-server or
the llama.cpp runtime, the agent's default. With another runtime, such as
--agent-arg runtime=ollama, the agent starts without llama-server and refuses
only the services that select llama.cpp.

On a Linux host (experimental), join writes the kubeconfig and token under
$XDG_DATA_HOME/llmkube/metal-agent (~/.local/share/...), installs the agent as
the llmkube-metal-agent.service systemd user unit in the directory this
user's systemd instance loads it from (its own $XDG_CONFIG_HOME/systemd/user,
normally ~/.config/systemd/user), pins XDG_DATA_HOME in it, and starts it with
systemctl --user. Instead of a GUI session it checks that this user's systemd
instance answers. Without lingering (loginctl enable-linger, which join only
suggests) the agent stops at logout and starts at the next login. It refuses
while a drop-in sets the unit's ExecStart. Before it uses the
join string, join refuses the macOS-only runtimes (mlx-server, omlx,
vllm-swift, tensorfold), which the agent refuses at startup on Linux.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.hostIPSet = cmd.Flags().Changed("host-ip")
			opts.allowlistSet = cmd.Flags().Changed("allowlist")
			opts.serviceUserSet = cmd.Flags().Changed("service-user")
			// A join string a terminal wrapped can arrive as several
			// arguments; Decode ignores the whitespace between them.
			return runMetalJoin(cmd, strings.Join(args, ""), opts)
		},
	}
	cmd.Flags().StringVar(&opts.agentBinary, "agent-binary", "",
		"Path to llmkube-metal-agent (default: on PATH, else next to this llmkube)")
	cmd.Flags().StringVar(&opts.llamaServer, "llama-server", "",
		"Path to llama-server, which the agent's llama.cpp runtime needs (default: the agent's search paths, else on PATH)")
	cmd.Flags().DurationVar(&opts.tokenLifetime, "token-lifetime", metalAgentTokenLifetimeDefault,
		"Lifetime of the agent's token; the agent renews it at half (at least 10m)")
	cmd.Flags().DurationVar(&opts.wait, "wait", metalJoinWaitDefault,
		"How long to wait for the MetalNode to report Reachable; 0 does not wait")
	cmd.Flags().BoolVar(&opts.force, "force", false,
		"Replace a com.llmkube.metal-agent LaunchAgent (on Linux, a llmkube-metal-agent.service unit) that join "+
			"did not write (it is kept in the state directory)")
	cmd.Flags().StringVar(&opts.hostIP, "host-ip", "",
		"IPv4 address the agent registers for the cluster to reach this host (agent --host-ip; default: auto-detect)")
	cmd.Flags().StringVar(&opts.allowlist, "allowlist", "",
		"Comma-separated InferenceServices this host serves (agent --inference-service-allowlist; default: all)")
	cmd.Flags().StringArrayVar(&opts.agentArgs, "agent-arg", nil,
		"Another agent flag as <flag>=<value>, such as port=9091 (repeatable; not the flags join sets itself)")
	cmd.Flags().StringVar(&opts.service, "service", "",
		"What runs the agent on a Mac: launchd (default, a LaunchAgent join writes) or brew (brew services and the "+
			"llmkube-metal-agent formula, with the agent's flags in the formula's config file)")
	cmd.Flags().BoolVar(&opts.system, "system", false,
		"On a Mac, run the agent at boot as --service-user instead of in this user's login session: a LaunchDaemon "+
			"join writes, or with --service brew, sudo brew services. Run join with sudo")
	cmd.Flags().StringVar(&opts.serviceUser, "service-user", metalAgentServiceUserDefault,
		"Account a --system agent runs as; join creates it, without a password or login shell, when it is missing")
	return cmd
}

// metalJoinExtras checks the agent arguments given on the command line,
// before join looks at the host.
func metalJoinExtras(opts *metalJoinOptions) ([]metalJoinExtra, error) {
	var extras []metalJoinExtra
	seen := map[string]bool{}
	for _, raw := range opts.agentArgs {
		a, err := parseAgentArgFlag(raw)
		if err != nil {
			return nil, err
		}
		if seen[a.name] {
			return nil, fmt.Errorf("--agent-arg %s is given more than once", a.name)
		}
		seen[a.name] = true
		extras = append(extras, metalJoinExtra{arg: a})
	}
	if opts.hostIPSet {
		e := metalJoinExtra{arg: agentArg{name: "host-ip", value: opts.hostIP, hasValue: true}, drop: opts.hostIP == ""}
		if !e.drop {
			if err := validateMetalJoinHostIP(opts.hostIP); err != nil {
				return nil, err
			}
		}
		extras = append(extras, e)
	}
	if opts.allowlistSet {
		e := metalJoinExtra{arg: agentArg{name: "inference-service-allowlist", hasValue: true}, drop: opts.allowlist == ""}
		if !e.drop {
			list, err := normalizeMetalJoinAllowlist(opts.allowlist)
			if err != nil {
				return nil, err
			}
			e.arg.value = list
		}
		extras = append(extras, e)
	}
	return extras, nil
}

func runMetalJoin(cmd *cobra.Command, joinString string, opts *metalJoinOptions) error {
	if opts.tokenLifetime < 10*time.Minute {
		return fmt.Errorf("--token-lifetime %s is shorter than 10m, the shortest token the API server issues",
			opts.tokenLifetime)
	}
	if opts.wait < 0 {
		return fmt.Errorf("--wait %s is negative", opts.wait)
	}
	given, err := metalJoinExtras(opts)
	if err != nil {
		return err
	}
	host, err := newMetalHost()
	if err != nil {
		return err
	}
	if host.goos != "darwin" && host.goos != goosLinux {
		return fmt.Errorf("llmkube metal join sets up the Metal agent and runs on the Mac or a Linux host, not on %s",
			host.goos)
	}
	if err := checkMetalJoinService(host.goos, opts); err != nil {
		return err
	}
	switch {
	case opts.system && host.uid != 0:
		return errors.New("--system installs the agent as a system service, which needs root: run llmkube metal " +
			"join with sudo; the join string has not been used")
	case !opts.system && host.uid == 0:
		// The agent runs as the user who joins: in that user's GUI session
		// (gui/0 has none) or systemd user instance. As root, join would also
		// write root-owned files under whatever home sudo kept. Checked
		// before the string is even decoded, so it stays usable.
		hint := ""
		if host.goos == "darwin" {
			hint = " (to run the agent at boot as an account of its own, add --system)"
		}
		return errors.New("run llmkube metal join as the user the agent runs as, not as root or with sudo" + hint +
			"; the join string has not been used")
	}
	p, err := metaljoin.Decode(joinString)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	out, log := cmd.OutOrStdout(), cmd.ErrOrStderr()
	_, _ = fmt.Fprintf(log, "joining %s %s in namespace %s at %s\n", host.noun(), p.Mac, p.Namespace, p.Server)
	_, _ = fmt.Fprintf(log, "CA pin: %s (compare it with the pin llmkube metal token create printed)\n", p.Pin)
	if host.goos == goosLinux {
		return runSystemdJoin(ctx, host, p, opts, given, out, log)
	}
	return runMacJoin(ctx, host, p, opts, given, out, log)
}

// noun is what join and leave call this machine.
func (h metalHost) noun() string { return h.service().noun }

// hostService is what join's messages say about running the agent on a
// host's OS.
type hostService struct {
	// noun is what join and leave call the machine.
	noun string
	// supervisor restarts the agent, and stopAgent stops the one join
	// installed.
	supervisor, stopAgent string
	// installAgent and installLlama say how to get llmkube-metal-agent and
	// llama-server into the places join looks.
	installAgent, installLlama string
	// otherRuntime is a runtime the agent starts without llama-server.
	otherRuntime string
}

func (h metalHost) service() hostService {
	if h.goos == goosLinux {
		return hostService{
			noun:       "host",
			supervisor: "systemd",
			stopAgent:  "systemctl --user stop " + systemdAgentUnit,
			installAgent: "download the linux archive for this architecture from the GitHub release page, or build " +
				"it (see https://llmkube.com/docs/guides/linux-host-agent)",
			installLlama: "your distribution's llama.cpp package, or a source build in /usr/local/bin",
			otherRuntime: "ollama",
		}
	}
	return hostService{
		noun:         "Mac",
		supervisor:   "launchd",
		stopAgent:    h.stopAgentCommand(),
		installAgent: "brew install defilantech/tap/llmkube-metal-agent",
		installLlama: "brew install llama.cpp",
		otherRuntime: "omlx",
	}
}

// stopAgentCommand is the command that stops the agent's launchd job.
func (h metalHost) stopAgentCommand() string {
	job := h.agentJob()
	if isGUIJob(job) {
		return "launchctl bootout " + job
	}
	return "sudo launchctl bootout " + job
}

// finishMetalJoin waits up to wait for the agent started at started to be
// verified Reachable, and says where its log is.
func finishMetalJoin(ctx context.Context, host metalHost, p metaljoin.Payload, kubeconfig string, started time.Time,
	wait time.Duration, logAt string, out, log io.Writer) error {
	noun := host.noun()
	title := strings.ToUpper(noun[:1]) + noun[1:]
	if wait == 0 {
		_, _ = fmt.Fprintf(out, "%s %s joined; the agent is starting (log: %s)\n", title, p.Mac, logAt)
		return nil
	}
	agentClient, err := metalAgentClient(kubeconfig)
	if err != nil {
		return err
	}
	mn, err := waitMetalNodeReachable(ctx, agentClient, p.Namespace, p.Mac, started, wait,
		metalJoinPollInterval, noun, log)
	if err != nil {
		return fmt.Errorf("%w; the agent is installed and keeps trying (log: %s)", err, logAt)
	}
	_, _ = fmt.Fprintf(out, "%s %s joined: the cluster reaches it at %s:%d (log: %s)\n",
		title, p.Mac, mn.Status.HostIP, mn.Status.IngressPort, logAt)
	return nil
}

// findMetalAgentBinary is --agent-binary, else llmkube-metal-agent on PATH,
// else next to this llmkube (a release archive, a Homebrew prefix). launchd
// needs an absolute path.
func findMetalAgentBinary(host metalHost, flag string) (string, error) {
	candidates := []string{flag}
	if flag == "" {
		candidates = nil
		if p, err := host.lookPath(metalAgentBinary); err == nil {
			candidates = append(candidates, p)
		}
		if self, err := host.executable(); err == nil {
			if resolved, err := filepath.EvalSymlinks(self); err == nil {
				self = resolved
			}
			candidates = append(candidates, filepath.Join(filepath.Dir(self), metalAgentBinary))
		}
	}
	if abs, ok := firstExecutable(candidates); ok {
		return abs, nil
	}
	if flag != "" {
		return "", fmt.Errorf("--agent-binary %s is not an executable file", flag)
	}
	return "", fmt.Errorf("%s not found on PATH or next to llmkube; install it (%s) or pass --agent-binary",
		metalAgentBinary, host.service().installAgent)
}

// findLlamaServer is --llama-server, else the first of the agent's own search
// paths, else llama-server on PATH. The agent gets the path join found: the
// service manager's PATH is not the shell's.
func findLlamaServer(host metalHost, flag string) (string, error) {
	candidates := []string{flag}
	if flag == "" {
		candidates = append([]string(nil), host.llamaServerPaths...)
		if p, err := host.lookPath("llama-server"); err == nil {
			candidates = append(candidates, p)
		}
	}
	if abs, ok := firstExecutable(candidates); ok {
		return abs, nil
	}
	if flag != "" {
		return "", fmt.Errorf("--llama-server %s is not an executable file", flag)
	}
	svc := host.service()
	return "", fmt.Errorf("llama-server not found in %s or on PATH, and the agent's default runtime needs it; "+
		"install it there (%s), pass --llama-server for one elsewhere, or choose another runtime, such as "+
		"--agent-arg runtime=%s", strings.Join(host.llamaServerPaths, ", "), svc.installLlama, svc.otherRuntime)
}

// requireLlamaServer returns missing, findLlamaServer's error, unless the
// agent's runtime in plan is one it starts without llama-server (cmd/metal-agent
// resolveDefaultLlamaServerBin); then it says what the agent will refuse. With
// the llama.cpp runtime the agent exits at startup without llama-server, which
// from here would only show as a host that never reports, so join refuses
// first.
func requireLlamaServer(plan metalJoinArgPlan, missing error, log io.Writer) error {
	if missing == nil {
		return nil
	}
	rt := planRuntime(plan)
	if !inferencev1alpha1.IsMetalOnlyRuntime(rt) {
		return missing
	}
	_, _ = fmt.Fprintf(log, "llama-server not found: the agent runs --runtime %s without llama.cpp, "+
		"and refuses services that select llama.cpp\n", rt)
	return nil
}

// planRuntime is the --runtime the agent gets from plan, or its default.
func planRuntime(plan metalJoinArgPlan) string {
	rt := "llama-server"
	for _, a := range plan.extras {
		if a.name == "runtime" {
			rt = a.value
		}
	}
	return rt
}

// firstExecutable returns the absolute path of the first candidate that is
// an executable regular file.
func firstExecutable(candidates []string) (string, bool) {
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return abs, true
		}
	}
	return "", false
}

// metalJoinSetup redeems the join token: it mints the agent's own token,
// writes it and the kubeconfig, checks that they reach the MetalNode, and
// deletes the join Secret, which revokes the join token. The order means a
// failure before the delete leaves the join string usable for a retry.
func metalJoinSetup(ctx context.Context, p metaljoin.Payload, lifetime time.Duration, paths metalAgentPaths,
	log io.Writer) error {
	scheme, err := metalScheme()
	if err != nil {
		return err
	}
	joinCfg := metalJoinRESTConfig(p)
	joinCfg.BearerToken = p.Token
	joinClient, err := client.New(joinCfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	n := newMetalNames(p.Mac)

	seconds := int64(lifetime / time.Second)
	tr := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: n.ServiceAccount}}
	if err := joinClient.SubResource("token").Create(ctx, sa, tr); err != nil {
		return explainJoinTokenError(err)
	}
	if got, ok := jwtLifetime(tr.Status.Token); ok && got < lifetime-time.Minute {
		_, _ = fmt.Fprintf(log, "warning: the API server shortened the agent's token to %s (asked for %s); "+
			"the agent renews it at half that\n", got, lifetime)
	}

	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", paths.Dir, err)
	}
	if err := os.Chmod(paths.Dir, 0o700); err != nil { //nolint:gosec // G302: a directory, owner-only with its x bit
		return fmt.Errorf("restrict %s: %w", paths.Dir, err)
	}
	if err := writeFileAtomic(paths.Token, []byte(tr.Status.Token), 0o600); err != nil {
		return fmt.Errorf("write the agent's token: %w", err)
	}
	kubeconfig, err := metalAgentKubeconfig(p, paths.Token)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(paths.Kubeconfig, kubeconfig, 0o600); err != nil {
		return fmt.Errorf("write the agent's kubeconfig: %w", err)
	}
	_, _ = fmt.Fprintf(log, "wrote %s and its token (0600)\n", paths.Kubeconfig)

	agentClient, err := metalAgentClient(paths.Kubeconfig)
	if err != nil {
		return err
	}
	mnKey := client.ObjectKey{Namespace: p.Namespace, Name: n.MetalNode}
	if err := agentClient.Get(ctx, mnKey, &inferencev1alpha1.MetalNode{}); err != nil {
		return fmt.Errorf("the agent's new credentials cannot read MetalNode %s/%s: %w", p.Namespace, n.MetalNode, err)
	}

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: n.JoinSecret}}
	if err := agentClient.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete the join Secret %s/%s, which makes the join string single use: %w; "+
			"the string keeps working until it expires, so run join again or ask an admin to delete the Secret",
			p.Namespace, n.JoinSecret, err)
	}
	_, _ = fmt.Fprintf(log, "deleted the join Secret %s/%s: the join string no longer works\n", p.Namespace, n.JoinSecret)
	return nil
}

// explainJoinTokenError turns the API server's answer to the join token into
// what the host's user can do about it. The join token is bound to the join
// Secret, so a used string and an expired one look the same.
func explainJoinTokenError(err error) error {
	switch {
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("the join string has expired or was already used; ask for a new one "+
			"(llmkube metal token create): %w", err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("the join token may not mint this host's token; was the per-host Role changed? "+
			"Ask for a new join string (llmkube metal token create): %w", err)
	}
	return fmt.Errorf("mint the agent's token: %w", err)
}

// metalJoinRESTConfig is a client config that trusts only the join string's
// CA, with no credentials.
func metalJoinRESTConfig(p metaljoin.Payload) *rest.Config {
	return &rest.Config{
		Host:    p.Server,
		Timeout: metalJoinRequestTimeout,
		TLSClientConfig: rest.TLSClientConfig{
			CAData:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.CA}),
			ServerName: p.TLSServerName,
		},
	}
}

// metalAgentKubeconfig is the agent's kubeconfig: the join string's server
// and CA, and the token read from tokenFile, which the agent renews in place.
func metalAgentKubeconfig(p metaljoin.Payload, tokenFile string) ([]byte, error) {
	const name = "llmkube-metal"
	user := "llmkube-metal-" + p.Mac
	kc := clientcmdapi.NewConfig()
	kc.Clusters[name] = &clientcmdapi.Cluster{
		Server:                   p.Server,
		CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.CA}),
		TLSServerName:            p.TLSServerName,
	}
	kc.AuthInfos[user] = &clientcmdapi.AuthInfo{TokenFile: tokenFile}
	kc.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: user, Namespace: p.Namespace}
	kc.CurrentContext = name
	raw, err := clientcmd.Write(*kc)
	if err != nil {
		return nil, fmt.Errorf("render the agent's kubeconfig: %w", err)
	}
	return raw, nil
}

func metalAgentClient(kubeconfig string) (client.Client, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", kubeconfig, err)
	}
	cfg.Timeout = metalJoinRequestTimeout
	scheme, err := metalScheme()
	if err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	return c, nil
}

// metalJoinSets are the agent flags join writes from the join string and what
// it found on the host. An empty llamaServer is one join did not find, and
// does not write.
func metalJoinSets(paths metalAgentPaths, p metaljoin.Payload, llamaServer string) map[string]agentArg {
	sets := map[string]agentArg{}
	for _, a := range []agentArg{
		{name: "kubeconfig", value: paths.Kubeconfig, hasValue: true},
		{name: "namespace", value: p.Namespace, hasValue: true},
		{name: "metal-node", value: p.Mac, hasValue: true},
		{name: "renew-service-account-token"},
		{name: "llama-server", value: llamaServer, hasValue: true},
	} {
		if a.name == "llama-server" && llamaServer == "" {
			continue
		}
		sets[a.name] = a
	}
	return sets
}

// planJoinAgentArgs is the agent's command line beyond what join sets: what
// the previous join's file carries, at path in format f, with the flags given
// now over it, printing what it keeps, replaces and drops. join keeps a file it
// did not write as backup, on a noun. defaults are agent flags join writes
// unless one is given or kept: a previous one equal to its default is join's
// own, not kept.
func planJoinAgentArgs(f agentServiceFile, file agentServiceState, path, backup, noun string,
	sets map[string]agentArg, defaults []agentArg, given []metalJoinExtra, log io.Writer) (metalJoinArgPlan, error) {
	previous, err := previousJoinAgentArgs(path, file, f)
	if err != nil {
		return metalJoinArgPlan{}, err
	}
	if file.exists && !file.joined {
		_, _ = fmt.Fprintf(log, "join does not keep the arguments of the %s it replaces (it keeps the file "+
			"as %s); pass the ones this %s needs with --host-ip, --allowlist or --agent-arg\n", f.what, backup, noun)
	}
	previous = slices.DeleteFunc(previous, func(a agentArg) bool { return slices.Contains(defaults, a) })
	plan := planMetalAgentArgs(previous, given, sets)
	for _, n := range plan.notes {
		_, _ = fmt.Fprintln(log, n)
	}
	var own []agentArg
	for _, d := range defaults {
		if !slices.ContainsFunc(plan.extras, func(a agentArg) bool { return a.name == d.name }) {
			own = append(own, d)
		}
	}
	plan.extras = append(own, plan.extras...)
	return plan, nil
}

// metalAgentArgs is the agent's command line in the LaunchAgent or systemd
// unit: the flags join sets, then plan's. An empty llamaServer leaves
// --llama-server out.
func metalAgentArgs(agentBin string, paths metalAgentPaths, p metaljoin.Payload, llamaServer string,
	plan metalJoinArgPlan) []string {
	args := make([]string, 0, 12+len(plan.extras))
	args = append(args, agentBin,
		"--kubeconfig", paths.Kubeconfig,
		"--namespace", p.Namespace,
		"--metal-node", p.Mac,
		"--renew-service-account-token",
		"--log-level", plan.logLevel,
	)
	if llamaServer != "" {
		args = append(args, "--llama-server", llamaServer)
	}
	for _, a := range plan.extras {
		args = append(args, a.String())
	}
	return args
}

// metalJoinPlistMarker marks a LaunchAgent plist join wrote. join and leave
// replace or remove only a plist that carries it: one installed another way
// (make install-metal-agent, a playbook) runs the agent with the Mac's own
// arguments, such as its model store and allowlist.
const metalJoinPlistMarker = "<!-- Written by llmkube metal join; llmkube metal leave removes it. -->"

// readMetalAgentPlist reports whether the LaunchAgent plist exists and
// whether join wrote it.
func readMetalAgentPlist(path string) (exists, joined bool, err error) {
	plist, err := readAgentService(path, metalJoinPlistMarker)
	return plist.exists, plist.joined, err
}

func isJoinPlist(raw []byte) bool { return bytes.Contains(raw, []byte(metalJoinPlistMarker)) }

// checkMetalAgentPlist refuses, before join changes anything, to write through
// a broken or unwritable symlink or to replace a LaunchAgent join did not
// write, unless force.
func checkMetalAgentPlist(paths metalAgentPaths, force bool) error {
	if err := checkServiceWriteTarget(paths.Plist); err != nil {
		return err
	}
	exists, joined, err := readMetalAgentPlist(paths.Plist)
	if err != nil || !exists || joined || force {
		return err
	}
	return fmt.Errorf("%s runs a Metal agent that llmkube metal join did not install "+
		"(make install-metal-agent or a playbook), with this Mac's own arguments; join would replace it. "+
		"Pass --force to replace it (join keeps it as %s), or join another Mac", paths.Plist, paths.PlistBackup)
}

// installMetalAgent writes the LaunchAgent plist and (re)starts it. A plist
// join did not write is kept as paths.PlistBackup; an earlier join's is not,
// so a backup is never overwritten by join's own. It returns when the old
// agent had been booted out: the new agent's status is newer than that.
func installMetalAgent(ctx context.Context, host metalHost, paths metalAgentPaths, args []string,
	log io.Writer) (time.Time, error) {
	svc := macAgentService{supervisor: metalAgentServiceLaunchd, paths: paths, domain: "gui/" + strconv.Itoa(host.uid),
		job: host.agentJob(), file: launchAgentFile, home: host.home}
	return installLaunchdAgent(ctx, host, svc, args, log)
}

// installLaunchdAgent is installMetalAgent for svc's LaunchAgent, or for a
// system svc, its LaunchDaemon, which runs as svc.serviceUser.
func installLaunchdAgent(ctx context.Context, host metalHost, svc macAgentService, args []string,
	log io.Writer) (time.Time, error) {
	paths, what := svc.paths, svc.file.what
	if !svc.system {
		if err := os.MkdirAll(paths.LogDir, 0o700); err != nil {
			return time.Time{}, fmt.Errorf("create %s: %w", paths.LogDir, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(paths.Plist), 0o755); err != nil {
		return time.Time{}, fmt.Errorf("create %s: %w", filepath.Dir(paths.Plist), err)
	}
	if old, err := os.ReadFile(paths.Plist); err == nil && !isJoinPlist(old) {
		if err := os.MkdirAll(filepath.Dir(paths.PlistBackup), 0o700); err != nil {
			return time.Time{}, fmt.Errorf("create %s: %w", filepath.Dir(paths.PlistBackup), err)
		}
		if err := writeFileAtomic(paths.PlistBackup, old, 0o600); err != nil {
			return time.Time{}, fmt.Errorf("keep the previous %s as %s: %w", what, paths.PlistBackup, err)
		}
		_, _ = fmt.Fprintf(log, "kept the previous %s as %s\n", what, paths.PlistBackup)
	}
	userName := ""
	if svc.system {
		userName = svc.serviceUser
	}
	plist, err := renderMetalAgentPlist(args, svc.home, paths.Log, userName)
	if err != nil {
		return time.Time{}, err
	}
	writeTarget, viaSymlink, err := resolveServiceWriteTarget(paths.Plist)
	if err != nil {
		return time.Time{}, err
	}
	if err := writeFileAtomic(writeTarget, plist, 0o644); err != nil {
		return time.Time{}, fmt.Errorf("write %s: %w", writeTarget, err)
	}
	// Not loaded yet is the usual case for bootout; anything else surfaces
	// when bootstrap fails.
	_, _ = host.launchctl(ctx, "bootout", svc.job)
	_ = waitMetalAgentUnloaded(ctx, host, svc.job)
	// Truncated to the Lease's renewTime precision, so a renewal in the
	// same microsecond still counts as the new agent's.
	started := time.Now().Truncate(time.Microsecond)
	if _, err := host.launchctl(ctx, "bootstrap", svc.domain, paths.Plist); err != nil {
		sudo := ""
		if svc.system {
			sudo = "sudo "
		}
		return time.Time{}, fmt.Errorf("start the agent: %w; the join string is used up but the agent's "+
			"credentials are in place, so once that is fixed start it with: %slaunchctl bootstrap %s %q",
			err, sudo, svc.domain, paths.Plist)
	}
	if viaSymlink {
		_, _ = fmt.Fprintf(log, "started the %s %s (%s -> %s)\n", metalAgentLabel, what, paths.Plist, writeTarget)
	} else {
		_, _ = fmt.Fprintf(log, "started the %s %s (%s)\n", metalAgentLabel, what, paths.Plist)
	}
	return started, nil
}

// metalAgentUnloadTimeout bounds the wait for launchd to finish unloading the
// previous agent. launchd's default ExitTimeOut is 20 s before it kills the
// process.
var metalAgentUnloadTimeout = 30 * time.Second

const metalAgentUnloadPoll = 100 * time.Millisecond

// waitMetalAgentUnloaded waits until launchd no longer knows service, and
// reports whether it got there. bootout returns while a running agent is still
// stopping, and a bootstrap then fails with "Bootstrap failed: 5: Input/output
// error". Past the timeout it returns false; join bootstraps anyway, and the
// bootstrap error says how to start the agent.
func waitMetalAgentUnloaded(ctx context.Context, host metalHost, service string) bool {
	deadline := time.Now().Add(metalAgentUnloadTimeout)
	for {
		if _, err := host.launchctl(ctx, "print", service); err != nil {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(metalAgentUnloadPoll):
		}
	}
}

// renderMetalAgentPlist renders the LaunchAgent, matching
// deployment/macos/com.llmkube.metal-agent.plist apart from the arguments.
// With a userName it renders a LaunchDaemon that runs as that account, with
// home as its HOME. Every value is XML-escaped: paths under a home directory
// can hold any character.
func renderMetalAgentPlist(args []string, home, logFile, userName string) ([]byte, error) {
	esc := func(s string) (string, error) {
		var b bytes.Buffer
		if err := xml.EscapeText(&b, []byte(s)); err != nil {
			return "", err
		}
		return b.String(), nil
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
` + metalJoinPlistMarker + `
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>` + metalAgentLabel + `</string>
    <key>ProgramArguments</key>
    <array>
`)
	for _, a := range args {
		v, err := esc(a)
		if err != nil {
			return nil, err
		}
		b.WriteString("        <string>" + v + "</string>\n")
	}
	logEsc, err := esc(logFile)
	if err != nil {
		return nil, err
	}
	homeEsc, err := esc(home)
	if err != nil {
		return nil, err
	}
	userNameEntry, homeEntry := "", ""
	if userName != "" {
		userNameEsc, err := esc(userName)
		if err != nil {
			return nil, err
		}
		userNameEntry = `
    <key>UserName</key>
    <string>` + userNameEsc + `</string>`
		homeEntry = `
        <key>HOME</key>
        <string>` + homeEsc + `</string>`
	}
	b.WriteString(`    </array>` + userNameEntry + `
    <key>AssociatedBundleIdentifiers</key>
    <string>dev.llmkube.metal-agent</string>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <dict>
        <key>SuccessfulExit</key>
        <false/>
    </dict>
    <key>StandardOutPath</key>
    <string>` + logEsc + `</string>
    <key>StandardErrorPath</key>
    <string>` + logEsc + `</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
        <key>GGML_METAL_ENABLE</key>
        <string>1</string>` + homeEntry + `
    </dict>
    <key>WorkingDirectory</key>
    <string>` + homeEsc + `</string>
    <key>ThrottleInterval</key>
    <integer>30</integer>
    <key>Nice</key>
    <integer>-5</integer>
</dict>
</plist>
`)
	return []byte(b.String()), nil
}

// waitMetalNodeReachable polls the host's MetalNode and its Lease until they
// show the agent join started connected and verified Reachable, printing
// each change. Status left from an earlier agent does not count: on a
// re-join it stays True for minutes after that agent is gone.
func waitMetalNodeReachable(ctx context.Context, c client.Client, namespace, name string, started time.Time,
	timeout, interval time.Duration, noun string, log io.Writer) (*inferencev1alpha1.MetalNode, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, _ = fmt.Fprintf(log, "waiting up to %s for the cluster to verify it can reach this %s\n", timeout, noun)
	last := ""
	for {
		mn := &inferencev1alpha1.MetalNode{}
		err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, mn)
		if err == nil {
			lease := &coordinationv1.Lease{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mn.Spec.LeaseName}, lease); err != nil {
				lease = nil
			}
			done, why := metalJoinVerified(mn, lease, started)
			state := metalNodeState(mn)
			if why != "" {
				state += "; " + why
			}
			if state != last {
				_, _ = fmt.Fprintf(log, "  %s\n", state)
				last = state
			}
			if done {
				return mn, nil
			}
		} else if ctx.Err() == nil {
			_, _ = fmt.Fprintf(log, "  get MetalNode: %v\n", err)
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("MetalNode %s/%s was not Reachable within %s (last: %s)", namespace, name, timeout, last)
			}
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// metalJoinVerified reports whether mn and its Lease show the agent started
// at started connected and verified Reachable, and if not, what it still
// waits for (empty while the conditions themselves say it). The agent stamps
// the Lease's renewTime with this host's clock, the clock started comes from;
// the controller copies the Lease report's ingress key and port into status.
func metalJoinVerified(mn *inferencev1alpha1.MetalNode, lease *coordinationv1.Lease,
	started time.Time) (bool, string) {
	gen := mn.Generation
	if mn.Status.ObservedGeneration != gen {
		return false, fmt.Sprintf("waiting for the controller to observe generation %d", gen)
	}
	if lease == nil || lease.Spec.RenewTime == nil || lease.Spec.RenewTime.Time.Before(started) {
		return false, "waiting for the agent this join started to renew its Lease"
	}
	current := func(condType string) bool {
		c := meta.FindStatusCondition(mn.Status.Conditions, condType)
		return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == gen
	}
	if !current(inferencev1alpha1.MetalNodeConditionAgentConnected) ||
		!current(inferencev1alpha1.MetalNodeConditionReachable) {
		return false, ""
	}
	report, err := metalnode.Decode(lease.Annotations[metalnode.ReportAnnotation])
	if err != nil {
		return false, "the agent's report on its Lease is invalid"
	}
	st := mn.Status
	if st.HostIP == "" || st.IngressSPKI != report.IngressSPKI || st.IngressPort != report.IngressPort {
		return false, "Reachable is for an earlier report; waiting for the new agent's ingress to be verified"
	}
	if st.HostIP == mn.Spec.HostIP {
		return true, ""
	}
	for _, cand := range report.Candidates {
		if cand.Address == st.HostIP {
			return true, ""
		}
	}
	return false, "Reachable names an address the agent no longer offers"
}

func metalNodeState(mn *inferencev1alpha1.MetalNode) string {
	part := func(condType string) string {
		c := meta.FindStatusCondition(mn.Status.Conditions, condType)
		if c == nil {
			return condType + " not reported yet"
		}
		return fmt.Sprintf("%s=%s (%s): %s", condType, c.Status, c.Reason, c.Message)
	}
	return part(inferencev1alpha1.MetalNodeConditionAgentConnected) + "; " +
		part(inferencev1alpha1.MetalNodeConditionReachable)
}

func newMetalLeaveCommand() *cobra.Command {
	var system bool
	cmd := &cobra.Command{
		Use:   "leave",
		Short: "Stop the Metal agent on this host and remove what join set up",
		Long: `Stop the com.llmkube.metal-agent LaunchAgent and remove its plist and the
agent's kubeconfig and token that 'llmkube metal join' wrote. Engines outlive
the agent, so once it has exited, leave runs the agent's stop-engines to stop
the engines it started and withdraw their endpoints. If that fails, nothing is
removed; run leave again. The agent's ingress identity and model store stay. A
LaunchAgent join did not write (make install-metal-agent, a playbook) is left
running, and its engines with it.

This only cleans up the host: the agent's token stays valid until it expires.
To revoke it and delete the host's objects in the cluster, an admin runs
'llmkube metal remove <name> -n <namespace>'.

On a Linux host, leave stops and disables the llmkube-metal-agent.service
systemd user unit join installed, removes it, and reloads systemd --user. It
finds the kubeconfig, token and state directory on the agent's command line;
without --state-dir there, it takes the running agent's, else the default
under the XDG_DATA_HOME the unit sets, and says so. A unit join did not write
is left running, with the kubeconfig and token in the default state
directory, which that agent may use. While this user's systemd instance does
not answer, leave removes nothing.

After a --service brew join, leave stops the formula's service with brew
services stop, stops the engines and removes the config file join wrote.
After a --system join, run 'sudo llmkube metal leave --system': it stops the
LaunchDaemon or the formula's system service, runs stop-engines as the
agent's account, and keeps the account and /var/db/llmkube (the agent's
ingress identity and models).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMetalLeave(cmd, system)
		},
	}
	cmd.Flags().BoolVar(&system, "system", false,
		"Remove the agent a --system join installed (run with sudo)")
	return cmd
}

func runMetalLeave(cmd *cobra.Command, system bool) error {
	host, err := newMetalHost()
	if err != nil {
		return err
	}
	if host.goos != "darwin" && host.goos != goosLinux {
		return fmt.Errorf("llmkube metal leave runs on the Mac or a Linux host, not on %s", host.goos)
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	switch {
	case system && host.goos != "darwin":
		return errors.New("--system is for a Mac's --system join")
	case system && host.uid != 0:
		return errors.New("leave --system removes a system service, which needs root: run it with sudo")
	case system:
		return runMacSystemLeave(ctx, host, cmd.OutOrStdout(), cmd.ErrOrStderr())
	case host.uid == 0:
		// leave runs the agent binary its LaunchAgent or unit names, a path
		// the user can write; as root that would run it with root's
		// privileges.
		hint := ""
		if host.goos == "darwin" {
			hint = " (for a --system join, sudo llmkube metal leave --system)"
		}
		return errors.New("run llmkube metal leave as the user the agent runs as, not as root or with sudo" + hint)
	}
	if host.goos == goosLinux {
		return runSystemdLeave(ctx, host, cmd.OutOrStdout(), cmd.ErrOrStderr())
	}
	out := cmd.OutOrStdout()
	paths := newMetalAgentPaths(host.home)
	// Read which host this was before the kubeconfig goes, for the hint.
	node, namespace := metalLeaveTarget(paths.Kubeconfig)
	exists, joined, err := readMetalAgentPlist(paths.Plist)
	if err != nil {
		return err
	}
	if !exists {
		brewJoined, err := readBrewJoinedConfig(ctx, host)
		if err != nil {
			return err
		}
		if brewJoined != nil {
			if metaljoin.FlagValue(brewJoined.args, "kubeconfig", "") != paths.Kubeconfig {
				return fmt.Errorf("%s holds the flags of an agent a --system join started; leave it with: "+
					"sudo llmkube metal leave --system", brewJoined.service.config)
			}
			removed, err := leaveBrewAgent(ctx, host, brewJoined, "gui/"+strconv.Itoa(host.uid), paths, out,
				cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			reportMetalLeave(out, host.noun(), removed, node, namespace)
			return nil
		}
	}
	files := []string{paths.Kubeconfig, paths.Token}
	domain := "gui/" + strconv.Itoa(host.uid)
	switch {
	case joined:
		service := domain + "/" + metalAgentLabel
		if _, err := host.launchctl(ctx, "bootout", service); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "the agent was not running (%v)\n", err)
		}
		if err := stopMetalEngines(ctx, host, paths, service, out, cmd.ErrOrStderr()); err != nil {
			return err
		}
		files = append([]string{paths.Plist}, files...)
	case exists:
		_, _ = fmt.Fprintf(out, "left %s running: llmkube metal join did not install it\n", paths.Plist)
	}
	removed, err := removeMetalJoinFiles(files, out)
	if err != nil {
		return err
	}
	if !reportMetalLeave(out, host.noun(), removed, node, namespace) {
		return nil
	}
	if _, err := os.Stat(paths.PlistBackup); joined && err == nil {
		_, _ = fmt.Fprintf(out, "join had replaced a LaunchAgent; to start it again: cp %q %q && launchctl bootstrap %s %q\n",
			paths.PlistBackup, paths.Plist, domain, paths.Plist)
	}
	return nil
}

// metalLeaveTarget reads the Metal node and namespace from the agent's
// kubeconfig, for leave's hint, with placeholders when it cannot.
func metalLeaveTarget(kubeconfig string) (node, namespace string) {
	node, namespace = "<name>", "<namespace>"
	if kc, err := clientcmd.LoadFromFile(kubeconfig); err == nil {
		if ctxCfg := kc.Contexts[kc.CurrentContext]; ctxCfg != nil {
			namespace = ctxCfg.Namespace
			if m, ok := strings.CutPrefix(ctxCfg.AuthInfo, "llmkube-metal-"); ok {
				node = m
			}
		}
	}
	return node, namespace
}

// reportMetalLeave says what leave did on this noun, and reports whether
// there was anything to remove.
func reportMetalLeave(out io.Writer, noun string, removed int, node, namespace string) bool {
	if removed == 0 {
		_, _ = fmt.Fprintf(out, "nothing to remove: this %s has not joined\n", noun)
		return false
	}
	_, _ = fmt.Fprintf(out, "left the cluster on this %s; to revoke its token and delete its objects, "+
		"an admin runs: llmkube metal remove %s -n %s\n", noun, node, namespace)
	return true
}

// removeMetalJoinFiles removes files, printing each, and counts the ones
// that were there.
func removeMetalJoinFiles(files []string, out io.Writer) (int, error) {
	removed := 0
	for _, f := range files {
		err := os.Remove(f)
		switch {
		case err == nil:
			removed++
			_, _ = fmt.Fprintf(out, "removed %s\n", f)
		case !errors.Is(err, os.ErrNotExist):
			return removed, fmt.Errorf("remove %s: %w", f, err)
		}
	}
	return removed, nil
}

// stopMetalEngines runs the joined agent's stop-engines: its engines outlive
// it (#2079), so leaving would otherwise keep every model loaded and its
// endpoints registered. It waits for the agent to exit first, since a running
// agent can start an engine after stop-engines has read the records, and runs
// before the kubeconfig goes, which stop-engines withdraws endpoints with.
// Nothing is removed when it fails, so leave can be run again.
func stopMetalEngines(ctx context.Context, host metalHost, paths metalAgentPaths, service string,
	out, errOut io.Writer) error {
	if !waitMetalAgentUnloaded(ctx, host, service) {
		return fmt.Errorf("the agent is still running %s after launchctl bootout, so its engines were not stopped "+
			"and nothing was removed; run llmkube metal leave again once launchctl print %s no longer finds it",
			metalAgentUnloadTimeout, service)
	}
	raw, err := os.ReadFile(paths.Plist)
	if err != nil {
		return fmt.Errorf("read %s: %w", paths.Plist, err)
	}
	args, err := metalAgentPlistArgs(raw)
	if err == nil && len(args) == 0 {
		err = errors.New("ProgramArguments is empty")
	}
	if err != nil {
		return fmt.Errorf("read the agent's command line from %s: %w", paths.Plist, err)
	}
	return runAgentStopEngines(ctx, host, paths, args, out, errOut)
}

// runAgentStopEngines runs stop-engines with the binary and arguments of the
// agent's command line args, when that binary has it.
func runAgentStopEngines(ctx context.Context, host metalHost, paths metalAgentPaths, args []string,
	out, errOut io.Writer) error {
	bin := args[0]
	supported, err := agentHasStopEngines(bin)
	switch {
	case errors.Is(err, os.ErrNotExist):
		_, _ = fmt.Fprintf(errOut, "WARNING: the agent binary %s is gone, so the engines it started were not stopped; "+
			"check for engines still running (their records are under %s)\n", bin, filepath.Join(paths.Dir, "engines"))
		return nil
	case err != nil:
		return fmt.Errorf("read the agent binary %s: %w", bin, err)
	case !supported:
		// It would read stop-engines as a stray argument and start as an
		// agent. An agent that old stops its engines when it exits.
		_, _ = fmt.Fprintf(out, "%s has no stop-engines; an agent that old stops its engines when it exits\n", bin)
		return nil
	}
	stopArgs := metaljoin.StopEnginesArgs(args[1:], paths.Kubeconfig)
	_, _ = fmt.Fprintf(out, "stopping the engines the agent started: %s %s\n", bin, strings.Join(stopArgs, " "))
	if err := host.runAgent(ctx, bin, stopArgs, out, errOut); err != nil {
		return fmt.Errorf("%s stop-engines: %w; an engine may still be running, so nothing was removed. "+
			"Check its output above, then run llmkube metal leave again", bin, err)
	}
	return nil
}

// agentHasStopEngines reports whether the agent binary at path has the
// stop-engines subcommand, without running it: an agent from before it parses
// the word as a stray argument and starts serving.
func agentHasStopEngines(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return bytes.Contains(raw, []byte(metaljoin.StopEnginesCommand)), nil
}

// metalAgentPlistArgs returns the ProgramArguments of a LaunchAgent plist.
func metalAgentPlistArgs(raw []byte) ([]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var (
		key, text      string
		inArgs, inText bool
		args           []string
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("no ProgramArguments")
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			inText, text = true, ""
			if t.Name.Local == "array" && key == "ProgramArguments" {
				inArgs = true
			}
		case xml.CharData:
			if inText {
				text += string(t)
			}
		case xml.EndElement:
			inText = false
			switch {
			case t.Name.Local == "key":
				key = text
			case inArgs && t.Name.Local == "string":
				args = append(args, text)
			case inArgs && t.Name.Local == "array":
				return args, nil
			}
		}
	}
}

// resolveServiceWriteTarget returns the path join should write a LaunchAgent
// plist or systemd unit to. When path is a symlink to a regular file (for
// example a file managed in a dotfiles repository, #2698), it follows the
// symlink chain so writeFileAtomic writes atomically in the target's directory
// and preserves the symlink itself.
//
// Credential and backup writes call writeFileAtomic directly and never follow
// symlinks.
func resolveServiceWriteTarget(path string) (target string, viaSymlink bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.Mode().IsRegular() {
			return "", false, fmt.Errorf("%s is not a regular file", path)
		}
		return path, false, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if dest, readErr := os.Readlink(path); readErr == nil {
				return "", false, fmt.Errorf(
					"%s is a dangling symlink pointing to %s; create the target file or remove the symlink",
					path, dest,
				)
			}
			return "", false, fmt.Errorf("%s is a dangling symlink; create the target file or remove the symlink", path)
		}
		return "", false, fmt.Errorf("resolve symlink %s: %w", path, err)
	}
	targetInfo, err := os.Stat(resolved)
	if err != nil {
		return "", false, fmt.Errorf("stat symlink target %s (from %s): %w", resolved, path, err)
	}
	if !targetInfo.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s is a symlink to %s, which is not a regular file", path, resolved)
	}
	return resolved, true, nil
}

// checkServiceWriteTarget validates during preflight (before the single-use
// join string is consumed) that path can be written, and when path is a
// symlink, that its target directory is writable for an atomic replacement.
func checkServiceWriteTarget(path string) error {
	target, viaSymlink, err := resolveServiceWriteTarget(path)
	if err != nil || !viaSymlink {
		return err
	}
	probe, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".probe-*")
	if err != nil {
		return fmt.Errorf(
			"%s points to %s, whose directory is not writable (%w); make it writable or replace the symlink",
			path, target, err,
		)
	}
	name := probe.Name()
	defer func() {
		_ = probe.Close()
		_ = os.Remove(name)
	}()
	if err := probe.Close(); err != nil {
		return fmt.Errorf("close write-check probe %s: %w", name, err)
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove write-check probe %s: %w", name, err)
	}
	return nil
}

// writeFileAtomic replaces path with data through a temporary file in the
// same directory: the agent re-reads its token and launchd its plist, and
// neither may see a partial write.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
