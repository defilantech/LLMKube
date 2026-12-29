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

package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

func mcpTestSpec() *inferencev1alpha1.MCPServerSpec {
	return &inferencev1alpha1.MCPServerSpec{
		Enabled:              true,
		Issuer:               "https://auth.example.com",
		ResourceURL:          "https://router.example.com/mcp",
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "router-oauth"},
		TeamClaim:            "dept",
		HeaderKey:            "x-org-team",
	}
}

func mcpTestAllowlists() *inferencev1alpha1.RouterPolicy {
	return &inferencev1alpha1.RouterPolicy{
		Auth: &inferencev1alpha1.RouterAuthSpec{
			Allowlists: []inferencev1alpha1.TeamModelAllowlist{
				{Team: "platform", Models: []string{"qwen-local"}},
				{Team: "readonly"},
			},
		},
	}
}

func TestTranslateMCPServer(t *testing.T) {
	t.Run("nil and disabled compile to nil", func(t *testing.T) {
		mr := canonicalModelRouter()
		if got := translateMCPServer(mr); got != nil {
			t.Errorf("nil mcpServer translated to %+v, want nil", got)
		}
		mr.Spec.MCPServer = mcpTestSpec()
		mr.Spec.MCPServer.Enabled = false
		if got := translateMCPServer(mr); got != nil {
			t.Errorf("disabled mcpServer translated to %+v, want nil", got)
		}
	})

	t.Run("enabled maps fields and copies allowlists", func(t *testing.T) {
		mr := canonicalModelRouter()
		mr.Spec.MCPServer = mcpTestSpec()
		mr.Spec.Policy = mcpTestAllowlists()
		got := translateMCPServer(mr)
		if got == nil {
			t.Fatal("enabled mcpServer translated to nil")
		}
		if got.Issuer != "https://auth.example.com" ||
			got.ResourceURL != "https://router.example.com/mcp" ||
			got.TeamClaim != "dept" ||
			got.HeaderKey != "x-org-team" {
			t.Errorf("translated fields = %+v", got)
		}
		if len(got.Allowlists) != 2 {
			t.Fatalf("translated allowlists = %+v, want 2 entries", got.Allowlists)
		}
		if got.Allowlists[0].Team != "platform" || len(got.Allowlists[0].Models) != 1 || got.Allowlists[0].Models[0] != "qwen-local" {
			t.Errorf("allowlists[0] = %+v", got.Allowlists[0])
		}
		if got.Allowlists[1].Team != "readonly" || len(got.Allowlists[1].Models) != 0 {
			t.Errorf("allowlists[1] = %+v", got.Allowlists[1])
		}
		// Mutating the spec must not mutate the translated copy.
		mr.Spec.Policy.Auth.Allowlists[0].Models[0] = "mutated"
		if got.Allowlists[0].Models[0] != "qwen-local" {
			t.Errorf("translated allowlists alias spec: %q", got.Allowlists[0].Models[0])
		}
	})
}

func TestCompileRouterConfigMCPDisabledOmitted(t *testing.T) {
	compile := func(t *testing.T, configure func(*inferencev1alpha1.ModelRouter)) []byte {
		t.Helper()
		mr := canonicalModelRouter()
		configure(mr)
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
			Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
		}
		r := newRouterReconcilerForTest(t, mr, isvc, secret)
		compiled, err := r.compileRouterConfig(context.Background(), mr)
		if err != nil {
			t.Fatalf("compileRouterConfig: %v", err)
		}
		return compiled.JSON
	}

	nilJSON := compile(t, func(*inferencev1alpha1.ModelRouter) {})
	disabledJSON := compile(t, func(mr *inferencev1alpha1.ModelRouter) {
		mr.Spec.MCPServer = mcpTestSpec()
		mr.Spec.MCPServer.Enabled = false
		mr.Spec.MCPServer.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "missing-secret"}
	})
	if string(nilJSON) != string(disabledJSON) {
		t.Errorf("disabled mcpServer changed compiled config\nnil:      %s\ndisabled: %s", nilJSON, disabledJSON)
	}
	if strings.Contains(string(nilJSON), `"mcp"`) {
		t.Errorf("compiled config without enabled mcpServer carries mcp key:\n%s", nilJSON)
	}
}

