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
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/api/resource"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/enginecontainer"
	"github.com/defilantech/llmkube/pkg/vm"
)

// Guest resources for a service whose spec.resources leaves them unset.
const (
	defaultVMCPUs        = 4
	defaultVMMemoryBytes = 4 << 30
)

// vmLoadMode is the llama.cpp load mode of a VM engine whose spec sets none:
// the model is read through virtiofs into the GPU's buffers instead of mapped,
// so the guest's memory does not have to hold the model file.
const vmLoadMode = "none"

// isVZExecutor reports whether the service's engine runs in a VM.
func isVZExecutor(isvc *inferencev1alpha1.InferenceService) bool {
	return isvc.Spec.Executor == inferencev1alpha1.ExecutorVZ
}

// VMEngineSpec is the engine container a spec.executor vz service runs:
// what a kubelet would run for the service's Pod, rendered by
// pkg/enginecontainer as the controller renders the Pod.
type VMEngineSpec struct {
	Image string
	// Command replaces the image's entrypoint; nil keeps it.
	Command []string
	// Env is NAME=VALUE entries added to the image's environment.
	Env       []string
	CPUs      int
	MemoryMiB int
	// MetalGPU attaches the Mac's Metal GPU to the VM.
	MetalGPU bool
	// Args renders the container's args for the model file's path inside
	// the VM; warnings name spec fields its extraArgs override.
	Args func(guestModelPath string) (args []string, warnings []error)
}

// vzExecutorRefusal returns why this agent cannot run the service in a VM,
// or "" when it can.
func (a *MetalAgent) vzExecutorRefusal(runtime string) string {
	if runtime != runtimeLlamaCPP && runtime != runtimeLlamaServer {
		return fmt.Sprintf("spec.executor %q runs runtime llamacpp only: runtime %q has no VM image yet; "+
			"set spec.runtime to llamacpp, or spec.executor to %q",
			inferencev1alpha1.ExecutorVZ, runtime, inferencev1alpha1.ExecutorNative)
	}
	if a.vmExecutor == nil {
		return a.vmUnavailable
	}
	return ""
}

// buildVMEngineSpec renders the engine container for a spec.executor vz
// service. The model path, the unix socket listener and the Metal GPU are
// what differ from the service's Pod: the model file's directory is mounted
// read-only at enginecontainer.VMModelGuestDir, the vm subcommand relays the
// engine's TCP port to the guest socket, and the GPU is the VM's virtio-gpu
// device.
func buildVMEngineSpec(isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model) (*VMEngineSpec, error) {
	cpus, memoryBytes, err := vmGuestResources(isvc)
	if err != nil {
		return nil, err
	}
	var env []string
	for _, e := range append(enginecontainer.HubOfflineEnv(isvc), isvc.Spec.Env...) {
		if e.ValueFrom != nil {
			return nil, fmt.Errorf("spec.env %s uses valueFrom, which spec.executor %q cannot resolve; set value instead",
				e.Name, inferencev1alpha1.ExecutorVZ)
		}
		env = append(env, e.Name+"="+e.Value)
	}
	image := isvc.Spec.Image
	if image == "" {
		image = enginecontainer.LlamaCppVMImage
	}
	metalGPU := model.Spec.Hardware != nil && model.Spec.Hardware.Accelerator == "metal"
	command, _ := enginecontainer.CommandAndArgs(isvc, nil, nil)
	return &VMEngineSpec{
		Image:     image,
		Command:   command,
		Env:       env,
		CPUs:      cpus,
		MemoryMiB: int(memoryBytes >> 20),
		MetalGPU:  metalGPU,
		Args: func(guestModelPath string) ([]string, []error) {
			gpu := enginecontainer.GPU{Present: metalGPU, Count: 1}
			args, warnings := enginecontainer.LlamaCppArgs(isvc, model, guestModelPath, "", "", gpu,
				enginecontainer.Listener{UnixSocketPath: enginecontainer.VMGuestSocketPath})
			_, args = enginecontainer.CommandAndArgs(isvc, nil, args)
			if !hasLoadModeExtraArg(args) {
				args = append(args, "--load-mode", vmLoadMode)
			}
			return args, warnings
		},
	}, nil
}

