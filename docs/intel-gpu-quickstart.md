# Intel GPU Quickstart

This guide walks through deploying an LLM on Intel GPUs with LLMKube.

## Prerequisites

- Kubernetes cluster with Intel GPU device plugin installed
- At least one node advertising Intel GPU resources
- LLMKube operator installed
- kubectl configured for your cluster

## Step 1: Verify Intel GPU Resources

Check allocatable Intel GPU resources on nodes:

```bash
kubectl get nodes -o custom-columns=NAME:.metadata.name,I915:.status.allocatable."gpu\.intel\.com/i915",XE:.status.allocatable."gpu\.intel\.com/xe"
```

Expected result: at least one of `gpu.intel.com/i915` or `gpu.intel.com/xe` is non-empty on a node.

## Step 2: Configure Resource Key (Optional)

By default, the controller uses `gpu.intel.com/i915` for Intel workloads.

If your cluster uses `gpu.intel.com/xe`, configure the controller:

```bash
kubectl -n llmkube-system set env deployment/llmkube-controller-manager LLMKUBE_INTEL_GPU_RESOURCE=gpu.intel.com/xe
kubectl -n llmkube-system rollout status deployment/llmkube-controller-manager
```

## Step 3: Deploy a Model with Intel Accelerator

### Option A: CLI

```bash
llmkube deploy phi-4-mini \
  --gpu \
  --gpu-count 1 \
  --accelerator intel
```

Notes:

- `--accelerator intel` sets model hardware accelerator to Intel.
- Default Intel runtime image is `ghcr.io/ggml-org/llama.cpp:server-intel`.

### Option B: Kubernetes YAML

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: intel-phi4
  namespace: default
spec:
  source: https://huggingface.co/microsoft/Phi-4-mini-instruct-gguf/resolve/main/Phi-4-mini-instruct-q4_0.gguf
  format: gguf
  hardware:
    accelerator: intel
    gpu:
      enabled: true
      count: 1
      vendor: intel
      layers: -1
  resources:
    cpu: "2"
    memory: "4Gi"
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: intel-phi4
  namespace: default
spec:
  modelRef: intel-phi4
  replicas: 1
  image: ghcr.io/ggml-org/llama.cpp:server-intel
  resources:
    gpu: 1
    cpu: "2"
    memory: "4Gi"
  podSecurityContext:
    runAsUser: 0
    runAsGroup: 0
    fsGroup: 0
```

Apply:

```bash
kubectl apply -f intel-phi4.yaml
```

## Step 4: Verify Scheduling and Offload

Watch resource state:

```bash
kubectl get model intel-phi4 -w
kubectl get inferenceservice intel-phi4 -w
kubectl get pods -l app=intel-phi4 -o wide
```

Check deployment resource limits and toleration key:

```bash
kubectl get deploy intel-phi4 -o jsonpath='{.spec.template.spec.containers[0].resources.limits}{"\n"}{.spec.template.spec.tolerations}{"\n"}'
```

Expected to include Intel GPU resource key (for example `gpu.intel.com/i915`).

Confirm SYCL backend and GPU offload in logs:

```bash
POD=$(kubectl get pod -l app=intel-phi4 -o jsonpath='{.items[0].metadata.name}')
kubectl logs "$POD" -c llama-server --tail=200
```

Expected log markers:

- `loaded SYCL backend`
- `using device SYCL0`
- `offloaded ... layers to GPU`

## Step 5: Measure Token Throughput

Port-forward and run a request:

```bash
kubectl port-forward svc/intel-phi4 8080:8080
```

In another terminal:

```bash
curl -s http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{
    "messages": [{"role": "user", "content": "Explain Kubernetes in one sentence."}],
    "max_tokens": 128,
    "temperature": 0.2,
    "stream": false
  }' | jq '.timings.prompt_per_second, .timings.predicted_per_second'
