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

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/safehttp"
	"github.com/defilantech/llmkube/pkg/gguf"
	"github.com/defilantech/llmkube/pkg/hfsource"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

type ExecutorConfig struct {
	Name        string
	Namespace   string
	ModelSource string
	ModelName   string
	// ServedModelName is the model ID llama-server reports from /v1/models,
	// emitted as --alias. Derived from spec.modelRef (fallback Model name) at
	// the agent boundary, mirroring LlamaCppBackend.BuildArgs. Empty omits the
	// flag, so llama.cpp falls back to the model path.
	ServedModelName string
	// SourceSecret locates the Model's spec.sourceSecretRef in the Model's own
	// namespace, used to resolve credentials for s3:// fetches and the
	// Hugging Face token on the metal path. Nil when the Model names none.
	SourceSecret sourceSecretKey
	// SHA256 is the Model's spec.sha256: the expected hex digest of a
	// downloaded source, mirroring the controller's own verifySHA256. Empty
	// skips verification entirely. A local source (absolute path or
	// file://) is loaded in place and is never hashed, matching the
	// controller's out-of-scope treatment of local sources.
	SHA256      string
	GPULayers   int32
	ContextSize int
	Jinja       bool

	// RopeScaling* map to llama.cpp's RoPE context-extension flags, resolved
	// from InferenceService.spec.ropeScaling at the agent boundary. Empty
	// RopeScalingType omits the flags entirely. Factor maps to --rope-scale;
	// OrigCtx (when > 0) maps to --yarn-orig-ctx.
	RopeScalingType    string
	RopeScalingFactor  string
	RopeScalingOrigCtx int

	// FlashAttention enables llama.cpp's --flash-attn flag. On Apple Silicon
	// this is a clear win for long-context agentic workloads (prevents the
	// ~25% decode degradation observed at 4K+ context on Qwen-class models).
	// Defaults true at the agent → executor boundary.
	FlashAttention bool

	// Mlock pins model weights and KV cache so macOS's wired collector cannot
	// evict our Metal GPU buffers under memory pressure. Defaults true.
	Mlock bool

	// LoadModeSupported selects how Mlock is spelled. llama.cpp 0.5.0 (build
	// 11146) removed --mlock in favour of --load-mode, and the old flag now
	// fails startup with "invalid argument: --mlock". This is a property of
	// the llama-server binary, not the spec: MetalExecutor fills it from its
	// --help probe, so it never reaches computeSpecHash.
	LoadModeSupported bool

	// Threads sets --threads. Zero means auto-detect from performance core
	// count via detectPerfCoreCount(); a non-positive detection result causes
	// the flag to be omitted (let llama-server pick).
	Threads int

	// BatchSize sets --batch-size. Zero falls back to 2048, which prompt
	// processing benchmarks on M-series chips treat as a sweet spot.
	BatchSize int

	// UBatchSize sets --ubatch-size. Zero omits the flag (use llama-server's
	// own default).
	UBatchSize int

	// ParallelSlots maps to --parallel. Values <= 1 omit the flag, which
	// leaves llama-server on its auto default: 4 slots with a unified KV cache
	// (see llamaServerAutoSlots), not 1. That is why the admission estimate
	// charges a hybrid model's recurrent state for 4 sequences.
	ParallelSlots int

	// CacheTypeK / CacheTypeV are the resolved llama.cpp KV cache types,
	// already passed through CRD custom-vs-standard resolution at the agent
	// boundary. Empty omits the corresponding flag.
	CacheTypeK string
	CacheTypeV string

	// MoeCPUOffload maps to --cpu-moe (offload all MoE expert layers to CPU).
	MoeCPUOffload bool

	// MoeCPULayers maps to --n-cpu-moe (offload first N MoE layers to CPU).
	// Zero omits the flag.
	MoeCPULayers int

	// NoKvOffload maps to --no-kv-offload (keep KV cache on host RAM).
	NoKvOffload bool

	// TensorOverrides become repeated --override-tensor flags.
	TensorOverrides []string

	// MetadataOverrides become repeated --override-kv flags.
	MetadataOverrides []string

	// NoWarmup maps to --no-warmup (skip the prompt-processing warmup pass).
	NoWarmup bool

	// ReasoningBudget maps to --reasoning-budget. Zero omits both this and
	// ReasoningBudgetMessage.
	ReasoningBudget int

	// ReasoningBudgetMessage maps to --reasoning-budget-message. Ignored
	// unless ReasoningBudget > 0.
	ReasoningBudgetMessage string

	// Mode is the serving mode (chat, embedding, rerank) resolved from
	// InferenceService.spec.mode. Empty defaults to chat (no extra flags).
	Mode string

	// ModelPoolingType and ModelArchitecture are the GGUF pooling type and
	// architecture the Model's status records (status.gguf); "" when it
	// records none. Embedding mode adds --pooling last when the pooling type
	// is gguf.PoolingTypeUnspecified and MetadataOverrides does not set it
	// (gguf.EmbeddingPoolingDefault, #2580). Both come from Model status, not
	// the InferenceService spec, so computeSpecHash does not cover them: a
	// running engine takes a change at its next start.
	ModelPoolingType  string
	ModelArchitecture string

	// LoraAdapters maps to llama.cpp --lora and --lora-scaled flags, resolved
	// from InferenceService.spec.loraAdapters at the agent boundary. Skipped
	// when ExtraArgs already carries --lora or --lora-scaled.
	LoraAdapters []inferencev1alpha1.LlamaCppLoRAAdapter

	// ExtraArgs are appended to the command line as-is, last, so they can
	// override any earlier flag llama-server emitted (last-wins).
	ExtraArgs []string

	// MetalRuntime is the MetalRuntime the service runs, resolved on this
	// host; nil for every built-in runtime.
	MetalRuntime *resolvedMetalRuntime

	// MetalRuntimeProbes are the probes of a MetalRuntime service: the
	// MetalRuntime's, with the InferenceService's spec.probeOverrides
	// applied. Nil means the MetalRuntime's own.
	MetalRuntimeProbes *metalRuntimeProbes

	// AdmittedMemoryBytes is the charge memory admission took for this
	// start; a MetalRuntime receives it as {memoryMiB}. Zero when admission
	// did not size the start.
	AdmittedMemoryBytes uint64

	// metalRuntimeEngine is what the MetalRuntime executor records about the
	// engine it is starting, for the provisional record.
	metalRuntimeEngine *metalRuntimeEngine

	// BindHost overrides the address an inference engine binds to. Empty
	// means engineBindHost (loopback). The agent's deprecated
	// --legacy-direct-endpoints mode sets this to "0.0.0.0" to restore the
	// pre-trust-boundary behavior of exposing engines directly on the LAN.
	BindHost string

	// OnSpawned, when set, is called right after the child process starts and
	// before the startup health wait. A non-nil error stops the child and fails
	// the start: the agent records every engine it spawns (#2079), and an
	// engine it cannot record must not keep running.
	OnSpawned func(SpawnedProcess) error

	// TurboQuantBits sets the KV cache quantization bit width for the oMLX
	// runtime (3, 6, or 8). Maps to oMLX --kv-cache-quant. When set, the
	// oMLX daemon uses TurboQuant to compress the KV cache, reducing memory
	// usage by up to 67% with minimal speed impact (~7% overhead). Only
	// meaningful for the omlx runtime; ignored by llamacpp and other runtimes.
	// Requires oMLX v0.3.4+ (which introduced 3-bit TurboQuant) or a later
	// dev build (6-bit and 8-bit options).
	// +optional
	TurboQuantBits int

	// PagedSSDCacheDir maps to oMLX --paged-ssd-cache-dir. When non-empty,
	// the oMLX daemon uses a paged cache backed by the specified directory,
	// allowing models to exceed available RAM by paging KV cache blocks to
	// SSD. Only meaningful for the omlx runtime; ignored by llamacpp and
	// other runtimes.
	PagedSSDCacheDir string

	// HotCacheMaxSize maps to oMLX --hot-cache-max-size. A string value like
	// "100GB" or "50GB". Only meaningful for the omlx runtime; ignored by
	// llamacpp and other runtimes.
	HotCacheMaxSize string

	// PagedSSDCacheMaxSize maps to oMLX --paged-ssd-cache-max-size. A string
	// value like "200GB" or "500GB". Only meaningful for the omlx runtime;
	// ignored by llamacpp and other runtimes.
	PagedSSDCacheMaxSize string
}

