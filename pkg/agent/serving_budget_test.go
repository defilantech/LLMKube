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

// #2597: lowering a Model's memory budget below a serving engine's charge is
// reported the way #2595 reports an adopted engine over its budget: the
// engine keeps serving, the InferenceService carries InsufficientMemory with
// one Warning Event, and the report clears once the charge fits again.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// stubSpawnExecutor stands in for a runtime: StartProcess returns a
// stored-shaped process without spawning anything, so the tests drive the
// reconcile and refit paths without a real engine. It is shared by the
// serving-budget and hardware-default tests.
type stubSpawnExecutor struct{}

func (stubSpawnExecutor) StartProcess(_ context.Context, cfg ExecutorConfig) (*ManagedProcess, error) {
	return &ManagedProcess{
		Name:      cfg.Name,
		Namespace: cfg.Namespace,
		PID:       4242,
		Port:      18080,
		Runtime:   runtimeLlamaServer,
		ModelPath: "/models/" + cfg.Name + ".gguf",
		Healthy:   true,
	}, nil
}

func (stubSpawnExecutor) StopProcess(_ int) error { return nil }

// newServingBudgetAgent builds the #2595 admission fixtures (64 GiB host at
// the 0.75 fraction, fake client with the status subresource, buffered event
// recorder) wired for a full spawn through ensureProcess: a stub executor, a
// registry and a temporary state directory for the engine records.
func newServingBudgetAgent(
	t *testing.T, model *inferencev1alpha1.Model, isvcs ...*inferencev1alpha1.InferenceService,
) (*MetalAgent, *record.FakeRecorder) {
	t.Helper()
	a, rec := newCumulativeAgent(t, MetalAgentConfig{StateDir: t.TempDir()}, isvcs...)
	if model != nil {
		if err := a.config.K8sClient.Create(context.Background(), model); err != nil {
			t.Fatalf("create Model: %v", err)
		}
	}
	a.executors[runtimeLlamaServer] = stubSpawnExecutor{}
	a.registry = NewServiceRegistry(a.config.K8sClient, "", newNopLogger(), "")
	return a, rec
}

// setModelBudget rewrites default/test-model's hardware.memoryBudget in the
// fake client, the way an operator's kubectl edit would.
func setModelBudget(t *testing.T, a *MetalAgent, budget string) {
	t.Helper()
	model := &inferencev1alpha1.Model{}
	key := types.NamespacedName{Namespace: "default", Name: "test-model"}
	if err := a.config.K8sClient.Get(context.Background(), key, model); err != nil {
		t.Fatalf("get Model: %v", err)
	}
	if model.Spec.Hardware == nil {
		model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{}
	}
	model.Spec.Hardware.MemoryBudget = budget
	if err := a.config.K8sClient.Update(context.Background(), model); err != nil {
		t.Fatalf("set memoryBudget to %q: %v", budget, err)
	}
}

// TestServingBudget_LoweredBudgetIsReportedWhileServing covers an engine this
// agent spawned: its Model's budget is lowered below the charge it was admitted
// with, and the next look at the service reports it without touching the
// engine.
func TestServingBudget_LoweredBudgetIsReportedWhileServing(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	p := a.processes["default/phi"]
	if p == nil {
		t.Fatal("the engine was not stored")
	}
	if got := formatMemory(p.AdmittedBytes); got != "10.1 GB" {
		t.Errorf("AdmittedBytes = %s, want the admitted estimate 10.1 GB", got)
	}
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("a fitting start left SchedulingStatus = %q / %q, want both clear", status, msg)
	}

	setModelBudget(t, a, "8Gi")

	if err := a.ensureProcess(context.Background(), refreshedISVC(t, a)); err != nil {
		t.Fatalf("the second reconcile failed a serving engine: %v", err)
	}

	// The engine keeps serving: the same record, untouched.
	if after := a.processes["default/phi"]; after != p || after.PID != 4242 || after.Port != 18080 || !after.Healthy {
		t.Errorf("process = %+v, want the same serving engine", after)
	}
	if events := drainEvents(rec); len(events) != 1 ||
		!strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+EventReasonInsufficientMemory) {
		t.Fatalf("events = %q, want exactly one Warning %s", events, EventReasonInsufficientMemory)
	}
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Errorf("SchedulingStatus = %q, want %q", status, EventReasonInsufficientMemory)
	}
	if !strings.HasPrefix(msg, "engine is serving over its memory budget:") {
		t.Errorf("SchedulingMessage %q does not start with the serving report prefix", msg)
	}
	for _, want := range []string{"serving over its memory budget", "10.1 GB required", "8.0 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}

	// A second look at the unchanged service reports nothing again: one
	// Warning Event per report, none per re-check.
	if err := a.ensureProcess(context.Background(), refreshedISVC(t, a)); err != nil {
		t.Fatalf("the third reconcile failed a serving engine: %v", err)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("a re-check with the same numbers emitted %q, want no Event", events)
	}
	if status, _ := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Errorf("the report did not survive a re-check: SchedulingStatus = %q", status)
	}
}

