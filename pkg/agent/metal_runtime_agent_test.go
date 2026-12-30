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
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/agent/ingress"
	"github.com/defilantech/llmkube/pkg/agent/policy"
)

// metalRuntimeHostPrograms are the programs on the fake $PATH of
// metalRuntimeAgent: the real engines' and the test's own.
var metalRuntimeHostPrograms = []string{"strata", "coli", "SwiftLM", "magnitude", "laya-hailo10h", "fake-engine",
	"loader"}

// metalRuntimeAgent is refusalFixture with a recordingExecutor standing in
// for the MetalRuntime executor, binary rules over a fake $PATH holding
// metalRuntimeHostPrograms, and the MetalRuntimes among objs listed.
func metalRuntimeAgent(t *testing.T, objs ...runtimeObject) (*MetalAgent, *recordingExecutor, string) {
	t.Helper()
	a, _, _ := refusalFixture(t, MetalAgentConfig{}, objs...)
	a.memoryProvider = &mockMemoryProvider{totalBytes: 128 << 30, availableBytes: 128 << 30}
	ex := &recordingExecutor{}
	a.metalRuntimeExecutor = ex
	rules, dir := fakeProgramRules(t, metalRuntimeHostPrograms...)
	a.binaryRules = rules
	if err := a.metalRuntimes.refresh(context.Background(), a.config.K8sClient, a.config.Namespace); err != nil {
		t.Fatal(err)
	}
	return a, ex, dir
}

// realEngineMetalRuntimeObject is realEngineMetalRuntime as a client object.
func realEngineMetalRuntimeObject(t *testing.T, name string) *inferencev1alpha1.MetalRuntime {
	t.Helper()
	mr := realEngineMetalRuntime(t, name)
	return &mr
}

func TestEnsureProcess_MissingMetalRuntimeIsRefused(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "strata")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel())
	err := a.ensureProcess(context.Background(), isvc)
	want := `no built-in runtime or MetalRuntime named "strata" exists in namespace "default"`
	if err == nil || !strings.Contains(err.Error(), EventReasonRuntimeNotAvailable) ||
		!strings.Contains(err.Error(), want) || ex.starts != 0 {
		t.Fatalf("err = %v starts = %d, want RuntimeNotAvailable: %s", err, ex.starts, want)
	}
}

// TestEnsureProcess_UnreadableMetalRuntimesAreRefused: an agent whose Role
// does not let it list MetalRuntimes refuses with a message naming the Role.
func TestEnsureProcess_UnreadableMetalRuntimesAreRefused(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "strata")
	forbidden := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
		opts ...client.ListOption) error {
		if _, ok := list.(*inferencev1alpha1.MetalRuntimeList); ok {
			return apierrors.NewForbidden(schema.GroupResource{Group: "inference.llmkube.dev",
				Resource: "metalruntimes"}, "", errors.New("RBAC"))
		}
		return c.List(ctx, list, opts...)
	}}
	a, _, _ := refusalFixtureWithInterceptor(t, MetalAgentConfig{}, &forbidden, isvc, refusalModel(),
		realEngineMetalRuntimeObject(t, "strata"))
	ex := &recordingExecutor{}
	a.metalRuntimeExecutor = ex
	a.refreshMetalRuntimes(context.Background())
	err := a.ensureProcess(context.Background(), isvc)
	if err == nil || !strings.Contains(err.Error(), "cannot list MetalRuntimes") ||
		!strings.Contains(err.Error(), "llmkube-metal-agent needs list on metalruntimes") || ex.starts != 0 {
		t.Fatalf("err = %v starts = %d, want a refusal naming the Role", err, ex.starts)
	}
}

// TestEnsureProcess_GenericOnMetalIsStillRefused: runtime generic is built in,
// so it never names a MetalRuntime, and the agent has no executor for it.
func TestEnsureProcess_GenericOnMetalIsStillRefused(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "generic")
	generic := testMetalRuntime("generic", "fake-engine")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), generic)
	err := a.ensureProcess(context.Background(), isvc)
	if err == nil || !strings.Contains(err.Error(), EventReasonRuntimeNotAvailable) ||
		!strings.Contains(err.Error(), `no executor registered for runtime "generic"`) || ex.starts != 0 {
		t.Fatalf("err = %v starts = %d, want generic refused as on main", err, ex.starts)
	}
}

func TestEnsureProcess_MetalRuntimeInASystemDirectoryIsRefused(t *testing.T) {
	shell := systemShell(t)
	isvc := metalRuntimeISVC("svc", "shell")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), testMetalRuntime("shell", "sh", "-c", "serve"))
	a.binaryRules.lookPath = func(string) (string, error) { return "/bin/sh", nil }
	err := a.ensureProcess(context.Background(), isvc)
	if err == nil || !strings.Contains(err.Error(), EventReasonRuntimeNotAvailable) ||
		!strings.Contains(err.Error(), `binary "sh" resolves to `+shell) || ex.starts != 0 {
		t.Fatalf("err = %v starts = %d, want RuntimeNotAvailable naming sh and %s", err, ex.starts, shell)
	}
}

func TestEnsureProcess_MetalRuntimeRefusesExtraArgs(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "strata")
	isvc.Spec.ExtraArgs = []string{"--threads", "4"}
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), realEngineMetalRuntimeObject(t, "strata"))
	err := a.ensureProcess(context.Background(), isvc)
	if err == nil || !strings.Contains(err.Error(), EventReasonExtraArgsRejected) || ex.starts != 0 ||
		!strings.Contains(err.Error(), "takes its arguments only from the MetalRuntime's spec.args") {
		t.Fatalf("err = %v starts = %d, want ExtraArgsRejected with the MetalRuntime reason", err, ex.starts)
	}
}