// ProcessExecutor is the interface that both llama-server and oMLX executors
// implement. It abstracts process lifecycle so the agent is runtime-agnostic.
type ProcessExecutor interface {
	StartProcess(ctx context.Context, config ExecutorConfig) (*ManagedProcess, error)
	StopProcess(pid int) error
}

// DefaultLlamaServerStartupTimeout is how long the agent waits for a freshly
// spawned llama-server to respond on /health. Was 30s historically; that's
// fine for sub-30 GB models but breaks for anything larger because llama.cpp's
// mlock pass + warmup grows roughly linearly with model size. Empirically an
// 84 GB model (MiniMax M2.7 IQ3_S on M5 Max) takes ~30+ seconds just for
// mlock; the original timeout would kill the process just before it would
// have been ready. 120s gives generous headroom for the largest models that
// fit in 128 GB unified memory while still failing fast on real breakage.
const DefaultLlamaServerStartupTimeout = 120 * time.Second

type MetalExecutor struct {
	llamaServerBin string
	modelStorePath string
	logger         *zap.SugaredLogger
	startupTimeout time.Duration
	// fixedPort, when non-zero, is the port every spawned llama-server binds
	// instead of an ephemeral one. Set via SetPort. A fixed port gives native
	// OpenAI-compatible clients a stable endpoint across process respawns.
	fixedPort int

	// k8sClient lets the executor resolve a Model's sourceSecretRef for s3://
	// credentials (resolveS3Credentials) and the Hugging Face token
	// (resolveHFAuth), in the Model's own namespace. Optional: when nil, s3://
	// sources fail with a clear message rather than silently falling through
	// to an anonymous GET. Set via WithKubeClient.
	k8sClient client.Client
	caCerts   [][]byte
	// allowUnlabeledSourceSecrets lets getSourceSecret read a sourceSecretRef
	// Secret without the model-source-credentials marker (the deprecated
	// --allow-unlabeled-source-secrets flag). Set via
	// WithAllowUnlabeledSourceSecrets.
	allowUnlabeledSourceSecrets bool

	// downloadAllow is the parsed --allowed-download-hosts list: hosts and
	// CIDRs the SSRF guard lets through even though they resolve to a
	// private, loopback or link-local address. Parsed once, by
	// WithAllowedDownloadHosts; the zero value allowlists nothing.
	downloadAllow safehttp.Allowlist
	// lookupNetIP resolves hostnames for the download clients. Nil (the
	// production value) keeps the system resolver; tests pin a hostname to a
	// local server through it.
	lookupNetIP safehttp.LookupFunc
	// maxDownloadBytes caps the bytes a single model download may write,
	// counting bytes a resume already has on disk (the --max-download-size
	// flag, set by WithMaxDownloadBytes). Zero, the default, is no cap.
	maxDownloadBytes int64
	// freeSpaceHeadroom is the free space a download must leave on the model
	// store's filesystem (#2409). freeBytes reports that filesystem's free
	// space; nil means filesystemFreeBytes. Tests set it.
	freeSpaceHeadroom int64
	freeBytes         func(path string) (uint64, error)
	// downloadRecords notes which Model each download is for, so the model
	// store cleanup can tell when none is left (#2409). Nil records nothing.
	downloadRecords *downloadRecords

	// helpProbe returns llama-server's --help output, run with env; a seam so
	// tests can fake the binary. loadMode caches the result of probing it
	// (see supportsLoadMode).
	helpProbe func(ctx context.Context, bin string, env []string) (string, error)
	loadMode  loadModeCache
	// childTracker holds the reaper of every llama-server this executor
	// spawned, so StopProcess never waits on a PID twice.
	childTracker
	// engineEnv builds the environment of every llama-server this executor
	// runs, the --help probe included.
	engineEnv
}

// Option configures a MetalExecutor. Used to wire the Kubernetes client the
// s3 fetch path needs.
type Option func(*MetalExecutor)

// WithKubeClient attaches the agent's controller-runtime client so ensureModel
// can resolve sourceSecretRef. The Secret is read from the namespace of the
// Model that names it (sourceSecretKeyFor), not from a namespace fixed at
// construction: one executor serves every namespace the agent watches.
// caCerts is the set of PEM CA bundles the operator trusts (from the same
// caCertConfigMap the controller uses), so a private MinIO behind a
// self-signed CA is reachable.
func WithKubeClient(c client.Client, caCerts [][]byte) Option {
	return func(e *MetalExecutor) {
		e.k8sClient = c
		e.caCerts = caCerts
	}
}

// WithAllowedDownloadHosts sets the hostnames and CIDRs that model downloads
// may reach even though they resolve to a private, loopback or link-local
// address (the --allowed-download-hosts flag), for example a LAN MinIO.
func WithAllowedDownloadHosts(entries []string) Option {
	return func(e *MetalExecutor) {
		e.downloadAllow = safehttp.ParseAllowlist(entries)
	}
}

// WithDownloadFreeSpaceHeadroom sets the free space a download must leave on
// the model store's filesystem (--download-free-space-headroom). Negative is
// treated as zero; zero still refuses a download that does not fit.
func WithDownloadFreeSpaceHeadroom(n int64) Option {
	return func(e *MetalExecutor) {
		e.freeSpaceHeadroom = max(n, 0)
	}
}

// WithMaxDownloadBytes caps the bytes one model download may write (the
// --max-download-size flag). Zero or a negative value leaves downloads
// uncapped.
func WithMaxDownloadBytes(n int64) Option {
	return func(e *MetalExecutor) {
		e.maxDownloadBytes = max(n, 0)
	}
}

