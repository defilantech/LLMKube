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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

// Where the containers that stage, verify and prepare a model come from
// (--model-downloader). "shell" is the generated curl script on
// --init-container-image, the unchanged default; "go" is /manager fetch on the
// operator image, one modelfetch.Plan per invocation on the command line.
const (
	ModelDownloaderShell = "shell"
	ModelDownloaderGo    = "go"
)

// DefaultGoDownloaderUser is the uid the operator image runs as (the
// Dockerfile's USER 65532:65532). Go mode runs the downloader as that image's
// own user, so there is no per-image override the way --init-container-user
// exists for a mirrored curl image.
const DefaultGoDownloaderUser int64 = 65532

// operatorManagerBinary is the operator image's entrypoint, the parent of
// every subcommand the generated pods run.
const operatorManagerBinary = "/manager"

// modelCacheMount is the path the model cache volume is mounted at, in the
// serving container and in every container that writes it.
const modelCacheMount = "/models"

// ModelDownloaderImageFor validates --model-downloader and
// --model-downloader-image and returns the image the downloader containers run:
// empty for shell, which uses --init-container-image.
func ModelDownloaderImageFor(mode, image string) (string, error) {
	switch mode {
	case ModelDownloaderShell:
		return "", nil
	case ModelDownloaderGo:
		if image == "" {
			return "", errors.New("--model-downloader=go needs --model-downloader-image, an image containing /manager fetch (the operator image)")
		}
		return image, nil
	}
	return "", fmt.Errorf("--model-downloader must be %q or %q, got %q",
		ModelDownloaderShell, ModelDownloaderGo, mode)
}

// resolveDownloaderMode maps an unset mode to the default (shell), so a
// reconciler built without the field (a test literal, or any embedding that
// constructs one by hand) renders what it rendered before the setting existed.
func resolveDownloaderMode(mode string) string {
	if mode == ModelDownloaderGo {
		return ModelDownloaderGo
	}
	return ModelDownloaderShell
}

// storageDownloaderOptions is how one storage config is rendered: which mode,
// the image Go mode runs, and whether this pod is a prefetch stager (the shell
// passes that as LLMKUBE_PREFETCH_STAGER).
type storageDownloaderOptions struct {
	mode           string
	image          string
	prefetchStager bool
}

func (o storageDownloaderOptions) isGo() bool {
	return resolveDownloaderMode(o.mode) == ModelDownloaderGo
}

// storageDownloaderOptions returns the options a serving pod's storage is
// rendered with.
func (r *InferenceServiceReconciler) storageDownloaderOptions(prefetchStager bool) storageDownloaderOptions {
	return storageDownloaderOptions{mode: r.ModelDownloader, image: r.ModelDownloaderImage, prefetchStager: prefetchStager}
}

// storageDownloaderOptions returns the options a prefetch Job's storage is
// rendered with.
func (r *ModelReconciler) storageDownloaderOptions(prefetchStager bool) storageDownloaderOptions {
	return storageDownloaderOptions{mode: r.ModelDownloader, image: r.ModelDownloaderImage, prefetchStager: prefetchStager}
}

