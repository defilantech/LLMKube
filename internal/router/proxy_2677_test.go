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
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

// #2677: the router latency metrics stop the clock when the upstream returns
// its response headers, so for streamed responses request_duration under-reads
// the time the request took and first_token records header time, not time to
// the first token. These tests pin the expected behavior from the issue:
// request duration covers the whole request (until the body has been fully
// forwarded or the client copy fails), and first_token is observed when the
// first body chunk is forwarded to the client.

// timingDelay is the body phase every timing test gives the upstream. The
// assert thresholds sit at half of it, so a loaded CI runner cannot make the
// lower bounds flake while base (header-time only, a few ms) still fails.
const timingDelay = 300 * time.Millisecond

// timingThreshold is the assert threshold: the streamed body phase must show
// up in the metric at least this much.
const timingThreshold = 150 * time.Millisecond

// newTimingProxy builds a Proxy with one local backend at backendURL and a
// unique router label, so the histogram series of one test never mix with
// another's when the package runs with -count above 1. rules may be nil.
func newTimingProxy(t *testing.T, routerName, backendURL string, rules []Rule, logger *slog.Logger) http.Handler {
	t.Helper()
	if logger == nil {
		logger = slog.Default()
	}
	cfg := &Config{
		Backends: []Backend{
			{Name: "timing-backend", Tier: "local", Address: backendURL},
		},
		Rules:        rules,
		DefaultRoute: "timing-backend",
		Policy: Policy{
			Classification: ClassificationPolicy{Mode: "header-only"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("timing proxy config: %v", err)
	}
	p := NewProxy(cfg, logger, WithRouterName(routerName))
	mux := http.NewServeMux()
	p.Mount(mux)
	return mux
}

// postTiming sends a chat-completions request through handler on a real
// server (streaming needs a live connection, httptest.ResponseRecorder is
// not enough for chunk arrival) and returns the response.
func postTiming(t *testing.T, handler http.Handler, payload map[string]any) *http.Response {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// histCountSum reads one histogram series' sample count and sum. A series
// that has not been observed yet reads 0/0, so callers compare deltas.
func histCountSum(t *testing.T, vec *prometheus.HistogramVec, labels ...string) (uint64, float64) {
	t.Helper()
	m := &dto.Metric{}
	if err := vec.WithLabelValues(labels...).(prometheus.Metric).Write(m); err != nil {
		t.Fatalf("read histogram series: %v", err)
	}
	h := m.GetHistogram()
	return h.GetSampleCount(), h.GetSampleSum()
}

// sseTimingBackend serves an SSE stream with a controllable pre-first-chunk
// delay: headers go out immediately (an explicit Flush right after
// WriteHeader, since net/http otherwise buffers them until the first write),
// the first chunk arrives after timingDelay, then the stream finishes fast.
// chunks is what the stream sends after the delay; the final [DONE] is
// always appended.
func sseTimingBackend(t *testing.T, chunks []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush() // send the headers now, before the body delay
		}
		time.Sleep(timingDelay)
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprintln(w, "data: [DONE]")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestStreamDurationCoversFullForward reproduces #2677 for streamed requests:
// the duration histogram must cover the whole request, until the body has
// been fully forwarded, not just until the upstream returned its headers.
// On base the observation is header time (a few ms) and this fails.
func TestStreamDurationCoversFullForward(t *testing.T) {
	const router = "2677-dur-stream"
	backend := sseTimingBackend(t, []string{`{"delta":"first"}`, `{"delta":"last"}`})
	handler := newTimingProxy(t, router, backend.URL, nil, nil)

	before, beforeSum := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	// The client must have received the whole stream, including the last
	// chunk: the duration window closes when forwarding completes.
	if !strings.Contains(string(body), `"delta":"last"`) || !strings.Contains(string(body), "[DONE]") {
		t.Errorf("client did not receive the full stream: %q", body)
	}
	after, afterSum := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	if after != before+1 {
		t.Fatalf("duration sample count = %d, want %d (one observation per served request)", after, before+1)
	}
	got := afterSum - beforeSum
	if got < timingThreshold.Seconds() {
		t.Errorf("duration sum delta = %.3fs, want >= %.3fs: the observation stops at response headers instead of the end of the forwarded body",
			got, timingThreshold.Seconds())
	}
}

// TestFirstTokenAtFirstChunkToClient reproduces #2677 for TTFT: the upstream
// answers with headers immediately but the first body chunk arrives only
// after timingDelay. first_token must record the first chunk forwarded to
// the client, not the header arrival. On base the observation is header time
// (a few ms) and this fails.
func TestFirstTokenAtFirstChunkToClient(t *testing.T) {
	const router = "2677-ttft-delayed"
	backend := sseTimingBackend(t, []string{`{"delta":"only"}`})
	handler := newTimingProxy(t, router, backend.URL, nil, nil)

	before, beforeSum := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	after, afterSum := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	if after != before+1 {
		t.Fatalf("first-token sample count = %d, want %d (one observation per streamed request)", after, before+1)
	}
	got := afterSum - beforeSum
	if got < timingThreshold.Seconds() {
		t.Errorf("first-token sum delta = %.3fs, want >= %.3fs: the observation stops at response headers instead of the first chunk forwarded to the client",
			got, timingThreshold.Seconds())
	}
}

// TestFirstTokenImmediateFirstChunk pins the other direction: a backend that
// writes its first chunk immediately must read a small first-token value even
// though the stream then takes timingDelay to finish. Catches an
// implementation that observes end-of-copy as TTFT. On base the pair
// (duration, first-token) collapses to header time and the spread check
// fails.
func TestFirstTokenImmediateFirstChunk(t *testing.T) {
	const router = "2677-ttft-immediate"
	// Headers and the first chunk go out immediately; the stream then holds
	// for timingDelay before finishing.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush() // send the headers now
		}
		_, _ = fmt.Fprint(w, "data: {\"delta\":\"now\"}\n\n")
		if flusher != nil {
			flusher.Flush() // the first token reaches the client now
		}
		time.Sleep(timingDelay)
		_, _ = fmt.Fprintln(w, "data: [DONE]")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(backend.Close)
	handler := newTimingProxy(t, router, backend.URL, nil, nil)

	durBefore, durBeforeSum := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	ttftBefore, ttftBeforeSum := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	durAfter, durAfterSum := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	ttftAfter, ttftAfterSum := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	if durAfter != durBefore+1 || ttftAfter != ttftBefore+1 {
		t.Fatalf("sample counts: duration %d->%d, first-token %d->%d, want +1 each",
			durBefore, durAfter, ttftBefore, ttftAfter)
	}
	ttft := ttftAfterSum - ttftBeforeSum
	dur := durAfterSum - durBeforeSum
	if ttft > timingThreshold.Seconds() {
		t.Errorf("first-token sum delta = %.3fs, want <= %.3fs: the first chunk went out immediately, TTFT must not record the end of the stream",
			ttft, timingThreshold.Seconds())
	}
	if spread := dur - ttft; spread < timingThreshold.Seconds() {
		t.Errorf("duration minus first-token = %.3fs, want >= %.3fs: the stream held for %v after the first chunk, and that tail must show up in duration but not in first-token",
			spread, timingThreshold.Seconds(), timingDelay)
	}
}

// TestNonStreamDurationIncludesBodyCopy pins that the full-request window
// applies to non-streaming responses too, and that TTFT stays unobserved for
// them (base behavior: their TTFT equals their total duration, which
// RouterRequestDuration already captures).
func TestNonStreamDurationIncludesBodyCopy(t *testing.T) {
	const router = "2677-dur-nonstream"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // send the headers now, before the body delay
		}
		time.Sleep(timingDelay)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	t.Cleanup(backend.Close)
	handler := newTimingProxy(t, router, backend.URL, nil, nil)

	durBefore, durBeforeSum := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	ttftBefore, _ := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": false})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	durAfter, durAfterSum := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	ttftAfter, _ := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	if durAfter != durBefore+1 {
		t.Fatalf("duration sample count = %d, want %d", durAfter, durBefore+1)
	}
	if got := durAfterSum - durBeforeSum; got < timingThreshold.Seconds() {
		t.Errorf("duration sum delta = %.3fs, want >= %.3fs: a non-streamed request whose body took %v to write must not stop the clock at response headers",
			got, timingThreshold.Seconds(), timingDelay)
	}
	if ttftAfter != ttftBefore {
		t.Errorf("first-token sample count = %d, want %d: non-streaming responses keep skipping the TTFT gauge",
			ttftAfter, ttftBefore)
	}
}

