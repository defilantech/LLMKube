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
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// writeProgram writes an executable shell script named name into dir, the
// $PATH of fakeProgramRules, and returns its path.
func writeProgram(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("write program %s: %v", name, err)
	}
	return path
}

// metalRuntimeFixture returns a MetalRuntime executor whose MetalRuntime,
// "fake", runs the program "fake-engine" with body, over a model store holding
// the model directory "qwen", the config that selects it, and the $PATH
// directory its programs are found in.
func metalRuntimeFixture(t *testing.T, body string) (*MetalRuntimeExecutor, ExecutorConfig, string) {
	t.Helper()
	store := t.TempDir()
	if err := os.MkdirAll(filepath.Join(store, "qwen"), 0o755); err != nil {
		t.Fatal(err)
	}
	rules, dir := fakeProgramRules(t)
	program := writeProgram(t, dir, "fake-engine", body)
	mr := testMetalRuntime("fake", "fake-engine", "serve", "--model", "{modelPath}", "--host", "{bindHost}",
		"--port={port}", "--alias", "{servedModel}", "--budget", "{memoryMiB}")
	mr.Spec.Env = map[string]string{"FAKE_ENGINE_MODE": "test"}
	readiness := httpGetProbe("/ready")
	readiness.PeriodSeconds, readiness.FailureThreshold = 1, 10
	rt := resolvedMetalRuntime{Name: mr.Name, Spec: mr.Spec, Probes: metalRuntimeProbes{Readiness: readiness},
		ProgramPaths: map[string]string{"fake-engine": program}}
	e := NewMetalRuntimeExecutor(store, nil, rules, newNopLogger())
	cfg := ExecutorConfig{
		Name:                "isvc",
		Namespace:           "ns",
		ModelSource:         "qwen",
		ModelName:           "qwen-model",
		ServedModelName:     "qwen38",
		MetalRuntime:        &rt,
		AdmittedMemoryBytes: 1 << 30,
	}
	return e, cfg, dir
}

// execLifecycle is an exec lifecycle handler running command.
func execLifecycle(command ...string) *corev1.LifecycleHandler {
	return &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: command}}
}

// readyPathPort serves 200 on /ready only, standing in for the fake engine's
// HTTP side.
func readyPathPort(t *testing.T) int {
	t.Helper()
	return healthServerPort(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ready" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
}

func TestMetalRuntimeStartProcess_HealthyChildThenStop(t *testing.T) {
	out := t.TempDir()
	argsFile := filepath.Join(out, "args")
	envFile := filepath.Join(out, "env")
	e, cfg, dir := metalRuntimeFixture(t,
		recordCmd(`for a in "$@"; do echo "$a"; done`, argsFile)+
			recordCmd(`echo "$FAKE_ENGINE_MODE"`, envFile)+
			"exec sleep 60\n")
	cfg.MetalRuntime.Spec.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "/v1/systemone"}}
	program := filepath.Join(dir, "fake-engine")
	port := readyPathPort(t)
	e.allocatePort = func() (int, error) { return port, nil }
	var spawned SpawnedProcess
	cfg.OnSpawned = func(sp SpawnedProcess) error { spawned = sp; return nil }

	proc, err := e.StartProcess(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartProcess with a healthy child: %v", err)
	}
	modelPath := filepath.Join(e.modelStorePath, "qwen")
	if !proc.Healthy || proc.Port != port || proc.ModelPath != modelPath || proc.ModelID != "qwen38" ||
		proc.MetalRuntime == nil || proc.MetalRuntime.Name != "fake" || proc.MetalRuntime.Daemon {
		t.Errorf("process = %+v, want healthy on %d serving qwen38 from %s by MetalRuntime fake", proc, port, modelPath)
	}
	if len(proc.MetalRuntime.Routes) != 1 || proc.MetalRuntime.Routes[0].Path != "/v1/systemone" {
		t.Errorf("process routes = %+v, want the MetalRuntime's POST /v1/systemone", proc.MetalRuntime.Routes)
	}
	if proc.MetalRuntime.Probes.Readiness == nil || proc.MetalRuntime.Probes.Readiness.HTTPGet.Path != "/ready" ||
		proc.MetalRuntime.Digest != cfg.MetalRuntime.digest() {
		t.Errorf("process engine = %+v, want the MetalRuntime's readiness probe and digest", proc.MetalRuntime)
	}
	if spawned.MetalRuntime == nil || spawned.MetalRuntime.Name != "fake" || spawned.LaunchPath != program {
		t.Errorf("spawned = %+v, want MetalRuntime fake launched from %s", spawned, program)
	}
	requireOwnProcessGroup(t, proc.PID, spawned)
	logPath := filepath.Join(e.modelStorePath, "metalruntime-fake-ns-isvc.log")
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("per-process log not created: %v", err)
	}
	wantArgs := []string{"serve", "--model", modelPath, "--host", "127.0.0.1",
		fmt.Sprintf("--port=%d", port), "--alias", "qwen38", "--budget", "1024"}
	if got := readLines(t, argsFile); !reflect.DeepEqual(got, wantArgs) {
		t.Errorf("child argv\n got %q\nwant %q", got, wantArgs)
	}
	if env := readLines(t, envFile); len(env) != 1 || env[0] != "test" {
		t.Errorf("child FAKE_ENGINE_MODE = %q, want the engine's env", env)
	}

	exit := e.trackedChild(proc.PID)
	if exit == nil {
		t.Fatal("started child is not tracked")
	}
	if err := e.StopProcess(proc.PID); err != nil {
		t.Fatalf("StopProcess: %v", err)
	}
	select {
	case <-exit.done:
	case <-time.After(5 * time.Second):
		t.Fatal("reaper did not observe the child's exit")
	}
}

