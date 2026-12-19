---
title: Radiance runtime
description: Serve .rad models on AMD GPUs with runtime radiance, covering the LLMKube-owned config keys, validation limits, additional models in one pod, probes, autoscaling and security notes.
---

# Radiance runtime

[Radiance](https://codeberg.org/StillDeadcode/radiance) is an inference server for
AMD GPUs (C++/HIP on ROCm) that serves `.rad` model files. One process serves
several models from one port: it loads a model when a request names it and
swaps it onto the GPU.

**Image.** `spec.image` is required: upstream releases often, so LLMKube ships
no default. Use a 2.x release (`docker.io/stilldeadcode/radiance:<version>`).
The upstream image is built for amd64 only and LLMKube adds no architecture
affinity for a `spec.image`, so on a mixed-architecture cluster keep the pod on
amd64 nodes with `spec.nodeSelector`.

`config/samples/inferenceservice_radiance.yaml` is a complete example with two
Models served from one pod.

**Models.** A `.rad` file carries the weights, tokenizer, chat template and
drafter. Its Model is `format: custom` and lists the file in `spec.files`:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: inkling2-mini
spec:
  source: hf://StillDeadcode/inkling-2-mini-iq4r-v4@e1eca628d2c9b855d82e0e402a0f1e2d1c54f49e
  format: custom
  files:
    - inkling-2-mini-iq4r-v4.rad
  hardware:
    accelerator: rocm
    gpu: {enabled: true, count: 1, vendor: amd, runtime: rocm}
```

Without `spec.files`, a single-file Model is staged as `<Model name>.gguf`.

**Configuration.** Radiance reads one YAML file and takes no other
command-line options, so `spec.extraArgs`, `spec.args` and
`spec.skipModelInit: true` are rejected for this runtime. Put Radiance settings
in `spec.radianceConfig.config`. LLMKube merges that YAML over the file it
generates, writes the result into a ConfigMap, and starts the container with
`--config /etc/llmkube/radiance/config.yaml`. The generated part is:

```yaml
server:
    port: <container port>
    host: <spec.bindAddress, default "::">
defaults:
    max-model-len: <spec.contextSize>   # only when set
    max-num-seqs: <spec.parallelSlots>  # only when set
models:
    <spec.modelRef>:
        model: <staged .rad path>
    <spec.radianceConfig.additionalModels[].name>:
        model: <staged .rad path>
```

Mappings merge key by key; any other value you set replaces the generated
one. Because `contextSize` and `parallelSlots` land under `defaults:`, which
Radiance merges under every model, a per-model value in your config still
wins. The primary model is served under `spec.modelRef`; give it other public
names with `models.<modelRef>.aliases`. The rendered file keeps your YAML
as written: values (`off`, `1.0`, `0755`), key order and comments are copied,
anchors and `<<` are written out as plain keys, and LLMKube's keys follow
yours. Indentation is 4 spaces.

LLMKube owns these keys and rejects them in your config:

| Key | Why |
|---|---|
| `server.port` | Set to the container port, which the Service and the probes use. |
| `server.host` | Set from `spec.bindAddress`, else `::` (dual-stack, like vLLM). |
| `server.api-key` | It would put the key in a ConfigMap. Keep the key in a Secret, expose it through `spec.env`, and name that variable in `server.api-key-env` (but read the security notes below first). |
| `models.<served id>.model`, `models.<served id>.pool` | Each served id (`spec.modelRef` and every additional model name) points at its staged file. |

The config is parsed by the operator, so it is validated as untrusted input,
both by the admission webhook and again at reconcile (an install without the
webhook still never renders an invalid config; the service goes `Failed` with
scheduling status `InvalidRadianceConfig` and a Warning event). It must be:

- at most 64 KiB, one YAML document, with a mapping at the top;
- string keys only, no key set twice, at most 16 levels deep; anchors,
  aliases and `<<` are allowed and expanded first (`<<` must name a mapping
  or a list of mappings), and excessive aliasing is refused;
- a mapping wherever LLMKube generates one: `server`, `defaults`, `models` and
  each served `models.<id>`;
- such that any other `models.<id>` entry sets `model` or `pool` (Radiance
  refuses an entry with neither at start; it is usually a misspelled id);
- at most 512 KiB once rendered.

`spec.extraVolumes` named `llmkube-radiance-config` or starting with
`radiance-m`, and `spec.extraVolumeMounts` at or under `/etc/llmkube/radiance`,
are rejected too: those names and paths belong to the config and the
additional models.

**Config changes restart the pod.** Radiance does not reload its config. Each
rendered config gets its own immutable ConfigMap, `<service>-radiance-<hash>`,
owned by the InferenceService, and the pod template names it. A config change
is therefore a template change: it rolls through the normal rollout path
(`rolloutPolicy` applies), and a running pod keeps the file it started with
until it is replaced. Old ConfigMaps are deleted once the Deployment has
finished rolling out. If a ConfigMap the service does not own already has the
name, the service is held with `RadianceConfigMapNameTaken`.

**Keeping the prefix cache across restarts.** With `prefix-cache-save`,
Radiance writes its host cache tier and checkpoints to a file on a graceful
stop and loads them at the next start. Put the file on a writable volume
(`spec.extraVolumes`), one file per model. A save that does not finish before
the pod is killed leaves no file, and the next start is cold, so raise
`spec.terminationGracePeriodSeconds` above the Kubernetes default of 30 for a
large cache.

```yaml
spec:
  terminationGracePeriodSeconds: 90
```

**Additional models.** `spec.radianceConfig.additionalModels` (up to 8) lists
further Models, in the service's namespace, that the same process serves:

```yaml
spec:
  modelRef: inkling2-mini
  runtime: radiance
  image: docker.io/stilldeadcode/radiance:2.4.1
  radianceConfig:
    additionalModels:
      - name: qwen-3.8       # the model id requests use
        modelRef: qwen38-27b
      - name: qwen-3.8-pro   # a second file of the same Model
        modelRef: qwen38-27b
        file: qwen3.8-27b-iq5r-v4.rad
```

Each Model is staged into the pod, mounted read-only, and written into the
config as `models.<name>.model`. For a Model that stages several files
(`spec.files`), `file` picks one by its staged name and
`spec.radianceConfig.modelFile` does the same for `spec.modelRef`; without
them the Model's primary file is served. Entries that name the same Model
share one staging. A name the Model does not stage holds the service with
`InvalidRadianceConfig`, naming the files it does stage. How a Model is
staged follows from its own spec:

- `spec.prefetch: true` with `spec.modelCache.claimName`: the pod mounts that
  claim read-only with no downloader, and the service waits (`Pending`) until
  the Model's prefetch into that claim has succeeded for its current spec.
- Otherwise an init container downloads it, into the Model's own claim when it
  names one, else into the service's model cache.

A missing additional Model fails the service; one that is not Ready holds it
in `Pending`, like a draft model. Known limits:

- A ReadWriteOnce claim must be attachable on the node that serves the
  InferenceService, or the pod stays `Pending`. Pin the prefetch Job there
  with `prefetchNodeSelector`.
- Additional Models are downloaded without the Hugging Face mirror endpoint
  that a Model's `sourceSecretRef` can set (`HF_ENDPOINT`).
- A file missing from an additional Model's prefetched claim is not restaged
  automatically (only the primary Model is); prefetch the Model again.
- A service-level `modelCache.prefetch` does not cover additional Models.

To route to each model, add one ModelRouter backend per served id on the same
InferenceService. The proxy data plane sends `spec.modelRef` by default; set
`backendModelID` to an additional model's name for its backend. With
`dataPlane: AgentGateway` and `routing: Model`, radiance is supported in chat
mode (provider `vllm`); see
[Model routing on dataPlane: AgentGateway](/docs/concepts/model-router#model-routing-on-dataplane-agentgateway).

**Probes.** All three probes are `GET /health`, which answers once Radiance
listens, without a key: startup every 10s with a 5s timeout and 90 failures
allowed (15 minutes, upstream's start period), liveness every 30s with a 10s
timeout and 3 failures, readiness every 10s with a 5s timeout and 3 failures.
`scheduler.stuck-exit` (60s by default) ends a wedged engine. How `/health`
behaves while a model loads or swaps has not been measured; use
`probeOverrides` if liveness fails during a swap.

**Observability and autoscaling.** `/metrics` exports the vLLM-compatible
`vllm:*` set plus `radiance:*` and `radiance_fleet_*`. LLMKube reads
`vllm:num_requests_running` for `rolloutPolicy.waitForIdle`, ModelPool idle
detection, and as the default `spec.autoscaling` metric. The chart's
`inferencePodMonitor` scrapes it on the `http` port, and the restart alert
covers the `radiance` container. The chart ships no Radiance dashboard;
upstream has one at `deploy/grafana/radiance.json`, built on the `radiance:*`
series.

**Security.**

- No authentication by default, the same posture as vLLM without
  `endpoint.apiKeySecretRef` (which radiance does not support yet). Any pod
  that can reach the Service can call it, including keyless admin routes such
  as `POST /admin/max-in-flight`. The loopback-only routes (`/diagnostics`,
  `/admin/control-vector`, LoRA and session admin) accept only localhost unless
  `server.allow-host` is set. Scope access with a NetworkPolicy.
- `server.api-key-env` protects requests but also gates `/metrics`. LLMKube
  does not send the key, so the idle probe fails and counts the replica as
  busy (`waitForIdle` waits out its timeout), ModelPool never sees it idle,
  and the HPA metric and the PodMonitor scrape go dark. Prefer a NetworkPolicy
  until LLMKube can pass the key.
- The rendered config is readable by anyone who can read ConfigMaps in the
  namespace.
- Seccomp: LLMKube keeps the `RuntimeDefault` profile when
  `spec.podSecurityContext` is unset. Upstream says Docker's default profile
  refuses io_uring and the NUMA binding calls the ROCm runtime makes, and ships
  `deploy/compose/seccomp-radiance.json`, which adds `io_uring_setup`,
  `io_uring_enter`, `io_uring_register`, `mbind`, `set_mempolicy` and
  `get_mempolicy`. Whether containerd's `RuntimeDefault` refuses the same calls
  has not been measured. The two choices are `seccompProfile.type: Unconfined`,
  or that file placed on the node as a `Localhost` profile. Setting
  `spec.podSecurityContext` replaces LLMKube's whole default pod security
  context (including its fsGroup), so carry over what you need.
- Upstream runs the container with `ulimit memlock=-1`. A pod has no ulimit
  field, so under Kubernetes the engine logs
  `mlock2: Cannot allocate memory, RLIMIT_MEMLOCK is 8.00 MiB` unless the
  container runtime's default limit is raised.
- The image runs as root. To run it as another user, add the groups that own
  the GPU device nodes (`video`, `render`) as `supplementalGroups`.
- LLMKube sets `server.host` to `::` by default, which serves IPv4 and IPv6.
  With it, Radiance sees IPv4 clients as `::ffff:a.b.c.d`, so an IPv4
  `server.trusted-proxy` CIDR may not match; set `spec.bindAddress: "0.0.0.0"`
  if you use one.