// TestServingBudget_AdoptedEngineLoweredBudgetIsReported covers the adopted
// leg: an engine adopted from a previous agent process, charged the current
// estimate on its first reconcile, then lowered under by a Model edit.
func TestServingBudget_AdoptedEngineLoweredBudgetIsReported(t *testing.T) {
	model := sizedModel("33.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "42Gi"}
	phi := cumulativeISVC("phi")
	a, rec, sent := adoptAdmissionAgent(t, model, phi)
	adoptEngineRecord(t, a, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile failed the adopted engine: %v", err)
	}
	wantReestimatedCharge(t, a.processes["default/phi"].AdmittedBytes)
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("a fitting re-estimate left SchedulingStatus = %q / %q, want both clear", status, msg)
	}

	setModelBudget(t, a, "24Gi")

	if err := a.ensureProcess(context.Background(), refreshedISVC(t, a)); err != nil {
		t.Fatalf("the second reconcile failed a serving engine: %v", err)
	}
	p := a.processes["default/phi"]
	if p == nil || !p.Adopted || !p.Healthy || p.PID != 4242 {
		t.Fatalf("process = %+v, want the adopted engine still serving", p)
	}
	onlyProbes(t, *sent, "an adopted engine under a lowered budget")
	events := drainEvents(rec)
	if len(events) != 1 || !strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+EventReasonInsufficientMemory) {
		t.Fatalf("events = %q, want exactly one Warning %s", events, EventReasonInsufficientMemory)
	}
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Errorf("SchedulingStatus = %q, want %q", status, EventReasonInsufficientMemory)
	}
	for _, want := range []string{"serving over its memory budget", "40.1 GB required", "24.0 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}
}

// TestServingBudget_RaisedBudgetClearsTheReport closes the loop: once the
// charge fits the budget again, the standing report clears with no Event, and
// the engine was never stopped for it.
func TestServingBudget_RaisedBudgetClearsTheReport(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "8Gi")
	if err := a.ensureProcess(context.Background(), refreshedISVC(t, a)); err != nil {
		t.Fatalf("the reconcile after the lowering failed: %v", err)
	}
	if status, _ := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Fatalf("the lowering was not reported: SchedulingStatus = %q", status)
	}
	events := drainEvents(rec)
	if len(events) != 1 {
		t.Fatalf("events = %q, want exactly the report's Warning", events)
	}

	setModelBudget(t, a, "16Gi")
	if err := a.ensureProcess(context.Background(), refreshedISVC(t, a)); err != nil {
		t.Fatalf("the reconcile after the raising failed: %v", err)
	}
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("SchedulingStatus = %q / %q, want the report cleared once the charge fits", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("clearing the report emitted %q, want no Event", events)
	}
	if p := a.processes["default/phi"]; p == nil || p.PID != 4242 || !p.Healthy {
		t.Errorf("process = %+v, want the engine still serving", p)
	}
}

