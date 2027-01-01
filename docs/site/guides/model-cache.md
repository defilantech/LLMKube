---
title: Model cache and node-local storage
description: Choose shared, per-service, or pre-provisioned model storage, including strict-taint GPU nodes.
---

# Model cache and node-local storage

LLMKube downloads a remote Model through the `model-downloader` init
container in the inference pod. Persistent caching controls which PVC that
init container and the serving container mount.

## Cache modes

| Cluster/storage topology | Configuration |
| --- | --- |
| Single node | `shared` with the default RWO storage |
| Multi-node with RWX | `shared` with `accessMode: ReadWriteMany` and an RWX StorageClass |
| Multi-node without RWX, compatible topology-aware provisioner | `perService` |
| Strictly tainted node with unsuitable dynamic provisioner | Pre-provision a node-aligned PVC and set `spec.modelCache.claimName` |
| Mixed node types where the default class cannot attach everywhere | Set `spec.modelCache.storageClassName` per InferenceService |
| Small and large models in `perService` mode | Set `spec.modelCache.size` per InferenceService or Model |

`shared` is the default. A single cluster-wide PVC named `llmkube-model-cache`
is created (or reused if it already exists). When using an RWO storage class,
the shared claim binds to one node, so all inference pods scheduling onto that
PVC must land on the same node.

`perService` creates a dedicated PVC named `<inferenceservice>-model-cache` for
each InferenceService. Each per-service PVC uses RWO semantics and relies on the
StorageClass's `WaitForFirstConsumer` volume binding behavior to bind on the
node where the inference pod schedules. This avoids cross-node shared-RWO
affinity but does not affect external provisioner helper pods (see below).

### Per-service storage class

The cache class is an operator-wide choice (`modelCache.storageClass`), but an
InferenceService can override it for the claim the operator creates for it:

```yaml
spec:
  modelCache:
    storageClassName: local-path
```

The field chooses the class of the claim the operator creates; the class of
an existing claim never changes. In `shared` mode the first creator picks the
namespace's class, and in `perService` mode an edit to the field on a service
whose claim already exists is ignored. Either case raises a
`ModelCacheStorageClassIgnored` warning; delete the claim to reprovision on
the requested class. The field cannot combine with `claimName` (the claim is
user-owned) or `persistence: Ephemeral` (no PVC is created). There is no
allowlist of storage classes: anyone who can edit an InferenceService can
pin its cache claim to any storage class in the cluster.

### Per-service cache size

In `perService` mode an InferenceService, or the Model it references, can
size the claim the operator creates for it in place of the chart's
`modelCache.size` (`--model-cache-size`):

```yaml
spec:
  modelCache:
    size: 1Gi
```

The size order is `spec.modelCache.size`, then the operator's
`--model-cache-size`, then 100Gi. When the claim already exists with a smaller
request, the operator raises the request once the claim is Bound, and the
StorageClass expands the volume if it sets `allowVolumeExpansion: true`. For a
class that does not allow expansion the API server rejects the request, the
operator raises a `ModelCacheResizeRejected` warning, and the service keeps
the claim as it is.
A smaller size never shrinks a claim. In `shared` mode the field is ignored
with a `ModelCacheSizeIgnored` warning, since one claim serves every service.
The field cannot combine with `claimName` or `persistence: Ephemeral`.

## Persistent runtime compile caches

After the weights load, a vLLM or SGLang start spends minutes compiling and
autotuning kernels, and writes the result inside the container, so every new
pod repeats the work. `spec.modelCache.runtimeCache` keeps those caches on the
model cache claim instead:

```yaml
spec:
  modelCache:
    runtimeCache:
      enabled: true
```

A runtime with no built-in list of cache variables opts in with `mountPath`:
the operator mounts and creates the per-service directory there, and you point
the image at it with `spec.env` or the image's own configuration. A
`generic`, TGI or PersonaPlex service needs `stageModel: true` beside it:
those runtimes stage nothing by themselves, so without it the pod mounts no
cache claim. `mountPath`
defaults to `/runtime-cache`; built-in runtimes may set it too, and their
variables then name paths under it.

```yaml
spec:
  runtime: generic
  stageModel: true
  env:
    - name: HOME
      value: /state
  modelCache:
    runtimeCache:
      enabled: true
      mountPath: /state
```

Where the runtime cache is applied, the pod mounts
`_runtime-cache/<namespace>/<name>` from the cache claim, read-write, at
`/runtime-cache` (or at `mountPath`), beside the read-only `/models` mount. The directory is per
InferenceService and is never shared: these caches hold compiled objects the
runtime loads, so two services must never write to one. It counts against the
claim's size alongside the weights, and the operator never deletes it.

The caches are relocated with the runtime's own environment variables. With a
`mountPath`, every path below is relative to it instead of to
`/runtime-cache`; a runtime that opted in with `mountPath` gets no variables
at all, only the mount:

| Runtime | Variable | Cache under `/runtime-cache` |
| --- | --- | --- |
| vLLM | `VLLM_CACHE_ROOT` | `/runtime-cache/vllm` |
| vLLM | `TRITON_CACHE_DIR` | `/runtime-cache/triton` |
| vLLM | `TILELANG_CACHE_DIR` | `/runtime-cache/tilelang` |
| vLLM | `TORCHINDUCTOR_CACHE_DIR` | `/runtime-cache/torchinductor` |
| vLLM | `FLASHINFER_WORKSPACE_BASE` | `/runtime-cache/flashinfer`; FlashInfer appends `/.cache/flashinfer` to the base it reads, so its files land in `/runtime-cache/flashinfer/.cache/flashinfer` |
| SGLang | `SGLANG_CACHE_DIR` | `/runtime-cache`; every third-party cache SGLang routes lands under it |

The operator creates the directory with one root init container,
`runtime-cache-prep`, which `mkdir -p`s the per-service directory and each
declared cache directory and then chowns and chmods those paths only, never
recursively, so a restart does not walk a cache that keeps growing. The prep
hands the directory to the operator's `fsGroup` (or, with `--default-fsgroup=0`,
to the downloader's uid with group `0`). A pod whose own
`podSecurityContext` sets no `fsGroup` is added to that group through
`supplementalGroups`, on the pod only, so the serving container can write the
directory. With `--default-fsgroup=0` nothing is added, and the directory is
then writable only for a serving process that runs with group `0`, the
convention `model-cache-prep` uses.

