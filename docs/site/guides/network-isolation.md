---
title: Network isolation (sandbox mode)
description: Restrict InferenceService pods so they are reachable only through configured gateways and have zero internet egress. Covers modes, minimum-mode floors, gateway and Prometheus peer configuration, prefetch requirements, Metal Agent relays, and CNI verification.
---

# Network isolation (sandbox mode)

By default, every Kubernetes `ClusterIP` Service is reachable from every pod in
the cluster, and every pod has unrestricted outbound egress. Enabling LLMKube's
network isolation makes the `InferenceService` controller reconcile an owned
`NetworkPolicy` (`<service>-isolation`) per `InferenceService` so inference
pods only accept traffic from approved gateways, the operator, and metrics
scrapers, and (in `Strict` mode) can reach only cluster DNS.

## Prerequisites

- A CNI plugin that enforces Kubernetes `NetworkPolicy` (for example Cilium,
  Calico, Antrea, or kube-router). Basic CNIs such as Kind's default `kindnet`
  accept `NetworkPolicy` objects without enforcing them.
- For `Strict` mode: weights must be pre-staged (`pvc://`, `oci://`, or an
  allowlisted local source) or prefetched into the cache claim so the serving
  pod mounts the cache read-only without a downloader init container. The
  controller requests that prefetch automatically for a remote `Model`
  (`http://`, `https://`, `hf://`, `s3://`, or a bare Hugging Face repo ID with
  `spec.files`) and holds the workload until the cache is staged.

## Modes

Network isolation supports three modes, ordered by strictness
(`Disabled < IngressOnly < Strict`):

| Mode | Ingress | Egress | `automountServiceAccountToken` | `NetworkIsolated` condition |
|---|---|---|---|---|
| `Disabled` | Unmanaged (no owned `NetworkPolicy`) | Unmanaged | Unset unless explicitly specified | `False` (`Disabled`) |
| `IngressOnly` | Default-deny except allowed peers on serving port | Unrestricted | Defaults to `false` | `False` (`IngressOnly`) |
| `Strict` | Default-deny except allowed peers on serving port | Default-deny except DNS (UDP/TCP 53, 5353) and allowed egress | Defaults to `false` | `True` (`Enforced`) |

`IngressOnly` is the migration step for services whose pods still pull remote
weights at startup before moving to `Model.spec.prefetch`.

Every reconciled `InferenceService` reports both the `NetworkIsolated` status
condition and the `llmkube_inferenceservice_network_isolated{inferenceservice,namespace,mode}`
Prometheus gauge, even when `Disabled`, so platform teams can audit isolation
coverage cluster-wide.

## What is allowed automatically

When `IngressOnly` or `Strict` is active, the controller automatically allows:

- **`controller-manager`** (scoped by both `namespaceSelector` to the operator
  namespace and `podSelector` `control-plane: controller-manager`): needed for
  `ModelPool` idle checks, drain-before-rollout (`/slots`, `/metrics`), and
  `LoRAAdapter` (`/load_lora_adapter`, `/unload_lora_adapter` for SGLang and
  `/v1/load_lora_adapter`, `/v1/unload_lora_adapter` for vLLM).
- **Same-namespace `ModelRouter` `router-proxy` pods** (`podSelector` matching
  `inference.llmkube.dev/model-router` with no `namespaceSelector`): restricted
  to the `InferenceService`'s own namespace so pods in other tenant namespaces
  cannot spoof the label. Add cross-namespace `ModelRouter` namespaces
  explicitly under `networkIsolation.allowedIngress`.
- **Cluster DNS** (`Strict` mode only): UDP and TCP ports `53` and `5353`
  (CoreDNS post-DNAT container port) to `kube-system` / `k8s-app: kube-dns`
  (overridable via `networkIsolation.dns`).

## Helm configuration and gateway examples

