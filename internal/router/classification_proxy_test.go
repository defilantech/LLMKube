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
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/defilantech/llmkube/api/guardrails/v1/guardrailstest"
	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type classificationHarness struct {
	t        *testing.T
	local    *fakeBackend
	cloud    *fakeBackend
	cfg      *Config
	proxy    *Proxy
	handler  http.Handler
	logs     *syncBuffer
	routerNm string
}

func classifyConfig(local, cloud *fakeBackend, policy ClassificationPolicy) *Config {
	return &Config{
		Backends: []Backend{
			{Name: "local", Tier: "local", Address: local.URL()},
			{Name: "cloud", Tier: "cloud", Address: cloud.URL(), Provider: "openai", Model: "gpt"},
		},
		Rules: []Rule{
			{
				Name:       "sensitive-local",
				Match:      RuleMatch{DataClassification: []string{"pii", "phi", "secret"}},
				Route:      RuleRoute{Backends: []string{"local"}},
				FailClosed: true,
			},
			{
				Name:  "public-cloud",
				Match: RuleMatch{DataClassification: []string{"public"}},
				Route: RuleRoute{Backends: []string{"cloud"}},
			},
		},
		DefaultRoute: "cloud",
		Policy: Policy{
			Classification: policy,
			AuditLog:       AuditLogPolicy{Sink: "stdout"},
		},
	}
}

func newClassificationHarness(t *testing.T, policy ClassificationPolicy) *classificationHarness {
	t.Helper()
	local := newFakeBackend(t)
	cloud := newFakeBackend(t)
	cfg := classifyConfig(local, cloud, policy)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("classification config: %v", err)
	}
	logs := &syncBuffer{}
	routerName := "cls-" + strings.ReplaceAll(t.Name(), "/", "-")
	proxy := NewProxy(cfg, slog.New(slog.NewJSONHandler(logs, nil)), WithRouterName(routerName))
	t.Cleanup(proxy.Close)
	mux := http.NewServeMux()
	proxy.Mount(mux)
	// Clear any series left over from an earlier -count run.
	l := prometheus.Labels{"router": routerName}
	prommetrics.RouterRequestsTotal.DeletePartialMatch(l)
	prommetrics.RouterRequestDuration.DeletePartialMatch(l)
	prommetrics.RouterFailClosedTotal.DeletePartialMatch(l)
	prommetrics.RouterClassifiedRequestsTotal.DeletePartialMatch(l)
	prommetrics.RouterClassificationConfidence.DeletePartialMatch(l)
	prommetrics.RouterClassifierErrorsTotal.DeletePartialMatch(l)
	return &classificationHarness{
		t: t, local: local, cloud: cloud, cfg: cfg, proxy: proxy,
		handler: mux, logs: logs, routerNm: routerName,
	}
}

func (h *classificationHarness) postJSON(path string, payload any, headers map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		h.t.Fatalf("marshal payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func chatBody(content string) map[string]any {
	return map[string]any{
		"model":    "m",
		"messages": []map[string]any{{"role": "user", "content": content}},
	}
}

func routerClassifiedSeriesExists(t *testing.T, routerName, source, classification string) bool {
	t.Helper()
	families, err := prommetrics.RouterRegistry.Gather()
	if err != nil {
		t.Fatalf("gather RouterRegistry: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != "llmkube_router_classified_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if labels["router"] == routerName && labels["source"] == source && labels["classification"] == classification {
				return true
			}
		}
	}
	return false
}

// lastAudit returns the last router.dispatch JSON log object.
func (h *classificationHarness) lastAudit() map[string]any {
	h.t.Helper()
	raw := h.logs.String()
	var found map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		if obj["msg"] == "router.dispatch" {
			found = obj
		}
	}
	if found == nil {
		h.t.Fatalf("no router.dispatch audit line in %q", raw)
	}
	return found
}