func TestCheckExtraArgs_MetalRuntimeReason(t *testing.T) {
	err := policy.CheckExtraArgs(policy.ArgsInput{Runtime: "strata", Args: []string{"--x"}, AllowUnsafe: true})
	if err == nil || !strings.Contains(err.Error(), "the MetalRuntime's spec.args") {
		t.Fatalf("CheckExtraArgs(strata) = %v, want the MetalRuntime reason even with AllowUnsafe", err)
	}
	if err := policy.CheckExtraArgs(policy.ArgsInput{Runtime: "dluth", Args: []string{"--x"}}); err == nil ||
		!strings.Contains(err.Error(), "extraArgs are not supported for this runtime") {
		t.Fatalf("CheckExtraArgs(dluth) = %v, want the built-in unsupported reason", err)
	}
}

func TestEnsureProcess_RefusesContextSizePlaceholderWithoutContextSize(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "streamer")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(),
		testMetalRuntime("streamer", "fake-engine", "{modelPath}", "--ctx", "{contextSize}"))
	err := a.ensureProcess(context.Background(), isvc)
	if err == nil || !strings.Contains(err.Error(), "set spec.contextSize") || ex.starts != 0 {
		t.Fatalf("err = %v starts = %d, want a spec.contextSize refusal and no start", err, ex.starts)
	}
}

// TestEnsureProcess_MetalRuntimeStarts: a MetalRuntime starts through the
// MetalRuntime executor with its programs resolved and the admitted charge
// for {memoryMiB}, and the process carries the served name and a spec hash
// that folds in the MetalRuntime.
func TestEnsureProcess_MetalRuntimeStarts(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "swiftlm")
	a, ex, dir := metalRuntimeAgent(t, isvc, refusalModel(), realEngineMetalRuntimeObject(t, "swiftlm"))
	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	rt := ex.lastCfg.MetalRuntime
	wantProgram, _ := filepath.EvalSymlinks(filepath.Join(dir, "SwiftLM"))
	if ex.starts != 1 || rt == nil || rt.Name != "swiftlm" || rt.ProgramPaths["SwiftLM"] != wantProgram ||
		ex.lastCfg.AdmittedMemoryBytes != 7<<30 {
		t.Fatalf("starts = %d cfg = %+v, want one start of swiftlm from %s charged 7 GiB", ex.starts, ex.lastCfg,
			wantProgram)
	}
	p := a.processes["default/svc"]
	if p == nil || p.ServedModel != refusalModelName || p.Runtime != "swiftlm" {
		t.Fatalf("process = %+v, want runtime swiftlm serving %q", p, refusalModelName)
	}
	if p.SpecHash != a.desiredSpecHash(isvc) || p.SpecHash == computeSpecHash(isvc) {
		t.Errorf("process spec hash %q, want the MetalRuntime digest folded in", p.SpecHash)
	}
}

func TestEstimateServiceMemory_MetalRuntime(t *testing.T) {
	streamer := testMetalRuntime("streamer", "fake-engine", "{modelPath}")
	streamer.Spec.Memory = inferencev1alpha1.MetalRuntimeMemory{ModelFileFraction: "0.25"}
	a, _, _ := metalRuntimeAgent(t, realEngineMetalRuntimeObject(t, "colibri"), streamer)
	model := refusalModel()
	model.Spec.Source = "qwen"
	modelDir := filepath.Join(a.config.ModelStorePath, "qwen")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "weights.bin"), make([]byte, 4<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	colibri := metalRuntimeISVC("svc", "colibri")
	if got, err := a.estimateServiceMemory(ctx, colibri, model, 2048, "", ""); err != nil || got.TotalBytes != 12<<30 {
		t.Fatalf("residentBytes estimate = %+v, %v; want 12 GiB", got, err)
	}
	colibri.Spec.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: "3Gi"}
	if got, err := a.estimateServiceMemory(ctx, colibri, model, 2048, "", ""); err != nil || got.TotalBytes != 3<<30 {
		t.Fatalf("spec.resources.memory 3Gi: estimate = %+v, %v; want it to replace the MetalRuntime's 12 GiB", got, err)
	}
	fraction, err := a.estimateServiceMemory(ctx, metalRuntimeISVC("svc", "streamer"), model, 4096, "", "")
	if want := uint64(1<<20) + engineOverheadBytes; err != nil || fraction.TotalBytes != want {
		t.Fatalf("modelFileFraction estimate = %+v, %v; want 0.25 x 4 MiB + overhead = %d", fraction, err, want)
	}

	llama := refusalISVC("svc")
	llama.Spec.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: "3Gi"}
	if got, err := a.estimateServiceMemory(ctx, llama, model, 2048, "", ""); err == nil && got.TotalBytes == 3<<30 {
		t.Error("spec.resources.memory replaced a llama.cpp service's estimate")
	}
}

