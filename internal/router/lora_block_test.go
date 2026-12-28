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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRouterBlocksLoRAAdapterAdminPaths pins the router's refusal of the
// runtime LoRA adapter administration endpoints: they never reach a backend,
// however the client spells the path.
func TestRouterBlocksLoRAAdapterAdminPaths(t *testing.T) {
	for _, path := range []string{
		"/v1/load_lora_adapter",
		"/v1/unload_lora_adapter",
		"/v1/load_lora_adapter/",
	} {
		t.Run(path, func(t *testing.T) {
			h := newProxyHarness(t)
			req := httptest.NewRequest(http.MethodPost, path,
				strings.NewReader(`{"lora_name":"a","lora_path":"/adapters/a"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("POST %s = %d, want 403; body=%s", path, rec.Code, rec.Body.String())
			}
			if got := h.localBack.calls.Load(); got != 0 {
				t.Errorf("local backend received %d requests for blocked %s, want 0", got, path)
			}
			if got := h.cloudBack.calls.Load(); got != 0 {
				t.Errorf("cloud backend received %d requests for blocked %s, want 0", got, path)
			}
		})
	}
}

// TestRouterBlocksEncodedLoRAAdapterAdminPath covers a percent-encoded spelling
// that the runtime decodes to the blocked endpoint.
func TestRouterBlocksEncodedLoRAAdapterAdminPath(t *testing.T) {
	h := newProxyHarness(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/%6coad_lora_adapter",
		strings.NewReader(`{"lora_name":"a","lora_path":"/adapters/a"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("encoded load path = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if got := h.localBack.calls.Load(); got != 0 {
		t.Errorf("local backend received %d requests, want 0", got)
	}
}

// TestRouterStillForwardsUnblockedV1Paths pins that the guard is narrow: other
// unnamed /v1 paths still reach the local backend.
func TestRouterStillForwardsUnblockedV1Paths(t *testing.T) {
	h := newProxyHarness(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"local-qwen","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/responses = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if _, err := io.ReadAll(rec.Result().Body); err != nil {
		t.Fatalf("read response: %v", err)
	}
	if got := h.localBack.calls.Load(); got != 1 {
		t.Errorf("local backend received %d requests, want 1", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response body: %v", err)
	}
}

// TestRouterBlockedAdapterAdminAudits pins that a blocked admin request gets an
// audit line with outcome blocked_adapter_admin when audit logging is enabled.
func TestRouterBlockedAdapterAdminAudits(t *testing.T) {
	be := newFakeBackend(t)
	cfg := &Config{
		Backends:     []Backend{{Name: "local-qwen", Tier: "local", Address: be.URL()}},
		DefaultRoute: "local-qwen",
	}
	var buf bytes.Buffer
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/load_lora_adapter",
		strings.NewReader(`{"lora_name":"a","lora_path":"/adapters/a"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("blocked path status = %d, want 403", rec.Code)
	}
	out := buf.String()
	if !strings.Contains(out, "router.dispatch") || !strings.Contains(out, "blocked_adapter_admin") {
		t.Fatalf("blocked admin request was not audited: %q", out)
	}
}
