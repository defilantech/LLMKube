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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/gguf"
)

// preUpgradeGGUFStatus is status.gguf as a controller older than the
// poolingType field (#2608) wrote it: everything parsed, poolingType empty.
func preUpgradeGGUFStatus() *inferencev1alpha1.GGUFMetadata {
	return &inferencev1alpha1.GGUFMetadata{
		Architecture:  "qwen3",
		LayerCount:    28,
		EmbeddingSize: 1024,
	}
}

// availableFor stamps the Available condition for the Model's current
// generation, so the Ready paths treat the status as current rather than
// re-resolving it for a spec change.
func availableFor(model *inferencev1alpha1.Model) {
	model.Status.Conditions = []metav1.Condition{{
		Type:               "Available",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: model.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             "ModelCached",
	}}
}

// stored reads the Model back from the reconciler's client, so the object a
// test reconciles carries the resourceVersion a status write needs.
func stored(t *testing.T, r *ModelReconciler, name string) *inferencev1alpha1.Model {
	t.Helper()
	m := &inferencev1alpha1.Model{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, m); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return m
}

// rangeHandler serves body with HTTP range support and counts the ranged
// GETs, which is how the controller reads a remote GGUF header.
func rangeHandler(body []byte, rangedGets *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("ETag", `"v1"`)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if rng := r.Header.Get("Range"); rng != "" && strings.HasPrefix(rng, "bytes=") {
			var start, end int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err == nil {
				rangedGets.Add(1)
				if end >= len(body) {
					end = len(body) - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[start : end+1])
				return
			}
		}
		_, _ = w.Write(body)
	}
}

// rangeServer serves rangeHandler on a test server.
func rangeServer(t *testing.T, body []byte, rangedGets *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(rangeHandler(body, rangedGets))
	t.Cleanup(srv.Close)
	return srv
}

// A Model that went Ready under v0.10.19 keeps its status.gguf, and the
// controller only parsed GGUF metadata while status.gguf was nil, so the
// poolingType field added in #2608 was never filled in. An embedding
// InferenceService on it then lost the --pooling last that v0.10.19 always
// passed, and on a GGUF with no pooling_type llama.cpp falls back to pooling
// none, which /v1/embeddings rejects. The Ready cache-hit path must read the
// cached file's header once and record the pooling type.
func TestReadyCachedModelBackfillsPoolingType(t *testing.T) {
	dir := t.TempDir()
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "embed", Namespace: "default", UID: types.UID("uid-local"), Generation: 1},
		Spec:       inferencev1alpha1.ModelSpec{Source: "/models/qwen3-embedding.gguf"},
	}
	cacheKey := computeCacheKey(model.Spec.Source)
	model.Status.Phase = PhaseReady
	model.Status.CacheKey = cacheKey
	model.Status.GGUF = preUpgradeGGUFStatus()
	model.Status.Path = canonicalModelPath(dir, model)
	availableFor(model)
	// No qwen3.pooling_type key: a decoder-only embedder.
	if err := os.WriteFile(model.Status.Path, buildTestLayoutGGUF("qwen3", nil), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	r := newModelReconcilerWithStatus(t, model.DeepCopy())
	skip, _, err := r.handleReadyCachedModel(context.Background(), stored(t, r, "embed"), cacheKey)
	if err != nil {
		t.Fatalf("handleReadyCachedModel: %v", err)
	}
	if !skip {
		t.Fatal("a Ready Model with a current cached file must still skip the rest of the reconcile")
	}

	after := stored(t, r, "embed")
	if got := after.Status.GGUF.PoolingType; got != gguf.PoolingTypeUnspecified {
		t.Fatalf("stored status.gguf.poolingType = %q, want %q: an upgraded Model must record that its GGUF has no pooling type, "+
			"or its embedding service gets no --pooling and /v1/embeddings fails", got, gguf.PoolingTypeUnspecified)
	}
	if after.Status.GGUF.LayerCount != 28 {
		t.Errorf("LayerCount = %d, want 28: the backfill must only add poolingType", after.Status.GGUF.LayerCount)
	}
}

// The same upgrade gap on a remote http(s) source: the controller read the
// header with a range request when the Model first went Ready, and the Ready
// early exit never read it again.
func TestReadyRemoteModelBackfillsPoolingType(t *testing.T) {
	var rangedGets atomic.Int32
	srv := rangeServer(t, buildTestLayoutGGUF("bert", []layoutKey{{"pooling_type", 1}}), &rangedGets)

	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "bge", Namespace: "default", UID: types.UID("uid-remote"), Generation: 1},
		Spec:       inferencev1alpha1.ModelSpec{Source: srv.URL + "/bge.gguf"},
	}
	model.Status.Phase = PhaseReady
	model.Status.CacheKey = computeCacheKey(model.Spec.Source)
	model.Status.GGUF = preUpgradeGGUFStatus()
	model.Status.GGUF.Architecture = "bert"
	availableFor(model)

	r := newModelReconcilerWithStatus(t, model.DeepCopy())
	r.AllowedRemoteHosts = testRemoteHosts
	if _, _, err := r.reconcileBySourceType(context.Background(), stored(t, r, "bge")); err != nil {
		t.Fatalf("reconcileBySourceType: %v", err)
	}

	if got := stored(t, r, "bge").Status.GGUF.PoolingType; got != "mean" {
		t.Fatalf("stored status.gguf.poolingType = %q, want %q", got, "mean")
	}
}

