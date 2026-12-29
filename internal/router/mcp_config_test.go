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
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

func TestMCPServerConfigDefaults(t *testing.T) {
	var nilServer *MCPServer
	if got := nilServer.TeamClaimOrDefault(); got != DefaultMCPTeamClaim {
		t.Errorf("nil TeamClaimOrDefault = %q, want %q", got, DefaultMCPTeamClaim)
	}
	if got := nilServer.HeaderKeyOrDefault(); got != DefaultMCPHeaderKey {
		t.Errorf("nil HeaderKeyOrDefault = %q, want %q", got, DefaultMCPHeaderKey)
	}
	empty := &MCPServer{}
	if got := empty.TeamClaimOrDefault(); got != DefaultMCPTeamClaim {
		t.Errorf("empty TeamClaimOrDefault = %q, want %q", got, DefaultMCPTeamClaim)
	}
	if got := empty.HeaderKeyOrDefault(); got != DefaultMCPHeaderKey {
		t.Errorf("empty HeaderKeyOrDefault = %q, want %q", got, DefaultMCPHeaderKey)
	}
	custom := &MCPServer{TeamClaim: "dept", HeaderKey: "x-org-team"}
	if got := custom.TeamClaimOrDefault(); got != "dept" {
		t.Errorf("custom TeamClaimOrDefault = %q, want dept", got)
	}
	if got := custom.HeaderKeyOrDefault(); got != "x-org-team" {
		t.Errorf("custom HeaderKeyOrDefault = %q, want x-org-team", got)
	}
}

func TestValidateMCPIssuer(t *testing.T) {
	valid := []string{
		"https://auth.example.com",
		"https://auth.example.com/realm",
		"http://localhost:8080",
		"http://127.0.0.1:8080",
		"http://[::1]:8080",
	}
	for _, issuer := range valid {
		if err := ValidateMCPIssuer(issuer); err != nil {
			t.Errorf("ValidateMCPIssuer(%q) = %v, want nil", issuer, err)
		}
	}
	invalid := []string{
		"",
		" https://auth.example.com",
		"https://auth.example.com ",
		"auth.example.com",
		"ftp://auth.example.com",
		"http://auth.example.com",
		"https://user:pass@auth.example.com",
		"https://auth.example.com?x=1",
		"https://auth.example.com#frag",
		"https:///no-host",
	}
	for _, issuer := range invalid {
		if err := ValidateMCPIssuer(issuer); err == nil {
			t.Errorf("ValidateMCPIssuer(%q) = nil, want error", issuer)
		}
	}
}

func TestValidateMCPResourceURL(t *testing.T) {
	valid := []string{
		"https://router.example.com/mcp",
		"http://router.example.com/mcp",
		"http://localhost:8080/mcp",
	}
	for _, resource := range valid {
		if err := ValidateMCPResourceURL(resource); err != nil {
			t.Errorf("ValidateMCPResourceURL(%q) = %v, want nil", resource, err)
		}
	}
	invalid := []string{
		"",
		" https://router.example.com/mcp",
		"/mcp",
		"ftp://router.example.com/mcp",
		"https:///mcp",
		"https://user@router.example.com/mcp",
		"https://router.example.com/mcp?a=b",
		"https://router.example.com/mcp#x",
		"https://router.example.com",
		"https://router.example.com/",
		"https://router.example.com/mcp/",
		"https://router.example.com/tenant/mcp",
		"https://router.example.com/%6dcp",
	}
	for _, resource := range invalid {
		if err := ValidateMCPResourceURL(resource); err == nil {
			t.Errorf("ValidateMCPResourceURL(%q) = nil, want error", resource)
		}
	}
}

func TestValidateMCPHeaderKey(t *testing.T) {
	valid := []string{"", "x-llmkube-team", "X-Custom-Team", "x-team-1"}
	for _, header := range valid {
		if err := ValidateMCPHeaderKey(header); err != nil {
			t.Errorf("ValidateMCPHeaderKey(%q) = %v, want nil", header, err)
		}
	}
	invalid := []string{
		"x llmkube team",
		"x-team:evil",
		"authorization",
		"Cookie",
		"x-api-key",
		strings.Repeat("x", maxFlowHeaderLen+1),
	}
	for _, header := range invalid {
		if err := ValidateMCPHeaderKey(header); err == nil {
			t.Errorf("ValidateMCPHeaderKey(%q) = nil, want error", header)
		}
	}
}

