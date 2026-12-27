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

	"go.opentelemetry.io/otel"
)

func anyLoadedTestPool(name string, members []string, budget, delay time.Duration) func(string) *BackendPool {
	return func(member string) *BackendPool {
		return &BackendPool{
			Name:       name,
			Namespace:  "lab",
			Member:     member,
			Members:    members,
			SwapBudget: budget,
			SwapDelay:  delay,
		}
	}
}

type anyLoadedProxy struct {
	act     *Activator
	proxy   *Proxy
	handler http.Handler
}

func newAnyLoadedProxy(t *testing.T, cfg *Config, fake *fakeMemberController, routerName string) *anyLoadedProxy {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	act := NewActivator(context.Background(), fake, routerName, slog.Default())
	proxy := NewProxy(cfg, slog.Default(), WithActivator(act))
	mux := http.NewServeMux()
	proxy.Mount(mux)
	return &anyLoadedProxy{act: act, proxy: proxy, handler: mux}
}

func anyLoadedRequest(handler http.Handler, model string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func anyLoadedRule(name string, models []string, backends []string, mode string) Rule {
	return Rule{
		Name:  name,
		Match: RuleMatch{Models: models},
		Route: RuleRoute{Backends: backends, PoolActivation: mode},
	}
}

func TestProxyPoolAnyLoadedServesBusyResidentImmediately(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	pool := anyLoadedTestPool("anyloaded-busy", []string{"coder", "judge"}, 500*time.Millisecond, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "judge",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-busy")
	seedCtx, seedCancel := context.WithTimeout(context.Background(), time.Second)
	defer seedCancel()
	seedRel, err := hp.act.Acquire(seedCtx, pool("judge"))
	if err != nil {
		t.Fatalf("seed busy judge: %v", err)
	}
	defer seedRel()

	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (busy resident must serve)", rec.Code)
	}
	if judgeBackend.calls.Load() != 1 || coderBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d, want 0/1", coderBackend.calls.Load(), judgeBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
	if got := judgeBackend.LastModel(); got != "judge" {
		t.Errorf("judge received model %q, want judge", got)
	}
}

func TestProxyPoolAnyLoadedColdPoolLoadsFirstBackend(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	pool := anyLoadedTestPool("anyloaded-cold", []string{"coder", "judge"}, 3*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-cold")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if coderBackend.calls.Load() != 1 || judgeBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d, want 1/0", coderBackend.calls.Load(), judgeBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
	if got := fake.activateCount("judge"); got != 0 {
		t.Errorf("judge activate count = %d, want 0", got)
	}
	if got := coderBackend.LastModel(); got != "coder" {
		t.Errorf("coder received model %q, want coder", got)
	}
}

func TestProxyPoolAnyLoadedLoadsWhenIncumbentOutsideRuleBusy(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("gemma", modelReadyPhase)
	pool := anyLoadedTestPool("anyloaded-outside", []string{"coder", "judge", "gemma"}, 3*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-outside")
	seedCtx, seedCancel := context.WithTimeout(context.Background(), time.Second)
	defer seedCancel()
	gemmaRel, err := hp.act.Acquire(seedCtx, pool("gemma"))
	if err != nil {
		t.Fatalf("seed busy gemma: %v", err)
	}
	defer gemmaRel()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- anyLoadedRequest(hp.handler, "misc") }()
	select {
	case rec := <-done:
		t.Fatalf("request returned %d before busy incumbent drained; content %s", rec.Code, rec.Body.String())
	case <-time.After(75 * time.Millisecond):
	}
	gemmaRel()
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 after incumbent drained: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("request did not complete after incumbent drained")
	}
	if coderBackend.calls.Load() != 1 || judgeBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d, want 1/0", coderBackend.calls.Load(), judgeBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
}

func TestProxyPoolAnyLoadedSkipsBackendQuarantinedBeforeLoadPass(t *testing.T) {
	coderBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	pool := anyLoadedTestPool("anyloaded-unhealthy", []string{"coder"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-unhealthy")
	backend := hp.proxy.matcher.BackendByName("coder")
	if backend == nil {
		t.Fatal("coder backend not configured")
	}
	hp.proxy.disp.MarkUnhealthy("coder")
	_, resp, err := hp.proxy.dispatchAnyLoadedSkipped(context.Background(), &MatchResult{}, nil, nil,
		"/v1/chat/completions", otel.Tracer("test"), []skippedPoolBackend{{b: backend}}, nil, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "marked unhealthy") {
		t.Fatalf("err = %v, want marked unhealthy", err)
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0 for quarantined backend", got)
	}
	if got := coderBackend.calls.Load(); got != 0 {
		t.Errorf("coder calls = %d, want 0 for quarantined backend", got)
	}
}

func TestProxyPoolAnyLoadedHoldBudgetNotMultipliedAcrossCandidates(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	criticBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("gemma", modelReadyPhase)
	budget := 400 * time.Millisecond
	pool := anyLoadedTestPool("anyloaded-budget", []string{"coder", "judge", "critic", "gemma"}, budget, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
			{Name: "critic", Tier: "local", Address: criticBackend.URL(), InferenceService: "critic", Pool: pool("critic")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge", "critic"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-budget")
	seedCtx, seedCancel := context.WithTimeout(context.Background(), time.Second)
	defer seedCancel()
	gemmaRel, err := hp.act.Acquire(seedCtx, pool("gemma"))
	if err != nil {
		t.Fatalf("seed busy gemma: %v", err)
	}
	defer gemmaRel()

	start := time.Now()
	rec := anyLoadedRequest(hp.handler, "misc")
	elapsed := time.Since(start)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if elapsed < budget/2 {
		t.Errorf("request failed in %v; must hold for the busy incumbent", elapsed)
	}
	if elapsed >= 2*budget {
		t.Errorf("request failed in %v, want under %v: each candidate must not restart the swap budget", elapsed, 2*budget)
	}
	if coderBackend.calls.Load()+judgeBackend.calls.Load()+criticBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d critic=%d, want 0",
			coderBackend.calls.Load(), judgeBackend.calls.Load(), criticBackend.calls.Load())
	}
}

func TestProxyPoolAnyLoadedSkipsNonResidentAndFallsBackToNonPooled(t *testing.T) {
	coderBackend := newFakeBackend(t)
	cloudBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	pool := anyLoadedTestPool("anyloaded-mixed", []string{"coder"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "cloud", Tier: "local", Address: cloudBackend.URL(), InferenceService: "cloud"},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "cloud"}, PoolActivationAnyLoaded)},
		DefaultRoute: "cloud",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-mixed")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (non-pooled fallback must serve): %s", rec.Code, rec.Body.String())
	}
	if cloudBackend.calls.Load() != 1 || coderBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d cloud=%d, want 0/1", coderBackend.calls.Load(), cloudBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedPrefersFirstResidentInOrderWithResidentSets(t *testing.T) {
	for _, tc := range []struct {
		name        string
		order       []string
		wantBackend string
		wantOther   string
	}{
		{name: "judge first", order: []string{"judge", "coder"}, wantBackend: "judge", wantOther: "coder"},
		{name: "coder first", order: []string{"coder", "judge"}, wantBackend: "coder", wantOther: "judge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coderBackend := newFakeBackend(t)
			judgeBackend := newFakeBackend(t)
			fake := newFakeMemberController()
			fake.setPhase("coder", modelReadyPhase)
			fake.setPhase("judge", modelReadyPhase)
			pool := func(member string) *BackendPool {
				p := anyLoadedTestPool("anyloaded-residentsets", []string{"coder", "judge"}, 2*time.Second, 0)(member)
				p.ResidentSets = [][]string{{"coder", "judge"}}
				return p
			}
			cfg := &Config{
				Backends: []Backend{
					{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
					{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
				},
				Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, tc.order, PoolActivationAnyLoaded)},
				DefaultRoute: tc.order[0],
				Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
			}
			hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-sets-"+tc.name)
			rec := anyLoadedRequest(hp.handler, "misc")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			calls := map[string]int64{"coder": coderBackend.calls.Load(), "judge": judgeBackend.calls.Load()}
			if calls[tc.wantBackend] != 1 || calls[tc.wantOther] != 0 {
				t.Errorf("calls = %v, want %s=1 %s=0", calls, tc.wantBackend, tc.wantOther)
			}
			if got := fake.activateCount("coder") + fake.activateCount("judge"); got != 0 {
				t.Errorf("activate count = %d, want 0", got)
			}
		})
	}
}

