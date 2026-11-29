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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFallbackSendsItsOwnServedModel pins the fallback half of #2610: each
// backend's explicit servedModel travels with that backend, so a request that
// falls through from a backend the engine could not serve arrives carrying the
// fallback's own model id, never the one the primary was given.
func TestFallbackSendsItsOwnServedModel(t *testing.T) {
	primary := newFakeBackend(t)
	primary.status.Store(http.StatusInternalServerError)
	fallback := newFakeBackend(t)

	cfg := &Config{
		Backends: []Backend{
			{Name: "plain", Tier: "local", Address: primary.URL(), ServedModel: "qwen3.8-27b-radiance"},
			{Name: "pro", Tier: "local", Address: fallback.URL(), ServedModel: "qwen3.8-27b-pro-radiance"},
		},
		Rules: []Rule{{
			Name:  "fallback",
			Match: RuleMatch{Models: []string{"qwen3.8-27b"}},
			Route: RuleRoute{Backends: []string{"plain", "pro"}},
		}},
		Policy: Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	mux := http.NewServeMux()
	NewProxy(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))).Mount(mux)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"qwen3.8-27b","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s; want the fallback to serve", rec.Code, rec.Body.String())
	}
	if got := primary.LastModel(); got != "qwen3.8-27b-radiance" {
		t.Errorf("primary saw model %q, want qwen3.8-27b-radiance", got)
	}
	if got := fallback.LastModel(); got != "qwen3.8-27b-pro-radiance" {
		t.Errorf("fallback saw model %q, want qwen3.8-27b-pro-radiance", got)
	}
}

// TestSharedPoolMemberAliasesDoNotSwap pins the ModelPool half of #2610: two
// aliases of one pooled InferenceService are separate backends with separate
// model ids but a single pool member, so the second request is served without a
// second activation.
func TestSharedPoolMemberAliasesDoNotSwap(t *testing.T) {
	fb := newFakeBackend(t)
	fake := newFakeMemberController()
	pool := &BackendPool{
		Name:      "slot",
		Namespace: "lab",
		Member:    "radiance",
		Members:   []string{"radiance", "judge"},
	}
	cfg := &Config{
		DefaultRouteStrategy: DefaultRouteStrategyBackendNameMatch,
		Backends: []Backend{
			{Name: "qwen3.8-27b", Tier: "local", Address: fb.URL(),
				ServedModel: "qwen3.8-27b-radiance", Pool: pool},
			{Name: "qwen3.8-27b-pro", Tier: "local", Address: fb.URL(),
				ServedModel: "qwen3.8-27b-pro-radiance", Pool: pool},
		},
		Policy: Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithActivator(NewActivator(context.Background(), fake, "r", slog.Default())))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	for _, tc := range []struct{ alias, wantModel string }{
		{"qwen3.8-27b", "qwen3.8-27b-radiance"},
		{"qwen3.8-27b-pro", "qwen3.8-27b-pro-radiance"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+tc.alias+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("alias %q: status %d, body %s", tc.alias, rec.Code, rec.Body.String())
		}
		if got := fb.LastModel(); got != tc.wantModel {
			t.Errorf("alias %q: engine saw model %q, want %q", tc.alias, got, tc.wantModel)
		}
	}
	if got := fake.activateCount("radiance"); got != 1 {
		t.Errorf("activated the shared member %d times, want 1 (a second alias of the same member must not swap)", got)
	}
}
