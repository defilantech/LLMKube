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

package controller

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/apiutil"
)

// Deployment construction. Turns an InferenceService + Model pair into the
// concrete Deployment that the controller applies to the cluster. The
// per-runtime backend (resolved via resolveBackend) contributes the container
// image, probes, arg/env list, and command. This file also owns the pod- and
// container-level security contexts that only the inference pod needs; the
// init-container security context stays in the controller file with its
// storage-builder callers.

// resolveEnableServiceLinks returns the value to set on PodSpec.EnableServiceLinks
// for a given backend. Backends that implement ServiceLinksOptOut and return
// true get an explicit `false`; everyone else gets nil (Kubernetes default,
// which is true). This keeps the legacy service-link env-var injection on for
// llama.cpp / generic / personaplex / tgi where it is harmless, and disables
// it for vLLM where the v0.20+ env-var validator turns it into log noise.
// resolveRuntimeImage returns the container image for the runtime, making the
// otherwise vendor-blind backend.DefaultImage() vendor- and runtime-aware where
// it matters. Resolution order:
//
//  1. A fleet-level override for the backend (--runtime-images, chart value
//     runtimeImages.{llamacpp,vllm,sglang,tgi,dluth}) wins over every built-in
//     choice below: it exists for air-gapped/mirrored fleets, which must be
//     able to redirect the registry unconditionally.
//  2. Built-in vendor/runtime divergences:
//     - LlamaCppBackend with AMD + Vulkan Model: LLMKube's pinned Vulkan image
//     - LlamaCppBackend with AMD + ROCm Model: LLMKube's pinned ROCm image
//     - LlamaCppBackend with an NVIDIA-GPU Model: upstream CUDA image, because
//     the :server default is CPU-only and an NVIDIA GPU Model on it would
//     silently serve on CPU (#1197)
//     - SGLangBackend with AMD (ROCm) Model: SGLang ROCm image
//  3. backend.DefaultImage().
//
// An explicit InferenceService.spec.image still wins over whatever this
// returns (handled by the caller).
func resolveRuntimeImage(backend RuntimeBackend, model *inferencev1alpha1.Model, overrides map[string]string) string {
	if img := overrides[runtimeImageOverrideKey(backend)]; img != "" {
		return img
	}
	if _, ok := backend.(*LlamaCppBackend); ok && isVulkanAMDModel(model) {
		return llamaCppVulkanImage
	}
	if _, ok := backend.(*LlamaCppBackend); ok && isROCmAMDModel(model) {
		return llamaCppROCmImage
	}
	if _, ok := backend.(*LlamaCppBackend); ok && isNVIDIAGPUModel(model) {
		return llamaCppCUDAImage
	}
	if _, ok := backend.(*SGLangBackend); ok && isAMDROCmModel(model) {
		return sglangROCmImage
	}
	return backend.DefaultImage()
}

// servingImage is the image the serving container runs: spec.image when set,
// else resolveRuntimeImage.
func servingImage(isvc *inferencev1alpha1.InferenceService, backend RuntimeBackend, model *inferencev1alpha1.Model, overrides map[string]string) string {
	if isvc.Spec.Image != "" {
		return isvc.Spec.Image
	}
	return resolveRuntimeImage(backend, model, overrides)
}

// runtimeImageOverrideKey maps a backend to its --runtime-images key. Only
// backends whose defaults the operator owns are overridable; every other
// backend (generic requires spec.image by contract) returns "".
func runtimeImageOverrideKey(backend RuntimeBackend) string {
	switch backend.(type) {
	case *LlamaCppBackend:
		return "llamacpp"
	case *VLLMBackend:
		return "vllm"
	case *SGLangBackend:
		return "sglang"
	case *TGIBackend:
		return "tgi"
	case *DluthBackend:
		return "dluth"
	default:
		return ""
	}
}

// isNVIDIAGPUModel reports whether the Model declares a GPU that resolves to
// the NVIDIA vendor, explicitly or by the unset-vendor default (mirroring
// gpuResourceNameForSpec: unset vendor means NVIDIA).
func isNVIDIAGPUModel(model *inferencev1alpha1.Model) bool {
	if model == nil || model.Spec.Hardware == nil || model.Spec.Hardware.GPU == nil {
		return false
	}
	gpu := model.Spec.Hardware.GPU
	if !gpu.Enabled && gpu.Count <= 0 {
		return false
	}
	vendor := strings.ToLower(strings.TrimSpace(gpu.Vendor))
	return vendor == "" || vendor == "nvidia"
}

// isAMDROCmModel reports whether the Model requests the AMD vendor. ROCm vs
// Vulkan is not distinguished here — SGLang ships ROCm images, not Vulkan.
func isAMDROCmModel(model *inferencev1alpha1.Model) bool {
	if model == nil || model.Spec.Hardware == nil || model.Spec.Hardware.GPU == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(model.Spec.Hardware.GPU.Vendor), "amd")
}

// isVulkanAMDModel reports whether the Model requests the AMD vendor with the
// Vulkan GPU runtime.
func isVulkanAMDModel(model *inferencev1alpha1.Model) bool {
	if model == nil || model.Spec.Hardware == nil || model.Spec.Hardware.GPU == nil {
		return false
	}
	gpu := model.Spec.Hardware.GPU
	return strings.EqualFold(strings.TrimSpace(gpu.Vendor), "amd") && isVulkanRuntime(gpu.Runtime)
}

// isROCmAMDModel reports whether the Model requests the AMD vendor with the
// ROCm/HIP GPU runtime (the per-model opt-in tier from #701). Not to be
// confused with isAMDROCmModel above, which is the SGLang backend's
// vendor-only check (SGLang ships only ROCm images for AMD, so it does not
// need to distinguish runtime=vulkan from runtime=rocm the way llama.cpp does).
func isROCmAMDModel(model *inferencev1alpha1.Model) bool {
	if model == nil || model.Spec.Hardware == nil || model.Spec.Hardware.GPU == nil {
		return false
	}
	gpu := model.Spec.Hardware.GPU
	return strings.EqualFold(strings.TrimSpace(gpu.Vendor), "amd") && isROCmRuntime(gpu.Runtime)
}

func resolveEnableServiceLinks(backend RuntimeBackend) *bool {
	if d, ok := backend.(ServiceLinksOptOut); ok && d.DisableServiceLinks() {
		f := false
		return &f
	}
	return nil
}

const (
	devShmPath       = "/dev/shm"
	devShmVolumeName = "llmkube-shm"
)

// devShmDefaultLimit is the /dev/shm cap with no memory limit to scale from, the
// value the two-Spark DeepSeek lab mounts by hand.
var devShmDefaultLimit = resource.MustParse("16Gi")