func TestProxyDetectorTagsRequestPII(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	rec := h.postJSON("/v1/chat/completions", chatBody("my ssn is 123-45-6789"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := h.local.calls.Load(); got != 1 {
		t.Errorf("local backend calls = %d, want 1", got)
	}
	if got := h.cloud.calls.Load(); got != 0 {
		t.Errorf("cloud backend calls = %d, want 0", got)
	}
	audit := h.lastAudit()
	if audit["classification"] != "pii" {
		t.Errorf("audit classification = %v, want pii", audit["classification"])
	}
	if audit["classificationSource"] != "detector" {
		t.Errorf("audit classificationSource = %v, want detector", audit["classificationSource"])
	}
	conf, _ := audit["classificationConfidence"].(float64)
	if math.Abs(conf-detectorConfidenceSSN) > 1e-9 {
		t.Errorf("audit confidence = %v, want %v", audit["classificationConfidence"], detectorConfidenceSSN)
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifiedRequestsTotal.WithLabelValues(h.routerNm, "detector", "pii")); got != 1 {
		t.Errorf("classified_requests_total{source=detector,classification=pii} = %v, want 1", got)
	}
	count, sum := histCountSum(t, prommetrics.RouterClassificationConfidence, h.routerNm, "detector")
	if count != 1 || math.Abs(sum-detectorConfidenceSSN) > 1e-9 {
		t.Errorf("confidence histogram count=%d sum=%v, want 1 and %v", count, sum, detectorConfidenceSSN)
	}
}

func TestProxyDetectorPaymentCardTagsPII(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	rec := h.postJSON("/v1/chat/completions", chatBody("card 4111 1111 1111 1111"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	if got := h.lastAudit()["classification"]; got != "pii" {
		t.Errorf("classification = %v, want pii", got)
	}
}

func TestProxyDetectorFailClosedNeverReachesCloud(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	rec := h.postJSON("/v1/chat/completions", chatBody("SSN 123-45-6789"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Fatalf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
}

func TestProxyDetectorFailClosedRefusesWhenLocalDown(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	h.local.srv.Close()
	rec := h.postJSON("/v1/chat/completions", chatBody("SSN 123-45-6789"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if h.cloud.calls.Load() != 0 {
		t.Errorf("cloud backend calls = %d, want 0", h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["outcome"] != "fail_closed_runtime" {
		t.Errorf("outcome = %v, want fail_closed_runtime", audit["outcome"])
	}
}

func TestProxyDetectorIgnoresClassificationHeader(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), map[string]string{
		"X-LLMKube-Classification": "pii",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 1 {
		t.Errorf("calls local=%d cloud=%d, want 0/1", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["classification"] != "" {
		t.Errorf("classification = %v, want empty", audit["classification"])
	}
	if _, ok := audit["classificationSource"]; ok {
		t.Errorf("classificationSource present for unclassified request: %v", audit["classificationSource"])
	}
}

func TestProxyHybridPrecedence(t *testing.T) {
	cases := []struct {
		name        string
		header      string
		content     string
		wantBackend string
		wantClass   string
		wantSource  string
		wantScored  bool
	}{
		{name: "sensitive header wins", header: "pii", content: "hello", wantBackend: "local", wantClass: "pii", wantSource: "header"},
		{name: "non-sensitive header elevated", header: "public", content: "SSN 123-45-6789", wantBackend: "local", wantClass: "pii", wantSource: "detector", wantScored: true},
		{name: "no header detector", content: "SSN 123-45-6789", wantBackend: "local", wantClass: "pii", wantSource: "detector", wantScored: true},
		{name: "public header clean", header: "public", content: "hello", wantBackend: "cloud", wantClass: "public", wantSource: "header"},
		{name: "phi header sensitive", header: "phi", content: "hello", wantBackend: "local", wantClass: "phi", wantSource: "header"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newClassificationHarness(t, ClassificationPolicy{Mode: "hybrid"})
			headers := map[string]string{}
			if tc.header != "" {
				headers["X-LLMKube-Classification"] = tc.header
			}
			rec := h.postJSON("/v1/chat/completions", chatBody(tc.content), headers)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if tc.wantBackend == "local" && (h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0) {
				t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
			}
			if tc.wantBackend == "cloud" && (h.local.calls.Load() != 0 || h.cloud.calls.Load() != 1) {
				t.Errorf("calls local=%d cloud=%d, want 0/1", h.local.calls.Load(), h.cloud.calls.Load())
			}
			audit := h.lastAudit()
			if audit["classification"] != tc.wantClass {
				t.Errorf("classification = %v, want %q", audit["classification"], tc.wantClass)
			}
			if audit["classificationSource"] != tc.wantSource {
				t.Errorf("classificationSource = %v, want %q", audit["classificationSource"], tc.wantSource)
			}
			_, hasConf := audit["classificationConfidence"]
			if hasConf != tc.wantScored {
				t.Errorf("classificationConfidence present=%v, want %v", hasConf, tc.wantScored)
			}
		})
	}
}

func TestProxyDetectorCoversOtherV1Path(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	rec := h.postJSON("/v1/responses", map[string]any{"model": "m", "input": "SSN 123-45-6789"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	if got := h.local.LastPath(); got != "/v1/responses" {
		t.Errorf("upstream path = %q, want /v1/responses", got)
	}
}

func TestProxyDetectorMultipartPrompt(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	var buf bytes.Buffer
	mw := newMultipartWriter(&buf)
	_ = mw.WriteField("model", "m")
	_ = mw.WriteField("prompt", "SSN 123-45-6789")
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	if got := h.lastAudit()["classification"]; got != "pii" {
		t.Errorf("classification = %v, want pii", got)
	}
}

func TestProxyHeaderOnlyIgnoresBodyPII(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "header-only"})
	rec := h.postJSON("/v1/chat/completions", chatBody("SSN 123-45-6789"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 1 {
		t.Errorf("calls local=%d cloud=%d, want 0/1 (header-only ignores body)", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["classification"] != "" {
		t.Errorf("classification = %v, want empty", audit["classification"])
	}
	if _, ok := audit["classificationSource"]; ok {
		t.Errorf("header-only audit has classificationSource")
	}
	if _, ok := audit["classificationConfidence"]; ok {
		t.Errorf("header-only audit has classificationConfidence")
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifiedRequestsTotal.WithLabelValues(h.routerNm, "detector", "pii")); got != 0 {
		t.Errorf("header-only request incremented classification source metric: %v", got)
	}
}

func TestProxyClassificationHeaderOnlyParityAudit(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "header-only"})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), map[string]string{"X-LLMKube-Classification": "pii"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["classification"] != "pii" {
		t.Errorf("classification = %v, want pii", audit["classification"])
	}
	if _, ok := audit["classificationSource"]; ok {
		t.Errorf("header-only audit should not carry classificationSource")
	}
	if _, ok := audit["classificationConfidence"]; ok {
		t.Errorf("header-only audit should not carry classificationConfidence")
	}
}

func BenchmarkProxyClassificationHeaderOnly(b *testing.B) {
	benchmarkProxyClassification(b, ClassificationPolicy{Mode: "header-only"})
}

func BenchmarkProxyClassificationDetector(b *testing.B) {
	benchmarkProxyClassification(b, ClassificationPolicy{Mode: "detector"})
}

func benchmarkProxyClassification(b *testing.B, policy ClassificationPolicy) {
	b.Helper()
	local := newFakeBackend(&testing.T{})
	cloud := newFakeBackend(&testing.T{})
	cfg := classifyConfig(local, cloud, policy)
	proxy := NewProxy(cfg, slog.New(slog.NewTextHandler(&syncBuffer{}, nil)))
	defer proxy.Close()
	mux := http.NewServeMux()
	proxy.Mount(mux)
	body := `{"model":"m","messages":[{"role":"user","content":"please summarize this ticket about order 12345"}]}`
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}

func TestDetectorScanNotRunForHeaderOnlyRequest(t *testing.T) {
	// A header-only request with a huge body still routes by the header and
	// never walks request content; this pins that the detector is off by
	// default.
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "header-only"})
	big := strings.Repeat("a", 512<<10)
	rec := h.postJSON("/v1/chat/completions", chatBody(big), map[string]string{"X-LLMKube-Classification": "pii"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
}

func TestProxyClassificationRequestTextExtractionErrorNotReachedForBadJSON(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{bad"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(h.routerNm, "", "", "", "bad_request")); got != 1 {
		t.Errorf("bad_request metric = %v, want 1", got)
	}
}

func startGuardrailsStub(t *testing.T, classification string, confidence float64) (*guardrailstest.Stub, string) {
	t.Helper()
	stub := guardrailstest.NewStub(classification, confidence)
	addr, stop, err := stub.Start()
	if err != nil {
		t.Fatalf("start guardrails stub: %v", err)
	}
	t.Cleanup(stop)
	return stub, addr
}

func TestProxyGuardrailsRoutesFinding(t *testing.T) {
	stub, addr := startGuardrailsStub(t, "pii", 0.91)
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: time.Second},
	})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), map[string]string{
		"X-LLMKube-Classification": "public",
		"X-Other-Header":           "header-only-secret",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["classification"] != "pii" || audit["classificationSource"] != "guardrails" {
		t.Errorf("audit classification/source = %v/%v, want pii/guardrails", audit["classification"], audit["classificationSource"])
	}
	conf, _ := audit["classificationConfidence"].(float64)
	if math.Abs(conf-0.91) > 1e-9 {
		t.Errorf("audit confidence = %v, want 0.91", audit["classificationConfidence"])
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifiedRequestsTotal.WithLabelValues(h.routerNm, "guardrails", "pii")); got != 1 {
		t.Errorf("classified_requests_total{source=guardrails,classification=pii} = %v, want 1", got)
	}
	reqs := stub.Requests()
	if len(reqs) != 1 {
		t.Fatalf("guardrails requests = %d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.GetModel() != "m" {
		t.Errorf("guardrails request model = %q, want m", req.GetModel())
	}
	if req.GetPath() != "/v1/chat/completions" {
		t.Errorf("guardrails request path = %q, want /v1/chat/completions", req.GetPath())
	}
	if !strings.Contains(req.GetText(), "hello") {
		t.Errorf("guardrails request text %q missing body value", req.GetText())
	}
	if strings.Contains(req.GetText(), "header-only-secret") || strings.Contains(req.GetText(), "public") {
		t.Errorf("guardrails request text %q carried an HTTP header value", req.GetText())
	}
}

func TestProxyGuardrailsEmptyFindingIsNoFinding(t *testing.T) {
	_, addr := startGuardrailsStub(t, "", 0)
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: time.Second},
	})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 1 {
		t.Errorf("calls local=%d cloud=%d, want 0/1", h.local.calls.Load(), h.cloud.calls.Load())
	}
	if got := h.lastAudit()["classification"]; got != "" {
		t.Errorf("classification = %v, want empty", got)
	}
}

func TestProxyGuardrailsDetectorFindingBeatsEmptyGuardrails(t *testing.T) {
	_, addr := startGuardrailsStub(t, "", 0)
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: time.Second},
	})
	rec := h.postJSON("/v1/chat/completions", chatBody("SSN 123-45-6789"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Errorf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["classification"] != "pii" || audit["classificationSource"] != "detector" {
		t.Errorf("audit classification/source = %v/%v, want pii/detector", audit["classification"], audit["classificationSource"])
	}
}

func TestProxyGuardrailsUnreachableFailsClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: 500 * time.Millisecond},
	})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["outcome"] != "classification_unavailable" {
		t.Errorf("audit outcome = %v, want classification_unavailable", audit["outcome"])
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifierErrorsTotal.WithLabelValues(h.routerNm, "unavailable")); got != 1 {
		t.Errorf("classifier_errors_total{reason=unavailable} = %v, want 1", got)
	}
}

func TestProxyGuardrailsTimeoutFailsClosed(t *testing.T) {
	stub, addr := startGuardrailsStub(t, "pii", 0.9)
	stub.SetDelay(500 * time.Millisecond)
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: 100 * time.Millisecond},
	})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d", h.local.calls.Load(), h.cloud.calls.Load())
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifierErrorsTotal.WithLabelValues(h.routerNm, "timeout")); got != 1 {
		t.Errorf("classifier_errors_total{reason=timeout} = %v, want 1", got)
	}
}