// TestServingBudget_RefitLoopReportsWithoutAReconcile covers the trigger
// itself: a Model edit moves neither the InferenceService's resourceVersion nor
// any event the watcher delivers, so the periodic re-fit loop must be what
// reports it. The loop runs on a short injected interval; no ensureProcess call
// happens after the lowering.
func TestServingBudget_RefitLoopReportsWithoutAReconcile(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "8Gi")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.servingBudgetRefitInterval = 5 * time.Millisecond
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		a.runServingBudgetRefitLoop(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if status, _ := schedulingStatus(t, a, "phi"); status == EventReasonInsufficientMemory {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The status lands before the Warning event (reportServingChargeOverBudget
	// writes the status, then emits), so wait for the loop to finish its pass
	// before asserting on the events (#2682).
	cancel()
	<-loopDone
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("the refit loop never reported the lowered budget: SchedulingStatus = %q / %q", status, msg)
	}
	for _, want := range []string{"serving over its memory budget", "10.1 GB required", "8.0 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}
	events := drainEvents(rec)
	if len(events) != 1 || !strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+EventReasonInsufficientMemory) {
		t.Fatalf("events = %q, want exactly one Warning %s", events, EventReasonInsufficientMemory)
	}
	if p := a.processes["default/phi"]; p == nil || p.PID != 4242 || !p.Healthy {
		t.Errorf("process = %+v, want the engine still serving", p)
	}
}

// TestServingBudget_FractionBudgetLowersBelowCharge covers the memoryFraction
// branch of the budget the re-check resolves: the Model sets a fraction instead
// of an absolute budget, and the charge no longer fits it.
func TestServingBudget_FractionBudgetLowersBelowCharge(t *testing.T) {
	model := sizedModel("8.0 GiB") // 10.1 GB estimate on the 64 GiB host
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	// No hardware set at all: the agent-flag budget admits the engine, and the
	// re-check must agree with admission that it still fits, quietly.
	a.refitServingBudgets(context.Background())
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("an unchanged fitting engine was reported: %q / %q", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want none for an engine that fits", events)
	}

	fraction := 0.15 // 9.6 GB of the 64 GiB host, below the 10.1 GB charge
	updated := &inferencev1alpha1.Model{}
	key := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	if err := a.config.K8sClient.Get(context.Background(), key, updated); err != nil {
		t.Fatal(err)
	}
	updated.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryFraction: &fraction}
	if err := a.config.K8sClient.Update(context.Background(), updated); err != nil {
		t.Fatal(err)
	}

	a.refitServingBudgets(context.Background())
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("SchedulingStatus = %q / %q, want the report", status, msg)
	}
	for _, want := range []string{"serving over its memory budget", "10.1 GB required", "9.6 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}
	if events := drainEvents(rec); len(events) != 1 {
		t.Errorf("events = %q, want exactly the report's Warning", events)
	}
}

// TestServingBudget_UnresolvableBudgetKeepsState covers a Model budget that
// will not parse: the engine keeps its standing state, the check logs and arms
// the next one, and a budget that parses later is reported like any other.
func TestServingBudget_UnresolvableBudgetKeepsState(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "not-a-size")

	a.refitServingBudgets(context.Background())
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("an unresolvable budget wrote SchedulingStatus = %q / %q, want state kept", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want none for an unresolvable budget", events)
	}
	if p := a.processes["default/phi"]; p == nil || p.PID != 4242 {
		t.Errorf("process = %+v, want the engine untouched", p)
	}

	setModelBudget(t, a, "8Gi")
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Errorf("SchedulingStatus = %q, want the report once the budget parses and the charge misses it", status)
	}
}

// TestServingBudget_VanishedServiceIsSkipped covers the refit loop's tolerance
// of a service that is no longer in the API: the pass logs and moves on to the
// next engine instead of failing the loop.
func TestServingBudget_VanishedServiceIsSkipped(t *testing.T) {
	model := sizedModel("8.0 GiB")
	phi := cumulativeISVC("phi")
	other := cumulativeISVC("psi")
	a, rec := newServingBudgetAgent(t, model, phi, other)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("phi: %v", err)
	}
	if err := a.ensureProcess(context.Background(), other); err != nil {
		t.Fatalf("psi: %v", err)
	}
	if err := a.config.K8sClient.Delete(context.Background(), phi); err != nil {
		t.Fatal(err)
	}

	// The pass must neither panic nor wedge on the vanished service: psi is
	// still served, and lowering its Model reports it while phi stays gone.
	a.refitServingBudgets(context.Background())
	setModelBudget(t, a, "8Gi")
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "psi"); status != EventReasonInsufficientMemory {
		t.Errorf("SchedulingStatus = %q, want the surviving service reported", status)
	}
	if _, ok := a.processes["default/phi"]; !ok {
		t.Error("phi's process was dropped by the refit pass; the loop only reads")
	}
	if events := drainEvents(rec); len(events) == 0 {
		t.Error("events = [], want at least the report's Warning")
	}
}

