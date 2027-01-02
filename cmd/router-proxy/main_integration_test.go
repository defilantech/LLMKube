/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRouterProxyBinarySmoke compiles the router-proxy binary, starts it
// with a real config file and fake upstream backend, sends an HTTP
// request, and SIGTERM's the process. This is the per-PR check that the
// binary actually works end-to-end as a subprocess (something the
// in-process router unit tests can't verify).
//
// Cluster-level e2e arrives with #428, where the controller deploys the
// proxy from a ModelRouter CRD. This integration test is the
// pre-cluster gate.
func TestRouterProxyBinarySmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration smoke in -short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("signal handling is POSIX-specific")
	}

	dir := t.TempDir()
	binPath := filepath.Join(dir, "router-proxy")

	// Build the binary from source. Uses the same module the test runs
	// under, so any compile error in router-proxy fails this test.
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("locate repo root: %v", err)
	}
	build := exec.Command("go", "build", "-o", binPath, "./cmd/router-proxy")
	build.Dir = repoRoot
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	// Stand up a fake upstream backend that the proxy will dispatch to.
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"smoke ok"}}]}`)
	}))
	defer upstream.Close()

	// Write a minimal router config pointing at the fake upstream.
	configPath := filepath.Join(dir, "config.json")
	config := map[string]any{
		"backends": []map[string]any{
			{"name": "local", "tier": "local", "address": upstream.URL},
		},
		"defaultRoute": "local",
		"policy": map[string]any{
			"classification": map[string]any{"mode": "header-only"},
			"auditLog":       map[string]any{"sink": "stdout"},
		},
	}
	cfgBytes, _ := json.MarshalIndent(config, "", "  ")
	if err := os.WriteFile(configPath, cfgBytes, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	port := pickFreePort(t)
	listen := fmt.Sprintf("127.0.0.1:%d", port)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath,
		"--config", configPath,
		"--listen", listen,
		"--log-format", "text",
	)
	// Capture stdout/stderr in case the test fails so we get logs.
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start router-proxy: %v", err)
	}
	t.Cleanup(func() {
		// Force-kill in case the test fails before SIGTERM.
		_ = cmd.Process.Kill()
		out, _ := io.ReadAll(stdout)
		errOut, _ := io.ReadAll(stderr)
		if len(out)+len(errOut) > 0 {
			t.Logf("router-proxy stdout:\n%s", out)
			t.Logf("router-proxy stderr:\n%s", errOut)
		}
	})

	if err := waitForReady("http://" + listen + "/health"); err != nil {
		t.Fatalf("router-proxy never became ready: %v", err)
	}

	// Exercise a real chat completion through the binary.
	resp, err := http.Post(
		"http://"+listen+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"any"}`),
	)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "smoke ok") {
		t.Errorf("response missing upstream payload: %s", body)
	}
	if upstreamHits != 1 {
		t.Errorf("upstream hits = %d, want 1", upstreamHits)
	}

	// The data-plane handler rejects runtime control endpoints before routing.
	controlResp, err := http.Post(
		"http://"+listen+"/sleep",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST /sleep: %v", err)
	}
	defer func() { _ = controlResp.Body.Close() }()
	if controlResp.StatusCode != http.StatusForbidden {
		t.Errorf("POST /sleep status = %d, want 403", controlResp.StatusCode)
	}
	if upstreamHits != 1 {
		t.Errorf("upstream hits after blocked /sleep = %d, want 1", upstreamHits)
	}

	// Encoded traversal of a non-control endpoint must also be rejected before
	// reaching a backend.
	traversalResp, err := http.Post(
		"http://"+listen+"/v1/%2e%2e/flush_cache",
		"application/json",
		strings.NewReader(`{}`),
	)
	if err != nil {
		t.Fatalf("POST /v1/%%2e%%2e/flush_cache: %v", err)
	}
	defer func() { _ = traversalResp.Body.Close() }()
	if traversalResp.StatusCode != http.StatusForbidden {
		t.Errorf("POST /v1/%%2e%%2e/flush_cache status = %d, want 403", traversalResp.StatusCode)
	}
	if upstreamHits != 1 {
		t.Errorf("upstream hits after blocked traversal = %d, want 1", upstreamHits)
	}

	// Verify /v1/models also works.
	modelsResp, err := http.Get("http://" + listen + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer func() { _ = modelsResp.Body.Close() }()
	if modelsResp.StatusCode != http.StatusOK {
		t.Errorf("models status = %d, want 200", modelsResp.StatusCode)
	}

	// SIGTERM and confirm clean exit within the shutdown budget.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && !exitErr.Success() && exitErr.ExitCode() != 0 {
				t.Errorf("router-proxy exited non-zero after SIGTERM: %v", err)
			}
		}
	case <-time.After(15 * time.Second):
		t.Error("router-proxy did not shut down within 15s of SIGTERM")
	}
}

