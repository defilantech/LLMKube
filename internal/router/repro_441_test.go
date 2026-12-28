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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type repro441Backend struct {
	srv   *httptest.Server
	calls atomic.Int64
}

func newRepro441Backend(t *testing.T) *repro441Backend {
	t.Helper()
	b := &repro441Backend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func repro441Config(local, cloud *repro441Backend, mode string) *Config {
	return &Config{
		Backends: []Backend{
			{Name: "local", Tier: "local", Address: local.srv.URL},
			{Name: "cloud", Tier: "cloud", Address: cloud.srv.URL, Provider: "openai", Model: "gpt"},
		},
		Rules: []Rule{{
			Name:       "sensitive-local",
			Match:      RuleMatch{DataClassification: []string{"pii", "phi"}},
			Route:      RuleRoute{Backends: []string{"local"}},
			FailClosed: true,
		}},
		DefaultRoute: "cloud",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: mode},
			AuditLog:       AuditLogPolicy{Sink: "stdout"},
		},
	}
}

func repro441Proxy(t *testing.T, cfg *Config) (http.Handler, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	p := NewProxy(cfg, slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(p.Close)
	mux := http.NewServeMux()
	p.Mount(mux)
	return mux, &logs
}

func repro441Post(t *testing.T, h http.Handler, header map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestRepro441DetectorClassifiesSensitiveContent is the #441 reproduction:
// under mode detector, sensitive request content must resolve the pii/phi
// classification and stay on the local fail-closed backend.
func TestRepro441DetectorClassifiesSensitiveContent(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "ssn hyphenated", content: "my ssn is 123-45-6789"},
		{name: "ssn nine digits", content: "my ssn is 123456789"},
		{name: "ssn spaced", content: "my ssn is 123 45 6789"},
		{name: "payment card", content: "card 4111 1111 1111 1111"},
		{name: "phi keyword", content: "patient MRN 123456"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local := newRepro441Backend(t)
			cloud := newRepro441Backend(t)
			h, _ := repro441Proxy(t, repro441Config(local, cloud, "detector"))
			body, _ := json.Marshal(map[string]any{
				"model":    "m",
				"messages": []map[string]any{{"role": "user", "content": tc.content}},
			})
			rec := repro441Post(t, h, nil, string(body))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if local.calls.Load() != 1 || cloud.calls.Load() != 0 {
				t.Fatalf("calls local=%d cloud=%d, want 1/0 (detector did not classify request content)",
					local.calls.Load(), cloud.calls.Load())
			}
		})
	}
}

// TestRepro441GuardrailsUnreachableFailsClosed is the guardrails
// reproduction: a configured guardrails address that refuses connections must
// reject the request with 503 and contact no backend.
func TestRepro441GuardrailsUnreachableFailsClosed(t *testing.T) {
	local := newRepro441Backend(t)
	cloud := newRepro441Backend(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	raw, err := json.Marshal(map[string]any{
		"backends": []map[string]any{
			{"name": "local", "tier": "local", "address": local.srv.URL},
			{"name": "cloud", "tier": "cloud", "address": cloud.srv.URL, "provider": "openai", "model": "gpt"},
		},
		"rules": []map[string]any{{
			"name":       "sensitive-local",
			"match":      map[string]any{"dataClassification": []string{"pii", "phi"}},
			"route":      map[string]any{"backends": []string{"local"}},
			"failClosed": true,
		}},
		"defaultRoute": "cloud",
		"policy": map[string]any{
			"classification": map[string]any{
				"mode": "detector",
				"guardrails": map[string]any{
					"address": addr,
					"timeout": int64(500_000_000),
				},
			},
			"auditLog": map[string]any{"sink": "stdout"},
		},
	})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load guardrails config: %v", err)
	}
	h, _ := repro441Proxy(t, cfg)
	rec := repro441Post(t, h, nil, `{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if local.calls.Load() != 0 || cloud.calls.Load() != 0 {
		t.Fatalf("backends contacted: local=%d cloud=%d, want 0/0", local.calls.Load(), cloud.calls.Load())
	}
}
