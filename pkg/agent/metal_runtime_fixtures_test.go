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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/agent/policy"
)

// realEngineMetalRuntimes are the MetalRuntimes of #2759 for Strata,
// colibri, SwiftLM and Magnitude, and of the Linux host agent guide for
// laya-hailo10h, as an operator would apply them.
const realEngineMetalRuntimes = `
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: strata, namespace: default}
spec:
  binary: strata
  args: [serve, --profile, "{modelPath}",
    --host, "{bindHost}", --port, "{port}", --output, jsonl]
  memory: {residentBytes: 9Gi}
  startupProbe: {tcpSocket: {}, periodSeconds: 2, failureThreshold: 450}
  readinessProbe:
    exec: {command: [llmkube-metal-agent, probe, chat, --port, "{port}", --model, "{servedModel}"]}
    periodSeconds: 60
    timeoutSeconds: 180
    failureThreshold: 3
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: colibri, namespace: default}
spec:
  binary: coli
  args: [serve, --model, "{modelPath}",
    --host, "{bindHost}", --port, "{port}", --model-id, "{servedModel}"]
  env: {COLI_METAL: "1"}
  memory: {residentBytes: 12Gi}
  startupProbe: {httpGet: {path: /health}, periodSeconds: 5, failureThreshold: 360}
  readinessProbe: {httpGet: {path: /health}}
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: swiftlm, namespace: default}
spec:
  binary: SwiftLM
  args: [--model, "{modelPath}", --host, "{bindHost}", --port, "{port}",
    --no-vision, --stream-experts, --prefill-size, "4096"]
  env: {SWIFTLM_TOP_K: "8"}
  memory: {residentBytes: 7Gi}
  startupProbe: {httpGet: {path: /health}, periodSeconds: 2, failureThreshold: 300}
  readinessProbe:
    exec: {command: [llmkube-metal-agent, probe, chat, --port, "{port}", --model, "{servedModel}"]}
    periodSeconds: 60
    timeoutSeconds: 180
    failureThreshold: 3
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: magnitude, namespace: default}
spec:
  daemon: {port: 10100, apiPrefix: /inference/v1}
  lifecycle:
    postStart: {exec: {command: [magnitude, models, load, "{servedModel}"]}}
    preStop:   {exec: {command: [magnitude, models, stop, "{servedModel}"]}}
  memory: {residentBytes: 11Gi}
  startupProbe:
    exec: {command: [llmkube-metal-agent, probe, chat, --port, "{port}", --path-prefix, /inference/v1,
      --model, "{servedModel}"]}
    periodSeconds: 5
    failureThreshold: 180
  readinessProbe:
    exec: {command: [llmkube-metal-agent, probe, chat, --port, "{port}", --path-prefix, /inference/v1,
      --model, "{servedModel}"]}
    periodSeconds: 30
    timeoutSeconds: 60
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: laya-hailo10h, namespace: default}
spec:
  binary: laya-hailo10h
  args: [--model, "{modelPath}", --host, "{bindHost}", --port, "{port}"]
  routes:
    - {method: POST, path: /v1/systemone}
  memory: {residentBytes: 1536Mi}
  startupProbe: {httpGet: {path: /health}, periodSeconds: 2, failureThreshold: 60}
  readinessProbe: {httpGet: {path: /health}}
`

// realEngineMetalRuntime returns the MetalRuntime of realEngineMetalRuntimes
// named name.
func realEngineMetalRuntime(t *testing.T, name string) inferencev1alpha1.MetalRuntime {
	t.Helper()
	for _, doc := range splitYAMLDocuments(realEngineMetalRuntimes) {
		var mr inferencev1alpha1.MetalRuntime
		if err := yaml.UnmarshalStrict([]byte(doc), &mr); err != nil {
			t.Fatalf("parse MetalRuntime fixture: %v", err)
		}
		if mr.Name == name {
			return mr
		}
	}
	t.Fatalf("no MetalRuntime fixture named %q", name)
	return inferencev1alpha1.MetalRuntime{}
}

func splitYAMLDocuments(s string) []string {
	var docs []string
	start := 0
	for i := 0; i+4 <= len(s); i++ {
		if s[i:i+4] == "\n---" {
			docs = append(docs, s[start:i])
			start = i + 4
		}
	}
	return append(docs, s[start:])
}

// fakeProgramRules returns binary rules whose $PATH is one temporary
// directory holding an executable for each of programs, and that directory.
func fakeProgramRules(t *testing.T, programs ...string) (binaryRules, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, program := range programs {
		if err := os.WriteFile(filepath.Join(dir, program), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rules := newBinaryRules("linux", policy.Roots{})
	rules.lookPath = func(file string) (string, error) {
		path := filepath.Join(dir, file)
		if _, err := os.Stat(path); err != nil {
			return "", exec.ErrNotFound
		}
		return path, nil
	}
	rules.agentExecutable = func() (string, error) { return filepath.Join(dir, "agent-self"), nil }
	return rules, dir
}

// testMetalRuntime is a binary MetalRuntime named name running program with
// a 1 GiB charge.
func testMetalRuntime(name, program string, args ...string) *inferencev1alpha1.MetalRuntime {
	resident := resource.MustParse("1Gi")
	return &inferencev1alpha1.MetalRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: inferencev1alpha1.MetalRuntimeSpec{
			Binary: program,
			Args:   args,
			Memory: inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &resident},
		},
	}
}

// testDaemonMetalRuntime is a daemon MetalRuntime named name on port whose
// lifecycle runs the program "loader" with load|unload {servedModel}.
func testDaemonMetalRuntime(name string, port int, apiPrefix string) *inferencev1alpha1.MetalRuntime {
	const loader = "loader"
	resident := resource.MustParse("1Gi")
	return &inferencev1alpha1.MetalRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: inferencev1alpha1.MetalRuntimeSpec{
			Daemon: &inferencev1alpha1.MetalRuntimeDaemon{
				Port: int32(port), APIPrefix: apiPrefix, //nolint:gosec // G115: a test port
			},
			Lifecycle: &inferencev1alpha1.MetalRuntimeLifecycle{
				PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{Exec: &corev1.ExecAction{
					Command: []string{loader, "load", "{servedModel}"}}},
				PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{Exec: &corev1.ExecAction{
					Command: []string{loader, "unload", "{servedModel}"}}},
			},
			Memory: inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &resident},
		},
	}
}

// metalRuntimeISVC is the refusal fixture InferenceService whose runtime
// names the MetalRuntime runtime.
func metalRuntimeISVC(name, runtime string) *inferencev1alpha1.InferenceService {
	isvc := refusalISVC(name)
	isvc.Spec.Runtime = runtime
	return isvc
}

// healthServerPort serves handler on 127.0.0.1 and returns its port.
func healthServerPort(t *testing.T, handler http.HandlerFunc) int {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}
