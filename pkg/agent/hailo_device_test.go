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
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// hailoISVC is an ollama InferenceService over the refusal fixtures' Model.
func hailoISVC(name string) *inferencev1alpha1.InferenceService {
	isvc := refusalISVC(name)
	isvc.Spec.Runtime = runtimeOllama
	return isvc
}

// hailoDeviceFixture is a refusal fixture with a hailo:// Model, ollama
// InferenceServices svc-a and svc-b over it, and the recording executor
// behind the ollama runtime.
func hailoDeviceFixture(t *testing.T) (*MetalAgent, *recordingExecutor, *record.FakeRecorder) {
	t.Helper()
	return hailoDeviceFixtureWith(t, nil)
}

// hailoDeviceFixtureWith is hailoDeviceFixture with funcs intercepting the
// fake client, and engine records in a temp dir.
func hailoDeviceFixtureWith(t *testing.T, funcs *interceptor.Funcs) (
	*MetalAgent, *recordingExecutor, *record.FakeRecorder) {
	t.Helper()
	model := refusalModel()
	model.Spec.Source = "hailo://qwen2.5-instruct:1.5b"
	model.Spec.Format = ""
	a, ex, rec := refusalFixtureWithInterceptor(t, MetalAgentConfig{}, funcs,
		hailoISVC("svc-a"), hailoISVC("svc-b"), model)
	a.executors[runtimeOllama] = ex
	a.engineRecords = newEngineRecordStore(filepath.Join(t.TempDir(), "engines"), "v-test",
		adoptInspector{tokens: map[int]string{4242: "t1"}}, nil)
	return a, ex, rec
}

// getISVC reads InferenceService name back from the fixture's client.
func getISVC(t *testing.T, a *MetalAgent, name string) *inferencev1alpha1.InferenceService {
	t.Helper()
	got := &inferencev1alpha1.InferenceService{}
	if err := a.config.K8sClient.Get(context.Background(),
		types.NamespacedName{Name: name, Namespace: "default"}, got); err != nil {
		t.Fatalf("get InferenceService %s: %v", name, err)
	}
	return got
}

// mustStart runs ensureProcess for name and fails unless it served.
func mustStart(t *testing.T, a *MetalAgent, name string) {
	t.Helper()
	if err := a.ensureProcess(context.Background(), getISVC(t, a, name)); err != nil {
		t.Fatalf("ensureProcess(%s): %v", name, err)
	}
	a.mu.RLock()
	_, ok := a.processes["default/"+name]
	a.mu.RUnlock()
	if !ok {
		t.Fatalf("%s: no process stored", name)
	}
}

// wantHailoRefusal checks that ensureProcess err, the status of svc-b and the
// recorded Events refuse svc-b with DeviceInUse naming svc-a.
func wantHailoRefusal(t *testing.T, a *MetalAgent, rec *record.FakeRecorder, err error) {
	t.Helper()
	const name, holder = "svc-b", "default/svc-a"
	if err == nil || !strings.Contains(err.Error(), EventReasonDeviceInUse) {
		t.Fatalf("ensureProcess(%s) error = %v, want %s", name, err, EventReasonDeviceInUse)
	}
	got := getISVC(t, a, name)
	if got.Status.SchedulingStatus != EventReasonDeviceInUse ||
		!strings.Contains(got.Status.SchedulingMessage, holder) {
		t.Errorf("status = %q / %q, want %s naming %s",
			got.Status.SchedulingStatus, got.Status.SchedulingMessage, EventReasonDeviceInUse, holder)
	}
	if events := warningEvents(rec, EventReasonDeviceInUse); len(events) != 1 {
		t.Errorf("Warning %s events = %v, want one", EventReasonDeviceInUse, events)
	}
	a.mu.RLock()
	_, ok := a.processes["default/"+name]
	a.mu.RUnlock()
	if ok {
		t.Errorf("%s: a refused start stored a process", name)
	}
}