// devShmVolume returns the memory-backed emptyDir to mount at /dev/shm, or nil
// when the pod should keep the container runtime's default. Multi-process
// runtimes (SharedMemoryRequirer) exchange tensors and NCCL buffers through
// /dev/shm, and the 64 MiB default fails their engine start (#2099).
//
// It returns nil when:
//   - the backend does not need it for this service;
//   - spec.multiNode is set: member pods run with hostIPC, which gives them the
//     host's /dev/shm, and are built from this template, so an emptyDir would
//     shadow it;
//   - the user already mounts /dev/shm through extraVolumeMounts (their volume,
//     size and medium win, which is also how to opt out or resize), or already
//     has a volume with the operator's name.
//
// The size is a cap, not a reservation: tmpfs pages are allocated as written and
// charged to the pod's memory, so with a memory limit the cap is half of it (at
// most 16Gi) and the engine keeps the other half.
func devShmVolume(isvc *inferencev1alpha1.InferenceService, backend RuntimeBackend, gpuCount int32, memLimit *resource.Quantity) *corev1.Volume {
	r, ok := backend.(SharedMemoryRequirer)
	if !ok || !r.NeedsSharedMemory(isvc, gpuCount) || isvc.Spec.MultiNode != nil {
		return nil
	}
	if userMountsAt(isvc.Spec.ExtraVolumeMounts, devShmPath) {
		return nil
	}
	for _, v := range isvc.Spec.ExtraVolumes {
		if v.Name == devShmVolumeName {
			return nil
		}
	}
	limit := devShmDefaultLimit.DeepCopy()
	if memLimit != nil && !memLimit.IsZero() {
		if half := resource.NewQuantity(memLimit.Value()/2, resource.BinarySI); half.Cmp(limit) < 0 {
			limit = *half
		}
	}
	return &corev1.Volume{
		Name: devShmVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &limit},
		},
	}
}

// inferPodSecurityContext returns the user-supplied PodSecurityContext when
// present, otherwise a default that works with the standard non-root init
// container image (curlimages/curl, uid=101 gid=102).
//
// defaultFSGroup is the operator-configured default fsGroup (--default-fsgroup
// flag, default 102 to match curl_group). Kubernetes recursively chowns the
// volume to this GID and adds it to all containers' supplementary groups,
// which makes the volume writable for the curl init container and readable
// for the inference container regardless of its primary UID.
//
// Whenever the default fsGroup is set, fsGroupChangePolicy is set to
// OnRootMismatch (#2058). With the Kubernetes default (Always) kubelet walks the
// whole volume and changes the group and mode of every entry on every pod
// start, which on a large shared model cache, especially on a network
// filesystem, is paid on every restart and grows with the cache. OnRootMismatch
// skips the walk when the volume root already has the fsGroup GID, group rwx
// and the setgid bit; the model-cache-prep step (chown 0:<fsGroup>, chmod
// g+rwX) keeps the root in that state. On storage that applies no fsGroup at
// all (CSI fsGroupPolicy None) the field has no effect.
//
// defaultFSGroup <= 0 disables the default. This is the recommended setting on
// OpenShift, where the restricted-v2 SCC injects an appropriate fsGroup from
// the namespace's allocated range and rejects pods with explicit values
// outside that range.
//
// Vulkan render GID. fsGroup is a cache-volume-ownership control and does
// nothing for device access: a Vulkan serving container must also carry the
// node's render GID in supplementalGroups to open /dev/dri/renderD128, or
// llama.cpp fails open and serves from CPU at roughly half speed with no
// status condition (#1560). When the resolved runtime is Vulkan (vulkan) and
// driRenderGID > 0, that GID is appended to supplementalGroups. It is the
// operator's --dri-render-gid flag, which defaults to 0 (disabled): `render` is
// allocated dynamically and differs per host, so there is no portable default
// to ship (#1572). The caller then replaces it with the GIDs the nodes' own
// llmkube.dev/dri-render-gid labels carry (applyNodeRenderGIDs), which needs
// the pod's final placement. This is applied only on the Vulkan
// path; the CUDA and Metal paths are untouched. A user-supplied
// Spec.PodSecurityContext is returned as-is, so setting it takes full
// ownership of supplementalGroups (the per-service workaround for a node
// whose render GID differs from the operator default). The three additions the
// operator makes to it are the prefetch Job's group, for a pod that reads a
// prefetched cache (withPrefetchGroup); the group runtime-cache-prep hands the
// per-service directory to, for a pod the runtime cache is applied to
// (withRuntimeCacheGroup); and fsGroupChangePolicy OnRootMismatch for such a
// pod when the context sets an fsGroup but no policy
// (withRuntimeCacheFSGroupPolicy).
//
// Operators using a custom init container image (--init-container-image) with
// a different UID/GID should override Spec.PodSecurityContext or set
// --default-fsgroup to match the new image's group.
func inferPodSecurityContext(isvc *inferencev1alpha1.InferenceService, defaultFSGroup, driRenderGID int64, vulkan bool) *corev1.PodSecurityContext {
	if isvc.Spec.PodSecurityContext != nil {
		return isvc.Spec.PodSecurityContext
	}
	psc := &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
	if defaultFSGroup > 0 {
		fsGroup := defaultFSGroup
		psc.FSGroup = &fsGroup
		psc.FSGroupChangePolicy = fsGroupChangeOnRootMismatch()
	}
	if vulkan && driRenderGID > 0 {
		psc.SupplementalGroups = append(psc.SupplementalGroups, driRenderGID)
	}
	return psc
}

// fsGroupChangeOnRootMismatch returns the fsGroupChangePolicy the operator sets
// next to every fsGroup it renders (inference pods and the prefetch Job).
func fsGroupChangeOnRootMismatch() *corev1.PodFSGroupChangePolicy {
	policy := corev1.FSGroupChangeOnRootMismatch
	return &policy
}

func inferContainerSecurityContext(isvc *inferencev1alpha1.InferenceService) *corev1.SecurityContext {
	if isvc.Spec.SecurityContext != nil {
		return isvc.Spec.SecurityContext
	}
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}
}

// resolveAutomountServiceAccountToken sets automountServiceAccountToken=false
// automatically when network isolation is active (IngressOnly or Strict) and
// leaves it nil under Disabled isolation unless the spec explicitly sets it,
// so upgrading the operator with default settings does not roll running pods.
func resolveAutomountServiceAccountToken(isvc *inferencev1alpha1.InferenceService, cfg NetworkIsolationConfig) *bool {
	if isvc != nil && isvc.Spec.AutomountServiceAccountToken != nil {
		v := *isvc.Spec.AutomountServiceAccountToken
		return &v
	}
	if isvc != nil && resolveNetworkIsolationDecision(isvc, cfg).mode != inferencev1alpha1.NetworkIsolationDisabled {
		return boolPtr(false)
	}
	return nil
}

// deploymentSelectorLabels returns the immutable subset of operator-managed
// labels used for Deployment.Spec.Selector.MatchLabels. Kubernetes treats
// the selector as immutable after creation, so any label that can change
// over the InferenceService's lifetime (notably model.Name when the user
// edits spec.modelRef) must NOT appear here. The model label still ships
// on the Pod template + Deployment metadata for kubectl filtering; only
// the selector is restricted.
//
// See #301 for the silent-update bug this avoids: putting modelRef into
// the selector made the field effectively immutable, with no error
// surfaced to the user, just an apiserver "field is immutable" error
// looping in the controller logs.
func deploymentSelectorLabels(isvc *inferencev1alpha1.InferenceService) map[string]string {
	return map[string]string{
		"app":                           isvc.Name,
		"inference.llmkube.dev/service": isvc.Name,
	}
}