// TestDesiredSpecHash_FollowsItsMetalRuntime: editing the service's
// MetalRuntime or moving its binary on the host changes its desired hash (so
// the next reconcile restarts it), editing another MetalRuntime does not, and
// a built-in service keeps computeSpecHash.
func TestDesiredSpecHash_FollowsItsMetalRuntime(t *testing.T) {
	strata, colibri := realEngineMetalRuntimeObject(t, "strata"), realEngineMetalRuntimeObject(t, "colibri")
	a, _, dir := metalRuntimeAgent(t, strata, colibri)
	ctx := context.Background()
	isvc := metalRuntimeISVC("svc", "strata")
	before := a.desiredSpecHash(isvc)
	if before == computeSpecHash(isvc) {
		t.Fatal("desired hash of a MetalRuntime service does not fold in its MetalRuntime")
	}

	colibri.Spec.Args = append(colibri.Spec.Args, "--other")
	if err := a.config.K8sClient.Update(ctx, colibri); err != nil {
		t.Fatal(err)
	}
	if err := a.metalRuntimes.refresh(ctx, a.config.K8sClient, "default"); err != nil {
		t.Fatal(err)
	}
	if got := a.desiredSpecHash(isvc); got != before || !a.runsDesiredSpec(before, isvc) {
		t.Error("editing another MetalRuntime changed the service's desired hash")
	}

	moved := t.TempDir()
	writeProgram(t, moved, "strata", "exit 0\n")
	fake := a.binaryRules.lookPath
	a.binaryRules.lookPath = func(file string) (string, error) {
		if file == "strata" {
			return filepath.Join(moved, "strata"), nil
		}
		return fake(file)
	}
	if a.desiredSpecHash(isvc) == before || a.runsDesiredSpec(before, isvc) {
		t.Error("the binary resolving to another path left the desired hash unchanged")
	}
	a.binaryRules.lookPath = fake

	strata.Spec.Args = append(strata.Spec.Args, "--no-expert-cache")
	if err := a.config.K8sClient.Update(ctx, strata); err != nil {
		t.Fatal(err)
	}
	if err := a.metalRuntimes.refresh(ctx, a.config.K8sClient, "default"); err != nil {
		t.Fatal(err)
	}
	if a.desiredSpecHash(isvc) == before || a.runsDesiredSpec(before, isvc) {
		t.Error("editing the service's MetalRuntime left its desired hash unchanged")
	}
	_ = dir

	llama := refusalISVC("svc")
	if a.desiredSpecHash(llama) != computeSpecHash(llama) || !a.runsDesiredSpec(computeSpecHash(llama), llama) {
		t.Error("a llama.cpp service's desired hash is not computeSpecHash")
	}
}

func TestDesiredSpecHash_ReplicasOneAndUnsetAreTheSameEngine(t *testing.T) {
	a, _, _ := metalRuntimeAgent(t, realEngineMetalRuntimeObject(t, "strata"))
	isvc := metalRuntimeISVC("svc", "strata")
	unset := a.desiredSpecHash(isvc)
	isvc.Spec.Replicas = ptr.To(int32(1))
	if !a.runsDesiredSpec(unset, isvc) {
		t.Error("setting replicas 1 would restart a MetalRuntime engine started with replicas unset")
	}
}

// TestRefreshMetalRuntimes_RequeuesTheServicesOfAChangedMetalRuntime: the
// watcher's refresh asks it to deliver again every running service whose
// MetalRuntime was edited or deleted, and no other.
func TestRefreshMetalRuntimes_RequeuesTheServicesOfAChangedMetalRuntime(t *testing.T) {
	strata, colibri := realEngineMetalRuntimeObject(t, "strata"), realEngineMetalRuntimeObject(t, "colibri")
	a, _, _ := metalRuntimeAgent(t, strata, colibri)
	ctx := context.Background()
	a.watcher = a.newWatcher()
	for _, name := range []string{"strata", "colibri"} {
		rt, err := a.metalRuntimeOf(metalRuntimeISVC("svc-"+name, name))
		if err != nil {
			t.Fatal(err)
		}
		a.processes["default/svc-"+name] = &ManagedProcess{Name: "svc-" + name, Namespace: "default", Runtime: name,
			MetalRuntime: &metalRuntimeEngine{Name: name, Digest: rt.digest()}}
	}
	a.refreshMetalRuntimes(ctx)
	if a.watcher.takeRequeue("default/svc-strata") || a.watcher.takeRequeue("default/svc-colibri") {
		t.Fatal("an unchanged MetalRuntime requeued its services")
	}

	strata.Spec.Args = append(strata.Spec.Args, "--dspark", "off")
	if err := a.config.K8sClient.Update(ctx, strata); err != nil {
		t.Fatal(err)
	}
	if err := a.config.K8sClient.Delete(ctx, colibri); err != nil {
		t.Fatal(err)
	}
	a.refreshMetalRuntimes(ctx)
	if !a.watcher.takeRequeue("default/svc-strata") {
		t.Error("editing strata did not requeue its service")
	}
	if !a.watcher.takeRequeue("default/svc-colibri") {
		t.Error("deleting colibri did not requeue its service")
	}
}