// TestStart_RunsServingBudgetRefitLoop pins the wiring: Start must run the
// refit loop, so a Model edit reaches a serving engine without any event
// carrying it. The watcher's poll is stretched past the deadline, so only the
// loop can report the lowered budget in time.
func TestStart_RunsServingBudgetRefitLoop(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, _ := newServingBudgetAgent(t, model, phi)

	// Store the engine as the spawn path would, with no engine record behind
	// it: Start's adoption has nothing to inspect, and the loop is what looks
	// at the engine from here on. Legacy mode keeps Start from binding a real
	// ingress listener.
	a.config.LegacyDirectEndpoints = true
	a.processes["default/phi"] = &ManagedProcess{
		Name: "phi", Namespace: "default", PID: 4242, Port: 18080,
		Runtime: runtimeLlamaServer, SpecHash: computeSpecHash(phi),
		AdmittedBytes: gib(10.1), Healthy: true,
	}
	a.tuneWatcher = func(w *InferenceServiceWatcher) {
		w.SetPollInterval(time.Hour) // only the refit loop may report in time
	}
	a.servingBudgetRefitInterval = 10 * time.Millisecond
	setModelBudget(t, a, "8Gi")

	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- a.Start(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-startErr:
			if err != nil {
				t.Errorf("Start returned: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Start did not return within 5s of cancel")
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-startErr:
			t.Fatalf("Start returned before the report: %v", err)
		default:
		}
		if status, msg := schedulingStatus(t, a, "phi"); status == EventReasonInsufficientMemory {
			if !strings.HasPrefix(msg, "engine is serving over its memory budget:") {
				t.Errorf("SchedulingMessage %q does not start with the serving report prefix", msg)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Start never reported the lowered budget: the refit loop is not wired")
}

// TestServingBudget_RecordlessEngineRechecksOnBackoff covers an engine stored
// without a charge record (an adoption whose Model could not be re-estimated,
// the adopt.go shape) whose Model is unreadable: the derived charge arms the
// refusal backoff and is kept on the process, so the watcher's requeue stops
// arriving at every poll. The 30s refit pass re-checks the engine regardless;
// this test pins the requeue cadence the armed backoff drives.
func TestServingBudget_RecordlessEngineRechecksOnBackoff(t *testing.T) {
	model := sizedModel("8.0 GiB")
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)
	clk := adoptedReportClock(t, a)

	// The recorded-bytes-only shape: no charge record, and the Model is gone,
	// so no budget can resolve on the first pass.
	a.processes["default/phi"] = &ManagedProcess{
		Name: "phi", Namespace: "default", PID: 4242, Port: 18080,
		Runtime: runtimeLlamaServer, SpecHash: computeSpecHash(phi),
		AdmittedBytes: gib(10.1), Healthy: true,
	}
	if err := a.config.K8sClient.Delete(context.Background(), model); err != nil {
		t.Fatal(err)
	}

	a.refitServingBudgets(context.Background())
	if p := a.processes["default/phi"]; p.servingCharge == nil {
		t.Fatal("the derived charge was not materialized on the process")
	}
	if got := adoptedRecheckIn(t, a, clk); got != refusalRecheckInitial {
		t.Errorf("first pass armed the re-check in %s, want exactly %s", got, refusalRecheckInitial)
	}

	// Deliver the armed re-check as the watcher would, then pass again: the
	// wait stepped up the kept ladder instead of starting from zero.
	clk.t = adoptedRequeueAt(t, a)
	if !a.watcher.takeRequeue("default/phi") {
		t.Fatal("the armed re-check was not due")
	}
	a.refitServingBudgets(context.Background())
	if got := adoptedRecheckIn(t, a, clk); got != 2*refusalRecheckInitial {
		t.Errorf("second pass armed the re-check in %s, want exactly %s",
			got, 2*refusalRecheckInitial)
	}
	if p := a.processes["default/phi"]; p.PID != 4242 || !p.Healthy {
		t.Errorf("process = %+v, want the engine untouched", p)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want none while the Model is unreadable", events)
	}
}

// TestServingBudget_LoweredTwiceRewritesAndReloweringReEvents traces one
// engine through the whole #2597 lifecycle: two successive lowerings rewrite
// the standing message with no second Event, raising the budget clears the
// report silently, and lowering again is a new report episode with its own
// Event. The engine serves throughout.
func TestServingBudget_LoweredTwiceRewritesAndReloweringReEvents(t *testing.T) {
	model := sizedModel("8.0 GiB") // 10.1 GB estimate on the 64 GiB host
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}

	// Lower below the charge: reported once, engine untouched.
	setModelBudget(t, a, "8Gi")
	a.refitServingBudgets(context.Background())
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("the first lowering was not reported: %q / %q", status, msg)
	}
	for _, want := range []string{"serving over its memory budget", "10.1 GB required", "8.0 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}
	if events := drainEvents(rec); len(events) != 1 {
		t.Fatalf("events = %q, want exactly the report's Warning", events)
	}

	// Lower again: the standing message is rewritten to the new numbers and
	// no second Event goes out.
	setModelBudget(t, a, "6Gi")
	a.refitServingBudgets(context.Background())
	status, msg = schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("the second lowering cleared the report: %q / %q", status, msg)
	}
	if !strings.Contains(msg, "6.0 GB") {
		t.Errorf("SchedulingMessage %q does not quote the new 6.0 GB budget", msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("the rewrite emitted %q, want no Event for a standing report", events)
	}

	// Raise back above the charge: the report clears, silently.
	setModelBudget(t, a, "16Gi")
	a.refitServingBudgets(context.Background())
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Errorf("SchedulingStatus = %q / %q, want the report cleared", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("clearing the report emitted %q, want no Event", events)
	}

	// Lower below the charge again: a new report episode with its own Event.
	setModelBudget(t, a, "8Gi")
	a.refitServingBudgets(context.Background())
	status, msg = schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("the relowering was not reported: %q / %q", status, msg)
	}
	if !strings.Contains(msg, "8.0 GB") {
		t.Errorf("SchedulingMessage %q does not quote the 8.0 GB budget", msg)
	}
	events := drainEvents(rec)
	if len(events) != 1 ||
		!strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+EventReasonInsufficientMemory) {
		t.Fatalf("events = %q, want exactly one new Warning %s", events, EventReasonInsufficientMemory)
	}
	if p := a.processes["default/phi"]; p == nil || p.PID != 4242 || !p.Healthy {
		t.Errorf("process = %+v, want the engine still serving throughout", p)
	}
}

