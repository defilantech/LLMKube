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
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/internal/safehttp"
	"github.com/defilantech/llmkube/pkg/cachekey"
	"github.com/defilantech/llmkube/pkg/gguf"
	"github.com/defilantech/llmkube/pkg/license"
)

const (
	// Phase constants are hoisted to api/v1alpha1 so the metal-agent
	// (pkg/agent) and the operator share one importable home; aliases keep
	// the unqualified references in this package working. See
	// api/v1alpha1/constants.go for the canonical definitions.
	PhaseReady       = inferencev1alpha1.PhaseReady
	PhaseFailed      = inferencev1alpha1.PhaseFailed
	PhaseCached      = inferencev1alpha1.PhaseCached
	PhaseDownloading = inferencev1alpha1.PhaseDownloading
	PhaseCreating    = inferencev1alpha1.PhaseCreating
	PhaseStopped     = inferencev1alpha1.PhaseStopped
	PhaseSuspended   = inferencev1alpha1.PhaseSuspended
	// acceleratorMetal is the Model.Spec.Hardware.Accelerator value for the
	// host metal-agent path.
	acceleratorMetal      = "metal"
	acceleratorCUDA       = "cuda"
	acceleratorROCm       = "rocm"
	acceleratorCPU        = "cpu"
	DefaultModelCachePath = "/models"

	ConditionAvailable   = "Available"
	ConditionDegraded    = "Degraded"
	ConditionProgressing = "Progressing"
	// ConditionSourceDrifted is set True when the upstream source bytes differ
	// from the cached copy, regardless of RefreshPolicy, so drift is always
	// visible even when the controller does not act on it.
	ConditionSourceDrifted = "SourceDrifted"

	// ConditionRolloutDeferred indicates whether a rollout is being deferred
	// because the InferenceService has waitForIdle enabled and pods are not yet
	// idle. When True, the Deployment pod-template update is held until all
	// backend slots report idle or the idleTimeoutSeconds expires.
	ConditionRolloutDeferred = inferencev1alpha1.ConditionRolloutDeferred

	ReasonPodsBusy             = inferencev1alpha1.ReasonPodsBusy
	ReasonIdleCheckFailed      = inferencev1alpha1.ReasonIdleCheckFailed
	ReasonIdleTimeoutExceeded  = inferencev1alpha1.ReasonIdleTimeoutExceeded
	ReasonIdleCheckUnsupported = inferencev1alpha1.ReasonIdleCheckUnsupported
	ReasonPodsCrashLooping     = inferencev1alpha1.ReasonPodsCrashLooping

	ReasonWorkloadResolved = "WorkloadResolved"
	// ReasonInvalidSource marks a Model whose spec.source cannot be served as
	// written.
	ReasonInvalidSource = "InvalidSource"

	// RefreshPolicyIfNotPresent downloads only when the cached file is missing
	// (the default; preserves historical behavior).
	RefreshPolicyIfNotPresent = "IfNotPresent"
	// RefreshPolicyOnChange re-downloads when the upstream bytes differ from the
	// cached copy.
	RefreshPolicyOnChange = "OnChange"

	// DefaultRevalidateInterval is the minimum time between upstream
	// revalidation checks for a given Model. Bounds the HEAD traffic the
	// controller generates and serves as the RequeueAfter so drift is detected
	// without an external trigger.
	DefaultRevalidateInterval = time.Hour
)

type ModelReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	StoragePath string
	// RevalidateInterval is the minimum time between upstream revalidation
	// checks for a Model. Zero means DefaultRevalidateInterval.
	RevalidateInterval time.Duration
	// PrefetchJobReadTimeout bounds the read of a prefetch Job. Zero means
	// DefaultPrefetchJobReadTimeout. See reconcilePrefetch (#1597).
	PrefetchJobReadTimeout time.Duration
	// AllowedHostPathRoots is the operator-configured allowlist of absolute
	// path prefixes under which local (/abs and file://) model sources are
	// permitted. Empty (the secure default) disables all local sources; see
	// validateLocalSourceAllowed and GHSA-jw3m-8q7m-f35r.
	AllowedHostPathRoots []string

	// AllowedRemoteHosts is the operator-configured allowlist of hostnames
	// and CIDRs that remote (http/https) Model sources may target even when
	// they resolve to private/link-local/loopback ranges. Empty (the secure
	// default) blocks all such ranges; public hosts are always allowed. See
	// safehttp.NewClient and GHSA-jw3m-8q7m-f35r.
	AllowedRemoteHosts []string

	// ServerVersion is the control plane's Kubernetes gitVersion (for example
	// "v1.36.2"), read once at startup from the discovery client. It gates
	// oci:// model sources on the ImageVolume GA floor (#1379). Empty (a fake
	// client or envtest) fails open: the gate refuses only a version it can
	// read and knows to be too old, since the serving node's runtime is the
	// capability that actually matters.
	ServerVersion string

	// WatchNamespaces is the operator's --watch-namespaces list (#1600). The
	// reclaim of a local source's controller copy lists Models through the
	// uncached APIReader, so under per-namespace Roles it lists each watched
	// namespace in turn instead of the whole cluster. Empty means cluster-wide.
	WatchNamespaces []string

	// Attestation is the operator's Socair attestation policy for Models.
	// The zero value is off. See checkAttestation.
	Attestation AttestationPolicy

	// APIReader reads the attestation ConfigMaps uncached; nil falls back to
	// the client (tests).
	APIReader client.Reader

	// Prefetch (#904) configuration, mirrored from the InferenceService
	// reconciler's cache settings so the prefetch Job writes into the same
	// shared cache PVC the serving path mounts.
	OCIPublisherImage    string
	InitContainerImage   string
	CACertConfigMap      string
	DefaultFSGroup       int64
	ModelCacheSize       string
	ModelCacheClass      string
	ModelCacheAccessMode string
	// ModelCacheMode is the InferenceService reconciler's cache mode, so a
	// service-requested prefetch (#2136) targets the claim that service's
	// pods mount (effectiveModelCache.pvcName), including a perService claim.
	ModelCacheMode string
	// FileListingImage, when set (--file-listing=pod), expands a glob in
	// spec.files from a listing pod running this image in the Model's
	// namespace, labeled and placed like its prefetch Job, instead of from the
	// controller, which then needs no egress to the model host (#2451).
	FileListingImage string
	// ModelDownloader is the InferenceService reconciler's --model-downloader:
	// ModelDownloaderShell (the default) stages the prefetch Job with the
	// generated curl script on InitContainerImage, ModelDownloaderGo with
	// /manager fetch on ModelDownloaderImage. An empty value is shell.
	ModelDownloader string
	// ModelDownloaderImage is that flag's image, the operator image Go mode
	// runs (/manager fetch). Ignored in shell mode.
	ModelDownloaderImage string
	// ModelCachePath is the InferenceService reconciler's cache path flag;
	// empty means caching is disabled and no service can consume a
	// prefetch. StoragePath is the same flag but defaults itself, so it
	// cannot carry that signal.
	ModelCachePath string
	// ModelCachePrep is the InferenceService reconciler's --model-cache-prep
	// policy, so the prefetch Job stages into the cache with the same
	// ownership handling the serving pods expect (#2057).
	ModelCachePrep string
	// InitContainerUser is the InferenceService reconciler's
	// --init-container-user, the uid the init image runs as: the owner the
	// prep gives the cache root when fsGroup is disabled, and the runAsUser of
	// the Job's containers under ModelCachePrepNever (#2204). Zero means the
	// flag default, DefaultInitContainerUser.
	InitContainerUser int64

	// ModelReclaimTimeout (--model-reclaim-timeout) is how long after its
	// deletion a Model with reclaimPolicy Delete is held while its cache
	// directory is removed (#2454). Zero means DefaultModelReclaimTimeout.
	ModelReclaimTimeout time.Duration

	// Recorder emits Warning events on the Model (a prefetch held on a
	// missing CA ConfigMap, a prefetch skipped on an unstageable source).
	// Nil disables events.
	Recorder events.EventRecorder

	// NetworkIsolation is the InferenceService reconciler's isolation config,
	// so a Strict service implicitly requests a prefetch into the claim its
	// pods mount.
	NetworkIsolation NetworkIsolationConfig

	// metadataHTTPClient is the SSRF-guarded client used for all controller-
	// side requests to Model.spec.source (metadata reads and revalidation
	// probes). Built lazily from AllowedRemoteHosts; never use
	// http.DefaultClient for source-derived URLs.
	metadataHTTPClient     *http.Client
	metadataHTTPClientOnce sync.Once

	// stagerStartMu makes the active-stager check and the Job create one step
	// across this controller's workers, so two Models reconciling at once
	// cannot both find no stager and both create one (#2250).
	stagerStartMu sync.Mutex

	// localCopyLocks holds one sync.RWMutex per cache key of a local source
	// (localCopyLock). A reconcile that reads or writes the controller's copy
	// of the source holds it shared; the reclaim that removes the copy
	// (spec.reclaimPolicy, #2454) takes it exclusively.
	localCopyLocks sync.Map

	// poolingBackfillTried records the Models whose GGUF header was re-read
	// to fill in status.gguf.poolingType (backfillGGUFPoolingType), so each
	// is read at most once per controller process.
	poolingBackfillTried sync.Map

	// ReconcileDecorator wraps the reconciler at the point SetupWithManager
	// hands it to the controller builder, so the wrapper is what the
	// controller calls. cmd/main.go sets it to the reconcile deadline; nil
	// leaves the reconcile path untouched.
	ReconcileDecorator func(reconcile.Reconciler) reconcile.Reconciler
}

