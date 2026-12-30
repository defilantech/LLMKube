# Adding a New Runtime Backend

LLMKube supports pluggable runtime backends for deploying different inference engines via the InferenceService CRD. This guide walks through adding a new runtime.

## Steps

### 1. Implement the RuntimeBackend interface

Create `internal/controller/runtime_yourengine.go`:

```go
package controller

type YourEngineBackend struct{}

func (b *YourEngineBackend) ContainerName() string { return "your-engine" }
func (b *YourEngineBackend) DefaultImage() string  { return "your-org/your-engine:latest" }
func (b *YourEngineBackend) DefaultPort() int32    { return 8000 }
func (b *YourEngineBackend) NeedsModelInit() bool  { return true }

func (b *YourEngineBackend) BuildArgs(isvc, model, modelPath, port) []string {
    // Return the container arguments for your engine
}

func (b *YourEngineBackend) BuildProbes(port) (startup, liveness, readiness) {
    // Return health check probes (HTTP, TCP, or exec)
}
```

### 2. Implement optional interfaces

- `CommandBuilder` — if your engine needs a custom entrypoint (e.g., `python -m server`)
- `EnvBuilder` — if your engine needs environment variables (e.g., HF_TOKEN)
- `HPAMetricProvider` — if your engine exposes a Prometheus metric for autoscaling

### 3. Add runtime-specific config (optional)

In `api/v1alpha1/inferenceservice_types.go`:

```go
type YourEngineConfig struct {
    // Your engine-specific fields
    SomeOption *int32 `json:"someOption,omitempty"`
}
```

Add the field to `InferenceServiceSpec`:

```go
YourEngineConfig *YourEngineConfig `json:"yourEngineConfig,omitempty"`
```

### 4. Register the backend

In `internal/controller/runtime.go`, add to `resolveBackend()`:

```go
case "yourengine":
    return &YourEngineBackend{}
```

### 5. Reserve the name

`spec.runtime` is a DNS-label pattern, not an enum: a name that is not built
in selects a MetalRuntime. Add the new name to `BuiltInRuntimes` in
`api/v1alpha1/constants.go`, and to the reserved-name rule on the
`MetalRuntime` type in `api/v1alpha1/metalruntime_types.go`, so no
MetalRuntime can take it; `TestMetalRuntimeCRDReservesTheBuiltInRuntimeNames`
fails until the two agree.

