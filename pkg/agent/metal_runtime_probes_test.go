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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func httpGetProbe(path string) *corev1.Probe {
	return withProbeDefaults(&corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{Path: path}}})
}

func statusServer(t *testing.T, status *atomic.Int32) int {
	t.Helper()
	return healthServerPort(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
	})
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestRunMetalRuntimeProbe_HTTPGet(t *testing.T) {
	var status atomic.Int32
	port := statusServer(t, &status)
	probe := httpGetProbe("/health")
	for _, tc := range []struct {
		status int32
		pass   bool
	}{{200, true}, {204, true}, {302, true}, {399, true}, {404, false}, {500, false}, {503, false}} {
		status.Store(tc.status)
		err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Port: port})
		if (err == nil) != tc.pass {
			t.Errorf("status %d: probe err = %v, want pass %v", tc.status, err, tc.pass)
		}
	}
	if err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Port: closedPort(t)}); err == nil {
		t.Error("a refused connection passed the probe")
	}
}

func TestRunMetalRuntimeProbe_HTTPGetPathHeadersAndPort(t *testing.T) {
	var seenPath, seenHeader string
	enginePort := healthServerPort(t, func(w http.ResponseWriter, r *http.Request) {
		seenPath, seenHeader = r.URL.Path, r.Header.Get("X-Probe")
		w.WriteHeader(http.StatusOK)
	})
	probe := httpGetProbe("/ready")
	probe.HTTPGet.HTTPHeaders = []corev1.HTTPHeader{{Name: "X-Probe", Value: "agent"}}
	probe.HTTPGet.Port = intstr.FromString("http")
	if err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Port: enginePort}); err != nil {
		t.Fatalf("probe on the engine port: %v", err)
	}
	if seenPath != "/ready" || seenHeader != "agent" {
		t.Errorf("request path %q header %q, want /ready with the probe's header", seenPath, seenHeader)
	}
	probe.HTTPGet.Port = intstr.FromInt(enginePort)
	if err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Port: closedPort(t)}); err != nil {
		t.Errorf("a numeric probe port must be dialled instead of the engine's: %v", err)
	}
}

func TestRunMetalRuntimeProbe_TimeoutIsAFailure(t *testing.T) {
	port := healthServerPort(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	start := time.Now()
	err := runMetalRuntimeProbe(context.Background(), httpGetProbe("/"), metalRuntimeProbeTarget{Port: port})
	if err == nil {
		t.Fatal("a response slower than timeoutSeconds passed the probe")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("probe took %s against a 1s timeout", elapsed)
	}
}

func TestRunMetalRuntimeProbe_TCPSocket(t *testing.T) {
	probe := withProbeDefaults(&corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{}}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	open := ln.Addr().(*net.TCPAddr).Port
	if err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Port: open}); err != nil {
		t.Errorf("tcpSocket on a listening port: %v", err)
	}
	if err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Port: closedPort(t)}); err == nil {
		t.Error("tcpSocket on a closed port passed")
	}
}

func execProbe(command ...string) *corev1.Probe {
	return withProbeDefaults(&corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: command}}})
}

func TestRunMetalRuntimeProbe_Exec(t *testing.T) {
	out := filepath.Join(t.TempDir(), "probe-args")
	rules, dir := fakeProgramRules(t)
	writeProgram(t, dir, "probe-recorder", `echo "$1 $2 $3 $PROBE_ENV" > '`+out+`'`+"\n")
	writeProgram(t, dir, "probe-fails", "exit 1\n")
	writeProgram(t, dir, "probe-slow", "exec sleep 10\n")
	target := metalRuntimeProbeTarget{Port: 9123, Env: []string{"PROBE_ENV=engine"}, Programs: rules,
		Values: templateValues{ServedModel: "qwen", Name: "svc", Namespace: "ns", ModelPath: "/m"}}
	probe := execProbe("probe-recorder", "{port}", "{servedModel}", "{namespace}/{name}")
	if err := runMetalRuntimeProbe(context.Background(), probe, target); err != nil {
		t.Fatalf("exec probe exiting 0: %v", err)
	}
	if got, _ := os.ReadFile(out); strings.TrimSpace(string(got)) != "9123 qwen ns/svc engine" {
		t.Errorf("exec probe saw %q, want its placeholders and the engine env", got)
	}
	if err := runMetalRuntimeProbe(context.Background(), execProbe("probe-fails"), target); err == nil {
		t.Error("exec probe exiting 1 passed")
	}
	start := time.Now()
	if err := runMetalRuntimeProbe(context.Background(), execProbe("probe-slow"), target); err == nil ||
		!strings.Contains(err.Error(), "timed out") {
		t.Errorf("exec probe outliving timeoutSeconds: err = %v, want a timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("exec probe took %s against a 1s timeout", elapsed)
	}
}

// TestRunMetalRuntimeProbe_ExecResolvesUnderTheBinaryRules: an exec probe
// whose command[0] resolves into a system directory fails without running.
func TestRunMetalRuntimeProbe_ExecResolvesUnderTheBinaryRules(t *testing.T) {
	systemShell(t)
	rules, _ := fakeProgramRules(t)
	rules.lookPath = func(string) (string, error) { return "/bin/sh", nil }
	err := runMetalRuntimeProbe(context.Background(), execProbe("sh", "-c", "exit 0"),
		metalRuntimeProbeTarget{Programs: rules})
	var refused *BinaryRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("exec probe of sh = %v, want a BinaryRefusedError", err)
	}
}

