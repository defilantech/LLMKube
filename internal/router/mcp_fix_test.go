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
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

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
	if err != nil || n != 10 {
		t.Fatalf("Write = (%d, %v), want (10, nil)", n, err)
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
