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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelAttestation locates a Model's Socair attestation.
type ModelAttestation struct {
	// ConfigMapKeyRef selects the key, in a ConfigMap in the Model's
	// namespace, that holds the attestation's DSSE envelope (the
	// attestation.dsse.json that `socair sign` writes).
	// +kubebuilder:validation:Required
	ConfigMapKeyRef corev1.ConfigMapKeySelector `json:"configMapKeyRef"`

	// AllowCodeFiles lets spec.filesFrom: Attestation stage files the
	// attestation gives the role "code" (Python a loader would import, as
	// trust_remote_code does). Unset, an attested set that holds one is
	// refused and the files are named, and so is a file the attestation gives
	// no role. It has no effect on a Model that lists spec.files itself.
	// +optional
	AllowCodeFiles bool `json:"allowCodeFiles,omitempty"`
}

// FilesFromAttestation is the spec.filesFrom value that stages exactly the
// files the Model's Socair attestation lists.
const FilesFromAttestation = "Attestation"

// SHA256Digest is a hex-encoded SHA256 digest (64 characters, either case).
// +kubebuilder:validation:Pattern=`^[a-fA-F0-9]{64}$`
type SHA256Digest string

// CacheDestPath is a cache-relative destination for a staged Model file:
// a relative path inside the model's cache directory whose every
// "/"-separated segment is non-empty, does not begin with ".", and
// contains no whitespace, at most 512 characters. Refusing segments that
// begin with "." (".a/b", "sub/.hidden") is deliberate: cache-inspection
// tooling enumerates with ls -1, which hides dotfiles, so a dotfile
// destination would be invisible to cache maintenance.
// validateDestinationPath re-checks the same per-segment rules
// fail-closed at resolution time.
// +kubebuilder:validation:Pattern=`^[^./\s][^/\s]*(/[^./\s][^/\s]*)*$`
// +kubebuilder:validation:MaxLength=512
type CacheDestPath string