// TestWatcher_RefreshesMetalRuntimesBeforeItsEvents: the watcher runs its
// MetalRuntime refresh after each successful list.
func TestWatcher_RefreshesMetalRuntimesBeforeItsEvents(t *testing.T) {
	a, _, _ := metalRuntimeAgent(t)
	w := NewInferenceServiceWatcher(a.config.K8sClient, "default", newNopLogger())
	var refreshes atomic.Int32
	w.SetMetalRuntimeRefresh(func(context.Context) { refreshes.Add(1) })
	if _, err := w.list(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refreshes.Load() != 1 {
		t.Errorf("refreshes = %d after one list, want 1", refreshes.Load())
	}
}

// TestEnsureProcess_DeletedMetalRuntimeStopsTheEngine: a running service whose
// MetalRuntime is gone is stopped and refused, not left running.
func TestEnsureProcess_DeletedMetalRuntimeStopsTheEngine(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "strata")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel())
	a.processes["default/svc"] = &ManagedProcess{Name: "svc", Namespace: "default", PID: 4242, Port: 18080,
		Runtime: "strata", SpecHash: "started-with-strata", Healthy: true,
		MetalRuntime: &metalRuntimeEngine{Name: "strata", GracePeriodSeconds: 10}}
	err := a.ensureProcess(context.Background(), isvc)
	if err == nil || !strings.Contains(err.Error(), `no built-in runtime or MetalRuntime named "strata"`) {
		t.Fatalf("err = %v, want the missing MetalRuntime refusal", err)
	}
	if !slices.Equal(ex.stopped, []int{4242}) || a.processes["default/svc"] != nil {
		t.Fatalf("stopped = %v, process kept = %v; want engine 4242 stopped", ex.stopped, a.processes["default/svc"] != nil)
	}
}

// TestEnsureProcess_UnreadyDaemonModelIsNotLoadedAgain: a daemon's model that
// stopped serving (unloaded out of band) keeps its process, unhealthy, and the
// reconcile does not load it again: stopped stays stopped.
func TestEnsureProcess_UnreadyDaemonModelIsNotLoadedAgain(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "magnitude")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), realEngineMetalRuntimeObject(t, "magnitude"))
	a.processes["default/svc"] = &ManagedProcess{Name: "svc", Namespace: "default", Port: 10100,
		Runtime: "magnitude", SpecHash: a.desiredSpecHash(isvc), Healthy: false,
		MetalRuntime: &metalRuntimeEngine{Name: "magnitude", Daemon: true}}
	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	if ex.starts != 0 || len(ex.stopped) != 0 {
		t.Fatalf("starts = %d stopped = %v, want the unready model left alone", ex.starts, ex.stopped)
	}
}

// stopTestEngine is a MetalRuntime binary engine with a preStop running the
// program "drain" and a grace period of graceSeconds.
func stopTestEngine(graceSeconds int64) *ManagedProcess {
	return &ManagedProcess{Name: "svc", Namespace: "default", PID: 4242, Port: 18080, Runtime: "fake",
		MetalRuntime: &metalRuntimeEngine{Name: "fake", PreStop: execLifecycle("drain"),
			GracePeriodSeconds: graceSeconds}}
}

// TestStopMetalRuntimeEngine_PreStopRunsBeforeSIGTERM: the engine is
// signalled only after its preStop has finished, with what is left of the
// grace period.
func TestStopMetalRuntimeEngine_PreStopRunsBeforeSIGTERM(t *testing.T) {
	a, ex, dir := metalRuntimeAgent(t)
	drained := filepath.Join(t.TempDir(), "drained")
	writeProgram(t, dir, "drain", "sleep 0.3\ntouch '"+drained+"'\n")
	var drainedAtStop bool
	ex.onStop = func() { _, err := os.Stat(drained); drainedAtStop = err == nil }
	if err := a.stopMetalRuntimeEngine(stopTestEngine(10)); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !slices.Equal(ex.stopped, []int{4242}) || !drainedAtStop {
		t.Fatalf("stopped = %v, preStop done at SIGTERM = %v; want preStop first, then the stop", ex.stopped,
			drainedAtStop)
	}
	if ex.stopGrace > 10*time.Second || ex.stopGrace < 9*time.Second {
		t.Errorf("SIGTERM grace = %s, want what preStop left of 10s", ex.stopGrace)
	}
}

// TestStopMetalRuntimeEngine_PreStopIsBoundedByTheGracePeriod: a preStop that
// outlives the grace period is cut off, and the engine still gets
// minimumGraceAfterPreStop before SIGKILL.
func TestStopMetalRuntimeEngine_PreStopIsBoundedByTheGracePeriod(t *testing.T) {
	a, ex, dir := metalRuntimeAgent(t)
	writeProgram(t, dir, "drain", "exec sleep 30\n")
	start := time.Now()
	if err := a.stopMetalRuntimeEngine(stopTestEngine(1)); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("stop took %s with a 1s grace period", elapsed)
	}
	if !slices.Equal(ex.stopped, []int{4242}) || ex.stopGrace != minimumGraceAfterPreStop {
		t.Fatalf("stopped = %v grace = %s, want the engine stopped with %s", ex.stopped, ex.stopGrace,
			minimumGraceAfterPreStop)
	}
}

// TestStopMetalRuntimeEngine_DaemonRunsOnlyPreStop: stopping a daemon's model
// unloads it with preStop and signals nothing; an unload that fails is the
// stop's failure.
func TestStopMetalRuntimeEngine_DaemonRunsOnlyPreStop(t *testing.T) {
	a, ex, dir := metalRuntimeAgent(t)
	log := filepath.Join(t.TempDir(), "loader.log")
	writeProgram(t, dir, "loader", `echo "$1 $2" >> '`+log+`'`+"\n")
	model := &ManagedProcess{Name: "svc", Namespace: "default", Port: 10100, ModelID: "glimmer", Runtime: "magnitude",
		MetalRuntime: &metalRuntimeEngine{Name: "magnitude", Daemon: true,
			PreStop: execLifecycle("loader", "unload", "glimmer"), GracePeriodSeconds: 10}}
	if err := a.stopMetalRuntimeEngine(model); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := readLines(t, log); !slices.Equal(got, []string{"unload glimmer"}) || len(ex.stopped) != 0 {
		t.Fatalf("loader ran %q, stopped = %v; want one unload and no signal", got, ex.stopped)
	}
	writeProgram(t, dir, "loader", "exit 1\n")
	if err := a.stopMetalRuntimeEngine(model); err == nil || !strings.Contains(err.Error(), "unloads model") {
		t.Fatalf("stop with a failing unload = %v, want the failure", err)
	}
}