Do not add a `+kubebuilder:default` to this field. An unset runtime must stay
empty: the controller treats it as `llamacpp`, and the metal-agent treats it as
"use my `--runtime` flag" (#525).

A runtime served only by the metal-agent (no in-cluster backend) also goes in
`IsMetalOnlyRuntime` in `api/v1alpha1/constants.go`, so the controller refuses
it on non-Metal Models instead of falling through to llama.cpp. A metal-agent
runtime that also has an in-cluster backend (today `tensorfold`) stays in that
list for the agent and is named in `HasInClusterBackend`, so placement lets it
through on non-Metal Models.

### 6. Regenerate and sync

```bash
make manifests generate
make docs-reference
```

`make docs-reference` regenerates the CLI, Helm values, metrics and CRD
reference pages under `docs/site/reference`; CI's `make check-docs-reference`
drift-check fails when a change lands without them.

Sync CRDs to Helm chart (preserve `crds.install` and `crds.keep` guards):

```bash
for crd in inferenceservices models; do
  src="config/crd/bases/inference.llmkube.dev_${crd}.yaml"
  dst="charts/llmkube/templates/crds/${crd}.yaml"
  # See existing templates for the guard pattern
done
```

### 7. Add tests

In `internal/controller/inferenceservice_controller_test.go`:

- Backend defaults (ContainerName, DefaultImage, DefaultPort, NeedsModelInit)
- `resolveBackend()` returns your backend for the runtime string
- `BuildArgs()` with your config options
- `BuildProbes()` returns expected probe type

### 8. Wire the consumers of the container and the served model id

These are not compiled against the `RuntimeBackend` interface, so a missing
entry fails quietly:

- **Restart alert.** Add the backend's `ContainerName()` to the
  `container=~"..."` regex of the restart rule in
  `charts/llmkube/templates/prometheusrule.yaml` (and the pinned string in
  `charts/llmkube/tests/prometheusrule_test.yaml`).
  `TestChartRestartRuleCoversEveryBackend` fails until you do.
- **ModelRouter proxy.** `localBackendServedModel` in
  `internal/controller/router_config_builder.go` returns the model id the
  engine serves, which the router writes into each request. An engine that
  rejects ids it does not serve needs a case here; without one the router
  sends the InferenceService name.
- **AgentGateway model routing.** `agentGatewayModelProvider` in
  `internal/controller/modelrouter_agentgateway_model.go` maps the runtime to
  an agentgateway provider and API formats. A runtime it does not map is
  refused under `routing: Model`; if the engine answers only to some model ids,
  also check the backend's served name in `resolveAgentGatewayModelBackends`,
  as vLLM and Radiance do.

### 9. Update CLI (optional)

Add `--runtime yourengine` handling in `pkg/cli/deploy.go`.

## Existing Runtimes

| Runtime | Engine | Port | Probes | Model Init | HPA Metric |
|---------|--------|------|--------|------------|------------|
| `llamacpp` | llama.cpp | 8080 | HTTP /health | Yes (curl) | llamacpp:requests_processing |
| `personaplex` | PersonaPlex/Moshi | 8998 | TCP socket | No | — |
| `vllm` | vLLM | 8000 | HTTP /health | Yes | vllm:num_requests_running |
| `tgi` | TGI | 80 | HTTP /health | No (HF download) | tgi:queue_size |
| `sglang` | SGLang | 30000 | HTTP /health_generate | Yes (curl) | sglang:num_running_reqs |
| `radiance` | Radiance (AMD GPUs, `.rad` files; needs `spec.image`; config file in an operator-owned ConfigMap) | 8000 | HTTP /health | Yes | vllm:num_requests_running |
| `generic` | Any container | 8080 | TCP socket | No (opt in with `spec.stageModel`) | — |
| `tensorfold` | TensorFold native (non-Metal Models) | 8080 | HTTP /health | Yes | none |
| `dluth` | Dlúth AOT-kernel CUDA (NVIDIA GB10; single-node or `spec.multiNode`; no Metal backend yet) | 8080 | HTTP /health | Yes | dluth_requests_waiting |

The metal-agent runtimes `mlx-server`, `omlx`, `vllm-swift`, `ollama`, and
`tensorfold` are served through the out-of-cluster `metal-agent` rather than
as pods when the Model has `hardware.accelerator: metal`. `tensorfold` alone
also has an in-cluster backend (`TensorFoldBackend`), used for any other
Model; `HasInClusterBackend` in `api/v1alpha1/constants.go` marks it, so
placement does not refuse it off Metal. In LLMKube, the
agent executors for `mlx-server`, `omlx`, `vllm-swift`, and `tensorfold` run
on Apple Silicon hosts (macOS), while `ollama` talks to a host daemon on
macOS or Linux. See `deployment/macos/README.md`.

A new metal-agent runtime has no `RuntimeBackend`. Instead it needs a
`ProcessExecutor` in `pkg/agent/` (`executor_tensorfold.go` is a compact
template: per-process log, reaper-tracked child, health wait that ends when the
child exits), a registration in `MetalAgent.buildExecutors`, a case in
`validateRuntimeFormat`, a binary flag in `cmd/metal-agent/main.go`, its
name in `BuiltInRuntimes` and the MetalRuntime reserved-name rule (step 5),
and its name in the runtime list of `TestCRDRuntimeContract`.

A host engine that serves OpenAI-compatible `/v1` routes, one process per
model or a daemon that loads models on command, such as a tiered-memory
engine, may need no code at all: describe it in a `MetalRuntime` (its binary
and argument template, or its daemon port and lifecycle hooks, with
Kubernetes probes and a memory charge) and name it in `spec.runtime`
(`pkg/agent/executor_metal_runtime.go`; see "Run another engine
(MetalRuntime)" in `docs/site/guides/macos-metal.md`). A new built-in runtime
name must also go into `inferencev1alpha1.BuiltInRuntimes` and the
MetalRuntime CRD's reserved-name rule, which
`TestMetalRuntimeCRDReservesTheBuiltInRuntimeNames` keeps in step.
