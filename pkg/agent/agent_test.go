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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const Q8_0 = "q8_0"

func newTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(s)
	_ = corev1.AddToScheme(s)
	_ = discoveryv1.AddToScheme(s)
	return s
}

func newNopLogger() *zap.SugaredLogger {
	return zap.NewNop().Sugar()
}

func TestNewMetalAgent(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	config := MetalAgentConfig{
		K8sClient:      k8sClient,
		Namespace:      "test-ns",
		ModelStorePath: "/tmp/test-models",
		LlamaServerBin: "/usr/local/bin/llama-server",
		Port:           9090,
	}

	agent := NewMetalAgent(config)

	if agent == nil {
		t.Fatal("NewMetalAgent returned nil")
	}
	if agent.config.Namespace != "test-ns" {
		t.Errorf("Namespace = %q, want %q", agent.config.Namespace, "test-ns")
	}
	if agent.config.ModelStorePath != "/tmp/test-models" {
		t.Errorf("ModelStorePath = %q, want %q", agent.config.ModelStorePath, "/tmp/test-models")
	}
	if agent.config.LlamaServerBin != "/usr/local/bin/llama-server" {
		t.Errorf("LlamaServerBin = %q, want %q", agent.config.LlamaServerBin, "/usr/local/bin/llama-server")
	}
	if agent.config.Port != 9090 {
		t.Errorf("Port = %d, want %d", agent.config.Port, 9090)
	}
	if agent.processes == nil {
		t.Error("processes map is nil, want initialized map")
	}
	if len(agent.processes) != 0 {
		t.Errorf("processes map has %d entries, want 0", len(agent.processes))
	}
}

// TestBuildExecutors_RegistersLlamaCppAlias verifies the llama.cpp executor is
// reachable under BOTH the canonical CRD runtime value "llamacpp" and the
// historical "llama-server" key, and that they are the same executor (#784).
// Before the fix only "llama-server" was registered, so a CR with
// spec.runtime: llamacpp failed with "no executor registered".
func TestBuildExecutors_RegistersLlamaCppAlias(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient:      k8sClient,
		Namespace:      "test-ns",
		ModelStorePath: "/tmp/test-models",
		LlamaServerBin: "/usr/local/bin/llama-server",
	})

	agent.buildExecutors()

	llamaServer, ok := agent.executors[runtimeLlamaServer]
	if !ok || llamaServer == nil {
		t.Fatalf("executors[%q] not registered", runtimeLlamaServer)
	}
	llamacpp, ok := agent.executors[runtimeLlamaCPP]
	if !ok || llamacpp == nil {
		t.Fatalf("executors[%q] not registered (regression #784)", runtimeLlamaCPP)
	}
	if llamacpp != llamaServer {
		t.Errorf("executors[%q] and executors[%q] must be the same llama.cpp executor",
			runtimeLlamaCPP, runtimeLlamaServer)
	}
}

// TestMetalAgentServesCRDLlamaCppRuntime is a producer->consumer contract test
// for the #784 regression. The InferenceService CRD accepts "llamacpp" in its
// spec.runtime enum (api/v1alpha1/inferenceservice_types.go), and CRs written
// before the #525 fix carry it persisted from the old CRD default. The
// in-cluster controller treats it as the canonical llama.cpp runtime
// (resolveBackend's default). A
// default metal-agent — only a llama-server binary configured, as on a real Mac
// — must therefore resolve AND register an executor for the literal CRD value
// "llamacpp", or every default-runtime CR fails to serve with "no executor
// registered for runtime". The literal is intentional and must NOT be replaced
// with the runtimeLlamaCPP constant: pinning to the CRD's external contract
// value is what catches the agent's own constant drifting away from the CRD
// (the exact failure mode of #784, where the agent keyed on "llama-server"
// while every CR used "llamacpp").
func TestMetalAgentServesCRDLlamaCppRuntime(t *testing.T) {
	const crdDefaultRuntime = "llamacpp" // the CRD enum's canonical llama.cpp value

	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient:      k8sClient,
		ModelStorePath: "/tmp/test-models",
		LlamaServerBin: "/usr/local/bin/llama-server",
	})
	agent.buildExecutors()

	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{Runtime: crdDefaultRuntime},
	}
	resolved := agent.resolveRuntime(isvc)
	if resolved != crdDefaultRuntime {
		t.Fatalf("resolveRuntime(%q) = %q, want the value unchanged", crdDefaultRuntime, resolved)
	}
	if _, ok := agent.executors[resolved]; !ok {
		t.Fatalf("CRD default runtime %q does not resolve to a registered metal-agent "+
			"executor (regression #784)", crdDefaultRuntime)
	}
}

func TestHealthCheck_Empty(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient})
	health := agent.HealthCheck()

	if len(health) != 0 {
		t.Errorf("HealthCheck returned %d entries, want 0 for new agent", len(health))
	}
}

func TestHealthCheck_WithProcesses(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient})
	agent.processes["default/model-a"] = &ManagedProcess{
		Name:    "model-a",
		Healthy: true,
	}
	agent.processes["default/model-b"] = &ManagedProcess{
		Name:    "model-b",
		Healthy: false,
	}

	health := agent.HealthCheck()

	if len(health) != 2 {
		t.Fatalf("HealthCheck returned %d entries, want 2", len(health))
	}
	if !health["default/model-a"] {
		t.Error("model-a should be healthy")
	}
	if health["default/model-b"] {
		t.Error("model-b should be unhealthy")
	}
}

func TestHandleEvent_DeleteNonExistent(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())

	event := InferenceServiceEvent{
		Type: EventTypeDeleted,
		InferenceService: &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "nonexistent",
				Namespace: "default",
			},
		},
	}

	err := agent.handleEvent(context.Background(), event)
	if err != nil {
		t.Errorf("handleEvent(delete non-existent) returned error: %v", err)
	}
}

func TestHandleEvent_CreateMissingModel(t *testing.T) {
	scheme := newTestScheme()
	// No Model objects in the fake client
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient:      k8sClient,
		Namespace:      "default",
		ModelStorePath: "/tmp/models",
		LlamaServerBin: "/fake/llama-server",
	})
	agent.watcher = NewInferenceServiceWatcher(k8sClient, "default", newNopLogger())
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	event := InferenceServiceEvent{
		Type: EventTypeCreated,
		InferenceService: &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-isvc",
				Namespace: "default",
			},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "missing-model",
			},
		},
	}

	err := agent.handleEvent(context.Background(), event)
	if err == nil {
		t.Error("handleEvent(create with missing model) should return error")
	}
}

func TestShutdown_NoProcesses(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())

	err := agent.Shutdown(context.Background())
	if err != nil {
		t.Errorf("Shutdown with no processes returned error: %v", err)
	}
}

func TestReportHealthServerExit(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient})

	t.Run("nil err is no-op", func(t *testing.T) {
		ch := make(chan error, 1)
		agent.reportHealthServerExit(context.Background(), nil, ch)
		select {
		case got := <-ch:
			t.Errorf("unexpected fatal signal: %v", got)
		default:
		}
	})

	t.Run("ctx cancelled is no-op", func(t *testing.T) {
		ch := make(chan error, 1)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		agent.reportHealthServerExit(ctx, errors.New("listener died"), ch)
		select {
		case got := <-ch:
			t.Errorf("unexpected fatal signal during shutdown: %v", got)
		default:
		}
	})

	t.Run("real error pushes fatal", func(t *testing.T) {
		ch := make(chan error, 1)
		runErr := errors.New("listener died")
		agent.reportHealthServerExit(context.Background(), runErr, ch)
		select {
		case got := <-ch:
			if !errors.Is(got, runErr) {
				t.Errorf("fatal err = %v, want wrap of %v", got, runErr)
			}
		case <-time.After(100 * time.Millisecond):
			t.Error("expected fatal signal but channel was empty")
		}
	})

	t.Run("non-blocking when channel is full", func(t *testing.T) {
		// fatalErrChan in production is buffered for 2; if both slots are
		// already taken (e.g., watcher fatal already in flight) we must not
		// block forever. The select{default} branch is what guarantees this.
		ch := make(chan error, 1)
		ch <- errors.New("prior fatal")
		done := make(chan struct{})
		go func() {
			agent.reportHealthServerExit(context.Background(), errors.New("listener died"), ch)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Error("reportHealthServerExit blocked when channel was full")
		}
	})
}