// TestProbeUntilResult_Thresholds: the result needs failureThreshold failures
// or successThreshold successes in a row, periodSeconds apart, after
// initialDelaySeconds.
func TestProbeUntilResult_Thresholds(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	var probes atomic.Int32
	port := healthServerPort(t, func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		w.WriteHeader(int(status.Load()))
	})
	target := metalRuntimeProbeTarget{Port: port}

	failing := httpGetProbe("/")
	failing.PeriodSeconds, failing.FailureThreshold = 1, 3
	start := time.Now()
	err := probeUntilResult(context.Background(), failing, target, nil, true)
	elapsed := time.Since(start)
	if !errors.Is(err, errProbeFailed) || probes.Load() != 3 {
		t.Fatalf("err = %v after %d probes, want errProbeFailed after 3", err, probes.Load())
	}
	if elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Errorf("3 failures 1s apart took %s, want about 2s", elapsed)
	}

	probes.Store(0)
	status.Store(http.StatusOK)
	passing := httpGetProbe("/")
	passing.PeriodSeconds, passing.SuccessThreshold, passing.InitialDelaySeconds = 1, 2, 1
	start = time.Now()
	if err := probeUntilResult(context.Background(), passing, target, nil, true); err != nil {
		t.Fatalf("passing probe: %v", err)
	}
	if n, elapsed := probes.Load(), time.Since(start); n != 2 || elapsed < 2*time.Second {
		t.Errorf("success after %d probes in %s, want 2 probes after a 1s delay and a 1s period", n, elapsed)
	}

	exited := make(chan struct{})
	close(exited)
	if err := probeUntilResult(context.Background(), failing, target, exited, true); !errors.Is(err, errChildExited) {
		t.Errorf("probe of an exited child: err = %v, want errChildExited", err)
	}
}