// ModelSpec defines the desired state of Model
// +kubebuilder:validation:XValidation:rule="has(self.source) || (has(self.files) && self.files.size() > 0 && self.files.all(f, f.matches('^(https?|s3)://')) && !has(self.mmproj))",message="source is required unless every files entry is an absolute http(s) or s3 URL and mmproj is unset"
// +kubebuilder:validation:XValidation:rule="!((has(self.sha256) && self.sha256.size() > 0) && ((has(self.files) && self.files.size() > 0) || (has(self.mmproj) && self.mmproj.size() > 0) || (has(self.source) && self.source.startsWith('oci://'))))",message="sha256 verifies a single artifact: it cannot be combined with files or mmproj, or with a pre-staged oci:// source (use fileSha256 for multi-file staging)"
// +kubebuilder:validation:XValidation:rule="!has(self.fileSha256) || self.fileSha256.size() == 0 || (has(self.files) && self.files.size() > 0)",message="fileSha256 requires spec.files: it names the expected digest of each staged artifact"
// +kubebuilder:validation:XValidation:rule="!(has(self.fileSha256) && self.fileSha256.size() > 0 && (has(self.source) && self.source.startsWith('oci://')))",message="fileSha256 cannot verify a pre-staged oci:// artifact, which is already pinned by its image digest"
// +kubebuilder:validation:XValidation:rule="!has(self.fileSha256) || self.fileSha256.size() == 0 || !has(self.files) || self.files.all(f, f.matches('^(https?|s3)://') || (!f.contains('*') && !f.contains('?') && !f.contains('[')))",message="fileSha256 needs concrete file paths: a glob cannot be keyed to an unknown expanded name"
// +kubebuilder:validation:XValidation:rule="!has(self.fileSha256) || self.fileSha256.size() == 0 || self.fileSha256.all(k, (has(self.files) && self.files.exists(f, f == k)) || (has(self.mmproj) && self.mmproj == k))",message="every fileSha256 key must name a spec.files entry or spec.mmproj"
// +kubebuilder:validation:XValidation:rule="!has(self.fileSha256) || self.fileSha256.size() == 0 || self.fileSha256.all(k, !k.matches('[[:space:]]'))",message="fileSha256 keys must not contain whitespace"
// +kubebuilder:validation:XValidation:rule="!has(self.fileDestinations) || self.fileDestinations.size() == 0 || (has(self.files) && self.files.size() > 0)",message="fileDestinations requires spec.files: it names where each staged artifact lands in the model's cache directory"
// +kubebuilder:validation:XValidation:rule="!(has(self.fileDestinations) && self.fileDestinations.size() > 0 && (has(self.source) && self.source.startsWith('oci://')))",message="fileDestinations cannot name destinations for a pre-staged oci:// artifact: the artifact carries its own fixed layout"
// +kubebuilder:validation:XValidation:rule="!has(self.fileDestinations) || self.fileDestinations.size() == 0 || !has(self.files) || self.files.all(f, f.matches('^(https?|s3)://') || (!f.contains('*') && !f.contains('?') && !f.contains('[')))",message="fileDestinations needs concrete file paths: a glob cannot be keyed to an unknown expanded name"
// +kubebuilder:validation:XValidation:rule="!has(self.fileDestinations) || self.fileDestinations.size() == 0 || self.fileDestinations.all(k, (has(self.files) && self.files.exists(f, f == k)) || (has(self.mmproj) && self.mmproj == k))",message="every fileDestinations key must name a spec.files entry or spec.mmproj"
// +kubebuilder:validation:XValidation:rule="!has(self.fileDestinations) || self.fileDestinations.size() == 0 || self.fileDestinations.all(k, !k.matches('[[:space:]]'))",message="fileDestinations keys must not contain whitespace"
// +kubebuilder:validation:XValidation:rule="!has(self.prefetchOCI) || !has(self.fileDestinations) || self.fileDestinations.size() == 0",message="prefetchOCI cannot be combined with fileDestinations: the published artifact layout is not stageable yet"
// +kubebuilder:validation:XValidation:rule="!has(self.downloadMaxInFlightSize) || (has(self.downloadConcurrency) && self.downloadConcurrency > 1)",message="downloadMaxInFlightSize caps what the downloadConcurrency workers hold at once: it requires downloadConcurrency above 1"
// +kubebuilder:validation:XValidation:rule="!has(self.downloadConcurrency) || (((has(self.files) && self.files.size() > 0) || has(self.filesFrom)) && (!has(self.source) || (!self.source.startsWith('pvc://') && !self.source.startsWith('oci://'))))",message="downloadConcurrency sets how many spec.files the downloader stages at once: it requires spec.files, and a pvc:// or oci:// source is not downloaded"
// +kubebuilder:validation:XValidation:rule="!(has(self.prefetch) && self.prefetch && has(self.modelCache) && has(self.modelCache.persistence) && self.modelCache.persistence == 'Ephemeral')",message="prefetch cannot be combined with modelCache.persistence Ephemeral: there is no cache volume to stage into"
// +kubebuilder:validation:XValidation:rule="!has(self.prefetchOCI) || !has(self.modelCache)",message="prefetchOCI cannot be combined with modelCache; configure service caches on InferenceService"
// +kubebuilder:validation:XValidation:rule="!has(self.filesFrom) || has(self.attestation)",message="filesFrom: Attestation requires spec.attestation: it names the signed file list to stage"
// +kubebuilder:validation:XValidation:rule="!has(self.filesFrom) || ((!has(self.files) || self.files.size() == 0) && (!has(self.fileSha256) || self.fileSha256.size() == 0) && (!has(self.fileDestinations) || self.fileDestinations.size() == 0) && (!has(self.sha256) || self.sha256.size() == 0))",message="filesFrom: Attestation takes the files and their digests from the attestation: it cannot be combined with files, fileSha256, fileDestinations or sha256"
// +kubebuilder:validation:XValidation:rule="!has(self.filesFrom) || !has(self.hardware) || !has(self.hardware.accelerator) || self.hardware.accelerator != 'metal'",message="filesFrom: Attestation requires in-cluster staging: the metal-agent does not stage a file set"
// +kubebuilder:validation:XValidation:rule="!has(self.modelCache) || !has(self.modelCache.runtimeCache) || !has(self.modelCache.runtimeCache.storage)",message="modelCache.runtimeCache.storage is supported on the InferenceService only; set it on each service"
type ModelSpec struct {
	// Source defines where to obtain the model. It may be omitted when every
	// files entry is an absolute http(s) or s3 object URL.
	// For GGUF models: URL or path to a .gguf file.
	// For MLX models: local directory path containing the model (config.json, weights).
	// Supported schemes: http://, https://, file://, pvc://, hf://, s3://, oci://, or absolute paths.
	// Examples:
	//   - https://huggingface.co/org/repo/resolve/main/model.gguf
	//   - file:///mnt/models/model.gguf
	//   - /mnt/models/model.gguf (air-gapped deployments)
	//   - pvc://my-models-pvc/path/to/model.gguf (pre-staged on a PersistentVolumeClaim)
	//   - s3://my-bucket/models/llama-3.1-8b-q4_k_m.gguf (S3-compatible object store)
	//   - oci://registry.example.com/models/llama-3.1-8b@sha256:... (mounted by a
	//     Kubernetes ImageVolume; requires Kubernetes >= 1.36 and containerd >= 2.1.0
	//     or CRI-O >= 1.31 on the serving node; pin by digest)
	//   - /mnt/models/Llama-3.2-3B-Instruct-4bit (MLX model directory)
	//   - hailo://qwen2.5-instruct:1.5b (a HEF in Hailo's GenAI model zoo, pulled and served
	//     by hailo-ollama through the host agent's ollama runtime; experimental,
	//     needs hardware.accelerator: metal)
	//
	// Source may also name a repository or bucket PREFIX rather than a single
	// object. In that case spec.files selects which artifacts to stage from it,
	// and files[0] is the primary file handed to the runtime. This is how a
	// sharded GGUF, an mmproj, or draft weights are expressed. Example:
	//
	//   source: s3://models/org/Repo-GGUF
	//   files:
	//     - Model-00001-of-00002.gguf
	//     - Model-00002-of-00002.gguf
	//
	// file:// caveat for hybrid topologies: the controller pod must be
	// able to read the path. In Mac kind / k3s / GKE deployments where
	// the metal-agent runs on the host and the controller runs inside a
	// container, /Users/... and other host paths are invisible to the
	// controller and will fail to fetch. The controller marks the Model
	// Failed and backs off to a 5-minute requeue rather than retrying
	// tightly (#405). Workaround: pre-stage on a pvc://, or use the
	// equivalent https://huggingface.co/.../<filename>.gguf URL which
	// the runtime/init container resolves at deploy time.
	// +optional
	// +kubebuilder:validation:Pattern=`^(https?|file|pvc|hf|s3|oci|hailo)://.*|^/[^\s]+$|^[a-zA-Z0-9][\w\-\.\/]+$`
	Source string `json:"source,omitempty"`

	// SHA256 is the expected SHA256 hash of the model file for integrity
	// verification. When set, a single-file artifact verifies its bytes against
	// this hash: a downloaded artifact before it becomes the cache, and a
	// pre-staged pvc:// artifact at pod start. Setting it together with Files or
	// Mmproj, or on a pre-staged oci:// source, is rejected at admission; use
	// spec.fileSha256 to pin the files of a multi-file staging set (#1965,
	// #1978, #1979).
	// +kubebuilder:validation:Pattern=`^[a-fA-F0-9]{64}$`
	// +optional
	SHA256 string `json:"sha256,omitempty"`

	// Attestation references a Socair attestation for this Model's artifact:
	// a DSSE-signed in-toto statement. For a single-file Model its subject
	// digest must equal spec.sha256. For a multi-file Model (spec.files), it
	// must be a Socair model-directory attestation whose canonical manifest
	// digest matches the signed subject, every staged file in spec.files (and
	// spec.mmproj) must be a concrete repo-relative path pinned in
	// spec.fileSha256, and every pinned digest must match the attested file.
	// When the operator runs with --model-attestation=enforce, a Model without
	// an attestation that a trusted key signed and the policy admits never
	// becomes Ready, so no InferenceService serves it. With
	// --model-attestation=warn the result is reported on the
	// AttestationVerified condition without blocking.
	// +optional
	Attestation *ModelAttestation `json:"attestation,omitempty"`

	// SourceSecretRef names a Secret (in the Model's namespace) whose keys are
	// wired as env into the model-downloader init container.
	//
	// s3:// sources read S3-compatible credentials and endpoint from
	// AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_REGION and AWS_ENDPOINT_URL
	// (path-style, e.g. https://minio.internal:9000 or
	// https://s3.us-east-1.amazonaws.com).
	//
	// hf:// and huggingface.co sources read HF_TOKEN, which is sent as a bearer
	// credential so gated and private repositories can be downloaded. The token
	// is attached only for huggingface.co and is dropped if a redirect leaves
	// that host, so it never reaches a CDN or any other origin. Omit the key,
	// or the whole Secret, for public repositories.
	//
	// One Secret may carry both sets of keys; each is used only by the source
	// scheme it belongs to.
	//
	// On the Metal path the metal-agent reads the Secret only when it carries
	// the label inference.llmkube.dev/model-source-credentials=true, and never
	// reads the relay token Secret (llmkube-metal-relay); any other Secret
	// refuses the start with SourceSecretNotAllowed.
	// +optional
	SourceSecretRef *corev1.LocalObjectReference `json:"sourceSecretRef,omitempty"`

	// RefreshPolicy controls whether a cached model file is re-fetched when the
	// upstream source changes.
	//
	// - "IfNotPresent" (default): download only if the cached file is missing.
	//   Upstream changes are still detected and surfaced via the SourceDrifted
	//   condition, but the cached file is never re-fetched on its own. This
	//   preserves the historical behavior so an operator upgrade triggers no
	//   surprise re-pulls.
	// - "OnChange": re-download when the upstream bytes differ from what was
	//   cached (HTTP ETag/Content-Length for remote sources, file size/mtime for
	//   local sources). The re-download overwrites the file in the existing cache
	//   directory; the cache key is unchanged.
	// +kubebuilder:validation:Enum=IfNotPresent;OnChange
	// +kubebuilder:default=IfNotPresent
	// +optional
	RefreshPolicy string `json:"refreshPolicy,omitempty"`

	// ReclaimPolicy says what happens to this Model's cached files when the
	// Model is deleted, like a PersistentVolume's reclaim policy.
	//
	// - "Retain" (default): the files stay in the cache. Remove them with
	//   `llmkube cache clear`.
	// - "Delete": the controller holds the Model with a finalizer and removes
	//   its cache directory from each cache claim that can hold it (the claim
	//   spec.modelCache.claimName names, the claims in status.prefetch, else
	//   the shared cache), with a short Job per claim. The directory is kept
	//   while an InferenceService in the namespace still references this
	//   Model, while a pod of this Model still mounts the claim, or while
	//   another Model has the same cache key: two Models with the same source
	//   share one directory. A Model that is itself being deleted with
	//   Delete does not count, so two such Models do not wait on each other.
	//   The controller then waits, and
	//   after the operator's --model-reclaim-timeout it lets the Model go and
	//   records a Warning event naming what was left behind.
	//
	// For a local source (file:// or an absolute path) the controller also
	// removes the copy it keeps on its own cache volume, unless another
	// Model, in any namespace, has the same source and is not itself being
	// deleted with Delete.
	//
	// Delete removes nothing for a Model with no cache directory of its own:
	// a metal or hailo:// Model, a pvc:// or oci:// source, a Hugging
	// Face repository ID without spec.files, which the runtime downloads
	// itself.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	// +optional
	ReclaimPolicy string `json:"reclaimPolicy,omitempty"`

	// Prefetch, when true on a remote (http/https/hf/s3) source, makes the
	// operator download the artifact into a model cache PVC ahead of any
	// InferenceService, via an owner-ref'd Job that reuses the serving
	// init-container download stack. The Model reads Downloading until the
	// Job completes and Ready after it, so a referencing service starts from
	// a cache hit. With prefetchOCI set, the Job publishes to a registry instead
	// and consumers use a separate oci:// Model with the published digest.
	// A glob in spec.files is expanded from the repository listing for
	// Hugging Face repo sources before the Job is built, as the serving path
	// expands it; other sources, such as s3://, must list concrete paths.
	//
	// The Job stages into spec.modelCache.claimName when set. Otherwise the
	// target is inferred: the single modelCache.claimName the referencing
	// InferenceServices agree on, else the namespace's shared cache
	// (llmkube-model-cache). Where every prefetch landed is recorded per
	// claim in status.prefetch; a referencing service that mounts a claim the
	// Model was not staged into is reported by the PrefetchTargetMismatch
	// condition, since it downloads at serve time. A service can instead ask
	// for its own staging with modelCache.prefetch, which also holds its
	// rollout until the weights are in place.
	//
	// A source the downloader does not stage (local paths, pvc://, oci://)
	// is reported by the PrefetchSkipped condition rather than prefetched.
	// +optional
	Prefetch bool `json:"prefetch,omitempty"`

	// PrefetchOCI publishes downloaded files as a container image instead of staging
	// the Model into a PVC. Consumers use a separate oci:// Model pinned to the
	// published digest. Setting this block enables publication without prefetch: true.
	// At most 64 resolved files (including mmproj) may be published.
	// Service-requested PVC prefetch remains independent.
	// +optional
	PrefetchOCI *OCIPrefetchSpec `json:"prefetchOCI,omitempty"`

	// PrefetchTolerations are applied to the prefetch Job's pod, and govern
	// nothing else: they say where the download may run, not where the model
	// will be served. A fleet whose GPU nodes are tainted needs the prefetch
	// download to schedule onto those nodes when the shared cache lives on
	// node-local storage (#1621). Inheriting from an InferenceService would
	// be ill-defined here: prefetch runs before the first InferenceService
	// exists by design.
	// +optional
	PrefetchTolerations []corev1.Toleration `json:"prefetchTolerations,omitempty"`

	// PrefetchNodeSelector is applied to the prefetch Job's pod and governs
	// nothing else: like PrefetchTolerations it says where the download may
	// run, not where the model will be served. It exists because prefetch
	// honors a claimName override (#1676), and a node-pinned claim (a
	// WaitForFirstConsumer local-path PVC) binds to whichever node the
	// prefetch pod schedules to; without a selector the PV can bind to a
	// node the InferenceService never runs on (#1964).
	// +optional
	PrefetchNodeSelector map[string]string `json:"prefetchNodeSelector,omitempty"`

	// PrefetchAffinity is applied to the prefetch Job's pod alongside
	// PrefetchNodeSelector and PrefetchTolerations, and governs nothing else.
	// It expresses what a selector cannot: keep the download off the GPU
	// nodes (a NotIn or DoesNotExist node affinity), a list of allowed hosts,
	// or a preference rather than a requirement.
	// +optional
	PrefetchAffinity *corev1.Affinity `json:"prefetchAffinity,omitempty"`

	// ModelCache names the cache claim this Model is staged into, with the
	// same fields an InferenceService's spec.modelCache carries.
	//
	// When claimName is set it is the prefetch target: the Job writes there
	// and never falls back to the shared cache, whatever services exist. It
	// is also the default for referencing InferenceServices: a service with
	// no modelCache block of its own inherits the claim, so it is declared
	// once in a GitOps-applied pair; a service that sets its own block still
	// wins. modelCache.prefetch is an alias of spec.prefetch and, like it,
	// holds no service: a service that waits for the staging sets
	// modelCache.prefetch itself.
	//
	// Without it, the prefetch target is inferred from the referencing
	// services as before. persistence Ephemeral cannot be combined with
	// prefetch: there is no cache volume to stage into.
	// +optional
	ModelCache *ModelCacheSpec `json:"modelCache,omitempty"`

	// Format specifies the model file format.
	// "gguf" is used with the llama-server runtime; "mlx" is used with the oMLX runtime;
	// "safetensors", "pytorch", and "custom" are used with the generic runtime.
	// +kubebuilder:validation:Enum=gguf;mlx;safetensors;pytorch;custom
	// +kubebuilder:default=gguf
	// +optional
	Format string `json:"format,omitempty"`

	// Quantization describes the quantization level (e.g., Q4_0, Q5_K_M, F16)
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// Hardware specifies hardware acceleration preferences
	// +optional
	Hardware *HardwareSpec `json:"hardware,omitempty"`

	// Resources defines resource requirements for running the model
	// +optional
	Resources *ResourceRequirements `json:"resources,omitempty"`

	// Files lists model weight artifacts to stage from Source. Entries are
	// repo-relative for repository sources, or absolute http(s)/s3 object URLs.
	// Resolve URLs on huggingface.co retain the path within their repository;
	// S3 URLs retain the object key. Other HTTP URLs, including explicit
	// HF_ENDPOINT mirror URLs, use the basename. Conflicting
	// destination paths are rejected. Explicit URLs use per-origin credentials
	// and require in-cluster staging (not the Metal agent or pre-staged volumes).
	// The first entry is the primary model
	// file passed to the runtime. When Files is empty, Source must name a single
	// object directly.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=512
	// +optional
	Files []string `json:"files,omitempty"`

	// FilesFrom takes the file list from somewhere other than spec.files.
	// "Attestation" stages exactly the files the Socair model-directory
	// attestation in spec.attestation lists, each verified against its attested
	// SHA256, from the attested repository at the attested commit.
	//
	// The list is used only once the attestation passes the operator's policy,
	// so the operator needs trusted keys (--model-attestation-trusted-keys)
	// whatever --model-attestation is, and a rejected attestation fails the
	// Model in warn and off modes too: there is no other list to fall back to.
	// spec.source must be the Hugging Face repository the attestation names; a
	// revision in it must be the attested commit, or the branch or tag that
	// was scanned. The resolved set is recorded in status.attestedFiles. It
	// is mutually exclusive with files, fileSha256, fileDestinations and
	// sha256; spec.mmproj may name one of the attested files.
	// +kubebuilder:validation:Enum=Attestation
	// +optional
	FilesFrom string `json:"filesFrom,omitempty"`

	// Mmproj is an optional multimodal projector file to stage from Source and
	// pass to runtimes that support projector arguments.
	// +optional
	Mmproj string `json:"mmproj,omitempty"`

	// FileSHA256 is a per-file SHA256 map for multi-file staging, keyed by
	// file entry (the exact path or URL in spec.files, or spec.mmproj). Only
	// listed files are verified; a file with no entry is staged as before. It
	// is mutually exclusive with spec.sha256, and requires concrete file paths:
	// a glob cannot be keyed to an unknown expanded name, and a pre-staged
	// oci:// artifact carries its own digest, so both are rejected at admission
	// (#1978).
	// +kubebuilder:validation:MaxProperties=256
	// +optional
	FileSHA256 map[string]SHA256Digest `json:"fileSha256,omitempty"`

	// FileDestinations is an optional per-file destination map for multi-file
	// staging, keyed by file entry (the exact path or URL in spec.files, or
	// spec.mmproj) and valued by the cache-relative path the file stages to
	// inside the model's cache directory. A file with no entry keeps the path
	// it derives from today. Destinations let one runtime that expects a
	// single model directory stage a multi-file set under the names it looks
	// for, instead of the repository's own layout (#2654). It requires
	// spec.files and concrete file paths: a glob cannot be keyed to an unknown
	// expanded name, and a pre-staged oci:// artifact carries its own layout,
	// so both are rejected at admission. Every key must name a spec.files
	// entry or spec.mmproj, and every value is a CacheDestPath: relative, no
	// "..", no leading or trailing "/". Collisions — two entries staging to
	// one path, or a destination equal to another file's derived path —
	// cannot be spelled in CEL, so resolution re-checks them and fails the
	// Model rather than staging a wrong layout. spec.fileSha256 keys remain
	// source paths, so a pinned file keeps its digest when renamed. Any
	// tooling that computes a Model's staged file set for cache maintenance
	// must resolve it through these destinations too, or it will see renamed
	// files as unreferenced.
	// +kubebuilder:validation:MaxProperties=256
	// +optional
	FileDestinations map[string]CacheDestPath `json:"fileDestinations,omitempty"`

	// DownloadConcurrency is how many spec.files and spec.mmproj entries the
	// downloader stages at once. Unset stages one at a time. A file's close,
	// SHA256 check and publish then overlap the next file's transfer. It
	// requires spec.files and a source the downloader stages: pvc:// and oci://
	// are mounted, not downloaded. On a FUSE cache that holds each open file on
	// the node's disk (blobfuse2's file cache), every file in flight needs its
	// size free there; downloadMaxInFlightSize caps that.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +optional
	DownloadConcurrency int32 `json:"downloadConcurrency,omitempty"`

	// DownloadMaxInFlightSize caps the combined size of the files the
	// downloadConcurrency workers hold at once, as a quantity such as "90Gi".
	// A file starts only while the size in flight plus its own fits, or when
	// nothing else is in flight, so a file larger than the cap still stages,
	// alone. Files start in list order. A file present in the cache counts its
	// size on disk, and one whose size the origin does not report counts the
	// whole cap. Set it to the node disk a FUSE cache may fill. It takes up to
	// 15 digits of bytes, or up to 6 digits with a suffix up to Ti, so every
	// admitted value fits the downloader's 64-bit arithmetic.
	// +kubebuilder:validation:Pattern=`^([1-9][0-9]{0,14}|[1-9][0-9]{0,5}(Ki|Mi|Gi|Ti|k|M|G|T))$`
	// +optional
	DownloadMaxInFlightSize string `json:"downloadMaxInFlightSize,omitempty"`
}

