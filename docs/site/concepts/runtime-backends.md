---
title: Runtime backends
description: The inference engines LLMKube can serve, what each one is for, and where to find its configuration details.
---

# Runtime backends

`InferenceService.spec.runtime` selects the engine that serves a model. The
field accepts:

`llamacpp`, `llamacpp-router`, `personaplex`, `vllm`, `tgi`, `sglang`,
`radiance`, `generic`, `mlx-server`, `omlx`, `vllm-swift`, `ollama`, and
`tensorfold`.

When `spec.runtime` is unset, in-cluster services default to `llamacpp`. On a
macOS host the metal-agent uses its own `--runtime` setting when the field is
empty. See the [CRD reference](/docs/concepts/crds) for every field on the
runtime-specific config blocks.

## In-cluster runtimes

| Runtime | Engine | Port | Probes | Model init | Default HPA metric |
|---|---|---|---|---|---|
| `llamacpp` | llama.cpp | 8080 | HTTP `/health` | Yes (curl) | `llamacpp:requests_processing` |
| `llamacpp-router` | llama.cpp in router mode | 8080 | HTTP `/health` | Yes | — |
| `personaplex` | PersonaPlex / Moshi speech-to-speech | 8998 | TCP socket | No | — |
| `vllm` | vLLM | 8000 | HTTP `/health` | Yes | `vllm:num_requests_running` |
| `tgi` | HuggingFace Text Generation Inference | 80 | HTTP `/health` | No (HF download) | `tgi:queue_size` |
| `sglang` | SGLang | 30000 | HTTP `/health_generate` | Yes (curl) | `sglang:num_running_reqs` |
| `radiance` | Radiance (AMD GPUs, `.rad` files) | 8000 | HTTP `/health` | Yes | `vllm:num_requests_running` |
| `generic` | Any user-supplied container | 8080 | TCP socket | No (opt in with `spec.stageModel`) | — |
| `tensorfold` | TensorFold native (non-Metal Models) | 8080 | HTTP `/health` | Yes | none |

### llama.cpp and llama.cpp-router

`llamacpp` is the default backend and the only one with a CPU path. It builds
the `llama-server` command line from the InferenceService spec and serves an
OpenAI-compatible API on port 8080. `llamacpp-router` runs `llama-server` in
router mode for dynamically loading multiple models behind one service.

See the [model matrix](/docs/guides/model-matrix) for model selection and
quantization guidance.

### vLLM

`vllm` serves an OpenAI-compatible API with PagedAttention and reports
`vllm:num_requests_running` for autoscaling. Configure vLLM-specific options
through the InferenceService runtime fields.

### SGLang

`sglang` is GPU-only. Its RadixAttention prefix cache serves repeated shared
prefixes (multi-turn chat, agentic tool loops) from a tree-structured cache,
and the backend supports speculative decoding and tool-call or reasoning
parsers. The controller enables metrics automatically and uses
`sglang:num_running_reqs` as the default HPA metric. AMD is supported through
the ROCm image. See the
[metrics-driven autoscaling guide](/docs/guides/metrics-driven-autoscaling).

### TGI and PersonaPlex

`tgi` runs HuggingFace Text Generation Inference with its own tokenizer and
download path. `personaplex` runs NVIDIA PersonaPlex (Moshi) for
speech-to-speech inference over a TCP health check.

### Radiance

`radiance` runs on AMD GPUs and serves `.rad` files; `spec.image` is required.
Its settings live in one YAML config under `spec.radianceConfig` rather than
command-line flags, and one pod can serve several models and swap them onto the
GPU on request. See the [Radiance guide](/docs/guides/radiance) for config
merging, additional models, probes, autoscaling, and security notes.

### Generic

`generic` runs a user-supplied container with a custom command, args, env,
and probes. It does not generate engine arguments. Set `spec.stageModel` if
the container needs LLMKube's model-staging init step.

## Metal-agent runtimes

When a Model sets `hardware.accelerator: metal`, the out-of-cluster
metal-agent serves these runtimes as native host processes rather than pods:

- `mlx-server`
- `omlx`
- `vllm-swift`
- `ollama` (talks to a host daemon; works on macOS or Linux)
- `tensorfold` (also has the in-cluster backend above for non-Metal Models)

The agent must have the matching binary configured. `mlx-server`, `omlx`,
`vllm-swift`, and `tensorfold` run on Apple Silicon macOS; see the
[macOS Metal Agent guide](/docs/guides/macos-metal).

## Adding a runtime

To add a backend, implement the `RuntimeBackend` interface, register it in the
controller, add the runtime to the CRD enum, and update the generated
reference with `make manifests generate` and `make docs-reference`. The full
checklist, including the restart-alert regex, router model-name mapping, and
agentgateway provider mapping, is in the
[contributor guide](https://github.com/defilantech/LLMKube/blob/main/docs/contributors/adding-a-runtime.md).
