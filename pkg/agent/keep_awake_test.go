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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/defilantech/llmkube/pkg/metalnode"
)

// fakePowerAssertion records the calls --keep-awake makes in place of IOKit.
type fakePowerAssertion struct {
	mu       sync.Mutex
	calls    []string
	heldName string
	holdErr  error
}

func (f *fakePowerAssertion) Hold(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "hold "+name)
	if f.holdErr != nil {
		return f.holdErr
	}
	f.heldName = name
	return nil
}

func (f *fakePowerAssertion) Release() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "release")
	f.heldName = ""
	return nil
}

func (f *fakePowerAssertion) held() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heldName
}

func (f *fakePowerAssertion) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// useFakePowerAssertion gives a the fake in place of the host's assertion,
// under mode.
func useFakePowerAssertion(t *testing.T, a *MetalAgent, mode string) *fakePowerAssertion {
	t.Helper()
	fake := &fakePowerAssertion{}
	a.keepAwake.mode = mode
	a.keepAwake.assertion = fake
	powerAssertionHeld.Set(0)
	t.Cleanup(func() { powerAssertionHeld.Set(0) })
	return fake
}

func TestPowerAssertionName(t *testing.T) {
	cases := []struct {
		mode    string
		engines keepAwakeEngines
		want    string
	}{
		{metalnode.KeepAwakeServing, keepAwakeEngines{}, ""},
		{metalnode.KeepAwakeServing, keepAwakeEngines{running: 1}, "llmkube-metal-agent: serving 1 model"},
		{metalnode.KeepAwakeServing, keepAwakeEngines{running: 3}, "llmkube-metal-agent: serving 3 models"},
		{metalnode.KeepAwakeServing, keepAwakeEngines{starting: 1}, "llmkube-metal-agent: serving 0 models, starting 1"},
		{metalnode.KeepAwakeServing, keepAwakeEngines{running: 2, starting: 1},
			"llmkube-metal-agent: serving 2 models, starting 1"},
		{metalnode.KeepAwakeAlways, keepAwakeEngines{}, "llmkube-metal-agent: serving 0 models"},
		{metalnode.KeepAwakeNever, keepAwakeEngines{running: 2}, ""},
	}
	for _, tc := range cases {
		if got := powerAssertionName(tc.mode, tc.engines); got != tc.want {
			t.Errorf("powerAssertionName(%s, %+v) = %q, want %q", tc.mode, tc.engines, got, tc.want)
		}
	}
}