// buildStorageConfig is the one storage entry point. Shell mode is
// buildModelStorageConfig, which takes no mode parameter at all, so
// --model-downloader cannot move a shell pod.
//
// In Go mode the plan is the only channel for internal state. No CACHE_DIR,
// MODEL_* or LLMKUBE_* variable is emitted, so a Model's sourceSecretRef (which
// still arrives through EnvFrom, for credentials) cannot spoof the cache
// directory or the prefetch-stager flag.
func buildStorageConfig(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, namespace string, useCache bool, cacheMode string, caCertConfigMap string, initContainerImage string, defaultFSGroup int64, prep string, initContainerUser int64, allowedHostPathRoots []string, hfEndpoint string, opts storageDownloaderOptions) (cfg modelStorageConfig) {
	if !opts.isGo() {
		return buildModelStorageConfig(model, isvc, cache, namespace, useCache, cacheMode, caCertConfigMap, initContainerImage, defaultFSGroup, prep, initContainerUser, allowedHostPathRoots, hfEndpoint)
	}
	// Stamp crash diagnostics on whatever the branches below return. Done
	// once here rather than at each construction site so a future storage
	// path cannot be added without it (#1437). The shell path stamps in
	// buildModelStorageConfig for the same reason.
	defer func() { applyInitContainerDiagnostics(cfg.initContainers) }()
	// Host-path allowlist gate (GHSA-jw3m-8q7m-f35r), belt-and-suspenders to
	// the upfront check in the InferenceService reconcile: a local source
	// outside the allowed roots must never yield a HostPathVolumeSource, even
	// if a future caller forgets the reconcile-time validation. Fail loudly
	// with an init container that exits instead of silently serving nothing.
	if err := validateLocalSourceAllowed(model.Spec.Source, allowedHostPathRoots); err != nil {
		return disallowedLocalSourceStorageConfigGo(opts)
	}
	// Source validation belongs at the download boundary: runtime arg builders
	// also resolve staged paths without needing the original download source.
	if hasMultiFileStaging(model) {
		if err := validateExplicitFileSources(model); err != nil {
			return invalidFileSetStorageConfigGo(opts)
		}
	}
	if isPVCSource(model.Spec.Source) {
		return buildPVCStorageConfigGo(model, isvc, opts)
	}
	// OCI sources are pre-staged and read-only too, but delivered by a
	// Kubernetes ImageVolume rather than a user PVC (#1379). Dispatched here,
	// before the cache paths, so an oci:// model never gets a downloader init
	// container or a cache PVC.
	if isOCISource(model.Spec.Source) {
		return buildOCIStorageConfigGo(model, opts)
	}
	if useCache {
		return buildCachedStorageConfigGo(model, isvc, cache, cacheMode, caCertConfigMap, defaultFSGroup, prep, hfEndpoint, opts)
	}
	return buildEmptyDirStorageConfigGo(model, isvc, cache, namespace, caCertConfigMap, hfEndpoint, opts)
}

// goDownloaderSecurityContext is the security context every Go-mode downloader
// and verify container runs under. It inherits runAsUser/runAsGroup from the
// InferenceService's podSecurityContext when it sets them and leaves both unset
// otherwise, so OpenShift's restricted-v2 SCC still assigns a uid from the
// namespace range; pinning 65532 here would get every such pod rejected.
func goDownloaderSecurityContext(isvc *inferencev1alpha1.InferenceService) *corev1.SecurityContext {
	sc := &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		ReadOnlyRootFilesystem:   boolPtr(true),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		},
	}
	if isvc != nil && isvc.Spec.PodSecurityContext != nil {
		if isvc.Spec.PodSecurityContext.RunAsUser != nil {
			sc.RunAsUser = isvc.Spec.PodSecurityContext.RunAsUser
		}
		if isvc.Spec.PodSecurityContext.RunAsGroup != nil {
			sc.RunAsGroup = isvc.Spec.PodSecurityContext.RunAsGroup
		}
	}
	return sc
}

// restrictedPrefetchSecurityContextGo is restrictedPrefetchSecurityContext for
// a Go-mode prefetch Job. The downloader image's USER is numeric, so the
// explicit runAsUser keeps runAsNonRoot satisfiable, and the root filesystem
// stays read-only as it is in every other Go-mode container.
func restrictedPrefetchSecurityContextGo(uid int64) *corev1.SecurityContext {
	sc := restrictedPrefetchSecurityContext(uid)
	sc.ReadOnlyRootFilesystem = boolPtr(true)
	return sc
}

// fetchPlan returns the plan a Go-mode container carries, or nil when the
// container is not one of ours. Two consumers read it: prefetchWriteTarget and
// prefetchJobIsStager. Both scan the container rather than a Job field because
// the API server drops podReplacementPolicy for older control planes (#2252).
func fetchPlan(c corev1.Container) *modelfetch.Plan {
	for i, arg := range c.Args {
		if rest, ok := strings.CutPrefix(arg, "--plan="); ok {
			return decodePlan([]byte(rest))
		}
		if arg == "--plan" && i+1 < len(c.Args) {
			return decodePlan([]byte(c.Args[i+1]))
		}
	}
	return nil
}