func NewMetalExecutor(llamaServerBin, modelStorePath string, logger *zap.SugaredLogger, opts ...Option) *MetalExecutor {
	e := &MetalExecutor{
		llamaServerBin: llamaServerBin,
		modelStorePath: modelStorePath,
		logger:         logger,
		startupTimeout: DefaultLlamaServerStartupTimeout,
		helpProbe:      execHelpProbe,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// llamaServerEnv is the environment of every llama-server this executor runs,
// the --help probe included: the filtered agent environment (see
// buildEngineEnv) with the Metal backend switched on.
func (e *MetalExecutor) llamaServerEnv() []string {
	return e.childEnv(
		"GGML_METAL_ENABLE=1",
		"GGML_METAL_PATH_RESOURCES=/usr/local/share/llama.cpp",
	)
}

// SetStartupTimeout overrides the default llama-server startup timeout.
// Values <= 0 are coerced back to DefaultLlamaServerStartupTimeout.
func (e *MetalExecutor) SetStartupTimeout(d time.Duration) {
	if d <= 0 {
		d = DefaultLlamaServerStartupTimeout
	}
	e.startupTimeout = d
}

// SetPort fixes the port every spawned llama-server binds. A value <= 0
// (the default) keeps the historical behavior of allocating an ephemeral
// port per process. Only one llama-server can use a given fixed port, which
// matches the one-process-per-agent expectation of the Metal path.
func (e *MetalExecutor) SetPort(port int) {
	if port < 0 {
		port = 0
	}
	e.fixedPort = port
}

func (e *MetalExecutor) StartProcess(ctx context.Context, config ExecutorConfig) (*ManagedProcess, error) {
	modelPath, err := e.ensureRecordedModel(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure model: %w", err)
	}

	port := e.fixedPort
	if port == 0 {
		var err error
		port, err = e.allocatePort()
		if err != nil {
			return nil, fmt.Errorf("failed to allocate port: %w", err)
		}
	}

	args := e.llamaServerArgs(ctx, modelPath, port, config)

	cmd := exec.Command(e.llamaServerBin, args...)
	// Its own process group, so launchd's termination of the agent's group does
	// not reach the engine and a restarted agent can adopt it (#2079).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = e.modelStorePath // relative paths in engine flags resolve inside the model store

	cmd.Env = e.llamaServerEnv()

	// Capture child stdout/stderr to a per-process log file, mirroring the
	// mlx-server executor. Without it a llama-server that rejects a flag and
	// exits leaves no trail. The path is stable per (namespace, name) so
	// operators can tail it across restarts.
	logPath := e.processLogPath(config.Namespace, config.Name)
	logFile, err := openEngineLog("llama-server", logPath)
	if err != nil {
		return nil, err
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("failed to start llama-server: %w", err)
	}
	// The child holds the fd; close our handle.
	_ = logFile.Close()
	exit := e.trackChild(cmd)
	if err := e.afterSpawn(config, cmd, exit, port, modelPath, logPath); err != nil {
		return nil, err
	}

	process := &ManagedProcess{
		Name:      config.Name,
		Namespace: config.Namespace,
		PID:       cmd.Process.Pid,
		Port:      port,
		ModelPath: modelPath,
		StartedAt: time.Now(),
		Healthy:   false,
		exit:      exit,
		logPath:   logPath,
	}

	if err := e.waitForHealthy(port, e.startupTimeout, exit.done); err != nil {
		if errors.Is(err, errChildExited) {
			// Already reaped: nothing to stop, and its PID may be reused.
			e.untrackChild(process.PID)
			return nil, withLogTail(
				fmt.Errorf("llama-server %w (%s)", err, exit.status()), logPath)
		}
		if stopErr := e.StopProcess(process.PID); stopErr != nil {
			e.logger.Warnw("failed to stop unhealthy process after health check failure",
				"pid", process.PID, "port", port, "error", stopErr)
		}
		return nil, withLogTail(
			fmt.Errorf("process failed health check after %s: %w", e.startupTimeout, err), logPath)
	}

	process.Healthy = true
	return process, nil
}

func (e *MetalExecutor) StopProcess(pid int) error {
	return e.stopChild(pid)
}

// processLogPath returns the per-process log file for llama-server's
// stdout/stderr, named like the mlx-server and vllm-swift logs beside it.
func (e *MetalExecutor) processLogPath(namespace, name string) string {
	return filepath.Join(e.modelStorePath, fmt.Sprintf("llama-server-%s-%s.log", namespace, name))
}

// ensureRecordedModel is ensureModel plus the download records the model store
// cleanup works from. The claim comes first, so a cleanup pass that already
// found the Model unreferenced does not delete the file under this start.
func (e *MetalExecutor) ensureRecordedModel(ctx context.Context, config ExecutorConfig) (string, error) {
	record := e.downloadRecords != nil && !isLocalModelSource(config.ModelSource)
	slot := modelCacheSlot(e.modelStorePath, config.ModelName, config.ModelSource)
	var before os.FileInfo
	if record {
		before, record = e.downloadRecords.claim(slot, config.Namespace, config.ModelName)
	}
	path, err := e.ensureModel(ctx, config.ModelSource, config.ModelName, config.SourceSecret, config.SHA256)
	if err == nil && record {
		e.downloadRecords.published(slot, config.Namespace, config.ModelName, before)
	}
	return path, err
}

func (e *MetalExecutor) ensureModel(
	ctx context.Context, source, name string, secretRef sourceSecretKey, expectedSHA256 string,
) (string, error) {
	localPath := modelCacheSlot(e.modelStorePath, name, source)
	local := isLocalModelSource(source)

	// For a source the agent downloads, the cache slot is written only by
	// this agent, so it is examined with Lstat and anything other than a
	// regular file there (a planted symlink above all) is refused rather than
	// followed and loaded. A local source keeps the historical Stat: it is
	// loaded in place and the allowed-roots policy governs its path, which may
	// legitimately be a symlink inside a root.
	stat := os.Lstat
	if local {
		stat = os.Stat
	}
	info, statErr := stat(localPath)
	if statErr == nil && !local && !info.Mode().IsRegular() {
		return "", &ModelCacheEntryNotRegularError{Path: localPath, Mode: info.Mode()}
	}
	if statErr == nil && info.Size() > 0 {
		// A local source is loaded in place, never through the model store's
		// cache slot, so a file that happens to sit there is not this
		// source's cache and is never digest-checked. Same for a Model with
		// no spec.sha256: keep the historical trust-by-presence behavior.
		if local || expectedSHA256 == "" {
			e.logger.Debugw("model already downloaded", "path", localPath)
			return localPath, nil
		}
		verified, err := e.verifyCachedDigest(localPath, expectedSHA256)
		if err != nil {
			return "", err
		}
		if verified {
			e.logger.Debugw("model already downloaded", "path", localPath)
			return localPath, nil
		}
		e.logger.Warnw("cached model failed SHA256 verification; re-downloading",
			"path", localPath)
		_ = os.Remove(localPath)
		_ = os.Remove(sha256StampPath(localPath))
	}

	// A local source lives on this host and is loaded in place (#1919); the
	// Model controller marks it Ready without a download for exactly that
	// reason. Handing it to fetchModel would GET a bare path.
	if local {
		return resolveLocalModelSource(source)
	}

	if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
		return "", fmt.Errorf("failed to create model directory: %w", err)
	}

	e.logger.Infow("downloading model", "source", source, "destination", localPath)
	if err := e.fetchModel(ctx, source, localPath, secretRef, expectedSHA256); err != nil {
		return "", fmt.Errorf("failed to download model: %w", err)
	}

	e.logger.Infow("model downloaded", "path", localPath)
	return localPath, nil
}

// ModelCacheEntryNotRegularError reports that the cache slot a downloaded
// model source is stored in (<store>/<model>/<file>) holds something other
// than a regular file, typically a symlink. The agent refuses to follow it:
// that slot is written only by the agent, and a link there would make the
// engine load whatever file it names, outside the allowed roots and the
// digest check. Before local sources existed, a symlink placed in that slot
// was a common way to serve a hand-placed GGUF, so the message names the
// supported replacement. It is a distinct type so handleStartProcessError can
// refuse it with EventReasonModelSourceNotAllowed (a status field and a
// Warning Event) instead of a log line repeated on every reconcile.
type ModelCacheEntryNotRegularError struct {
	Path string
	Mode os.FileMode
}

func (e *ModelCacheEntryNotRegularError) Error() string {
	return fmt.Sprintf("refusing model cache entry %s: not a regular file (mode %s); the agent does not follow "+
		"a symlink in the cache slot of a downloaded source. Remove it to re-download, or to serve a file already "+
		"on this host set the Model's spec.source to its absolute path or a file:// URI and add its directory "+
		"to --allowed-model-roots", e.Path, e.Mode)
}

// checkModelCacheSlot refuses a cache slot for a downloaded source that
// exists and is not a regular file. A missing slot is fine: it is about to
// be downloaded.
func checkModelCacheSlot(localPath string) error {
	info, err := os.Lstat(localPath)
	if err != nil || info.Mode().IsRegular() {
		return nil
	}
	return &ModelCacheEntryNotRegularError{Path: localPath, Mode: info.Mode()}
}

// modelCacheSlot is where the llama-server executor caches a downloaded
// source: <store>/<model name>/<basename of the source>.
func modelCacheSlot(modelStorePath, modelName, source string) string {
	return filepath.Join(modelStorePath, modelName, filepath.Base(source))
}

// verifyCachedDigest reports whether the model file already at localPath
// satisfies expectedSHA256 (assumed non-empty; callers skip this entirely
// when Model.spec.sha256 is unset). The sidecar stamp is consulted first so a
// repeat StartProcess for an already-verified model does not re-hash a
// potentially huge file on every restart; a stamp that is missing or does not
// match expectedSHA256 falls back to hashing the file once, and a successful
// hash writes a fresh stamp so the next check is free again.
func (e *MetalExecutor) verifyCachedDigest(localPath, expectedSHA256 string) (bool, error) {
	if fi, err := os.Stat(localPath); err == nil {
		stamp := readSHA256Stamp(localPath)
		if stamp != "" && strings.EqualFold(stamp, sha256StampValue(expectedSHA256, fi)) {
			return true, nil
		}
	}

	computed, err := hashFile(localPath)
	if err != nil {
		return false, fmt.Errorf("failed to compute SHA256 of cached model %s: %w", localPath, err)
	}
	if !strings.EqualFold(computed, expectedSHA256) {
		return false, nil
	}
	if err := writeSHA256Stamp(localPath, computed); err != nil {
		e.logger.Warnw("failed to write SHA256 stamp", "path", localPath, "error", err)
	}
	return true, nil
}

// isLocalModelSource reports whether source names a file on this host: an
// absolute path or a file:// URI (scheme matched case-insensitively). It
// mirrors isLocalSource in internal/controller/source.go, which decides that
// the controller leaves such a source to the agent.
func isLocalModelSource(source string) bool {
	return hasFileScheme(source) || strings.HasPrefix(source, "/")
}

func hasFileScheme(source string) bool {
	const scheme = "file://"
	return len(source) >= len(scheme) && strings.EqualFold(source[:len(scheme)], scheme)
}

// localSourcePath strips a file:// scheme (matched case-insensitively) from a
// local model source, returning the path as given (not cleaned or resolved).
func localSourcePath(source string) string {
	if hasFileScheme(source) {
		return source[len("file://"):]
	}
	return source
}

// resolveLocalModelSource returns the path llama-server should load for a
// local source, or an error naming the path when it cannot be loaded. The path
// is returned as given, not symlink-resolved: llama.cpp looks for split GGUF
// siblings next to the path it is handed, and a Hugging Face cache snapshot
// links each shard to a hash-named blob, so resolving would break split loads.
// os.Stat still follows the link, so a dangling one is reported as missing.
func resolveLocalModelSource(source string) (string, error) {
	path := localSourcePath(source)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("local model source %q must be an absolute path on the Metal host", path)
	}
	path = filepath.Clean(path)

	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("local model source %q not found on this host: the file must exist on the Metal host", path)
	case err != nil:
		return "", fmt.Errorf("local model source %q is not readable on this host: %w", path, err)
	case info.IsDir():
		return "", fmt.Errorf("local model source %q is a directory; llama-server needs a GGUF file", path)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("local model source %q is not a regular file", path)
	case info.Size() == 0:
		return "", fmt.Errorf("local model source %q is empty", path)
	}
	return path, nil
}