func TestMaybeStartApplePowerSampler_DisabledByDefault(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	a := NewMetalAgent(MetalAgentConfig{
		K8sClient: k8sClient,
		Logger:    newNopLogger(),
		// ApplePowerEnabled defaults false
	})

	got := a.maybeStartApplePowerSampler(context.Background())
	if got != nil {
		t.Errorf("expected nil sampler when ApplePowerEnabled=false, got %#v", got)
	}
}

func TestMaybeStartApplePowerSampler_Enabled_LaunchesViaFactory(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	// Swap the factory for a stub that records its construction arguments and
	// returns a sampler whose Run() signals it executed. The whole point of
	// the helper is the wiring between MetalAgentConfig and NewApplePowerSampler;
	// we exercise that wiring deterministically without forking powermetrics.
	origFactory := applePowerSamplerFactory
	t.Cleanup(func() { applePowerSamplerFactory = origFactory })

	type call struct {
		bin      string
		interval time.Duration
	}
	var got call
	ranCh := make(chan struct{}, 1)
	stub := &fakeApplePowerRunner{onRun: func(context.Context) {
		select {
		case ranCh <- struct{}{}:
		default:
		}
	}}
	applePowerSamplerFactory = func(bin string, interval time.Duration, _ *zap.SugaredLogger) applePowerRunner {
		got = call{bin: bin, interval: interval}
		return stub
	}

	a := NewMetalAgent(MetalAgentConfig{
		K8sClient:          k8sClient,
		Logger:             newNopLogger(),
		ApplePowerEnabled:  true,
		ApplePowerInterval: 2 * time.Second,
		PowermetricsBin:    "/usr/bin/powermetrics",
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := a.maybeStartApplePowerSampler(ctx)

	if returned != stub {
		t.Errorf("expected helper to return the constructed sampler, got %#v", returned)
	}
	if got.bin != "/usr/bin/powermetrics" {
		t.Errorf("factory bin = %q, want %q", got.bin, "/usr/bin/powermetrics")
	}
	if got.interval != 2*time.Second {
		t.Errorf("factory interval = %v, want %v", got.interval, 2*time.Second)
	}

	// Also verify Run was actually invoked by the goroutine — without this
	// check the helper could silently regress to building the sampler but
	// never starting it, and the missing power data would only surface in
	// production.
	select {
	case <-ranCh:
	case <-time.After(time.Second):
		t.Error("sampler.Run was never invoked")
	}
}

// fakeApplePowerRunner is a deterministic stand-in for ApplePowerSampler in
// tests. The real sampler shells out to sudo and would fail or hang in CI; the
// fake just records that Run was called.
type fakeApplePowerRunner struct {
	onRun func(context.Context)
}

func (f *fakeApplePowerRunner) Run(ctx context.Context) {
	if f.onRun != nil {
		f.onRun(ctx)
	}
}

func TestServedModelName(t *testing.T) {
	tests := []struct {
		name      string
		modelRef  string
		modelName string
		want      string
	}{
		{"modelRef wins", "qwen2.5-0.5b-instruct", "model-cr", "qwen2.5-0.5b-instruct"},
		{"falls back to the Model name", "", "qwen2-5-0-5b", "qwen2-5-0-5b"},
		{"empty when neither is set", "", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: tc.modelRef},
			}
			var model *inferencev1alpha1.Model
			if tc.modelName != "" {
				model = &inferencev1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Name: tc.modelName}}
			}
			if got := servedModelName(isvc, model); got != tc.want {
				t.Errorf("servedModelName = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestServedModelName covers the derivation in isolation; this pins that the
// production buildExecutorConfig actually feeds it into ExecutorConfig. The
// parity test builds its ExecutorConfig from a test-local mirror
// (buildExecutorConfigForTest), so reverting this wiring would otherwise pass
// every test in the package.
func TestBuildExecutorConfigServedModelName(t *testing.T) {
	model := &inferencev1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Name: "model-cr"}}
	tests := []struct {
		name     string
		modelRef string
		want     string
	}{
		{"from modelRef", "qwen2-5-0-5b", "qwen2-5-0-5b"},
		{"falls back to the Model name", "", "model-cr"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: tc.modelRef},
			}
			cfg := buildExecutorConfig(isvc, model, executorBaseConfig{})
			if cfg.ServedModelName != tc.want {
				t.Errorf("buildExecutorConfig ServedModelName = %q, want %q", cfg.ServedModelName, tc.want)
			}
		})
	}
}

func TestDeleteProcess_StopFailureStillUnregistersEndpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	// Labeled as agent-owned: this Service/EndpointSlice models the agent's
	// own prior registration for the process being deleted below.
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model",
			Namespace: "default",
			Labels:    map[string]string{managedByLabel: managedByValue},
		},
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model",
			Namespace: "default",
			Labels:    map[string]string{managedByLabel: managedByValue},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(svc, slice).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")
	agent.processes["default/test-model"] = &ManagedProcess{
		Name:      "test-model",
		Namespace: "default",
		PID:       -99999, // invalid PID forces StopProcess error
	}

	err := agent.deleteProcess(context.Background(), "default/test-model")
	if err == nil {
		t.Fatal("deleteProcess should return error when StopProcess fails")
	}

	if _, exists := agent.processes["default/test-model"]; exists {
		t.Fatal("process entry should be removed from map")
	}

	err = k8sClient.Get(context.Background(), types.NamespacedName{
		Name:      "test-model",
		Namespace: "default",
	}, &corev1.Service{})
	if err == nil {
		t.Fatal("service should be deleted even when StopProcess fails")
	}

	err = k8sClient.Get(context.Background(), types.NamespacedName{
		Name:      "test-model",
		Namespace: "default",
	}, &discoveryv1.EndpointSlice{})
	if err == nil {
		t.Fatal("endpointslice should be deleted even when StopProcess fails")
	}
}

func TestComputeSpecHash_StableForSameSpec(t *testing.T) {
	ctx := int32(65536)
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:    "test-model",
			ContextSize: &ctx,
		},
	}
	h1 := computeSpecHash(isvc)
	h2 := computeSpecHash(isvc)
	if h1 != h2 {
		t.Errorf("hash should be stable across calls with same input: %s vs %s", h1, h2)
	}
	if h1 == "" {
		t.Error("hash should not be empty for valid spec")
	}
}

func TestComputeSpecHash_ChangesWithContextSize(t *testing.T) {
	ctx1 := int32(65536)
	ctx2 := int32(131072)
	a := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m", ContextSize: &ctx1},
	}
	b := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m", ContextSize: &ctx2},
	}
	if computeSpecHash(a) == computeSpecHash(b) {
		t.Error("hash should differ when contextSize changes")
	}
}