func TestCompileRouterConfigMCPEnabled(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.MCPServer = mcpTestSpec()
	mr.Spec.Policy = mcpTestAllowlists()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	oauthSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "router-oauth", Namespace: testBuilderNs},
		Data: map[string][]byte{
			router.MCPClientIDEnv:     []byte("client"),
			router.MCPClientSecretEnv: []byte("secret"),
		},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret, oauthSecret)
	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	if cfg.MCP == nil {
		t.Fatalf("compiled config has no mcp block:\n%s", compiled.JSON)
	}
	if cfg.MCP.Issuer != "https://auth.example.com" ||
		cfg.MCP.ResourceURL != "https://router.example.com/mcp" ||
		cfg.MCP.TeamClaim != "dept" ||
		cfg.MCP.HeaderKey != "x-org-team" {
		t.Errorf("compiled mcp = %+v", cfg.MCP)
	}
	if len(cfg.MCP.Allowlists) != 2 || cfg.MCP.Allowlists[0].Team != "platform" ||
		len(cfg.MCP.Allowlists[0].Models) != 1 || cfg.MCP.Allowlists[0].Models[0] != "qwen-local" {
		t.Errorf("compiled mcp allowlists = %+v", cfg.MCP.Allowlists)
	}
	// Proxy Validate accepts the compiled wire shape.
	raw, err := json.Marshal(&cfg)
	if err != nil {
		t.Fatalf("marshal compiled config: %v", err)
	}
	var reparsed router.Config
	if err := json.Unmarshal(raw, &reparsed); err != nil {
		t.Fatalf("unmarshal compiled config: %v", err)
	}
	if err := reparsed.Validate(); err != nil {
		t.Errorf("compiled config failed proxy validation: %v", err)
	}
}

func TestCompileRouterConfigMCPSecretRequired(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(*inferencev1alpha1.ModelRouter)
		oauthSecret *corev1.Secret
		wantErr     string
	}{
		{
			name: "missing credentialsSecretRef",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer = mcpTestSpec()
				mr.Spec.MCPServer.CredentialsSecretRef = nil
			},
			wantErr: "mcpServer.credentialsSecretRef",
		},
		{
			name: "missing secret",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer = mcpTestSpec()
			},
			wantErr: `credentials Secret "router-oauth" not found`,
		},
		{
			name: "missing client id key",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer = mcpTestSpec()
			},
			oauthSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "router-oauth", Namespace: testBuilderNs},
				Data:       map[string][]byte{router.MCPClientSecretEnv: []byte("secret")},
			},
			wantErr: `missing key "` + router.MCPClientIDEnv + `"`,
		},
		{
			name: "missing client secret key",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer = mcpTestSpec()
			},
			oauthSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "router-oauth", Namespace: testBuilderNs},
				Data:       map[string][]byte{router.MCPClientIDEnv: []byte("client")},
			},
			wantErr: `missing key "` + router.MCPClientSecretEnv + `"`,
		},
		{
			name: "both keys present",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer = mcpTestSpec()
			},
			oauthSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "router-oauth", Namespace: testBuilderNs},
				Data: map[string][]byte{
					router.MCPClientIDEnv:     []byte("client"),
					router.MCPClientSecretEnv: []byte("secret"),
				},
			},
		},
		{
			name: "disabled skips secret check",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer = mcpTestSpec()
				mr.Spec.MCPServer.Enabled = false
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := canonicalModelRouter()
			tc.mutate(mr)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
			}
			anthropic := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
				Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
			}
			seeds := []client.Object{isvc, anthropic}
			if tc.oauthSecret != nil {
				seeds = append(seeds, tc.oauthSecret)
			}
			r := newRouterReconcilerForTest(t, mr, seeds...)
			_, err := r.compileRouterConfig(context.Background(), mr)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("compileRouterConfig: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("compileRouterConfig = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), "mcpServer.credentialsSecretRef") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %v, want mcpServer.credentialsSecretRef and %q", err, tc.wantErr)
			}
		})
	}
}

func TestCredentialsEnvFromMCP(t *testing.T) {
	mkRouter := func(enabled bool, ref string, externalRef string) *inferencev1alpha1.ModelRouter {
		mr := &inferencev1alpha1.ModelRouter{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "default"},
		}
		if externalRef != "" {
			mr.Spec.Backends = append(mr.Spec.Backends, inferencev1alpha1.RouterBackend{
				Name: "cloud",
				External: &inferencev1alpha1.ExternalProvider{
					Provider:             "openai",
					Model:                "gpt",
					CredentialsSecretRef: &corev1.LocalObjectReference{Name: externalRef},
				},
				Tier: "cloud",
			})
		}
		if ref != "" {
			mr.Spec.MCPServer = &inferencev1alpha1.MCPServerSpec{
				Enabled:              enabled,
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: ref},
			}
		}
		return mr
	}
	names := func(env []corev1.EnvFromSource) []string {
		var out []string
		for _, e := range env {
			if e.SecretRef != nil {
				out = append(out, e.SecretRef.Name)
				if e.SecretRef.Optional == nil || !*e.SecretRef.Optional {
					t.Errorf("secretRef %q Optional is not true", e.SecretRef.Name)
				}
			}
		}
		return out
	}
	if got := names(credentialsEnvFrom(mkRouter(false, "router-oauth", ""))); len(got) != 0 {
		t.Errorf("disabled MCP envFrom = %v, want none", got)
	}
	if got := names(credentialsEnvFrom(mkRouter(true, "router-oauth", ""))); len(got) != 1 || got[0] != "router-oauth" {
		t.Errorf("enabled MCP envFrom = %v, want [router-oauth]", got)
	}
	if got := names(credentialsEnvFrom(mkRouter(true, "shared", "shared"))); len(got) != 1 || got[0] != "shared" {
		t.Errorf("shared secret envFrom = %v, want deduped [shared]", got)
	}
	if got := names(credentialsEnvFrom(mkRouter(true, "", "ext"))); len(got) != 1 || got[0] != "ext" {
		t.Errorf("external-only envFrom = %v, want [ext]", got)
	}
}