// TestServingBudget_HealthyPassesKeepTheLadderAtTheStart pins that healthy
// refit passes do not walk the re-check wait up to its cap: an engine that
// served quietly for several ticks still gets the full 5s, 10s, 20s ladder
// once its budget is lowered, instead of opening at the minute cap.
func TestServingBudget_HealthyPassesKeepTheLadderAtTheStart(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)
	clk := adoptedReportClock(t, a)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	// Four healthy passes: the engine fits, nothing is written, and the wait
	// stays at the ladder's start.
	for range 4 {
		a.refitServingBudgets(context.Background())
	}
	if status, msg := schedulingStatus(t, a, "phi"); status != "" || msg != "" {
		t.Fatalf("healthy passes wrote SchedulingStatus = %q / %q, want clear", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Fatalf("healthy passes emitted %q, want none", events)
	}

	// The lowering is reported, and the ladder runs 5s, 10s, 20s from the
	// start rather than opening at the cap.
	setModelBudget(t, a, "8Gi")
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Fatalf("the lowering was not reported: %q", status)
	}
	if events := drainEvents(rec); len(events) != 1 {
		t.Fatalf("events = %q, want exactly the report's Warning", events)
	}
	if got := adoptedRecheckIn(t, a, clk); got != refusalRecheckInitial {
		t.Fatalf("first re-check in %s, want %s", got, refusalRecheckInitial)
	}
	for i, want := range []time.Duration{2 * refusalRecheckInitial, 4 * refusalRecheckInitial} {
		clk.t = adoptedRequeueAt(t, a)
		if !a.watcher.takeRequeue("default/phi") {
			t.Fatal("the armed re-check was not due")
		}
		a.refitServingBudgets(context.Background())
		if got := adoptedRecheckIn(t, a, clk); got != want {
			t.Fatalf("re-check %d armed in %s, want %s", i+2, got, want)
		}
	}
}