func TestHailoDevice_SecondServiceRefused(t *testing.T) {
	a, ex, rec := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")

	err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	wantHailoRefusal(t, a, rec, err)
	if ex.starts != 1 {
		t.Errorf("starts = %d, want 1", ex.starts)
	}
	a.mu.RLock()
	_, served := a.processes["default/svc-a"]
	a.mu.RUnlock()
	if !served {
		t.Error("svc-a stopped serving after svc-b's refusal")
	}
}

func TestHailoDevice_SameServiceNotRefused(t *testing.T) {
	a, ex, _ := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")

	// A reconcile of the running spec.
	mustStart(t, a, "svc-a")
	if ex.starts != 1 {
		t.Fatalf("starts after a no-op reconcile = %d, want 1", ex.starts)
	}

	// A spec change restarts the service.
	isvc := getISVC(t, a, "svc-a")
	isvc.Spec.ContextSize = ptr.To(int32(4096))
	if err := a.config.K8sClient.Update(context.Background(), isvc); err != nil {
		t.Fatal(err)
	}
	mustStart(t, a, "svc-a")
	if ex.starts != 2 {
		t.Errorf("starts after a spec change = %d, want 2", ex.starts)
	}
	if got := getISVC(t, a, "svc-a"); got.Status.SchedulingStatus == EventReasonDeviceInUse {
		t.Errorf("svc-a refused itself: %q", got.Status.SchedulingMessage)
	}
}

func TestHailoDevice_FreedByDelete(t *testing.T) {
	a, _, rec := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")
	err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	wantHailoRefusal(t, a, rec, err)

	if err := a.deleteProcess(context.Background(), "default/svc-a"); err != nil {
		t.Fatalf("deleteProcess: %v", err)
	}
	mustStart(t, a, "svc-b")
}

func TestHailoDevice_FreedByScaleToZero(t *testing.T) {
	a, _, _ := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")

	isvc := getISVC(t, a, "svc-a")
	isvc.Spec.Replicas = ptr.To(int32(0))
	if err := a.config.K8sClient.Update(context.Background(), isvc); err != nil {
		t.Fatal(err)
	}
	if err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-a")); err != nil {
		t.Fatalf("ensureProcess (scaled to zero): %v", err)
	}
	mustStart(t, a, "svc-b")
}

func TestHailoDevice_HeldWhileStarting(t *testing.T) {
	a, ex, rec := hailoDeviceFixture(t)
	var secondErr error
	ex.onStart = func() {
		ex.onStart = nil
		secondErr = a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	}
	mustStart(t, a, "svc-a")
	wantHailoRefusal(t, a, rec, secondErr)
}

func TestHailoDevice_FreedByFailedStart(t *testing.T) {
	a, ex, _ := hailoDeviceFixture(t)
	ex.startErr = errors.New("hailo-ollama: pull failed")
	if err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-a")); err == nil {
		t.Fatal("ensureProcess(svc-a) with a failing start: want an error")
	}
	ex.startErr = nil
	mustStart(t, a, "svc-b")
}

func TestHailoDevice_HeldAcrossHealthRestart(t *testing.T) {
	a, _, rec := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")
	a.mu.Lock()
	proc := a.processes["default/svc-a"]
	proc.Healthy = false
	a.mu.Unlock()
	a.restartUnhealthy(context.Background(), "default/svc-a", proc, a.healthFailureThreshold())
	drainEvents(rec)

	err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	wantHailoRefusal(t, a, rec, err)

	a.runDueRestarts(context.Background())
	a.mu.RLock()
	_, restarted := a.processes["default/svc-a"]
	a.mu.RUnlock()
	if !restarted {
		t.Error("svc-a's health restart did not start it")
	}
}

// TestHailoDevice_HeldWhileTheHealthMonitorStopsIt: while the health monitor
// stops the owner's unhealthy engine, before its restart is scheduled, the
// device stays the owner's.
func TestHailoDevice_HeldWhileTheHealthMonitorStopsIt(t *testing.T) {
	a, ex, rec := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")
	var secondErr error
	ex.onStop = func() {
		ex.onStop = nil
		secondErr = a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	}
	a.mu.Lock()
	proc := a.processes["default/svc-a"]
	proc.Healthy = false
	a.mu.Unlock()
	drainEvents(rec)
	a.restartUnhealthy(context.Background(), "default/svc-a", proc, a.healthFailureThreshold())
	wantHailoRefusal(t, a, rec, secondErr)
}

