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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"

	"github.com/defilantech/llmkube/pkg/agent/ingress"
)

// modelDownloader fetches a downloaded Model source into the model store and
// returns its path there. MetalExecutor implements it.
type modelDownloader interface {
	ensureRecordedModel(ctx context.Context, config ExecutorConfig) (string, error)
}

// metalRuntimeEngine is what the agent keeps about one MetalRuntime service's
// engine, on its process and its record: enough to probe it, stop it, and
// tell whether its MetalRuntime changed.
type metalRuntimeEngine struct {
	// Name is the MetalRuntime's name.
	Name string `json:"name"`
	// Digest is resolvedMetalRuntime.digest at the start.
	Digest string `json:"digest"`
	// Daemon is true for a model loaded into a daemon, which has no process.
	Daemon bool `json:"daemon,omitempty"`
	// APIPrefix is the daemon's apiPrefix when it is not /v1.
	APIPrefix string `json:"apiPrefix,omitempty"`
	// Routes are the MetalRuntime's spec.routes, which the ingress and the
	// client proxy allow for this engine.
	Routes []ingress.EngineRoute `json:"routes,omitempty"`
	// Env is the MetalRuntime's spec.env as NAME=value entries.
	Env []string `json:"env,omitempty"`
	// Probes are the probes the service runs under after its start.
	Probes metalRuntimeProbes `json:"probes"`
	// PreStop is lifecycle.preStop with its placeholders filled in.
	PreStop *corev1.LifecycleHandler `json:"preStop,omitempty"`
	// GracePeriodSeconds bounds a stop: preStop, then SIGTERM to SIGKILL.
	GracePeriodSeconds int64 `json:"gracePeriodSeconds"`
}

// gracePeriod is GracePeriodSeconds, or stopGracePeriod when unset.
func (e *metalRuntimeEngine) gracePeriod() time.Duration {
	if e.GracePeriodSeconds > 0 {
		return time.Duration(e.GracePeriodSeconds) * time.Second
	}
	return stopGracePeriod
}

// metalRuntimeProcessExecutor starts MetalRuntime services and stops a binary
// engine it spawned within a grace period. MetalRuntimeExecutor implements it.
type metalRuntimeProcessExecutor interface {
	ProcessExecutor
	stopChildWithin(pid int, grace time.Duration) error
}

// MetalRuntimeExecutor serves the InferenceServices whose spec.runtime names a
// MetalRuntime: for a binary it runs one engine process per service, and for
// a daemon it loads each service's model with lifecycle.postStart.
type MetalRuntimeExecutor struct {
	modelStorePath string
	downloader     modelDownloader
	programs       binaryRules
	logger         *zap.SugaredLogger

	// allocatePort picks each engine's port; a seam so tests can point the
	// probes at a fake server.
	allocatePort func() (int, error)

	childTracker
	engineEnv
}

// NewMetalRuntimeExecutor creates the MetalRuntime executor. downloader
// fetches http(s)://, hf:// and s3:// sources; programs resolves exec
// lifecycle handlers.
func NewMetalRuntimeExecutor(
	modelStorePath string, downloader modelDownloader, programs binaryRules, logger *zap.SugaredLogger,
) *MetalRuntimeExecutor {
	return &MetalRuntimeExecutor{
		modelStorePath: modelStorePath,
		downloader:     downloader,
		programs:       programs,
		logger:         logger,
		allocatePort:   allocateLoopbackPort,
	}
}

// StartProcess starts config.MetalRuntime for one InferenceService and blocks
// until its startup and readiness probes pass, its lifecycle.postStart or a
// probe fails, or a started engine exits.
func (e *MetalRuntimeExecutor) StartProcess(ctx context.Context, config ExecutorConfig) (*ManagedProcess, error) {
	rt := config.MetalRuntime
	if rt == nil {
		return nil, errors.New("no MetalRuntime was resolved for this start")
	}
	probes := rt.Probes
	if config.MetalRuntimeProbes != nil {
		probes = *config.MetalRuntimeProbes
	}
	var modelPath string
	if rt.usesPlaceholder(placeholderModelPath) {
		var err error
		if modelPath, err = e.resolveModelPath(ctx, config); err != nil {
			return nil, err
		}
	}
	values := templateValues{
		ModelPath:   modelPath,
		BindHost:    bindHost(config),
		ContextSize: config.ContextSize,
		ServedModel: metalRuntimeServedName(config),
		Name:        config.Name,
		Namespace:   config.Namespace,
		MemoryBytes: config.AdmittedMemoryBytes,
	}
	if rt.isDaemon() {
		values.Port = rt.enginePort()
	} else {
		port, err := e.allocatePort()
		if err != nil {
			return nil, fmt.Errorf("failed to allocate port: %w", err)
		}
		values.Port = port
	}
	postStart, err := renderLifecycleHandler(rt.PostStart, values)
	if err != nil {
		return nil, err
	}
	preStop, err := renderLifecycleHandler(rt.PreStop, values)
	if err != nil {
		return nil, err
	}
	engine := &metalRuntimeEngine{
		Name:               rt.Name,
		Digest:             rt.digest(),
		Daemon:             rt.isDaemon(),
		APIPrefix:          rt.apiPrefix(),
		Routes:             rt.engineRoutes(),
		Env:                metalRuntimeEnvEntries(rt.Spec),
		Probes:             probes,
		PreStop:            preStop,
		GracePeriodSeconds: int64(rt.gracePeriod() / time.Second),
	}
	target := metalRuntimeProbeTarget{
		Port: values.Port, Values: values, Env: e.childEnv(engine.Env...), Programs: e.programs,
	}
	if rt.isDaemon() {
		return e.loadIntoDaemon(config, rt, engine, postStart, target)
	}
	return e.startBinary(config, rt, engine, postStart, target)
}