// metadataClient returns the SSRF-guarded HTTP client for source-derived
// requests, building it on first use.
func (r *ModelReconciler) metadataClient() *http.Client {
	r.metadataHTTPClientOnce.Do(func() {
		r.metadataHTTPClient = safehttp.NewClient(
			safehttp.ParseAllowlist(r.AllowedRemoteHosts), remoteMetadataTimeout,
			"modelSource.allowedRemoteHosts")
	})
	return r.metadataHTTPClient
}

// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=models,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=models/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=models/finalizers,verbs=update
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=inferenceservices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch

func (r *ModelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reconcileStart := time.Now()
	model := &inferencev1alpha1.Model{}
	defer func() {
		llmkubemetrics.ReconcileDuration.WithLabelValues("model").Observe(time.Since(reconcileStart).Seconds())
		// Republish from observed state: every steady-state path returns before a Set.
		llmkubemetrics.PublishModelPhase(model.Name, model.Namespace, model.Status.Phase)
	}()

	logger := log.FromContext(ctx)
	logger.Info("Reconciling Model", "name", req.Name, "namespace", req.Namespace)

	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		if errors.IsNotFound(err) {
			llmkubemetrics.DeleteModelSeries(req.Name, req.Namespace)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to get Model")
		return ctrl.Result{}, err
	}

	// spec.reclaimPolicy (#2454): keep the finalizer in step with the policy,
	// and on a Model being deleted remove its cache directory instead of
	// reconciling it any further.
	if handled, result, err := r.reconcileReclaim(ctx, model); handled || err != nil {
		return result, err
	}

	if r.StoragePath == "" {
		r.StoragePath = DefaultModelCachePath
	}

	// Host-path allowlist gate (GHSA-jw3m-8q7m-f35r): a local source outside
	// the operator-configured roots must never reach copyLocalModel/os.Open —
	// including the metal local-path branch in reconcileBySourceType, so this
	// runs before any source-type dispatch.
	if handled, err := r.rejectDisallowedLocalSource(ctx, model); handled {
		return ctrl.Result{}, err
	}

	// Socair attestation gate: an unattested Model never
	// reaches a download or Ready when the policy enforces. Like the host-path
	// gate it runs before any source dispatch.
	if handled, result, err := r.checkAttestation(ctx, model); handled {
		return result, err
	}

	if handled, result := r.validateMultiFileStagingSource(ctx, model); handled {
		return result, nil
	}

	// Prefetch (#904): an eligible Model is downloaded into a model cache
	// claim by an owner-ref'd Job before any InferenceService exists. A
	// prefetch an InferenceService requested for its own claim (#2136) does
	// not gate Ready: the path falls through with a poll interval instead.
	handled, prefetchResult, err := r.reconcilePrefetch(ctx, model)
	if handled || err != nil {
		return prefetchResult, err
	}

	// Sources that need no controller-side download (PVC, HuggingFace repo,
	// remote HTTP, Metal local-path) are dispatched here. handled=false means
	// the source is a local path the controller must copy itself.
	if handled, result, err := r.reconcileBySourceType(ctx, model); handled {
		result.RequeueAfter = earliestPositive(result.RequeueAfter, prefetchResult.RequeueAfter)
		return result, err
	}

	cacheKey := computeCacheKey(model.Spec.Source)
	// The rest of this pass reads or writes the controller's copy of the
	// local source. A reclaim of another Model with the same source does not
	// remove the directory meanwhile, and this pass does not start while one
	// removes it (#2454).
	copyLock := r.localCopyLock(cacheKey)
	copyLock.RLock()
	defer copyLock.RUnlock()

	modelDir := filepath.Join(r.StoragePath, cacheKey)
	// downloadPath is the path used during/after download. After GGUF metadata
	// parsing, the file is migrated to canonicalModelPath(modelDir, model).
	downloadPath := filepath.Join(modelDir, legacyModelFilename)

	// Early exit: if status is Ready and the cached file is current, skip the
	// rest of the reconcile (a drift check may schedule a requeue). Otherwise we
	// fall through to (re-)download or migrate the cached file.
	if skip, result, err := r.handleReadyCachedModel(ctx, model, cacheKey); skip || err != nil {
		return result, err
	}

	logger.Info("Using cache key for model", "cacheKey", cacheKey, "dir", modelDir)

	if done, err := r.reconcileCachedModelFile(ctx, model, modelDir, cacheKey); done {
		return ctrl.Result{}, err
	}

	if err := os.MkdirAll(modelDir, 0755); err != nil {
		logger.Error(err, "Failed to create cache directory", "path", modelDir)
		return ctrl.Result{}, err
	}

	isLocal := isLocalSource(model.Spec.Source)
	progressPhase := "Downloading"
	progressReason := "DownloadStarted"
	progressMessage := "Started downloading model"
	failReason := "DownloadFailed"
	if isLocal {
		progressPhase = "Copying"
		progressReason = "CopyStarted"
		progressMessage = "Started copying local model"
		failReason = "CopyFailed"
	}

	if model.Status.Phase != progressPhase {
		model.Status.Phase = progressPhase
		model.Status.CacheKey = cacheKey
		if err := r.updateStatus(ctx, model, ConditionProgressing, metav1.ConditionTrue, progressReason, progressMessage); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info(progressMessage, "source", model.Spec.Source, "cacheKey", cacheKey)
	}

	fetchStart := time.Now()
	sourceType := "remote"
	if isLocal {
		sourceType = "local"
	}
	size, err := r.fetchModel(ctx, model.Spec.Source, downloadPath)
	fetchDuration := time.Since(fetchStart).Seconds()
	llmkubemetrics.ModelDownloadDuration.WithLabelValues(model.Name, model.Namespace, sourceType).Observe(fetchDuration)
	if err != nil {
		logger.Error(err, "Failed to fetch model")
		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
		model.Status.Phase = PhaseFailed
		if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, failReason, err.Error()); statusErr != nil {
			logger.Error(statusErr, "Failed to update status after fetch failure")
		}

		// Unrecoverable failures (missing path, permission denied) get
		// requeued on a fixed 5-minute interval WITHOUT returning the
		// error to controller-runtime. Returning err here invokes the
		// rate-limited workqueue, which under sustained failure starts at
		// ~5ms and ramps to a cap, doing expensive reconcile work
		// (status updates, GGUF parses, metric churn) hundreds of times
		// per second along the way. That's the #405 hot-spin: a Mac kind
		// cluster pinned a CPU core for 35 hours when a file:// source
		// referenced a host path invisible to the controller pod.
		// Returning nil here keeps RequeueAfter as the only retry signal
		// and makes the steady-state cost a single reconcile every
		// 5 minutes until the operator fixes the spec.
		if isUnrecoverableFetchError(err) {
			logger.Info(
				"Fetch error is terminal; deferring retry to RequeueAfter without rate-limited backoff",
				"source", model.Spec.Source,
				"reason", "unrecoverable fetch error (ENOENT or EACCES)",
			)
			return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
		}

		return ctrl.Result{RequeueAfter: 5 * time.Minute}, err
	}

	// SHA256 integrity verification
	if err := r.verifySHA256(ctx, model, downloadPath); err != nil {
		logger.Error(err, "SHA256 integrity check failed")
		_ = os.Remove(downloadPath)
		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
		model.Status.Phase = PhaseFailed
		if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "IntegrityCheckFailed", err.Error()); statusErr != nil {
			logger.Error(statusErr, "Failed to update status after integrity check failure")
		}
		return ctrl.Result{}, err
	}

	// Parse GGUF metadata (non-fatal). Done before the rename so the metadata-
	// derived name is available to canonicalModelPath.
	if ggufMeta, err := r.parseGGUFMetadata(downloadPath); err != nil {
		logger.Info("Failed to parse GGUF metadata (non-fatal)", "error", err)
	} else {
		model.Status.GGUF = ggufMeta
	}

	finalPath, err := r.migrateModelFilename(downloadPath, modelDir, model)
	if err != nil {
		logger.Error(err, "Failed to rename model to canonical filename, keeping download path")
		finalPath = downloadPath
	}

	model.Status.Phase = PhaseReady
	model.Status.Path = finalPath
	model.Status.Size = formatBytes(size)
	model.Status.CacheKey = cacheKey
	model.Status.AcceleratorReady = r.checkAcceleratorAvailability(ctx, model)
	now := metav1.Now()
	model.Status.LastUpdated = &now

	// Record the upstream fingerprint so the next revalidation has a baseline,
	// and clear any SourceDrifted condition now that the cache matches upstream.
	r.recordSourceFingerprint(ctx, model)
	r.setSourceDrifted(model, false)

	if err := r.updateStatus(ctx, model, "Available", metav1.ConditionTrue, "ModelReady", "Model downloaded and cached"); err != nil {
		return ctrl.Result{}, err
	}

	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
	logger.Info("Model ready and cached", "path", finalPath, "size", model.Status.Size, "cacheKey", cacheKey)
	return ctrl.Result{}, nil
}

