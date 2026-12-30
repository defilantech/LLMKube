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

package ingress

import (
	"net/http"
	"net/url"
	"testing"
)

func TestWithAPIPrefix(t *testing.T) {
	for _, tc := range []struct{ prefix, path, rawPath, wantPath, wantRawPath string }{
		{"/inference/v1", "/v1/chat/completions", "", "/inference/v1/chat/completions", ""},
		{"/inference/v1", "/v1", "", "/inference/v1", ""},
		{"/inference/v1", "/v1/models/a b", "/v1/models/a%20b", "/inference/v1/models/a b", "/inference/v1/models/a%20b"},
		{"/inference/v1", "/health", "", "/health", ""},
		{"/inference/v1", "/metrics", "", "/metrics", ""},
		{"/inference/v1", "/v10/x", "", "/v10/x", ""},
		{"", "/v1/chat/completions", "", "/v1/chat/completions", ""},
	} {
		u := &url.URL{Path: tc.path, RawPath: tc.rawPath}
		WithAPIPrefix(u, tc.prefix)
		if u.Path != tc.wantPath || u.RawPath != tc.wantRawPath {
			t.Errorf("WithAPIPrefix(%q, %q) = %q (raw %q), want %q (raw %q)", tc.path, tc.prefix, u.Path, u.RawPath,
				tc.wantPath, tc.wantRawPath)
		}
	}
}

// TestServer_DaemonRouteGetsItsAPIPrefix: an allowed /v1 request to a daemon
// MetalRuntime reaches the daemon under its apiPrefix.
func TestServer_DaemonRouteGetsItsAPIPrefix(t *testing.T) {
	fx := newFixture(t, nil)
	fx.router.set("a/glimmer", Route{Runtime: "magnitude", Port: fx.engine.port, Ready: true,
		APIPrefix: "/inference/v1"})
	rec := fx.do(newReq(http.MethodPost, "a/glimmer", tokA, "/v1/chat/completions"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %q), want 200", rec.Code, rec.Body.String())
	}
	if got := fx.engine.lastRequest().URL.Path; got != "/inference/v1/chat/completions" {
		t.Errorf("the daemon got %q, want /inference/v1/chat/completions", got)
	}
	if rec := fx.do(newReq(http.MethodPost, "a/glimmer", tokA, "/inference/v1/chat/completions")); rec.Code !=
		http.StatusForbidden {
		t.Errorf("a request already under the apiPrefix got %d, want 403: the allowlist judges /v1", rec.Code)
	}
}

// TestAllowed_EngineRoutes: a route an engine declares is allowed for that
// method and exact path, and nothing else is.
func TestAllowed_EngineRoutes(t *testing.T) {
	systemone := EngineRoute{Method: http.MethodPost, Path: "/v1/systemone"}
	if !Allowed("laya-hailo10h", http.MethodPost, "/v1/systemone", systemone) {
		t.Error("a declared route is refused")
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/systemone"},
		{http.MethodPost, "/v1/systemone/"},
		{http.MethodPost, "/v1/systemone/x"},
		{http.MethodPost, "/v1//systemone"},
		{http.MethodPost, "/v1/./systemone"},
		{http.MethodPost, "/v1/systemtwo"},
	} {
		if Allowed("laya-hailo10h", tc.method, tc.path, systemone) {
			t.Errorf("%s %s is allowed by a route for POST /v1/systemone", tc.method, tc.path)
		}
	}
	if Allowed("laya-hailo10h", http.MethodPost, "/v1/systemone") {
		t.Error("an undeclared route is allowed")
	}
	if !Allowed("laya-hailo10h", http.MethodGet, "/health", systemone) {
		t.Error("declaring a route took away a common route")
	}
}

// TestServer_EngineRouteReachesTheEngine: a request on a route the engine
// declares reaches it through the ingress, and is refused for an engine that
// does not declare it.
func TestServer_EngineRouteReachesTheEngine(t *testing.T) {
	fx := newFixture(t, nil)
	fx.router.set("a/laya", Route{Runtime: "laya-hailo10h", Port: fx.engine.port, Ready: true,
		EngineRoutes: []EngineRoute{{Method: http.MethodPost, Path: "/v1/systemone"}}})
	if rec := fx.do(newReq(http.MethodPost, "a/laya", tokA, "/v1/systemone")); rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %q), want 200", rec.Code, rec.Body.String())
	}
	if got := fx.engine.lastRequest().URL.Path; got != "/v1/systemone" {
		t.Errorf("the engine got %q, want /v1/systemone", got)
	}
	fx.router.set("a/other", Route{Runtime: "laya-hailo10h", Port: fx.engine.port, Ready: true})
	if rec := fx.do(newReq(http.MethodPost, "a/other", tokA, "/v1/systemone")); rec.Code != http.StatusForbidden {
		t.Errorf("an engine without the route got %d, want 403", rec.Code)
	}
}