// decodePlan unmarshals a rendered plan, or nil when it is not one.
func decodePlan(data []byte) *modelfetch.Plan {
	plan := &modelfetch.Plan{}
	if err := json.Unmarshal(data, plan); err != nil {
		return nil
	}
	return plan
}

// renderPlanArg renders a plan as the argument /manager fetch reads. It cannot fail:
// Plan carries only strings, integers and slices of them.
func renderPlanArg(plan modelfetch.Plan) string {
	data, _ := json.Marshal(plan)
	return string(data)
}

// fetchContainer is one /manager fetch invocation.
func fetchContainer(name, image string, plan modelfetch.Plan, envFrom []corev1.EnvFromSource, mounts []corev1.VolumeMount, sc *corev1.SecurityContext) corev1.Container {
	return corev1.Container{
		Name:            name,
		Image:           image,
		Command:         []string{operatorManagerBinary, "fetch"},
		Args:            []string{"--plan", renderPlanArg(plan)},
		EnvFrom:         envFrom,
		VolumeMounts:    mounts,
		SecurityContext: sc,
	}
}

// goCachePrepContainer is the root-run prep in Go mode: the same uid, group,
// path and mode the shell command sets, performed by the fetch binary instead
// of an exec'd chown.
func goCachePrepContainer(image string, resolvedFSGroup, ownerUID int64, mounts []corev1.VolumeMount) corev1.Container {
	plan := modelfetch.Plan{Mode: modelfetch.ModeCachePrep, PrepPath: modelCacheMount}
	if resolvedFSGroup > 0 {
		plan.PrepFSGroup = resolvedFSGroup
	} else {
		plan.PrepOwnerUID = ownerUID
	}
	return corev1.Container{
		Name:            "model-cache-prep",
		Image:           image,
		Command:         []string{operatorManagerBinary, "fetch"},
		Args:            []string{"--plan", renderPlanArg(plan)},
		VolumeMounts:    mounts,
		SecurityContext: cachePrepSecurityContext(),
	}
}

// goDoneContainer is the prefetch Job's completion container.
func goDoneContainer(image string) corev1.Container {
	return corev1.Container{
		Name:            "prefetch-done",
		Image:           image,
		Command:         []string{operatorManagerBinary, "fetch"},
		Args:            []string{"--plan", renderPlanArg(modelfetch.Plan{Mode: modelfetch.ModeDone})},
		SecurityContext: restrictedPrefetchSecurityContextGo(DefaultGoDownloaderUser),
	}
}

// goFailContainer is a container that prints message and exits non-zero, the
// Go-mode form of the fail-closed `sh -c echo ...; exit 1` init containers.
func goFailContainer(image, message string, mounts []corev1.VolumeMount) corev1.Container {
	return corev1.Container{
		Name:            "model-downloader",
		Image:           image,
		Command:         []string{operatorManagerBinary, "fetch"},
		Args:            []string{"--plan", renderPlanArg(modelfetch.Plan{Mode: modelfetch.ModeFail, FailMessage: message})},
		VolumeMounts:    mounts,
		SecurityContext: goDownloaderSecurityContext(nil),
	}
}

// shellInitMounts returns the mounts the shell builder gave one of its init
// containers. The Go container reuses them, so a volume the shell adds (the
// host model, the CA bundle) cannot be missing here.
func shellInitMounts(cfg modelStorageConfig, name string) []corev1.VolumeMount {
	for _, c := range cfg.initContainers {
		if c.Name == name {
			return c.VolumeMounts
		}
	}
	return nil
}

// goSourceKind maps a source onto the branch the fetch binary takes, from the
// same predicates the generated shell is built with.
func goSourceKind(source, hfEndpoint string) string {
	switch {
	case isLocalModelSource(source):
		return modelfetch.SourceKindLocal
	case isS3Source(source):
		return modelfetch.SourceKindS3
	case isHFAuthSourceForEndpoint(source, hfEndpoint):
		return modelfetch.SourceKindHF
	}
	return modelfetch.SourceKindHTTP
}