// TestServableMetalRuntimes: the MetalNode report lists the MetalRuntimes
// whose programs resolve here, sorted, and leaves out one in a system
// directory and one whose binary is missing.
func TestServableMetalRuntimes(t *testing.T) {
	systemShell(t)
	objs := make([]runtimeObject, 0, 6)
	objs = append(objs, testMetalRuntime("shell", "sh"), testMetalRuntime("absent", "not-installed"))
	for _, name := range []string{"strata", "colibri", "swiftlm", "magnitude"} {
		objs = append(objs, realEngineMetalRuntimeObject(t, name))
	}
	a, _, _ := metalRuntimeAgent(t, objs...)
	fake := a.binaryRules.lookPath
	a.binaryRules.lookPath = func(file string) (string, error) {
		if file == "sh" {
			return "/bin/sh", nil
		}
		return fake(file)
	}
	if got := a.servableMetalRuntimes(); !slices.Equal(got, []string{"colibri", "magnitude", "strata", "swiftlm"}) {
		t.Errorf("servable = %v, want the four real engines", got)
	}
	if got := a.metalNodeReport(context.Background()).ServableMetalRuntimes; len(got) != 4 {
		t.Errorf("report servableMetalRuntimes = %v, want the four real engines", got)
	}
}

func TestIngress_MetalRuntimeGetsTheCommonRoutes(t *testing.T) {
	if !ingress.Allowed("strata", "POST", "/v1/chat/completions") || !ingress.Allowed("strata", "GET", "/v1/models") {
		t.Error("a MetalRuntime is refused the common /v1 routes")
	}
	if ingress.Allowed("strata", "POST", "/tokenize") {
		t.Error("a MetalRuntime is allowed a route outside the common set")
	}
	if ingress.Allowed("generic", "POST", "/v1/chat/completions") {
		t.Error("runtime generic, built in with no allowlist, is allowed routes")
	}
}

func TestRoute_CarriesTheDaemonAPIPrefix(t *testing.T) {
	a := newTestAgent()
	a.processes["default/svc"] = &ManagedProcess{Name: "svc", Namespace: "default", Port: 10100, Runtime: "magnitude",
		Healthy: true, MetalRuntime: &metalRuntimeEngine{Name: "magnitude", Daemon: true, APIPrefix: "/inference/v1"}}
	route, ok := a.Route("default", "svc")
	if !ok || route.APIPrefix != "/inference/v1" || route.Port != 10100 {
		t.Fatalf("route = %+v, want the daemon's port and apiPrefix", route)
	}
	if b := a.backends(); len(b) != 1 || b[0].apiPrefix != "/inference/v1" {
		t.Fatalf("client proxy backends = %+v, want the daemon's apiPrefix", b)
	}
}

// writeMetalRuntimeRecord writes the records of a binary MetalRuntime engine
// (PID 4242) of MetalRuntime name on port, probed for readiness on /ready, as
// its spawn and store would.
func writeMetalRuntimeRecord(t *testing.T, a *MetalAgent, name string, port int) {
	t.Helper()
	engine := &metalRuntimeEngine{Name: name, Digest: "d", Probes: metalRuntimeProbes{Readiness: httpGetProbe("/ready")}}
	if err := a.engineRecords.WriteProvisional("default", "svc", name, SpawnedProcess{
		PID: 4242, PGID: 4242, Port: port, Executable: "/bin/engine", BindHost: engineBindHost, MetalRuntime: engine,
	}); err != nil {
		t.Fatal(err)
	}
	writeRunning(t, a, &ManagedProcess{Name: "svc", Namespace: "default", PID: 4242, Port: port,
		Runtime: name, MetalRuntime: engine, SpecHash: "h"})
}

// writeDaemonRecord writes the record of a model (no PID) in the daemon
// MetalRuntime name on port, unloaded with the program "loader".
func writeDaemonRecord(t *testing.T, a *MetalAgent, name string, port int) {
	t.Helper()
	writeRunning(t, a, &ManagedProcess{Name: "svc", Namespace: "default", Port: port, ModelID: "glimmer",
		Runtime: name, SpecHash: "h", MetalRuntime: &metalRuntimeEngine{Name: name, Daemon: true,
			Probes:  metalRuntimeProbes{Readiness: httpGetProbe("/ready")},
			PreStop: execLifecycle("loader", "unload", "glimmer"), GracePeriodSeconds: 10}})
}

