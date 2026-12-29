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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpCapabilityVision is the backend capability that adds the images input
// to that backend's tool schema.
const mcpCapabilityVision = "vision"

// errMCPBackendDenied is returned when every dispatch candidate for an MCP
// tool call was disallowed by the team allowlist.
var errMCPBackendDenied = errors.New("mcp allowlist denied backend")

// errMCPResponseTooLarge is returned by mcpCaptureResponse once its buffer
// reaches the limit, so the completion handler stops reading the upstream.
var errMCPResponseTooLarge = errors.New("mcp response exceeds capture limit")

// mcpRequestInfoKey carries the original HTTP request metadata into tool
// handlers for audit attribution.
type mcpRequestInfoKey struct{}

type mcpRequestInfo struct {
	remoteAddr string
	host       string
}

func withMCPRequestInfo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := &mcpRequestInfo{remoteAddr: r.RemoteAddr, host: r.Host}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpRequestInfoKey{}, info)))
	})
}

func mcpRequestInfoFromContext(ctx context.Context) *mcpRequestInfo {
	info, _ := ctx.Value(mcpRequestInfoKey{}).(*mcpRequestInfo)
	return info
}

// mcpAllowanceKey carries the verified team and allowlists through the
// synthetic completion request to dispatch and shadow filtering.
type mcpAllowanceKey struct{}

type mcpAllowance struct {
	team       string
	allowlists []TeamModelAllowlist
}

func withMCPAllowance(ctx context.Context, allowlists []TeamModelAllowlist, team string) context.Context {
	return context.WithValue(ctx, mcpAllowanceKey{}, &mcpAllowance{team: team, allowlists: allowlists})
}

func isMCPRequestContext(ctx context.Context) bool {
	_, ok := ctx.Value(mcpAllowanceKey{}).(*mcpAllowance)
	return ok
}

// mcpBackendAllowed reports whether the request's MCP team may reach b.
// Non-MCP requests have no allowance and are always allowed.
func mcpBackendAllowed(ctx context.Context, b *Backend) bool {
	a, ok := ctx.Value(mcpAllowanceKey{}).(*mcpAllowance)
	if !ok || a == nil {
		return true
	}
	return allowlistAllows(a.allowlists, a.team, publishedID(b))
}

// filterMCPShadowDecision removes denied backends from a shadow decision so a
// mirror copy cannot contact a backend outside the verified team's allowlist.
func (p *Proxy) filterMCPShadowDecision(ctx context.Context, dec *MatchResult) *MatchResult {
	if _, ok := ctx.Value(mcpAllowanceKey{}).(*mcpAllowance); !ok {
		return dec
	}
	filtered := *dec
	filtered.Backends = nil
	for _, name := range dec.Backends {
		b := p.matcher.BackendByName(name)
		if b == nil || !mcpBackendAllowed(ctx, b) {
			continue
		}
		filtered.Backends = append(filtered.Backends, name)
	}
	return &filtered
}

// mcpToolArgs is the typed input of a backend tool.
type mcpToolArgs struct {
	Prompt string   `json:"prompt"`
	System string   `json:"system,omitempty"`
	Images []string `json:"images,omitempty"`
}

// mountMCP registers the stateless MCP endpoint, its OAuth protected resource
// metadata, and the bearer-token middleware. Nil config means no MCP routes.
//
// Both Protected Resource Metadata paths are public because RFC 9728
// discovery precedes authorization; cross-origin protection is required by
// the Streamable HTTP security warning, and the stateless option keeps no
// session id or per-client state.
func (p *Proxy) mountMCP(mux *http.ServeMux) {
	if p.cfg.MCP == nil {
		return
	}
	verifier := newMCPAuth(p.cfg.MCP)
	prm := auth.ProtectedResourceMetadataHandler(verifier.protectedResourceMetadata())
	mux.Handle("/.well-known/oauth-protected-resource", prm)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", prm)

	server := p.newMCPServer()
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 true,
			Logger:                       p.logger,
			MaxRequestBodyBytes:          maxRequestBodyBytes,
			PropagateRequestCancellation: true,
		},
	)
	protected := auth.RequireBearerToken(verifier.verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: verifier.resourceMetadataURL(),
	})(handler)
	// Cross-origin protection runs outermost so an unsafe browser request is
	// rejected before token verification; request info is captured before
	// auth and the streamable handler so tool handlers can attribute audits.
	guarded := http.NewCrossOriginProtection().Handler(withMCPRequestInfo(protected))
	mux.Handle("/mcp", guarded)
}