// fetchModel downloads source to filePath. s3:// sources are routed through a
// sigv4-signed client (the metal half of #1449, which #1450 fixed for the
// controller path): the raw source never reaches a plain GET.
func (e *MetalExecutor) fetchModel(
	ctx context.Context, source, filePath string, secretRef sourceSecretKey, expectedSHA256 string,
) error {
	if isS3Source(source) {
		return e.downloadS3(ctx, source, filePath, secretRef, expectedSHA256)
	}
	// Gated and private Hugging Face repositories need a bearer token (#1750),
	// and so does a Hugging Face mirror named by HF_ENDPOINT (#1900). Both come
	// from the same sourceSecretRef the S3 path uses, and the token is attached
	// only for Hugging Face sources or a source on the HF_ENDPOINT host, so a
	// Model pointing at another host never sees it. The hf:// source
	// downloadFile receives is resolved to its huggingface.co form before the
	// request is built, so the scheme works the same as the init-container path.
	var token string
	if secretRef != nil {
		secretToken, hfEndpoint, err := e.resolveHFAuth(ctx, secretRef)
		if err != nil {
			return err
		}
		if isHFAuthHostForEndpoint(source, hfEndpoint) {
			token = secretToken
		}
	}
	return e.downloadFile(ctx, source, filePath, token, expectedSHA256)
}

// downloadS3 fetches an s3:// source into filePath using AWS SigV4 signing and
// the operator's trusted CA bundle, mirroring the controller's parseS3GGUFMetadata
// (internal/controller/model_controller.go) and the init container's signed curl
// (buildS3DownloadCommand, internal/controller/model_storage.go). secretRef is
// the Model's spec.sourceSecretRef; when nil the fetch fails clearly rather than
// falling back to an anonymous GET.
func (e *MetalExecutor) downloadS3(
	ctx context.Context, source, filePath string, secretRef sourceSecretKey, expectedSHA256 string,
) error {
	bucket, _, err := parseS3Source(source)
	if err != nil {
		return err
	}

	creds, err := e.resolveS3Credentials(ctx, source, secretRef)
	if err != nil {
		return err
	}

	httpClient, objectURL, err := e.s3DownloadClient(source, creds)
	if err != nil {
		return err
	}
	// Each s3 download builds its own transport; release its idle
	// connections when the transfer ends rather than holding them forever.
	defer httpClient.CloseIdleConnections()

	e.logger.Infow("downloading model from S3", "bucket", bucket, "destination", filePath)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, objectURL, nil)
	if err != nil {
		return err
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("s3 GET %s: %s", objectURL, resp.Status)
	}

	// S3 does not resume: it writes the plain ".partial" path and starts from
	// zero every attempt (sigv4 range signing is unverified). This is the same
	// behaviour it had before resume existed (#1765).
	return e.copyToFileNoResume(filePath, resp.Body, resp.ContentLength, expectedSHA256)
}

// hfNormalize is the source resolver the download path applies before the
// request is built: hf:// sources become their huggingface.co HTTPS resolve
// URLs, everything else passes through. A variable so tests can pin the
// resolved host to a reachable server.
var hfNormalize = hfsource.NormalizeHFSource

