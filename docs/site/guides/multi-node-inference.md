---
title: Multi-node inference
description: Serve one model across several nodes from a single InferenceService. Covers the spec.multiNode API, per-member fabric and storage, RDMA prerequisites, failure semantics, and the measured two-Spark vLLM configuration.
---

# Multi-node inference

A model that does not fit one node can still be one `InferenceService`.
`spec.multiNode` names the nodes, the operator runs one runtime process on
each, and the processes cooperate over the fabric between them as a single
serving group. Rank 0 answers requests; the other ranks are headless workers.

This is the shape for a DGX Spark ring, for a pair of DGX B200 chassis, and
for any cluster where the weights only fit across machines. It is not a
replacement for tensor parallel inside one chassis: a model that fits eight
GPUs on one node stays a single pod with `tensorParallelSize: 8`.

Supported runtime in this release: vLLM and Dlúth.

## The spec

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: dsv4-vision-ring
spec:
  modelRef: deepseek-v4-flash-vision-exp
  runtime: vllm
  image: vllm/vllm-openai:deepseekv4-flash-vision-arm64-cu130
  resources: {gpu: 1, memory: 110Gi, cpu: "8"}   # per member
  vllmConfig:
    tensorParallelSize: 2
    enableExpertParallel: true
    kvCacheDtype: fp8_e4m3
    maxModelLen: 262144
    toolCallParser: deepseek_v4
    reasoningParser: deepseek_v4
  multiNode:
    rdmaResource: rdma/rdma_shared_device_a
    ibGIDIndex: 3
    members:
      - node: spark-3
        fabric: {address: 10.10.4.1, socketInterface: enp1s0f0np0, ibHCA: rocep1s0f0}
        modelCache: {claimName: dsv4-vision-dgx3}
      - node: spark-1
        fabric: {address: 10.10.4.2, socketInterface: enp1s0f1np1, ibHCA: rocep1s0f1}
        modelCache: {claimName: dsv4-vision-dgx1}