func TestValidateMCPServer(t *testing.T) {
	newMR := func() *inferencev1alpha1.ModelRouter {
		mr := canonicalModelRouter()
		mr.Spec.MCPServer = mcpTestSpec()
		return mr
	}

	if errs := validateMCPServer(canonicalModelRouter()); len(errs) != 0 {
		t.Errorf("nil mcpServer validation errors = %v, want none", errs)
	}
	disabled := newMR()
	disabled.Spec.MCPServer.Enabled = false
	disabled.Spec.MCPServer.Issuer = ""
	disabled.Spec.MCPServer.ResourceURL = ""
	disabled.Spec.MCPServer.CredentialsSecretRef = nil
	if errs := validateMCPServer(disabled); len(errs) != 0 {
		t.Errorf("disabled mcpServer validation errors = %v, want none", errs)
	}
	if errs := validateMCPServer(newMR()); len(errs) != 0 {
		t.Errorf("valid mcpServer validation errors = %v, want none", errs)
	}

	cases := []struct {
		name       string
		mutate     func(*inferencev1alpha1.ModelRouter)
		wantField  string
		wantSubstr string
	}{
		{
			name: "invalid issuer",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer.Issuer = "http://auth.example.com"
			},
			wantField: "spec.mcpServer.issuer",
		},
		{
			name: "invalid resourceURL",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer.ResourceURL = "/mcp"
			},
			wantField: "spec.mcpServer.resourceURL",
		},
		{
			name: "resourceURL wrong path",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer.ResourceURL = "https://router.example.com/tenant/mcp"
			},
			wantField: "spec.mcpServer.resourceURL",
		},
		{
			name: "invalid headerKey",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer.HeaderKey = "x team"
			},
			wantField: "spec.mcpServer.headerKey",
		},
		{
			name: "whitespace teamClaim",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer.TeamClaim = " dept"
			},
			wantField: "spec.mcpServer.teamClaim",
		},
		{
			name: "missing credentialsSecretRef",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.MCPServer.CredentialsSecretRef = nil
			},
			wantField: "spec.mcpServer.credentialsSecretRef",
		},
		{
			name: "empty allowlist team",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy = &inferencev1alpha1.RouterPolicy{
					Auth: &inferencev1alpha1.RouterAuthSpec{
						Allowlists: []inferencev1alpha1.TeamModelAllowlist{{Team: " "}},
					},
				}
			},
			wantField: "spec.policy.auth.allowlists[0].team",
		},
		{
			name: "duplicate allowlist team",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy = &inferencev1alpha1.RouterPolicy{
					Auth: &inferencev1alpha1.RouterAuthSpec{
						Allowlists: []inferencev1alpha1.TeamModelAllowlist{
							{Team: "platform"},
							{Team: "platform"},
						},
					},
				}
			},
			wantField:  "spec.policy.auth.allowlists[1].team",
			wantSubstr: "duplicate",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := newMR()
			tc.mutate(mr)
			errs := validateMCPServer(mr)
			if len(errs) == 0 {
				t.Fatalf("validateMCPServer returned no errors, want %s", tc.wantField)
			}
			found := false
			for _, e := range errs {
				if e.Field == tc.wantField && (tc.wantSubstr == "" || strings.Contains(e.Message, tc.wantSubstr)) {
					found = true
				}
			}
			if !found {
				t.Errorf("errors = %v, want field %s substr %q", errs, tc.wantField, tc.wantSubstr)
			}
		})
	}

	// Non-Proxy data planes skip the Proxy-only checks; their refusal
	// checks own the message.
	gateway := newMR()
	gateway.Spec.DataPlane = inferencev1alpha1.ModelRouterDataPlaneGateway
	gateway.Spec.MCPServer.Issuer = ""
	if errs := validateMCPServer(gateway); len(errs) != 0 {
		t.Errorf("Gateway mcpServer Proxy validation errors = %v, want none", errs)
	}
}

func TestMCPServerUnsupportedMessage(t *testing.T) {
	for _, plane := range []string{"Gateway", "AgentGateway"} {
		msg := mcpServerUnsupportedMessage(plane)
		if !strings.Contains(msg, "mcpServer") || !strings.Contains(msg, plane) {
			t.Errorf("message %q does not name mcpServer and %s", msg, plane)
		}
	}
}
