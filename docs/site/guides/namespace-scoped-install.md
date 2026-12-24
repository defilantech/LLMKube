---
title: Namespace-scoped install
description: Run the LLMKube operator against a fixed list of namespaces with per-namespace Roles instead of a cluster-wide ClusterRole.
---

# Namespace-scoped install

By default the operator watches every namespace, and its ClusterRole grants
read and write on Deployments, Services, Pods, PVCs, Secrets and ConfigMaps
across the whole cluster. If LLMKube only ever serves one or two namespaces,
you can limit it to those:

```bash
kubectl create namespace team-a
helm install llmkube llmkube/llmkube \
  -n llmkube-system --create-namespace \
  --set 'controllerManager.watchNamespaces={team-a}'
```

The operator's own namespace (`llmkube-system` here) is always part of the
list, so this install watches `llmkube-system` and `team-a`. To watch only the
operator's namespace, list it: `--set 'controllerManager.watchNamespaces={llmkube-system}'`.

The namespaces must exist before the install. The chart creates a Role in each
one and does not create the namespace.

## What changes

| | Default | With `watchNamespaces` |
| --- | --- | --- |
| Operator cache | every namespace | the listed namespaces |
| Rules on namespaced resources | one ClusterRole | a Role and RoleBinding in each listed namespace |
| ClusterRole | everything | cluster-scoped resources only |
| Controller flag | none | `--watch-namespaces=<list>` |
| Admission webhooks | every namespace | the listed namespaces (`namespaceSelector`) |

The chart passes the same list to the controller's `--watch-namespaces` flag,
to the RBAC templates and to the webhooks' `namespaceSelector`, so the cache, the
grants and admission cannot disagree.

The list always includes the release namespace, and every other namespace the
chart points the operator at:

- `controllerManager.watchCanary.namespace`, where the watch-canary Lease lives,
  while the canary is on
- `grafana.dashboards.namespace`, when the grafana-operator dashboards run in
  `auto` mode and the operator reads the dashboard source from there
- the namespace of `modelAttestation.trustedKeysConfigMap`, when attestation is
  `warn` or `enforce`

Each of them gets a Role like the listed namespaces do, and is fully watched,
not just readable: the operator reconciles LLMKube objects there and can read
Secrets there. That is still narrower than a cluster-wide install, but if you
chose a scoped install for least privilege, point these values at namespaces
you're willing to grant that access to.

## What stays cluster-wide

Some resources the operator reads are cluster-scoped, and no Role can grant
them. A namespace-scoped install still has a ClusterRole, with these rules
only:

| Resource | Verbs |
| --- | --- |
| `nodes`, `namespaces` | get, list, watch |
| `persistentvolumes` | get, list, watch |
| `priorityclasses` | get, list, watch |
| `federatedclusters` | get, list, watch |
| `federatedclusters/status` | get, patch, update |

So the result is a much smaller ClusterRole, not an install with none.

## Objects in other namespaces

The operator does not see a namespace outside the list. A Model or
InferenceService created there is not reconciled: it gets no status, no
conditions and no events, because the operator has no watch on it and no
permission to write to it. The controller logs the namespaces it watches once
at startup:

```
watching the listed namespaces only; objects in other namespaces are not reconciled  {"namespaces": ["llmkube-system", "team-a"]}
```

The admission webhooks only run in the listed namespaces too, so objects outside
the list also skip the ModelRouter and GPUQuota admission checks.

A reference that crosses namespaces works only when both ends are listed:

- a ModelRouter whose `spec.agentGatewayRef.namespace` names another namespace.
  If that namespace is not listed, the router reports `AgentGatewayReady=False`
  with reason `GatewayNamespaceNotWatched`, and the message names the namespace
  to add to `controllerManager.watchNamespaces`.
- a LoRAAdapter whose `spec.inferenceServiceRef.namespace` names another namespace
- a GPUQuota whose `namespaceRef` or `selector` covers another namespace.
  Usage in a namespace outside the list is not counted: the quota's status
  covers only the listed namespaces it selects.

## Adding or removing a namespace

Change the list and run `helm upgrade`. The chart adds or removes the Role and
RoleBinding, and the controller restarts with the new flag. Removing a
namespace does not delete the workloads in it; they keep running and are no
longer reconciled.

Objects that carry an operator finalizer hang on delete once their namespace is
removed, because no controller is left to run the cleanup and drop the
finalizer: Models with `reclaimPolicy: Delete`, LoRAAdapters and AgentGateway
ModelRouters. Delete them before you remove the namespace, or add the namespace
back until they are gone.

## Checking the result

```bash
SA=system:serviceaccount:llmkube-system:$(kubectl get deploy -n llmkube-system \
  -l app.kubernetes.io/name=llmkube -o jsonpath='{.items[0].spec.template.spec.serviceAccountName}')

kubectl auth can-i list deployments -n team-a --as "$SA"    # yes
kubectl auth can-i list deployments -n default --as "$SA"   # no
kubectl auth can-i list secrets --all-namespaces --as "$SA" # no
kubectl auth can-i list nodes --as "$SA"                    # yes
```

## Without the chart

The flag works on its own: `--watch-namespaces=team-a,team-b`. The kustomize
manifests under `config/` still bind the generated ClusterRole, so the cache
is scoped but the grants are not. To scope the grants as well, bind the
namespaced rules through a Role in each namespace the way the chart's
`manager-namespaced-rbac.yaml` does.
