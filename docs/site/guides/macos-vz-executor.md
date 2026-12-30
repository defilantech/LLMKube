---
title: The vz Executor on Metal
description: Run a Metal InferenceService's engine container in a Linux VM with the Mac's GPU attached, the way a kubelet runs a Pod.
---

# The vz Executor on Metal

> **Experimental.** The agent runs VM services only when it is started with
> `--enable-experimental-vz`.

By default the [Metal agent](/docs/guides/macos-metal) runs each engine as a
native process on the Mac. With `spec.executor: vz` it runs the engine's
container image in a Linux VM instead, with the Mac's Metal GPU attached
through a virtio-gpu device. The VM runs the same image, command, args and env
the operator would put in the service's Pod. The engine gets the model file's
directory read-only and no network interface.

Each VM is a child of the agent: `llmkube-metal-agent vm`, the agent's own
binary. The agent carries the VM's Linux kernel and init inside it and
extracts the kernel to `<state-dir>/bin` the first time a VM service starts.
There is nothing else to install.

## Requirements

- An Apple silicon Mac on macOS 27 or later. On an older macOS a VM service
  fails to start, and its status says macOS 27 is needed.
- A darwin/arm64 release of the Metal agent, which carries the VM's kernel and
  init and is signed with the `com.apple.security.virtualization` entitlement.
  An agent built without them refuses VM services with the
  `ExecutorNotAvailable` status.
- The agent started with `--enable-experimental-vz`. Without it, VM services
  are refused with `ExecutorNotAvailable`.
- A Model with `hardware.accelerator: metal`. The operator refuses
  `executor: vz` on any other Model, at admission and at reconcile.

## Run a service in a VM

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: qwen3-8b
spec:
  modelRef: qwen3-8b
  runtime: llamacpp
  executor: vz
  contextSize: 8192
  resources:
    cpu: "4"
    memory: 4Gi
```

- `spec.image` defaults to LLMKube's llama.cpp build with the Linux Metal
  backend. Upstream's llama.cpp images have no Linux Metal path.
- `spec.resources.cpu` and `spec.resources.memory` size the VM. Unset, it gets
  4 CPUs and 4 GiB.
- `spec.env` entries need a literal `value`; `valueFrom` cannot be resolved
  outside the cluster.
- The engine listens on a unix socket inside the VM. The agent relays it to
  the engine's loopback port, so the relay, health checks and the client proxy
  work as they do for a native engine.

## Memory

Memory admission charges a VM service its guest memory plus the estimate it
charges a native engine: the weights and KV cache live in GPU memory on the
host either way. An 8B model at Q4 is about 3 GB of guest memory and 5.5 GB on
the host.

The image's root filesystem is unpacked into guest memory on every boot, so
`spec.resources.memory` has to cover it as well as the engine. The default
llama.cpp image takes about 150 MiB. Nothing written inside the VM survives a
restart.

## Startup

The first start of an image pulls it into `<state-dir>/vm/images`. The VM
itself is up in under a second, and a cached model answers its first health
check a few seconds later. Under launchd the first model load then
takes about 20 seconds while the host compiles llama.cpp's Metal shaders,
well inside the agent's `--llama-server-startup-timeout` (120 seconds by
default).

## Limits

- One GPU tenant per VM: each VM service gets its own VM and its own GPU
  device.
- Runtime `llamacpp` only for now. Another runtime with `executor: vz` is
  refused with `ExecutorNotAvailable` until it has a VM image.
- The engine's log is `llmkube-vm-<namespace>-<name>.log` in the model store,
  beside the native engines' logs.

The VM's GPU device is a Go port of
[metal-virtio](https://github.com/Defilan/metal-virtio) (Apache-2.0); its
notice is in `pkg/vm/NOTICE`.