// TestWaitForMetalRuntimeStartup_StartupGatesReadiness: the readiness probe
// does not run until the startup probe has passed.
func TestWaitForMetalRuntimeStartup_StartupGatesReadiness(t *testing.T) {
	var startupCalls, readinessCalls, readinessBeforeStartup atomic.Int32
	var started atomic.Bool
	port := healthServerPort(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/startup":
			if startupCalls.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			started.Store(true)
		case "/ready":
			readinessCalls.Add(1)
			if !started.Load() {
				readinessBeforeStartup.Add(1)
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	startup := httpGetProbe("/startup")
	startup.PeriodSeconds, startup.FailureThreshold = 1, 10
	readiness := httpGetProbe("/ready")
	readiness.PeriodSeconds = 1
	if err := waitForMetalRuntimeStartup(context.Background(), metalRuntimeProbes{Startup: startup, Readiness: readiness},
		metalRuntimeProbeTarget{Port: port}, nil); err != nil {
		t.Fatalf("startup: %v", err)
	}
	if readinessCalls.Load() == 0 || readinessBeforeStartup.Load() != 0 {
		t.Errorf("readiness ran %d times, %d before startup passed; want it only after",
			readinessCalls.Load(), readinessBeforeStartup.Load())
	}

	startup.FailureThreshold = 2
	startupCalls.Store(-100)
	if err := waitForMetalRuntimeStartup(context.Background(), metalRuntimeProbes{Startup: startup, Readiness: readiness},
		metalRuntimeProbeTarget{Port: port}, nil); err == nil || !strings.Contains(err.Error(), "startup probe") {
		t.Errorf("a startup probe out of failures: err = %v, want a startup probe failure", err)
	}
}

// TestWaitForMetalRuntimeStartup_ReadinessFailuresDoNotFailTheStart: an engine
// that binds its port before it has loaded passes a tcpSocket startup probe
// and fails readiness for a while; the start waits for readiness within the
// startup budget instead of failing at readiness's failureThreshold, and
// fails once that budget is spent.
func TestWaitForMetalRuntimeStartup_ReadinessFailuresDoNotFailTheStart(t *testing.T) {
	loadedAt := time.Now().Add(3 * time.Second)
	port := healthServerPort(t, func(w http.ResponseWriter, _ *http.Request) {
		if time.Now().Before(loadedAt) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	startup := withProbeDefaults(&corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{}},
		PeriodSeconds: 1, FailureThreshold: 10})
	readiness := httpGetProbe("/ready")
	readiness.PeriodSeconds, readiness.FailureThreshold = 1, 1
	target := metalRuntimeProbeTarget{Port: port}
	probes := metalRuntimeProbes{Startup: startup, Readiness: readiness}
	if err := waitForMetalRuntimeStartup(context.Background(), probes, target, nil); err != nil {
		t.Fatalf("an engine ready 3s after binding, within a 10s startup budget: %v", err)
	}

	loadedAt = time.Now().Add(time.Hour)
	startup.FailureThreshold = 2
	start := time.Now()
	err := waitForMetalRuntimeStartup(context.Background(), probes, target, nil)
	if err == nil || !strings.Contains(err.Error(), "startup budget") {
		t.Fatalf("an engine never ready: err = %v, want the startup budget spent", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("gave up after %s, want about the 2s budget", elapsed)
	}
}

func TestEffectiveMetalRuntimeProbes(t *testing.T) {
	rt := resolvedMetalRuntime{Name: "e", Spec: testMetalRuntime("e", "engine").Spec,
		Probes: metalRuntimeProbes{Startup: httpGetProbe("/health"), Readiness: httpGetProbe("/health")}}
	rt.Probes.Startup.PeriodSeconds = 4
	isvc := metalRuntimeISVC("svc", "e")

	if got := effectiveMetalRuntimeProbes(rt, isvc); got.Startup.FailureThreshold != 3 ||
		got.Readiness.HTTPGet.Path != "/health" || got.Liveness != nil {
		t.Errorf("no overrides: %+v, want the MetalRuntime's probes", got)
	}

	isvc.Spec.ProbeOverrides = &inferencev1alpha1.ProbeOverrides{
		Readiness: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ready"}}},
		Liveness:  &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{}}},
	}
	got := effectiveMetalRuntimeProbes(rt, isvc)
	if got.Readiness.HTTPGet.Path != "/ready" || got.Readiness.PeriodSeconds != 10 || got.Liveness.TCPSocket == nil ||
		got.Startup.HTTPGet.Path != "/health" {
		t.Errorf("overrides: %+v, want readiness and liveness replaced with kubelet defaults, startup kept", got)
	}

	isvc.Spec.StartupTimeout = &metav1.Duration{Duration: 90 * time.Second}
	if got := effectiveMetalRuntimeProbes(rt, isvc); got.Startup.FailureThreshold != 23 ||
		rt.Probes.Startup.FailureThreshold != 3 {
		t.Errorf("startupTimeout 90s on a 4s period: failureThreshold %d (MetalRuntime's now %d), want ceil(90/4) "+
			"= 23 and the MetalRuntime's own left alone", got.Startup.FailureThreshold, rt.Probes.Startup.FailureThreshold)
	}
	isvc.Spec.ProbeOverrides.Startup = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{}},
	}
	if got := effectiveMetalRuntimeProbes(rt, isvc); got.Startup.FailureThreshold != 3 || got.Startup.TCPSocket == nil {
		t.Errorf("startupTimeout with a startup override: %+v, want the override as written", got.Startup)
	}
}