// mergePodLabels combines operator-managed labels with the user's
// spec.podLabels for use on the Pod template metadata. Operator-managed keys
// always win on collision so the Deployment selector (which uses the
// operator-only set, not this merged result) keeps matching the Pods it owns.
// Returns a fresh map; callers may safely mutate either input afterwards.
func mergePodLabels(operator, user map[string]string) map[string]string {
	merged := make(map[string]string, len(operator)+len(user))
	for k, v := range user {
		merged[k] = v
	}
	for k, v := range operator {
		merged[k] = v // operator wins on collision
	}
	return merged
}

// copyMap returns a fresh shallow copy of m, or nil when m is empty. Used to
// pass spec.podAnnotations through to PodTemplateSpec.ObjectMeta.Annotations
// without sharing storage with the user's spec.
func copyMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// shouldProtectFromDisruption returns true when the operator should set the
// karpenter.sh/do-not-disrupt annotation on the pod template. It is true
// when ProtectStartup is enabled (default) and the InferenceService is not yet
// Ready, or when ProtectAlways is true. If the user has already set the
// annotation via podAnnotations, this returns false to avoid overwriting the
// user's value (the user's value always wins).
func shouldProtectFromDisruption(isvc *inferencev1alpha1.InferenceService) bool {
	if isvc.Spec.Disruption == nil {
		// Default: protect startup
		return isvc.Status.Phase != PhaseReady
	}
	d := isvc.Spec.Disruption

	// ProtectAlways: always set the annotation regardless of phase
	if d.ProtectAlways != nil && *d.ProtectAlways {
		return true
	}

	// ProtectStartup: set the annotation only while the service is not Ready
	protectStartup := true // default
	if d.ProtectStartup != nil {
		protectStartup = *d.ProtectStartup
	}
	if !protectStartup {
		return false
	}
	return isvc.Status.Phase != PhaseReady
}

// buildPodAnnotations merges the user's podAnnotations with the operator's
// disruption-protection annotation and, when emitScrape is set, Prometheus
// annotation-discovery hints. User-provided values always win on collision.
func buildPodAnnotations(isvc *inferencev1alpha1.InferenceService, emitScrape bool, port int32) map[string]string {
	annotations := copyMap(isvc.Spec.PodAnnotations)
	set := func(k, v string) {
		if annotations == nil {
			annotations = make(map[string]string)
		}
		// The user's value always wins.
		if _, ok := annotations[k]; !ok {
			annotations[k] = v
		}
	}
	if shouldProtectFromDisruption(isvc) {
		set("karpenter.sh/do-not-disrupt", "true")
	}
	if emitScrape {
		// port is the fully-resolved container port (spec.containerPort ->
		// spec.endpoint.port -> backend.DefaultPort(), resolved once in
		// constructDeploymentForCache), so annotation scrapers hit the real app port
		// for every runtime and honor spec.containerPort — regardless of the
		// container-port name ("http", which metrics-named scrape regexes miss).
		set("prometheus.io/scrape", "true")
		set("prometheus.io/path", "/metrics")
		set("prometheus.io/port", fmt.Sprintf("%d", port))
	}
	return annotations
}

// servedModelPath picks the path handed to the runtime. For a multi-file model
// (stagedDir set) on a directory-oriented runtime (vLLM/SGLang) whose format is
// not GGUF, that is the staged directory (the full Hugging Face model tree);
// otherwise it is the primary file, preserving GGUF and llama.cpp behavior.
// (#1157)
func servedModelPath(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model, sc modelStorageConfig) string {
	if sc.stagedDir != "" &&
		directoryOrientedRuntime(isvc.Spec.Runtime) &&
		model.Spec.Format != "" && model.Spec.Format != "gguf" {
		return sc.stagedDir
	}
	return sc.modelPath
}

// servingStorage builds the model storage the serving pod mounts and the paths handed to
// the runtime. It stages when the runtime stages by default, or when spec.stageModel opts
// a runtime that does not into the same staging (#1961); skipModelInit always opts out.
// optIn reports the second case, whose container learns the paths from LLMKUBE_MODEL_*.
// runtimeCacheApplied makes a prefetched claim's volume source writable, which
// the runtime cache's second mount needs when it lives on that claim: a second
// mount of a read-only volume source could not be written. The /models mount
// stays read-only either way.
func (r *InferenceServiceReconciler) servingStorage(
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
	model, draftModel *inferencev1alpha1.Model,
	backend RuntimeBackend,
	hfEndpoint, draftHFEndpoint string,
	runtimeCacheApplied bool,
) (storageConfig modelStorageConfig, modelPath, draftPath string, optIn bool) {
	if !operatorStagesModel(isvc, backend) {
		return modelStorageConfig{}, "", "", false
	}
	optIn = !backend.NeedsModelInit()
	opts := r.storageDownloaderOptions(false)
	// Same predicate as the provisioning side (modelNeedsCachePVC), so a
	// service that declined the cache mounts an emptyDir instead of a claim
	// nobody created (#1451).
	useCache := modelWantsCacheVolume(model, cache, r.ModelCachePath)
	if g := r.prefetchGate(isvc, model, cache); g.applies && g.satisfied {
		// The weights are already on the claim (#2136): mount its weights
		// read-only and verify the names the Job recorded, rather than run
		// the downloader on the serving node. A requested runtime cache needs
		// the volume source writable for its second mount (#2117).
		var staged []string
		if g.entry != nil {
			staged = g.entry.Files
		}
		storageConfig = buildPrefetchedStorageConfigFor(model, isvc, cache, r.ModelCacheMode, r.InitContainerImage, staged, runtimeCacheApplied, opts)
	} else {
		storageConfig = buildStorageConfig(model, isvc, cache, isvc.Namespace, useCache, r.ModelCacheMode, r.CACertConfigMap, r.InitContainerImage, r.DefaultFSGroup, r.ModelCachePrep, resolveInitContainerUser(r.InitContainerUser), r.AllowedHostPathRoots, hfEndpoint, opts)
	}
	modelPath = servedModelPath(isvc, model, storageConfig)

	// The draft's weights ride in the same pod, under the SAME gate as the
	// target's. A runtime that does not auto-mount /models (the llamacpp
	// router documents exactly that) or a service that set skipModelInit
	// must not have a cache volume and two init containers injected behind
	// its back just because a draft model is referenced.
	if draftModel != nil {
		draftUseCache := modelWantsCacheVolume(draftModel, cache, r.ModelCachePath)
		draftStorage := buildStorageConfig(draftModel, isvc, cache, isvc.Namespace, draftUseCache,
			r.ModelCacheMode, r.CACertConfigMap, r.InitContainerImage, r.DefaultFSGroup, r.ModelCachePrep, resolveInitContainerUser(r.InitContainerUser), r.AllowedHostPathRoots, draftHFEndpoint, opts)
		// The path comes from the merge's rewritten draft config, not from
		// draftStorage: the merge may have remounted the draft's volume to
		// clear a collision with the target's, and -md must follow it.
		var placedDraft modelStorageConfig
		storageConfig, placedDraft = mergeStorageConfigs(storageConfig, draftStorage)
		draftPath = servedModelPath(isvc, draftModel, placedDraft)
	}
	return storageConfig, modelPath, draftPath, optIn
}

