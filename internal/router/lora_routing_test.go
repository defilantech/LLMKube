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
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/defilantech/llmkube/internal/router/picker"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestLoadScraperRecordsEndpointAdapters(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"base","parent":null,"root":"/models/base"},
			{"id":"adapter-a","parent":"base","root":"/adapters/a"},
			{"id":"adapter-b","parent":"base","root":"/adapters/b"}
		]}`))
	}))
	defer srv.Close()

	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: srv.URL,
		EndpointSource: &EndpointSource{Namespace: "ns", Service: "vllm", Port: 8000},
		Balancing:      &Balancing{Mode: BalancingLoadAware},
		AdapterProbe:   &AdapterProbe{Path: "/v1/models"},
	}}}
	d := NewDispatcher(cfg)
	d.SetEndpoints("vllm", []string{srv.URL})
	s := NewLoadScraper(cfg, d, "r-adapter", discardLogger())
	s.scrapeOnce(context.Background())

	adapters, ok := d.endpointAdaptersAt("vllm", srv.URL, d.nowFn())
	if !ok {
		t.Fatal("no adapter record stored")
	}
	if _, ok := adapters["adapter-a"]; !ok {
		t.Errorf("adapter-a missing from %v", adapters)
	}
	if _, ok := adapters["base"]; ok {
		t.Errorf("base model card treated as an adapter: %v", adapters)
	}
	if requests.Load() == 0 {
		t.Error("adapter probe made no request")
	}
}

func TestLoadScraperAdapterFailureDoesNotQuarantineOrAgeSample(t *testing.T) {
	var fail atomic.Bool
	body, err := os.ReadFile("testdata/vllm-metrics.txt")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && fail.Load() {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/metrics" {
			_, _ = w.Write(body)
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"adapter-a","parent":"base","root":"/a"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: srv.URL,
		EndpointSource: &EndpointSource{Namespace: "ns", Service: "vllm", Port: 8000},
		Balancing:      &Balancing{Mode: BalancingLoadAware},
		Metrics:        &vllmProfile,
		AdapterProbe:   &AdapterProbe{Path: "/v1/models"},
	}}}
	d := NewDispatcher(cfg)
	d.SetEndpoints("vllm", []string{srv.URL})
	s := NewLoadScraper(cfg, d, "r-adapter-fail", discardLogger())
	s.scrapeOnce(context.Background())
	first := d.loadFor("vllm", srv.URL).sample.Load()
	if first == nil {
		t.Fatal("no metrics sample stored on healthy scrape")
	}

	fail.Store(true)
	for i := 0; i < 10; i++ {
		s.scrapeOnce(context.Background())
	}
	if got := d.loadFor("vllm", srv.URL).sample.Load(); got == nil {
		t.Error("adapter probe failure prevented metrics sample")
	}
	// The adapter record remains fresh until its own timestamp ages out.
	if _, ok := d.endpointAdaptersAt("vllm", srv.URL, d.nowFn()); !ok {
		t.Error("failed adapter probe cleared or invalidated the adapter record immediately")
	}
}

func TestEndpointAdaptersExpireAfterStaleAfter(t *testing.T) {
	d := NewDispatcher(&Config{})
	t0 := d.nowFn()
	d.RecordAdapters("vllm", "ep", map[string]string{"adapter-a": "/a"}, t0)
	if _, ok := d.endpointAdaptersAt("vllm", "ep", t0.Add(picker.StaleAfter-time.Millisecond)); !ok {
		t.Error("adapter record expired early")
	}
	if _, ok := d.endpointAdaptersAt("vllm", "ep", t0.Add(picker.StaleAfter+time.Millisecond)); ok {
		t.Error("adapter record did not expire at StaleAfter")
	}
}

func TestEndpointAdaptersClearedOnRemovalAndTargetChange(t *testing.T) {
	d := NewDispatcher(&Config{})
	d.SetReadyEndpoints("vllm", []ReadyEndpoint{
		{URL: "http://a", EndpointTarget: EndpointTarget{Pod: "a"}},
		{URL: "http://b", EndpointTarget: EndpointTarget{Pod: "b"}},
	})
	d.RecordAdapters("vllm", "http://a", map[string]string{"adapter-a": "/a"}, d.nowFn())
	d.RecordAdapters("vllm", "http://b", map[string]string{"adapter-b": "/b"}, d.nowFn())

	d.SetReadyEndpoints("vllm", []ReadyEndpoint{
		{URL: "http://b", EndpointTarget: EndpointTarget{Pod: "b"}},
	})
	if _, ok := d.endpointAdaptersAt("vllm", "http://a", d.nowFn()); ok {
		t.Error("removed endpoint kept adapter record")
	}
	if _, ok := d.endpointAdaptersAt("vllm", "http://b", d.nowFn()); !ok {
		t.Error("retained endpoint lost adapter record")
	}

	d.SetReadyEndpoints("vllm", []ReadyEndpoint{
		{URL: "http://b", EndpointTarget: EndpointTarget{Pod: "new-pod"}},
	})
	if _, ok := d.endpointAdaptersAt("vllm", "http://b", d.nowFn()); ok {
		t.Error("pod identity change kept adapter record")
	}
}

func TestPlacePrefersEndpointAdvertisingRequestedAdapter(t *testing.T) {
	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: "http://svc",
		Endpoints: []string{"http://idle", "http://holder"},
		Balancing: &Balancing{Mode: BalancingLoadAware},
	}}}
	d := NewDispatcher(cfg)
	d.RecordAdapters("vllm", "http://holder", map[string]string{"adapter-a": "/a"}, d.nowFn())
	body := []byte(`{"model":"adapter-a","input":"hi"}`)
	ep, _, _, _ := d.place(&cfg.Backends[0], nil, body)
	if ep != "http://holder" {
		t.Fatalf("place = %q, want the endpoint advertising adapter-a", ep)
	}
}

func TestPlaceFallsBackWhenNoEndpointAdvertisesAdapter(t *testing.T) {
	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: "http://svc",
		Endpoints: []string{"http://a", "http://b"},
		Balancing: &Balancing{Mode: BalancingLoadAware},
	}}}
	d := NewDispatcher(cfg)
	d.RecordAdapters("vllm", "http://a", map[string]string{"other": "/x"}, d.nowFn())
	body := []byte(`{"model":"adapter-a","input":"hi"}`)
	ep, _, _, _ := d.place(&cfg.Backends[0], nil, body)
	if ep != "http://a" && ep != "http://b" {
		t.Fatalf("place = %q, want one of the existing candidates", ep)
	}
}

func TestPlaceIgnoresStaleAdapterInfo(t *testing.T) {
	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: "http://svc",
		Endpoints: []string{"http://idle", "http://holder"},
		Balancing: &Balancing{Mode: BalancingLoadAware},
	}}}
	d := NewDispatcher(cfg)
	d.loadFor("vllm", "http://holder").inflight.Store(1000)
	stale := d.nowFn().Add(-picker.StaleAfter - time.Second)
	d.RecordAdapters("vllm", "http://holder", map[string]string{"adapter-a": "/a"}, stale)
	body := []byte(`{"model":"adapter-a","input":"hi"}`)
	ep, _, _, _ := d.place(&cfg.Backends[0], nil, body)
	if ep != "http://idle" {
		t.Fatalf("place = %q, want the idle endpoint: stale adapter data must not override load", ep)
	}
}

func TestDispatchPreservesAdapterModelAndRewritesBaseModel(t *testing.T) {
	var gotBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		gotBody.Store(string(buf))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	backend := &Backend{
		Name: "vllm", Tier: "local", Address: srv.URL, Endpoints: []string{srv.URL},
		InferenceService: "svc", ServedModel: "base",
	}
	cfg := &Config{Backends: []Backend{*backend}}
	d := NewDispatcher(cfg)
	d.RecordAdapters("vllm", srv.URL, map[string]string{"adapter-a": "/a"}, d.nowFn())

	resp, err := d.Dispatch(context.Background(), &cfg.Backends[0], http.MethodPost, "/v1/chat/completions",
		http.Header{}, []byte(`{"model":"adapter-a"}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	_ = resp.Body.Close()
	if got := gotBody.Load(); got != `{"model":"adapter-a"}` {
		t.Errorf("adapter request body = %v, want model preserved", got)
	}

	resp, err = d.Dispatch(context.Background(), &cfg.Backends[0], http.MethodPost, "/v1/chat/completions",
		http.Header{}, []byte(`{"model":"client-alias"}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	_ = resp.Body.Close()
	if got := gotBody.Load(); got != `{"model":"base"}` {
		t.Errorf("base request body = %v, want rewritten model", got)
	}
}

func TestMirrorPreservesAdapterModelWhenAdvertised(t *testing.T) {
	var gotBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		gotBody.Store(string(buf))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: srv.URL, Endpoints: []string{srv.URL},
		InferenceService: "svc", ServedModel: "base",
	}}}
	d := NewDispatcher(cfg)
	d.SetEndpoints("vllm", []string{srv.URL})
	d.RecordAdapters("vllm", srv.URL, map[string]string{"adapter-a": "/a"}, d.nowFn())
	resp, err := d.Mirror(context.Background(), &cfg.Backends[0], http.MethodPost, "/v1/chat/completions",
		http.Header{}, []byte(`{"model":"adapter-a"}`), time.Second)
	if err != nil {
		t.Fatalf("Mirror: %v", err)
	}
	_ = resp.Body.Close()
	if got := gotBody.Load(); got != `{"model":"adapter-a"}` {
		t.Errorf("mirror body = %v, want model preserved", got)
	}
}

func TestMirrorPrefersEndpointAdvertisingRequestedAdapter(t *testing.T) {
	var holderHits, otherHits atomic.Int32
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holderHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer holder.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	cfg := &Config{Backends: []Backend{{
		Name: "vllm", Tier: "local", Address: other.URL,
		Endpoints:        []string{other.URL, holder.URL},
		InferenceService: "svc", ServedModel: "base",
	}}}
	d := NewDispatcher(cfg)
	d.RecordAdapters("vllm", holder.URL, map[string]string{"adapter-a": "/a"}, d.nowFn())
	resp, err := d.Mirror(context.Background(), &cfg.Backends[0], http.MethodPost, "/v1/chat/completions",
		http.Header{}, []byte(`{"model":"adapter-a"}`), time.Second)
	if err != nil {
		t.Fatalf("Mirror: %v", err)
	}
	_ = resp.Body.Close()
	if holderHits.Load() != 1 || otherHits.Load() != 0 {
		t.Fatalf("mirror hits holder=%d other=%d, want only the advertising endpoint", holderHits.Load(), otherHits.Load())
	}
}