// goCADirectory is the directory a Go-mode plan trusts extra CAs from, or ""
// when the operator has none configured. The downloader mounts the same
// ConfigMap at this path that the shell path concatenates into a bundle.
func goCADirectory(caCertConfigMap string) string {
	if caCertConfigMap == "" {
		return ""
	}
	return "/custom-certs"
}

// goSingleFilePlan is a one-file stage plan. Source is the raw spec.source,
// which is what the generated shell exports as MODEL_SOURCE; DestPath and
// CacheDir are the same paths the shell would name.
func goSingleFilePlan(model *inferencev1alpha1.Model, cacheDir, destPath string, useCache, prefetchStager bool, hfEndpoint, caCertConfigMap string) modelfetch.Plan {
	plan := modelfetch.Plan{
		Mode:           modelfetch.ModeStage,
		UseCache:       useCache,
		Source:         model.Spec.Source,
		SourceKind:     goSourceKind(model.Spec.Source, hfEndpoint),
		DestPath:       destPath,
		SHA256:         strings.ToLower(model.Spec.SHA256),
		RefreshPolicy:  model.Spec.RefreshPolicy,
		PrefetchStager: prefetchStager,
		CADirectory:    goCADirectory(caCertConfigMap),
	}
	if useCache {
		plan.CacheDir = cacheDir
	}
	return plan
}

// goMultiFilePlan is a staging plan for spec.files / spec.mmproj. It is built
// from the same StagingPlan, base and digest map as stagingDownloadConfig, so
// each file's URL and auth are the ones the shell's MODEL_DOWNLOADS line names.
//
// S3 branching covers both shapes: a single-source set (no explicit sources)
// takes the shell's bucket-and-prefix join, and a mixed set — one file
// carrying its own URL, or a spec.fileDestinations rename onto an S3 base —
// hands every file its own s3:// URL, exactly as the shell manifest does.
func goMultiFilePlan(model *inferencev1alpha1.Model, staging *StagingPlan, base, cacheDir string, useCache, prefetchStager bool, hfEndpoint, caCertConfigMap string) modelfetch.Plan {
	digests := make(map[string]inferencev1alpha1.SHA256Digest, len(model.Spec.FileSHA256))
	for entry, digest := range model.Spec.FileSHA256 {
		// Keyed by destination, as the shell digest map is: a renamed file's
		// digest rides the destination the plan names (#2654).
		digests[stagedNameFor(model, entry)] = digest
	}
	plan := modelfetch.Plan{
		Mode:           modelfetch.ModeStage,
		UseCache:       useCache,
		CacheDir:       cacheDir,
		Source:         base,
		SourceKind:     modelfetch.SourceKindHTTP,
		RefreshPolicy:  model.Spec.RefreshPolicy,
		PrefetchStager: prefetchStager,
		HasFileSHA256:  len(digests) > 0,
		CADirectory:    goCADirectory(caCertConfigMap),
	}
	if len(staging.Sources) == 0 && isS3Source(base) {
		plan.SourceKind = modelfetch.SourceKindS3
	}
	if stagesConcurrently(model) {
		plan.Concurrency = int(model.Spec.DownloadConcurrency)
		if limit := model.Spec.DownloadMaxInFlightSize; limit != "" {
			if q, err := resource.ParseQuantity(limit); err == nil && q.Value() > 0 {
				plan.MaxInFlightBytes = q.Value()
			}
		}
	}
	bucket, prefix, s3Err := parseS3Source(base)
	// A mixed set takes the shell's per-file path, which hands every file a URL
	// and strips the scheme at fetch time. A set whose files all come from the
	// base takes the shell's single-source path, which joins bucket and prefix
	// as "${S3_PREFIX}/$rel". A spec.fileDestinations rename is mixed: its
	// source path is no longer the destination the base would serve.
	mixed := len(staging.Sources) > 0
	plan.Files = make([]modelfetch.FileSpec, 0, len(staging.Files))
	for _, name := range staging.Files {
		spec := modelfetch.FileSpec{Path: name, Auth: modelfetch.AuthPlain}
		source := staging.Sources[name]
		// fetchURL resolves a renamed entry's source path against base, so the
		// plan names the same URL the shell manifest would.
		effective := staging.fetchURL(name, base)
		// The URL the downloader fetches: an absolute source as-is, a
		// repo-relative rename joined against base, and "" when the base
		// serves the file — the single-source path joins it at fetch time,
		// as the shell's loop does.
		urlOut := source
		if source != "" && !strings.Contains(source, "://") {
			urlOut = effective
		}
		switch {
		case isS3Source(effective):
			spec.Auth = modelfetch.AuthS3
			switch {
			case mixed:
				// TrimRight already removed the base's trailing slash, and
				// modelfetch validates the scheme exactly, so rebuild it rather
				// than trusting an explicit source's spelling.
				spec.URL = "s3://" + effective[len("s3://"):]
			case s3Err == nil:
				// The shell builds "${S3_BUCKET}/${S3_PREFIX:+${S3_PREFIX}/}$rel".
				key := name
				if prefix != "" {
					key = prefix + "/" + name
				}
				spec.URL = "s3://" + bucket + "/" + key
				spec.S3Bucket = bucket
				spec.S3Key = key
			default:
				// An s3 source the shell cannot address either: keep the URL it
				// would form, so the two modes fail the same way.
				spec.Auth = modelfetch.AuthPlain
				spec.URL = effective
			}
		case isHFAuthSourceForEndpoint(effective, hfEndpoint):
			spec.Auth = modelfetch.AuthHF
			spec.URL = urlOut
		default:
			spec.URL = urlOut
		}
		spec.SHA256 = strings.ToLower(string(digests[name]))
		plan.Files = append(plan.Files, spec)
	}
	return plan
}