// TestServingBudget_RefitGatesStoppedAndSpecMovedServices pins the refit
// pass's gates: a stopped service and one whose spec moved are left to the
// reconcile that delivers them, so the pass reports neither against the old
// engine. A fitting engine under a lowered budget is still reported, proving
// the gates skip rather than silence the pass.
func TestServingBudget_RefitGatesStoppedAndSpecMovedServices(t *testing.T) {
	model := sizedModel("8.0 GiB") // 10.1 GB estimate
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, _ := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "8Gi") // below the charge

	// A stopped service is not reported: the reconcile that delivers it owns
	// the stop.
	stopped := refreshedISVC(t, a)
	stopped.Spec.Replicas = ptrInt32(0)
	if err := a.config.K8sClient.Update(context.Background(), stopped); err != nil {
		t.Fatal(err)
	}
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "phi"); status != "" {
		t.Errorf("a stopped service was reported: SchedulingStatus = %q", status)
	}

	// A service whose spec moved is not reported either: the reconcile stops
	// and respawns the engine on the new spec.
	moved := refreshedISVC(t, a)
	moved.Spec.Replicas = nil
	moved.Spec.ContextSize = ptrInt32(4096)
	if err := a.config.K8sClient.Update(context.Background(), moved); err != nil {
		t.Fatal(err)
	}
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "phi"); status != "" {
		t.Errorf("a spec-moved service was reported: SchedulingStatus = %q", status)
	}

	// Restoring the original spec lets the pass report the lowered budget
	// again: the gates skip, they do not silence the pass.
	restored := refreshedISVC(t, a)
	restored.Spec.Replicas = nil
	restored.Spec.ContextSize = nil
	if err := a.config.K8sClient.Update(context.Background(), restored); err != nil {
		t.Fatal(err)
	}
	a.refitServingBudgets(context.Background())
	if status, msg := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Errorf("SchedulingStatus = %q / %q, want the lowered budget reported once the gates pass", status, msg)
	}
}

// TestServingBudget_StaleCopyDoesNotDoubleReport pins the report path's own
// standing check: a caller holding a stale InferenceService copy (no report)
// while the live object already carries one must not emit a second Warning
// Event for the same episode.
func TestServingBudget_StaleCopyDoesNotDoubleReport(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "8Gi")

	// A first pass writes the report through the normal path.
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Fatalf("the lowering was not reported: %q", status)
	}
	if events := drainEvents(rec); len(events) != 1 {
		t.Fatalf("events = %q, want exactly the report's Warning", events)
	}

	// A successful reconcile empties the refusal record (ensureProcess), so
	// the dedup record no longer stands between a second caller and a second
	// Event; only the report path's own standing check does.
	if err := a.ensureProcess(context.Background(), refreshedISVC(t, a)); err != nil {
		t.Fatalf("the reconcile after the report failed: %v", err)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Fatalf("the reconcile emitted %q, want no Event for the standing report", events)
	}

	// A caller with a stale copy (no status) re-fits the same engine: the
	// report path reads the live object, sees the standing report, and keeps
	// the message current without a second Event.
	stale := refreshedISVC(t, a)
	stale.Status.SchedulingStatus = ""
	stale.Status.SchedulingMessage = ""
	p := a.processes["default/phi"]
	a.recheckServingCharge(context.Background(), stale, "default/phi", p)
	if status, _ := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory {
		t.Errorf("the stale-copy pass cleared or lost the report: SchedulingStatus = %q", status)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("the stale-copy pass emitted %q, want no second Event", events)
	}
}