// radianceStorage stages spec.radianceConfig.additionalModels in the same pod
// as the primary Model, under the same gate as a draft model, and mounts the
// config rendered from the staged paths: spec.modelRef (staged in
// storageConfig) and the additional entries (additional holds one Model per
// entry, getRadianceAdditionalModels). Entries that name the same Model stage
// it once: the merge folds identical staging together. It returns the merged
// storage and the rendered config; any other runtime gets storageConfig back
// and nil.
//
// How a Model is staged follows from its own spec, so it does not flip between
// rollouts. A Model that asks to be prefetched into its own claim is mounted
// read-only from that claim with no downloader; getRadianceAdditionalModels
// holds the pass until that prefetch is Succeeded and current, and there is
// no fallback to a download on the serving node. Any other Model is downloaded
// into its own claim when it names one, else into the service's cache, where
// its cache-key subdirectory keeps it apart and the merge shares the volume.
//
// Radiance reads every setting, model paths included, from that one file. It
// is mounted as a directory (not a subPath) from an immutable ConfigMap named
// by its content: a config edit changes the template, and a running pod keeps
// the file it started with while a rollout is held.
func (r *InferenceServiceReconciler) radianceStorage(
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
	storageConfig modelStorageConfig,
	model *inferencev1alpha1.Model,
	additional []*inferencev1alpha1.Model,
	backend RuntimeBackend,
	port int32,
) (modelStorageConfig, []byte, error) {
	if isvc.Spec.Runtime != RuntimeRadiance || !operatorStagesModel(isvc, backend) {
		return storageConfig, nil, nil
	}
	cfg := ptr.Deref(isvc.Spec.RadianceConfig, inferencev1alpha1.RadianceConfig{})
	primary, err := radianceModelFile(isvc, model, storageConfig, cfg.ModelFile)
	if err != nil {
		return storageConfig, nil, fmt.Errorf("spec.radianceConfig.modelFile: %w", err)
	}
	models := []radianceModelPath{{Name: radianceServedID(isvc), Path: primary}}
	opts := r.storageDownloaderOptions(false)
	for i, m := range additional {
		entry := cfg.AdditionalModels[i]
		own := resolveEffectiveModelCache(nil, m)
		var extra modelStorageConfig
		if claim := ownPrefetchClaim(m); claim != "" {
			var staged []string
			if status := findPrefetchStatus(m, claim); status != nil {
				staged = status.Files
			}
			extra = buildPrefetchedStorageConfigFor(m, isvc, own, r.ModelCacheMode, r.InitContainerImage, staged, false, opts)
		} else {
			target := cache
			if own.claimName() != "" {
				target = own
			}
			// ponytail: no HF mirror endpoint for additional Models, so one on
			// an HF_ENDPOINT mirror downloads without the bearer token; thread
			// hfEndpointFromSecret per Model if such a mirror needs it.
			extra = buildStorageConfig(m, isvc, target, isvc.Namespace, modelWantsCacheVolume(m, target, r.ModelCachePath),
				r.ModelCacheMode, r.CACertConfigMap, r.InitContainerImage, r.DefaultFSGroup, r.ModelCachePrep, resolveInitContainerUser(r.InitContainerUser), r.AllowedHostPathRoots, "", opts)
		}
		// The path comes from the placed config: the merge may remount the
		// Model's volume under /radiance-m<i> to clear a collision.
		n := strconv.Itoa(i + 1)
		var placed modelStorageConfig
		storageConfig, placed = mergeStorageConfigsAs(storageConfig, extra, radianceAdditionalPrefix+n+"-", "/"+radianceAdditionalPrefix+n)
		p, err := radianceModelFile(isvc, m, placed, entry.File)
		if err != nil {
			return storageConfig, nil, fmt.Errorf("spec.radianceConfig.additionalModels[%s].file: %w", entry.Name, err)
		}
		models = append(models, radianceModelPath{Name: entry.Name, Path: p})
	}
	data, err := renderRadianceConfig(isvc, port, models)
	if err != nil {
		return storageConfig, nil, err
	}
	storageConfig.volumes = append(storageConfig.volumes, corev1.Volume{
		Name: radianceConfigVolume,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: radianceConfigMapName(isvc, data)},
		}},
	})
	storageConfig.volumeMounts = append(storageConfig.volumeMounts, corev1.VolumeMount{
		Name: radianceConfigVolume, MountPath: radianceConfigDir, ReadOnly: true,
	})
	return storageConfig, data, nil
}

// radianceModelFile is the in-pod path of file, one of the names model's
// files are staged under, in the staging sc placed it in; "" is the primary
// file. A name the Model does not stage is an error naming those it does.
func radianceModelFile(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model, sc modelStorageConfig, file string) (string, error) {
	def := servedModelPath(isvc, model, sc)
	if file == "" {
		return def, nil
	}
	names, _ := prefetchStagedFileNames(model)
	switch {
	case file == names[0]:
		return def, nil
	case sc.stagedDir != "" && slices.Contains(names, file):
		return stagedCachePath(sc.stagedDir, file), nil
	}
	return "", fmt.Errorf("Model %s stages no file %q (it stages: %s)", model.Name, file, strings.Join(names, ", "))
}

// stagedModelEnv tells a runtime that builds no model arguments itself (spec.stageModel
// on generic) where staging put the weights: LLMKUBE_MODEL_PATH is the primary file and
// LLMKUBE_MODEL_DIR the staged directory of a multi-file Model, or the primary file's
// directory. Kubernetes expands $(VAR) in args from the container's env, so the user's
// args can name these without any templating here.
func stagedModelEnv(modelPath string, sc modelStorageConfig) []corev1.EnvVar {
	dir := sc.stagedDir
	if dir == "" {
		dir = path.Dir(modelPath)
	}
	return []corev1.EnvVar{
		{Name: "LLMKUBE_MODEL_PATH", Value: modelPath},
		{Name: "LLMKUBE_MODEL_DIR", Value: dir},
	}
}

// setCommandAndArgs resolves the container's entrypoint and argv. A custom
// entrypoint owns its args, but only where the runtime would otherwise have
// injected its own CLI: a bring-your-own launcher (e.g. a tuned vLLM image
// whose entrypoint dispatches serving modes) must not be handed
// `vllm serve <model> --host …`, so honor spec.args verbatim — then still
// append spec.extraArgs, the documented escape hatch — and let a custom-image
// server run under a native runtime purely to inherit its idle probe and
// metrics scraping without adopting its CLI.
//
// Runtimes that build no command (llamacpp, generic) serve via the image
// ENTRYPOINT plus generated args, so for them spec.command overrides the
// entrypoint only and the generated args still apply. Keying the verbatim path
// on spec.command alone started llama-server with no `--model` at all (#1842).
func setCommandAndArgs(
	container *corev1.Container,
	isvc *inferencev1alpha1.InferenceService,
	backend RuntimeBackend,
	args []string,
) {
	cb, injectsCLI := backend.(CommandBuilder)
	if len(isvc.Spec.Command) > 0 && injectsCLI {
		container.Command = isvc.Spec.Command
		container.Args = append(append([]string{}, isvc.Spec.Args...), isvc.Spec.ExtraArgs...)
		return
	}
	if len(isvc.Spec.Command) > 0 {
		container.Command = isvc.Spec.Command
	} else if injectsCLI {
		container.Command = cb.BuildCommand()
	}
	if args != nil {
		container.Args = args
	}
}