// TestHailoDevice_HeldWhileTheRestartStarts: once the owner's restart is due
// and runs, between taking the restart and claiming the device again, the
// device stays the owner's.
func TestHailoDevice_HeldWhileTheRestartStarts(t *testing.T) {
	var (
		a         *MetalAgent
		armed     bool
		secondErr error
	)
	a, _, rec := hailoDeviceFixtureWith(t, &interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if _, ok := obj.(*inferencev1alpha1.InferenceService); ok && armed && key.Name == "svc-a" {
				armed = false
				secondErr = a.ensureProcess(ctx, getISVC(t, a, "svc-b"))
			}
			return w.Get(ctx, key, obj, opts...)
		},
	})
	mustStart(t, a, "svc-a")
	a.mu.Lock()
	proc := a.processes["default/svc-a"]
	proc.Healthy = false
	a.mu.Unlock()
	a.restartUnhealthy(context.Background(), "default/svc-a", proc, a.healthFailureThreshold())
	drainEvents(rec)

	armed = true
	a.runDueRestarts(context.Background())
	if armed {
		t.Fatal("the restart did not read svc-a")
	}
	wantHailoRefusal(t, a, rec, secondErr)
	a.mu.RLock()
	_, restarted := a.processes["default/svc-a"]
	a.mu.RUnlock()
	if !restarted {
		t.Error("svc-a's restart did not start it")
	}
}

// TestHailoDevice_FreedWhenTheRestartIsDropped: an owner owed a restart gives
// the device up when its restart is dropped, because the service was deleted
// or scaled to zero meanwhile.
func TestHailoDevice_FreedWhenTheRestartIsDropped(t *testing.T) {
	for name, drop := range map[string]func(*testing.T, *MetalAgent){
		"deleted": func(t *testing.T, a *MetalAgent) {
			if err := a.config.K8sClient.Delete(context.Background(), getISVC(t, a, "svc-a")); err != nil {
				t.Fatal(err)
			}
			a.runDueRestarts(context.Background())
		},
		"scaled to zero": func(t *testing.T, a *MetalAgent) {
			isvc := getISVC(t, a, "svc-a")
			isvc.Spec.Replicas = ptr.To(int32(0))
			if err := a.config.K8sClient.Update(context.Background(), isvc); err != nil {
				t.Fatal(err)
			}
			if err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-a")); err != nil {
				t.Fatalf("ensureProcess (scaled to zero): %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, _ := hailoDeviceFixture(t)
			mustStart(t, a, "svc-a")
			a.mu.Lock()
			proc := a.processes["default/svc-a"]
			proc.Healthy = false
			a.mu.Unlock()
			a.restartUnhealthy(context.Background(), "default/svc-a", proc, a.healthFailureThreshold())
			drop(t, a)
			mustStart(t, a, "svc-b")
		})
	}
}

// TestHailoDevice_HeldAcrossASpecChange: while a spec change stops the
// owner's engine to start the new one, the device stays the owner's.
func TestHailoDevice_HeldAcrossASpecChange(t *testing.T) {
	a, ex, rec := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")
	var secondErr error
	ex.onStop = func() {
		ex.onStop = nil
		secondErr = a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	}
	isvc := getISVC(t, a, "svc-a")
	isvc.Spec.ContextSize = ptr.To(int32(4096))
	if err := a.config.K8sClient.Update(context.Background(), isvc); err != nil {
		t.Fatal(err)
	}
	mustStart(t, a, "svc-a")
	wantHailoRefusal(t, a, rec, secondErr)
}