func TestProxyGuardrailsInvalidResponseFailsClosed(t *testing.T) {
	cases := []struct {
		name           string
		classification string
		confidence     float64
	}{
		{name: "invalid classification", classification: "Bad Label!", confidence: 0.9},
		{name: "uppercase classification", classification: "PII", confidence: 0.9},
		{name: "whitespace classification", classification: " pii ", confidence: 0.9},
		{name: "confidence above one", classification: "pii", confidence: 1.2},
		{name: "confidence below zero", classification: "pii", confidence: -0.1},
		{name: "confidence NaN", classification: "pii", confidence: math.NaN()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, addr := startGuardrailsStub(t, tc.classification, tc.confidence)
			h := newClassificationHarness(t, ClassificationPolicy{
				Mode:       "detector",
				Guardrails: &Guardrails{Address: addr, Timeout: time.Second},
			})
			rec := h.postJSON("/v1/chat/completions", chatBody("hello"), nil)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
			}
			if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 0 {
				t.Errorf("backends contacted: local=%d cloud=%d", h.local.calls.Load(), h.cloud.calls.Load())
			}
			if got := testutil.ToFloat64(prommetrics.RouterClassifierErrorsTotal.WithLabelValues(h.routerNm, "invalid_response")); got != 1 {
				t.Errorf("classifier_errors_total{reason=invalid_response} = %v, want 1", got)
			}
		})
	}
}