// TestMetalRuntimeStartProcess_StartupWaitsForTheReadinessProbe: the start
// waits on the MetalRuntime's readiness path, not /health, and an override
// from the config replaces the MetalRuntime's probe.
func TestMetalRuntimeStartProcess_StartupWaitsForTheReadinessProbe(t *testing.T) {
	e, cfg, _ := metalRuntimeFixture(t, "exec sleep 60\n")
	healthOnly := healthyPort(t) // 200 on every path
	e.allocatePort = func() (int, error) { return healthOnly, nil }
	proc, err := e.StartProcess(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	_ = e.StopProcess(proc.PID)

	notFound := healthServerPort(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	e.allocatePort = func() (int, error) { return notFound, nil }
	cfg.MetalRuntime.Probes.Readiness.FailureThreshold = 2
	if proc, err := e.StartProcess(context.Background(), cfg); err == nil {
		_ = e.StopProcess(proc.PID)
		t.Fatal("ready on /health although the engine's readiness probe is /ready")
	} else if !strings.Contains(err.Error(), "readiness probe") || !strings.Contains(err.Error(), "/ready") {
		t.Errorf("error = %v, want it to name the failed readiness probe", err)
	}

	override := metalRuntimeProbes{Readiness: httpGetProbe("/health")}
	override.Readiness.PeriodSeconds = 1
	cfg.MetalRuntimeProbes = &override
	proc, err = e.StartProcess(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartProcess with a /health readiness override: %v", err)
	}
	_ = e.StopProcess(proc.PID)
}

func TestMetalRuntimeStartProcess_ChildExitFailsFast(t *testing.T) {
	e, cfg, _ := metalRuntimeFixture(t, "echo 'error: no such model' >&2\nexit 3\n")
	port := closedPort(t) // nothing answers, as for an engine that dies before it binds
	e.allocatePort = func() (int, error) { return port, nil }
	cfg.MetalRuntime.Probes.Readiness.FailureThreshold = 60
	start := time.Now()
	_, err := e.StartProcess(context.Background(), cfg)
	if err == nil {
		t.Fatal("StartProcess succeeded with a child that exited")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("StartProcess took %s; it waited on a dead child", elapsed)
	}
	for _, want := range []string{"no such model", "exit status 3", `MetalRuntime "fake" engine`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	if len(e.children) != 0 {
		t.Errorf("exited child left tracked: %v", e.children)
	}
}

// TestMetalRuntimeStopProcess_StopsTheEngineGroup: an engine whose launcher
// spawns a supervisor and a server is stopped as a group.
func TestMetalRuntimeStopProcess_StopsTheEngineGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	e, cfg, _ := metalRuntimeFixture(t, "sleep 60 & echo $! > "+pidFile+"\nwait\n")
	e.allocatePort = func() (int, error) { return readyPathPort(t), nil }
	proc, err := e.StartProcess(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	var grandchild int
	for i := 0; i < 50 && grandchild == 0; i++ {
		if b, err := os.ReadFile(pidFile); err == nil {
			_, _ = fmt.Sscanf(string(b), "%d", &grandchild)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchild == 0 {
		_ = e.StopProcess(proc.PID)
		t.Fatal("fake engine did not start its grandchild")
	}
	if err := e.StopProcess(proc.PID); err != nil {
		t.Fatalf("StopProcess: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(grandchild, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(grandchild, 0); !errors.Is(err, syscall.ESRCH) {
		_ = syscall.Kill(grandchild, syscall.SIGKILL)
		t.Fatalf("grandchild %d survived the engine stop: %v", grandchild, err)
	}
}

// TestMetalRuntimeStartProcess_PostStartRunsAfterTheSpawn: postStart runs
// once the engine process has started, with the service's placeholders and
// the MetalRuntime's env.
func TestMetalRuntimeStartProcess_PostStartRunsAfterTheSpawn(t *testing.T) {
	out := t.TempDir()
	started, hook := filepath.Join(out, "started"), filepath.Join(out, "hook")
	e, cfg, dir := metalRuntimeFixture(t, "touch '"+started+"'\nexec sleep 60\n")
	writeProgram(t, dir, "warm", `while [ ! -e '`+started+`' ]; do sleep 0.05; done
echo "$1 $FAKE_ENGINE_MODE" > '`+hook+`'
`)
	cfg.MetalRuntime.PostStart = execLifecycle("warm", "{servedModel}")
	cfg.MetalRuntime.ProgramPaths["warm"] = filepath.Join(dir, "warm")
	e.allocatePort = func() (int, error) { return readyPathPort(t), nil }
	proc, err := e.StartProcess(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	defer func() { _ = e.StopProcess(proc.PID) }()
	if got := readLines(t, hook); len(got) != 1 || got[0] != "qwen38 test" {
		t.Errorf("postStart saw %q, want it to run after the spawn with {servedModel} and the env", got)
	}
}

// TestMetalRuntimeStartProcess_PostStartFailureStopsTheEngine: a failed
// postStart fails the start and stops the engine, as the kubelet kills a
// container whose postStart failed.
func TestMetalRuntimeStartProcess_PostStartFailureStopsTheEngine(t *testing.T) {
	e, cfg, dir := metalRuntimeFixture(t, "exec sleep 60\n")
	writeProgram(t, dir, "warm", "echo 'cannot warm the cache' >&2\nexit 4\n")
	cfg.MetalRuntime.PostStart = execLifecycle("warm")
	// A readiness probe that never passes: only postStart can end the start
	// in time.
	e.allocatePort = func() (int, error) { return closedPort(t), nil }
	var spawned SpawnedProcess
	cfg.OnSpawned = func(sp SpawnedProcess) error { spawned = sp; return nil }
	start := time.Now()
	_, err := e.StartProcess(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "lifecycle.postStart") ||
		!strings.Contains(err.Error(), "cannot warm the cache") {
		t.Fatalf("StartProcess = %v, want the postStart failure", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("the start took %s: a failed postStart did not end it", time.Since(start))
	}
	if err := syscall.Kill(spawned.PID, 0); !errors.Is(err, syscall.ESRCH) {
		_ = syscall.Kill(-spawned.PID, syscall.SIGKILL)
		t.Fatalf("engine %d still runs after its postStart failed: %v", spawned.PID, err)
	}
}

// daemonFixture returns a MetalRuntime executor whose daemon MetalRuntime,
// "daemon", serves on port and loads and unloads with the program "loader",
// which appends "load|unload <model>" to the returned log.
func daemonFixture(t *testing.T, port int, loaderExit int) (*MetalRuntimeExecutor, ExecutorConfig, string) {
	t.Helper()
	rules, dir := fakeProgramRules(t)
	log := filepath.Join(t.TempDir(), "loader.log")
	loader := writeProgram(t, dir, "loader", fmt.Sprintf("echo \"$1 $2\" >> '%s'\nexit %d\n", log, loaderExit))
	mr := testDaemonMetalRuntime("daemon", port, "/inference/v1")
	readiness := httpGetProbe("/ready")
	readiness.PeriodSeconds, readiness.FailureThreshold = 1, 2
	rt, err := newResolvedMetalRuntime(mr.Name, mr.Spec)
	if err != nil {
		t.Fatal(err)
	}
	rt.Probes = metalRuntimeProbes{Readiness: readiness}
	rt.ProgramPaths = map[string]string{"loader": loader}
	e := NewMetalRuntimeExecutor(t.TempDir(), nil, rules, newNopLogger())
	e.allocatePort = func() (int, error) { t.Fatal("a daemon start allocated a port"); return 0, nil }
	cfg := ExecutorConfig{Name: "isvc", Namespace: "ns", ModelSource: "pvc://not/resolved", ModelName: "m",
		ServedModelName: "glimmer", MetalRuntime: &rt}
	return e, cfg, log
}

// TestMetalRuntimeStartProcess_DaemonLoadsTheModel: a daemon start spawns
// nothing: postStart loads the model, the probes run on the daemon's port,
// and the process is the model in the daemon (PID 0) with preStop rendered
// to unload it. The model source is not resolved: no template uses
// {modelPath}.
func TestMetalRuntimeStartProcess_DaemonLoadsTheModel(t *testing.T) {
	e, cfg, log := daemonFixture(t, readyPathPort(t), 0)
	proc, err := e.StartProcess(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	if proc.PID != 0 || proc.Port != int(cfg.MetalRuntime.Spec.Daemon.Port) || proc.ModelID != "glimmer" ||
		proc.MetalRuntime == nil || !proc.MetalRuntime.Daemon || proc.MetalRuntime.APIPrefix != "/inference/v1" {
		t.Fatalf("process = %+v (engine %+v), want the daemon's model glimmer with no PID", proc, proc.MetalRuntime)
	}
	if got := proc.MetalRuntime.PreStop.Exec.Command; !reflect.DeepEqual(got, []string{"loader", "unload", "glimmer"}) {
		t.Errorf("preStop = %q, want it rendered for glimmer", got)
	}
	if got := readLines(t, log); !reflect.DeepEqual(got, []string{"load glimmer"}) {
		t.Errorf("loader ran %q, want one load of glimmer", got)
	}
	if len(e.children) != 0 {
		t.Errorf("a daemon start tracked children: %v", e.children)
	}
}

// TestMetalRuntimeStartProcess_DaemonDownloadsNoHuggingFaceSource: the daemon
// pulls an hf:// model itself, so a daemon start downloads nothing.
func TestMetalRuntimeStartProcess_DaemonDownloadsNoHuggingFaceSource(t *testing.T) {
	e, cfg, _ := daemonFixture(t, readyPathPort(t), 0)
	downloader := &recordingDownloader{path: filepath.Join(t.TempDir(), "model.gguf")}
	e.downloader = downloader
	cfg.ModelSource = "hf://bartowski/Glimmer-GGUF/Glimmer-Q4_K_M.gguf"
	if _, err := e.StartProcess(context.Background(), cfg); err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	if len(downloader.sources) != 0 {
		t.Errorf("a daemon start downloaded %q", downloader.sources)
	}
}

func TestMetalRuntimeStartProcess_DaemonPostStartFailureFailsTheStart(t *testing.T) {
	e, cfg, _ := daemonFixture(t, readyPathPort(t), 5)
	if _, err := e.StartProcess(context.Background(), cfg); err == nil ||
		!strings.Contains(err.Error(), "failed its lifecycle.postStart, which loads model \"glimmer\"") {
		t.Fatalf("StartProcess = %v, want the load failure", err)
	}
}

// TestMetalRuntimeStartProcess_DaemonFailedProbeUnloads: a model that loads
// but fails its readiness probe within the budget is unloaded again.
func TestMetalRuntimeStartProcess_DaemonFailedProbeUnloads(t *testing.T) {
	e, cfg, log := daemonFixture(t, closedPort(t), 0)
	cfg.MetalRuntime.Probes.Startup = nil
	if _, err := e.StartProcess(context.Background(), cfg); err == nil {
		t.Fatal("StartProcess succeeded with a model that never got ready")
	}
	if got := readLines(t, log); !reflect.DeepEqual(got, []string{"load glimmer", "unload glimmer"}) {
		t.Errorf("loader ran %q, want the load and then the unload", got)
	}
}

// recordingDownloader stands in for MetalExecutor.ensureRecordedModel.
type recordingDownloader struct {
	path    string
	sources []string
}

func (d *recordingDownloader) ensureRecordedModel(_ context.Context, config ExecutorConfig) (string, error) {
	d.sources = append(d.sources, config.ModelSource)
	return d.path, nil
}

func TestMetalRuntimeResolveModelPath(t *testing.T) {
	e, cfg, _ := metalRuntimeFixture(t, "exit 0\n")
	local := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(local, []byte("gguf"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.modelStorePath, "qwen-model"), 0o755); err != nil {
		t.Fatal(err)
	}
	downloaded := filepath.Join(e.modelStorePath, "qwen-model", "model.gguf")
	downloader := &recordingDownloader{path: downloaded}
	e.downloader = downloader
	tests := []struct {
		source  string
		want    string
		wantErr string
	}{
		{source: "", want: filepath.Join(e.modelStorePath, "qwen-model")},
		{source: "qwen", want: filepath.Join(e.modelStorePath, "qwen")},
		{source: local, want: local},
		{source: "file://" + local, want: local},
		{source: "https://example.invalid/model.gguf", want: downloaded},
		{source: "hf://org/repo/model.gguf", want: downloaded},
		{source: "missing-dir", wantErr: "not found"},
		{source: "pvc://claim/model", wantErr: "scheme MetalRuntimes do not serve"},
	}
	for _, tc := range tests {
		t.Run(tc.source, func(t *testing.T) {
			cfg.ModelSource = tc.source
			got, err := e.resolveModelPath(context.Background(), cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("resolveModelPath = %q, %v; want an error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("resolveModelPath = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if want := []string{"https://example.invalid/model.gguf", "hf://org/repo/model.gguf"}; !reflect.DeepEqual(
		downloader.sources, want) {
		t.Errorf("downloads = %q, want exactly the http(s) and hf sources %q", downloader.sources, want)
	}
}