func TestValidateMetalRuntimeProbe_FromInferenceService(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe *corev1.Probe
		want  string
	}{
		{"exec", execProbe("strata-ready", "{port}"), ""},
		{"exec with a path", execProbe("/bin/true"), "bare program name"},
		{"numeric httpGet port", &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/", Port: intstr.FromInt32(22)}}}, "may probe only the engine's port"},
		{"numeric tcpSocket port", &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
			Port: intstr.FromInt32(22)}}}, "may probe only the engine's port"},
		{"named port", &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/", Port: intstr.FromString("http")}}}, ""},
		{"port 0", &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMetalRuntimeProbe(probeKindReadiness, tc.probe, probeFromInferenceService)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validate = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	numeric := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
		Port: intstr.FromInt32(8081)}}}
	if err := validateMetalRuntimeProbe(probeKindReadiness, numeric, probeFromMetalRuntime); err != nil {
		t.Errorf("a numeric port from a MetalRuntime refused: %v", err)
	}
}

func TestEnsureProcess_ProbeOverrides(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overrides *inferencev1alpha1.ProbeOverrides
		lookPath  string
		want      string
	}{
		{"exec readiness on the host's PATH", &inferencev1alpha1.ProbeOverrides{
			Readiness: execProbe("strata", "--ready", "{port}")}, "", ""},
		{"exec readiness in a system directory", &inferencev1alpha1.ProbeOverrides{
			Readiness: execProbe("sh", "-c", "true")}, "/bin/sh", "inside the system directory"},
		{"numeric liveness port", &inferencev1alpha1.ProbeOverrides{Liveness: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(22)}}}},
			"", "may probe only the engine's port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.lookPath != "" {
				systemShell(t)
			}
			isvc := metalRuntimeISVC("svc", "strata")
			isvc.Spec.ProbeOverrides = tc.overrides
			a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), realEngineMetalRuntimeObject(t, "strata"))
			if tc.lookPath != "" {
				fake := a.binaryRules.lookPath
				a.binaryRules.lookPath = func(file string) (string, error) {
					if file == "sh" {
						return tc.lookPath, nil
					}
					return fake(file)
				}
			}
			err := a.ensureProcess(context.Background(), isvc)
			if tc.want == "" {
				if err != nil || ex.starts != 1 {
					t.Fatalf("err = %v starts = %d, want the override accepted and one start", err, ex.starts)
				}
				if got := ex.lastCfg.MetalRuntimeProbes.Readiness.Exec.Command[0]; got != "strata" {
					t.Errorf("readiness command[0] = %q, want the override's", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), EventReasonProbeOverrideRejected) ||
				!strings.Contains(err.Error(), tc.want) || ex.starts != 0 {
				t.Fatalf("err = %v starts = %d, want ProbeOverrideRejected (%q) and no start", err, ex.starts, tc.want)
			}
		})
	}
}

func TestEnsureProcess_MetalRuntimeGetsTheEffectiveProbes(t *testing.T) {
	isvc := metalRuntimeISVC("svc", "colibri")
	isvc.Spec.ProbeOverrides = &inferencev1alpha1.ProbeOverrides{Readiness: &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/override"}}}}
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel(), realEngineMetalRuntimeObject(t, "colibri"))
	if err := a.ensureProcess(context.Background(), isvc); err != nil {
		t.Fatalf("ensureProcess: %v", err)
	}
	probes := ex.lastCfg.MetalRuntimeProbes
	if probes == nil || probes.Readiness.HTTPGet.Path != "/override" || probes.Startup.HTTPGet.Path != "/health" ||
		probes.Startup.FailureThreshold != 360 {
		t.Fatalf("executor probes = %+v, want the readiness override and colibri's startup probe", probes)
	}
	before := a.desiredSpecHash(isvc)
	isvc.Spec.ProbeOverrides.Readiness.PeriodSeconds = 3
	if a.desiredSpecHash(isvc) == before {
		t.Error("editing a probe override left the desired spec hash unchanged")
	}
}

// probeAgent is an agent tracking one MetalRuntime service on port, with its
// endpoint registered, for the probe loop.
func probeAgent(t *testing.T, port int, probes metalRuntimeProbes) (*MetalAgent, *ManagedProcess, *recordingExecutor) {
	t.Helper()
	isvc := metalRuntimeISVC("svc", "fake")
	a, ex, _ := metalRuntimeAgent(t, isvc, refusalModel())
	proc := &ManagedProcess{Name: isvc.Name, Namespace: isvc.Namespace, PID: 4242, Port: port, Healthy: true,
		Runtime: "fake", MetalRuntime: &metalRuntimeEngine{Name: "fake", Probes: probes}}
	a.processes["default/svc"] = proc
	if err := a.registry.RegisterEndpoint(context.Background(), isvc, port); err != nil {
		t.Fatal(err)
	}
	return a, proc, ex
}

