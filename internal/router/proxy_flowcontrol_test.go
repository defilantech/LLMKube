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
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

// flowTestBackend is a fake upstream that records request ids (X-Test-Id) in
// arrival order and can hold chosen ids open until released.
type flowTestBackend struct {
	srv     *httptest.Server
	mu      sync.Mutex
	arrived []string
	holdIDs map[string]bool
	holdCh  chan struct{}
	once    sync.Once
}

func newFlowTestBackend(t *testing.T, holdIDs ...string) *flowTestBackend {
	t.Helper()
	b := &flowTestBackend{holdIDs: map[string]bool{}, holdCh: make(chan struct{})}
	for _, id := range holdIDs {
		b.holdIDs[id] = true
	}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Test-Id")
		_, _ = io.Copy(io.Discard, r.Body)
		b.mu.Lock()
		b.arrived = append(b.arrived, id)
		hold := b.holdIDs[id]
		b.mu.Unlock()
		if id == "stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if hold {
			select {
			case <-b.holdCh:
			case <-r.Context().Done():
				return
			}
		}
		if id == "stream" {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		body := `{"choices":[{"message":{"content":"hi"}}]}`
		if id == "warm" {
			body = `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(func() {
		b.release()
		b.srv.Close()
	})
	return b
}

func (b *flowTestBackend) release() {
	b.once.Do(func() { close(b.holdCh) })
}

func (b *flowTestBackend) waitArrived(t *testing.T) {
	t.Helper()
	b.waitArrivedID(t, "hold")
}

func (b *flowTestBackend) waitArrivedID(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		b.mu.Lock()
		for _, got := range b.arrived {
			if got == id {
				b.mu.Unlock()
				return
			}
		}
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("backend never received request %q", id)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (b *flowTestBackend) arrivedIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.arrived...)
}

type flowResult struct {
	id         string
	status     int
	retryAfter string
	body       string
	err        error
}

func startFlowRequest(ctx context.Context, url, id string, headers map[string]string) <-chan flowResult {
	ch := make(chan flowResult, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions",
			strings.NewReader(`{"model":"m","stream":false}`))
		if err != nil {
			ch <- flowResult{id: id, err: err}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if id != "" {
			req.Header.Set("X-Test-Id", id)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- flowResult{id: id, err: err}
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ch <- flowResult{
			id:         id,
			status:     resp.StatusCode,
			retryAfter: resp.Header.Get("Retry-After"),
			body:       string(body),
		}
	}()
	return ch
}

func awaitFlow(t *testing.T, ch <-chan flowResult, name string) flowResult {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s: request error: %v", name, res.err)
		}
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no response within 5s", name)
		return flowResult{}
	}
}

func newFlowProxy(t *testing.T, cfg *Config, routerName string) (*httptest.Server, *Proxy, *auditLog) {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg: %v", err)
	}
	logs := &auditLog{}
	p := NewProxy(cfg, slog.New(slog.NewTextHandler(logs, nil)), WithRouterName(routerName))
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv, p, logs
}

func waitFlowDepth(t *testing.T, router, priority string, want float64) {
	t.Helper()
	const backend = "b"
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := testutil.ToFloat64(prommetrics.RouterFlowControlQueueDepth.WithLabelValues(router, backend, priority))
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue depth %s/%s/%s = %v, want %v", router, backend, priority, got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitAuditContains(t *testing.T, logs *auditLog, sub string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		logs.mu.Lock()
		out := logs.buf.String()
		logs.mu.Unlock()
		if strings.Contains(out, sub) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit log never contained %q:\n%s", sub, out)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func flowControlConfigFor(addr string, fc *FlowControl, rules ...Rule) *Config {
	cfg := &Config{
		Backends:     []Backend{{Name: "b", Tier: "local", Address: addr}},
		DefaultRoute: "b",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl:    fc,
		},
	}
	cfg.Rules = rules
	return cfg
}

func boundedFlow(maxWait time.Duration, maxQueue int32) *FlowControl {
	return &FlowControl{
		MaxWait:  maxWait,
		Backends: []FlowBackend{{Name: "b", MaxConcurrent: 1, MaxQueueDepth: maxQueue}},
	}
}

func TestFlowControlInteractiveSkipsQueuedBatch(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-skip"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 4),
		Rule{
			Name:     "batch-jobs",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "batch"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityBatch,
		},
	)
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	batch := startFlowRequest(context.Background(), srv.URL, "batch", map[string]string{"X-Job-Class": "batch"})
	waitFlowDepth(t, routerName, FlowPriorityBatch, 1)
	interactive := startFlowRequest(context.Background(), srv.URL, "interactive", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, interactive, "interactive"); res.status != http.StatusOK {
		t.Fatalf("interactive status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, batch, "batch"); res.status != http.StatusOK {
		t.Fatalf("batch status = %d, want 200", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"hold", "interactive", "batch"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlFairShareAcrossTenants(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-fair"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 8))
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)

	rest := make([]<-chan flowResult, 0, 6)
	for _, id := range []string{"a1", "a2", "a3", "a4"} {
		rest = append(rest, startFlowRequest(context.Background(), srv.URL, id,
			map[string]string{"X-LLMKube-Team": "team-a"}))
	}
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 4)
	for _, id := range []string{"b1", "b2"} {
		rest = append(rest, startFlowRequest(context.Background(), srv.URL, id,
			map[string]string{"X-LLMKube-Team": "team-b"}))
	}
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 6)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	for _, ch := range rest {
		if res := awaitFlow(t, ch, "tenant request"); res.status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", res.id, res.status)
		}
	}

	var teams []string
	for _, id := range be.arrivedIDs() {
		if id == "hold" {
			continue
		}
		teams = append(teams, id[:1])
	}
	want := []string{"a", "b", "a", "b", "a", "a"}
	if strings.Join(teams, ",") != strings.Join(want, ",") {
		t.Fatalf("dispatch tenant order = %v, want %v", teams, want)
	}
}

func TestFlowControlQueueFullShedsBatchAdmitsCritical(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-shed"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 1),
		Rule{
			Name:     "batch",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "batch"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityBatch,
		},
		Rule{
			Name:     "critical",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "critical"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityCritical,
		},
	)
	srv, _, logs := newFlowProxy(t, cfg, routerName)

	shedFull := prommetrics.RouterFlowControlShedTotal.WithLabelValues(routerName, "b", FlowPriorityBatch, "", flowReasonQueueFull)
	shedEvicted := prommetrics.RouterFlowControlShedTotal.WithLabelValues(routerName, "b", FlowPriorityBatch, "", flowReasonEvicted)
	beforeFull := testutil.ToFloat64(shedFull)
	beforeEvicted := testutil.ToFloat64(shedEvicted)
	outcomeShed := prommetrics.RouterRequestsTotal.WithLabelValues(routerName, "batch", "b", "", flowControlShedOutcome)
	beforeOutcomeShed := testutil.ToFloat64(outcomeShed)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)

	b1 := startFlowRequest(context.Background(), srv.URL, "b1", map[string]string{"X-Job-Class": "batch"})
	waitFlowDepth(t, routerName, FlowPriorityBatch, 1)

	b2 := startFlowRequest(context.Background(), srv.URL, "b2", map[string]string{"X-Job-Class": "batch"})
	res := awaitFlow(t, b2, "b2")
	if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("b2 = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}
	if !strings.Contains(res.body, "flow control") {
		t.Errorf("b2 body = %q, want flow control message", res.body)
	}
	if got := testutil.ToFloat64(shedFull) - beforeFull; got != 1 {
		t.Errorf("shed_total{batch,queue_full} grew by %v, want 1", got)
	}
	if got := testutil.ToFloat64(outcomeShed) - beforeOutcomeShed; got != 1 {
		t.Errorf("requests_total{outcome=flow_control_shed} grew by %v, want 1", got)
	}
	waitAuditContains(t, logs, "outcome=flow_control_shed")
	waitAuditContains(t, logs, "flowReason=queue_full")
	waitAuditContains(t, logs, "flowBackend=b")

	critical := startFlowRequest(context.Background(), srv.URL, "critical", map[string]string{"X-Job-Class": "critical"})
	res = awaitFlow(t, b1, "b1")
	if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("evicted b1 = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}
	if got := testutil.ToFloat64(shedEvicted) - beforeEvicted; got != 1 {
		t.Errorf("shed_total{batch,evicted} grew by %v, want 1", got)
	}
	if got := testutil.ToFloat64(outcomeShed) - beforeOutcomeShed; got != 2 {
		t.Errorf("requests_total{outcome=flow_control_shed} grew by %v, want 2", got)
	}
	waitFlowDepth(t, routerName, FlowPriorityCritical, 1)
	waitFlowDepth(t, routerName, FlowPriorityBatch, 0)
	waitAuditContains(t, logs, "flowReason=evicted")

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, critical, "critical"); res.status != http.StatusOK {
		t.Fatalf("critical status = %d, want 200", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"hold", "critical"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlWaitBudgetTimeout(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-timeout"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(150*time.Millisecond, 2))
	srv, _, logs := newFlowProxy(t, cfg, routerName)

	shedTimeout := prommetrics.RouterFlowControlShedTotal.WithLabelValues(routerName, "b", FlowPriorityInteractive, "", flowReasonTimeout)
	beforeTimeout := testutil.ToFloat64(shedTimeout)
	beforeCount, _ := histCountSum(t, prommetrics.RouterFlowControlWaitSeconds, routerName, "b", FlowPriorityInteractive)
	outcomeTimeout := prommetrics.RouterRequestsTotal.WithLabelValues(routerName, "", "b", "", flowControlTimeoutOutcome)
	beforeOutcomeTimeout := testutil.ToFloat64(outcomeTimeout)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	queued := startFlowRequest(context.Background(), srv.URL, "queued", nil)

	res := awaitFlow(t, queued, "queued")
	if res.status != http.StatusServiceUnavailable || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("queued = %d Retry-After %q, want 503 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}
	if !strings.Contains(res.body, "wait budget") {
		t.Errorf("timeout body = %q, want wait budget message", res.body)
	}
	if got := testutil.ToFloat64(shedTimeout) - beforeTimeout; got != 1 {
		t.Errorf("shed_total{interactive,timeout} grew by %v, want 1", got)
	}
	if got := testutil.ToFloat64(outcomeTimeout) - beforeOutcomeTimeout; got != 1 {
		t.Errorf("requests_total{outcome=flow_control_timeout} grew by %v, want 1", got)
	}
	afterCount, _ := histCountSum(t, prommetrics.RouterFlowControlWaitSeconds, routerName, "b", FlowPriorityInteractive)
	if afterCount-beforeCount != 1 {
		t.Errorf("wait histogram count grew by %d, want 1", afterCount-beforeCount)
	}
	waitAuditContains(t, logs, "outcome=flow_control_timeout")
	waitAuditContains(t, logs, "flowReason=timeout")
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 0)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlTierWaitOverride(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-tierwait"
	fc := boundedFlow(5*time.Second, 2)
	fc.Tiers = []FlowTier{{Name: FlowPriorityBackground, MaxWait: 120 * time.Millisecond}}
	cfg := flowControlConfigFor(be.srv.URL, fc,
		Rule{
			Name:     "background",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "background"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityBackground,
		},
	)
	srv, _, logs := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	queued := startFlowRequest(context.Background(), srv.URL, "bg", map[string]string{"X-Job-Class": "background"})

	start := time.Now()
	res := awaitFlow(t, queued, "background")
	if res.status != http.StatusServiceUnavailable {
		t.Fatalf("background status = %d, want 503 timeout", res.status)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("background wait = %s, want tier override ~120ms", elapsed)
	}
	waitAuditContains(t, logs, "flowPriority=background")
	waitAuditContains(t, logs, "flowReason=timeout")

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlTierWaitInheritsPolicy(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-tierinherit"
	fc := boundedFlow(150*time.Millisecond, 2)
	fc.Tiers = []FlowTier{{Name: FlowPriorityBackground}}
	cfg := flowControlConfigFor(be.srv.URL, fc,
		Rule{
			Name:     "background",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "background"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityBackground,
		},
	)
	srv, _, logs := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	queued := startFlowRequest(context.Background(), srv.URL, "bg", map[string]string{"X-Job-Class": "background"})

	start := time.Now()
	res := awaitFlow(t, queued, "background")
	elapsed := time.Since(start)
	if res.status != http.StatusServiceUnavailable {
		t.Fatalf("background status = %d, want 503 timeout", res.status)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("inherited wait = %s, want policy maxWait ~150ms", elapsed)
	}
	waitAuditContains(t, logs, "flowPriority=background")
	waitAuditContains(t, logs, "flowReason=timeout")

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlClientCancelWhileQueued(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-cancel"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 2))
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancelled := startFlowRequest(ctx, srv.URL, "cancelme", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)
	cancel()
	select {
	case res := <-cancelled:
		if res.err == nil {
			t.Fatalf("cancelled request returned status %d, want client error", res.status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled request did not return")
	}
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 0)

	second := startFlowRequest(context.Background(), srv.URL, "second", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, second, "second"); res.status != http.StatusOK {
		t.Fatalf("second status = %d, want 200", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"hold", "second"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlSpoofedPriorityHeaderIgnored(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-spoof"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 1))
	srv, _, logs := newFlowProxy(t, cfg, routerName)

	shedFull := prommetrics.RouterFlowControlShedTotal.WithLabelValues(routerName, "b", FlowPriorityInteractive, "team-m", flowReasonQueueFull)
	beforeFull := testutil.ToFloat64(shedFull)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	first := startFlowRequest(context.Background(), srv.URL, "first", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	spoof := startFlowRequest(context.Background(), srv.URL, "spoof", map[string]string{
		"X-LLMKube-Priority": "critical",
		"X-LLMKube-Team":     "team-m",
	})
	res := awaitFlow(t, spoof, "spoof")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("spoof status = %d, want 429 (spoofed critical cannot evict equal interactive)", res.status)
	}
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)
	if got := testutil.ToFloat64(shedFull) - beforeFull; got != 1 {
		t.Errorf("shed_total{interactive,team-m,queue_full} grew by %v, want 1", got)
	}
	waitAuditContains(t, logs, "flowPriority=interactive")
	waitAuditContains(t, logs, "flowTenant=team-m")
	waitAuditContains(t, logs, "flowBackend=b")

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, first, "first"); res.status != http.StatusOK {
		t.Fatalf("first status = %d, want 200", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"hold", "first"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlPriorityHeaderExplicitOptIn(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-optin"
	fc := boundedFlow(5*time.Second, 1)
	fc.PriorityHeader = "X-LLMKube-Priority"
	cfg := flowControlConfigFor(be.srv.URL, fc)
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	first := startFlowRequest(context.Background(), srv.URL, "first", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	crit := startFlowRequest(context.Background(), srv.URL, "crit", map[string]string{"X-LLMKube-Priority": "critical"})
	res := awaitFlow(t, first, "first")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("first status = %d, want 429 (evicted for critical)", res.status)
	}
	waitFlowDepth(t, routerName, FlowPriorityCritical, 1)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, crit, "crit"); res.status != http.StatusOK {
		t.Fatalf("crit status = %d, want 200", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"hold", "crit"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlRulePriorityWinsOverHeader(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-precedence"
	fc := boundedFlow(5*time.Second, 1)
	fc.PriorityHeader = "X-LLMKube-Priority"
	cfg := flowControlConfigFor(be.srv.URL, fc,
		Rule{
			Name:     "batch",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "batch"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityBatch,
		},
	)
	srv, _, logs := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	i1 := startFlowRequest(context.Background(), srv.URL, "i1", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	rb := startFlowRequest(context.Background(), srv.URL, "rb", map[string]string{
		"X-Job-Class":        "batch",
		"X-LLMKube-Priority": "critical",
	})
	res := awaitFlow(t, rb, "rb")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("rb status = %d, want 429 (rule priority batch wins over spoofed header)", res.status)
	}
	waitAuditContains(t, logs, "flowPriority=batch")
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, i1, "i1"); res.status != http.StatusOK {
		t.Fatalf("i1 status = %d, want 200", res.status)
	}
}

func TestFlowControlInvalidPriorityHeaderValueIgnored(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-invalidhdr"
	fc := boundedFlow(5*time.Second, 1)
	fc.PriorityHeader = "X-LLMKube-Priority"
	cfg := flowControlConfigFor(be.srv.URL, fc)
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	i1 := startFlowRequest(context.Background(), srv.URL, "i1", nil)
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	inv := startFlowRequest(context.Background(), srv.URL, "inv", map[string]string{"X-LLMKube-Priority": "superuser"})
	res := awaitFlow(t, inv, "inv")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("invalid header status = %d, want 429 fallback to interactive", res.status)
	}
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, i1, "i1"); res.status != http.StatusOK {
		t.Fatalf("i1 status = %d, want 200", res.status)
	}
}

func TestFlowControlDefaultInteractive(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-default"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 1),
		Rule{
			Name:     "background",
			Match:    RuleMatch{Headers: map[string]string{"X-Job-Class": "background"}},
			Route:    RuleRoute{Backends: []string{"b"}},
			Priority: FlowPriorityBackground,
		},
	)
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	bg := startFlowRequest(context.Background(), srv.URL, "bg", map[string]string{"X-Job-Class": "background"})
	waitFlowDepth(t, routerName, FlowPriorityBackground, 1)

	plain := startFlowRequest(context.Background(), srv.URL, "plain", nil)
	res := awaitFlow(t, bg, "bg")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("bg status = %d, want 429 evicted by default interactive", res.status)
	}
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 1)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, plain, "plain"); res.status != http.StatusOK {
		t.Fatalf("plain status = %d, want 200", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"hold", "plain"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlQueueCapacityZeroImmediateShed(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-cap0"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 0))
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	beforeCount, _ := histCountSum(t, prommetrics.RouterFlowControlWaitSeconds, routerName, "b", FlowPriorityInteractive)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	second := startFlowRequest(context.Background(), srv.URL, "second", nil)
	res := awaitFlow(t, second, "second")
	if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("second = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}
	afterCount, _ := histCountSum(t, prommetrics.RouterFlowControlWaitSeconds, routerName, "b", FlowPriorityInteractive)
	if afterCount != beforeCount {
		t.Errorf("immediate shed observed %d wait samples, want 0", afterCount-beforeCount)
	}

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlRejectionNoFallback(t *testing.T) {
	b1 := newFlowTestBackend(t, "hold")
	b2 := newFlowTestBackend(t)
	routerName := "fc-nofallback"
	cfg := &Config{
		Backends: []Backend{
			{Name: "b1", Tier: "local", Address: b1.srv.URL},
			{Name: "b2", Tier: "local", Address: b2.srv.URL},
		},
		Rules: []Rule{{Name: "r", Route: RuleRoute{Backends: []string{"b1", "b2"}}}},
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait:  time.Second,
				Backends: []FlowBackend{{Name: "b1", MaxConcurrent: 1, MaxQueueDepth: 0}},
			},
		},
	}
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	b1.waitArrived(t)
	second := startFlowRequest(context.Background(), srv.URL, "second", nil)
	res := awaitFlow(t, second, "second")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429", res.status)
	}
	if got := b2.arrivedIDs(); len(got) != 0 {
		t.Fatalf("fallback backend b2 was contacted after flow rejection: %v", got)
	}

	b1.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlBudgetExhaustedPrecedesShed(t *testing.T) {
	be := newFlowTestBackend(t, "hold")
	routerName := "fc-budget"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 2))
	cfg.Policy.Budgets = []Budget{{
		Name:      "tokens",
		Scope:     BudgetScopeRouter,
		Window:    time.Minute,
		MaxTokens: 1,
	}}
	srv, p, logs := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", nil)
	be.waitArrived(t)
	p.budgets.Charge([]string{"router"}, 2, 0)

	blocked := startFlowRequest(context.Background(), srv.URL, "blocked", nil)
	res := awaitFlow(t, blocked, "blocked")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("blocked status = %d, want 429 budget_exceeded", res.status)
	}
	if !strings.Contains(res.body, "budget exhausted") {
		t.Errorf("blocked body = %q, want budget exhausted message, not flow control", res.body)
	}
	waitAuditContains(t, logs, "outcome=budget_exceeded")
	waitFlowDepth(t, routerName, FlowPriorityInteractive, 0)

	be.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlSlotReleasedOnStreamClose(t *testing.T) {
	be := newFlowTestBackend(t, "stream")
	routerName := "fc-stream"
	cfg := flowControlConfigFor(be.srv.URL, boundedFlow(5*time.Second, 0))
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Id", "stream")
	streamResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer func() { _ = streamResp.Body.Close() }()

	// While the upstream stream is still open the slot is held, so a
	// concurrent request is shed immediately.
	second := startFlowRequest(context.Background(), srv.URL, "second", nil)
	res := awaitFlow(t, second, "second")
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429 while stream holds the slot", res.status)
	}

	be.release()
	_, _ = io.Copy(io.Discard, streamResp.Body)
	_ = streamResp.Body.Close()

	after := startFlowRequest(context.Background(), srv.URL, "after", nil)
	if res := awaitFlow(t, after, "after"); res.status != http.StatusOK {
		t.Fatalf("after status = %d, want 200 once stream released the slot", res.status)
	}
	got := be.arrivedIDs()
	want := []string{"stream", "after"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backend arrival order = %v, want %v", got, want)
	}
}

func TestFlowControlPerBackendIsolation(t *testing.T) {
	b1 := newFlowTestBackend(t, "hold")
	b2 := newFlowTestBackend(t)
	routerName := "fc-isolation"
	cfg := &Config{
		Backends: []Backend{
			{Name: "b1", Tier: "local", Address: b1.srv.URL},
			{Name: "b2", Tier: "local", Address: b2.srv.URL},
		},
		Rules: []Rule{
			{Name: "to-b1", Match: RuleMatch{Headers: map[string]string{"X-Target": "b1"}}, Route: RuleRoute{Backends: []string{"b1"}}},
			{Name: "to-b2", Match: RuleMatch{Headers: map[string]string{"X-Target": "b2"}}, Route: RuleRoute{Backends: []string{"b2"}}},
		},
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait: time.Second,
				Backends: []FlowBackend{
					{Name: "b1", MaxConcurrent: 1, MaxQueueDepth: 0},
					{Name: "b2", MaxConcurrent: 1, MaxQueueDepth: 0},
				},
			},
		},
	}
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", map[string]string{"X-Target": "b1"})
	b1.waitArrived(t)
	b1req := startFlowRequest(context.Background(), srv.URL, "b1req", map[string]string{"X-Target": "b1"})
	if res := awaitFlow(t, b1req, "b1req"); res.status != http.StatusTooManyRequests {
		t.Fatalf("b1req status = %d, want 429", res.status)
	}
	b2req := startFlowRequest(context.Background(), srv.URL, "b2req", map[string]string{"X-Target": "b2"})
	if res := awaitFlow(t, b2req, "b2req"); res.status != http.StatusOK {
		t.Fatalf("b2req status = %d, want 200 (backend b2 has its own slot)", res.status)
	}
	if got := b2.arrivedIDs(); strings.Join(got, ",") != "b2req" {
		t.Fatalf("b2 arrived = %v, want [b2req]", got)
	}

	b1.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func TestFlowControlUnboundedBackendBypass(t *testing.T) {
	b1 := newFlowTestBackend(t, "hold")
	b2 := newFlowTestBackend(t)
	routerName := "fc-unbounded"
	cfg := &Config{
		Backends: []Backend{
			{Name: "b1", Tier: "local", Address: b1.srv.URL},
			{Name: "b2", Tier: "local", Address: b2.srv.URL},
		},
		Rules: []Rule{
			{Name: "to-b1", Match: RuleMatch{Headers: map[string]string{"X-Target": "b1"}}, Route: RuleRoute{Backends: []string{"b1"}}},
			{Name: "to-b2", Match: RuleMatch{Headers: map[string]string{"X-Target": "b2"}}, Route: RuleRoute{Backends: []string{"b2"}}},
		},
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait:  time.Second,
				Backends: []FlowBackend{{Name: "b1", MaxConcurrent: 1, MaxQueueDepth: 0}},
			},
		},
	}
	srv, _, _ := newFlowProxy(t, cfg, routerName)

	hold := startFlowRequest(context.Background(), srv.URL, "hold", map[string]string{"X-Target": "b1"})
	b1.waitArrived(t)
	// Requests to b2 are not flow-controlled: all succeed while b1 is full.
	chans := make([]<-chan flowResult, 0, 3)
	for _, id := range []string{"u1", "u2", "u3"} {
		chans = append(chans, startFlowRequest(context.Background(), srv.URL, id, map[string]string{"X-Target": "b2"}))
	}
	for _, ch := range chans {
		if res := awaitFlow(t, ch, "unbounded"); res.status != http.StatusOK {
			t.Fatalf("unbounded request status = %d, want 200", res.status)
		}
	}

	b1.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
}

func startAnyLoadedFlowServer(t *testing.T, hp *anyLoadedProxy) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(hp.handler)
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

func waitFlowDepthFor(t *testing.T, router, backend, priority string, want float64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := testutil.ToFloat64(prommetrics.RouterFlowControlQueueDepth.WithLabelValues(router, backend, priority))
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue depth %s/%s/%s = %v, want %v", router, backend, priority, got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func flowBackendCounts(p *Proxy, name string) (active, queued int) {
	if p.flow == nil {
		return 0, 0
	}
	b := p.flow.backends[name]
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active, b.queued
}

func anyLoadedRuntimeCounts(hp *anyLoadedProxy, poolName, member string) (inflight, waiting int) {
	hp.act.mu.Lock()
	defer hp.act.mu.Unlock()
	pr := hp.act.pools["lab/"+poolName]
	if pr == nil {
		return 0, 0
	}
	return pr.inflight[member], pr.waiting[member]
}

func waitAnyLoadedFlowState(t *testing.T, hp *anyLoadedProxy, poolName string, wantInflight, wantFlowActive int) {
	t.Helper()
	const (
		member  = "coder"
		backend = "coder"
	)
	deadline := time.Now().Add(3 * time.Second)
	for {
		inflight, waiting := anyLoadedRuntimeCounts(hp, poolName, member)
		active, queued := flowBackendCounts(hp.proxy, backend)
		if inflight == wantInflight && waiting == 0 && active == wantFlowActive && queued == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pool %s member %s inflight=%d waiting=%d; flow backend %s active=%d queued=%d; want inflight=%d waiting=0 active=%d queued=0",
				poolName, member, inflight, waiting, backend, active, queued, wantInflight, wantFlowActive)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func anyLoadedFlowConfig(poolName, addr string, fc *FlowControl) *Config {
	const member = "coder"
	pool := anyLoadedTestPool(poolName, []string{member}, 2*time.Second, 0)
	return &Config{
		Backends: []Backend{{
			Name: member, Tier: "local", Address: addr,
			InferenceService: member, Pool: pool(member),
		}},
		Rules:        []Rule{anyLoadedRule("flow", []string{"m"}, []string{member}, PoolActivationAnyLoaded)},
		DefaultRoute: member,
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl:    fc,
		},
	}
}

func TestFlowControlAnyLoadedResidentPriorityQueueSheds(t *testing.T) {
	judgeBE := newFlowTestBackend(t, "hold")
	coderBE := newFlowTestBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	pool := anyLoadedTestPool("fc-anyloaded-priority", []string{"coder", "judge"}, 2*time.Second, 0)
	route := RuleRoute{Backends: []string{"coder", "judge"}, PoolActivation: PoolActivationAnyLoaded}
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBE.srv.URL, InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBE.srv.URL, InferenceService: "judge", Pool: pool("judge")},
		},
		Rules: []Rule{
			{Name: "batch", Match: RuleMatch{Headers: map[string]string{"X-Job-Class": "batch"}}, Route: route, Priority: FlowPriorityBatch},
			{Name: "critical", Match: RuleMatch{Headers: map[string]string{"X-Job-Class": "critical"}}, Route: route, Priority: FlowPriorityCritical},
			{Name: "interactive", Match: RuleMatch{Headers: map[string]string{"X-Job-Class": "interactive"}}, Route: route, Priority: FlowPriorityInteractive},
		},
		DefaultRoute: "judge",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait:  5 * time.Second,
				Backends: []FlowBackend{{Name: "judge", MaxConcurrent: 1, MaxQueueDepth: 1}},
			},
		},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "fc-anyloaded-priority")
	srv := startAnyLoadedFlowServer(t, hp)
	routerName := hp.proxy.routerName

	hold := startFlowRequest(context.Background(), srv.URL, "hold", map[string]string{"X-Job-Class": "interactive"})
	judgeBE.waitArrivedID(t, "hold")

	batch1 := startFlowRequest(context.Background(), srv.URL, "batch1", map[string]string{"X-Job-Class": "batch"})
	waitFlowDepthFor(t, routerName, "judge", FlowPriorityBatch, 1)

	batch2 := startFlowRequest(context.Background(), srv.URL, "batch2", map[string]string{"X-Job-Class": "batch"})
	res := awaitFlow(t, batch2, "batch2")
	if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("batch2 = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}

	critical := startFlowRequest(context.Background(), srv.URL, "critical", map[string]string{"X-Job-Class": "critical"})
	res = awaitFlow(t, batch1, "batch1")
	if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("evicted batch1 = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}
	waitFlowDepthFor(t, routerName, "judge", FlowPriorityCritical, 1)
	waitFlowDepthFor(t, routerName, "judge", FlowPriorityBatch, 0)

	judgeBE.release()
	if res := awaitFlow(t, hold, "hold"); res.status != http.StatusOK {
		t.Fatalf("hold status = %d, want 200", res.status)
	}
	if res := awaitFlow(t, critical, "critical"); res.status != http.StatusOK {
		t.Fatalf("critical status = %d, want 200", res.status)
	}
	if got := judgeBE.arrivedIDs(); strings.Join(got, ",") != "hold,critical" {
		t.Fatalf("judge arrivals = %v, want [hold critical]", got)
	}
	if got := coderBE.arrivedIDs(); len(got) != 0 {
		t.Fatalf("coder arrivals = %v, want none (non-resident must be skipped)", got)
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
}

func TestFlowControlAnyLoadedSkipsNonResidentBackendQueue(t *testing.T) {
	coderBE := newFakeBackend(t)
	judgeBE := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("judge", modelReadyPhase)
	pool := anyLoadedTestPool("fc-anyloaded-skip", []string{"coder", "judge"}, 2*time.Second, 0)
	routerName := "fc-anyloaded-skip"
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBE.URL(), InferenceService: "coder", Pool: pool("coder")},
			{Name: "judge", Tier: "local", Address: judgeBE.URL(), InferenceService: "judge", Pool: pool("judge")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "judge",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait:  time.Second,
				Backends: []FlowBackend{{Name: "coder", MaxConcurrent: 1, MaxQueueDepth: 0}},
			},
		},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, routerName)
	rel, err := hp.proxy.flow.admit(context.Background(), "coder", FlowPriorityInteractive, "")
	if err != nil {
		t.Fatalf("occupy coder flow slot: %v", err)
	}
	defer rel()

	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if judgeBE.calls.Load() != 1 || coderBE.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d, want 0/1", coderBE.calls.Load(), judgeBE.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 0 {
		t.Errorf("coder activate count = %d, want 0", got)
	}
	active, queued := flowBackendCounts(hp.proxy, "coder")
	if active != 1 || queued != 0 {
		t.Errorf("coder flow active=%d queued=%d, want 1/0 (only the seeded slot)", active, queued)
	}
}

func TestFlowControlAnyLoadedColdPoolLoadReleasesSlots(t *testing.T) {
	t.Run("shed", func(t *testing.T) {
		backend := newFakeBackend(t)
		poolName := "fc-anyloaded-p2-shed"
		routerName := "fc-anyloaded-p2-shed"
		fc := &FlowControl{
			MaxWait:  time.Second,
			Backends: []FlowBackend{{Name: "coder", MaxConcurrent: 1, MaxQueueDepth: 0}},
		}
		hp := newAnyLoadedProxy(t, anyLoadedFlowConfig(poolName, backend.URL(), fc), newFakeMemberController(), routerName)
		srv := startAnyLoadedFlowServer(t, hp)
		rel, err := hp.proxy.flow.admit(context.Background(), "coder", FlowPriorityInteractive, "")
		if err != nil {
			t.Fatalf("occupy coder flow slot: %v", err)
		}
		defer rel()

		res := awaitFlow(t, startFlowRequest(context.Background(), srv.URL, "req", nil), "shed")
		if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
			t.Fatalf("status = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
		}
		if backend.calls.Load() != 0 {
			t.Errorf("backend calls = %d, want 0 on shed", backend.calls.Load())
		}
		waitAnyLoadedFlowState(t, hp, poolName, 0, 1)
		rel()
		waitAnyLoadedFlowState(t, hp, poolName, 0, 0)
	})

	t.Run("timeout", func(t *testing.T) {
		backend := newFakeBackend(t)
		poolName := "fc-anyloaded-p2-timeout"
		routerName := "fc-anyloaded-p2-timeout"
		fc := &FlowControl{
			MaxWait:  150 * time.Millisecond,
			Backends: []FlowBackend{{Name: "coder", MaxConcurrent: 1, MaxQueueDepth: 1}},
		}
		hp := newAnyLoadedProxy(t, anyLoadedFlowConfig(poolName, backend.URL(), fc), newFakeMemberController(), routerName)
		srv := startAnyLoadedFlowServer(t, hp)
		rel, err := hp.proxy.flow.admit(context.Background(), "coder", FlowPriorityInteractive, "")
		if err != nil {
			t.Fatalf("occupy coder flow slot: %v", err)
		}
		defer rel()

		res := awaitFlow(t, startFlowRequest(context.Background(), srv.URL, "req", nil), "timeout")
		if res.status != http.StatusServiceUnavailable || res.retryAfter != flowControlRetryAfterSeconds {
			t.Fatalf("status = %d Retry-After %q, want 503 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
		}
		if backend.calls.Load() != 0 {
			t.Errorf("backend calls = %d, want 0 on timeout", backend.calls.Load())
		}
		waitAnyLoadedFlowState(t, hp, poolName, 0, 1)
		rel()
		waitAnyLoadedFlowState(t, hp, poolName, 0, 0)
	})

	t.Run("5xx", func(t *testing.T) {
		backend := newFakeBackend(t)
		backend.status.Store(http.StatusInternalServerError)
		poolName := "fc-anyloaded-p2-5xx"
		routerName := "fc-anyloaded-p2-5xx"
		fc := &FlowControl{
			MaxWait:  time.Second,
			Backends: []FlowBackend{{Name: "coder", MaxConcurrent: 1, MaxQueueDepth: 0}},
		}
		hp := newAnyLoadedProxy(t, anyLoadedFlowConfig(poolName, backend.URL(), fc), newFakeMemberController(), routerName)
		srv := startAnyLoadedFlowServer(t, hp)

		res := awaitFlow(t, startFlowRequest(context.Background(), srv.URL, "req", nil), "5xx")
		if res.status != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: %s", res.status, res.body)
		}
		if backend.calls.Load() != 1 {
			t.Errorf("backend calls = %d, want 1", backend.calls.Load())
		}
		waitAnyLoadedFlowState(t, hp, poolName, 0, 0)
	})

	t.Run("close", func(t *testing.T) {
		backend := newFlowTestBackend(t, "stream")
		poolName := "fc-anyloaded-p2-close"
		routerName := "fc-anyloaded-p2-close"
		fc := &FlowControl{
			MaxWait:  time.Second,
			Backends: []FlowBackend{{Name: "coder", MaxConcurrent: 1, MaxQueueDepth: 0}},
		}
		hp := newAnyLoadedProxy(t, anyLoadedFlowConfig(poolName, backend.srv.URL, fc), newFakeMemberController(), routerName)
		srv := startAnyLoadedFlowServer(t, hp)

		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"m","stream":true}`))
		if err != nil {
			t.Fatalf("stream request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Id", "stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("stream request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		backend.waitArrivedID(t, "stream")
		waitAnyLoadedFlowState(t, hp, poolName, 1, 1)

		backend.release()
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		waitAnyLoadedFlowState(t, hp, poolName, 0, 0)
	})
}

