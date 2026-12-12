# Air-Gapped Deployment Guide

Deploy LLMKube in environments without internet access. This guide covers deploying models from local file paths, private registries, and pre-downloaded GGUF files.

## Use Cases

- **Government/Defense**: Classified networks with no internet access
- **Healthcare**: HIPAA-compliant environments with restricted egress
- **Finance**: Air-gapped trading systems and compliance environments
- **Edge**: Remote locations with limited or no connectivity
- **Corporate**: Private networks with strict firewall rules

## Prerequisites

- Kubernetes cluster (v1.25+) with no internet access. The CRDs carry CEL validation rules, which need 1.25 or newer to be enforced
- LLMKube operator installed (see [offline installation](#offline-operator-installation))
- Pre-downloaded GGUF model file(s)
- `llmkube` CLI installed on a workstation with cluster access

## Breaking Change in 0.9.0: Host-Path Allowlist for Local Sources

As of v0.9.0, local model sources (absolute paths and `file://` URLs) are gated by an operator-configured allowlist (GHSA-jw3m-8q7m-f35r). The allowlist is **empty by default**, so with a default install every local source in this guide is rejected: the Model goes to phase `Failed` with a `SourceNotAllowed` condition, nothing is fetched, and no hostPath volume is created. Remote sources (`https://`, `pvc://`, `hf://`) are unaffected.

Before following the local-path examples below, add the directory roots you stage models under to your Helm values:

```yaml
# values.yaml
modelSource:
  allowedHostPathRoots:
    - /mnt/models
    - /mnt/nfs/models
```

Or pass the controller flag directly: `--allowed-host-path-roots=/mnt/models,/mnt/nfs/models`. A source is permitted only when its cleaned path is within a configured root; `..` escapes are rejected. The check is lexical and does not resolve symlinks, so only allowlist roots whose contents you control.

The allowlist covers only the hostPath volume the operator generates for a local model source. It does not inspect an InferenceService's `spec.extraVolumes` or security contexts, which reach the pod as written, so it does not stop an InferenceService author from mounting another host path. Pod Security Admission on the namespace is the control for that. Its `baseline` level refuses every hostPath volume, including the one a local source generates, so a namespace that serves local sources has to run at `privileged`; keep InferenceService and Model write access there to principals you trust with the node. Under `baseline`, use a `pvc://` source bound to a `local` PersistentVolume instead. See the [trust model in SECURITY.md](../SECURITY.md#trust-model) and [Multi-tenancy](operations/multi-tenancy.md#inferenceservice-rights-and-pod-security).

**Upgrading from an earlier release**: a local source that previously caused the controller to hot-spin now fails cleanly with `SourceNotAllowed`. After upgrading, also delete any existing InferenceService whose source now falls outside the allowlist; a pod created before the upgrade keeps its hostPath mount until it is deleted.

## Quick Start: Deploy from Local Path

### Step 1: Pre-download the Model

On a machine with internet access, download the GGUF file:

```bash
# Example: Download Llama 3.1 8B
curl -L -o llama-3.1-8b-q4_k_m.gguf \
  "https://huggingface.co/bartowski/Meta-Llama-3.1-8B-Instruct-GGUF/resolve/main/Meta-Llama-3.1-8B-Instruct-Q4_K_M.gguf"

# Verify the file
ls -lh llama-3.1-8b-q4_k_m.gguf
# Should show ~4.9GB
```

### Step 2: Transfer to Air-Gapped Environment

Transfer the GGUF file to a location accessible by your Kubernetes nodes:

```bash
# Option A: Copy to a shared NFS mount
cp llama-3.1-8b-q4_k_m.gguf /mnt/nfs/models/

# Option B: Copy to each node (if no shared storage)
scp llama-3.1-8b-q4_k_m.gguf node1:/mnt/models/
scp llama-3.1-8b-q4_k_m.gguf node2:/mnt/models/

# Option C: Use a PersistentVolume
# (see PVC-based deployment below)
```

### Step 3: Deploy with CLI

```bash
# Deploy using local path
llmkube deploy my-llama --gpu \
  --source /mnt/models/llama-3.1-8b-q4_k_m.gguf \
  --cpu 4 \
  --memory 8Gi \
  --gpu-layers 32

# Or use catalog defaults with local override
llmkube deploy llama-3.1-8b --gpu \
  --source-override /mnt/models/llama-3.1-8b-q4_k_m.gguf
```

### Step 4: Verify Deployment

```bash
# Check model status (should show "Copying" then "Ready")
llmkube list models

# Check service status
llmkube list services

# Test the endpoint
kubectl port-forward svc/my-llama 8080:8080 &
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"messages":[{"role":"user","content":"Hello!"}]}'
```

## Deployment Options

### Option 1: Absolute File Path

The simplest approach for nodes with local model storage:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: local-llama
spec:
  source: /mnt/models/llama-3.1-8b-q4_k_m.gguf
  format: gguf
  hardware:
    accelerator: cuda
    gpu:
      enabled: true
      count: 1
```

**Requirements:**
- The path must be inside a root listed in `modelSource.allowedHostPathRoots` (required as of 0.9.0; see the breaking-change section above)
- Model file must exist at the same path on all nodes where pods may run
- Use a DaemonSet or node affinity to ensure pods land on nodes with the model

### Option 2: file:// URL

Equivalent to absolute path, but explicit about the scheme:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: local-llama
spec:
  source: file:///mnt/models/llama-3.1-8b-q4_k_m.gguf
  format: gguf
```

Like absolute paths, `file://` sources require the path to be inside an allowlisted root as of 0.9.0.

### Option 3: PVC Source (Recommended for Air-Gapped)

Mount a model directly from an existing PersistentVolumeClaim — no download, no HostPath, portable across nodes:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: pvc-llama
spec:
  source: pvc://my-models-pvc/llama-3.1-8b-q4_k_m.gguf
  format: gguf
  hardware:
    accelerator: cuda
    gpu:
      enabled: true
      count: 1
```

The controller validates the PVC exists and is Bound, then sets the model to Ready immediately. The InferenceService mounts the PVC read-only — no init container or download step needed.

**CLI equivalent:**
```bash
llmkube deploy my-llama --gpu \
  --source pvc://my-models-pvc/llama-3.1-8b-q4_k_m.gguf
```

**Requirements:**
- PVC must exist in the same namespace as the Model
- PVC must be Bound
- Use `ReadOnlyMany` access mode for multi-replica deployments

### Option 4: Private HTTP Server

For environments with an internal model server:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: internal-llama
spec:
  source: http://model-server.internal.corp:8080/models/llama-3.1-8b-q4_k_m.gguf
  format: gguf
```

**Setup a simple model server:**
```bash
# On your internal server
cd /path/to/models
python3 -m http.server 8080
```

### Option 5: OCI Image from an Internal Registry

Mirror the model as a container image into your internal registry and let the
Kubernetes ImageVolume mount it. This reuses the exact registry, credentials,
and mirroring you already run for images, with no separate download step and
no cache PVC:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: oci-llama
spec:
  source: oci://registry.internal.corp/models/llama-3.1-8b-q4_k_m@sha256:<digest>
  format: gguf
```

Build a minimal container image that puts the weights at the image root, under
the name LLMKube serves (see `docs/model-storage.md` for the layout), and push
it to your registry:

```dockerfile
FROM scratch
COPY ./oci-llama.gguf /
```

Pin by **digest** so the served model is immutable. A raw model artifact (an
`oras push` with a model media type, a ModelPack or Docker Model Artifact) is
**not** equivalent: under containerd it mounts empty, silently.

**Requirements:**
- `oci://` needs **Kubernetes >= 1.36** on the serving node and **containerd >=
  2.1.0** or **CRI-O >= 1.31**. On older clusters use Options 1 to 4 above.
- Registry credentials come from `InferenceService.spec.imagePullSecrets`, so a
  private mirror needs no extra configuration.
- The image is mounted read-only; the model directory is immutable.

## Offline Operator Installation

### Option 1: Pre-built Container Images

1. On a machine with internet access, pull and save the images. LLMKube's
   image tags are the bare release version with no `v` prefix (`0.10.16`,
   not `v0.10.16`); use the release you will install, which is the chart's
   `appVersion` (`helm show chart llmkube/llmkube | grep appVersion`).

```bash
VERSION=0.10.16   # the operator release you will install

# Pull images
docker pull ghcr.io/defilantech/llmkube-controller:${VERSION}
docker pull ghcr.io/defilantech/llmkube-router-proxy:${VERSION}   # only needed for ModelRouter
docker pull docker.io/curlimages/curl:8.18.0                       # model downloader and cache-prep init containers (shell downloader mode)
docker pull ghcr.io/ggml-org/llama.cpp:server-cuda-b11854
docker pull ghcr.io/ggml-org/llama.cpp:server-b11854

# Save to tar files
docker save ghcr.io/defilantech/llmkube-controller:${VERSION} > llmkube-controller.tar
docker save ghcr.io/defilantech/llmkube-router-proxy:${VERSION} > llmkube-router-proxy.tar
docker save docker.io/curlimages/curl:8.18.0 > curl.tar
docker save ghcr.io/ggml-org/llama.cpp:server-cuda-b11854 > llama-server-cuda.tar
docker save ghcr.io/ggml-org/llama.cpp:server-b11854 > llama-server-cpu.tar
```

The `curlimages/curl` tag is the chart default
(`controllerManager.initContainer.tag`); check `helm show values
llmkube/llmkube` for the release you install. It is needed for the default
`modelSource.downloader: shell`. With `modelSource.downloader: go` the model
staging, cache-prep and verify containers are the operator image instead, so
this mirror is only needed for the containers that still run the init image:
`runtime-cache-prep` (when a service requests a runtime cache and
`modelCache.prep` is not `never`), the page-cache prep and memory guard (when
a service sets `spec.tensorFoldConfig` or `spec.multiNode.memory`), and the
`MetalNode` dial-back verifier. The operator image then has to be pullable in
every namespace that serves or prefetches a Model, not only in
`llmkube-system`.

`server-cuda-b11854` is the tag the operator substitutes for NVIDIA GPU Models
when the InferenceService sets no `image`, so a YAML-driven GPU deploy fails to
pull without it. `server-b11854` is the CPU-only default for Models with no GPU
section. Both come from the same llama.cpp build, which changes only when the
operator is upgraded. AMD and Intel tiers pull different images again: see
[amd-rocm-quickstart.md](amd-rocm-quickstart.md) and
[intel-gpu-quickstart.md](intel-gpu-quickstart.md).

2. Transfer tar files to the air-gapped environment

3. Load images on each node or into your private registry:

```bash
# Load directly on nodes
docker load < llmkube-controller.tar
docker load < llmkube-router-proxy.tar
docker load < curl.tar
docker load < llama-server-cuda.tar
docker load < llama-server-cpu.tar

# Or push to private registry
docker load < llmkube-controller.tar
docker tag ghcr.io/defilantech/llmkube-controller:${VERSION} registry.internal/llmkube-controller:${VERSION}
docker push registry.internal/llmkube-controller:${VERSION}
# ...and the same for the router-proxy, curl and llama.cpp images
```

### Option 2: Helm with Private Registry

```bash
# Add Helm repo (on connected machine)
helm repo add llmkube https://defilantech.github.io/LLMKube
helm pull llmkube/llmkube --version ${VERSION} --untar

# Transfer chart to air-gapped environment, then install:
helm install llmkube ./llmkube \
  --namespace llmkube-system --create-namespace \
  --set controllerManager.image.repository=registry.internal/llmkube-controller \
  --set controllerManager.image.tag=${VERSION} \
  --set controllerManager.routerProxy.repository=registry.internal/llmkube-router-proxy \
  --set controllerManager.routerProxy.tag=${VERSION} \
  --set controllerManager.initContainer.repository=registry.internal/curl \
  --set controllerManager.initContainer.tag=8.18.0
```

The llama.cpp images the operator picks by default still point at
`ghcr.io/ggml-org`. To pull them from your registry, set `image` on each
InferenceService, or set `runtimeImages.llamacpp` in the chart values.
`runtimeImages.llamacpp` replaces the llama.cpp default for every Model, CPU
and GPU alike, so it fits a cluster that serves one kind.

## CLI Commands for Air-Gapped Deployments

In v0.10.16, `llmkube deploy` writes its own default image into
`spec.image` (`ghcr.io/ggml-org/llama.cpp:server` on CPU,
`ghcr.io/ggml-org/llama.cpp:server-cuda13` with `--gpu` on NVIDIA) unless you pass
`--image`. Those tags are not the ones mirrored above, so pass `--image` with
your mirrored image, for example
`--image registry.internal/llama.cpp:server-cuda-b11854`.

```bash
# Deploy from local file
llmkube deploy my-model --gpu \
  --source /mnt/models/model.gguf

# Deploy from PVC (recommended)
llmkube deploy my-model --gpu \
  --source pvc://my-models-pvc/model.gguf

# Deploy with SHA256 integrity verification
llmkube deploy my-model --gpu \
  --source http://model-server.internal:8080/model.gguf \
  --sha256 a1b2c3d4...

# Deploy catalog model with local file override
llmkube deploy llama-3.1-8b --gpu \
  --source-override /mnt/models/llama-3.1-8b-q4_k_m.gguf

# Deploy from file:// URL
llmkube deploy my-model --gpu \
  --source file:///mnt/models/model.gguf

# Deploy from internal HTTP server
llmkube deploy my-model --gpu \
  --source http://model-server.internal:8080/model.gguf
```

## Storage Strategies

### Shared Storage (NFS/GlusterFS)

Best for multi-node clusters:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: model-storage
spec:
  capacity:
    storage: 100Gi
  accessModes:
    - ReadOnlyMany
  nfs:
    server: nfs.internal
    path: /exports/models
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: model-storage
spec:
  accessModes:
    - ReadOnlyMany
  resources:
    requests:
      storage: 100Gi
```

### Local Storage with Node Affinity

For single-node or node-specific deployments:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: local-llama
spec:
  modelRef: local-llama
  replicas: 1
  # Add node selector to ensure pod lands on node with model
  # (configure via Deployment after creation)
```

## Troubleshooting

### Model Status Shows "Failed"

```bash
# Check model status
kubectl describe model my-model

# Common issues:
# - "SourceNotAllowed" condition - the local source is outside
#   modelSource.allowedHostPathRoots (empty by default as of 0.9.0;
#   see the breaking-change section above)
# - "file does not exist" - Model path is incorrect or not accessible
# - "permission denied" - File permissions issue
# - "copy incomplete" - Disk space or I/O error
```

### File Not Found on Node

```bash
# Verify file exists on the node
kubectl debug node/NODE_NAME -it --image=busybox -- ls -la /mnt/models/

# Check if path is mounted in the pod
kubectl exec -it POD_NAME -- ls -la /models/
```

### Permission Denied

```bash
# Check file permissions (should be readable by container user)
ls -la /mnt/models/model.gguf

# Fix permissions
chmod 644 /mnt/models/model.gguf
```

## SHA256 Integrity Verification

LLMKube supports built-in SHA256 verification for model integrity — critical for compliance environments where model provenance must be assured.

### Spec-Level Verification

Set the expected hash in the Model spec. The controller computes the hash after download and fails the model if it doesn't match:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: verified-llama
spec:
  source: http://model-server.internal:8080/llama-3.1-8b-q4_k_m.gguf
  sha256: "a1b2c3d4e5f6...64-char-hex-string..."
  format: gguf
```

### CLI Usage

```bash
# Deploy with integrity verification
llmkube deploy my-model --gpu \
  --source http://model-server.internal:8080/model.gguf \
  --sha256 a1b2c3d4e5f6...

# Compute hash of a local file first
sha256sum /mnt/models/model.gguf
```

### Status Tracking

The computed SHA256 is always stored in `status.sha256`, even when no expected hash is provided. This lets you audit deployed models:

```bash
kubectl get model my-model -o jsonpath='{.status.sha256}'
```

**Note:** SHA256 verification is not available for `pvc://` sources since the controller does not mount the PVC.

## Security Considerations

1. **Model Integrity**: Use the `sha256` field to verify model checksums automatically
2. **Host-Path Allowlist**: Keep `modelSource.allowedHostPathRoots` as narrow as possible (dedicated model directories, not `/` or `/mnt`); the allowlist limits which node paths a Model's local `spec.source` can make the operator mount. It does not inspect an InferenceService's `spec.extraVolumes`; Pod Security Admission on the namespace is what refuses a hostPath there (see the [trust model](../SECURITY.md#trust-model))
3. **File Permissions**: Restrict model file access to necessary users/groups
4. **Network Segmentation**: Ensure internal model servers are properly firewalled
5. **Audit Logging**: Track model deployments and access events through the controller's structured logs and Prometheus metrics. For SOC 2 / HIPAA / FedRAMP environments, forward operator logs to your SIEM via Vector, Fluent Bit, or your existing logging stack.

## Next Steps

- [GPU Setup Guide](gpu-setup-guide.md) - Configure GPU acceleration
- [Model Cache Guide](MODEL-CACHE.md) - Manage cached models
- [Multi-GPU Deployment](MULTI-GPU-DEPLOYMENT.md) - Scale to multiple GPUs

## Support

- **Issues**: [GitHub Issues](https://github.com/defilantech/LLMKube/issues)
- **Documentation**: [README.md](../README.md)
