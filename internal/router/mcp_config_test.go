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
	"encoding/json"
	"strings"
	"testing"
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
	base := func(mcp any) *Config {
		raw, err := json.Marshal(map[string]any{
			"backends": []any{
				map[string]any{"name": "local", "tier": "local", "address": "http://local:8080"},
			},
			"defaultRoute": "local",
			"mcp":          mcp,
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