// rejectDisallowedLocalSource enforces the host-path allowlist for local
// model sources (GHSA-jw3m-8q7m-f35r). handled=true means the source was
// rejected: the Model is marked Failed with a SourceNotAllowed Degraded
// condition and the reconcile must return an empty result with the returned
// error. The rejection itself yields a nil error (not the validation error):
// the failure is unrecoverable without a spec or operator-config change, and
// a spec change re-triggers reconcile, so there is nothing to tight-loop on.
// reconcileCachedModelFile serves a Model from an existing cached file, or
// clears a drifted cache under OnChange. done=true means this reconcile is
// finished (cache hit served, or an error terminal to this pass); done=false
// means no usable cache remains and the caller should proceed to download.
func (r *ModelReconciler) reconcileCachedModelFile(ctx context.Context, model *inferencev1alpha1.Model, modelDir, cacheKey string) (done bool, err error) {
	logger := log.FromContext(ctx)

	existingPath, fileInfo, ok := findCachedModelFile(modelDir)
	if !ok {
		return false, nil
	}

	// Cadence-gated drift check on the cached file. Under OnChange a drifted
	// source re-downloads (overwrites); under IfNotPresent it only records
	// the SourceDrifted condition and keeps serving the cache. Status writes
	// here merge into the Ready update below (same in-memory object).
	reDownload, _, err := r.handleRevalidation(ctx, model)
	if err != nil {
		return true, err
	}
	if !reDownload {
		logger.Info("Model found in cache, skipping download", "path", existingPath, "size", fileInfo.Size())

		// Parse GGUF metadata first (non-fatal) so we have the metadata-derived
		// name available for the rename below.
		if model.Status.GGUF == nil {
			if ggufMeta, err := r.parseGGUFMetadata(existingPath); err != nil {
				logger.Info("Failed to parse GGUF metadata (non-fatal)", "error", err)
			} else {
				model.Status.GGUF = ggufMeta
			}
		}

		finalPath, err := r.migrateModelFilename(existingPath, modelDir, model)
		if err != nil {
			logger.Error(err, "Failed to migrate model filename, keeping existing")
			finalPath = existingPath
		}

		model.Status.Phase = PhaseReady
		model.Status.Path = finalPath
		model.Status.Size = formatBytes(fileInfo.Size())
		model.Status.CacheKey = cacheKey
		model.Status.AcceleratorReady = r.checkAcceleratorAvailability(ctx, model)
		now := metav1.Now()
		model.Status.LastUpdated = &now

		if err := r.updateStatus(ctx, model, "Available", metav1.ConditionTrue, "ModelCached", "Model found in cache"); err != nil {
			return true, err
		}

		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
		return true, nil
	}

	logger.Info("Source drifted under OnChange; re-downloading over cached file", "dir", modelDir)
	if err := r.removeCachedFiles(ctx, modelDir); err != nil {
		return true, err
	}
	return false, nil
}

func (r *ModelReconciler) rejectDisallowedLocalSource(ctx context.Context, model *inferencev1alpha1.Model) (handled bool, err error) {
	logger := log.FromContext(ctx)

	valErr := validateLocalSourceAllowed(model.Spec.Source, r.AllowedHostPathRoots)
	if valErr == nil {
		return false, nil
	}

	logger.Error(valErr, "rejected local model source by host-path allowlist", "source", model.Spec.Source)
	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
	model.Status.Phase = PhaseFailed
	if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "SourceNotAllowed", valErr.Error()); statusErr != nil {
		return true, statusErr
	}
	return true, nil
}

func (r *ModelReconciler) validateMultiFileStagingSource(ctx context.Context, model *inferencev1alpha1.Model) (bool, ctrl.Result) {
	if !hasMultiFileStaging(model) {
		return false, ctrl.Result{}
	}
	if valErr := validateHFRepoSource(model.Spec.Source); valErr != nil {
		return true, r.failInvalidFileSet(ctx, model, valErr.Error())
	}
	// Multi-file staging fetches each artifact individually from the init
	// container, so it works for any source that can address one object per
	// file. That is the HF repo path and, since #1465, s3:// object stores,
	// where buildMultiFileInitCommand signs a per-file request. An oci://
	// source carries every file inside the artifact tree already, so it needs
	// no per-file fetch and is allowed too (explicit paths only: a glob cannot
	// be expanded against an artifact, which provides no file listing).
	//
	// This gate is why signing alone did not fix #1465: it runs in the
	// reconciler, well before storage config is built, so an s3:// Model with
	// mmproj set failed here and the download code was never reached. Verified
	// on the fleet against a real MinIO, where the Model went straight to
	// Failed/InvalidFileSet while both objects were fetchable by hand.
	//
	// A repo base on the origin HF_ENDPOINT names is a Hugging Face repo behind
	// a mirror: the init container fetches "$SOURCE/$rel" with the token for
	// that origin, so it is admitted like the HF repo path.
	if model.Spec.Source != "" && !isHFRepoSource(model.Spec.Source) && !isS3Source(model.Spec.Source) && !isOCISource(model.Spec.Source) &&
		!isOnHFEndpoint(model.Spec.Source, hfEndpointFromSecret(ctx, r.Client, model)) {
		msg := fmt.Sprintf(
			"multi-file staging requires a HuggingFace repo, s3://, or oci:// source, or a repo base on the sourceSecretRef's HF_ENDPOINT origin, but got: %s",
			model.Spec.Source)
		return true, r.failInvalidFileSet(ctx, model, msg)
	}
	if err := validateExplicitFileSources(model); err != nil {
		return true, r.failInvalidFileSet(ctx, model, err.Error())
	}
	// fileDestinations names where each staged artifact lands. An oci://
	// artifact carries its own layout already, and a prefetchOCI publication
	// has no stageable layout yet, so both are refused here as well as at
	// admission (#2654).
	if len(model.Spec.FileDestinations) > 0 {
		if isOCISource(model.Spec.Source) {
			return true, r.failInvalidFileSet(ctx, model, "fileDestinations cannot name destinations for a pre-staged oci:// source")
		}
		if model.Spec.PrefetchOCI != nil {
			return true, r.failInvalidFileSet(ctx, model, "fileDestinations cannot be combined with spec.prefetchOCI")
		}
	}
	// fileSha256 names the expected digest of each staged file. The CEL rules
	// already constrain the keys and reject globs, but a stale object or a
	// client that bypassed admission is re-checked here so the download never
	// builds a gate for a key it cannot resolve (#1978).
	if len(model.Spec.FileSHA256) > 0 || len(model.Spec.FileDestinations) > 0 {
		plan, planErr := ResolveFileSet(model.Spec.Files, model.Spec.Mmproj, nil, model.Spec.FileDestinations)
		if planErr != nil {
			return true, r.failInvalidFileSet(ctx, model, planErr.Error())
		}
		if plan == nil {
			if len(model.Spec.FileDestinations) > 0 {
				return true, r.failInvalidFileSet(ctx, model, "fileDestinations requires spec.files")
			}
			return true, r.failInvalidFileSet(ctx, model, "fileSha256 requires spec.files")
		}
		// ResolveFileSet already re-checks the destination keys and their
		// shapes; fileSha256 keys are not part of the plan, so they get the
		// membership test here (#1978).
		if len(model.Spec.FileSHA256) > 0 {
			staged := make(map[string]struct{}, len(plan.Files))
			for _, f := range plan.entries() {
				staged[f] = struct{}{}
			}
			for k := range model.Spec.FileSHA256 {
				if _, ok := staged[k]; !ok {
					return true, r.failInvalidFileSet(ctx, model,
						fmt.Sprintf("fileSha256 key %q is not one of the staged files", k))
				}
			}
		}
	}
	return false, ctrl.Result{}
}

func (r *ModelReconciler) failInvalidFileSet(ctx context.Context, model *inferencev1alpha1.Model, message string) ctrl.Result {
	logger := log.FromContext(ctx)
	model.Status.Phase = PhaseFailed
	if updateErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "InvalidFileSet", message); updateErr != nil {
		logger.Error(updateErr, "Failed to update status after invalid file set")
	}
	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
	return ctrl.Result{RequeueAfter: 5 * time.Minute}
}

