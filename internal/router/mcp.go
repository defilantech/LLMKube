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
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpCapabilityVision is the backend capability that adds the images input
// to that backend's tool schema.
const mcpCapabilityVision = "vision"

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
	// rejected before token verification.
	mux.Handle("/mcp", http.NewCrossOriginProtection().Handler(protected))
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
		if !allowlistAllows(p.cfg.MCP.Allowlists, team, modelID) {
			p.auditMCPDenied(b, headers, "authorization_denied")
			return nil, fmt.Errorf("authorization denied: team %q may not reach model %q", team, modelID)
		}
		return p.runMCPToolCall(ctx, b, args, headers, team)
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

// mcpToolHeaders builds the headers of the synthetic chat-completion request:
// inbound headers are kept for rule matching and classification, the OAuth
// Authorization header is dropped so the access token never reaches a
// backend, MCP transport headers are dropped, and the verified team claim
// overwrites any client-supplied value at teamHeader so team budgets and
// allowlists cannot be spoofed on /mcp.
func mcpToolHeaders(in http.Header, teamHeader, team string) http.Header {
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
	out.Del(teamHeader)
	if team != "" {
		out.Set(teamHeader, team)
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

func (p *Proxy) auditMCPDenied(b *Backend, headers http.Header, outcome string) {
	f := RequestFeatures{
		Model:          publishedID(b),
		Classification: strings.ToLower(headers.Get(p.cfg.ClassificationHeader())),
		TaskComplexity: strings.ToLower(headers.Get("x-llmkube-task-complexity")),
		Headers:        headerFeatureMap(headers),
	}
	var dec MatchResult
	elapsed := time.Duration(0)
	p.audit(f, dec, b, http.StatusForbidden, outcome, elapsed, budgetAudit{})
	p.observeRequest(&f, &dec, b, outcome, elapsed)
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
func (p *Proxy) runMCPToolCall(ctx context.Context, b *Backend, args mcpToolArgs, headers http.Header, team string) (*mcp.CallToolResult, error) {
	body, err := mcpChatRequest(b, args)
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header = mcpToolHeaders(headers, p.cfg.MCP.HeaderKeyOrDefault(), team)
	rec := httptest.NewRecorder()
	p.handleCompletion("/v1/chat/completions")(rec, req)
	return mcpResultFromCompletion(rec.Result())
}

func mcpResultFromCompletion(resp *http.Response) (*mcp.CallToolResult, error) {
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRequestBodyBytes))
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "read completion response: " + err.Error()}},
			IsError: true,
		}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text := strings.TrimSpace(string(data))
		if text == "" {
			text = fmt.Sprintf("router returned HTTP %d", resp.StatusCode)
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
