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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// mcpIntrospectionTimeout bounds each metadata fetch and token introspection
// request. An unavailable authorization server fails closed: no token is
// accepted and no backend is contacted.
const mcpIntrospectionTimeout = 5 * time.Second

// maxIntrospectionBodyBytes bounds the introspection response body.
const maxIntrospectionBodyBytes = 1 << 20

// mcpAuth validates OAuth access tokens for the MCP endpoint by RFC 7662
// introspection against the authorization server discovered from the
// configured issuer. Nothing is accepted without an active, unexpired,
// audience-bound introspection response.
type mcpAuth struct {
	cfg    *MCPServer
	client *http.Client
}

func newMCPAuth(cfg *MCPServer) *mcpAuth {
	return &mcpAuth{
		cfg:    cfg,
		client: &http.Client{Timeout: mcpIntrospectionTimeout},
	}
}

// resourceMetadataURL is the RFC 9728 metadata URL for this resource: the
// well-known prefix with the resource's path appended.
func (a *mcpAuth) resourceMetadataURL() string {
	u, err := url.Parse(a.cfg.ResourceURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return a.cfg.ResourceURL
	}
	out := u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource"
	if p := strings.Trim(u.Path, "/"); p != "" {
		out += "/" + p
	}
	return out
}

func (a *mcpAuth) protectedResourceMetadata() *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               a.cfg.ResourceURL,
		AuthorizationServers:   []string{a.cfg.Issuer},
		BearerMethodsSupported: []string{"header"},
	}
}

func (a *mcpAuth) authServerMeta(ctx context.Context) (*oauthex.AuthServerMeta, error) {
	meta, err := auth.GetAuthServerMetadata(ctx, a.cfg.Issuer, a.client)
	if err != nil {
		return nil, fmt.Errorf("authorization server metadata discovery: %w", err)
	}
	if meta == nil {
		return nil, fmt.Errorf("authorization server metadata not found for issuer %q", a.cfg.Issuer)
	}
	if meta.IntrospectionEndpoint == "" {
		return nil, fmt.Errorf("authorization server metadata for %q has no introspection_endpoint", a.cfg.Issuer)
	}
	return meta, nil
}

func (a *mcpAuth) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	clientID := os.Getenv(MCPClientIDEnv)
	clientSecret := os.Getenv(MCPClientSecretEnv)
	if clientID == "" || clientSecret == "" {
		return nil, fmt.Errorf("MCP OAuth client registration env %s/%s is unset", MCPClientIDEnv, MCPClientSecretEnv)
	}
	meta, err := a.authServerMeta(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := a.introspect(ctx, meta.IntrospectionEndpoint, clientID, clientSecret, token, a.cfg.TeamClaimOrDefault())
	if err != nil {
		return nil, err
	}
	if !resp.Active {
		return nil, fmt.Errorf("%w: token is not active", auth.ErrInvalidToken)
	}
	if resp.IssuerPresent && resp.Issuer != a.cfg.Issuer {
		return nil, fmt.Errorf("%w: token issuer does not match", auth.ErrInvalidToken)
	}
	if !oauthex.MatchesResource(resp.Audiences, a.cfg.ResourceURL) {
		return nil, fmt.Errorf("%w: token audience does not include %q", auth.ErrInvalidToken, a.cfg.ResourceURL)
	}
	if resp.Exp == nil {
		return nil, fmt.Errorf("%w: token has no exp", auth.ErrInvalidToken)
	}
	expiry := time.Unix(*resp.Exp, 0)
	if !expiry.After(time.Now()) {
		return nil, fmt.Errorf("%w: token expired", auth.ErrInvalidToken)
	}
	return &auth.TokenInfo{
		Scopes:     strings.Fields(resp.Scope),
		Expiration: expiry,
		Extra:      map[string]any{"team": resp.Team},
	}, nil
}

// introspectionResponse is the strictly parsed RFC 7662 response.
type introspectionResponse struct {
	Active        bool
	Issuer        string
	IssuerPresent bool
	Audiences     []string
	Exp           *int64
	Scope         string
	Team          string
}

func (a *mcpAuth) introspect(ctx context.Context, endpoint, clientID, clientSecret, token, teamClaim string) (*introspectionResponse, error) {
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("introspection request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// RFC 6749 section 2.3.1: client_id and client_secret are form-encoded
	// before base64 in client_secret_basic.
	req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("introspection request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIntrospectionBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("introspection response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("introspection endpoint returned HTTP %d", resp.StatusCode)
	}
	return parseIntrospectionResponse(data, teamClaim)
}

func parseIntrospectionResponse(data []byte, teamClaim string) (*introspectionResponse, error) {
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(data, &claims); err != nil {
		return nil, fmt.Errorf("introspection response is not a JSON object: %w", err)
	}
	if claims == nil {
		return nil, fmt.Errorf("introspection response is not a JSON object")
	}
	out := &introspectionResponse{}
	if raw, ok := claims["active"]; ok {
		if err := json.Unmarshal(raw, &out.Active); err != nil {
			return nil, fmt.Errorf("%w: introspection active is not a boolean", auth.ErrInvalidToken)
		}
	}
	if raw, ok := claims["iss"]; ok {
		var iss string
		if err := json.Unmarshal(raw, &iss); err != nil || iss == "" {
			return nil, fmt.Errorf("%w: introspection iss must be a non-empty string", auth.ErrInvalidToken)
		}
		out.Issuer = iss
		out.IssuerPresent = true
	}
	if raw, ok := claims["exp"]; ok {
		var exp int64
		if err := json.Unmarshal(raw, &exp); err != nil {
			return nil, fmt.Errorf("%w: introspection exp is not an integer", auth.ErrInvalidToken)
		}
		out.Exp = &exp
	}
	if raw, ok := claims["scope"]; ok {
		if err := json.Unmarshal(raw, &out.Scope); err != nil {
			return nil, fmt.Errorf("%w: introspection scope is not a string", auth.ErrInvalidToken)
		}
	}
	if raw, ok := claims["aud"]; ok {
		aud, err := parseAudience(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: introspection aud %v", auth.ErrInvalidToken, err)
		}
		out.Audiences = aud
	}
	rawTeam, ok := claims[teamClaim]
	if !ok {
		return nil, fmt.Errorf("%w: introspection response has no %q claim", auth.ErrInvalidToken, teamClaim)
	}
	if err := json.Unmarshal(rawTeam, &out.Team); err != nil || out.Team == "" {
		return nil, fmt.Errorf("%w: introspection claim %q must be a non-empty string", auth.ErrInvalidToken, teamClaim)
	}
	return out, nil
}

func parseAudience(raw json.RawMessage) ([]string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []string{s}, nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}
	return nil, fmt.Errorf("must be a string or an array of strings")
}