func TestProxyGuardrailsFailureRejectsSensitiveHeaderInHybrid(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "hybrid",
		Guardrails: &Guardrails{Address: addr, Timeout: 500 * time.Millisecond},
	})
	rec := h.postJSON("/v1/chat/completions", chatBody("hello"), map[string]string{
		"X-LLMKube-Classification": "pii",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d", h.local.calls.Load(), h.cloud.calls.Load())
	}
}

func TestProxyGuardrailsClientCancellationKeeps499(t *testing.T) {
	stub, addr := startGuardrailsStub(t, "pii", 0.9)
	stub.SetDelay(time.Second)
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: 500 * time.Millisecond},
	})
	raw, _ := json.Marshal(chatBody("hello"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["status"] != float64(statusClientClosedRequest) || audit["outcome"] != "client_cancelled" {
		t.Errorf("audit status/outcome = %v/%v, want %d/client_cancelled", audit["status"], audit["outcome"], statusClientClosedRequest)
	}
}

func TestProxyDetectorRequestTextExtractionErrorFailsClosed(t *testing.T) {
	h := newClassificationHarness(t, ClassificationPolicy{Mode: "detector"})
	var buf bytes.Buffer
	mw := newMultipartWriter(&buf)
	if err := mw.WriteField("model", "m"); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("stream", "false"); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("prompt", "hello"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	full := buf.Bytes()
	suffix := []byte("\r\n--" + mw.Boundary() + "--\r\n")
	if !bytes.HasSuffix(full, suffix) {
		t.Fatalf("multipart body does not end in %q", suffix)
	}
	truncated := bytes.TrimSuffix(full, suffix)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(truncated))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 0 || h.cloud.calls.Load() != 0 {
		t.Errorf("backends contacted: local=%d cloud=%d", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["outcome"] != "classification_unavailable" {
		t.Errorf("audit outcome = %v, want classification_unavailable", audit["outcome"])
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifierErrorsTotal.WithLabelValues(h.routerNm, "invalid_request")); got != 1 {
		t.Errorf("classifier_errors_total{reason=invalid_request} = %v, want 1", got)
	}
}

func TestProxyGuardrailsLargeRequestTextNotTruncated(t *testing.T) {
	stub, addr := startGuardrailsStub(t, "", 0)
	h := newClassificationHarness(t, ClassificationPolicy{
		Mode:       "detector",
		Guardrails: &Guardrails{Address: addr, Timeout: 5 * time.Second},
	})
	prompt := strings.Repeat("a", 5<<20) + "tail-marker"
	rec := h.postJSON("/v1/chat/completions", chatBody(prompt), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	reqs := stub.Requests()
	if len(reqs) != 1 {
		t.Fatalf("guardrails requests = %d, want 1", len(reqs))
	}
	if !strings.Contains(reqs[0].GetText(), "tail-marker") {
		t.Errorf("guardrails request text lost its tail marker")
	}
	if got := len(reqs[0].GetText()); got <= 5<<20 {
		t.Errorf("guardrails request text length = %d, want > %d", got, 5<<20)
	}
}

// TestProxyClassificationConcurrentTTFTBudget compares time to response
// headers under concurrent requests in header-only and detector modes. Both
// modes get the same backend delay and run together; the regression budget is
// the allowed median TTFT increase from detector classification.
//
// The budget is wall-clock latency of CPU-bound classification, so it only
// holds when nothing else competes for the CPU: it is asserted only with
// LLMKUBE_TEST_LATENCY_BUDGET=1, for a run of this test alone. go test ./...
// runs package binaries in parallel, which starves the detector's goroutines.
func TestProxyClassificationConcurrentTTFTBudget(t *testing.T) {
	const (
		backendDelay  = 10 * time.Millisecond
		perMode       = 12
		ttftBudget    = 50 * time.Millisecond
		responseBytes = 32 << 10
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(backendDelay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer backend.Close()

	newProxyServer := func(name string, policy ClassificationPolicy) (*httptest.Server, *syncBuffer) {
		cfg := &Config{
			Backends:     []Backend{{Name: "local", Tier: "local", Address: backend.URL}},
			DefaultRoute: "local",
			Policy:       Policy{Classification: policy},
		}
		logs := &syncBuffer{}
		proxy := NewProxy(cfg, slog.New(slog.NewJSONHandler(logs, nil)), WithRouterName("ttft-"+name))
		mux := http.NewServeMux()
		proxy.Mount(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(func() {
			srv.Close()
			proxy.Close()
		})
		return srv, logs
	}
	headerOnly, headerOnlyLogs := newProxyServer("header-only", ClassificationPolicy{Mode: "header-only"})
	detector, detectorLogs := newProxyServer("detector", ClassificationPolicy{Mode: "detector"})

	body, err := json.Marshal(chatBody(strings.Repeat("benign request text ", responseBytes/20) + " SSN 123-45-6789"))
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	type result struct {
		mode string
		ttft time.Duration
	}
	results := make(chan result, perMode*2)
	errs := make(chan error, perMode*2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, target := range []struct {
		mode string
		url  string
	}{
		{mode: "header-only", url: headerOnly.URL},
		{mode: "detector", url: detector.URL},
	} {
		for i := 0; i < perMode; i++ {
			wg.Add(1)
			go func(mode, baseURL string) {
				defer wg.Done()
				<-start
				req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(body))
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Content-Type", "application/json")
				begin := time.Now()
				resp, err := client.Do(req)
				elapsed := time.Since(begin)
				if err != nil {
					errs <- fmt.Errorf("%s request: %w", mode, err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("%s status: %d", mode, resp.StatusCode)
					return
				}
				results <- result{mode: mode, ttft: elapsed}
			}(target.mode, target.url)
		}
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	samples := map[string][]time.Duration{}
	for res := range results {
		samples[res.mode] = append(samples[res.mode], res.ttft)
	}
	auditCount := func(raw, source, classification string) int {
		count := 0
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				continue
			}
			if obj["msg"] == "router.dispatch" &&
				obj["classificationSource"] == source &&
				obj["classification"] == classification {
				count++
			}
		}
		return count
	}
	if got := auditCount(detectorLogs.String(), "detector", "pii"); got != perMode {
		t.Fatalf("detector audits with classificationSource=detector classification=pii = %d, want %d", got, perMode)
	}
	if got := auditCount(headerOnlyLogs.String(), "detector", "pii"); got != 0 {
		t.Errorf("header-only audits with detector classification = %d, want 0", got)
	}
	median := func(values []time.Duration) time.Duration {
		if len(values) == 0 {
			t.Fatalf("no TTFT samples")
		}
		sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
		return values[len(values)/2]
	}
	headerMedian := median(samples["header-only"])
	detectorMedian := median(samples["detector"])
	delta := detectorMedian - headerMedian
	t.Logf("median TTFT header-only=%s detector=%s delta=%s budget=%s", headerMedian, detectorMedian, delta, ttftBudget)
	if os.Getenv("LLMKUBE_TEST_LATENCY_BUDGET") != "1" {
		t.Log("TTFT budget not asserted: set LLMKUBE_TEST_LATENCY_BUDGET=1 and run this test alone")
		return
	}
	if delta > ttftBudget {
		t.Errorf("detector median TTFT regression = %s, exceeds budget %s", delta, ttftBudget)
	}
}

func TestProxyHybridMetricClassificationLabelBounded(t *testing.T) {
	cases := []struct {
		name      string
		policy    ClassificationPolicy
		header    string
		wantLabel string
		wantLocal int64
		wantCloud int64
	}{
		{
			name:      "unrecognized header collapses to other",
			policy:    ClassificationPolicy{Mode: "hybrid"},
			header:    "client-supplied-unlisted-value",
			wantLabel: "other",
			wantCloud: 1,
		},
		{
			name:      "rule-declared value kept",
			policy:    ClassificationPolicy{Mode: "hybrid"},
			header:    "secret",
			wantLabel: "secret",
			wantLocal: 1,
		},
		{
			name:      "configured sensitive value kept",
			policy:    ClassificationPolicy{Mode: "hybrid", Sensitive: []string{"internal"}},
			header:    "internal",
			wantLabel: "internal",
			wantCloud: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newClassificationHarness(t, tc.policy)
			rec := h.postJSON("/v1/chat/completions", chatBody("hello"), map[string]string{
				"X-LLMKube-Classification": tc.header,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if h.local.calls.Load() != tc.wantLocal || h.cloud.calls.Load() != tc.wantCloud {
				t.Errorf("calls local=%d cloud=%d, want %d/%d",
					h.local.calls.Load(), h.cloud.calls.Load(), tc.wantLocal, tc.wantCloud)
			}
			audit := h.lastAudit()
			if audit["classification"] != tc.header || audit["classificationSource"] != "header" {
				t.Errorf("audit classification/source = %v/%v, want %q/header",
					audit["classification"], audit["classificationSource"], tc.header)
			}
			if got := testutil.ToFloat64(prommetrics.RouterClassifiedRequestsTotal.WithLabelValues(h.routerNm, "header", tc.wantLabel)); got != 1 {
				t.Errorf("classified_requests_total{source=header,classification=%q} = %v, want 1", tc.wantLabel, got)
			}
			if tc.wantLabel != tc.header && routerClassifiedSeriesExists(t, h.routerNm, "header", tc.header) {
				t.Errorf("classified_requests_total created a series for raw header classification %q", tc.header)
			}
		})
	}
}

func TestProxyDetectorSensitivePhiWinsWhenPIIAlsoMatches(t *testing.T) {
	local := newFakeBackend(t)
	cloud := newFakeBackend(t)
	cfg := &Config{
		Backends: []Backend{
			{Name: "local", Tier: "local", Address: local.URL()},
			{Name: "cloud", Tier: "cloud", Address: cloud.URL(), Provider: "openai", Model: "gpt"},
		},
		Rules: []Rule{{
			Name:       "phi-local",
			Match:      RuleMatch{DataClassification: []string{"phi"}},
			Route:      RuleRoute{Backends: []string{"local"}},
			FailClosed: true,
		}},
		DefaultRoute: "cloud",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "detector", Sensitive: []string{"phi"}},
			AuditLog:       AuditLogPolicy{Sink: "stdout"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("classification config: %v", err)
	}
	logs := &syncBuffer{}
	routerName := "cls-" + strings.ReplaceAll(t.Name(), "/", "-")
	proxy := NewProxy(cfg, slog.New(slog.NewJSONHandler(logs, nil)), WithRouterName(routerName))
	t.Cleanup(proxy.Close)
	mux := http.NewServeMux()
	proxy.Mount(mux)
	l := prometheus.Labels{"router": routerName}
	prommetrics.RouterRequestsTotal.DeletePartialMatch(l)
	prommetrics.RouterRequestDuration.DeletePartialMatch(l)
	prommetrics.RouterFailClosedTotal.DeletePartialMatch(l)
	prommetrics.RouterClassifiedRequestsTotal.DeletePartialMatch(l)
	prommetrics.RouterClassificationConfidence.DeletePartialMatch(l)
	prommetrics.RouterClassifierErrorsTotal.DeletePartialMatch(l)
	h := &classificationHarness{
		t: t, local: local, cloud: cloud, cfg: cfg, proxy: proxy,
		handler: mux, logs: logs, routerNm: routerName,
	}
	rec := h.postJSON("/v1/chat/completions", chatBody("patient 123-45-6789"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if h.local.calls.Load() != 1 || h.cloud.calls.Load() != 0 {
		t.Fatalf("calls local=%d cloud=%d, want 1/0", h.local.calls.Load(), h.cloud.calls.Load())
	}
	audit := h.lastAudit()
	if audit["classification"] != "phi" || audit["classificationSource"] != "detector" {
		t.Errorf("audit classification/source = %v/%v, want phi/detector",
			audit["classification"], audit["classificationSource"])
	}
	if got := testutil.ToFloat64(prommetrics.RouterClassifiedRequestsTotal.WithLabelValues(routerName, "detector", "phi")); got != 1 {
		t.Errorf("classified_requests_total{source=detector,classification=phi} = %v, want 1", got)
	}
}

var _ = time.Second