// handleReadyCachedModel handles a Model that is already Ready with a cached
// file on disk. It returns skip=true when the reconcile can stop here (the file
// is current); the returned result may carry a RequeueAfter scheduling the next
// drift revalidation. It returns skip=false to let Reconcile fall through and
// (re-)download or migrate the file: either because the file is missing, needs
// a filename migration, drifted under RefreshPolicy=OnChange, or the status was
// written by an older spec.source and is stale (#1767).
func (r *ModelReconciler) handleReadyCachedModel(
	ctx context.Context, model *inferencev1alpha1.Model, cacheKey string,
) (skip bool, result ctrl.Result, err error) {
	logger := log.FromContext(ctx)

	if model.Status.Phase != PhaseReady || model.Status.Path == "" {
		return false, ctrl.Result{}, nil
	}
	// Status.CacheKey is derived from spec.source; a mismatch means the spec
	// changed after the status was written, so the status is stale and must be
	// re-resolved, not skipped (#1767). The re-resolve rewrites CacheKey, Path,
	// GGUF and the fingerprint baseline for the new source; the old cache
	// directory is deliberately left in place, since other dependents or a
	// spec revert may still reference it.
	if model.Status.CacheKey != cacheKey {
		logger.Info("Model spec.source changed since the status was written; re-resolving",
			"statusCacheKey", model.Status.CacheKey, "specCacheKey", cacheKey)
		return false, ctrl.Result{}, nil
	}
	// Any other spec change: serve the cached file again through the
	// cache-hit path, which writes Available for the current generation.
	// Skipping here would leave the status stamped for the old spec (#2308).
	if availableBehindSpec(model) {
		logger.Info("Model spec changed since the status was written; re-serving from the cache",
			"generation", model.Generation)
		return false, ctrl.Result{}, nil
	}
	if _, statErr := os.Stat(model.Status.Path); statErr != nil {
		logger.Info("Model marked Ready but file missing, will re-download", "path", model.Status.Path)
		return false, ctrl.Result{}, nil
	}

	canonical := canonicalModelPath(filepath.Dir(model.Status.Path), model)
	if model.Status.Path != canonical {
		logger.Info("Model needs filename migration", "currentPath", model.Status.Path, "canonicalPath", canonical)
		return false, ctrl.Result{}, nil
	}

	// Cadence-gated drift check. Under OnChange a drifted source re-downloads
	// (skip=false so Reconcile falls through); under IfNotPresent it only
	// records the SourceDrifted condition and keeps serving the cache.
	reDownload, requeueAfter, err := r.handleRevalidation(ctx, model)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	if reDownload {
		logger.Info("Source drifted under OnChange; re-downloading over cached file", "path", model.Status.Path)
		if rmErr := r.removeCachedFiles(ctx, filepath.Dir(model.Status.Path)); rmErr != nil {
			return false, ctrl.Result{}, rmErr
		}
		return false, ctrl.Result{}, nil
	}

	if err := r.backfillGGUFPoolingType(ctx, model, func() (*inferencev1alpha1.GGUFMetadata, error) {
		return r.parseGGUFMetadata(model.Status.Path)
	}); err != nil {
		return false, ctrl.Result{}, err
	}

	logger.Info("Model already Ready and cached at canonical path, skipping reconcile", "path", model.Status.Path)
	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
	return true, ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// reconcilePVCSource handles PVC-based model sources. It validates the referenced
// PVC exists and is Bound, then sets the model to Ready without downloading.
func (r *ModelReconciler) reconcilePVCSource(ctx context.Context, model *inferencev1alpha1.Model) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Early exit if already Ready, unless the status was written by an older
	// spec: Status.CacheKey is derived from spec.source, so a mismatch means
	// the source moved and the resolve below must re-derive Path and CacheKey
	// (#1767). GGUF metadata describes the previous source, so it is cleared
	// and left for the next source that populates it.
	wantCacheKey := computeCacheKey(model.Spec.Source)
	if model.Status.Phase == PhaseReady {
		if model.Status.CacheKey != wantCacheKey {
			logger.Info("Model spec.source changed since the status was written; re-resolving",
				"statusCacheKey", model.Status.CacheKey, "specCacheKey", wantCacheKey)
			model.Status.GGUF = nil
		} else if availableBehindSpec(model) {
			// Same source, other spec change: re-check the claim and write
			// Available for the current generation (#2308).
			logger.Info("Model spec changed since the status was written; re-resolving", "generation", model.Generation)
		} else {
			logger.Info("PVC model already Ready, skipping reconcile")
			llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
			return ctrl.Result{}, nil
		}
	}

	claimName, modelFilePath, err := parsePVCSource(model.Spec.Source)
	if err != nil {
		model.Status.Phase = PhaseFailed
		if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "InvalidSource", err.Error()); statusErr != nil {
			logger.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{}, err
	}

	// Validate the PVC exists and is Bound
	pvc := &corev1.PersistentVolumeClaim{}
	pvcKey := types.NamespacedName{Name: claimName, Namespace: model.Namespace}
	if err := r.Get(ctx, pvcKey, pvc); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("Referenced PVC not found", "pvc", claimName)
			model.Status.Phase = PhaseFailed
			msg := fmt.Sprintf("PVC %q not found in namespace %q", claimName, model.Namespace)
			if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "PVCNotFound", msg); statusErr != nil {
				logger.Error(statusErr, "Failed to update status")
			}
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		logger.Info("PVC not yet bound", "pvc", claimName, "phase", pvc.Status.Phase)
		model.Status.Phase = "Pending"
		msg := fmt.Sprintf("PVC %q is %s, waiting for it to be Bound", claimName, pvc.Status.Phase)
		if statusErr := r.updateStatus(ctx, model, ConditionProgressing, metav1.ConditionTrue, "PVCNotBound", msg); statusErr != nil {
			logger.Error(statusErr, "Failed to update status")
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// PVC is valid and bound — set model as Ready
	cacheKey := computeCacheKey(model.Spec.Source)
	mountPath := fmt.Sprintf("/model-source/%s", modelFilePath)

	model.Status.Phase = PhaseReady
	model.Status.Path = mountPath
	model.Status.CacheKey = cacheKey
	model.Status.AcceleratorReady = r.checkAcceleratorAvailability(ctx, model)
	now := metav1.Now()
	model.Status.LastUpdated = &now

	if err := r.updateStatus(ctx, model, "Available", metav1.ConditionTrue, "PVCModelReady", fmt.Sprintf("Model available on PVC %q", claimName)); err != nil {
		return ctrl.Result{}, err
	}

	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
	logger.Info("PVC model ready", "pvc", claimName, "path", mountPath)
	return ctrl.Result{}, nil
}

// reconcileOCISource handles oci:// Models (#1379). Like a PVC source it is
// pre-staged: the kubelet and the node runtime pull and mount the artifact, so
// the controller neither downloads nor fingerprints it and there is no cache
// entry to inspect. It validates the reference, gates the control-plane floor,
// and marks the Model Ready at the /model-source mount path the serving pod
// will use.
//
// The registry is reachable from the serving node, not from the controller, so
// this does not probe the artifact. An unreachable, private, or unauthorized
// reference surfaces as the pod failing to start and the InferenceService not
// becoming Ready, which is the honest place for it: the controller has no way
// to distinguish it from any other node-side image pull problem.
func (r *ModelReconciler) reconcileOCISource(ctx context.Context, model *inferencev1alpha1.Model) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Early exit if already Ready for this source and spec. Status.CacheKey is
	// derived from spec.source, so a mismatch means the source moved and the
	// resolve below must re-derive Path and CacheKey (#1767); a trailing
	// Available generation means another spec field moved and the resolve
	// below restamps it (#2308).
	wantCacheKey := computeCacheKey(model.Spec.Source)
	if model.Status.Phase == PhaseReady && model.Status.CacheKey == wantCacheKey && !availableBehindSpec(model) {
		logger.Info("OCI model already Ready, skipping reconcile")
		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
		return ctrl.Result{}, nil
	}

	// Control-plane floor. ImageVolume is GA in 1.36; below that the volume
	// type is beta or alpha and the node runtime requirements are not met.
	// The node's runtime is the capability that actually serves the volume and
	// cannot be introspected here, so this check catches the clearly
	// diagnosable case of a control plane too old for the GA API and names the
	// node floor in the message.
	if supported, reason := ociSourceSupported(r.ServerVersion); !supported {
		logger.Info("Rejecting oci:// source: cluster below the ImageVolume floor", "serverVersion", r.ServerVersion)
		model.Status.Phase = PhaseFailed
		if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "UnsupportedCluster", reason); statusErr != nil {
			logger.Error(statusErr, "Failed to update status")
		}
		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}

	reference, err := parseOCISource(model.Spec.Source)
	if err != nil {
		model.Status.Phase = PhaseFailed
		if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "InvalidSource", err.Error()); statusErr != nil {
			logger.Error(statusErr, "Failed to update status")
		}
		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
		return ctrl.Result{}, err
	}

	primary, err := ociPrimaryFile(model)
	if err != nil {
		return r.failInvalidFileSet(ctx, model, err.Error()), nil
	}
	mountPath := fmt.Sprintf("/model-source/%s", primary)

	model.Status.Phase = PhaseReady
	model.Status.Path = mountPath
	model.Status.CacheKey = wantCacheKey
	model.Status.AcceleratorReady = r.checkAcceleratorAvailability(ctx, model)
	now := metav1.Now()
	model.Status.LastUpdated = &now

	if err := r.updateStatus(ctx, model, "Available", metav1.ConditionTrue, "OCIModelReady",
		fmt.Sprintf("Model mounted from OCI reference %q", reference)); err != nil {
		return ctrl.Result{}, err
	}

	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
	logger.Info("OCI model ready", "reference", reference, "path", mountPath)
	return ctrl.Result{}, nil
}

// reconcileRuntimeResolvedSource handles model sources whose actual fetch is
// performed outside the Model controller — either by the runtime container
// itself (HuggingFace repo IDs resolved by vLLM/llama.cpp at startup) or by
// the InferenceService Pod's init container (remote HTTP(S) URLs downloaded
// into the per-namespace model cache PVC). In both cases the controller
// marks the model Ready immediately so referencing InferenceServices can
// proceed.
//
// cacheKey is populated for sources that flow through the per-namespace cache
// PVC (HTTP(S) URLs). It is empty for runtime-internal sources like HF repo
// IDs where the runtime resolves and stores the model on its own. A non-empty
// cacheKey lets InferenceService.spec build the canonical
// /models/<cacheKey>/<basename> path that the init container will populate.
// isMetalModel reports whether the model targets the host metal-agent path.
func isMetalModel(model *inferencev1alpha1.Model) bool {
	return model.Spec.Hardware != nil && model.Spec.Hardware.Accelerator == acceleratorMetal
}