// TestAuditLatencyMsCoversStream pins the audit line: latencyMs on a served
// streamed request is the full request time, not header time. The issue
// names latencyMs as under-reading the same way. On base this fails.
func TestAuditLatencyMsCoversStream(t *testing.T) {
	const router = "2677-audit"
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	backend := sseTimingBackend(t, []string{`{"delta":"x"}`})
	handler := newTimingProxy(t, router, backend.URL, nil, logger)

	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Drain the body so the handler has definitely finished before the log
	// buffer is read.
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	line := ""
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "msg=router.dispatch") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no router.dispatch audit line in log:\n%s", buf.String())
	}
	ms, ok := parseLatencyMs(t, line)
	if !ok {
		t.Fatalf("audit line carries no latencyMs: %s", line)
	}
	if !strings.Contains(line, "outcome=ok_stream") {
		t.Errorf("audit outcome = %q area, want ok_stream for a fully relayed stream:\n%s", line, line)
	}
	if time.Duration(ms)*time.Millisecond < timingThreshold {
		t.Errorf("audit latencyMs = %dms, want >= %dms: latencyMs stops at response headers instead of the end of the forwarded body",
			ms, timingThreshold.Milliseconds())
	}
}

// parseLatencyMs extracts the integer latencyMs field from a slog text line.
func parseLatencyMs(t *testing.T, line string) (int64, bool) {
	t.Helper()
	for _, field := range strings.Fields(line) {
		if v, found := strings.CutPrefix(field, "latencyMs="); found {
			ms, err := strconv.ParseInt(strings.Trim(v, `"`), 10, 64)
			if err != nil {
				t.Fatalf("parse latencyMs from %q: %v", field, err)
			}
			return ms, true
		}
	}
	return 0, false
}