func TestFlowControlAnyLoadedRejectionNoFallback(t *testing.T) {
	backendA := newFakeBackend(t)
	backendB := newFakeBackend(t)
	fake := newFakeMemberController()
	fake.setPhase("a", modelReadyPhase)
	fake.setPhase("b", modelReadyPhase)
	pool := anyLoadedTestPool("fc-anyloaded-nofallback", []string{"a", "b"}, 2*time.Second, 0)
	cfg := &Config{
		Backends: []Backend{
			{Name: "a", Tier: "local", Address: backendA.URL(), InferenceService: "a", Pool: pool("a")},
			{Name: "b", Tier: "local", Address: backendB.URL(), InferenceService: "b", Pool: pool("b")},
		},
		Rules:        []Rule{anyLoadedRule("misc", []string{"misc"}, []string{"a", "b"}, PoolActivationAnyLoaded)},
		DefaultRoute: "b",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait:  time.Second,
				Backends: []FlowBackend{{Name: "a", MaxConcurrent: 1, MaxQueueDepth: 0}},
			},
		},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "fc-anyloaded-nofallback")
	rel, err := hp.proxy.flow.admit(context.Background(), "a", FlowPriorityInteractive, "")
	if err != nil {
		t.Fatalf("occupy a flow slot: %v", err)
	}
	defer rel()

	rec := anyLoadedRequest(hp.handler, "misc")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != flowControlRetryAfterSeconds {
		t.Fatalf("Retry-After = %q, want %q", got, flowControlRetryAfterSeconds)
	}
	if backendB.calls.Load() != 0 || backendA.calls.Load() != 0 {
		t.Errorf("calls a=%d b=%d, want 0/0 after flow rejection", backendA.calls.Load(), backendB.calls.Load())
	}
}