// reconcileBySourceType handles the model sources that need no controller-side
// download. It returns handled=true when it owns the reconcile (so Reconcile
// returns immediately); handled=false means the source is a local path the
// controller must copy itself.
func (r *ModelReconciler) reconcileBySourceType(
	ctx context.Context, model *inferencev1alpha1.Model,
) (handled bool, result ctrl.Result, err error) {
	switch {
	case model.Spec.Source == "" && len(model.Spec.Files) > 0:
		result, err = r.reconcileRuntimeResolvedSource(ctx, model, cachekey.ModelSourceKey(model))
		return true, result, err
	// PVC sources: validate the PVC exists, mark Ready, no download.
	case isPVCSource(model.Spec.Source):
		result, err = r.reconcilePVCSource(ctx, model)
		return true, result, err

	// OCI sources: pre-staged like a PVC, but delivered by a Kubernetes
	// ImageVolume (#1379). No download, no cache PVC, no fingerprint; the
	// reference is validated and the control-plane floor is gated in
	// reconcileOCISource.
	case isOCISource(model.Spec.Source):
		result, err = r.reconcileOCISource(ctx, model)
		return true, result, err

	// Hailo model zoo tags: hailo-ollama on the host agent pulls and stores
	// the HEF, so there is nothing to download here.
	case inferencev1alpha1.IsHailoSource(model.Spec.Source):
		result, err = r.reconcileHailoSource(ctx, model)
		return true, result, err

	// HuggingFace repo IDs: the runtime container fetches at startup; the
	// controller marks the model Ready so referencing InferenceServices can
	// proceed.
	case isHFRepoSource(model.Spec.Source):
		result, err = r.reconcileRuntimeResolvedSource(ctx, model, "")
		return true, result, err

	// Remote HTTP(S): the InferenceService Pod's init container downloads
	// into the per-namespace cache PVC. A controller-side download writes to
	// the operator-namespace PVC, which inference Pods cannot mount, so the
	// fetch is deferred to the workload.
	case isRemoteHTTPSource(model.Spec.Source):
		result, err = r.reconcileRuntimeResolvedSource(
			ctx, model, cachekey.ModelSourceKey(model))
		return true, result, err

	// S3: the InferenceService Pod's init container fetches the object with a
	// sigv4-signed curl (see buildS3DownloadCommand). Deferred to the workload
	// for the same reason as remote HTTP — a controller-side download lands on
	// the operator-namespace PVC that inference Pods cannot mount — and for one
	// more: the credentials live in the Model's sourceSecretRef, which is
	// projected into the init container and never resolved by the controller.
	// Without this case s3:// matched nothing here and fell through to the
	// controller-side fetch, where net/http rejects the scheme and the Model
	// wedges in Downloading with "unsupported protocol scheme".
	case isS3Source(model.Spec.Source):
		result, err = r.reconcileRuntimeResolvedSource(
			ctx, model, cachekey.ModelSourceKey(model))
		return true, result, err

	// Metal-accelerated models with a local-path source live on the Metal
	// node's own filesystem and are loaded directly by the host metal-agent.
	// The in-cluster controller cannot see that path, so it neither downloads
	// nor copies — it marks the model Ready and lets the agent be the source
	// of truth. A bad path then surfaces as the InferenceService failing to
	// come up, not as a Model wedged in Copying forever.
	case isMetalModel(model) && isLocalSource(model.Spec.Source):
		result, err = r.reconcileRuntimeResolvedSource(ctx, model, "")
		return true, result, err
	}

	return false, ctrl.Result{}, nil
}

// availableObservedGeneration returns the generation the Available condition
// was written for, and whether the condition is present at all. An absent
// condition means this controller never wrote a Ready status for the object (a
// hand-set or pre-upgrade status), so there is no evidence the status is stale.
func availableObservedGeneration(model *inferencev1alpha1.Model) (int64, bool) {
	for i := range model.Status.Conditions {
		if model.Status.Conditions[i].Type == ConditionAvailable {
			return model.Status.Conditions[i].ObservedGeneration, true
		}
	}
	return 0, false
}

// availableBehindSpec reports a Ready status written for an earlier spec: the
// Available condition trails metadata.generation. The source-keyed early exits
// must not skip such a Model, or its conditions stay stamped for a generation
// the controller has since seen, which the unreconciled-generation alert
// reads as a dead informer (#2308).
func availableBehindSpec(model *inferencev1alpha1.Model) bool {
	gen, written := availableObservedGeneration(model)
	return written && gen != model.Generation
}

// reconcileHailoSource fails a hailo:// Model whose tag is malformed or that
// is not served by the host agent, and otherwise resolves it like any
// runtime-resolved source.
func (r *ModelReconciler) reconcileHailoSource(ctx context.Context, model *inferencev1alpha1.Model) (ctrl.Result, error) {
	msg := ""
	if _, _, err := inferencev1alpha1.HailoSourceTag(model.Spec.Source); err != nil {
		msg = err.Error()
	} else if !isMetalModel(model) {
		msg = "a hailo:// source is served by hailo-ollama through the host agent's ollama runtime; " +
			"set spec.hardware.accelerator to metal"
	}
	if msg == "" {
		return r.reconcileRuntimeResolvedSource(ctx, model, "")
	}
	model.Status.Phase = PhaseFailed
	// A Model that was Ready under its previous spec must not stay Available.
	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type:               ConditionAvailable,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: model.Generation,
		Reason:             ReasonInvalidSource,
		Message:            msg,
	})
	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
	if updateErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, ReasonInvalidSource, msg); updateErr != nil {
		return ctrl.Result{}, fmt.Errorf("update status for an invalid hailo:// source: %w", updateErr)
	}
	return ctrl.Result{}, nil
}

// runtimeResolvedReason is the Available reason and message for a Model the
// controller marks Ready without downloading it.
func runtimeResolvedReason(model *inferencev1alpha1.Model, cacheKey string) (reason, message string) {
	isMetal := isMetalModel(model)

	reason = "RuntimeResolved"
	message = "Source is runtime-resolved (e.g., HuggingFace repo ID); runtime will fetch at startup"
	if inferencev1alpha1.IsHailoSource(model.Spec.Source) {
		reason = "MetalAgentManaged"
		message = "Source is a Hailo model zoo tag; hailo-ollama on the host agent pulls the model directly"
	} else if cacheKey == "" && isMetal && isLocalSource(model.Spec.Source) {
		// Local-path model on the Metal node: the host metal-agent loads it
		// directly. The controller marks it Ready without copying.
		reason = "MetalAgentManaged"
		message = "Source is a local path on the Metal node; the host metal-agent loads the model directly"
	} else if cacheKey != "" {
		reason = ReasonWorkloadResolved
		if isMetal {
			// On the metal accelerator path there is no Pod and no init container.
			// The host metal-agent fetches the file into its model store when it
			// reconciles the InferenceService that references this Model.
			message = "Source is a remote URL; the host metal-agent will fetch the model into its model store when the InferenceService is reconciled"
		} else {
			message = "Source is a remote URL; the InferenceService Pod's init container will fetch the model into the per-namespace model cache PVC at startup"
		}
	}
	return reason, message
}

func (r *ModelReconciler) reconcileRuntimeResolvedSource(ctx context.Context, model *inferencev1alpha1.Model, cacheKey string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// A Ready Model whose Available observedGeneration trails
	// metadata.generation holds a status derived from an earlier spec, so
	// re-resolve rather than skip it (#1767, #1813). CacheKey cannot carry this
	// signal: a HuggingFace repo ID and a Metal local path both resolve with an
	// empty cache key, so a spec change between two of them leaves the key
	// unchanged and the old guard never fired. An absent condition is not
	// evidence of staleness, so a hand-set or pre-upgrade Ready status is left
	// to the revalidation path. GGUF metadata and the fingerprint baseline
	// describe the previous source: clear both so the resolve below re-derives
	// the metadata and the next revalidation re-baselines instead of reading
	// old-source drift as upstream drift.
	observedGen, statusWritten := availableObservedGeneration(model)
	if model.Status.Phase == PhaseReady && statusWritten && observedGen != model.Generation {
		logger.Info("Model spec changed since the status was written; re-resolving",
			"observedGeneration", observedGen, "generation", model.Generation)
		model.Status.Phase = ""
		model.Status.GGUF = nil
		model.Status.SourceETag = ""
		model.Status.SourceContentLength = 0
		model.Status.LastRevalidated = nil
	}

	// Early exit if already Ready. For sources with a controller-observable
	// fingerprint (http/https) run a cadence-gated drift check so the
	// SourceDrifted condition stays current even though the controller itself
	// does not fetch these (the InferenceService init container does). Re-fetch
	// of the workload-owned copy is out of scope here; the controller only makes
	// drift visible and requeues so it is detected without an external trigger.
	if model.Status.Phase == PhaseReady {
		if isRemoteHTTPSource(model.Spec.Source) || isS3Source(model.Spec.Source) {
			if err := r.backfillGGUFPoolingType(ctx, model, func() (*inferencev1alpha1.GGUFMetadata, error) {
				return r.readRemoteGGUFMetadata(ctx, model)
			}); err != nil {
				return ctrl.Result{}, err
			}
		}
		if isRemoteHTTPSource(model.Spec.Source) {
			if _, requeueAfter, err := r.handleRevalidation(ctx, model); err != nil {
				return ctrl.Result{}, err
			} else {
				llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
				return ctrl.Result{RequeueAfter: requeueAfter}, nil
			}
		}
		logger.Info("Runtime-resolved model already Ready, skipping reconcile")
		llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
		return ctrl.Result{}, nil
	}

	reason, message := runtimeResolvedReason(model, cacheKey)

	logger.Info("Source is runtime-resolved, skipping controller-side download", "source", model.Spec.Source, "cacheKey", cacheKey)

	// Validate multi-file staging before marking Ready.
	stagedSize := ""
	if hasMultiFileStaging(model) {
		repoFiles, listErr := r.repoFileListing(ctx, model)
		fileSetErr := listedFileSet(listErr)
		if repoListingPending(listErr) {
			// A listing pod (--file-listing=pod) has not finished; its Job's
			// events requeue the Model, and the poll bounds a missed one.
			model.Status.Phase = "Pending"
			if updateErr := r.updateStatus(ctx, model, ConditionProgressing, metav1.ConditionTrue, ReasonRepoListingPending, listErr.Error()); updateErr != nil {
				logger.Error(updateErr, "Failed to update status while the repository listing runs")
			}
			return ctrl.Result{RequeueAfter: repoListingPendingRequeue}, nil
		}
		if listErr != nil && fileSetErr == nil {
			model.Status.Phase = PhaseFailed
			model.Status.StagedFiles = nil
			if updateErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "RepoListingFailed",
				"spec.files has a glob and listing the source repository failed: "+listErr.Error()); updateErr != nil {
				logger.Error(updateErr, "Failed to update status after repository listing failure")
			}
			llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
			return ctrl.Result{RequeueAfter: time.Minute}, nil
		}
		var plan *StagingPlan
		var err error
		if fileSetErr != nil {
			// The listing pod resolved spec.files against the full listing.
			err = fileSetErr
		} else {
			plan, err = ResolveFileSet(model.Spec.Files, model.Spec.Mmproj, hfFilePaths(repoFiles), model.Spec.FileDestinations)
		}
		if err != nil {
			model.Status.Phase = PhaseFailed
			if updateErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, "InvalidFileSet", err.Error()); updateErr != nil {
				logger.Error(updateErr, "Failed to update status after invalid file set")
			}
			llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
			return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
		}
		r.setUnmatchedFilePatterns(model, plan)
		model.Status.StagedFiles = plan.Files
		if total, ok := hfTotalSize(repoFiles, plan.originNames()); ok {
			stagedSize = formatBytes(total)
		}
	} else {
		r.setUnmatchedFilePatterns(model, nil)
		model.Status.StagedFiles = nil
	}

	model.Status.Phase = PhaseReady
	model.Status.Path = ""
	model.Status.CacheKey = cacheKey
	// No measured size yet. A literal "0" reads as a measurement to the CLI and
	// to the metal agent's admission check; an empty string reads as unknown.
	model.Status.Size = ""

	// For remote http(s) GGUF sources, read the metadata via an HTTP range
	// (header-only) request so Status carries architecture/layers/size without
	// the controller downloading the whole file. The full model bytes are
	// fetched only by the per-isvc init container. Non-fatal: a metadata read
	// failure (air-gapped, unreachable, non-GGUF) must not block the model from
	// reaching Ready, since the workload still resolves the source itself.
	if (isRemoteHTTPSource(model.Spec.Source) || isS3Source(model.Spec.Source)) && model.Status.GGUF == nil {
		if ggufMeta, size, err := r.parseRemoteGGUFMetadata(ctx, model); err != nil {
			logger.Info("Failed to read remote GGUF metadata (non-fatal)", "source", model.Spec.Source, "error", err)
		} else {
			model.Status.GGUF = ggufMeta
			if size > 0 {
				model.Status.Size = formatBytes(size)
			}
		}
	}

	// The listing sizes the whole staged set; a probe of the source base
	// names one file that staging does not write, so the staged total wins.
	if stagedSize != "" {
		model.Status.Size = stagedSize
	}

	model.Status.AcceleratorReady = r.checkAcceleratorAvailability(ctx, model)
	now := metav1.Now()
	model.Status.LastUpdated = &now

	// A model reaching Ready through this no-download path may still carry
	// Progressing/Degraded conditions from an earlier copy or download
	// attempt; clear them so a Ready model is not also reported Degraded.
	if err := r.clearProgressConditions(ctx, model); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.updateStatus(ctx, model, "Available", metav1.ConditionTrue, reason, message); err != nil {
		return ctrl.Result{}, err
	}

	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "success").Inc()
	logger.Info("Runtime-resolved model ready", "source", model.Spec.Source)
	return ctrl.Result{}, nil
}