func TestComputeSpecHash_ChangesWithCacheTypeCustom(t *testing.T) {
	a := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m"}}
	b := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m", CacheTypeCustomK: "turbo3"},
	}
	if computeSpecHash(a) == computeSpecHash(b) {
		t.Error("hash should differ when cacheTypeCustomK is set (added in #351, used by runtime arg builder)")
	}
}

func TestComputeSpecHash_ChangesWithExtraArgs(t *testing.T) {
	a := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m"}}
	b := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:  "m",
			ExtraArgs: []string{"--cache-type-k", "turbo3"},
		},
	}
	if computeSpecHash(a) == computeSpecHash(b) {
		t.Error("hash should differ when extraArgs is set")
	}
}

// TestComputeSpecHash_ChangesWithSuspend guards the change-detection snapshot
// (#1251): flipping spec.suspend must change the hash so ensureProcess's
// spec-drift check (line ~813) notices and re-evaluates the desired state —
// otherwise a suspend->resume flip on an unhealthy/matching-hash process
// could be missed by the drift path (though isvcStopped/handleScaleToZero
// still gate the stop/start decision independently).
func TestComputeSpecHash_ChangesWithSuspend(t *testing.T) {
	a := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m"}}
	b := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m", Suspend: true},
	}
	if computeSpecHash(a) == computeSpecHash(b) {
		t.Error("hash should differ when suspend changes")
	}
}

// TestComputeSpecHash_ChangesWithModelRef: modelRef derives the served model
// name, which llama-server takes as --alias and oMLX as its model_alias
// (#1972). A modelRef change must change the hash so the agent respawns and
// the engine answers to the new name.
func TestComputeSpecHash_ChangesWithModelRef(t *testing.T) {
	a := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{
		ModelRef: "qwen3-8b", Runtime: inferencev1alpha1.RuntimeOMLX}}
	b := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{
		ModelRef: "qwen3-8b-v2", Runtime: inferencev1alpha1.RuntimeOMLX}}
	if computeSpecHash(a) == computeSpecHash(b) {
		t.Error("hash should differ when modelRef changes")
	}
}

func TestComputeSpecHash_NilIsvc(t *testing.T) {
	if computeSpecHash(nil) != "" {
		t.Error("nil isvc should produce empty hash, not panic")
	}
}

// There is no pod and no container image on Metal, so spec.imagePullPolicy
// describes nothing the agent can act on. Hashing it would respawn the engine
// on a change that cannot take effect.
func TestComputeSpecHash_IgnoresImagePullPolicy(t *testing.T) {
	a := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m"}}
	b := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{
		ModelRef:        "m",
		ImagePullPolicy: corev1.PullAlways,
	}}
	if computeSpecHash(a) != computeSpecHash(b) {
		t.Error("hash should not change when imagePullPolicy changes; Metal runs no container image")
	}
}

// TestBuildExecutorConfig_PassesAllSpecFieldsThrough is the regression guard
// for issue #349: every flag-relevant InferenceServiceSpec field must reach
// the executor. If a future field gets added to the spec but the agent
// forgets to plumb it, this test fails loudly.
func TestBuildExecutorConfig_PassesAllSpecFieldsThrough(t *testing.T) {
	parallel := int32(4)
	moeLayers := int32(8)
	reasoning := int32(2048)
	jinja := true
	moeOff := true
	noKv := true
	noWarm := true

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "all-fields", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:               "any-model",
			ParallelSlots:          &parallel,
			Jinja:                  &jinja,
			CacheTypeK:             Q8_0,
			CacheTypeV:             Q8_0,
			CacheTypeCustomK:       "turbo3", // wins over CacheTypeK
			CacheTypeCustomV:       "turbo4", // wins over CacheTypeV
			MoeCPUOffload:          &moeOff,
			MoeCPULayers:           &moeLayers,
			NoKvOffload:            &noKv,
			TensorOverrides:        []string{"exps=CPU"},
			MetadataOverrides:      []string{"general.architecture=qwen3"},
			NoWarmup:               &noWarm,
			ReasoningBudget:        &reasoning,
			ReasoningBudgetMessage: "wrap up",
			ExtraArgs:              []string{"--rope-scale", "4"},
		},
	}
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "any-model", Namespace: "default"},
		Spec:       inferencev1alpha1.ModelSpec{Source: "https://example.test/m.gguf"},
	}

	cfg := buildExecutorConfig(isvc, model, executorBaseConfig{
		GPULayers:      99,
		ContextSize:    65536,
		FlashAttention: true,
		BatchSize:      2048,
		UBatchSize:     512,
	})

	checks := map[string]struct {
		got, want any
	}{
		"Name":                   {cfg.Name, "all-fields"},
		"Namespace":              {cfg.Namespace, "default"},
		"ModelSource":            {cfg.ModelSource, "https://example.test/m.gguf"},
		"ModelName":              {cfg.ModelName, "any-model"},
		"GPULayers":              {cfg.GPULayers, int32(99)},
		"ContextSize":            {cfg.ContextSize, 65536},
		"Jinja":                  {cfg.Jinja, true},
		"FlashAttention":         {cfg.FlashAttention, true},
		"Mlock":                  {cfg.Mlock, true},
		"BatchSize":              {cfg.BatchSize, 2048},
		"UBatchSize":             {cfg.UBatchSize, 512},
		"ParallelSlots":          {cfg.ParallelSlots, 4},
		"CacheTypeK":             {cfg.CacheTypeK, "turbo3"},
		"CacheTypeV":             {cfg.CacheTypeV, "turbo4"},
		"MoeCPUOffload":          {cfg.MoeCPUOffload, true},
		"MoeCPULayers":           {cfg.MoeCPULayers, 8},
		"NoKvOffload":            {cfg.NoKvOffload, true},
		"NoWarmup":               {cfg.NoWarmup, true},
		"ReasoningBudget":        {cfg.ReasoningBudget, 2048},
		"ReasoningBudgetMessage": {cfg.ReasoningBudgetMessage, "wrap up"},
	}
	for field, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", field, c.got, c.want)
		}
	}
	if len(cfg.TensorOverrides) != 1 || cfg.TensorOverrides[0] != "exps=CPU" {
		t.Errorf("TensorOverrides = %v, want [exps=CPU]", cfg.TensorOverrides)
	}
	if len(cfg.MetadataOverrides) != 1 || cfg.MetadataOverrides[0] != "general.architecture=qwen3" {
		t.Errorf("MetadataOverrides = %v, want [general.architecture=qwen3]", cfg.MetadataOverrides)
	}
	if len(cfg.ExtraArgs) != 2 || cfg.ExtraArgs[0] != "--rope-scale" || cfg.ExtraArgs[1] != "4" {
		t.Errorf("ExtraArgs = %v, want [--rope-scale 4]", cfg.ExtraArgs)
	}
}

// TestBuildExecutorConfig_StandardCacheTypeWhenCustomEmpty confirms that the
// standard cacheTypeK/V is used when the custom field is empty (the common
// case for clusters not running a TurboQuant-enabled fork).
func TestBuildExecutorConfig_StandardCacheTypeWhenCustomEmpty(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:   "m",
			CacheTypeK: Q8_0,
			CacheTypeV: Q8_0,
		},
	}
	model := &inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{Source: "x"}}
	cfg := buildExecutorConfig(isvc, model, executorBaseConfig{})
	if cfg.CacheTypeK != Q8_0 {
		t.Errorf("CacheTypeK = %q, want %q", cfg.CacheTypeK, Q8_0)
	}
	if cfg.CacheTypeV != Q8_0 {
		t.Errorf("CacheTypeV = %q, want %q", cfg.CacheTypeV, Q8_0)
	}
}