// constructDeploymentForCache renders the Deployment for a service whose
// effective modelCache has already been resolved. plan is the runtime-cache
// decision the caller made (runtimeCachePlanFor), so the decision the reconcile
// warned about is the one it renders.
//
// For a radiance service it also stages additional (the resolved
// spec.radianceConfig.additionalModels, nil otherwise) and returns the
// rendered config, which the pod template mounts from the ConfigMap
// radianceConfigMapName names; the caller must create that ConfigMap before it
// writes the template. Every other runtime returns nil bytes and no error.
func (r *InferenceServiceReconciler) constructDeploymentForCache(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	draftModel *inferencev1alpha1.Model,
	additional []*inferencev1alpha1.Model,
	replicas int32,
	hfEndpoint string,
	draftHFEndpoint string,
	decision runtimeCachePlan,
) (*appsv1.Deployment, []byte, error) {
	backend := resolveBackend(isvc)

	labels := map[string]string{
		"app":                           isvc.Name,
		"inference.llmkube.dev/model":   model.Name,
		"inference.llmkube.dev/service": isvc.Name,
		"inference.llmkube.dev/runtime": runtimeNameLabel(isvc),
	}

	image := servingImage(isvc, backend, model, r.RuntimeImageOverrides)

	port := backend.DefaultPort()
	if isvc.Spec.ContainerPort != nil {
		port = *isvc.Spec.ContainerPort
	} else if isvc.Spec.Endpoint != nil && isvc.Spec.Endpoint.Port > 0 {
		port = isvc.Spec.Endpoint.Port
	}

	storageConfig, modelPath, draftPath, optInStaging := r.servingStorage(isvc, cache, model, draftModel, backend, hfEndpoint, draftHFEndpoint, decision.sharesWeightsVolume())
	storageConfig, radianceConfig, err := r.radianceStorage(isvc, cache, storageConfig, model, additional, backend, port)
	if err != nil {
		return nil, nil, err
	}
	args := backend.BuildArgs(isvc, model, modelPath, draftPath, port)

	startupProbe, livenessProbe, readinessProbe := backend.BuildProbes(port)
	// Spec-derived probe customization runs before probeOverrides so a user
	// override always wins over what the backend customizes (e.g. the vLLM
	// stall-detecting exec liveness probe, #2020).
	if pc, ok := backend.(ProbeCustomizer); ok {
		pc.CustomizeProbes(isvc, port, startupProbe, livenessProbe, readinessProbe)
	}
	// spec.startupTimeout only widens the budget of the probe the runtime
	// built; handler and period stay the runtime's, and probeOverrides.startup
	// still replaces the probe wholesale below.
	applyStartupTimeout(isvc.Spec.StartupTimeout, startupProbe)
	if isvc.Spec.ProbeOverrides != nil {
		if isvc.Spec.ProbeOverrides.Startup != nil {
			startupProbe = isvc.Spec.ProbeOverrides.Startup
		}
		if isvc.Spec.ProbeOverrides.Liveness != nil {
			livenessProbe = isvc.Spec.ProbeOverrides.Liveness
		}
		if isvc.Spec.ProbeOverrides.Readiness != nil {
			readinessProbe = isvc.Spec.ProbeOverrides.Readiness
		}
	}

	container := corev1.Container{
		Name:  backend.ContainerName(),
		Image: image,
		// spec.imagePullPolicy applies to the runtime container only. The init
		// containers built by servingStorage run operator-chosen images and
		// keep their own policy.
		ImagePullPolicy: isvc.Spec.ImagePullPolicy,
		SecurityContext: inferContainerSecurityContext(isvc),
		// Engines print the fatal error (CUDA init, model load) to the log
		// rather than /dev/termination-log, so fall back to the log tail on
		// error to make terminations self-describing; the driver-compat
		// diagnosis reads its signatures from this message.
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Ports: []corev1.ContainerPort{
			{
				Name:          "http",
				ContainerPort: port,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		VolumeMounts:   storageConfig.volumeMounts,
		StartupProbe:   startupProbe,
		LivenessProbe:  livenessProbe,
		ReadinessProbe: readinessProbe,
	}

	// spec.modelCache.runtimeCache (#2117): one extra mount of the cache
	// volume, or of the runtime cache's own claim (#2635), at the plan's root
	// (the operator's own path, or the user's mountPath, #2636), plus the env
	// that points the runtime's caches there. Nothing is added when the
	// decision declines the request or the pod mounts no cache claim.
	runtimeCacheVolumeMount, runtimeCacheEnv, runtimeCachePrep, runtimeCacheVolumes := r.runtimeCacheRender(isvc, decision, storageConfig, cache)
	runtimeCacheApplied := runtimeCacheVolumeMount != nil
	if runtimeCacheApplied {
		container.VolumeMounts = append(container.VolumeMounts, *runtimeCacheVolumeMount)
	}
	container.VolumeMounts = append(container.VolumeMounts, isvc.Spec.ExtraVolumeMounts...)

	setCommandAndArgs(&container, isvc, backend, args)

	// Staged model paths for opt-in staging, then runtime-generated env vars, then
	// user-specified env vars (user wins on conflict).
	if optInStaging {
		container.Env = append(container.Env, stagedModelEnv(modelPath, storageConfig)...)
	}
	if eb, ok := backend.(EnvBuilder); ok {
		container.Env = append(container.Env, eb.BuildEnv(isvc)...)
	}
	// The runtime-cache env goes after the backend's own env and before the
	// mirror and spec.env appends, so a user entry for one of those names wins.
	container.Env = append(container.Env, runtimeCacheEnv...)
	// Mirror env, then the Hub-offline env, then spec.env: the user's entry for
	// any of these names comes last and wins.
	mirrorEnv, _ := runtimeHFMirrorEnv(backend, isvc, model, hfEndpoint)
	container.Env = append(container.Env, mirrorEnv...)
	container.Env = append(container.Env, hubOfflineEnv(isvc)...)
	if len(isvc.Spec.Env) > 0 {
		container.Env = append(container.Env, isvc.Spec.Env...)
	}

	gpuCount := resolveGPUCount(isvc, model)
	// Resolve the gpuSharing tier to its scheduling mechanism (resource name,
	// toleration key, shared-pool selector). reconcileDeployment already
	// rejected invalid specs before calling this builder, so the error path
	// here falls back to the exclusive defaults the resolution starts from.
	sharing, err := resolveGPUSharing(isvc, model, r.GPUSharingSharedPool)
	if err != nil {
		sharing = gpuSharingResolution{
			resourceName:  gpuResourceNameForSpec(model),
			tolerationKey: gpuTolerationKeyForSpec(model),
		}
	}
	gpuResourceName := sharing.resourceName

	// The Vulkan path requests the generic-device-plugin /dev/dri resource
	// (devic.es/dri-render). The container still needs the host render GID in
	// supplementalGroups to open /dev/dri/renderD128, so the security context
	// injects it only when this service schedules that resource. CUDA and Metal
	// request other resources (or none) and are left untouched (#1560).
	vulkan := gpuResourceName == vulkanDRIResourceName

	container.Resources = buildContainerResources(isvc, model, gpuCount, gpuResourceName)

	// Sized from the memory limit just resolved, so it must follow
	// buildContainerResources.
	shmVolume := devShmVolume(isvc, backend, gpuCount, container.Resources.Limits.Memory())
	if shmVolume != nil {
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: devShmVolumeName, MountPath: devShmPath})
	}

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      isvc.Name,
			Namespace: isvc.Namespace,
			Labels:    labels,
			// Operator labels win over spec.podLabels; spec.podAnnotations win
			// over the operator's annotations, so all of them are recorded.
			Annotations: appliedKeyRecords(isvc.Spec.PodLabels, labels, isvc.Spec.PodAnnotations, nil),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas:             &replicas,
			RevisionHistoryLimit: revisionHistoryLimitOrDefault(isvc.Spec.RevisionHistoryLimit),
			Selector: &metav1.LabelSelector{
				// Selector uses the immutable subset only; the model label
				// is allowed to change when the user edits spec.modelRef
				// and must not be matched on. See #301.
				MatchLabels: deploymentSelectorLabels(isvc),
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      mergePodLabels(labels, isvc.Spec.PodLabels),
					Annotations: buildPodAnnotations(isvc, r.EmitScrapeAnnotations, port),
				},
				Spec: corev1.PodSpec{
					SecurityContext: withRuntimeCacheGroup(
						withRuntimeCacheFSGroupPolicy(
							withPrefetchGroup(inferPodSecurityContext(isvc, r.DefaultFSGroup, r.DRIRenderGID, vulkan), r.DefaultFSGroup, storageConfig.readsPrefetchedCache),
							runtimeCacheApplied),
						resolvedCacheFSGroup(isvc, r.DefaultFSGroup), runtimeCacheApplied),
					AutomountServiceAccountToken:  resolveAutomountServiceAccountToken(isvc, r.NetworkIsolation),
					InitContainers:                storageConfig.initContainers,
					Containers:                    []corev1.Container{container},
					Volumes:                       storageConfig.volumes,
					PriorityClassName:             r.resolvePriorityClassName(isvc),
					RuntimeClassName:              isvc.Spec.RuntimeClassName,
					SchedulerName:                 isvc.Spec.SchedulerName,
					TerminationGracePeriodSeconds: isvc.Spec.TerminationGracePeriodSeconds,
					ImagePullSecrets:              isvc.Spec.ImagePullSecrets,
					EnableServiceLinks:            resolveEnableServiceLinks(backend),
					ResourceClaims:                modelResourceClaims(model),
				},
			},
		},
	}
	deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, runtimeCacheVolumes...)
	deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, isvc.Spec.ExtraVolumes...)
	configureSGLangAPIKey(deployment, isvc)
	if shmVolume != nil {
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, *shmVolume)
	}
	// Appended last so it runs after the model cache is prepared and the
	// weights are staged.
	if runtimeCachePrep != nil {
		deployment.Spec.Template.Spec.InitContainers = append(deployment.Spec.Template.Spec.InitContainers, *runtimeCachePrep)
	}
	// After every staging and cache-prep init container, so the page cache
	// they filled is dropped immediately before the engine starts.
	if prep, ok := tensorFoldMemoryPrepInitContainer(isvc, r.InitContainerImage); ok {
		deployment.Spec.Template.Spec.InitContainers = append(deployment.Spec.Template.Spec.InitContainers, prep)
	}
	if prep, ok := dluthMemoryPrepInitContainer(isvc, r.InitContainerImage); ok {
		deployment.Spec.Template.Spec.InitContainers = append(deployment.Spec.Template.Spec.InitContainers, prep)
	}

	// GPU-only scheduling: the device taint toleration and the shared-pool
	// selector. Both are meaningless without a GPU request, so they stay gated.
	var gpuTolerations []corev1.Toleration
	gpuNodeSelector := map[string]string{}

	if gpuCount > 0 {
		gpuTolerations = []corev1.Toleration{
			{
				// Keyed off the sharing-resolved name so a partitioned pod
				// tolerates the MIG resource's taint, not the whole-GPU one.
				Key:      sharing.tolerationKey,
				Operator: corev1.TolerationOpEqual,
				Value:    "present",
				Effect:   corev1.TaintEffectNoSchedule,
			},
		}

		// The pool label steers shared pods away from exclusive nodes that
		// advertise the same extended resource.
		for k, v := range sharing.nodeSelector {
			gpuNodeSelector[k] = v
		}
	}

	// The user's own nodeSelector and tolerations are general pod-scheduling
	// passthrough with no GPU semantics, so they apply to EVERY service.
	//
	// They used to live inside the gpuCount > 0 branch above, which meant a CPU
	// or Vulkan-served model silently got neither: the field was accepted,
	// stored, visible in `kubectl get isvc -o yaml`, and dropped (#1503). The
	// pod then scheduled anywhere, and the scheduler's failure message named
	// nodes the user had never asked for. TopologySpreadConstraints and Affinity
	// just below were already unconditional for exactly this reason.
	//
	// GPU-specific entries go first so the user's win on key conflict, matching
	// the previous behaviour for GPU workloads.
	tolerations := append([]corev1.Toleration{}, gpuTolerations...)
	tolerations = append(tolerations, isvc.Spec.Tolerations...)
	if len(tolerations) > 0 {
		deployment.Spec.Template.Spec.Tolerations = tolerations
	}

	if len(gpuNodeSelector) > 0 || len(isvc.Spec.NodeSelector) > 0 {
		nodeSelector := make(map[string]string, len(gpuNodeSelector)+len(isvc.Spec.NodeSelector))
		for k, v := range gpuNodeSelector {
			nodeSelector[k] = v
		}
		for k, v := range isvc.Spec.NodeSelector {
			nodeSelector[k] = v
		}
		deployment.Spec.Template.Spec.NodeSelector = nodeSelector
	}

	// DRA pods get their scheduling fields from the unconditional merge above
	// (GPU toleration when count > 0, shared-pool selector, user entries last):
	// the claim drives placement, not the pod spec, but a GPU-tainted node
	// still needs the toleration (#2061).
	//
	// Applied once, after the merge, so the DRA answer wins over the GPU
	// device-plugin one; resolveRolloutStrategy is the single authority for it.
	if strategy, _ := resolveRolloutStrategy(isvc, model); strategy.Type != "" {
		deployment.Spec.Strategy = strategy
	}

	// TopologySpreadConstraints and Affinity are general pod-scheduling
	// passthrough (not GPU-specific), so apply them regardless of the GPU/DRA
	// path above — e.g. soft-spreading model servers one-per-node.
	if len(isvc.Spec.TopologySpreadConstraints) > 0 {
		deployment.Spec.Template.Spec.TopologySpreadConstraints = isvc.Spec.TopologySpreadConstraints
	}
	if isvc.Spec.Affinity != nil {
		deployment.Spec.Template.Spec.Affinity = isvc.Spec.Affinity
	}

	applyArchAffinity(deployment, backend, isvc, r.RuntimeImageOverrides)

	return deployment, radianceConfig, nil
}