// verifySHA256 computes the SHA256 hash of the file and verifies it against the
// spec if provided. The computed hash is always stored in status.
func (r *ModelReconciler) verifySHA256(ctx context.Context, model *inferencev1alpha1.Model, filePath string) error {
	logger := log.FromContext(ctx)

	computedHash, err := computeFileSHA256(filePath)
	if err != nil {
		return fmt.Errorf("failed to compute SHA256: %w", err)
	}

	model.Status.SHA256 = computedHash
	logger.Info("Computed model file SHA256", "sha256", computedHash)

	if model.Spec.SHA256 != "" {
		if !strings.EqualFold(computedHash, model.Spec.SHA256) {
			return fmt.Errorf("SHA256 mismatch: expected %s, got %s", model.Spec.SHA256, computedHash)
		}
		logger.Info("SHA256 integrity check passed")
	}

	return nil
}

func (r *ModelReconciler) fetchModel(ctx context.Context, source, dest string) (int64, error) {
	if isLocalSource(source) {
		return r.copyLocalModel(ctx, source, dest)
	}
	return r.downloadModel(ctx, source, dest)
}

func (r *ModelReconciler) copyLocalModel(ctx context.Context, source, dest string) (int64, error) {
	logger := log.FromContext(ctx)

	localPath := getLocalPath(source)
	logger.Info("Copying local model", "source", localPath, "dest", dest)

	srcFile, err := os.Open(localPath)
	if err != nil {
		return 0, fmt.Errorf("failed to open local model file: %w", err)
	}
	defer func() {
		if closeErr := srcFile.Close(); closeErr != nil {
			logger.Error(closeErr, "Failed to close source file")
		}
	}()

	srcInfo, err := srcFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to stat local model file: %w", err)
	}

	// Write to temp file in the same directory, then atomic rename
	destDir := filepath.Dir(dest)
	tmpFile, err := os.CreateTemp(destDir, ".model-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }() // clean up on any failure

	size, err := io.Copy(tmpFile, srcFile)
	if closeErr := tmpFile.Close(); closeErr != nil {
		logger.Error(closeErr, "Failed to close temp file")
	}
	if err != nil {
		return 0, fmt.Errorf("failed to copy model file: %w", err)
	}

	if size != srcInfo.Size() {
		return 0, fmt.Errorf("copy incomplete: expected %d bytes, got %d", srcInfo.Size(), size)
	}

	if err := os.Rename(tmpPath, dest); err != nil {
		return 0, fmt.Errorf("failed to rename temp file to final path: %w", err)
	}

	logger.Info("Local model copied successfully", "size", size)
	return size, nil
}

func (r *ModelReconciler) downloadModel(ctx context.Context, source, dest string) (int64, error) {
	logger := log.FromContext(ctx)

	logger.Info("Downloading model", "source", source, "dest", dest)
	// Fetch through the SSRF-guarded client, never http.DefaultClient: remote
	// sources are normally runtime-resolved and do not reach this sink today,
	// but if a future routing change lets one through, the download must obey
	// the same private-range guard as the metadata reads (GHSA-jw3m-8q7m-f35r).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to download: %w", err)
	}
	resp, err := r.metadataClient().Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to download: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			logger.Error(closeErr, "Failed to close response body")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("bad status: %s", resp.Status)
	}

	// Write to temp file in the same directory, then atomic rename
	destDir := filepath.Dir(dest)
	tmpFile, err := os.CreateTemp(destDir, ".model-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }() // clean up on any failure

	size, err := io.Copy(tmpFile, resp.Body)
	if closeErr := tmpFile.Close(); closeErr != nil {
		logger.Error(closeErr, "Failed to close temp file")
	}
	if err != nil {
		return 0, fmt.Errorf("failed to write file: %w", err)
	}

	// Validate Content-Length if the server provided one
	if resp.ContentLength > 0 && size != resp.ContentLength {
		return 0, fmt.Errorf("download incomplete: expected %d bytes, got %d", resp.ContentLength, size)
	}

	if err := os.Rename(tmpPath, dest); err != nil {
		return 0, fmt.Errorf("failed to rename temp file to final path: %w", err)
	}

	return size, nil
}