func TestProxyPoolAnyLoadedFallsBackToLoadingAfterResidentFails(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	judgeBackend.status.Store(http.StatusInternalServerError)
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	pool := anyLoadedTestPool("anyloaded-residentfail", []string{"coder", "judge"}, 3*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-residentfail")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after fallback load: %s", rec.Code, rec.Body.String())
	}
	if judgeBackend.calls.Load() != 1 || coderBackend.calls.Load() != 1 {
		t.Errorf("calls coder=%d judge=%d, want 1/1", coderBackend.calls.Load(), judgeBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
	if got := fake.activateCount("judge"); got != 0 {
		t.Errorf("judge activate count = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedConcurrentSwapRedirectsToResidentCandidate(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	gate := make(chan struct{})
	fake.activateGate = gate
	pool := anyLoadedTestPool("anyloaded-redirect", []string{"coder", "judge"}, 5*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules: []Rule{
			anyLoadedRule("judge-only", []string{"judge"}, []string{"judge"}, PoolActivationWait),
			anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded),
		},
		DefaultRoute: "judge",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-redirect")

	judgeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { judgeDone <- anyLoadedRequest(hp.handler, "judge") }()
	waitFor(t, "judge swap in flight", func() bool {
		hp.act.mu.Lock()
		defer hp.act.mu.Unlock()
		pr, ok := hp.act.pools["lab/anyloaded-redirect"]
		return ok && pr.swapping && pr.swapTarget == "judge"
	})

	miscDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { miscDone <- anyLoadedRequest(hp.handler, "misc") }()
	select {
	case rec := <-miscDone:
		t.Fatalf("AnyLoaded request returned %d during judge swap; must wait: %s", rec.Code, rec.Body.String())
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	for name, ch := range map[string]chan *httptest.ResponseRecorder{"judge": judgeDone, "misc": miscDone} {
		select {
		case rec := <-ch:
			if rec.Code != http.StatusOK {
				t.Errorf("%s request status = %d, want 200: %s", name, rec.Code, rec.Body.String())
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s request did not complete", name)
		}
	}
	if got := fake.activateCount("judge"); got != 1 {
		t.Errorf("judge activate count = %d, want 1", got)
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0 (redirect must not swap back)", got)
	}
	if got := judgeBackend.calls.Load(); got != 2 {
		t.Errorf("judge calls = %d, want 2", got)
	}
	if got := coderBackend.calls.Load(); got != 0 {
		t.Errorf("coder calls = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedRespectsSwapDelayAgainstIdleIncumbent(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("gemma", modelReadyPhase)
	pool := anyLoadedTestPool("anyloaded-delay", []string{"coder", "judge", "gemma"}, 3*time.Second, 200*time.Millisecond)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-delay")
	start := time.Now()
	rec := anyLoadedRequest(hp.handler, "misc")
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if elapsed < 150*time.Millisecond {
		t.Errorf("request completed in %v; SwapDelay must hold the load behind the idle incumbent", elapsed)
	}
	if coderBackend.calls.Load() != 1 || judgeBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d, want 1/0", coderBackend.calls.Load(), judgeBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
}

func TestProxyPoolAnyLoadedPinRefusesUnlistedMember(t *testing.T) {
	coderBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setActiveMember("judge", nil)
	pool := anyLoadedTestPool("anyloaded-pin", []string{"coder", "judge"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder"}, PoolActivationAnyLoaded)},
		DefaultRoute: "coder",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-pin")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After header on pool_pinned 503")
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedCrossPoolServesExistingResident(t *testing.T) {
	aBackend := newFakeBackend(t)
	bBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("b", modelReadyPhase)
	poolA := anyLoadedTestPool("pool-a", []string{"a"}, 2*time.Second, 0)
	poolB := anyLoadedTestPool("pool-b", []string{"b"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "a", Tier: "local", Address: aBackend.URL(), InferenceService: "a", Pool: poolA("a")},
			{Name: "b", Tier: "local", Address: bBackend.URL(), InferenceService: "b", Pool: poolB("b")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"a", "b"}, PoolActivationAnyLoaded)},
		DefaultRoute: "a",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-crosspool")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if aBackend.calls.Load() != 0 || bBackend.calls.Load() != 1 {
		t.Errorf("calls a=%d b=%d, want 0/1", aBackend.calls.Load(), bBackend.calls.Load())
	}
	if got := fake.activateCount("a"); got != 0 {
		t.Errorf("a activate count = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedWeightedServesResident(t *testing.T) {
	aBackend := newFakeBackend(t)
	bBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("a", modelReadyPhase)
	poolA := anyLoadedTestPool("pool-wa", []string{"a"}, 2*time.Second, 0)
	poolB := anyLoadedTestPool("pool-wb", []string{"b"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "a", Tier: "local", Address: aBackend.URL(), InferenceService: "a", Pool: poolA("a")},
			{Name: "b", Tier: "local", Address: bBackend.URL(), InferenceService: "b", Pool: poolB("b")},
		},
		Rules: []Rule{{
			Name:  "misc",
			Match: RuleMatch{Models: []string{"misc"}},
			Route: RuleRoute{Backends: []string{"a", "b"}, Strategy: "weighted", PoolActivation: PoolActivationAnyLoaded},
		}},
		DefaultRoute: "a",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-weighted")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if aBackend.calls.Load() != 1 || bBackend.calls.Load() != 0 {
		t.Errorf("calls a=%d b=%d, want 1/0", aBackend.calls.Load(), bBackend.calls.Load())
	}
	if got := fake.activateCount("a") + fake.activateCount("b"); got != 0 {
		t.Errorf("activate count = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedWeightedLoadsWhenNoneResident(t *testing.T) {
	aBackend := newFakeBackend(t)
	bBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	poolA := anyLoadedTestPool("pool-wla", []string{"a"}, 3*time.Second, 0)
	poolB := anyLoadedTestPool("pool-wlb", []string{"b"}, 3*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "a", Tier: "local", Address: aBackend.URL(), InferenceService: "a", Pool: poolA("a")},
			{Name: "b", Tier: "local", Address: bBackend.URL(), InferenceService: "b", Pool: poolB("b")},
		},
		Rules: []Rule{{
			Name:  "misc",
			Match: RuleMatch{Models: []string{"misc"}},
			Route: RuleRoute{Backends: []string{"a", "b"}, Strategy: "weighted", PoolActivation: PoolActivationAnyLoaded},
		}},
		DefaultRoute: "a",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-weighted-load")
	hp.proxy.randN = func(n int64) int64 { return 0 }
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if aBackend.calls.Load() != 1 || bBackend.calls.Load() != 0 {
		t.Errorf("calls a=%d b=%d, want 1/0", aBackend.calls.Load(), bBackend.calls.Load())
	}
	if got := fake.activateCount("a"); got != 1 {
		t.Errorf("a activate count = %d, want 1", got)
	}
	if got := fake.activateCount("b"); got != 0 {
		t.Errorf("b activate count = %d, want 0", got)
	}
}

func TestProxyPoolAnyLoadedShadowSkipsUnloadedPrimary(t *testing.T) {
	coderBackend := newFakeBackend(t)
	cloudBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	pool := anyLoadedTestPool("anyloaded-shadow", []string{"coder"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "cloud", Tier: "local", Address: cloudBackend.URL(), InferenceService: "cloud"},
		},
		Rules: []Rule{{
			Name:  "misc",
			Match: RuleMatch{Models: []string{"misc"}},
			Route: RuleRoute{Backends: []string{"coder", "cloud"}, Strategy: "shadow", PoolActivation: PoolActivationAnyLoaded},
		}},
		DefaultRoute: "cloud",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-shadow")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if cloudBackend.calls.Load() != 1 || coderBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d cloud=%d, want 0/1", coderBackend.calls.Load(), cloudBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
}

func TestProxyAnyLoadedRetryParityWithWait(t *testing.T) {
	dialCounts := make([]int, 0, 2)
	for _, mode := range []string{PoolActivationWait, PoolActivationAnyLoaded} {
		rb := newReviveBackend(t)
		fmc := newFakeMemberController()
		fmc.setPhase("coder", modelReadyPhase)
		judgeFB := newFakeBackend(t)
		cfg := issue2579Config(false, rb.url(), judgeFB.URL(), 10*time.Second)
		cfg.Rules = []Rule{{
			Name:  "misc",
			Match: RuleMatch{Models: []string{"misc"}},
			Route: RuleRoute{Backends: []string{"coder", "judge"}, PoolActivation: mode},
		}}
		r := newIssue2647Router(t, fmc, cfg, rb, func(_ string, n, _ int) {
			if n == 3 {
				rb.start()
			}
		})
		res := <-r.send(t.Context(), "misc", "coder")
		if res.code != http.StatusOK {
			t.Fatalf("mode %s: status = %d (%s), want 200", mode, res.code, strings.TrimSpace(res.body))
		}
		if got := rb.calls.Load(); got != 1 {
			t.Errorf("mode %s: coder calls = %d, want 1", mode, got)
		}
		if got := judgeFB.calls.Load(); got != 0 {
			t.Errorf("mode %s: judge calls = %d, want 0", mode, got)
		}
		dialCounts = append(dialCounts, r.dials.count())
	}
	if dialCounts[0] != dialCounts[1] {
		t.Errorf("dial counts Wait=%d AnyLoaded=%d, want equal", dialCounts[0], dialCounts[1])
	}
}

func TestProxyPoolAnyLoadedDocsExample(t *testing.T) {
	backends := map[string]*fakeBackend{
		"model-a": newFakeBackend(t),
		"model-b": newFakeBackend(t),
		"model-c": newFakeBackend(t),
	}
	fake := newFakeMemberController()
	fake.setPhase("model-c", modelReadyPhase)
	members := []string{"model-a", "model-b", "model-c"}
	pool := anyLoadedTestPool("anyloaded-docs", members, 2*time.Second, 0)
	wireBackends := make([]Backend, 0, len(members))
	for _, name := range members {
		wireBackends = append(wireBackends, Backend{
			Name:             name,
			Tier:             "local",
			Address:          backends[name].URL(),
			InferenceService: name,
			Pool:             pool(name),
		})
	}
	cfg := &Config{
		Backends: wireBackends,
		Rules: []Rule{{
			Name:  "misc",
			Match: RuleMatch{Models: []string{"misc"}},
			Route: RuleRoute{Backends: []string{"model-a", "model-b", "model-c"}, PoolActivation: PoolActivationAnyLoaded},
		}},
		DefaultRoute: "model-c",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "r-anyloaded-docs")
	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if backends["model-c"].calls.Load() != 1 {
		t.Errorf("model-c calls = %d, want 1", backends["model-c"].calls.Load())
	}
	if backends["model-a"].calls.Load() != 0 || backends["model-b"].calls.Load() != 0 {
		t.Errorf("model-a/model-b calls = %d/%d, want 0/0",
			backends["model-a"].calls.Load(), backends["model-b"].calls.Load())
	}
	if got := fake.activateCount("model-a") + fake.activateCount("model-b"); got != 0 {
		t.Errorf("model-a/model-b activate count = %d, want 0", got)
	}
	if got := backends["model-c"].LastModel(); got != "model-c" {
		t.Errorf("model-c received model %q, want model-c", got)
	}
}