// goVerifyPVCPlan checks a pre-staged pvc:// artifact in place.
func goVerifyPVCPlan(model *inferencev1alpha1.Model, destPath string) modelfetch.Plan {
	return modelfetch.Plan{
		Mode:     modelfetch.ModeVerifyPVC,
		DestPath: destPath,
		SHA256:   strings.ToLower(model.Spec.SHA256),
	}
}

// goVerifyPrefetchPlan checks every file a prefetch Job staged, and the primary
// file's digest when the Job did not check it.
func goVerifyPrefetchPlan(model *inferencev1alpha1.Model, cacheDir, destPath string, files []string, digest string) modelfetch.Plan {
	plan := modelfetch.Plan{
		Mode:      modelfetch.ModeVerifyPrefetch,
		CacheDir:  cacheDir,
		DestPath:  destPath,
		ModelName: model.Name,
		SHA256:    digest,
		Files:     make([]modelfetch.FileSpec, 0, len(files)),
	}
	for _, name := range files {
		plan.Files = append(plan.Files, modelfetch.FileSpec{Path: name})
	}
	return plan
}

// withGoInitContainers replaces a config's init containers with the Go-mode
// ones, keeping the volume and path skeleton its shell builder produced.
func withGoInitContainers(cfg modelStorageConfig, containers ...corev1.Container) modelStorageConfig {
	cfg.initContainers = containers
	return cfg
}

// stagingErrorMessage is the fail-closed line for a Model whose spec.files
// cannot be planned. It is the message the shell containers print, built here
// without a shell.
func stagingErrorMessage(err error, model *inferencev1alpha1.Model) string {
	if errors.Is(err, errStagedFilesNotCurrent) {
		return fmt.Sprintf(msgStagedFilesNotCurrent, model.Name, model.Name)
	}
	return msgInvalidFileSet
}

// disallowedLocalSourceStorageConfigGo is disallowedLocalSourceStorageConfig
// with a Go-mode fail-closed container.
func disallowedLocalSourceStorageConfigGo(opts storageDownloaderOptions) modelStorageConfig {
	cfg := disallowedLocalSourceStorageConfig(opts.image)
	return withGoInitContainers(cfg, goFailContainer(opts.image, msgSourceNotAllowed, shellInitMounts(cfg, "model-downloader")))
}