// clearProgressConditions flips any Progressing or Degraded conditions on the
// model to False. A model that reaches Ready through a no-download path can
// still carry Progressing/Degraded conditions written by an earlier copy or
// download attempt (for example a Metal local-path model wedged in Copying
// under an operator version that predates the no-download path). Leaving them
// set reports a Ready model as also Degraded, which is contradictory.
func (r *ModelReconciler) clearProgressConditions(ctx context.Context, model *inferencev1alpha1.Model) error {
	for _, condType := range []string{ConditionProgressing, ConditionDegraded} {
		for _, c := range model.Status.Conditions {
			if c.Type == condType && c.Status != metav1.ConditionFalse {
				if err := r.updateStatus(ctx, model, condType, metav1.ConditionFalse,
					"Superseded", "Model reached Ready without a controller-side download"); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

func (r *ModelReconciler) updateStatus(ctx context.Context, model *inferencev1alpha1.Model, condType string, status metav1.ConditionStatus, reason, message string) error {
	condition := metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: model.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}

	found := false
	for i, cond := range model.Status.Conditions {
		if cond.Type == condType {
			model.Status.Conditions[i] = condition
			found = true
			break
		}
	}
	if !found {
		model.Status.Conditions = append(model.Status.Conditions, condition)
	}

	return r.Status().Update(ctx, model)
}

// checkAcceleratorAvailability reports whether the accelerator the Model
// requests is actually present in the cluster, so status.acceleratorReady
// reflects reality instead of always being true (#230). CPU and an unset
// accelerator are always available. Metal runs on an off-cluster metal-agent
// for which the operator has no reliable in-cluster liveness signal yet, so it
// is treated as available (probing the agent is a follow-up). GPU accelerators
// (cuda/rocm/intel) and npu require at least one Node advertising the matching
// extended resource in its capacity (npu.intel.com/accel for npu).
//
//nolint:unparam
func (r *ModelReconciler) checkAcceleratorAvailability(ctx context.Context, model *inferencev1alpha1.Model) bool {
	if model == nil || model.Spec.Hardware == nil {
		return true
	}
	accel := strings.ToLower(strings.TrimSpace(model.Spec.Hardware.Accelerator))
	switch accel {
	case "", acceleratorCPU:
		return true
	case acceleratorMetal:
		return true
	}

	// DRA path: if the model uses resourceClaims, check that the referenced
	// ResourceClaim or ResourceClaimTemplate exists. Return false on NotFound
	// so AcceleratorReady reflects reality; fail-open (true) for transient or
	// RBAC errors.
	if model.Spec.Hardware.GPU != nil && len(model.Spec.Hardware.GPU.ResourceClaims) > 0 {
		return r.hasDRAAvailability(ctx, model.Namespace, model.Spec.Hardware.GPU.ResourceClaims)
	}

	// Honor the GPU resourceName override so the readiness check validates
	// the same extended resource the pod will actually request.
	if model.Spec.Hardware.GPU != nil {
		if override := strings.TrimSpace(model.Spec.Hardware.GPU.ResourceName); override != "" {
			return r.nodeHasResource(ctx, corev1.ResourceName(override))
		}
	}

	var resName corev1.ResourceName
	switch accel {
	case acceleratorCUDA:
		resName = nvidiaGPUResourceName
	default:
		// rocm, intel, npu, and any other GPU vendor resolveGPUResourceName knows.
		// rocm resolves to the shared devic.es/dri-render device resource (one
		// resource per physical AMD GPU serves both the Vulkan and ROCm tiers;
		// #701), NOT amd.com/gpu, so the readiness check validates the resource
		// the pod will actually request.
		resName = resolveGPUResourceName(model)
	}

	return r.nodeHasResource(ctx, resName)
}

// nodeHasResource reports whether any node in the cluster advertises the
// given extended resource in its capacity. Returns true on a node-list error
// (fail-open) so a transient or RBAC failure does not spuriously mark the
// accelerator unavailable.
func (r *ModelReconciler) nodeHasResource(ctx context.Context, res corev1.ResourceName) bool {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		log.FromContext(ctx).Error(err,
			"nodeHasResource: listing nodes failed; assuming available",
			"resource", res)
		return true
	}
	for i := range nodes.Items {
		if q, ok := nodes.Items[i].Status.Capacity[res]; ok && !q.IsZero() {
			return true
		}
	}
	return false
}

// hasDRAAvailability checks whether the DRA ResourceClaim or ResourceClaimTemplate
// referenced by each claim in the model's GPU spec exists. Returns false if any
// claim is NotFound; returns true if all claims are found or on transient/RBAC
// errors (fail-open).
func (r *ModelReconciler) hasDRAAvailability(ctx context.Context, namespace string, claims []corev1.PodResourceClaim) bool {
	for _, claim := range claims {
		if claim.ResourceClaimName != nil {
			var rc resourcev1.ResourceClaim
			if err := r.Get(ctx, types.NamespacedName{Name: *claim.ResourceClaimName, Namespace: namespace}, &rc); err != nil {
				if errors.IsNotFound(err) {
					log.FromContext(ctx).Info("DRA ResourceClaim not found; accelerator not ready",
						"resourceClaim", *claim.ResourceClaimName)
					return false
				}
				// Transient or RBAC error: fail-open.
				log.FromContext(ctx).Error(err,
					"hasDRAAvailability: getting ResourceClaim failed; assuming available",
					"resourceClaim", *claim.ResourceClaimName)
				return true
			}
		} else if claim.ResourceClaimTemplateName != nil {
			var rct resourcev1.ResourceClaimTemplate
			if err := r.Get(ctx, types.NamespacedName{Name: *claim.ResourceClaimTemplateName, Namespace: namespace}, &rct); err != nil {
				if errors.IsNotFound(err) {
					log.FromContext(ctx).Info("DRA ResourceClaimTemplate not found; accelerator not ready",
						"resourceClaimTemplate", *claim.ResourceClaimTemplateName)
					return false
				}
				// Transient or RBAC error: fail-open.
				log.FromContext(ctx).Error(err,
					"hasDRAAvailability: getting ResourceClaimTemplate failed; assuming available",
					"resourceClaimTemplate", *claim.ResourceClaimTemplateName)
				return true
			}
		}
	}
	return true
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// computeCacheKey is retained as a thin wrapper around cachekey.Compute for
// call sites that pre-date the shared package; it exists so the controller
// package compiles without touching the many `computeCacheKey(source)` sites
// that only need an unconditional fingerprint. New code should import
// github.com/defilantech/llmkube/pkg/cachekey directly.
func computeCacheKey(source string) string {
	return cachekey.Compute(source)
}

// ggufMetadataFromParsed maps a parsed GGUF header into the status type. All
// three parse paths (local file, remote http(s), s3) share it so a new field
// is populated at every site by construction; the local and remote paths are
// pinned by test, the s3 path is covered only by this shared helper.
func ggufMetadataFromParsed(parsed *gguf.GGUFFile) *inferencev1alpha1.GGUFMetadata {
	meta := &inferencev1alpha1.GGUFMetadata{
		Architecture:  parsed.Architecture(),
		ModelName:     parsed.Name(),
		Quantization:  parsed.Quantization(),
		ContextLength: parsed.ContextLength(),
		EmbeddingSize: parsed.EmbeddingLength(),
		LayerCount:    parsed.BlockCount(),
		HeadCount:     parsed.HeadCount(),
		HeadCountKV:   parsed.HeadCountKV(),
		KeyLength:     parsed.KeyLength(),
		ValueLength:   parsed.ValueLength(),
		TensorCount:   parsed.Header.TensorCount,
		FileVersion:   parsed.Header.Version,
		License:       license.Normalize(parsed.License()),
		PoolingType:   parsed.PoolingType(),
	}
	// A hybrid keeps a KV cache only on some of its layers, and whether the
	// header said so is exactly what a first start of a remote source cannot
	// work out for itself: the file is not on the machine yet. Record it with
	// the rest of the shape, from whichever read this is (local, http(s) or
	// s3), so the agent sizes that first start from the real layout.
	meta.KVHeadLayers, meta.RecurrentStatePerSeq = gguf.KVLayout(parsed)
	return meta
}

func (r *ModelReconciler) parseGGUFMetadata(path string) (*inferencev1alpha1.GGUFMetadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open model file: %w", err)
	}
	defer func() { _ = f.Close() }()

	parsed, err := gguf.Parse(bufio.NewReader(f))
	if err != nil {
		return nil, fmt.Errorf("failed to parse GGUF: %w", err)
	}

	return ggufMetadataFromParsed(parsed), nil
}

// parseRemoteGGUFMetadata reads GGUF metadata from a remote http(s) URL using a
// header-only range read (pkg/gguf.ParseFromURL) so the controller never
// downloads the whole model. It also issues a HEAD to learn the object size for
// Status.Size; a missing/zero Content-Length yields size 0 (the caller leaves
// Size unchanged). The init container, not the controller, owns the full fetch.
// remoteMetadataTimeout bounds the header-only metadata read so a hung or slow
// model-source host cannot block a reconcile worker (controller-runtime
// contexts carry no default deadline).
const remoteMetadataTimeout = 30 * time.Second

func (r *ModelReconciler) parseRemoteGGUFMetadata(ctx context.Context, model *inferencev1alpha1.Model) (*inferencev1alpha1.GGUFMetadata, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteMetadataTimeout)
	defer cancel()

	source := model.Spec.Source
	httpClient := r.metadataClient()
	var size int64

	if isS3Source(source) {
		// s3:// sources are not fetchable with a plain HTTP client: the object
		// store requires a sigv4-signed request, and the credentials live in the
		// Model's sourceSecretRef (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY /
		// AWS_REGION / AWS_ENDPOINT_URL), which the controller resolves here.
		// This mirrors the signed curl the init container uses in
		// buildS3DownloadCommand, but in-process with Go's AWS signing rather
		// than a shelled curl. Non-fatal: any failure (missing secret, missing
		// endpoint, unreachable store) leaves Status untouched and the model
		// still reaches Ready, since the workload resolves the source itself.
		parsed, s, err := r.parseS3GGUFMetadata(ctx, model)
		if err != nil {
			return nil, 0, err
		}
		return parsed, s, nil
	}

	parsed, err := gguf.ParseFromURLWithClient(ctx, httpClient, source)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to parse remote GGUF: %w", err)
	}

	meta := ggufMetadataFromParsed(parsed)

	size = r.remoteContentLength(ctx, source)
	return meta, size, nil
}

// parseS3GGUFMetadata reads GGUF metadata from an s3:// source. The object
// store requires a sigv4-signed request, so unlike the http(s) path this
// resolves the Model's sourceSecretRef for credentials and signs every request
// in-process (mirroring the signed curl the init container uses in
// buildS3DownloadCommand). The endpoint URL is built from AWS_ENDPOINT_URL plus
// the bucket/key parsed from the s3:// source. Any failure is returned as an
// error and treated as non-fatal by the caller.
func (r *ModelReconciler) parseS3GGUFMetadata(ctx context.Context, model *inferencev1alpha1.Model) (*inferencev1alpha1.GGUFMetadata, int64, error) {
	bucket, key, err := parseS3Source(model.Spec.Source)
	if err != nil {
		return nil, 0, err
	}

	creds, err := r.s3Credentials(ctx, model)
	if err != nil {
		return nil, 0, err
	}
	if creds.Endpoint == "" {
		return nil, 0, fmt.Errorf("s3 source %q: AWS_ENDPOINT_URL not set in secret %q", model.Spec.Source, model.Spec.SourceSecretRef.Name)
	}

	// Path-style endpoint: <endpoint>/<bucket>/<key>. The init container's
	// signed curl uses the same shape (${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}).
	objectURL := strings.TrimRight(creds.Endpoint, "/") + "/" + bucket + "/" + key
	s3Client, err := r.s3Client(creds)
	if err != nil {
		return nil, 0, fmt.Errorf("s3 source %q: %w", model.Spec.Source, err)
	}

	parsed, err := gguf.ParseFromURLWithClient(ctx, s3Client, objectURL)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to parse s3 GGUF: %w", err)
	}

	meta := ggufMetadataFromParsed(parsed)

	return meta, r.s3ContentLength(ctx, s3Client, objectURL), nil
}