```

`members` is the rank order. The first entry is rank 0: it serves the
endpoint, keeps the labels the Service and the PodMonitor select on, and
carries the probes. Every other member runs `--headless` and joins the
torch.distributed rendezvous at rank 0's fabric address.

`resources` is per member. The world size is `tensorParallelSize x
pipelineParallelSize` and must equal `members x resources.gpu`: every GPU in
the group is a rank. Leave both sizes unset and the operator derives tensor
parallel across the whole group.

`toolCallParser` and `reasoningParser` are free-form values from the vLLM
image's parser registry. Setting `toolCallParser` also passes
`--enable-auto-tool-choice`, because vLLM ignores a parser without it. The two
names come from separate registries and often differ: DeepSeek V4 uses
`deepseek_v4` for both, GLM uses `toolCallParser: glm47` with
`reasoningParser: glm45`.

## Why fabric settings are per member

On a point-to-point ring every leg is its own subnet, and the same physical
cable has a different interface name and RDMA device name at each end. So
the NIC that carries the bootstrap sockets and the HCA that NCCL should use
are properties of the member, not of the service:

| Field | Becomes | Notes |
|---|---|---|
| `fabric.address` | `VLLM_HOST_IP`, and `--master-addr` for everyone when on rank 0 | required on rank 0 |
| `fabric.socketInterface` | `NCCL_SOCKET_IFNAME`, `GLOO_SOCKET_IFNAME`, `TP_SOCKET_IFNAME` | bootstrap only; data goes over RDMA |
| `fabric.ibHCA` | `NCCL_IB_HCA` | exact device (`rocep1s0f0`) or prefix (`mlx5`) |
| `ibGIDIndex` | `NCCL_IB_GID_INDEX` on every member | 3 is RoCE v2 on ConnectX-7 |
| `rendezvousPort` | `--master-port` | default 29500 |

User `env` on the service is applied after these, so an override still wins.

## RDMA prerequisites

NCCL over RoCE or InfiniBand from an unprivileged pod needs two things:
a device plugin that advertises the HCA as an extended resource, and
`CAP_IPC_LOCK` so NCCL can pin registered memory. Set `rdmaResource` to the
plugin's resource name and the operator requests one per member and adds
the capability. Members run with `hostNetwork` and `hostIPC`.

A Dlúth group's rank 0 serves its HTTP endpoint on that host network:
LLMKube passes `--listen [::]:<port>` by default (dual-stack), so on a node
with IPv6 disabled set `spec.bindAddress: 0.0.0.0`.

Check the head's log after startup. This line means RDMA is in use:

```
NCCL INFO NET/IB : Using [0]rocep1s0f0:1/RoCE
```

`NET/Socket` instead means NCCL fell back to TCP. It works, but on the
Spark ring prefill drops about 2.7x. Fix the resource, the capability, or
the GID index before benchmarking anything. NCCL prints that line only at
`NCCL_DEBUG=INFO`; at `WARN` the log is silent about the transport, so set
INFO for the first start and drop it afterwards.

## Storage

Every member needs the weights on its node. There are three ways to get them
there:

| Storage | Set | Who stages the weights |
|---|---|---|
| A ReadWriteMany class | `spec.modelCache.claimName`, or the operator's shared cache with `modelCache.accessMode: ReadWriteMany` | the operator, once for the group |
| Node-local or ReadWriteOnce, nothing staged yet | `modelCache.mode: perService` on the operator chart, and no `claimName` | the operator, once per member |
| Weights already on a claim per node | `members[i].modelCache.claimName` | you |

### Claims the operator creates per member

With `modelCache.mode: perService`, a member with no `modelCache.claimName`, in
a service with no `spec.modelCache.claimName`, gets a claim named
`<service>-mn-<rank>-model-cache`. It follows the same rules as a single-node
service's claim: ReadWriteOnce, sized by `spec.modelCache.size` or the
operator's default, on `spec.modelCache.storageClassName` or the operator's
class, and deleted with the service. The weights are then staged in one of two
ways:

- **By default** each member's own init container downloads them, in parallel.
  The group is Ready once the slowest member is done.
- **With `spec.modelCache.prefetch: true`** one prefetch Job per member stages
  its claim first, and no member pod exists, or holds a GPU, until every claim
  is staged. The Job runs on the member's node whatever the Model's
  `prefetchNodeSelector`, `prefetchAffinity` and `prefetchTolerations` say.

Members set `spec.nodeName`, which skips the scheduler, and a
`WaitForFirstConsumer` claim (`local-path`, most cloud disks) is bound by the
scheduler. So without a prefetch the operator first runs a short pod,
`<service>-mn-<rank>-bind`, that is scheduled onto the member's node to bind the
claim, and deletes it before it creates the members. Until then
`MultiNodeGroupReady` has reason `BindingClaims` and names each unbound claim,
with the scheduler's message if the pod cannot be placed. Use a
`WaitForFirstConsumer` class: an `Immediate` one picks a node before the
operator can say which.

A claim stays on the node it was created for. If you move a rank to another
node, or reorder `members`, the service goes to `Failed` and names the claim,
because the operator does not delete staged weights. To move it, set
`spec.suspend: true`, delete the claim, and set `suspend` back to `false`; the
new claim is staged from scratch.

### Claims you stage yourself

`members[i].modelCache.claimName` replaces the claim in that member's pod. Such
claims are user-owned and must exist before the service is created; a missing
one fails the service with a message naming the member. No prefetch covers them,
so `spec.modelCache.prefetch: true` on a group with one is refused.

The operator swaps only the claim name, never the path, so the Model's path
inside the claim must be identical on every member. Two things bite here.
Weights staged by the Hugging Face hub live under
`models--<org>--<name>/snapshots/<hash>/`, where every file is a relative
symlink into `../../blobs/`; a volume rooted at the snapshot directory
mounts none of those targets and vLLM reports no configuration file. Root
the volume at the `models--<org>--<name>` directory and use
`pvc://<claim>/snapshots/<hash>` as the Model source. And a node that holds
a plain directory needs the same relative path, which a relative symlink
inside the volume root provides (`snapshots/<hash> -> ../<dir>`); a symlink
to a path outside the volume root dangles the same way.

## Node memory before boot

On a unified-memory host such as a DGX Spark, host RAM is GPU memory. Staging
a checkpoint leaves most of it as page cache, and a vLLM group whose KV cache
is pinned with `--kv-cache-memory-bytes` skips memory profiling, so nothing
notices that the cache is in the way until the allocator runs out.
`spec.multiNode.memory` has the operator clear it on every member, on every
boot:

```yaml
  multiNode:
    memory:
      dropPageCacheBeforeBoot: true
      sysctls:
        vm.min_free_kbytes: "1048576"
        vm.watermark_scale_factor: "200"
```

Either field adds one init container, `multinode-memory-prep`, after the
init containers that stage the weights of every member pod: it runs after the
member's weights are staged and right before its runtime starts (only the
guard sidecar of the next section, when set, is placed after it). It writes the sysctls first, then
syncs and drops the page cache, and prints each value before and after:

