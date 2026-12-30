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
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/controller"
	"github.com/defilantech/llmkube/pkg/enginecontainer"
	"github.com/defilantech/llmkube/pkg/vm"
)

// vmISVC is the service "svc" with spec.executor vz.
func vmISVC() *inferencev1alpha1.InferenceService {
	isvc := refusalISVC("svc")
	isvc.Spec.Executor = inferencev1alpha1.ExecutorVZ
	return isvc
}

func TestBuildVMEngineSpec_Defaults(t *testing.T) {
	spec, err := buildVMEngineSpec(vmISVC(), refusalModel())
	if err != nil {
		t.Fatalf("buildVMEngineSpec: %v", err)
	}
	if spec.Image != enginecontainer.LlamaCppVMImage || spec.Command != nil || spec.Env != nil ||
		spec.CPUs != defaultVMCPUs || spec.MemoryMiB != defaultVMMemoryBytes>>20 || !spec.MetalGPU {
		t.Errorf("spec = %+v, want the mtlv image, the image entrypoint, no env, default resources, the Metal GPU", spec)
	}
	args, _ := spec.Args("/models/m.gguf")
	want := []string{"--model", "/models/m.gguf", "--host", enginecontainer.VMGuestSocketPath,
		"--alias", refusalModelName, "--n-gpu-layers", "99", "--metrics", "--load-mode", vmLoadMode}
	if !slices.Equal(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

// TestBuildVMEngineSpec_KeepsTheServicesLoadMode: a load mode in extraArgs
// replaces the VM's default instead of colliding with it.
func TestBuildVMEngineSpec_KeepsTheServicesLoadMode(t *testing.T) {
	isvc := vmISVC()
	isvc.Spec.ExtraArgs = []string{"-lm", "mmap"}
	spec, err := buildVMEngineSpec(isvc, refusalModel())
	if err != nil {
		t.Fatalf("buildVMEngineSpec: %v", err)
	}
	args, _ := spec.Args("/models/m.gguf")
	if slices.Contains(args, "--load-mode") || !slices.Contains(args, "-lm") {
		t.Errorf("args = %v, want the service's -lm mmap and no default --load-mode", args)
	}
}

func TestBuildVMEngineSpec_FromSpec(t *testing.T) {
	isvc := vmISVC()
	isvc.Spec.Image = "registry.example/llama:mine"
	isvc.Spec.Command = []string{"/app/llama-server"}
	isvc.Spec.HubOffline = ptr.To(true)
	isvc.Spec.Env = []corev1.EnvVar{{Name: "GGML_METAL_LOG", Value: "1"}}
	isvc.Spec.Resources = &inferencev1alpha1.InferenceResourceRequirements{CPU: "2500m", Memory: "3Gi"}

	spec, err := buildVMEngineSpec(isvc, refusalModel())
	if err != nil {
		t.Fatalf("buildVMEngineSpec: %v", err)
	}
	if spec.Image != "registry.example/llama:mine" || !slices.Equal(spec.Command, []string{"/app/llama-server"}) {
		t.Errorf("image %q command %v, want spec.image and spec.command", spec.Image, spec.Command)
	}
	wantEnv := []string{"HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1", "GGML_METAL_LOG=1"}
	if !slices.Equal(spec.Env, wantEnv) {
		t.Errorf("env = %v, want %v (hubOffline env, then spec.env, as in the Pod)", spec.Env, wantEnv)
	}
	if spec.CPUs != 3 || spec.MemoryMiB != 3072 {
		t.Errorf("cpus %d memoryMiB %d, want 3 (2500m rounded up) and 3072", spec.CPUs, spec.MemoryMiB)
	}
}

func TestBuildVMEngineSpec_RefusesWhatAVMCannotResolve(t *testing.T) {
	valueFrom := vmISVC()
	valueFrom.Spec.Env = []corev1.EnvVar{{Name: "HF_TOKEN", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{Key: "token"}}}}
	badCPU := vmISVC()
	badCPU.Spec.Resources = &inferencev1alpha1.InferenceResourceRequirements{CPU: "lots"}
	for name, tc := range map[string]struct {
		isvc *inferencev1alpha1.InferenceService
		want string
	}{
		"env valueFrom":   {valueFrom, "spec.env HF_TOKEN uses valueFrom"},
		"unparseable cpu": {badCPU, `spec.resources.cpu "lots"`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := buildVMEngineSpec(tc.isvc, refusalModel()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("buildVMEngineSpec error = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestVMEngineArgsAreThePodArgs is the single-source guard: a VM runs the
// args the controller renders into the service's Pod, the listener and the
// VM's load mode aside.
func TestVMEngineArgsAreThePodArgs(t *testing.T) {
	isvc := vmISVC()
	isvc.Spec.ContextSize = ptr.To[int32](16384)
	isvc.Spec.ParallelSlots = ptr.To[int32](2)
	isvc.Spec.FlashAttention = ptr.To(true)
	isvc.Spec.CacheTypeCustomK = "turbo3"
	isvc.Spec.Mode = inferencev1alpha1.ServingModeEmbedding
	isvc.Spec.SpeculativeDecoding = &inferencev1alpha1.SpeculativeDecodingSpec{Type: "ngram-cache"}
	isvc.Spec.ExtraArgs = []string{"--seed", "7"}
	model := refusalModel()
	model.Spec.Hardware.GPU = &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1}

	spec, err := buildVMEngineSpec(isvc, model)
	if err != nil {
		t.Fatalf("buildVMEngineSpec: %v", err)
	}
	vmArgs, _ := spec.Args("/models/m.gguf")
	podArgs := (&controller.LlamaCppBackend{}).BuildArgs(isvc, model, "/models/m.gguf", "", 8080)

	listener := func(args []string, flags ...string) []string {
		var out []string
		for i := 0; i < len(args); i++ {
			if slices.Contains(flags, args[i]) {
				i++
				continue
			}
			out = append(out, args[i])
		}
		return out
	}
	if i := slices.Index(vmArgs, "--load-mode"); i < 0 || i+1 >= len(vmArgs) || vmArgs[i+1] != vmLoadMode {
		t.Errorf("VM args %v lack --load-mode %s", vmArgs, vmLoadMode)
	}
	got, want := listener(vmArgs, "--host", "--load-mode"), listener(podArgs, "--host", "--port")
	if !slices.Equal(got, want) {
		t.Fatalf("VM args without the listener:\n%v\nPod args without the listener:\n%v", got, want)
	}
}

func TestWithVMGuestMemory(t *testing.T) {
	native := MemoryEstimate{TotalBytes: 5 << 30}
	if got := withVMGuestMemory(native, refusalISVC("svc")); got != native {
		t.Errorf("native estimate = %+v, want it unchanged", got)
	}
	isvc := vmISVC()
	isvc.Spec.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: "3Gi"}
	got := withVMGuestMemory(native, isvc)
	if want := uint64(3 << 30); got.VMGuestBytes != want || got.TotalBytes != 5<<30+want {
		t.Errorf("VM estimate = %+v, want guest %d on top of the host-side 5 GiB", got, want)
	}
}

// vmRoutingFixture is refusalFixture with a recording VM executor.
func vmRoutingFixture(t *testing.T,
	isvc *inferencev1alpha1.InferenceService) (*MetalAgent, *recordingExecutor, *recordingExecutor) {
	t.Helper()
	a, llama, _ := refusalFixture(t, MetalAgentConfig{}, isvc, refusalModel())
	vmExec := &recordingExecutor{}
	a.vmExecutor = vmExec
	return a, llama, vmExec
}

func TestEnsureProcess_VZExecutorRunsOnTheVMExecutor(t *testing.T) {
	isvc := vmISVC()
	a, llama, vmExec := vmRoutingFixture(t, isvc)

	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	if vmExec.starts != 1 || llama.starts != 0 {
		t.Fatalf("starts: VM executor %d, llama.cpp executor %d; want the VM executor only", vmExec.starts, llama.starts)
	}
	if vmExec.lastCfg.VMEngine == nil || vmExec.lastCfg.VMEngine.Image != enginecontainer.LlamaCppVMImage {
		t.Errorf("VM engine spec = %+v, want the service's container", vmExec.lastCfg.VMEngine)
	}
	proc := a.processes["default/svc"]
	if proc == nil || proc.Executor != inferencev1alpha1.ExecutorVZ {
		t.Fatalf("process = %+v, want one recorded with executor vz", proc)
	}

	if err := a.stopManagedProcess(context.Background(), proc, true); err != nil {
		t.Fatalf("stopManagedProcess: %v", err)
	}
	if !slices.Equal(vmExec.stopped, []int{proc.PID}) || len(llama.stopped) != 0 {
		t.Errorf("stopped: VM executor %v, llama.cpp executor %v; want the VM executor to stop pid %d",
			vmExec.stopped, llama.stopped, proc.PID)
	}
}

func TestEnsureProcess_NativeExecutorStaysNative(t *testing.T) {
	isvc := refusalISVC("svc")
	isvc.Spec.Executor = inferencev1alpha1.ExecutorNative
	a, llama, vmExec := vmRoutingFixture(t, isvc)

	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	if llama.starts != 1 || vmExec.starts != 0 || llama.lastCfg.VMEngine != nil {
		t.Fatalf("starts: llama.cpp executor %d, VM executor %d, VMEngine %v; want a native start",
			llama.starts, vmExec.starts, llama.lastCfg.VMEngine)
	}
}

func TestEnsureProcess_VZExecutorRefusals(t *testing.T) {
	cases := []struct {
		name    string
		runtime string
		noVM    bool
		want    string
	}{
		{name: "an agent started without --enable-experimental-vz", runtime: runtimeLlamaCPP, noVM: true,
			want: "--enable-experimental-vz"},
		{name: "a runtime without a VM image", runtime: runtimeOllama, want: `runtime "ollama" has no VM image yet`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := vmISVC()
			isvc.Spec.Runtime = tc.runtime
			a, llama, vmExec := vmRoutingFixture(t, isvc)
			a.executors[runtimeOllama] = llama
			if tc.noVM {
				a.vmExecutor = nil
				a.buildVMExecutor()
			}

			err := a.ensureProcess(context.Background(), isvc)
			if err == nil || !strings.Contains(err.Error(), EventReasonExecutorNotAvailable) {
				t.Fatalf("ensureProcess error = %v, want %s", err, EventReasonExecutorNotAvailable)
			}
			if llama.starts != 0 || vmExec.starts != 0 {
				t.Errorf("starts: native %d, VM %d; want none", llama.starts, vmExec.starts)
			}
			got := &inferencev1alpha1.InferenceService{}
			if gErr := a.config.K8sClient.Get(context.Background(),
				types.NamespacedName{Name: "svc", Namespace: "default"}, got); gErr != nil {
				t.Fatalf("get InferenceService: %v", gErr)
			}
			if got.Status.SchedulingStatus != EventReasonExecutorNotAvailable ||
				!strings.Contains(got.Status.SchedulingMessage, tc.want) {
				t.Errorf("status = %q %q, want %s naming %q", got.Status.SchedulingStatus,
					got.Status.SchedulingMessage, EventReasonExecutorNotAvailable, tc.want)
			}
		})
	}
}

// TestBuildVMExecutor_RequiresExperimentalFlag: without
// --enable-experimental-vz there is no executor, and the refusal names the
// flag.
func TestBuildVMExecutor_RequiresExperimentalFlag(t *testing.T) {
	a, _, _ := refusalFixture(t, MetalAgentConfig{StateDir: t.TempDir()})
	a.buildVMExecutor()
	if a.vmExecutor != nil || a.vzExecutorRefusal(runtimeLlamaCPP) != vzExperimentalRefusal {
		t.Fatalf("executor %v, refusal %q; want none and %q", a.vmExecutor, a.vzExecutorRefusal(runtimeLlamaCPP),
			vzExperimentalRefusal)
	}
}

// TestBuildVMExecutor_WithoutEmbeddedKernel is the stub build (no
// llmkube_vm_embed tag), which every test binary is: no executor, and the
// refusal says the agent was built without the guest kernel and init.
func TestBuildVMExecutor_WithoutEmbeddedKernel(t *testing.T) {
	a, _, _ := refusalFixture(t, MetalAgentConfig{StateDir: t.TempDir(), EnableExperimentalVZ: true})
	a.buildVMExecutor()
	if a.vmExecutor != nil || a.vzExecutorRefusal(runtimeLlamaCPP) != vm.ErrNotEmbedded.Error() {
		t.Fatalf("executor %v, refusal %q; want none and %q", a.vmExecutor, a.vzExecutorRefusal(runtimeLlamaCPP),
			vm.ErrNotEmbedded)
	}
}

func TestBuildVMExecutor_WithEmbeddedKernel(t *testing.T) {
	stateDir := t.TempDir()
	a, _, _ := refusalFixture(t, MetalAgentConfig{StateDir: stateDir, EnableExperimentalVZ: true})
	command, kernel := fakeVMCommand(t, "exec sleep 60\n")
	a.guestKernel = func() (*vm.EmbeddedFile, error) { return kernel, nil }
	a.vmCommand = func() (string, error) { return command, nil }
	a.buildVMExecutor()
	executor, ok := a.vmExecutor.(*VMExecutor)
	if !ok || executor.command != command || executor.kernel != kernel ||
		executor.kernelDir != filepath.Join(stateDir, "bin") || executor.vmStateDir != filepath.Join(stateDir, "vm") {
		t.Fatalf("executor %+v, want one running %s, extracting the kernel to <state-dir>/bin with its VMs under "+
			"<state-dir>/vm", a.vmExecutor, command)
	}
}

func TestComputeSpecHash_VMFields(t *testing.T) {
	native := refusalISVC("svc")
	withImage := native.DeepCopy()
	withImage.Spec.Image = "registry.example/llama:mine"
	if computeSpecHash(native) != computeSpecHash(withImage) {
		t.Error("spec.image changed a native engine's hash; it would restart engines that do not read it")
	}
	nativeExecutor := native.DeepCopy()
	nativeExecutor.Spec.Executor = inferencev1alpha1.ExecutorNative
	if computeSpecHash(native) != computeSpecHash(nativeExecutor) {
		t.Error("the schema default executor native changed a native engine's hash; the upgrade would restart every engine")
	}
	vmService := vmISVC()
	if computeSpecHash(native) == computeSpecHash(vmService) {
		t.Error("switching to executor vz does not change the hash; the native engine would keep running")
	}
}

// TestComputeSpecHash_CoversEveryVMEngineField is the VM half of
// TestComputeSpecHash_CoversEveryExecutorConfigField: set each spec field of a
// VM service in turn, and whenever the engine container it renders differs,
// the hash must differ too.
func TestComputeSpecHash_CoversEveryVMEngineField(t *testing.T) {
	model := refusalModel()
	type renderedEngine struct {
		Spec VMEngineSpec
		Args []string
		Err  string
	}
	render := func(isvc *inferencev1alpha1.InferenceService) renderedEngine {
		spec, err := buildVMEngineSpec(isvc, model)
		if err != nil {
			return renderedEngine{Err: err.Error()}
		}
		args, _ := spec.Args("/models/m.gguf")
		spec.Args = nil
		return renderedEngine{Spec: *spec, Args: args}
	}
	base := vmISVC()
	baseEngine, baseHash := render(base), computeSpecHash(base)

	specType := reflect.TypeOf(inferencev1alpha1.InferenceServiceSpec{})
	for i := range specType.NumField() {
		field := specType.Field(i)
		mut := base.DeepCopy()
		if !setNonZero(reflect.ValueOf(&mut.Spec).Elem().Field(i)) {
			continue
		}
		if field.Name == "Executor" {
			continue
		}
		if reflect.DeepEqual(baseEngine, render(mut)) {
			continue
		}
		if computeSpecHash(mut) == baseHash {
			t.Errorf("spec.%s changes a VM engine's container but not the spec hash: add it to vmSpecHash", field.Name)
		}
	}
}

// TestVZExecutorChargesGuestMemory: a VM service's admission charge, and the
// re-estimate an adopted engine gets, is the native engine's plus the VM's
// guest memory.
func TestVZExecutorChargesGuestMemory(t *testing.T) {
	model := refusalModel()
	model.Status.Size = "4.0 GiB"
	guest := uint64(3 << 30)
	charge := func(isvc *inferencev1alpha1.InferenceService) (admitted, reestimated uint64) {
		t.Helper()
		a, _, _ := refusalFixture(t, MetalAgentConfig{}, isvc, model)
		a.vmExecutor = &recordingExecutor{}
		if err := a.ensureProcess(context.Background(), isvc); err != nil {
			t.Fatalf("ensureProcess: %v", err)
		}
		estimate, _, err := a.admissionEstimate(context.Background(), isvc, model)
		if err != nil {
			t.Fatalf("admissionEstimate: %v", err)
		}
		return a.processes["default/svc"].AdmittedBytes, estimate.TotalBytes
	}
	vmService := vmISVC()
	vmService.Spec.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: "3Gi"}
	nativeAdmitted, nativeEstimate := charge(refusalISVC("svc"))
	vmAdmitted, vmEstimate := charge(vmService)
	if nativeAdmitted == 0 || vmAdmitted != nativeAdmitted+guest {
		t.Errorf("admitted: native %d, VM %d; want the VM to add %d", nativeAdmitted, vmAdmitted, guest)
	}
	if vmEstimate != nativeEstimate+guest {
		t.Errorf("re-estimate: native %d, VM %d; want the VM to add %d", nativeEstimate, vmEstimate, guest)
	}
}
