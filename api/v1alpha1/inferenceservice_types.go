/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Serving modes for InferenceService spec.mode and status.mode.
const (
	ServingModeChat      = "chat"
	ServingModeEmbedding = "embedding"
	ServingModeRerank    = "rerank"
)

// InferenceServiceSpec defines the desired state of InferenceService
// RopeScalingType selects the RoPE context-extension method. Mirrors
// llama.cpp's --rope-scaling values.
// +kubebuilder:validation:Enum=linear;yarn;longrope
type RopeScalingType string

// RopeScalingSpec configures RoPE-based context extension for serving a model
// past its native trained context. For the llamacpp runtime it maps to
// --rope-scaling (Type), --rope-scale (Factor), and --yarn-orig-ctx
// (OriginalContext).
type RopeScalingSpec struct {
	// Type is the scaling method (--rope-scaling). "yarn" is the usual choice
	// for extending context (e.g. 128K to 256K).
	Type RopeScalingType `json:"type"`

	// Factor is the scale multiplier (--rope-scale), e.g. "2.0" to double the
	// native context. A string to avoid CRD float pitfalls; the runtime parses
	// it as a float. Optional.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	Factor string `json:"factor,omitempty"`

	// OriginalContext is the model's native training context length
	// (--yarn-orig-ctx), e.g. 131072 for a 128K model. Recommended with yarn.
	// +kubebuilder:validation:Minimum=128
	// +optional
	OriginalContext *int32 `json:"originalContext,omitempty"`
}

// SpeculativeDecodingType selects the speculative decoding method for the
// llama.cpp runtime. Values are llama.cpp's own --spec-type spellings so they
// can be copied directly from its docs; "mtp", "draft" and "disabled" are
// retained as aliases for the names this field used before #1528.
// +kubebuilder:validation:Enum=none;disabled;mtp;draft;draft-simple;draft-eagle3;draft-mtp;draft-dflash;draft-dspark;ngram-simple;ngram-map-k;ngram-map-k4v;ngram-mod;ngram-cache
type SpeculativeDecodingType string

// SpeculativeDecodingSpec configures speculative decoding for the llama.cpp
// runtime. It maps to --spec-type (Type), --spec-draft-n-max (NDraftMax),
// --spec-draft-p-min (PMin) and -md (DraftModelRef / DraftModel). Only the
// "llamacpp" runtime supports this field; other runtimes must not set it.
//
// The draft-model types need weights and so require exactly one of DraftModelRef
// (a separate Model CR) or DraftModel (a companion file staged alongside the
// target in Model.files). draft-mtp does not require weights: MTP is
// self-speculation carried by the target model itself. The ngram-* family
// speculates from the prompt and likewise needs no weights.
// +kubebuilder:validation:XValidation:rule="!(self.type in ['draft','draft-simple','draft-eagle3','draft-dflash','draft-dspark']) || ((has(self.draftModelRef) && self.draftModelRef.size() > 0) || (has(self.draftModel) && self.draftModel.size() > 0))",message="this speculative decoding type needs draft weights: set draftModelRef to a Model in the same namespace, or draftModel to a file in Model.files"
// +kubebuilder:validation:XValidation:rule="(self.type in ['draft','draft-simple','draft-eagle3','draft-dflash','draft-dspark','draft-mtp']) || ((!has(self.draftModelRef) || self.draftModelRef.size() == 0) && (!has(self.draftModel) || self.draftModel.size() == 0))",message="draft weights (draftModelRef or draftModel) are only valid for the draft-model types (draft-simple, draft-eagle3, draft-dflash, draft-dspark, draft-mtp); the ngram types need no draft weights"
// +kubebuilder:validation:XValidation:rule="!((has(self.draftModelRef) && self.draftModelRef.size() > 0) && (has(self.draftModel) && self.draftModel.size() > 0))",message="set only one of draftModelRef (a separate Model CR) and draftModel (a file in Model.files), not both"
type SpeculativeDecodingSpec struct {
	// Type is the speculative decoding method (--spec-type). The aliases map
	// as: "mtp" to draft-mtp, "draft" to draft-simple, and "disabled" to no
	// speculative decoding (as does omitting the whole block, or "none").
	Type SpeculativeDecodingType `json:"type"`

	// DraftModelRef names the Model CR holding the draft weights, resolved in
	// the InferenceService's own namespace and mounted into the serving pod
	// alongside the target model. Required for the draft-model types when the
	// drafter ships as its own model rather than a companion file.
	//
	// Deliberately a Model reference rather than the raw in-container path
	// SGLang's block uses (SpeculativeConfig.DraftModelPath): the operator
	// downloads and caches the draft exactly like the target model, and a path
	// has no readiness to gate on.
	// +optional
	DraftModelRef string `json:"draftModelRef,omitempty"`

	// DraftModel names a file already present in the target model's spec.files
	// that holds the draft weights (e.g. the dflash-kquant.gguf companion
	// drafter Meta ships next to the main GGUF for Muse Glimmer). The operator
	// resolves its staged in-container path the same way it does for
	// Model.mmproj and passes it to llama.cpp as -md, so the manifest never
	// has to name a content-hash cache directory that is unknowable before the
	// first reconcile and moves whenever the file set changes (#1495).
	//
	// Use DraftModel when the drafter is a companion file in the same Model and
	// DraftModelRef when it is a separate Model CR; the two are mutually
	// exclusive.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	DraftModel string `json:"draftModel,omitempty"`

	// NDraftMax is the maximum number of draft tokens to propose per step
	// (--spec-draft-n-max). Only emitted when set; llama.cpp uses its own default
	// otherwise.
	//
	// The optimum is per-model and per-topology and must be measured, not
	// copied. On two GB10 Sparks serving DeepSeek-V4-Flash MXFP4, 3 was optimal
	// at 19.01 tok/s and 4 was worse than disabling speculation entirely
	// (14.89 against a 16.13 baseline). See defilantech/LLMKube#1423.
	// +kubebuilder:validation:Minimum=1
	// +optional
	NDraftMax *int32 `json:"nDraftMax,omitempty"`

	// PMin is the minimum probability a drafted token needs for the draft to
	// continue (--spec-draft-p-min). Only emitted when set.
	// +kubebuilder:validation:Minimum=0.0
	// +kubebuilder:validation:Maximum=1.0
	// +optional
	PMin *float64 `json:"pMin,omitempty"`
}

// ModelCacheSpec points this InferenceService's model cache at a user-managed
// PVC instead of the operator's shared/perService cache PVC. The operator
// mounts and populates the claim through the same prep + download init
// containers as the built-in cache, but never creates, mutates, or deletes it;
// the user owns the PVC end-to-end.
// ModelCachePersistence selects whether this InferenceService keeps its model
// weights on a cache volume across restarts.
//
// Deliberately NOT named "mode": the operator already has a --model-cache-mode
// flag (shared / perService) that selects WHICH cache PVC is used. This field
// answers a different question, whether there is a cache PVC at all, and one
// field named "mode" sitting next to another named "mode" on a different axis
// is a footgun.
// +kubebuilder:validation:Enum=Cached;Ephemeral
type ModelCachePersistence string

const (
	// ModelCachePersistenceCached keeps weights on the model cache PVC. The
	// default, and what an empty value resolves to.
	ModelCachePersistenceCached ModelCachePersistence = "Cached"

	// ModelCachePersistenceEphemeral downloads into an emptyDir that dies with
	// the Pod, so no cache PVC is created or mounted.
	ModelCachePersistenceEphemeral ModelCachePersistence = "Ephemeral"
)

// RuntimeCacheSpec keeps a runtime's compile and autotune caches on the model
// cache claim (#2117), or on a claim of their own (#2635). It is a struct
// rather than a bool so it can grow without an API break.
type RuntimeCacheSpec struct {
	// Enabled keeps the runtime's compile and autotune caches on the model
	// cache claim, or on a claim of their own with storage, so a restarted or
	// rescheduled Pod skips the kernel builds and autotuning it would
	// otherwise repeat.
	//
	// The serving Pod mounts the claim's
	// _runtime-cache/<namespace>/<name> directory, read-write, at
	// /runtime-cache (or at mountPath when one is set), and points the
	// runtime's caches into it with the
	// runtime's own environment variables: vLLM's VLLM_CACHE_ROOT,
	// TRITON_CACHE_DIR, TILELANG_CACHE_DIR, TORCHINDUCTOR_CACHE_DIR and
	// FLASHINFER_WORKSPACE_BASE, or SGLang's SGLANG_CACHE_DIR. The directory
	// is per InferenceService and is never shared: these caches hold compiled
	// shared objects the runtime loads.
	//
	// A spec.env entry naming one of those variables wins, and a volume in
	// extraVolumeMounts mounted exactly at one of the runtimes' default cache
	// paths takes that cache over; a volume at the mount root itself means the
	// operator adds nothing.
	//
	// Without storage it is emitted only where the serving Pod mounts a
	// writable cache claim and the runtime implements a cache (vLLM and
	// SGLang) or mountPath opts a runtime without a built-in list in.
	// Everywhere else the field is reported as ignored with a
	// RuntimeCacheUnsupported warning event, a claim with no writable access
	// mode with a RuntimeCacheClaimReadOnly one, and a prefetched service
	// whose own podSecurityContext.fsGroup is set to a value other than the
	// operator's group, or to any value when the operator sets no fsGroup
	// (--default-fsgroup=0), with a RuntimeCacheFSGroupMismatch one; with
	// --model-cache-prep=never a Pod that gets no fsGroup (a
	// podSecurityContext without one, or none and --default-fsgroup=0) is
	// declined with a RuntimeCacheNeedsPrepare event. It cannot carry
	// enabled: true beside persistence Ephemeral, which leaves no claim to
	// keep a cache on, unless storage gives the cache a claim of its own. On
	// the model cache claim the operator never deletes the directory, and it
	// counts against the claim's size alongside the weights.
	Enabled bool `json:"enabled"`

	// MountPath is where the serving Pod mounts the per-service cache
	// directory. It defaults to /runtime-cache (#2636).
	//
	// vLLM and SGLang do not need it: the operator knows their cache
	// variables and points them under its own root. Set it to relocate those
	// caches under a path of your choosing; the variables then name paths
	// under MountPath.
	//
	// It is also how a runtime with no built-in list of cache variables opts
	// in — a generic image keeping its home directory on the claim, a KV
	// cache save path, a disk conversation cache. The operator then mounts
	// and creates the directory but injects no variables, because it cannot
	// know which ones the image reads: point the runtime at MountPath with
	// spec.env or the image's own configuration. Without a mountPath such a
	// runtime is still declined with a RuntimeCacheUnsupported warning event.
	//
	// The path must be a clean absolute path: no empty, . or .. segments
	// and no trailing slash, so what admission checks is what the Pod
	// mounts. Control characters have no place in a mount path. It must
	// not be /, and not /models or anything under it: that is the read-only
	// weights mount. The reconciler additionally declines
	// a path that names, after cleaning, or lands under a directory the
	// Pod owns: /dev (device nodes), /proc, /sys, /run (including the
	// shared-memory and endpoint-key mounts), and /draft (the draft-model
	// remount). A runtime that stages no model by itself — generic, TGI,
	// PersonaPlex — needs spec.stageModel: true, or the Pod mounts no claim.
	// As with the default, the directory stays per service,
	// and a volume in extraVolumeMounts mounted exactly at MountPath takes
	// the feature over.
	// +optional
	// +kubebuilder:validation:MaxLength=4096
	// +kubebuilder:validation:XValidation:rule="self.matches('^/([^./[:cntrl:]][^/[:cntrl:]]*|[.][^./[:cntrl:]][^/[:cntrl:]]*|[.][.][^./[:cntrl:]][^/[:cntrl:]]*)(/([^./[:cntrl:]][^/[:cntrl:]]*|[.][^./[:cntrl:]][^/[:cntrl:]]*|[.][.][^./[:cntrl:]][^/[:cntrl:]]*))*$') && self != '/' && self != '/dev/shm' && self != '/models' && !self.startsWith('/models/')",message="mountPath must be a clean absolute path without empty, . or .. segments, control characters, or a trailing slash, and it cannot be /, /dev/shm, /models or anything under /models: a dirty path would mount somewhere other than what admission checked, and those paths hide the Pod filesystem, the operator's shared-memory mount, or the read-only weights mount"
	MountPath string `json:"mountPath,omitempty"`

	// Storage keeps the per-service directory on a claim of its own instead
	// of the model cache claim (#2635), so a full runtime cache cannot block
	// the weights and the weights cannot block the cache. The operator
	// creates the ReadWriteOnce PersistentVolumeClaim <name>-runtime-cache,
	// owned by the InferenceService and deleted with it. The claim does not
	// depend on how the weights are stored, so the declines that come from
	// the model cache claim do not apply (see docs/MODEL-CACHE.md).
	//
	// A ReadWriteOnce claim serves one Pod, so a service that can run more
	// than one (replicas above 1, autoscaling.maxReplicas above 1, or
	// multiNode) is declined with a RuntimeCacheUnsupported warning event.
	// Supported on the InferenceService only; a Model rejects it.
	// +optional
	Storage *RuntimeCacheStorageSpec `json:"storage,omitempty"`
}