// HardwareSpec defines hardware acceleration settings
type HardwareSpec struct {
	// Accelerator specifies the type of hardware acceleration.
	// "vulkan" covers AMD and Intel GPUs using the Vulkan runtime
	// (gpu.vendor: amd/intel + gpu.runtime: vulkan). When set to
	// "vulkan" the readiness-check path uses devic.es/dri-render as
	// the GPU resource name instead of amd.com/gpu or nvidia.com/gpu.
	// "rocm" is the HIP compute tier for AMD GPUs (LLMKube's own
	// hardware-validated ROCm llama.cpp image, see #701); like "vulkan"
	// it resolves to devic.es/dri-render rather than amd.com/gpu, since
	// the two runtimes share the same physical device on single-GPU AMD
	// nodes. The tiers differ only in the container image they select.
	// "npu" is a neural processing unit, such as the Intel NPU in Core Ultra
	// processors, reached through /dev/accel. It resolves to
	// npu.intel.com/accel, the resource Intel's NPU device plugin advertises
	// (gpu.resourceName overrides it for another vendor's plugin): the
	// readiness check looks for a node advertising it, and the pod requests
	// one, so the plugin mounts the device. It currently pairs with the
	// generic runtime.
	// +kubebuilder:validation:Enum=cpu;metal;cuda;rocm;intel;vulkan;npu
	// +kubebuilder:default=cpu
	// +optional
	Accelerator string `json:"accelerator,omitempty"`

	// GPU specifies GPU device requirements
	// +optional
	GPU *GPUSpec `json:"gpu,omitempty"`

	// MemoryBudget is an absolute memory limit for the model process
	// (e.g., "24Gi", "8192Mi"). When set, it takes precedence over
	// MemoryFraction and the agent-level --memory-fraction flag.
	// Parsed via resource.ParseQuantity().
	// +optional
	MemoryBudget string `json:"memoryBudget,omitempty"`

	// MemoryFraction is the fraction of total system memory to budget for
	// this model's inference process (0.0–1.0). Takes precedence over the
	// agent-level --memory-fraction flag but not MemoryBudget.
	// +optional
	MemoryFraction *float64 `json:"memoryFraction,omitempty"`
}