func TestConfigValidateMCP(t *testing.T) {
	base := func(mcpCfg any) *Config {
		raw, err := json.Marshal(map[string]any{
			"backends": []any{
				map[string]any{"name": "local", "tier": "local", "address": "http://local:8080"},
			},
			"defaultRoute": "local",
			"mcp":          mcpCfg,
		})
		if err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		var cfg Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("unmarshal config: %v", err)
		}
		return &cfg
	}

	if err := base(nil).Validate(); err != nil {
		t.Errorf("nil mcp Validate = %v, want nil", err)
	}
	valid := map[string]any{
		"issuer":      "https://auth.example.com",
		"resourceURL": "https://router.example.com/mcp",
		"teamClaim":   "dept",
		"headerKey":   "x-org-team",
		"allowlists": []any{
			map[string]any{"team": "platform", "models": []string{"qwen-local"}},
			map[string]any{"team": "readonly"},
		},
	}
	if err := base(valid).Validate(); err != nil {
		t.Errorf("valid mcp Validate = %v, want nil", err)
	}

	invalidCases := []struct {
		name  string
		field string
		value any
	}{
		{name: "bad issuer", field: "issuer", value: "http://auth.example.com"},
		{name: "missing resourceURL", field: "resourceURL", value: ""},
		{name: "bad resourceURL", field: "resourceURL", value: "/mcp"},
		{name: "resourceURL wrong path", field: "resourceURL", value: "https://router.example.com/tenant/mcp"},
		{name: "bad headerKey", field: "headerKey", value: "x team"},
		{name: "credential headerKey", field: "headerKey", value: "authorization"},
		{name: "whitespace teamClaim", field: "teamClaim", value: " team"},
		{
			name:  "duplicate allowlist team",
			field: "allowlists",
			value: []any{
				map[string]any{"team": "platform"},
				map[string]any{"team": "platform"},
			},
		},
		{
			name:  "empty allowlist team",
			field: "allowlists",
			value: []any{
				map[string]any{"team": " "},
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]any{
				"issuer":      "https://auth.example.com",
				"resourceURL": "https://router.example.com/mcp",
			}
			m[tc.field] = tc.value
			if err := base(m).Validate(); err == nil {
				t.Fatalf("Validate = nil, want error for %s", tc.name)
			}
		})
	}
}

func TestMCPAllowlistSemantics(t *testing.T) {
	if !allowlistAllows(nil, "research", "qwen-local") {
		t.Error("empty allowlists denied access")
	}
	allowlists := []TeamModelAllowlist{
		{Team: "platform", Models: []string{"qwen-local", "gpt-cloud"}},
		{Team: "readonly"},
	}
	cases := []struct {
		team  string
		model string
		want  bool
	}{
		{team: "platform", model: "qwen-local", want: true},
		{team: "platform", model: "gpt-cloud", want: true},
		{team: "platform", model: "other", want: false},
		{team: "readonly", model: "anything", want: true},
		{team: "research", model: "qwen-local", want: false},
		{team: "", model: "qwen-local", want: false},
	}
	for _, tc := range cases {
		if got := allowlistAllows(allowlists, tc.team, tc.model); got != tc.want {
			t.Errorf("allowlistAllows(%q, %q) = %v, want %v", tc.team, tc.model, got, tc.want)
		}
	}
}

func newMCPFixProxy(t *testing.T, cfg map[string]any, routerName string) (http.Handler, *bytes.Buffer) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var parsed Config
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	var logs bytes.Buffer
	p := NewProxy(&parsed, slog.New(slog.NewJSONHandler(&logs, nil)), WithRouterName(routerName))
	t.Cleanup(p.Close)
	mux := http.NewServeMux()
	p.Mount(mux)
	return mux, &logs
}