// TestAdopt_MetalRuntimeEngineIsProbedWithItsRecordedProbe: adoption decides
// whether an engine serves with the readiness probe its record holds, not the
// health checker's /health.
func TestAdopt_MetalRuntimeEngineIsProbedWithItsRecordedProbe(t *testing.T) {
	var probedPath atomic.Value
	port := healthServerPort(t, func(w http.ResponseWriter, r *http.Request) {
		probedPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
	in := adoptInspector{tokens: map[int]string{4242: "t1"}, exes: map[int]string{4242: "/bin/engine"}}
	a, sent := newAdoptAgent(t, in, false, map[int]bool{4242: true})
	if err := a.config.K8sClient.Create(context.Background(), testMetalRuntime("fake", "fake-engine")); err != nil {
		t.Fatal(err)
	}
	writeMetalRuntimeRecord(t, a, "fake", port)

	if !a.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("an engine whose MetalRuntime still exists was not adopted")
	}
	p := a.processes["default/svc"]
	if p == nil || p.MetalRuntime == nil || p.MetalRuntime.Name != "fake" || !p.Healthy {
		t.Fatalf("adopted process = %+v, want healthy with MetalRuntime fake restored", p)
	}
	if got, _ := probedPath.Load().(string); got != "/ready" {
		t.Errorf("adoption probed %q, want the recorded readiness path /ready", got)
	}
	onlyProbes(t, *sent, "an adopted MetalRuntime engine")
}

func TestAdopt_EngineOfADeletedMetalRuntimeIsStopped(t *testing.T) {
	in := adoptInspector{tokens: map[int]string{4242: "t1"}, exes: map[int]string{4242: "/bin/engine"}}
	a, sent := newAdoptAgent(t, in, true, map[int]bool{4242: true})
	writeMetalRuntimeRecord(t, a, "deleted", 18080)
	before := testutil.ToFloat64(engineAdoptionsTotal.WithLabelValues(adoptionStopped))

	if a.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("adopted an engine whose MetalRuntime was deleted")
	}
	requireStoppedAsGroup(t, a, *sent, before)
}

// TestAdopt_UnlistableMetalRuntimesAdoptTheEngine: when MetalRuntimes cannot
// be listed, adoption knows nothing and adopts; the reconcile decides once a
// list succeeds.
func TestAdopt_UnlistableMetalRuntimesAdoptTheEngine(t *testing.T) {
	in := adoptInspector{tokens: map[int]string{4242: "t1"}, exes: map[int]string{4242: "/bin/engine"}}
	a, sent := newAdoptAgent(t, in, true, map[int]bool{4242: true})
	a.config.K8sClient = failingListClient{Client: a.config.K8sClient}
	writeMetalRuntimeRecord(t, a, "unknown", healthyPort(t))
	if !a.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("an engine was not adopted although its MetalRuntime could not be looked up")
	}
	onlyProbes(t, *sent, "an engine whose MetalRuntime is unknown")
}

// failingListClient fails every List.
type failingListClient struct{ client.Client }

func (failingListClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("API unreachable")
}

// TestAdopt_DaemonModelIsReattachedWhileItServes: a daemon model has no PID;
// it is re-attached when its readiness probe passes, as an Ollama model is,
// and discarded, not unloaded, when it does not.
func TestAdopt_DaemonModelIsReattachedWhileItServes(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	port := statusServer(t, &status)
	in := adoptInspector{}
	a, sent := newAdoptAgent(t, in, false, nil)
	if err := a.config.K8sClient.Create(context.Background(),
		testDaemonMetalRuntime("magnitude", port, "")); err != nil {
		t.Fatal(err)
	}
	writeDaemonRecord(t, a, "magnitude", port)
	if !a.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("a serving daemon model was not re-attached")
	}
	if p := a.processes["default/svc"]; p == nil || p.PID != 0 || p.MetalRuntime == nil || !p.MetalRuntime.Daemon {
		t.Fatalf("re-attached process = %+v, want the daemon model with no PID", p)
	}
	onlyProbes(t, *sent, "a daemon model")

	b, _ := newAdoptAgent(t, in, false, nil)
	if err := b.config.K8sClient.Create(context.Background(),
		testDaemonMetalRuntime("magnitude", port, "")); err != nil {
		t.Fatal(err)
	}
	writeDaemonRecord(t, b, "magnitude", port)
	status.Store(http.StatusServiceUnavailable)
	if b.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("a daemon model that does not serve was re-attached")
	}
}

// TestAdopt_DaemonModelOfADeletedMetalRuntimeIsUnloaded: the recorded preStop
// unloads a model whose daemon MetalRuntime was deleted.
func TestAdopt_DaemonModelOfADeletedMetalRuntimeIsUnloaded(t *testing.T) {
	a, _ := newAdoptAgent(t, adoptInspector{}, false, nil)
	rules, dir := fakeProgramRules(t)
	a.binaryRules = rules
	log := filepath.Join(t.TempDir(), "loader.log")
	writeProgram(t, dir, "loader", `echo "$1 $2" >> '`+log+`'`+"\n")
	writeDaemonRecord(t, a, "magnitude", healthyPort(t))
	if a.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("re-attached a model whose daemon MetalRuntime was deleted")
	}
	if got := readLines(t, log); !slices.Equal(got, []string{"unload glimmer"}) {
		t.Errorf("loader ran %q, want the recorded unload", got)
	}
}