// invalidFileSetStorageConfigGo is invalidFileSetStorageConfig with a Go-mode
// fail-closed container.
func invalidFileSetStorageConfigGo(opts storageDownloaderOptions) modelStorageConfig {
	cfg := invalidFileSetStorageConfig(opts.image)
	return withGoInitContainers(cfg, goFailContainer(opts.image, msgInvalidFileSet, shellInitMounts(cfg, "model-downloader")))
}

// buildPrefetchedStorageConfigFor dispatches the read-only prefetched storage
// on the operator's downloader mode.
func buildPrefetchedStorageConfigFor(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, cacheMode string, initContainerImage string, staged []string, writableCache bool, opts storageDownloaderOptions) modelStorageConfig {
	if opts.isGo() {
		return buildPrefetchedStorageConfigGo(model, isvc, cache, cacheMode, staged, writableCache, opts)
	}
	return buildPrefetchedStorageConfig(model, isvc, cache, cacheMode, initContainerImage, staged, writableCache)
}

// buildCachedStorageConfigGo renders a cache-backed storage config whose
// downloader runs /manager fetch. The volume and path skeleton comes from
// buildCachedStorageConfig, so the pod mounts exactly what the shell path
// mounts and only the init containers differ.
func buildCachedStorageConfigGo(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, cacheMode string, caCertConfigMap string, defaultFSGroup int64, prep string, hfEndpoint string, opts storageDownloaderOptions) modelStorageConfig {
	cfg := buildCachedStorageConfig(model, isvc, cache, cacheMode, caCertConfigMap, opts.image, defaultFSGroup, prep, DefaultGoDownloaderUser, hfEndpoint)
	mounts := shellInitMounts(cfg, "model-downloader")
	staging, err := modelStagingPlan(model)
	if err != nil {
		return withGoInitContainers(cfg, goFailContainer(opts.image, stagingErrorMessage(err, model), mounts))
	}
	containers := make([]corev1.Container, 0, 2)
	if cachePrepIncluded(prep) {
		containers = append(containers, goCachePrepContainer(opts.image, resolvedCacheFSGroup(isvc, defaultFSGroup),
			downloaderUID(isvc, DefaultGoDownloaderUser), shellInitMounts(cfg, "model-cache-prep")))
	}
	cacheDir := fmt.Sprintf("/models/%s", effectiveModelCacheKey(model))
	var plan modelfetch.Plan
	if staging != nil {
		plan = goMultiFilePlan(model, staging, stagingRepoBase(model.Spec.Source, hfEndpoint), cacheDir, true, opts.prefetchStager, hfEndpoint, caCertConfigMap)
	} else {
		plan = goSingleFilePlan(model, cacheDir, cfg.modelPath, true, opts.prefetchStager, hfEndpoint, caCertConfigMap)
	}
	containers = append(containers, fetchContainer("model-downloader", opts.image, plan, modelEnvFrom(model), mounts, goDownloaderSecurityContext(isvc)))
	return withGoInitContainers(cfg, containers...)
}

// buildEmptyDirStorageConfigFor dispatches a non-cache storage config on the
// operator's downloader mode, without the source gates buildStorageConfig runs.
// The OCI publish Job builds its scratch store this way: the emptyDir builder
// never emits a HostPath volume, so the host-path allowlist has nothing to
// guard on that path, and routing it through the full dispatch would turn a
// base-rendered Job into a fail-closed config the publisher's model-storage
// mount no longer matches.
func buildEmptyDirStorageConfigFor(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, namespace string, caCertConfigMap string, initContainerImage string, hfEndpoint string, opts storageDownloaderOptions) modelStorageConfig {
	var cfg modelStorageConfig
	if opts.isGo() {
		cfg = buildEmptyDirStorageConfigGo(model, isvc, cache, namespace, caCertConfigMap, hfEndpoint, opts)
	} else {
		cfg = buildEmptyDirStorageConfig(model, isvc, cache, namespace, caCertConfigMap, initContainerImage, hfEndpoint)
	}
	applyInitContainerDiagnostics(cfg.initContainers)
	return cfg
}