func metalRuntimeEndpointReady(t *testing.T, a *MetalAgent) bool {
	t.Helper()
	slice := &discoveryv1.EndpointSlice{}
	if err := a.config.K8sClient.Get(context.Background(), types.NamespacedName{Name: "svc", Namespace: "default"},
		slice); err != nil || len(slice.Endpoints) != 1 {
		t.Fatalf("endpoint slice: %v (%d endpoints)", err, len(slice.Endpoints))
	}
	return ptr.Deref(slice.Endpoints[0].Conditions.Ready, false)
}

// TestRunMetalRuntimeProbes_ReadinessWithdrawsAndRestoresTheEndpoint:
// readiness failing failureThreshold times withdraws the endpoint and keeps
// the engine, the heartbeat does not register it again, and readiness passing
// again restores it. Nothing is started or loaded meanwhile.
func TestRunMetalRuntimeProbes_ReadinessWithdrawsAndRestoresTheEndpoint(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	port := statusServer(t, &status)
	readiness := httpGetProbe("/ready")
	readiness.PeriodSeconds, readiness.FailureThreshold = 1, 2
	a, proc, ex := probeAgent(t, port, metalRuntimeProbes{Readiness: readiness})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); a.runMetalRuntimeProbes(ctx, "default/svc", proc) }()
	t.Cleanup(func() { cancel(); wg.Wait() })

	status.Store(http.StatusServiceUnavailable)
	waitUntil(t, "endpoint withdrawn", func() bool { return !metalRuntimeEndpointReady(t, a) })
	a.heartbeatOnce(context.Background())
	if metalRuntimeEndpointReady(t, a) {
		t.Fatal("the heartbeat registered a not-ready MetalRuntime service again")
	}
	if !a.tracksProcess("default/svc", proc) || len(ex.stopped) != 0 || ex.starts != 0 {
		t.Fatal("a failing readiness probe stopped or started the engine")
	}

	status.Store(http.StatusOK)
	waitUntil(t, "endpoint restored", func() bool { return metalRuntimeEndpointReady(t, a) })
	if ex.starts != 0 {
		t.Error("readiness passing again started the engine")
	}
}

// TestRunMetalRuntimeProbes_LivenessRestartsTheEngine: liveness failing
// failureThreshold times stops the engine and schedules its restart.
func TestRunMetalRuntimeProbes_LivenessRestartsTheEngine(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	port := statusServer(t, &status)
	liveness := httpGetProbe("/live")
	liveness.PeriodSeconds, liveness.FailureThreshold = 1, 2
	a, proc, ex := probeAgent(t, port, metalRuntimeProbes{Liveness: liveness})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { defer close(done); a.runMetalRuntimeProbes(ctx, "default/svc", proc) }()

	time.Sleep(2500 * time.Millisecond)
	if !a.tracksProcess("default/svc", proc) {
		t.Fatal("a passing liveness probe stopped the engine")
	}
	status.Store(http.StatusInternalServerError)
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("liveness failing twice did not end the probe loop")
	}
	if a.tracksProcess("default/svc", proc) || len(ex.stopped) != 1 {
		t.Fatalf("stopped = %v, want the engine stopped once for a restart", ex.stopped)
	}
	a.mu.RLock()
	_, restarting := a.restarts["default/svc"]
	a.mu.RUnlock()
	if !restarting {
		t.Error("no restart scheduled for the engine liveness stopped")
	}
}

func TestHealthMonitor_SkipsMetalRuntimeServices(t *testing.T) {
	a := NewMetalAgent(MetalAgentConfig{})
	a.processes["default/svc"] = &ManagedProcess{Name: "svc", Namespace: "default", Port: 18080,
		Runtime: "fake", Healthy: true, MetalRuntime: &metalRuntimeEngine{Name: "fake", Probes: defaultMetalRuntimeProbes()}}
	checker := &mockHealthChecker{result: false}
	NewHealthMonitor(a, checker, time.Minute, newNopLogger()).checkAll(context.Background())
	if checker.calls != 0 {
		t.Errorf("health monitor probed a MetalRuntime service %d times; its probes are runMetalRuntimeProbes'",
			checker.calls)
	}
}