// downloadFile fetches url into filePath, resuming from a validator-keyed
// partial left by an interrupted attempt. token, when non-empty, is sent as a
// bearer credential on the FIRST hop only.
//
// Resume works by asking upstream for a validator (a HEAD reading ETag plus
// Content-Length), deriving the partial name from it, and, when a matching
// partial survives, sending "Range: bytes=N-" for the remainder. Like curl -C -,
// the Range request sends no If-Range, so the content key is what makes the
// resume safe: a content change yields a different validator, hence a different
// partial name, so the abandoned bytes are never appended onto. An origin that
// ignores the Range and answers 200 is handled by discarding the partial and
// rewriting from zero.
//
// Every transfer, the from-zero one included, writes the probed validator's
// partial, so an interruption at any offset leaves progress the next attempt
// resumes. Only the probe-failure path (downloadFull with an empty validator)
// has no key to write under and uses the fixed empty-validator name.
//
// The redirect handling is deliberate and stricter than net/http's default.
// Go strips Authorization only when a redirect leaves the registrable domain
// (shouldCopyHeaderOnRedirect uses isDomainOrSubdomain), so it keeps the header
// for a subdomain, and keeps it for a different port on the same host. Hugging
// Face answers a weights request with a redirect to its CDN, and whether that
// lands on another domain or a subdomain is not ours to depend on: a token
// scoped to huggingface.co has no business reaching a content host either way,
// which is also why huggingface_hub does not send it there. hfRedirectStripper
// therefore drops the header on ANY change of host.
//
// expectedSHA256, when non-empty, is Model.spec.sha256: every publish point
// below (the already-complete-partial shortcut and both branches that reach
// copyToFileResume) verifies it against the complete, resume-assembled bytes
// before the rename that makes them visible at filePath, so a download
// interrupted and resumed across several attempts is still checked exactly
// once, on the final file, never on an in-flight partial.
func (e *MetalExecutor) downloadFile(ctx context.Context, url, filePath, token, expectedSHA256 string) error {
	url = hfNormalize(url)

	httpClient := e.downloadClient()
	defer httpClient.CloseIdleConnections()
	if token != "" {
		httpClient = hfRedirectStripper(httpClient)
	}

	validator, size, err := probeValidator(ctx, httpClient, url, token)
	if err != nil {
		// A failed probe is not fatal to the download: treat the content as
		// unknown, start from zero, and let the GET below surface any real error.
		e.logger.Debugw("validator probe failed; downloading without resume", "url", url, "error", err)
		return e.downloadFull(ctx, httpClient, url, filePath, token, "", expectedSHA256)
	}

	partPath := validatorPartialPath(filePath, validator)

	// Sweep partials left by a different validator before starting. Content
	// keying already guarantees those stale bytes can never be resumed into (the
	// key differs), but leaving them lets them accumulate across content
	// changes: an unpinned repo whose bytes rotate keeps a fresh key on every
	// change and drops the old partial each time this runs, which bounds the
	// debris. The current key is exempt so an interrupted transfer keeps its own
	// resumable partial.
	sweepStalePartials(filePath, partPath)

	// A probed size over the cap is refused before any GET. Its partial goes
	// too: it can never complete under this cap, and an already-complete one
	// (left under a larger cap) must not be published by the shortcut below.
	if err := e.checkDeclaredSize(filePath, size); err != nil {
		_ = os.Remove(partPath)
		return err
	}

	var resumeFrom int64
	// Lstat so a symlink planted at partPath is never resumed into or
	// published by rename; the fresh-download create then refuses it.
	if fi, statErr := os.Lstat(partPath); statErr == nil && fi.Mode().IsRegular() {
		// The partial is keyed on the validator, so its very name proves it
		// belongs to the current content: a change in length or ETag yields a
		// different key and this stat would miss it.
		switch {
		case size > 0 && fi.Size() < size:
			resumeFrom = fi.Size()
		case size > 0 && fi.Size() == size:
			// Already complete: a ranged request would 416 and the full-body
			// path would rewrite identical bytes anyway, so publish the partial
			// as-is. Renaming the content-keyed partial onto the final path also
			// clears the key, so a later content change re-downloads cleanly
			// instead of splicing onto these bytes. This partial was itself
			// assembled by a previous attempt and never verified, so it still
			// gets the same digest check every other publish point does.
			return e.verifyAndPublish(partPath, filePath, expectedSHA256)
		default:
			_ = os.Remove(partPath)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if resumeFrom > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeFrom))
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	// A 206 response is verified against the full object size (probeFullSize), so
	// the total after the append is expected; a 200 is verified against the
	// response's own Content-Length.
	switch resp.StatusCode {
	case http.StatusOK:
		// A 200 in response to a Range request means the server ignored the
		// range and is sending the whole object; the partial must not be
		// appended to (that would splice). resumeFrom is 0 here, so os.Create
		// truncates the probed validator's partial and the transfer starts from
		// zero, keeping that partial resumable if this attempt is interrupted.
		return e.copyToFileResume(partPath, filePath, resp.Body, resp.ContentLength, 0, expectedSHA256)
	case http.StatusPartialContent:
		if resumeFrom == 0 {
			// A 206 with no partial to append to cannot be trusted; restart.
			return e.downloadFull(ctx, httpClient, url, filePath, token, validator, expectedSHA256)
		}
		// ContentLength is the remaining bytes; total on disk is resumeFrom +
		// written, which must equal the full size the probe saw.
		expected := resumeFrom + resp.ContentLength
		if full := probeFullSize(validator, resp); full > 0 && expected != full {
			_ = os.Remove(partPath)
			return e.downloadFull(ctx, httpClient, url, filePath, token, validator, expectedSHA256)
		}
		return e.copyToFileResume(partPath, filePath, resp.Body, expected, resumeFrom, expectedSHA256)
	default:
		return fmt.Errorf("bad status: %s", resp.Status)
	}
}

// downloadFull performs a non-resuming GET of url and publishes the body at
// filePath via the partial keyed on partValidator. It is the from-zero path
// taken when there is nothing to resume or a resume was invalidated; the caller
// passes the probed validator so an interrupted restart stays resumable, or the
// empty validator when the probe failed and no key is known.
func (e *MetalExecutor) downloadFull(
	ctx context.Context,
	httpClient *http.Client,
	url, filePath, token, partValidator, expectedSHA256 string,
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bad status: %s", resp.Status)
	}
	partPath := validatorPartialPath(filePath, partValidator)
	return e.copyToFileResume(partPath, filePath, resp.Body, resp.ContentLength, 0, expectedSHA256)
}

// probeValidator HEADs url on the given client and returns the raw validator
// ("CL<len>ET<etag>") plus the parsed size, mirroring the init-container probes so
// the same bytes produce the same partial key in-cluster and on the metal path.
func probeValidator(
	ctx context.Context,
	httpClient *http.Client,
	url, token string,
) (validator string, size int64, err error) {
	probe, err := modelfetch.ProbeValidator(ctx, httpClient, url, token)
	if err != nil {
		return "", 0, err
	}
	return probe.Validator, probe.Size, nil
}

// probeFullSize returns the total size the ranged response implies, used to
// verify the appended bytes complete the object. It prefers the size the probe
// already read (the validator) and falls back to the instance-length in the
// response's Content-Range header, returning 0 when neither is known (nothing to
// check against).
func probeFullSize(validator string, resp *http.Response) int64 {
	return modelfetch.ProbeFullSize(validator, resp)
}

// validatorPartialPath names the partial that holds resume progress for a
// download, or the scratch file a from-zero transfer writes. The name embeds the
// first 12 hex of sha256(validator) so the bytes a transfer holds are always the
// bytes the current validator implies. A caller that has a validator always
// passes it, from-zero transfers included, so the partial a fresh attempt leaves
// behind is the one a later attempt looks for; only the probe-failure path, which
// has no validator, collapses to the fixed empty-validator name.
func validatorPartialPath(filePath, validator string) string {
	name := "." + filepath.Base(filePath) + "." + modelfetch.ValidatorKey(validator) + ".partial"
	return filepath.Join(filepath.Dir(filePath), name)
}