// applyArchAffinity applies architecture-aware placement (#1479). When the
// operator chose the image (neither spec.image nor a fleet runtimeImages
// override for the backend is set) and the backend declares a non-empty set of
// supported architectures, it constrains the pod to nodes of those
// architectures via a kubernetes.io/arch nodeAffinity. A user-chosen image
// bypasses this entirely, whether it arrives as spec.image or as a fleet-wide
// override: LLMKube cannot know what either supports and must not guess.
func applyArchAffinity(deployment *appsv1.Deployment, backend RuntimeBackend, isvc *inferencev1alpha1.InferenceService, overrides map[string]string) {
	if isvc.Spec.Image != "" || overrides[runtimeImageOverrideKey(backend)] != "" {
		return
	}
	if archs := backend.SupportedArchitectures(); len(archs) > 0 {
		applyArchNodeAffinity(deployment, archs)
	}
}

// applyArchNodeAffinity restricts scheduling to nodes whose architecture is in
// archs, ANDing that requirement into whatever nodeAffinity is already present.
//
// nodeSelectorTerms are ORed and the matchExpressions within a single term are
// ANDed, so the architecture requirement has to go *into* each existing term.
// Appending a term of its own would widen placement instead of narrowing it:
// the user's spec.affinity would become one of two alternatives and the pod
// could schedule on any node of the right architecture, ignoring their pin
// (#1583). preferredDuringScheduling is deliberately untouched, since it
// expresses a preference rather than a constraint.
func applyArchNodeAffinity(deployment *appsv1.Deployment, archs []string) {
	values := make([]string, 0, len(archs))
	for _, a := range archs {
		if a != "" {
			values = append(values, a)
		}
	}
	if len(values) == 0 {
		return
	}
	req := corev1.NodeSelectorRequirement{
		Key:      corev1.LabelArchStable,
		Operator: corev1.NodeSelectorOpIn,
		Values:   values,
	}

	// Deep-copy before mutating: the pod spec's Affinity is assigned straight
	// from isvc.Spec.Affinity, so editing terms in place would write into the
	// cached InferenceService and re-append this requirement on every reconcile.
	affinity := deployment.Spec.Template.Spec.Affinity.DeepCopy()
	if affinity == nil {
		affinity = &corev1.Affinity{}
	}
	if affinity.NodeAffinity == nil {
		affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	if affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{}
	}

	selector := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(selector.NodeSelectorTerms) == 0 {
		// No terms means every node qualifies, so the requirement stands alone
		// as the only term. This still narrows rather than widens.
		selector.NodeSelectorTerms = []corev1.NodeSelectorTerm{
			{MatchExpressions: []corev1.NodeSelectorRequirement{req}},
		}
	} else {
		for i := range selector.NodeSelectorTerms {
			selector.NodeSelectorTerms[i].MatchExpressions = append(
				selector.NodeSelectorTerms[i].MatchExpressions, req)
		}
	}
	deployment.Spec.Template.Spec.Affinity = affinity
}

