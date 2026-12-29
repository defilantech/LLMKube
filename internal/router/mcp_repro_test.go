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
	"sync"
	"testing"
	"time"
)

type mcpFakeAS struct {
	server *httptest.Server

	mu                sync.Mutex
	metadataStatus    int
	metadataIssuer    string
	introspectStatus  int
	introspectFn      func(token string) map[string]any
	introspectCalls   int
	lastClientID      string
	lastClientSecret  string
	lastToken         string
	lastTokenTypeHint string
	lastContentType   string
}

func newMCPFakeAS(t *testing.T) *mcpFakeAS {
	t.Helper()
	a := &mcpFakeAS{}
	a.server = httptest.NewServer(http.HandlerFunc(a.handle))
	t.Cleanup(a.server.Close)
	return a
}

func (a *mcpFakeAS) issuer() string { return a.server.URL }

func (a *mcpFakeAS) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/oauth-authorization-server":
		a.mu.Lock()
		status := a.metadataStatus
		issuer := a.metadataIssuer
		a.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			http.Error(w, "metadata failure", status)
			return
		}
		if issuer == "" {
			issuer = a.server.URL
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 issuer,
			"authorization_endpoint": a.server.URL + "/authorize",
			"token_endpoint":         a.server.URL + "/token",
			"jwks_uri":               a.server.URL + "/jwks",
			"introspection_endpoint": a.server.URL + "/introspect",
			"response_types_supported": []string{
				"code",
			},
		})
	case "/introspect":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		_ = r.ParseForm()
		user, pass, _ := r.BasicAuth()
		a.mu.Lock()
		a.introspectCalls++
		a.lastClientID = user
		a.lastClientSecret = pass
		a.lastToken = r.Form.Get("token")
		a.lastTokenTypeHint = r.Form.Get("token_type_hint")
		a.lastContentType = r.Header.Get("Content-Type")
		status := a.introspectStatus
		fn := a.introspectFn
		a.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			http.Error(w, "introspection failure", status)
			return
		}
		resp := map[string]any{"active": false}
		if fn != nil {
			if out := fn(r.Form.Get("token")); out != nil {
				resp = out
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	default:
		http.NotFound(w, r)
	}
}

func (a *mcpFakeAS) setIntrospectFunc(fn func(token string) map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.introspectFn = fn
}

func (a *mcpFakeAS) setIntrospectStatus(code int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.introspectStatus = code
}

func (a *mcpFakeAS) setMetadataStatus(code int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.metadataStatus = code
}

func (a *mcpFakeAS) setMetadataIssuer(issuer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.metadataIssuer = issuer
}

func (a *mcpFakeAS) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.introspectCalls
}

func (a *mcpFakeAS) lastIntrospection() (clientID, clientSecret, token, hint, contentType string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastClientID, a.lastClientSecret, a.lastToken, a.lastTokenTypeHint, a.lastContentType
}

func mcpValidTokenResponse(issuer, resource, teamClaim, team string) map[string]any {
	return map[string]any{
		"active":  true,
		"iss":     issuer,
		"aud":     []string{resource},
		"exp":     time.Now().Add(time.Hour).Unix(),
		teamClaim: team,
		"scope":   "mcp",
	}
}

type mcpCapturedRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

type mcpFakeUpstream struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []mcpCapturedRequest
	status   int
	content  string
}

func newMCPFakeUpstream(t *testing.T, content string) *mcpFakeUpstream {
	t.Helper()
	u := &mcpFakeUpstream{content: content}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.requests = append(u.requests, mcpCapturedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Header: r.Header.Clone(),
			Body:   body,
		})
		status := u.status
		content := u.content
		u.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(`{"error":{"message":"upstream failure"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "chatcmpl-test",
			"object": "chat.completion",
			"model":  "m",
			"choices": []any{
				map[string]any{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": content,
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     1,
				"completion_tokens": 2,
				"total_tokens":      3,
			},
		})
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *mcpFakeUpstream) setResponse(status int, content string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status = status
	u.content = content
}

func (u *mcpFakeUpstream) captured() []mcpCapturedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]mcpCapturedRequest, len(u.requests))
	copy(out, u.requests)
	return out
}

func (u *mcpFakeUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

func mcpBackendJSON(name, displayName, tier, address string) map[string]any {
	return map[string]any{
		"name":        name,
		"displayName": displayName,
		"tier":        tier,
		"address":     address,
	}
}

func mcpRouterConfig(issuer, resourceURL string, backends []any) map[string]any {
	return map[string]any{
		"backends": backends,
		"rules": []any{
			map[string]any{
				"name":  "local-model",
				"match": map[string]any{"models": []string{"qwen-local"}},
				"route": map[string]any{"backends": []string{"local"}},
			},
			map[string]any{
				"name":  "cloud-model",
				"match": map[string]any{"models": []string{"gpt-cloud"}},
				"route": map[string]any{"backends": []string{"cloud"}},
			},
		},
		"defaultRoute": "local",
		"mcp": map[string]any{
			"issuer":      issuer,
			"resourceURL": resourceURL,
		},
	}
}

func mcpTestProxy(t *testing.T, cfg map[string]any) (http.Handler, *bytes.Buffer) {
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
	p := NewProxy(&parsed, slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(p.Close)
	mux := http.NewServeMux()
	p.Mount(mux)
	return mux, &logs
}

func mcpHTTPRequest(t *testing.T, h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mcpRPCRequest(t *testing.T, h http.Handler, headers map[string]string, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		body["params"] = params
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal rpc request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mcpBearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

type mcpRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func mcpDecodeRPC(t *testing.T, rec *httptest.ResponseRecorder) mcpRPCEnvelope {
	t.Helper()
	var env mcpRPCEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode rpc response (status %d body %q): %v", rec.Code, rec.Body.String(), err)
	}
	return env
}

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func mcpListTools(t *testing.T, h http.Handler, headers map[string]string) map[string]mcpToolDef {
	t.Helper()
	rec := mcpRPCRequest(t, h, headers, "tools/list", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := mcpDecodeRPC(t, rec)
	if env.Error != nil {
		t.Fatalf("tools/list error: %+v", env.Error)
	}
	var result struct {
		Tools []mcpToolDef `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("decode tools/list result: %v", err)
	}
	out := make(map[string]mcpToolDef, len(result.Tools))
	for _, tool := range result.Tools {
		out[tool.Name] = tool
	}
	return out
}

type mcpToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func mcpCallTool(t *testing.T, h http.Handler, headers map[string]string, name string, args any) (mcpToolResult, *mcpRPCEnvelope, *httptest.ResponseRecorder) {
	t.Helper()
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	rec := mcpRPCRequest(t, h, headers, "tools/call", params)
	env := mcpDecodeRPC(t, rec)
	if env.Error != nil {
		return mcpToolResult{}, &env, rec
	}
	var result mcpToolResult
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("decode tools/call result: %v", err)
	}
	return result, nil, rec
}

func mcpResultText(res mcpToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func mcpAuditOutcomes(logs *bytes.Buffer) []string {
	var outcomes []string
	for _, line := range strings.Split(logs.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		if obj["msg"] != "router.dispatch" {
			continue
		}
		if outcome, ok := obj["outcome"].(string); ok {
			outcomes = append(outcomes, outcome)
		}
	}
	return outcomes
}

// TestMCPReproProtectedResourceMetadataAndAuthGate is the #2730 reproduction:
// with spec.mcpServer enabled, the router serves the RFC 9728 metadata at both
// paths and gates /mcp behind a bearer token.
func TestMCPReproProtectedResourceMetadataAndAuthGate(t *testing.T) {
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
	h, _ := mcpTestProxy(t, cfg)

	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
	} {
		rec := mcpHTTPRequest(t, h, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200: %s", path, rec.Code, rec.Body.String())
		}
		var meta map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
			t.Fatalf("decode PRM %s: %v", path, err)
		}
		if meta["resource"] != resourceURL {
			t.Errorf("PRM %s resource = %v, want %q", path, meta["resource"], resourceURL)
		}
		servers, _ := meta["authorization_servers"].([]any)
		if len(servers) != 1 || servers[0] != as.issuer() {
			t.Errorf("PRM %s authorization_servers = %v, want [%q]", path, servers, as.issuer())
		}
		methods, _ := meta["bearer_methods_supported"].([]any)
		if len(methods) != 1 || methods[0] != "header" {
			t.Errorf("PRM %s bearer_methods_supported = %v, want [header]", path, methods)
		}
	}

	rec := mcpRPCRequest(t, h, nil, "tools/list", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /mcp status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	challenge := rec.Header().Get("WWW-Authenticate")
	wantMetadata := "resource_metadata=\"https://router.example.com/.well-known/oauth-protected-resource/mcp\""
	if !strings.Contains(challenge, "Bearer") || !strings.Contains(challenge, wantMetadata) {
		t.Errorf("WWW-Authenticate = %q, want Bearer with %s", challenge, wantMetadata)
	}

	as.setIntrospectFunc(func(string) map[string]any {
		resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
		resp["active"] = false
		return resp
	})
	rec = mcpRPCRequest(t, h, mcpBearer("bad-token"), "tools/list", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("inactive token /mcp status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
		t.Errorf("invalid token WWW-Authenticate = %q, want invalid_token", rec.Header().Get("WWW-Authenticate"))
	}
}

type mcpDispatchFixture struct {
	h            http.Handler
	local, cloud *mcpFakeUpstream
	hidden       *mcpFakeUpstream
}

func newMCPDispatchFixture(t *testing.T) *mcpDispatchFixture {
	t.Helper()
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	as := newMCPFakeAS(t)
	resourceURL := "https://router.example.com/mcp"
	local := newMCPFakeUpstream(t, "reply from local")
	cloud := newMCPFakeUpstream(t, "reply from cloud")
	hidden := newMCPFakeUpstream(t, "reply from hidden")
	as.setIntrospectFunc(func(token string) map[string]any {
		if token != "good-token" {
			return map[string]any{"active": false}
		}
		return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
	})
	localBackend := mcpBackendJSON("local", "qwen-local", "local", local.server.URL)
	localBackend["capabilities"] = []string{"vision"}
	cloudBackend := mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL)
	cloudBackend["provider"] = "openai"
	cloudBackend["model"] = "gpt"
	hiddenBackend := mcpBackendJSON("hidden", "hidden-model", "local", hidden.server.URL)
	hiddenBackend["hidden"] = true
	cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{localBackend, cloudBackend, hiddenBackend})
	h, _ := mcpTestProxy(t, cfg)
	return &mcpDispatchFixture{h: h, local: local, cloud: cloud, hidden: hidden}
}