```bash
kubectl logs <service>-mn-0 -c multinode-memory-prep
```

What to know before turning it on:

- **It is privileged.** `/proc/sys` is writable only in a privileged
  container, so the namespace's Pod Security level must allow privileged
  pods (a multiNode group already needs `hostNetwork` and `hostIPC`). Anyone
  who may create an InferenceService in that namespace can set these fields.
- **The writes are node-wide and stay.** The sysctls are not restored when
  the group is deleted, and they affect every pod on the node. The drop
  empties the page cache for everything on the node, which is why it suits a
  node dedicated to the group.
- **It runs as root.** The prep is uid 0, so it cannot be combined with
  `podSecurityContext.runAsNonRoot: true`; the kubelet refuses to start it.
  The cache prep has the same limit.
- **The init container image must have a shell.** The prep uses the
  operator's `--init-container-image` and needs `sh`, `awk`, `tr` and `sync`
  from it. The default curl image has them; a distroless mirror does not.
- **Only `vm.*` names with integer values** are accepted, at most 16. The API
  server rejects anything else.
- **A name the node's kernel does not have stops the boot.** The prep fails on
  the first sysctl it cannot write and the member never starts its runtime,
  so check the names against `sysctl -a` on the member nodes first.
- **Changing the block recreates the group**, like any other member change.
  Adding it to a serving group is a restart; a group without the block is
  untouched by an operator upgrade.
- **It covers boot, not serving.** A page cache that regrows under load is
  what the next section's guard is for.

## Node memory while serving