// vmGuestResources is the VM's CPU count and memory: spec.resources.cpu
// rounded up to whole CPUs and spec.resources.memory rounded up to MiB, or
// the defaults when unset.
func vmGuestResources(isvc *inferencev1alpha1.InferenceService) (cpus int, memoryBytes uint64, err error) {
	cpus, memoryBytes = defaultVMCPUs, defaultVMMemoryBytes
	res := isvc.Spec.Resources
	if res == nil {
		return cpus, memoryBytes, nil
	}
	if res.CPU != "" {
		q, err := resource.ParseQuantity(res.CPU)
		if err != nil || q.Sign() <= 0 {
			return 0, 0, fmt.Errorf("spec.resources.cpu %q is not a positive quantity", res.CPU)
		}
		cpus = int((q.MilliValue() + 999) / 1000)
	}
	if res.Memory != "" {
		q, err := resource.ParseQuantity(res.Memory)
		if err != nil || q.Sign() <= 0 {
			return 0, 0, fmt.Errorf("spec.resources.memory %q is not a positive quantity", res.Memory)
		}
		const mib = 1 << 20
		memoryBytes = (uint64(q.Value()) + mib - 1) / mib * mib //nolint:gosec // G115: q.Sign() > 0 checked above
	}
	return cpus, memoryBytes, nil
}

// withVMGuestMemory adds a spec.executor vz service's guest memory to its
// estimate. The estimate itself stays the host-side charge: in a VM the
// weights and KV cache are GPU blobs the host allocates, as for a native
// engine. The guest memory holds the image's root filesystem too (pkg/vm
// boots it as an initramfs). A spec whose resources do not parse adds
// nothing here; the start refuses it before it is admitted.
func withVMGuestMemory(estimate MemoryEstimate, isvc *inferencev1alpha1.InferenceService) MemoryEstimate {
	if !isVZExecutor(isvc) {
		return estimate
	}
	if _, memoryBytes, err := vmGuestResources(isvc); err == nil {
		estimate.VMGuestBytes = memoryBytes
		estimate.TotalBytes += estimate.VMGuestBytes
	}
	return estimate
}

// vzExperimentalRefusal is why a service with spec.executor vz is refused by
// an agent started without --enable-experimental-vz.
const vzExperimentalRefusal = "spec.executor vz is experimental: start the metal-agent with --enable-experimental-vz"

// buildVMExecutor registers the VM executor when --enable-experimental-vz is
// set and this agent carries the guest kernel (pkg/vm), and otherwise
// records why the vz executor is unavailable.
func (a *MetalAgent) buildVMExecutor() {
	if !a.config.EnableExperimentalVZ {
		a.vmUnavailable = vzExperimentalRefusal
		return
	}
	kernel, err := a.guestKernel()
	if err != nil {
		a.vmUnavailable = err.Error()
		a.logger.Warnw("vz executor unavailable", "reason", a.vmUnavailable)
		return
	}
	command, err := a.vmCommand()
	if err != nil {
		a.vmUnavailable = fmt.Sprintf("the agent's own executable is not resolved: %v", err)
		a.logger.Warnw("vz executor unavailable", "reason", a.vmUnavailable)
		return
	}
	stateDir, err := resolveStateDir(a.config.StateDir, a.home)
	if err != nil {
		a.vmUnavailable = fmt.Sprintf("the agent's state directory is not resolved: %v", err)
		a.logger.Warnw("vz executor unavailable", "reason", a.vmUnavailable)
		return
	}
	kernelDir := filepath.Join(stateDir, "bin")
	vmExec := NewVMExecutor(command, kernel, kernelDir, filepath.Join(stateDir, "vm"),
		a.newModelFetcher(), a.logger.With("subsystem", "executor"))
	if a.config.LlamaServerStartupTimeout > 0 {
		vmExec.startupTimeout = a.config.LlamaServerStartupTimeout
	}
	vmExec.SetEngineEnvPassthrough(a.config.EngineEnvPassthrough)
	a.vmExecutor = vmExec
	a.vmKernelDir = kernelDir
	a.vmKernel = kernel
	a.logger.Infow("experimental vz executor available", "kernel", kernel.SHA256)
}

// agentExecutable is this process's executable with symlinks resolved, so a
// VM child runs the same binary even after a Homebrew upgrade relinks it.
func agentExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// removeStaleVMKernels deletes guest kernels an earlier agent version
// extracted.
func (a *MetalAgent) removeStaleVMKernels() {
	if a.vmKernel == nil {
		return
	}
	for _, err := range vm.RemoveStaleKernels(a.vmKernelDir, a.vmKernel) {
		a.logger.Warnw("failed to remove a stale VM guest kernel", "error", err)
	}
}