// TestBuildExecutorConfig_NilPointersAreSafe confirms that an InferenceService
// with mostly-nil pointer fields produces a zero-valued ExecutorConfig (no
// panics, no spurious flag values).
func TestBuildExecutorConfig_NilPointersAreSafe(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{ModelRef: "m"},
	}
	model := &inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{Source: "x"}}
	cfg := buildExecutorConfig(isvc, model, executorBaseConfig{})
	if cfg.ParallelSlots != 0 || cfg.MoeCPUOffload || cfg.MoeCPULayers != 0 ||
		cfg.NoKvOffload || cfg.NoWarmup || cfg.ReasoningBudget != 0 || cfg.Jinja {
		t.Errorf("nil pointers must produce zero-valued config, got: %+v", cfg)
	}
}

// runEnsureProcessExpectingMapEviction sets up a metal-agent with a pre-seeded
// healthy process at default/<name>, runs ensureProcess against the given isvc,
// and asserts the process map entry has been removed. Pre-seeded PID -99999
// makes StopProcess error out so the function returns an error, but the
// deletion branch has already run by then; that is the invariant we check
// (mirrors TestDeleteProcess_StopFailureStillUnregistersEndpoint). Used by the
// replicas=0 and spec-drift tests, which share this exact setup.
func runEnsureProcessExpectingMapEviction(
	t *testing.T,
	name string,
	isvc *inferencev1alpha1.InferenceService,
) {
	t.Helper()
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: name, Namespace: "default"},
		AddressType: discoveryv1.AddressTypeIPv4,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(svc, slice).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	key := "default/" + name
	agent.processes[key] = &ManagedProcess{
		Name:      name,
		Namespace: "default",
		PID:       -99999,
		Healthy:   true,
		SpecHash:  "old-hash",
	}

	_ = agent.ensureProcess(context.Background(), isvc)

	if _, exists := agent.processes[key]; exists {
		t.Errorf("process entry %q should be removed", key)
	}
}

func TestEnsureProcess_ReplicasZeroStopsExistingProcess(t *testing.T) {
	zeroReplicas := int32(0)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "scale-down-isvc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &zeroReplicas,
		},
	}
	runEnsureProcessExpectingMapEviction(t, "scale-down-isvc", isvc)
}

func TestEnsureProcess_ReplicasZeroNoOpWhenNoProcess(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	zeroReplicas := int32(0)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "never-existed", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &zeroReplicas,
		},
	}

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Errorf("replicas=0 with no existing process should be a no-op (no error), got: %v", err)
	}
}

// TestEnsureProcess_SuspendTrueTakesReplicasZeroStopPath covers the Kueue
// integration path (#1251): an admission controller sets spec.suspend while
// leaving spec.replicas at its prior desired count (2, not 0), so the count
// is preserved for resume. The metal-agent must take the same stop path as
// replicas=0 (same handleScaleToZero call), but the status patch must state
// the true cause: Phase=Suspended, matching the operator's determinePhase,
// which returns PhaseSuspended unconditionally for spec.suspend. Writing
// Stopped here would make the two writers overwrite each other forever
// (Suspended<->Stopped thrash: the operator's watch has no status-only
// filter). The reason/message must also be suspend-specific — the
// replicas=0 wording ("spec.replicas=0...") would be factually wrong in
// kubectl describe for a suspend with replicas=2.
//
// Deliberately does not pre-seed a managed process: this isolates the
// status-patch side of the stop path (mirrors
// TestEnsureProcess_ReplicasZeroPatchesStatus) without also depending on the
// unrelated spec-hash-drift restart branch, which would evict a pre-seeded
// process regardless of whether isvcStopped is honored.
func TestEnsureProcess_SuspendTrueTakesReplicasZeroStopPath(t *testing.T) {
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	replicas := int32(2)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "suspended-isvc",
			Namespace:  "default",
			Generation: 4,
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &replicas,
			Suspend:  true,
		},
		Status: inferencev1alpha1.InferenceServiceStatus{
			Phase:           "Ready",
			ReadyReplicas:   1,
			DesiredReplicas: 2,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		WithRuntimeObjects(isvc).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess returned unexpected error: %v", err)
	}

	got := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "suspended-isvc", Namespace: "default"}, got); err != nil {
		t.Fatalf("fetch InferenceService back: %v", err)
	}

	if got.Status.Phase != "Suspended" {
		t.Errorf("status.phase = %q, want Suspended (must match the operator's PhaseSuspended, or the two writers thrash)",
			got.Status.Phase)
	}
	if got.Status.ReadyReplicas != 0 {
		t.Errorf("status.readyReplicas = %d, want 0", got.Status.ReadyReplicas)
	}
	if got.Status.DesiredReplicas != 0 {
		t.Errorf("status.desiredReplicas = %d, want 0", got.Status.DesiredReplicas)
	}

	var foundCond bool
	for _, c := range got.Status.Conditions {
		if c.Type == conditionAvailable {
			foundCond = true
			if c.Status != metav1.ConditionFalse {
				t.Errorf("Available condition status = %q, want False", c.Status)
			}
			if c.Reason != reasonSuspended {
				t.Errorf("Available condition reason = %q, want %q",
					c.Reason, reasonSuspended)
			}
			if c.Message != messageSuspended {
				t.Errorf("Available condition message = %q, want %q (the replicas=0 wording would be false for suspend)",
					c.Message, messageSuspended)
			}
		}
	}
	if !foundCond {
		t.Error("Available condition not set on suspended InferenceService")
	}
}

// TestMarkStopped_SuspendedPhaseIsIdempotent verifies the idempotency guard
// treats the operator-written Suspended phase as settled: a second
// ensureProcess on an already-Suspended InferenceService must not rewrite
// status (no condition transition churn). Before the cause-aware guard, the
// agent only recognized Stopped as settled, so it kept flipping the
// operator's Suspended phase back to Stopped on every reconcile — and the
// operator flipped it right back (status thrash, no status-only watch
// filter on the operator side).
func TestMarkStopped_SuspendedPhaseIsIdempotent(t *testing.T) {
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	replicas := int32(2)
	prev := metav1.NewTime(metav1.Now().Add(-time.Hour))
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "settled-suspended",
			Namespace:  "default",
			Generation: 5,
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &replicas,
			Suspend:  true,
		},
		Status: inferencev1alpha1.InferenceServiceStatus{
			Phase:           "Suspended",
			ReadyReplicas:   0,
			DesiredReplicas: 0,
			Conditions: []metav1.Condition{{
				Type:               conditionAvailable,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: 5,
				LastTransitionTime: prev,
				Reason:             reasonSuspended,
				Message:            messageSuspended,
			}},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		WithRuntimeObjects(isvc).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	// Snapshot the seeded transition time as the fake client stored it
	// (second precision), mirroring
	// TestEnsureProcess_ReplicasZeroStatusPatchIdempotent — comparing
	// against the test's own metav1 value would mis-fire on sub-second
	// serialization drift unrelated to the idempotency under test.
	seeded := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "settled-suspended", Namespace: "default"}, seeded); err != nil {
		t.Fatalf("fetch seeded InferenceService: %v", err)
	}
	var seededTransition metav1.Time
	for _, c := range seeded.Status.Conditions {
		if c.Type == conditionAvailable {
			seededTransition = c.LastTransitionTime
		}
	}

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess returned unexpected error: %v", err)
	}

	got := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "settled-suspended", Namespace: "default"}, got); err != nil {
		t.Fatalf("fetch InferenceService back: %v", err)
	}

	if got.Status.Phase != "Suspended" {
		t.Errorf("status.phase = %q, want Suspended left untouched (guard must treat Suspended as settled)", got.Status.Phase)
	}
	for _, c := range got.Status.Conditions {
		if c.Type == conditionAvailable && !c.LastTransitionTime.Equal(&seededTransition) {
			t.Errorf("Available condition transition time churned (%v -> %v); "+
				"already-settled Suspended status must not be rewritten",
				seededTransition, c.LastTransitionTime)
		}
	}
}