func mcpAssertToolSchemas(t *testing.T, tools map[string]mcpToolDef) {
	t.Helper()
	if len(tools) != 2 {
		t.Fatalf("tools/list returned %d tools (%v), want 2 non-hidden backends", len(tools), tools)
	}
	for _, name := range []string{"local", "cloud"} {
		tool, ok := tools[name]
		if !ok {
			t.Fatalf("tool %q missing from %v", name, tools)
		}
		if tool.Description == "" {
			t.Errorf("tool %q has empty description", name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Errorf("tool %q schema type = %v, want object", name, tool.InputSchema["type"])
		}
		if tool.InputSchema["additionalProperties"] != false {
			t.Errorf("tool %q additionalProperties = %v, want false", name, tool.InputSchema["additionalProperties"])
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if _, ok := props["prompt"]; !ok {
			t.Errorf("tool %q schema has no prompt property: %v", name, props)
		}
		if _, ok := props["system"]; !ok {
			t.Errorf("tool %q schema has no system property: %v", name, props)
		}
		req, _ := tool.InputSchema["required"].([]any)
		if len(req) != 1 || req[0] != "prompt" {
			t.Errorf("tool %q required = %v, want [prompt]", name, req)
		}
	}
	localProps := tools["local"].InputSchema["properties"].(map[string]any)
	if _, ok := localProps["images"]; !ok {
		t.Errorf("vision backend tool schema has no images property: %v", localProps)
	}
	cloudProps := tools["cloud"].InputSchema["properties"].(map[string]any)
	if _, ok := cloudProps["images"]; ok {
		t.Errorf("non-vision backend tool schema has images property: %v", cloudProps)
	}
	if _, ok := tools["hidden"]; ok {
		t.Errorf("hidden backend was exposed as a tool: %v", tools)
	}
}

func mcpAssertLocalRequest(t *testing.T, gotReq mcpCapturedRequest) {
	t.Helper()
	if gotReq.Method != http.MethodPost {
		t.Errorf("upstream method = %s, want POST", gotReq.Method)
	}
	if gotReq.Header.Get("Authorization") != "" {
		t.Errorf("upstream received Authorization header %q", gotReq.Header.Get("Authorization"))
	}
	for _, hdr := range []string{"Mcp-Method", "Mcp-Name", "MCP-Protocol-Version"} {
		if v := gotReq.Header.Get(hdr); v != "" {
			t.Errorf("upstream received MCP header %s=%q", hdr, v)
		}
	}
	if ct := gotReq.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("upstream Content-Type = %q, want application/json", ct)
	}
	if gotReq.Header.Get("X-Spoof") != "kept-for-matching" {
		t.Errorf("upstream X-Spoof = %q, want kept-for-matching", gotReq.Header.Get("X-Spoof"))
	}
	var chatReq struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(gotReq.Body, &chatReq); err != nil {
		t.Fatalf("decode upstream chat request: %v", err)
	}
	if chatReq.Model != "qwen-local" {
		t.Errorf("upstream model = %q, want qwen-local", chatReq.Model)
	}
	if chatReq.Stream {
		t.Error("upstream request stream = true, want false")
	}
	if len(chatReq.Messages) != 2 || chatReq.Messages[0].Role != "system" || chatReq.Messages[1].Role != "user" {
		t.Fatalf("upstream messages = %+v, want system and user", chatReq.Messages)
	}
	var userText string
	if err := json.Unmarshal(chatReq.Messages[1].Content, &userText); err != nil || userText != "hello" {
		t.Errorf("upstream user content = %s (err %v), want %q", chatReq.Messages[1].Content, err, "hello")
	}
}

func mcpAssertVisionCall(t *testing.T, fx *mcpDispatchFixture) {
	t.Helper()
	res, rpcErr, _ := mcpCallTool(t, fx.h, mcpBearer("good-token"), "local", map[string]any{
		"prompt": "describe",
		"images": []string{"https://example.com/a.png"},
	})
	if rpcErr != nil || res.IsError {
		t.Fatalf("vision tool call failed: err=%+v res=%+v", rpcErr, res)
	}
	if fx.local.count() != 2 {
		t.Fatalf("local backend calls = %d, want 2", fx.local.count())
	}
	visionReq := fx.local.captured()[1]
	var visionBody struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(visionReq.Body, &visionBody); err != nil {
		t.Fatalf("decode vision request: %v", err)
	}
	if len(visionBody.Messages) != 1 || len(visionBody.Messages[0].Content) != 2 {
		t.Fatalf("vision request messages = %+v, want text and image parts", visionBody.Messages)
	}
	if visionBody.Messages[0].Content[1].Type != "image_url" ||
		visionBody.Messages[0].Content[1].ImageURL == nil ||
		visionBody.Messages[0].Content[1].ImageURL.URL != "https://example.com/a.png" {
		t.Errorf("vision image part = %+v", visionBody.Messages[0].Content[1])
	}
}

// TestMCPReproToolsListAndCallDispatch is the #2730 reproduction: enabled MCP
// advertises one tool per non-hidden backend and dispatches a tool call through
// the router proxy's completion path with the backend's published model id.
func TestMCPReproToolsListAndCallDispatch(t *testing.T) {
	fx := newMCPDispatchFixture(t)
	tools := mcpListTools(t, fx.h, mcpBearer("good-token"))
	mcpAssertToolSchemas(t, tools)

	headers := mcpBearer("good-token")
	headers["Mcp-Method"] = "tools/call"
	headers["Mcp-Name"] = "local"
	headers["MCP-Protocol-Version"] = "2025-11-25"
	headers["X-Spoof"] = "kept-for-matching"
	res, rpcErr, rec := mcpCallTool(t, fx.h, headers, "local", map[string]any{
		"prompt": "hello",
		"system": "be brief",
	})
	if rpcErr != nil {
		t.Fatalf("tools/call local error: %+v", rpcErr.Error)
	}
	if rec.Header().Get("Mcp-Session-Id") != "" {
		t.Errorf("stateless response carried Mcp-Session-Id %q", rec.Header().Get("Mcp-Session-Id"))
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("tools/call Content-Type = %q, want application/json", ct)
	}
	if res.IsError {
		t.Fatalf("tools/call local IsError = true: %s", mcpResultText(res))
	}
	if got := mcpResultText(res); got != "reply from local" {
		t.Errorf("tool result text = %q, want %q", got, "reply from local")
	}
	if fx.local.count() != 1 {
		t.Fatalf("local backend calls = %d, want 1", fx.local.count())
	}
	if fx.cloud.count() != 0 || fx.hidden.count() != 0 {
		t.Errorf("other backends contacted: cloud=%d hidden=%d", fx.cloud.count(), fx.hidden.count())
	}
	mcpAssertLocalRequest(t, fx.local.captured()[0])
	mcpAssertVisionCall(t, fx)

	// Cloud tool call routes to the cloud backend via its published model id.
	res, rpcErr, _ = mcpCallTool(t, fx.h, mcpBearer("good-token"), "cloud", map[string]any{"prompt": "hi cloud"})
	if rpcErr != nil || res.IsError {
		t.Fatalf("cloud tool call failed: err=%+v res=%+v", rpcErr, res)
	}
	if fx.cloud.count() != 1 {
		t.Errorf("cloud backend calls = %d, want 1", fx.cloud.count())
	}
	if fx.local.count() != 2 {
		t.Errorf("local backend calls after cloud call = %d, want 2", fx.local.count())
	}
}

// TestMCPReproInvalidToolArguments is the #2730 reproduction: invalid tool
// arguments return a JSON-RPC error and contact no backend.
func TestMCPReproInvalidToolArguments(t *testing.T) {
	fx := newMCPDispatchFixture(t)
	badArgCases := []struct {
		name string
		tool string
		args any
	}{
		{name: "missing prompt", tool: "local", args: map[string]any{"system": "x"}},
		{name: "unknown field", tool: "local", args: map[string]any{"prompt": "hi", "extra": true}},
		{name: "wrong prompt type", tool: "local", args: map[string]any{"prompt": 7}},
		{name: "images on non-vision backend", tool: "cloud", args: map[string]any{"prompt": "hi", "images": []string{"https://example.com/a.png"}}},
		{name: "empty image entry", tool: "local", args: map[string]any{"prompt": "hi", "images": []string{""}}},
		{name: "no arguments", tool: "local", args: nil},
	}
	for _, tc := range badArgCases {
		t.Run(tc.name, func(t *testing.T) {
			_, rpcErr, rec := mcpCallTool(t, fx.h, mcpBearer("good-token"), tc.tool, tc.args)
			if rpcErr == nil {
				t.Fatalf("invalid arguments returned no JSON-RPC error (status %d): %s", rec.Code, rec.Body.String())
			}
		})
	}
	if fx.local.count() != 0 || fx.cloud.count() != 0 {
		t.Errorf("invalid arguments contacted backends: local=%d cloud=%d", fx.local.count(), fx.cloud.count())
	}
}

// TestMCPReproUpstreamErrors is the #2730 reproduction: upstream non-2xx and
// empty content map to CallToolResult.IsError.
func TestMCPReproUpstreamErrors(t *testing.T) {
	fx := newMCPDispatchFixture(t)
	fx.local.setResponse(http.StatusBadGateway, "")
	res, rpcErr, _ := mcpCallTool(t, fx.h, mcpBearer("good-token"), "local", map[string]any{"prompt": "fail"})
	if rpcErr != nil {
		t.Fatalf("upstream error returned JSON-RPC error %+v, want IsError result", rpcErr.Error)
	}
	if !res.IsError || !strings.Contains(mcpResultText(res), "502") {
		t.Errorf("upstream non-2xx result = %+v / %q, want IsError with 502", res, mcpResultText(res))
	}
	fx.local.setResponse(http.StatusOK, "")
	res, rpcErr, _ = mcpCallTool(t, fx.h, mcpBearer("good-token"), "local", map[string]any{"prompt": "empty"})
	if rpcErr != nil || !res.IsError {
		t.Errorf("empty content result = %+v err=%+v, want IsError", res, rpcErr)
	}
}

// TestMCPReproStatelessAndCrossOrigin is the #2730 reproduction: stateless
// GET/DELETE return 405 with auth, and unsafe cross-origin requests are
// rejected before any backend is contacted.
func TestMCPReproStatelessAndCrossOrigin(t *testing.T) {
	fx := newMCPDispatchFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec := mcpHTTPRequest(t, fx.h, method, "/mcp", mcpBearer("good-token"))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /mcp status = %d, want 405", method, rec.Code)
		}
	}
	crossHeaders := mcpBearer("good-token")
	crossHeaders["Sec-Fetch-Site"] = "cross-site"
	crossHeaders["Origin"] = "https://evil.example"
	rec := mcpRPCRequest(t, fx.h, crossHeaders, "tools/call", map[string]any{
		"name":      "local",
		"arguments": map[string]any{"prompt": "cross origin"},
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin /mcp status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if fx.local.count() != 0 {
		t.Errorf("cross-origin request contacted backend")
	}
}

// TestMCPReproAuthRejectsInvalidTokensFailClosed is the #2730 reproduction:
// every introspection condition the ledger requires rejects the request and
// contacts no backend.
func TestMCPReproAuthRejectsInvalidTokensFailClosed(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	resourceURL := "https://router.example.com/mcp"

	cases := []struct {
		name       string
		response   func(as *mcpFakeAS) map[string]any
		status     int
		wantReject bool
	}{
		{
			name: "active false",
			response: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
				resp["active"] = false
				return resp
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "missing audience",
			response: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
				delete(resp, "aud")
				return resp
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "wrong audience",
			response: func(as *mcpFakeAS) map[string]any {
				return mcpValidTokenResponse(as.issuer(), "https://other.example.com/mcp", "team", "research")
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "issuer mismatch",
			response: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse("https://other-issuer.example.com", resourceURL, "team", "research")
				return resp
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "expired",
			response: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
				resp["exp"] = time.Now().Add(-time.Minute).Unix()
				return resp
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "missing exp",
			response: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
				delete(resp, "exp")
				return resp
			},
			status: http.StatusUnauthorized,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := newMCPFakeAS(t)
			as.setIntrospectFunc(func(string) map[string]any { return tc.response(as) })
			local := newMCPFakeUpstream(t, "reply")
			cloud := newMCPFakeUpstream(t, "reply")
			cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
				mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
				mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
			})
			h, _ := mcpTestProxy(t, cfg)
			rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/call", map[string]any{
				"name":      "local",
				"arguments": map[string]any{"prompt": "hi"},
			})
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusUnauthorized && !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
				t.Errorf("WWW-Authenticate = %q, want invalid_token", rec.Header().Get("WWW-Authenticate"))
			}
			if local.count() != 0 || cloud.count() != 0 {
				t.Errorf("backends contacted: local=%d cloud=%d", local.count(), cloud.count())
			}
			if as.calls() != 1 {
				t.Errorf("introspection calls = %d, want 1", as.calls())
			}
		})
	}

	t.Run("client_secret_basic request shape", func(t *testing.T) {
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		as.setIntrospectFunc(func(token string) map[string]any {
			if token != "shape-token" {
				return map[string]any{"active": false}
			}
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
		})
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		rec := mcpRPCRequest(t, h, mcpBearer("shape-token"), "tools/list", map[string]any{})
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/list status = %d: %s", rec.Code, rec.Body.String())
		}
		id, secret, token, hint, contentType := as.lastIntrospection()
		if id != "router-client" || secret != "router-secret" {
			t.Errorf("introspection basic auth = %q/%q, want router-client/router-secret", id, secret)
		}
		if token != "shape-token" || hint != "access_token" {
			t.Errorf("introspection form token=%q hint=%q, want shape-token/access_token", token, hint)
		}
		if contentType != "application/x-www-form-urlencoded" {
			t.Errorf("introspection Content-Type = %q, want application/x-www-form-urlencoded", contentType)
		}
	})

	t.Run("metadata failure fails closed", func(t *testing.T) {
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		as.setMetadataStatus(http.StatusInternalServerError)
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/list", map[string]any{})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("metadata failure status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if local.count() != 0 || cloud.count() != 0 {
			t.Errorf("backends contacted: local=%d cloud=%d", local.count(), cloud.count())
		}
	})

	t.Run("metadata issuer mismatch fails closed", func(t *testing.T) {
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		as.setMetadataIssuer("https://impostor.example.com")
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/list", map[string]any{})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("metadata issuer mismatch status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if local.count() != 0 || cloud.count() != 0 {
			t.Errorf("backends contacted: local=%d cloud=%d", local.count(), cloud.count())
		}
	})

	t.Run("introspection endpoint failure fails closed", func(t *testing.T) {
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		as.setIntrospectStatus(http.StatusInternalServerError)
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/list", map[string]any{})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("introspection failure status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if local.count() != 0 || cloud.count() != 0 {
			t.Errorf("backends contacted: local=%d cloud=%d", local.count(), cloud.count())
		}
	})

	t.Run("unset client registration fails closed", func(t *testing.T) {
		t.Setenv("OAUTH_CLIENT_ID", "")
		t.Setenv("OAUTH_CLIENT_SECRET", "")
		as := newMCPFakeAS(t)
		resourceURL := "https://router.example.com/mcp"
		as.setIntrospectFunc(func(string) map[string]any {
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
		})
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/list", map[string]any{})
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("unset client registration status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if local.count() != 0 || cloud.count() != 0 {
			t.Errorf("backends contacted: local=%d cloud=%d", local.count(), cloud.count())
		}
	})
}

