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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestProxyPoolAnyLoadedReproServesIdleResident reproduces #2305 against the
// base: with AnyLoaded written as a literal and no config validation, base
// treats the unknown mode as Wait and swaps the idle resident judge for coder.
func TestProxyPoolAnyLoadedReproServesIdleResident(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)

	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	pool := func(member string) *BackendPool {
		return &BackendPool{
			Name:       "any-loaded-slot",
			Namespace:  "lab",
			Member:     member,
			Members:    []string{"coder", "judge"},
			SwapBudget: 5 * time.Second,
			SwapDelay:  500 * time.Millisecond,
		}
	}
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(),
				InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(),
				InferenceService: "judge", Pool: pool("judge")},
		},
		Rules: []Rule{{
			Name:  "misc",
			Match: RuleMatch{Models: []string{"misc"}},
			Route: RuleRoute{Backends: []string{"coder", "judge"}, PoolActivation: "AnyLoaded"},
		}},
		DefaultRoute: "judge",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}

	act := NewActivator(context.Background(), fake, "r", slog.Default())
	proxy := NewProxy(cfg, slog.Default(), WithActivator(act))
	mux := http.NewServeMux()
	proxy.Mount(mux)

	body, _ := json.Marshal(map[string]any{
		"model":    "misc",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if judgeBackend.calls.Load() != 1 {
		t.Errorf("judge calls = %d, want 1 (resident member must serve)", judgeBackend.calls.Load())
	}
	if coderBackend.calls.Load() != 0 {
		t.Errorf("coder calls = %d, want 0 (no swap away from resident judge)", coderBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
	if got := judgeBackend.LastModel(); got != "judge" {
		t.Errorf("judge received model %q, want judge", got)
	}
}