// TestMarkStopped_ResumedBeforeRefetchWritesNothing covers a resume that lands
// between the watch event and markStopped's re-fetch: the event still says
// suspend=true, the re-fetched InferenceService says suspend=false with two
// replicas. markStopped must decide from the re-fetched object, write no
// stopped status, and requeue the service so the start path runs.
func TestMarkStopped_ResumedBeforeRefetchWritesNothing(t *testing.T) {
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	replicas := int32(2)
	resumed := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "resumed-isvc",
			Namespace:  "default",
			Generation: 6,
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &replicas,
		},
		Status: inferencev1alpha1.InferenceServiceStatus{
			Phase:           "Ready",
			ReadyReplicas:   1,
			DesiredReplicas: 2,
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		WithRuntimeObjects(resumed).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")
	agent.watcher = agent.newWatcher()

	suspendedEvent := resumed.DeepCopy()
	suspendedEvent.Generation = 5
	suspendedEvent.Spec.Suspend = true
	if err := agent.ensureProcess(context.Background(), suspendedEvent); err != nil {
		t.Fatalf("ensureProcess returned unexpected error: %v", err)
	}

	got := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "resumed-isvc", Namespace: "default"}, got); err != nil {
		t.Fatalf("fetch InferenceService back: %v", err)
	}
	if got.Status.Phase != "Ready" || got.Status.ReadyReplicas != 1 || got.Status.DesiredReplicas != 2 {
		t.Errorf("status = phase %q, readyReplicas %d, desiredReplicas %d; want Ready, 1, 2 left untouched: "+
			"the re-fetched service is resumed", got.Status.Phase, got.Status.ReadyReplicas, got.Status.DesiredReplicas)
	}
	if meta.FindStatusCondition(got.Status.Conditions, conditionAvailable) != nil {
		t.Errorf("Available condition written for a resumed service: %+v", got.Status.Conditions)
	}
	if !agent.watcher.takeRequeue("default/resumed-isvc") {
		t.Error("resumed service not requeued: the start path would wait for its next spec change")
	}
}

// TestEnsureProcess_SuspendFalseWithReplicasIsNotStopped is the inverse of
// TestEnsureProcess_SuspendTrueTakesReplicasZeroStopPath: with suspend left
// false, a positive replicas count must not be treated as stopped, so a
// healthy process with a matching spec hash is left running.
func TestEnsureProcess_SuspendFalseWithReplicasIsNotStopped(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	replicas := int32(2)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "not-suspended-isvc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &replicas,
			Suspend:  false,
		},
	}

	// Pre-seed a healthy process whose SpecHash matches the incoming spec, so
	// if isvcStopped incorrectly reports true, the process would be deleted
	// instead of hitting the no-op fast path.
	agent.processes["default/not-suspended-isvc"] = &ManagedProcess{
		Name:      "not-suspended-isvc",
		Namespace: "default",
		Healthy:   true,
		SpecHash:  computeSpecHash(isvc),
	}

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Errorf("suspend=false with matching specHash should no-op without error, got: %v", err)
	}
	if _, exists := agent.processes["default/not-suspended-isvc"]; !exists {
		t.Error("process entry should remain running when suspend=false, even with replicas > 0")
	}
}

// TestEnsureProcess_ReplicasZeroPatchesStatus covers the
// scale-to-zero status update (issue #452). Without this patch the
// agent stops the process correctly but kubectl, dashboards, and
// HPA-style controllers all keep reporting Phase=Ready and
// readyReplicas=1 from before the stop, which looks like a phantom
// failure mode in operations.
func TestEnsureProcess_ReplicasZeroPatchesStatus(t *testing.T) {
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	zero := int32(0)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "scaled-down",
			Namespace:  "default",
			Generation: 7,
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &zero,
		},
		Status: inferencev1alpha1.InferenceServiceStatus{
			Phase:           "Ready",
			ReadyReplicas:   1,
			DesiredReplicas: 1,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		WithRuntimeObjects(isvc).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess returned unexpected error: %v", err)
	}

	got := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "scaled-down", Namespace: "default"}, got); err != nil {
		t.Fatalf("fetch InferenceService back: %v", err)
	}

	if got.Status.Phase != "Stopped" {
		t.Errorf("status.phase = %q, want Stopped", got.Status.Phase)
	}
	if got.Status.ReadyReplicas != 0 {
		t.Errorf("status.readyReplicas = %d, want 0", got.Status.ReadyReplicas)
	}
	if got.Status.DesiredReplicas != 0 {
		t.Errorf("status.desiredReplicas = %d, want 0", got.Status.DesiredReplicas)
	}

	var foundCond bool
	for _, c := range got.Status.Conditions {
		if c.Type == conditionAvailable {
			foundCond = true
			if c.Status != metav1.ConditionFalse {
				t.Errorf("Available condition status = %q, want False", c.Status)
			}
			if c.Reason != reasonManuallyScaledToZero {
				t.Errorf("Available condition reason = %q, want %q",
					c.Reason, reasonManuallyScaledToZero)
			}
			if c.Message != messageManuallyScaledToZero {
				t.Errorf("Available condition message = %q, want %q",
					c.Message, messageManuallyScaledToZero)
			}
			if c.ObservedGeneration != 7 {
				t.Errorf("Available condition observedGeneration = %d, want 7",
					c.ObservedGeneration)
			}
		}
	}
	if !foundCond {
		t.Error("Available condition not set on scaled-down InferenceService")
	}
}

// TestEnsureProcess_ReplicasZeroStatusPatchIdempotent verifies that
// a second ensureProcess on an already-stopped InferenceService does
// not churn the status (no transition timestamp updates, no spurious
// API writes). Stops are common: every watch event re-fires the
// reconcile while replicas=0 stays set.
func TestEnsureProcess_ReplicasZeroStatusPatchIdempotent(t *testing.T) {
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	zero := int32(0)
	prev := metav1.Now().Add(-time.Hour)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "already-stopped",
			Namespace:  "default",
			Generation: 3,
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "any-model",
			Replicas: &zero,
		},
		Status: inferencev1alpha1.InferenceServiceStatus{
			Phase:           "Stopped",
			ReadyReplicas:   0,
			DesiredReplicas: 0,
			Conditions: []metav1.Condition{{
				Type:               conditionAvailable,
				Status:             metav1.ConditionFalse,
				Reason:             reasonManuallyScaledToZero,
				LastTransitionTime: metav1.NewTime(prev),
			}},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		WithRuntimeObjects(isvc).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	// Snapshot the *seeded* transition time as the fake client stored
	// it. The fake client serializes metav1.Time at second precision,
	// so comparing against the test's original metav1.NewTime(prev)
	// would mis-fire on sub-second drift that has nothing to do with
	// the idempotency we're testing.
	seeded := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "already-stopped", Namespace: "default"}, seeded); err != nil {
		t.Fatalf("fetch seeded InferenceService: %v", err)
	}
	var seededTransition metav1.Time
	for _, c := range seeded.Status.Conditions {
		if c.Type == conditionAvailable {
			seededTransition = c.LastTransitionTime
		}
	}

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess returned unexpected error: %v", err)
	}

	got := &inferencev1alpha1.InferenceService{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "already-stopped", Namespace: "default"}, got); err != nil {
		t.Fatalf("fetch InferenceService back: %v", err)
	}

	// LastTransitionTime should be unchanged: a real patch would have
	// flowed through meta.SetStatusCondition which bumps the time on
	// any observed-state diff. Equal-at-the-stored-precision is the
	// invariant; the idempotency short-circuit in markStopped must not
	// have written anything.
	for _, c := range got.Status.Conditions {
		if c.Type == conditionAvailable && !c.LastTransitionTime.Equal(&seededTransition) {
			t.Errorf("LastTransitionTime moved: %v -> %v (status patch wasn't idempotent)",
				seededTransition, c.LastTransitionTime)
		}
	}
}