// TestServingBudget_RefitReestimatesAdoptedEngines pins the refit loop's
// mirror of reconcileProcess's matching-spec branch: an adopted engine whose
// charge has not been re-estimated yet is charged what admission would charge
// today before the fit, so a stale recorded charge cannot mask an over-budget
// engine.
func TestServingBudget_RefitReestimatesAdoptedEngines(t *testing.T) {
	model := sizedModel("33.0 GiB") // re-estimates to 40.1 GB
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "24Gi"}
	phi := cumulativeISVC("phi")
	a, rec, _ := adoptAdmissionAgent(t, model, phi)
	adoptEngineRecord(t, a, phi) // recorded charge 3.3 GB, no re-estimate yet

	// The recorded charge alone would fit 24Gi; the re-estimate does not.
	a.refitServingBudgets(context.Background())

	p := a.processes["default/phi"]
	if p == nil || !p.Adopted || !p.AdmissionReestimated {
		t.Fatalf("process = %+v, want the adopted engine re-estimated by the pass", p)
	}
	wantReestimatedCharge(t, p.AdmittedBytes)
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("SchedulingStatus = %q / %q, want the re-estimated charge reported", status, msg)
	}
	for _, want := range []string{"serving over its memory budget", "40.1 GB required", "24.0 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}
	if events := drainEvents(rec); len(events) != 1 {
		t.Errorf("events = %q, want exactly the report's Warning", events)
	}
	if p.PID != 4242 || !p.Healthy {
		t.Errorf("process = %+v, want the adopted engine still serving", p)
	}
}

// TestServingBudget_RefitStopsForAReplacedEngine pins the mid-pass
// re-validation: an engine replaced while the pass reads the Model must not
// get a report written for the process that is gone. The swapped client
// replaces the engine on the Model read, so the pass resumes with a process
// that no longer serves the key.
func TestServingBudget_RefitStopsForAReplacedEngine(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "8Gi") // below the charge

	base, ok := a.config.K8sClient.(client.WithWatch)
	if !ok {
		t.Fatalf("fake client is not a client.WithWatch: %T", a.config.K8sClient)
	}
	a.config.K8sClient = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(
			ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
		) error {
			err := w.Get(ctx, key, obj, opts...)
			if err == nil {
				if _, isModel := obj.(*inferencev1alpha1.Model); isModel {
					a.mu.Lock()
					a.processes["default/phi"] = &ManagedProcess{
						Name: "phi", Namespace: "default", PID: 4343, Port: 18081,
						Runtime: runtimeLlamaServer, SpecHash: computeSpecHash(phi),
						AdmittedBytes: gib(5), Healthy: true,
					}
					a.mu.Unlock()
				}
			}
			return err
		},
	})

	a.refitServingBudgets(context.Background())

	if p := a.processes["default/phi"]; p == nil || p.PID != 4343 {
		t.Fatalf("process = %+v, want the replacement engine", p)
	}
	// The original engine's over-budget report belongs to the process that
	// is gone: the pass stops instead of writing it for the replacement.
	if status, _ := schedulingStatus(t, a, "phi"); status != "" {
		t.Errorf("the replaced engine was reported: SchedulingStatus = %q", status)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want none for a replaced engine", events)
	}
}