// sweepStalePartials deletes every content-keyed partial for filePath in its
// directory except keep. A partial whose key does not match the current
// validator belongs to different content and cannot be resumed, so removing it
// here keeps such partials from accumulating across content changes; the resume
// key itself is always kept so an interrupted transfer retains its progress.
func sweepStalePartials(filePath, keep string) {
	dir := filepath.Dir(filePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := "." + filepath.Base(filePath) + "."
	for _, ent := range entries {
		name := ent.Name()
		if !ent.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".partial") {
			continue
		}
		if filepath.Join(dir, name) == keep {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// downloadHostsFlag is the operator-facing setting the SSRF guard's refusal
// message names, so a blocked LAN mirror points straight at the fix.
const downloadHostsFlag = "--allowed-download-hosts"

// downloadClient returns the SSRF-guarded client every model download dials
// through (GHSA-jw3m-8q7m-f35r): loopback, link-local, private and CGNAT
// addresses are refused unless allowlisted by --allowed-download-hosts. The
// guard runs at dial time on the resolved addresses, so a redirect from an
// allowlisted host to a blocked address is refused too. No overall timeout,
// matching the http.DefaultClient it replaces: a multi-GB model transfer is
// bounded by the caller's context, not a wall clock.
func (e *MetalExecutor) downloadClient() *http.Client {
	return safehttp.NewClient(e.downloadAllow, 0, downloadHostsFlag, safehttp.WithResolver(e.lookupNetIP))
}

// hfRedirectStripper returns a copy of base that removes the Authorization
// header whenever a redirect changes the host, comparing host and port rather
// than registrable domain. base's own redirect policy (the SSRF-guarded
// client's hop cap) runs first, and base's transport is shared, so every hop
// still dials through the guard.
func hfRedirectStripper(base *http.Client) *http.Client {
	return modelfetch.HFRedirectStripper(base)
}

// copyToFileNoResume streams r into filePath atomically through the plain
// ".partial" sibling: it writes to filePath+".partial" first and renames into
// place only on success, so an interrupted transfer never leaves a truncated
// model that the stat check in ensureModel would treat as cached. When
// contentLength > 0 it verifies the byte count matches, so a mid-stream
// connection drop does not leave a truncated model. This is the non-resuming
// path (S3): it always starts from zero and shares copyToFileResume's size,
// digest and download-cap checks.
func (e *MetalExecutor) copyToFileNoResume(
	filePath string, r io.Reader, contentLength int64, expectedSHA256 string,
) error {
	return e.copyToFileResume(filePath+".partial", filePath, r, contentLength, 0, expectedSHA256)
}

// copyToFileResume streams r into partPath (opened for append at resumeFrom, or
// created/truncated at 0), then verifies and renames it onto filePath on
// success. It reports an error, without publishing, if the total size does not
// match contentLength (when known) so a truncated transfer is never mistaken
// for a complete one.
//
// The partial is deliberately kept on a mid-stream failure and only removed on a
// size mismatch or a rename failure: a resumable error leaves the partial in
// place so a later attempt resumes, while a size mismatch means the partial is
// untrustworthy.
//
// The download cap (maxDownloadBytes) is enforced here, the one copy every
// download path goes through: a contentLength over the cap is refused before
// partPath is opened, and the copy reads at most one byte past the cap,
// counting the resumeFrom bytes already on disk, so a body that omits or
// outruns its Content-Length is stopped there. Either way the partial is
// removed, since it can never complete under the cap.
func (e *MetalExecutor) copyToFileResume(
	partPath, filePath string,
	r io.Reader,
	contentLength, resumeFrom int64,
	expectedSHA256 string,
) error {
	if err := e.checkDeclaredSize(filePath, contentLength); err != nil {
		_ = os.Remove(partPath)
		return err
	}
	// Refused before partPath is opened, and a partial already there is kept:
	// it resumes once space is freed (#2409). A body of unknown length is
	// not checked here; a disk it fills is caught by the copy below.
	if contentLength > 0 {
		if err := e.checkFreeSpace(filePath, contentLength-resumeFrom); err != nil {
			return err
		}
	}
	var out *os.File
	var err error
	// Both branches refuse to follow a symlink planted at partPath inside the
	// model store, and a fresh partial is created 0600 like a resumed one.
	if resumeFrom > 0 {
		out, err = appendNoFollow(partPath)
	} else {
		out, err = createNoFollow(partPath)
	}
	if err != nil {
		return noSpace(filePath, err)
	}
	written, cerr := io.Copy(out, e.capReader(r, resumeFrom))
	if e.overCap(resumeFrom + written) {
		_ = out.Close()
		_ = os.Remove(partPath)
		return &ModelDownloadTooLargeError{Path: filePath, Limit: e.maxDownloadBytes}
	}
	if cerr != nil {
		_ = out.Close()
		return noSpace(filePath, cerr)
	}
	if err := out.Close(); err != nil {
		return noSpace(filePath, err)
	}

	total := resumeFrom + written
	if contentLength > 0 && total != contentLength {
		_ = os.Remove(partPath)
		return fmt.Errorf("download truncated: expected %d bytes, got %d", contentLength, total)
	}

	return e.verifyAndPublish(partPath, filePath, expectedSHA256)
}

// checkDeclaredSize refuses a download whose size the source announced up
// front (the HEAD probe, a response's Content-Length, or an S3 object's
// size) when it already exceeds the cap. An unknown size (<= 0) passes: the
// copy itself enforces the cap.
func (e *MetalExecutor) checkDeclaredSize(filePath string, size int64) error {
	if e.overCap(size) {
		return &ModelDownloadTooLargeError{Path: filePath, Limit: e.maxDownloadBytes, Size: size}
	}
	return nil
}

// overCap reports whether total bytes exceed the download cap.
func (e *MetalExecutor) overCap(total int64) bool {
	return e.maxDownloadBytes > 0 && total > e.maxDownloadBytes
}

// capReader limits r to one byte past what the cap leaves after the
// resumeFrom bytes already on disk. Reading that one extra byte is how the
// copy tells a body that ends exactly at the cap from one that runs past it.
// A partial already past the cap leaves no room at all, so the copy reads
// nothing and overCap refuses it.
func (e *MetalExecutor) capReader(r io.Reader, resumeFrom int64) io.Reader {
	if e.maxDownloadBytes <= 0 {
		return r
	}
	remaining := e.maxDownloadBytes - resumeFrom
	if remaining == math.MaxInt64 {
		return r // remaining+1 would overflow; no body can be that long anyway
	}
	return io.LimitReader(r, remaining+1)
}

// ModelDownloadTooLargeError reports that a model download exceeded the
// agent's --max-download-size cap. Size is the size the source declared when
// that alone was over the cap (nothing was written), or 0 when the body ran
// past the cap during the copy (the partial was removed). It is a distinct
// type so handleStartProcessError can refuse the start with
// EventReasonModelDownloadTooLarge and memoize it like a digest mismatch:
// re-downloading up to the cap on every reconcile is the storm that memo
// exists to stop.
type ModelDownloadTooLargeError struct {
	Path  string
	Limit int64
	Size  int64
}

func (e *ModelDownloadTooLargeError) Error() string {
	limit := fmt.Sprintf("%d bytes (%s)", e.Limit, formatMemory(uint64(e.Limit))) //nolint:gosec // G115: Limit is positive
	what := fmt.Sprintf("the download ran past the agent's --max-download-size cap of %s and was stopped; "+
		"the partial file was removed", limit)
	if e.Size > 0 {
		what = fmt.Sprintf("the source declares %d bytes (%s), over the agent's --max-download-size cap of %s; "+
			"nothing was written", e.Size, formatMemory(uint64(e.Size)), limit) //nolint:gosec // G115: Size > 0
	}
	return fmt.Sprintf("refusing model download for %s: %s. If the model really is this large, raise "+
		"--max-download-size (0 disables the cap) and restart the agent", e.Path, what)
}

// ModelDownloadNoSpaceError reports that the model store's filesystem has no
// room for a download: before it starts, the bytes still to fetch plus the
// --download-free-space-headroom exceed the free space; or the filesystem
// ran out during the copy (DuringCopy). Any partial file is kept, so the
// download resumes once space is freed. It is a distinct type so
// handleStartProcessError refuses the start with
// EventReasonModelDownloadNoSpace, which the refusal re-check retries, instead
// of a start failure retried on the restart backoff (#2409).
type ModelDownloadNoSpaceError struct {
	Path       string
	Need       int64
	Headroom   int64
	Free       uint64
	DuringCopy bool
	// Err is the filesystem's error when the disk filled during the copy, so
	// errors.Is(err, syscall.ENOSPC) still holds for the returned error.
	Err error
}

// Unwrap returns the filesystem's error, if any.
func (e *ModelDownloadNoSpaceError) Unwrap() error { return e.Err }

func (e *ModelDownloadNoSpaceError) Error() string {
	if e.DuringCopy {
		return fmt.Sprintf("model download for %s ran out of disk space on the model store; the partial file is "+
			"kept and the download resumes once space is freed", e.Path)
	}
	// Whole GiB: the refusal re-check republishes a changed message, so exact
	// bytes would rewrite the status on every check.
	free := fmt.Sprintf("about %d GiB", e.Free>>30)
	if e.Free < 1<<30 {
		free = "less than 1 GiB"
	}
	return fmt.Sprintf("refusing model download for %s: it needs %s free on the model store (%s still to "+
		"download plus the agent's %s --download-free-space-headroom) and the filesystem has %s free; "+
		"free space there, or lower --download-free-space-headroom", e.Path,
		formatMemory(uint64(e.Need+e.Headroom)), formatMemory(uint64(e.Need)), //nolint:gosec // G115: both non-negative
		formatMemory(uint64(e.Headroom)), free) //nolint:gosec // G115: non-negative
}

// checkFreeSpace refuses a download of need more bytes into filePath when the
// filesystem would be left with less than freeSpaceHeadroom free. A free
// space it cannot read lets the download proceed: the copy still maps a full
// disk to the same error.
func (e *MetalExecutor) checkFreeSpace(filePath string, need int64) error {
	if need <= 0 {
		return nil
	}
	freeBytes := e.freeBytes
	if freeBytes == nil {
		freeBytes = filesystemFreeBytes
	}
	free, err := freeBytes(filepath.Dir(filePath))
	if err != nil {
		e.logger.Debugw("could not read the model store's free space; downloading without the preflight",
			"path", filePath, "error", err)
		return nil
	}
	if free >= uint64(need)+uint64(e.freeSpaceHeadroom) { //nolint:gosec // G115: both non-negative
		return nil
	}
	return &ModelDownloadNoSpaceError{Path: filePath, Need: need, Headroom: e.freeSpaceHeadroom, Free: free}
}

// noSpace returns err as a ModelDownloadNoSpaceError for filePath when it is
// the filesystem running out of space, and err unchanged otherwise.
func noSpace(filePath string, err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return &ModelDownloadNoSpaceError{Path: filePath, DuringCopy: true, Err: err}
	}
	return err
}

// ModelDigestMismatchError reports that a downloaded model's SHA256 does not
// match Model.spec.sha256. It is a distinct type (rather than a plain
// fmt.Errorf) so reconcileProcess (pkg/agent/agent.go) can route it into
// refuseStart with EventReasonModelDigestMismatch via errors.As, the same way
// it already routes *EndpointNameConflictError into refuseStart: every other
// download failure keeps the plain-wrapped-error, log-only behavior.
type ModelDigestMismatchError struct {
	Path     string
	Expected string
	Computed string
}

func (e *ModelDigestMismatchError) Error() string {
	return fmt.Sprintf("SHA256 mismatch for downloaded model %s: expected %s, got %s", e.Path, e.Expected, e.Computed)
}

// verifyAndPublish is the single point every download path renames its
// assembled bytes through. When expectedSHA256 is set it hashes assembledPath
// (which, by construction, always holds the complete, resume-assembled
// content, never an in-flight partial) and refuses to publish a mismatch,
// deleting both assembledPath and any stale file already at destPath and
// naming both digests in the error, mirroring the controller's verifySHA256
// (internal/controller/model_controller.go). A verified file is renamed onto
// destPath and stamped at destPath+".sha256" (a digest+size+mtime triple, mode
// 0600, the format the init container also writes) so a later cache hit can
// skip re-hashing while the stamp still describes the file. An empty
// expectedSHA256 (no Model.spec.sha256) reduces to the historical rename-only
// publish.
//
// Every path that does not end in a fresh stamp (an unverified publish, a
// mismatch) removes any existing stamp first. verifyCachedDigest trusts a
// matching stamp without re-hashing, so a stamp left over from an earlier
// verified file would otherwise vouch for different bytes: for example a
// file stamped X, then re-downloaded unverified after spec.sha256 was
// cleared, would pass as X once spec.sha256 is set back.
func (e *MetalExecutor) verifyAndPublish(assembledPath, destPath, expectedSHA256 string) error {
	if expectedSHA256 == "" {
		_ = os.Remove(sha256StampPath(destPath))
		if err := os.Rename(assembledPath, destPath); err != nil {
			_ = os.Remove(assembledPath)
			return fmt.Errorf("failed to rename downloaded model: %w", err)
		}
		return nil
	}

	computed, err := hashFile(assembledPath)
	if err != nil {
		_ = os.Remove(assembledPath)
		return fmt.Errorf("failed to compute SHA256 of downloaded model: %w", err)
	}
	if !strings.EqualFold(computed, expectedSHA256) {
		_ = os.Remove(assembledPath)
		_ = os.Remove(destPath)
		_ = os.Remove(sha256StampPath(destPath))
		return &ModelDigestMismatchError{Path: destPath, Expected: expectedSHA256, Computed: computed}
	}

	if err := os.Rename(assembledPath, destPath); err != nil {
		_ = os.Remove(assembledPath)
		return fmt.Errorf("failed to rename downloaded model: %w", err)
	}
	if err := writeSHA256Stamp(destPath, computed); err != nil {
		e.logger.Warnw("failed to write SHA256 stamp", "path", destPath, "error", err)
	}
	return nil
}

// hashFile computes the SHA256 hex digest of the file at path. It is a
// package-level variable rather than a plain function so tests can substitute
// a call-counting wrapper, proving for example that a cache hit whose stamp
// already matches Model.spec.sha256 never re-hashes the file.
var hashFile = modelfetch.HashFile

// sha256StampPath names the sidecar file a verified download's digest is
// stamped into: <file>.sha256. The name and the digest+size+mtime format are
// shared with the controller's model-downloader init container (#1980); a
// legacy bare-digest stamp is a miss, not a hit.
func sha256StampPath(filePath string) string {
	return modelfetch.StampPath(filePath)
}

// sha256StampValue renders the sidecar's contents: the lowercase digest, the
// file size and its mtime in Unix seconds, space separated. It is the same
// triple the init container's llmkube_stamp_sha256 writes, so either writer's
// stamp is legible to either reader (#1980). A bare-digest stamp from an older
// release does not compare equal, so it is a miss that hashes once and is
// rewritten rather than a trust decision.
func sha256StampValue(digest string, fi os.FileInfo) string {
	return modelfetch.StampValue(digest, fi)
}

// writeSHA256Stamp records filePath's verified SHA256 as a
// digest+size+mtime triple, so a later ensureModel cache hit can skip
// re-hashing only while the stamp still describes the file on disk. Mode 0600:
// it is written only after a successful verification and never needs to be
// group- or world-readable. A symlink planted at the stamp path is refused
// rather than replaced, as the store's other writes are (#1980).
func writeSHA256Stamp(filePath, digest string) error {
	stampPath := sha256StampPath(filePath)
	if fi, err := os.Lstat(stampPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write SHA256 stamp %s: it is a symlink", stampPath)
	}
	return modelfetch.WriteStamp(filePath, digest, 0o600)
}

// readSHA256Stamp reads and trims filePath's stamp, returning "" (never an
// error) when it is missing or unreadable: an absent stamp just means the
// caller must hash the file itself.
func readSHA256Stamp(filePath string) string {
	return modelfetch.ReadStamp(filePath)
}

// waitForHealthy polls /health until it returns 200, the timeout fires, or
// the child exits (see waitForChildHealthy).
func (e *MetalExecutor) waitForHealthy(port int, timeout time.Duration, exited <-chan struct{}) error {
	return waitForChildHealthy(port, timeout, exited)
}

// engineBindHost is the address an inference engine the metal-agent spawns
// binds to by default. Binding to 0.0.0.0 would expose the engine's
// unauthenticated OpenAI-compatible API to the LAN; the agent's own reverse
// proxy is the only intended ingress. ExecutorConfig.BindHost overrides this.
const engineBindHost = "127.0.0.1"

// resolveBindHost returns the effective bind address for an inference
// engine: the configured override if set, otherwise engineBindHost.
func resolveBindHost(configured string) string {
	if configured != "" {
		return configured
	}
	return engineBindHost
}

// bindHost returns the address an inference engine should bind to, per
// config.BindHost (or engineBindHost by default).
func bindHost(config ExecutorConfig) string {
	return resolveBindHost(config.BindHost)
}

// hasMatchingExtraArg reports whether extraArgs already carries argName in
// either the "--name" or "--name=value" form. Mirrors the controller helper so
// the agent path does not duplicate flags the user set explicitly.
func hasMatchingExtraArg(extraArgs []string, argName string) bool {
	arg := fmt.Sprintf("--%s", argName)
	inlineArg := fmt.Sprintf("--%s=", argName)
	for _, v := range extraArgs {
		if v == arg || strings.HasPrefix(v, inlineArg) {
			return true
		}
	}
	return false
}

// hasLoadModeExtraArg reports whether the user already chose how the model is
// loaded, in either the pre-0.5.0 spelling (--mlock) or the current one
// (--load-mode / -lm). Either one means the operator adds no load flag of its
// own, so the two never collide on the command line.
func hasLoadModeExtraArg(extraArgs []string) bool {
	if hasMatchingExtraArg(extraArgs, "mlock") || hasMatchingExtraArg(extraArgs, "load-mode") {
		return true
	}
	for _, v := range extraArgs {
		if v == "-lm" || strings.HasPrefix(v, "-lm=") {
			return true
		}
	}
	return false
}

// appendLlamaCppLoraArgs mirrors the controller's llama.cpp LoRA flag builder
// so the metal-agent emits the same --lora/--lora-scaled flags for the same
// InferenceService spec.
func appendLlamaCppLoraArgs(
	args []string,
	adapters []inferencev1alpha1.LlamaCppLoRAAdapter,
	extraArgs []string,
) []string {
	if len(adapters) == 0 {
		return args
	}
	if hasMatchingExtraArg(extraArgs, "lora") || hasMatchingExtraArg(extraArgs, "lora-scaled") {
		return args
	}
	for _, adapter := range adapters {
		if adapter.Scale == nil {
			args = append(args, "--lora", adapter.Path)
			continue
		}
		scale := strconv.FormatFloat(*adapter.Scale, 'f', -1, 64)
		args = append(args, "--lora-scaled", fmt.Sprintf("%s:%s", adapter.Path, scale))
	}
	return args
}

// appendModeArgs wires the llama.cpp flags for embedding and rerank serving,
// mirroring the controller's runtime_llamacpp arg builder. A reranker needs
// both --reranking and --embedding; flags already in extraArgs win and are not
// duplicated. Chat (or empty) adds nothing.
//
// For embedding and rerank modes, --cache-ram 0 is appended because llama.cpp
// fills its host prompt cache up to --cache-ram (default 8 GiB) and never
// releases it, while the cache read path is gated to completion tasks.
// (#1406)
//
// Embedding pooling follows the GGUF's pooling_type. defaultPooling is the
// --pooling to add when the GGUF has none (gguf.EmbeddingPoolingDefault), as
// in the controller's builder (#2580). A --pooling in extraArgs still wins.
func appendModeArgs(args []string, mode string, extraArgs []string, defaultPooling string) []string {
	switch mode {
	case inferencev1alpha1.ServingModeRerank:
		if !hasMatchingExtraArg(extraArgs, "reranking") {
			args = append(args, "--reranking")
		}
		if !hasMatchingExtraArg(extraArgs, "embedding") {
			args = append(args, "--embedding")
		}
		if !hasMatchingExtraArg(extraArgs, "pooling") {
			args = append(args, "--pooling", "rank")
		}
		if !hasMatchingExtraArg(extraArgs, "cache-ram") {
			args = append(args, "--cache-ram", "0")
		}
	case inferencev1alpha1.ServingModeEmbedding:
		if !hasMatchingExtraArg(extraArgs, "embedding") {
			args = append(args, "--embedding")
		}
		// Leave pooling to GGUF metadata, matching the other runtime arg
		// builder, unless the GGUF has none.
		if defaultPooling != "" && !hasMatchingExtraArg(extraArgs, "pooling") {
			args = append(args, "--pooling", defaultPooling)
		}
		if !hasMatchingExtraArg(extraArgs, "cache-ram") {
			args = append(args, "--cache-ram", "0")
		}
	}
	return args
}

// buildLlamaServerArgs constructs the command-line argument vector for the
// llama-server child process. It is split out from StartProcess so it can be
// unit tested without spawning a real process and so the Apple-Silicon-specific
// optimizations are inspectable in one place.
func buildLlamaServerArgs(modelPath string, port int, config ExecutorConfig) []string {
	gpuLayers := config.GPULayers
	if gpuLayers == 0 {
		gpuLayers = 99
	}

	args := []string{
		"--model", modelPath,
		"--host", bindHost(config),
		"--port", fmt.Sprintf("%d", port),
		"--n-gpu-layers", fmt.Sprintf("%d", gpuLayers),
		"--ctx-size", fmt.Sprintf("%d", config.ContextSize),
	}

	// --alias: report a clean model ID from /v1/models instead of the on-disk
	// path. Mirrors LlamaCppBackend.BuildArgs (see the parity test); skip if the
	// user already set --alias in ExtraArgs.
	if config.ServedModelName != "" && !hasMatchingExtraArg(config.ExtraArgs, "alias") {
		args = append(args, "--alias", config.ServedModelName)
	}

	// Prometheus metrics, unless the user already asked for it in ExtraArgs
	// (#1384). This mirrors the reranking/embedding/pooling guards below and
	// the two controller paths; it was the one operator-owned flag here that
	// was still emitted unconditionally.
	if !hasMatchingExtraArg(config.ExtraArgs, "metrics") {
		args = append(args, "--metrics")
	}

	// RoPE context extension (InferenceService.spec.ropeScaling). ExtraArgs
	// still come last, so a user override there wins over these.
	if config.RopeScalingType != "" {
		args = append(args, "--rope-scaling", config.RopeScalingType)
		if config.RopeScalingFactor != "" {
			args = append(args, "--rope-scale", config.RopeScalingFactor)
		}
		if config.RopeScalingOrigCtx > 0 {
			args = append(args, "--yarn-orig-ctx", fmt.Sprintf("%d", config.RopeScalingOrigCtx))
		}
	}

	if config.ParallelSlots > 1 {
		args = append(args, "--parallel", fmt.Sprintf("%d", config.ParallelSlots))
	}

	if config.FlashAttention {
		args = append(args, "--flash-attn", "on")
	}

	if config.Mlock && !hasLoadModeExtraArg(config.ExtraArgs) {
		if config.LoadModeSupported {
			// mmap+mlock is the exact equivalent of the removed --mlock.
			args = append(args, "--load-mode", "mmap+mlock")
		} else {
			args = append(args, "--mlock")
		}
	}

	if config.CacheTypeK != "" {
		args = append(args, "--cache-type-k", config.CacheTypeK)
	}
	if config.CacheTypeV != "" {
		args = append(args, "--cache-type-v", config.CacheTypeV)
	}

	if config.MoeCPUOffload {
		args = append(args, "--cpu-moe")
	}
	if config.MoeCPULayers > 0 {
		args = append(args, "--n-cpu-moe", fmt.Sprintf("%d", config.MoeCPULayers))
	}
	if config.NoKvOffload {
		args = append(args, "--no-kv-offload")
	}
	for _, override := range config.TensorOverrides {
		args = append(args, "--override-tensor", override)
	}
	for _, override := range config.MetadataOverrides {
		args = append(args, "--override-kv", override)
	}

	threads := config.Threads
	if threads == 0 {
		threads = detectPerfCoreCount()
	}
	if threads > 0 {
		args = append(args, "--threads", fmt.Sprintf("%d", threads))
	}

	batchSize := config.BatchSize
	if batchSize == 0 {
		batchSize = 2048
	}
	args = append(args, "--batch-size", fmt.Sprintf("%d", batchSize))

	if config.UBatchSize > 0 {
		args = append(args, "--ubatch-size", fmt.Sprintf("%d", config.UBatchSize))
	}

	if config.NoWarmup {
		args = append(args, "--no-warmup")
	}

	if config.ReasoningBudget > 0 {
		args = append(args, "--reasoning-budget", fmt.Sprintf("%d", config.ReasoningBudget))
		if config.ReasoningBudgetMessage != "" {
			args = append(args, "--reasoning-budget-message", config.ReasoningBudgetMessage)
		}
	}

	if config.Jinja {
		args = append(args, "--jinja")
	}

	args = appendModeArgs(args, config.Mode, config.ExtraArgs,
		gguf.EmbeddingPoolingDefault(config.ModelPoolingType, config.ModelArchitecture, config.MetadataOverrides))
	args = appendLlamaCppLoraArgs(args, config.LoraAdapters, config.ExtraArgs)

	// ExtraArgs comes last so user-provided overrides actually override.
	if len(config.ExtraArgs) > 0 {
		args = append(args, config.ExtraArgs...)
	}

	return args
}

// allocatePort asks the kernel for an unused TCP port by binding to
// "127.0.0.1:0" and immediately closing the listener. The returned port
// is guaranteed free at the moment of the call; there is a small TOCTOU
// window before llama-server binds on the same port. For the Metal
// executor that window is microseconds since we exec the child process
// synchronously, so a collision is vanishingly unlikely in practice.
func (e *MetalExecutor) allocatePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
