# GPU Sharing

GPU sharing lets an InferenceService declare how it consumes its GPU so that
small services do not waste whole cards, teams are isolated from each other,
and quota reflects what was actually consumed. The field lives on
`InferenceService.spec.resources.gpuSharing` and is vendor-neutral: the
operator resolves the mode plus the Model's GPU vendor to the concrete
scheduling mechanism (extended resource name, node pool, tolerations).

When `gpuSharing` is unset, the behavior is identical to every manifest
written before this field existed: the pod owns whole device(s) exclusively.

## Modes

| Mode | NVIDIA | AMD (Strix APU) | Scheduling |
|---|---|---|---|
| `exclusive` | `nvidia.com/gpu: N`, tensor-parallelism capable | existing Vulkan/ROCm path | any GPU node (today's behavior) |
| `partitioned` | `nvidia.com/mig-<profile>: 1` (e.g. `nvidia.com/mig-1g.24gb`) | rejected (APU cannot partition) | implicit via MIG resource name |
| `shared` | `nvidia.com/gpu: 1` on a time-sliced pool | iGPU co-location + VRAM quota | pool nodeSelector from Helm mapping |

### exclusive

The default. The pod owns whole device(s). This is the only mode that
supports tensor parallelism (multi-GPU). No change from existing behavior.

### partitioned

Requests a hardware partition of a device. For NVIDIA this resolves to a
MIG extended resource name derived from the `profile` field (e.g. profile
`1g.24gb` becomes `nvidia.com/mig-1g.24gb`). The profile must match the
pattern `Ng.Mgb` (e.g. `1g.24gb`, `3g.90gb`). Partitioned mode requires
exactly 1 GPU and is rejected for non-NVIDIA vendors (AMD APU cannot
partition; MI300 CPX/SPX mapping is a follow-up).

### shared

Co-locates the pod with other workloads on a shared device. For NVIDIA
this means a time-sliced pool: the pod still requests `nvidia.com/gpu: 1`
but is steered onto a label-separated node pool so it does not collide
with exclusive workloads. The operator rejects shared mode when no shared
pool is configured (fail-closed). For AMD APU (Vulkan/ROCm iGPU),
co-location shares the single device resource by design, so no pool
separation is needed.

## When to use each mode

- **exclusive**: production workloads that need the full device, or models
  that use tensor parallelism across multiple GPUs.
- **partitioned**: multi-tenant production where teams need hardware-isolated
  slices of a datacenter GPU. Each partition is a hard boundary: one team
  cannot OOM another.
- **shared**: dev/test workloads, burst capacity, or small models that fit
  comfortably alongside each other on a single device. Requires a
  `memoryLimitGiB` declaration for VRAM-based quota accounting.

## InferenceService examples

### exclusive (default)

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: team-a-70b
spec:
  modelRef: llama-70b
  resources:
    gpu: 2
```

No `gpuSharing` field is needed; exclusive is the default. This service
owns 2 whole GPUs and can use tensor parallelism.

### partitioned

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: team-b-7b
spec:
  modelRef: qwen-7b
  resources:
    gpu: 1
    gpuSharing:
      mode: partitioned
      profile: "1g.24gb"
```

This service requests one MIG partition of profile `1g.24gb`. The operator
resolves this to the extended resource `nvidia.com/mig-1g.24gb`. The
profile must be valid (matches `Ng.Mgb` pattern) and the Model's GPU
vendor must be NVIDIA.

### shared

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: team-c-dev-7b
spec:
  modelRef: qwen-7b
  resources:
    gpu: 1
    gpuSharing:
      mode: shared
      memoryLimitGiB: 24
```

This service co-locates on a shared GPU pool and declares its memory
footprint via `memoryLimitGiB`. The operator steers the pod onto the shared
pool using the configured node selector. The `memoryLimitGiB` drives
VRAM-based quota accounting.

`memoryLimitGiB` is a declaration, not a cap. Nothing enforces it at
runtime: a workload that grows its KV cache past the figure it declared will
do so, and on a time-sliced device it can exhaust the VRAM its co-tenants
need. Time-slicing multiplexes execution, not memory. Treat `shared` as
co-scheduling for workloads that already trust each other, and reach for
`partitioned` when you need a boundary that holds between tenants, since a
MIG partition is enforced by the hardware.

## ModelPool: many models, one slot

`exclusive`, `partitioned` and `shared` all divide a device between workloads
that run *at the same time*. A ModelPool solves the opposite problem: several
models that each want the whole slot, but are not needed simultaneously. At most
one member, or one [group](#members-that-load-together-groups) of members, is
resident, unless [resident sets](#members-that-can-stay-side-by-side-resident-sets)
let several stay; the rest are held at `Stopped` with `replicas: 0`, and the
slot changes hands on demand.

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
metadata:
  name: coder-pool
spec:
  gpu: 1
  nodeSelector:
    kubernetes.io/hostname: gpu-node-1
  swapPolicy: sticky
  swapBudget: 300s
  default: coder-small
  members:
    - inferenceServiceRef: {name: coder-small}
    - inferenceServiceRef: {name: coder-large}
```

Each member is an ordinary single-model InferenceService with its own image,
context size and runtime. `spec.gpu` is informational: members declare their own
resource requests, and this only records the slot size so the pool invariant is
visible at a glance. `nodeSelector` pins the slot, and every member is expected
to land on that node so they genuinely contend for the same device memory.

### What it looks like when it is working

```
$ kubectl get modelpool coder-pool
NAME          POLICY   ACTIVE        RESIDENT      PHASE   AGE
coder-pool    sticky                 coder-small   Ready   4m

$ kubectl get isvc coder-small coder-large
NAME          PHASE     ...
coder-small   Ready               # owns the slot, replicas 1
coder-large   Stopped             # held by the operator, replicas 0
```

The operator sets `replicas: 0` on the non-resident members itself. Do not
"fix" a member that shows `Stopped`: in a pool that is the normal held state,
not a failure.

These conditions report the pool's health:

| Condition | Meaning |
| --- | --- |
| `MembersValid` | every `inferenceServiceRef` resolves, no member sets `spec.autoscaling`, no member group is named like a member, and every name in `spec.residentSets` is a member without a group or a group. `False` / `MissingMembers` lists the names that do not exist, `False` / `MemberAutoscaling` the autoscaled members, `False` / `GroupNameConflict` the clashing group names, `False` / `InvalidResidentSet` the resident-set names that are neither, and the pool sits `Degraded`. While invalid the pool drains nothing and holds an activated member at zero while any other member is autoscaled or still has Pods |
| `SlotAllocated` | `True` / `Resident` names the owner, a member or a group, and the members or groups resident beside it. `False` / `Swapping` means no member is resident yet |
| `SwapDeferred` | a swap is being held off rather than performed |
| `MetalSupported` | whether the members are Kubernetes GPU-gated or Apple-metal backed |
| `ExternallyScaled` | set only once something other than LLMKube scales up a held member. `True` / `ExternalFieldManager` names the member and the tool; see [GitOps](#gitops-leave-replicas-to-the-pool) |

### GitOps: leave `replicas` to the pool

The pool owns its members' `spec.replicas`. It has no other request signal: a
non-resident member at `replicas: 1` or more *is* a request for the slot, which
is how the router activates a member and why a manual `kubectl scale` works the
same way. Any tool that writes a member's `replicas` back on a schedule turns
every sync into an activation.

Symptoms of a tool fighting the pool:

- the resident member changes at your GitOps sync interval, with nobody sending
  requests for the other model
- `kube_pod_created` for the members shows a new pod every interval
- a request for one model loads the other one first, then swaps, and a large
  model that takes most of an interval to load rarely serves at all
- the pool reports `ExternallyScaled=True` and a Warning event with reason
  `ExternalScale` that names the member and the tool

The pool tells its own scale-ups from anyone else's by the member's
`managedFields`. The router writes `spec.replicas` as field manager
`llmkube-router-proxy` and the pool as `llmkube-modelpool`. When a held member
is scaled up and the manager that owns its `replicas` is neither, the pool
still activates the member, then records the manager in
`status.externalScale`, sets `ExternallyScaled=True`, and raises a Warning
event:

```text
$ kubectl describe modelpool coder-pool
...
  Warning  ExternalScale  2m  modelpool-controller  Member "coder-large" was scaled to 1 by field manager "kustomize-controller", not by LLMKube. ...
```

The event fires when the condition turns `True`, and again only when a
different field manager scales a member up. A tool that keeps writing
`replicas` on every sync keeps the condition `True` and updates the member it
names, but raises no new event until the condition has cleared. The condition
turns `False` (`QuietPeriodElapsed`) 30 minutes after the last outside
scale-up. A manual `kubectl scale` is reported the same way, since the pool
cannot tell a person from a tool; it still activates the member. A pool with
no resident member yet is not checked, so creating members with `replicas: 1`
does not raise it, and neither does the swap the Flux note below describes: a
`replicas` the API server filled in from the CRD default has no field manager.

Leave `replicas` out of every member's manifest:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: coder-large
spec:
  modelRef: coder-large
  # no replicas: the ModelPool scales this member between 0 and 1
```

**Flux.** kustomize-controller applies server-side, so once `replicas` is gone
from the manifest Flux no longer owns the field and stops resetting it. The
commit that drops it can cause one more swap: when Flux gives up the field, the
API server fills in the CRD default of `1`, and the pool reads that as an
activation for a held member. It settles after that. Do not reach for the
`kustomize.toolkit.fluxcd.io/ssa: IfNotPresent` annotation instead: it stops
Flux from applying any later change in Git to those objects, not just
`replicas`.

**Argo CD.** Leave `replicas` out of the manifests, or tell Argo to ignore it.
`ignoreDifferences` on its own only hides the field from the diff; a sync still
applies the Git value unless the Application also sets
`RespectIgnoreDifferences=true`:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
spec:
  ignoreDifferences:
    - group: inference.llmkube.dev
      kind: InferenceService
      jsonPointers:
        - /spec/replicas
  syncPolicy:
    syncOptions:
      - RespectIgnoreDifferences=true
```

**Autoscaling.** Do not set `spec.autoscaling` on a pool member. With it set,
the HorizontalPodAutoscaler owns the member's Deployment replica count and the
operator preserves the live value, so the pool's `replicas: 0` never scales the
member down and the swap waits for Pods that do not go away. LLMKube rejects
this combination: the pool reports `MembersValid=False` with reason
`MemberAutoscaling` and names the affected member. The pool leaves its
HPA-owned replicas alone and holds any other activated member at zero until the
autoscaled member is fixed. A pool that also has a missing member reports
`MissingMembers` first and holds the same way.

### Removing a member: stop it yourself

Removing a member from `spec.members` takes effect on the next reconcile. If the
member that left was the resident, status stops naming it in that same pass, and
the slot resolves the way a cold pool resolves it. A member the router is
holding a request for takes the slot first, then a swap already in flight
continues. Otherwise, when no remaining member is scaled up, `spec.default`
warms if it names one, and the pool stays cold if it does not. When members are
scaled up, `spec.default` takes the slot if it is one of them, else the first
scaled-up member in declaration order.

The pool does not stop the departing member, and it does not wait for its Pods.
Every replica write it makes targets a current member, so once the member is no
longer listed the pool leaves its `spec.replicas` alone. That cuts both ways for
a resident:

- **Scaling a listed resident to zero does not stop it.** The pool owns its
  members' replicas and scales its resident back up on the next reconcile.
- **Scaling it to zero after the removal does stop it.** Nothing writes to a
  member the pool no longer lists.

There are two safe orders, and the GPU mode decides which one to use.

**Remove it, then stop it.** The next owner is picked in the same pass that drops
the resident, so whenever `spec.default` is set or another member is scaled up,
that owner starts while the departing member is still running:

```sh
# 1. Remove the member from spec.members in your manifest and apply it.
# 2. Stop the member the pool no longer manages.
kubectl scale isvc coder-large --replicas=0
```

**Delete it, then remove it.** If the member is not `spec.default`, delete its
`InferenceService` while it is still listed, wait for its Pod to exit, then
remove it from `spec.members`. While the reference does not resolve the pool sits
`Degraded` with `MembersValid=False` / `MissingMembers`, drains nothing, holds the
member it would start (an activated member or `spec.default`) at zero while the
departing Pod remains, and rechecks every few seconds, so nothing new starts until
the departing Pod is gone. That member may start once the Pod is gone, before you
remove the reference. Deleting the `InferenceService` garbage-collects its
Deployment and Pods.

The overlap in the first order is safe only on discrete GPUs under `exclusive`
(whole devices) or `partitioned` (MIG). There the incoming Pod either waits
`Pending` for the device the departing Pod holds, so the pool looks stuck rather
than oversubscribed, or lands on a free one. Use the second order everywhere
else:

- **`shared` (time-sliced).** Both Pods run and share device memory, which is
  the co-residence the pool exists to prevent.
- **Unified-memory nodes** (an AMD APU, a GB10), in any mode. The device plugin
  frees the GPU when the departing Pod starts terminating, before its process
  has released the memory, so the incoming Pod can start in that window and the
  two briefly co-reside. The pool closes this window for its own members by
  waiting until their Pods are gone, and the second order gets the same wait
  from you.

Two edits belong in the same apply:

- **`spec.default`.** If it names the departing member, repoint or clear it.
  Reclaiming to a default that is not a member stops, and a cold pool has no
  default to warm. On-demand activation still works, because the pool falls back
  to the first scaled-up member.
- **The `ModelRouter` rule.** A backend counts as pooled only while the pool
  lists it. Until the router's config catches up it can still scale the member
  to one, and once it is gone from the pool nothing scales it back down.

### Forcing the resident: `spec.activeMember`

Requests through the router pick the slot's owner, and a manual `kubectl scale`
of a member does too (above). When you want to pick the owner directly, for
experimentation or troubleshooting, set `spec.activeMember` to a member's name:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
metadata:
  name: coder-pool
spec:
  gpu: 1
  swapPolicy: sticky          # any policy works; see below for what the force does to it
  default: coder-small
  activeMember: coder-large   # force coder-large into the slot
  members:
    - inferenceServiceRef: {name: coder-small}
    - inferenceServiceRef: {name: coder-large}
```

While `activeMember` names one of the pool's members, that member owns the
shared GPU slot and every other member is drained to `replicas: 0`. The drain
keeps the usual idle gate: an incumbent with requests in flight defers the swap
(`SwapDeferred=True`, reason `PodsBusy`) instead of being scaled down, and the
forced member loads once the incumbent's Pods are gone. Progress reads like any
other swap: `status.pendingMember` names the target while it loads,
`status.residentMember` flips once it reports Ready, and the pool raises one
`Normal ForcedSwap` event on the pass where the forced member becomes the
resident. The field lives in `spec`, so the force survives a controller
restart and belongs in the manifest like `default` does.

The force outranks `default` while it is set: on a cold pool the forced member
warms instead of the default, and under `reclaim` or `reclaim-down` the idle
reclaim does not move the slot. Scaling another member up by hand still
activates it, but the pool drains it back on the next pass (subject to the same
idle gate).

A ModelRouter in front of the pool follows the force within about 5 seconds,
without a restart. It serves the forced member, and for any other member it
neither starts a swap nor holds the request, whichever `poolActivation` the rule
sets: the request goes to the rule's next backend, or fails at once with `503` +
`Retry-After` and the audit outcome `pool_pinned` when no other backend serves
it. This includes a member that is still resident because it is busy: its
requests in flight finish and new ones are refused, so it goes idle and the
forced member can load. Requests already held for another member are released
the same way, and a swap to it that is still loading is stopped. A forced member
that takes longer than `swapBudget` to load keeps loading: requests for it fail
with `503` + `Retry-After` until it is up. A router whose
proxy image is newer than the operator may lack the `get` permission on
`modelpools` this needs. It logs one `WARN` that names the permission and does
not follow the force until the operator is upgraded.

The force is inert on a metal-backed pool: the pool reports
`MetalSupported=False` (reason `MetalMembersUnsupported`) and goes Degraded,
and the pin does not move the slot. Independently, `spec.members` holds at
most 32 members.

Release the force by setting `activeMember` back to the empty string, or by
removing the field: normal swap selection resumes and the reclaim idle clock
starts over. The forced member keeps the slot once it is resident; a swap still
in flight when you release completes, so the forced member still takes the
slot. The API server rejects an `activeMember` that does not name one of
`members`, so when you drop a member from the pool, repoint or clear the force
in the same edit. If the named member's InferenceService is deleted while its
name stays in `members`, the pool takes its existing missing-member path:
`Phase=Degraded` with `MembersValid=False` (reason `MissingMembers`), nothing
drained and no owner selected, until the reference resolves or the force is
cleared. The departing member itself is left alone, as [Removing a
member](#removing-a-member-stop-it-yourself) describes.

The CLI sets the same field:

```sh
# Force coder-large into the slot, draining coder-small as it goes idle
llmkube pool swap coder-pool --member coder-large

# Release the force (normal swap selection resumes)
llmkube pool swap coder-pool --member ""
```

The CLI patches `spec.activeMember` directly, and a `kubectl apply` of a
manifest that omits the field leaves that force in place. Add `activeMember`
to the manifest to keep the force reproducible under GitOps.

### Sticky is the default policy, and it means what it says

`swapPolicy: sticky` (the default) keeps the incumbent until a *different* member
is requested.

When requests for two members arrive together, the router serves them in turns
rather than letting them take the slot from each other. A swap away from the
incumbent starts only when it has no requests in flight and none waiting for
it, so right after a swap the requests that waited for it are served before the
slot moves again. Until then a request for the other member is held, or, with
`poolActivation: IfIdle` (below), sent to the warm member.

One consequence surprises operators, so it is worth stating plainly: **editing
`spec.default` on a warm sticky pool does not move the slot.** `default` names the
member to warm on a *cold* pool, before anything has picked an owner. Once a
member is resident, sticky keeps it there and the `default` edit is inert until
the pool next goes cold. Verified on-cluster: after repointing `default` at the
other member, the incumbent still owned the slot two minutes later.

### Returning the slot to a background default: `swapPolicy: reclaim`

Sticky never brings the pool back to a preferred model on its own. That is fine
when both members are peers, but not when one is a *background default* you want
resident at rest and the other is an *on-demand* model a batch job bursts
against. With sticky, the first on-demand burst takes the slot and keeps it: the
on-demand member stays resident and idle, and (with `poolActivation: IfIdle`,
below) an interactive workload rides that idle on-demand model forever. Nothing
returns the slot to the default.

`swapPolicy: reclaim` adds that missing half. It behaves like sticky for
cross-model demand, and additionally returns the slot to `spec.default` once the
resident *non-default* member has been continuously idle for `spec.reclaimAfter`:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
spec:
  swapPolicy: reclaim
  default: glimmer          # the background model, resident at rest
  reclaimAfter: 10m         # idle grace before the slot returns to glimmer
  members:
    - inferenceServiceRef: { name: glimmer }   # background default
    - inferenceServiceRef: { name: coder }     # on-demand burst tenant
```

The reclaim reuses the ordinary drain contract: the idle resident is drained
like any displaced incumbent, then the default loads. A busy resident is never
reclaimed. Reclaims are counted in `llmkube_modelpool_reclaims_total`.

A request for the resident can arrive after the reclaim has started draining it,
before the default is up. The router then scales the resident back up, and that
cancels the reclaim. The resident keeps the slot, and its idle clock starts over.
If the resident's Pod from the drain is still terminating, the pool holds the
resident at zero until that Pod is gone, then scales it up, so its new Pod never
starts beside the old one. The same wait applies to any member the pool drained
and a request brings back, including after a `reclaim-down` release. Like the
wait for an incumbent's Pods, it has no timeout: a Pod that never finishes
terminating holds the member, while the router gives up on the request at
`spec.swapBudget`.

A request for another member can arrive while the pool is loading the default,
after a reclaim or to warm a cold pool. That member takes the slot: the default
stops loading, and the requested member loads once the default's Pods are gone.
The pool gives the slot to the member the router last scaled up, which it reads
from the member's `spec.replicas` field manager: the router writes it as
`llmkube-router-proxy`, and the pool as `llmkube-modelpool`. A scale-up by any
other field manager, such as a GitOps tool, does not take the slot from a member
the pool is already loading; otherwise it is a request for the slot like any
other (see "GitOps" above). A pooled ModelRouter runs one proxy replica, so its scale-ups
come one at a time; with several ModelRouters in front of one pool, the latest
scale-up wins and the other router's request waits out `spec.swapBudget`.

To tell this re-activation apart from the resident simply staying up, the pool
marks every member it scales to zero with the annotation
`inference.llmkube.dev/modelpool-drained: "true"`, and removes the mark when it
scales that member up as the owner.

**`reclaimAfter` must be longer than the on-demand member's inter-burst gap.**
This is the one way to misconfigure reclaim. If the grace is shorter than the gap
between the on-demand model's requests, the pool reclaims the default the moment
the burst pauses, the next request immediately swaps it back out, and you have
traded request coalescing for load thrash — two cold loads where sticky would
have done none. Size `reclaimAfter` to comfortably outlast a typical lull in the
on-demand traffic, not the gap between two adjacent requests. The idle clock
resets only when one of the idle polls catches the resident serving. Idleness is
sampled on a fixed interval (capped at ~30s, because no event fires on a
busy-to-idle transition), so a request that starts and finishes between two
polls is never observed and does not reset the clock: a stream of on-demand work
that keeps the member busy across polls holds the slot, but a sparse trickle of
short, sub-poll requests can slip between samples and let the slot reclaim during
a lull. Size the grace to outlast a genuine quiet period, and expect the guard to
keep the on-demand model resident only while its traffic keeps at least one poll
busy. A poll the resident does not answer holds the clock where it is rather than
restarting it, so whether the server happened to be up at poll time does not
change when the slot is reclaimed.

A member whose server is not answering is also not held resident on the drain
side. For a non-resident member that reports `Ready`, the idle probe answers
first, so a busy member is still deferred. The member's Pods are consulted only
when the connection is refused, because then nothing on its Service path is
accepting work: no Pod, a Pod that is terminating, or a Pod with no running
server container cannot be serving, and one running Pod is the Pod the Service
would have forwarded to. Those are drained. A member that does not report
`Ready` is not probed at all: it cannot be serving, so it drains as before. A
probe failure that could still hide in-flight work, a timeout, a non-200
response, an absent idle endpoint, or a refusal among two or more running Pods,
still fails closed and defers the swap, as does a member the probe reports busy.

`reclaim` needs a `default` to return the slot to. With no `default` it behaves
exactly like `sticky`: the last member to be requested stays resident.

### Releasing the slot when the pool is idle: `swapPolicy: reclaim-down`

On a small or capacity-constrained cluster the pool's GPU is often wanted by
other workloads between bursts. `swapPolicy: reclaim-down` releases the slot
once the resident member has been continuously idle for `spec.reclaimAfter`:
the resident is drained like any displaced incumbent, every member sits at zero
replicas, and the pool reports `Pending` with no resident. The next request the
router sends to any member activates it as on a cold pool.

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
spec:
  swapPolicy: reclaim-down
  reclaimAfter: 10m         # idle grace before every member is scaled to zero
  members:
    - inferenceServiceRef: { name: glimmer }
    - inferenceServiceRef: { name: coder }
```

`reclaim-down` is an explicit opt-in. A `reclaim` pool with no `default` is not
released, so existing pools keep their resident across an upgrade.

`reclaim-down` cannot be combined with `spec.default`, and the API server
rejects a pool that sets both: the default is warmed on a cold pool, so it would
load straight back into the slot the pool just released. Use `reclaim` to keep a
background default resident at rest.

The idle clock, the busy guard, the fail-closed probe and the sizing advice for
`reclaimAfter` are the same as for `reclaim`. Each release adds one to
`llmkube_modelpool_reclaims_total` with an empty `to` label, counted when the
resident is actually drained: a release the drain defers because the resident
turned busy is not counted until a later pass carries it out. The price of a
release is a cold load on the next request, so the router holds that request for
up to `swapBudget` while the member starts.

### Members that load together: groups

Some models are small, fit on the device together, and are only useful
together, for example speech-to-text and text-to-speech for a voice assistant.
Give them the same `group` and they own the slot as one: the group is loaded as
a whole, stays resident as a whole, and gives the slot to another member as a
whole.

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
spec:
  swapPolicy: reclaim
  default: speech            # a group can be the default
  members:
    - inferenceServiceRef: { name: d3-flash }
    - inferenceServiceRef: { name: speech-to-text }
      group: speech
    - inferenceServiceRef: { name: text-to-speech }
      group: speech
```

- **Activation.** A request for any member of a group, from the router or any
  other scale-up, asks for the whole group: the pool scales every member of it
  to one replica. The router serves a request for one member of a resident group
  without a swap.
- **Residency.** The group is resident, and the pool `Ready`, once every member
  of it is `Ready`. `status.residentGroup` (and `pendingGroup` while it loads)
  names it, `status.residentMember` stays empty, and `status.members[].resident`
  marks the members that are serving. `kubectl get modelpool` shows it in the
  `GROUP` column.
- **Swapping away.** A swap away from a group waits until every member of it is
  idle, and then unloads all of them. While any member is busy, or its idleness
  cannot be established, none is unloaded and `SwapDeferred` is `True`: the pool
  never leaves half a group loaded.
- **Reclaim.** Under `reclaim` and `reclaim-down` the idle clock runs only while
  every member of the resident group is idle.
- **Forcing.** `spec.activeMember` (and `llmkube pool swap`) names a member,
  and pinning a member of a group pins the whole group: every member of it is
  loaded and kept resident, and the `ForcedSwap` event names the group.
- **Metrics.** A swap to or from a group is counted under the group's name: in
  the `from` and `to` labels, and in the `member` label of
  `llmkube_modelpool_swap_failures_total` and
  `llmkube_modelpool_hold_duration_seconds`.

The pool decides when the members of a group run; it does not make them fit
together. They run at the same time, so their GPU requests must allow that:
`gpuSharing` mode `shared` or `partitioned`, one DRA `ResourceClaim` shared by
their Models (`spec.hardware.gpu.resourceClaims`), or enough devices on the
node. With `exclusive` and one GPU each on a one-GPU node, the second member
stays `Pending` and the pool waits in `Swapping` until the router's
`swapBudget` runs out.

A group name must not equal a member's name: `spec.default` and the status
fields name an owner by one string. A pool with such a group is `Degraded` with
`MembersValid=False` / `GroupNameConflict`.

### Members that can stay side by side: resident sets

A group says which members must be resident together. `spec.residentSets` says
which members and groups *may* be: a request for a member then unloads only the
residents that cannot stay beside it, not everything that is resident.

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
spec:
  swapPolicy: reclaim
  default: large
  members:
    - inferenceServiceRef: { name: large }          # both GPUs
    - inferenceServiceRef: { name: large-one-gpu }  # the same model on one GPU
    - inferenceServiceRef: { name: medium }         # one GPU
    - inferenceServiceRef: { name: speech-to-text }
      group: speech
    - inferenceServiceRef: { name: text-to-speech }
      group: speech
  residentSets:
    - names: [large, speech]
    - names: [large-one-gpu, medium, speech]
```

- **Sets.** The members and groups of one set can be resident at the same time,
  and so can any part of a set. A set names a member that belongs to a group by
  its group. A member or group that shares no set with another one is never
  resident beside it, as without sets.
- **Activation.** A request starts only the requested member, or its whole
  group. Every resident that shares a set with it stays; the rest is drained
  first, under the usual idle gate. Here, with `large` resident, a request for
  `speech` loads it beside `large`, and a request for `medium` then unloads
  `large` and keeps `speech`.
- **Choosing a set.** When more than one set names the requested member, the
  pool prefers the set that unloads nothing busy, then the set that unloads the
  fewest members, then the first in the list. A busy member is never unloaded:
  a request that needs one to leave is held, `SwapDeferred` is `True`, or under
  [`poolActivation: IfIdle`](#serving-on-the-warm-member-instead-of-waiting-poolactivation-ifidle)
  it is skipped.
- **Status.** `status.residentMember` or `status.residentGroup` names the member
  or group last made resident, `status.coResident` the ones kept beside it, and
  `status.members[].resident` marks every member that serves.
- **Router.** The router serves a request for any resident member at once, even
  while a swap that keeps it loads another member, and a swap waits only for
  the residents it unloads to go idle. `spec.swapDelay` only applies to a swap
  that unloads something.
- **Reclaim.** Under `reclaim` the idle clock runs while the residents that
  cannot stay beside `spec.default` are idle; then they are unloaded and the
  default loads beside the rest. Under `reclaim-down` every resident must be
  idle before the slot is released.
- **Forcing.** While `spec.activeMember` is set the sets do not apply: only the
  pinned member, or its group, is kept.

The pool stores no memory amounts and calculates nothing. As with groups, the
members of a set run at the same time, and you make sure that they fit.

### Serving on the warm member instead of waiting: `poolActivation: IfIdle`

By default a request for the non-resident member is held until the incumbent
drains, however long that takes (up to `swapBudget`). That is the right call
when the caller only accepts that one model. It is the wrong call for a caller
that *prefers* one member but would rather run on the other than queue behind
someone else's work: an interactive assistant that likes the small model, on a
slot a batch coder keeps busy for an hour at a time.

A `ModelRouter` rule can express that preference. List the members in
preference order and set `route.poolActivation: IfIdle`:

```yaml
rules:
  - name: assistant
    match:
      models: ["assistant"]
    route:
      backends: ["coder-small", "coder-large"]
      poolActivation: IfIdle
```

Under `IfIdle` the proxy only starts a swap when the incumbent is idle. If
`coder-small` is not resident and `coder-large` has requests in flight, the
proxy skips `coder-small` at once and dispatches to `coder-large`, the member
that is already warm. Nothing is held and no swap is queued. When the slot is
idle the rule behaves exactly like the default (`Wait`): the swap runs under
`swapBudget` and the request is served by `coder-small` afterwards. A swap that
is already in flight is waited on in both modes, because the incumbent is
unloading and cannot serve anyway. The fall-through backend receives its own
served model name in the outbound request (its `--served-model-name`, by
default `spec.modelRef`, for vLLM and SGLang; the model-store directory
basename for oMLX; for an InferenceService with `spec.runtime: ollama`, the
tag its executor serves for the Model, e.g. `phi4-mini:latest` for a Model
named `phi-4-mini`, or the tag in a `hailo://` source; otherwise the
InferenceService name) rather than the alias the client asked for, so a runtime
that validates the field accepts it instead of answering
`404 The model ... does not exist`.

"Busy" means requests the proxy itself is tracking: in flight on the member, or
waiting for it, as right after a swap made it resident. Traffic that reaches a
member's Service directly, bypassing the router, is invisible to this check
(the controller's `/slots` drain still protects it at swap time). Route all
pool traffic through the router if you rely on `IfIdle`. Skips are counted in
`llmkube_modelpool_busy_skips_total{router,pool,member}`.

If *every* backend in an `IfIdle` rule skips because no preferred member is warm
(the slot is held busy by a member outside the rule), the request cannot be
served right now. The proxy returns `503` with a `Retry-After` header and the
audit reason `pool_incumbent_busy`, the same retryable signal as a swap that
outruns `swapBudget`, so a client that retries after the incumbent drains is
served. It is deliberately not a `502`: nothing is broken upstream, the slot is
just occupied.

### Serving any loaded member: `poolActivation: AnyLoaded`

`IfIdle` still swaps to the preferred member when the incumbent is idle.
When any listed member that is already loaded is acceptable, use
`poolActivation: AnyLoaded` instead. The proxy serves the first resident
member among `route.backends`, even if that member is idle, and skips every
listed pooled backend whose member is not resident without starting a swap or
holding the request.

```yaml
rules:
  - name: misc
    match:
      models: ["misc"]
    route:
      backends: ["model-a", "model-b", "model-c"]
      poolActivation: AnyLoaded
```

With `model-c` resident, this rule serves `model-c` and, as long as that
member serves, never activates `model-a` or `model-b`, whether `model-c` is
idle or busy. Skipping a
non-resident pooled backend does not refresh its health, quarantine it, count
it in `llmkube_modelpool_busy_skips_total`, or scale it down. Non-pooled
backends in the rule keep their normal attempt order, so a healthy non-pooled
backend can serve as a fallback without loading a skipped pooled backend.

Only when none of the rule's backends serves the request does the proxy load one.
It then attempts the skipped backends in order under the normal `Wait` rules:
the pool's idle gate, `swapDelay`, `swapBudget`, `spec.activeMember`, groups
and `residentSets` apply as before. A failed attempt falls through to the next
skipped backend, and a backend that fails after serving a response or refusing
a connection falls back the same way. When a request's hold budget expires
while waiting to load, the request fails instead of starting another
full-budget hold for a different candidate of the same pool. While the request waits for a load, if
another request makes a skipped member of the same ModelPool resident, this
request is served by that resident member instead of swapping away from it.
Candidates from different ModelPools remain independent: a resident in one
pool does not cancel a load in another, and both can stay resident.

### Precise drain for a custom-image member: the metric idle probe

The `llamacpp`, `vllm` and `sglang` runtimes know how to ask their server whether
it is idle (llama.cpp's `/slots`, vLLM's `vllm:num_requests_running` gauge), so a
swap waits for in-flight work to finish before freeing the slot. The `generic`
runtime, used for a custom image whose entrypoint the built-in runtimes cannot
drive, has no such knowledge. By default it can only be told a health path via
`inference.llmkube.dev/idle-endpoint`, and a plain health check returns 2xx even
while the server is busy, so the pool treats such a member as always idle and can
preempt it mid-request.

If the custom image exposes Prometheus metrics with an in-flight-work gauge (most
vLLM- and SGLang-derived images do), point the generic idle probe at it instead:

```yaml
metadata:
  annotations:
    inference.llmkube.dev/idle-metric: "vllm:num_requests_running"
    # optional, default 0
    inference.llmkube.dev/idle-metric-threshold: "0"
    # optional, default /metrics
    inference.llmkube.dev/idle-metric-path: "/metrics"
```

The probe scrapes the metrics path, sums the named gauge, and reports the member
idle only when the sum is at or below the threshold, the same precise drain the
native runtimes get. It fails closed: a non-200 scrape or an absent gauge counts
as busy, so a member whose idleness cannot be established is never preempted.
`idle-metric` takes precedence over `idle-endpoint` when both are set.

### swapBudget, and why it is separate from the request timeout

`swapBudget` (default `300s`) bounds how long the router holds a cross-model
request open while it drains the incumbent and cold-loads the target. It is
deliberately decoupled from the router's response-header timeout so a large
model can take minutes to load without loosening the per-request generation cap
for every request on the fleet. If the budget elapses before the target is
resident, the held request fails with `503` and a `Retry-After`; the caller can
retry, and the now-warm member serves the next one.

The router counts a member as resident once it reports `Ready` and its
`Service` lists a ready endpoint, so a held request is not sent to a `Service`
that does not route to the new Pod yet. The same check decides whether a member
that is already `Ready` when the router starts, such as a warmed `spec.default`,
is resident. A resident member whose `Service` still refuses the connection,
because the node has not yet programmed the new endpoint, is redialed for up to
5 seconds before the request fails. A rule with a fallback backend falls through
to it only after those redials.

`swapBudget` also bounds the swap itself, not just the request holding on it. If
the target is not resident within the budget, the router abandons the
swap: it scales the target back to zero, logs `model pool swap abandoned` at
`ERROR` with the pool, the two members and the elapsed time, counts it in
`llmkube_modelpool_swap_failures_total{router,pool,member,reason}` (with
`reason="deadline"`; an activation the controller rejected outright is counted
with `reason="error"`), and fails the waiting requests with `503` and a
`Retry-After`, the same retryable signal as a hold that runs out of budget.
Whichever of the two deadlines passes first, the client is told to retry rather
than read the response as an upstream outage. This
matters because the pool is otherwise unusable while a swap is in flight: the
resident member's fast path is closed for the duration, so an unbounded swap
whose target can never become `Ready` would 503 every request on the pool -
including requests for the member that is still loaded - until the proxy was
restarted. Abandoning the swap reopens the resident's fast path, and the next
request for the target starts a fresh swap. A pool with no explicit
`swapBudget` uses twice the router's response-header timeout as the bound.

A swap that has started runs to `Ready` or to that deadline even when the
request that started it goes away. A caller that times out or disconnects is
dropped, and other requests for the pool are held until the swap finishes, but
the load continues, so the retry finds the member warm instead of paying for a
second cold load. A failed swap scales its own target back down before the
requests waiting on it are told the swap failed, whether the swap was abandoned
at its deadline or the activation itself failed. The hedge is that a request for
the member that is still loaded
waits out a swap nobody else wanted, because the resident's fast path is closed
for every swap in flight, waited on or not. With 45 to 90 second boots that wait
is bounded by `swapBudget`, and the alternative was a cold load on every retry.

### swapDelay: keeping short-lived probes from swapping the slot

Some clients send a request for a model they do not really want right now: a
frontend or harness that checks each configured model with a short health
request, say. Each one that names a member other than the resident starts a
swap as soon as the resident is idle, and the swap keeps going after the probe
gives up, so the resident is unloaded for a model nobody is waiting for, and the
next real request swaps straight back.

`swapDelay` (default `0s`, no delay) makes a request for a non-resident member
wait before it may start a swap:

```yaml
spec:
  swapBudget: 300s
  swapDelay: 5s
```

When the delay is up, the swap starts only if a request for that member is
still waiting: the one that started the clock, or another for the same member
that arrived while it was held. A probe that gives up within the delay never
touches the slot. The clock starts with the first request for the member and
runs for as long as at least one request for it is held; once they have all
left, the next request starts a fresh clock.

- **Cold pool:** no delay. With nothing resident there is nothing to protect,
  so the first request loads its member at once.
- **Unchanged:** requests for the resident member are served as before, and a
  rule with `poolActivation: IfIdle` still skips a busy resident at once. The
  delay only holds a swap away from an idle resident; under the default `Wait`
  a request that has already waited out the delay behind a busy resident swaps
  as soon as the resident goes idle.
- **Budget:** the delay counts toward `swapBudget`, so a held request's total
  wait stays bounded. The API server rejects a pool whose `swapDelay` is at or
  above its `swapBudget` (`300s` when unset), and a negative `swapDelay`.

It only helps if the requests you want to ignore give up before the delay ends.
A probe that waits for its response (a 30-second timeout, say) is still held
when a 5-second delay is up and swaps the slot like any other request.

### keepImagesPulled: keeping a stopped member's image on the node

A member that is not resident runs no Pod, so nothing on the node references
its image and the kubelet's image garbage collection is free to remove it. A
member whose image changes while it is stopped (a new `spec.image`, or a new
operator default after an upgrade) does not pull it until its next swap. Either
way the pull happens inside the swap and counts toward `swapBudget`: a 15 GB
runtime image can take a minute, and a pull that outlasts the budget abandons
the swap and fails the held requests with `503`.

`keepImagesPulled: true` keeps every member's runtime image pulled ahead of the
swap:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelPool
metadata:
  name: pro2000
spec:
  swapPolicy: reclaim
  default: d3-flash
  keepImagesPulled: true
  members:
    - inferenceServiceRef:
        name: d3-flash
    - inferenceServiceRef:
        name: clairic-flash
```

For each member the operator runs a DaemonSet named `<pool>-pull-<member>`,
owned by the pool. Its Pods mount the member's runtime image as a read-only
[image volume](https://kubernetes.io/docs/concepts/storage/volumes/#image) and
run only a `pause` container, so the kubelet pulls the image and keeps it
referenced. Nothing from the member image ever runs, so an image without a
shell works.

- **Where it pulls:** the image, pull policy, image pull secrets, node
  selector, node affinity and tolerations are read from the member's own
  Deployment, which the InferenceService controller keeps at zero replicas
  while the member is stopped. The GPU request, priority class, scheduler and
  runtime class are not copied: the puller never competes for the slot it is
  warming. Because the puller requests no GPU, the copied placement alone
  would also match nodes the member can never use (a default GPU member has a
  GPU toleration but no node selector, and a toleration permits a tainted node
  without keeping the Pod off untainted ones). So when the member's runtime
  container requests an extended resource such as `nvidia.com/gpu`, the
  puller is also pinned to the nodes whose `status.allocatable` has at least
  the requested amount of it. A puller therefore runs on a node that matches
  the member's node selector, node affinity and tolerations **and**
  advertises the member's device resource. The operator watches Nodes, so a
  GPU node that joins later gets a puller and one that leaves loses it. If no
  node advertises the resource, the operator runs no puller for that member
  and reports `NoSchedulableNode`.
- **DRA members:** a member that gets its GPU through a DRA ResourceClaim
  (the Model's `spec.hardware.gpu.resourceClaims`) requests no extended
  resource, so its puller is pinned instead to the nodes that publish a
  device the claim can be allocated from. For each request in the claim (a
  shared `ResourceClaim`, or the `ResourceClaimTemplate` the member's Pods are
  stamped from), the operator reads the drivers its DeviceClass selectors and
  its own selectors allow (`device.driver == "..."` or
  `device.driver in [...]`, joined with `&&` and `||`), then pins the puller
  to the nodes with a node-local `ResourceSlice` device from one of those
  drivers. A shared claim's own allocation is not used: it is cleared when
  its last consumer stops, which is exactly when the member is stopped. The
  operator watches ResourceSlices, so a node whose driver starts publishing
  a matching device gets a puller. If no node publishes one, or the claim,
  its template or its DeviceClass does not exist, the operator runs no
  puller for that member and reports `NoSchedulableNode`. It does not watch
  claims, templates or DeviceClasses, so while one is missing it checks again
  every 30 seconds; a pool applied before its claim gets its puller once the
  claim exists. When a selector does not name a driver, or a matching device
  is reachable from more than one node (a `ResourceSlice` with `allNodes` or
  a `nodeSelector`), no node list bounds that request, and it is left out:
  the Pod still needs every other request, so a node-local GPU claimed next
  to a cluster-wide network device still pins the puller to the GPU's
  nodes. Only when no request is bounded does the puller follow the copied
  placement alone; give such a member a `spec.nodeSelector` on its
  InferenceService to keep the image off nodes that cannot run it.
- **Image changes:** when the member's Deployment changes image, its puller
  rolls out surge-first, so the new image is pulled before the old Pod (and
  its hold on the old image) goes away.
- **Cost:** node disk for every member image, a few MiB of memory per puller
  Pod. No GPU.
- **Status:** the pool's `ImagesPulled` condition is `True` once every puller
  Pod is available, and otherwise `False` with a reason naming the members:
  `Pulling`, `NoSchedulableNode` (no node matches the member's placement,
  none advertises its device resource, or none publishes a DRA device its
  claim can use), `MemberNotRendered` (the member has
  no Deployment yet), `MemberTypeUnsupported` (a metal or multi-node member:
  neither runs a Deployment, so `keepImagesPulled` does not cover it, and the
  operator runs no puller for it), `DaemonSetNameTaken` (a DaemonSet the pool
  does not own already has the name; the pool never overwrites it),
  `ImageVolumeUnsupported`, or `ReconcileFailed` (the API server refused a
  puller write, for example a policy that denies DaemonSets; retried every
  30 seconds). A puller problem never holds up a swap: the pool manages its
  slot exactly as it would with the option off.
- **A puller that stays `Pulling`:** the condition only counts available
  puller Pods, so a Pod that cannot start keeps it at `Pulling`. Look at the
  Pods of the member's puller:
  `kubectl get pods -n <namespace> -l inference.llmkube.dev/image-puller=<pool>-pull-<member>`.
  `ImagePullBackOff` or `ErrImagePull` is the member image (or its pull
  secret) failing on that node; a Pod stuck in `ContainerCreating` whose
  events mention the image volume is usually a node runtime too old to serve
  image volumes.
- **Requirements:** Kubernetes 1.36 or later (ImageVolume GA) with containerd
  2.1.0+ or CRI-O 1.31+ on the nodes. Below 1.36 the operator creates no
  puller and reports `ImageVolumeUnsupported`.
- **Upgrading:** the ModelPool controller now watches DaemonSets, so the
  operator needs `get`, `list`, `watch`, `create`, `update`, `patch` and
  `delete` on `apps/daemonsets`, whether or not any pool sets
  `keepImagesPulled`. The Helm chart and `config/rbac` grant it; if you
  maintain the operator's ClusterRole (or, with `watchNamespaces`, its Roles)
  yourself, add the rule before upgrading. Without `list` and `watch` the
  ModelPool controller does not start. On a cluster that serves
  `resource.k8s.io/v1` it also watches ResourceSlices and reads
  DeviceClasses, ResourceClaims and ResourceClaimTemplates, so it needs
  `get`, `list` and `watch` on `resource.k8s.io/resourceslices` and
  `resource.k8s.io/deviceclasses` (cluster-scoped, so in the ClusterRole even
  with `watchNamespaces`) as well; the chart and `config/rbac` grant those
  too.
- **Air-gapped clusters:** the `pause` image defaults to
  `registry.k8s.io/pause:3.10`. Point it at a mirror with the controller flag
  `--modelpool-image-puller-image`, or the chart value
  `controllerManager.modelPool.imagePullerImage`.

Turning the option off, or removing a member from `spec.members`, deletes the
matching pullers.

### A pooled router runs one replica

When any backend resolves to a ModelPool member, the operator pins the router
to a single replica regardless of what the spec asks for. Pool activation
serialises swaps through an in-process lock, so a second proxy replica would
race it and thrash the slot. Cross-replica swap coordination is a follow-up, so
do not plan a highly-available pooled router yet.

## Fleet configuration

GPU sharing requires fleet-level configuration so the operator knows where
the shared pool lives and how much VRAM a whole device has.

### Shared pool node selector

The shared pool is configured via the Helm chart value
`gpuSharing.pools.shared.nodeSelector`, which the operator passes as the
`--gpu-sharing-shared-pool-selector` flag. This is a comma-separated
`key=value` string that becomes a node selector merged onto every
shared-mode pod.

Chart example:

```yaml
gpuSharing:
  pools:
    shared:
      nodeSelector:
        gpu-pool: shared
```

Or via the operator flag directly:

```
--gpu-sharing-shared-pool-selector=gpu-pool=shared
```

When this is empty (the default), shared mode is rejected with an
actionable error: at admission on fleets running the multitenancy webhook
(`multitenancy.enabled=true`), or at reconcile time (the InferenceService
parks at `Phase=Failed`) on installs without it. This is intentional:
shared workloads collide with exclusive ones on the same extended
resource name, so they must be steered to a label-separated pool.

### VRAM per device

The operator flag `--gpu-sharing-vram-per-device-gib` (chart value
`gpuSharing.vramPerDeviceGiB`) declares the device memory in GiB of one
whole GPU in the fleet. It is used to derive the VRAM footprint of
exclusive-mode InferenceServices for GPUQuota `vramBytes` accounting.

Chart example:

```yaml
gpuSharing:
  vramPerDeviceGiB: 80
```

When this is 0 (the default), exclusive-mode footprints are unknown. A
quota that declares a `vramBytes` cap then denies exclusive-mode
admissions with an actionable message rather than silently waving them
through.

## VRAM-based GPUQuota accounting

When a GPUQuota declares a `vramBytes` cap, the operator derives each
InferenceService's VRAM footprint from its `gpuSharing` spec. The
footprint per pod is:

| Mode | Footprint derivation |
|---|---|
| `partitioned` | Parsed from the MIG profile name (e.g. `1g.24gb`). The partition size IS the hard footprint. |
| `shared` | `memoryLimitGiB` when declared, else the Model's `hardware.gpu.memory` quantity, else unknown. |
| `exclusive` | GPU count x `vramPerDeviceGiB` (fleet config). Zero/unset means unknown. |

The total footprint is per-pod footprint multiplied by replicas.

### Unknown-footprint denial

When a quota declares a `vramBytes` cap, the operator cannot admit a
workload whose footprint is unknowable. This prevents undeclared
workloads from consuming the very budget the cap exists to protect. The
denial message is actionable:

```
cannot derive the VRAM footprint required by this quota's vramBytes cap:
declare gpuSharing.memoryLimitGiB (shared), a partition profile
(partitioned), or configure --gpu-sharing-vram-per-device-gib for
exclusive workloads
```

To resolve this, either declare the footprint on the InferenceService or
configure the fleet-level `vramPerDeviceGiB` for exclusive workloads.

For more on GPUQuota and multi-tenancy, see [multi-tenancy.md](multi-tenancy.md).

## Cluster-admin day-0: NVIDIA GPU Operator setup

LLMKube does not manage node configuration. The GPU Operator owns node
configuration; LLMKube owns the request and governance. The following
steps are the cluster-admin's responsibility before deploying
InferenceServices that use GPU sharing.

### MIG geometry (partitioned mode)

To use partitioned mode, the NVIDIA GPU Operator must be configured with
`mig.strategy: mixed` in the ClusterPolicy. This enables the MIG manager
and device plugin to advertise MIG extended resources.

```yaml
apiVersion: nvidia.com/v1
kind: ClusterPolicy
metadata:
  name: gpu-operator
spec:
  mig:
    strategy: mixed
```

After applying this, label each MIG-capable node with the NAME of a
partition layout defined in the MIG manager's configuration (the
`default-mig-parted-config` ConfigMap, or a custom one). The label value
is a config name such as `all-1g.24gb`, not a raw profile string:

```bash
kubectl label node gpu-node-1 nvidia.com/mig.config=all-1g.24gb
```

The MIG manager applies that layout and the device plugin then advertises
`nvidia.com/mig-1g.24gb` as an extended resource. Available profiles and
the shipped layout names depend on the GPU model; consult the NVIDIA MIG
User Guide and the mig-parted config for your GPU Operator version.

### Time-slicing (shared mode)

To use shared mode on NVIDIA GPUs, configure time-slicing in the NVIDIA
device plugin. With the GPU Operator this is a ConfigMap of named
configurations (the sharing block lives under `sharing.timeSlicing`),
referenced from the ClusterPolicy:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: time-slicing-config
  namespace: gpu-operator
data:
  any: |
    version: v1
    sharing:
      timeSlicing:
        resources:
          - name: nvidia.com/gpu
            replicas: 4
```

Wire it up in the ClusterPolicy so the device plugin consumes it:

```yaml
spec:
  devicePlugin:
    config:
      name: time-slicing-config
      default: any
```

This example creates 4 time-sliced replicas of `nvidia.com/gpu` on each
node, allowing up to 4 pods to share a single GPU. The `replicas` value
should be chosen based on the expected workload density and memory
footprints.

### Pool node labels (shared mode)

Label the shared-pool nodes so the operator's node selector can steer
shared-mode pods onto them. The label key and value must match the
`gpuSharing.pools.shared.nodeSelector` chart value.

```yaml
apiVersion: v1
kind: Node
metadata:
  name: gpu-node-2
  labels:
    gpu-pool: shared
```

Note the direction of enforcement: the pool label steers shared-mode
pods IN, but nothing repels exclusive-mode pods from shared-pool nodes.
Keeping exclusive workloads off the pool is cluster-admin scheduling
policy: either give exclusive services a nodeSelector for the exclusive
nodes, or taint the shared-pool nodes with a custom key. If you taint,
remember that shared-mode services must then declare a matching
toleration in `spec.tolerations` (the operator's automatic GPU
toleration covers only the device resource taint, not custom pool
taints).

## Running under KAI Scheduler

`gpuSharing` decides how a service consumes its GPU; a scheduler decides who
gets a GPU when demand exceeds what the cluster has. On a cluster that shares
a GPU fleet between teams with
[KAI Scheduler](https://github.com/kai-scheduler/KAI-Scheduler), KAI's queues
do that fair sharing. KAI's documented opt-in is the queue label plus the
`schedulerName` Pod field, and an InferenceService exposes both:

```yaml
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata:
  name: coder
  namespace: team-a
spec:
  modelRef: qwen-coder
  schedulerName: kai-scheduler
  podLabels:
    kai.scheduler/queue: team-a
  resources:
    gpu: 1
```

`spec.schedulerName` is validated when the InferenceService is admitted: a
value that is not a DNS-1123 subdomain is rejected on the InferenceService
instead of leaving the serving Pods unschedulable. Unset, the default
scheduler places the Pods, as before.

The field reaches the serving Pods and nothing else:

- The model download and cache-prep init containers run inside the serving
  Pod, so they are placed with it.
- The model prefetch and file-listing Jobs, the ModelRouter proxy and the
  metal relay Deployment stay on the default scheduler. They are CPU work, and
  a queue sized for GPUs should not hold them back.
- A Metal service's inference process runs on the agent, outside any Pod.
- `spec.multiNode` member Pods carry the field, because they are specialised
  from the same Pod template, but each member is pinned to its node with
  `spec.nodeName`, which bypasses the scheduler. Gang scheduling of a member
  group is not implemented.

### KAI queues and GPUQuota

GPUQuota admission does not defer to KAI. Only the
`kueue.x-k8s.io/queue-name` label skips it (see
[GPUQuota and Kueue](../kueue-integration.md#gpuquota-and-kueue));
`spec.schedulerName` does not. With the GPUQuota webhook enabled
(`multitenancy.enabled`), a service in a namespace with an applicable GPUQuota
is admitted against that quota whatever its scheduler, so a GPUQuota can deny
it even when its KAI queue has room. If you size queues in KAI for GPU quota,
do not also scope a GPUQuota to the same namespaces.

## AMD APU (unified-memory iGPU) note

AMD Strix APUs with integrated GPUs (Vulkan/ROCm) share a single device
resource by design. Every workload on the node lands on the same iGPU,
so no pool separation is needed. Shared mode on AMD APU resolves to the
same resource name as exclusive mode, with VRAM accounting driven by
`memoryLimitGiB` or the Model's `hardware.gpu.memory`.

Partitioned mode is not supported on AMD APU: the hardware cannot
partition the iGPU. If you need hardware isolation on AMD, use exclusive
mode with separate nodes.

## Current limitations

- **Partitioned is NVIDIA MIG only**: AMD MI300 CPX/SPX partition mapping
  is a follow-up. Partitioned mode is rejected for any non-NVIDIA vendor.
- **MPS is a follow-up**: NVIDIA MPS (Multi-Process Service) memory
  pinning is not yet supported as a `shared` refinement. The current
  shared mode uses time-slicing only.
- **No automatic profile selection**: the operator does not choose a MIG
  profile for you; you must declare it explicitly in the InferenceService
  spec.
- **No dynamic pool rebalancing in `shared` mode**: the shared pool is
  static. If you need to move workloads between pools, update the node
  labels and the chart value, then restart affected InferenceServices.
  Note this is a limitation of `shared` mode specifically. If what you
  want is several models taking turns on one slot rather than co-resident
  workloads, that is a [ModelPool](#modelpool-many-models-one-slot).
- **Pooled routers are single-replica**: a router with any ModelPool
  member as a backend is pinned to one replica, because swap activation
  serialises through an in-process lock.
