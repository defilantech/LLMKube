# Strix Halo Quickstart

This guide walks through onboarding an AMD Strix Halo (Ryzen AI Max+ 395, gfx1151) node into an LLMKube cluster and running an LLM on the integrated GPU.

## Prerequisites

- Strix Halo node with at least 4 GB UMA reservation in BIOS
- Linux kernel ≥ 6.15 (6.18.4+ recommended for gfx1151 stability)
- `amdgpu` kernel module loaded
- LLMKube operator installed
- kubectl configured for your cluster

## Step 1: Verify Host Prerequisites

Check the kernel version and that `amdgpu` is loaded:

```bash
uname -r
lsmod | grep amdgpu
ls -la /dev/dri/
```

Expected: kernel ≥ 6.15, `amdgpu` listed, and at least `renderD128` present.

On kernel [≥ 6.15, amdgpu](https://github.com/torvalds/linux/blob/d5b6dc381db93ff2d1888f7d99c06e0bd85f4083/drivers/gpu/drm/amd/amdgpu/amdgpu_ttm.c#L2190) sizes the GTT aperture from `ttm.pages_limit`.
Older versions of this guide used the `amdgpu.gttsize` argument: it is deprecated and should be removed if present.

Add or update these arguments in your bootloader:

```text
amd_iommu=off
ttm.pages_limit=32505856
ttm.page_pool_size=32505856
amdgpu.vm_fragment_size=8
amdgpu.lockup_timeout=20000
```

Both TTM values above target **124 GiB** on a 128 GiB node, using 4 KiB pages (`124 × 262144 = 32505856`).
The `ttm.pages_limit` sets the allocation limit and GTT aperture; `ttm.page_pool_size` caps how many freed pages TTM caches for reuse (by default, half of RAM).
Keep them at the same target for this recipe.
Adjust both for your node's RAM, BIOS UMA reservation, and OS/workload headroom; these limits do not reserve RAM for the OS.

The `amdgpu.lockup_timeout=20000` raises the GPU lockup/reset timeout to 20s (from the ~10s default): under sustained heavy inference on gfx1151 (long-context coder runs, draft/MTP decode) the default timeout can trip a spurious GPU reset ("device lost") that kills the llama-server backend mid-run.

A value of 20s avoids the false positive without masking a genuine hang.

Reboot after applying. Confirm they're live:

```bash
cat /proc/cmdline | tr ' ' '\n' | grep -E 'ttm\.(pages_limit|page_pool_size)|amd_iommu|amdgpu\.(vm_fragment_size|lockup_timeout)'
```

Check the boot log for [GTT sizing warnings](#gtt-sizing-warnings) as well.

For Talos nodes, set these in the machine config `customization.extraKernelArgs` and include the `siderolabs/amdgpu` and `siderolabs/amd-ucode` system extensions. See the [Talos AMD GPU guide](https://docs.siderolabs.com/talos/v1.13/configure-your-talos-cluster/hardware-and-drivers/amd-gpu) for the full Talos recipe.

## Step 2: Install the ROCm GPU Operator

The [ROCm GPU Operator](https://instinct.docs.amd.com/projects/gpu-operator/en/latest/index.html) is the recommended way to expose AMD GPUs to Kubernetes. It bundles the device plugin, Node Feature Discovery rules, and (optionally) a metrics exporter.

Add the Helm repo and install:

```bash
helm repo add rocm https://rocm.github.io/gpu-operator
helm repo update
helm install rocm-gpu-operator rocm/gpu-operator \
  --namespace kube-system --create-namespace
```

Strix Halo is integrated, not discrete, so disable the operator's in-cluster driver loading (the kernel module is already loaded by the host):

```yaml
# values.yaml
kmm:
  enabled: true
installdefaultNFDRule: true
deviceConfig:
  spec:
    driver:
      enable: false
      blacklist: false
metricsExporter:
  enable: true
  prometheus:
    serviceMonitor:
      enable: true
      interval: 30s
```

For Strix Halo, the default NFD rules detect the iGPU by device ID and miss it. Add a kernel-module-based rule instead:

```yaml
apiVersion: nfd.k8s-sigs.io/v1alpha1
kind: NodeFeatureRule
metadata:
  name: amdgpu-rules
spec:
  rules:
    - name: "amdgpu kernel module"
      labels:
        feature.node.kubernetes.io/amd-gpu: "true"
      matchFeatures:
        - feature: "kernel.loadedmodule"
          matchExpressions:
            amdgpu: {op: Exists}
```

This labels any node with the `amdgpu` module loaded with `feature.node.kubernetes.io/amd-gpu: "true"`, which the ROCm operator matches on.

For a deeper Strix Halo walkthrough including a PyTorch verification job, see the [strixhalo.wiki Kubernetes guide](https://strixhalo.wiki/Guides/Kubernetes).

### Alternative: rocm/k8s-device-plugin

For a lighter setup (no operator, no metrics exporter), use the upstream `rocm/k8s-device-plugin` image directly. NFD is still useful here for labeling Strix Halo nodes with `feature.node.kubernetes.io/amd-gpu: "true"` (the device plugin uses this label to target AMD nodes), so install NFD and apply the kernel-module-based rule from the operator section above even if you skip the operator itself. Example DaemonSet:

```yaml
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: amd-gpu-device-plugin
  namespace: kube-system
spec:
  selector:
    matchLabels:
      app.kubernetes.io/component: amd-gpu-device-plugin
  template:
    metadata:
      labels:
        app.kubernetes.io/component: amd-gpu-device-plugin
    spec:
      nodeSelector:
        feature.node.kubernetes.io/amd-gpu: "true"
      priorityClassName: system-node-critical
      containers:
      - name: amd-gpu-device-plugin
        image: docker.io/rocm/k8s-device-plugin:1.31.0.10
        resources:
          requests:
            cpu: 10m
            memory: 32Mi
          limits:
            memory: 64Mi
        securityContext:
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          capabilities:
            drop: ["ALL"]
        volumeMounts:
        - name: dev-dri
          mountPath: /dev/dri
          readOnly: true
        - name: sys
          mountPath: /sys
          readOnly: true
        - name: device-plugins
          mountPath: /var/lib/kubelet/device-plugins
      volumes:
      - name: dev-dri
        hostPath:
          path: /dev/dri
      - name: sys
        hostPath:
          path: /sys
      - name: device-plugins
        hostPath:
          path: /var/lib/kubelet/device-plugins
```

Apply:

```bash
kubectl apply -f amd-gpu-device-plugin.yaml
```

This image advertises `amd.com/gpu` for every AMD render node it sees. Add your own nodeSelector or taints to restrict scheduling.

## Step 3: Verify GPU Resources

Check that nodes now advertise the AMD GPU resource:

```bash
kubectl get nodes -o custom-columns=NAME:.metadata.name,AMD:.status.allocatable."amd\.com/gpu"
```

Expected: at least one node shows a non-zero `amd.com/gpu` value.

Confirm the NFD label is applied:

```bash
kubectl get nodes --show-labels | grep amd-gpu
```

## Step 4: Deploy a Model

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata:
  name: phi-4-strix
  namespace: default
spec:
  source: https://huggingface.co/microsoft/Phi-4-mini-instruct-gguf/resolve/main/Phi-4-mini-instruct-q4_0.gguf
  format: gguf
  hardware:
    accelerator: vulkan
    gpu:
      enabled: true
      count: 1
      vendor: amd
      runtime: vulkan
      resourceName: amd.com/gpu
      layers: -1
  resources:
    cpu: "2"
    memory: "4Gi"
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: phi-4-strix
  namespace: default
spec:
  modelRef: phi-4-strix
  replicas: 1
  resources:
    gpu: 1
    cpu: "2"
    memory: "4Gi"
  podSecurityContext:
    runAsUser: 0
    runAsGroup: 0
    fsGroup: 0
```

Three fields here are load-bearing and easy to get wrong:

- `accelerator: vulkan`. The enum is `cpu;metal;cuda;rocm;intel;vulkan;npu`. There
  is no `amd` value, so a Model that sets one is rejected at apply time.
- `gpu.runtime: vulkan`. This, together with `vendor: amd`, is what selects
  LLMKube's hardware-validated Vulkan image. With the runtime left unset the
  Model still applies and the pod still reaches Ready, but it is served by the
  upstream CPU-only `llama.cpp:server` tag, so none of the `Vulkan0` log
  markers in Step 5 appear and throughput is roughly half what the GPU
  delivers.
- `gpu.resourceName: amd.com/gpu`. Setting `runtime: vulkan` normally switches
  the request to the shared `devic.es/dri-render` resource, which the device
  plugin installed in Step 2 does not advertise, so the pod would sit Pending.
  An explicit `resourceName` always wins, and keeps this guide on the
  `amd.com/gpu` plugin it just set up. On a cluster running the generic
  device plugin instead, drop this field and see the
  [AMD ROCm quickstart](amd-rocm-quickstart.md) for the `devic.es/dri-render`
  path.

Apply:

```bash
kubectl apply -f phi-4-strix.yaml
```

## Step 5: Verify Scheduling and Offload

Watch resource state:

```bash
kubectl get model phi-4-strix -w
kubectl get inferenceservice phi-4-strix -w
kubectl get pods -l app=phi-4-strix -o wide
```

Check the pod landed on a Strix Halo node and got `amd.com/gpu`:

```bash
kubectl get deploy phi-4-strix -o jsonpath='{.spec.template.spec.containers[0].resources.limits}{"\n"}{.spec.template.spec.tolerations}{"\n"}'
```

Confirm GPU offload in logs:

```bash
POD=$(kubectl get pod -l app=phi-4-strix -o jsonpath='{.items[0].metadata.name}')
kubectl logs "$POD" -c llama-server --tail=200
```

Expected log markers:

- `loaded Vulkan0 backend` (or `ROCm` if using a ROCm-tier image)
- `using device Vulkan0`
- `offloaded ... layers to GPU`

## Step 6: Measure Token Throughput

Port-forward and run a request:

```bash
kubectl port-forward svc/phi-4-strix 8080:8080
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

## Troubleshooting

### renderD128 not present

The `amdgpu` module isn't loaded or the kernel is too old. Verify:

```bash
lsmod | grep amdgpu
dmesg | grep amdgpu
```

### Ready, but serving from CPU at roughly half speed

The pod is Ready and reports no error, but throughput is about half what the
GPU should deliver. The serving container could not open `/dev/dri/renderD128`,
so llama.cpp fell back to CPU without failing.

`fsGroup` does nothing for device access. The container must carry the node's
**render** group in `supplementalGroups`. Read the real GID from the node:

```bash
stat -c '%g' /dev/dri/renderD128
```

Then set it cluster-wide:

```yaml
# values.yaml
controllerManager:
  driRenderGID: 991   # whatever the command above printed
```

The GID is node-local and has no portable value, so this defaults to `0`
(disabled). Two traps worth knowing:

- **44 is not the render group.** It is `video`, which owns `card0`, not the
  render node. Setting 44 grants access to the wrong device.
- **`render` is dynamically allocated**, so it differs per host (991 on Ubuntu
  26.04, other values elsewhere). Always read it rather than assuming.

Confirm it took effect on a running pod:

```bash
kubectl get pod <pod> -o jsonpath='{.spec.securityContext.supplementalGroups}'
kubectl exec <pod> -- ls -ln /dev/dri/
```

The GID in `supplementalGroups` must match the group shown against
`renderD128`.

#### Nodes with different render GIDs

One cluster-wide value cannot be right when the nodes disagree. Label each GPU
node with its own GID instead:

```bash
kubectl label node <node> llmkube.dev/dri-render-gid=991
```

- **The label wins over `driRenderGID`**, which then only covers the render
  nodes that carry no label. With every GPU node labeled you can leave it at `0`.
- **The label counts once the node advertises `devic.es/dri-render`.** On a node
  without the device it is ignored, so a CPU-only node cannot add a group to
  Vulkan pods. You can label a node before its device plugin is up; the GID is
  picked up when the plugin registers. A `spec.multiNode` member is the
  exception: it is pinned to its node, so that node's label always counts.
- **A pod gets the GID of every node it could be scheduled on.** The groups are
  fixed when the pod is created, before a node is picked. Narrow the set with
  `spec.nodeSelector` or a required `spec.affinity`. A `spec.multiNode` member
  is pinned to its node and gets exactly that node's GID.
- **Labeling a node can restart running services.** If a service's pods need a
  group they do not have yet, its Deployment rolls, subject to
  `spec.rolloutPolicy`. When one of several labeled nodes leaves the cluster,
  its group stays until the next change to the pod template, so the services on
  the other nodes keep running.
- **An unusable value is ignored** (not a number, or `0`, the root group) and
  the service gets an `InvalidDRIRenderGIDLabel` Warning event. Only nodes the
  service's pods could take a GID from are reported.

The label applies where `driRenderGID` does: to pods that request
`devic.es/dri-render`. A service that sets `spec.podSecurityContext` owns its
`supplementalGroups`, and neither the label nor the chart value is added.

**Trust boundary.** Whoever can label a render node chooses a supplemental group
for the Vulkan pods that could be scheduled there, and can restart them by
changing it. That includes the node itself: the Kubernetes `NodeRestriction`
admission plugin does not restrict `llmkube.dev/*` labels, and a kubelet also
reports its own `devic.es/dri-render` capacity, so a compromised node can pass
the device check. On a multi-tenant cluster, do one of these:

- Scope Vulkan workloads to trusted nodes with `spec.nodeSelector`. Select on a
  label under `node-restriction.kubernetes.io/`, which `NodeRestriction` stops a
  kubelet from setting on itself. It could give itself any ordinary pool label.
- Add an admission policy that limits who may set `llmkube.dev/dri-render-gid`.

### Insufficient amd.com/gpu

Device plugin or operator not running on the Strix Halo node. Check pod logs:

```bash
kubectl logs -n kube-system -l app.kubernetes.io/component=amd-gpu-device-plugin
# or
kubectl logs -n kube-system deployment/rocm-gpu-operator
```

### NFD label missing

The operator uses `feature.node.kubernetes.io/amd-gpu: "true"` to discover nodes. If the default NFD rule misses Strix Halo (it often does for iGPUs), apply the kernel-module-based rule shown in Step 2.

### GTT ceiling too low

Missing TTM arguments or an old `amdgpu.gttsize` override can leave the GTT
ceiling below the intended target. Confirm the TTM arguments from
[Step 1](#step-1-verify-host-prerequisites) are in `/proc/cmdline` and inspect
the boot log:

```bash
cat /proc/cmdline | tr ' ' '\n' | grep -E 'ttm\.(pages_limit|page_pool_size)|amd_iommu'
sudo dmesg | grep -Ei 'gtt|ttm'
```

### GTT sizing warnings

On kernel ≥ 6.15, these boot warnings indicate a stale `amdgpu.gttsize`
setting:

- `Configuring gttsize via module parameter is deprecated`: remove the old
  argument and use `ttm.pages_limit` instead.
- `GTT size has been set as X but TTM size has been set as Y`: the old GTT
  override and TTM allocation limit disagree (the log prints sizes in bytes).
  The override wins for the aperture, but TTM still enforces its own limit,
  so the reported GTT size can exceed the memory available to ROCm/HIP.

This follows the [kernel's GTT initialization](https://github.com/torvalds/linux/blob/v6.15/drivers/gpu/drm/amd/amdgpu/amdgpu_ttm.c#L1964-L1979).
Remove `amdgpu.gttsize` from the bootloader or module options, set
`ttm.pages_limit` and `ttm.page_pool_size` to the same target page count,
regenerate the boot configuration as required by your distribution, and
reboot. Repeat the checks above: both warnings should be gone. Check for a
leftover boot argument explicitly (expected: no output):

```bash
cat /proc/cmdline | tr ' ' '\n' | grep '^amdgpu\.gttsize='
```

### OOM under load

The amdgpu GTT pins system RAM the kernel OOM-killer can't reclaim. On UMA nodes running multiple GPU pods, the heaviest pod can deadlock the node under sustained memory pressure. Configure a userspace OOM manager to kill the largest pod (by current memory usage) under sustained memory PSI pressure, while keeping system and runtime classes (kubelet, containerd) protected.

### GPU reset / "device lost" under sustained load

A spurious amdgpu reset (ring timeout, "device lost") kills the inference backend mid-run on long or draft/MTP-heavy workloads. Raise the GPU lockup timeout with `amdgpu.lockup_timeout=20000` (see [Step 1](#step-1-verify-host-prerequisites)) and reboot. Confirm it's live:

```bash
cat /proc/cmdline | tr ' ' '\n' | grep lockup_timeout
```

If resets persist after the bump, the workload is genuinely hanging the GPU rather than hitting a false timeout; check `dmesg | grep -i amdgpu` for the failing ring and reduce context length or draft depth.

## See also

- [Intel GPU quickstart](intel-gpu-quickstart.md) — same pattern, different vendor
- [NVIDIA GPU setup guide](gpu-setup-guide.md) — GKE-specific NVIDIA flow
- [Talos AMD GPU guide](https://docs.siderolabs.com/talos/v1.13/configure-your-talos-cluster/hardware-and-drivers/amd-gpu) — Talos-specific kernel args and extensions
- [strixhalo.wiki Kubernetes guide](https://strixhalo.wiki/Guides/Kubernetes) — full Strix Halo k8s walkthrough with PyTorch verification
- [kyuz0/amd-strix-halo-toolboxes](https://github.com/kyuz0/amd-strix-halo-toolboxes) — reference container images and host tuning