// s3Client returns an *http.Client that signs requests to creds.Endpoint with
// SigV4 over the SSRF-guarded metadata transport. A redirect to another origin
// is followed unsigned (see sigv4RoundTripper).
func (r *ModelReconciler) s3Client(creds s3Creds) (*http.Client, error) {
	endpoint, err := url.Parse(creds.Endpoint)
	if err != nil || endpoint.Host == "" {
		return nil, fmt.Errorf("AWS_ENDPOINT_URL %q is not an absolute URL", creds.Endpoint)
	}
	return &http.Client{
		Timeout: remoteMetadataTimeout,
		Transport: &sigv4RoundTripper{
			base:      r.metadataClient().Transport,
			endpoint:  endpoint,
			accessKey: creds.AccessKeyID,
			secretKey: creds.SecretAccessKey,
			region:    creds.Region,
		},
	}, nil
}

// s3Credentials resolves the AWS_* env values from the Model's sourceSecretRef.
// The secret is read from the Model's namespace; the keys mirror what the init
// container's envFrom projection consumes (see buildS3DownloadCommand).
func (r *ModelReconciler) s3Credentials(ctx context.Context, model *inferencev1alpha1.Model) (s3Creds, error) {
	if model.Spec.SourceSecretRef == nil || model.Spec.SourceSecretRef.Name == "" {
		return s3Creds{}, fmt.Errorf("s3 source %q requires spec.sourceSecretRef", model.Spec.Source)
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: model.Spec.SourceSecretRef.Name, Namespace: model.Namespace}, secret); err != nil {
		return s3Creds{}, fmt.Errorf("read sourceSecretRef %q: %w", model.Spec.SourceSecretRef.Name, err)
	}
	return s3Creds{
		AccessKeyID:     string(secret.Data["AWS_ACCESS_KEY_ID"]),
		SecretAccessKey: string(secret.Data["AWS_SECRET_ACCESS_KEY"]),
		Region:          string(secret.Data["AWS_REGION"]),
		Endpoint:        string(secret.Data["AWS_ENDPOINT_URL"]),
	}, nil
}

// s3Creds holds the resolved AWS credentials/endpoint for an s3:// source.
type s3Creds struct {
	AccessKeyID     string
	SecretAccessKey string
	Region          string
	Endpoint        string
}

// s3ContentLength returns the object size from a signed HEAD request, or 0 when
// the store does not report a usable Content-Length. Best-effort: any error
// yields 0 so the caller leaves Status.Size untouched rather than failing.
func (r *ModelReconciler) s3ContentLength(ctx context.Context, httpClient *http.Client, objectURL string) int64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, objectURL, nil)
	if err != nil {
		return 0
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		return 0
	}
	return resp.ContentLength
}

// sigv4RoundTripper signs each request to endpoint with AWS Signature Version
// 4 for the s3 service, then delegates to the wrapped transport (the
// SSRF-guarded one). This is the in-process equivalent of the init container's
// s3_curl helper (s3AuthFn).
// pkg/agent/s3.go carries a copy for the metal-agent; the two share the
// origin check, safehttp.SameOrigin.
//
// A request to any other origin (a redirect the store answered with) passes
// through unsigned and unmodified. The client runs every redirect hop through
// this RoundTripper after it has already dropped Authorization for a
// cross-host redirect, so signing here would hand the access key ID and a
// signature to whatever host the store named (#1955). A presigned-URL redirect
// still works: it carries its own query-string signature.
type sigv4RoundTripper struct {
	base      http.RoundTripper
	endpoint  *url.URL
	accessKey string
	secretKey string
	region    string
}

func (t *sigv4RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !safehttp.SameOrigin(req.URL, t.endpoint) {
		return t.base.RoundTrip(req)
	}
	// Sign a clone: a RoundTripper must not modify the caller's request.
	req = req.Clone(req.Context())

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	// S3 GET/HEAD carry no body; the payload hash is the SHA256 of the empty
	// string. Range GETs and HEAD probes are all body-less.
	payloadHash := sha256Hex(nil)

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	canonicalHeaders, signedHeaders := canonicalHeaders(req)
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		canonicalQuery(req.URL),
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := dateStamp + "/" + t.region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := hmacSHA256([]byte("AWS4"+t.secretKey), dateStamp)
	signingKey = hmacSHA256(signingKey, t.region)
	signingKey = hmacSHA256(signingKey, "s3")
	signingKey = hmacSHA256(signingKey, "aws4_request")

	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))

	auth := "AWS4-HMAC-SHA256 Credential=" + t.accessKey + "/" + scope +
		", SignedHeaders=" + signedHeaders +
		", Signature=" + signature
	req.Header.Set("Authorization", auth)

	return t.base.RoundTrip(req)
}

// canonicalURI percent-encodes each path segment, matching AWS SigV4's
// requirement that the path be URI-encoded (S3 path-style bucket included).
func canonicalURI(u *url.URL) string {
	segments := strings.Split(u.EscapedPath(), "/")
	for i, s := range segments {
		if s == "" {
			continue
		}
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// canonicalQuery sorts and URI-encodes the query parameters per SigV4.
func canonicalQuery(u *url.URL) string {
	vals := u.Query()
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(vals[k][0]))
	}
	return b.String()
}

// canonicalHeaders returns the SigV4 canonical headers block and the
// semicolon-joined signed-header list. Only the host and x-amz-* headers are
// signed, which is sufficient for S3 and keeps the signature stable.
func canonicalHeaders(req *http.Request) (string, string) {
	headers := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-date":           req.Header.Get("x-amz-date"),
		"x-amz-content-sha256": req.Header.Get("x-amz-content-sha256"),
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strings.TrimSpace(headers[k]))
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(keys, ";")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(data))
	return h.Sum(nil)
}

// remoteContentLength returns the object size from a HEAD request, or 0 when the
// server does not report a usable Content-Length. Best-effort: any error yields
// 0 so the caller leaves Status.Size untouched rather than failing the reconcile.
// The request goes through the SSRF-guarded client (GHSA-jw3m-8q7m-f35r).
func (r *ModelReconciler) remoteContentLength(ctx context.Context, source string) int64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, source, nil)
	if err != nil {
		return 0
	}
	resp, err := r.metadataClient().Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		return 0
	}
	return resp.ContentLength
}

// computeFileSHA256 streams a file through SHA256 and returns the hex-encoded hash.
func computeFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("failed to open file for hashing: %w", err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("failed to read file for hashing: %w", err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// ModelReconcileConcurrency is how many Models reconcile at once. The
// controller-runtime default is 1, which makes every slow reconcile a
// head-of-line block for every other Model: a Model waiting on a network
// metadata read, or on a dependency that cannot be read at all (#1597),
// stalls the queue behind it.
//
// Safe to raise here: controller-runtime never reconciles the same object
// concurrently, and ModelReconciler carries no mutable shared state. Its
// fields are configuration set once at startup, and the one lazily-built
// value (metadataHTTPClient) is guarded by a sync.Once.
const ModelReconcileConcurrency = 4

func (r *ModelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	rec := reconcile.Reconciler(r)
	if r.ReconcileDecorator != nil {
		rec = r.ReconcileDecorator(rec)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&inferencev1alpha1.Model{}).
		Named("model").
		WithOptions(controller.Options{MaxConcurrentReconciles: ModelReconcileConcurrency}).
		// The prefetch Jobs this controller creates. Their informer starts
		// with the manager: RBAC must allow list and watch on batch/jobs, or
		// the cache sync fails at startup.
		Owns(&batchv1.Job{}).
		// A service created or retargeted after its Model moves the prefetch
		// target (#2136). Spec changes only: a service's status writes must
		// not fan out into Model reconciles, which write status the service
		// controller watches in turn.
		Watches(
			&inferencev1alpha1.InferenceService{},
			handler.EnqueueRequestsFromMapFunc(r.findModelForInferenceService),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		// A multiNode member's claim created again is empty, whatever this
		// Model staged into the last one (#1752). Creations only: what
		// happens to a claim later does not change what is on it.
		Watches(
			&corev1.PersistentVolumeClaim{},
			handler.EnqueueRequestsFromMapFunc(r.findModelForMemberClaim),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc:  func(event.UpdateEvent) bool { return false },
				DeleteFunc:  func(event.DeleteEvent) bool { return false },
				GenericFunc: func(event.GenericEvent) bool { return false },
			}),
		).
		Complete(rec)
}

func validateExplicitFileSources(model *inferencev1alpha1.Model) error {
	explicit := false
	for _, entry := range model.Spec.Files {
		if strings.Contains(entry, "://") {
			explicit = true
			if _, err := fileEntryPath(entry); err != nil {
				return err
			}
		} else if model.Spec.Source == "" {
			return fmt.Errorf("relative file %q requires spec.source", entry)
		}
	}
	if model.Spec.Source == "" && (len(model.Spec.Files) == 0 || model.Spec.Mmproj != "") {
		return fmt.Errorf("spec.source is required for relative paths")
	}
	if explicit && (isOCISource(model.Spec.Source) || isPVCSource(model.Spec.Source) || isLocalSource(model.Spec.Source) || isMetalModel(model)) {
		return fmt.Errorf("explicit file URLs require in-cluster download staging")
	}
	return nil
}
