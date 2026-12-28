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

// parityLog collects the proxy log output for the flow-control-off parity
// test. It is self-contained so this test file compiles on base too.
type parityLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *parityLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// TestFlowControlOffParity pins that a router without flow control behaves
// exactly as before: requests carrying priority and tenant headers are served
// normally, count under outcome ok, and their audit lines carry no flow fields.
// It uses only base entry points so it runs on base and the branch alike.
func TestFlowControlOffParity(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
	defer backend.Close()

	cfg := &Config{
		Backends:     []Backend{{Name: "b", Tier: "local", Address: backend.URL}},
		DefaultRoute: "b",
		Policy:       Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg: %v", err)
	}
	logs := &parityLog{}
	const routerName = "fc-off-parity"
	p := NewProxy(cfg, slog.New(slog.NewTextHandler(logs, nil)), WithRouterName(routerName))
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	before := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(routerName, "", "b", "", "ok"))

	headersList := []map[string]string{
		{},
		{"X-LLMKube-Priority": "critical", "X-LLMKube-Team": "team-a"},
	}
	for i, headers := range headersList {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"m","stream":false}`))
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, resp.StatusCode)
		}
	}
	if got := testutil.ToFloat64(prommetrics.RouterRequestsTotal.WithLabelValues(routerName, "", "b", "", "ok")) - before; got != 2 {
		t.Errorf("requests_total{outcome=ok} grew by %v, want 2", got)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		logs.mu.Lock()
		out := logs.buf.String()
		logs.mu.Unlock()
		if strings.Count(out, "msg=router.dispatch") >= 2 {
			for _, bad := range []string{"flowPriority", "flowTenant", "flowReason", "flowBackend"} {
				if strings.Contains(out, bad) {
					t.Errorf("audit output without flow control contains %q:\n%s", bad, out)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit log did not record both requests:\n%s", out)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