// newMCPServer builds the stateless MCP server with one tool per non-hidden
// backend, in config order.
func (p *Proxy) newMCPServer() *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "llmkube-router-proxy", Version: "1"},
		&mcp.ServerOptions{
			Logger:       p.logger,
			Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		},
	)
	for i := range p.cfg.Backends {
		b := &p.cfg.Backends[i]
		if b.Hidden {
			continue
		}
		server.AddTool(&mcp.Tool{
			Name:        b.Name,
			Description: mcpToolDescription(b),
			InputSchema: mcpToolSchema(b),
		}, p.mcpToolHandler(b))
	}
	return server
}

func mcpToolDescription(b *Backend) string {
	caps := "none"
	if len(b.Capabilities) > 0 {
		caps = strings.Join(b.Capabilities, ", ")
	}
	return fmt.Sprintf("Route a chat completion request to the %q backend (model %q, tier %s, capabilities: %s).",
		b.Name, publishedID(b), b.Tier, caps)
}

func mcpToolSchema(b *Backend) map[string]any {
	props := map[string]any{
		"prompt": map[string]any{
			"type":        "string",
			"description": "User prompt sent as the chat completion request.",
		},
		"system": map[string]any{
			"type":        "string",
			"description": "Optional system message.",
		},
	}
	if slices.Contains(b.Capabilities, mcpCapabilityVision) {
		props["images"] = map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Image URLs or data URIs sent with the prompt.",
		}
	}
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             []string{"prompt"},
		"additionalProperties": false,
	}
}

func (p *Proxy) mcpToolHandler(b *Backend) mcp.ToolHandler {
	vision := slices.Contains(b.Capabilities, mcpCapabilityVision)
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var raw json.RawMessage
		var headers http.Header
		var info *auth.TokenInfo
		if req != nil {
			if req.Params != nil {
				raw = req.Params.Arguments
			}
			if req.Extra != nil {
				headers = req.Extra.Header
				info = req.Extra.TokenInfo
			}
		}
		args, err := parseMCPToolArgs(raw, vision)
		if err != nil {
			return nil, err
		}
		team := ""
		if info != nil && info.Extra != nil {
			if s, ok := info.Extra["team"].(string); ok {
				team = s
			}
		}
		modelID := publishedID(b)
		requestInfo := mcpRequestInfoFromContext(ctx)
		if !allowlistAllows(p.cfg.MCP.Allowlists, team, modelID) {
			p.auditMCPDenied(requestInfo, b, headers, "authorization_denied")
			return nil, fmt.Errorf("authorization denied: team %q may not reach model %q", team, modelID)
		}
		return p.runMCPToolCall(ctx, requestInfo, b, args, headers, team)
	}
}