// buildEmptyDirStorageConfigGo renders a non-cache storage config whose
// downloader runs /manager fetch.
func buildEmptyDirStorageConfigGo(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, namespace string, caCertConfigMap string, hfEndpoint string, opts storageDownloaderOptions) modelStorageConfig {
	cfg := buildEmptyDirStorageConfig(model, isvc, cache, namespace, caCertConfigMap, opts.image, hfEndpoint)
	mounts := shellInitMounts(cfg, "model-downloader")
	staging, err := modelStagingPlan(model)
	if err != nil {
		return withGoInitContainers(cfg, goFailContainer(opts.image, stagingErrorMessage(err, model), mounts))
	}
	var plan modelfetch.Plan
	if staging != nil {
		plan = goMultiFilePlan(model, staging, stagingRepoBase(model.Spec.Source, hfEndpoint), cfg.stagedDir, false, opts.prefetchStager, hfEndpoint, caCertConfigMap)
	} else {
		// A local source without a cache is refused by the fetch binary with the
		// same line the generated shell prints, so it needs no branch here.
		plan = goSingleFilePlan(model, "", cfg.modelPath, false, opts.prefetchStager, hfEndpoint, caCertConfigMap)
	}
	return withGoInitContainers(cfg, fetchContainer("model-downloader", opts.image, plan, modelEnvFrom(model), mounts, goDownloaderSecurityContext(isvc)))
}

// buildPVCStorageConfigGo renders the verify step for a pre-staged pvc://
// artifact. The mount is read-only, so only the digest check runs.
func buildPVCStorageConfigGo(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, opts storageDownloaderOptions) modelStorageConfig {
	cfg := buildPVCStorageConfig(model, isvc, opts.image)
	if model.Spec.SHA256 == "" {
		return withGoInitContainers(cfg)
	}
	plan := goVerifyPVCPlan(model, cfg.modelPath)
	mounts := shellInitMounts(cfg, "model-downloader")
	return withGoInitContainers(cfg, fetchContainer("model-downloader", opts.image, plan, nil, mounts, goDownloaderSecurityContext(isvc)))
}

// buildOCIStorageConfigGo renders the fail-closed containers for an oci://
// model whose storage cannot be built. A buildable oci:// model has none.
func buildOCIStorageConfigGo(model *inferencev1alpha1.Model, opts storageDownloaderOptions) modelStorageConfig {
	cfg := buildOCIStorageConfig(model, opts.image)
	if len(cfg.initContainers) == 0 {
		return withGoInitContainers(cfg)
	}
	_, _, failure := ociArtifact(model)
	return withGoInitContainers(cfg, goFailContainer(opts.image, failure, shellInitMounts(cfg, "model-downloader")))
}

// buildPrefetchedStorageConfigGo renders the verify step for a pod that mounts
// a cache a prefetch Job already filled.
func buildPrefetchedStorageConfigGo(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, cacheMode string, staged []string, writableCache bool, opts storageDownloaderOptions) (cfg modelStorageConfig) {
	cfg = buildPrefetchedStorageConfig(model, isvc, cache, cacheMode, opts.image, staged, writableCache)
	// The shell builder stamps the containers it renders, and withGoInitContainers
	// then replaces them, so stamp again or a Go-mode failure has no termination
	// message for the transfer diagnosis to read.
	defer func() { applyInitContainerDiagnostics(cfg.initContainers) }()
	mounts := shellInitMounts(cfg, "model-verify")
	staging, err := modelStagingPlan(model)
	if err != nil {
		return withGoInitContainers(cfg, goFailContainer(opts.image, stagingErrorMessage(err, model), mounts))
	}
	files := staged
	if len(files) == 0 {
		files = stagedFileNamesFromPlan(model, staging)
	}
	// A pinned single-file digest is enforced here as it is on a pvc:// mount
	// (#1979): per-file digests were checked by the Job as it staged.
	digest := ""
	if staging == nil && model.Spec.SHA256 != "" {
		digest = strings.ToLower(model.Spec.SHA256)
	}
	plan := goVerifyPrefetchPlan(model, fmt.Sprintf("/models/%s", effectiveModelCacheKey(model)), cfg.modelPath, files, digest)
	return withGoInitContainers(cfg, fetchContainer("model-verify", opts.image, plan, nil, mounts, goDownloaderSecurityContext(isvc)))
}