func TestMCPMetricClassificationBoundedForMCP(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")

	t.Run("denied path", func(t *testing.T) {
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		as.setIntrospectFunc(func(string) map[string]any {
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
		})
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
		routerName := "mcp-metric-denied"
		h, logs := newMCPFixProxy(t, cfg, routerName)
		headers := mcpBearer("token")
		headers["X-LLMKube-Classification"] = "unique-denied"
		_, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "hi"})
		if rpcErr == nil {
			t.Fatal("allowlist denial returned no JSON-RPC error")
		}
		audit := mcpFindAudit(logs, "authorization_denied")
		if audit == nil {
			t.Fatalf("no authorization_denied audit: %v", mcpAuditLines(logs))
		}
		if audit["classification"] != "unique-denied" {
			t.Errorf("audit classification = %v, want unique-denied", audit["classification"])
		}
		if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
			routerName, "", "local", "other", "authorization_denied")); got != 1 {
			t.Errorf("bounded metric count = %v, want 1", got)
		}
		if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
			routerName, "", "local", "unique-denied", "authorization_denied")); got != 0 {
			t.Errorf("raw classification metric count = %v, want 0", got)
		}
	})

	t.Run("successful synthetic request", func(t *testing.T) {
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		as.setIntrospectFunc(func(string) map[string]any {
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
		})
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		routerName := "mcp-metric-ok"
		h, logs := newMCPFixProxy(t, cfg, routerName)
		headers := mcpBearer("token")
		headers["X-LLMKube-Classification"] = "unique-ok"
		res, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "hi"})
		if rpcErr != nil || res.IsError {
			t.Fatalf("tool call failed: err=%+v res=%+v", rpcErr, res)
		}
		audit := mcpFindAudit(logs, "ok")
		if audit == nil {
			t.Fatalf("no ok audit: %v", mcpAuditLines(logs))
		}
		if audit["classification"] != "unique-ok" {
			t.Errorf("audit classification = %v, want unique-ok", audit["classification"])
		}
		if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
			routerName, "local-model", "local", "other", "ok")); got != 1 {
			t.Errorf("bounded metric count = %v, want 1", got)
		}
		if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
			routerName, "local-model", "local", "unique-ok", "ok")); got != 0 {
			t.Errorf("raw classification metric count = %v, want 0", got)
		}
	})
}

func TestMCPCaptureResponseBoundsWrites(t *testing.T) {
	w := newMCPCaptureResponse(8)
	n, err := w.Write([]byte("0123456789"))
	if n != 8 || !errors.Is(err, errMCPResponseTooLarge) {
		t.Fatalf("Write = (%d, %v), want (8, errMCPResponseTooLarge)", n, err)
	}
	if w.StatusCode() != http.StatusOK {
		t.Errorf("status = %d, want 200", w.StatusCode())
	}
	if w.body.Len() != 8 {
		t.Errorf("body length = %d, want 8", w.body.Len())
	}
	if !w.truncated {
		t.Error("truncated = false, want true")
	}
	n, err = w.Write([]byte("more"))
	if n != 0 || !errors.Is(err, errMCPResponseTooLarge) {
		t.Errorf("second Write = (%d, %v), want (0, errMCPResponseTooLarge)", n, err)
	}
	if w.body.Len() != 8 {
		t.Errorf("body length after second Write = %d, want 8", w.body.Len())
	}
	res, err := mcpResultFromCompletion(w)
	if err != nil || !res.IsError {
		t.Errorf("truncated result = %+v err=%v, want IsError", res, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("truncated content = %v, want one text item", res.Content)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok || tc.Text != "completion response exceeds 8 bytes" {
		t.Errorf("truncated content = %#v, want text exceeding 8 bytes", res.Content[0])
	}

	w2 := newMCPCaptureResponse(16)
	w2.WriteHeader(http.StatusBadGateway)
	n, err = w2.Write([]byte("short"))
	if err != nil || n != 5 {
		t.Fatalf("Write short = (%d, %v), want (5, nil)", n, err)
	}
	if w2.StatusCode() != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", w2.StatusCode())
	}
	if w2.truncated {
		t.Error("short response marked truncated")
	}
}

func TestMCPMetricClassificationUsesFinalClassification(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	resourceURL := "https://router.example.com/mcp"

	for _, mode := range []string{"detector", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			as := newMCPFakeAS(t)
			as.setIntrospectFunc(func(string) map[string]any {
				return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
			})
			local := newMCPFakeUpstream(t, "reply")
			cloud := newMCPFakeUpstream(t, "reply")
			cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
				mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
				mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
			})
			cfg["policy"] = map[string]any{
				"classification": map[string]any{"mode": mode},
				"auditLog":       map[string]any{"sink": "stdout"},
			}
			routerName := "mcp-metric-final-" + mode
			h, _ := newMCPFixProxy(t, cfg, routerName)
			headers := mcpBearer("token")
			headers["X-LLMKube-Classification"] = "client-unique"
			res, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "SSN 123-45-6789"})
			if rpcErr != nil || res.IsError {
				t.Fatalf("tool call failed: err=%+v res=%+v", rpcErr, res)
			}
			if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
				routerName, "local-model", "local", "pii", "ok")); got != 1 {
				t.Errorf("final classification metric count = %v, want 1", got)
			}
			for _, stale := range []string{"other", "client-unique"} {
				if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(
					routerName, "local-model", "local", stale, "ok")); got != 0 {
					t.Errorf("stale classification %q metric count = %v, want 0", stale, got)
				}
			}
		})
	}
}

