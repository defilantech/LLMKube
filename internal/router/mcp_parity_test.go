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
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestMCPParityDisabledRoutesAbsent is a base-parity check: a config without
// an mcp block exposes no /mcp or OAuth discovery routes, and /v1 behavior is
// unchanged.
func TestMCPParityDisabledRoutesAbsent(t *testing.T) {
	local := newMCPFakeUpstream(t, "reply")
	cloud := newMCPFakeUpstream(t, "reply")
	cfg := map[string]any{
		"backends": []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		},
		"defaultRoute": "local",
	}
	h, logs := mcpTestProxy(t, cfg)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/mcp"},
		{method: http.MethodPost, path: "/mcp"},
		{method: http.MethodDelete, path: "/mcp"},
		{method: http.MethodGet, path: "/.well-known/oauth-protected-resource"},
		{method: http.MethodGet, path: "/.well-known/oauth-protected-resource/mcp"},
	} {
		rec := mcpHTTPRequest(t, h, tc.method, tc.path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"qwen-local","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("direct /v1 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if local.count() != 1 {
		t.Errorf("local calls = %d, want 1", local.count())
	}
	for _, outcome := range mcpAuditOutcomes(logs) {
		if outcome == "authorization_denied" {
			t.Errorf("disabled MCP emitted authorization_denied audit: %v", mcpAuditOutcomes(logs))
		}
	}
}

// TestMCPParityDirectV1IgnoresAllowlists is a base-parity check: policy.auth
// allowlists carried in a compiled config are enforced only on /mcp, so a direct
// /v1 request with a team absent from the allowlist still routes unchanged.
func TestMCPParityDirectV1IgnoresAllowlists(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	as := newMCPFakeAS(t)
	local := newMCPFakeUpstream(t, "reply")
	cloud := newMCPFakeUpstream(t, "reply")
	resourceURL := "https://router.example.com/mcp"
	cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
		mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
		mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
	})
	cfg["mcp"] = map[string]any{
		"issuer":      as.issuer(),
		"resourceURL": resourceURL,
		"allowlists": []any{
			map[string]any{"team": "platform", "models": []string{"qwen-local"}},
		},
	}
	cfg["policy"] = map[string]any{
		"classification": map[string]any{"mode": "header-only"},
		"auditLog":       map[string]any{"sink": "stdout"},
	}
	h, _ := mcpTestProxy(t, cfg)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"qwen-local","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-LLMKube-Team", "research")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("direct /v1 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if local.count() != 1 {
		t.Errorf("local calls = %d, want 1", local.count())
	}
	got := local.captured()[0]
	if got.Header.Get("X-LLMKube-Team") != "research" {
		t.Errorf("upstream X-LLMKube-Team = %q, want research", got.Header.Get("X-LLMKube-Team"))
	}
	var payload map[string]any
	if err := json.Unmarshal(got.Body, &payload); err != nil {
		t.Errorf("upstream body is not JSON: %v", err)
	}
	if payload["model"] != "qwen-local" {
		t.Errorf("upstream model = %v, want qwen-local", payload["model"])
	}
}