// startBinary spawns the engine process, then runs lifecycle.postStart next to
// the startup probe, as the kubelet runs it next to a container's probes. A
// failed postStart or probe stops the engine.
func (e *MetalRuntimeExecutor) startBinary(config ExecutorConfig, rt *resolvedMetalRuntime,
	engine *metalRuntimeEngine, postStart *corev1.LifecycleHandler, target metalRuntimeProbeTarget,
) (*ManagedProcess, error) {
	args, err := renderTemplate(rt.Spec.Args, target.Values)
	if err != nil {
		return nil, err
	}
	program := rt.ProgramPaths[rt.Spec.Binary]
	if program == "" {
		return nil, fmt.Errorf("MetalRuntime %q: binary %q was not resolved", rt.Name, rt.Spec.Binary)
	}
	port := target.Port
	e.logger.Infow("starting MetalRuntime engine",
		"metalRuntime", rt.Name, "program", program, "args", args, "modelPath", target.Values.ModelPath, "port", port)

	cmd := exec.Command(program, args...)
	// Its own process group, so launchd's termination of the agent's group does
	// not reach the engine and a restarted agent can adopt it (#2079).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = e.modelStorePath // relative paths in engine flags resolve inside the model store
	cmd.Env = target.Env

	logPath := e.processLogPath(rt.Name, config.Namespace, config.Name)
	logFile, err := openEngineLog("MetalRuntime "+rt.Name, logPath)
	if err != nil {
		return nil, err
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("failed to start MetalRuntime %q engine %s: %w", rt.Name, program, err)
	}
	// The child holds the fd; close our handle.
	_ = logFile.Close()
	exit := e.trackChild(cmd)
	config.metalRuntimeEngine = engine
	if err := e.afterSpawn(config, cmd, exit, port, target.Values.ModelPath, logPath); err != nil {
		return nil, err
	}

	process := &ManagedProcess{
		Name:         config.Name,
		Namespace:    config.Namespace,
		PID:          cmd.Process.Pid,
		Port:         port,
		ModelPath:    target.Values.ModelPath,
		ModelID:      target.Values.ServedModel,
		MetalRuntime: engine,
		StartedAt:    time.Now(),
		exit:         exit,
		logPath:      logPath,
	}

	if err := startWithPostStart(engine.Probes, postStart, target, exit.done); err != nil {
		if errors.Is(err, errChildExited) {
			// Already reaped: nothing to stop, and its PID may be reused.
			e.untrackChild(process.PID)
			return nil, withLogTail(fmt.Errorf("MetalRuntime %q engine %w (%s)", rt.Name, err, exit.status()), logPath)
		}
		if stopErr := e.StopProcess(process.PID); stopErr != nil {
			e.logger.Warnw("failed to stop a MetalRuntime engine whose start failed",
				"metalRuntime", rt.Name, "pid", process.PID, "port", port, "error", stopErr)
		}
		return nil, withLogTail(fmt.Errorf("MetalRuntime %q engine failed its %w", rt.Name, err), logPath)
	}

	process.Healthy = true
	e.logger.Infow("MetalRuntime engine ready",
		"metalRuntime", rt.Name, "pid", process.PID, "port", port, "modelID", process.ModelID)
	return process, nil
}

// startWithPostStart runs postStart and waitForMetalRuntimeStartup at once,
// both within the startup budget, and returns the first failure, which ends
// the other.
func startWithPostStart(probes metalRuntimeProbes, postStart *corev1.LifecycleHandler,
	target metalRuntimeProbeTarget, exited <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), probes.startupBudget())
	defer cancel()
	postStartErr := make(chan error, 1)
	if postStart == nil {
		postStartErr <- nil
	} else {
		go func() { postStartErr <- runLifecycleHandler(ctx, lifecycleHookPostStart, postStart, target) }()
	}
	probeErr := make(chan error, 1)
	go func() { probeErr <- waitForMetalRuntimeStartup(ctx, probes, target, exited) }()
	var first error
	for range 2 {
		select {
		case err := <-postStartErr:
			if err != nil && first == nil {
				first = err
				cancel()
			}
		case err := <-probeErr:
			if err != nil && first == nil {
				first = err
				cancel()
			}
		}
	}
	return first
}