// TestServingBudget_StatusConflictReportsOnceWithTheStatus pins the Event
// gating on a failed status write: a 409 on the report's status update emits
// no Event for the attempt that did not stick, and the retry writes the status
// and emits the episode's single Event once, with the status that lands.
func TestServingBudget_StatusConflictReportsOnceWithTheStatus(t *testing.T) {
	model := sizedModel("8.0 GiB")
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "12Gi"}
	phi := cumulativeISVC("phi")
	a, rec := newServingBudgetAgent(t, model, phi)

	if err := a.ensureProcess(context.Background(), phi); err != nil {
		t.Fatalf("the first reconcile refused a fitting engine: %v", err)
	}
	setModelBudget(t, a, "8Gi")

	// The first status write of the report loses a 409 to a concurrent write;
	// every later write succeeds.
	conflicts := 1
	base, ok := a.config.K8sClient.(client.WithWatch)
	if !ok {
		t.Fatalf("fake client is not a client.WithWatch: %T", a.config.K8sClient)
	}
	a.config.K8sClient = interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(
			ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			opts ...client.SubResourceUpdateOption,
		) error {
			if conflicts > 0 && subResourceName == "status" {
				if isvc, ok := obj.(*inferencev1alpha1.InferenceService); ok &&
					isvc.Status.SchedulingStatus == EventReasonInsufficientMemory {
					conflicts--
					return apierrors.NewConflict(
						schema.GroupResource{Group: "inference.llmkube.dev", Resource: "inferenceservices"},
						isvc.Name, errors.New("a concurrent write won"),
					)
				}
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	// The first pass reports: the status write conflicts, so no Event goes out
	// for the attempt that did not stick.
	a.refitServingBudgets(context.Background())
	if status, _ := schedulingStatus(t, a, "phi"); status != "" {
		t.Errorf("SchedulingStatus = %q after a conflicting write, want the status unwritten", status)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want no Event while the status write failed", events)
	}

	// The retry writes the status and emits the episode's single Event once.
	a.refitServingBudgets(context.Background())
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("the retry did not write the report: %q / %q", status, msg)
	}
	if !strings.Contains(msg, "8.0 GB") {
		t.Errorf("SchedulingMessage %q does not quote the 8.0 GB budget", msg)
	}
	events := drainEvents(rec)
	if len(events) != 1 ||
		!strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+EventReasonInsufficientMemory) {
		t.Fatalf("events = %q, want exactly one Warning %s with the status that landed",
			events, EventReasonInsufficientMemory)
	}
	if p := a.processes["default/phi"]; p == nil || p.PID != 4242 || !p.Healthy {
		t.Errorf("process = %+v, want the engine still serving", p)
	}
}

// TestServingBudget_PendingAdoptionIsLeftToTheReestimate pins the gate for an
// adopted engine whose charge has not been re-estimated: a direct recheck
// leaves it to reestimateAdoptedCharge instead of clearing a pre-restart
// report on the stale pre-restart bytes, and the next refit pass runs the
// re-estimate, which reports the re-estimated charge's own miss.
func TestServingBudget_PendingAdoptionIsLeftToTheReestimate(t *testing.T) {
	model := sizedModel("33.0 GiB") // re-estimates to 40.1 GB, over a 24Gi budget
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{MemoryBudget: "24Gi"}
	phi := cumulativeISVC("phi")
	a, rec, _ := adoptAdmissionAgent(t, model, phi)
	adoptEngineRecord(t, a, phi) // Adopted, not re-estimated, recorded 3.3 GB

	// A pre-restart report stands on the service.
	standing := refreshedISVC(t, a)
	standing.Status.SchedulingStatus = EventReasonInsufficientMemory
	standing.Status.SchedulingMessage = "engine is serving over its memory budget: a previous agent's report"
	if err := a.config.K8sClient.Status().Update(context.Background(), standing); err != nil {
		t.Fatal(err)
	}

	// A direct recheck on the pending engine must not touch the report: the
	// stale recorded charge would clear it on numbers the re-estimate has not
	// produced yet.
	p := a.processes["default/phi"]
	a.recheckServingCharge(context.Background(), refreshedISVC(t, a), "default/phi", p)
	if status, msg := schedulingStatus(t, a, "phi"); status != EventReasonInsufficientMemory ||
		!strings.Contains(msg, "previous agent's report") {
		t.Errorf("the pending engine's recheck touched the report: %q / %q", status, msg)
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want none from a pending engine's recheck", events)
	}

	// The next refit pass runs the re-estimate through the mirror, which keeps
	// the report standing with the re-estimated numbers and no second Event.
	a.refitServingBudgets(context.Background())
	status, msg := schedulingStatus(t, a, "phi")
	if status != EventReasonInsufficientMemory {
		t.Fatalf("the re-estimate did not keep the report: %q / %q", status, msg)
	}
	for _, want := range []string{"40.1 GB required", "24.0 GB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("SchedulingMessage %q does not mention %q", msg, want)
		}
	}
	if events := drainEvents(rec); len(events) != 0 {
		t.Errorf("events = %q, want no Event for the rewrite onto a standing report", events)
	}
	if p := a.processes["default/phi"]; p == nil || !p.AdmissionReestimated || p.PID != 4242 {
		t.Errorf("process = %+v, want the adopted engine re-estimated and still serving", p)
	}
}