func TestFlowControlAnyLoadedPass2RejectionNoFallback(t *testing.T) {
	coderBackend := newFakeBackend(t)
	judgeBackend := newFakeBackend(t)
	fake := newFakeMemberController()
	poolCoder := anyLoadedTestPool("fc-anyloaded-p2-nofallback-a", []string{"coder"}, 2*time.Second, 0)
	poolJudge := anyLoadedTestPool("fc-anyloaded-p2-nofallback-b", []string{"judge"}, 2*time.Second, 0)
	poolName := "fc-anyloaded-p2-nofallback-a"
	cfg := &Config{
		Backends: []Backend{
			{Name: "coder", Tier: "local", Address: coderBackend.URL(), InferenceService: "coder", Pool: poolCoder("coder")},
			{Name: "judge", Tier: "local", Address: judgeBackend.URL(), InferenceService: "judge", Pool: poolJudge("judge")},
		},
		Rules:        []Rule{anyLoadedRule("flow", []string{"m"}, []string{"coder", "judge"}, PoolActivationAnyLoaded)},
		DefaultRoute: "judge",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
			FlowControl: &FlowControl{
				MaxWait:  time.Second,
				Backends: []FlowBackend{{Name: "coder", MaxConcurrent: 1, MaxQueueDepth: 0}},
			},
		},
	}
	hp := newAnyLoadedProxy(t, cfg, fake, "fc-anyloaded-p2-nofallback")
	srv := startAnyLoadedFlowServer(t, hp)
	rel, err := hp.proxy.flow.admit(context.Background(), "coder", FlowPriorityInteractive, "")
	if err != nil {
		t.Fatalf("occupy coder flow slot: %v", err)
	}
	defer rel()

	res := awaitFlow(t, startFlowRequest(context.Background(), srv.URL, "req", nil), "pass2 shed")
	if res.status != http.StatusTooManyRequests || res.retryAfter != flowControlRetryAfterSeconds {
		t.Fatalf("status = %d Retry-After %q, want 429 Retry-After %q", res.status, res.retryAfter, flowControlRetryAfterSeconds)
	}
	if coderBackend.calls.Load() != 0 || judgeBackend.calls.Load() != 0 {
		t.Errorf("calls coder=%d judge=%d, want 0/0 after pass-2 rejection", coderBackend.calls.Load(), judgeBackend.calls.Load())
	}
	if got := fake.activateCount("coder"); got != 1 {
		t.Errorf("coder activate count = %d, want 1", got)
	}
	if got := fake.activateCount("judge"); got != 0 {
		t.Errorf("judge activate count = %d, want 0 (later skipped pool must not activate)", got)
	}
	waitAnyLoadedFlowState(t, hp, poolName, 0, 1)
	rel()
	waitAnyLoadedFlowState(t, hp, poolName, 0, 0)
}