func parseMCPToolArgs(raw json.RawMessage, vision bool) (mcpToolArgs, error) {
	var args mcpToolArgs
	if len(raw) == 0 || string(raw) == "null" {
		return args, errors.New("arguments are required: prompt is missing")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return args, fmt.Errorf("invalid tool arguments: %v", err)
	}
	promptRaw, ok := fields["prompt"]
	if !ok || string(bytes.TrimSpace(promptRaw)) == "null" {
		return args, errors.New("invalid tool arguments: prompt is required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return args, fmt.Errorf("invalid tool arguments: %v", err)
	}
	if len(args.Images) > 0 && !vision {
		return args, errors.New("invalid tool arguments: images are only accepted by a backend advertising capability \"vision\"")
	}
	for _, img := range args.Images {
		if strings.TrimSpace(img) == "" {
			return args, errors.New("invalid tool arguments: images entries must be non-empty")
		}
	}
	return args, nil
}

// mcpTeamHeaderKeys returns every request header that team-scoped policy
// reads on /mcp: headerKey, every team budget's header, and the flow-control
// tenant header. All are overwritten with the verified claim.
func (p *Proxy) mcpTeamHeaderKeys() []string {
	keys := []string{p.cfg.MCP.HeaderKeyOrDefault()}
	for _, b := range p.cfg.Policy.Budgets {
		if b.Scope != BudgetScopeTeam {
			continue
		}
		hk := b.HeaderKey
		if hk == "" {
			hk = DefaultTeamHeaderKey
		}
		keys = append(keys, hk)
	}
	if fc := p.cfg.Policy.FlowControl; fc != nil {
		keys = append(keys, fc.tenantHeader())
	}
	seen := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for _, hk := range keys {
		hk = strings.ToLower(strings.TrimSpace(hk))
		if hk == "" || seen[hk] {
			continue
		}
		seen[hk] = true
		out = append(out, hk)
	}
	return out
}

// mcpToolHeaders builds the headers of the synthetic chat-completion request:
// inbound headers are kept for rule matching and classification, the OAuth
// Authorization header is dropped so the access token never reaches a
// backend, MCP transport headers are dropped, and every team identity header
// is overwritten with the verified team claim.
func mcpToolHeaders(in http.Header, teamHeaders []string, team string) http.Header {
	drop := map[string]bool{
		"content-type":         true,
		"accept":               true,
		"mcp-protocol-version": true,
		"mcp-method":           true,
		"mcp-name":             true,
	}
	out := make(http.Header)
	for k, vals := range in {
		lk := strings.ToLower(k)
		if hopByHop[lk] || drop[lk] {
			continue
		}
		out[k] = append([]string(nil), vals...)
	}
	for _, hk := range teamHeaders {
		out.Del(hk)
		if team != "" {
			out.Set(hk, team)
		}
	}
	out.Set("Content-Type", "application/json")
	return out
}

// mcpChatRequest builds the OpenAI chat-completion request body a tool call
// dispatches. The model id is the backend's published id, so rules and
// BackendNameMatch treat the call exactly like a /v1 request for that model.
func mcpChatRequest(b *Backend, args mcpToolArgs) ([]byte, error) {
	type contentPart struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
	}
	var userContent any = args.Prompt
	if len(args.Images) > 0 {
		parts := make([]contentPart, 0, len(args.Images)+1)
		parts = append(parts, contentPart{Type: "text", Text: args.Prompt})
		for _, img := range args.Images {
			parts = append(parts, contentPart{Type: "image_url", ImageURL: &struct {
				URL string `json:"url"`
			}{URL: img}})
		}
		userContent = parts
	}
	messages := make([]map[string]any, 0, 2)
	if args.System != "" {
		messages = append(messages, map[string]any{"role": "system", "content": args.System})
	}
	messages = append(messages, map[string]any{"role": "user", "content": userContent})
	return json.Marshal(map[string]any{
		"model":    publishedID(b),
		"messages": messages,
		"stream":   false,
	})
}

// allowlistAllows mirrors the Gateway allowlist semantics on the requested
// published model id: no allowlists means open; otherwise default-deny, with
// an empty Models list allowing every model for that team.
func allowlistAllows(allowlists []TeamModelAllowlist, team, model string) bool {
	if len(allowlists) == 0 {
		return true
	}
	for _, entry := range allowlists {
		if entry.Team != team {
			continue
		}
		if len(entry.Models) == 0 {
			return true
		}
		for _, m := range entry.Models {
			if m == model {
				return true
			}
		}
		return false
	}
	return false
}

func (p *Proxy) auditMCPDenied(info *mcpRequestInfo, b *Backend, headers http.Header, outcome string) {
	f := RequestFeatures{
		Model:          publishedID(b),
		Classification: strings.ToLower(headers.Get(p.cfg.ClassificationHeader())),
		TaskComplexity: strings.ToLower(headers.Get("x-llmkube-task-complexity")),
		Headers:        headerFeatureMap(headers),
	}
	req := &http.Request{RemoteAddr: "", Header: headers}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	if info != nil {
		req.RemoteAddr = info.remoteAddr
	}
	p.attributeRequest(&f, req)
	var dec MatchResult
	elapsed := time.Duration(0)
	p.audit(f, dec, b, http.StatusForbidden, outcome, elapsed, budgetAudit{})
	ctx := withMCPAllowance(context.Background(), p.cfg.MCP.Allowlists, "")
	p.observeRequest(ctx, &f, &dec, b, outcome, elapsed)
}