The page cache can regrow after boot: a runtime that reads rows from weights
on disk (DeepSeek-V4.1's Engram tables) refills it while it serves. Two more
fields keep MemFree in check for as long as the member runs:

```yaml
  multiNode:
    memory:
      flushBelowMemFree: 4Gi       # drop the page cache when MemFree falls below this
      suspendBelowMemFree: 8Gi     # suspend the group once if MemFree stays below this
```

Either field adds a sidecar, `multinode-memory-guard`, to every member pod:
a native sidecar (an init container with `restartPolicy: Always`) placed after
the prep, so it starts once the weights are staged and runs beside the
runtime. Native sidecars need Kubernetes 1.29 or newer; on an older cluster,
or with the `SidecarContainers` feature gate off, the guard is an ordinary
init container that never finishes and the members stay in `Init`. Every
2 seconds it reads `/proc/meminfo`:

- **Flush.** When MemFree is under `flushBelowMemFree`, more than 512 MiB is
  page cache, and the last drop was at least 5 seconds ago, it syncs and drops
  the page cache. Page cache here is `Cached` minus `Shmem`: `Cached` also
  counts tmpfs and shared memory (a memory-backed `emptyDir`, `/dev/shm`),
  which a drop cannot free.
- **Guard.** When MemFree stays under `suspendBelowMemFree` for 10 seconds,
  it drops once more, unless a drop already ran in the last 5 seconds. If
  MemFree is still under, it writes the reason to its termination message and
  exits 42. The operator sees that exit on a group that has formed, sets
  `spec.suspend: true` on the InferenceService, records a
  `MultiNodeMemoryGuardSuspended` Warning event with the member, the node and
  the measured MemFree, and counts it in
  `llmkube_multinode_guard_suspends_total`. The group is then deleted the usual
  suspend way. Set `spec.suspend` back to `false` to start it again; the guard
  is armed again on the new members.

**Set the suspend floor above the kernel's high watermark.** The kernel
starts reclaiming at its watermarks, not at zero, and a node that is near the
high watermark with nothing left to reclaim (no page cache, no swap) stalls:
on a DGX Spark with `vm.min_free_kbytes: "1048576"` and
`vm.watermark_scale_factor: "200"` the watermarks are about 1, 3.5 and 6 GiB,
and a node squeezed to 6.4 GiB MemFree stopped answering its kubelet. The
guard's loop stalls with the node, so a floor at or under the high watermark
fires late: in that test it took about 3 minutes, not 10 seconds. Read the
watermarks on a member node (`grep -E 'min|low|high' /proc/zoneinfo`, in
pages; `getconf PAGESIZE` gives the page size, 4 KiB on most kernels, 16 or
64 KiB on some arm64 ones) and leave a few GiB above `high`. The floor may
be higher than `flushBelowMemFree`: the guard drops the page cache itself
before it decides, so a dip that page cache explains (a model load) does not
suspend the group.
With the floors that way round, that drop is the one you will see in the log:
whenever MemFree has been under the suspend floor for about 10 seconds the
guard drops the cache, and `flushBelowMemFree` only adds an immediate drop
further down.

**The guard is armed during the weight load.** The group counts as formed once
every member's runtime container is running, which is before the runtime has
loaded its weights. From then on a guard exit suspends the group, so a load
that leaves MemFree under the floor even after a drop is suspended, not
retried. On the three-Spark ring the load dips under an 8 GiB floor three to
five times per member (about 35 GiB of page cache from reading the weights);
each time the guard's drop brings MemFree back above 30 GiB and nothing is
suspended. An exit from before the group formed is ignored.

**With GitOps, a guard suspend can be undone at once.** The guard stops the
group by writing `spec.suspend: true`. A GitOps tool that self-heals and has
`suspend: false` (or no `suspend`) for this service in Git writes it straight
back: the group loads again, can trip again, and none of that counts against
the recreate bound, because a suspend is not a failure. Either leave
`spec.suspend` out of what the tool manages for this service (Argo CD
`ignoreDifferences` on `/spec/suspend` together with the sync option
`RespectIgnoreDifferences=true`, without which a sync still applies the Git
value; or drop the field from the manifest under Flux's server-side apply),
or alert on the `MultiNodeMemoryGuardSuspended` event and on
`llmkube_multinode_guard_suspends_total` so a loop is noticed.

Every drop is one log line with MemFree and Cached before and after:

```bash
kubectl logs <service>-mn-1 -c multinode-memory-guard
```

The same rules as the prep apply: the sidecar is privileged and root, uses the
operator's `--init-container-image` (it needs `sh`, `awk`, `date`, `sleep` and
`sync`), its drops are node-wide, and changing either field recreates the
group. Set `flushBelowMemFree` alone for a flusher that never suspends; leave
a field out to turn that half off (the API server rejects `"0"` and anything
under `1Mi`). A suspend floor above what the node can ever have free suspends
the group shortly after every start. Per-member MemFree is not exported by the
operator; `node_memory_MemFree_bytes` from node-exporter has it.

**A guard restart shows on the pod.** The guard is the one container of a
member whose restart does not recreate the group, so `RESTARTS` on a member
can be above 0 with the guard set. While the kubelet restarts it the pod is
not Ready, because a pod is Ready only when its sidecars are: on rank 0 that
takes the head out of the Service for those seconds. The head's 30 minute
deadline is then counted from the guard's exit, not from the runtime's start,
so one restart does not recreate a group that has served for hours, and a
guard that never comes back still does.

**Who can exec into a member is root on its node.** The prep is a privileged
container that runs for seconds. The guard is a privileged root container with
a shell that runs for as long as the pod does, so `pods/exec` on a member pod
of a group with the guard is root on that node. Grant `pods/exec` in a
namespace that runs such groups accordingly; see
[Multi-tenancy](https://github.com/defilantech/LLMKube/blob/main/docs/operations/multi-tenancy.md#inferenceservice-rights-and-pod-security).

## Failure semantics

The group is Ready only when every member is Running and rank 0 passes its
readiness probe. Any member that fails, restarts, is terminating, or carries
a stale spec deletes the whole group, and the next reconcile recreates it.
A rank 0 that stays Running but not Ready for 30 minutes counts as failed.
There is no rolling replacement: the ranks share one process group, so a
partial group cannot serve, and a recreate costs a full weight load on every
member (two to eight minutes measured on the Spark ring).

Any change to `spec.multiNode`, the model, the image, or the runtime config
recreates the group as well. `replicas` must be 1 or unset; autoscaling does
not apply. A `spec.autoscaling` block on a multiNode service is ignored: the
operator creates no HorizontalPodAutoscaler for it, deletes one it created
earlier, and reports `AutoscalingReady=False` with reason
`UnsupportedForMultiNode` without failing the service.

### Bounded recreates

A recreate replaces every member pod, so the kubelet never gets to put a
crashing container into `CrashLoopBackOff`, and the member pods show
`RESTARTS 0` (the memory guard sidecar aside, see "Node memory while
serving"). The operator keeps the count instead, in
`status.multiNode.recreates`, and bounds it:

- A member failure (a runtime restart, a failed pod, an init container loop,
  or a rank 0 that is not Ready inside its 30 minute budget) tears the group
  down and counts as one failure. A spec change or a deleted member pod does
  not count.
- The group is recreated after a backoff: 30 seconds after the first failure,
  doubling for each further consecutive failure, capped at 5 minutes. While
  it waits the `MultiNodeGroupReady` condition has reason `BackOff`.
- The fourth consecutive failure (after three recreates) is terminal. The
  group is deleted and not recreated, the service goes to phase `Failed`, and
  the `Degraded` condition names the member and carries the failure.
- The count resets once the group has stayed Ready for 10 minutes, so a node
  reboot or a one-off OOM kill that recovers on retry never adds up to a
  failure. Changing the spec also starts a fresh count.
- To retry a `Failed` group without changing the spec, set `spec.suspend:
  true` (or `replicas: 0`) and then back.

Every counted failure also records a `MultiNodeGroupRecreating` Warning event
on the InferenceService, and reaching the bound records
`MultiNodeGroupFailed`, so `kubectl describe isvc` shows the history even
though the pods it describes are gone:

```yaml
status:
  phase: Failed
  multiNode:
    recreates:
      count: 4
      reason: MemberRestarted
      message: >-
        dsv41-ring-mn-0 restarted 1 time(s) (container vllm exit 1 Error:
        ...ValueError: No available memory for the cache blocks. Try
        increasing gpu_memory_utilization when initializing the engine....)
```

The failure message is an excerpt of the container's termination message,
which for a member is the end of its log. The excerpt is the first exception
line in it (the root cause of a Python traceback comes before the exceptions
that wrap it and before the shutdown warnings that end the log), else the
first line that reports an error, else the start and end of the message.

Status shows each rank:

```yaml
status:
  multiNode:
    size: 2
    readyMembers: 2
    members:
      - {rank: 0, node: spark-3, pod: dsv4-vision-ring-mn-0, phase: Running, ready: true}
      - {rank: 1, node: spark-1, pod: dsv4-vision-ring-mn-1, phase: Running}
  conditions:
    - type: MultiNodeGroupReady
      status: "True"
      reason: AllMembersRunning
```

Member pods are named `<service>-mn-<rank>` and carry the labels
`inference.llmkube.dev/multinode-group` and
`inference.llmkube.dev/multinode-rank`.

## Measured configurations

Two DGX Sparks (GB10, 121 GiB usable each) over one ConnectX-7 RoCE leg,
2026-09-02, single-stream agentic prompts:

| Model | Topology | Prefill tok/s | Decode tok/s |
|---|---|---|---|
| DeepSeek-V4-Flash-Vision-Exp (MXFP4) | vLLM TP2 + expert parallel | 2,089 | 24.0 |
| DeepSeek-V4-Flash-Vision-Exp, DSpark draft k=3 | vLLM TP2 + expert parallel | 2,047 | 39.1 |
| Qwen3.8-Flash-Next (NVFP4), MTP k=3 | vLLM TP2 + expert parallel | 2,789 | 48.1 |
| DeepSeek-V4-Flash (MXFP4) | llama.cpp RPC, two nodes | 357 | 19.4 |

The same model as an operator-managed `multiNode` group, benchmarked from
inside the cluster (median of three 3.7k-token prompts, then one 26k-token
prompt):

| Group configuration | Prefill tok/s (3.7k / 26k) | Decode tok/s (3.7k / 26k) | KV cache tokens |
|---|---|---|---|
| vLLM TP2 + expert parallel | 1,870 / 1,915 | 25.3 / 25.0 | 1,768,361 |
| plus DSpark draft k=3 | 1,820 / 1,888 | 37.0 / 39.4 | 1,132,222 |
| plus DSpark and `maxNumBatchedTokens: 8192` | 2,107 / 1,985 | 37.3 / 38.0 | 333,071 |

Two things to take from that table. The draft is where the win is for a
single agentic stream: decode rises by half for a third of the KV cache. And
the prefill chunk size is a trade, not a free setting: 8192-token chunks
match the hand-tuned prefill number but cost another 800k tokens of cache,
which decides how many long-context requests can run at once. The group
recreates in four to five minutes when a member dies, measured by deleting
the worker pod by hand.

Cross-node tensor parallel beat pipeline parallel on decode and tied it on
prefill; both models refuse pipeline parallel anyway. Three nodes did not
help single-stream latency: the third node adds a hop without adding work
per token.

For a pair of DGX B200 chassis the same spec reads `tensorParallelSize: 8`,
`pipelineParallelSize: 2`, two members with `ibHCA: mlx5` and `resources:
{gpu: 8}`.

## Three-Spark ring

Three DGX Sparks cabled directly (Port0 of each to Port1 of the next, NVIDIA's
`connect-three-sparks` playbook) form three point-to-point legs and no switch.
Its default leg addresses sit in 192.168.0.0/24 to 192.168.5.0/24; if the
management LAN is 192.168.1.0/24, as in the sample, move the legs elsewhere
(this lab uses 10.10.0.0/30 to 10.10.5.0/30) before the bootstrap can even
start. That changes two things about `spec.multiNode` that the field comments
state too gently.

**`fabric.address` is the bootstrap plane, and on a ring no fabric address
will do.** Rank 0's address is what every other rank dials for the torch
rendezvous, and each rank's address becomes its `VLLM_HOST_IP`. On a ring each
/30 is reachable from one neighbour only, so use the management IP and name
the management NIC in `socketInterface`. Bandwidth is irrelevant here; the
bootstrap is a handful of small messages.

**`ibHCA` is the data plane and takes a comma list.** List every ConnectX port
on the member (a Spark has four, named rocep1s0f0, rocep1s0f1, roceP2p1s0f0
and roceP2p1s0f1: two ConnectX controllers with two ports each) and set
`NCCL_IB_SUBNET_AWARE_ROUTING=1` in `spec.env`. NCCL >= 2.30 then picks, per
peer, the local port whose subnet matches that peer's. Without it NCCL assigns
the NIC by channel index on both ends of every link, and a P0->P1 ring is an
odd cycle that no index assignment can satisfy: every channel is wrong on one
end and the group dies with `ncclSystemError` during channel setup.
`NCCL_IB_MERGE_NICS=0` and `NCCL_NET_PLUGIN=none` complete NVIDIA's ring
environment; do not set `NCCL_IB_ADDR_RANGE` or `NCCL_CROSS_NIC`.

Measured 2026-09-13 with a 256 MB all-reduce over three ranks: 23.2 GB/s bus
bandwidth on the ring (11.3 GB/s for two ranks on one leg; 7.9 GB/s with
NCCL's Socket transport routed over the same legs, the fallback if RDMA is
unavailable). The full serving example, DeepSeek-V4.1-Flash EXL3 3.5bpw at
TP3, is
`config/samples/inferenceservice_multinode_vllm_three_sparks_ring.yaml`, with
its Model and the two checkpoint-side Jobs (the TP3 `config.json` edit, and a
page-cache drop before the group boots) next to it. The build write-up for it,
with the hardware table, the Engram-on-disk step and the failures in order, is
[DeepSeek-V4.1-Flash EXL3 on three DGX Sparks in a ring](../labs/deepseek-v41-flash-exl3-three-sparks-ring);
this guide stays the API reference, that page is the recipe.
Text-only, single stream,
on that ring: prefill 1,094 to 1,334 tok/s from 3.4k to 49.8k prompt tokens,
decode 26.5 tok/s without speculative decoding and 31 to 35 tok/s with DSpark
k=5 (65 tok/s on code, 1.5x across a mixed set; block verification is
lossless). The sample runs DSpark k=5 with a 131,072-token context and four
sequences, which leaves a KV pool of about 356,000 tokens at
`gpuMemoryUtilization: 0.78`.

Five operational notes from bringing it up: every member needs all 54
checkpoint files locally, including the two 101 GB Engram tables the runtime
reads from NVMe; a claim the operator must stage into has to be a pre-bound
static `local` PV (the members are placed with `nodeName`, so a
WaitForFirstConsumer class never binds); and after a large stage, drop the
page cache on each member before the group boots
(`multiNode.memory.dropPageCacheBeforeBoot`, see
[Node memory before boot](#node-memory-before-boot)), or the worker
refuses to start with CUDA-free below `gpuMemoryUtilization` x total. Turn
swap off on every member first (`sudo swapoff -a`): an overrun then OOM-kills
the worker, which the operator restarts, where a swapping node pages kubelet
out and needs a power cycle; and use an image that pre-warms its JIT kernels,
because compiling a cutlass GEMM on the serving node costs about 6 GB of host
RAM per nvcc process on top of 79.5 GiB of pinned weights.

## Limits in this release

- vLLM only. llama.cpp RPC members are the next runtime; the manual pattern
  is in the two-Spark runbook until then.
- One group per service; no autoscaling; recreate is the only update strategy.
- Members take an existing claim; the operator does not stage weights per
  member yet.
- The stock DeepSeek-V4-Flash-Vision image needs a FlashInfer prefill patch
  on GB10 until it ships upstream; the LLMKube runtimes image carries it.