// TestHailoDevice_HeldAfterASpecChangeStop: after a spec change has stopped
// the owner's engine and before the new one claims the device, the device
// stays the owner's.
func TestHailoDevice_HeldAfterASpecChangeStop(t *testing.T) {
	var (
		a         *MetalAgent
		armed     bool
		secondErr error
	)
	// The new engine's endpoint-name check reads svc-a's Service after the
	// old engine's teardown removed it.
	a, _, rec := hailoDeviceFixtureWith(t, &interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			err := w.Get(ctx, key, obj, opts...)
			if _, ok := obj.(*corev1.Service); ok && armed && key.Name == "svc-a" && apierrors.IsNotFound(err) {
				armed = false
				secondErr = a.ensureProcess(ctx, getISVC(t, a, "svc-b"))
			}
			return err
		},
	})
	mustStart(t, a, "svc-a")
	isvc := getISVC(t, a, "svc-a")
	isvc.Spec.ContextSize = ptr.To(int32(4096))
	if err := a.config.K8sClient.Update(context.Background(), isvc); err != nil {
		t.Fatal(err)
	}
	armed = true
	mustStart(t, a, "svc-a")
	if armed {
		t.Fatal("the restart did not check svc-a's endpoint name")
	}
	wantHailoRefusal(t, a, rec, secondErr)
}

// TestHailoDevice_FreedWhenTheModelIsNotHailo: an owner whose new Model is
// not hailo:// gives the device up.
func TestHailoDevice_FreedWhenTheModelIsNotHailo(t *testing.T) {
	a, _, _ := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")
	gguf := refusalModel()
	gguf.Name = "gguf"
	if err := a.config.K8sClient.Create(context.Background(), gguf); err != nil {
		t.Fatal(err)
	}
	isvc := getISVC(t, a, "svc-a")
	isvc.Spec.ModelRef, isvc.Spec.Runtime = gguf.Name, runtimeLlamaServer
	if err := a.config.K8sClient.Update(context.Background(), isvc); err != nil {
		t.Fatal(err)
	}
	mustStart(t, a, "svc-a")
	mustStart(t, a, "svc-b")
}

// adoptSvcA writes the running record of svc-a's Ollama engine with write,
// then has a (standing in for a restarted agent) adopt it.
func adoptSvcA(t *testing.T, a *MetalAgent, write func(engineRecord) error) {
	t.Helper()
	a.healthChecker = &mockHealthChecker{result: true}
	if err := write(engineRecord{Namespace: "default", Name: "svc-a", State: engineRecordRunning, Port: 8000,
		Runtime: runtimeOllama, ModelID: "qwen2.5-instruct:1.5b",
		SpecHash: computeSpecHash(getISVC(t, a, "svc-a"))}); err != nil {
		t.Fatal(err)
	}
	if !a.adoptEngines(context.Background())["default/svc-a"] {
		t.Fatal("svc-a's engine was not adopted")
	}
}

// TestHailoDevice_RestoredByAdoption: an agent that restarts and adopts the
// owner's engine from the record its start wrote keeps the device the
// owner's.
func TestHailoDevice_RestoredByAdoption(t *testing.T) {
	a, _, rec := hailoDeviceFixture(t)
	adoptSvcA(t, a, func(r engineRecord) error {
		return a.engineRecords.WriteRunning(&ManagedProcess{Namespace: r.Namespace, Name: r.Name, Port: r.Port,
			Runtime: r.Runtime, ModelID: r.ModelID, SpecHash: r.SpecHash, Hailo: true})
	})
	err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
	wantHailoRefusal(t, a, rec, err)
}

// TestHailoDevice_UnrecordedEngineAsksTheDaemon: a record from before records
// said whether the engine serves a hailo:// source makes its engine the owner
// when its daemon is hailo-ollama, and not when it is stock Ollama.
func TestHailoDevice_UnrecordedEngineAsksTheDaemon(t *testing.T) {
	for _, hailoOllama := range []bool{true, false} {
		a, _, rec := hailoDeviceFixture(t)
		a.hailoDaemon = func(_ context.Context, port int) bool {
			if port != 8000 {
				t.Errorf("asked the daemon on port %d, want the record's 8000", port)
			}
			return hailoOllama
		}
		adoptSvcA(t, a, a.engineRecords.write)
		err := a.ensureProcess(context.Background(), getISVC(t, a, "svc-b"))
		if hailoOllama {
			wantHailoRefusal(t, a, rec, err)
		} else if err != nil {
			t.Errorf("svc-b next to an engine on stock Ollama: %v", err)
		}
	}
}