With `--model-cache-prep=never` there is no `runtime-cache-prep`: kubelet
creates the directory for the mount, and on the storage `never` requires (one
that applies the pod's `fsGroup`) it takes the volume root's group and setgid
mode, so the serving container can write it.

Three overrides, in the order they win:

- a `spec.env` entry naming one of the variables above: your value is used;
- a volume in `spec.extraVolumeMounts` mounted exactly at one of the runtimes'
  default cache paths (`/root/.cache/vllm`, `/root/.triton/cache`,
  `/root/.tilelang/cache`, `/tmp/torchinductor_root`,
  `/root/.cache/flashinfer`, `/root/.cache/sglang`): that one cache is left
  alone and the others are still relocated. A mount above one of them, such as
  an emptyDir at `/tmp` or at `/root/.cache`, does not take the cache over;
- a volume in `spec.extraVolumeMounts` at `/runtime-cache` (or at your
  `mountPath`): the operator adds
  nothing, no mount, no variables and no init container.

The field applies to vLLM and SGLang, and to any other runtime that opts in
with a `mountPath`, and only where the pod mounts a
writable cache claim. Everywhere else it is reported as ignored with a
`RuntimeCacheUnsupported` warning event: a runtime with no persistent compile
cache and no `mountPath` (llama.cpp and TGI need none), a Metal Model (no serving container to
keep a cache from), a pre-staged `pvc://` or `oci://` source,
`spec.skipModelInit`, caching disabled on the operator, or `persistence:
Ephemeral`. With `--model-cache-prep=never` a pod that gets no `fsGroup` (its
`podSecurityContext` sets none, or it has none and `--default-fsgroup=0`) is
declined with `RuntimeCacheNeedsPrepare`, because the directory kubelet
creates would stay root-owned. A cache claim that offers no writable access
mode (only `ReadOnlyMany`) is declined with `RuntimeCacheClaimReadOnly`, and a prefetched service whose own
`podSecurityContext.fsGroup` differs from the operator's group is declined
with `RuntimeCacheFSGroupMismatch`: the prefetch writes the claim in the
operator's group, and mounting it writable for the runtime cache would make
kubelet re-own every staged file on each pod start. Remove that `fsGroup`, or
set it to the operator's group; with `--default-fsgroup=0` there is no
operator group to set it to, so any `fsGroup` of the service's own is
declined. A Model that is not Ready yet and has no cache key is skipped
silently; a Ready Model with no cache key is declined with
`RuntimeCacheUnsupported`, because the pod mounts no cache claim and the
caches stay in the container's writable layer, which dies with the pod.
`persistence: Ephemeral` cannot carry
`enabled: true` without `storage`: the API server rejects that pair.

Two replicas of one service share that one directory. On a node-local locking
filesystem such as BlobFuse, locks do not exclude across nodes (the downloader
documents the same hazard), so two replicas on different nodes can compile the
same kernel at once. torch.compile's Inductor cache writes each entry to a
temporary file and renames it into place, but vLLM writes its own compile
cache files under `/runtime-cache/vllm` in place, among them
`vllm_compile_cache.py`, its index of compiled graphs.
A pod killed while writing it can leave the file truncated, and vLLM then
fails every start that reads it until the file is removed (see below). A
`ReadWriteOnce` claim limits the cache to a single node's pods in any case,
because the volume binds on one node.

`llmkube cache clear` leaves the directory alone: it deletes only the
cache-key directories the operator writes and reports `_runtime-cache` as
`left ... (not a cache key directory)`.

### Resetting a service's runtime cache

The operator never deletes the directory. To start a service's caches over (a
truncated file, or stale entries after a runtime upgrade), suspend the
service, wait for its Pods to be gone, delete its directory from the claim, and
resume it. Suspend, not `replicas: 0`: it scales the workload to zero even when
an HPA (`spec.autoscaling`) or a ModelPool manages the replica count, and
resuming restores the service's own count. `<claim>` is
`llmkube-model-cache` in `shared` mode, `<name>-model-cache` in `perService`
mode, the service's `spec.modelCache.claimName`, or `<name>-runtime-cache`
with `runtimeCache.storage`:

```bash
kubectl -n <namespace> patch inferenceservice <name> --type merge -p '{"spec":{"suspend":true}}'
kubectl -n <namespace> wait --for=delete pod -l inference.llmkube.dev/service=<name> --timeout=10m
kubectl -n <namespace> run runtime-cache-reset --rm -i --restart=Never --image=busybox:1.37.0 \
  --overrides='{"spec":{"containers":[{"name":"runtime-cache-reset","image":"busybox:1.37.0","command":["rm","-rf","/cache/_runtime-cache/<namespace>/<name>"],"volumeMounts":[{"name":"cache","mountPath":"/cache"}]}],"volumes":[{"name":"cache","persistentVolumeClaim":{"claimName":"<claim>"}}]}}'
kubectl -n <namespace> patch inferenceservice <name> --type merge -p '{"spec":{"suspend":false}}'
```

For a `multiNode` service, wait on `-l inference.llmkube.dev/multinode-group=<name>`
instead: only rank 0 carries the service label.
The pod runs as root, so it can delete the directory whichever user and
group own it. The first start afterwards compiles from scratch.

### A claim of its own