// GPUSpec defines GPU-specific requirements.
// +kubebuilder:validation:XValidation:rule="!(has(self.resourceName) && has(self.resourceClaims) && self.resourceClaims.size() > 0)",message="resourceClaims and resourceName are mutually exclusive: use one or the other for GPU scheduling"
type GPUSpec struct {
	// Enabled indicates whether GPU acceleration is enabled
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Count is the number of GPUs the model uses. It sizes the runtime (for
	// example vLLM's --tensor-parallel-size when above 1) and, without
	// resourceClaims, requests that many devices through the device plugin as a
	// container limit (nvidia.com/gpu by default). With resourceClaims set the
	// claims allocate the devices and no device-plugin limit is added; set Count
	// to the number of devices the claims provide so the runtime is sized to match.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=8
	// +optional
	Count int32 `json:"count,omitempty"`

	// Memory specifies minimum GPU memory required per GPU (e.g., "8Gi", "16Gi")
	// +optional
	Memory string `json:"memory,omitempty"`

	// Vendor specifies GPU vendor preference (nvidia, amd, intel)
	// Future-proof for multi-vendor support
	// +kubebuilder:validation:Enum=nvidia;amd;intel
	// +kubebuilder:default=nvidia
	// +optional
	Vendor string `json:"vendor,omitempty"`

	// ResourceName overrides the extended resource the operator requests for
	// this Model's pods. Defaults are derived from Vendor:
	//   nvidia -> nvidia.com/gpu
	//   amd    -> amd.com/gpu
	//   intel  -> gpu.intel.com/i915
	// Set this for non-default device plugins (e.g. squat/generic-device-plugin
	// advertising `squat.ai/dri-render`, NVIDIA MIG slices). When set, this
	// value also drives the GPU toleration unless TolerationKey is provided
	// explicitly.
	// +kubebuilder:validation:Pattern=`^[a-z0-9.\-]+/[a-z0-9._\-]+$`
	// +optional
	ResourceName string `json:"resourceName,omitempty"`

	// TolerationKey overrides the taint key the operator tolerates when
	// scheduling GPU pods. Defaults to ResourceName (or the vendor default
	// resource name when ResourceName is unset), so in most cases this can
	// be left empty.
	// +kubebuilder:validation:Pattern=`^[a-z0-9.\-]+/[a-z0-9._\-]+$`
	// +optional
	TolerationKey string `json:"tolerationKey,omitempty"`

	// Runtime selects the GPU compute backend the operator schedules for this
	// Model, independent of the Vendor field. It exists so `vendor: amd` is not
	// overloaded to mean both "ROCm" and "Vulkan".
	//
	// For the llama.cpp inference backend with `vendor: amd`:
	//   - "vulkan": schedule LLMKube's Vulkan llama.cpp image and request the
	//     generic-device-plugin resource `devic.es/dri-render` (unless
	//     ResourceName overrides it). The plugin injects /dev/dri; the non-root
	//     container still needs the host render group, supplied via
	//     InferenceService.spec.podSecurityContext.supplementalGroups.
	//   - "rocm": the HIP compute tier (#701). Schedules LLMKube's
	//     hardware-validated ROCm llama.cpp image and requests the same
	//     shared `devic.es/dri-render` resource as "vulkan" (unless
	//     ResourceName overrides it): the two runtimes contend for the same
	//     physical device on single-GPU AMD nodes, so they share one
	//     device-plugin resource rather than each claiming their own. "rocm"
	//     differs from "vulkan" only in the container image it selects.
	//   - "" (empty): falls through to `amd.com/gpu` with the vendor-neutral
	//     stock image, back-compatible with pre-#701 behavior, not the same
	//     as "rocm".
	//
	// Ignored for non-AMD vendors and non-llama.cpp backends.
	// +kubebuilder:validation:Enum=vulkan;rocm
	// +optional
	Runtime string `json:"runtime,omitempty"`

	// Layers specifies layer offloading configuration for multi-GPU
	// Format: number of layers to offload to GPU (e.g., 32 for full offload on 7B model)
	// -1 means auto-detect optimal layer split
	// +kubebuilder:validation:Minimum=-1
	// +optional
	Layers int32 `json:"layers,omitempty"`

	// Sharding defines how to shard the model across multiple GPUs
	// Only applicable when Count > 1
	// +optional
	Sharding *GPUShardingSpec `json:"sharding,omitempty"`

	// ResourceClaims defines DRA (Dynamic Resource Allocation) claims for GPU devices.
	// Uses resource.k8s.io/v1 PodResourceClaim format. Each claim must have exactly
	// one of resourceClaimName or resourceClaimTemplateName set.
	// Mutually exclusive with resourceName. When set, the operator does not add a
	// device-plugin GPU limit; Count still sizes the runtime.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.size() == 0 || self.all(c, (has(c.resourceClaimName) && !has(c.resourceClaimTemplateName)) || (!has(c.resourceClaimName) && has(c.resourceClaimTemplateName)))",message="each claim must have exactly one of resourceClaimName or resourceClaimTemplateName"
	ResourceClaims []corev1.PodResourceClaim `json:"resourceClaims,omitempty"`
}

// GPUShardingSpec defines multi-GPU sharding strategy
type GPUShardingSpec struct {
	// Strategy defines the sharding approach for multi-GPU model execution.
	// - "layer" (default): shard by transformer layers. llama.cpp --split-mode layer.
	// - "tensor" (alias: "row"): true tensor parallelism. llama.cpp --split-mode row.
	//   Splits each tensor operation across GPUs rather than assigning whole layers
	//   to each. Performance varies by workload; typically better on compute-bound ops.
	// - "none": disable multi-GPU sharding (single GPU). llama.cpp --split-mode none.
	// - "pipeline": accepted for forward compatibility but currently falls back to
	//   "layer" with a reconciler warning; llama.cpp has no pipeline split-mode.
	// +kubebuilder:validation:Enum=layer;tensor;row;pipeline;none
	// +kubebuilder:default=layer
	// +optional
	Strategy string `json:"strategy,omitempty"`

	// LayerSplit defines custom layer splits per GPU
	// Example: [0-15, 16-31] for 2-GPU split of 32-layer model
	// If empty, auto-calculate even split
	// +optional
	LayerSplit []string `json:"layerSplit,omitempty"`
}

// ResourceRequirements defines compute resource requirements
type ResourceRequirements struct {
	// CPU specifies CPU requirements (e.g., "2" or "2000m")
	// +optional
	CPU string `json:"cpu,omitempty"`

	// Memory specifies memory requirements (e.g., "4Gi")
	// +optional
	Memory string `json:"memory,omitempty"`
}

// GGUFMetadata contains metadata extracted from a parsed GGUF file header.
type GGUFMetadata struct {
	// Architecture is the model architecture (e.g., "llama", "mistral", "phi")
	// +optional
	Architecture string `json:"architecture,omitempty"`

	// ModelName is the model name as stored in the GGUF file
	// +optional
	ModelName string `json:"modelName,omitempty"`

	// Quantization is the quantization type (e.g., "Q4_K_M", "Q5_K_M")
	// +optional
	Quantization string `json:"quantization,omitempty"`

	// ContextLength is the maximum context length (tokens)
	// +optional
	ContextLength uint64 `json:"contextLength,omitempty"`

	// EmbeddingSize is the embedding dimension size
	// +optional
	EmbeddingSize uint64 `json:"embeddingSize,omitempty"`

	// LayerCount is the number of transformer layers/blocks
	// +optional
	LayerCount uint64 `json:"layerCount,omitempty"`

	// HeadCount is the number of attention heads
	// +optional
	HeadCount uint64 `json:"headCount,omitempty"`

	// HeadCountKV is the number of key/value attention heads (grouped-query
	// attention). 0 means the GGUF did not provide a usable scalar value
	// (absent, array-valued, or written by an older controller); consumers
	// must treat 0 as unknown and fall back to the embedding-width estimate.
	// +optional
	HeadCountKV uint64 `json:"headCountKV,omitempty"`

	// KeyLength is the per-head key dimension from the GGUF attention metadata.
	// 0 means the GGUF did not provide a usable scalar value; consumers treat
	// it as unknown and derive it when needed.
	// +optional
	KeyLength uint64 `json:"keyLength,omitempty"`

	// ValueLength is the per-head value dimension from the GGUF attention metadata.
	// 0 means the GGUF did not provide a usable scalar value; consumers treat
	// it as unknown and derive it when needed.
	// +optional
	ValueLength uint64 `json:"valueLength,omitempty"`

	// KVHeadLayers is the KV head count summed over the layers that hold a KV
	// cache, for a model whose layout is not blockCount layers of headCountKV
	// heads (a hybrid with recurrent layers). 0 means the layout is the plain
	// one, the header was unreadable, or an older controller wrote the status:
	// consumers then charge every layer by headCountKV, which over-charges a
	// hybrid and never under-charges it.
	// +optional
	KVHeadLayers uint64 `json:"kvHeadLayers,omitempty"`

	// RecurrentStatePerSeq is the state all recurrent layers hold per
	// sequence, in bytes, for the same hybrids. 0 means the model has no
	// recurrent layer, or its state is not described by the generic
	// convolution + SSM formula, and it is charged like an attention layer.
	// +optional
	RecurrentStatePerSeq uint64 `json:"recurrentStatePerSeq,omitempty"`

	// TensorCount is the number of tensors in the model
	// +optional
	TensorCount uint64 `json:"tensorCount,omitempty"`

	// FileVersion is the GGUF file format version
	// +optional
	FileVersion uint32 `json:"fileVersion,omitempty"`

	// License is the license identifier extracted from the GGUF file metadata
	// +optional
	License string `json:"license,omitempty"`

	// PoolingType is the GGUF's <arch>.pooling_type as a llama-server
	// --pooling value (none, mean, cls, last or rank), or "unspecified" when
	// the GGUF has no such key. llama.cpp loads a GGUF without the key with
	// pooling none, which /v1/embeddings rejects, so an embedding-mode
	// llamacpp InferenceService on such a Model gets --pooling last unless
	// spec.extraArgs sets --pooling or spec.metadataOverrides sets
	// <arch>.pooling_type for the Model's architecture.
	// Empty means unknown: an unrecognized value, or a source whose header
	// the controller never reads (pvc://, oci://, a HuggingFace repo). Pooling
	// is then left to llama.cpp, and spec.extraArgs is the way to set it. A
	// Ready Model whose status.gguf was written before this field existed, on
	// a cached local file or an http(s) or s3 source, has its GGUF header read
	// again once and the value recorded.
	// +kubebuilder:validation:Enum=none;mean;cls;last;rank;unspecified
	// +optional
	PoolingType string `json:"poolingType,omitempty"`
}

// OCIPrefetchSpec selects the registry destination for Model prefetch.
type OCIPrefetchSpec struct {
	// Image is a fully qualified registry/repository:tag destination (no oci:// prefix).
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// EphemeralStorage is the required node-local disk budget for downloading
	// all selected files, with headroom for partial downloads and container logs.
	// Applied to requests and limits on each Job container and to emptyDir.sizeLimit.
	// No default is safe for both small and very large models.
	// +kubebuilder:validation:XValidation:rule="isQuantity(self) && quantity(self).isGreaterThan(quantity('0'))",message="ephemeralStorage must be a positive Kubernetes quantity"
	EphemeralStorage string `json:"ephemeralStorage"`
	// PushSecretRef names a kubernetes.io/dockerconfigjson Secret in the Model's
	// namespace. It is mounted only in the publisher, never in the downloader.
	// +optional
	PushSecretRef *corev1.LocalObjectReference `json:"pushSecretRef,omitempty"`
}

// OCIPrefetchStatus records publication independently of PVC cache claims.
type OCIPrefetchStatus struct {
	// Phase is Pending, Running, Succeeded or Failed.
	// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
	Phase string `json:"phase"`
	// +optional
	JobName string `json:"jobName,omitempty"`
	// Fingerprint identifies the source, file set and destination of this publication.
	// +optional
	Fingerprint string `json:"fingerprint,omitempty"`
	// Image is the published oci://registry/repository@sha256:... reference.
	// +optional
	Image string `json:"image,omitempty"`
	// Files contains image-root-relative paths, with the primary file first.
	// +listType=atomic
	// +optional
	Files []string `json:"files,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// Prefetch phases, as reported in PrefetchStatus.Phase.
const (
	// PrefetchPhasePending: the Job is held, for example on a cache claim or
	// CA ConfigMap that does not exist yet; Message names the cause.
	PrefetchPhasePending = "Pending"
	// PrefetchPhaseRunning: the Job exists and has not finished.
	PrefetchPhaseRunning = "Running"
	// PrefetchPhaseSucceeded: the claim holds the files of the staged spec.
	PrefetchPhaseSucceeded = "Succeeded"
	// PrefetchPhaseFailed: the Job failed; see its pod logs. Deleting the Job
	// retries, as does any spec change that alters what is staged.
	PrefetchPhaseFailed = "Failed"
)

// PrefetchStatus is the state of one prefetch target: a Model staged into one
// cache claim.
type PrefetchStatus struct {
	// ClaimName is the PersistentVolumeClaim the Job stages into.
	// +kubebuilder:validation:MinLength=1
	ClaimName string `json:"claimName"`

	// Own marks the Model's own prefetch target (spec.prefetch), the entry
	// that gates the Model's Ready. Entries an InferenceService requested
	// leave it unset.
	// +optional
	Own bool `json:"own,omitempty"`

	// CacheKey is the cache directory under the claim the files land in.
	// +optional
	CacheKey string `json:"cacheKey,omitempty"`

	// Phase is Pending, Running, Succeeded or Failed.
	// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
	Phase string `json:"phase"`

	// JobName is the prefetch Job driving this entry. The Job is removed a
	// day after it finishes; the entry outlives it.
	// +optional
	JobName string `json:"jobName,omitempty"`

	// Fingerprint identifies the source and file set the entry staged. A
	// spec change that alters it starts a new prefetch into the same claim.
	// +optional
	Fingerprint string `json:"fingerprint,omitempty"`

	// Files are the cache-relative names the Job staged under cacheKey, in
	// staging order with the primary file first. A pod that consumes the
	// prefetched claim verifies and serves exactly these, so a later change
	// in how a name would be derived (GGUF metadata parsed after the Job
	// ran) cannot make it look for a file the Job wrote under another name.
	// +listType=atomic
	// +optional
	Files []string `json:"files,omitempty"`

	// ObservedGeneration is the Model generation the entry was last
	// confirmed against. A consumer treats an entry whose generation trails
	// the Model's as not yet current.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Message explains a Pending or Failed phase.
	// +optional
	Message string `json:"message,omitempty"`

	// LastTransitionTime is when Phase last changed.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
}

// AttestedFileSet is what a verified Socair model-directory attestation says
// to stage.
type AttestedFileSet struct {
	// Source is where the files are downloaded from. For spec.filesFrom:
	// Attestation it is the attested repository pinned to the attested commit,
	// hf://<org>/<name>@<commit>, so a re-pushed branch cannot change them; for
	// a Model that lists spec.files it is spec.source.
	Source string `json:"source"`

	// DocumentID is the attestation's document ID.
	// +optional
	DocumentID string `json:"documentID,omitempty"`

	// Files are the files to stage, the primary file first.
	// +listType=atomic
	Files []AttestedFile `json:"files"`

	// ObservedGeneration is the Model generation the set was resolved for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// AttestedFile is one file of an attested model directory.
type AttestedFile struct {
	// Path is relative to the repository root.
	Path string `json:"path"`
	// SHA256 is the attested digest the download is verified against.
	SHA256 SHA256Digest `json:"sha256"`
	// SizeBytes is the attested size.
	SizeBytes int64 `json:"sizeBytes"`
}

// ModelStatus defines the observed state of Model.
type ModelStatus struct {
	// Phase represents the current lifecycle phase of the model.
	// Possible values: Pending, Downloading, Copying, Ready, Failed.
	// +kubebuilder:validation:Enum=Pending;Downloading;Copying;Ready;Failed
	// +optional
	Phase string `json:"phase,omitempty"`

	// Size is a human-readable byte count such as "190.4 GiB": the downloaded
	// file, the cache entry, the probed remote GGUF, or the total of the staged
	// files when spec.files expands against a repository listing. Empty when the
	// controller could not measure the source.
	// +optional
	Size string `json:"size,omitempty"`

	// Path represents the local path where the model is stored
	// +optional
	Path string `json:"path,omitempty"`

	// CacheKey is the SHA256 hash prefix of the source URL used for cache storage
	// Models with the same source URL share the same cache entry
	// +optional
	CacheKey string `json:"cacheKey,omitempty"`

	// SHA256 is the computed SHA256 hash of the model file.
	// Populated after download/copy for integrity tracking.
	// +optional
	SHA256 string `json:"sha256,omitempty"`

	// StagedFiles lists the cache-relative paths staged in the model cache,
	// which spec.fileDestinations renames. Populated when spec.files or
	// spec.mmproj are set.
	// +optional
	StagedFiles []string `json:"stagedFiles,omitempty"`

	// AttestedFiles is the file set a verified attestation resolved to: every
	// attested file for spec.filesFrom: Attestation, or, with
	// --model-attestation=enforce, what spec.files selects when it has globs or
	// files without a spec.fileSha256 digest. The downloads are built from it,
	// and a consumer uses it only while the Model is Ready.
	// +optional
	AttestedFiles *AttestedFileSet `json:"attestedFiles,omitempty"`

	// Prefetch reports every cache claim this Model has been, or is being,
	// prefetched into: one entry per claim, whether the Model asked for it
	// (spec.prefetch) or a referencing InferenceService did
	// (modelCache.prefetch). A service waits on the entry for its own claim.
	// +listType=map
	// +listMapKey=claimName
	// +optional
	Prefetch []PrefetchStatus `json:"prefetch,omitempty"`

	// PrefetchOCI records the published image and the files it contains.
	// +optional
	PrefetchOCI *OCIPrefetchStatus `json:"prefetchOCI,omitempty"`

	// SourceETag is the HTTP ETag recorded for the upstream source at the last
	// revalidation. Used to detect upstream changes for http/https sources
	// (HuggingFace serves the blob SHA as the ETag, so a moved branch is caught).
	// +optional
	SourceETag string `json:"sourceETag,omitempty"`

	// SourceContentLength is the upstream size recorded at the last revalidation.
	// For http/https sources it is the Content-Length reported by a HEAD request;
	// for local sources it is the file size on disk. Used together with
	// SourceETag (or mtime for local sources) to detect upstream changes.
	// +optional
	SourceContentLength int64 `json:"sourceContentLength,omitempty"`

	// LastRevalidated is the timestamp of the last upstream revalidation check.
	// Revalidation is cadence-gated so the controller does not issue a HEAD on
	// every reconcile.
	// +optional
	LastRevalidated *metav1.Time `json:"lastRevalidated,omitempty"`

	// AcceleratorReady indicates if hardware acceleration is configured and ready
	// +optional
	AcceleratorReady bool `json:"acceleratorReady,omitempty"`

	// GGUF contains metadata extracted from the GGUF file header
	// +optional
	GGUF *GGUFMetadata `json:"gguf,omitempty"`

	// LastUpdated is the timestamp of the last status update
	// +optional
	LastUpdated *metav1.Time `json:"lastUpdated,omitempty"`

	// conditions represent the current state of the Model resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include:
	// - "Available": the model is ready for use. A source the controller caches
	//   itself is downloaded by then; a remote source is fetched by the serving
	//   pod when it starts, so the download can still be running
	// - "Progressing": the model is being downloaded or processed
	// - "Degraded": the model download or setup failed
	// - "SourceDrifted": the upstream source differs from what the controller
	//   last recorded: its cached copy for a source it caches, otherwise the
	//   fingerprint it recorded
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Size",type=string,JSONPath=`.status.size`
// +kubebuilder:printcolumn:name="Accelerator",type=string,JSONPath=`.spec.hardware.accelerator`
// +kubebuilder:printcolumn:name="Arch",type=string,JSONPath=`.status.gguf.architecture`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:resource:shortName=mdl

// Model is the Schema for the models API
type Model struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of Model
	// +required
	Spec ModelSpec `json:"spec"`

	// status defines the observed state of Model
	// +optional
	Status ModelStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// ModelList contains a list of Model
type ModelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Model `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Model{}, &ModelList{})
}