// TestMCPReproAllowlistAndTeamClaimMapping is the #2730 reproduction:
// allowlists are enforced on /mcp against the verified team claim, the claim
// overwrites the trusted header on the synthetic completion request, and /v1
// requests keep ignoring the allowlists.
func TestMCPReproAllowlistAndTeamClaimMapping(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	as := newMCPFakeAS(t)
	resourceURL := "https://router.example.com/mcp"
	local := newMCPFakeUpstream(t, "reply")
	cloud := newMCPFakeUpstream(t, "reply")
	as.setIntrospectFunc(func(token string) map[string]any {
		switch token {
		case "research-token":
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
		case "platform-token":
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
		default:
			return map[string]any{"active": false}
		}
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
	h, logs := mcpTestProxy(t, cfg)

	// research is not in the allowlist: denied by default, JSON-RPC error,
	// audit outcome authorization_denied, no backend contacted.
	headers := mcpBearer("research-token")
	headers["X-LLMKube-Team"] = "platform"
	_, rpcErr, rec := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "hi"})
	if rpcErr == nil {
		t.Fatalf("allowlist denial returned no JSON-RPC error: %s", rec.Body.String())
	}
	if !strings.Contains(rpcErr.Error.Message, "authorization denied") {
		t.Errorf("allowlist denial error = %q, want authorization denied", rpcErr.Error.Message)
	}
	if local.count() != 0 || cloud.count() != 0 {
		t.Errorf("denied request contacted backends: local=%d cloud=%d", local.count(), cloud.count())
	}
	foundDenied := false
	for _, outcome := range mcpAuditOutcomes(logs) {
		if outcome == "authorization_denied" {
			foundDenied = true
		}
	}
	if !foundDenied {
		t.Errorf("audit outcomes %v missing authorization_denied", mcpAuditOutcomes(logs))
	}

	// platform is allowed qwen-local; a spoofed header is overwritten with the
	// verified claim and the bearer token never reaches the backend.
	headers = mcpBearer("platform-token")
	headers["X-LLMKube-Team"] = "evil"
	res, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "allowed"})
	if rpcErr != nil || res.IsError {
		t.Fatalf("allowed call failed: err=%+v res=%+v", rpcErr, res)
	}
	if local.count() != 1 {
		t.Fatalf("local calls = %d, want 1", local.count())
	}
	got := local.captured()[0]
	if got.Header.Get("X-LLMKube-Team") != "platform" {
		t.Errorf("backend X-LLMKube-Team = %q, want platform", got.Header.Get("X-LLMKube-Team"))
	}
	if got.Header.Get("Authorization") != "" {
		t.Errorf("backend received Authorization %q", got.Header.Get("Authorization"))
	}

	// platform is denied gpt-cloud.
	_, rpcErr, _ = mcpCallTool(t, h, mcpBearer("platform-token"), "cloud", map[string]any{"prompt": "hi"})
	if rpcErr == nil {
		t.Fatalf("model deny returned no JSON-RPC error")
	}
	if cloud.count() != 0 {
		t.Errorf("cloud backend contacted %d times, want 0", cloud.count())
	}

	// Custom team claim and header key are honoured.
	cfgCustom := mcpRouterConfig(as.issuer(), resourceURL, []any{
		mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
		mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
	})
	cfgCustom["mcp"] = map[string]any{
		"issuer":      as.issuer(),
		"resourceURL": resourceURL,
		"teamClaim":   "dept",
		"headerKey":   "x-org-team",
		"allowlists": []any{
			map[string]any{"team": "platform", "models": []string{"qwen-local"}},
		},
	}
	as.setIntrospectFunc(func(token string) map[string]any {
		if token == "custom-token" {
			return mcpValidTokenResponse(as.issuer(), resourceURL, "dept", "platform")
		}
		return map[string]any{"active": false}
	})
	before := local.count()
	hCustom, _ := mcpTestProxy(t, cfgCustom)
	headers = mcpBearer("custom-token")
	headers["X-Org-Team"] = "evil"
	res, rpcErr, _ = mcpCallTool(t, hCustom, headers, "local", map[string]any{"prompt": "custom"})
	if rpcErr != nil || res.IsError {
		t.Fatalf("custom claim call failed: err=%+v res=%+v", rpcErr, res)
	}
	if local.count() != before+1 {
		t.Fatalf("local calls = %d, want %d", local.count(), before+1)
	}
	got = local.captured()[local.count()-1]
	if got.Header.Get("X-Org-Team") != "platform" {
		t.Errorf("backend X-Org-Team = %q, want platform", got.Header.Get("X-Org-Team"))
	}

	// Direct /v1 remains unaffected by the MCP allowlists: no auth, spoofed
	// header kept, request served.
	directHeaders := map[string]string{
		"Content-Type":   "application/json",
		"X-LLMKube-Team": "evil",
	}
	directBody := `{"model":"qwen-local","messages":[{"role":"user","content":"direct"}]}`
	directReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(directBody))
	for k, v := range directHeaders {
		directReq.Header.Set(k, v)
	}
	directRec := httptest.NewRecorder()
	h.ServeHTTP(directRec, directReq)
	if directRec.Code != http.StatusOK {
		t.Fatalf("direct /v1 status = %d, want 200: %s", directRec.Code, directRec.Body.String())
	}
	if local.count() != before+2 {
		t.Fatalf("local calls after direct request = %d, want %d", local.count(), before+2)
	}
	got = local.captured()[local.count()-1]
	if got.Header.Get("X-LLMKube-Team") != "evil" {
		t.Errorf("direct /v1 backend X-LLMKube-Team = %q, want evil (allowlists only on /mcp)", got.Header.Get("X-LLMKube-Team"))
	}
}