func TestEnsureProcess_HealthyAndSpecMatchesIsNoOp(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{K8sClient: k8sClient, Namespace: "default"})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	ctx := int32(65536)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "noop-isvc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:    "any-model",
			ContextSize: &ctx,
		},
	}

	// Pre-seed a healthy process whose SpecHash matches the incoming spec.
	// ensureProcess should fast-path return nil without consulting K8s for
	// the Model — proving the no-op happens before the model lookup that
	// would otherwise fail (no Model in the fake client).
	agent.processes["default/noop-isvc"] = &ManagedProcess{
		Name:      "noop-isvc",
		Namespace: "default",
		Healthy:   true,
		SpecHash:  computeSpecHash(isvc),
	}

	if err := agent.ensureProcess(context.Background(), isvc); err != nil {
		t.Errorf("healthy + matching specHash should no-op without error, got: %v", err)
	}
	if _, exists := agent.processes["default/noop-isvc"]; !exists {
		t.Error("process entry should remain when no-op fast path triggers")
	}
}

func TestEnsureProcess_SpecDriftCallsDeleteBeforeRespawn(t *testing.T) {
	ctx := int32(131072)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "drift-isvc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:    "any-model",
			ContextSize: &ctx,
		},
	}
	runEnsureProcessExpectingMapEviction(t, "drift-isvc", isvc)
}

// blockingExecutor is a ProcessExecutor whose StartProcess blocks until the
// test releases it, recording how many times it was entered. It opens a wide,
// deterministic race window for the in-flight guard test.
type blockingExecutor struct {
	calls   atomic.Int64
	entered chan struct{}
	release chan struct{}
}

func (e *blockingExecutor) StartProcess(_ context.Context, cfg ExecutorConfig) (*ManagedProcess, error) {
	e.calls.Add(1)
	e.entered <- struct{}{}
	<-e.release
	return &ManagedProcess{
		Name:      cfg.Name,
		Namespace: cfg.Namespace,
		PID:       424242,
		Port:      9099,
		ModelPath: "/tmp/race-model",
		Healthy:   true,
		StartedAt: time.Now(),
	}, nil
}

func (e *blockingExecutor) StopProcess(_ int) error { return nil }

// TestEnsureProcess_InFlightGuard is a regression test for the respawn race:
// while one ensureProcess call is mid-spawn (blocked in StartProcess), a
// second call for the same InferenceService must short-circuit instead of
// spawning a second process. In production both the K8s watcher and the
// health monitor's scheduleRestart reached StartProcess concurrently, loading
// the model twice and exhausting host memory.
func TestEnsureProcess_InFlightGuard(t *testing.T) {
	scheme := newTestScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	// The model file must exist on disk: ensureProcess's memory admission
	// fails closed when the model cannot be sized, which would return before
	// the StartProcess race this test exercises.
	modelPath := filepath.Join(t.TempDir(), "race-model.gguf")
	if err := os.WriteFile(modelPath, []byte("stub-weights"), 0o644); err != nil {
		t.Fatalf("failed to write stub model file: %v", err)
	}

	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "race-model", Namespace: "default"},
		Spec: inferencev1alpha1.ModelSpec{
			Source:   modelPath,
			Format:   "gguf",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "metal"},
		},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "race-isvc", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "race-model"},
	}
	// The pre-existing endpoint objects are the agent's own (managed-by
	// label): an unlabelled same-named object is a name conflict, which the
	// agent refuses before StartProcess.
	agentLabels := map[string]string{managedByLabel: managedByValue}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "race-isvc", Namespace: "default", Labels: agentLabels}}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "race-isvc", Namespace: "default", Labels: agentLabels},
		AddressType: discoveryv1.AddressTypeIPv4,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		WithRuntimeObjects(model, isvc, svc, slice).
		Build()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient:         k8sClient,
		Namespace:         "default",
		MemoryProvider:    &mockMemoryProvider{totalBytes: 128 << 30, availableBytes: 120 << 30},
		AllowedModelRoots: []string{filepath.Dir(modelPath)},
	})
	exec := &blockingExecutor{entered: make(chan struct{}), release: make(chan struct{})}
	agent.executors["llama-server"] = exec
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	// First caller proceeds and blocks inside StartProcess.
	firstDone := make(chan error, 1)
	go func() { firstDone <- agent.ensureProcess(context.Background(), isvc) }()

	select {
	case <-exec.entered:
		// first call is now mid-spawn; starting[key] is set
	case <-time.After(10 * time.Second):
		t.Fatal("first ensureProcess never reached StartProcess")
	}

	// Second caller (the would-be racing path) must short-circuit fast.
	secondDone := make(chan error, 1)
	go func() { secondDone <- agent.ensureProcess(context.Background(), isvc) }()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Errorf("second ensureProcess returned error, want nil skip: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second ensureProcess did not return — in-flight guard missing; it is racing the spawn")
	}

	if got := exec.calls.Load(); got != 1 {
		t.Errorf("StartProcess called %d times during the in-flight window, want 1", got)
	}

	close(exec.release)
	if err := <-firstDone; err != nil {
		// Endpoint registration against the fake client may noop-error; the
		// spawn-once invariant above is the assertion that matters.
		t.Logf("first ensureProcess returned: %v", err)
	}

	agent.mu.Lock()
	leftover := len(agent.starting)
	agent.mu.Unlock()
	if leftover != 0 {
		t.Errorf("starting map not cleared after spawn, has %d entries", leftover)
	}
}

// TestHeartbeatOnce verifies that heartbeatOnce re-registers the endpoint for
// each tracked process and that the resulting Endpoints object carries a fresh
// llmkube.ai/agent-heartbeat annotation (issue #663).
func TestHeartbeatOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "hb-once-model", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "hb-once-model"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(isvc).
		Build()

	a := &MetalAgent{
		config: MetalAgentConfig{
			K8sClient: k8sClient,
			Namespace: "default",
		},
		processes: map[string]*ManagedProcess{
			"default/hb-once-model": {
				Name:      "hb-once-model",
				Namespace: "default",
				Port:      50051,
				Healthy:   true,
			},
		},
		logger: newNopLogger(),
	}
	a.registry = NewServiceRegistry(k8sClient, "10.0.0.1", newNopLogger(), "")

	before := time.Now().Add(-time.Second)
	a.heartbeatOnce(context.Background())

	slice := &discoveryv1.EndpointSlice{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "hb-once-model", Namespace: "default"}, slice); err != nil {
		t.Fatalf("get endpointslice after heartbeatOnce: %v", err)
	}

	raw := slice.Annotations[inferencev1alpha1.AnnotationAgentHeartbeat]
	if raw == "" {
		t.Fatalf("heartbeat annotation absent after heartbeatOnce")
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("heartbeat annotation %q not RFC3339: %v", raw, err)
	}
	if ts.Before(before) {
		t.Fatalf("heartbeat timestamp %v predates test start %v", ts, before)
	}
}

