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

package router

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

func assertBlockedResponse(t *testing.T, rec *httptest.ResponseRecorder, wantMessage string) {
	t.Helper()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if len(body) != 1 {
		t.Fatalf("error body has %d fields, want only error: %v", len(body), body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok || len(errObj) != 2 {
		t.Fatalf("error object = %#v, want only code and message", body["error"])
	}
	code, ok := errObj["code"].(float64)
	if !ok || code != http.StatusForbidden {
		t.Errorf("error.code = %#v, want 403", errObj["code"])
	}
	msg, ok := errObj["message"].(string)
	if !ok || msg != wantMessage {
		t.Errorf("error.message = %#v, want %q", errObj["message"], wantMessage)
	}
}

func assertBlockedControlResponse(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assertBlockedResponse(t, rec, blockedControlPathMessage)
}

func TestControlPathsRejectedAtModelRouter(t *testing.T) {
	paths := []string{
		"/sleep",
		"/wake_up",
		"/is_sleeping",
		"/collective_rpc",
		"/release_kv_cache_memory",
		"/release_memory_occupation",
		"/resume_memory_occupation",
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodOptions} {
			t.Run(method+" "+path, func(t *testing.T) {
				h := newProxyHarness(t)
				req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
				rec := httptest.NewRecorder()
				h.proxy.Guard(h.handler).ServeHTTP(rec, req)

				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s %s = %d, want 403; body=%s", method, path, rec.Code, rec.Body.String())
				}
				assertBlockedControlResponse(t, rec)
				if got := h.localBack.calls.Load(); got != 0 {
					t.Errorf("local backend received %d requests, want 0", got)
				}
				if got := h.cloudBack.calls.Load(); got != 0 {
					t.Errorf("cloud backend received %d requests, want 0", got)
				}
			})
		}
	}
}

func TestControlPathEncodedAndTraversalSpellingsRejected(t *testing.T) {
	for _, path := range []string{
		"/sleep?level=1",
		"/wake_up/",
		"/./sleep",
		"//sleep",
		"/sl%65ep",
		"/wake%5fup",
		"/v1/%2e%2e/sleep",
		"/v1/%2e%2e%2fsleep",
		"/v1/..%2fsleep",
	} {
		t.Run(path, func(t *testing.T) {
			h := newProxyHarness(t)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			h.proxy.Guard(h.handler).ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("POST %s = %d, want 403; body=%s", path, rec.Code, rec.Body.String())
			}
			assertBlockedControlResponse(t, rec)
			if got := h.localBack.calls.Load(); got != 0 {
				t.Errorf("local backend received %d requests, want 0", got)
			}
			if got := h.cloudBack.calls.Load(); got != 0 {
				t.Errorf("cloud backend received %d requests, want 0", got)
			}
		})
	}
}

func TestV1TraversalEscapesRejected(t *testing.T) {
	paths := []string{
		"/v1/%2e%2e/load_lora_adapter",
		"/v1/%2e%2e/unload_lora_adapter",
		"/v1/%2e%2e/pause",
		"/v1/%2e%2e/flush_cache",
		"/v1/%2e%2e/reset_prefix_cache",
		"/v1/%2e%2e/start_profile",
		"/v1/%2e%2e/update_weights_from_disk",
		"/v1/%2e%2e/slots",
		"/v1/%2e%2e/props",
		"/v1/../load_lora_adapter",
		"/v1/../flush_cache",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			h := newProxyHarness(t)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)

			assertBlockedResponse(t, rec, blockedPathTraversalMessage)
			if got := h.localBack.calls.Load(); got != 0 {
				t.Errorf("local backend received %d requests, want 0", got)
			}
			if got := h.cloudBack.calls.Load(); got != 0 {
				t.Errorf("cloud backend received %d requests, want 0", got)
			}
		})
	}
}

func TestHandleOtherV1TraversalRejectedWithoutGuard(t *testing.T) {
	for _, path := range []string{
		"/v1/%2e%2e/sleep",
		"/v1/%2e%2e/load_lora_adapter",
		"/v1/%2e%2e/flush_cache",
	} {
		t.Run(path, func(t *testing.T) {
			be := newFakeBackend(t)
			cfg := &Config{
				Backends:     []Backend{{Name: "local-qwen", Tier: "local", Address: be.URL()}},
				DefaultRoute: "local-qwen",
			}
			proxy := NewProxy(cfg, slog.Default())
			mux := http.NewServeMux()
			proxy.Mount(mux)

			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			assertBlockedResponse(t, rec, blockedPathTraversalMessage)
			if got := be.calls.Load(); got != 0 {
				t.Errorf("backend received %d requests, want 0", got)
			}
		})
	}
}

func TestHandleOtherV1TraversalAuditWithoutGuard(t *testing.T) {
	be := newFakeBackend(t)
	cfg := &Config{
		Backends:     []Backend{{Name: "local-qwen", Tier: "local", Address: be.URL()}},
		DefaultRoute: "local-qwen",
		Policy: Policy{
			AuditLog: AuditLogPolicy{CallerHeader: "X-LLMKube-Client"},
		},
	}
	var buf bytes.Buffer
	const routerName = "control-path-traversal-raw-mux-test"
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(&buf, nil)), WithRouterName(routerName))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	before := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
		routerName, "", "", "", "blocked_path_traversal"))
	req := httptest.NewRequest(http.MethodPost, "/v1/%2e%2e/flush_cache", strings.NewReader(`{}`))
	req.Header.Set("X-LLMKube-Client", "opencode")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assertBlockedResponse(t, rec, blockedPathTraversalMessage)
	after := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
		routerName, "", "", "", "blocked_path_traversal"))
	if got := after - before; got != 1 {
		t.Errorf("blocked_path_traversal counter delta = %v, want 1", got)
	}
	out := buf.String()
	if !strings.Contains(out, "router.dispatch") || !strings.Contains(out, "blocked_path_traversal") || !strings.Contains(out, "caller=opencode") {
		t.Fatalf("raw-mux traversal request audit missing outcome or attribution: %q", out)
	}
	if got := be.calls.Load(); got != 0 {
		t.Errorf("backend received %d requests, want 0", got)
	}
}