// TestRouterProxyBinaryLabelsMetricsWithRouterName runs the real binary because
// the bug it pins lived in main's wiring: in-process tests set the name on the
// Proxy directly, so they passed while no running proxy had it (#2455).
func TestRouterProxyBinaryLabelsMetricsWithRouterName(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}

	dir := t.TempDir()
	binPath := filepath.Join(dir, "router-proxy")
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("locate repo root: %v", err)
	}
	build := exec.Command("go", "build", "-o", binPath, "./cmd/router-proxy")
	build.Dir = repoRoot
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer upstream.Close()

	configPath := filepath.Join(dir, "config.json")
	cfgBytes, _ := json.Marshal(map[string]any{
		"backends":     []map[string]any{{"name": "local", "tier": "local", "address": upstream.URL}},
		"defaultRoute": "local",
	})
	if err := os.WriteFile(configPath, cfgBytes, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	routerLabel := regexp.MustCompile(`(?m)^llmkube_router_\w+\{[^}]*\brouter="([^"]*)"`)
	for _, tc := range []struct{ name, env, want string }{
		{name: "the name the controller injects", env: "my-router", want: "my-router"},
		{name: "no name set", env: "", want: "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listen := fmt.Sprintf("127.0.0.1:%d", pickFreePort(t))
			metricsAddr := fmt.Sprintf("127.0.0.1:%d", pickFreePort(t))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binPath,
				"--config", configPath, "--listen", listen,
				"--metrics-bind-address", metricsAddr, "--log-format", "text")
			cmd.Env = append(os.Environ(), "ROUTER_NAME="+tc.env)
			if err := cmd.Start(); err != nil {
				t.Fatalf("start router-proxy: %v", err)
			}
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			})
			if err := waitForReady("http://" + listen + "/health"); err != nil {
				t.Fatalf("router-proxy never became ready: %v", err)
			}

			resp, err := http.Post("http://"+listen+"/v1/chat/completions",
				"application/json", strings.NewReader(`{"model":"any"}`))
			if err != nil {
				t.Fatalf("POST /v1/chat/completions: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			// The counter is written as the handler returns, just after the client's EOF.
			var scrape string
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(scrape, "llmkube_router_requests_total{") {
				if time.Now().After(deadline) {
					t.Fatalf("no llmkube_router_requests_total series after a request:\n%s", scrape)
				}
				time.Sleep(50 * time.Millisecond)
				metricsResp, err := http.Get("http://" + metricsAddr + "/metrics")
				if err != nil {
					continue
				}
				body, _ := io.ReadAll(metricsResp.Body)
				_ = metricsResp.Body.Close()
				scrape = string(body)
			}

			for _, m := range routerLabel.FindAllStringSubmatch(scrape, -1) {
				if m[1] != tc.want {
					t.Errorf("series with router=%q, want %q: %s", m[1], tc.want, m[0])
				}
			}
		})
	}
}

// TestRouterProxyBinaryReadyzRequiresListener runs the real binary with the
// flag the controller renders for spec.proxy.readinessRequiredListeners, so it
// covers main's wiring of the flag into the proxy. On Linux /readyz follows a
// real LISTEN socket in /proc/net/tcp; elsewhere there is no /proc, so /readyz
// must fail open and log why.
func TestRouterProxyBinaryReadyzRequiresListener(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}

	dir := t.TempDir()
	binPath := filepath.Join(dir, "router-proxy")
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("locate repo root: %v", err)
	}
	build := exec.Command("go", "build", "-o", binPath, "./cmd/router-proxy")
	build.Dir = repoRoot
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	configPath := filepath.Join(dir, "config.json")
	cfgBytes, _ := json.Marshal(map[string]any{
		"backends":     []map[string]any{{"name": "local", "tier": "local", "address": "http://127.0.0.1:1"}},
		"defaultRoute": "local",
	})
	if err := os.WriteFile(configPath, cfgBytes, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	required, startListening := reserveTCPPort(t)
	listen := fmt.Sprintf("127.0.0.1:%d", pickFreePort(t))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath,
		"--config", configPath, "--listen", listen, "--metrics-bind-address", "0",
		"--log-format", "text", "--readiness-required-listener", fmt.Sprint(required))
	var logs strings.Builder
	cmd.Stdout = &logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start router-proxy: %v", err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stop)
	if err := waitForReady("http://" + listen + "/health"); err != nil {
		t.Fatalf("router-proxy never became live: %v", err)
	}

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get("http://" + listen + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if runtime.GOOS != "linux" {
		if code, body := get("/readyz"); code != http.StatusOK {
			t.Errorf("/readyz without /proc = %d %s, want 200 (fail open)", code, body)
		}
		stop()
		for _, want := range []string{"cannot read TCP socket table", "required listeners not enforced; reporting ready"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs do not contain %q:\n%s", want, logs.String())
			}
		}
		return
	}

	code, body := get("/readyz")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, fmt.Sprint(required)) {
		t.Errorf("/readyz with no listener on %d = %d %s, want 503 naming the port", required, code, body)
	}
	if code, _ := get("/health"); code != http.StatusOK {
		t.Errorf("/health = %d while not ready, want 200", code)
	}
	startListening()
	// /readyz caches its result for about a second.
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body := get("/readyz")
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/readyz with a listener on %d = %d %s, want 200", required, code, body)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// reserveTCPPort binds a TCP socket on 127.0.0.1 without listening on it, so
// no other process can take the port while it has no LISTEN entry, and returns
// the port and a func that starts listening on that same socket.
func reserveTCPPort(t *testing.T) (int, func()) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	return sa.(*syscall.SockaddrInet4).Port, func() {
		if err := syscall.Listen(fd, 1); err != nil {
			t.Fatalf("listen on the reserved port: %v", err)
		}
	}
}

// waitForReady polls the given URL until it returns 2xx or 10 seconds pass.
func waitForReady(url string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:gosec // URL is constructed locally in test
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < 300 {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s", url)
}

// pickFreePort returns an OS-assigned free TCP port. There is an
// inherent race between picking and using the port, but for a
// single-test subprocess it's reliable enough.
func pickFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// findRepoRoot walks up from this test file's location until it finds a
// go.mod, returning the directory containing it. Lets the test invoke
// `go build ./cmd/router-proxy` regardless of where `go test` is run.
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found in any parent of %s", dir)
		}
		dir = parent
	}
}
