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
	"net"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/defilantech/llmkube/pkg/enginecontainer"
	"github.com/defilantech/llmkube/pkg/vm"
)

// VMExecutor runs a spec.executor vz service's engine container in a Linux
// VM, one `llmkube-metal-agent vm` child per InferenceService (pkg/vm). The
// child listens on the service's TCP port on the engine's bind host and
// relays it to the engine's unix socket in the guest, so the health check,
// client proxy, memory admission and endpoint registration see a VM engine
// exactly as they see a native one. SIGTERM to the child stops the VM.
//
// The command line is pkg/vm's Options, which vm.ParseOptions reads.
type VMExecutor struct {
	// command is the agent's own executable, run with vm.Command.
	command string
	// kernel is the guest kernel the agent carries, extracted to kernelDir
	// and checked before every start.
	kernel    *vm.EmbeddedFile
	kernelDir string
	// vmStateDir holds the image store every VM shares (images/) and each
	// service's own directory (services/<namespace>/<name>).
	vmStateDir string
	// models downloads the model into the model store, as the llama.cpp
	// executor does for a native engine.
	models *MetalExecutor
	logger *zap.SugaredLogger
	// startupTimeout is the llama-server startup timeout: the engine in the VM
	// is llama-server, and the VM itself boots in about a second.
	startupTimeout time.Duration

	// allocatePort picks the port the child listens on; a seam so tests can
	// point the health wait at a fake server.
	allocatePort func() (int, error)

	childTracker
	engineEnv
}

// NewVMExecutor creates an executor that runs each engine through command's
// vm subcommand, booting kernel extracted into kernelDir.
func NewVMExecutor(command string, kernel *vm.EmbeddedFile, kernelDir, vmStateDir string, models *MetalExecutor,
	logger *zap.SugaredLogger) *VMExecutor {
	return &VMExecutor{
		command:        command,
		kernel:         kernel,
		kernelDir:      kernelDir,
		vmStateDir:     vmStateDir,
		models:         models,
		logger:         logger,
		startupTimeout: DefaultLlamaServerStartupTimeout,
		allocatePort:   allocateLoopbackPort,
	}
}

// StartProcess downloads the model, extracts the guest kernel, spawns the VM,
// and blocks until the engine answers /health through it, it exits, or
// startupTimeout fires.
func (e *VMExecutor) StartProcess(ctx context.Context, config ExecutorConfig) (*ManagedProcess, error) {
	if config.VMEngine == nil {
		return nil, errors.New("the VM executor was given a service without a VM engine spec")
	}
	modelPath, err := e.models.ensureRecordedModel(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure model: %w", err)
	}
	kernelPath, err := e.kernel.EnsureExtracted(e.kernelDir)
	if err != nil {
		return nil, err
	}
	port, err := e.allocatePort()
	if err != nil {
		return nil, fmt.Errorf("failed to allocate port: %w", err)
	}

	engineArgs, warnings := config.VMEngine.Args(path.Join(enginecontainer.VMModelGuestDir, filepath.Base(modelPath)))
	for _, warning := range warnings {
		e.logger.Infow(warning.Error(), "namespace", config.Namespace, "name", config.Name)
	}
	listenAddress := net.JoinHostPort(bindHost(config), strconv.Itoa(port))
	args := e.commandLine(config, kernelPath, filepath.Dir(modelPath), listenAddress, engineArgs)
	e.logger.Infow("starting VM engine",
		"image", config.VMEngine.Image, "modelPath", modelPath, "listen", listenAddress,
		"cpus", config.VMEngine.CPUs, "memoryMiB", config.VMEngine.MemoryMiB, "metalGPU", config.VMEngine.MetalGPU)

	cmd := exec.Command(e.command, append([]string{vm.Command}, args...)...)
	// Its own process group, so launchd's termination of the agent's group does
	// not reach the VM and a restarted agent can adopt it (#2079); the agent's
	// stop path signals it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = e.childEnv()

	logPath := e.processLogPath(config.Namespace, config.Name)
	logFile, err := openEngineLog(vmLogName, logPath)
	if err != nil {
		return nil, err
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("failed to start the VM: %w", err)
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
		exit:      exit,
		logPath:   logPath,
	}

	if err := waitForChildHealthy(port, e.startupTimeout, exit.done); err != nil {
		if errors.Is(err, errChildExited) {
			// Already reaped: nothing to stop, and its PID may be reused.
			e.untrackChild(process.PID)
			return nil, withLogTail(
				fmt.Errorf("the VM %w (%s)", err, exit.status()), logPath)
		}
		if stopErr := e.StopProcess(process.PID); stopErr != nil {
			e.logger.Warnw("failed to stop unhealthy VM engine",
				"pid", process.PID, "port", port, "error", stopErr)
		}
		return nil, withLogTail(
			fmt.Errorf("VM engine failed health check after %s: %w", e.startupTimeout, err), logPath)
	}

	process.Healthy = true
	e.logger.Infow("VM engine ready", "pid", process.PID, "port", port)
	return process, nil
}

// StopProcess sends SIGTERM with a 10s grace period before SIGKILL, through
// the reaper for a VM this executor spawned. The vm subcommand stops the
// engine and the VM on SIGTERM and exits 143.
func (e *VMExecutor) StopProcess(pid int) error {
	return e.stopChild(pid)
}

// vmLogName names the per-process log of a VM: its host side, the guest
// console and the engine's output.
const vmLogName = "llmkube-vm"

// processLogPath returns the per-process log beside the native engines' logs
// in the model store.
func (e *VMExecutor) processLogPath(namespace, name string) string {
	return filepath.Join(e.models.modelStorePath, fmt.Sprintf("%s-%s-%s.log", vmLogName, namespace, name))
}

// commandLine is the vm subcommand's command line for one service. modelDir
// is the host directory holding the model file, shared read-only at
// enginecontainer.VMModelGuestDir.
func (e *VMExecutor) commandLine(config ExecutorConfig, kernelPath, modelDir, listenAddress string,
	engineArgs []string) []string {
	engine := config.VMEngine
	args := []string{
		"--image-store", filepath.Join(e.vmStateDir, "images"),
		"--state", filepath.Join(e.vmStateDir, "services", config.Namespace, config.Name),
		"--kernel", kernelPath,
		"--image", engine.Image,
		"--listen", listenAddress,
		"--guest-socket", enginecontainer.VMGuestSocketPath,
		"--read-only-share", modelDir + ":" + enginecontainer.VMModelGuestDir,
		"--hostname", config.Name,
		"--cpus", strconv.Itoa(engine.CPUs),
		"--memory-mib", strconv.Itoa(engine.MemoryMiB),
	}
	if engine.MetalGPU {
		args = append(args, "--metal-gpu")
	}
	for _, entry := range engine.Env {
		args = append(args, "--env", entry)
	}
	for _, arg := range engine.Command {
		args = append(args, "--command", arg)
	}
	return append(append(args, "--"), engineArgs...)
}