func mcpRPCRequestFrom(t *testing.T, h http.Handler, headers map[string]string, remoteAddr, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		body["params"] = params
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal rpc request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mcpAuditLines(logs *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(logs.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		if obj["msg"] == "router.dispatch" {
			out = append(out, obj)
		}
	}
	return out
}

func mcpFindAudit(logs *bytes.Buffer, outcome string) map[string]any {
	for _, obj := range mcpAuditLines(logs) {
		if obj["outcome"] == outcome {
			return obj
		}
	}
	return nil
}

// TestMCPReproStrictIntrospectionClaims is the #2730 reproduction: present
// malformed iss and team claims reject the token, while an absent iss is
// accepted when the rest of the response validates.
func TestMCPReproStrictIntrospectionClaims(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	resourceURL := "https://router.example.com/mcp"

	cases := []struct {
		name   string
		mutate func(as *mcpFakeAS) map[string]any
	}{
		{
			name: "empty iss",
			mutate: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
				resp["iss"] = ""
				return resp
			},
		},
		{
			name: "non-string iss",
			mutate: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
				resp["iss"] = 42
				return resp
			},
		},
		{
			name: "non-string team claim",
			mutate: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
				resp["team"] = 42
				return resp
			},
		},
		{
			name: "empty team claim",
			mutate: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
				resp["team"] = ""
				return resp
			},
		},
		{
			name: "non-string audience",
			mutate: func(as *mcpFakeAS) map[string]any {
				resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
				resp["aud"] = 42
				return resp
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			as := newMCPFakeAS(t)
			as.setIntrospectFunc(func(string) map[string]any { return tc.mutate(as) })
			local := newMCPFakeUpstream(t, "reply")
			cloud := newMCPFakeUpstream(t, "reply")
			cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
				mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
				mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
			})
			h, _ := mcpTestProxy(t, cfg)
			rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/call", map[string]any{
				"name":      "local",
				"arguments": map[string]any{"prompt": "hi"},
			})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
				t.Errorf("WWW-Authenticate = %q, want invalid_token", rec.Header().Get("WWW-Authenticate"))
			}
			if local.count() != 0 || cloud.count() != 0 {
				t.Errorf("backends contacted: local=%d cloud=%d", local.count(), cloud.count())
			}
		})
	}

	t.Run("absent iss accepted", func(t *testing.T) {
		as := newMCPFakeAS(t)
		as.setIntrospectFunc(func(string) map[string]any {
			resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
			delete(resp, "iss")
			return resp
		})
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		rec := mcpRPCRequest(t, h, mcpBearer("token"), "tools/call", map[string]any{
			"name":      "local",
			"arguments": map[string]any{"prompt": "hi"},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if local.count() != 1 || cloud.count() != 0 {
			t.Errorf("backends contacted: local=%d cloud=%d, want 1/0", local.count(), cloud.count())
		}
	})

	t.Run("absent team claim accepted with no team policies", func(t *testing.T) {
		as := newMCPFakeAS(t)
		as.setIntrospectFunc(func(string) map[string]any {
			resp := mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
			delete(resp, "team")
			return resp
		})
		local := newMCPFakeUpstream(t, "reply")
		cloud := newMCPFakeUpstream(t, "reply")
		cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
			mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
			mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
		})
		h, _ := mcpTestProxy(t, cfg)
		headers := mcpBearer("token")
		headers["X-LLMKube-Team"] = "spoofed"
		res, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "hi"})
		if rpcErr != nil || res.IsError {
			t.Fatalf("tool call failed: err=%+v res=%+v", rpcErr, res)
		}
		if local.count() != 1 || cloud.count() != 0 {
			t.Fatalf("backends contacted: local=%d cloud=%d, want 1/0", local.count(), cloud.count())
		}
		if got := local.captured()[0].Header.Get("X-LLMKube-Team"); got != "" {
			t.Errorf("backend X-LLMKube-Team = %q, want empty header", got)
		}
	})
}

