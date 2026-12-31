# LoRA adapters

LLMKube serves LoRA adapters on vLLM, SGLang, and llama.cpp, with different
lifecycle support per runtime:

| Runtime | Startup adapter flags | Dynamic load/unload by LoRAAdapter |
|---|---|---|
| vLLM | `spec.vllmConfig` LoRA fields | Yes, on every ready pod |
| SGLang | `spec.sglangConfig.loraAdapters` or `--lora-paths` | Yes, through the Service endpoint |
| llama.cpp | `spec.loraAdapters` or `--lora`/`--lora-scaled` | No, startup only |

The operator does not download or mount adapter files. Mount them into the
serving container with `spec.extraVolumes` and `spec.extraVolumeMounts`, or stage
them through the referenced Model's file list.

## vLLM

Enable LoRA explicitly and tune limits when needed:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: qwen-vllm
spec:
  runtime: vllm
  modelRef: qwen
  vllmConfig:
    enableLora: true
    maxLoras: 4
    maxLoraRank: 64
```

`enableLora: true` emits `--enable-lora` and sets
`VLLM_ALLOW_RUNTIME_LORA_UPDATING=True`. `maxLoras` and `maxLoraRank` emit
`--max-loras` and `--max-lora-rank` when set; `replicas` defaults to 1 and
`endpoint.port` defaults to 8080. Flags already present in `spec.extraArgs` win,
including `--no-enable-lora`, which also suppresses the dynamic-updating env var.
vLLM's dynamic adapter endpoints are guarded by the service API key when one is
configured; the controller sends it as a bearer token.

Then create the adapter resource:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: LoRAAdapter
metadata:
  name: adapter-a
spec:
  inferenceServiceRef:
    name: qwen-vllm
  name: adapter-a
  path: /adapters/adapter-a
```

The reconciler lists ready pods from the Service's EndpointSlices and queries
each pod's `/v1/models`. A pod already serving the adapter at the same path is
skipped; a changed path is reloaded in place. Successes requeue every 30s so a
restarted or newly scaled pod receives the adapter. Deleting the LoRAAdapter
asks every ready pod to unload. If the target vLLM service does not enable LoRA,
the resource reports `Error=True` with reason `LoRADisabled` instead of retrying
blindly.

## llama.cpp

llama.cpp cannot hot-load adapters, so declare them at startup:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: qwen-llama
spec:
  runtime: llamacpp
  modelRef: qwen
  loraAdapters:
    - path: /adapters/adapter-a
    - path: /adapters/adapter-b
      scale: 0.5
```

Each unset scale emits `--lora <path>`; a set scale emits
`--lora-scaled <path>:<scale>`. If `spec.extraArgs` already carries `--lora` or
`--lora-scaled`, the typed list is skipped. Paths cannot contain a comma, or a
colon when scale is set, matching llama.cpp's parser.

A LoRAAdapter targeting llama.cpp reports `Loaded=True` with reason
`StartupLoad` when its path is configured in `spec.loraAdapters` or extraArgs,
and `Loaded=False` with reason `StartupOnly` otherwise. No HTTP request is sent.
The metal-agent emits the same flags and hashes `loraAdapters` into its spec
hash.

## SGLang

`LoRAAdapter` calls the Service URL's `/load_lora_adapter` and
`/unload_lora_adapter` endpoints, and startup adapters stay available through
`spec.sglangConfig.loraAdapters` or `--lora-paths`.

Starting in SGLang v1.0.0, admin routes (including `/load_lora_adapter` and
`/unload_lora_adapter`) return `403` unless the server has an admin API key
(`SGLANG_ADMIN_API_KEY` or `--admin-api-key`), independent of `--api-key`:

- When an SGLang `InferenceService` enables LoRA (via `spec.sglangConfig` LoRA
  fields or `--enable-lora` / `--lora-paths` in `spec.extraArgs`) and does not
  supply its own admin key, LLMKube creates an owned per-service Secret
  (`<name>-sglang-admin-key`) with a random token, injects it as
  `SGLANG_ADMIN_API_KEY`, and uses it in `LoRAAdapter` requests.
- Non-LoRA SGLang services receive no admin key, keeping SGLang's admin routes
  disabled (`403`) by default.
- If you supply `SGLANG_ADMIN_API_KEY` in `spec.env` (literal or
  `secretKeyRef`) or a literal `--admin-api-key` in `spec.extraArgs`, the
  controller uses that key (including on services that also set
  `spec.endpoint.apiKeySecretRef`).
- A keyed SGLang `InferenceService` with no admin key configured is refused
  with `APIKeyUnsupported`.

## ModelRouter adapter-aware placement

A ModelRouter backend using `resolution: endpoint` with `balancing.mode:
LoadAware` polls `/v1/models` on vLLM and SGLang pods and records which adapter
ids each pod advertises. When a request's `model` names a freshly advertised
adapter, placement restricts candidates to the pods that advertise it, and the
outbound request keeps that adapter id instead of rewriting it to the base model.
If no pod advertises the adapter, or the probe data is older than 5 seconds,
placement behaves as before. Probe failures are logged at debug level and never
quarantine a pod.

Router-proxy clients cannot call `/v1/load_lora_adapter` or
`/v1/unload_lora_adapter`: the proxy answers `403` itself. Gateway and
AgentGateway data planes do not go through router-proxy and are not protected by
that guard.