// TestEmptyStreamStillObservesFirstToken is a parity pin, not a repro: a
// stream whose body never writes a byte still gets exactly one first-token
// observation. On base and on the fixed branch this passes (base observes
// header time for every stream; the fix falls back to copy-end time, which
// for an empty body is the same moment).
func TestEmptyStreamStillObservesFirstToken(t *testing.T) {
	const router = "2677-ttft-empty"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // send the headers now; the body stays empty
		}
	}))
	t.Cleanup(backend.Close)
	handler := newTimingProxy(t, router, backend.URL, nil, nil)

	before, _ := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	after, _ := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	if after != before+1 {
		t.Errorf("first-token sample count = %d, want %d: an empty stream must still observe TTFT once", after, before+1)
	}
}

// TestBudgetUtilizationStaysHeaderScoped is a parity pin: budget utilization
// keeps measuring against the dispatch (response-header) timeout, so a rule
// with a tight timeout and a long body phase still reads a small fraction.
// Full-request elapsed against the same rule would read above 1.0 here. On
// base and on the fixed branch this passes.
func TestBudgetUtilizationStaysHeaderScoped(t *testing.T) {
	const router = "2677-util"
	rules := []Rule{
		{
			Name:    "tight",
			Route:   RuleRoute{Backends: []string{"timing-backend"}},
			Timeout: 200 * time.Millisecond,
		},
	}
	backend := sseTimingBackend(t, []string{`{"delta":"x"}`})
	handler := newTimingProxy(t, router, backend.URL, rules, nil)

	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	util := testutil.ToFloat64(prommetrics.RouterBudgetUtilization.WithLabelValues(router, "rule"))
	// Header time is a few ms against the 200ms rule timeout. A
	// full-request measurement would be timingDelay/200ms = 1.5+. The
	// util > 0 half pins that the rule-scoped observation actually
	// landed: a never-set series also reads 0.
	if util <= 0 {
		t.Errorf("budget utilization = %.3f, want > 0: the rule-scoped observation never landed", util)
	}
	if util > 0.5 {
		t.Errorf("budget utilization = %.3f, want <= 0.5: utilization must stay scoped to the response-header deadline, not the whole streamed request", util)
	}
}

// TestDispatchFailureMetricsUnchanged is a parity pin: a request no backend
// served keeps observing the existing dispatch-error path, unchanged by the
// streaming fix. On base and on the fixed branch this passes.
func TestDispatchFailureMetricsUnchanged(t *testing.T) {
	const router = "2677-dispatch-fail"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(backend.Close)
	handler := newTimingProxy(t, router, backend.URL, nil, nil)

	reqBefore := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(router, "", "timing-backend", "", "all_backends_failed"))
	durBefore, _ := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	ttftBefore, _ := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")

	resp := postTiming(t, handler, map[string]any{"model": "m", "stream": true})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}

	reqAfter := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(router, "", "timing-backend", "", "all_backends_failed"))
	durAfter, _ := histCountSum(t, prommetrics.RouterRequestDuration, router, "", "timing-backend")
	ttftAfter, _ := histCountSum(t, prommetrics.RouterFirstTokenSeconds, router, "timing-backend")
	if reqAfter != reqBefore+1 {
		t.Errorf("requests_total{all_backends_failed} = %v, want %v", reqAfter, reqBefore+1)
	}
	if durAfter != durBefore+1 {
		t.Errorf("duration sample count = %d, want %d (dispatch errors still observe once)", durAfter, durBefore+1)
	}
	if ttftAfter != ttftBefore {
		t.Errorf("first-token sample count = %d, want %d (a request no backend served observes no TTFT)", ttftAfter, ttftBefore)
	}
}