func TestEngineRecord_MetalRuntimeRoundTrips(t *testing.T) {
	in := adoptInspector{tokens: map[int]string{4242: "t1"}, exes: map[int]string{4242: "/bin/engine"}}
	a, _ := newAdoptAgent(t, in, true, map[int]bool{4242: true})
	writeMetalRuntimeRecord(t, a, "fake", 18080)
	rec, ok := a.engineRecords.read("default", "svc")
	if !ok || rec.Runtime != "fake" || rec.MetalRuntime == nil || rec.MetalRuntime.Name != "fake" ||
		rec.MetalRuntime.Digest != "d" || rec.MetalRuntime.Probes.Readiness.HTTPGet.Path != "/ready" {
		t.Fatalf("record = %+v, want MetalRuntime fake with its digest and probes", rec)
	}
	writeRunning(t, a, &ManagedProcess{Name: "llama", Namespace: "default", PID: 4242, Runtime: runtimeLlamaServer})
	if data, _ := os.ReadFile(filepath.Join(a.engineRecords.Dir(), "default_llama.json")); strings.Contains(
		string(data), "metalRuntime") {
		t.Error("a record without a MetalRuntime writes the field")
	}
}

func TestValidateRuntimeFormat_MetalRuntimeTakesAnyFormat(t *testing.T) {
	a := newTestAgent()
	for _, format := range []string{"", "gguf", "mlx", "safetensors"} {
		model := refusalModel()
		model.Spec.Format = format
		if err := a.validateRuntimeFormat(model, "strata"); err != nil {
			t.Errorf("format %q refused for a MetalRuntime: %v", format, err)
		}
	}
}

func TestEngineServedName_MetalRuntime(t *testing.T) {
	if got := engineServedName("strata", ExecutorConfig{Name: "svc", ServedModelName: "qwen"}); got != "qwen" {
		t.Errorf("served name = %q, want the modelRef qwen", got)
	}
	if got := engineServedName("strata", ExecutorConfig{Name: "svc"}); got != "svc" {
		t.Errorf("served name = %q, want the InferenceService name", got)
	}
	if got := engineServedName("generic", ExecutorConfig{Name: "svc", ServedModelName: "qwen"}); got != "" {
		t.Errorf("generic served name = %q, want none", got)
	}
}

// TestStopManagedProcess_MetalRuntimeUsesItsOwnStop: a MetalRuntime process
// is stopped through stopMetalRuntimeEngine, never a built-in executor.
func TestStopManagedProcess_MetalRuntimeUsesItsOwnStop(t *testing.T) {
	a, ex, _ := metalRuntimeAgent(t)
	builtIn := &recordingExecutor{}
	a.executors[runtimeLlamaServer] = builtIn
	proc := &ManagedProcess{Name: "svc", Namespace: "default", PID: 4242, Runtime: "fake",
		MetalRuntime: &metalRuntimeEngine{Name: "fake", GracePeriodSeconds: 5}}
	if err := a.stopManagedProcess(context.Background(), proc, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ex.stopped, []int{4242}) || len(builtIn.stopped) != 0 || ex.stopGrace > 5*time.Second ||
		ex.stopGrace < 4*time.Second {
		t.Fatalf("MetalRuntime stops = %v (grace %s), built-in stops = %v", ex.stopped, ex.stopGrace, builtIn.stopped)
	}
}

// TestBuildExecutors_RegistersNoGenericExecutor: runtime generic keeps no
// metal-agent executor; MetalRuntimes have their own.
func TestBuildExecutors_RegistersNoGenericExecutor(t *testing.T) {
	a := NewMetalAgent(MetalAgentConfig{ModelStorePath: t.TempDir()})
	a.buildExecutors()
	if _, ok := a.executors["generic"]; ok {
		t.Error("an executor is registered for runtime generic")
	}
	metalRuntimeExec, ok := a.metalRuntimeExecutor.(*MetalRuntimeExecutor)
	if !ok || metalRuntimeExec.downloader == nil {
		t.Fatalf("metalRuntimeExecutor = %T, want a MetalRuntimeExecutor with a downloader", a.metalRuntimeExecutor)
	}
}

// TestEnsureProcess_DaemonServesTheModelUnderItsOwnID: a daemon MetalRuntime
// is told the daemon's id for the Model as {servedModel}, from the function
// the router compiles its served model with; a binary MetalRuntime on the
// same Model keeps the modelRef.
func TestEnsureProcess_DaemonServesTheModelUnderItsOwnID(t *testing.T) {
	model := refusalModel()
	model.Spec.Source = "hf://bartowski/Glimmer-GGUF/Glimmer-Q4_K_M.gguf"
	daemon := metalRuntimeISVC("daemon-svc", "magnitude")
	binary := metalRuntimeISVC("binary-svc", "strata")
	a, ex, _ := metalRuntimeAgent(t, daemon, binary, model, realEngineMetalRuntimeObject(t, "magnitude"),
		realEngineMetalRuntimeObject(t, "strata"))
	want := inferencev1alpha1.MetalRuntimeDaemonModelID(model)
	if want == refusalModelName {
		t.Fatalf("the fixture's daemon id %q is the modelRef; it would not tell the two apart", want)
	}
	if err := a.ensureProcess(context.Background(), daemon); err != nil {
		t.Fatalf("ensureProcess(daemon): %v", err)
	}
	if ex.lastCfg.ServedModelName != want || a.processes["default/daemon-svc"].ServedModel != want {
		t.Fatalf("daemon served model = %q (process %q), want %q", ex.lastCfg.ServedModelName,
			a.processes["default/daemon-svc"].ServedModel, want)
	}
	if err := a.ensureProcess(context.Background(), binary); err != nil {
		t.Fatalf("ensureProcess(binary): %v", err)
	}
	if ex.lastCfg.ServedModelName != refusalModelName {
		t.Fatalf("binary served model = %q, want the modelRef %q", ex.lastCfg.ServedModelName, refusalModelName)
	}
}

