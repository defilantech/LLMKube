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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/platform"
	"github.com/defilantech/llmkube/pkg/agent"
	"github.com/defilantech/llmkube/pkg/agent/policy"
	"github.com/defilantech/llmkube/pkg/datadir"
	"github.com/defilantech/llmkube/pkg/metaljoin"
	"github.com/defilantech/llmkube/pkg/metalnode"
)

var (
	// Version information (set during build)
	Version   = "dev"
	GitCommit = "unknown"
	BuildDate = "unknown"
)

type AgentConfig struct {
	Namespace                 string
	ModelStorePath            string
	LlamaServerBin            string
	LlamaServerPort           int
	Runtime                   string
	OMLXBin                   string
	OMLXPort                  int
	OllamaPort                int
	HailoManifestsDir         string
	HailoLibraryURL           string
	VLLMSwiftBin              string
	MLXServerBin              string
	MLXServerPort             int
	TensorFoldBin             string
	Port                      int
	ClientPort                int
	LogLevel                  string
	HostIP                    string
	MemoryFraction            float64
	MemoryCheckMode           string
	WatchdogInterval          time.Duration
	MemoryPressureWarning     float64
	MemoryPressureCritical    float64
	EvictionEnabled           bool
	MaxWatchFailures          int
	HealthFailureThreshold    int
	InferenceServiceAllowlist string
	LlamaServerStartupTimeout time.Duration
	OMLXStartupTimeout        time.Duration
	VLLMSwiftStartupTimeout   time.Duration
	MLXServerStartupTimeout   time.Duration
	TensorFoldStartupTimeout  time.Duration
	ApplePowerEnabled         bool
	ApplePowerInterval        time.Duration
	PowermetricsBin           string
	AllowedModelRoots         string
	AllowedDownloadHosts      string
	MaxDownloadSize           string
	DownloadFreeSpaceHeadroom string
	ModelStoreCleanup         string
	ModelStoreCleanupGrace    time.Duration
	KeepAwake                 string
	AllowUnsafeExtraArgs      bool
	EngineEnvPassthrough      string
	IngressPort               int
	StateDir                  string
	LegacyDirectEndpoints     bool
	MetalNode                 string
	MetalNodeLease            string
	RenewServiceAccountToken  bool

	// AllowModelMemoryBudgetOverride: see agent.MetalAgentConfig.
	AllowModelMemoryBudgetOverride bool
	// AllowUnlabeledSourceSecrets is the deprecated upgrade escape hatch:
	// see agent.MetalAgentConfig.AllowUnlabeledSourceSecrets.
	AllowUnlabeledSourceSecrets bool
}

// splitCSV parses a comma-separated string into a trimmed []string,
// dropping empties. Returns nil for an empty input so callers can
// `if len(...) > 0` cleanly.
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseEngineEnvPassthrough parses --engine-env-passthrough: comma-separated
// exact environment variable names. An invalid name is an error, so a typo or
// a NAME=value entry fails startup instead of silently passing nothing.
func parseEngineEnvPassthrough(s string) ([]string, error) {
	names := splitCSV(s)
	if err := agent.ValidateEngineEnvPassthrough(names); err != nil {
		return nil, fmt.Errorf("--engine-env-passthrough: %w", err)
	}
	return names, nil
}

// validateMetalNodeFlags checks --metal-node and --metal-node-lease: both are
// object names (DNS-1123 subdomains), and a Lease override means nothing
// without the MetalNode it reports for.
func validateMetalNodeFlags(node, lease string) error {
	if node == "" {
		if lease != "" {
			return fmt.Errorf("--metal-node-lease requires --metal-node")
		}
		return nil
	}
	if errs := validation.IsDNS1123Subdomain(node); len(errs) > 0 {
		return fmt.Errorf("--metal-node %q is not a valid object name: %s", node, strings.Join(errs, "; "))
	}
	if lease != "" {
		if errs := validation.IsDNS1123Subdomain(lease); len(errs) > 0 {
			return fmt.Errorf("--metal-node-lease %q is not a valid object name: %s", lease, strings.Join(errs, "; "))
		}
	}
	return nil
}

// validateMetalNodeIngress refuses a --metal-node agent whose relay ingress
// port the MetalNode report cannot carry. The agent checks each report before
// renewing the Lease, so a port below metalnode.MinIngressPort would stop the
// heartbeat at runtime with only a warning, and the MetalNode would say the
// agent never renewed. Legacy mode starts no ingress and reports no port.
func validateMetalNodeIngress(node string, ingressPort int, legacy bool) error {
	if node == "" || legacy {
		return nil
	}
	if ingressPort < metalnode.MinIngressPort || ingressPort > 65535 {
		return fmt.Errorf("--ingress-port %d cannot be reported for --metal-node: it must be %d-65535",
			ingressPort, metalnode.MinIngressPort)
	}
	return nil
}

// tokenFileToRenew is the token file --renew-service-account-token keeps
// current: the kubeconfig's tokenFile, which client-go re-reads, so a renewed
// token reaches every client without a restart. A kubeconfig with an inline
// token, a client certificate or an exec plugin has nothing to renew.
func tokenFileToRenew(enabled bool, cfg *restclient.Config) (string, error) {
	if !enabled {
		return "", nil
	}
	if cfg.BearerTokenFile == "" {
		return "", errors.New("--renew-service-account-token needs a kubeconfig whose user sets tokenFile")
	}
	return cfg.BearerTokenFile, nil
}

// loadKubeconfig defers to controller-runtime's standard discovery chain:
// the auto-registered --kubeconfig flag, then $KUBECONFIG, then in-cluster,
// then ~/.kube/config. A non-empty contextName selects that context instead
// of the kubeconfig's current one, so the agent stays on its cluster when the
// operator switches kubectl contexts.
func loadKubeconfig(contextName string) (*restclient.Config, error) {
	cfg, err := config.GetConfigWithContext(contextName)
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	return cfg, nil
}