// TestValidateLifecycleHandler: exec, httpGet and sleep are accepted;
// tcpSocket, two handlers, an empty sleep and an exec placeholder outside the
// lifecycle set are refused.
func TestValidateLifecycleHandler(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler *corev1.LifecycleHandler
		want    string
	}{
		{"exec", execLifecycle("magnitude", "models", "load", "{servedModel}", "{memoryMiB}"), ""},
		{"httpGet", &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/warm"}}, ""},
		{"sleep", &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 2}}, ""},
		{"tcpSocket", &corev1.LifecycleHandler{TCPSocket: &corev1.TCPSocketAction{}},
			"Kubernetes deprecated for lifecycle hooks"},
		{"two handlers", &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"warm"}},
			Sleep: &corev1.SleepAction{Seconds: 1}}, "set exactly one"},
		{"a sleep of no time", &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{}}, "must be positive"},
		{"{bindHost}", execLifecycle("warm", "{bindHost}"), "unknown placeholder {bindHost}"},
		{"a command with a path", execLifecycle("/usr/bin/curl", "x"), "bare program name"},
		{"an HTTPS httpGet", &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/", Scheme: corev1.URISchemeHTTPS}}, "scheme HTTPS is not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLifecycleHandler(lifecycleHookPostStart, tc.handler)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validate = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// TestRunLifecycleHandler: an exec handler must exit 0, an httpGet handler
// with no port reaches the engine's port and must answer 200-399, and a sleep
// waits its seconds unless the context ends first.
func TestRunLifecycleHandler(t *testing.T) {
	rules, dir := fakeProgramRules(t)
	writeProgram(t, dir, "ok", "exit 0\n")
	writeProgram(t, dir, "fails", "echo 'not loaded' >&2\nexit 2\n")
	var status atomic.Int32
	status.Store(http.StatusOK)
	target := metalRuntimeProbeTarget{Port: statusServer(t, &status), Programs: rules}
	ctx := context.Background()
	if err := runLifecycleHandler(ctx, lifecycleHookPostStart, execLifecycle("ok"), target); err != nil {
		t.Errorf("exec exiting 0: %v", err)
	}
	if err := runLifecycleHandler(ctx, lifecycleHookPostStart, execLifecycle("fails"), target); err == nil ||
		!strings.Contains(err.Error(), "lifecycle.postStart") || !strings.Contains(err.Error(), "not loaded") {
		t.Errorf("exec exiting 2: %v, want a failure naming the hook and the output", err)
	}
	get := &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/warm"}}
	if err := runLifecycleHandler(ctx, lifecycleHookPostStart, get, target); err != nil {
		t.Errorf("httpGet on the engine's port answering 200: %v", err)
	}
	status.Store(http.StatusServiceUnavailable)
	if err := runLifecycleHandler(ctx, lifecycleHookPostStart, get, target); err == nil {
		t.Error("httpGet answering 503 passed")
	}
	sleep := &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 30}}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := runLifecycleHandler(short, lifecycleHookPreStop, sleep, target); err == nil ||
		time.Since(start) > 5*time.Second {
		t.Errorf("a 30s sleep under a 200ms deadline: err = %v after %s, want it cut short", err, time.Since(start))
	}
}

// TestRunMetalRuntimeProbe_ExecHonoursALongTimeout: an exec probe runs for as
// long as its timeoutSeconds allows, with no shorter cap, and its command is
// told the time it has left, which probe chat takes as its own timeout.
func TestRunMetalRuntimeProbe_ExecHonoursALongTimeout(t *testing.T) {
	out := filepath.Join(t.TempDir(), "timeout")
	rules, dir := fakeProgramRules(t)
	writeProgram(t, dir, "queued-completion", `echo "$`+ProbeTimeoutEnvVar+`" > '`+out+`'`+"\nsleep 2\n")
	probe := execProbe("queued-completion")
	probe.TimeoutSeconds = 180
	if err := runMetalRuntimeProbe(context.Background(), probe, metalRuntimeProbeTarget{Programs: rules}); err != nil {
		t.Fatalf("a 2s probe under a 180s timeout: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	left, err := time.ParseDuration(strings.TrimSpace(string(raw)))
	if err != nil || left > 180*time.Second || left < 179*time.Second {
		t.Errorf("%s = %q (%v), want about 180s", ProbeTimeoutEnvVar, raw, err)
	}
}