// TestHeartbeatOnce_UnhealthyWithdraws verifies that heartbeatOnce withdraws
// (Ready=false) the endpoint of a managed process the health monitor marked
// unhealthy, instead of re-registering it Ready=true. The Service and
// EndpointSlice must remain present so the operator observes readyReplicas: 0
// with a still-fresh heartbeat (#662).
func TestHeartbeatOnce_UnhealthyWithdraws(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "hb-unhealthy", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "hb-unhealthy"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(isvc).
		Build()

	a := &MetalAgent{
		config: MetalAgentConfig{
			K8sClient: k8sClient,
			Namespace: "default",
		},
		processes: map[string]*ManagedProcess{
			"default/hb-unhealthy": {
				Name:      "hb-unhealthy",
				Namespace: "default",
				Port:      50051,
				Healthy:   false,
			},
		},
		logger: newNopLogger(),
	}
	a.registry = NewServiceRegistry(k8sClient, "10.0.0.1", newNopLogger(), "")

	a.heartbeatOnce(context.Background())

	// The Service and EndpointSlice must still exist (withdrawal, not teardown).
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "hb-unhealthy", Namespace: "default"},
		&corev1.Service{}); err != nil {
		t.Fatalf("withdrawal must keep the Service: %v", err)
	}

	slice := &discoveryv1.EndpointSlice{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "hb-unhealthy", Namespace: "default"}, slice); err != nil {
		t.Fatalf("withdrawal must keep the EndpointSlice: %v", err)
	}
	if len(slice.Endpoints) != 1 {
		t.Fatalf("EndpointSlice has %d endpoints, want 1", len(slice.Endpoints))
	}
	if slice.Endpoints[0].Conditions.Ready == nil || *slice.Endpoints[0].Conditions.Ready {
		t.Errorf("unhealthy process endpoint Conditions.Ready = %v, want false",
			slice.Endpoints[0].Conditions.Ready)
	}

	// Heartbeat must still be refreshed: the agent is alive, only the runtime
	// is unhealthy.
	if slice.Annotations[inferencev1alpha1.AnnotationAgentHeartbeat] == "" {
		t.Errorf("withdrawn endpoint must still carry a fresh heartbeat annotation")
	}
}

// TestHeartbeatOnce_HealthyRegistersReady verifies that a healthy managed
// process is still registered Ready=true by heartbeatOnce (regression guard for
// the health-aware withdrawal added in #662).
func TestHeartbeatOnce_HealthyRegistersReady(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "hb-healthy", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "hb-healthy"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(isvc).
		Build()

	a := &MetalAgent{
		config: MetalAgentConfig{
			K8sClient: k8sClient,
			Namespace: "default",
		},
		processes: map[string]*ManagedProcess{
			"default/hb-healthy": {
				Name:      "hb-healthy",
				Namespace: "default",
				Port:      50051,
				Healthy:   true,
			},
		},
		logger: newNopLogger(),
	}
	a.registry = NewServiceRegistry(k8sClient, "10.0.0.1", newNopLogger(), "")

	a.heartbeatOnce(context.Background())

	slice := &discoveryv1.EndpointSlice{}
	if err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "hb-healthy", Namespace: "default"}, slice); err != nil {
		t.Fatalf("get endpointslice after heartbeatOnce: %v", err)
	}
	if len(slice.Endpoints) != 1 {
		t.Fatalf("EndpointSlice has %d endpoints, want 1", len(slice.Endpoints))
	}
	if slice.Endpoints[0].Conditions.Ready == nil || !*slice.Endpoints[0].Conditions.Ready {
		t.Errorf("healthy process endpoint Conditions.Ready = %v, want true",
			slice.Endpoints[0].Conditions.Ready)
	}
}

// nopExecutor is a minimal ProcessExecutor stub for tests that exercise paths
// that call deleteProcess but do not need a real inference runtime.
type nopExecutor struct{}

func (nopExecutor) StartProcess(_ context.Context, _ ExecutorConfig) (*ManagedProcess, error) {
	return nil, nil
}
func (nopExecutor) StopProcess(_ int) error { return nil }

// TestHeartbeatOnce_ScaledToZero verifies that heartbeatOnce does NOT
// re-register the Service+EndpointSlice for a process whose InferenceService has
// been scaled to zero (spec.replicas == 0). Re-asserting networking for a
// scaled-to-zero service would recreate the ClusterIP routing that
// handleScaleToZero / deleteProcess just removed, leaving a live routable
// address to a dead port with no self-heal path.
func TestHeartbeatOnce_ScaledToZero(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	zero := int32(0)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "scaled-zero", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "scaled-zero",
			Replicas: &zero,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(isvc).
		Build()

	a := &MetalAgent{
		config: MetalAgentConfig{
			K8sClient: k8sClient,
			Namespace: "default",
		},
		processes: map[string]*ManagedProcess{
			"default/scaled-zero": {
				Name:      "scaled-zero",
				Namespace: "default",
				Port:      50052,
				Healthy:   true,
			},
		},
		executors: map[string]ProcessExecutor{
			"llama-server": nopExecutor{},
		},
		logger: newNopLogger(),
	}
	a.registry = NewServiceRegistry(k8sClient, "10.0.0.1", newNopLogger(), "")

	a.heartbeatOnce(context.Background())

	// The heartbeat must NOT have created Service or EndpointSlice for the
	// scaled-to-zero service.
	slice := &discoveryv1.EndpointSlice{}
	err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "scaled-zero", Namespace: "default"}, slice)
	if err == nil {
		t.Fatal("heartbeatOnce must not create EndpointSlice for a scaled-to-zero InferenceService")
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error checking for EndpointSlice: %v", err)
	}
}

// TestHeartbeatOnce_NotFound verifies that when heartbeatOnce discovers that
// an InferenceService no longer exists in the API server (NotFound), it treats
// the condition as a missed deletion event and tears the process down via
// deleteProcess — the same path the watch-event handler uses. After the call
// the process must be absent from the map and its EndpointSlice must be gone.
func TestHeartbeatOnce_NotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = inferencev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = discoveryv1.AddToScheme(scheme)

	// The fake client starts with NO InferenceService for "gone-model".
	// Pre-populate the EndpointSlice, labeled as agent-owned, so
	// UnregisterEndpoint has something it will actually delete.
	existingSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gone-model",
			Namespace: "default",
			Labels:    map[string]string{managedByLabel: managedByValue},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(existingSlice).
		Build()

	a := &MetalAgent{
		config: MetalAgentConfig{
			K8sClient: k8sClient,
			Namespace: "default",
		},
		processes: map[string]*ManagedProcess{
			"default/gone-model": {
				Name:      "gone-model",
				Namespace: "default",
				Port:      50053,
				Healthy:   true,
			},
		},
		executors: map[string]ProcessExecutor{
			"llama-server": nopExecutor{},
		},
		logger: newNopLogger(),
	}
	a.registry = NewServiceRegistry(k8sClient, "10.0.0.1", newNopLogger(), "")

	a.heartbeatOnce(context.Background())

	// Process must be removed from the map.
	a.mu.RLock()
	_, still := a.processes["default/gone-model"]
	a.mu.RUnlock()
	if still {
		t.Fatal("heartbeatOnce_NotFound: process must be removed from map after teardown")
	}

	// EndpointSlice must be deleted by UnregisterEndpoint inside deleteProcess.
	slice := &discoveryv1.EndpointSlice{}
	err := k8sClient.Get(context.Background(),
		types.NamespacedName{Name: "gone-model", Namespace: "default"}, slice)
	if err == nil {
		t.Fatal("heartbeatOnce_NotFound: EndpointSlice must be deleted after teardown")
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("heartbeatOnce_NotFound: unexpected error checking EndpointSlice: %v", err)
	}
}