// newKubeClient builds the agent's uncached client on an HTTP client it keeps,
// and returns a func that closes that HTTP client's idle connections. The
// agent calls it while the API counts as unreachable, so a retry dials a new
// connection instead of reusing one that went bad: the part of the old exit
// for a supervisor restart (#276) worth keeping, done in-process (#2079).
// client-go shares one cached transport per TLS config unless the config sets
// a proxy, so this normally covers the events clientset built from the same
// config too.
func newKubeClient(cfg *restclient.Config, s *runtime.Scheme) (client.Client, func(), error) {
	httpClient, err := restclient.HTTPClientFor(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("build the Kubernetes HTTP client: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: s, HTTPClient: httpClient})
	if err != nil {
		return nil, nil, err
	}
	return c, func() { utilnet.CloseIdleConnectionsFor(httpClient.Transport) }, nil
}

func parseLogLevel(level string) zapcore.Level {
	switch strings.ToLower(level) {
	case "debug":
		return zapcore.DebugLevel
	case "warn", "warning":
		return zapcore.WarnLevel
	case "error":
		return zapcore.ErrorLevel
	default:
		return zapcore.InfoLevel
	}
}

func newLogger(level string) (*zap.Logger, error) {
	cfg := zap.NewProductionConfig()
	cfg.Level = zap.NewAtomicLevelAt(parseLogLevel(level))
	return cfg.Build()
}

// defaultLlamaServerPaths is the list of paths to search for llama-server,
// in order of preference.
var defaultLlamaServerPaths = metaljoin.LlamaServerPaths

// statFunc is the function used to check file existence (overridden in tests).
var statFunc = os.Stat

// resolveLlamaServerBin returns the llama-server binary path. If override is
// non-empty, it is returned as-is. Otherwise the function searches
// defaultLlamaServerPaths and returns the first one that exists.
func resolveLlamaServerBin(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	for _, p := range defaultLlamaServerPaths {
		if _, err := statFunc(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf(
		"llama-server not found in default paths (%v); install with: %s, or pass --llama-server=/path/to/binary",
		defaultLlamaServerPaths, llamaServerInstallHint(hostGOOS))
}

// defaultOMLXPaths is the list of paths to search for the omlx binary.
var defaultOMLXPaths = []string{
	"/opt/homebrew/opt/omlx/bin/omlx",
	"/usr/local/opt/omlx/bin/omlx",
	"/opt/homebrew/bin/omlx",
	"/usr/local/bin/omlx",
}

// defaultVLLMSwiftPaths is the list of paths to search for the vllm-swift binary.
var defaultVLLMSwiftPaths = []string{
	"/opt/homebrew/bin/vllm-swift",
	"/usr/local/bin/vllm-swift",
}

// resolveVLLMSwiftBin returns the vllm-swift binary path. If override is
// non-empty it is returned as-is. Otherwise the function searches
// defaultVLLMSwiftPaths.
func resolveVLLMSwiftBin(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	for _, p := range defaultVLLMSwiftPaths {
		if _, err := statFunc(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf(
		"vllm-swift binary not found in default paths (%v); "+
			"install with: brew tap TheTom/tap && brew install vllm-swift, or pass --vllm-swift-bin=/path/to/binary",
		defaultVLLMSwiftPaths)
}

// defaultMLXServerPaths is the list of paths to search for the mlx-server
// binary. These are the Homebrew prefixes; `brew install
// defilantech/tap/mlx-server` installs the shim into one of them.
var defaultMLXServerPaths = []string{
	"/opt/homebrew/bin/mlx-server",
	"/usr/local/bin/mlx-server",
}

// resolveMLXServerBin returns the mlx-server binary path. If override is
// non-empty it is returned as-is. Otherwise the function searches
// defaultMLXServerPaths.
func resolveMLXServerBin(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	for _, p := range defaultMLXServerPaths {
		if _, err := statFunc(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf(
		"mlx-server binary not found in default paths (%v); "+
			"install with: brew install defilantech/tap/mlx-server, "+
			"or pass --mlx-server-bin=/path/to/mlx-server",
		defaultMLXServerPaths)
}

// defaultTensorFoldPaths is the list of paths to search for the tensorfold
// binary. TensorFold is a Python CLI; `uv tool install` (the documented,
// pinned install) puts its shim in ~/.local/bin. A leading "~/" is expanded
// against the agent user's home directory.
var defaultTensorFoldPaths = []string{
	"~/.local/bin/tensorfold",
	"/opt/homebrew/bin/tensorfold",
	"/usr/local/bin/tensorfold",
}

// userHomeDir is os.UserHomeDir, overridden in tests.
var userHomeDir = os.UserHomeDir

// resolveModelStorePath returns the absolute model store path: the models
// directory under datadir.Dir when the flag is empty (beside the
// --state-dir default, out of the world-writable /tmp the store used to
// default to), otherwise the flag with a leading "~" or "~/" resolved against
// home exactly as --state-dir does (launchd passes "~" literally). "~user" is
// not expanded. Anything still relative is refused: it would resolve against
// the agent's working directory rather than a directory the operator chose.
func resolveModelStorePath(flagValue string) (string, error) {
	if flagValue == "" {
		home, err := modelStoreHome("--model-store is not set")
		if err != nil {
			return "", err
		}
		return filepath.Join(datadir.Dir(home), "models"), nil
	}
	path := flagValue
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := modelStoreHome(fmt.Sprintf("--model-store %q starts with ~", flagValue))
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("--model-store %q must be an absolute path (or start with ~/)", flagValue)
	}
	return filepath.Clean(path), nil
}

// modelStoreHome returns the agent user's home directory for resolving the
// model store, or an error that starts with why it was needed.
func modelStoreHome(why string) (string, error) {
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("%s but the home directory is unknown: %w", why, err)
	}
	if home == "" {
		return "", fmt.Errorf("%s but the home directory is unknown", why)
	}
	return home, nil
}

// prepareModelStore creates the model store if it is missing (0700, and 0700
// for any parent it has to create), refuses it unless the agent owns it and
// no other user can write it or replace it (agent.ResolveModelStore), and
// returns the resolved, symlink-free path the agent must use from then on.
// An existing store keeps its mode; the check alone decides whether it is
// safe.
func prepareModelStore(path string) (string, error) {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("create model store %s: %w", path, err)
	}
	return agent.ResolveModelStore(path)
}

// configureModelStore resolves --model-store, prepares and checks the store,
// and pins cfg.ModelStorePath to the checked directory. It must run before
// anything else uses the store: the allowed-roots validation, NewMetalAgent
// (which makes the store an allowed root) and the executors all read
// cfg.ModelStorePath, and pinning the resolved path means a symlink in the
// configured path cannot be repointed after the check.
func configureModelStore(cfg *AgentConfig) error {
	path, err := resolveModelStorePath(cfg.ModelStorePath)
	if err != nil {
		return err
	}
	resolved, err := prepareModelStore(path)
	if err != nil {
		return err
	}
	cfg.ModelStorePath = resolved
	return nil
}

// resolveMaxDownloadBytes turns --max-download-size into the byte cap the
// agent enforces on each Model download. Empty means the host's total
// physical memory, read through totalMemory: the agent wires model weights
// into memory and memory admission requires the model to fit, so a single
// file larger than RAM is never one it could serve. "0" disables the cap.
// Anything else is a Kubernetes quantity or a plain byte count (128Gi, 200G,
// 137438953472). An unknown or zero total memory is an error rather than a
// silent fallback to no cap.
func resolveMaxDownloadBytes(flagValue string, totalMemory func() (uint64, error)) (int64, error) {
	if flagValue == "" {
		total, err := totalMemory()
		if err != nil {
			return 0, fmt.Errorf("--max-download-size is not set and its default, "+
				"the host's total memory, is unknown (set it explicitly): %w", err)
		}
		if total == 0 {
			return 0, fmt.Errorf("--max-download-size is not set and its default, " +
				"the host's total memory, reads as 0 (set it explicitly)")
		}
		return int64(min(total, math.MaxInt64)), nil //nolint:gosec // G115: clamped to MaxInt64
	}
	qty, err := resource.ParseQuantity(flagValue)
	if err != nil {
		return 0, fmt.Errorf("--max-download-size %q is not a byte count or a quantity such as 128Gi: %w",
			flagValue, err)
	}
	n, ok := qty.AsInt64()
	if !ok || n < 0 {
		return 0, fmt.Errorf("--max-download-size %q must be a whole, non-negative number of bytes", flagValue)
	}
	return n, nil
}

// resolveDownloadLimits resolves --max-download-size and
// --download-free-space-headroom. Each error names its flag.
func resolveDownloadLimits(cfg *AgentConfig, totalMemory func() (uint64, error)) (maxBytes, headroom int64, err error) {
	if maxBytes, err = resolveMaxDownloadBytes(cfg.MaxDownloadSize, totalMemory); err != nil {
		return 0, 0, err
	}
	if headroom, err = parseByteQuantity("--download-free-space-headroom", cfg.DownloadFreeSpaceHeadroom); err != nil {
		return 0, 0, err
	}
	return maxBytes, headroom, nil
}

// validateModelStoreCleanup checks --model-store-cleanup and
// --model-store-cleanup-grace. A mistyped mode stops the agent rather than
// silently leaving the cleanup off, or on.
func validateModelStoreCleanup(cfg *AgentConfig) error {
	switch cfg.ModelStoreCleanup {
	case agent.ModelStoreCleanupOff, agent.ModelStoreCleanupDryRun, agent.ModelStoreCleanupDelete:
	default:
		return fmt.Errorf("--model-store-cleanup %q must be %s, %s or %s", cfg.ModelStoreCleanup,
			agent.ModelStoreCleanupOff, agent.ModelStoreCleanupDryRun, agent.ModelStoreCleanupDelete)
	}
	if cfg.ModelStoreCleanupGrace < 0 {
		return fmt.Errorf("--model-store-cleanup-grace %s must not be negative", cfg.ModelStoreCleanupGrace)
	}
	return nil
}

// validateFlags runs the checks of flags whose values the agent cannot
// correct: --model-store-cleanup and its grace, and --keep-awake.
func validateFlags(cfg *AgentConfig) error {
	if err := validateModelStoreCleanup(cfg); err != nil {
		return err
	}
	return validateKeepAwake(cfg)
}

// validateKeepAwake checks --keep-awake.
func validateKeepAwake(cfg *AgentConfig) error {
	switch cfg.KeepAwake {
	case metalnode.KeepAwakeServing, metalnode.KeepAwakeAlways, metalnode.KeepAwakeNever:
		return nil
	}
	return fmt.Errorf("--keep-awake %q must be %s, %s or %s", cfg.KeepAwake,
		metalnode.KeepAwakeServing, metalnode.KeepAwakeAlways, metalnode.KeepAwakeNever)
}

// parseByteQuantity parses a flag holding a byte count or a Kubernetes quantity
// (10Gi, 500M, 1073741824) into a whole, non-negative number of bytes.
func parseByteQuantity(flagName, value string) (int64, error) {
	qty, err := resource.ParseQuantity(value)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a byte count or a quantity such as 10Gi: %w", flagName, value, err)
	}
	n, ok := qty.AsInt64()
	if !ok || n < 0 {
		return 0, fmt.Errorf("%s %q must be a whole, non-negative number of bytes", flagName, value)
	}
	return n, nil
}

// resolveTensorFoldBin returns the tensorfold binary path. If override is
// non-empty it is returned as-is. Otherwise the function searches
// defaultTensorFoldPaths.
func resolveTensorFoldBin(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	home, homeErr := userHomeDir()
	for _, p := range defaultTensorFoldPaths {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			if homeErr != nil {
				continue
			}
			p = filepath.Join(home, rest)
		}
		if _, err := statFunc(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf(
		"tensorfold binary not found in default paths (%v); "+
			"install with: uv tool install --python 3.12 "+
			"\"git+https://github.com/ashhart/TensorFold.git@v0.3.4.1\", "+
			"or pass --tensorfold-bin=/path/to/tensorfold",
		defaultTensorFoldPaths)
}

// resolveOMLXBin returns the omlx binary path. If override is non-empty it is
// returned as-is. Otherwise the function searches defaultOMLXPaths.
func resolveOMLXBin(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	for _, p := range defaultOMLXPaths {
		if _, err := statFunc(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf(
		"omlx binary not found in default paths (%v); "+
			"install with: brew install jundot/omlx/omlx, or pass --omlx-bin=/path/to/binary",
		defaultOMLXPaths)
}

// resolveDefaultLlamaServerBin sets cfg.LlamaServerBin. A missing binary is
// an error only when --runtime selects llama.cpp; with another runtime the
// agent starts without the llama.cpp executor and only services that select
// llama.cpp are refused.
func resolveDefaultLlamaServerBin(cfg *AgentConfig, override string, logger *zap.SugaredLogger) error {
	resolvedBin, err := resolveLlamaServerBin(override)
	switch {
	case err == nil:
		cfg.LlamaServerBin = resolvedBin
		return nil
	case inferencev1alpha1.IsMetalOnlyRuntime(cfg.Runtime):
		logger.Warnw("llama-server binary not found; services that select llama.cpp will be refused",
			"runtime", cfg.Runtime, "error", err)
		return nil
	default:
		return err
	}
}

// llamaServerInstallHint names how to install llama-server on goos.
func llamaServerInstallHint(goos string) string {
	if goos == "darwin" {
		return "brew install llama.cpp"
	}
	return "your distribution's llama.cpp package or a source build of llama-server"
}

// Host probes checkHostPlatform uses, replaced in tests.
var (
	detectCapabilities = platform.DetectMetal
	hostGOOS           = goruntime.GOOS
)

// checkHostPlatform returns an error unless the host has Metal or is Linux,
// where support is experimental and the engine brings its own accelerator. On
// Linux it logs the accelerator devices it finds.
func checkHostPlatform(logger *zap.SugaredLogger) (platform.Capabilities, error) {
	logger.Infow("checking Metal support")
	caps := detectCapabilities()
	switch {
	case caps.Metal:
		logger.Infow("Metal support detected",
			"gpuName", caps.GPUName,
			"gpuCores", caps.GPUCores,
			"metalVersion", caps.MetalVersion,
		)
	case hostGOOS == "linux":
		logger.Warnw("Metal not available; Linux host support is experimental", "arch", caps.Arch)
		logHailoDevices(logger)
	default:
		return caps, fmt.Errorf("metal support not detected on %s: the agent needs macOS with Apple Silicon, "+
			"or Linux (experimental)", hostGOOS)
	}
	return caps, nil
}

// checkHostRuntimes refuses, off macOS, a --runtime or binary flag whose
// agent executor requires macOS with Apple Silicon
// (inferencev1alpha1.IsMacOSOnlyRuntime), naming the runtimes the agent serves
// there.
func checkHostRuntimes(cfg *AgentConfig, goos string) error {
	if goos == "darwin" {
		return nil
	}
	var refused []string
	if inferencev1alpha1.IsMacOSOnlyRuntime(cfg.Runtime) {
		refused = append(refused, "--runtime "+cfg.Runtime)
	}
	bins := macOSOnlyBinValues(cfg)
	for _, b := range metaljoin.MacOSOnlyBinFlags {
		if bins[b.Flag] != "" && b.Runtime != cfg.Runtime {
			refused = append(refused, "--"+b.Flag+" ("+b.Runtime+")")
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return fmt.Errorf("%s: this agent's executor runs only on macOS with Apple Silicon; "+
		"on %s the agent serves --runtime llama-server (llama.cpp) and --runtime ollama",
		strings.Join(refused, ", "), goos)
}

// macOSOnlyBinValues is the value cfg holds for each flag in
// metaljoin.MacOSOnlyBinFlags.
func macOSOnlyBinValues(cfg *AgentConfig) map[string]string {
	return map[string]string{
		"mlx-server-bin": cfg.MLXServerBin,
		"omlx-bin":       cfg.OMLXBin,
		"vllm-swift-bin": cfg.VLLMSwiftBin,
		"tensorfold-bin": cfg.TensorFoldBin,
	}
}

// resolveRuntimes refuses runtimes this host cannot serve, then resolves the
// binaries of the ones selected. A fatal error exits.
func resolveRuntimes(cfg *AgentConfig, llamaServerFlag string, logger *zap.SugaredLogger) {
	if err := checkHostRuntimes(cfg, hostGOOS); err != nil {
		logger.Errorw("runtime not supported on this host", "error", err)
		os.Exit(1)
	}
	if err := resolveDefaultLlamaServerBin(cfg, llamaServerFlag, logger); err != nil {
		logger.Errorw("llama-server binary not found", "error", err)
		os.Exit(1)
	}
	resolveOptionalRuntimeBins(cfg, logger)
}

// resolveOptionalRuntimeBins resolves the binaries of the non-default
// runtimes. Each one is resolved when its binary flag is set or --runtime
// selects it, so one agent can host several runtimes (#525). A runtime that
// was asked for but cannot be found is fatal.
func resolveOptionalRuntimeBins(cfg *AgentConfig, logger *zap.SugaredLogger) {
	if cfg.Runtime == "omlx" || cfg.OMLXBin != "" {
		resolvedBin, err := resolveOMLXBin(cfg.OMLXBin)
		if err != nil {
			logger.Errorw("omlx binary not found",
				"searchPaths", defaultOMLXPaths,
				"installHint", "brew install jundot/omlx/omlx",
				"error", err,
			)
			os.Exit(1)
		}
		cfg.OMLXBin = resolvedBin
	}
	if cfg.Runtime == "ollama" {
		// Ollama manages itself — no binary resolution needed.
		// The agent will check if Ollama is running at startup via health check.
		logger.Infow("using Ollama runtime", "port", cfg.OllamaPort)
	}
	if cfg.Runtime == "vllm-swift" || cfg.VLLMSwiftBin != "" {
		resolvedBin, err := resolveVLLMSwiftBin(cfg.VLLMSwiftBin)
		if err != nil {
			logger.Errorw("vllm-swift binary not found",
				"searchPaths", defaultVLLMSwiftPaths,
				"installHint", "brew tap TheTom/tap && brew install vllm-swift",
				"error", err,
			)
			os.Exit(1)
		}
		cfg.VLLMSwiftBin = resolvedBin
	}
	if cfg.Runtime == "mlx-server" || cfg.MLXServerBin != "" {
		resolvedBin, err := resolveMLXServerBin(cfg.MLXServerBin)
		if err != nil {
			logger.Errorw("mlx-server binary not found",
				"searchPaths", defaultMLXServerPaths,
				"installHint", "brew install defilantech/tap/mlx-server, "+
					"or pass --mlx-server-bin=/path/to/mlx-server",
				"error", err,
			)
			os.Exit(1)
		}
		cfg.MLXServerBin = resolvedBin
	}
	if cfg.Runtime == "tensorfold" || cfg.TensorFoldBin != "" {
		resolvedBin, err := resolveTensorFoldBin(cfg.TensorFoldBin)
		if err != nil {
			logger.Errorw("tensorfold binary not found",
				"searchPaths", defaultTensorFoldPaths,
				"installHint", "uv tool install --python 3.12 "+
					"\"git+https://github.com/ashhart/TensorFold.git@v0.3.4.1\", "+
					"or pass --tensorfold-bin=/path/to/tensorfold",
				"error", err,
			)
			os.Exit(1)
		}
		cfg.TensorFoldBin = resolvedBin
	}
}

// exitForVersionOrConfig prints the version and exits for --version, and
// applies the --config file, exiting when it cannot.
func exitForVersionOrConfig(showVersion bool, configFile string) {
	if showVersion {
		fmt.Printf("llmkube-metal-agent version %s\n", Version)
		fmt.Printf("  git commit: %s\n", GitCommit)
		fmt.Printf("  build date: %s\n", BuildDate)
		os.Exit(0)
	}
	if configFile == "" {
		return
	}
	if err := applyConfigFile(flag.CommandLine, configFile); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "llmkube-metal-agent: --config: %v\n", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == metaljoin.StopEnginesCommand {
		os.Exit(runStopEnginesCommand(os.Args[2:]))
	}
	cfg := &AgentConfig{}

	// Parse command-line flags
	var llamaServerFlag, kubeContext string
	flag.StringVar(&kubeContext, "kube-context", "",
		"kubeconfig context to connect with (default: the kubeconfig's current context). "+
			"Pick the kubeconfig file with --kubeconfig or $KUBECONFIG.")
	flag.StringVar(&cfg.Namespace, "namespace", "default", "Kubernetes namespace to watch")
	flag.StringVar(&cfg.ModelStorePath, "model-store", "",
		"Path to store downloaded models: absolute, or starting with ~/. "+
			"Default: ~/Library/Application Support/llmkube/models on macOS, "+
			"$XDG_DATA_HOME/llmkube/models (~/.local/share/llmkube/models) elsewhere. The agent refuses a store it does "+
			"not own, that other users can write, or that sits under a directory other users can write.")
	flag.StringVar(&llamaServerFlag, "llama-server", "", "Path to llama-server binary (auto-detected if not set)")
	flag.IntVar(&cfg.LlamaServerPort, "llama-server-port", 0,
		"Fixed port for the llama-server runtime. 0 (default) allocates an "+
			"ephemeral port per process; set a fixed port for stable native "+
			"clients (e.g. an OpenAI-compatible tool pointed at localhost).")
	flag.StringVar(&cfg.Runtime, "runtime", "llama-server",
		"Inference runtime: llama-server, omlx, ollama, vllm-swift, mlx-server, or tensorfold")
	flag.StringVar(&cfg.OMLXBin, "omlx-bin", "", "Path to omlx binary (auto-detected if not set)")
	flag.IntVar(&cfg.OMLXPort, "omlx-port", 8000, "Port for oMLX server")
	flag.IntVar(&cfg.OllamaPort, "ollama-port", 11434, "Port for Ollama server")
	flag.StringVar(&cfg.HailoManifestsDir, "hailo-manifests-dir", "",
		"hailo-ollama's model manifest directory (default: the directories hailo-ollama reads)")
	flag.StringVar(&cfg.HailoLibraryURL, "hailo-library-url", agent.DefaultHailoLibraryURL,
		"Host hailo-ollama pulls HEFs from, HEADed to size hailo:// sources")
	flag.StringVar(&cfg.VLLMSwiftBin, "vllm-swift-bin", "", "Path to vllm-swift binary (auto-detected if not set)")
	flag.StringVar(&cfg.MLXServerBin, "mlx-server-bin", "", "Path to mlx-server binary (auto-detected if not set)")
	flag.IntVar(&cfg.MLXServerPort, "mlx-server-port", 8080, "Fixed port for the mlx-server runtime")
	flag.StringVar(&cfg.TensorFoldBin, "tensorfold-bin", "",
		"Path to tensorfold binary (auto-detected if not set; searched when --runtime tensorfold)")
	flag.IntVar(&cfg.Port, "port", 9090, "Agent metrics/health port")
	flag.IntVar(&cfg.ClientPort, "client-port", 9999,
		"Stable host-side listener (127.0.0.1:<port>) that forwards /v1/* to the current inference child; 0 disables")
	flag.IntVar(&cfg.IngressPort, "ingress-port", 9443,
		"TLS port of the authenticated ingress that in-cluster relays use to reach engines (engines listen on "+
			"127.0.0.1 only). Open this port, not engine ports, in the host's firewall.")
	flag.StringVar(&cfg.StateDir, "state-dir", "",
		"Directory for agent state (the ingress TLS key). Default: ~/Library/Application Support/llmkube/metal-agent "+
			"on macOS, $XDG_DATA_HOME/llmkube/metal-agent (~/.local/share/llmkube/metal-agent) elsewhere.")
	flag.BoolVar(&cfg.LegacyDirectEndpoints, "legacy-direct-endpoints", false,
		"DEPRECATED, removed in a future release: bind engines on all interfaces without authentication and "+
			"register them directly, as before the ingress. Only for a controller that predates relay support.")
	flag.StringVar(&cfg.MetalNode, "metal-node", "",
		"Name of this host's MetalNode in --namespace. When set, the agent renews the MetalNode's Lease every 15s "+
			"and reports its version, hardware, ingress pin and candidate addresses on it; it never writes the "+
			"MetalNode itself. The Lease must already exist (llmkube metal token create). Empty (default) disables "+
			"MetalNode reporting.")
	flag.StringVar(&cfg.MetalNodeLease, "metal-node-lease", "",
		"Lease the agent renews for --metal-node. Default: the MetalNode's own name.")
	flag.BoolVar(&cfg.RenewServiceAccountToken, "renew-service-account-token", false,
		"Keep the ServiceAccount token in the kubeconfig's tokenFile current: at half its lifetime the agent "+
			"requests a new one for its own ServiceAccount and replaces the file (llmkube metal join sets this up). "+
			"The kubeconfig's user must use tokenFile.")
	flag.StringVar(&cfg.LogLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	flag.StringVar(&cfg.HostIP, "host-ip", "", "IP address to register in Kubernetes endpoints (auto-detected if empty)")
	flag.Float64Var(&cfg.MemoryFraction, "memory-fraction", 0,
		"Fraction of system memory to budget for models (0 = auto-detect based on total RAM)")
	flag.StringVar(&cfg.MemoryCheckMode, "memory-check-mode", agent.MemoryCheckModeEnforce,
		"What to do when the pre-flight memory check cannot be completed: "+
			"\"enforce\" refuses to start the process (fail closed), \"warn\" logs and starts it anyway")
	flag.BoolVar(&cfg.AllowModelMemoryBudgetOverride, "allow-model-memory-budget-override", false,
		"Let a Model's spec.hardware.memoryBudget or memoryFraction exceed this host's budget "+
			"(total * memory-fraction); by default such a budget is clamped to it with a Warning event")
	flag.DurationVar(&cfg.WatchdogInterval, "memory-watchdog-interval", 10*time.Second,
		"How often to check memory pressure (0 to disable)")
	flag.Float64Var(&cfg.MemoryPressureWarning, "memory-pressure-warning", 0.20,
		"Available memory fraction below which a warning is emitted")
	flag.Float64Var(&cfg.MemoryPressureCritical, "memory-pressure-critical", 0.10,
		"Available memory fraction below which pressure is critical")
	flag.BoolVar(&cfg.EvictionEnabled, "eviction-enabled", false,
		"Enable automatic process eviction under critical memory pressure")
	flag.IntVar(&cfg.MaxWatchFailures, "max-watch-failures", agent.DefaultMaxConsecutiveFailures,
		"Consecutive failed InferenceService lists (one every 5s) after which the agent counts the "+
			"Kubernetes API as unreachable: it logs that once, keeps every engine serving with its "+
			"last-known state and relay tokens, and retries with backoff up to 30s. The agent never "+
			"exits for it. Set to 0 to use the agent default.")
	flag.IntVar(&cfg.HealthFailureThreshold, "health-failure-threshold", agent.DefaultHealthFailureThreshold,
		"Consecutive failed health probes (one every 30s) before the agent stops an engine and starts "+
			"a new one; restarts that keep failing back off from 10s to 5m. The first failed probe already "+
			"withdraws the engine's endpoint. Set to 0 to use the agent default.")
	flag.StringVar(&cfg.InferenceServiceAllowlist, "inference-service-allowlist", "",
		"Comma-separated list of InferenceService names this agent is permitted to claim. "+
			"Empty (default) claims every metal-accelerator InferenceService in --namespace "+
			"(v0.1 behavior). Set on every host that shares one Kubernetes cluster and namespace so "+
			"each host claims only its own InferenceServices instead of racing with peers (#524).")
	flag.DurationVar(&cfg.LlamaServerStartupTimeout, "llama-server-startup-timeout",
		agent.DefaultLlamaServerStartupTimeout,
		"How long to wait for a freshly-spawned llama-server to respond on /health. "+
			"Bump for very large models (mlock + warmup grow with model size).")
	flag.DurationVar(&cfg.OMLXStartupTimeout, "omlx-startup-timeout",
		agent.DefaultOMLXStartupTimeout,
		"How long to wait for the oMLX daemon to become healthy after launching it. "+
			"First model loads on M-series take 30-90s; default 120s.")
	flag.DurationVar(&cfg.VLLMSwiftStartupTimeout, "vllm-swift-startup-timeout",
		agent.DefaultVLLMSwiftStartupTimeout,
		"How long to wait for vllm-swift to respond on /health. vLLM init plus "+
			"Swift bridge load plus weight load grow with model size; default 120s "+
			"works for 30B-class models on M5 Max. Bump for larger models.")
	flag.DurationVar(&cfg.MLXServerStartupTimeout, "mlx-server-startup-timeout",
		agent.DefaultMLXServerStartupTimeout,
		"How long to wait for mlx-server to respond on /health. MLX weight load "+
			"grows with model size; default 120s works for ~35B models on M5 Max.")
	flag.DurationVar(&cfg.TensorFoldStartupTimeout, "tensorfold-startup-timeout",
		agent.DefaultTensorFoldStartupTimeout,
		"How long to wait for tensorfold to respond on /health. A warm load is "+
			"seconds, but a first run compiles kernels and runs an exactness "+
			"self-check; a child that exits ends the wait early.")
	flag.BoolVar(&cfg.ApplePowerEnabled, "apple-power-enabled", false,
		"Enable the macOS powermetrics sampler that publishes apple_power_*_watts gauges "+
			"for InferCost. Requires a NOPASSWD sudoers entry for /usr/bin/powermetrics; "+
			"see deployment/macos/sudoers.d/llmkube-powermetrics. Darwin only.")
	flag.DurationVar(&cfg.ApplePowerInterval, "apple-power-interval",
		agent.DefaultApplePowerInterval,
		"powermetrics sampling cadence. Only meaningful with --apple-power-enabled. The sudoers rule "+
			"pins this value: install it with make install-powermetrics-sudo APPLE_POWER_INTERVAL_MS=<ms>.")
	flag.StringVar(&cfg.PowermetricsBin, "powermetrics-bin", agent.DefaultPowermetricsBin,
		"Path to the macOS powermetrics binary. Only used with --apple-power-enabled.")
	flag.StringVar(&cfg.AllowedModelRoots, "allowed-model-roots", "",
		"Comma-separated absolute directories that local model sources, the oMLX pagedSSDCacheDir "+
			"and path-valued extraArgs must resolve into (symlinks followed), in addition to the model "+
			"store. Default: the model store only.")
	flag.StringVar(&cfg.AllowedDownloadHosts, "allowed-download-hosts", "",
		"Comma-separated hostnames or CIDRs the agent may download models from even though they "+
			"resolve to a private, loopback or link-local address, e.g. a LAN MinIO. Default: none.")
	flag.StringVar(&cfg.MaxDownloadSize, "max-download-size", "",
		"Cap on the bytes one Model download may write, resumed bytes included, as a byte count or a quantity "+
			"such as 128Gi. A download over it is stopped, its partial removed, and the start refused with "+
			"ModelDownloadTooLarge. Default: the host's total memory (a model file larger than RAM cannot be "+
			"wired). 0 disables the cap.")
	flag.StringVar(&cfg.DownloadFreeSpaceHeadroom, "download-free-space-headroom", "10Gi",
		"Free space a Model download must leave on the model store's filesystem, as a byte count or a "+
			"quantity such as 10Gi. A download that would leave less is refused with ModelDownloadNoSpace "+
			"before it starts, and retried on the refusal re-check. 0 still refuses a download that does not fit.")
	flag.StringVar(&cfg.ModelStoreCleanup, "model-store-cleanup", agent.ModelStoreCleanupOff,
		"What to do with a model the agent downloaded that no Model references any more: off, dry-run (log what "+
			"would be removed) or delete. Files the agent did not download are never removed.")
	flag.DurationVar(&cfg.ModelStoreCleanupGrace, "model-store-cleanup-grace", agent.DefaultModelStoreCleanupGrace,
		"How long a download must stay unreferenced before --model-store-cleanup acts on it. An agent restart "+
			"starts the period again.")
	flag.StringVar(&cfg.KeepAwake, "keep-awake", metalnode.KeepAwakeServing,
		"When to hold a macOS power assertion that keeps the Mac out of system sleep: serving (while an engine "+
			"runs, starts or is owed a restart), always (while the agent runs) or never. macOS only; the system "+
			"may still sleep on battery, on lid close or when asked to.")
	flag.BoolVar(&cfg.AllowUnsafeExtraArgs, "allow-unsafe-extra-args", false,
		"Relax the extraArgs policy (unknown flags, stray tokens, refused non-listener flags, path checks, "+
			"vllm-swift code-loading) for hosts whose InferenceService authors are fully trusted; flags that "+
			"set or move the engine's listener or registration, or start multi-node or distributed backends, stay refused.")
	flag.BoolVar(&cfg.AllowUnlabeledSourceSecrets, "allow-unlabeled-source-secrets", false,
		"DEPRECATED, removed in a future release: let a Model's spec.sourceSecretRef name a Secret without the "+
			inferencev1alpha1.LabelModelSourceCredentials+"=true label, with a SourceSecretUnlabeled Warning "+
			"Event on each start that relies on it. Only to keep existing Models working while their Secrets are "+
			"labeled. The relay token Secret is refused either way.")
	flag.StringVar(&cfg.EngineEnvPassthrough, "engine-env-passthrough", "",
		"Comma-separated exact names of environment variables the agent copies into every engine it "+
			"starts, in addition to PATH, HOME, USER, LOGNAME, TMPDIR, LANG, TZ, HF_HOME, HF_HUB_CACHE and LC_*. "+
			"Every other variable in the agent's environment stays with the agent. Default: none.")
	showVersion := flag.Bool("version", false, "Show version information")
	configFile := flag.String("config", "",
		"YAML file of agent flags, each a flag name without dashes and its value, such as namespace: metal. "+
			"A flag given on the command line overrides the file; a flag in neither keeps its default.")
	flag.Parse()
	exitForVersionOrConfig(*showVersion, *configFile)

	baseLogger, err := newLogger(cfg.LogLevel)
	if err != nil {
		fmt.Printf("failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		_ = baseLogger.Sync()
	}()
	logger := baseLogger.Sugar()

	if err := validateMetalNodeFlags(cfg.MetalNode, cfg.MetalNodeLease); err != nil {
		logger.Errorw("invalid MetalNode flags", "error", err)
		os.Exit(1)
	}
	if err := validateMetalNodeIngress(cfg.MetalNode, cfg.IngressPort, cfg.LegacyDirectEndpoints); err != nil {
		logger.Errorw("invalid MetalNode flags", "error", err)
		os.Exit(1)
	}

	// Create, vet and pin the model store before anything uses it.
	if err := configureModelStore(cfg); err != nil {
		logger.Errorw("refusing to use the model store", "model-store", cfg.ModelStorePath, "error", err)
		os.Exit(1)
	}

	// Validate the effective allowed-model-roots set eagerly: the same list
	// NewMetalAgent resolves (the model store plus --allowed-model-roots, see
	// agent.EffectiveModelRoots). A relative --model-store or a relative
	// --allowed-model-roots entry is a config mistake, and failing fast here
	// beats starting an agent that silently refuses every local model path.
	// home is looked up the same way NewMetalAgent looks it up, so a "~"
	// entry validates here exactly as it will resolve at construction time.
	allowedModelRoots := splitCSV(cfg.AllowedModelRoots)
	home, err := os.UserHomeDir()
	if err != nil {
		logger.Warnw("could not determine home directory; a \"~\"-prefixed allowed model root will be refused", "error", err)
	}
	if _, _, err := policy.NewRoots(agent.EffectiveModelRoots(cfg.ModelStorePath, allowedModelRoots), home); err != nil {
		logger.Errorw("invalid allowed model roots (model store plus --allowed-model-roots)", "error", err)
		os.Exit(1)
	}

	engineEnvPassthrough, err := parseEngineEnvPassthrough(cfg.EngineEnvPassthrough)
	if err != nil {
		logger.Errorw("invalid engine environment passthrough", "error", err)
		os.Exit(1)
	}

	// TODO: Wire this logger into controller-runtime via ctrl.SetLogger(...) so
	// Kubernetes client/controller-runtime logs share the same configuration.

	// Resolve runtime-specific binary paths. llama-server is always resolved
	// because it is the default fallback runtime; it is fatal only when
	// --runtime selects llama.cpp. Other runtimes are resolved
	// when their binary path flag is set or when the agent's --runtime flag
	// selects them, so the agent can host multiple runtimes concurrently
	// (#525).
	resolveRuntimes(cfg, llamaServerFlag, logger)

	hostIP := cfg.HostIP
	if hostIP == "" {
		hostIP = "auto-detect"
	}
	logger.Infow("starting metal agent",
		"version", Version,
		"namespace", cfg.Namespace,
		"modelStore", cfg.ModelStorePath,
		"runtime", cfg.Runtime,
		"agentPort", cfg.Port,
		"ingressPort", cfg.IngressPort,
		"legacyDirectEndpoints", cfg.LegacyDirectEndpoints,
		"hostIP", hostIP,
		"logLevel", cfg.LogLevel,
		"engineEnvPassthrough", engineEnvPassthrough,
		"keepAwake", cfg.KeepAwake,
	)

	caps, err := checkHostPlatform(logger)
	if err != nil {
		logger.Errorw("unsupported host", "error", err)
		os.Exit(1)
	}

	maxDownloadBytes, downloadFreeSpaceHeadroom, err := resolveDownloadLimits(cfg,
		agent.NewHostMemoryProvider().TotalMemory)
	if err != nil {
		logger.Errorw("invalid download limit", "error", err)
		os.Exit(1)
	}
	if err := validateFlags(cfg); err != nil {
		logger.Errorw("invalid flag", "error", err)
		os.Exit(1)
	}
	logger.Infow("model download cap", "maxDownloadBytes", maxDownloadBytes,
		"downloadFreeSpaceHeadroom", downloadFreeSpaceHeadroom)

	// Log which runtimes are available: each one whose binary path resolved.
	if cfg.LlamaServerBin != "" {
		logger.Infow("llama-server binary found", "path", cfg.LlamaServerBin)
	}
	if cfg.OMLXBin != "" {
		logger.Infow("omlx binary found", "path", cfg.OMLXBin)
	}
	if cfg.Runtime == "ollama" {
		logger.Infow("using Ollama daemon", "port", cfg.OllamaPort)
	}
	if cfg.VLLMSwiftBin != "" {
		logger.Infow("vllm-swift binary found", "path", cfg.VLLMSwiftBin)
	}
	if cfg.MLXServerBin != "" {
		logger.Infow("mlx-server binary found", "path", cfg.MLXServerBin)
	}
	if cfg.TensorFoldBin != "" {
		logger.Infow("tensorfold binary found", "path", cfg.TensorFoldBin)
	}

	// Get Kubernetes client
	logger.Infow("connecting to Kubernetes", "context", kubeContext)
	k8sConfig, err := loadKubeconfig(kubeContext)
	if err != nil {
		logger.Errorw("failed to get kubeconfig", "error", err)
		os.Exit(1)
	}

	// Register our custom types
	if err := inferencev1alpha1.AddToScheme(scheme.Scheme); err != nil {
		logger.Errorw("failed to add scheme", "error", err)
		os.Exit(1)
	}

	renewTokenFile, err := tokenFileToRenew(cfg.RenewServiceAccountToken, k8sConfig)
	if err != nil {
		logger.Errorw("cannot renew the ServiceAccount token", "error", err)
		os.Exit(1)
	}

	k8sClient, resetAPIConnections, err := newKubeClient(k8sConfig, scheme.Scheme)
	if err != nil {
		logger.Errorw("failed to create Kubernetes client", "error", err)
		os.Exit(1)
	}
	logger.Infow("connected to Kubernetes cluster", "host", k8sConfig.Host)

	// EventRecorder feeds operator-facing Kubernetes events on managed
	// InferenceService objects (memory-pressure transitions, evictions,
	// respawn blocks). The controller-runtime client doesn't expose an
	// EventSink, so we build a typed clientset just for the events API and
	// wire it through a shared broadcaster. Closes #390.
	clientset, err := kubernetes.NewForConfig(k8sConfig)
	if err != nil {
		logger.Errorw("failed to create kubernetes clientset for events", "error", err)
		os.Exit(1)
	}
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{
		Interface: clientset.CoreV1().Events(""),
	})
	eventRecorder := eventBroadcaster.NewRecorder(scheme.Scheme,
		corev1.EventSource{Component: "llmkube-metal-agent"})
	defer eventBroadcaster.Shutdown()

	// Create agent
	logger.Infow("creating Metal agent")
	agentCfg := agent.MetalAgentConfig{
		K8sClient:                 k8sClient,
		EventRecorder:             eventRecorder,
		Namespace:                 cfg.Namespace,
		ModelStorePath:            cfg.ModelStorePath,
		LlamaServerBin:            cfg.LlamaServerBin,
		LlamaServerPort:           cfg.LlamaServerPort,
		Runtime:                   cfg.Runtime,
		Version:                   Version,
		OMLXBin:                   cfg.OMLXBin,
		OMLXPort:                  cfg.OMLXPort,
		OllamaPort:                cfg.OllamaPort,
		HailoManifestsDir:         cfg.HailoManifestsDir,
		HailoLibraryURL:           cfg.HailoLibraryURL,
		VLLMSwiftBin:              cfg.VLLMSwiftBin,
		MLXServerBin:              cfg.MLXServerBin,
		MLXServerPort:             cfg.MLXServerPort,
		TensorFoldBin:             cfg.TensorFoldBin,
		Port:                      cfg.Port,
		ClientPort:                cfg.ClientPort,
		HostIP:                    cfg.HostIP,
		Logger:                    logger,
		MemoryFraction:            cfg.MemoryFraction,
		MemoryCheckMode:           cfg.MemoryCheckMode,
		MaxWatchFailures:          cfg.MaxWatchFailures,
		ResetAPIConnections:       resetAPIConnections,
		HealthFailureThreshold:    cfg.HealthFailureThreshold,
		InferenceServiceAllowlist: splitCSV(cfg.InferenceServiceAllowlist),
		LlamaServerStartupTimeout: cfg.LlamaServerStartupTimeout,
		OMLXStartupTimeout:        cfg.OMLXStartupTimeout,
		VLLMSwiftStartupTimeout:   cfg.VLLMSwiftStartupTimeout,
		MLXServerStartupTimeout:   cfg.MLXServerStartupTimeout,
		TensorFoldStartupTimeout:  cfg.TensorFoldStartupTimeout,
		ApplePowerEnabled:         cfg.ApplePowerEnabled,
		ApplePowerInterval:        cfg.ApplePowerInterval,
		PowermetricsBin:           cfg.PowermetricsBin,
		EvictionEnabled:           cfg.EvictionEnabled,
		AllowedModelRoots:         allowedModelRoots,
		AllowedDownloadHosts:      splitCSV(cfg.AllowedDownloadHosts),
		MaxDownloadBytes:          maxDownloadBytes,
		DownloadFreeSpaceHeadroom: downloadFreeSpaceHeadroom,
		ModelStoreCleanup:         cfg.ModelStoreCleanup,
		ModelStoreCleanupGrace:    cfg.ModelStoreCleanupGrace,
		KeepAwake:                 cfg.KeepAwake,
		AllowUnsafeExtraArgs:      cfg.AllowUnsafeExtraArgs,
		EngineEnvPassthrough:      engineEnvPassthrough,
		IngressPort:               cfg.IngressPort,
		StateDir:                  cfg.StateDir,
		LegacyDirectEndpoints:     cfg.LegacyDirectEndpoints,
		MetalNode:                 cfg.MetalNode,
		MetalNodeLease:            cfg.MetalNodeLease,
		RenewTokenFile:            renewTokenFile,
		APIServerHost:             k8sConfig.Host,

		AllowModelMemoryBudgetOverride: cfg.AllowModelMemoryBudgetOverride,
		AllowUnlabeledSourceSecrets:    cfg.AllowUnlabeledSourceSecrets,
	}
	if cfg.MetalNode != "" {
		// Collected once: hardware does not change while the agent runs.
		capacity := agent.DetectHostCapacity()
		capacity.GPUCores = int32(min(caps.GPUCores, math.MaxInt32)) //nolint:gosec // G115: clamped to MaxInt32
		capacity.MetalVersion = agent.MetalVersionString(caps.MetalVersion)
		agentCfg.HostCapacity = capacity
		logger.Infow("MetalNode reporting enabled",
			"metalNode", cfg.MetalNode, "chip", capacity.Chip, "memoryBytes", capacity.MemoryBytes,
			"gpuCores", capacity.GPUCores, "metalVersion", capacity.MetalVersion)
	}
	if cfg.WatchdogInterval > 0 {
		agentCfg.WatchdogConfig = &agent.MemoryWatchdogConfig{
			Interval:          cfg.WatchdogInterval,
			WarningThreshold:  cfg.MemoryPressureWarning,
			CriticalThreshold: cfg.MemoryPressureCritical,
		}
		logger.Infow("memory watchdog enabled",
			"interval", cfg.WatchdogInterval,
			"warningThreshold", cfg.MemoryPressureWarning,
			"criticalThreshold", cfg.MemoryPressureCritical,
		)
	}
	metalAgent := agent.NewMetalAgent(agentCfg)

	// Setup context with signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		logger.Infow("received shutdown signal; cleaning up")
		cancel()
	}()

	// Start the agent
	logger.Infow("Metal agent started successfully")
	logger.Infow("watching for InferenceService resources")

	if err := metalAgent.Start(ctx); err != nil {
		logger.Errorw("agent failed", "error", err)
		os.Exit(1)
	}

	// Graceful shutdown
	logger.Infow("shutting down gracefully")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := metalAgent.Shutdown(shutdownCtx); err != nil {
		logger.Warnw("shutdown completed with errors", "error", err)
	}

	logger.Infow("Metal agent stopped")
}