// RuntimeCacheStorageSpec sizes the claim the operator creates for the
// runtime cache. size is required; it is optional in the schema so a later
// claimName can take its place.
// +kubebuilder:validation:XValidation:rule="has(self.size)",message="size is required"
type RuntimeCacheStorageSpec struct {
	// Size is the storage request of the <name>-runtime-cache claim. When the
	// claim already exists with a smaller request, the operator raises it
	// once the claim is Bound and the StorageClass expands the volume if its
	// allowVolumeExpansion is true; a rejected request surfaces as a
	// RuntimeCacheResizeRejected warning while the service keeps the claim
	// as it is. A smaller size never shrinks the claim.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isQuantity(self) && quantity(self).isGreaterThan(quantity('0'))",message="size must be a positive Kubernetes quantity"
	// +optional
	Size string `json:"size,omitempty"`

	// StorageClassName is the class of the claim the operator creates. An
	// empty value uses the cluster default; the operator's
	// --model-cache-storage-class does not apply. The class of an existing
	// claim is never changed.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.persistence == 'Ephemeral' && has(self.claimName))",message="claimName cannot be set when persistence is Ephemeral: one names a cache volume to use, the other declines to use any"
// +kubebuilder:validation:XValidation:rule="!(has(self.storageClassName) && has(self.claimName))",message="storageClassName cannot be set together with claimName: the named claim is user-owned and its storage class was chosen when the claim itself was created"
// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.persistence == 'Ephemeral' && has(self.storageClassName))",message="storageClassName cannot be set when persistence is Ephemeral: the weights land in an emptyDir and no PVC is created to class"
// +kubebuilder:validation:XValidation:rule="!(has(self.size) && has(self.claimName))",message="size cannot be set together with claimName: the named claim is user-owned and its size was chosen when the claim itself was created"
// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.persistence == 'Ephemeral' && has(self.size))",message="size cannot be set when persistence is Ephemeral: the weights land in an emptyDir and no PVC is created to size; bound the emptyDir with resources.ephemeralStorage instead"
// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.persistence == 'Ephemeral' && has(self.prefetch) && self.prefetch)",message="prefetch cannot be set when persistence is Ephemeral: there is no cache volume to stage into"
// +kubebuilder:validation:XValidation:rule="!(has(self.persistence) && self.persistence == 'Ephemeral' && has(self.runtimeCache) && self.runtimeCache.enabled && !has(self.runtimeCache.storage))",message="runtimeCache cannot be enabled when persistence is Ephemeral without runtimeCache.storage: the weights land in an emptyDir and no claim survives to keep the runtime's compiled kernels on"
type ModelCacheSpec struct {
	// Persistence selects whether weights survive a Pod restart.
	//
	// Cached (the default) downloads into the model cache PVC, so a restart
	// reuses the bytes already on the node. Ephemeral declines the cache
	// entirely: weights land in an emptyDir and are re-downloaded every time
	// the Pod starts. No cache PVC is created, mounted, or required.
	//
	// Ephemeral is for two situations.
	//
	// A model origin fast enough that the cache does not earn its keep. Pulling
	// from an in-cluster or on-LAN object store can be quick enough that a
	// per-service volume on every GPU node costs more than the occasional
	// re-download, particularly since perService caches are node-local and are
	// never shared between services.
	//
	// Clusters where a cache PVC is impractical for this workload: no suitable
	// StorageClass for the nodes it must run on, or a local-volume provisioner
	// that creates volumes through a helper Pod pinned to the target node and
	// so cannot serve a node whose taints that helper does not tolerate. That
	// last case can fail silently, leaving the Pod waiting on a volume that
	// will never bind. It does not arise on provisioners that create volumes
	// through a control-plane API call rather than an on-node Pod, which is how
	// most managed-cloud CSI drivers work.
	//
	// Two costs, both paid later than the decision. The first request after ANY
	// restart waits for a full re-download, and with more than one replica every
	// replica downloads its own copy. Prefer Cached unless one of the situations
	// above applies.
	//
	// Pair this with resources.ephemeralStorage. Weights land on node local
	// disk, and without a declared budget the scheduler cannot account for the
	// download and the kubelet has no per-pod ceiling to enforce; the operator
	// emits an UnboundedEphemeralCache warning when it is unset.
	//
	// Mutually exclusive with claimName, which names a cache volume to use.
	// +optional
	Persistence ModelCachePersistence `json:"persistence,omitempty"`

	// ClaimName names a pre-existing PersistentVolumeClaim in the
	// InferenceService's namespace to use as the writable model cache volume.
	// Weights land under the usual <cacheKey>/ subdirectory of the claim, so
	// RefreshPolicy and cache-key semantics are unchanged and multiple models
	// can share one claim without colliding. The claim must already exist:
	// when it is missing the InferenceService is marked Degraded rather than
	// silently falling back to the shared cache. Ignored for pvc:// model
	// sources (already staged, read-only, no download). Node alignment of
	// RWO/local claims (via nodeSelector) is the user's responsibility.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ClaimName string `json:"claimName,omitempty"`

	// StorageClassName overrides the operator's --model-cache-storage-class
	// flag for the model-cache PVC this operator creates for the service
	// (#1963). A mixed cluster can then cache on local disk where a
	// cloud-default class cannot attach, without hand-managing a claimName
	// PVC per service.
	//
	// In perService mode the field is authoritative: the per-service claim is
	// created with this class. In shared mode the namespace has one claim
	// that every service shares, so the field is honored only at first
	// creation (first writer wins); a service whose request differs from the
	// existing claim's class gets a ModelCacheStorageClassIgnored warning and
	// uses the claim as created, because storageClassName is immutable once
	// bound. An empty value falls back to the flag; with neither set, the
	// cluster default applies. Existing PVCs are never mutated.
	//
	// Mutually exclusive with claimName (the claim is user-owned) and with
	// persistence Ephemeral (no PVC exists to class).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// Size overrides the operator's --model-cache-size flag (100Gi when the
	// flag is unset too) for the model-cache PVC this operator creates for the
	// service (#2448). A cluster serving both small and large models can then
	// size each service's cache for its own model rather than for the largest
	// one, without hand-managing a claimName PVC per service.
	//
	// It applies in perService mode only, to the per-service claim
	// <isvc>-model-cache. When that claim already exists with a smaller
	// storage request, the operator raises the request and the StorageClass
	// expands the volume if its allowVolumeExpansion is true; a class that
	// does not allow expansion rejects the request, which surfaces as a
	// ModelCacheResizeRejected warning while the service keeps the claim as
	// it is. A claim is grown only once it is Bound, because the request of a
	// Pending claim is immutable. A smaller size never shrinks an existing
	// claim. In shared mode the namespace has one claim that every service
	// shares, so the field is ignored with a ModelCacheSizeIgnored warning.
	//
	// Mutually exclusive with claimName (the claim is user-owned) and with
	// persistence Ephemeral (no PVC exists to size).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isQuantity(self) && quantity(self).isGreaterThan(quantity('0'))",message="size must be a positive Kubernetes quantity"
	// +optional
	Size string `json:"size,omitempty"`

	// Prefetch asks for the Model's weights to be staged into this cache claim
	// by a prefetch Job before any serving pod consumes them.
	//
	// On an InferenceService, the operator runs the referenced Model's
	// prefetch Job against this service's resolved cache claim (claimName,
	// else the Model's spec.modelCache.claimName, else the operator cache),
	// placed by the Model's prefetchNodeSelector, prefetchTolerations and
	// prefetchAffinity, whether or not the Model sets spec.prefetch. The
	// service creates no pods, and rolls no new pod template, until that
	// prefetch has succeeded for the Model's current spec; meanwhile it
	// reports ModelPrefetched=False with reason WaitingForPrefetch (or
	// PrefetchFailed, with the live workload left as it was). Once staged, the
	// serving pods mount the weights at /models read-only with no downloader
	// init container, and fail with PrefetchedFilesMissing rather than download
	// on the serving node if a staged file is absent. The claim itself is
	// writable only where the runtime cache is applied. Progress is reported per
	// claim in the Model's status.prefetch.
	//
	// On a Model, it is equivalent to spec.prefetch: either field makes the
	// Model stage itself into its own modelCache.claimName.
	//
	// Cannot be set with persistence Ephemeral: an emptyDir cannot be
	// prefetched. Reported as PrefetchNotApplicable, and not waited for, only
	// where nothing downloads at serve time: Metal (no cache claim is
	// mounted) and pre-staged sources (pvc://, oci://, local paths). A
	// request the pods could not consume is refused and held as
	// PrefetchUnsupported: model caching disabled on the operator, a runtime
	// the operator does not stage, a spec.speculativeDecoding.draftModelRef or a
	// spec.vllmConfig.speculative.model, a multiNode member with its own
	// modelCache.claimName, or a source the downloader does not stage ahead
	// of time (a bare Hugging Face repo ID without spec.files).
	// +optional
	Prefetch bool `json:"prefetch,omitempty"`

	// RuntimeCache keeps the runtime's compile and autotune caches on the
	// cache claim this service mounts, or on a claim of its own with storage,
	// under a per-service directory that no other service can reach. See
	// RuntimeCacheSpec for the paths it covers, the variables that relocate
	// them, and the cases where it is ignored.
	// +optional
	RuntimeCache *RuntimeCacheSpec `json:"runtimeCache,omitempty"`
}

// DefaultMultiNodeRendezvousPort is the rendezvous port rank 0 listens on when
// spec.multiNode.rendezvousPort is unset. Matches vLLM's --master-port default
// and Dlúth's MASTER_PORT fallback so a hand-written pod and an
// operator-generated one interoperate.
const DefaultMultiNodeRendezvousPort int32 = 29500

// MultiNodeMemberFabric describes how one member reaches the group's
// high-speed fabric. On a point-to-point ring every leg has its own subnet and
// the same physical link has different NIC and HCA names on each end, so these
// are per member rather than per service.
type MultiNodeMemberFabric struct {
	// Address is the member's IP on the fabric. Rank 0's address is the
	// rendezvous address every other rank dials (dluth: --master-addr); for
	// other ranks it seeds the runtime's own host IP (vLLM: VLLM_HOST_IP).
	// Optional on ranks >= 1.
	// +optional
	Address string `json:"address,omitempty"`

	// SocketInterface is the NIC that carries the bootstrap traffic
	// (NCCL_SOCKET_IFNAME, GLOO_SOCKET_IFNAME, TP_SOCKET_IFNAME). Dlúth reads
	// no socket-interface setting and ignores it.
	// +optional
	SocketInterface string `json:"socketInterface,omitempty"`

	// IBHCA is the RDMA device the runtime may use (NCCL_IB_HCA for vLLM,
	// DLUTH_RDMA_DEVS for dluth). An exact device name (rocep1s0f0) or a
	// prefix (mlx5). Unset lets the runtime enumerate.
	// +optional
	IBHCA string `json:"ibHCA,omitempty"`
}

// MultiNodeMemberCache overrides the model cache claim for one member, for
// weights that are already on a claim the user owns.
type MultiNodeMemberCache struct {
	// ClaimName is an existing PersistentVolumeClaim in the service namespace
	// holding the model files for this member.
	// +kubebuilder:validation:MinLength=1
	ClaimName string `json:"claimName"`
}

// MultiNodeMember is one rank of a multi-node serving group.
type MultiNodeMember struct {
	// Node is the Kubernetes node this rank is pinned to.
	// +kubebuilder:validation:MinLength=1
	Node string `json:"node"`

	// Fabric is this member's fabric configuration.
	// +optional
	Fabric *MultiNodeMemberFabric `json:"fabric,omitempty"`

	// ModelCache overrides spec.modelCache for this member. When it is unset,
	// spec.modelCache.claimName is unset too, and the operator runs with
	// --model-cache-mode=perService, the operator creates the member's claim
	// (<service>-mn-<rank>-model-cache) on its node and stages the weights into
	// it. In the default shared mode every member mounts the shared cache.
	// +optional
	ModelCache *MultiNodeMemberCache `json:"modelCache,omitempty"`
}

// MultiNodeSpec serves one model across several nodes. Members are ranked in
// list order; rank 0 serves the endpoint. Supported runtimes: vllm, dluth.
// +kubebuilder:validation:XValidation:rule="has(self.members[0].fabric) && has(self.members[0].fabric.address) && self.members[0].fabric.address.size() > 0",message="members[0].fabric.address is required: it is the rendezvous address every other rank dials"
type MultiNodeSpec struct {
	// Members lists the ranks in order. At least two.
	// +kubebuilder:validation:MinItems=2
	// +kubebuilder:validation:MaxItems=64
	Members []MultiNodeMember `json:"members"`

	// RDMAResource is an extended resource name advertised by an RDMA device
	// plugin (e.g. rdma/rdma_shared_device_a). When set, every member requests
	// one and gets CAP_IPC_LOCK, which the runtime's RDMA stack needs to pin
	// registered memory (NCCL for vLLM, libibverbs for dluth).
	// +optional
	RDMAResource string `json:"rdmaResource,omitempty"`

	// IBGIDIndex sets the RoCE v2 GID table index for every member (3 is RoCE
	// v2 on the ConnectX-7 parts we run): NCCL_IB_GID_INDEX for vLLM,
	// DLUTH_RDMA_GID_INDEX for dluth. Unset leaves the runtime's default.
	// +optional
	// +kubebuilder:validation:Minimum=0
	IBGIDIndex *int32 `json:"ibGIDIndex,omitempty"`

	// RendezvousPort is the port rank 0 listens on for the group's rendezvous
	// (torch.distributed for vLLM, the TCP bootstrap for dluth).
	// Defaults to 29500.
	// +optional
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	RendezvousPort *int32 `json:"rendezvousPort,omitempty"`

	// Memory looks after each member node's memory: it can prepare it right
	// before the member's runtime starts (a page-cache drop and vm sysctls)
	// and watch it for as long as the member runs (a sidecar that flushes the
	// page cache and can suspend the group). Unset adds nothing to the member
	// pods.
	// +optional
	Memory *MultiNodeMemory `json:"memory,omitempty"`
}

// MultiNodeMemory is the node memory preparation of a multi-node group. On a
// unified-memory host (DGX Spark, GB10) host RAM is GPU memory, and a runtime
// whose KV cache is pinned (vLLM --kv-cache-memory-bytes) skips its own memory
// profiling, so a page cache left by staging the weights takes memory the
// model needs and nothing else notices. DropPageCacheBeforeBoot or Sysctls make
// the operator add one privileged init container to every member pod, after
// the init containers that stage the weights; FlushBelowMemFree or
// SuspendBelowMemFree add a privileged sidecar that runs beside the runtime
// (a native sidecar, so the cluster needs Kubernetes 1.29 or newer). Either
// way the namespace's Pod Security level must allow privileged pods. What
// they write is node-wide and outlives the pod.
type MultiNodeMemory struct {
	// DropPageCacheBeforeBoot syncs and drops the node's page cache after the
	// member has staged its weights and before its runtime container starts.
	// +optional
	DropPageCacheBeforeBoot bool `json:"dropPageCacheBeforeBoot,omitempty"`

	// Sysctls are kernel memory settings written on the member's node before
	// the drop, each logged with its value before and after. Keys are vm.*
	// names (vm.min_free_kbytes, vm.watermark_scale_factor); values are
	// non-negative integers. They are not restored when the group goes away.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^vm[.][a-z0-9_]+$'))",message="sysctls keys must be vm.<name> (lowercase letters, digits, '_')"
	Sysctls map[string]MultiNodeSysctlValue `json:"sysctls,omitempty"`

	// FlushBelowMemFree drops the node's page cache while the member runs
	// whenever MemFree falls below it and there is page cache to drop (more
	// than 512Mi of Cached that is not Shmem), with at least 5 seconds between
	// two drops.
	// Page cache that regrows while serving (row reads from weights on disk)
	// is the memory a unified-memory GPU then cannot allocate. Setting it, or
	// SuspendBelowMemFree, adds a privileged sidecar, multinode-memory-guard,
	// to every member pod.
	// A quantity of at least 1Mi, e.g. "4Gi". Omit the field to turn the
	// flusher off: the API server rejects "0" and anything under 1Mi.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$`
	// +kubebuilder:validation:XValidation:rule="isQuantity(self) && quantity(self).compareTo(quantity('1Mi')) >= 0",message="flushBelowMemFree must be a quantity of at least 1Mi; omit it to turn the flusher off"
	// +optional
	FlushBelowMemFree string `json:"flushBelowMemFree,omitempty"`

	// SuspendBelowMemFree suspends the group once when a member's MemFree
	// stays below it for 10 seconds, even after a last page-cache drop: the
	// operator sets spec.suspend to true and records a Warning event, so the
	// members are deleted cleanly instead of starving the GPU allocator.
	// Setting spec.suspend back to false starts the group again and re-arms
	// the guard. The guard is armed from the moment every member's runtime
	// container is running, so it also watches the weight load. Set it well
	// above the kernel's high watermark: a node with nothing left to reclaim
	// stalls near that mark, and a lower floor fires too late.
	// A floor above what the node can ever have free suspends the group
	// shortly after every start.
	// A quantity of at least 1Mi, e.g. "8Gi". Omit the field to turn the
	// guard off: the API server rejects "0" and anything under 1Mi.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$`
	// +kubebuilder:validation:XValidation:rule="isQuantity(self) && quantity(self).compareTo(quantity('1Mi')) >= 0",message="suspendBelowMemFree must be a quantity of at least 1Mi; omit it to turn the guard off"
	// +optional
	SuspendBelowMemFree string `json:"suspendBelowMemFree,omitempty"`
}

// MultiNodeSysctlValue is the value written for one sysctl: a non-negative
// integer. It is a type of its own so the schema can bound it; the key rule
// above is CEL, whose cost budget an unbounded value would exceed.
// +kubebuilder:validation:Pattern=`^[0-9]+$`
// +kubebuilder:validation:MaxLength=20
type MultiNodeSysctlValue string

// RendezvousPortOrDefault returns the configured rendezvous port or the
// default. Safe on a nil receiver.
func (s *MultiNodeSpec) RendezvousPortOrDefault() int32 {
	if s == nil || s.RendezvousPort == nil {
		return DefaultMultiNodeRendezvousPort
	}
	return *s.RendezvousPort
}

// MultiNodeMemberStatus is the observed state of one rank.
type MultiNodeMemberStatus struct {
	Rank     int32  `json:"rank"`
	Node     string `json:"node"`
	Pod      string `json:"pod,omitempty"`
	Phase    string `json:"phase,omitempty"`
	Ready    bool   `json:"ready,omitempty"`
	Restarts int32  `json:"restarts,omitempty"`
}

// MultiNodeStatus is the observed state of the serving group.
type MultiNodeStatus struct {
	// Size is the number of members in the spec.
	Size int32 `json:"size"`
	// ReadyMembers counts members whose pod is Ready. The group condition
	// additionally requires every member Running before the group serves.
	ReadyMembers int32 `json:"readyMembers"`
	// Members is per-rank detail in rank order.
	// +optional
	Members []MultiNodeMemberStatus `json:"members,omitempty"`
	// Recreates records the failure-driven recreates of the group since it
	// last served. A recreate replaces every member pod, so the per-member
	// restart counts start from zero each time; this is the count that
	// accumulates. Absent while the group has not failed, and cleared once
	// the group has stayed Ready, the spec changes, or the service is scaled
	// to zero.
	// +optional
	Recreates *MultiNodeRecreateStatus `json:"recreates,omitempty"`
}

// MultiNodeRecreateStatus is the bounded-retry record for a multiNode group.
// Each member failure (a restart, a failed pod, an init loop, a rank 0 that
// never became Ready) tears the whole group down; the group is recreated
// after an exponential backoff, and once the consecutive failure count passes
// the operator's bound the service goes to phase Failed instead of looping.
type MultiNodeRecreateStatus struct {
	// Count is the number of consecutive member failures that tore the group
	// down without it serving in between.
	Count int32 `json:"count"`
	// Reason is the recreate reason of the most recent failure, for example
	// MemberRestarted or MemberFailed.
	Reason string `json:"reason,omitempty"`
	// Message names the member and carries the evidence of the most recent
	// failure (container, exit code, reason, and an excerpt of the
	// termination message). It survives the deletion of the pod it describes.
	// +optional
	Message string `json:"message,omitempty"`
	// LastFailureTime is when the most recent failure was observed.
	// +optional
	LastFailureTime *metav1.Time `json:"lastFailureTime,omitempty"`
	// NextRecreateTime is the earliest time the group is recreated after the
	// most recent failure. Unset once the bound is reached.
	// +optional
	NextRecreateTime *metav1.Time `json:"nextRecreateTime,omitempty"`
	// GroupHash is the group hash the count belongs to: a spec change that
	// moves the hash starts a fresh count.
	// +optional
	GroupHash string `json:"groupHash,omitempty"`
	// PodUID is the member pod whose failure was counted last, so a teardown
	// that spans several reconciles is counted once.
	// +optional
	PodUID string `json:"podUID,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.parallelSlots) || self.parallelSlots <= 64 || (has(self.runtime) && self.runtime in ['vllm','vllm-swift'])",message="parallelSlots above 64 is supported for runtime vllm and vllm-swift only"
// +kubebuilder:validation:XValidation:rule="!has(self.multiNode) || !has(self.replicas) || self.replicas <= 1",message="multiNode serves one group: replicas must be 1 or unset"
// +kubebuilder:validation:XValidation:rule="!has(self.multiNode) || (has(self.runtime) && self.runtime in ['vllm','dluth'])",message="multiNode is supported for runtime vllm and dluth in this release"
// +kubebuilder:validation:XValidation:rule="!(has(self.stageModel) && self.stageModel && has(self.skipModelInit) && self.skipModelInit)",message="stageModel and skipModelInit cannot both be true: one asks the operator to stage the Model, the other declines staging"
// +kubebuilder:validation:XValidation:rule="!has(self.endpoint) || !has(self.endpoint.apiKeySecretRef) || (has(self.runtime) && self.runtime in ['vllm','sglang','dluth'])",message="endpoint.apiKeySecretRef is supported for runtime vllm, sglang and dluth in this release"
// +kubebuilder:validation:XValidation:rule="!has(self.endpoint) || !has(self.endpoint.apiKeySecretRef) || !has(self.runtime) || self.runtime != 'sglang' || !has(self.command) || self.command.size() == 0",message="with spec.command set, LLMKube cannot configure SGLang endpoint authentication; drop spec.command, or remove endpoint.apiKeySecretRef and configure authentication in your custom command"
// +kubebuilder:validation:XValidation:rule="!has(self.tensorFoldConfig) || (has(self.runtime) && self.runtime == 'tensorfold')",message="tensorFoldConfig is only used with runtime tensorfold"
// +kubebuilder:validation:XValidation:rule="!has(self.dluthConfig) || (has(self.runtime) && self.runtime == 'dluth')",message="dluthConfig is only used with runtime dluth"
// +kubebuilder:validation:XValidation:rule="!has(self.tensorFoldConfig) || !has(self.tensorFoldConfig.unifiedMemory) || !self.tensorFoldConfig.unifiedMemory || (has(self.resources) && (has(self.resources.memory) || has(self.resources.hostMemory)))",message="tensorFoldConfig.unifiedMemory needs resources.memory or resources.hostMemory: the engine's CUDA cap is derived from the pod's memory limit"
// +kubebuilder:validation:XValidation:rule="!has(self.radianceConfig) || (has(self.runtime) && self.runtime == 'radiance')",message="spec.radianceConfig is only used with runtime radiance"
// +kubebuilder:validation:XValidation:rule="!has(self.runtime) || self.runtime != 'radiance' || ((!has(self.extraArgs) || size(self.extraArgs) == 0) && (!has(self.args) || size(self.args) == 0))",message="runtime radiance takes no command-line options besides --config, which LLMKube sets; put settings in spec.radianceConfig.config"
// +kubebuilder:validation:XValidation:rule="!has(self.runtime) || self.runtime != 'radiance' || (has(self.image) && size(self.image) > 0)",message="runtime radiance needs spec.image: LLMKube ships no default Radiance image"
// +kubebuilder:validation:XValidation:rule="!has(self.runtime) || self.runtime != 'radiance' || !has(self.skipModelInit) || !self.skipModelInit",message="runtime radiance needs LLMKube to stage the .rad file; remove spec.skipModelInit"
// +kubebuilder:validation:XValidation:rule="!has(self.radianceConfig) || !has(self.radianceConfig.additionalModels) || self.radianceConfig.additionalModels.all(m, m.name != self.modelRef)",message="spec.radianceConfig.additionalModels names must differ from spec.modelRef, the id of the primary model"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.minReplicas) || self.autoscaling.minReplicas != 0 || !has(self.multiNode)",message="scale-to-zero (minReplicas 0) is not supported with multiNode"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.autoscaling.minReplicas) || self.autoscaling.minReplicas != 0 || !has(self.replicas) || self.replicas <= 1",message="scale-to-zero (minReplicas 0) requires spec.replicas 1 or less"
// +kubebuilder:validation:XValidation:rule="!has(self.sleepMode) || (has(self.runtime) && self.runtime in ['vllm','sglang'])",message="sleepMode is supported for runtime vllm and sglang only"
// +kubebuilder:validation:XValidation:rule="!has(self.sleepMode) || !has(self.sleepMode.level) || !(has(self.runtime) && self.runtime == 'sglang')",message="sleepMode.level is vLLM only: SGLang has no sleep levels"
// +kubebuilder:validation:XValidation:rule="!has(self.sleepMode) || !has(self.multiNode)",message="sleepMode is not supported with multiNode in this release"
// +kubebuilder:validation:XValidation:rule="!has(self.sleepMode) || !has(self.command) || self.command.size() == 0",message="sleepMode cannot be combined with spec.command: LLMKube cannot configure sleep mode for a custom command"
// +kubebuilder:validation:XValidation:rule="!has(self.sleepMode) || !has(self.autoscaling)",message="sleepMode cannot be combined with spec.autoscaling in this release"
// +kubebuilder:validation:XValidation:rule="!has(self.sleepMode) || !has(self.replicas) || self.replicas <= 1",message="sleepMode supports at most 1 replica in this release"
type InferenceServiceSpec struct {
	// ModelRef references the Model CR that contains the model to serve
	// +kubebuilder:validation:Required
	ModelRef string `json:"modelRef"`

	// Runtime selects the inference server backend.
	// Unset: in-cluster, the same as "llamacpp"; on the metal-agent, the
	// agent's --runtime flag (llama-server unless configured otherwise).
	// "llamacpp": llama.cpp server with auto-generated args and /health probes.
	// "llamacpp-router": llama.cpp server in router mode for multi-model dynamic loading.
	// "generic": user-provided container with custom command, args, env, and probes.
	// "personaplex": NVIDIA PersonaPlex (Moshi) speech-to-speech server.
	// "vllm": vLLM OpenAI-compatible server with PagedAttention.
	// "tgi": HuggingFace Text Generation Inference server.
	// "sglang": SGLang OpenAI-compatible server with RadixAttention prefix caching.
	// "radiance": Radiance AMD GPU server (ROCm/HIP) serving .rad files; needs spec.image, configured through spec.radianceConfig.
	// "dluth": Dlúth AOT-kernel CUDA engine (github.com/defilantech/dluth), OpenAI-compatible;
	// single-node or multi-node on NVIDIA GB10, configured through spec.dluthConfig.
	// Metal-agent only (the Model must set hardware.accelerator: metal):
	// "mlx-server", "omlx", "vllm-swift", "ollama", "tensorfold" (TensorFold,
	// exact speculative decoding on MLX; serves an MLX model directory). The
	// agent must have the matching binary configured.
	// Any other name selects the MetalRuntime of that name in the
	// InferenceService's namespace, which only a Metal Model can use; it is
	// refused on any other Model. "llama-server", the metal-agent's own name
	// for llamacpp, is reserved and is refused off Metal.
	// No schema default: an unset value must reach the metal-agent as empty so
	// its --runtime flag applies (#525).
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Runtime string `json:"runtime,omitempty"`

	// Mode selects how the model is served: "chat" (default) for
	// chat/completion, "embedding" for /v1/embeddings, "rerank" for /v1/rerank.
	// For the llamacpp runtime it auto-appends the required flags (embedding ->
	// --embedding; rerank -> --reranking --embedding --pooling rank); any flag
	// already set in spec.extraArgs wins. Embedding pooling follows the GGUF's
	// pooling_type metadata. When the Model's status.gguf.poolingType is
	// "unspecified" (the GGUF has no pooling_type), embedding also gets
	// --pooling last, since llama.cpp would otherwise use pooling none and
	// /v1/embeddings would fail with "Pooling type 'none' is not OAI
	// compatible". Set extraArgs: ["--pooling", "<value>"] to choose another
	// value, or for a Model whose status has no poolingType because its
	// source is one whose header the controller never reads (pvc://, oci://,
	// a HuggingFace repo).
	// When unset, the mode is inferred from spec.extraArgs / spec.endpoint.path.
	// The resolved value is always reported in status.mode.
	// +kubebuilder:validation:Enum=chat;embedding;rerank
	// +optional
	Mode string `json:"mode,omitempty"`

	// Replicas is the desired number of inference pods
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Suspend stops the inference workload without losing the desired
	// replica count: the serving Deployment (or metal process) is scaled to
	// zero while spec.replicas is preserved, and the service reports phase
	// Suspended. Intended for external admission controllers (for example
	// the Kueue integration, which holds a queue-labeled service suspended
	// until its ClusterQueue admits it). Defaults to false.
	// +kubebuilder:default=false
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// RevisionHistoryLimit caps how many old ReplicaSets the inference
	// Deployment keeps for rollback. Unset keeps 3 old ReplicaSets; 0 keeps
	// none.
	// +kubebuilder:validation:Minimum=0
	// +optional
	RevisionHistoryLimit *int32 `json:"revisionHistoryLimit,omitempty"`

	// Autoscaling configures horizontal pod autoscaling for the inference service.
	// When set, the controller creates and manages an HPA resource targeting the
	// inference Deployment. Requires Prometheus Adapter for custom metrics.
	// Mutually exclusive with manual replica management: when autoscaling is enabled,
	// the Replicas field serves as the initial replica count only.
	// Not supported with multiNode: a multiNode service gets no HPA, and the
	// AutoscalingReady condition reports UnsupportedForMultiNode.
	// Setting minReplicas to 0 reserves scale-to-zero: the scale-to-zero
	// controller scales the workload to zero after idleTimeout of continuous
	// idleness and ModelRouter holds a request while it wakes. Scale-to-zero
	// requires maxReplicas 1, creates no HPA, and is not supported with
	// multiNode. Idle scale-down and router wake are wired by the separate
	// scale-to-zero controller and router change.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// SleepMode declares engine sleep and wake settings for a vLLM or SGLang
	// service: idle services can release GPU memory while keeping weights in
	// host RAM, and requests through ModelRouter wake the engine. Not supported
	// with multiNode, spec.autoscaling, spec.command, or more than one replica
	// in this release. The controller and router sleep/wake lifecycle is a
	// separate change from this API definition.
	// +optional
	SleepMode *SleepModeSpec `json:"sleepMode,omitempty"`

	// Image is the container image for the inference runtime.
	// For llamacpp runtime, defaults to a pinned upstream llama.cpp server build
	// (ghcr.io/ggml-org/llama.cpp:server-<build>), or the matching CUDA build when
	// the Model declares an NVIDIA GPU.
	// For generic runtime, this field is required.
	// +optional
	Image string `json:"image,omitempty"`

	// ImagePullPolicy sets the image pull policy of the runtime container, the
	// one that runs spec.image. The model download and cache-prep init
	// containers run the operator's own images and keep their own policy, which
	// this field does not change.
	//
	// Always makes the kubelet pull whenever a pod is created. It does not
	// watch the registry, so picking up a new build of a moving tag such as
	// :nightly still needs new pods (kubectl rollout restart
	// deployment/<name>, or any spec change).
	//
	// When unset the field is left off the pod template, so Kubernetes applies
	// its own default: Always for a :latest or untagged image, IfNotPresent
	// otherwise. Upgrading the operator alone therefore rolls no pod.
	//
	// In-cluster only. A Metal service runs no pod, so the field has no effect
	// there.
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Endpoint defines the service endpoint configuration
	// +optional
	Endpoint *EndpointSpec `json:"endpoint,omitempty"`

	// Resources defines compute resources for inference pods
	// +optional
	Resources *InferenceResourceRequirements `json:"resources,omitempty"`

	// Tolerations for pod scheduling (e.g., GPU taints, spot instances)
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// NodeSelector for pod placement (e.g., specific node pools)
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// PodAnnotations are merged into the inference Pod's metadata.annotations.
	// Use this to tag Pods for downstream tooling (cost attribution, service
	// mesh routing, custom admission controllers) without those tools needing
	// to know about LLMKube's CRD schema. A value set here wins over an
	// annotation the operator sets (karpenter.sh/do-not-disrupt, the
	// prometheus.io scrape hints). A key removed here is removed from the Pods.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// PodLabels are merged into the inference Pod's metadata.labels alongside
	// the operator-managed labels (`app`, `inference.llmkube.dev/model`,
	// `inference.llmkube.dev/service`). Operator-managed keys take precedence
	// on collision so the Deployment selector stays in sync with the Pods it
	// owns. The Deployment selector itself uses only the operator-managed
	// labels and is immutable, so changing PodLabels later is safe. A key
	// removed here is removed from the Pods.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// TopologySpreadConstraints control how inference Pods are spread across
	// topology domains (e.g. one model server per GPU node). Passthrough to the
	// Pod spec; combine with PodLabels so the constraint's labelSelector can
	// match sibling GPU workloads for a soft, cross-app spread.
	// +optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// Affinity constrains inference Pod placement (node/pod affinity and
	// anti-affinity). Passthrough to the Pod spec, for finer control than
	// NodeSelector — e.g. preferring or avoiding nodes already running other
	// GPU workloads.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// RuntimeClassName selects a Kubernetes RuntimeClass for the inference Pod.
	// Most commonly set to "nvidia" on clusters where the NVIDIA Container
	// Runtime is not configured as the cluster default. Without it, GPU pods
	// schedule onto the GPU node but never get the device files bind-mounted,
	// and the container fails at runtime with "no CUDA-capable device is
	// detected". Maps directly to PodSpec.RuntimeClassName.
	//
	// Most clusters running the NVIDIA GPU Operator with the default toolkit
	// env do not need this set; it is a safety hatch for clusters where the
	// runtime configuration is non-default.
	// +optional
	RuntimeClassName *string `json:"runtimeClassName,omitempty"`

	// SchedulerName names the scheduler that places the inference Pods, in the
	// same form as a Pod's spec.schedulerName (for example "kai-scheduler");
	// unset leaves the default scheduler in charge. A non-empty value must be a
	// DNS-1123 subdomain, which is stricter than the API server's own rule for
	// a Pod: it accepts any string there and leaves a Pod whose scheduler does
	// not exist Pending, so the check fails on the InferenceService instead.
	//
	// It is set on the serving Pod template, so spec.multiNode member Pods
	// carry it too; each member is pinned to its node with spec.nodeName,
	// which bypasses the scheduler. The model prefetch and file-listing Jobs,
	// the ModelRouter proxy and the metal relay Deployment stay on the default
	// scheduler, and a Metal service's inference process runs outside any Pod.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	SchedulerName string `json:"schedulerName,omitempty"`

	// TerminationGracePeriodSeconds is how long the kubelet waits after SIGTERM
	// before it kills the inference container. Unset keeps the Kubernetes
	// default of 30 and renders nothing, so an operator upgrade rolls no Pods.
	// A stopping Pod holds its GPU, so a Recreate rollout or a ModelPool swap
	// waits for it; keep the pool's spec.swapBudget longer than this.
	//
	// It is set on the serving Pod template, so spec.multiNode member Pods
	// carry it too. It has no effect on a Metal service.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// ContextSize sets the context window size for the llama.cpp server (-c flag).
	// Larger values allow processing longer inputs but require more memory.
	// If not specified, llama.cpp uses its default (typically 512 or 2048).
	// The upper bound covers Qwen 3.6 at 1M-via-YaRN with margin and accommodates
	// near-future hybrid-attention model architectures. KV cache memory is the
	// user's responsibility to size via spec.resources.memory or hostMemory.
	// +kubebuilder:validation:Minimum=128
	// +kubebuilder:validation:Maximum=2097152
	// +optional
	ContextSize *int32 `json:"contextSize,omitempty"`

	// RopeScaling configures RoPE-based context extension so a model can be
	// served past its native trained context (e.g. 128K served at 256K via
	// YaRN). For the llamacpp runtime this maps to --rope-scaling /
	// --rope-scale / --yarn-orig-ctx. Prefer this over raw spec.extraArgs:
	// it is validated and discoverable via `kubectl explain`. If --rope-scaling
	// is also present in spec.extraArgs, extraArgs wins and this is skipped.
	// +optional
	RopeScaling *RopeScalingSpec `json:"ropeScaling,omitempty"`

	// ParallelSlots sets how many requests one replica serves concurrently:
	// llama.cpp --parallel, vLLM and vllm-swift --max-num-seqs, mlx-server
	// --max-slots. More slots use more KV cache memory. If not specified, the
	// operator omits the flag and the runtime picks its own default (llama.cpp:
	// auto, currently 4). Values above 64 are accepted for vllm and vllm-swift
	// only, whose batch schedulers are sized in the hundreds.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1024
	// +optional
	ParallelSlots *int32 `json:"parallelSlots,omitempty"`

	// FlashAttention enables flash attention for faster prompt processing and
	// reduced KV cache memory. Maps to llama.cpp --flash-attn flag.
	//
	// On NVIDIA GPUs requires Ampere or newer (compute capability 8.0+).
	// On Apple Silicon (Metal agent path) the default is true when this field
	// is unset, because the wired-collector + flash-attn combination prevents
	// the ~25% decode degradation observed at long context on Qwen-class
	// models running on M-series chips.
	// +optional
	FlashAttention *bool `json:"flashAttention,omitempty"`

	// Jinja enables Jinja2 chat template rendering for tool/function calling support.
	// Required when using the OpenAI-compatible API with tools. Maps to llama.cpp --jinja flag.
	// +optional
	Jinja *bool `json:"jinja,omitempty"`

	// CacheTypeK sets the KV cache quantization type for keys.
	// Supported values depend on the llama.cpp build version.
	// Maps to llama.cpp --cache-type-k flag. Default: f16 (llama.cpp default).
	// For custom build types not in the enum (e.g. TurboQuant turbo3, tbqp3), use
	// CacheTypeCustomK instead.
	// +kubebuilder:validation:Enum=f16;f32;q8_0;q4_0;q4_1;q5_0;q5_1;iq4_nl
	// +optional
	CacheTypeK string `json:"cacheTypeK,omitempty"`

	// CacheTypeV sets the KV cache quantization type for values.
	// Maps to llama.cpp --cache-type-v flag. Default: f16 (llama.cpp default).
	// For custom build types not in the enum (e.g. TurboQuant turbo3, tbqp3), use
	// CacheTypeCustomV instead.
	// +kubebuilder:validation:Enum=f16;f32;q8_0;q4_0;q4_1;q5_0;q5_1;iq4_nl
	// +optional
	CacheTypeV string `json:"cacheTypeV,omitempty"`

	// CacheTypeCustomK sets a custom KV cache type for keys that is not in the
	// standard enum. Used for llama.cpp forks with additional cache formats such
	// as TurboQuant (turbo3, turbo4, tbqp3, etc.). Maps to llama.cpp
	// --cache-type-k. The runtime binary must understand the value or llama-server
	// will fail to start; LLMKube does not validate the string.
	// Takes precedence over CacheTypeK when both are set.
	// +optional
	CacheTypeCustomK string `json:"cacheTypeCustomK,omitempty"`

	// CacheTypeCustomV sets a custom KV cache type for values that is not in the
	// standard enum. See CacheTypeCustomK for usage notes. Takes precedence over
	// CacheTypeV when both are set.
	// +optional
	CacheTypeCustomV string `json:"cacheTypeCustomV,omitempty"`

	// MoeCPUOffload offloads all MoE expert layers to CPU for reduced VRAM usage.
	// Enables running large MoE models (e.g., Qwen3-30B, Mixtral) on VRAM-constrained
	// hardware by keeping attention layers on GPU while expert weights use system RAM.
	// Maps to llama.cpp --cpu-moe flag. Requires sufficient system RAM via resources.memory.
	// +optional
	MoeCPUOffload *bool `json:"moeCPUOffload,omitempty"`

	// MoeCPULayers sets the number of MoE layers to offload to CPU.
	// When set, only the specified number of MoE layers run on CPU rather than all.
	// Maps to llama.cpp --n-cpu-moe flag.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MoeCPULayers *int32 `json:"moeCPULayers,omitempty"`

	// NoKvOffload keeps the KV cache in system RAM instead of VRAM.
	// Useful for extended context windows when VRAM is constrained by model weights.
	// Maps to llama.cpp --no-kv-offload flag. Requires sufficient system RAM via resources.memory.
	// +optional
	NoKvOffload *bool `json:"noKvOffload,omitempty"`

	// NoWarmup skips the llama.cpp startup warmup inference pass.
	// Reduces pod ready time at the cost of slightly higher first-request latency.
	// Useful for scale-to-zero and quick redeployment patterns.
	// Maps to llama.cpp --no-warmup flag.
	// +optional
	NoWarmup *bool `json:"noWarmup,omitempty"`

	// SpeculativeDecoding configures speculative decoding for the llama.cpp
	// runtime using MTP (Multi-Token Prediction) or draft-model decoding.
	// Maps to llama.cpp --spec-type and --spec-draft-n-max flags. The
	// "tensorfold" and "dluth" runtimes read only draftModelRef (with a draft
	// type such as draft-dflash): the operator stages that Model and passes
	// its directory to --drafter (tensorfold) or --draft (dluth); draftModel
	// and numSpeculativeTokens are not used there.
	// Other runtimes must not set it.
	// +optional
	SpeculativeDecoding *SpeculativeDecodingSpec `json:"speculativeDecoding,omitempty"`

	// ReasoningBudget caps the number of reasoning tokens the model is allowed to
	// emit per response. Zero disables visible thinking output entirely; the model
	// still reasons internally but does not emit thinking tokens. Critical for
	// production agentic workloads on thinking models (Qwen 3.6, GLM-5) where
	// runaway reasoning can burn compute.
	// Maps to llama.cpp --reasoning-budget flag.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReasoningBudget *int32 `json:"reasoningBudget,omitempty"`

	// ReasoningBudgetMessage is injected when the reasoning budget is exhausted,
	// forcing the model to conclude. Ignored unless ReasoningBudget is also set.
	// Maps to llama.cpp --reasoning-budget-message flag.
	// +optional
	ReasoningBudgetMessage string `json:"reasoningBudgetMessage,omitempty"`

	// MetadataOverrides overrides GGUF metadata key-value pairs at model load time.
	// Each entry is passed as a separate --override-kv flag. Format: key=type:value
	// (e.g., "qwen35moe.context_length=int:1048576" to extend context window, or
	// "tokenizer.chat_template.thinking=bool:false" to tweak tokenizer behavior).
	// Maps to llama.cpp --override-kv flag (one flag per entry).
	// +optional
	MetadataOverrides []string `json:"metadataOverrides,omitempty"`

	// TensorOverrides provides fine-grained tensor placement overrides for power users.
	// Each entry specifies a tensor name and target device (e.g., "exps=CPU", "token_embd=CUDA0").
	// Maps to llama.cpp --override-tensor flag (one flag per entry).
	// +optional
	TensorOverrides []string `json:"tensorOverrides,omitempty"`

	// BatchSize sets the token batch size for prompt processing.
	// Larger values improve throughput but use more memory.
	// Maps to llama.cpp --batch-size flag.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16384
	// +optional
	BatchSize *int32 `json:"batchSize,omitempty"`

	// UBatchSize sets the micro-batch size for decoding.
	// Smaller micro-batches reduce memory usage during generation.
	// Maps to llama.cpp --ubatch-size flag.
	// +kubebuilder:validation:Minimum=1
	// +optional
	UBatchSize *int32 `json:"uBatchSize,omitempty"`

	// ExtraArgs provides additional command-line arguments passed directly to the
	// runtime process. Use for flags not yet supported as typed CRD fields.
	// They are added alongside the operator's own flags, but the operator may
	// still append arguments of its own afterward (for example llama.cpp's
	// --metrics), so do not rely on extraArgs overriding a flag by position.
	// Supported by the "llamacpp", "llamacpp-router", "sglang", "tgi" and
	// "vllm" runtimes. Ignored by "generic" (which takes spec.args instead)
	// and "personaplex" — except that whenever spec.command is set, extraArgs
	// are appended after spec.args regardless of runtime. Rejected for
	// "radiance", which takes no command-line options besides --config: put its
	// settings in spec.radianceConfig.config.
	// Example: ["--seed", "42", "--log-disable"]
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`

	// LoraAdapters lists LoRA adapters llama.cpp loads at startup: each path
	// becomes --lora, or --lora-scaled when scale is set. Adapter files are
	// not downloaded by the operator; mount them with extraVolumes and
	// extraVolumeMounts or stage them through the Model's file list. Ignored by
	// runtimes other than llamacpp. Skipped entirely when spec.extraArgs
	// already carries --lora or --lora-scaled.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(a, !a.path.contains(',') && (!has(a.scale) || !a.path.contains(':')))",message="loraAdapters path cannot contain a comma, or a colon when scale is set: llama.cpp splits its --lora/--lora-scaled values on those characters"
	// +optional
	LoraAdapters []LlamaCppLoRAAdapter `json:"loraAdapters,omitempty"`

	// TurboQuantBits sets the KV cache quantization bit width for the oMLX
	// runtime (3, 6, or 8). Maps to oMLX --kv-cache-quant. When set, the
	// oMLX daemon uses TurboQuant to compress the KV cache, reducing memory
	// usage by up to 67% with minimal speed impact (~7% overhead). Only
	// meaningful for the omlx runtime; ignored by llamacpp and other runtimes.
	// Requires oMLX v0.3.4+ (which introduced 3-bit TurboQuant) or a later
	// dev build (6-bit and 8-bit options).
	// +kubebuilder:validation:Enum=3;6;8
	// +optional
	TurboQuantBits *int32 `json:"turboQuantBits,omitempty"`

	// PagedSSDCacheDir sets the directory for the oMLX paged SSD cache.
	// Maps to oMLX --paged-ssd-cache-dir. When set, the oMLX daemon uses
	// a paged cache backed by the specified directory, allowing models to
	// exceed available RAM by paging KV cache blocks to SSD. The directory
	// must exist and be writable by the oMLX process. Only meaningful for
	// the omlx runtime; ignored by llamacpp and other runtimes.
	// +optional
	PagedSSDCacheDir *string `json:"pagedSSDCacheDir,omitempty"`

	// HotCacheMaxSize sets the maximum size of the oMLX hot cache.
	// Maps to oMLX --hot-cache-max-size. The hot cache holds recently used
	// KV cache blocks in RAM for fast access. A string value like "100GB"
	// or "50GB". Only meaningful for the omlx runtime; ignored by llamacpp
	// and other runtimes.
	// +optional
	HotCacheMaxSize *string `json:"hotCacheMaxSize,omitempty"`

	// PagedSSDCacheMaxSize sets the maximum size of the oMLX paged SSD cache.
	// Maps to oMLX --paged-ssd-cache-max-size. The paged cache holds KV cache
	// blocks that have been evicted from RAM to SSD. A string value like
	// "200GB" or "500GB". Only meaningful for the omlx runtime; ignored by
	// llamacpp and other runtimes.
	// +optional
	PagedSSDCacheMaxSize *string `json:"pagedSSDCacheMaxSize,omitempty"`

	// Command overrides the container entrypoint. Its effect on the container's
	// arguments depends on whether the runtime injects its own CLI:
	// for runtimes that build a command (vllm, sglang, personaplex), setting
	// Command declares a bring-your-own launcher, so the runtime's generated args
	// are dropped and the container receives Args followed by ExtraArgs verbatim;
	// for runtimes that serve via the image entrypoint (llamacpp, tgi,
	// llamacpp-router, generic), Command overrides the entrypoint only and
	// whatever args that runtime generates still apply -- llamacpp's model path,
	// context size and host/port, tgi's --model-id, llamacpp-router's
	// --models-dir. generic generates none of its own and passes Args through.
	// +optional
	Command []string `json:"command,omitempty"`

	// Args overrides the container arguments entirely. Used when Runtime is
	// "generic", and — whenever spec.command is set — under any runtime: a
	// custom entrypoint receives spec.args verbatim (with spec.extraArgs
	// appended) instead of the runtime's built args. Without a command override,
	// non-generic runtimes build their own args; use ExtraArgs there instead.
	// +optional
	Args []string `json:"args,omitempty"`

	// Env adds environment variables to the inference container.
	// Useful for HF_TOKEN, custom runtime config, etc.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// ExtraVolumes adds additional Volumes to the inference Pod, appended
	// after the model-storage volumes built from ModelRef. Useful for a
	// runtime-owned cache (e.g. a JIT kernel cache) that is unrelated to
	// model weights and doesn't fit ModelCache's model-scoped PVC path.
	// Pair with ExtraVolumeMounts to actually mount it into the container.
	// +optional
	ExtraVolumes []corev1.Volume `json:"extraVolumes,omitempty"`

	// ExtraVolumeMounts mounts ExtraVolumes into the inference container,
	// appended after the model-storage mounts. Names must match an entry in
	// ExtraVolumes (or a volume from another passthrough field).
	// +optional
	ExtraVolumeMounts []corev1.VolumeMount `json:"extraVolumeMounts,omitempty"`

	// ContainerPort overrides the primary container port.
	// Each runtime has its own default (llamacpp: 8080).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	ContainerPort *int32 `json:"containerPort,omitempty"`

	// BindAddress sets the network address the runtime listens on.
	// Maps to --host for llamacpp/llamacpp-router/vllm/sglang and --hostname
	// for tgi. Default is "::" (dual-stack wildcard; see #972/#973), except
	// for sglang, whose default is "" (every interface, both address
	// families): sglang binds "::" IPv6-only, so it would have no IPv4
	// listener (#2027). Prefer
	// this over raw spec.extraArgs: it is validated and discoverable via
	// `kubectl explain`. If --host (or --hostname for TGI) is also present in
	// spec.extraArgs, extraArgs wins and this is skipped.
	// +optional
	BindAddress string `json:"bindAddress,omitempty"`

	// ProbeOverrides allows replacing the auto-generated health probes.
	// Useful for runtimes with non-HTTP health endpoints (e.g., TCP, WebSocket).
	// +optional
	ProbeOverrides *ProbeOverrides `json:"probeOverrides,omitempty"`

	// StartupTimeout gives the runtime's startup probe a longer budget without
	// restating the probe. The operator keeps the backend's own startup probe
	// (handler, period, timeout) and sets failureThreshold to
	// ceil(startupTimeout / periodSeconds), minimum 1, so a large checkpoint
	// on slow storage is not killed mid-load: 90m on a 10s period is a
	// failureThreshold of 540. Omitted, each runtime's own 30m budget applies.
	// The kubelet's window is failureThreshold * periodSeconds, so the budget
	// is quantized up to the next probe period. probeOverrides.startup replaces
	// the startup probe outright and then this field does not apply. Changing
	// it changes the pod template, so it rolls the pods. It sets the in-cluster
	// kubelet probe only: on Metal the startup budget is the metal-agent's
	// --llama-server-startup-timeout (and its per-engine peers).
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="startupTimeout must be a positive duration, for example 90m"
	// +optional
	StartupTimeout *metav1.Duration `json:"startupTimeout,omitempty"`

	// SkipModelInit disables the model-downloader init container.
	// Use when the model is baked into the image or downloaded by the
	// container itself (e.g., via HF_TOKEN).
	// +optional
	SkipModelInit *bool `json:"skipModelInit,omitempty"`

	// StageModel opts a runtime that does not stage models by default (generic) into
	// Model-managed staging: the operator downloads the referenced Model into the model
	// cache with the same init containers and read-only /models mount the built-in
	// runtimes use, and sets LLMKUBE_MODEL_PATH (the primary file) and LLMKUBE_MODEL_DIR
	// (the staged directory; for a single file, its directory) in the serving
	// container's env. Kubernetes expands $(VAR) in args, so args can name
	// $(LLMKUBE_MODEL_PATH). Runtimes that stage by default ignore it. Cannot be
	// combined with skipModelInit.
	// +optional
	StageModel *bool `json:"stageModel,omitempty"`

	// HubOffline keeps the Hugging Face libraries in the serving container
	// (huggingface_hub, transformers, which vLLM, SGLang and TGI use) offline:
	// the container is given HF_HUB_OFFLINE=1 and TRANSFORMERS_OFFLINE=1, so
	// any lookup the operator did not stage (a tokenizer in another
	// repository, remote code, an adapter or draft named by repository id)
	// fails at once instead of downloading on the serving node. llama.cpp's
	// own downloader does not read these variables. Unset means false.
	//
	// An explicit spec.env entry with the same name lands after the operator's
	// and wins. The runtime mirror env (HF_ENDPOINT and the HF_TOKEN that goes
	// with it) is not added when this is set: an offline runtime makes no
	// request to send them to.
	//
	// The operator stages the Model through its own init containers, which
	// keep their Hub access under this field. A runtime that downloads the
	// Model itself instead (skipModelInit: true, TGI, generic without
	// stageModel) fails at start under it, so the controller emits a
	// HubOfflineRuntimeDownload Warning event for that combination.
	//
	// In-cluster only. A Metal service runs no serving container and the
	// metal-agent does not forward spec.env, so neither this field nor a
	// spec.env entry reaches it.
	// +optional
	HubOffline *bool `json:"hubOffline,omitempty"`

	// ModelCache overrides where this InferenceService caches model weights:
	// when claimName is set, the named user-owned PVC is mounted as the
	// writable model cache (prep + download init containers run against it)
	// instead of the operator's shared/perService cache PVC. When unset, the
	// operator-global cache mode applies unchanged.
	// +optional
	ModelCache *ModelCacheSpec `json:"modelCache,omitempty"`

	// MultiNode serves this model across several nodes as one gang of pods.
	// Rank 0 serves the endpoint; the Service selects it as usual. Replicas
	// must be 1 or unset. See docs/multi-node-inference.md.
	// +optional
	MultiNode *MultiNodeSpec `json:"multiNode,omitempty"`

	// PersonaPlexConfig holds configuration for the PersonaPlex (Moshi) runtime.
	// Only used when Runtime is "personaplex".
	// +optional
	PersonaPlexConfig *PersonaPlexConfig `json:"personaPlexConfig,omitempty"`

	// VLLMConfig holds configuration for the vLLM runtime.
	// Only used when Runtime is "vllm".
	// +optional
	VLLMConfig *VLLMConfig `json:"vllmConfig,omitempty"`

	// TGIConfig holds configuration for the TGI runtime.
	// Only used when Runtime is "tgi".
	// +optional
	TGIConfig *TGIConfig `json:"tgiConfig,omitempty"`

	// SGLangConfig holds configuration for the SGLang runtime.
	// Only used when Runtime is "sglang".
	// +optional
	SGLangConfig *SGLangConfig `json:"sglangConfig,omitempty"`

	// TensorFoldConfig holds configuration for the TensorFold runtime on GPU
	// nodes. Only used when Runtime is "tensorfold" and the Model is not a
	// Metal Model (those are served by the metal-agent).
	// +optional
	TensorFoldConfig *TensorFoldConfig `json:"tensorFoldConfig,omitempty"`

	// RadianceConfig configures the radiance runtime.
	// Only used when Runtime is "radiance".
	// +optional
	RadianceConfig *RadianceConfig `json:"radianceConfig,omitempty"`

	// DluthConfig holds configuration for the Dlúth runtime.
	// Only used when Runtime is "dluth".
	// +optional
	DluthConfig *DluthConfig `json:"dluthConfig,omitempty"`

	// ImagePullSecrets for pulling container images from private registries.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// Priority determines scheduling priority for GPU allocation.
	// Higher priority services can preempt lower priority ones when GPUs are scarce.
	// +kubebuilder:validation:Enum=critical;high;normal;low;batch
	// +kubebuilder:default=normal
	// +optional
	Priority string `json:"priority,omitempty"`

	// EvictionProtection marks this service as ineligible for memory-pressure
	// eviction by the metal-agent watchdog. Use this for production workloads
	// that should never be silently stopped under memory pressure, even when
	// they are the lowest-priority option. The agent's per-process pickEvictionTarget
	// excludes protected processes from the eviction-candidate set; the
	// MemoryPressure status condition is still patched on protected services
	// for operator visibility.
	//
	// Has no effect when --eviction-enabled is unset on the metal-agent or
	// for non-llama-server runtimes (oMLX, Ollama). Defaults to false.
	// +optional
	EvictionProtection *bool `json:"evictionProtection,omitempty"`

	// PriorityClassName allows specifying a custom Kubernetes PriorityClass.
	// Takes precedence over the Priority field if set.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// PodSecurityContext defines pod-level security attributes for inference pods.
	// Use this to set fsGroup for volume permissions (required on OpenShift).
	// +optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// SecurityContext defines container-level security attributes for the inference container.
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`

	// AutomountServiceAccountToken controls whether the Kubernetes API
	// service account token is mounted into rendered inference pods. When
	// unset, it defaults to false whenever network isolation is active
	// (IngressOnly or Strict) so a sandboxed serving process cannot reach the
	// Kubernetes API with the namespace's default ServiceAccount, and leaves
	// the PodSpec field unset when isolation is Disabled so operator upgrades
	// do not unexpectedly roll existing GPU pods. Set explicitly to false to
	// disable token mounting independently of network isolation, or true for
	// custom runtime images that require in-cluster Kubernetes API access.
	// +optional
	AutomountServiceAccountToken *bool `json:"automountServiceAccountToken,omitempty"`

	// NetworkIsolation controls the controller-managed NetworkPolicy for this
	// InferenceService (and its Metal relay pod when in relay mode). When
	// omitted, the operator's fleet default (--network-isolation-default-mode,
	// default Disabled) applies. A cluster operator can also set a minimum
	// mode floor (--network-isolation-min-mode) or disallow per-service peer
	// overrides (--network-isolation-allow-service-overrides=false) so tenant
	// specs cannot weaken cluster-wide sandboxing.
	// +optional
	NetworkIsolation *NetworkIsolationSpec `json:"networkIsolation,omitempty"`

	// Disruption controls how the operator manages node-disruption annotations
	// on inference pods during the vulnerable startup window (model download +
	// load). When ProtectStartup is true (the default), the operator sets
	// karpenter.sh/do-not-disrupt: "true" on the pod template while the
	// InferenceService is not yet Ready, then removes it once the service
	// reaches the Ready phase. Set ProtectAlways to true to keep the annotation
	// permanently (equivalent to setting it via podAnnotations). User-provided
	// podAnnotations always win on collision.
	// +optional
	Disruption *DisruptionSpec `json:"disruption,omitempty"`

	// RolloutPolicy controls how deployment updates are applied. When waitForIdle
	// is true, the controller will check backend slot idleness before updating
	// the Deployment pod-template. Idle detection support by runtime:
	//   - llama.cpp: native /slots endpoint (default)
	//   - vLLM: Prometheus metrics scrape (vllm:num_requests_running)
	//   - TGI: Prometheus metrics scrape (tgi_batch_current_size)
	//   - SGLang: Prometheus metrics scrape (sglang:num_running_reqs)
	//   - radiance: Prometheus metrics scrape (vllm:num_requests_running)
	//   - dluth: native /idle endpoint (200 idle, 503 busy)
	//   - generic: optional AnnotationIdleEndpoint annotation for custom probe
	// +optional
	RolloutPolicy *RolloutPolicySpec `json:"rolloutPolicy,omitempty"`

	// SLO declares a service-level objective for this inference service.
	// When set (and the operator runs with --enable-pyrra-slo), the
	// controller creates a Pyrra ServiceLevelObjective in the same
	// namespace; Pyrra generates the recording and alert rules. Requires
	// Pyrra installed in the cluster (https://github.com/pyrra-dev/pyrra).
	// +optional
	SLO *SLOSpec `json:"slo,omitempty"`

	// MaxPodLifetimeSeconds requests best-effort periodic recycling of
	// deployment-backed inference pods. The controller evicts one expired pod
	// at a time, using its status start time as the age reference; it is not a
	// strict deadline and does not set PodSpec.ActiveDeadlineSeconds. This is
	// useful for workloads that need periodic process recycling to release
	// driver memory (e.g. llama.cpp on AMD Vulkan with pinned GTT memory).
	// Eviction respects PodDisruptionBudgets, and when rolloutPolicy.waitForIdle
	// is set it waits for the backend to go idle first. With a single replica
	// recycling is a restart, not a rolling replacement: expect a downtime
	// window while the model reloads. When omitted, pods run indefinitely until
	// manually restarted or the Deployment is updated.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxPodLifetimeSeconds *int64 `json:"maxPodLifetimeSeconds,omitempty"`

	// MaxPodLifetimeIdleTimeoutSeconds bounds how long recycling will wait for
	// an idle backend before evicting anyway, measured from the moment the pod
	// exceeded maxPodLifetimeSeconds. It only applies when
	// rolloutPolicy.waitForIdle is set, which otherwise makes recycling wait
	// indefinitely — safe for in-flight requests, but a saturated service then
	// never recycles, which is exactly when leaked driver memory hurts most.
	// Set 0 to recycle without waiting for idle at all. When omitted, recycling
	// waits indefinitely.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxPodLifetimeIdleTimeoutSeconds *int64 `json:"maxPodLifetimeIdleTimeoutSeconds,omitempty"`
}

// Deployment pod-replacement strategies selectable through
// spec.rolloutPolicy.strategy. The field's +kubebuilder:validation:Enum marker
// mirrors these values by hand; edit both together, or the API will reject a
// value the controller supports.
const (
	// RolloutStrategyRecreate replaces every replica before starting any. It is
	// the default for a GPU workload: a replacement pod cannot schedule while an
	// old pod holds its GPU (#192).
	RolloutStrategyRecreate = "Recreate"
	// RolloutStrategyOneAtATime replaces one replica at a time
	// (RollingUpdate, maxSurge 0, maxUnavailable 1), so the remaining replicas
	// keep serving at reduced capacity.
	RolloutStrategyOneAtATime = "OneAtATime"
)

// RolloutPolicySpec defines how deployment updates should be gated on backend idleness.
type RolloutPolicySpec struct {
	// WaitForIdle indicates whether to wait for all backend slots to report idle
	// before applying a Deployment pod-template update. When true, the controller
	// probes each replica and defers the rollout until all replicas are idle or the
	// idleTimeoutSeconds expires. Idle detection is runtime-specific: llama.cpp uses
	// /slots, vLLM/TGI/SGLang scrape Prometheus gauges, dluth probes /idle, and
	// generic runtimes may set AnnotationIdleEndpoint for a custom HTTP probe.
	// Runtimes without idle detection support proceed immediately with
	// ReasonIdleCheckUnsupported.
	// +optional
	WaitForIdle bool `json:"waitForIdle,omitempty"`

	// IdleTimeoutSeconds is the maximum time to wait for slots to become idle before
	// proceeding with the rollout regardless of slot state. Defaults to 300 (5 minutes)
	// when omitted or set to 0.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default:=300
	// +optional
	IdleTimeoutSeconds int `json:"idleTimeoutSeconds,omitempty"`

	// Force bypasses the idle check and proceeds with the rollout immediately.
	// When true, WaitForIdle is ignored. Useful for emergency rollouts or when
	// slots are stuck in a non-idle state.
	// +optional
	Force bool `json:"force,omitempty"`

	// Strategy selects how a template change replaces the serving pods. Recreate
	// is the default: every replica stops before any replacement starts, because
	// a replacement pod cannot schedule while an old pod holds its GPU. OneAtATime
	// rolls one replica at a time (maxSurge 0, maxUnavailable 1), so it never
	// needs a spare GPU and the other replicas keep serving at reduced capacity;
	// at replicas 1 both strategies replace the only pod. Only a GPU service on
	// the device-plugin path honours this field: a non-GPU service already rolls
	// with the Kubernetes default, a DRA service keeps Recreate, a metal service
	// runs no Deployment, and a multiNode group runs none either. A replica whose
	// replacement cannot attach a ReadWriteOnce model cache waits Pending until
	// the old pod releases it, so a shared RWO cache stalls the rollout at
	// reduced capacity; use a ReadWriteMany cache. A replacement pod reports
	// Insufficient nvidia.com/gpu while the outgoing pod drains; that is
	// expected, not the #192 deadlock. Changing only this field needs no drain
	// once the live Deployment carries the operator's template-hash annotation;
	// before that first stamped pass, and while a deferred template change is
	// held, the strategy travels with that held update.
	// +kubebuilder:validation:Enum=Recreate;OneAtATime
	// +optional
	Strategy string `json:"strategy,omitempty"`
}

// DisruptionSpec controls the operator-managed node-disruption annotations on
// inference pods.
type DisruptionSpec struct {
	// ProtectStartup prevents node disruption (e.g., Karpenter consolidation,
	// Cluster Autoscaler scale-down) while the InferenceService is starting up.
	// When true, the operator sets karpenter.sh/do-not-disrupt: "true" on the
	// pod template until the InferenceService reaches the Ready phase, then
	// removes it. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	ProtectStartup *bool `json:"protectStartup,omitempty"`

	// ProtectAlways keeps the disruption-protection annotation on the pod
	// template permanently, regardless of the InferenceService phase. This is
	// equivalent to setting karpenter.sh/do-not-disrupt: "true" via
	// podAnnotations, but managed by the operator. Defaults to false.
	// +optional
	ProtectAlways *bool `json:"protectAlways,omitempty"`
}

// EndpointSpec defines the service endpoint configuration
// +kubebuilder:validation:XValidation:rule="!has(self.externalTrafficPolicy) || (has(self.type) && self.type in ['NodePort','LoadBalancer'])",message="externalTrafficPolicy requires endpoint.type NodePort or LoadBalancer"
// +kubebuilder:validation:XValidation:rule="!has(self.apiKeySecretRef) || !has(self.gateway) || !has(self.gateway.enabled) || !self.gateway.enabled",message="endpoint.apiKeySecretRef cannot be combined with endpoint.gateway.enabled: the gateway does not forward the key, so requests would get 401"
// +kubebuilder:validation:XValidation:rule="!has(self.apiKeySecretRef) || (has(self.apiKeySecretRef.name) && size(self.apiKeySecretRef.name) > 0 && self.apiKeySecretRef.key.matches('^[-._a-zA-Z0-9]+$'))",message="endpoint.apiKeySecretRef needs a non-empty Secret name and a valid Secret key (letters, digits, '-', '_' and '.')"
type EndpointSpec struct {
	// Port is the service port
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Port int32 `json:"port,omitempty"`

	// Path is the HTTP path for the inference endpoint
	// +kubebuilder:default="/v1/chat/completions"
	// +optional
	Path string `json:"path,omitempty"`

	// Type is the Kubernetes service type (ClusterIP, NodePort, LoadBalancer)
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +kubebuilder:default=ClusterIP
	// +optional
	Type string `json:"type,omitempty"`

	// NodePort is the specific NodePort to pin when endpoint.type is NodePort.
	// If set, the Service will use this exact port instead of auto-assigning
	// from the 30000-32767 range. This provides a stable external endpoint
	// across redeployments.
	// +kubebuilder:validation:Minimum=30000
	// +kubebuilder:validation:Maximum=32767
	// +optional
	NodePort *int32 `json:"nodePort,omitempty"`

	// Gateway opts this InferenceService into Envoy AI Gateway exposure. When
	// set and Enabled, the operator generates the Backend / AIServiceBackend /
	// AIGatewayRoute resources that front this service through a pre-installed
	// Envoy AI Gateway. nil (the default) preserves today's behavior (no
	// gateway resources). The Envoy AI Gateway stack and the referenced Gateway
	// are a documented prerequisite; LLMKube does not install or own them.
	// +optional
	Gateway *GatewaySpec `json:"gateway,omitempty"`

	// APIKeySecretRef names a Secret key holding the API key callers must
	// present as "Authorization: Bearer <key>". vLLM reads it as VLLM_API_KEY;
	// Dlúth reads it as DLUTH_API_KEY; SGLang's launcher writes LLMKUBE_API_KEY
	// to a private, memory-backed config file and unsets the variable before
	// starting SGLang. kubectl exec sessions still receive the variable from the
	// container's Secret reference.
	// The key stays out of the pod spec and OS process arguments, but SGLang may still print
	// api_key in its startup log (verified on v0.5.19). Treat pod logs and any
	// downstream log storage as credentials until upstream redacts api_key
	// and admin_api_key. vLLM does not have this command-line/log exposure.
	// All three runtimes leave /health and /metrics open, so probes keep working
	// (Dlúth also leaves /idle open).
	// Supported for runtime vllm, sglang and dluth. A key change takes effect when the
	// pods restart. An --api-key already in extraArgs wins for the runtimes that
	// take the flag; LLMKube then adds nothing. Dlúth takes no command-line key:
	// it reads only DLUTH_API_KEY, so an --api-key in extraArgs would be an
	// unknown-argument error there. Cannot be combined with gateway.enabled: the
	// gateway does not forward the key. Not supported on ModelRouter.
	// +optional
	APIKeySecretRef *corev1.SecretKeySelector `json:"apiKeySecretRef,omitempty"`

	// ExternalTrafficPolicy sets the Service's externalTrafficPolicy. Local
	// preserves the client source IP on a NodePort or LoadBalancer, which an IP
	// allowlist (NetworkPolicy) needs. Unset keeps the Kubernetes default
	// (Cluster). Requires endpoint.type NodePort or LoadBalancer.
	// +kubebuilder:validation:Enum=Cluster;Local
	// +optional
	ExternalTrafficPolicy string `json:"externalTrafficPolicy,omitempty"`
}

// GatewaySpec opts an InferenceService into Envoy AI Gateway exposure.
type GatewaySpec struct {
	// Enabled is the opt-in switch. When false (or when Gateway is nil), the
	// operator generates no gateway resources for this InferenceService.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// GatewayRef identifies the pre-installed Gateway (gateway.networking.k8s.io)
	// the generated AIGatewayRoute attaches to. The Gateway typically lives in a
	// dedicated gateway namespace; cross-namespace attachment requires the
	// Gateway listener's allowedRoutes.namespaces to permit this
	// InferenceService's namespace (a documented prerequisite for the MVP; the
	// operator does not generate ReferenceGrants or touch the listener).
	// +kubebuilder:validation:Required
	GatewayRef GatewayReference `json:"gatewayRef"`

	// ModelName is the OpenAI "model" string clients send, matched by the
	// generated route rule (the x-ai-eg-model header the gateway's ext_proc
	// populates from the request body). Defaults to ModelRef, falling back to
	// the InferenceService name when ModelRef is empty.
	// +optional
	ModelName string `json:"modelName,omitempty"`
}

// GatewayReference references a Gateway (gateway.networking.k8s.io) by name and
// namespace.
type GatewayReference struct {
	// Name is the Gateway's name.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Namespace is the Gateway's namespace. Empty means the InferenceService's
	// own namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// SLOSpec declares a service-level objective rendered as a Pyrra
// ServiceLevelObjective. See docs/observability/slo.md.
// +kubebuilder:validation:XValidation:rule="self.indicator != 'latency' || has(self.latencyThreshold)",message="latencyThreshold is required when indicator is latency"
type SLOSpec struct {
	// Name is the SLO identifier shown in Pyrra and Grafana. Defaults to
	// "<inferenceservice-name>-<indicator>".
	// +optional
	Name string `json:"name,omitempty"`

	// Objective is the target as a percentage string between 50 and
	// 99.999, e.g. "99.5". A string because CRD validation cannot express
	// float64 (controller-tools #245); Pyrra's own target field has the
	// same shape and this value passes through unchanged.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +kubebuilder:validation:XValidation:rule="double(self) >= 50.0 && double(self) <= 99.999",message="objective must be a number between 50 and 99.999"
	Objective string `json:"objective"`

	// Window is the rolling window the objective is measured over.
	// +kubebuilder:validation:Pattern=`^[0-9]+[mhdw]$`
	// +kubebuilder:default="28d"
	// +optional
	Window string `json:"window,omitempty"`

	// Indicator selects the measured signal. "availability" is scrape
	// success of the serving pod (Prometheus `up`); "latency" is the
	// fraction of requests completing under latencyThreshold. Latency is
	// currently supported on the vllm runtime only (llama.cpp exports no
	// request-latency histogram).
	// +kubebuilder:validation:Enum=availability;latency
	// +kubebuilder:default=availability
	// +optional
	Indicator string `json:"indicator,omitempty"`

	// LatencyThreshold is the request-duration bound in seconds (e.g. "2"
	// or "0.5") a request must beat to count as good. Required when
	// indicator is latency. Must match a histogram bucket boundary of the
	// runtime's latency metric (see docs/observability/slo.md).
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	LatencyThreshold string `json:"latencyThreshold,omitempty"`
}

// InferenceResourceRequirements defines resource requirements for inference
type InferenceResourceRequirements struct {
	// GPU count required per pod
	// For multi-GPU inference, each pod gets this many GPUs
	// Note: Multi-GPU sharding config comes from Model CRD
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=8
	// +optional
	GPU int32 `json:"gpu,omitempty"`

	// CPU requests (e.g., "2" or "2000m")
	// +optional
	CPU string `json:"cpu,omitempty"`

	// Memory is the pod's memory RESERVATION (e.g., "4Gi"), translated to
	// requests.memory. It also sets limits.memory unless MemoryLimit is given,
	// so by default request and limit are the same quantity and the container
	// is Guaranteed for memory.
	// +kubebuilder:validation:Pattern=`^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$`
	// +optional
	Memory string `json:"memory,omitempty"`

	// MemoryLimit is the pod's memory CEILING (e.g., "64Gi"), translated to
	// limits.memory. Set it to let a workload burst above its reservation.
	//
	// Without it, limits.memory equals the request, so a workload has to
	// RESERVE its peak in order to be allowed to reach it. A server whose
	// resident set idles low and grows into a large cache would have to reserve
	// the peak permanently, taking that memory from the scheduler for the whole
	// life of the pod even though it is free almost all the time (#1763).
	//
	// Leaving this unset preserves the equal request-and-limit behaviour, so
	// the protection added in #1724 -- an unbounded container crossing
	// MemoryPressure and taking the node NotReady instead of being OOM-killed
	// -- still holds by default. This only widens the ceiling when a value is
	// given, and a limit below the effective request is ignored rather than
	// applied, since the kubelet rejects such a pod outright.
	//
	// Applies to whichever of Memory/HostMemory drives the request.
	// +kubebuilder:validation:Pattern=`^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$`
	// +optional
	MemoryLimit string `json:"memoryLimit,omitempty"`

	// HostMemory specifies the system RAM required for hybrid GPU/CPU offloading (e.g., "64Gi").
	// Used when MoE expert weights or KV cache are offloaded to CPU via moeCPUOffload or noKvOffload.
	// Translated to pod resources.requests.memory, taking precedence over Memory when set.
	// Sets limits.memory too unless MemoryLimit is given.
	// Without this, the K8s scheduler has no visibility into the pod's actual RAM consumption,
	// which can lead to OOM kills after model load.
	// +kubebuilder:validation:Pattern=`^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$`
	// +optional
	HostMemory string `json:"hostMemory,omitempty"`

	// EphemeralStorage is the node local-disk budget for this pod (e.g. "40Gi").
	// Translated to BOTH requests and limits for ephemeral-storage, and, when
	// modelCache.persistence is Ephemeral, to the sizeLimit of the emptyDir the
	// weights download into.
	//
	// Set this whenever weights land on node disk rather than a cache PVC.
	// Without it the scheduler has no visibility into a download that can run to
	// tens of gigabytes and will place further pods on a node that is about to
	// fill, and the kubelet has no per-pod ceiling to enforce: the node crosses
	// its DiskPressure threshold instead, and eviction then proceeds by QoS
	// class, which can remove unrelated workloads before this one. The request
	// makes the download visible to scheduling; the limit keeps an overrun
	// charged to this pod.
	//
	// Size it above the model on disk with room for the partial file during
	// download. Node disk capacity varies by an order of magnitude across
	// distributions and machine types, so there is no default that is safe
	// everywhere and none is applied.
	//
	// The pattern is the Kubernetes quantity format, so a malformed value is
	// rejected at admission.
	// +kubebuilder:validation:Pattern=`^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$`
	// +optional
	EphemeralStorage string `json:"ephemeralStorage,omitempty"`

	// GPUMemory is recorded on the object and has no effect. It sets no pod
	// resource request, does not influence scheduling, and is not validated;
	// nothing in the operator reads it.
	//
	// Superseded by gpuSharing.memoryLimitGiB for shared-GPU quota
	// accounting, or the Model's hardware.gpu.memory to declare a model's
	// footprint. This field is retained for compatibility with existing
	// objects and will be removed in a future API version.
	// +optional
	GPUMemory string `json:"gpuMemory,omitempty"`

	// GPUSharing declares how this InferenceService consumes its GPU:
	// exclusively (whole device, the default), as a hardware partition
	// (e.g. NVIDIA MIG), or co-resident with other workloads on a shared
	// device. Sharing is a serving-time decision, which is why it lives
	// here rather than on the Model: the same Model can run exclusive in
	// production and shared in dev. Unset means exclusive, preserving the
	// behavior of every existing manifest.
	// +optional
	GPUSharing *GPUSharingSpec `json:"gpuSharing,omitempty"`
}

// GPU sharing modes. Vendor-neutral: the operator resolves the mode plus the
// Model's GPU vendor to the concrete mechanism (extended resource name, node
// pool, tolerations), so the same manifest vocabulary covers NVIDIA MIG,
// time-sliced pools, and AMD iGPU co-location.
const (
	// GPUSharingModeExclusive is the default: the pod owns whole device(s).
	GPUSharingModeExclusive = "exclusive"
	// GPUSharingModeShared co-locates the pod with other workloads on a
	// shared device (e.g. an NVIDIA time-sliced pool or an AMD APU iGPU).
	GPUSharingModeShared = "shared"
	// GPUSharingModePartitioned requests a hardware partition of a device
	// (e.g. an NVIDIA MIG slice named by Profile).
	GPUSharingModePartitioned = "partitioned"
)

// GPUSharingSpec selects a GPU sharing tier for an InferenceService.
//
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'partitioned' || (has(self.profile) && self.profile.size() > 0)",message="profile is required when mode is partitioned"
// +kubebuilder:validation:XValidation:rule="!has(self.profile) || self.profile.size() == 0 || (has(self.mode) && self.mode == 'partitioned')",message="profile is only valid when mode is partitioned"
// +kubebuilder:validation:XValidation:rule="!has(self.memoryLimitGiB) || (has(self.mode) && self.mode == 'shared')",message="memoryLimitGiB is only valid when mode is shared"
type GPUSharingSpec struct {
	// Mode selects the sharing tier. Defaults to exclusive.
	// +kubebuilder:validation:Enum=exclusive;shared;partitioned
	// +kubebuilder:default=exclusive
	// +optional
	Mode string `json:"mode,omitempty"`

	// Profile names the hardware partition to request. Required when
	// mode is partitioned, forbidden otherwise. The string is
	// vendor-specific; for NVIDIA MIG it is the profile name as exposed
	// by the device plugin, e.g. "1g.24gb" or "3g.90gb", and resolves to
	// the extended resource nvidia.com/mig-<profile>.
	// +optional
	Profile string `json:"profile,omitempty"`

	// MemoryLimitGiB declares this service's device-memory footprint in
	// shared mode, in GiB. It drives quota accounting: a shared workload
	// counts this many GiB against a GPUQuota vramBytes cap.
	//
	// It is NOT enforced at runtime. Nothing caps the process's actual VRAM
	// use, so a workload that exceeds this figure will do so, and on a
	// time-sliced device it can exhaust the VRAM its co-tenants need.
	// Shared mode is co-scheduling for workloads that already trust each
	// other, not an isolation boundary; for a hard boundary between tenants
	// use mode partitioned (NVIDIA MIG), where the partition is enforced in
	// hardware. Only valid for mode shared.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MemoryLimitGiB *int32 `json:"memoryLimitGiB,omitempty"`
}

// AutoscalingSpec configures Horizontal Pod Autoscaler for the inference service.
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || self.minReplicas != 0 || self.maxReplicas == 1",message="scale-to-zero (minReplicas 0) requires maxReplicas 1 in this release"
// +kubebuilder:validation:XValidation:rule="!has(self.idleTimeout) || (has(self.minReplicas) && self.minReplicas == 0)",message="idleTimeout is only valid when minReplicas is 0"
// +kubebuilder:validation:XValidation:rule="!has(self.wakeTimeout) || (has(self.minReplicas) && self.minReplicas == 0)",message="wakeTimeout is only valid when minReplicas is 0"
type AutoscalingSpec struct {
	// MinReplicas is the lower limit for the number of replicas.
	// 0 reserves scale-to-zero: LLMKube scales the workload to zero after
	// idleTimeout of continuous idleness and ModelRouter holds a request while
	// it wakes. Requires maxReplicas 1, creates no HPA, and is not supported
	// with multiNode.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=1
	// +optional
	MinReplicas *int32 `json:"minReplicas,omitempty"`

	// MaxReplicas is the upper limit for the number of replicas.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	MaxReplicas int32 `json:"maxReplicas"`

	// IdleTimeout is how long a scale-to-zero service must be continuously
	// idle before LLMKube scales its workload to zero. Only valid when
	// minReplicas is 0. Defaults to 300s when unset; consumed by the
	// scale-to-zero controller change.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="idleTimeout must be a positive duration"
	// +optional
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`

	// WakeTimeout is how long a request through ModelRouter may be held while
	// a scale-to-zero service wakes. Only valid when minReplicas is 0.
	// Defaults to 300s when unset; consumed by the scale-to-zero controller
	// and router change.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="wakeTimeout must be a positive duration"
	// +optional
	WakeTimeout *metav1.Duration `json:"wakeTimeout,omitempty"`

	// Metrics defines the scaling metrics and target values.
	// If empty, defaults to llamacpp:requests_processing with target average value of 2.
	// Ignored when minReplicas is 0, where no HPA is created.
	// +optional
	Metrics []MetricSpec `json:"metrics,omitempty"`
}

// SleepModeSpec configures engine sleep mode for an InferenceService.
type SleepModeSpec struct {
	// Enabled turns on engine sleep mode. Defaults to false.
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Level is the vLLM sleep level: 1 offloads model weights to CPU RAM and
	// discards the KV cache; 2 discards both. vLLM defaults to 1 when unset.
	// SGLang has no sleep levels and requires this unset.
	// +kubebuilder:validation:Enum=1;2
	// +optional
	Level *int32 `json:"level,omitempty"`

	// IdleTimeout is how long the service must be continuously idle before it
	// is put to sleep. Defaults to 300s when unset; consumed by the
	// controller sleep lifecycle change.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="idleTimeout must be a positive duration"
	// +optional
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`
}

// MetricSpec defines a single metric for HPA scaling.
type MetricSpec struct {
	// Type is the metric source type.
	// +kubebuilder:validation:Enum=Pods;Resource
	Type string `json:"type"`

	// Name is the metric name (e.g., llamacpp:requests_processing).
	Name string `json:"name"`

	// TargetAverageValue is the target per-pod average for Pods-type metrics.
	// +optional
	TargetAverageValue *string `json:"targetAverageValue,omitempty"`

	// TargetAverageUtilization is the target utilization percentage for Resource-type metrics.
	// +optional
	TargetAverageUtilization *int32 `json:"targetAverageUtilization,omitempty"`
}

// ProbeOverrides allows custom probe configuration per-runtime.
// When set, the specified probes replace the auto-generated defaults.
type ProbeOverrides struct {
	// Startup overrides the startup probe.
	// +optional
	Startup *corev1.Probe `json:"startup,omitempty"`

	// Liveness overrides the liveness probe.
	// +optional
	Liveness *corev1.Probe `json:"liveness,omitempty"`

	// Readiness overrides the readiness probe.
	// +optional
	Readiness *corev1.Probe `json:"readiness,omitempty"`
}

// PersonaPlexConfig holds configuration for the PersonaPlex (Moshi) speech-to-speech runtime.
type PersonaPlexConfig struct {
	// Quantize4Bit enables NF4 4-bit quantization for reduced VRAM usage (~9.6 GB vs ~14 GB).
	// Requires the bitsandbytes package in the container image.
	// +optional
	Quantize4Bit *bool `json:"quantize4Bit,omitempty"`

	// CPUOffload enables model weight offloading to system RAM when GPU VRAM is insufficient.
	// Requires the accelerate package in the container image.
	// +optional
	CPUOffload *bool `json:"cpuOffload,omitempty"`

	// HFTokenSecretRef references a Secret containing the HuggingFace token for model download.
	// The Secret key must be "HF_TOKEN".
	// +optional
	HFTokenSecretRef *corev1.SecretKeySelector `json:"hfTokenSecretRef,omitempty"`
}

// VLLMConfig holds configuration for the vLLM inference server.
type VLLMConfig struct {
	// TensorParallelSize sets the number of GPUs for tensor parallelism.
	// +optional
	TensorParallelSize *int32 `json:"tensorParallelSize,omitempty"`

	// PipelineParallelSize is the number of pipeline stages (vLLM
	// --pipeline-parallel-size). Together with tensorParallelSize it defines the
	// world size; for a multiNode service tensorParallelSize x
	// pipelineParallelSize must equal members x resources.gpu.
	// +optional
	// +kubebuilder:validation:Minimum=1
	PipelineParallelSize *int32 `json:"pipelineParallelSize,omitempty"`

	// MaxModelLen sets the maximum model context length.
	// +optional
	MaxModelLen *int32 `json:"maxModelLen,omitempty"`

	// Quantization method.
	// awq, gptq, squeezellm are classic 4-bit formats. fp8 targets 8-bit FP
	// checkpoints (Qwen FP8, Llama FP8, etc.). compressed-tensors is the
	// neuralmagic/vLLM cross-format loader used by Unsloth and other recent
	// releases.
	//
	// The two FP4 formats both require Blackwell-class hardware (sm_100 for
	// datacenter B200/GB200, sm_120 for consumer RTX 50-series):
	//   - nvfp4 is NVIDIA's own 4-bit format. Ready-made checkpoints are
	//     published under nvidia/*-NVFP4 on Hugging Face; local conversion
	//     uses NVIDIA/Model-Optimizer (PyPI nvidia-modelopt), which was
	//     renamed from NVIDIA/TensorRT-Model-Optimizer.
	//   - mxfp4 is the OCP standard 4-bit format, with broader vLLM support.
	//
	// Both are hardware-supported on sm_100 and sm_120; kernel coverage is the
	// practical limit and it is thinner on consumer sm_120. On Blackwell, use
	// a vLLM image >= v0.25.0: v0.22.0 through v0.24.0 carry a regression that
	// collapses NVFP4 output throughput (vllm-project/vllm#42988, fixed by
	// #45739). The chart's pinned default is safe; see
	// docs/operations/b200-validation-matrix.md.
	// +kubebuilder:validation:Enum=awq;gptq;squeezellm;fp8;nvfp4;mxfp4;compressed-tensors
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// Dtype sets the model data type (auto, float16, bfloat16).
	// +kubebuilder:validation:Enum=auto;float16;bfloat16
	// +optional
	Dtype string `json:"dtype,omitempty"`

	// KVCacheDtype selects the KV cache element type. fp8, fp8_e4m3 and
	// fp8_e5m2 cut KV cache memory roughly in half versus auto (which follows
	// dtype), which is what unlocks 128K+ context on consumer VRAM for agentic
	// workloads. fp8 is vLLM's platform-resolved alias, passed through
	// unrewritten: it is fp8_e4m3 on CUDA and ROCm, fp8_inc on Gaudi. float16
	// pins a 16-bit cache. bfloat16 is the opt-out for models whose cache
	// defaults to fp8 (DeepSeek-V3.2), and vLLM documents it as an invalid
	// option for models that do not default to fp8.
	// Maps to vLLM --kv-cache-dtype flag.
	// For cache types not in the enum (fp8_ds_mla, nvfp4, the turboquant_* and
	// *_per_token_head families), use KVCacheCustomDtype instead.
	// +kubebuilder:validation:Enum=auto;fp8_e5m2;fp8_e4m3;fp8;float16;bfloat16
	// +kubebuilder:default=auto
	// +optional
	KVCacheDtype *string `json:"kvCacheDtype,omitempty"`

	// KVCacheCustomDtype sets a custom vLLM KV cache element type that is not
	// in the standard enum. Covers build- or hardware-specific formats
	// (fp8_ds_mla from v0.20+) and values added by a vLLM image newer than
	// the operator's default. Maps to vLLM --kv-cache-dtype. The runtime image
	// must understand the value or vLLM will fail to start; LLMKube does not
	// validate the string. Mirrors the llama.cpp-side CacheTypeCustomK/V
	// escape hatch.
	// Takes precedence over KVCacheDtype when both are set.
	// +optional
	KVCacheCustomDtype string `json:"kvCacheCustomDtype,omitempty"`

	// EnablePrefixCaching turns on vLLM's automatic prefix caching for repeated prompts.
	// Significantly reduces time-to-first-token for conversational and agentic workloads
	// where requests share a common system prompt.
	// Only emitted when explicitly set to true — when nil or false, vLLM's own
	// default is used (do not emit the flag).
	// Maps to vLLM --enable-prefix-caching flag.
	// +optional
	EnablePrefixCaching *bool `json:"enablePrefixCaching,omitempty"`

	// EnableChunkedPrefill interleaves long prefills with decode steps so a
	// large paste (e.g. a 32K-token file) does not starve concurrent decode
	// streams. Only emitted when explicitly set to true.
	// Maps to vLLM --enable-chunked-prefill flag.
	// +optional
	EnableChunkedPrefill *bool `json:"enableChunkedPrefill,omitempty"`

	// MaxNumBatchedTokens sets the maximum number of tokens batched together
	// per step. This is the main throughput knob: too low means prefill-bound,
	// too high risks OOM on long context. No default — only emitted when set.
	// Maps to vLLM --max-num-batched-tokens flag.
	// +kubebuilder:validation:Minimum=512
	// +optional
	MaxNumBatchedTokens *int32 `json:"maxNumBatchedTokens,omitempty"`

	// AttentionBackend selects the attention implementation used by vLLM.
	// FLASHINFER is typically fastest on recent NVIDIA GPUs (especially Blackwell);
	// FLASH_ATTN is a solid default; XFORMERS and torch_sdpa are portability
	// fallbacks. Requires a vLLM version that supports the chosen backend.
	// Both uppercase (vLLM's native form) and lowercase spellings are accepted
	// for backwards compatibility with earlier LLMKube releases.
	// Maps to vLLM --attention-backend flag.
	// +kubebuilder:validation:Enum=FLASH_ATTN;FLASHINFER;XFORMERS;flashinfer;flash_attn;xformers;torch_sdpa
	// +optional
	AttentionBackend string `json:"attentionBackend,omitempty"`

	// Speculative enables speculative decoding, rendered as one
	// --speculative-config JSON document (method, model, num_speculative_tokens).
	// On single-stream agentic workloads this can be 30-60% faster than plain
	// tensor-parallel execution. A draft Model is mounted and passed by path
	// for the methods that need one; methods whose drafter lives in the target
	// checkpoint (mtp, dspark) need only the method and a token count. Keys
	// outside the three typed fields (draft_sample_method,
	// rejection_sample_method, prompt_lookup_max, ...) go in spec.extraArgs as
	// --speculative-config, which wins over this block.
	// +optional
	Speculative *SpeculativeConfig `json:"speculative,omitempty"`

	// EnableExpertParallel distributes MoE experts across tensor-parallel ranks
	// instead of replicating them. Only meaningful for MoE models.
	// Maps to vLLM --enable-expert-parallel flag.
	// +optional
	EnableExpertParallel *bool `json:"enableExpertParallel,omitempty"`

	// ToolCallParser selects the tool-call parser, e.g. glm47, hermes. Maps to
	// vLLM --tool-call-parser, always together with --enable-auto-tool-choice:
	// vLLM ignores a parser unless auto tool choice is on, so a request with
	// tool_choice: auto fails with "requires --enable-auto-tool-choice and
	// --tool-call-parser". Not an enum because vLLM registers a parser per
	// model family, every release (see vllm/tool_parsers/__init__.py in the
	// image you run), so the value must exist in that registry or vLLM refuses
	// to start with "invalid tool call parser". A parser already set in
	// spec.extraArgs wins, and the pairing's two flags are each skipped
	// independently when already in spec.extraArgs.
	// +optional
	ToolCallParser string `json:"toolCallParser,omitempty"`

	// ReasoningParser selects the reasoning-content parser, e.g. glm45, glm47,
	// deepseek_v4. Maps to vLLM --reasoning-parser, which vLLM validates
	// against its registry (vllm/reasoning/__init__.py in the image you run):
	// the value must be there or the server refuses to start with "invalid
	// reasoning parser". Not an enum for the same reason as ToolCallParser.
	// Emitted alone; vLLM has no paired flag. A parser already set in
	// spec.extraArgs wins.
	// +optional
	ReasoningParser string `json:"reasoningParser,omitempty"`

	// HFTokenSecretRef references a Secret containing the HuggingFace token.
	// +optional
	HFTokenSecretRef *corev1.SecretKeySelector `json:"hfTokenSecretRef,omitempty"`

	// CPUOffloadGB passes --cpu-offload-gb to vLLM. Per-rank, so 4 on TP=2
	// means 4 GB of CPU RAM per GPU. Throughput hit is 2-5x on the offloaded
	// path when it works.
	//
	// RELIABILITY NOTE: --cpu-offload-gb is reported silently ineffective in
	// some configurations on current vLLM (vllm-project/vllm#48468, open):
	// accepted but no weights offloaded, so VRAM-tight models OOM instead of
	// spilling to host RAM. It is verified working in others, including the
	// cpu-offload sample's configuration on both its pinned image and the
	// operator default. Setting it surfaces a CPUOffloadUnverified advisory
	// on the VLLMSpecValid condition and as an Event; confirm offload took
	// effect in the server logs (Offloader/offloaded-parameters lines, or a
	// Model-loading size below the full footprint) before relying on it. For
	// MoE VRAM relief on llama.cpp use spec.moeCPUOffload.
	// +kubebuilder:validation:Minimum=0
	// +optional
	CPUOffloadGB *int32 `json:"cpuOffloadGB,omitempty"`

	// GPUMemoryUtilization controls how much GPU memory each stage can use.
	// When set, passes --gpu-memory-utilization to vLLM. Range from 0.1 - 0.99
	// and default unset (vLLM uses 0.90).
	// +kubebuilder:validation:Minimum=0.1
	// +kubebuilder:validation:Maximum=0.99
	// +optional
	GPUMemoryUtilization *float64 `json:"gpuMemoryUtilization,omitempty"`

	// StallDetection opts into a liveness probe that detects a silently
	// stalled vLLM engine: requests stay "running" while generation stops,
	// yet /health keeps returning 200, so every probe LLMKube configures
	// looks healthy and the router keeps sending traffic to a wedged pod
	// (observed on vLLM v0.31.0; upstream vllm-project/vllm#58422).
	//
	// The probe execs a small Python check against the local /metrics
	// endpoint: while vllm:num_requests_running > 0 and neither
	// vllm:generation_tokens_total nor vllm:prompt_tokens_total has
	// changed and vllm:kv_cache_usage_perc has not moved for the window,
	// the probe fails and kubelet restarts the container. A restart
	// clears the wedge (only deleting the pod recovered it in the
	// field). Idle engines (running == 0) never fail the probe.
	//
	// Measured on vLLM v0.31.0 (B200, chunked prefill, 16384 batched
	// tokens): a ~200K-token prefill kept both token counters flat for
	// its whole 13.7s while vllm:kv_cache_usage_perc climbed steadily,
	// so the kv gauge is the mid-prefill heartbeat and a long prefill is
	// not a stall. A counter that decreases resets the window (the
	// metrics registry restarted). The kv gauge is optional; without it
	// the judgment falls back to the token counters alone.
	//
	// The check replaces the /health liveness probe only; startup and
	// readiness stay on /health. spec.probeOverrides.liveness still wins
	// when set. In-cluster only: metal-agent services run no Kubernetes
	// probes, and the field is inert unless spec.runtime is "vllm".
	// The probe execs python3 and keeps its state under /tmp, so it needs
	// an image with python3 on PATH and a writable /tmp (not a read-only
	// root filesystem). Default off; the /health liveness is unchanged
	// when not enabled.
	// +optional
	StallDetection *VLLMStallDetection `json:"stallDetection,omitempty"`

	// EnableLora turns on vLLM LoRA adapter support: emits --enable-lora and
	// sets VLLM_ALLOW_RUNTIME_LORA_UPDATING=True so the LoRAAdapter controller
	// can load and unload adapters dynamically. Only emitted when true;
	// --enable-lora or --no-enable-lora in spec.extraArgs wins.
	// +optional
	EnableLora *bool `json:"enableLora,omitempty"`

	// MaxLoras sets the maximum number of LoRA adapters in one batch. Maps to
	// vLLM --max-loras and is emitted when set unless spec.extraArgs already
	// carries the flag.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxLoras *int32 `json:"maxLoras,omitempty"`

	// MaxLoraRank sets the maximum LoRA rank vLLM accepts. Maps to vLLM
	// --max-lora-rank; the allowed values match vLLM v0.32.0's
	// LoRAConfig.max_lora_rank choices.
	// +kubebuilder:validation:Enum=1;8;16;32;64;128;256;320;512
	// +optional
	MaxLoraRank *int32 `json:"maxLoraRank,omitempty"`
}

// VLLMStallDetection configures the stall-detecting exec liveness probe.
type VLLMStallDetection struct {
	// Enabled turns on the stall-detecting exec liveness probe. When nil
	// or false, the liveness probe is the standard /health HTTP check.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// WindowSeconds is how long the token counters and
	// vllm:kv_cache_usage_perc must stay flat while
	// vllm:num_requests_running > 0 before the engine is declared
	// stalled. Defaults to 120 when unset. The kv-cache heartbeat keeps
	// long prefills safe, so the margin guards against restarting pods
	// over ordinary scheduler hiccups between probes. Restart latency is
	// roughly window + liveness period x failure threshold (about 165s at
	// the defaults).
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	// +optional
	WindowSeconds *int32 `json:"windowSeconds,omitempty"`
}

// SpeculativeConfig configures speculative decoding for vLLM. The operator
// renders the fields below as one --speculative-config JSON document, the only
// speculative-decoding argument vLLM accepts.
// +kubebuilder:validation:XValidation:rule="!has(self.enabled) || !self.enabled || (has(self.model) && self.model.size() > 0) || (has(self.method) && self.method.size() > 0)",message="speculative decoding needs a method (e.g. draft_model, mtp, dspark, ngram) or a draft Model in model: vLLM rejects num_speculative_tokens without one"
type SpeculativeConfig struct {
	// Enabled toggles speculative decoding on. When false or nil, no
	// speculative flags are emitted regardless of other fields.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Method is the vLLM speculative method, rendered as the
	// --speculative-config "method" key. Values current vLLM registers
	// include draft_model, mtp, eagle, eagle3, medusa, dflash, dspark,
	// ngram and suffix. Not an enum: vLLM adds and retires methods per
	// release, so the set this operator would freeze is neither the one your
	// image has nor the one it will have; the value must exist in the image
	// you run or vLLM refuses to start. Optional: with a draft Model and no
	// method, vLLM infers draft_model.
	// +optional
	Method string `json:"method,omitempty"`

	// Model references the Model CR (in the same namespace as the
	// InferenceService) holding the draft weights. The operator stages and
	// mounts it exactly like the target model, and vLLM receives its
	// in-container path as the --speculative-config "model" key, never the
	// CR name. The draft must declare a directory format (safetensors, and
	// specs files): Model.spec.format defaults to gguf, and a single-file
	// draft is staged as one file rather than the model tree vLLM loads.
	// Required for the methods that load separate weights (draft_model,
	// eagle, eagle3); omit it for methods whose drafter ships in the target
	// checkpoint (mtp, dspark) or needs none (ngram, suffix).
	// +optional
	Model string `json:"model,omitempty"`

	// NumSpeculativeTokens is the number of draft tokens proposed per step,
	// rendered as the --speculative-config "num_speculative_tokens" key.
	// With a separate draft model the typical sweet spot is 3-5; higher values
	// increase wasted work when the draft disagrees with the target model. For
	// mtp, set it to the number of MTP layers the checkpoint ships, usually 1:
	// a larger value runs the same MTP layer again for each extra token, and
	// vLLM warns that acceptance may drop. Always emitted: 4 when unset, the
	// same value the CRD defaults the field to, because vLLM requires one
	// whenever a speculative model is provided.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +kubebuilder:default=4
	// +optional
	NumSpeculativeTokens *int32 `json:"numSpeculativeTokens,omitempty"`
}

// TensorFoldConfig holds configuration for TensorFold's native CUDA engine.
type TensorFoldConfig struct {
	// UnifiedMemory says the GPU shares host memory (DGX Spark, GB10). There
	// the pod's memory limit does not bound CUDA allocations, so the operator
	// caps the engine itself: TENSORFOLD_CUDA_MEMORY_LIMIT_GB is set to the
	// pod's memory limit less a tenth of it (at least 4 GiB), in whole GiB.
	// Leave it unset on a discrete GPU, where the pod's memory is host RAM and
	// says nothing about the card. A TENSORFOLD_CUDA_MEMORY_LIMIT_GB entry in
	// spec.env wins over the derived value.
	// +optional
	UnifiedMemory bool `json:"unifiedMemory,omitempty"`

	// DropPageCacheBeforeBoot syncs and drops the node's page cache after the
	// pod has staged its weights and right before the engine starts. On a GPU
	// that shares host memory, staged weights stay in the page cache, which
	// CUDA's free memory does not count, so the engine can refuse a start on a
	// node with plenty available but little free. It adds one privileged init
	// container (the namespace's Pod Security level must allow privileged
	// pods), and the drop is node-wide, as with
	// spec.multiNode.memory.dropPageCacheBeforeBoot.
	// +optional
	DropPageCacheBeforeBoot bool `json:"dropPageCacheBeforeBoot,omitempty"`
}

// DluthConfig holds configuration for Dlúth's AOT-kernel CUDA engine
// (github.com/defilantech/dluth), which serves an OpenAI-compatible HTTP API
// from one staged model directory. Every field is optional: an unset field
// lands on Dlúth's own default, and a flag already present in spec.extraArgs
// wins over the operator-rendered one.
type DluthConfig struct {
	// CacheMB is the host-memory budget in MiB for prefix snapshots, mapped to
	// Dlúth's --cache-mb. 0 disables the cache; unset leaves Dlúth's default.
	// +kubebuilder:validation:Minimum=0
	// +optional
	CacheMB *int32 `json:"cacheMB,omitempty"`

	// Queue is the maximum number of requests that may wait before a further
	// request is refused with a 503, mapped to Dlúth's --queue. It must be at
	// least 1; unset leaves Dlúth's default.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Queue *int32 `json:"queue,omitempty"`

	// Effort is the default reasoning effort applied when a request omits
	// reasoning_effort, mapped to Dlúth's --effort. "off" and "none" both mean
	// no thinking; the rest are Dlúth's own scale.
	// +kubebuilder:validation:Enum=off;none;minimal;low;medium;high;xhigh;max
	// +optional
	Effort string `json:"effort,omitempty"`

	// ThinkingBudget caps the tokens one reply may spend thinking, mapped to
	// Dlúth's --thinking-budget. 0 leaves Dlúth's own default.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ThinkingBudget *int32 `json:"thinkingBudget,omitempty"`

	// Comm selects the multi-node collective transport, mapped to Dlúth's
	// --comm. "auto" prefers RoCE v2 RDMA and falls back to TCP, "rdma"
	// requires it, "tcp" uses pure-Rust TCP collectives over the rendezvous
	// address. Only meaningful with spec.multiNode; unset leaves Dlúth's
	// default (auto).
	// +kubebuilder:validation:Enum=auto;rdma;tcp
	// +optional
	Comm string `json:"comm,omitempty"`

	// RdmaTrafficClass sets the RoCE v2 IP traffic class (DSCP) as Dlúth's
	// DLUTH_RDMA_TC environment variable, for example 106. It must fit Dlúth's
	// u8 bound (0-255); unset leaves Dlúth's default (106). Only read when the
	// group communicates over RDMA (--comm auto or rdma), and emitted only on
	// spec.multiNode members: a single-node service has no group to mark, so
	// the field is inert there.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=255
	// +optional
	RdmaTrafficClass *int32 `json:"rdmaTrafficClass,omitempty"`

	// DropPageCacheBeforeBoot syncs and drops the node's page cache after the
	// pod has staged its weights and right before the engine starts. On a GPU
	// that shares host memory (GB10), staged weights stay in the page cache,
	// which the engine's memory estimate does not count, so the start can be
	// refused on a node with plenty available but little free. It adds one
	// privileged init container (the namespace's Pod Security level must allow
	// privileged pods), and the drop is node-wide, as with
	// spec.multiNode.memory.dropPageCacheBeforeBoot.
	// On a spec.multiNode service the group's spec.multiNode.memory block is
	// the recommended owner of the drop: when both ask for it, only the
	// group's memory-prep container is added to each member pod. When this
	// field is the only dropper asked on a multi-node service, its container
	// runs before the group's sysctl container.
	// +optional
	DropPageCacheBeforeBoot bool `json:"dropPageCacheBeforeBoot,omitempty"`
}

// RadianceConfig configures Radiance (codeberg.org/StillDeadcode/radiance), which
// reads one YAML file and takes no other command-line options.
type RadianceConfig struct {
	// Config is Radiance YAML (server, cards, memory, scheduler, defaults,
	// groups, models, ...), merged over the file LLMKube generates: mappings
	// merge key by key, any other value replaces the generated one.
	// LLMKube owns server.port (the container port), server.host
	// (spec.bindAddress) and the model of every entry it serves
	// (spec.modelRef and each additionalModels name); setting them here is
	// rejected. server.api-key is rejected too: keep the key in a Secret,
	// expose it through spec.env, and name that variable in
	// server.api-key-env. YAML anchors, aliases and merge keys (<<) are
	// expanded before the merge. The pod restarts when this changes:
	// Radiance does not reload its config.
	// +kubebuilder:validation:MaxLength=65536
	// +optional
	Config string `json:"config,omitempty"`

	// ModelFile picks which file of spec.modelRef's Model is served, for a
	// Model that stages several (spec.files): a name as staged, such as
	// "qwen3.8-27b-iq5r-v4.rad". Empty serves the Model's primary file.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	ModelFile string `json:"modelFile,omitempty"`

	// AdditionalModels are further Models this Radiance process serves
	// beside spec.modelRef. Each Model's file is staged and mounted
	// read-only, and LLMKube writes its path into the models: entry called
	// Name. Radiance loads a model when a request names it.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AdditionalModels []RadianceModel `json:"additionalModels,omitempty"`
}

// RadianceModel is one extra model a Radiance process serves.
type RadianceModel struct {
	// Name is the model id requests use: the key under models: in the
	// rendered file. No ':': Radiance reserves it for base:adapter ids and
	// refuses such a name at startup.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._/-]*$`
	Name string `json:"name"`

	// ModelRef names a Model in this namespace. Several entries may name the
	// same Model to serve different files of it.
	// +kubebuilder:validation:MinLength=1
	ModelRef string `json:"modelRef"`

	// File picks which file of the Model is served, for a Model that stages
	// several (spec.files): a name as staged. Empty serves the Model's
	// primary file.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	File string `json:"file,omitempty"`
}

// TGIConfig holds configuration for the HuggingFace Text Generation Inference server.
type TGIConfig struct {
	// Quantize sets the quantization method (bitsandbytes, gptq, awq, eetq).
	// +kubebuilder:validation:Enum=bitsandbytes;gptq;awq;eetq
	// +optional
	Quantize string `json:"quantize,omitempty"`

	// MaxInputLength sets the maximum input token length.
	// +optional
	MaxInputLength *int32 `json:"maxInputLength,omitempty"`

	// MaxTotalTokens sets the maximum total tokens (input + output).
	// +optional
	MaxTotalTokens *int32 `json:"maxTotalTokens,omitempty"`

	// Dtype sets the model data type (float16, bfloat16).
	// +kubebuilder:validation:Enum=float16;bfloat16
	// +optional
	Dtype string `json:"dtype,omitempty"`

	// HFTokenSecretRef references a Secret containing the HuggingFace token.
	// +optional
	HFTokenSecretRef *corev1.SecretKeySelector `json:"hfTokenSecretRef,omitempty"`
}

// InferenceServiceStatus defines the observed state of InferenceService.
type InferenceServiceStatus struct {
	// Acceleration reports the offload result the serving engine (llama.cpp)
	// produced at load time: which device actually served the model and how
	// many of its layers were offloaded onto it. This makes a silent CPU
	// fallback visible in the API: a service that requested an accelerator but
	// ended up with zero offloaded layers is otherwise indistinguishable from
	// a healthy GPU service in status. Optional and additive: an absent value
	// means the offload result is unknown (e.g. CPU-only serving or a runtime
	// that does not report it).
	// +optional
	// +kubebuilder:validation:Optional
	Acceleration *AccelerationStatus `json:"acceleration,omitempty"`

	// Phase represents the current lifecycle phase of the InferenceService.
	// Possible values: Pending, Creating, Progressing, Ready, WaitingForGPU,
	// Stopped, Suspended, Failed. Stopped is the terminal state when
	// spec.replicas=0 has caused the agent to tear down the workload; tooling
	// polling for readiness should treat Stopped the same as Pending (the
	// user intentionally took the service offline; this is not an error).
	// Suspended is the equivalent state when spec.suspend=true has scaled the
	// workload to zero while spec.replicas is preserved for restoration.
	// +kubebuilder:validation:Enum=Pending;Creating;Progressing;Ready;WaitingForGPU;Stopped;Suspended;Failed
	// +optional
	Phase string `json:"phase,omitempty"`

	// Mode is the resolved serving mode (chat, embedding, or rerank): spec.mode
	// when set, otherwise inferred from the runtime flags and endpoint path.
	// +optional
	Mode string `json:"mode,omitempty"`

	// Replicas tracks the number of ready vs desired pods
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// DesiredReplicas is the desired number of replicas
	// +optional
	DesiredReplicas int32 `json:"desiredReplicas,omitempty"`

	// Replicas is the current number of running inference pods
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// Selector is the label selector for the pods this service owns. It backs
	// the /scale subresource's selectorpath; an HPA or KEDA target rejects an
	// empty selector.
	// +optional
	Selector string `json:"selector,omitempty"`

	// Endpoint is the service URL where inference requests can be sent
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// ModelReady indicates if the referenced Model is in Ready state
	// +optional
	ModelReady bool `json:"modelReady,omitempty"`

	// LastUpdated is the timestamp of the last status update
	// +optional
	LastUpdated *metav1.Time `json:"lastUpdated,omitempty"`

	// SchedulingStatus indicates why pods cannot be scheduled (e.g., "InsufficientGPU")
	// +optional
	SchedulingStatus string `json:"schedulingStatus,omitempty"`

	// SchedulingMessage provides details about scheduling issues
	// +optional
	SchedulingMessage string `json:"schedulingMessage,omitempty"`

	// QueuePosition indicates position among pending InferenceServices cluster-wide (0 = not queued)
	// +optional
	QueuePosition int32 `json:"queuePosition,omitempty"`

	// WaitingFor describes the resource constraint (e.g., "nvidia.com/gpu: 1")
	// +optional
	WaitingFor string `json:"waitingFor,omitempty"`

	// EffectivePriority shows the resolved priority value from the applied PriorityClass
	// +optional
	EffectivePriority int32 `json:"effectivePriority,omitempty"`

	// Gateway reports the result of Envoy AI Gateway exposure for this
	// InferenceService. Populated only when spec.endpoint.gateway is enabled.
	// nil means no gateway exposure was requested (or the gateway integration
	// is disabled because the aigw CRDs are not installed; that case is also
	// surfaced via the GatewayReady condition).
	// +optional
	Gateway *GatewayStatus `json:"gateway,omitempty"`

	// MultiNode is the observed state of a multi-node serving group.
	// +optional
	MultiNode *MultiNodeStatus `json:"multiNode,omitempty"`

	// conditions represent the current state of the InferenceService resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include:
	// - "Available": the resource is fully functional
	// - "Progressing": the resource is being created or updated
	// - "Degraded": the resource failed to reach or maintain its desired state
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GatewayStatus reports the observed state of Envoy AI Gateway exposure. It is
// shared by InferenceService gateway exposure (slice 1) and ModelRouter
// dataPlane: Gateway mode (slice 2a). The InferenceService path leaves Endpoint
// empty (a single route, no router-level endpoint string); the ModelRouter path
// populates Endpoint with the resolved gateway address and leaves ModelName
// empty (a ModelRouter fronts many model names, one per rule).
type GatewayStatus struct {
	// RouteReady indicates the AIGatewayRoute (and its backing Backend +
	// AIServiceBackend) were reconciled successfully against the gateway.
	// +optional
	RouteReady bool `json:"routeReady,omitempty"`

	// ModelName is the resolved model-name match value clients send as the
	// OpenAI "model" string to reach this InferenceService through the gateway.
	// Set by the InferenceService path; empty for ModelRouter (which fronts
	// many model names).
	// +optional
	ModelName string `json:"modelName,omitempty"`

	// Endpoint is the gateway address clients send OpenAI requests to. Set by
	// the ModelRouter dataPlane: Gateway path (resolved from the referenced
	// Gateway); empty for the InferenceService path.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// AuthEnabled indicates a SecurityPolicy enforcing JWT authentication was
	// compiled for this route (ModelRouter policy.auth.jwt). Set by the
	// ModelRouter dataPlane: Gateway path; false when no auth is configured.
	// +optional
	AuthEnabled bool `json:"authEnabled,omitempty"`
}

// AgentGatewayStatus reports the observed state of dataPlane: AgentGateway
// exposure for a ModelRouter. It mirrors GatewayStatus for the agentgateway
// data plane: whether the InferencePool / HTTPRoute / model-extraction
// AgentgatewayPolicy reconciled
// against the referenced agentgateway Gateway.
type AgentGatewayStatus struct {
	// PoolReady indicates the generated InferencePool(s) reconciled against the
	// referenced agentgateway Gateway.
	// +optional
	PoolReady bool `json:"poolReady,omitempty"`

	// Endpoint is the agentgateway address clients send OpenAI requests to,
	// resolved from the referenced Gateway. Empty until the pool is ready.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
}

// AccelerationStatus reports the offload result the serving engine produced
// at load time. llama.cpp logs the device it assigned and how many layers it
// offloaded onto that device; the operator reads that at readiness and stamps
// it here so a silent CPU fallback (Ready while every layer runs on CPU) is
// visible in the API. It is additive and optional: an absent block means the
// offload result is unknown (CPU-only serving or a runtime that does not
// report it).
type AccelerationStatus struct {
	// Device is the device that served the model, as the engine reported it,
	// e.g. "Vulkan0 (AMD Radeon 8060S)" or "CPU". Empty when the offload
	// result is unknown.
	// +optional
	Device string `json:"device,omitempty"`

	// LayersOffloaded is how many of the model's layers the engine offloaded
	// onto an accelerator. 0 means every layer ran on CPU, which is a silent
	// fallback when an accelerator was requested.
	// +optional
	LayersOffloaded *int32 `json:"layersOffloaded,omitempty"`

	// LayersTotal is the model's total layer count. Compared against
	// LayersOffloaded to express the offload as a fraction (e.g. 63/63).
	// +optional
	LayersTotal *int32 `json:"layersTotal,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:shortName=isvc
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.modelRef`
// +kubebuilder:printcolumn:name="Replicas",type=string,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.schedulingStatus`,priority=1
// +kubebuilder:printcolumn:name="Queue",type=integer,JSONPath=`.status.queuePosition`,priority=1
// +kubebuilder:printcolumn:name="Priority",type=string,JSONPath=`.spec.priority`,priority=1
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// InferenceService is the Schema for the inferenceservices API
type InferenceService struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of InferenceService
	// +required
	Spec InferenceServiceSpec `json:"spec"`

	// status defines the observed state of InferenceService
	// +optional
	Status InferenceServiceStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// InferenceServiceList contains a list of InferenceService
type InferenceServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InferenceService `json:"items"`
}

// SGLangConfig holds configuration for the SGLang inference server.
type SGLangConfig struct {
	// Sharding
	// TensorParallelSize sets the number of GPUs for tensor parallelism.
	// Maps to SGLang --tp flag.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TensorParallelSize *int32 `json:"tensorParallelSize,omitempty"`

	// ExpertParallelSize sets the number of GPUs for expert parallelism (MoE models).
	// Maps to SGLang --ep flag. Not auto-derived; set explicitly.
	// +kubebuilder:validation:Minimum=1
	// +optional
	ExpertParallelSize *int32 `json:"expertParallelSize,omitempty"`

	// DataParallelSize sets the number of data-parallel replicas (SGLang-side controller).
	// Maps to SGLang --dp flag. Not auto-derived; set explicitly.
	//
	// NOTE: at present this only sets the in-process SGLang `--dp` flag.
	// Multi-replica rendezvous (SGLang's --dist-init-addr + a stable
	// network identity per pod, e.g. headless service + StatefulSet) is
	// not yet wired into the InferenceService controller and is tracked
	// at https://github.com/defilantech/LLMKube/issues/1102. Setting
	// this on an InferenceService with replicas > 1 will leave each
	// replica starting as its own DP-1 group; operators wanting true
	// DP coordination should hold off on this flag until #1102 lands.
	// +kubebuilder:validation:Minimum=1
	// +optional
	DataParallelSize *int32 `json:"dataParallelSize,omitempty"`

	// Memory & context
	// ContextLength sets the maximum model context length.
	// Maps to SGLang --context-length flag.
	// +kubebuilder:validation:Minimum=128
	// +optional
	ContextLength *int32 `json:"contextLength,omitempty"`

	// MemFractionStatic sets the fraction of GPU memory used for static state
	// (model weights + KV cache). Range 0.1-0.99. Requires GPU.
	// Maps to SGLang --mem-fraction-static flag.
	// +kubebuilder:validation:Minimum=0.1
	// +kubebuilder:validation:Maximum=0.99
	// +optional
	MemFractionStatic *float64 `json:"memFractionStatic,omitempty"`

	// Batching
	// ChunkedPrefillSize sets the chunk size for chunked prefill (tokens).
	// Maps to SGLang --chunked-prefill-size flag.
	// +kubebuilder:validation:Minimum=512
	// +optional
	ChunkedPrefillSize *int32 `json:"chunkedPrefillSize,omitempty"`

	// MaxRunningRequests caps concurrent in-flight requests. Maps to SGLang
	// --max-running-requests flag. Spec.parallelSlots on the llama.cpp runtime
	// is the analog; SGLang uses its own name.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxRunningRequests *int32 `json:"maxRunningRequests,omitempty"`

	// Quantization & KV cache
	// Quantization sets the quantization method. SGLang accepts fp8/awq/gptq/modelopt.
	// Maps to SGLang --quantization flag.
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// KVCacheDtype selects the KV cache element type. auto follows dtype.
	// fp8_e5m2 / fp8_e4m3 cut KV memory roughly in half. Custom values not
	// in the enum (e.g., TurboQuant) go in KVCacheCustomDtype.
	// Maps to SGLang --kv-cache-dtype flag.
	// +kubebuilder:validation:Enum=auto;fp8_e5m2;fp8_e4m3
	// +kubebuilder:default=auto
	// +optional
	KVCacheDtype *string `json:"kvCacheDtype,omitempty"`

	// KVCacheCustomDtype sets a custom SGLang KV cache type not in the standard
	// enum. Maps to SGLang --kv-cache-dtype flag. Takes precedence over
	// KVCacheDtype when both are set. LLMKube does not validate the string.
	// +optional
	KVCacheCustomDtype string `json:"kvCacheCustomDtype,omitempty"`

	// Attention
	// AttentionBackend selects the attention implementation. Unset lets SGLang
	// choose per model and GPU: fa3 on Hopper, trtllm_mha (MHA) or flashinfer
	// (MLA) on Blackwell, flashinfer or triton elsewhere. Some models override
	// that: Qwen3.5-family hybrid models on Blackwell get triton while the
	// prefix cache runs without the mamba extra buffer, which is slow on long
	// prompts; flashinfer is the typed fix (see the SGLang on Blackwell guide).
	// The values are the --attention-backend choices SGLang accepted through
	// v0.5.19. flash_attn is not one (SGLang exits with an invalid-choice
	// error); it stays accepted so existing objects remain valid, and the
	// SGLangSpecValid condition reports it. SGLang v0.5.20 removed cutlass_mla
	// and dual_chunk_flash_attn, and v1.0.0 removed tokenspeed_mla: the default
	// image rejects them, they stay accepted for existing objects, and the same
	// condition reports them. Maps to SGLang --attention-backend flag.
	// +kubebuilder:validation:Enum=triton;torch_native;flex_attention;dsa;dsv4;cutlass_mla;fa3;fa4;flashinfer;flashmla;trtllm_mla;cutedsl_mla;tokenspeed_mla;trtllm_mha;dual_chunk_flash_attn;aiter;wave;intel_amx;ascend;intel_xpu;flash_attn
	// +optional
	AttentionBackend string `json:"attentionBackend,omitempty"`

	// EnablePrefixCaching controls RadixAttention automatic prefix caching,
	// the headline feature for agentic workloads with shared system-prompt +
	// tool-definition + repo-context prefixes. SGLang enables it by default, so
	// true and unset render no flag; false maps to SGLang --disable-radix-cache.
	// +optional
	EnablePrefixCaching *bool `json:"enablePrefixCaching,omitempty"`

	// Agentic glue
	// ToolCallParser selects the tool-call extraction format. For agentic
	// tool-loop workloads. Maps to SGLang --tool-call-parser flag.
	//
	// qwen covers Qwen2.5 and Qwen3 models; glm covers GLM-4.5/4.7 MoE models.
	// SGLang v1.0.0 removed the deprecated qwen25 and glm45 aliases; LLMKube
	// keeps them in the enum so existing objects stay valid and translates them
	// to qwen and glm when rendering --tool-call-parser (both canonical names
	// also work on v0.5.15.post1 and v0.5.22). qwen3 and functionary are kept
	// for objects written against earlier LLMKube releases: no SGLang release
	// checked registers either, so the server exits at startup with an
	// invalid-choice error, and SGLangSpecValid reports them with reason
	// ToolCallParserUnsupported. For Qwen3-Coder and Qwen3.5 or newer, pass
	// --tool-call-parser qwen3_coder via spec.extraArgs.
	// +kubebuilder:validation:Enum=llama3;qwen;qwen3;qwen25;hermes;functionary;mistral;glm;glm45;glm47
	// +optional
	ToolCallParser string `json:"toolCallParser,omitempty"`

	// ReasoningParser selects the reasoning-content extraction format. For
	// thinking models (qwen3, deepseek-r1). Maps to SGLang --reasoning-parser.
	//
	// GLM stops at glm45: SGLang has no glm47 reasoning detector, and
	// --reasoning-parser rejects a value outside its choices at startup. The
	// enum lists the values LLMKube supports, not every key in SGLang's
	// detector map; an unsupported value goes in spec.extraArgs, and the field
	// must then be cleared because SGLang does not suppress a typed parser the
	// way the vLLM fields do.
	// +kubebuilder:validation:Enum=qwen3;deepseek-r1;glm45
	// +optional
	ReasoningParser string `json:"reasoningParser,omitempty"`

	// ChatTemplate overrides the model's bundled chat template. Maps to
	// SGLang --chat-template flag.
	// +optional
	ChatTemplate string `json:"chatTemplate,omitempty"`

	// Speculative configures speculative decoding (EAGLE / EAGLE3 / Medusa).
	// +optional
	Speculative *SGLangSpeculativeConfig `json:"speculative,omitempty"`

	// LoRA (basic)
	// LoraModules is the legacy form of --lora-paths entries. Each
	// element is either `name=path` shorthand or a JSON object
	// {"name":"x","path":"/p"}. New callers should prefer the typed
	// LoraAdapters field; the controller merges both, with
	// LoraAdapters winning on name collision. Deprecated: use
	// LoraAdapters instead.
	// +optional
	LoraModules []string `json:"loraModules,omitempty"`

	// MaxLoraRank sets the maximum LoRA rank accepted at load time. Maps to
	// SGLang --max-lora-rank flag.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxLoraRank *int32 `json:"maxLoraRank,omitempty"`

	// LoraTargetModules lists the modules LoRA adapters may target (e.g.,
	// "q_proj", "k_proj"). Maps to SGLang --lora-target-modules flag.
	// +optional
	LoraTargetModules []string `json:"loraTargetModules,omitempty"`

	// LoraAdapters is a typed replacement for LoraModules. Each adapter has
	// a stable Name (SGLang-side handle) and Path (file mount). When both
	// LoraAdapters and LoraModules are set, LoraAdapters wins on name
	// collision. Maps to SGLang --lora-paths flag (singular `lora_paths`,
	// not vLLM's --lora-modules — see
	// https://github.com/sgl-project/sglang/blob/v0.5.15/python/sglang/srt/server_args.py).
	// +optional
	LoraAdapters []SGLangLoRAAdapter `json:"loraAdapters,omitempty"`

	// LogLevel sets the SGLang server log level. SGLang accepts
	// "debug"/"info"/"warning"/"error". Maps to SGLang --log-level flag.
	// +kubebuilder:validation:Enum=debug;info;warning;error
	// +optional
	LogLevel string `json:"logLevel,omitempty"`

	// TrustRemoteCode allows loading remote code from the HuggingFace Hub
	// model repo. Mirrors the flag on other runtimes. Maps to SGLang
	// --trust-remote-code flag. Omit to leave SGLang's default.
	// +optional
	TrustRemoteCode *bool `json:"trustRemoteCode,omitempty"`

	// SkipTokenizerInit skips tokenizer initialization at startup. Useful
	// for prefill-only disaggregation deployments. Maps to SGLang
	// --skip-tokenizer-init flag. Omit to leave SGLang's default.
	// +optional
	SkipTokenizerInit *bool `json:"skipTokenizerInit,omitempty"`

	// HFTokenSecretRef references a Secret containing the HuggingFace token.
	// Injected as HF_TOKEN env var.
	// +optional
	HFTokenSecretRef *corev1.SecretKeySelector `json:"hfTokenSecretRef,omitempty"`

	// StallDetection opts the service into a liveness probe that detects a
	// silently wedged SGLang engine: work in flight while it stops making
	// progress, which /health does not see. The probe execs a small check
	// against the local /metrics endpoint and fails once the engine is busy
	// (sglang:num_running_reqs > 0 or sglang:kv_used_tokens > 0) with
	// sglang:realtime_tokens_total, the prompt and generation counters, and
	// sglang:kv_used_tokens all flat for windowSeconds.
	//
	// SGLang's signals differ from vLLM's (measured on SGLang v0.5.15): a
	// request being prefilled is not counted in num_running_reqs, and the
	// prompt and generation counters only advance when a request finishes.
	// kv_used_tokens marks the engine busy through prefill and decode, and
	// realtime_tokens_total advances on every prefill chunk and decode step,
	// so a wedge mid-prefill is caught and a long prefill is not mistaken
	// for one. Prefill chunks arrive further apart as context grows, so the
	// window must exceed the slowest single chunk on the hardware.
	//
	// The check replaces the /health liveness probe only; startup and
	// readiness stay on /health_generate. spec.probeOverrides.liveness still
	// wins when set. The field is inert unless spec.runtime is "sglang". The
	// probe execs python3 and keeps its state under /tmp, so it needs an
	// image with python3 on PATH and a writable /tmp. Default off.
	// +optional
	StallDetection *SGLangStallDetection `json:"stallDetection,omitempty"`
}

// SGLangStallDetection configures the SGLang stall-detecting exec liveness
// probe.
type SGLangStallDetection struct {
	// Enabled turns on the stall-detecting exec liveness probe. When nil
	// or false, the liveness probe is the standard /health HTTP check.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// WindowSeconds is how long every progress signal must stay flat while
	// the engine is busy before it is declared stalled. Defaults to 120
	// when unset. Restart latency is roughly window + liveness period x
	// failure threshold (about 165s at the defaults).
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	// +optional
	WindowSeconds *int32 `json:"windowSeconds,omitempty"`
}

// LlamaCppLoRAAdapter names a LoRA adapter llama.cpp loads at startup. Path is
// passed to llama.cpp as --lora, or as --lora-scaled when Scale is set.
type LlamaCppLoRAAdapter struct {
	// Path is the adapter file path inside the llama.cpp container.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Path string `json:"path"`

	// Scale is the adapter scale factor. When unset the adapter is loaded
	// with llama.cpp's default scale (1) via --lora.
	// +optional
	Scale *float64 `json:"scale,omitempty"`
}

// SGLangLoRAAdapter names a single LoRA adapter for SGLang's --lora-paths
// flag (NOT vLLM's --lora-modules — see
// https://github.com/sgl-project/sglang/blob/v0.5.15/python/sglang/srt/server_args.py).
// Name is the SGLang-side adapter handle; Path is the file mount where
// adapter weights live (typically backed by a PVC created via
// LoRAAdapter resources). Prefer this typed shape over the legacy
// LoraModules []string; both are merged with the typed form winning on name
// collision.
type SGLangLoRAAdapter struct {
	// Name is the SGLang-side adapter handle used in inference requests.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`

	// Path is the path on disk inside the SGLang container where the
	// adapter weights are mounted.
	// +kubebuilder:validation:MinLength=1
	// +required
	Path string `json:"path"`
}

// SGLangSpeculativeConfig configures speculative decoding for SGLang.
type SGLangSpeculativeConfig struct {
	// Enabled toggles speculative decoding on. When false or nil, no flags
	// are emitted regardless of other fields.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Algorithm selects the speculative algorithm (EAGLE, EAGLE3, Medusa).
	// Maps to SGLang --speculative-algorithm flag.
	// +kubebuilder:validation:Enum=EAGLE;EAGLE3;Medusa
	// +optional
	Algorithm string `json:"algorithm,omitempty"`

	// DraftModelPath is the path to the draft model weights (for EAGLE).
	// Maps to SGLang --speculative-draft-model-path flag. Required when Enabled.
	// +optional
	DraftModelPath string `json:"draftModelPath,omitempty"`

	// NumSteps is the number of draft steps per forward pass.
	// Maps to SGLang --speculative-num-steps flag.
	// +kubebuilder:validation:Minimum=1
	// +optional
	NumSteps *int32 `json:"numSteps,omitempty"`

	// EagleTopK is the top-k sampling for EAGLE draft tokens.
	// Maps to SGLang --speculative-eagle-topk flag.
	// +kubebuilder:validation:Minimum=1
	// +optional
	EagleTopK *int32 `json:"eagleTopK,omitempty"`

	// NumDraftTokens is the number of draft tokens proposed per step.
	// Maps to SGLang --speculative-num-draft-tokens flag.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=4
	// +optional
	NumDraftTokens *int32 `json:"numDraftTokens,omitempty"`

	// AcceptThresholdSingle sets the acceptance threshold for non-matched
	// tokens in single-sequence decoding (a draft token is accepted when
	// its probability exceeds p * accept_threshold_single). Valid only
	// when Enabled is true; surface a status condition when set otherwise.
	// Maps to SGLang --speculative-accept-threshold-single flag.
	// +kubebuilder:validation:Minimum=0.0
	// +kubebuilder:validation:Maximum=1.0
	// +optional
	AcceptThresholdSingle *float64 `json:"acceptThresholdSingle,omitempty"`

	// AcceptThresholdAcc sets the acceptance threshold for the bonus token
	// in accepted-token-sequence verification (an accepted draft token's
	// probability must exceed p * accept_threshold_acc). Valid only when
	// Enabled is true; surface a status condition when set otherwise.
	// Maps to SGLang --speculative-accept-threshold-acc flag.
	// +kubebuilder:validation:Minimum=0.0
	// +kubebuilder:validation:Maximum=1.0
	// +optional
	AcceptThresholdAcc *float64 `json:"acceptThresholdAcc,omitempty"`
}

// NetworkIsolationMode selects the NetworkPolicy posture reconciled for an
// InferenceService.
// +kubebuilder:validation:Enum=Strict;IngressOnly;Disabled
type NetworkIsolationMode string

const (
	// NetworkIsolationStrict reconciles a default-deny Ingress and Egress
	// NetworkPolicy. Ingress is permitted only from configured gateways, the
	// controller-manager, same-namespace ModelRouter router-proxy pods,
	// metrics scrapers, and (when allowed) spec.networkIsolation.additionalIngress.
	// Egress is permitted only to cluster DNS (UDP/TCP 53 and 5353), plus
	// spec.networkIsolation.additionalEgress when allowed (and, for Metal
	// relay pods, the Metal agent's EndpointSlice IP and port).
	NetworkIsolationStrict NetworkIsolationMode = "Strict"

	// NetworkIsolationIngressOnly reconciles a default-deny Ingress
	// NetworkPolicy using the same allowlist as Strict while leaving Egress
	// unrestricted. Intended as a migration step for services whose pods still
	// download model weights directly instead of using Model prefetch.
	NetworkIsolationIngressOnly NetworkIsolationMode = "IngressOnly"

	// NetworkIsolationDisabled removes any controller-owned isolation
	// NetworkPolicy for this InferenceService unless prevented by the
	// operator's minimum-mode floor.
	NetworkIsolationDisabled NetworkIsolationMode = "Disabled"

	// ConditionNetworkIsolated is reported on InferenceService.status.conditions
	// to surface whether strict network isolation is reconciled for this
	// service.
	ConditionNetworkIsolated = "NetworkIsolated"

	// Reasons for ConditionNetworkIsolated.
	ReasonNetworkIsolationEnforced         = "Enforced"
	ReasonNetworkIsolationIngressOnly      = "IngressOnly"
	ReasonNetworkIsolationDisabled         = "Disabled"
	ReasonNetworkIsolationHostNetwork      = "HostNetworkUnsupported"
	ReasonNetworkIsolationMetalLegacy      = "MetalLegacyUnsupported"
	ReasonNetworkIsolationNameTaken        = "PolicyNameTaken"
	ReasonNetworkIsolationPrefetchRequired = "PrefetchRequired"
)

// NetworkIsolationSpec configures per-InferenceService NetworkPolicy isolation.
type NetworkIsolationSpec struct {
	// Mode overrides the operator's default network isolation mode, subject to
	// the operator's minimum-mode floor.
	// +optional
	Mode NetworkIsolationMode `json:"mode,omitempty"`

	// AdditionalIngress appends extra allowed ingress peers on the serving
	// port. Ignored when the operator disables per-service overrides
	// (--network-isolation-allow-service-overrides=false) or when the resolved
	// mode is Disabled.
	// +optional
	AdditionalIngress []networkingv1.NetworkPolicyPeer `json:"additionalIngress,omitempty"`

	// AdditionalEgress appends extra egress rules in Strict mode (for example
	// telemetry collectors or internal tool endpoints). Ignored when the
	// operator disables per-service overrides or when the resolved mode is not
	// Strict.
	// +optional
	AdditionalEgress []networkingv1.NetworkPolicyEgressRule `json:"additionalEgress,omitempty"`
}

func init() {
	SchemeBuilder.Register(&InferenceService{}, &InferenceServiceList{})
}

// RolloutPolicyEnabled returns true when the InferenceService has a RolloutPolicy
// configured with waitForIdle=true. This indicates the controller should check
// backend idleness before applying deployment updates.
func (in *InferenceService) RolloutPolicyEnabled() bool {
	return in.Spec.RolloutPolicy != nil && in.Spec.RolloutPolicy.WaitForIdle
}

// ShouldDeferRollout returns true when the rollout should be deferred pending
// idle slot checks. Returns false if RolloutPolicy is not configured, force=true,
// or waitForIdle=false.
func (in *InferenceService) ShouldDeferRollout() bool {
	if in.Spec.RolloutPolicy == nil || !in.Spec.RolloutPolicy.WaitForIdle {
		return false
	}
	return !in.Spec.RolloutPolicy.Force
}