func mcpAllowlistFixture(t *testing.T, rule map[string]any, defaultRoute string) (*mcpFakeUpstream, *mcpFakeUpstream, http.Handler, *bytes.Buffer, *Proxy) {
	t.Helper()
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	as := newMCPFakeAS(t)
	resourceURL := "https://router.example.com/mcp"
	local := newMCPFakeUpstream(t, "reply from local")
	cloud := newMCPFakeUpstream(t, "reply from cloud")
	as.setIntrospectFunc(func(token string) map[string]any {
		if token != "platform-token" {
			return map[string]any{"active": false}
		}
		return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
	})
	cfg := mcpRouterConfig(as.issuer(), resourceURL, []any{
		mcpBackendJSON("local", "qwen-local", "local", local.server.URL),
		mcpBackendJSON("cloud", "gpt-cloud", "cloud", cloud.server.URL),
	})
	cfg["rules"] = []any{rule}
	if defaultRoute != "" {
		cfg["defaultRoute"] = defaultRoute
	}
	cfg["mcp"] = map[string]any{
		"issuer":      as.issuer(),
		"resourceURL": resourceURL,
		"allowlists": []any{
			map[string]any{"team": "platform", "models": []string{"qwen-local"}},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var parsed Config
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	var logs bytes.Buffer
	p := NewProxy(&parsed, slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(p.Close)
	mux := http.NewServeMux()
	p.Mount(mux)
	return local, cloud, mux, &logs, p
}

// TestMCPReproAllowlistBlocksReroutedBackend is the #2730 reproduction: a
// tool call whose model is allowed cannot contact a denied backend via a rule
// that routes that model elsewhere.
func TestMCPReproAllowlistBlocksReroutedBackend(t *testing.T) {
	local, cloud, h, logs, _ := mcpAllowlistFixture(t, map[string]any{
		"name":  "misroute",
		"match": map[string]any{"models": []string{"qwen-local"}},
		"route": map[string]any{"backends": []string{"cloud"}},
	}, "cloud")
	_, rpcErr, rec := mcpCallTool(t, h, mcpBearer("platform-token"), "local", map[string]any{"prompt": "hi"})
	if rpcErr == nil {
		t.Fatalf("rerouted denied backend returned no JSON-RPC error: %s", rec.Body.String())
	}
	if cloud.count() != 0 || local.count() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d, want 0/0", local.count(), cloud.count())
	}
	if mcpFindAudit(logs, "authorization_denied") == nil {
		t.Errorf("audit outcomes %v missing authorization_denied", mcpAuditOutcomes(logs))
	}
}

// TestMCPReproAllowlistBlocksShadowMirror is the #2730 reproduction: a
// shadow rule must not mirror an MCP tool call to a denied backend.
func TestMCPReproAllowlistBlocksShadowMirror(t *testing.T) {
	local, cloud, h, _, p := mcpAllowlistFixture(t, map[string]any{
		"name":  "shadow-local",
		"match": map[string]any{"models": []string{"qwen-local"}},
		"route": map[string]any{"backends": []string{"local", "cloud"}, "strategy": "shadow"},
	}, "local")
	res, rpcErr, _ := mcpCallTool(t, h, mcpBearer("platform-token"), "local", map[string]any{"prompt": "hi"})
	if rpcErr != nil || res.IsError {
		t.Fatalf("shadow tool call failed: err=%+v res=%+v", rpcErr, res)
	}
	p.Close()
	if local.count() != 1 {
		t.Errorf("local calls = %d, want 1", local.count())
	}
	if cloud.count() != 0 {
		t.Errorf("denied shadow backend contacts = %d, want 0", cloud.count())
	}
}

// TestMCPReproAllowlistBlocksWeightedDeniedBackend is the #2730
// reproduction: a weighted rule cannot select a denied backend for an MCP
// tool call.
func TestMCPReproAllowlistBlocksWeightedDeniedBackend(t *testing.T) {
	local, cloud, h, _, _ := mcpAllowlistFixture(t, map[string]any{
		"name":  "weighted-local",
		"match": map[string]any{"models": []string{"qwen-local"}},
		"route": map[string]any{"backends": []string{"cloud", "local"}, "strategy": "weighted"},
	}, "local")
	for i := 0; i < 3; i++ {
		res, rpcErr, _ := mcpCallTool(t, h, mcpBearer("platform-token"), "local", map[string]any{"prompt": "hi"})
		if rpcErr != nil || res.IsError {
			t.Fatalf("weighted call %d failed: err=%+v res=%+v", i, rpcErr, res)
		}
	}
	if cloud.count() != 0 {
		t.Errorf("denied weighted backend contacts = %d, want 0", cloud.count())
	}
	if local.count() != 3 {
		t.Errorf("local calls = %d, want 3", local.count())
	}
}

// TestMCPReproAllowlistBlocksFallbackDeniedBackend is the #2730
// reproduction: fallback must not contact a denied backend after the allowed
// backend fails.
func TestMCPReproAllowlistBlocksFallbackDeniedBackend(t *testing.T) {
	local, cloud, h, _, _ := mcpAllowlistFixture(t, map[string]any{
		"name":  "fallback-local",
		"match": map[string]any{"models": []string{"qwen-local"}},
		"route": map[string]any{"backends": []string{"local", "cloud"}, "strategy": "primary-fallback"},
	}, "local")
	local.setResponse(http.StatusBadGateway, "")
	res, rpcErr, _ := mcpCallTool(t, h, mcpBearer("platform-token"), "local", map[string]any{"prompt": "hi"})
	if rpcErr == nil && !res.IsError {
		t.Fatalf("failed primary returned a successful tool result: %+v", res)
	}
	if local.count() != 1 {
		t.Errorf("local calls = %d, want 1", local.count())
	}
	if cloud.count() != 0 {
		t.Errorf("denied fallback backend contacts = %d, want 0", cloud.count())
	}
}

// TestMCPReproOverwritesPolicyTeamHeaders is the #2730 reproduction: the
// verified claim overwrites every team identity header read by team budgets
// and flow control, not only headerKey.
func TestMCPReproOverwritesPolicyTeamHeaders(t *testing.T) {
	run := func(t *testing.T, mcpExtra map[string]any, policy map[string]any, spoofed map[string]string, verify []string) {
		t.Helper()
		t.Setenv("OAUTH_CLIENT_ID", "router-client")
		t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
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
		m := map[string]any{"issuer": as.issuer(), "resourceURL": resourceURL}
		for k, v := range mcpExtra {
			m[k] = v
		}
		cfg["mcp"] = m
		cfg["policy"] = policy
		h, _ := mcpTestProxy(t, cfg)
		headers := mcpBearer("good-token")
		for k, v := range spoofed {
			headers[k] = v
		}
		res, rpcErr, _ := mcpCallTool(t, h, headers, "local", map[string]any{"prompt": "hi"})
		if rpcErr != nil || res.IsError {
			t.Fatalf("tool call failed: err=%+v res=%+v", rpcErr, res)
		}
		if local.count() != 1 {
			t.Fatalf("local calls = %d, want 1", local.count())
		}
		got := local.captured()[0].Header
		for _, hdr := range verify {
			if got.Get(hdr) != "platform" {
				t.Errorf("backend %s = %q, want platform", hdr, got.Get(hdr))
			}
		}
	}

	t.Run("custom headerKey with default policy headers", func(t *testing.T) {
		run(t,
			map[string]any{"headerKey": "x-org-team"},
			map[string]any{
				"budgets": []any{
					map[string]any{
						"name":      "team-cap",
						"scope":     "team",
						"window":    int64(time.Hour),
						"maxTokens": int64(100000),
					},
				},
				"flowControl": map[string]any{"tenantHeader": ""},
			},
			map[string]string{
				"X-Org-Team":     "evil-org",
				"X-LLMKube-Team": "evil-default",
			},
			[]string{"x-org-team", "x-llmkube-team"},
		)
	})

	t.Run("custom budget and flow-control headers", func(t *testing.T) {
		run(t,
			map[string]any{"headerKey": "x-org-team"},
			map[string]any{
				"budgets": []any{
					map[string]any{
						"name":      "team-cap",
						"scope":     "team",
						"headerKey": "x-budget-team",
						"window":    int64(time.Hour),
						"maxTokens": int64(100000),
					},
				},
				"flowControl": map[string]any{"tenantHeader": "x-flow-tenant"},
			},
			map[string]string{
				"X-Org-Team":    "evil-org",
				"X-Budget-Team": "evil-budget",
				"X-Flow-Tenant": "evil-flow",
			},
			[]string{"x-org-team", "x-budget-team", "x-flow-tenant"},
		)
	})
}

// TestMCPReproLargeResponseIsBounded is the #2730 reproduction: an upstream
// response larger than the response buffer cap returns a bounded tool error.
func TestMCPReproLargeResponseIsBounded(t *testing.T) {
	fx := newMCPDispatchFixture(t)
	fx.local.setResponse(http.StatusOK, strings.Repeat("x", maxRequestBodyBytes+1024))
	res, rpcErr, _ := mcpCallTool(t, fx.h, mcpBearer("good-token"), "local", map[string]any{"prompt": "big"})
	if rpcErr != nil {
		t.Fatalf("oversized response returned JSON-RPC error %+v, want bounded IsError result", rpcErr.Error)
	}
	if !res.IsError || !strings.Contains(mcpResultText(res), "exceeds") {
		t.Errorf("oversized response result = %+v / %q, want IsError mentioning exceeds", res, mcpResultText(res))
	}
}

// TestMCPReproAuditAttribution is the #2730 reproduction: successful and
// denied MCP tool calls keep the original client address and caller header in
// the audit log.
func TestMCPReproAuditAttribution(t *testing.T) {
	t.Setenv("OAUTH_CLIENT_ID", "router-client")
	t.Setenv("OAUTH_CLIENT_SECRET", "router-secret")
	as := newMCPFakeAS(t)
	resourceURL := "https://router.example.com/mcp"
	local := newMCPFakeUpstream(t, "reply")
	cloud := newMCPFakeUpstream(t, "reply")
	as.setIntrospectFunc(func(token string) map[string]any {
		switch token {
		case "platform-token":
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "platform")
		case "research-token":
			return mcpValidTokenResponse(as.issuer(), resourceURL, "team", "research")
		default:
			return map[string]any{"active": false}
		}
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
	cfg["policy"] = map[string]any{
		"auditLog": map[string]any{
			"sink":             "stdout",
			"logClientAddress": true,
			"callerHeader":     "X-Caller",
		},
	}
	h, logs := mcpTestProxy(t, cfg)

	okHeaders := mcpBearer("platform-token")
	okHeaders["X-Caller"] = "alice"
	okHeaders["X-LLMKube-Classification"] = "unique-class"
	rec := mcpRPCRequestFrom(t, h, okHeaders, "203.0.113.7:4321", "tools/call", map[string]any{
		"name":      "local",
		"arguments": map[string]any{"prompt": "hi"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("allowed call status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	okAudit := mcpFindAudit(logs, "ok")
	if okAudit == nil {
		t.Fatalf("no ok audit line in %v", mcpAuditLines(logs))
	}
	if okAudit["client"] != "203.0.113.7" {
		t.Errorf("allowed audit client = %v, want 203.0.113.7", okAudit["client"])
	}
	if okAudit["caller"] != "alice" {
		t.Errorf("allowed audit caller = %v, want alice", okAudit["caller"])
	}
	if okAudit["classification"] != "unique-class" {
		t.Errorf("allowed audit classification = %v, want unique-class", okAudit["classification"])
	}

	deniedHeaders := mcpBearer("research-token")
	deniedHeaders["X-Caller"] = "bob"
	rec = mcpRPCRequestFrom(t, h, deniedHeaders, "203.0.113.8:4321", "tools/call", map[string]any{
		"name":      "local",
		"arguments": map[string]any{"prompt": "hi"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("denied tool call HTTP status = %d, want 200 JSON-RPC error: %s", rec.Code, rec.Body.String())
	}
	deniedAudit := mcpFindAudit(logs, "authorization_denied")
	if deniedAudit == nil {
		t.Fatalf("no authorization_denied audit line in %v", mcpAuditLines(logs))
	}
	if deniedAudit["client"] != "203.0.113.8" {
		t.Errorf("denied audit client = %v, want 203.0.113.8", deniedAudit["client"])
	}
	if deniedAudit["caller"] != "bob" {
		t.Errorf("denied audit caller = %v, want bob", deniedAudit["caller"])
	}
	if local.count() != 1 || cloud.count() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d, want 1/0", local.count(), cloud.count())
	}
}