func TestMCPFailClosedMetricClassificationBounded(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	resourceURL := "https://router.example.com/mcp"
	as := newMCPFakeAS(t)
	as.setIntrospectFunc(func(string) map[string]any {
		return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
	})
	local := newMCPFakeUpstream(t, "reply")
	local.server.Close()
	cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
		mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
	})
	cfg["rules"] = []any{
		map[string]any{
			"name":       "fail-closed-mcp",
			"match":      map[string]any{"models": []string{"qwen-local"}},
			"route":      map[string]any{"backends": []string{"local"}},
			"failClosed": true,
		},
	}
	cfg["policy"] = map[string]any{
		"auditLog": map[string]any{"sink": "stdout"},
	}
	routerName := "mcp-metric-failclosed"
	h, logs := newMCPFixProxy(t, cfg, routerName)
	headers := mcpBearer("token")
	headers["X-LLMKube-Classification"] = "unique-fail-closed"
	res, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "hi"})
	if rpcErr != nil || !res.IsError {
		t.Fatalf("fail-closed tool call = res %+v err %+v, want IsError result", res, rpcErr)
	}
	audit := mcpFindAudit(logs, "fail_closed_runtime")
	if audit == nil {
		t.Fatalf("no fail_closed_runtime audit in %v", mcpAuditLines(logs))
	}
	if audit["classification"] != "unique-fail-closed" {
		t.Errorf("audit classification = %v, want raw unique-fail-closed", audit["classification"])
	}
	if got := testutil.ToFloat64(prommetrics.RouterFailClosedTotal.WithLabelValues(
		routerName, "fail-closed-mcp", "other")); got != 1 {
		t.Errorf("bounded fail_closed metric count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(prommetrics.RouterFailClosedTotal.WithLabelValues(
		routerName, "fail-closed-mcp", "unique-fail-closed")); got != 0 {
		t.Errorf("raw fail_closed metric count = %v, want 0", got)
	}
}

func TestMCPCaptureOverflowStopsUpstreamAndAuditsError(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	as := newMCPFakeAS(t)
	resourceURL := "https://router.example.com/mcp"
	var written atomic.Int64
	upstreamDone := make(chan struct{})
	stopWrite := make(chan struct{})
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopWrite) }) }
	defer stop()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamDone)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("x"), 64*1024)
		for {
			select {
			case <-r.Context().Done():
				return
			case <-stopWrite:
				return
			default:
			}
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}))
	t.Cleanup(upstream.Close)
	as.setIntrospectFunc(func(string) map[string]any {
		return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
	})
	cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
		mcpBackendJSON("local", "qwen-local", "local", upstream.URL),
	})
	cfg["policy"] = map[string]any{
		"auditLog": map[string]any{"sink": "stdout"},
		"budgets": []any{
			map[string]any{
				"name":      "cap",
				"scope":     "router",
				"window":    int64(time.Hour),
				"maxTokens": int64(100000),
			},
		},
	}
	routerName := "mcp-overflow"
	h, logs := newMCPFixProxy(t, cfg, routerName)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "local",
			"arguments": map[string]any{"prompt": "big"},
		},
	})
	if err != nil {
		t.Fatalf("marshal rpc request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		h.ServeHTTP(rec, req)
	}()
	select {
	case <-callDone:
	case <-time.After(10 * time.Second):
		stop()
		cancel()
		<-callDone
		t.Fatal("MCP tool call did not stop at response cap")
	}
	env := mcpDecodeRPC(t, rec)
	if env.Error != nil {
		t.Fatalf("overflow returned JSON-RPC error: %+v", env.Error)
	}
	var result mcpToolResult
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	if !result.IsError || !strings.Contains(mcpResultText(result), "exceeds") {
		t.Errorf("overflow result = %+v / %q, want IsError mentions exceeds", result, mcpResultText(result))
	}
	if audit := mcpFindAudit(logs, "upstream_error"); audit == nil {
		t.Errorf("audit outcomes %v missing upstream_error", mcpAuditOutcomes(logs))
	}
	if audit := mcpFindAudit(logs, "ok"); audit != nil {
		t.Errorf("overflow audited ok: %v", audit)
	}
	if got := testutil.ToFloat64(prommetrics.RouterBudgetUnchargedTotal.WithLabelValues(routerName, "no_usage")); got != 1 {
		t.Errorf("uncharged overflow count = %v, want 1", got)
	}
	select {
	case <-upstreamDone:
	case <-time.After(2 * time.Second):
		stop()
		cancel()
		t.Fatal("upstream handler still writing after response cap")
	}
	if got := written.Load(); got > 2*int64(maxRequestBodyBytes) {
		t.Errorf("upstream wrote %d bytes, want bounded near cap %d", got, maxRequestBodyBytes)
	}
}