// systemoneRoute is laya-hailo10h's extra route.
var systemoneRoute = ingress.EngineRoute{Method: http.MethodPost, Path: "/v1/systemone"}

// TestEngineRoutes_ReachTheIngressAndTheClientProxy: the routes an engine
// declares go with its route and its client proxy backend.
func TestEngineRoutes_ReachTheIngressAndTheClientProxy(t *testing.T) {
	a := newTestAgent()
	a.processes["pi5/laya"] = &ManagedProcess{Name: "laya", Namespace: "pi5", Port: 18080, Runtime: "laya-hailo10h",
		Healthy: true, MetalRuntime: &metalRuntimeEngine{Name: "laya-hailo10h",
			Routes: []ingress.EngineRoute{systemoneRoute}}}
	route, ok := a.Route("pi5", "laya")
	if !ok || !slices.Equal(route.EngineRoutes, []ingress.EngineRoute{systemoneRoute}) {
		t.Fatalf("route = %+v, want the engine's POST /v1/systemone", route)
	}
	if b := a.backends(); len(b) != 1 || !slices.Equal(b[0].engineRoutes, []ingress.EngineRoute{systemoneRoute}) {
		t.Fatalf("client proxy backends = %+v, want the engine's routes", b)
	}
}

// TestAdopt_EngineRoutesComeBack: an adopted engine is allowed the routes its
// MetalRuntime declared when it started, from its record.
func TestAdopt_EngineRoutesComeBack(t *testing.T) {
	in := adoptInspector{tokens: map[int]string{4242: "t1"}, exes: map[int]string{4242: "/bin/engine"}}
	a, _ := newAdoptAgent(t, in, true, map[int]bool{4242: true})
	laya := testMetalRuntime("laya-hailo10h", "laya-hailo10h")
	if err := a.config.K8sClient.Create(context.Background(), laya); err != nil {
		t.Fatal(err)
	}
	engine := &metalRuntimeEngine{Name: "laya-hailo10h", Digest: "d", Routes: []ingress.EngineRoute{systemoneRoute},
		Probes: metalRuntimeProbes{Readiness: httpGetProbe("/health")}}
	if err := a.engineRecords.WriteProvisional("default", "svc", "laya-hailo10h", SpawnedProcess{
		PID: 4242, PGID: 4242, Port: healthyPort(t), Executable: "/bin/engine", BindHost: engineBindHost,
		MetalRuntime: engine,
	}); err != nil {
		t.Fatal(err)
	}
	writeRunning(t, a, &ManagedProcess{Name: "svc", Namespace: "default", PID: 4242, Port: healthyPort(t),
		Runtime: "laya-hailo10h", MetalRuntime: engine, SpecHash: "h"})
	if !a.adoptEngines(context.Background())["default/svc"] {
		t.Fatal("the engine was not adopted")
	}
	route, ok := a.Route("default", "svc")
	if !ok || !ingress.Allowed(route.Runtime, http.MethodPost, "/v1/systemone", route.EngineRoutes...) {
		t.Fatalf("adopted route = %+v, want POST /v1/systemone allowed", route)
	}
}

func TestValidateMetalRuntimeRoute(t *testing.T) {
	if err := validateMetalRuntimeRoute(inferencev1alpha1.MetalRuntimeRoute{Method: "POST",
		Path: "/v1/systemone"}); err != nil {
		t.Errorf("POST /v1/systemone refused: %v", err)
	}
	for _, route := range []inferencev1alpha1.MetalRuntimeRoute{
		{Method: "PUT", Path: "/v1/x"}, {Method: "POST", Path: "v1/x"}, {Method: "POST", Path: "/v1/x/"},
		{Method: "POST", Path: "/v1//x"}, {Method: "POST", Path: "/v1/../x"}, {Method: "POST", Path: "/v1/x?y=1"},
		{Method: "POST", Path: "/"},
	} {
		if err := validateMetalRuntimeRoute(route); err == nil {
			t.Errorf("%s %s accepted", route.Method, route.Path)
		}
	}
}

// TestEnsureProcess_LayaHailo10hStartsWithItsRoute: the guide's laya-hailo10h
// MetalRuntime starts on the agent's default --runtime (ollama on the Pi)
// with its args rendered and POST /v1/systemone among its engine's routes.
func TestEnsureProcess_LayaHailo10hStartsWithItsRoute(t *testing.T) {
	isvc := metalRuntimeISVC("laya-hailo10h", "laya-hailo10h")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), realEngineMetalRuntimeObject(t, "laya-hailo10h"))
	a.config.Runtime = runtimeOllama
	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	rt := ex.lastCfg.MetalRuntime
	if ex.starts != 1 || rt == nil || !slices.Equal(rt.engineRoutes(), []ingress.EngineRoute{systemoneRoute}) ||
		ex.lastCfg.AdmittedMemoryBytes != 1536<<20 {
		t.Fatalf("starts = %d cfg = %+v, want laya-hailo10h with POST /v1/systemone charged 1536 MiB", ex.starts,
			ex.lastCfg)
	}
	args, err := renderTemplate(rt.Spec.Args, templateValues{ModelPath: "/m/laya-hailo10h.safetensors", Port: 8123,
		BindHost: "127.0.0.1"})
	want := []string{"--model", "/m/laya-hailo10h.safetensors", "--host", "127.0.0.1", "--port", "8123"}
	if err != nil || !slices.Equal(args, want) {
		t.Errorf("args = %q, %v; want %q", args, err, want)
	}
}