func TestTraversalAuditAndMetric(t *testing.T) {
	be := newFakeBackend(t)
	cfg := &Config{
		Backends:     []Backend{{Name: "local-qwen", Tier: "local", Address: be.URL()}},
		DefaultRoute: "local-qwen",
		Policy: Policy{
			AuditLog: AuditLogPolicy{CallerHeader: "X-LLMKube-Client"},
		},
	}
	var buf bytes.Buffer
	const routerName = "control-path-traversal-test"
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(&buf, nil)), WithRouterName(routerName))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	for _, path := range []string{
		"/v1/%2e%2e/load_lora_adapter",
		"/v1/../load_lora_adapter",
		"/v1/%2e%2e/flush_cache",
		"/v1/../flush_cache",
	} {
		buf.Reset()
		before := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
			routerName, "", "", "", "blocked_path_traversal"))
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("X-LLMKube-Client", "opencode")
		rec := httptest.NewRecorder()
		proxy.Handler(mux).ServeHTTP(rec, req)

		assertBlockedResponse(t, rec, blockedPathTraversalMessage)
		after := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
			routerName, "", "", "", "blocked_path_traversal"))
		if got := after - before; got != 1 {
			t.Errorf("%s: blocked_path_traversal counter delta = %v, want 1", path, got)
		}
		out := buf.String()
		if !strings.Contains(out, "router.dispatch") || !strings.Contains(out, "blocked_path_traversal") || !strings.Contains(out, "caller=opencode") {
			t.Fatalf("%s: traversal request audit missing outcome or attribution: %q", path, out)
		}
	}
	if got := be.calls.Load(); got != 0 {
		t.Errorf("backend received %d requests, want 0", got)
	}
}

func TestGuardAttributesBlockedRequest(t *testing.T) {
	be := newFakeBackend(t)
	cfg := &Config{
		Backends:     []Backend{{Name: "local-qwen", Tier: "local", Address: be.URL()}},
		DefaultRoute: "local-qwen",
		Policy: Policy{
			AuditLog: AuditLogPolicy{CallerHeader: "X-LLMKube-Client"},
		},
	}
	var buf bytes.Buffer
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/sleep", strings.NewReader(`{}`))
	req.Header.Set("X-LLMKube-Client", "opencode")
	rec := httptest.NewRecorder()
	proxy.Handler(mux).ServeHTTP(rec, req)

	assertBlockedControlResponse(t, rec)
	out := buf.String()
	if !strings.Contains(out, "outcome=blocked_control_path") || !strings.Contains(out, "caller=opencode") {
		t.Fatalf("blocked request audit missing attribution: %q", out)
	}
	if got := be.calls.Load(); got != 0 {
		t.Errorf("backend received %d requests, want 0", got)
	}
}

func TestControlPathAuditOutcome(t *testing.T) {
	be := newFakeBackend(t)
	cfg := &Config{
		Backends:     []Backend{{Name: "local-qwen", Tier: "local", Address: be.URL()}},
		DefaultRoute: "local-qwen",
	}
	var buf bytes.Buffer
	const routerName = "control-path-test"
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(&buf, nil)), WithRouterName(routerName))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	before := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
		routerName, "", "", "", "blocked_control_path"))
	req := httptest.NewRequest(http.MethodPost, "/sleep?level=1", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	proxy.Guard(mux).ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST /sleep = %d, want 403", rec.Code)
	}
	assertBlockedControlResponse(t, rec)
	after := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
		routerName, "", "", "", "blocked_control_path"))
	if got := after - before; got != 1 {
		t.Errorf("blocked_control_path counter delta = %v, want 1", got)
	}
	out := buf.String()
	if !strings.Contains(out, "router.dispatch") || !strings.Contains(out, "blocked_control_path") {
		t.Fatalf("blocked control request was not audited: %q", out)
	}
	if got := be.calls.Load(); got != 0 {
		t.Errorf("backend received %d requests, want 0", got)
	}
}

func TestGuardKeepsExistingBehavior(t *testing.T) {
	t.Run("health", func(t *testing.T) {
		h := newProxyHarness(t)
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		h.proxy.Guard(h.handler).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /health = %d, want 200", rec.Code)
		}
	})

	t.Run("unblocked v1 path", func(t *testing.T) {
		h := newProxyHarness(t)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses",
			strings.NewReader(`{"model":"local-qwen","input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.proxy.Guard(h.handler).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/responses = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if got := h.localBack.calls.Load(); got != 1 {
			t.Errorf("local backend received %d requests, want 1", got)
		}
	})

	t.Run("adapter admin path unchanged", func(t *testing.T) {
		h := newProxyHarness(t)
		req := httptest.NewRequest(http.MethodPost, "/v1/load_lora_adapter",
			strings.NewReader(`{"lora_name":"a","lora_path":"/adapters/a"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.proxy.Guard(h.handler).ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST /v1/load_lora_adapter = %d, want 403", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "LoRA adapter administration paths") {
			t.Errorf("adapter admin body changed: %s", rec.Body.String())
		}
		if got := h.localBack.calls.Load(); got != 0 {
			t.Errorf("local backend received %d requests, want 0", got)
		}
	})
}