`runtimeCache.storage` keeps the per-service directory on a claim of its own
(#2635), so a full runtime cache cannot block the weights and the weights
cannot block the cache. The operator creates `<name>-runtime-cache`,
`ReadWriteOnce`, with the requested `size` and `storageClassName` (the
cluster default when unset; `--model-cache-storage-class` does not apply), and
owner-references it to the InferenceService, so it is deleted with the
service. `size` is required and must be a positive quantity.

```yaml
spec:
  modelCache:
    runtimeCache:
      enabled: true
      storage:
        storageClassName: local-path
        size: 1Gi
```

- The pod mounts the same `_runtime-cache/<namespace>/<name>` subdirectory at
  the same path (`/runtime-cache`, or `mountPath`) with the same variables,
  from the new claim instead of the model cache claim. `runtime-cache-prep`
  and the `--model-cache-prep=never` rule work as above, against the new
  claim.
- A larger `size` grows a Bound claim, as `modelCache.size` does: a class
  without `allowVolumeExpansion` rejects it with a `RuntimeCacheResizeRejected`
  warning and the claim keeps its size; a smaller `size` never shrinks it.
- The claim does not depend on how the weights are stored, so the declines
  that come from the model cache claim do not apply: `pvc://` and `oci://`
  sources, `skipModelInit`, a runtime that stages no model (no `stageModel`
  needed), caching disabled on the operator, `persistence: Ephemeral`, a Model
  with no cache key, a read-only cache claim, and the prefetched `fsGroup`
  mismatch. A prefetched claim stays read-only.
- A `ReadWriteOnce` claim serves one pod, so a service that can run more than
  one (`replicas` above 1, `autoscaling.maxReplicas` above 1, or `multiNode`)
  is declined with a `RuntimeCacheUnsupported` warning, suspended or not. The
  whole runtime cache is then dropped; it does not fall back to the model
  cache claim.
- A name already taken declines it the same way: a `<name>-runtime-cache`
  claim the service does not own, or an `extraVolumes` entry named
  `runtime-cache`. The operator never changes a claim it does not own and
  checks it again every two minutes, so deleting it is picked up; one already
  being deleted, such as a recreated service's old claim, is retried every
  10 seconds.
- The operator creates the claim only for a request it applies: a declined,
  disabled or taken-over request provisions nothing. Removing `storage`,
  setting `enabled: false` or going above one replica unmounts the claim but
  keeps it until the service is deleted.
- A changed `storageClassName` does not change an existing claim: the class
  is immutable, so the operator warns with `RuntimeCacheStorageClassIgnored`.
  Delete the claim to recreate it with the new class.
- A service with a GPU replaces its pod before starting the new one, so the
  old pod releases the claim first. One without a GPU gets the Deployment default,
  `RollingUpdate`, which keeps the old pod until the new one is Ready: a new
  pod scheduled on another node can then hang on a `Multi-Attach` error.
- `storage` is supported on the InferenceService only; a Model rejects it.

## Strictly tainted GPU nodes

When a GPU node carries a hard `NoSchedule` taint, dynamic provisioning can
fail for reasons unrelated to the inference pod's tolerations. The safest
approach is to pre-provision a PVC bound to the tainted node and reference it
through `spec.modelCache.claimName`.

The inference pod already receives the GPU toleration derived from the Model's
`hardware.gpu` configuration. The `model-downloader` runs as an init container
in that same pod, so a pre-existing PVC does not require a separate download
Job.

The claim must already exist and be node-aligned by the cluster administrator's
storage setup. `claimName` is user-owned: LLMKube mounts it through the same
prep and download init containers as the built-in cache, but never creates,
mutates, or deletes it. If the named PVC is missing, the InferenceService is
marked Degraded rather than silently falling back to the shared cache.

Example with an AMD GPU node:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: amd-vulkan-model
spec:
  source: https://huggingface.co/bartowski/Llama-3.2-3B-Instruct-GGUF/resolve/main/Llama-3.2-3B-Instruct-Q4_K_M.gguf
  format: gguf
  hardware:
    gpu:
      enabled: true
      count: 1
      vendor: amd
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: amd-vulkan-service
spec:
  modelRef: amd-vulkan-model
  modelCache:
    claimName: gpu-node-model-cache
  resources:
    gpu: 1
```

The `source` URL above is an example. Replace it with an allowlisted, reachable
model source for your environment. This manifest does not create the PVC — the
PVC named `gpu-node-model-cache` must be pre-provisioned by the cluster
administrator and bound to a node that matches the GPU taint topology.

**Note:** `claimName` is ignored for `pvc://` model sources because those
weights are already staged on the cluster and mounted read-only; no download
occurs.

### Verification

After applying the Model and InferenceService, confirm the PVC is bound and
the inference pod lands on the expected node:

```bash
kubectl get pvc gpu-node-model-cache
kubectl get pod -l app=amd-vulkan-service \
  -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName
kubectl describe pod -l app=amd-vulkan-service
```

The PVC should show `Bound`, the pod should report the tainted GPU node, and
`describe` should list the correct toleration and volume mount.

### Warming a node-pinned claim with prefetch

A `WaitForFirstConsumer` local-path claim binds to whichever pod schedules
first. When `spec.prefetch: true` warms such a claim (#1676), that pod is the
prefetch Job, so the placement decision belongs there: set
`spec.prefetchNodeSelector` (and `spec.prefetchTolerations`, or a
`spec.prefetchAffinity` for what a selector cannot say) on the Model so the
download lands on the node that will serve it. Without a selector the PV can
bind to a node the InferenceService never runs on.

```yaml
spec:
  prefetch: true
  modelCache:
    claimName: model-cache      # the claim to warm; inherited by services without their own
  prefetchTolerations:
    - key: example-gpu
      operator: Exists
  prefetchNodeSelector:
    example.com/node-pool: gpu
```

Name the claim on the Model with `spec.modelCache.claimName` rather than
relying on the services to agree: it is the prefetch target whatever services
exist, and a service with no `modelCache` block of its own inherits it. Keep
the Job's placement able to reach that claim: a node-local claim is filled
only from its node, so pin the Job there rather than away from the GPU
nodes; a Job that cannot be scheduled is reported on the Model as
`PrefetchUnschedulable` and never finishes on its own. A
service can also require that its weights were staged before it starts, with
`spec.modelCache.prefetch: true`; it then creates no pods until the prefetch
into its claim succeeds, and its pods mount the weights at `/models` read-only
with no downloader. See the Prefetch section of `docs/MODEL-CACHE.md` for the full
contract, including the `PrefetchTargetMismatch` and `PrefetchSkipped`
conditions, and `PrefetchWaiting`, which a Model reports while its prefetch
waits for another Model's prefetch of the same source into the same claim.

Pair `modelCache.prefetch` with `spec.hubOffline: true` on the service: the Job
stages the checkpoint, and the serving container gets `HF_HUB_OFFLINE=1` and
`TRANSFORMERS_OFFLINE=1`, so any Hub lookup the operator did not stage (a
tokenizer in another repository, remote code, a draft or adapter named by
repository id) fails at start instead of downloading on the serving node. Leave
the operator staging the Model: a service with `skipModelInit: true`, TGI, or
`generic` without `stageModel` downloads the Model itself, cannot start under
`hubOffline`, and gets a `HubOfflineRuntimeDownload` Warning event. See the
air-gapped guide.

### Why a tolerated inference pod may still have a Pending PVC

Some dynamic provisioners create a per-node helper pod to provision volumes.
For example, MicroK8s hostpath deploys a `hostpath-provisioner-<node>-*` pod
on each node. This helper pod is separate from the LLMKube inference pod and
typically carries only the default not-ready/unreachable tolerations.

When a GPU node has a hard `NoSchedule` taint, the helper pod may remain
Pending with an untolerated-taint event — even though the inference pod itself
has the correct GPU toleration. A PVC has no pod `nodeSelector` or
`tolerations` field for LLMKube to set, and LLMKube does not manage the
external helper pod.

Strict-taint choices:

- Pre-provision a static, node-aligned claim and use `claimName`.
- Use a provisioner whose helper configuration supports the taint.
- Apply a narrowly scoped cluster-level policy maintained by the cluster
  administrator.

Global `perService` mode only avoids cross-node shared-RWO affinity. It cannot
make an untolerated external helper pod schedule on a tainted node.

## Gated and private Hugging Face repositories

Most vendor repositories (Llama, Gemma, Mistral and others) require an accepted
licence and an access token. Put the token in a Secret in the Model's namespace
and name that Secret in `spec.sourceSecretRef`. The downloader reads the
`HF_TOKEN` key and sends it as a bearer credential.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: hf-token
  labels:
    # Required on the Metal path only; harmless in-cluster.
    inference.llmkube.dev/model-source-credentials: "true"
stringData:
  HF_TOKEN: hf_xxx
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: llama-guard
spec:
  source: hf://meta-llama/Llama-Guard-4-12B
  format: safetensors
  files:
    - model.safetensors
    - config.json
    - tokenizer.json
  sourceSecretRef:
    name: hf-token
```

Public repositories need none of this. Omit the key, or the Secret entirely,
and downloads go out unauthenticated as before.

On the Metal path the metal-agent reads a `sourceSecretRef` Secret only when it
carries the `inference.llmkube.dev/model-source-credentials: "true"` label (and
never the relay token Secret `llmkube-metal-relay`); otherwise the
InferenceService is refused with `SourceSecretNotAllowed` instead of
downloading without the token. The in-cluster downloader does not check the
label. See ["Model-source credentials Secrets"](https://github.com/defilantech/LLMKube/blob/main/deployment/macos/README.md#model-source-credentials-secrets-sourcesecretref).

### Pulling from an authenticated Hugging Face mirror

A network that allows `huggingface.co` but blocks the CDN hosts that `resolve/`
redirects to can serve models from its own Hugging Face mirror instead
(Artifactory's `huggingfaceml` remotes are one). Point `spec.source` at the
mirror and add `HF_ENDPOINT` to the same Secret. A source whose host matches
`HF_ENDPOINT` is authenticated like a Hugging Face source, so the mirror's
bearer token is sent:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: huggingface
stringData:
  HF_ENDPOINT: https://artifactory.corp.example/artifactory/api/huggingfaceml/repo
  HF_TOKEN: <token>
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: qwen3-6-35b-a3b
spec:
  format: gguf
  source: https://artifactory.corp.example/artifactory/api/huggingfaceml/repo/unsloth/Qwen3.6-35B-A3B-GGUF/resolve/main/Qwen3.6-35B-A3B-UD-IQ4_NL.gguf
  sourceSecretRef:
    name: huggingface
```

The scheme, host and port must match, so the `/artifactory/api/huggingfaceml/...`
path is ignored but an `http://` source or a different port is not treated as the
same mirror (both would send the token somewhere the Secret did not name).
`HF_ENDPOINT` must be a full URL with a scheme. Leave `HF_ENDPOINT` out to keep
the previous behaviour (only `huggingface.co` is authenticated).

The value is trimmed, so a trailing newline from `kubectl create secret
--from-file` does not close the gate.

This covers every path the operator downloads on: single-file GGUF, multi-file
`spec.files` staging, `RefreshPolicy: OnChange` revalidation, the prefetch Job,
and the macOS Metal agent.

It also covers a runtime that downloads its own weights. A bare repo ID such as
`Qwen/Qwen3.8-27B-FP8` served by vLLM or SGLang with `spec.skipModelInit: true`,
or by TGI, never passes through the operator's downloader: the serving
container fetches it with `huggingface_hub`. When that Model's
`sourceSecretRef` names an `HF_ENDPOINT`, the serving container gets
`HF_ENDPOINT` (the trimmed value) so it downloads through the mirror too:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: qwen38-27b-fp8
spec:
  source: Qwen/Qwen3.8-27B-FP8
  sourceSecretRef:
    name: huggingface        # holds HF_ENDPOINT and HF_TOKEN
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: qwen38
spec:
  modelRef: qwen38-27b-fp8
  runtime: vllm
  skipModelInit: true
```

The token follows the same rule as the operator's downloads. The runtime sends
`HF_TOKEN` to `HF_ENDPOINT`, so:

- with no `vllmConfig.hfTokenSecretRef` (or the SGLang or TGI equivalent), the
  serving container gets `HF_TOKEN` from the Model's Secret, if it has one;
- with an `hfTokenSecretRef` in the **same** Secret, that token is used;
- with an `hfTokenSecretRef` in a **different** Secret, the mirror is not
  applied, because that token would go to a mirror its Secret never named. The
  runtime downloads from `huggingface.co` as before, and the InferenceService
  gets a `HFMirrorNotApplied` Warning event naming the fix.

A `spec.env` entry for `HF_ENDPOINT` or `HF_TOKEN` still wins.

`spec.hubOffline: true` drops this mirror env (`HF_ENDPOINT` and the token that
goes with it), because an offline runtime makes no request to send them to; see
the prefetch section above.

A Model can name one mirror origin. A speculative-decoding draft Model that
the runtime downloads itself uses the target Model's mirror, because both run
in the same container.

#### Staging a multi-file checkpoint through the mirror

Some mirrors break runtime downloads of large files. Artifactory's
`huggingfaceml` remotes answer a `HEAD` on an LFS file with a `302` to its own
URL; `huggingface_hub` follows same-host redirects, so the runtime fails with
`TooManyRedirects` (vLLM reports it as `Can't load tokenizer`). The operator's
downloader is unaffected, so let it stage the checkpoint instead: give the repo
ID as `spec.source` and select the files with `spec.files`. The runtime then
loads a local directory and never calls the Hub.

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: glm-5-3-flash
spec:
  source: nvidia/GLM-5.3-Flash-NVFP4
  format: safetensors
  sourceSecretRef:
    name: huggingface        # holds HF_ENDPOINT and HF_TOKEN
  files:
    - config.json            # the primary: must match exactly one file
    - "*.json"
    - "*.jinja"
    - "*.safetensors"
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: glm
spec:
  modelRef: glm-5-3-flash
  runtime: vllm
```

With `spec.files`, a repo source (a bare repo ID, `hf://org/repo[@revision]`,
or a `huggingface.co` repo URL) is staged from `HF_ENDPOINT` when the
`sourceSecretRef` names one, and from `huggingface.co` otherwise, as
`huggingface_hub` treats `HF_ENDPOINT`. A bare repo ID **without**
`spec.files` is unchanged: the runtime downloads it. The mirror's own repo
base, `<HF_ENDPOINT>/<org>/<repo>/resolve/<revision>/`, also works as the
source; any other plain `https://` base is rejected for `spec.files`.

A repo source copied from the Hub with a trailing slash (`hf://org/repo/`,
`org/repo/`) is the same repository as the plain spelling: it lists, stages
and serves identically, and it shares one cache directory with it. The
`hf://org/repo` and bare `org/repo` forms keep separate cache directories, as
before, so no existing Model changes directory on upgrade.

Globs in `spec.files` are expanded against the repository's file listing,
which the Model controller reads from the Hub API of the same host the files
are downloaded from. Other sources need explicit paths.

- The expansion is recorded in `status.stagedFiles` when the Model reconciles
  a new generation. Files added upstream later are not picked up until the
  spec changes.
- `status.size` is the total of the staged files when the listing carries every
  staged file's size, the probed size for a remote GGUF or `s3://` source, and
  otherwise empty. An empty size means unknown, not zero.
- A pattern matches within one directory (`*.safetensors` does not match
  `sub/x.safetensors`; write `sub/*.safetensors`).
- The primary pattern must match exactly one file. Secondary patterns that match
  nothing are skipped and do not prevent `Ready`. The `UnmatchedFilePatterns=True`
  condition and a Warning event name those patterns, so check them for typos.
  Correcting or removing the unmatched patterns clears the condition.
- A failed listing fails the Model with reason `RepoListingFailed` and the
  cause, and is retried every minute.
- A serving pod built before the expansion is recorded for its generation
  exits with `StagedFilesNotCurrent`, naming the Model whose status holds the
  cause, rather than blaming `spec.files`.
- A prefetch (`spec.prefetch`, or `modelCache.prefetch` on a service)
  expands the glob the same way before its Job is built, and records the
  expansion when it completes; the Job stages the expanded set.
- `spec.fileSha256` still needs explicit paths.

Properties worth knowing:

- **The token is only ever sent to `huggingface.co`, or to the origin named by
  `HF_ENDPOINT` in the same Secret.** A Model pointing at any other origin gets
  no header, even if the Secret it names carries an `HF_TOKEN` key, and the
  `HF_ENDPOINT` match is exact scheme, host and port, so a lookalike host, a
  downgrade to `http://` or another port cannot receive it. One Secret can safely
  hold both `HF_TOKEN` and the `AWS_*` keys.
- **A Model can name one mirror origin**, because `spec.sourceSecretRef` is a
  single Secret with a single `HF_ENDPOINT`. A fleet with two mirrors needs two
  Secrets.
- **It is dropped on a redirect that changes host.** Hugging Face answers a
  weights request with a redirect to a content host, and the token does not
  follow it.
- **An interrupted download behind a mirror that ignores `Range` restarts from
  zero.** Some remotes (Artifactory's `huggingfaceml` among them) answer a range
  request with the whole file and advertise no `Accept-Ranges`. The downloader
  then discards its partial rather than failing to resume it, so a restart is a
  full re-download instead of a pod that will not start.
- **A mirror that redirects a file to its own URL breaks runtime downloads.**
  An Artifactory `huggingfaceml` remote answers a `HEAD` on an LFS file with a
  `302` whose `Location` equals the requested URL, while small files answer
  `200`; `curl -sI <file URL>` shows it. `huggingface_hub` resolves file
  metadata with `HEAD` and follows same-host redirects, so a runtime fails
  with `TooManyRedirects`. On the remote this was verified against, `GET`
  returns `200`, and the operator's downloader stages those files: it tolerates
  the failed `HEAD` and downloads with `GET`. Stage such a model with
  `spec.files` (see above). If `GET` loops too, the downloader fails with
  `curl: (47) Maximum (50) redirects followed`. Either way it is mirror-side:
  take the `curl -sI` output to the mirror's administrators.
- **`refreshPolicy: OnChange` re-downloads on every start behind such a
  mirror.** Revalidation reads the size from that same `HEAD`; when it fails,
  the size is unknown and every file is downloaded again on each pod start.
  Keep the default `IfNotPresent`.

Rotating the token is a Secret edit; the new value is picked up the next time a
pod starts, the same as the S3 credentials. An `HF_ENDPOINT` change is also
picked up on the next reconcile or pod restart, not the moment the Secret is
edited.

#### Listing from a pod instead of the controller

By default the controller lists the repository itself, so it needs egress to
the model host. Under a default-deny NetworkPolicy that usually means opening
the controller to the internet just to expand `*.safetensors`. Set the chart
value `modelSource.fileListing: pod` (the operator flag
`--file-listing=pod`, with `--file-listing-image` naming the operator image,
which the chart sets for you) and the listing moves into a short-lived Job in
the Model's namespace instead:

- **Its pod is selected like a prefetch pod.** It carries the prefetch pods'
  labels, `app.kubernetes.io/component: model-prefetch` and
  `inference.llmkube.dev/model: <model>`, and the Model's
  `prefetchNodeSelector`, `prefetchTolerations` and `prefetchAffinity`. So the
  NetworkPolicy that lets prefetch pods reach the Hub (or your mirror) covers
  the listing too, and the controller needs no egress to the model host.
- **It lists the same way.** It runs the operator image's
  `/manager list-repo-files`, the same listing and glob matching as the
  controller, against the same host. It gets only the `HF_TOKEN` key of
  `sourceSecretRef`, and only when the token may be sent to that host. It
  trusts `--ca-cert-configmap` as the downloads do, so that ConfigMap must be
  in the Model's namespace. It reaches the host with the namespace's own
  network access, as the downloads do, so `modelSource.allowedRemoteHosts`
  (the controller's guard) does not apply to it.
- **The Model reports `RepoListingPending` while the pod runs.** A failed
  listing fails the Model with `RepoListingFailed` and the pod's error, and a
  `spec.files` that does not resolve fails it with `InvalidFileSet`, as on the
  controller. They are retried after a minute and five minutes respectively,
  by a new Job. A pod that cannot start (an image it cannot pull, a placement
  no node satisfies) fails after five minutes, naming what held it.
- **The result comes back in the pod's termination message, which holds at
  most 4 KiB.** The pod returns only the files `spec.files` resolves to,
  compressed, which fits a checkpoint of a few hundred shards. A set too large
  to fit fails with `RepoListingFailed` saying so: name the files in
  `spec.files` instead of a glob.
- **The finished Job is kept** while its inputs match, since a prefetch lists
  on each pass until it completes, and is removed a day after it finished, or
  with the Model.

## Custom servers on the generic runtime

`runtime: generic` runs your own image with your own `args`, so by default it
stages nothing: no `model-downloader` init container and no `/models` mount.
Set `spec.stageModel: true` to have the operator stage the referenced Model
exactly as it does for the built-in runtimes (same cache mode, credentials and
`spec.files` handling) and mount it read-only at `/models`.

The serving container then gets two environment variables. Kubernetes expands
`$(VAR)` in `args`, so point your server at them:

| Variable | Value |
|---|---|
| `LLMKUBE_MODEL_PATH` | The Model's primary file (the first entry of `spec.files`, or the single file). |
| `LLMKUBE_MODEL_DIR` | The staged directory of a multi-file Model, with `spec.files` paths preserved below it; for a single file, that file's directory. |

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: my-server
spec:
  modelRef: my-model          # spec.files: [weights/model-00001-of-00002.gguf, weights/model-00002-of-00002.gguf, draft/mtp.gguf]
  runtime: generic
  stageModel: true
  image: registry.example.com/my-server@sha256:...
  args:
  - --model
  - $(LLMKUBE_MODEL_PATH)
  - --draft-model
  - $(LLMKUBE_MODEL_DIR)/draft/mtp.gguf
```

`stageModel` and `skipModelInit` cannot both be true. Runtimes that stage by
default ignore `stageModel`.

`spec.imagePullPolicy` (`Always`, `IfNotPresent` or `Never`) sets the pull
policy of the serving container, which is the one that runs `spec.image`. It
does not touch the init containers, which run the operator's own images. Useful
for a custom image on a moving tag such as `:nightly`:

```yaml
spec:
  image: registry.example.com/my-server:nightly
  imagePullPolicy: Always
```

`Always` makes the kubelet pull whenever a pod is created. It does not watch the
registry, so a re-pushed `:nightly` still needs new pods; `kubectl rollout
restart deployment/my-server` does it. Leaving the field unset keeps
Kubernetes' own default (`Always` for a `:latest` or untagged image,
`IfNotPresent` otherwise), so upgrading the operator rolls no pod. A Metal
service runs no pod and ignores the field.

## Integrity verification (`spec.sha256`)

When a `Model` sets `spec.sha256`, the download init container verifies the
artifact against that digest before anything becomes the cache. A mismatch
fails the init container, so the pod never starts with bad weights.

- The transfer lands in a partial file and is renamed onto the final path only
  after the hash matches. On a mismatch the partial is discarded and the start
  fails, so bad bytes never become the cache.
- A rejected publish leaves a `<model>.<sha256>.sha256-rejected` marker, and
  the next start fails before any transfer, so a wrong pin does not
  re-download a multi-gigabyte artifact on every kubelet backoff. The marker
  is keyed on the expected digest, so correcting `spec.sha256` makes it inert
  and a co-tenant Model sharing the cache cannot clear it. Delete it to force
  a retry. This mirrors the metal-agent's `digestMismatchMemo`.
- With `RefreshPolicy: OnChange`, an upstream that moved past the pin keeps
  the pinned cached copy and exits 0; the marker then skips the re-fetch on
  later starts. The log names the digest mismatch, not reachability.
- A verified artifact gets a `<model>.sha256` stamp holding the digest plus
  the file size and modification time, so a stamp can only vouch for the exact
  bytes that were hashed. Later starts skip re-hashing while all three agree;
  a missing, stale or differently-sized file is hashed once and re-stamped.
  The stamp is written to a temp file and renamed, so a concurrent reader
  never sees a truncated one. The metal agent's model store writes and reads
  the same triple, so a stamp from either side is legible to the other, and a
  bare-digest stamp from an older agent release is hashed once and rewritten.
- A cached file that fails the re-hash is left in place (the cache directory
  may be shared) and replaced by a fresh verified download in the same start.
- The gates fail closed: if the digest does not reach the container, the
  download aborts instead of transferring unchecked.
- A pre-staged `pvc://` source with `spec.sha256` verifies the mounted file in
  an init container at pod start. The mount is read-only, so no stamp is
  written and the file is hashed on every pod start; a mismatch fails the pod.
  The hash is added to every pod start, rollout, reschedule and scale-out:
  expect roughly (file size / hash throughput), which for a 100-400 GB
  artifact on a network PVC can be many minutes. `oci://` stays
  digest-addressed and is rejected with `spec.sha256`.
- Combining `spec.sha256` with multi-file staging (`spec.files` /
  `spec.mmproj`) or an `oci://` source is rejected at admission; use
  `spec.fileSha256` for a multi-file set. Models that set such a combination
  before this release had the digest silently ignored; remove the ignored
  `spec.sha256` (or the multi-file / `oci://` source) to keep the Model
  admissible.

### Multi-file staging (`spec.fileSha256`)

`spec.sha256` attests to one artifact, so a multi-file set uses
`spec.fileSha256`, a map from repo-relative path to digest:

```yaml
spec:
  source: hf://org/repo-GGUF
  files:
    - Model-00001-of-00002.gguf
    - Model-00002-of-00002.gguf
  fileSha256:
    Model-00001-of-00002.gguf: 9f2c...   # 64 hex characters
    Model-00002-of-00002.gguf: 1ab3...
```

- Only listed files are verified; a file with no entry stages as before, so a
  partially pinned set is allowed. An unpinned shard in a partially pinned set
  gets no protection, so pinning the whole set is recommended.
- `spec.files` is capped at 256 entries of 512 characters each.
- A mismatch discards that file's partial, records its own
  `<file>.<sha256>.sha256-rejected` marker, and stops the loop. Once the
  upload is fixed, delete the marker (`<file>.<sha256>.sha256-rejected`) to
  let the next start re-download.
- Every key must name a `spec.files` entry or `spec.mmproj`. Globs in
  `spec.files` are rejected when `fileSha256` is set, because a digest cannot
  be keyed to an unknown expanded name. `spec.sha256` and `spec.fileSha256`
  are mutually exclusive, and `fileSha256` is rejected on an `oci://` source.
- With `spec.downloadConcurrency` above 1, each hash is logged: the file and
  the expected digest when it starts, then the computed digest with the file's
  size and the hashing time, and the rename's time once the file is published.
  A stamp hit names the file it skipped. Without it the check stays silent, so
  pinned Models that do not set the field keep their pod templates across an
  operator upgrade.

### Renaming staged files (`spec.fileDestinations`)

A repository may scatter a model's files across subdirectories, while the
runtime expects all of them in one directory. `spec.fileDestinations` renames
staged files. The map is keyed by a `spec.files` entry or `spec.mmproj`, and
valued by the cache-relative path the file stages to. A file with no entry
keeps the path it derives from:

```yaml
spec:
  source: hf://unsloth/Qwen4-35B-A3B-GGUF
  files:
    - UD-IQ4_XS/Qwen4-35B-A3B-UD-IQ4_XS-00001-of-00002.gguf
    - UD-IQ4_XS/Qwen4-35B-A3B-UD-IQ4_XS-00002-of-00002.gguf
    - mmproj-BF16.gguf
  mmproj: mmproj-BF16.gguf
  fileDestinations:
    mmproj-BF16.gguf: UD-IQ4_XS/mmproj-BF16.gguf
```

This stages the projector beside the shards, under the name a runtime scans
one directory for. `spec.fileSha256` keys remain source paths, so a renamed
file keeps its pinned digest.

- Every key must name a `spec.files` entry or `spec.mmproj`.
- Every value is a relative path inside the model's cache directory: no `..`,
  no leading or trailing `/`, no tab, carriage return or line feed, and at
  most 512 characters. Admission rejects a value that does not fit.
- Two entries must not stage to one path, and a destination must not equal
  another file's derived path. Resolution rejects both collisions and fails
  the Model rather than staging a wrong layout.
- `spec.fileDestinations` requires `spec.files` and concrete paths: a glob
  cannot be keyed to an unknown expanded name, and a pre-staged `oci://`
  artifact carries its own layout. Both are rejected at admission.
- The cache key derives from the source plus the sorted `source -> destination`
  pairs of `spec.fileDestinations`, so two Models renaming files differently
  never share a cache directory. Changing a destination moves the Model to a
  new cache directory and re-stages there; the old directory keeps its files,
  the same as any `spec.files` change.
- A rename changes the prefetch fingerprint, so a completed prefetch runs
  once more after a destination change. A Model without renames keeps its
  fingerprint, and an operator upgrade does not re-run its prefetch.

### Staging files concurrently (`spec.downloadConcurrency`)

By default the downloader stages `spec.files` one at a time: each file is
downloaded, closed, hashed if pinned, and renamed into place before the next
one starts. Set `spec.downloadConcurrency` (1 to 16) to stage that many files
at once, so one file's close, hash and rename overlap the next file's
transfer:

```yaml
spec:
  source: hf://org/sharded-checkpoint
  files:
    - model-00001-of-00048.safetensors
    # ...
  downloadConcurrency: 4
```

- It requires `spec.files` and a source the downloader stages. A single-object
  Model, and a `pvc://` or `oci://` source, which is mounted rather than
  downloaded, are rejected at admission.
- Each progress line names its file and the files in flight at that moment,
  for example `Downloaded 1906 MiB of 7452 MiB of model-00004-of-00048.safetensors
  (25%) (concurrency: 3)`. The pool logs its limits when it starts.
- The first file that fails stops new files from starting. The files already
  in flight finish, then the init fails, and the failed files' errors are
  logged again as the last lines, where the container's termination message
  and the `ModelTransferHealthy` condition read them. Partials stay for the
  next attempt to resume.

On a FUSE cache that keeps each open file on the node's disk, such as
blobfuse2's file cache, every file in flight needs its full size free on the
node's disk. A file count alone cannot fit shards of different sizes, so
`spec.downloadMaxInFlightSize` caps the bytes in flight:

```yaml
spec:
  downloadConcurrency: 4
  downloadMaxInFlightSize: 90Gi
```

- A file starts only while the size in flight plus its own fits the cap. A
  file larger than the cap counts as the cap, so it starts once nothing else is
  in flight and stages alone. Files start in list order: one that does not fit
  holds back the ones after it, and the pool logs `Waiting to start <file>:
  ...` with the sizes.
- How a file is counted:
  - Under `IfNotPresent`, a file already in the cache whose size record agrees
    with it counts its size on disk, with no request to the origin; blobfuse2
    holds a file it only reads, too. One without an agreeing record may be
    replaced in full, so it counts the whole cap.
  - Under `OnChange`, every file counts the origin's `Content-Length`, since a
    changed file is replaced at that size.
  - A missing file counts the origin's `Content-Length`, from a HEAD request
    limited to 30 seconds. A size the origin does not report in time counts
    the whole cap.
- The value takes up to 15 digits of bytes, or up to 6 digits with a suffix up
  to `Ti` (`90Gi`, `100G`), and requires `downloadConcurrency` above 1. Set it
  to the node disk the cache may fill, below the disk's free space with the
  node's other writers in mind.
- Changing the value changes the downloader's pod template, so serving pods
  that stage the Model roll. Unset and `1` build the same template.

## Troubleshooting

### Pending PVC with `hostpath-provisioner-<node>-*` showing `untolerated taint`

The external provisioner's helper pod cannot schedule on the tainted node.
This is a limitation of the provisioner, not LLMKube. Use one of the
strict-taint choices above: pre-provision a static claim with `claimName`,
switch to a provisioner whose helpers tolerate the taint, or apply a
cluster-level policy.

### `volume node affinity conflict`

A shared RWO PVC is bound to a different node than where the inference pod is
trying to schedule. Options:

- Use an RWX StorageClass with the `shared` mode.
- Switch to `perService` so each InferenceService gets its own RWO PVC that
  binds via `WaitForFirstConsumer`.
- Pre-provision a node-aligned PVC and reference it with `claimName`.

### Slow pod starts that grow with the size of the cache

On storage where Kubernetes applies the pod `fsGroup`, its default
`fsGroupChangePolicy: Always` makes kubelet re-chown every file in the cache
before each pod start. LLMKube sets `fsGroupChangePolicy: OnRootMismatch` next
to the default `fsGroup` on inference pods and the prefetch Job, so after the
first pass kubelet skips that walk. A `spec.podSecurityContext` you supply
replaces the operator default, so add `fsGroupChangePolicy: OnRootMismatch`
next to your own `fsGroup` there. A pod the runtime cache is applied to gets
`OnRootMismatch` from the operator when your context sets an `fsGroup` and no
policy, because the runtime cache mounts the claim writable. A runtime cache
that is declined leaves the prefetched claim read-only and sets no policy.

### Cache inspection with `llmkube cache list`

The operator-managed shared and labeled per-service cache PVCs are discoverable
through the `app.kubernetes.io/component=model-cache` label. A user-managed
`claimName` PVC is not necessarily labeled as an operator cache; it remains
the user's responsibility to manage its lifecycle.

`cache list` reads each claim through a short-lived read-only `busybox` pod it
creates and deletes, rather than executing in a pod that happens to mount the
claim. In the default `shared` mode the controller mounts the shared claim and
its image has no shell, so borrowing that pod cannot work. The command needs
your own permission to list, get, create and delete pods in the namespace,
`get persistentvolumeclaims` for the access mode, and `pods/exec` for the
command it runs; it copies the tolerations of a pod that mounts the claim, so a
tainted node does not reject it. When no discovered claim can be read it
exits nonzero and says why, instead of reporting an empty or fully active
cache. A `ReadWriteOnce` or `ReadWriteOncePod` claim that a pod holds is
attached on that pod's node, so the inspector is pinned there and does not
stall on Multi-Attach; a `ReadWriteMany` or `ReadOnlyMany` claim is never
pinned, since it is attached wherever the pod schedules, and a claim nothing
holds is not pinned either: the pod is its first consumer. A
`ReadWriteOncePod` claim that another pod still holds cannot be mounted a second
time on any node, so the command fails at once and names the mode and the
holding pod instead of waiting for a pod that can never start; a pod that is
already being deleted releases the claim, and so does a cache pod another
running `llmkube` command deletes when it ends, so both are waited for. A cache
pod llmkube left behind at a name the command does not use is named as such,
since the command does not delete it. The check lists pods in the namespace,
so `cache clear` needs `list pods` for it; without it the command falls back
to the old wait. `delete --purge-cache` waits for every holder, as it did
before, since the service it deleted takes its pods with it.
`--all-namespaces` does not inspect claims and creates no pod.

Both short-lived pods run `busybox:1.37.0`. On a cluster that cannot pull it,
name a mirrored copy with `--cache-image` or `LLMKUBE_CACHE_IMAGE`; the flag
wins over the variable, and both cache commands and `delete --purge-cache`
read the same setting. The image needs `sh`, `sleep`, `ls`, `rm` and a `du`
that takes `-sb`, as busybox and GNU coreutils do.

### Removing cache entries with `llmkube cache clear`

`cache clear` removes entries instead of printing a command to run. One
short-lived pod per cache claim (the same image, set the same way) mounts it
read-write, refuses a `ReadWriteOncePod` claim another pod still holds, and
removes only validated `/models/<key>` paths, and is deleted straight after.
`--model <name>` clears one model on the claims its own InferenceServices mount (their
`spec.modelCache.claimName`, their `<isvc>-model-cache` in `perService` mode,
and the shared `llmkube-model-cache` in the default `shared` mode),
`--orphaned` clears every entry no Model references across the
label-discovered claims (in the operator's namespace it keeps the controller's
copies of the local-source Models of every namespace; for that it lists the
namespace's Deployments and, where the operator mounts a cache claim, the
Models of all namespaces, and it clears nothing when it may not),
and `-n` picks the namespace. The command needs your own permission to create
and exec into pods there, and strict RWO storage refuses the second attach while
a serving pod holds the claim; delete the InferenceService first in that case.
`delete <name> --purge-cache` uses the same mechanism, except for a
`perService` claim the InferenceService owns: it is garbage-collected with the
service, so the delete reports it instead of purging it.

### Removing a Model's files when the Model is deleted (`spec.reclaimPolicy`)

`cache clear` is a command someone runs. When Flux or Argo CD deletes a Model
because its manifest left the repository, nobody runs it, and the files stay.
Set `spec.reclaimPolicy: Delete` on the Model to have the controller remove
them:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: llama-3b
spec:
  source: hf://bartowski/Llama-3.2-3B-Instruct-GGUF/Llama-3.2-3B-Instruct-Q4_K_M.gguf
  reclaimPolicy: Delete
```

The default, `Retain`, leaves the files in the cache, as before.

With `Delete` the Model carries the finalizer
`inference.llmkube.dev/model-cache-reclaim`. When the Model is deleted, the
controller removes its `/models/<key>` directory with a short Job on each
claim that can hold it, then lets the Model go:

- the claim `spec.modelCache.claimName` names,
- every claim in `status.prefetch`,
- the shared `llmkube-model-cache` when the Model names neither.

A claim an InferenceService brought with its own `modelCache.claimName` is
not searched unless the Model's `status.prefetch` records it. A `perService`
claim is deleted with its service.

The directory is kept while something else uses it:

- an InferenceService in the namespace references the Model, through
  `spec.modelRef`, `spec.speculativeDecoding.draftModelRef` or
  `spec.vllmConfig.speculative.model`;
- another Model has the same cache key. The key comes from the source, so two
  Models with the same source share one directory, and the other Model counts
  for as long as it exists. One exception: a Model that is itself being
  deleted with `reclaimPolicy: Delete` does not count, so two such Models
  deleted together do not wait on each other. The services and pods of that
  other Model still count, as they read the same directory;
- a pod of this Model (a serving pod, a prefetch pod) still has the claim
  mounted. The pods of a service deleted in the same sync count until they
  have stopped.

The Model then stays in `Terminating` and a `ModelCacheReclaimWaiting` event
says what it waits for. Delete the service first, or in the same sync. A
cleanup Job that has not finished is stopped when a user of the directory
appears, and a prefetch into a directory waits for a cleanup Job that removes
it.

Once a Model with `Delete` is being deleted, the controller does not copy,
download or prefetch its files again, also after the reclaim has finished
and something else still holds the Model (another finalizer, or a foreground
deletion).

A Model is not held for good while the operator runs. The operator flag
`--model-reclaim-timeout` (`controllerManager.modelReclaimTimeout` in the
chart, `10m` by default; `0` also means the default) is counted from the
deletion. When it has passed, or when a cleanup Job fails, the Model is
released and a Warning event, `ModelCacheLeftBehind`, names each directory
and claim that still holds files, and why. Once nothing uses them, `llmkube
cache clear --orphaned -n <namespace>` removes them from the shared and
per-service claims; on a claim you named with `modelCache.claimName`, remove
the directory by hand.

The time is counted while the operator is down too: a Model deleted during an
outage longer than the timeout is released with its files left behind when
the operator is back. With the operator uninstalled, or rolled back to a
release without this field, nothing removes the finalizer and the Model stays
in `Terminating`. Set the Models back to `Retain` before that, or remove the
finalizer by hand:

```bash
kubectl patch model <name> --type=merge -p '{"metadata":{"finalizers":null}}'
```

The cleanup Job runs under the `restricted` Pod Security profile whatever
`--model-cache-prep` says, with the init image (`--init-container-image`) as
its user (`--init-container-user`), and with the Model's
`prefetchNodeSelector`, `prefetchTolerations` and `prefetchAffinity`, so it
reaches a node-pinned claim the same way the prefetch did. It removes what
that user wrote. Files a serving pod downloaded under its own
`podSecurityContext.runAsUser` belong to that user; the Job cannot remove
them, and they are reported as left behind.

A local source (`file://` or an absolute path) is cached in two places, and
`Delete` removes both. A serving pod copies the file into its cache claim
like a download, and a cleanup Job removes that directory as above. The
controller also keeps a copy of its own under `--model-cache-path`, on the
chart's cache claim in the operator's namespace (an `emptyDir` under
`modelCache.mode: perService`). No Job in another namespace can mount that
volume, so the controller removes its copy itself, once nothing above uses
the Model's files and before the cleanup Jobs run. Where the chart's claim is
the operator namespace's own shared cache (`llmkube-model-cache`, which it is
for a release named `llmkube`), the two are one directory on one claim for
the Models of that namespace.

The controller's copy is keyed by the source alone, so Models in different
namespaces with the same local path share it. It is kept while another such
Model exists, and the `ModelCacheLeftBehind` event then names that Model.
As above, a Model that is itself being deleted with `Delete` does not count,
but an InferenceService or a pod that still uses that Model does. The copy is
removed when the last of these Models is deleted with `Delete`.

`Delete` removes nothing for a Model that has no directory of its own in a
cache: a `metal` or `hailo://` Model, a `pvc://` or `oci://` source, and a
Model with no `status.cacheKey` (a Hugging Face repository ID
without `spec.files`, which the runtime downloads itself). Such a Model is
released at once. A directory an earlier `spec.source` of the same Model left
behind is not removed either: only the current key is. A service's runtime
compile cache (`_runtime-cache/<namespace>/<name>`, see above) is not a cache
key directory and is left alone.

The controller only knows the users it created or can see by reference. A pod
you run yourself that mounts the cache claim and reads `/models/<key>` by path
carries no reference to the Model and does not keep the directory. Leave such
a Model on `Retain`.

`config/samples/model_reclaim_policy.yaml` is a complete example.

### Removing orphaned entries on a schedule (the orphan cache sweep)

`reclaimPolicy: Delete` covers a Model that is deleted from now on. It does
not cover what is already on a claim: the directory of a Model that was
deleted with `Retain`, the one an earlier `spec.source` of a Model left
behind, a download whose Model went away before it finished. `llmkube cache
clear --orphaned` removes those when someone runs it. The orphan cache sweep
is the same rule, run by the controller, with a grace period.

It is off by default. A grace period turns it on:

```yaml
controllerManager:
  orphanCacheGracePeriod: 168h
```

This sets the operator flag `--orphan-cache-grace-period`. The value is a Go
duration, so a week is `168h`; there is no unit for days. A cache entry is
orphaned when no Model in the claim's namespace resolves to its key, which is
what `cache clear --orphaned` goes by. For every cache claim the operator
manages (the shared `llmkube-model-cache` of a namespace and the
`<isvc>-model-cache` claims of `perService` mode) the sweep:

1. lists the entries of the claim that are named like a cache key (sixteen
   hex digits) from a short Job in the claim's namespace that mounts the
   claim read-only. Anything else at the top of the claim is not looked at;
2. records on the claim when each orphaned entry was first seen, in the
   annotation `inference.llmkube.dev/orphan-cache-first-seen`, and when it
   last looked, in `inference.llmkube.dev/orphan-cache-last-look`. An
   `OrphanCacheFound` event on the claim names the entries a pass found;
3. removes an entry that has been orphaned for the whole grace period with a
   second Job. An `OrphanCacheReclaimed` event on the claim says what a pass
   removed, with the sizes, and the bytes are counted in
   `llmkube_model_cache_orphan_reclaimed_bytes_total`.

```bash
kubectl get events -A --field-selector reason=OrphanCacheReclaimed
```

A pass sends one event of a kind per claim. It names up to five entries and
counts the rest; the operator's log has a line for every entry removed, with
its key and size.

A pass runs every quarter of the grace period, at most once a minute and at
least once an hour, so an entry goes up to that long after it is due.

What is kept:

- An entry a Model references again. Its time starts over if it is orphaned
  once more.
- An entry in use: a pod or an unfinished Job on the claim that names the key
  in a command, an argument or an environment variable, as the operator's
  serving and prefetch pods do, and every entry while a pod of a Model that no
  longer exists still has the claim mounted. An `OrphanCacheWaiting` event
  names the entry and what holds it, on every pass until it is free.
- Every entry, the first time the controller sees it in a listing after it
  starts. That look only records, so a restart or an upgrade removes nothing
  by itself. The times are on the claim, so a restart does not start the
  grace period over either.
- Everything on a claim the sweep has not looked at for longer than three of
  its intervals, because it was off, the controller was down, or the claim
  could not be read. The recorded times are from before the gap and say
  nothing about what the entries were during it, so they all start over. A
  claim the running controller looked at on its previous pass is not affected,
  however long that pass took.

Right before a removal the controller reads the Models, the pods and the Jobs
again, and it creates the removal Job under the lock a prefetch takes to
start. A Model created at that moment either is seen, or its prefetch finds
the removal Job and waits for it, as it waits for the cleanup Job of
`reclaimPolicy`. A Model counts from the moment it exists, before the
controller has written its status.

That covers a prefetch. A serving pod that downloads its model itself does
not wait for a removal Job: one that starts in the seconds a removal runs on
the very entry it needs can have its files taken from under it, and has to
be restarted. The cleanup Job of `reclaimPolicy` has the same gap. Only an
entry that was orphaned for the whole grace period is ever in that position.

What is not swept:

- A claim you named with `spec.modelCache.claimName` on an InferenceService
  or a Model. A second pod on a `ReadWriteOnce` claim you own can stall it.
  Remove a directory there by hand.
- A claim that is not `Bound`, and a `ReadWriteOncePod` claim while a pod is
  on it. It is looked at again when it is free; after more than three
  intervals its times start over then.
- A claim no pod has mounted whose volume can only be reached on a tainted
  node. Without a pod on the claim the Jobs carry no tolerations, the listing
  pod is not scheduled, and the operator's log has an error for the claim on
  every pass. On a claim a pod has mounted the Jobs follow that pod.

On a `ReadWriteOnce` claim a pod has mounted, both Jobs run on that pod's
node and tolerate its taints. Both Jobs run the init image under the
`restricted` Pod Security profile as `--init-container-user`, like the
cleanup Job above, and the removal Job removes what that user may. Files a
serving pod downloaded under its own `runAsUser` stay, and an
`OrphanCacheLeftBehind` Warning names the entries; `llmkube cache clear
--orphaned -n <namespace>` removes them. The Warning repeats on every pass
for as long as such an entry is there.

The chart's cache claim in the operator's namespace also holds the
controller's copies of local sources, for the Models of every namespace. On
that claim a local-source Model of any namespace keeps its copy, and the
controller removes what it can itself, as its own user and before the Job
runs, so a copy that a Model is being given at that moment is not taken from
under it; the event says `by the controller`. The Job gets what the
controller could not remove. The
controller reads which claim that is from its own pod, which it finds by its
namespace and host name. Until it has read it, it sweeps no claim of its own
namespace, and a controller that cannot tell which pod it is (one run outside
the cluster) does not start the sweep and says so in its log.

Limits worth knowing:

- One listing holds 230 entries, one pass removes at most 40 from a claim,
  and the times of 2000 entries fit on a claim. A claim with more is read in
  turns, one listing a pass, so a large backlog takes several passes, and
  where the controller's place in a long listing is lost with a restart it
  starts from the beginning.
- An entry a removal Job could not remove is tried again on later passes,
  after the entries that have not been tried, and the Warning repeats until
  someone removes it.
- A Job has five minutes, scheduling and image pull included. One that does
  not finish is deleted and tried again on the next pass; the operator's log
  has the reason.
- A custom `--init-container-image` has to bring `sh`, `ls`, `grep`, `sort`,
  `awk`, `head`, `du`, `cut` and `rm`. A listing whose image lacks one fails
  and nothing is removed.
- Each pass starts one short pod per cache claim, one claim after the other.
  With `perService` caches in many namespaces that is one pod per service per
  pass, and a pass over many claims takes as long as their pods take to
  start.
- A `ReadWriteOnce` claim no pod has mounted is attached to the node the
  listing pod lands on, for as long as that pod runs. A serving pod that
  starts on another node in that moment waits for it.
- As for `reclaimPolicy`, a pod you run yourself that mounts the claim and
  reads `/models/<key>` by path is not seen. Leave the sweep off, or keep
  such files on a claim of your own.
- `cache clear --orphaned` is the immediate version: no grace period, and it
  does not look at what pods use.

To turn the sweep off, unset the value. The two annotations stay on the
claims and do nothing. If the sweep is turned on again more than three passes
later, the times start over. `kubectl annotate pvc <claim>
inference.llmkube.dev/orphan-cache-first-seen-
inference.llmkube.dev/orphan-cache-last-look-` removes them.

### Relaxing the taint

As an alternative to pre-provisioning, changing a GPU node's taint from
`NoSchedule` to `PreferNoSchedule` allows both the inference pod and the
external provisioner's helper pod to schedule with a scheduling penalty rather
than a hard block. This is a cluster-level trade-off: it increases scheduling
flexibility but reduces the guarantee that only tolerated workloads land on
GPU nodes.
