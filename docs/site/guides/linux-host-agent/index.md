---
title: Linux Host Agent (experimental)
description: Run the metal-agent on a Linux arm64 or amd64 host, joined with llmkube metal join as a systemd user unit or by hand, serving models through a daemon engine such as Ollama, or an accelerator's own Ollama-compatible daemon.
---

# Linux Host Agent (experimental)

The [Metal agent](/docs/guides/macos-metal) also starts on Linux, on arm64 and
amd64. It joins the cluster the same way a Mac does (a `MetalNode`, a Lease
heartbeat, the dial-back check and the in-cluster relay), and serves models
through an engine on the host.

Models served by a Linux host use `hardware.accelerator: metal`, like a Mac's:
`metal` is what sends a service to a host agent instead of in-cluster pods. On
Linux the agent logs `Metal not available; Linux host support is
experimental` at startup, then whether it found an accelerator's device node
(see [Accelerators](#accelerators)). Any other host without Metal still exits.

This page covers any Linux host. What serving on an accelerator takes is on
the accelerator's own page; see [Accelerators](#accelerators).

Tracking issue: [#2481](https://github.com/defilantech/LLMKube/issues/2481).

## What has been tested

| | Status |
|---|---|
| linux/arm64 agent, `runtime: ollama` with stock Ollama on CPU | Tested in kind: an agent container next to stock Ollama, joined by hand, reached `Reachable=True` and served chat completions through the relay |
| An accelerator (Hailo-10H) | See [what has been tested on a Hailo-10H](/docs/guides/linux-host-agent/hailo#what-has-been-tested) |
| linux/amd64 | Builds. Untested on hardware |
| Release artifacts | `LLMKube-metal-agent_<version>_linux_arm64.tar.gz` and `_linux_amd64.tar.gz` on the GitHub release, static (`CGO_ENABLED=0`), listed in the release's `checksums.txt`. No Homebrew cask or distro package. The released binary is untested on hardware |
| llama.cpp (`llama-server`) on Linux | Untested. The agent's llama.cpp defaults (flash attention, mlock) are tuned for Apple Silicon |
| `llmkube metal join` | End to end on the arm64 host of the [Hailo-10H tests](/docs/guides/linux-host-agent/hailo#what-has-been-tested): joined as a systemd user unit with lingering on, came back by itself after a power cut (`Reachable=True` 30-40 s after boot), and `metal leave` removed the unit, kubeconfig and token. Go tests cover join and leave with a fake `systemctl`, and CI installs, starts and removes the unit against a real `systemctl --user`. See [Join the host](#join-the-host) |
| `MetalNode` hardware | Reported: the chip (the device-tree model, or the CPU name from `/proc/cpuinfo`) and the memory, capped by the agent's cgroup v2 limit. GPU cores and the Metal version stay empty |
| `llmkube deploy` for a Linux host | Untested. Write the Model and InferenceService by hand |

## Get the agent

A GitHub release that ships Linux archives carries
`LLMKube-metal-agent_<version>_linux_arm64.tar.gz` and
`LLMKube-metal-agent_<version>_linux_amd64.tar.gz`, with their SHA-256 in
the release's `checksums.txt`. On the host, for its architecture (`arm64` or
`amd64`), with the version without its leading `v`:

```sh
VERSION=<version>
ARCH=arm64
BASE=https://github.com/defilantech/LLMKube/releases/download/v${VERSION}
curl -fLO "${BASE}/LLMKube-metal-agent_${VERSION}_linux_${ARCH}.tar.gz"
curl -fLO "${BASE}/checksums.txt"
sha256sum --ignore-missing -c checksums.txt
tar xzf "LLMKube-metal-agent_${VERSION}_linux_${ARCH}.tar.gz" llmkube-metal-agent
```

For a release without Linux archives, or an unreleased change, build the
agent from a checkout:

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -o llmkube-metal-agent ./cmd/metal-agent
```

Either way the binary is static and needs nothing else from the host. Put
it on the host's `PATH`, or next to `llmkube`.

[`llmkube metal join`](#join-the-host) also needs the `llmkube` CLI on the
host. It is in the same release, as `LLMKube_<version>_linux_<arch>.tar.gz`,
with its SHA-256 in the same `checksums.txt`:

```sh
curl -fLO "${BASE}/LLMKube_${VERSION}_linux_${ARCH}.tar.gz"
sha256sum --ignore-missing -c checksums.txt
tar xzf "LLMKube_${VERSION}_linux_${ARCH}.tar.gz" llmkube
```

## Keep hosts apart

Every agent watches one namespace (`--namespace`) and considers every `metal`
service in it, so keep a Linux host's services apart from other hosts':

- **Use a namespace of its own (recommended).** Create the host's identity in
  that namespace (`llmkube metal token create edge-1 -n edge`) and put its
  Models and InferenceServices there. No other agent sees them.
- **Or allowlist every agent in a shared namespace**, Macs included, with
  `--inference-service-allowlist` (comma-separated InferenceService names).
  An allowlist only limits the agent it is set on. An agent without one
  claims the Linux host's services too: every agent registers the Ollama
  runtime, so another host running Ollama can quietly serve the registry's
  copy of the same tag, and one without it refuses the service and writes
  status over the Linux host's.

Making placement on a `MetalNode` explicit is proposed in
[#2481](https://github.com/defilantech/LLMKube/issues/2481).

## Join the host

Where you have cluster access, create the namespace and the host's identity,
as for a Mac. This creates its ServiceAccount (`llmkube-metal-<name>`), RBAC,
Lease and `MetalNode`, plus a join Secret:

```sh
kubectl create namespace edge
llmkube metal token create edge-1 -n edge
```

`token create` prints a `llmkube metal join <join-string>` line. Run it on the
host, as the user the agent runs as (not root), with `llmkube` and
`llmkube-metal-agent` on `PATH` or next to each other. Add the agent flags the
host's engine needs; for Ollama:

```sh
llmkube metal join <join-string> \
  --agent-arg runtime=ollama
```

As on a Mac, join trusts only the CA in the join string and prints its pin to
compare. It mints the agent's own token, writes it and a kubeconfig (both
0600) under `$XDG_DATA_HOME/llmkube/metal-agent` (`~/.local/share/...` when
`XDG_DATA_HOME` is unset), deletes the join Secret, and waits up to `--wait`
(3 minutes) for the `MetalNode` to report `Reachable=True`. That directory,
created 0700 and owned by the joining user, is also the agent's state
directory: join passes it as `--state-dir` unless you give another, and the
agent writes the renewed token next to the old one there. A re-join keeps the
directory the unit already names, whatever the shell's `XDG_DATA_HOME`.

Instead of a LaunchAgent, join installs the agent as the
`llmkube-metal-agent.service` systemd user unit and starts it with
`systemctl --user daemon-reload` and `systemctl --user enable --now`. The
unit goes where the user's systemd instance loads it from: its own
`$XDG_CONFIG_HOME/systemd/user`, normally `~/.config/systemd/user`, which
join checks against the instance's `UnitPath`. The shell's `XDG_CONFIG_HOME`
does not count, since systemd does not read it. The unit sets
`XDG_DATA_HOME` to the data home join wrote the credentials under, so the
agent's default model store is there whatever the instance's environment
says; a drop-in can set another. Its log is in the user journal:

```sh
journalctl --user -u llmkube-metal-agent.service -f
```

Before it spends the join string, join refuses to run as root, checks that
this user's systemd instance answers, and checks that the agent's ports are
free, as on a Mac. A port held by the
agent join replaces passes: join tells it by the unit's main pid, from lsof
or, without lsof, from `/proc`. Any failure before
join deletes the join Secret, such as an API server name the host cannot
resolve, leaves the join string usable: fix the cause and run join again.

The join string carries the API server address `token create` read from
your kubeconfig; `llmkube metal token create --server <url>` sets another.
The host must resolve it without mDNS: use a DNS name, an IP address or a
name in the host's `/etc/hosts`, not a `.local` name (see
[Join the host by hand](#join-the-host-by-hand) for why, and for hosts whose
`/etc/hosts` cloud-init rewrites at boot).

A user's systemd instance runs only while that user has a login session,
unless lingering is on. Without it the agent stops at logout and does not
start at boot. join prints a hint when lingering is off, or when it cannot
tell, and never turns it on itself. On a dedicated host, an admin runs:

```sh
sudo loginctl enable-linger <user>
```

join and leave reach the user's instance through `XDG_RUNTIME_DIR`. An SSH
login sets it to `/run/user/<uid>`; a shell from `sudo -u <user>` does not,
`sudo -E` keeps the caller's, and lingering does not set it either. There,
export it first; the instance must be running, which lingering ensures:

```sh
export XDG_RUNTIME_DIR=/run/user/$(id -u)
```

join refuses a missing `llama-server` only for the llama.cpp runtime (the
agent's default) or an explicit `--llama-server`, as on a Mac. For
`--agent-arg runtime=ollama` it goes on without one and leaves
`--llama-server` out of the unit. It looks in the agent's search paths
(`/opt/homebrew/bin`, `/usr/local/bin`, `/usr/bin`) and on `PATH`;
`--llama-server` names one elsewhere.

join also refuses, before it spends the join string, a macOS-only engine the
agent would refuse at startup on Linux (see [Engines](#engines)):
`--agent-arg runtime=` `mlx-server`, `omlx`, `vllm-swift` or `tensorfold`, or
one of their binary flags, such as `--agent-arg mlx-server-bin=...`.

Running join again replaces the unit and keeps the agent arguments it does not
set itself. When the unit path is a symlink to a regular file (for example in a
dotfiles repository), join writes atomically to the symlink's target and keeps
the link intact. join refuses to replace a `llmkube-metal-agent.service` it did not
write unless `--force`, which keeps a copy under the state directory. join
reloads systemd and reads the files `systemctl --user show
llmkube-metal-agent.service` lists in `FragmentPath` and `DropInPaths`, as
`systemctl --user cat` does, so a drop-in counts even without a
`daemon-reload`. It refuses while a drop-in sets `ExecStart`, since systemd
would run that command line instead of join's, and while a unit file of the
same name sits in a directory systemd searches first.

`llmkube metal leave` reads the agent's command line from the unit and its
drop-ins, as join does, and takes the kubeconfig, token and state directory
from it, so it does not depend on the shell's `XDG_DATA_HOME`. When a drop-in's
`ExecStart` names no `--state-dir`, leave takes the running agent's from its
environment; if the agent is not running, it takes the default under the
`XDG_DATA_HOME` the unit sets (join pins one) and says which directory it
used, and it refuses when the unit sets none. It then stops and disables the
unit, runs the agent's `stop-engines` with that state directory, removes the
unit, kubeconfig and token, and reloads systemd. If the agent is still
running after the disable, or `stop-engines` fails, leave says so and leaves
the engines, the unit, the kubeconfig and the token in place; run it again.
While the user's systemd instance does not answer, leave removes nothing.

A `llmkube-metal-agent.service` that join did not write is left running, and
leave also leaves the kubeconfig and token in the default state directory,
which that agent may use, and lists them.

The unit sets `KillMode=process`: stopping or restarting it stops the agent
but not the engines it started, which the next agent adopts, as on a Mac.

The agent renews its token at half its lifetime (`--token-lifetime`, 7 days
by default), which needs the API server. A host that is off for longer comes
back with an expired token, and the agent logs `the agent's token has expired
and cannot be renewed`. Join it again: run `llmkube metal token create` where
you have cluster access, then `llmkube metal join` on the host.

## Join the host by hand

On a host without a systemd user instance, such as a container, or under a
supervisor of your own, create the host's identity as above, mint its token
yourself and write its kubeconfig.

Where you have cluster access, create the namespace and the host's identity.
This creates its ServiceAccount (`llmkube-metal-<name>`), RBAC, Lease and
`MetalNode`, plus a join Secret:

```sh
kubectl create namespace edge
llmkube metal token create edge-1 -n edge
```

Ignore the `llmkube metal join` line it prints. Delete the unused join Secret,
which revokes that join string, and mint the agent's token directly:

```sh
kubectl -n edge delete secret llmkube-metal-edge-1-join
kubectl -n edge create token llmkube-metal-edge-1 \
  --duration=168h > token
chmod 600 token
```

Write a kubeconfig that reads that token file, with an API server address the
host can reach and the cluster's CA. `kubectl config view --raw --minify`
shows both for your current context; a kind cluster's `127.0.0.1` address is
not reachable from another host.

Name the API server by a DNS name, an IP address, or a name in the host's
`/etc/hosts`, not an mDNS `.local` name. The agent is a static
(`CGO_ENABLED=0`) build, as are the `llmkube` CLI's Linux builds, and Go's
own resolver reads `/etc/hosts` and asks DNS itself, using `nsswitch.conf`
only for the order of `files` and `dns`, with no mDNS. A `.local` name that
`getent hosts` resolves through
`mdns4_minimal` therefore fails with
`lookup <name>.local on <dns-server>:53: no such host`.

`getent -s files hosts <name>` shows whether `/etc/hosts` itself has the
name; plain `getent hosts` may answer through mDNS and hide a missing line.
Where cloud-init manages `/etc/hosts` (`grep -r manage_etc_hosts
/etc/cloud`), it rewrites the file from a template at every boot, so a line
added only to `/etc/hosts` is gone after the next reboot. Add it to the
template for the host's distribution as well
(`/etc/cloud/templates/hosts.<distro>.tmpl`), or give `token create --server`
an IP address or a DNS name (with `--tls-server-name` if the API server's
certificate does not name it). Raspberry Pi OS is such a host; see
[Raspberry Pi 5 with an AI HAT+ 2](/docs/guides/linux-host-agent/hailo#raspberry-pi-5-with-an-ai-hat-2).

```yaml
apiVersion: v1
kind: Config
clusters:
- name: llmkube
  cluster:
    server: https://<api-server>:6443
    certificate-authority-data: <base64 CA>
users:
- name: edge-1
  user:
    tokenFile: /path/to/token
contexts:
- name: edge-1
  context: {cluster: llmkube, user: edge-1, namespace: edge}
current-context: edge-1
```

Copy both files to the host into a directory the agent's user owns, readable
only by that user (0600), and start the agent as that user (not root) under
the supervisor of your choice, such as a systemd unit or a container. Renewal
writes the new token to a temporary file in the token's directory and renames
it over the old one, so the agent's user needs write access to that
directory: in a container, mount the directory, not the token file alone.

```sh
llmkube-metal-agent \
  --kubeconfig /path/to/kubeconfig \
  --namespace edge \
  --metal-node edge-1 \
  --renew-service-account-token \
  --runtime ollama
```

`--renew-service-account-token` keeps the token file current: the agent
renews at half the token's lifetime, which needs the API server. A host
switched off or off the network for longer than the token's lifetime (7 days
with `--duration=168h`) always comes back with an expired token, and one away
for more than half of it may (less if the API server caps token lifetimes).
The agent then logs `the agent's token has expired and cannot be renewed`,
saying to join the host again and, for a host joined by hand, giving the
`kubectl create token` command to run; mint a new token as above and write it
over the token file.

The model store and state directory default to
`$XDG_DATA_HOME/llmkube/models` and `$XDG_DATA_HOME/llmkube/metal-agent`
(`~/.local/share/llmkube/...` when `XDG_DATA_HOME` is unset); `--model-store`
and `--state-dir` override them. A model store under `/tmp` or `/var/tmp` is
refused.

The cluster reaches the agent on its ingress port (`--ingress-port`, 9443), so
open that port to the cluster in the host's firewall. The `MetalNode` lists
the host's LAN addresses first, then tailnet ones, for the dial-back to try.
With the API server on the tailnet, the host's tailnet addresses come first,
then the LAN ones. With the API server on loopback (a kind cluster on the
same host), Docker Desktop's `192.168.65.254` comes last, after them. Then
wait for the `MetalNode` to report `Reachable=True`:

```sh
kubectl get metalnode edge-1 -n edge
```

To remove the host, stop the agent, delete its kubeconfig and token, and run
`llmkube metal remove edge-1 -n edge` where you have cluster access.
`llmkube metal leave` leaves an agent it did not install running, and its
files in place.

## Engines

As on a Mac, `spec.runtime` picks an InferenceService's engine and the agent's
`--runtime` is the fallback. On Linux the agent serves only `llamacpp` and
`ollama` below: LLMKube's executors for `mlx-server`, `omlx`, `vllm-swift`,
and `tensorfold` serve Apple Silicon/MLX paths on macOS, so the agent refuses
to start off macOS when `--runtime` or their binary flag (`--mlx-server-bin`,
`--omlx-bin`, `--vllm-swift-bin`, `--tensorfold-bin`) selects one, and refuses
a service whose `spec.runtime` names one with `RuntimeNotAvailable`. To run
TensorFold on a Linux GPU node, use it in-cluster instead: `runtime:
tensorfold` on a Model whose accelerator is not `metal` runs as a pod (see
`config/samples/inferenceservice_tensorfold_spark.yaml`).

- **Ollama** (`runtime: ollama`): the agent talks to an Ollama-compatible
  daemon on `--ollama-port` (11434, Ollama's default) and does not start it.
  Run the daemon under its own supervisor, listening on `127.0.0.1`
  (`OLLAMA_HOST=127.0.0.1`): the agent warns when it also answers on the
  host's address, where it bypasses the ingress. An accelerator's
  Ollama-compatible daemon is served the same way (see
  [Accelerators](#accelerators)).
- **llama.cpp** (`runtime: llamacpp`, and the agent's default `--runtime
  llama-server`): the agent starts `llama-server`, found in `/opt/homebrew/bin`,
  `/usr/local/bin` or `/usr/bin`, or named with `--llama-server`. It is
  untested on Linux. Without llama-server the agent starts only when
  `--runtime` selects another engine, and refuses a service that selects
  llama.cpp with `RuntimeNotAvailable`.
- **MetalRuntimes** (`spec.runtime` naming a MetalRuntime): any engine a
  MetalRuntime describes, a binary or a daemon, as on a Mac (see
  [Run another engine](/docs/guides/macos-metal#run-another-engine-metalruntime)).
  The `metalruntime` e2e suite runs both shapes on Linux.

### MetalRuntime programs and routes

A MetalRuntime's programs are looked up on the agent's own `$PATH`, the
`PATH` of the systemd user manager that runs it, with symlinks followed. A
program under the user's home, such as `~/.local/bin`, or under
`/usr/local/bin` runs with no flag. One that resolves into `/bin`, `/sbin`,
`/usr/bin` or `/usr/sbin` is refused unless `--allowed-binary-roots` names
that directory.

The ingress forwards a MetalRuntime engine the common OpenAI-compatible
routes. An engine that serves other requests declares each one, a method
and an exact path, in `spec.routes`, and the ingress and the host-side client
proxy forward those too, to that engine only:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: my-engine, namespace: pi5}
spec:
  binary: my-engine                   # ~/.local/bin/my-engine
  args: [--model, "{modelPath}", --host, "{bindHost}", --port, "{port}"]
  routes:
    - {method: POST, path: /v1/score}
  memory: {residentBytes: 2Gi}
  startupProbe: {httpGet: {path: /health}, periodSeconds: 2, failureThreshold: 60}
  readinessProbe: {httpGet: {path: /health}}
```

A path is absolute and canonical, with no query; there are no wildcards.
Clients reach it through the InferenceService's Service, or a ModelRouter,
on the same path. The Hailo-10H page has a full example,
[laya-hailo10h](/docs/guides/linux-host-agent/hailo#serve-laya-hailo10h-with-a-metalruntime).

## Memory

On Linux the agent reads `/proc/meminfo`, capped by the cgroup v2 limits from
its own cgroup up to the root: total memory is the smallest `memory.max` on
that path, and available memory the least room left under any of them. A
systemd `MemoryMax=` or a container `--memory` limit therefore sizes the
download cap, the `MetalNode` capacity, and the budget for engines the agent
starts, which inherit its cgroup.

Only cgroup v2 limits are read. On a host whose memory controller is on
cgroup v1, as on a hybrid v1/v2 host, the agent warns once at startup that
its memory figures are the host's: it then admits engines against host
memory, while the v1 limit can still OOM-kill them.

Ollama and Ollama-compatible daemons such as
[hailo-ollama](/docs/guides/linux-host-agent/hailo) are daemons the agent only
talks to, running outside its cgroup, so `runtime: ollama` services are
admitted against the host's `MemTotal` and `MemAvailable`, whatever the agent's
own limit, and the memory watchdog never picks one to evict. `llmkube_metal_agent_memory_budget_bytes`
reports that host-wide budget.

For a fit decision that does not depend on the machine, as in tests, set
`spec.hardware.memoryBudget` on the Model. A budget larger than the one its
engine is admitted against (the cgroup's, or the host's for Ollama) is
clamped to it with a `MemoryBudgetClamped` Warning event, unless the agent
runs with `--allow-model-memory-budget-override`.

## Accelerators

An accelerator on a Linux host is served through its engine, with the same
join, engine and memory rules as above. Each has a page of its own:

- [Hailo-10H](/docs/guides/linux-host-agent/hailo): hailo-ollama on a
  Hailo-10H, tested on a Raspberry Pi 5 with an AI HAT+ 2. It covers installing
  and starting hailo-ollama, serving `hailo://` models, one `hailo://`
  InferenceService per host, the known limits, and testing without the
  hardware.

## End-to-end tests

`make test-e2e-host-agent` runs the agent end to end in kind.
`hack/e2e-host-agent.sh` is a generic Linux host-agent e2e harness: the
operator, and two Linux agents in containers, each in a namespace of its own
next to an engine. For any engine it checks that both pass the dial-back and
that each serves its own service through the relay and only its own. An engine
suite in `hack/e2e-host-agent/`, picked with `E2E_SUITE`, supplies the engine,
the model and checks of its own; the harness's header describes what a suite
defines. Each suite's engine page lists what it checks: the Hailo-10H suite
(`hailo`, the default) is on the
[Hailo-10H page](/docs/guides/linux-host-agent/hailo#testing-without-a-hailo-10h);
the MetalRuntime suite (`metalruntime`) is described in its header,
`hack/e2e-host-agent/metalruntime.sh`.
`KEEP=true` leaves the cluster, containers and namespaces up, and the next run
removes the containers and namespaces first. CI runs every suite in the `test-e2e-host-agent.yml` workflow, on pull
requests and pushes to `main` that touch what the agent, the CLI, the operator
or the relay are built from, the harness or a suite. It is not a required
check, so a failure does not block a merge.