// TestValidateRuntimeFormat_PerISvcRuntime verifies that validateRuntimeFormat
// uses the per-ISvc runtime (not the agent-global runtime) when checking
// model format compatibility.
func TestValidateRuntimeFormat_PerISvcRuntime(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient: k8sClient,
		Runtime:   "llama-server", // agent default is llama-server
	})

	// A GGUF model is compatible with llama-server but not mlx-server.
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gguf-model",
			Namespace: "default",
		},
		Spec: inferencev1alpha1.ModelSpec{
			Format: "gguf",
		},
	}

	// llama-server runtime: GGUF is compatible
	if err := agent.validateRuntimeFormat(model, "llama-server"); err != nil {
		t.Errorf("validateRuntimeFormat(gguf, llama-server) should pass: %v", err)
	}

	// mlx-server runtime: GGUF is incompatible
	if err := agent.validateRuntimeFormat(model, "mlx-server"); err == nil {
		t.Error("validateRuntimeFormat(gguf, mlx-server) should fail")
	}

	// An MLX model is compatible with mlx-server but not llama-server.
	modelMLX := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mlx-model",
			Namespace: "default",
		},
		Spec: inferencev1alpha1.ModelSpec{
			Format: "mlx",
		},
	}

	// mlx-server runtime: MLX is compatible
	if err := agent.validateRuntimeFormat(modelMLX, "mlx-server"); err != nil {
		t.Errorf("validateRuntimeFormat(mlx, mlx-server) should pass: %v", err)
	}

	// llama-server runtime: MLX is incompatible
	if err := agent.validateRuntimeFormat(modelMLX, "llama-server"); err == nil {
		t.Error("validateRuntimeFormat(mlx, llama-server) should fail")
	}
}

// TestEnsureProcess_UsesPerISvcRuntime verifies that ensureProcess resolves
// the runtime from isvc.Spec.Runtime and uses the correct executor from the
// agent's executor registry.
func TestEnsureProcess_UsesPerISvcRuntime(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := t.TempDir()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient:      k8sClient,
		Namespace:      "default",
		ModelStorePath: store,
		LlamaServerBin: "/fake/llama-server",
		Runtime:        "llama-server",
	})
	agent.watcher = NewInferenceServiceWatcher(k8sClient, "default", newNopLogger())
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", store, newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	// Create an MLX-format model that is compatible with mlx-server.
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model",
			Namespace: "default",
		},
		Spec: inferencev1alpha1.ModelSpec{
			Source:   filepath.Join(store, "test-model"),
			Format:   "mlx",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "metal"},
		},
		Status: inferencev1alpha1.ModelStatus{
			Size: "100MB",
		},
	}
	if err := k8sClient.Create(context.Background(), model); err != nil {
		t.Fatalf("failed to create model: %v", err)
	}

	// Create an InferenceService that overrides the runtime to mlx-server.
	// Since no mlx-server executor is registered, ensureProcess should fail
	// with a "no executor registered" error.
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-isvc",
			Namespace: "default",
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "test-model",
			Runtime:  "mlx-server", // override to mlx-server
		},
	}
	if err := k8sClient.Create(context.Background(), isvc); err != nil {
		t.Fatalf("failed to create isvc: %v", err)
	}

	err := agent.ensureProcess(context.Background(), isvc)
	if err == nil {
		t.Fatal("ensureProcess should fail when no executor is registered for the resolved runtime")
	}
	if !strings.Contains(err.Error(), "no executor registered") {
		t.Errorf("ensureProcess error should mention missing executor: %v", err)
	}
}

// TestEnsureProcess_DefaultRuntime verifies that when isvc.Spec.Runtime is
// empty, ensureProcess uses the agent's default runtime and finds the
// corresponding executor.
func TestEnsureProcess_DefaultRuntime(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := t.TempDir()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient:      k8sClient,
		Namespace:      "default",
		ModelStorePath: store,
		LlamaServerBin: "/fake/llama-server",
		Runtime:        "llama-server",
	})
	agent.watcher = NewInferenceServiceWatcher(k8sClient, "default", newNopLogger())
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", store, newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	// Create a GGUF model that is compatible with llama-server.
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model",
			Namespace: "default",
		},
		Spec: inferencev1alpha1.ModelSpec{
			Source:   filepath.Join(store, "test-model.gguf"),
			Format:   "gguf",
			Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "metal"},
		},
		Status: inferencev1alpha1.ModelStatus{
			Size: "100MB",
		},
	}
	if err := k8sClient.Create(context.Background(), model); err != nil {
		t.Fatalf("failed to create model: %v", err)
	}

	// Create an InferenceService with no runtime override
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-isvc",
			Namespace: "default",
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "test-model",
			// Runtime left empty — should fall back to agent default
		},
	}
	if err := k8sClient.Create(context.Background(), isvc); err != nil {
		t.Fatalf("failed to create isvc: %v", err)
	}

	// The executor will fail to start the process (no real binary), but the
	// important thing is that it doesn't fail with "no executor registered".
	err := agent.ensureProcess(context.Background(), isvc)
	if err == nil {
		t.Fatal("ensureProcess should fail (no real binary), but not with 'no executor registered'")
	}
	if strings.Contains(err.Error(), "no executor registered") {
		t.Errorf("ensureProcess should find the llama-server executor: %v", err)
	}
}

// TestDeleteProcess_UsesProcessRuntime verifies that deleteProcess uses the
// process's Runtime field to pick the correct executor.
func TestDeleteProcess_UsesProcessRuntime(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient: k8sClient,
	})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())
	agent.registry = NewServiceRegistry(k8sClient, "", newNopLogger(), "")

	// Add a process with Runtime set to "llama-server"
	agent.processes["default/test-isvc"] = &ManagedProcess{
		Name:    "test-isvc",
		PID:     deadPID(t),
		Runtime: "llama-server",
	}

	// deleteProcess should not panic and should use the llama-server executor
	err := agent.deleteProcess(context.Background(), "default/test-isvc")
	// The executor will fail to stop the process (no real PID), but that's OK
	// for this test — we just want to verify the right executor is picked.
	if err != nil {
		// Expected: the executor can't actually stop a fake PID
		t.Logf("deleteProcess returned error (expected): %v", err)
	}

	// Process should be removed from the map
	agent.mu.RLock()
	_, exists := agent.processes["default/test-isvc"]
	agent.mu.RUnlock()
	if exists {
		t.Error("deleteProcess should remove the process from the map")
	}
}

// TestStopEngines_UsesProcessRuntime verifies that StopEngines uses each
// process's Runtime field to pick the correct executor.
func TestStopEngines_UsesProcessRuntime(t *testing.T) {
	scheme := newTestScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	agent := NewMetalAgent(MetalAgentConfig{
		K8sClient: k8sClient,
	})
	agent.executors["llama-server"] = NewMetalExecutor("/fake/llama-server", "/tmp/models", newNopLogger())

	// Add a process with Runtime set to "llama-server"
	agent.processes["default/test-isvc"] = &ManagedProcess{
		Name:    "test-isvc",
		PID:     deadPID(t),
		Runtime: "llama-server",
	}

	// StopEngines should not panic and should use the llama-server executor
	err := agent.StopEngines(context.Background())
	// The executor will fail to stop the process (no real PID), but that's OK
	if err != nil {
		t.Logf("StopEngines returned error (expected): %v", err)
	}

	// Process should still be in the map (StopEngines doesn't remove them)
	agent.mu.RLock()
	_, exists := agent.processes["default/test-isvc"]
	agent.mu.RUnlock()
	if !exists {
		t.Error("StopEngines should not remove processes from the map")
	}
}