Configure fleet-wide defaults, a mandatory floor, and tight
`namespaceSelector` + `podSelector` peers for your gateway data plane and
Prometheus scraper in `values.yaml`. Always scope gateway, EndpointPicker
(EPP), and scraper peers with both namespace and pod selectors rather than
namespace-wide rules.

```yaml
networkIsolation:
  # Fleet default when spec.networkIsolation.mode is unset.
  defaultMode: Strict
  # Minimum floor enforced across all InferenceServices; tenant specs cannot
  # downgrade below this mode.
  minMode: Strict
  # Prevent tenant InferenceServices from appending additionalIngress or
  # additionalEgress peers.
  allowServiceOverrides: false

  allowedIngress:
    # 1. AgentGateway + EndpointPicker (EPP) — native Gateway API Inference Extension data plane
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: agentgateway-system
      podSelector:
        matchLabels:
          app.kubernetes.io/name: agentgateway
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: llm-inference
      podSelector:
        matchLabels:
          app.kubernetes.io/name: endpoint-picker

    # 2. LiteLLM proxy (if deployed in-cluster)
    # - namespaceSelector:
    #     matchLabels:
    #       kubernetes.io/metadata.name: litellm
    #   podSelector:
    #     matchLabels:
    #       app.kubernetes.io/name: litellm

    # 3. Apache APISIX data plane
    # - namespaceSelector:
    #     matchLabels:
    #       kubernetes.io/metadata.name: apisix
    #   podSelector:
    #     matchLabels:
    #       app.kubernetes.io/name: apisix

    # 4. Envoy AI Gateway data plane
    # - namespaceSelector:
    #     matchLabels:
    #       kubernetes.io/metadata.name: envoy-gateway-system
    #   podSelector:
    #     matchLabels:
    #       gateway.envoyproxy.io/owning-gateway-name: llm-gateway

    # 5. Generic / in-house proxy
    # - namespaceSelector:
    #     matchLabels:
    #       kubernetes.io/metadata.name: platform-gateway
    #   podSelector:
    #     matchLabels:
    #       app: internal-llm-proxy

  # Prefer pod-scoped Prometheus selectors over namespace-wide
  # networkPolicies.metricsScrapeNamespaces.
  metricsScrapePeers:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: monitoring
      podSelector:
        matchLabels:
          app.kubernetes.io/name: prometheus
```

## Per-InferenceService configuration

When `networkIsolation.allowServiceOverrides` is `true`, an individual
`InferenceService` can opt in or add narrow peers:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: qwen3-strict
spec:
  modelRef: qwen3-prefetched
  networkIsolation:
    mode: Strict
```

## Prefetch requirement in Strict mode

In `Strict` mode, outbound internet egress is blocked on the serving pod. When
a service references a remote `Model` (`http://`, `https://`, `hf://`, `s3://`,
or a bare Hugging Face repo ID with `spec.files`) and no explicit
`additionalEgress` (when the operator allows service overrides), the controller
treats the service as requesting a prefetch
into the claim its pods mount. It reconciles the isolation `NetworkPolicy`,
holds the workload without creating a Deployment, and reports
`ModelPrefetched=False` with reason `WaitingForPrefetch` plus
`SchedulingStatus=WaitingForPrefetch` until the Model controller's prefetch Job
fills the claim. The serving pod then mounts `/models` read-only with no
downloader init container.

If the spec cannot be prefetched, the controller refuses to launch a hanging
pod: it reports `NetworkIsolated=False` with reason `PrefetchRequired`, sets the
phase to `Failed`, and names the cause. That covers `modelCache.persistence:
Ephemeral`, model caching disabled on the operator (`--model-cache-path` unset),
a runtime the operator does not stage (TGI, `generic` without `stageModel`, or
`skipModelInit: true`), a draft Model reference, a bare Hugging Face repo ID
without `spec.files`, and a source the downloader does not stage ahead of time.

To satisfy `Strict` mode for such a spec, or to opt in explicitly:
- Set `spec.modelCache.prefetch: true` on the `InferenceService` (explicit
  requests use the same hold and read-only `/models` mount), or