// TestHailoDevice_RecordSaysHailo: the record of a hailo:// engine says so,
// and that of any other says it does not.
func TestHailoDevice_RecordSaysHailo(t *testing.T) {
	a, _, _ := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")
	rec, ok := a.engineRecords.read("default", "svc-a")
	if !ok || rec.Hailo == nil || !*rec.Hailo {
		t.Errorf("record %+v (found %t), want hailo: true", rec, ok)
	}
}

// writeLegacyOllamaRecords writes running Ollama records without the hailo
// field for each name, on the port ports gives it.
func writeLegacyOllamaRecords(t *testing.T, a *MetalAgent, ports map[string]int) {
	t.Helper()
	for name, port := range ports {
		if err := a.engineRecords.write(engineRecord{Namespace: "default", Name: name, State: engineRecordRunning,
			Port: port, Runtime: runtimeOllama, ModelID: "qwen2.5-instruct:1.5b"}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestHailoDevice_AdoptionAsksEachDaemonOnce: every Ollama record points at
// the one daemon, so an adoption pass asks its port once.
func TestHailoDevice_AdoptionAsksEachDaemonOnce(t *testing.T) {
	a, _, _ := hailoDeviceFixture(t)
	a.healthChecker = &mockHealthChecker{result: true}
	asked := map[int]int{}
	a.hailoDaemon = func(_ context.Context, port int) bool {
		asked[port]++
		return true
	}
	writeLegacyOllamaRecords(t, a, map[string]int{"svc-a": 8000, "svc-b": 8000, "svc-c": 8000})
	if adopted := a.adoptEngines(context.Background()); len(adopted) != 3 {
		t.Fatalf("adopted %v, want three engines", adopted)
	}
	if asked[8000] != 1 {
		t.Errorf("asked the daemon on 8000 %d times, want once", asked[8000])
	}
}

// TestHailoDevice_AdoptionProbesShareOneDeadline: daemons that accept a
// connection and never answer hold an adoption pass for one
// hailoDaemonTimeout in all, not one per record.
func TestHailoDevice_AdoptionProbesShareOneDeadline(t *testing.T) {
	prev := hailoDaemonTimeout
	hailoDaemonTimeout = 300 * time.Millisecond
	t.Cleanup(func() { hailoDaemonTimeout = prev })
	a, _, _ := hailoDeviceFixture(t)
	a.healthChecker = &mockHealthChecker{result: true}
	a.hailoDaemon = probeHailoDaemon
	ports := map[string]int{}
	for _, name := range []string{"svc-a", "svc-b", "svc-c"} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = conn.Close() })
			}
		}()
		ports[name] = ln.Addr().(*net.TCPAddr).Port
	}
	writeLegacyOllamaRecords(t, a, ports)
	start := time.Now()
	a.adoptEngines(context.Background())
	if took := time.Since(start); took > 2*hailoDaemonTimeout {
		t.Errorf("adoption took %s with three silent daemons, want about one %s", took, hailoDaemonTimeout)
	}
}

func TestProbeHailoDaemon(t *testing.T) {
	for path, want := range map[string]bool{"/hailo/v1/list": true, "/elsewhere": false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"models":["qwen2.5-instruct:1.5b"]}`))
		}))
		port := srv.Listener.Addr().(*net.TCPAddr).Port
		if got := probeHailoDaemon(context.Background(), port); got != want {
			t.Errorf("daemon serving %s: hailo-ollama %t, want %t", path, got, want)
		}
		srv.Close()
	}
}

func TestHailoDevice_OtherSourcesUnaffected(t *testing.T) {
	a, ex, _ := hailoDeviceFixture(t)
	mustStart(t, a, "svc-a")

	gguf := refusalModel()
	gguf.Name = "gguf"
	llama := refusalISVC("svc-c")
	llama.Spec.ModelRef = gguf.Name
	for _, o := range []runtimeObject{gguf, llama} {
		if err := a.config.K8sClient.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	mustStart(t, a, "svc-c")
	if ex.starts != 2 {
		t.Errorf("starts = %d, want 2", ex.starts)
	}
}