// A header whose pooling type still reads as "" (an unrecognized value) must
// not be re-read on every reconcile: the remote read is a network request, and
// a Ready Model is reconciled on every watch event and resync. One attempt per
// Model per controller process, and no status write when nothing was learned.
func TestPoolingTypeBackfillReadsTheHeaderOnce(t *testing.T) {
	var rangedGets atomic.Int32
	srv := rangeServer(t, buildTestLayoutGGUF("bert", []layoutKey{{"pooling_type", 9}}), &rangedGets)

	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "odd", Namespace: "default", UID: types.UID("uid-odd"), Generation: 1},
		Spec:       inferencev1alpha1.ModelSpec{Source: srv.URL + "/odd.gguf"},
	}
	model.Status.Phase = PhaseReady
	model.Status.CacheKey = computeCacheKey(model.Spec.Source)
	model.Status.GGUF = preUpgradeGGUFStatus()
	availableFor(model)

	r := newModelReconcilerWithStatus(t, model.DeepCopy())
	r.AllowedRemoteHosts = testRemoteHosts
	for i := 0; i < 3; i++ {
		m := stored(t, r, "odd")
		if _, _, err := r.reconcileBySourceType(context.Background(), m); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if m.Status.GGUF.PoolingType != "" {
			t.Fatalf("reconcile %d: poolingType = %q, want it left empty for an unrecognized value", i, m.Status.GGUF.PoolingType)
		}
	}
	if got := rangedGets.Load(); got != 1 {
		t.Fatalf("ranged header reads = %d over three reconciles, want 1", got)
	}
}

// flakyRangeServer serves body like rangeServer, except that every request
// fails with 503 while down is set: a host that is briefly unreachable or
// rate-limiting the first read after an upgrade. It counts every GET, since
// the GGUF reader falls back from a ranged GET to streaming the body.
func flakyRangeServer(t *testing.T, body []byte, down *atomic.Bool, gets *atomic.Int32) *httptest.Server {
	t.Helper()
	serve := rangeHandler(body, &atomic.Int32{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serve(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A header read that fails must not use up the attempt: the Model it was
// for is exactly one whose embedding service is broken until the value is
// recorded. Once the retry interval has passed, the next reconcile reads
// again and records it.
func TestPoolingTypeBackfillRetriesAFailedRead(t *testing.T) {
	old := poolingBackfillRetryAfter
	poolingBackfillRetryAfter = 0
	t.Cleanup(func() { poolingBackfillRetryAfter = old })

	var down atomic.Bool
	down.Store(true)
	srv := flakyRangeServer(t, buildTestLayoutGGUF("qwen3", nil), &down, &atomic.Int32{})

	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "flaky", Namespace: "default", UID: types.UID("uid-flaky"), Generation: 1},
		Spec:       inferencev1alpha1.ModelSpec{Source: srv.URL + "/flaky.gguf"},
	}
	model.Status.Phase = PhaseReady
	model.Status.CacheKey = computeCacheKey(model.Spec.Source)
	model.Status.GGUF = preUpgradeGGUFStatus()
	availableFor(model)

	r := newModelReconcilerWithStatus(t, model.DeepCopy())
	r.AllowedRemoteHosts = testRemoteHosts
	if _, _, err := r.reconcileBySourceType(context.Background(), stored(t, r, "flaky")); err != nil {
		t.Fatalf("reconcile while the host is down: %v", err)
	}
	if got := stored(t, r, "flaky").Status.GGUF.PoolingType; got != "" {
		t.Fatalf("poolingType = %q after a failed read, want it still empty", got)
	}

	down.Store(false)
	if _, _, err := r.reconcileBySourceType(context.Background(), stored(t, r, "flaky")); err != nil {
		t.Fatalf("reconcile once the host is back: %v", err)
	}
	if got := stored(t, r, "flaky").Status.GGUF.PoolingType; got != gguf.PoolingTypeUnspecified {
		t.Fatalf("poolingType = %q once the host is back, want %q: a failed read must not use up the attempt", got, gguf.PoolingTypeUnspecified)
	}
}

// Within the retry interval a failed read is not repeated, so a host that
// stays unreachable (an air-gapped cluster) is not asked on every reconcile.
func TestPoolingTypeBackfillSpacesOutRetries(t *testing.T) {
	var down atomic.Bool
	var requests atomic.Int32
	down.Store(true)
	srv := flakyRangeServer(t, buildTestLayoutGGUF("qwen3", nil), &down, &requests)

	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "airgap", Namespace: "default", UID: types.UID("uid-airgap"), Generation: 1},
		Spec:       inferencev1alpha1.ModelSpec{Source: srv.URL + "/airgap.gguf"},
	}
	model.Status.Phase = PhaseReady
	model.Status.CacheKey = computeCacheKey(model.Spec.Source)
	model.Status.GGUF = preUpgradeGGUFStatus()
	availableFor(model)

	r := newModelReconcilerWithStatus(t, model.DeepCopy())
	r.AllowedRemoteHosts = testRemoteHosts
	if _, _, err := r.reconcileBySourceType(context.Background(), stored(t, r, "airgap")); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	// The reader may make more than one GET within one attempt (a ranged read,
	// then the streaming fallback); what matters is that later reconciles
	// inside the interval make none.
	first := requests.Load()
	if first == 0 {
		t.Fatal("no GET at all: the first reconcile must attempt the header")
	}
	for i := 0; i < 3; i++ {
		if _, _, err := r.reconcileBySourceType(context.Background(), stored(t, r, "airgap")); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
	}
	if got := requests.Load(); got != first {
		t.Fatalf("GETs grew from %d to %d inside the retry interval", first, got)
	}
}