// loadIntoDaemon runs lifecycle.postStart, which loads the service's model
// into the daemon, then waits for the startup and readiness probes, all
// within the startup budget. A model that loaded but failed its probes is
// unloaded with lifecycle.preStop.
func (e *MetalRuntimeExecutor) loadIntoDaemon(config ExecutorConfig, rt *resolvedMetalRuntime,
	engine *metalRuntimeEngine, postStart *corev1.LifecycleHandler, target metalRuntimeProbeTarget,
) (*ManagedProcess, error) {
	e.logger.Infow("loading a model into a MetalRuntime daemon",
		"metalRuntime", rt.Name, "port", target.Port, "modelID", target.Values.ServedModel)
	ctx, cancel := context.WithTimeout(context.Background(), engine.Probes.startupBudget())
	defer cancel()
	if err := runLifecycleHandler(ctx, lifecycleHookPostStart, postStart, target); err != nil {
		return nil, fmt.Errorf("MetalRuntime %q daemon failed its lifecycle.postStart, which loads model %q: %w",
			rt.Name, target.Values.ServedModel, err)
	}
	if err := waitForMetalRuntimeStartup(ctx, engine.Probes, target, nil); err != nil {
		if unloadErr := runPreStop(engine, target); unloadErr != nil {
			e.logger.Warnw("failed to unload a model whose start failed",
				"metalRuntime", rt.Name, "modelID", target.Values.ServedModel, "error", unloadErr)
		}
		return nil, fmt.Errorf("MetalRuntime %q daemon loaded model %q, which then failed its %w",
			rt.Name, target.Values.ServedModel, err)
	}
	e.logger.Infow("MetalRuntime daemon serves the model",
		"metalRuntime", rt.Name, "port", target.Port, "modelID", target.Values.ServedModel)
	return &ManagedProcess{
		Name:         config.Name,
		Namespace:    config.Namespace,
		Port:         target.Port,
		ModelPath:    target.Values.ModelPath,
		ModelID:      target.Values.ServedModel,
		MetalRuntime: engine,
		StartedAt:    time.Now(),
		Healthy:      true,
	}, nil
}

// runPreStop runs the engine's lifecycle.preStop within its grace period.
func runPreStop(engine *metalRuntimeEngine, target metalRuntimeProbeTarget) error {
	if engine.PreStop == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), engine.gracePeriod())
	defer cancel()
	return runLifecycleHandler(ctx, lifecycleHookPreStop, engine.PreStop, target)
}

// StopProcess sends SIGTERM with a 10s grace period before SIGKILL, through
// the reaper for a child this executor spawned.
func (e *MetalRuntimeExecutor) StopProcess(pid int) error {
	return e.stopChild(pid)
}

// processLogPath returns the per-process log for a MetalRuntime engine's
// stdout/stderr, named like the other engine logs beside it.
func (e *MetalRuntimeExecutor) processLogPath(metalRuntime, namespace, name string) string {
	return filepath.Join(e.modelStorePath, fmt.Sprintf("metalruntime-%s-%s-%s.log", metalRuntime, namespace, name))
}

// resolveModelPath returns the model path a MetalRuntime serves as
// {modelPath}: an empty spec.source as <store>/<Model name>, a local source
// (absolute path or file://) as is, a downloaded source (http(s)://, hf://,
// s3://) at its model store cache slot after the download, and any other
// source under the model store. The path must exist.
func (e *MetalRuntimeExecutor) resolveModelPath(ctx context.Context, config ExecutorConfig) (string, error) {
	source := config.ModelSource
	var modelPath string
	switch {
	case source == "":
		modelPath = filepath.Join(e.modelStorePath, config.ModelName)
	case isLocalModelSource(source):
		modelPath = filepath.Clean(localSourcePath(source))
		if !filepath.IsAbs(modelPath) {
			return "", fmt.Errorf("local model source %q must be an absolute path on this host", modelPath)
		}
	case isDownloadedModelSource(source):
		if e.downloader == nil {
			return "", fmt.Errorf("model source %q needs a download and this agent has no downloader", source)
		}
		path, err := e.downloader.ensureRecordedModel(ctx, config)
		if err != nil {
			return "", fmt.Errorf("failed to ensure model: %w", err)
		}
		return path, nil
	case strings.Contains(source, "://"):
		return "", fmt.Errorf("model source %q has a scheme MetalRuntimes do not serve as {modelPath} "+
			"(they serve local paths, model store paths, http(s)://, hf:// and s3://)", source)
	default:
		modelPath = filepath.Join(e.modelStorePath, source)
	}
	if _, err := os.Stat(modelPath); err != nil {
		return "", fmt.Errorf("MetalRuntime model not found at %s: %w", modelPath, err)
	}
	return modelPath, nil
}

// isDownloadedModelSource reports whether the agent downloads source into
// the model store before an engine loads it.
func isDownloadedModelSource(source string) bool {
	lower := strings.ToLower(source)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "hf://") || isS3Source(source)
}

// metalRuntimeServedName is the model ID a MetalRuntime is told to serve as
// {servedModel}: config.ServedModelName (spec.modelRef for a binary,
// inferencev1alpha1.MetalRuntimeDaemonModelID for a daemon), or the
// InferenceService name.
func metalRuntimeServedName(config ExecutorConfig) string {
	if config.ServedModelName != "" {
		return config.ServedModelName
	}
	return config.Name
}