// TestKeepAwake_HeldFromTheStartUntilTheEngineStops drives one engine through
// the agent's start and delete: the assertion is taken while the model loads,
// renamed once the engine runs, and released when it stops.
func TestKeepAwake_HeldFromTheStartUntilTheEngineStops(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-start")
	delete(f.agent.processes, f.key)
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	var heldWhileLoading string
	f.exec.afterSpawn = func() { heldWhileLoading = fake.held() }

	if err := f.agent.ensureProcess(context.Background(), f.isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	if want := "llmkube-metal-agent: serving 0 models, starting 1"; heldWhileLoading != want {
		t.Errorf("assertion while the engine loads = %q, want %q", heldWhileLoading, want)
	}
	if got, want := fake.held(), "llmkube-metal-agent: serving 1 model"; got != want {
		t.Fatalf("assertion once the engine runs = %q, want %q", got, want)
	}
	if got := testutil.ToFloat64(powerAssertionHeld); got != 1 {
		t.Errorf("power_assertion_held = %v while held, want 1", got)
	}
	if report := f.agent.metalNodeReport(context.Background()); report.KeepAwake != metalnode.KeepAwakeServing ||
		!report.SleepPrevented {
		t.Errorf("MetalNode report keepAwake/sleepPrevented = %q/%t, want serving/true",
			report.KeepAwake, report.SleepPrevented)
	}

	_ = f.agent.deleteProcess(context.Background(), f.key)
	if got := fake.held(); got != "" {
		t.Fatalf("assertion after the last engine stopped = %q, want released", got)
	}
	if got := testutil.ToFloat64(powerAssertionHeld); got != 0 {
		t.Errorf("power_assertion_held = %v after the release, want 0", got)
	}
	if report := f.agent.metalNodeReport(context.Background()); report.SleepPrevented {
		t.Error("MetalNode report says sleep is prevented after the release")
	}
	want := []string{
		"hold llmkube-metal-agent: serving 0 models, starting 1",
		"hold llmkube-metal-agent: serving 1 model",
		"release",
	}
	if got := fake.recorded(); !slices.Equal(got, want) {
		t.Errorf("assertion calls = %q, want %q", got, want)
	}
}

// TestKeepAwake_RenamedOnceTheEngineIsStored: the assertion names the engine
// as running from its store on, before its endpoint registers.
func TestKeepAwake_RenamedOnceTheEngineIsStored(t *testing.T) {
	var fake *fakePowerAssertion
	var heldAtRegistration string
	f := newRestartFixtureWith(t, "keep-awake-stored", &interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, isService := obj.(*corev1.Service); isService {
				heldAtRegistration = fake.held()
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	delete(f.agent.processes, f.key)
	fake = useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)

	if err := f.agent.ensureProcess(context.Background(), f.isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	if want := "llmkube-metal-agent: serving 1 model"; heldAtRegistration != want {
		t.Errorf("assertion while the endpoint registers = %q, want %q", heldAtRegistration, want)
	}
}

// TestKeepAwake_ReleasedAfterARefusedDownload: a start refused once it began,
// leaving no engine and no retry owed, gives the assertion back.
func TestKeepAwake_ReleasedAfterARefusedDownload(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-refused-download")
	delete(f.agent.processes, f.key)
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	f.exec.startErr = &ModelDownloadNoSpaceError{Path: "/models", Need: 8 << 30, Headroom: 10 << 30, Free: 1 << 30}

	_ = f.agent.ensureProcess(context.Background(), f.isvc)
	want := []string{"hold llmkube-metal-agent: serving 0 models, starting 1", "release"}
	if got := fake.recorded(); !slices.Equal(got, want) {
		t.Errorf("assertion calls = %q, want %q", got, want)
	}
}

// TestKeepAwake_KeptAcrossSeveralEnginesReleasedOnTheLast: each further
// engine renames the one assertion, and only the last engine's stop releases
// it.
func TestKeepAwake_KeptAcrossSeveralEnginesReleasedOnTheLast(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-several")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	f.agent.updateKeepAwake()
	for _, name := range []string{"second", "third"} {
		f.agent.mu.Lock()
		f.agent.processes["default/"+name] = &ManagedProcess{Name: name, Namespace: "default", PID: 2000,
			Port: 18081, Healthy: true, Runtime: runtimeLlamaServer}
		f.agent.mu.Unlock()
		f.agent.updateKeepAwake()
	}
	for _, key := range []string{"default/second", f.key, "default/third"} {
		_ = f.agent.deleteProcess(context.Background(), key)
	}

	want := []string{
		"hold llmkube-metal-agent: serving 1 model",
		"hold llmkube-metal-agent: serving 2 models",
		"hold llmkube-metal-agent: serving 3 models",
		"hold llmkube-metal-agent: serving 2 models",
		"hold llmkube-metal-agent: serving 1 model",
		"release",
	}
	if got := fake.recorded(); !slices.Equal(got, want) {
		t.Errorf("assertion calls = %q, want %q", got, want)
	}
}

// TestKeepAwake_HealthRestartKeepsTheAssertion: an unhealthy engine's stop
// and the restart after it never release the assertion.
func TestKeepAwake_HealthRestartKeepsTheAssertion(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-restart")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	f.agent.updateKeepAwake()

	f.probe(DefaultHealthFailureThreshold)
	if p := f.tracked(); p != nil {
		t.Fatalf("unhealthy engine PID %d still tracked", p.PID)
	}
	// The heartbeat's update, between the stop and the restart.
	f.agent.updateKeepAwake()
	if got, want := fake.held(), "llmkube-metal-agent: serving 0 models, starting 1"; got != want {
		t.Errorf("assertion while the restart is owed = %q, want %q", got, want)
	}
	f.agent.runDueRestarts(context.Background())
	if f.tracked() == nil {
		t.Fatal("no engine after the restart")
	}
	if got, want := fake.held(), "llmkube-metal-agent: serving 1 model"; got != want {
		t.Errorf("assertion after the restart = %q, want %q", got, want)
	}
	if slices.Contains(fake.recorded(), "release") {
		t.Errorf("assertion calls = %q, want no release", fake.recorded())
	}
}

// TestKeepAwake_FailedRestartKeepsTheAssertion: a health restart whose start
// fails is retried, and the assertion stays held for the retry.
func TestKeepAwake_FailedRestartKeepsTheAssertion(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-failed-restart")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	f.agent.updateKeepAwake()

	f.failFirstRestart(t)
	if got, want := fake.held(), "llmkube-metal-agent: serving 0 models, starting 1"; got != want {
		t.Errorf("assertion after the failed restart = %q, want %q", got, want)
	}
	if slices.Contains(fake.recorded(), "release") {
		t.Errorf("assertion calls = %q, want no release", fake.recorded())
	}
}

// TestKeepAwake_ReleasedWhenAServiceOwedARestartIsDeleted: deleting a service
// whose engine the health monitor stopped cancels its restart and releases
// the assertion.
func TestKeepAwake_ReleasedWhenAServiceOwedARestartIsDeleted(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-restart-deleted")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	f.agent.updateKeepAwake()

	f.probe(DefaultHealthFailureThreshold)
	_ = f.agent.deleteProcess(context.Background(), f.key)
	if got := fake.held(); got != "" {
		t.Errorf("assertion after the delete = %q, want released", got)
	}
}

// TestKeepAwake_ReleasedWhenDeletedWhileTheUnhealthyEngineStops: a delete
// handled while the health monitor stops the engine leaves no restart, and
// the assertion is released once the stop returns.
func TestKeepAwake_ReleasedWhenDeletedWhileTheUnhealthyEngineStops(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-delete-stopping")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	f.agent.updateKeepAwake()
	f.exec.onStop = func() {
		deleted := InferenceServiceEvent{Type: EventTypeDeleted, InferenceService: f.isvc}
		if err := f.agent.handleEvent(context.Background(), deleted); err != nil {
			t.Errorf("handleEvent(DELETED): %v", err)
		}
	}

	f.probe(DefaultHealthFailureThreshold)
	if got := fake.held(); got != "" {
		t.Errorf("assertion after the delete during the stop = %q, want released", got)
	}
}

// TestKeepAwake_HeartbeatUpdatesTheAssertion: a change no update call
// follows is picked up by the heartbeat loop.
func TestKeepAwake_HeartbeatUpdatesTheAssertion(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-heartbeat")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		f.agent.runHeartbeatLoop(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	f.agent.wakeHeartbeat()
	want := "llmkube-metal-agent: serving 1 model"
	deadline := time.Now().Add(5 * time.Second)
	for fake.held() != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := fake.held(); got != want {
		t.Errorf("assertion after a heartbeat = %q, want %q", got, want)
	}
}

// TestKeepAwake_HeldAgainForAdoptedEngines: an agent restart adopts the
// engines the previous agent left running, and takes the assertion again,
// which powerd dropped with the previous agent's process.
func TestKeepAwake_HeldAgainForAdoptedEngines(t *testing.T) {
	in := adoptInspector{tokens: map[int]string{4242: "t1"}, exes: map[int]string{4242: "/bin/engine"}}
	a, _ := newAdoptAgent(t, in, true, map[int]bool{4242: true})
	writeSpawned(t, a)
	writeRunning(t, a, &ManagedProcess{Name: "svc", Namespace: "default", PID: 4242, Port: 18080,
		Runtime: runtimeLlamaServer, StartedAt: time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)})
	fake := useFakePowerAssertion(t, a, metalnode.KeepAwakeServing)

	if adopted := a.adoptEngines(context.Background()); !adopted["default/svc"] {
		t.Fatalf("adopted = %v, want default/svc", adopted)
	}
	if got, want := fake.held(), "llmkube-metal-agent: serving 1 model"; got != want {
		t.Errorf("assertion after adoption = %q, want %q", got, want)
	}
}

// TestKeepAwake_Modes: always holds the assertion with no engine from the
// agent's start (adoption is its first step), never holds none with engines
// running.
func TestKeepAwake_Modes(t *testing.T) {
	a, _ := newAdoptAgent(t, adoptInspector{}, true, nil)
	always := useFakePowerAssertion(t, a, metalnode.KeepAwakeAlways)
	a.adoptEngines(context.Background())
	if got, want := always.held(), "llmkube-metal-agent: serving 0 models"; got != want {
		t.Errorf("always with no engine: assertion = %q, want %q", got, want)
	}

	f := newRestartFixture(t, "keep-awake-never")
	never := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeNever)
	f.agent.updateKeepAwake()
	_ = f.agent.deleteProcess(context.Background(), f.key)
	if got := never.recorded(); len(got) != 0 {
		t.Errorf("never: assertion calls = %q, want none", got)
	}
	if mode, prevented := f.agent.keepAwakeReport(); mode != metalnode.KeepAwakeNever || prevented {
		t.Errorf("never: report = %q/%t, want never/false", mode, prevented)
	}
}

// TestKeepAwake_FailedHoldIsRetried: a hold powerd refuses leaves the
// assertion unheld and is tried again on the next update.
func TestKeepAwake_FailedHoldIsRetried(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-retry")
	fake := useFakePowerAssertion(t, f.agent, metalnode.KeepAwakeServing)
	fake.holdErr = errors.New("IOReturn 0xe00002c2")
	f.agent.updateKeepAwake()
	if _, prevented := f.agent.keepAwakeReport(); prevented {
		t.Error("report says sleep is prevented after a failed hold")
	}
	if got := testutil.ToFloat64(powerAssertionHeld); got != 0 {
		t.Errorf("power_assertion_held = %v after a failed hold, want 0", got)
	}

	fake.mu.Lock()
	fake.holdErr = nil
	fake.mu.Unlock()
	f.agent.updateKeepAwake()
	if got, want := fake.held(), "llmkube-metal-agent: serving 1 model"; got != want {
		t.Errorf("assertion after the retry = %q, want %q", got, want)
	}
}

// TestKeepAwake_NoPowerAssertionOnTheHost: where the host has no power
// assertions (Linux), nothing is held or reported, whatever the mode.
func TestKeepAwake_NoPowerAssertionOnTheHost(t *testing.T) {
	f := newRestartFixture(t, "keep-awake-linux")
	f.agent.keepAwake.mode = metalnode.KeepAwakeAlways
	f.agent.keepAwake.assertion = nil
	powerAssertionHeld.Set(0)
	f.agent.updateKeepAwake()
	if got := testutil.ToFloat64(powerAssertionHeld); got != 0 {
		t.Errorf("power_assertion_held = %v without power assertions, want 0", got)
	}
	if mode, prevented := f.agent.keepAwakeReport(); mode != "" || prevented {
		t.Errorf("report = %q/%t without power assertions, want empty/false", mode, prevented)
	}
}

// TestNewMetalAgent_KeepAwakeMode: an empty or unknown mode holds nothing.
func TestNewMetalAgent_KeepAwakeMode(t *testing.T) {
	for mode, want := range map[string]string{
		"":                         metalnode.KeepAwakeNever,
		"sometimes":                metalnode.KeepAwakeNever,
		metalnode.KeepAwakeServing: metalnode.KeepAwakeServing,
		metalnode.KeepAwakeAlways:  metalnode.KeepAwakeAlways,
	} {
		a := NewMetalAgent(MetalAgentConfig{KeepAwake: mode, MemoryProvider: &mockMemoryProvider{totalBytes: 1 << 30}})
		if a.keepAwake.mode != want {
			t.Errorf("KeepAwake %q: mode %q, want %q", mode, a.keepAwake.mode, want)
		}
	}
}