// modelResourceClaims safely extracts DRA resource claims from the model spec.
// Returns nil if the model has no GPU hardware or no resource claims configured.
func modelResourceClaims(model *inferencev1alpha1.Model) []corev1.PodResourceClaim {
	if model.Spec.Hardware != nil && model.Spec.Hardware.GPU != nil {
		return model.Spec.Hardware.GPU.ResourceClaims
	}
	return nil
}

// effectiveMemory returns the memory request and limit the container gets,
// both nil when the service sets no memory. The request is driven by
// whichever of hostMemory/memory wins. ParseQuantity, not MustParse: a panic
// here takes the controller down for every workload rather than failing the
// one object at fault. memoryLimit, when given, decouples the ceiling from the
// reservation so a workload can burst above what it permanently reserves
// (#1763); unset keeps limit == request, so the #1724 protection (an unbounded
// container takes the node NotReady instead of being OOM-killed) still holds.
// A limit below the request is a pod the kubelet refuses to admit, so it is
// ignored rather than applied. The TensorFold backend derives its CUDA cap
// from the same limit, so the two cannot drift.
func effectiveMemory(isvc *inferencev1alpha1.InferenceService) (request, limit *resource.Quantity) {
	r := isvc.Spec.Resources
	if r == nil {
		return nil, nil
	}
	if r.HostMemory != "" {
		if q, err := resource.ParseQuantity(r.HostMemory); err == nil {
			request = &q
		}
	} else if r.Memory != "" {
		if q, err := resource.ParseQuantity(r.Memory); err == nil {
			request = &q
		}
	}
	if request == nil {
		return nil, nil
	}
	limit = request
	if r.MemoryLimit != "" {
		if q, err := resource.ParseQuantity(r.MemoryLimit); err == nil && q.Cmp(*request) >= 0 {
			limit = &q
		}
	}
	return request, limit
}

// buildContainerResources assembles the ResourceRequirements for the inference
// container, handling the device-plugin GPU limit path, DRA resource claims,
// and user-supplied CPU / memory requests.
func buildContainerResources(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model, gpuCount int32, gpuResourceName corev1.ResourceName) corev1.ResourceRequirements {
	var res corev1.ResourceRequirements

	// With DRA claims the claims allocate the GPUs, so no device-plugin limit:
	// on a DRA-only cluster nodes advertise no nvidia.com/gpu capacity and the
	// limit alone made the pod unschedulable (#2059). gpuCount still sizes the
	// runtime (tensor parallelism, memory flags) on that path. External
	// consumers (llmkube-kueue) make the same call through apiutil.UsesDRAClaims.
	if gpuCount > 0 && !apiutil.UsesDRAClaims(model) {
		res.Limits = corev1.ResourceList{
			gpuResourceName: resource.MustParse(fmt.Sprintf("%d", gpuCount)),
		}
	} else if gpuCount == 0 && apiutil.IsNPU(model) && !apiutil.UsesDRAClaims(model) {
		// An npu Model asks for one device and no GPU count, so the device
		// plugin mounts /dev/accel instead of a hand-wired hostPath. The GPU
		// count stays 0, so nothing GPU-only (runtime GPU flags, the GPU
		// toleration, the Vulkan render group, GPU quota) applies to it.
		res.Limits = corev1.ResourceList{gpuResourceName: resource.MustParse("1")}
	}

	for _, claim := range modelResourceClaims(model) {
		res.Claims = append(res.Claims, corev1.ResourceClaim{Name: claim.Name})
	}

	if isvc.Spec.Resources != nil {
		if res.Limits == nil {
			res.Limits = corev1.ResourceList{}
		}
		if res.Requests == nil {
			res.Requests = corev1.ResourceList{}
		}
		if isvc.Spec.Resources.CPU != "" {
			res.Requests[corev1.ResourceCPU] = resource.MustParse(isvc.Spec.Resources.CPU)
		}
		// Request AND limit: the limit is what keeps an overrun charged to this
		// pod (see effectiveMemory).
		if memoryQ, limitQ := effectiveMemory(isvc); memoryQ != nil {
			res.Requests[corev1.ResourceMemory] = *memoryQ
			res.Limits[corev1.ResourceMemory] = *limitQ
		}
		// Request AND limit. The request is what the scheduler reserves, so it
		// stops placing further pods on a node this download is about to fill.
		// The limit is what keeps an overrun charged to this pod: without one
		// the node crosses its DiskPressure threshold instead and eviction
		// proceeds by QoS class, which can remove unrelated workloads first.
		// ParseQuantity, not MustParse: a CRD pattern rejects malformed values at
		// admission, but MustParse panics, and a panic here takes the controller
		// down for every workload rather than failing the one object at fault.
		// Not worth that blast radius to save an error check.
		if isvc.Spec.Resources.EphemeralStorage != "" {
			if q, err := resource.ParseQuantity(isvc.Spec.Resources.EphemeralStorage); err == nil {
				res.Requests[corev1.ResourceEphemeralStorage] = q
				res.Limits[corev1.ResourceEphemeralStorage] = q
			}
		}
	}

	return res
}

