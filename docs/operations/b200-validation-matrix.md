# NVIDIA Blackwell B200 (sm_100) validation matrix

This document tracks LLMKube's validation status on NVIDIA's Blackwell datacenter GPUs (B200, GB200, compute capability `10.0`, `sm_100`). The matrix names the concrete tests we will run when hardware access is reachable; each row is independently checkable and gets marked pass / fail / blocked as we work through it.

LLMKube is currently validated on H100, L4, and L40S. This document captures the planned coverage shift to make Blackwell B200 a first-class day-one target so enterprise users running LLMKube on next-generation NVIDIA hardware know what is tested and what is a known gap.

> **Tracking issue:** [#413](https://github.com/defilantech/LLMKube/issues/413). Filed sub-issues and sub-PRs link from the issue's checklist. Use this doc as the operational source of truth; the issue tracks status and discussion.

## Status summary

| Field | Value |
|---|---|
| Document version | 3 (GB10 partial-proxy reachability added) |
| Last updated | 2026-08-05 |
| Hardware access | **`sm_100` still not reachable.** Pending: NVIDIA dev partnership, customer install, or rented capacity. A **partial proxy is now reachable**: 2x NVIDIA DGX Spark (GB10, `sm_121`, Grace/aarch64) as of 2026-08-05. See "GB10 partial-proxy reachability" for exactly which rows it can and cannot advance. |
| Rows passing | 0 / 10 |
| Rows blocked on hardware | 10 / 10 |
| Concrete deltas already landed | 1 (floors, #1197/#1374), 2 (DCGM floor, #1374), 3 (runtime pins, #1197/#1204), 4 (FP4 quantization, #1375). Remaining: 5-6 are documentation-only. |
| Source-fact-checked | **2026-07-31** (#1374) against the NVIDIA supported-drivers matrix, CUDA release notes, gpu-operator + k8s-device-plugin + DCGM + NCCL release notes, the DCGM field reference, and DGX OS 7 release notes. Previous pass 2026-05-07. Re-verify version floors quarterly: the 2026-05 pass went stale in under three months, and one floor (driver R570) reached end-of-life in the interval. |

When a row's status changes, update both this document and the tracking issue's checklist.

## Scope

**In scope.** Datacenter Blackwell on `sm_100`: B200 (single chassis, 8x B200 NVLink5 / NVSwitch5) and GB200 (Grace+Blackwell superchip, datacenter form factor).

**Out of scope here.** Consumer Blackwell (RTX 50-series, GB20x, `sm_120`) is similar but tracked separately. Multi-node B200 sharding (NVLink fabric across chassis) is a larger effort tracked outside this matrix; this document covers single-chassis topology only.

## GB10 partial-proxy reachability

Two NVIDIA DGX Spark (GB10) units became reachable 2026-08-05. GB10 is Blackwell,
but it is **not a small B200**, and the difference decides which rows it can move.

| | DGX Spark (GB10) | B200 |
|---|---|---|
| Compute capability | **`sm_121`** | **`sm_100`** |
| Host architecture | **aarch64 (Grace)** | x86 (B200), aarch64 (GB200) |
| Memory | 128GB unified LPDDR5X, 273 GB/s | 180GB HBM3e, multi-TB/s |
| MIG | **not supported** | 7 profiles |
| Interconnect | 2 boxes over ConnectX-7 RDMA | NVLink5 / NVSwitch5, 8 GPUs in-chassis |

`sm_121` and `sm_100` instruction sets are not interchangeable, so **no row's
official status changes on GB10**. Rows stay at their B200 status; GB10 results
are recorded as supporting evidence, never as a row pass.

**What GB10 does advance.** Rehearsing the #1376 harness on real Blackwell
silicon rather than `--dry-run` (that issue anticipated only consumer `sm_120`
and AMD/Vulkan; GB10 is closer, sharing FP4 tensor cores and, with GB200, the
Grace/aarch64 host). Also: FP4 serve paths for rows 8-9, row 5's custom-CSV
plumbing and `DCGM_FI_PROF_DRAM_UTIL_RATIO`, and row 10's runbooks, where
unified memory is a genuinely new OOM shape.

**What GB10 cannot advance, and why these stay wanted.** These are sequenced,
not abandoned:

- **NVLink (rows 4, and row 5's NVLink5 per-link counters).** The two Sparks link
  over ConnectX-7 RDMA, not NVLink, and each box has one GPU, so in-chassis
  NVLink topology cannot be exercised at all. The highest-priority silent-failure
  mode in this document, a Fabric Manager mismatch degrading NVLink to PCIe
  (delta 1), stays unreachable until B200. Wanted soon, B200-gated, tracked by
  #413 / #1377. Separately, the linked Sparks open a genuinely new line of work,
  **multi-node serving over RDMA**, which nothing in LLMKube does today (#1198 is
  explicitly single-node); that deserves its own issue rather than this row.
- **MIG (row 7).** GB10 does not support MIG. This is the load-bearing gap for
  the shared-fleet story: of the `gpuSharing` tiers (#1196), `shared` is validated
  live on Strix and `partitioned` is currently proven only by *negative* testing,
  that is, correctly refused on an APU. Live MIG is the last unproven tier.
  Wanted soon, B200-gated.
- **`sm_100` (all rows, by construction).** Unreachable on `sm_121` hardware.
  Wanted soon; expected roughly 30-60 days from 2026-07-31 per #1377. The
  highest-value preparation remains the #1376 harness, so the scarce B200 window
  is spent executing rather than authoring.

**Adjacent item that *is* reachable on GB10 and should not be lost:** GB10 has no
discrete VRAM (128GB unified between CPU and GPU), while the quota fairness unit
is VRAM (`vramPerDeviceGiB`). The Strix Halo APU path likely already covers this
shape; confirming that on Spark is cheap.

**Row 1's llama.cpp correction inverts on GB10.** Row 1 moved off llama.cpp
because there is no `sm_100` codegen. But llama.cpp's default arch list includes
`121a-real`, and its Blackwell paths gate on `GGML_CUDA_CC_BLACKWELL 1200` (GB10
is 1210), so llama.cpp is expected to run **natively on Spark while PTX-JIT-ing on
B200** (see delta 3). Confirm on hardware; the correction stays right for B200.

## Validation matrix

| # | Test | Status | Notes |
|---|---|---|---|
| 1 | Single-GPU small-model serve on B200 (FP16) | ⏳ blocked-by-hardware | Baseline sanity: driver, CUDA toolkit, GPU operator, and device plugin are wired. **Corrected 2026-07-31 (#1375): use vLLM, not llama.cpp.** llama.cpp has no `sm_100` codegen (see delta 3), so a llama.cpp baseline would measure the PTX-JIT Ampere/Hopper path and misreport it as a Blackwell baseline. |
| 2 | Single-GPU 8B model FP8 (E4M3) serve | ⏳ blocked-by-hardware | Existing FP8 checkpoints (Llama-3.x-FP8, Qwen2.5-FP8) load unchanged on B200. Verify `vllm/vllm-openai` image runs the FP8 path under Blackwell Tensor Core Gen-5. |
| 3 | Single-GPU 70B FP8 serve, single chassis | ⏳ blocked-by-hardware | Memory-bound; exercises HBM3e bandwidth. End-to-end `llmkube deploy` on a single B200 with a 70B-class FP8 model. |
| 4 | 8x B200 single-chassis multi-GPU sharding via NVLink5 | ⏳ blocked-by-hardware | Validate layer-based offload across 8 GPUs and confirm NVSwitch5 topology shows up correctly to the device plugin and the runtime. |
| 5 | DCGM exporter scrape with Blackwell counters | ⏳ blocked-by-hardware | **Scope corrected 2026-07-31 (#1375).** Confirm **NVLink5 per-link** (field IDs 1525-1533, DCGM 4.6.0+, entity selector `gpu_link:<gpuId>:<linkIndex>`) and `DCGM_FI_PROF_DRAM_UTIL_RATIO` (1005). **Do not test for FP4 utilization, per-die power, or absolute HBM3e bandwidth: those fields do not exist** (see delta 2). Requires a custom CSV; dcgm-exporter ships zero Blackwell counters by default. Then update the #409 dashboard. |
| 6 | Recording rules from #409 produce series under load | ⏳ blocked-by-hardware | TTFT, queue wait, request restart rate at FP8 throughput. Confirms the observability contract scales to Blackwell-class throughput. |
| 7 | MIG profile deploys | ⏳ blocked-by-hardware | **Corrected 2026-07-31 (#1375): B200 exposes 7 profiles, not 3, and is 180GB not 192GB** — `1g.23gb`(x7), `1g.23gb+me`(x1), `1g.45gb`(x4), `2g.45gb`(x3), `3g.90gb`(x2), `4g.90gb`(x1), `7g.180gb`(x1). Verify the device plugin advertises the corresponding `nvidia.com/mig-*` resources and Pods land. **NCCL is unsupported with MIG**, so instances stay single-GPU islands regardless of NVLink5. Ops landmine: on B200 with `1g.23gb`, `nvidia-smi` takes ~44s while containerd runs (NVIDIA/gpu-operator#2155) — enable MIG on a drained node. |
| 8 | NVFP4 inference | ⏳ blocked-by-hardware | **Requires vLLM >= v0.25.0** (see delta 3). **Corrected 2026-07-31 (#1375): prefer the ready-made `nvidia/*-NVFP4` checkpoints on Hugging Face** over a local conversion, so this is a serve test rather than a conversion project. Local conversion, if needed, uses `NVIDIA/Model-Optimizer` (renamed from `TensorRT-Model-Optimizer`). |
| 9 | MXFP4 inference | ⏳ blocked-by-hardware | OCP standard FP4, broader vLLM support than NVFP4. Document the per-runtime support matrix as part of the row. |
| 10 | Crashloop / OOM / NVLink-degrade operational runbooks fire correctly | ⏳ blocked-by-hardware | End-to-end exercise of the operational runbooks under `docs/operations/runbooks/` against B200 hardware. Validates that triage signals (DCGM alerts, MemoryPressure events from #390, controller logs) actually surface what an operator needs to act on. |

### Status legend

- ⏳ blocked-by-hardware: Test is scoped and ready to run; waiting on a B200 system to be reachable.
- 🟡 in progress: Test is actively being run; see linked PR or run log.
- ✅ pass: Test ran and matched expectations on the platform versions documented in the row's notes.
- ❌ fail: Test ran and surfaced a defect; row links to a follow-up issue or PR.
- 🚫 deferred: Test was explicitly deferred (not just blocked); row notes why.

## Methodology

Each row is independently runnable when hardware is reachable. The general shape:

1. Provision a single-chassis DGX B200 (or equivalent) with the platform versions documented under "Concrete deltas" below. Confirm `nvidia-smi` reports `sm_100` devices and `Fabric Manager` is healthy.
2. Install LLMKube via Helm at the version pinned in the row (default: latest released minor). Capture the install command and Helm values for reproducibility.
3. Run the row through the harness: `test/e2e/b200/run-matrix.sh --rows <n>` (usage in `test/e2e/b200/README.md`). It applies the row manifest, waits Ready, runs `llmkube benchmark -o json`, asserts the row's floor, and writes the result JSON. The preflight gate in `test/e2e/b200/lib/preflight.sh` asserts the platform floors (and the Fabric Manager exact match) before any row runs, so a row cannot silently "pass" on a PCIe-degraded or below-floor node. Attach the rest of the evidence pack (controller logs, runtime container logs, DCGM scrape sample) to the row's result directory. Rows 1-3 assert a decode floor today; rows 4-10 carry `# ASSERTIONS-DEFERRED: #1377` and their load-bearing assertions are authored in the execution pass (#1377), so a deferred row never publishes a status.
4. The harness rewrites this matrix's status cells through `test/e2e/b200/lib/capture.sh` (`cap_write_row`). That is the only writer, so published status cannot drift from a captured run. For a row the harness does not cover yet (including the deferred rows above), update this matrix by hand and file a focused follow-up issue with the captured evidence, linking both directions.

Treat each row's evidence pack as the artifact. We want the matrix to be reproducible by anyone with B200 access, not just the maintainer who ran it first.

## Concrete deltas to land before B200 production use

These are project changes the LLMKube codebase, Helm chart, or docs need to absorb. Tracked in detail in #413; sub-issues / sub-PRs link from there.

### 1. Driver, CUDA, and GPU operator floors documented

**LANDED (#1197; values corrected #1374, re-verified 2026-07-31).** These ship as
`platformFloors` in `charts/llmkube/values.yaml` and render into `NOTES.txt` at install time when
`platformFloors.show=true` (off by default, so a CPU or non-Blackwell install stays short):

- NVIDIA driver: **>= 580.173.02 (R580 LTS)**. **R570 reached end-of-life in February 2026** and must not be used; R580 LTS (EOL June 2028) is what DGX OS 7.5 ships, and any driver >= 580 covers the whole CUDA 13.x family via minor-version compatibility.
- CUDA toolkit: **12.8 minimum** (first public `sm_100` codegen); **13.3 Update 1 is the current GA line** (13.4 is developer-preview only). Note CUDA 13 dropped pre-Turing architectures.
- `gpu-operator`: **>= v26.3.3, and do NOT use v26.3.0/.1/.2** — those three unconditionally set `MOFED_ENABLED`/`GDS_ENABLED`, injecting ibverbs device nodes into every GPU container and breaking RDMA/NCCL, i.e. exactly the multi-GPU path a Blackwell fleet depends on. Also: **CDI has been the default since v25.10.0**, so stop emitting `runtimeClassName: nvidia`.
- `k8s-device-plugin`: **>= v0.19.3** (Blackwell-aware product labels).
- **Fabric Manager package version MUST match the NVIDIA driver exactly.** A mismatch silently degrades NVLink to PCIe with no clear error surface. Highest-priority silent-failure mode; runbook: [`runbooks/nvlink-degrade-to-pcie.md`](./runbooks/nvlink-degrade-to-pcie.md).

### 2. DCGM exporter floor

**Values corrected #1374 (verified 2026-07-31).**

- Floor: **`dcgm-exporter >= 4.6.0-4.8.3`**. The tag format is `<DCGM version>-<exporter version>`, so this is DCGM 4.6.0 with exporter 4.8.3. **The 3.3.x line is NOT viable on B200**: Blackwell NVSwitch telemetry requires the NVSDM backend, which is a 4.x dependency.
- **NVLink5 per-link counters are real and new in DCGM 4.6.0**: field IDs **1525-1533**, selected with the entity selector `gpu_link:<gpuId>:<linkIndex>`, plus aggregates 1200-1220 and the FEC histogram 1404-1419.
- **Three commonly-assumed Blackwell counters do not exist.** Do not build panels or matrix rows on them: there is **no FP4/NVFP4 utilization field** anywhere in DCGM (FP4 work is invisible inside the undifferentiated `PROF_PIPE_TENSOR_ACTIVE`), **no per-die power** (B200's two dies present as a single NVML device, so all power/temp is module-scope), and **no absolute HBM3e bandwidth field** (only the ratio `DCGM_FI_PROF_DRAM_UTIL_RATIO`, ID 1005 — multiply by known peak yourself). PCIe coverage is generic only (`PCIE_LINK_GEN` 237, `PCIE_CORRECTABLE_ERROR_TOTAL` 1501); there are no Gen6-specific counters.
- **dcgm-exporter ships zero Blackwell counters in its default CSV**, and `dcp-metrics-included.csv` is byte-identical to the default in its active set — a custom CSV is required. Note 4.6.0 also renamed `..._BANDWIDTH_*` to `..._THROUGHPUT_*`, and the default CSV still ships the deprecated NVLink4-era alias.
- Update the Grafana dashboard from #409 to surface the verified counters once a known-good `dcgm-exporter` version is bundled in the chart.

### 3. Runtime image bumps + sm_100 codegen

**LANDED (#1197, pins verified 2026-07-21).** Current defaults and their Blackwell status:

- `internal/controller/runtime_vllm.go`: pinned to `vllm/vllm-openai:v0.32.0` since #2212 (newest stable). Blackwell has been first-class since before the v0.20.0 floor (FA4 default on SM100, MXFP4 CUTLASS MoE per the v0.20.0 release notes); the default build ships CUDA 13 userspace, with a `v0.32.0-cu129` variant for 570-branch drivers (`runtimeImages.vllm` or `spec.image`).

  **⚠️ Do not downgrade below v0.25.0 on Blackwell.** vLLM PR #42988 (shipped in **v0.22.0**) removed the zero-initialization of the swizzled NVFP4 scale buffer. On Blackwell with `modelopt_fp4` this produces an **87-93% output-throughput collapse, truncated outputs, and 8-15x inter-token latency** — with no crash and no error, so it reads as "the GPU is slow" rather than a bug. Fixed by vllm-project/vllm#45739, first released in **v0.25.0**. **v0.22.0, v0.22.1, v0.23.0, and v0.24.0 are unsafe for NVFP4 on Blackwell.** The pinned default is above that window; anyone overriding `runtimeImages.vllm` or `spec.image` must stay >= v0.25.0. (Upstream measured the regression on B300/sm_103; the code path is not arch-gated within Blackwell, so B200 is affected on the same reasoning.)
- `internal/controller/runtime_sglang.go`: pinned to `lmsysorg/sglang:v1.0.1` since #2776 (SM100 CuteDSL kernels since v0.5.14; CUDA 13.4 + PyTorch 2.15, with `lmsysorg/sglang:v1.0.0-cu130` available for CUDA 13.0 / R580 hosts; v1.0.0+ fixes CVE-2026-15978 and CVE-2026-15977). The measurements below ran on the earlier `v0.5.15.post1` pin. First `sm_100` measurements (2026-10-12, one B200, Qwen3.8-27B-FP8): SGLang's default for Qwen3.5-family hybrids is Triton attention, 75.8 s TTFT on a 200K-token prompt against 29.2 s with `attentionBackend: flashinfer`; FlashInfer linear-attention prefill needs a CUDA 13 image. See [SGLang on Blackwell](../site/guides/sglang-blackwell.md).
- `internal/controller/runtime_tgi.go`: pinned to `:3.3.7`, the FINAL release; upstream archived the repository 2026-03-21 with no stated Blackwell support. Do not use TGI as a B200 default; prefer vLLM/SGLang.
- `internal/controller/runtime_llamacpp.go` / `deployment_builder.go`: Models declaring an NVIDIA GPU auto-divert from the CPU-only default to the CUDA image of the same llama.cpp build, `ghcr.io/ggml-org/llama.cpp:server-cuda-b11854` since #2214 (was `server-cuda-b10068`; immutable per-build tags).

  **CAVEAT, corrected 2026-07-31 (#1375): llama.cpp does not target `sm_100` at all, and building for it does not help.** `ggml/src/ggml-cuda/common.cuh` defines `GGML_CUDA_CC_BLACKWELL 1200` — that is *consumer* Blackwell — and every Blackwell tensor-core path gates on `>= 1200`. The default arch list (`75-virtual 80-virtual 86-real 89-real 90-virtual 120a-real 121a-real`) contains no `100`. So adding `100a-real` to `CUDA_DOCKER_ARCH` yields a native cubin that still compiles down the **Ampere/Hopper** path: you get no sm_100 optimization either way. (An earlier version of this doc recommended that build as a route to "peak B200 performance"; that was wrong.) On B200, llama.cpp runs via PTX JIT from `90-virtual` — functional, but it is not the recommended datacenter runtime. **Route sm_100 to vLLM or SGLang.** llama.cpp remains a strong choice for consumer Blackwell (`sm_120`, where `120a-real` is native) and CPU serving; upstream now also ships a `:server-cuda13` family (CUDA 13.3, amd64 **and** arm64) that is useful for the sm_120 and Grace tiers.
- `internal/controller/runtime_dluth.go`: pinned to `ghcr.io/defilantech/dluth-cuda-gb10` by tag and digest. **The default image serves the GB10 only**: its kernels are compiled ahead of time for compute capability 12.1 (`sm_121a`) and the server refuses any other GPU architecture at startup, so the operator constrains the default image to arm64 nodes. There is no `sm_100` build yet; on B200, build the image for that architecture (dluth's `deploy/Dockerfile.gb10` is the template) and set `spec.image` or `runtimeImages.dluth`, or route sm_100 to vLLM/SGLang.
- Fleet-wide overrides for air-gapped/mirrored registries: chart values `runtimeImages.{llamacpp,vllm,sglang,tgi,dluth}` flow to the operator's `--runtime-images` flag; an explicit `spec.image` still wins.

### 4. FP8 / FP4 quantization in the CRD

**LANDED (#1375).** `InferenceServiceSpec.VLLMConfig.Quantization` accepts
`awq;gptq;squeezellm;fp8;nvfp4;mxfp4;compressed-tensors`.

- FP8 (E4M3, E5M2) values pass through cleanly; `kvCacheDtype` separately accepts `fp8`, `fp8_e5m2`, `fp8_e4m3`, `float16` and `bfloat16` (#2191; `fp8` is vLLM's platform-resolved alias for E4M3 on CUDA).
- **`mxfp4` was added in #1375** (the OCP standard 4-bit format, with broader vLLM support than NVFP4); `nvfp4` was already present.
- The field's GoDoc records the per-runtime notes, the sm_100/sm_120 hardware requirement, and the vLLM >= v0.25.0 floor.
- Conversion paths: NVFP4 has ready-made checkpoints published under `nvidia/*-NVFP4` on Hugging Face — prefer those to a local conversion. For local conversion the tool is **`NVIDIA/Model-Optimizer`** (PyPI `nvidia-modelopt`), **renamed from `NVIDIA/TensorRT-Model-Optimizer`**; the old URL 301-redirects. MXFP4 is the OCP standard.
- Known-dead configuration as of 2026-07: DeepEP / wide-EP + NVFP4 + SwiGLU-clamp models.

### 5. NCCL version floor for multi-GPU

Document in the multi-GPU deployment guide:

- **`NCCL >= 2.25.1`** introduced Blackwell support.
- **`NCCL 2.30.x` recommended** (current line as of 2026-07-31) for NVLSTree tuning and Blackwell perf fixes.
- `NCCL 2.24` and earlier predate Blackwell support entirely; the previously-circulated "2.23 floor" is incorrect.
- **Unverified, do not repeat as fact:** an earlier revision of this doc claimed `2.25.2+` was required for GB200 MNNVL. The 2026-07-31 re-verification found **no such upstream tag** and could not corroborate the claim. Pin the GB200 MNNVL floor against NCCL's release notes at validation time.

### 6. OFED / OS floors for GPUDirect RDMA on Gen6

For the air-gapped install guide and any future multi-node sharding work:

- **DGX OS 7** (Ubuntu 24.04, kernel 6.8) is the supported OS for HGX B200; non-DGX kernel floors should be pinned against NVIDIA's GPUDirect RDMA guide at validation time.
- **`MLNX_OFED 24.10 LTS`** (final standalone release, Oct 2024) or **`DOCA-OFED`** (the supported forward path; MLNX_OFED has been EOL for new features since Jan 2025). Verify exact `DOCA-OFED` version against its release notes at validation time for ConnectX-7 / BlueField-3 GPUDirect RDMA.
- PCIe Gen6 + ConnectX-8 GPUDirect RDMA may require additional Linux kernel patches per NVIDIA's GPUDirect RDMA guide.

## Common silent-failure modes

Each of these gets a runbook entry under `docs/operations/runbooks/` (filed as part of the broader operational runbook effort, not gated on B200 hardware):

1. **Fabric Manager / driver version mismatch.** NVLink degrades to PCIe with no clear error. **Runbook: [`runbooks/nvlink-degrade-to-pcie.md`](./runbooks/nvlink-degrade-to-pcie.md) (landed #1374).** Detection: NVLink per-link throughput from DCGM (field IDs 1525-1533, DCGM 4.6.0+); alert if links stay flat under a multi-GPU load.
2. **Old base image (CUDA 12.4 or earlier) on B200.** Kernels appear to load but fall back or fail at launch. Detection: container logs around model load; capture `cuobjdump --list-elf` for the runtime image.
3. **NCCL 2.24 or earlier on Blackwell.** Lacks the NVLink5 / NVSwitch5 topology support introduced in NCCL 2.25.1; results in small-message all-reduce regressions on multi-GPU. Detection: collective benchmark in row #4 of the matrix.
4. **Old OFED on Gen6.** GPUDirect RDMA disabled silently; looks like generic network slowness. Detection: `nvidia-smi topo --matrix` plus an RDMA performance benchmark.

## What this document is NOT

- A CRD redesign for Blackwell. The existing `Hardware.GPU.Count` field is sufficient; MIG profile selection is a follow-up if matrix row 7 shows it is needed.
- A multi-node sharding plan. That is a separate larger effort.
- A claim that LLMKube is officially "Blackwell-certified." This is a validation roadmap, not a marketing claim.

## References

- Tracking issue: [#413 enterprise readiness for NVIDIA Blackwell B200](https://github.com/defilantech/LLMKube/issues/413)
- Cross-cutting issues: [#409 (recording rules + dashboard)](https://github.com/defilantech/LLMKube/issues/409), [#390 (metal-agent K8s events)](https://github.com/defilantech/LLMKube/issues/390), [#53 (air-gapped deployment)](https://github.com/defilantech/LLMKube/issues/53)
- NVIDIA: [Blackwell architecture overview](https://www.nvidia.com/en-us/data-center/blackwell-architecture/), [DGX B200 datasheet](https://www.nvidia.com/en-us/data-center/dgx-b200/)
- vLLM Blackwell support tracking: [vllm-project/vllm](https://github.com/vllm-project/vllm) (search recent issues for `Blackwell`, `sm_100`, `B200`)