```

- `prompt_per_second` is prompt token throughput.
- `predicted_per_second` is generation throughput.

## Serving on an Intel NPU

Core Ultra processors carry an NPU, which the `intel_vpu` kernel driver exposes
as `/dev/accel/accel*`. It suits small encoder workloads such as embeddings,
rerank and speech-to-text. Set `accelerator: npu` on the Model and serve it
with `runtime: generic` and an image that targets the NPU, such as OpenVINO
Model Server.

### Prerequisites

- `intel_vpu` loaded on the node, so `/dev/accel/accel0` exists.
- Intel's [NPU device plugin](https://github.com/intel/intel-device-plugins-for-kubernetes/tree/main/cmd/npu_plugin),
  installed with its NFD overlay or through the Intel Device Plugin Operator
  (`NpuDevicePlugin`). It advertises `npu.intel.com/accel` and mounts the
  device into any container that requests it.

Check that a node advertises it:

```bash
kubectl get nodes -o custom-columns=NAME:.metadata.name,NPU:.status.allocatable."npu\.intel\.com/accel"
```

### What `accelerator: npu` does

- `status.acceleratorReady` is true only when a node advertises
  `npu.intel.com/accel`.
- By default the pod requests one `npu.intel.com/accel`, so the plugin mounts
  `/dev/accel` and the pod needs no `hostPath` volume and no `privileged`
  security context.
- With no `hardware.gpu.count` set, nothing from the GPU path applies: no GPU
  taint toleration, no render group from `--dri-render-gid`, and no `GPUQuota`
  charge. A tainted node needs its toleration set by hand (see
  [A tainted NPU node](#a-tainted-npu-node)).
- Setting `hardware.gpu.count`, or `spec.resources.gpu` on the
  InferenceService, requests that many `npu.intel.com/accel`, adds the device
  taint toleration and charges that many to `GPUQuota`. Use it on a node with
  more than one NPU, or once the plugin's sharing is raised (below).
- `hardware.gpu.resourceName` overrides `npu.intel.com/accel` in both the
  readiness check and the pod request, for another vendor's NPU plugin.
- It currently pairs with the `generic` runtime. Other runtimes are not
  rejected, but they select their own GPU or CPU images.

### Example: OpenVINO Model Server embeddings

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: embed
spec:
  source: hf://OpenVINO/Qwen3-Embedding-0.6B-int8-ov
  format: custom
  hardware:
    accelerator: npu
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: embed
spec:
  modelRef: embed
  runtime: generic
  skipModelInit: true
  mode: embedding
  image: openvino/model_server:2026.4.1-gpu
  args: [--source_model, OpenVINO/Qwen3-Embedding-0.6B-int8-ov, --task, embeddings,
         --target_device, NPU, --pooling, LAST, --max_length, "4096", --truncate, "true",
         --model_repository_path, /tmp/models, --cache_dir, /tmp/ov-cache, --rest_port, "8080"]
```

The scheduler places the pod on a node that advertises `npu.intel.com/accel`,
so a `nodeSelector` is only needed to pick one NPU node out of several.

OVMS runs as the image's non-root user (uid 5000), and with the device plugin
the pod needs no `privileged` security context, so `--model_repository_path`
and `--cache_dir` have to point at a directory that user can write. The example
uses `/tmp`. `/models` does not work: with `skipModelInit: true` LLMKube mounts
no model cache in the pod, so `/models` is a path in the image that user cannot
write (`Permission denied`), and where LLMKube does stage a model, it mounts
`/models` read-only in the serving container.

Under `/tmp` the model is downloaded again whenever the container restarts. To
keep it, mount a volume that user can write through `extraVolumes` and
`extraVolumeMounts` (a claim may need `spec.podSecurityContext.fsGroup`), and
point both paths at it.

If the server runs as a non-root user and the node's `/dev/accel/accel0` is
group-owned (for example `render`, mode `0660`), add that group's GID through
`spec.podSecurityContext.supplementalGroups`.

### A tainted NPU node

With no `hardware.gpu.count` set, `accelerator: npu` adds no toleration, and a
count adds only the device taint toleration (`npu.intel.com/accel`). On a node
with a `NoSchedule` taint the pod does not tolerate, for example a Core Ultra
node tainted `gpu.intel.com/i915=present:NoSchedule` for its iGPU, the pod
stays Pending, and only its `FailedScheduling` event names the taint. Add the
toleration to the InferenceService:

```yaml
spec:
  tolerations:
    - key: gpu.intel.com/i915
      operator: Equal
      value: present
      effect: NoSchedule
```

`spec.tolerations` reaches the pod of every InferenceService, GPU or not.

### One pod per NPU by default

The plugin's `-shared-dev-num` flag defaults to `1`, so a node with one NPU
advertises one `npu.intel.com/accel`. A second NPU pod on that node stays
Pending with `Insufficient npu.intel.com/accel` until the first one goes away.
To let several pods share the device, start the plugin with
`-shared-dev-num=N`, or set `sharedDevNum: N` on the `NpuDevicePlugin`
resource when it is installed through the operator. With
`hardware.gpu.resourceName` overridden, the pod still stays Pending, but the
InferenceService's `status.waitingFor` does not name the resource.

## Troubleshooting

### ErrImagePull for Intel runtime

Use:

```text
ghcr.io/ggml-org/llama.cpp:server-intel
```

If pulling private images from GHCR, configure `imagePullSecrets` on the controller or workload namespace.

### Init container permission denied on /models

If `model-downloader` fails with permission denied errors, set `podSecurityContext` on the InferenceService:

```yaml
podSecurityContext:
  runAsUser: 0
  runAsGroup: 0
  fsGroup: 0
```

### WaitingForGPU or Insufficient GPU events

- Verify node allocatable resource key matches controller configuration.
- If nodes expose `gpu.intel.com/xe`, set `LLMKUBE_INTEL_GPU_RESOURCE=gpu.intel.com/xe`.
- Check pod events:

```bash
kubectl describe pod -l app=intel-phi4
```