func headerFeatureMap(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) > 0 {
			out[strings.ToLower(k)] = vals[0]
		}
	}
	return out
}

// runMCPToolCall executes a tool call through handleCompletion so every
// policy and observability step is the same as a POST /v1/chat/completions.
func (p *Proxy) runMCPToolCall(ctx context.Context, info *mcpRequestInfo, b *Backend, args mcpToolArgs, headers http.Header, team string) (*mcp.CallToolResult, error) {
	body, err := mcpChatRequest(b, args)
	if err != nil {
		return nil, err
	}
	reqCtx := withMCPAllowance(ctx, p.cfg.MCP.Allowlists, team)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://router.internal/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.RequestURI = "/v1/chat/completions"
	req.Header = mcpToolHeaders(headers, p.mcpTeamHeaderKeys(), team)
	if info != nil {
		req.RemoteAddr = info.remoteAddr
		req.Host = info.host
	}
	rec := newMCPCaptureResponse(maxRequestBodyBytes)
	p.handleCompletion("/v1/chat/completions")(rec, req)
	if rec.allowlistDenied {
		text := strings.TrimSpace(rec.body.String())
		if text == "" {
			text = "authorization denied: backend not allowed for this team"
		}
		return nil, errors.New(text)
	}
	return mcpResultFromCompletion(rec)
}

// mcpCaptureResponse is a bounded http.ResponseWriter for the synthetic
// completion request: it caps buffered response bytes at limit so an
// upstream cannot grow proxy memory without bound.
type mcpCaptureResponse struct {
	header          http.Header
	status          int
	body            bytes.Buffer
	limit           int
	truncated       bool
	allowlistDenied bool
}

func (w *mcpCaptureResponse) markMCPAllowlistDenied() { w.allowlistDenied = true }

func newMCPCaptureResponse(limit int) *mcpCaptureResponse {
	return &mcpCaptureResponse{header: make(http.Header), limit: limit}
}

func (w *mcpCaptureResponse) Header() http.Header { return w.header }

func (w *mcpCaptureResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *mcpCaptureResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if len(p) == 0 {
		return 0, nil
	}
	if w.limit <= 0 {
		_, _ = w.body.Write(p)
		return len(p), nil
	}
	if w.body.Len() >= w.limit {
		w.truncated = true
		return 0, errMCPResponseTooLarge
	}
	remaining := w.limit - w.body.Len()
	if len(p) > remaining {
		_, _ = w.body.Write(p[:remaining])
		w.truncated = true
		return remaining, errMCPResponseTooLarge
	}
	_, _ = w.body.Write(p)
	return len(p), nil
}

func (w *mcpCaptureResponse) StatusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func mcpResultFromCompletion(rec *mcpCaptureResponse) (*mcp.CallToolResult, error) {
	if rec.truncated {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("completion response exceeds %d bytes", rec.limit)}},
			IsError: true,
		}, nil
	}
	status := rec.StatusCode()
	data := rec.body.Bytes()
	if status < 200 || status >= 300 {
		text := strings.TrimSpace(string(data))
		if text == "" {
			text = fmt.Sprintf("router returned HTTP %d", status)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: text}},
			IsError: true,
		}, nil
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "completion response is not JSON: " + err.Error()}},
			IsError: true,
		}, nil
	}
	if len(parsed.Choices) == 0 {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "completion response had no choices"}},
			IsError: true,
		}, nil
	}
	text := completionMessageText(parsed.Choices[0].Message.Content)
	if strings.TrimSpace(text) == "" {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "completion response had no text content"}},
			IsError: true,
		}, nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}, nil
}

func completionMessageText(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" || p.Type == "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}