// ParseRuntimeImageOverrides parses the --runtime-images flag value
// ("runtime=image[,runtime=image...]", keys llamacpp|vllm|sglang|tgi) into
// the override map consumed by resolveRuntimeImage. Empty input means no
// overrides. Exported for cmd/main.go.
func ParseRuntimeImageOverrides(flagValue string) (map[string]string, error) {
	flagValue = strings.TrimSpace(flagValue)
	if flagValue == "" {
		return nil, nil
	}
	valid := map[string]bool{"llamacpp": true, "vllm": true, "sglang": true, "tgi": true, "dluth": true}
	overrides := map[string]string{}
	for _, pair := range strings.Split(flagValue, ",") {
		key, img, found := strings.Cut(strings.TrimSpace(pair), "=")
		key = strings.ToLower(strings.TrimSpace(key))
		img = strings.TrimSpace(img)
		if !found || key == "" || img == "" {
			return nil, fmt.Errorf("invalid --runtime-images entry %q (expected runtime=image)", pair)
		}
		if !valid[key] {
			return nil, fmt.Errorf("invalid --runtime-images runtime %q (valid: llamacpp, vllm, sglang, tgi, dluth)", key)
		}
		overrides[key] = img
	}
	return overrides, nil
}

// defaultRevisionHistoryLimit is how many old ReplicaSets LLMKube-managed
// Deployments keep when the user does not set one. The operator reconciles
// these Deployments, so `kubectl rollout undo` is reverted on the next
// reconcile and the Kubernetes default of 10 only accumulates dead ReplicaSets.
const defaultRevisionHistoryLimit int32 = 3

// revisionHistoryLimitOrDefault returns a copy of the user-set limit (0 is a
// valid user choice and is kept), or the LLMKube default when unset.
func revisionHistoryLimitOrDefault(limit *int32) *int32 {
	v := defaultRevisionHistoryLimit
	if limit != nil {
		v = *limit
	}
	return &v
}

// withPrefetchGroup adds the group the prefetch Job writes the cache as
// (--default-fsgroup) to the supplemental groups of a pod that reads a
// prefetched cache, unless the pod already runs in it (#2450).
//
// The Job has no InferenceService behind it: it writes as the init image's
// user in the operator's default group, and its prep hands the cache root to
// that group. A prefetched pod mounts the claim read-only unless the runtime
// cache is enabled, so the kubelet does not apply the pod's own fsGroup to it
// (with the runtime cache it sets OnRootMismatch, see
// withRuntimeCacheFSGroupPolicy), and a service with its own
// podSecurityContext could not enter the root whenever the Job was the last to
// set its owner (its other, read-write pods hand the root back to the
// service's group, so the failure came and went). The group is added on a
// copy: the InferenceService's spec is never changed. A default fsGroup of 0
// (disabled, the OpenShift preset) adds nothing: the prep then hands the root
// to group 0, which such a platform's arbitrary uids already run under.
func withPrefetchGroup(psc *corev1.PodSecurityContext, defaultFSGroup int64, readsPrefetchedCache bool) *corev1.PodSecurityContext {
	if !readsPrefetchedCache || defaultFSGroup <= 0 {
		return psc
	}
	return withSupplementalGroup(psc, defaultFSGroup)
}

// withRuntimeCacheGroup adds the group runtime-cache-prep hands the per-service
// directory to, so a serving container whose own podSecurityContext sets no
// fsGroup can write the directory the operator created for it (#2117). The
// group is the resolved fsGroup the prep chowns to, never a guessed uid: images
// that set USER, and OpenShift's allocated uids, run under groups the operator
// cannot name. The spec is never changed. A resolved group of 0 or less adds
// nothing: the prep then chowns to the downloader's uid with group 0, which
// such a platform's processes already run under.
func withRuntimeCacheGroup(psc *corev1.PodSecurityContext, resolvedFSGroup int64, runtimeCacheApplied bool) *corev1.PodSecurityContext {
	if !runtimeCacheApplied || resolvedFSGroup <= 0 {
		return psc
	}
	return withSupplementalGroup(psc, resolvedFSGroup)
}

// withSupplementalGroup returns a copy of psc carrying group in its
// supplemental groups, or psc unchanged when it is already in group through
// fsGroup, runAsGroup or supplementalGroups.
func withSupplementalGroup(psc *corev1.PodSecurityContext, group int64) *corev1.PodSecurityContext {
	if psc == nil {
		return psc
	}
	inGroup := func(g *int64) bool { return g != nil && *g == group }
	if inGroup(psc.FSGroup) || inGroup(psc.RunAsGroup) || slices.Contains(psc.SupplementalGroups, group) {
		return psc
	}
	out := psc.DeepCopy()
	out.SupplementalGroups = append(out.SupplementalGroups, group)
	return out
}

// withRuntimeCacheFSGroupPolicy sets fsGroupChangePolicy on the pod's copy of
// the effective security context when the runtime cache is applied and that
// context sets an fsGroup but no policy. The runtime cache mounts the claim
// writable, so kubelet's default (Always) would re-own every entry on every
// pod start; the prep (under --model-cache-prep=never, kubelet's own fsGroup
// pass) keeps the volume root at the fsGroup, so OnRootMismatch is enough
// (#2058). A policy the user set is kept as written, and the
// InferenceService's spec is never changed.
func withRuntimeCacheFSGroupPolicy(psc *corev1.PodSecurityContext, runtimeCacheApplied bool) *corev1.PodSecurityContext {
	if !runtimeCacheApplied || psc == nil || psc.FSGroup == nil || psc.FSGroupChangePolicy != nil {
		return psc
	}
	out := psc.DeepCopy()
	out.FSGroupChangePolicy = fsGroupChangeOnRootMismatch()
	return out
}