- Fix the incompatible input where possible (use `persistence: Cached`, name
  the files under `spec.files`, enable caching, or use a staged runtime), or
- Serve from a pre-staged `pvc://`, `oci://`, or allowlisted local source, or
- Configure `additionalEgress` for an internal mirror when service overrides
  are allowed, or
- Use `IngressOnly` while migrating models to prefetch.

## Shared HTTP and `/metrics` port note

In-cluster runtimes (`llamacpp`, `vllm`, `sglang`, `tgi`) serve both `/v1/*`
and `/metrics` on the same HTTP container port. Under standard L4
`NetworkPolicy`, allowing Prometheus onto that port grants L4 reachability to
the HTTP listener, so scope `networkIsolation.metricsScrapePeers` tightly by
both namespace and pod selector (or pair with L7 `CiliumNetworkPolicy` in a
later phase). Metal relay pods (`<isvc>-relay`) and `ModelRouter` `router-proxy`
pods expose metrics on a separate port (`9090`), and the controller restricts
Prometheus to `9090` only on Metal relays.

## Special topologies

- **Metal Agent (Apple Silicon)**: In relay mode (the default), the native
  engine binds to `127.0.0.1` only behind the agent's SPKI-pinned TLS ingress.
  The controller attaches `<isvc>-isolation` to the in-cluster `<isvc>-relay`
  pod, restricts Prometheus to port `9090`, and dynamically pins `Strict`
  egress to the live `<isvc>-agent` EndpointSlice IP and port (`/32` or `/128`).
  Legacy direct-endpoint Metal services have no in-cluster pod to isolate and
  report `NetworkIsolated=False` (`MetalLegacyUnsupported`). A Metal service
  that no metal-agent has registered yet, with no relay Deployment either,
  reports `NetworkIsolated=False` (`MetalAgentNotRegistered`) until one does.
- **Multi-node (`spec.multiNode`)**: Multi-node vLLM members currently run with
  `hostNetwork: true` for RDMA/NCCL, which standard Kubernetes `NetworkPolicy`
  does not enforce on most CNIs. These services report `NetworkIsolated=False`
  (`HostNetworkUnsupported`). Secondary-network RDMA/NCCL (Multus / SR-IOV) to
  keep the primary pod network isolated is tracked as a future follow-up on
  [#2694](https://github.com/defilantech/LLMKube/issues/2694).

## Default posture and criteria for flipping the default

`networkIsolation.defaultMode` ships as `Disabled` so existing clusters without
a gateway or without a `NetworkPolicy`-enforcing CNI do not break on upgrade.
The criteria to flip the fleet default from `Disabled` to `Strict` in a future
release are:

1. Phase 2 automatic prefetch and `s3://` prefetch support are shipped and
   tested; the remaining Phase 2 follow-ups tracked on
   [#2694](https://github.com/defilantech/LLMKube/issues/2694) are shipped and
   tested.
2. Quickstart documentation and local test clusters run with a
   `NetworkPolicy`-enforcing CNI (Calico or Cilium) and a documented gateway
   entry point.
3. A release upgrade note gives existing users at least one minor release of
   notice and an explicit `networkIsolation.defaultMode: Disabled` opt-out.

## Verifying enforcement on Calico or Cilium

1. Deploy a prefetched or `pvc://` `InferenceService` with
   `spec.networkIsolation.mode: Strict` and confirm `NetworkIsolated=True`
   (`Enforced`) on its status.
2. Confirm an arbitrary pod cannot reach the model Service:
   ```bash
   kubectl run net-probe --rm -it --restart=Never --image=curlimages/curl:8.18.0 -- \
     curl -sS --max-time 5 http://<isvc>.<namespace>.svc.cluster.local:8080/health
   # Expected: connection timed out
   ```
3. Confirm traffic through your configured gateway pod succeeds.
4. Confirm outbound internet egress from the serving pod is blocked (while DNS
   resolution still works).
