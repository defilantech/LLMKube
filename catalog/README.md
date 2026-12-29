# Model catalog

`catalog.yaml` is embedded in the CLI. Entries without `runtime` keep the
`llamacpp` default and GGUF format. `catalog list` and `catalog info` show the
runtime. Rebuild the CLI after editing the catalog.

## Context and memory estimates

`context_size` is the deployment default, not necessarily the model's maximum
supported context. `llmkube deploy <model> --context <tokens>` overrides it;
larger contexts need more KV-cache memory.

For `qwen-2.5-14b`, the default is 16,384 tokens. The model is trained for
32,768 (`max_position_embeddings`, no `rope_scaling`); Qwen documents 128K only
with YaRN, which a catalog entry cannot set. Its
[Q5_K_M weights](https://huggingface.co/bartowski/Qwen2.5-14B-Instruct-GGUF/blob/main/Qwen2.5-14B-Instruct-Q5_K_M.gguf)
are about 10.51 GB. With 48 layers, 8 KV heads and a head dimension of 128,
the f16 KV cache uses `2 (K and V) × 48 × 8 × 128 × 2 bytes × context tokens`:
1.5 GiB at 8K, 3 GiB at 16K, or 6 GiB at the trained 32,768 tokens.
Weights plus the default cache total about 13.7 GB; the catalog estimates
14–16 GB including runtime overhead for full GPU offload. `--context 32768`,
the trained maximum, needs about 16.5 GB and leaves no headroom on a 16 GB card.
A context above 32,768 does not add usable window: llama.cpp allocates the
larger cache but caps each slot at the trained context.

For `qwen-2.5-coder-7b`, the default is 32,768 tokens, which is the model's trained
window (`context_length` and `max_position_embeddings` agree, with no `rope_scaling`).
Its
[Q5_K_M weights](https://huggingface.co/bartowski/Qwen2.5-Coder-7B-Instruct-GGUF/blob/main/Qwen2.5-Coder-7B-Instruct-Q5_K_M.gguf)
are about 5.44 GB. With 28 layers, 4 KV heads and a head dimension of 128, the f16
KV cache uses `2 (K and V) × 28 × 4 × 128 × 2 bytes × context tokens` = 57,344 bytes
per token: 0.44 GiB at 8K, 0.87 GiB at 16K, or 1.75 GiB at 32,768 tokens. Weights
plus the default cache total about 7.3 GB; the catalog estimates 7–8 GB including
runtime overhead for full GPU offload. `--context` above 32,768 does not add usable
window: without RoPE flags llama-server caps each slot at the trained context, so the
larger cache is allocated and never used. The 128K Qwen documents needs YaRN, which a
catalog entry cannot set.

For `llama-3.3-70b`, the default is 8,192 tokens even though the model is
trained for 131,072 (the GGUF reports `context_length: 131072` with llama3
RoPE scaling). Its
[Q4_K_M weights](https://huggingface.co/bartowski/Llama-3.3-70B-Instruct-GGUF/blob/main/Llama-3.3-70B-Instruct-Q4_K_M.gguf)
are about 42.52 GB. With 80 layers, 8 KV heads and a head dimension of 128,
the f16 KV cache uses `2 (K and V) × 80 × 8 × 128 × 2 bytes × context tokens`
= 327,680 bytes per token: 2.5 GiB at 8K, 10 GiB at 32K, or 40 GiB at
131,072 tokens. Weights plus the default cache total about 45 GB; the catalog
estimates 45–55 GB including runtime overhead for the multi-GPU setups the
entry names (2× A100 40GB or 1× A100 80GB). The full 131,072-token window
needs about 85 GB before runtime buffers. `--context 32768` costs about
53 GB and fits either setup with headroom.

For `llama-3.1-8b`, the default is 8,192 tokens. Its
[Q5_K_M weights](https://huggingface.co/bartowski/Meta-Llama-3.1-8B-Instruct-GGUF/blob/main/Meta-Llama-3.1-8B-Instruct-Q5_K_M.gguf)
are about 5.73 GB. With 32 layers, 8 KV heads and a head dimension of 128,
the f16 KV cache uses `2 (K and V) × 32 × 8 × 128 × 2 bytes × context tokens`:
1 GiB at 8K, 2 GiB at 16K, or 16 GiB at 131,072 tokens.
Weights plus the default cache total about 6.8 GB; the catalog estimates
7–8 GB including runtime overhead for full GPU offload. This is a calculated
estimate, not a hardware-validated guarantee: runtime buffers, batch size and
cache types affect actual usage. `resources.gpu_memory` is descriptive metadata,
not an enforced GPU memory reservation.

## Runtime-specific entries

For a vLLM or SGLang entry, use this schema (illustrative only, not a validated
model recommendation):

```yaml
example:
  name: Example checkpoint
  runtime: vllm # or sglang
  source: org/checkpoint
  files: ["*.safetensors", "*.json", "*.jinja"]
  quantization: NVFP4
  context_size: 8192
  gpu:
    count: 2
    tensor_parallel_size: 2
  served_model_name: chat
  parsers:
    tool_call: hermes
    reasoning: deepseek-r1
  extra_args: []
  resources:
    cpu: "4"
    memory: 16Gi
```

`catalog info` prints the runtime settings an entry defines, and its `validated`
hardware and LLMKube version.

`deploy` creates a safetensors Model with the source and file set, and an
InferenceService with the selected runtime, GPU count, typed parser and tensor
parallel settings, and runtime-specific context limit. The controller selects
the default runtime image; `--image` overrides it. The served name uses
`--served-model-name` in `extraArgs`.

Runtime image selection also applies to non-catalog deployments using `--source`
with `--runtime vllm` or `--runtime sglang`: the CLI leaves `spec.image` unset
unless `--image` is supplied, so the controller uses the backend's default image.

vLLM/SGLang entries require a `gpu` block with `count >= 1`. These catalog
deployments reject `--gpu=false` and `--gpu-count=0` because their default images
require CUDA. Explicit `--gpu-count` and `--format` values override catalog
defaults; GPU counts below the tensor parallel size are rejected. `--extra-args` replaces
the catalog argument list, and an explicit served-name argument wins. A vLLM or
SGLang entry cannot be switched to another runtime with `--runtime`: its parser
names and arguments belong to its declared runtime. Use an explicit `--source`
for a separately configured deployment. Existing llama.cpp runtime overrides
remain supported.

`gpu_layers` belongs only to llama.cpp; parser, served-name, and tensor parallel
settings belong to vLLM/SGLang. File patterns follow `Model.spec.files` semantics.
`cache preload` preserves the format and file set. Catalog benchmark deployment
and context sweeps currently support only llama.cpp; deploy other runtimes first
and benchmark their endpoints.

Only add production entries after an end-to-end run on the intended hardware.
Include `validated: {hardware: "actual hardware", llmkube: "actual version"}` and
the existing descriptive fields (size, tags, use cases, VRAM estimate, homepage).
Unit and API-server tests do not establish that a checkpoint loads or its
parsers work on real requests. `TestValidatedEntriesKeepTheSettingsThatWereRun`
pins each entry to the settings that were run, so changing one means running it
again.

### Validated entries

`qwen-3-4b-awq` (vLLM) and `qwen-3-4b-awq-sglang` (SGLang) serve the same
[Qwen3-4B-AWQ](https://huggingface.co/Qwen/Qwen3-4B-AWQ) weights, about 2.67 GB.
With 36 layers, 8 KV heads and a head dimension of 128, the f16 KV cache uses
147,456 bytes per token: 1.12 GiB at the default 8,192 tokens. Both ran on one
RTX 3050 Laptop GPU (6 GB):

| Entry | Default image | KV cache | Peak GPU memory |
|---|---|---|---|
| `qwen-3-4b-awq` | `vllm/vllm-openai:v0.32.0` | 12,880 tokens | 4,977 MiB |
| `qwen-3-4b-awq-sglang` | `lmsysorg/sglang:v0.5.22-cu130` | 11,564 tokens | 5,303 MiB |

Both servers size the cache as a fraction of GPU memory, so a larger card uses
more than this. The SGLang entry's `extra_args` are sized for 6 GB: the automatic
memory fraction leaves no KV cache there, and prefill CUDA graphs run out of
memory. SGLang also compiles its AWQ kernels each time a pod starts, which took
about 4 minutes on this GPU; `llmkube deploy` waits up to 10 minutes by default.

### Validating an entry

1. Add the entry to `catalog.yaml` locally, run `make build-cli`, and deploy it
   by its catalog ID with no overriding flags, so the run covers the entry as
   written.
2. Wait for the InferenceService to become Ready. If the entry sets
   `served_model_name`, check that `/v1/models` lists it.
3. Send a chat request. If the entry sets `parsers.tool_call`, send a request
   with `tools` and check for structured `tool_calls` in the response. If it
   sets `parsers.reasoning`, check that the reasoning is returned separately
   from the answer.
4. Send a prompt close to `context_size`, and record peak GPU memory for
   `vram_estimate`.
5. Fill in `validated` from that run: the GPU model and count, and the operator
   version. Put the runtime image, driver version and request output in the pull
   request.

Settings copied from a model card, or a run on a different runtime, do not count
as validation.
