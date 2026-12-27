/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

const testBuilderNs = "router-builder-test"

func ptrInt32B(v int32) *int32 { return &v }

func builderTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := inferencev1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add v1alpha1: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatalf("add appsv1: %v", err)
	}
	if err := rbacv1.AddToScheme(s); err != nil {
		t.Fatalf("add rbacv1: %v", err)
	}
	if err := discoveryv1.AddToScheme(s); err != nil {
		t.Fatalf("add discoveryv1: %v", err)
	}
	return s
}

// canonicalModelRouter is the "real-world shape" router builder tests
// validate against: one local backend referencing an InferenceService,
// one external backend with credentials, plus the pii fail-closed rule
// and a complex-to-cloud rule.
func canonicalModelRouter() *inferencev1alpha1.ModelRouter {
	return &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "coding-router",
			Namespace: testBuilderNs,
		},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{
				{
					Name:                "local-qwen",
					InferenceServiceRef: &corev1.LocalObjectReference{Name: "qwen3-coder"},
					Tier:                "local",
					Capabilities:        []string{"code", "tools"},
				},
				{
					Name: "cloud-opus",
					External: &inferencev1alpha1.ExternalProvider{
						Provider:             "anthropic",
						Model:                "claude-opus-4-7",
						URL:                  "https://api.anthropic.com",
						CredentialsSecretRef: &corev1.LocalObjectReference{Name: "anthropic-key"},
					},
					Tier:         "cloud",
					Capabilities: []string{"vision"},
				},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:       "pii-stays-local",
					Match:      &inferencev1alpha1.RuleMatch{DataClassification: []string{"pii"}},
					Route:      inferencev1alpha1.RuleRoute{Backends: []string{"local-qwen"}},
					FailClosed: true,
				},
				{
					Name:  "complex-to-cloud",
					Match: &inferencev1alpha1.RuleMatch{TaskComplexity: "complex"},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"cloud-opus", "local-qwen"}},
				},
			},
			DefaultRoute: "local-qwen",
			Policy: &inferencev1alpha1.RouterPolicy{
				Classification: &inferencev1alpha1.ClassificationPolicy{Mode: "header-only"},
				AuditLog:       &inferencev1alpha1.AuditLogPolicy{Sink: "stdout"},
			},
		},
	}
}

func newRouterReconcilerForTest(t *testing.T, mr *inferencev1alpha1.ModelRouter, seeds ...client.Object) *ModelRouterReconciler {
	t.Helper()
	scheme := builderTestScheme(t)
	objs := append([]client.Object{mr}, seeds...)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &ModelRouterReconciler{
		Client: c,
		Scheme: scheme,
	}
}

// TestCompileRouterConfigResolvesLocalBackend verifies that a local
// InferenceServiceRef resolves to the expected in-cluster URL.
func TestCompileRouterConfigResolvesLocalBackend(t *testing.T) {
	mr := canonicalModelRouter()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "qwen3-coder"},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}

	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	if len(cfg.Backends) != 2 {
		t.Fatalf("got %d backends, want 2", len(cfg.Backends))
	}
	wantPrefix := "http://qwen3-coder." + testBuilderNs + ".svc.cluster.local:"
	if !strings.HasPrefix(cfg.Backends[0].Address, wantPrefix) {
		t.Errorf("local backend address = %q, want prefix %q", cfg.Backends[0].Address, wantPrefix)
	}
	// The proxy rewrites the outbound "model" field to this name when a
	// request reaches the backend under a different client-facing alias.
	if cfg.Backends[0].InferenceService != "qwen3-coder" {
		t.Errorf("local backend inferenceService = %q, want qwen3-coder",
			cfg.Backends[0].InferenceService)
	}
	if cfg.Backends[1].InferenceService != "" {
		t.Errorf("cloud backend inferenceService = %q, want empty (external backends carry model)",
			cfg.Backends[1].InferenceService)
	}
	if cfg.Backends[1].CredentialsEnv != "ANTHROPIC_API_KEY" {
		t.Errorf("cloud backend credentials env = %q, want ANTHROPIC_API_KEY", cfg.Backends[1].CredentialsEnv)
	}
	for _, b := range compiled.Backends {
		if !b.Healthy {
			t.Errorf("backend %s should be healthy after resolution, Message=%q", b.Name, b.Message)
		}
	}
}

// TestCompileRouterConfigOMLXServedModel pins the oMLX model-name translation
// (#1972): oMLX serves a model under its model-store directory basename, not
// the InferenceService name, so a backend pointing at an oMLX InferenceService
// must carry that basename as the served model the proxy rewrites to.
func TestCompileRouterConfigOMLXServedModel(t *testing.T) {
	newRouter := func() *inferencev1alpha1.ModelRouter {
		return &inferencev1alpha1.ModelRouter{
			ObjectMeta: metav1.ObjectMeta{Name: "omlx-router", Namespace: testBuilderNs},
			Spec: inferencev1alpha1.ModelRouterSpec{
				Backends: []inferencev1alpha1.RouterBackend{{
					Name:                "omlx",
					InferenceServiceRef: &corev1.LocalObjectReference{Name: "qwen-omlx"},
					Tier:                "local",
				}},
				DefaultRoute: "omlx",
			},
		}
	}

	cases := []struct {
		name        string
		runtime     string
		modelSource string
		seedModel   bool
		wantServed  string
	}{
		{
			name:        "omlx serves the source basename",
			runtime:     inferencev1alpha1.RuntimeOMLX,
			modelSource: "/models/mlx-community/Qwen3.8-27B-4bit",
			seedModel:   true,
			wantServed:  "Qwen3.8-27B-4bit",
		},
		{
			name:        "omlx empty source falls back to the Model name",
			runtime:     inferencev1alpha1.RuntimeOMLX,
			modelSource: "",
			seedModel:   true,
			wantServed:  "qwen-mlx",
		},
		{
			name:       "omlx missing Model leaves the InferenceService fallback",
			runtime:    inferencev1alpha1.RuntimeOMLX,
			seedModel:  false,
			wantServed: "",
		},
		{
			name:        "non-omlx runtime keeps the InferenceService name",
			runtime:     "",
			modelSource: "/models/Qwen3.8-27B-4bit",
			seedModel:   true,
			wantServed:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := newRouter()
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen-omlx", Namespace: testBuilderNs},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:  tc.runtime,
					ModelRef: "qwen-mlx",
				},
			}
			seeds := []client.Object{isvc}
			if tc.seedModel {
				seeds = append(seeds, &inferencev1alpha1.Model{
					ObjectMeta: metav1.ObjectMeta{Name: "qwen-mlx", Namespace: testBuilderNs},
					Spec:       inferencev1alpha1.ModelSpec{Source: tc.modelSource},
				})
			}
			r := newRouterReconcilerForTest(t, mr, seeds...)

			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compileRouterConfig: %v", err)
			}
			if !compiled.Backends[0].Healthy {
				t.Fatalf("backend should stay healthy, Message=%q", compiled.Backends[0].Message)
			}
			var cfg router.Config
			if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
				t.Fatalf("unmarshal compiled JSON: %v", err)
			}
			if cfg.Backends[0].ServedModel != tc.wantServed {
				t.Errorf("ServedModel = %q, want %q", cfg.Backends[0].ServedModel, tc.wantServed)
			}
			if cfg.Backends[0].InferenceService != "qwen-omlx" {
				t.Errorf("InferenceService = %q, want qwen-omlx", cfg.Backends[0].InferenceService)
			}
		})
	}
}

// TestCompileRouterConfigOMLXServedModelWireTag pins the on-disk "servedModel"
// key the router-proxy decodes. Asserting the raw bytes, not a round-trip
// through router.Config, catches a JSON tag rename that would stay green when
// both sides share the Go type.
func TestCompileRouterConfigOMLXServedModelWireTag(t *testing.T) {
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "omlx-router", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{{
				Name:                "omlx",
				InferenceServiceRef: &corev1.LocalObjectReference{Name: "qwen-omlx"},
				Tier:                "local",
			}},
			DefaultRoute: "omlx",
		},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-omlx", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  inferencev1alpha1.RuntimeOMLX,
			ModelRef: "qwen-mlx",
		},
	}
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-mlx", Namespace: testBuilderNs},
		Spec:       inferencev1alpha1.ModelSpec{Source: "/models/mlx-community/Qwen3.8-27B-4bit"},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, model)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	if !strings.Contains(string(compiled.JSON), `"servedModel": "Qwen3.8-27B-4bit"`) {
		t.Errorf("compiled JSON lacks the servedModel wire key:\n%s", compiled.JSON)
	}
}

// TestCompileRouterConfigEndpointResolution verifies opt-in endpoint resolution
// (#1812): with resolution=endpoint the backend compiles the Service identity
// the proxy watches, keeps the Service DNS name as the fallback, and no pod IPs.
func TestCompileRouterConfigEndpointResolution(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "qwen3-coder",
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret, endpointSliceFor(true, "10.0.0.1", "10.0.0.2"))

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	b := cfg.Backends[0]
	if len(b.Endpoints) != 0 {
		t.Errorf("endpoints = %v, want none: the proxy tracks pods itself", b.Endpoints)
	}
	want := &router.EndpointSource{Namespace: testBuilderNs, Service: "qwen3-coder", Port: 8080}
	if b.EndpointSource == nil || *b.EndpointSource != *want {
		t.Errorf("endpointSource = %+v, want %+v", b.EndpointSource, want)
	}
	if !strings.Contains(b.Address, "qwen3-coder."+testBuilderNs+".svc.cluster.local") {
		t.Errorf("fallback address = %q, want the Service DNS name", b.Address)
	}
}

// TestCompileRouterConfigEndpointResolutionFallback covers the two negative
// cases: the default service resolution compiles no endpoints even when
// EndpointSlices exist, and an endpoint backend with no ready pods falls back
// to the Service DNS name with a status message.
func TestCompileRouterConfigEndpointResolutionFallback(t *testing.T) {
	mr := canonicalModelRouter() // default resolution is service
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "qwen3-coder",
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	slices := endpointSliceFor(false, "10.0.0.9")

	service := newRouterReconcilerForTest(t, mr, isvc, secret, slices)
	compiled, err := service.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig (service): %v", err)
	}
	var serviceCfg router.Config
	if err := json.Unmarshal(compiled.JSON, &serviceCfg); err != nil {
		t.Fatalf("unmarshal service JSON: %v", err)
	}
	if len(serviceCfg.Backends[0].Endpoints) != 0 {
		t.Errorf("service resolution compiled endpoints %v, want none", serviceCfg.Backends[0].Endpoints)
	}

	mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
	endpoint := newRouterReconcilerForTest(t, mr, isvc, secret, slices)
	compiledEP, err := endpoint.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig (endpoint): %v", err)
	}
	var endpointCfg router.Config
	if err := json.Unmarshal(compiledEP.JSON, &endpointCfg); err != nil {
		t.Fatalf("unmarshal endpoint JSON: %v", err)
	}
	if len(endpointCfg.Backends[0].Endpoints) != 0 {
		t.Errorf("no ready pods compiled endpoints %v, want none", endpointCfg.Backends[0].Endpoints)
	}
	if !strings.Contains(endpointCfg.Backends[0].Address, "qwen3-coder."+testBuilderNs+".svc.cluster.local") {
		t.Errorf("fallback address = %q, want the Service DNS name", endpointCfg.Backends[0].Address)
	}
	for _, b := range compiledEP.Backends {
		if b.Name != "local-qwen" {
			continue
		}
		if b.Healthy {
			t.Error("backend with no ready endpoints should report unhealthy")
		}
		if !strings.Contains(b.Message, "no ready endpoints") {
			t.Errorf("status message = %q, want it to mention the missing endpoints", b.Message)
		}
	}
}

// endpointSliceFor builds an EndpointSlice labelled for the qwen3-coder
// Service, so the router config builder's service-name selector finds it.
func endpointSliceFor(ready bool, addrs ...string) *discoveryv1.EndpointSlice {
	const service, namespace = "qwen3-coder", testBuilderNs
	eps := make([]discoveryv1.Endpoint, 0, len(addrs))
	for _, a := range addrs {
		eps = append(eps, discoveryv1.Endpoint{
			Addresses:  []string{a},
			Conditions: discoveryv1.EndpointConditions{Ready: &ready},
		})
	}
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      service + "-slices",
			Namespace: namespace,
			Labels:    map[string]string{"kubernetes.io/service-name": sanitizeDNSName(service)},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   eps,
	}
}

// TestCompileRouterConfigMissingInferenceService confirms that a missing
// local InferenceService produces an unhealthy backend status. The
// proxy's Validate() rejects empty addresses, so the overall compile
// errors out; callers patch the failure into the Available condition.
func TestCompileRouterConfigMissingInferenceService(t *testing.T) {
	mr := canonicalModelRouter()
	r := newRouterReconcilerForTest(t, mr) // no InferenceService or Secret seeded
	_, err := r.compileRouterConfig(context.Background(), mr)
	if err == nil {
		t.Fatal("expected validation error when InferenceService is missing")
	}
}

// TestCompileRouterConfigMissingSecretKey surfaces a Secret-missing-key
// as a per-backend Healthy=false status. The local backend still
// resolves cleanly so the wire shape passes validation.
func TestCompileRouterConfigMissingSecretKey(t *testing.T) {
	mr := canonicalModelRouter()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"WRONG_KEY": []byte("ignored")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	cloud := compiled.Backends[1]
	if cloud.Name != "cloud-opus" {
		t.Fatalf("unexpected ordering: %+v", compiled.Backends)
	}
	if cloud.Healthy {
		t.Error("cloud backend should be unhealthy when credentials key is missing")
	}
	if !strings.Contains(cloud.Message, "missing key") {
		t.Errorf("cloud backend Message = %q, want missing-key error", cloud.Message)
	}
}

// TestCompileRouterConfigExternalNoSecretSkipsCredentials covers the
// "auth-less external backend" path (e.g. an in-cluster OpenAI-shape
// mock, a LiteLLM proxy that handles auth on its own side, a non-
// LLMKube vLLM): when no credentialsSecretRef is provided, the
// controller must NOT inject a well-known credentials env name into
// the compiled config, or the proxy would refuse to dispatch with
// "credentials env X is unset" even though the backend never needed
// auth.
func TestCompileRouterConfigExternalNoSecretSkipsCredentials(t *testing.T) {
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-auth-router",
			Namespace: testBuilderNs,
		},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{
				{
					Name: "local-mock",
					External: &inferencev1alpha1.ExternalProvider{
						Provider: "openai",
						Model:    "stub",
						URL:      "http://mock.example.svc.cluster.local:8080",
					},
					Tier: "local",
				},
			},
			DefaultRoute: "local-mock",
		},
	}
	r := newRouterReconcilerForTest(t, mr)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}

	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	if got := cfg.Backends[0].CredentialsEnv; got != "" {
		t.Errorf("external backend without secret got CredentialsEnv = %q, want empty", got)
	}
	if !compiled.Backends[0].Healthy {
		t.Errorf("backend should be Healthy=true when no secret is required, Message=%q",
			compiled.Backends[0].Message)
	}
}

// TestResolveExternalURLProviderDefaults covers the URL-defaulting
// matrix added for issue #438: first-party providers get their
// published endpoint when url is omitted, litellm gets the operator-
// configured cluster default (or a clear error when neither is set),
// and providers without a built-in default require an explicit url.
func TestResolveExternalURLProviderDefaults(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		url        string
		litellmDef string
		wantAddr   string
		wantMsg    string
	}{
		{
			name:     "explicit url always wins",
			provider: "anthropic",
			url:      "https://eu.api.anthropic.com",
			wantAddr: "https://eu.api.anthropic.com",
		},
		{
			name:     "anthropic default",
			provider: "anthropic",
			wantAddr: "https://api.anthropic.com",
		},
		{
			name:     "openai default",
			provider: "openai",
			wantAddr: "https://api.openai.com",
		},
		{
			name:       "litellm with operator default",
			provider:   "litellm",
			litellmDef: "http://litellm.litellm.svc.cluster.local:4000",
			wantAddr:   "http://litellm.litellm.svc.cluster.local:4000",
		},
		{
			name:     "litellm without default returns error",
			provider: "litellm",
			wantMsg:  "default-litellm-url",
		},
		{
			name:     "bedrock requires explicit url",
			provider: "bedrock",
			wantMsg:  "no built-in default",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &ModelRouterReconciler{DefaultLiteLLMURL: tc.litellmDef}
			gotAddr, gotMsg := r.resolveExternalURL(&inferencev1alpha1.ExternalProvider{
				Provider: tc.provider,
				URL:      tc.url,
			})
			if gotAddr != tc.wantAddr {
				t.Errorf("address = %q, want %q", gotAddr, tc.wantAddr)
			}
			if tc.wantMsg == "" {
				if gotMsg != "" {
					t.Errorf("unexpected message: %q", gotMsg)
				}
			} else if !strings.Contains(gotMsg, tc.wantMsg) {
				t.Errorf("message = %q, want substring %q", gotMsg, tc.wantMsg)
			}
		})
	}
}

// TestCompileRouterConfigDefaultsAnthropicURL exercises the full
// compile path with an Anthropic backend missing url: the wire config
// and BackendStatus.Address must both pick up https://api.anthropic.com.
func TestCompileRouterConfigDefaultsAnthropicURL(t *testing.T) {
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-url-router",
			Namespace: testBuilderNs,
		},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{
				{
					Name: "cloud-anthropic",
					External: &inferencev1alpha1.ExternalProvider{
						Provider: "anthropic",
						Model:    "claude-opus-4-7",
					},
					Tier: "cloud",
				},
			},
			DefaultRoute: "cloud-anthropic",
		},
	}
	r := newRouterReconcilerForTest(t, mr)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := cfg.Backends[0].Address; got != "https://api.anthropic.com" {
		t.Errorf("wire Address = %q, want https://api.anthropic.com", got)
	}
	if got := compiled.Backends[0].Address; got != "https://api.anthropic.com" {
		t.Errorf("status Address = %q, want https://api.anthropic.com", got)
	}
	if !compiled.Backends[0].Healthy {
		t.Errorf("backend should be Healthy, Message=%q", compiled.Backends[0].Message)
	}
}

// TestCompileRouterConfigLiteLLMMissingURLFails confirms a litellm
// backend without url AND no operator default surfaces a clear
// Healthy=false status; the controller doesn't silently emit an empty
// Address that the proxy would later reject with a worse error.
func TestCompileRouterConfigLiteLLMMissingURLFails(t *testing.T) {
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "litellm-missing-router",
			Namespace: testBuilderNs,
		},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{
				{
					Name: "cloud-litellm",
					External: &inferencev1alpha1.ExternalProvider{
						Provider: "litellm",
						Model:    "claude-opus-4-7",
					},
					Tier: "cloud",
				},
			},
			DefaultRoute: "cloud-litellm",
		},
	}
	r := newRouterReconcilerForTest(t, mr) // no DefaultLiteLLMURL set

	_, err := r.compileRouterConfig(context.Background(), mr)
	if err == nil {
		t.Fatal("expected validation error for empty address")
	}
	if !strings.Contains(err.Error(), "address") &&
		!strings.Contains(err.Error(), "url") {
		t.Errorf("error %q should mention address/url shape", err.Error())
	}
}

// TestRouterDeploymentBuilder pins the deployment shape this PR
// contracts on for downstream callers (CI smoke tests, future
// production users).
func TestRouterDeploymentBuilder(t *testing.T) {
	mr := canonicalModelRouter()
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "deadbeef"})

	if got := dep.Name; got != "coding-router-router-proxy" {
		t.Errorf("Deployment name = %q", got)
	}
	if *dep.Spec.Replicas != 1 {
		t.Errorf("default replicas = %d, want 1", *dep.Spec.Replicas)
	}

	pod := dep.Spec.Template
	if pod.Annotations[routerProxyConfigHashAnnotation] != "deadbeef" {
		t.Errorf("config hash annotation = %q", pod.Annotations[routerProxyConfigHashAnnotation])
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("got %d containers, want 1", len(pod.Spec.Containers))
	}
	c := pod.Spec.Containers[0]
	if c.Image != "ghcr.io/test/router-proxy:v1" {
		t.Errorf("image = %q, want flag-provided override", c.Image)
	}
	if !strings.Contains(strings.Join(c.Args, " "), routerProxyConfigMountPath+"/"+routerProxyConfigKey) {
		t.Errorf("--config arg missing; args=%v", c.Args)
	}
	if c.SecurityContext == nil || c.SecurityContext.RunAsNonRoot == nil || !*c.SecurityContext.RunAsNonRoot {
		t.Error("container SecurityContext must set RunAsNonRoot=true")
	}
	if c.SecurityContext == nil || c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("container SecurityContext must set ReadOnlyRootFilesystem=true")
	}
	if !hasConfigVolume(pod.Spec.Volumes) {
		t.Error("pod spec must mount router-config volume")
	}
	if !hasEnvFromSecret(c.EnvFrom, "anthropic-key") {
		t.Errorf("container envFrom must reference anthropic-key; got %+v", c.EnvFrom)
	}
}

// TestRouterDeploymentBuilderRespectsOverrides validates that
// spec.proxy.{replicas,image} take precedence over the controller's
// flag defaults.
func TestRouterDeploymentBuilderRespectsOverrides(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{
		Replicas: ptrInt32B(3),
		Image:    "registry.internal/router-proxy:custom",
	}
	r := &ModelRouterReconciler{RouterProxyImage: "should-be-overridden"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})
	if *dep.Spec.Replicas != 3 {
		t.Errorf("replicas override = %d, want 3", *dep.Spec.Replicas)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "registry.internal/router-proxy:custom" {
		t.Errorf("image = %q, want spec.proxy.image override", got)
	}
}

// TestRouterDeploymentBuilderNodeSelector checks that spec.proxy.nodeSelector
// pins the proxy pod: the map reaches the Pod spec so operators can keep the
// proxy on nodes that actually have its image (e.g. a node-local registry).
func TestRouterDeploymentBuilderNodeSelector(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{
		NodeSelector: map[string]string{"kubernetes.io/hostname": "corsair"},
	}
	r := &ModelRouterReconciler{RouterProxyImage: "img"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})
	got := dep.Spec.Template.Spec.NodeSelector
	if got["kubernetes.io/hostname"] != "corsair" {
		t.Errorf("pod NodeSelector = %v, want kubernetes.io/hostname=corsair", got)
	}
}

// TestRouterDeploymentBuilderNodeSelectorDefault confirms an unset
// spec.proxy.nodeSelector leaves the Pod spec's NodeSelector nil rather than an
// empty map, so the proxy schedules anywhere by default.
func TestRouterDeploymentBuilderNodeSelectorDefault(t *testing.T) {
	dep := (&ModelRouterReconciler{RouterProxyImage: "img"}).
		newRouterDeployment(canonicalModelRouter(), &compiledConfig{Hash: "hash"})
	if dep.Spec.Template.Spec.NodeSelector != nil {
		t.Errorf("pod NodeSelector = %v, want nil when spec.proxy.nodeSelector unset",
			dep.Spec.Template.Spec.NodeSelector)
	}
}

// TestRouterDeploymentBuilderRevisionHistoryLimit checks that
// spec.proxy.revisionHistoryLimit reaches the Deployment, and that
// omitting it defaults to 3 old ReplicaSets, and that the setting does not
// alter the pod template (so no proxy pods restart).
func TestRouterDeploymentBuilderRevisionHistoryLimit(t *testing.T) {
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}

	depDefault := r.newRouterDeployment(canonicalModelRouter(), &compiledConfig{Hash: "hash"})
	if depDefault.Spec.RevisionHistoryLimit == nil {
		t.Fatalf("revisionHistoryLimit = nil, want 3 when unset")
	}
	if got := *depDefault.Spec.RevisionHistoryLimit; got != 3 {
		t.Errorf("revisionHistoryLimit = %d, want 3 when unset", got)
	}

	for _, want := range []int32{0, 7} {
		mr := canonicalModelRouter()
		mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{
			RevisionHistoryLimit: ptrInt32B(want),
		}
		dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})
		if dep.Spec.RevisionHistoryLimit == nil {
			t.Fatalf("revisionHistoryLimit = nil, want %d", want)
		}
		if got := *dep.Spec.RevisionHistoryLimit; got != want {
			t.Errorf("revisionHistoryLimit = %d, want %d", got, want)
		}
		if !reflect.DeepEqual(dep.Spec.Template, depDefault.Spec.Template) {
			t.Errorf("pod template changed with revisionHistoryLimit=%d; would restart proxy pods", want)
		}
	}
}

// TestRouterDeploymentBuilderQuarantineDuration covers the
// spec.proxy.quarantineDuration plumbing: the controller has to
// render the value as a --quarantine-duration flag on the proxy
// container so the operator-side knob actually reaches the binary.
func TestRouterDeploymentBuilderQuarantineDuration(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{
		QuarantineDuration: &metav1.Duration{Duration: 2 * time.Second},
	}
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})

	args := dep.Spec.Template.Spec.Containers[0].Args
	var found bool
	for i, a := range args {
		if a == "--quarantine-duration" && i+1 < len(args) {
			found = true
			if args[i+1] != "2s" {
				t.Errorf("--quarantine-duration value = %q, want 2s", args[i+1])
			}
		}
	}
	if !found {
		t.Errorf("--quarantine-duration flag not rendered; args = %v", args)
	}
}

// TestRouterDeploymentBuilderQuarantineDefault confirms the proxy
// keeps its compiled-in 15s default when the user did NOT set
// spec.proxy.quarantineDuration. We explicitly do NOT pass the flag
// in that case so future default changes (eg moving to 30s) take
// effect without the user having to redeploy.
func TestRouterDeploymentBuilderQuarantineDefault(t *testing.T) {
	mr := canonicalModelRouter()
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})

	for _, a := range dep.Spec.Template.Spec.Containers[0].Args {
		if a == "--quarantine-duration" {
			t.Errorf("--quarantine-duration must be omitted when unset; args = %v",
				dep.Spec.Template.Spec.Containers[0].Args)
		}
	}
}

// TestRouterDeploymentBuilderResponseHeaderTimeoutRendered covers the
// spec.proxy.responseHeaderTimeout plumbing added for #457.
func TestRouterDeploymentBuilderResponseHeaderTimeoutRendered(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{
		ResponseHeaderTimeout: &metav1.Duration{Duration: 90 * time.Second},
	}
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})

	args := dep.Spec.Template.Spec.Containers[0].Args
	var found bool
	for i, a := range args {
		if a == "--response-header-timeout" && i+1 < len(args) {
			found = true
			if args[i+1] != "1m30s" {
				t.Errorf("--response-header-timeout value = %q, want 1m30s", args[i+1])
			}
		}
	}
	if !found {
		t.Errorf("--response-header-timeout flag not rendered; args = %v", args)
	}
}

// TestRouterDeploymentBuilderStreamIdleTimeout covers the
// spec.proxy.streamIdleTimeout plumbing (#2024): rendered when set, omitted
// when unset so existing routers keep their pod template on upgrade.
func TestRouterDeploymentBuilderStreamIdleTimeout(t *testing.T) {
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}

	mr := canonicalModelRouter()
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{
		StreamIdleTimeout: &metav1.Duration{Duration: 45 * time.Second},
	}
	args := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"}).Spec.Template.Spec.Containers[0].Args
	var found bool
	for i, a := range args {
		if a == "--stream-idle-timeout" && i+1 < len(args) {
			found = true
			if args[i+1] != "45s" {
				t.Errorf("--stream-idle-timeout value = %q, want 45s", args[i+1])
			}
		}
	}
	if !found {
		t.Errorf("--stream-idle-timeout flag not rendered; args = %v", args)
	}

	unset := canonicalModelRouter()
	for _, a := range r.newRouterDeployment(unset, &compiledConfig{Hash: "hash"}).Spec.Template.Spec.Containers[0].Args {
		if a == "--stream-idle-timeout" {
			t.Errorf("--stream-idle-timeout must be omitted when unset")
		}
	}
}

// TestRouterDeploymentBuilderResponseHeaderTimeoutDefault is the
// inverse: with spec.proxy.responseHeaderTimeout unset the flag must
// be omitted so the proxy honors its compiled-in 120s default and
// future default tweaks land without manifest churn.
func TestRouterDeploymentBuilderResponseHeaderTimeoutDefault(t *testing.T) {
	mr := canonicalModelRouter()
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})

	for _, a := range dep.Spec.Template.Spec.Containers[0].Args {
		if a == "--response-header-timeout" {
			t.Errorf("--response-header-timeout must be omitted when unset; args = %v",
				dep.Spec.Template.Spec.Containers[0].Args)
		}
	}
}

// TestCompileRouterConfigCopiesRuleTimeout pins that
// ModelRouter.spec.rules[].timeout flows through translateRule into
// the wire-shape Rule.Timeout the proxy reads. Without this the
// per-rule override is invisible at dispatch time.
func TestCompileRouterConfigCopiesRuleTimeout(t *testing.T) {
	mr := canonicalModelRouter()
	// Annotate the first rule with a timeout the proxy would honor.
	mr.Spec.Rules[0].Timeout = &metav1.Duration{Duration: 7 * time.Second}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)
	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.Rules[0].Timeout != 7*time.Second {
		t.Errorf("rule timeout = %v, want 7s", cfg.Rules[0].Timeout)
	}
}

// TestCompileRouterConfigCopiesBudgetsAndCost pins that ModelRouter
// policy budgets and backend pricing reach the proxy wire config (#434):
// without this translation a budget is validated but never enforced, and a
// dollar budget can never be charged.
func TestCompileRouterConfigCopiesBudgetsAndCost(t *testing.T) {
	mr := canonicalModelRouter()
	maxTokens := int64(1000)
	mr.Spec.Policy.Budgets = []inferencev1alpha1.BudgetSpec{
		{Name: "router-cap", Scope: "router", WindowSeconds: 3600, MaxTokens: &maxTokens},
		{Name: "team-cap", Scope: "team", HeaderKey: "x-llmkube-team", WindowSeconds: 600, MaxUSD: "1.50"},
		{Name: "rule-cap", Scope: "rule", RuleName: "pii-stays-local", WindowSeconds: 3600, MaxTokens: &maxTokens},
	}
	// Every backend needs pricing: the team-cap budget sets maxUSD, and a
	// dollar budget requires pricing on every backend.
	for i := range mr.Spec.Backends {
		mr.Spec.Backends[i].CostPerMillionTokens = &inferencev1alpha1.TokenCost{
			PromptUSD:     "0.50",
			CompletionUSD: "1.50",
		}
	}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)
	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(cfg.Policy.Budgets) != 3 {
		t.Fatalf("got %d budgets on the wire, want 3", len(cfg.Policy.Budgets))
	}
	byName := map[string]router.Budget{}
	for _, b := range cfg.Policy.Budgets {
		byName[b.Name] = b
	}
	if b := byName["router-cap"]; b.Scope != router.BudgetScopeRouter || b.MaxTokens != 1000 || b.Window != time.Hour {
		t.Errorf("router-cap = %+v, want scope=router maxTokens=1000 window=1h", b)
	}
	if b := byName["team-cap"]; b.Scope != router.BudgetScopeTeam || b.HeaderKey != "x-llmkube-team" ||
		b.Window != 10*time.Minute || b.MaxUSD != 1.5 {
		t.Errorf("team-cap = %+v, want scope=team header=x-llmkube-team window=10m maxUSD=1.5", b)
	}
	if b := byName["rule-cap"]; b.Scope != router.BudgetScopeRule || b.RuleName != "pii-stays-local" {
		t.Errorf("rule-cap = %+v, want scope=rule ruleName=pii-stays-local", b)
	}

	cost := cfg.Backends[0].CostPerMillionTokens
	if cost == nil || cost.PromptUSD != 0.5 || cost.CompletionUSD != 1.5 {
		t.Errorf("backend cost = %+v, want promptUSD=0.5 completionUSD=1.5", cost)
	}
}

// TestCompileRouterConfigCopiesRulePoolActivation pins that
// ModelRouter.spec.rules[].route.poolActivation reaches the wire-shape rule;
// without it every rule silently behaves as Wait.
func TestCompileRouterConfigCopiesRulePoolActivation(t *testing.T) {
	for _, mode := range []string{
		router.PoolActivationWait,
		router.PoolActivationIfIdle,
		router.PoolActivationAnyLoaded,
	} {
		t.Run(mode, func(t *testing.T) {
			mr := canonicalModelRouter()
			mr.Spec.Rules[0].Route.PoolActivation = mode

			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
				Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
			}
			r := newRouterReconcilerForTest(t, mr, isvc, secret)
			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compileRouterConfig: %v", err)
			}
			var cfg router.Config
			if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if cfg.Rules[0].Route.PoolActivation != mode {
				t.Errorf("rule poolActivation = %q, want %q", cfg.Rules[0].Route.PoolActivation, mode)
			}
		})
	}
}

// TestCompileRouterConfigCopiesBackendTimeout pins the equivalent for
// per-backend timeouts.
func TestCompileRouterConfigCopiesBackendTimeout(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Backends[1].Timeout = &metav1.Duration{Duration: 3 * time.Minute}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)
	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.Backends[1].Timeout != 3*time.Minute {
		t.Errorf("backend timeout = %v, want 3m", cfg.Backends[1].Timeout)
	}
}

// TestCompileRouterConfigCopiesDisplayName guards the controller half of
// the per-backend displayName feature (#826): the CRD stores DisplayName
// and the proxy publishes/matches on it, but only if the controller
// actually emits it into config.json. resolveBackend used to drop it, so
// the published id silently fell back to Name. A backend with a
// DisplayName must surface it in the compiled config; one without keeps
// it empty (the proxy then uses Name).
func TestCompileRouterConfigCopiesDisplayName(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Backends[1].DisplayName = "cloud/opus"

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)
	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.Backends[1].DisplayName != "cloud/opus" {
		t.Errorf("backend displayName = %q, want cloud/opus", cfg.Backends[1].DisplayName)
	}
	if cfg.Backends[0].DisplayName != "" {
		t.Errorf("backend without displayName = %q, want empty", cfg.Backends[0].DisplayName)
	}
}

// TestCompileRouterConfigModelInfo pins how a backend's modelInfo reaches
// the proxy wire config (#2248): set fields are copied and win, unset ones
// are filled from capabilities and the InferenceService, and a backend
// without modelInfo compiles to nil even when it lists vision, so routers
// that don't opt in keep their config hash.
func TestCompileRouterConfigModelInfo(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }
	i64 := func(v int64) *int64 { return &v }
	vllm := func(maxModelLen int32, extraArgs ...string) *inferencev1alpha1.InferenceServiceSpec {
		return &inferencev1alpha1.InferenceServiceSpec{
			Runtime:    RuntimeVLLM,
			VLLMConfig: &inferencev1alpha1.VLLMConfig{MaxModelLen: i32(maxModelLen)},
			ExtraArgs:  extraArgs,
		}
	}
	tests := []struct {
		name         string
		capabilities []string
		info         *inferencev1alpha1.RouterBackendModelInfo
		isvc         *inferencev1alpha1.InferenceServiceSpec
		accelerator  string // seeds the referenced Model when set
		want         *router.ModelInfo
	}{
		{
			name: "set fields are copied",
			info: &inferencev1alpha1.RouterBackendModelInfo{
				InputModalities:  []string{"text", "image"},
				OutputModalities: []string{"text"},
				ContextLength:    i64(262144),
			},
			want: &router.ModelInfo{InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, ContextLength: 262144},
		},
		{
			name:         "vision capability and vLLM maxModelLen fill an empty modelInfo",
			capabilities: []string{"vision"},
			info:         &inferencev1alpha1.RouterBackendModelInfo{},
			isvc:         vllm(524288),
			want:         &router.ModelInfo{InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, ContextLength: 524288},
		},
		{
			name: "without vision both modalities default to text",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			name:         "set inputModalities win over the vision capability",
			capabilities: []string{"vision"},
			info:         &inferencev1alpha1.RouterBackendModelInfo{InputModalities: []string{"text"}},
			want:         &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			name: "set contextLength wins over the InferenceService",
			info: &inferencev1alpha1.RouterBackendModelInfo{ContextLength: i64(65536)},
			isvc: vllm(524288),
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 65536},
		},
		{
			name: "--max-model-len in extraArgs wins over vllmConfig",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: vllm(524288, "--max-model-len=131072"),
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 131072},
		},
		{
			name:        "llama.cpp splits contextSize across explicit parallelSlots",
			info:        &inferencev1alpha1.RouterBackendModelInfo{},
			isvc:        &inferencev1alpha1.InferenceServiceSpec{ContextSize: i32(32768), ParallelSlots: i32(4)},
			accelerator: "cuda",
			want:        &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 8192},
		},
		{
			name:        "an unset runtime on a Metal model publishes no context length",
			info:        &inferencev1alpha1.RouterBackendModelInfo{},
			isvc:        &inferencev1alpha1.InferenceServiceSpec{ContextSize: i32(32768), ParallelSlots: i32(4)},
			accelerator: "metal",
			want:        &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			name:        "an explicit llamacpp runtime on a Metal model splits contextSize",
			info:        &inferencev1alpha1.RouterBackendModelInfo{},
			isvc:        &inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp", ContextSize: i32(32768), ParallelSlots: i32(4)},
			accelerator: "metal",
			want:        &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 8192},
		},
		{
			name: "an unset runtime with no Model found publishes no context length",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: &inferencev1alpha1.InferenceServiceSpec{ModelRef: "missing", ContextSize: i32(32768)},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			name: "llama.cpp with parallelSlots on auto keeps the whole contextSize",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: &inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp", ContextSize: i32(32768)},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 32768},
		},
		{
			name:        "llama.cpp extraArgs that set the slot flags publish no context length",
			info:        &inferencev1alpha1.RouterBackendModelInfo{},
			isvc:        &inferencev1alpha1.InferenceServiceSpec{ContextSize: i32(32768), ExtraArgs: []string{"-np", "4", "--kv-unified"}},
			accelerator: "cuda",
			want:        &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			name: "a runtime without a known flag publishes no context length",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: &inferencev1alpha1.InferenceServiceSpec{Runtime: "sglang", ContextSize: i32(32768)},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			// Dlúth's --context is one conversation's budget, not a shared pool
			// split across slots, so parallelSlots does not divide it.
			name: "dluth publishes the whole contextSize regardless of parallelSlots",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: &inferencev1alpha1.InferenceServiceSpec{Runtime: "dluth", ContextSize: i32(32768), ParallelSlots: i32(4)},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 32768},
		},
		{
			name: "dluth --context in extraArgs wins over contextSize",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: &inferencev1alpha1.InferenceServiceSpec{Runtime: "dluth", ContextSize: i32(262144), ExtraArgs: []string{"--context", "131072"}},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}, ContextLength: 131072},
		},
		{
			name: "dluth without contextSize publishes no context length",
			info: &inferencev1alpha1.RouterBackendModelInfo{},
			isvc: &inferencev1alpha1.InferenceServiceSpec{Runtime: "dluth"},
			want: &router.ModelInfo{InputModalities: []string{"text"}, OutputModalities: []string{"text"}},
		},
		{
			name:         "no modelInfo compiles to nil even with vision",
			capabilities: []string{"vision"},
			isvc:         vllm(524288),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr := canonicalModelRouter()
			mr.Spec.Backends[0].Capabilities = tt.capabilities
			mr.Spec.Backends[0].ModelInfo = tt.info
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
			}
			if tt.isvc != nil {
				isvc.Spec = *tt.isvc
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
				Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
			}
			objs := []client.Object{isvc, secret}
			if tt.accelerator != "" {
				isvc.Spec.ModelRef = "qwen3-coder-model"
				objs = append(objs, &inferencev1alpha1.Model{
					ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder-model", Namespace: testBuilderNs},
					Spec:       inferencev1alpha1.ModelSpec{Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: tt.accelerator}},
				})
			}
			r := newRouterReconcilerForTest(t, mr, objs...)
			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compileRouterConfig: %v", err)
			}
			var cfg router.Config
			if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(cfg.Backends[0].ModelInfo, tt.want) {
				t.Errorf("backend modelInfo = %+v, want %+v", cfg.Backends[0].ModelInfo, tt.want)
			}
			// The cloud backend lists vision but declares no modelInfo.
			if cfg.Backends[1].ModelInfo != nil {
				t.Errorf("backend without modelInfo = %+v, want nil", cfg.Backends[1].ModelInfo)
			}
		})
	}
}

// TestCompileRouterConfigModelInfoMismatchWarns pins the ModelInfoMismatch
// event for a backend whose vision capability and inputModalities disagree.
func TestCompileRouterConfigModelInfoMismatchWarns(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Backends[0].Capabilities = []string{"vision"}
	mr.Spec.Backends[0].ModelInfo = &inferencev1alpha1.RouterBackendModelInfo{InputModalities: []string{"text"}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := cfg.Backends[0].ModelInfo; got == nil || !reflect.DeepEqual(got.InputModalities, []string{"text"}) {
		t.Errorf("backend modelInfo = %+v, want inputModalities [text]", got)
	}
	var seen []string
	warned := false
	for len(recorder.Events) > 0 {
		e := <-recorder.Events
		seen = append(seen, e)
		warned = warned || (strings.Contains(e, modelRouterReasonModelInfoMismatch) && strings.Contains(e, `"local-qwen"`))
	}
	if !warned {
		t.Errorf("events = %q, want a %s warning for local-qwen", seen, modelRouterReasonModelInfoMismatch)
	}
}

// TestRouterServiceBuilder confirms ClusterIP default, the canonical selector
// label, and that the data-plane Service carries only the inference port. The
// admin/metrics listener lives on the separate internal Service, so it can
// never be published off-cluster through a NodePort or LoadBalancer endpoint.
func TestRouterServiceBuilder(t *testing.T) {
	mr := canonicalModelRouter()
	svc := newRouterService(mr)
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("default type = %v, want ClusterIP", svc.Spec.Type)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Name != "http" || svc.Spec.Ports[0].Port != routerProxyPort {
		t.Fatalf("ports = %+v, want only the http inference port", svc.Spec.Ports)
	}
	if got := svc.Spec.Selector["inference.llmkube.dev/model-router"]; got != mr.Name {
		t.Errorf("selector label = %q, want %q", got, mr.Name)
	}
}

// TestRouterServiceExposesNoAdminPort pins that no data-plane Service, at any
// spec.endpoint.type, carries the admin/metrics port. This is the boundary that
// keeps the budget snapshot off a NodePort or LoadBalancer.
func TestRouterServiceExposesNoAdminPort(t *testing.T) {
	for _, endpointType := range []string{"", "ClusterIP", "NodePort", "LoadBalancer"} {
		t.Run("type="+endpointType, func(t *testing.T) {
			mr := canonicalModelRouter()
			if endpointType != "" {
				mr.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{Type: endpointType}
			}
			for _, p := range newRouterService(mr).Spec.Ports {
				if p.Port == routerProxyMetricsPort {
					t.Fatalf("data-plane Service type %q carries admin port %d; want it only on the internal admin Service", endpointType, p.Port)
				}
			}
		})
	}
}

// TestRouterAdminServiceBuilder pins the internal admin Service: always
// ClusterIP regardless of spec.endpoint.type, one admin port, same selector.
func TestRouterAdminServiceBuilder(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{Type: "LoadBalancer"}
	svc := newRouterAdminService(mr)
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("admin Service type = %v, want ClusterIP even for a LoadBalancer data plane", svc.Spec.Type)
	}
	if svc.Name != routerProxyAdminResourceName(mr.Name) {
		t.Errorf("admin Service name = %q, want %q", svc.Name, routerProxyAdminResourceName(mr.Name))
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != routerProxyMetricsPort {
		t.Fatalf("admin ports = %+v, want a single %d", svc.Spec.Ports, routerProxyMetricsPort)
	}
	if got := svc.Spec.Selector["inference.llmkube.dev/model-router"]; got != mr.Name {
		t.Errorf("admin selector label = %q, want %q", got, mr.Name)
	}
}

func TestRouterServiceBuilderUpgradesType(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{Type: "LoadBalancer"}
	svc := newRouterService(mr)
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		t.Errorf("Type = %v, want LoadBalancer", svc.Spec.Type)
	}
}

func TestRouterProxyEndpointURL(t *testing.T) {
	mr := canonicalModelRouter()
	want := "http://coding-router-router-proxy." + testBuilderNs + ".svc.cluster.local:8080/v1/chat/completions"
	if got := routerProxyEndpoint(mr); got != want {
		t.Errorf("endpoint = %q, want %q", got, want)
	}
	mr.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{Port: 9090, Path: "/v1/completions"}
	if got := routerProxyEndpoint(mr); !strings.HasSuffix(got, ":9090/v1/completions") {
		t.Errorf("override endpoint = %q", got)
	}
}

// TestRouterProxyBudgetEndpointURL pins the admin URL the reconciler polls for
// status.budgetUtilization: the internal admin Service, not the data-plane
// Service, on the metrics port.
func TestRouterProxyBudgetEndpointURL(t *testing.T) {
	mr := canonicalModelRouter()
	want := "http://coding-router-router-proxy-admin." + testBuilderNs + ".svc.cluster.local:9090/admin/budgets"
	if got := routerProxyBudgetEndpoint(mr); got != want {
		t.Errorf("budget endpoint = %q, want %q", got, want)
	}
}

func TestSummarizeBackends(t *testing.T) {
	cases := []struct {
		name      string
		backends  []inferencev1alpha1.BackendStatus
		wantReady bool
	}{
		{name: "empty", wantReady: false},
		{
			name: "all healthy",
			backends: []inferencev1alpha1.BackendStatus{
				{Name: "a", Healthy: true},
				{Name: "b", Healthy: true},
			},
			wantReady: true,
		},
		{
			name: "one unhealthy",
			backends: []inferencev1alpha1.BackendStatus{
				{Name: "a", Healthy: true},
				{Name: "b", Healthy: false, Message: "secret missing"},
			},
			wantReady: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ready, _ := summarizeBackends(tc.backends)
			if ready != tc.wantReady {
				t.Errorf("ready = %v, want %v", ready, tc.wantReady)
			}
		})
	}
}

func hasConfigVolume(vols []corev1.Volume) bool {
	for _, v := range vols {
		if v.Name == "router-config" && v.ConfigMap != nil {
			return true
		}
	}
	return false
}

func hasEnvFromSecret(envFrom []corev1.EnvFromSource, name string) bool {
	for _, e := range envFrom {
		if e.SecretRef != nil && e.SecretRef.Name == name {
			return true
		}
	}
	return false
}

// TestReconcileRouterDeploymentPreservesExternalAnnotations exercises the
// #456 fix end to end through the fake client: seed a router-proxy
// Deployment with both operator-owned and externally-set annotations,
// run reconcileRouterDeployment, and assert the externally-set keys
// survive the update.
//
// Without the fix the reconciler does `existing.Spec.Template =
// desired.Spec.Template`, which strips every external annotation
// (sidecar injectors, `kubectl rollout restart`'s restartedAt,
// GitOps tool sync labels) on every reconcile. That manifests as
// flapping ReplicaSets and truncated in-flight requests.
func TestReconcileRouterDeploymentPreservesExternalAnnotations(t *testing.T) {
	mr := canonicalModelRouter()

	// Build the initial Deployment the way an earlier reconcile would
	// have (controller reference included, since every create path sets
	// one), then layer external metadata on top to simulate sidecar
	// injection / kubectl rollout-restart / GitOps annotations.
	const gitopsInstance = "coding-router-fleet"
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	initial := r.newRouterDeployment(mr, &compiledConfig{Hash: "oldhash"})
	initial.Spec.Template.Annotations["sidecar.istio.io/inject"] = "true"
	initial.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = "2026-05-13T20:00:00Z"
	initial.Spec.Template.Labels["external-team-label"] = "ml-platform"
	initial.Labels["argocd.argoproj.io/instance"] = gitopsInstance

	scheme := builderTestScheme(t)
	if err := setControllerReferenceUnblocked(mr, initial, scheme); err != nil {
		t.Fatalf("set controller reference on the seeded Deployment: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mr, initial).
		Build()
	rec := &ModelRouterReconciler{
		Client:           c,
		Scheme:           scheme,
		RouterProxyImage: "ghcr.io/test/router-proxy:v1",
	}

	// Reconcile with a NEW config hash so the operator's owned
	// annotation needs to change.
	if err := rec.reconcileRouterDeployment(context.Background(), mr, &compiledConfig{Hash: "newhash"}); err != nil {
		t.Fatalf("reconcileRouterDeployment: %v", err)
	}

	updated := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{
		Name:      routerProxyResourceName(mr.Name),
		Namespace: mr.Namespace,
	}, updated); err != nil {
		t.Fatalf("Get updated Deployment: %v", err)
	}

	// 1. Operator-owned annotation reflects the new hash.
	gotHash := updated.Spec.Template.Annotations[routerProxyConfigHashAnnotation]
	if gotHash != "newhash" {
		t.Errorf("config hash annotation = %q, want newhash", gotHash)
	}

	// 2. External pod-template annotations survive.
	if got := updated.Spec.Template.Annotations["sidecar.istio.io/inject"]; got != "true" {
		t.Errorf("sidecar.istio.io/inject = %q, want true (sidecar injector annotation must survive reconcile)", got)
	}
	if got := updated.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"]; got != "2026-05-13T20:00:00Z" {
		t.Errorf("kubectl.kubernetes.io/restartedAt = %q, want preserved value (kubectl rollout restart must survive reconcile)", got)
	}

	// 3. External pod-template label survives.
	if got := updated.Spec.Template.Labels["external-team-label"]; got != "ml-platform" {
		t.Errorf("external-team-label = %q, want ml-platform (foreign template labels must pass through)", got)
	}

	// 4. External top-level Deployment label survives.
	if got := updated.Labels["argocd.argoproj.io/instance"]; got != gitopsInstance {
		t.Errorf("argocd instance label = %q, want %q (GitOps labels must pass through)", got, gitopsInstance)
	}

	// 5. Operator-owned selector labels remain intact (regression
	// guard against the selector going out of sync with the
	// template).
	wantSelector := routerProxySelectorLabels(mr)
	for k, v := range wantSelector {
		if got := updated.Spec.Template.Labels[k]; got != v {
			t.Errorf("selector label %q = %q, want %q", k, got, v)
		}
	}
}

// TestRouterDeploymentMetricsPort confirms the router-proxy Deployment
// exposes a dedicated metrics container port and passes the
// --metrics-bind-address flag so Prometheus scrapers can reach the
// llmkube_router_* metrics. Regression test for #1427.
func TestRouterDeploymentMetricsPort(t *testing.T) {
	mr := canonicalModelRouter()
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	dep := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})

	c := dep.Spec.Template.Spec.Containers[0]

	// The container must have exactly two ports: http and metrics.
	if len(c.Ports) != 2 {
		t.Fatalf("container ports = %d, want 2", len(c.Ports))
	}

	ports := map[string]int32{}
	for _, p := range c.Ports {
		ports[p.Name] = p.ContainerPort
	}

	// Pin the literal rather than comparing against the constant the builder
	// used: that assertion holds for any value, including one that collides
	// with the data-plane port and stops the proxy binding at all.
	got, ok := ports["metrics"]
	if !ok {
		t.Fatal("no metrics container port found")
	}
	if got != 9090 {
		t.Errorf("metrics containerPort = %d, want 9090", got)
	}
	if got == ports["http"] {
		t.Errorf("metrics port collides with the data-plane port (%d); both listeners would bind the same address", ports["http"])
	}

	// The --metrics-bind-address flag must be present and agree with the port.
	var foundFlag bool
	for i, a := range c.Args {
		if a == "--metrics-bind-address" && i+1 < len(c.Args) {
			foundFlag = true
			want := fmt.Sprintf(":%d", got)
			if c.Args[i+1] != want {
				t.Errorf("--metrics-bind-address value = %q, want %q", c.Args[i+1], want)
			}
		}
	}
	if !foundFlag {
		t.Errorf("--metrics-bind-address flag not rendered; args = %v", c.Args)
	}
}

// modelPoolFor builds a ModelPool in the builder test namespace whose members
// are the given InferenceService names.
func modelPoolFor(name string, memberNames ...string) *inferencev1alpha1.ModelPool {
	members := make([]inferencev1alpha1.ModelPoolMember, 0, len(memberNames))
	for _, m := range memberNames {
		members = append(members, inferencev1alpha1.ModelPoolMember{
			InferenceServiceRef: corev1.LocalObjectReference{Name: m},
		})
	}
	return &inferencev1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testBuilderNs},
		Spec: inferencev1alpha1.ModelPoolSpec{
			SwapPolicy: inferencev1alpha1.ModelPoolSwapPolicySticky,
			SwapBudget: &metav1.Duration{Duration: 6 * time.Minute},
			SwapDelay:  &metav1.Duration{Duration: 5 * time.Second},
			Members:    members,
		},
	}
}

// TestCompileRouterConfigResolvesBackendPool verifies the CRD->proxy seam
// (gap 1): a backend whose InferenceService is a ModelPool member compiles a
// BackendPool into the wire config, and the compiled result reports HasPools.
func TestCompileRouterConfigResolvesBackendPool(t *testing.T) {
	mr := canonicalModelRouter()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	pool := modelPoolFor("heavy-slot", "qwen3-coder", "gemma-judge")
	pool.Spec.ResidentSets = []inferencev1alpha1.ModelPoolResidentSet{{Names: []string{"qwen3-coder", "gemma-judge"}}}
	r := newRouterReconcilerForTest(t, mr, isvc, secret, pool)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	if !compiled.HasPools {
		t.Fatal("compiled.HasPools = false, want true when a backend is a ModelPool member")
	}

	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	// local-qwen is backend[0] and references qwen3-coder.
	local := cfg.Backends[0]
	if local.Pool == nil {
		t.Fatalf("backend %q Pool = nil, want compiled BackendPool", local.Name)
	}
	if local.Pool.Name != "heavy-slot" || local.Pool.Namespace != testBuilderNs {
		t.Errorf("Pool name/ns = %q/%q, want heavy-slot/%s", local.Pool.Name, local.Pool.Namespace, testBuilderNs)
	}
	if local.Pool.Member != "qwen3-coder" {
		t.Errorf("Pool.Member = %q, want qwen3-coder", local.Pool.Member)
	}
	if len(local.Pool.Members) != 2 || local.Pool.Members[0] != "qwen3-coder" || local.Pool.Members[1] != "gemma-judge" {
		t.Errorf("Pool.Members = %v, want [qwen3-coder gemma-judge]", local.Pool.Members)
	}
	if local.Pool.SwapBudget != 6*time.Minute {
		t.Errorf("Pool.SwapBudget = %s, want 6m (compiled from ModelPool.spec.swapBudget)", local.Pool.SwapBudget)
	}
	if local.Pool.SwapDelay != 5*time.Second {
		t.Errorf("Pool.SwapDelay = %s, want 5s (compiled from ModelPool.spec.swapDelay)", local.Pool.SwapDelay)
	}
	if want := [][]string{{"qwen3-coder", "gemma-judge"}}; !reflect.DeepEqual(local.Pool.ResidentSets, want) {
		t.Errorf("Pool.ResidentSets = %v, want %v (compiled from ModelPool.spec.residentSets)", local.Pool.ResidentSets, want)
	}
	// The cloud backend is not pooled.
	if cfg.Backends[1].Pool != nil {
		t.Errorf("cloud backend Pool = %+v, want nil", cfg.Backends[1].Pool)
	}
}

// TestCompileRouterConfigNoPoolWhenUnpooled confirms a backend whose
// InferenceService is not a member of any ModelPool compiles no BackendPool and
// HasPools stays false.
func TestCompileRouterConfigNoPoolWhenUnpooled(t *testing.T) {
	mr := canonicalModelRouter()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	// A pool exists but does NOT list qwen3-coder.
	pool := modelPoolFor("other-slot", "some-other-isvc")
	r := newRouterReconcilerForTest(t, mr, isvc, secret, pool)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	if compiled.HasPools {
		t.Error("compiled.HasPools = true, want false when no backend is a pool member")
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.Backends[0].Pool != nil {
		t.Errorf("backend Pool = %+v, want nil", cfg.Backends[0].Pool)
	}
}

// TestReconcileRouterActivationRBAC verifies the proxy activation RBAC (gap 2):
// with pools present, a ServiceAccount, Role (get/list/watch/update/patch on
// inferenceservices; get on status), and RoleBinding are provisioned, all
// owner-referenced to the ModelRouter.
func TestReconcileRouterActivationRBAC(t *testing.T) {
	mr := canonicalModelRouter()
	scheme := builderTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mr).Build()
	r := &ModelRouterReconciler{Client: c, Scheme: scheme}

	if err := r.reconcileRouterActivationRBAC(context.Background(), mr, &compiledConfig{HasPools: true}); err != nil {
		t.Fatalf("reconcileRouterActivationRBAC: %v", err)
	}

	name := routerProxyResourceName(mr.Name)
	nn := types.NamespacedName{Name: name, Namespace: mr.Namespace}

	sa := &corev1.ServiceAccount{}
	if err := c.Get(context.Background(), nn, sa); err != nil {
		t.Fatalf("ServiceAccount not created: %v", err)
	}
	if len(sa.OwnerReferences) == 0 {
		t.Error("ServiceAccount has no owner reference to the ModelRouter")
	}

	role := &rbacv1.Role{}
	if err := c.Get(context.Background(), nn, role); err != nil {
		t.Fatalf("Role not created: %v", err)
	}
	if !roleGrants(role, "inferenceservices", "patch") {
		t.Errorf("Role missing patch on inferenceservices: %+v", role.Rules)
	}
	if !roleGrants(role, "inferenceservices", "get") {
		t.Errorf("Role missing get on inferenceservices: %+v", role.Rules)
	}
	if !roleGrants(role, "inferenceservices/status", "get") {
		t.Errorf("Role missing get on inferenceservices/status: %+v", role.Rules)
	}
	// The proxy must NOT be able to create or delete InferenceServices.
	if roleGrants(role, "inferenceservices", "delete") {
		t.Error("Role over-grants: proxy should not be able to delete inferenceservices")
	}

	binding := &rbacv1.RoleBinding{}
	if err := c.Get(context.Background(), nn, binding); err != nil {
		t.Fatalf("RoleBinding not created: %v", err)
	}
	if binding.RoleRef.Name != name || binding.RoleRef.Kind != "Role" {
		t.Errorf("RoleBinding roleRef = %+v, want Role/%s", binding.RoleRef, name)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Name != name || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind {
		t.Errorf("RoleBinding subjects = %+v, want ServiceAccount/%s", binding.Subjects, name)
	}
}

// TestReconcileRouterActivationRBACNoopWhenUnpooled confirms no RBAC is
// provisioned for a router with no pooled backends.
func TestReconcileRouterActivationRBACNoopWhenUnpooled(t *testing.T) {
	mr := canonicalModelRouter()
	scheme := builderTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mr).Build()
	r := &ModelRouterReconciler{Client: c, Scheme: scheme}

	if err := r.reconcileRouterActivationRBAC(context.Background(), mr, &compiledConfig{}); err != nil {
		t.Fatalf("reconcileRouterActivationRBAC: %v", err)
	}
	nn := types.NamespacedName{Name: routerProxyResourceName(mr.Name), Namespace: mr.Namespace}
	if err := c.Get(context.Background(), nn, &corev1.ServiceAccount{}); err == nil {
		t.Error("ServiceAccount created for an unpooled router; activation RBAC should be a no-op")
	}
}

// roleGrants reports whether a Role has a rule granting verb on a resource in
// the inference.llmkube.dev API group.
func roleGrants(role *rbacv1.Role, resource, verb string) bool {
	const group = "inference.llmkube.dev"
	for _, rule := range role.Rules {
		if !strSliceHas(rule.APIGroups, group) || !strSliceHas(rule.Resources, resource) {
			continue
		}
		if strSliceHas(rule.Verbs, verb) {
			return true
		}
	}
	return false
}

func strSliceHas(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// TestNewRouterDeploymentActivationWiring verifies the deployment activation
// wiring (gap 3): with pools the proxy container gets --enable-activation and
// the dedicated ServiceAccount; without pools it gets neither. Either way it gets
// the ROUTER_NAME env, because every proxy labels its metrics with it (#2455).
func TestNewRouterDeploymentActivationWiring(t *testing.T) {
	mr := canonicalModelRouter()
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}

	withPools := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash", HasPools: true})
	wc := withPools.Spec.Template.Spec.Containers[0]
	if !strSliceHas(wc.Args, "--enable-activation") {
		t.Errorf("pooled deployment args = %v, want --enable-activation", wc.Args)
	}
	if withPools.Spec.Template.Spec.ServiceAccountName != routerProxyResourceName(mr.Name) {
		t.Errorf("pooled ServiceAccountName = %q, want %q",
			withPools.Spec.Template.Spec.ServiceAccountName, routerProxyResourceName(mr.Name))
	}
	if got := envValue(wc.Env, "ROUTER_NAME"); got != mr.Name {
		t.Errorf("pooled ROUTER_NAME env = %q, want %q", got, mr.Name)
	}

	noPools := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})
	nc := noPools.Spec.Template.Spec.Containers[0]
	if strSliceHas(nc.Args, "--enable-activation") {
		t.Error("unpooled deployment must not set --enable-activation")
	}
	if noPools.Spec.Template.Spec.ServiceAccountName != "" {
		t.Errorf("unpooled ServiceAccountName = %q, want empty (namespace default)",
			noPools.Spec.Template.Spec.ServiceAccountName)
	}
	if got := envValue(nc.Env, "ROUTER_NAME"); got != mr.Name {
		t.Errorf("unpooled ROUTER_NAME env = %q, want %q", got, mr.Name)
	}
}

// TestNewRouterDeploymentPinsReplicasWhenPooled verifies the single-writer
// constraint (#1393 review): a pooled router is pinned to one proxy replica
// even when spec.proxy.replicas asks for more, so ModelPool swaps stay
// serialized; an unpooled router honors the requested replica count.
func TestNewRouterDeploymentPinsReplicasWhenPooled(t *testing.T) {
	r := &ModelRouterReconciler{RouterProxyImage: "ghcr.io/test/router-proxy:v1"}
	mr := canonicalModelRouter()
	three := int32(3)
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{Replicas: &three}

	pooled := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash", HasPools: true})
	if pooled.Spec.Replicas == nil || *pooled.Spec.Replicas != 1 {
		t.Errorf("pooled replicas = %v, want 1 (pinned)", pooled.Spec.Replicas)
	}

	unpooled := r.newRouterDeployment(mr, &compiledConfig{Hash: "hash"})
	if unpooled.Spec.Replicas == nil || *unpooled.Spec.Replicas != 3 {
		t.Errorf("unpooled replicas = %v, want 3 (spec.proxy.replicas honored)", unpooled.Spec.Replicas)
	}
}

func envValue(env []corev1.EnvVar, name string) string {
	for _, e := range env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// TestFindModelRoutersForModelPool verifies the watch mapping (gap 7): a changed
// ModelPool enqueues every ModelRouter in its namespace that references one of
// its members, and none that do not.
func TestFindModelRoutersForModelPool(t *testing.T) {
	mr := canonicalModelRouter() // references qwen3-coder via local-qwen
	other := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated-router", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "b", InferenceServiceRef: &corev1.LocalObjectReference{Name: "some-other-isvc"}, Tier: "local"},
			},
		},
	}
	scheme := builderTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mr, other).Build()
	r := &ModelRouterReconciler{Client: c, Scheme: scheme}

	pool := modelPoolFor("heavy-slot", "qwen3-coder")
	reqs := r.findModelRoutersForModelPool(context.Background(), pool)

	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1 (only the router referencing qwen3-coder)", len(reqs))
	}
	if reqs[0].Name != mr.Name || reqs[0].Namespace != mr.Namespace {
		t.Errorf("enqueued %s/%s, want %s/%s", reqs[0].Namespace, reqs[0].Name, mr.Namespace, mr.Name)
	}
}

// TestFindModelRoutersForEndpointSlice verifies the EndpointSlice watch mapping:
// every ModelRouter in the slice's namespace with an endpoint-resolution backend
// is enqueued so pod churn rebuilds the compiled config, and a router whose
// backends stay service-level is not.
func TestFindModelRoutersForEndpointSlice(t *testing.T) {
	withEndpoints := canonicalModelRouter()
	withEndpoints.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
	serviceLevel := canonicalModelRouter()
	serviceLevel.Name = "service-router"

	scheme := builderTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(withEndpoints, serviceLevel).Build()
	r := &ModelRouterReconciler{Client: c, Scheme: scheme}

	reqs := r.findModelRoutersForEndpointSlice(context.Background(),
		endpointSliceFor(true, "10.0.0.1"))

	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1 (only the endpoint-resolution router)", len(reqs))
	}
	if reqs[0].Name != withEndpoints.Name {
		t.Errorf("enqueued %q, want %q", reqs[0].Name, withEndpoints.Name)
	}
}

// TestCompileRouterConfigHashIgnoresPodChurn: pods coming and going behind an
// endpoint-resolution backend must not change the compiled config, so the
// proxy Deployment is not re-rolled.
func TestCompileRouterConfigHashIgnoresPodChurn(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "qwen3-coder",
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	one := newRouterReconcilerForTest(t, mr, isvc, secret, endpointSliceFor(true, "10.0.0.1"))
	three := newRouterReconcilerForTest(t, mr, isvc, secret, endpointSliceFor(true, "10.0.0.1", "10.0.0.2", "10.0.0.3"))

	a, err := one.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compile (1 pod): %v", err)
	}
	b, err := three.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compile (3 pods): %v", err)
	}
	if a.Hash != b.Hash {
		t.Errorf("config hash changed with pod count (%s vs %s): pod churn would re-roll the proxy", a.Hash, b.Hash)
	}
}

// TestRouterDeploymentEndpointWatchIdentityAndTolerations: an endpoint router's
// proxy runs under its ServiceAccount with ROUTER_NAME set, tolerations pass
// through, and a router with neither pools nor endpoint backends is unchanged.
func TestRouterDeploymentEndpointWatchIdentityAndTolerations(t *testing.T) {
	r := &ModelRouterReconciler{}
	plain := canonicalModelRouter()
	plainDep := r.newRouterDeployment(plain, &compiledConfig{Hash: "h"})
	if sa := plainDep.Spec.Template.Spec.ServiceAccountName; sa != "" {
		t.Errorf("plain router ServiceAccountName = %q, want empty (no API access)", sa)
	}
	if len(plainDep.Spec.Template.Spec.Tolerations) != 0 {
		t.Errorf("plain router tolerations = %v, want none", plainDep.Spec.Template.Spec.Tolerations)
	}

	mr := canonicalModelRouter()
	mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
	mr.Spec.Proxy = &inferencev1alpha1.RouterProxySpec{Tolerations: []corev1.Toleration{{
		Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
	}}}
	dep := r.newRouterDeployment(mr, &compiledConfig{
		Hash:               "h",
		NeedsEndpointWatch: routerNeedsEndpointWatch(mr.Spec.Backends),
	})
	spec := dep.Spec.Template.Spec
	if spec.ServiceAccountName != routerProxyResourceName(mr.Name) {
		t.Errorf("ServiceAccountName = %q, want %q", spec.ServiceAccountName, routerProxyResourceName(mr.Name))
	}
	var routerName string
	for _, e := range spec.Containers[0].Env {
		if e.Name == "ROUTER_NAME" {
			routerName = e.Value
		}
	}
	if routerName != mr.Name {
		t.Errorf("ROUTER_NAME = %q, want %q", routerName, mr.Name)
	}
	if len(spec.Tolerations) != 1 || spec.Tolerations[0].Key != "nvidia.com/gpu" {
		t.Errorf("tolerations = %v, want the nvidia.com/gpu toleration", spec.Tolerations)
	}
}

// TestCompileRouterConfigBalancing: an endpoint backend with balancing
// compiles the policy, and a vLLM backend gets the vLLM metrics profile; a
// llama.cpp backend gets the policy but no profile.
func TestCompileRouterConfigBalancing(t *testing.T) {
	for _, tc := range []struct {
		runtime     string
		wantProfile bool
	}{{"vllm", true}, {"", false}} {
		mr := canonicalModelRouter()
		mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
		mr.Spec.Backends[0].Balancing = &inferencev1alpha1.BackendBalancing{
			Mode: inferencev1alpha1.BalancingModeLoadAware,
			SessionAffinity: &inferencev1alpha1.SessionAffinity{
				Headers: []string{"x-session-affinity", "x-openwebui-chat-id"}, MaxLoadPercent: 150,
			},
		}
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "qwen3-coder", Runtime: tc.runtime,
				Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
			},
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
			Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
		}
		r := newRouterReconcilerForTest(t, mr, isvc, secret, endpointSliceFor(true, "10.0.0.1"))
		compiled, err := r.compileRouterConfig(context.Background(), mr)
		if err != nil {
			t.Fatalf("runtime %q: compile: %v", tc.runtime, err)
		}
		var cfg router.Config
		if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
			t.Fatal(err)
		}
		bal := cfg.Backends[0].Balancing
		if bal == nil || bal.Mode != router.BalancingLoadAware ||
			len(bal.SessionHeaders) != 2 || bal.SessionHeaders[1] != "x-openwebui-chat-id" {
			t.Errorf("runtime %q: balancing = %+v", tc.runtime, bal)
		}
		if got := cfg.Backends[0].Metrics != nil; got != tc.wantProfile {
			t.Errorf("runtime %q: metrics profile present = %v, want %v", tc.runtime, got, tc.wantProfile)
		}
		if tc.wantProfile && cfg.Backends[0].Metrics.Waiting != "vllm:num_requests_waiting" {
			t.Errorf("vllm profile = %+v", cfg.Backends[0].Metrics)
		}
	}
}

// TestCompileRouterConfigBalancingLookupError: a LoadAware backend whose
// InferenceService lookup fails with anything but NotFound fails the compile,
// so the previous config is kept rather than replaced by one without the
// metrics profile (a different hash, and a second roll once the lookup
// recovers). NotFound still compiles the balancing policy without a profile.
func TestCompileRouterConfigBalancingLookupError(t *testing.T) {
	compileWith := func(t *testing.T, lookupErr error) (*compiledConfig, error) {
		t.Helper()
		mr := canonicalModelRouter()
		mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
		mr.Spec.Backends[0].Balancing = &inferencev1alpha1.BackendBalancing{Mode: inferencev1alpha1.BalancingModeLoadAware}
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "qwen3-coder", Runtime: "vllm",
				Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
			},
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
			Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
		}
		r := newRouterReconcilerForTest(t, mr, isvc, secret, endpointSliceFor(true, "10.0.0.1"))
		// keyedBackends and endpoint resolution read the InferenceService
		// first; once the EndpointSlices are listed, the balancing lookup is
		// the next InferenceService Get, and it returns lookupErr.
		var listed atomic.Bool
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*discoveryv1.EndpointSliceList); ok {
					listed.Store(true)
				}
				return c.List(ctx, list, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*inferencev1alpha1.InferenceService); ok && listed.Load() {
					return lookupErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		return r.compileRouterConfig(context.Background(), mr)
	}

	t.Run("transient error fails the compile", func(t *testing.T) {
		_, err := compileWith(t, apierrors.NewServiceUnavailable("apiserver unavailable"))
		if err == nil || !strings.Contains(err.Error(), "apiserver unavailable") {
			t.Fatalf("compile err = %v, want the InferenceService lookup error", err)
		}
	})

	t.Run("NotFound compiles without a profile", func(t *testing.T) {
		compiled, err := compileWith(t, apierrors.NewNotFound(inferencev1alpha1.GroupVersion.WithResource("inferenceservices").GroupResource(), "qwen3-coder"))
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		var cfg router.Config
		if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Backends[0].Balancing == nil || cfg.Backends[0].Metrics != nil {
			t.Errorf("balancing = %+v, metrics = %+v, want balancing and no profile", cfg.Backends[0].Balancing, cfg.Backends[0].Metrics)
		}
	})
}

func compileBalancingForTest(t *testing.T, b *inferencev1alpha1.BackendBalancing) (*router.Balancing, []byte) {
	t.Helper()
	r := newRouterReconcilerForTest(t, canonicalModelRouter())
	out, _, err := r.compileBalancing(context.Background(), testBuilderNs, "qwen3-coder", b)
	if err != nil {
		t.Fatalf("compileBalancing: %v", err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return out, data
}

func TestCompileBalancingLoadAwareIdleTimeout(t *testing.T) {
	b := &inferencev1alpha1.BackendBalancing{
		Mode: inferencev1alpha1.BalancingModeLoadAware,
		SessionAffinity: &inferencev1alpha1.SessionAffinity{
			Headers:     []string{"x-session-affinity"},
			IdleTimeout: &metav1.Duration{Duration: 45 * time.Minute},
		},
	}
	out, _ := compileBalancingForTest(t, b)
	if out.SessionIdleTimeout != 45*time.Minute {
		t.Errorf("SessionIdleTimeout = %v, want 45m", out.SessionIdleTimeout)
	}
	b.SessionAffinity.IdleTimeout = nil
	out, _ = compileBalancingForTest(t, b)
	if out.SessionIdleTimeout != 0 {
		t.Errorf("unset SessionIdleTimeout = %v, want 0", out.SessionIdleTimeout)
	}
}

func TestCompileBalancingIgnoresMaxLoadPercent(t *testing.T) {
	_, data := compileBalancingForTest(t, &inferencev1alpha1.BackendBalancing{
		Mode: inferencev1alpha1.BalancingModeLoadAware,
		SessionAffinity: &inferencev1alpha1.SessionAffinity{
			Headers: []string{"x-session-affinity"}, MaxLoadPercent: 300,
		},
	})
	if strings.Contains(string(data), "maxLoadPercent") {
		t.Errorf("compiled balancing carries maxLoadPercent: %s", data)
	}
}

func TestCompileBalancingRoundRobinDropsAffinity(t *testing.T) {
	for _, mode := range []string{inferencev1alpha1.BalancingModeRoundRobin, ""} {
		out, _ := compileBalancingForTest(t, &inferencev1alpha1.BackendBalancing{
			Mode:            mode,
			SessionAffinity: &inferencev1alpha1.SessionAffinity{Headers: []string{"x-session-affinity"}},
		})
		if len(out.SessionHeaders) != 0 {
			t.Errorf("mode %q: SessionHeaders = %v, want none", mode, out.SessionHeaders)
		}
	}
}

// TestCompileRouterConfigConcurrencyLimit pins which backends carry the
// InferenceService's concurrency limit to the proxy: endpoint backends, from
// the flag the runtime gets; service backends never, so their hash is kept.
func TestCompileRouterConfigConcurrencyLimit(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }
	tests := []struct {
		name        string
		resolution  string
		isvc        inferencev1alpha1.InferenceServiceSpec
		accelerator string // seeds the referenced Model when set
		want        int32
	}{
		{
			name:       "vLLM --max-num-seqs in extraArgs",
			resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			isvc:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ExtraArgs: []string{"--max-num-seqs", "104"}},
			want:       104,
		},
		{
			name:       "vLLM parallelSlots",
			resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			isvc:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(128)},
			want:       128,
		},
		{
			name:        "metal-agent at one slot leaves the engine its default",
			resolution:  inferencev1alpha1.RouterBackendResolutionEndpoint,
			isvc:        inferencev1alpha1.InferenceServiceSpec{ParallelSlots: i32(1)},
			accelerator: "metal",
		},
		{
			name:       "dluth --max-batch in extraArgs wins over parallelSlots",
			resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			// Distinct values: dropping the extraArgs branch would report the
			// slot count (16) instead, so this row proves the precedence.
			isvc: inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeDluth, ParallelSlots: i32(16), ExtraArgs: []string{"--max-batch", "8"}},
			want: 8,
		},
		{
			name:       "dluth parallelSlots",
			resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			isvc:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeDluth, ParallelSlots: i32(4)},
			want:       4,
		},
		{
			// Neither flag set: Dlúth's own default of one conversation
			// (cli.rs max_batch: 1), stated rather than left absent.
			name:       "dluth without parallelSlots reports the engine default",
			resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			isvc:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeDluth},
			want:       1,
		},
		{
			name: "a service backend carries no limit",
			isvc: inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(128)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr := canonicalModelRouter()
			mr.Spec.Backends[0].Resolution = tt.resolution
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
				Spec:       tt.isvc,
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
				Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
			}
			objs := []client.Object{isvc, secret}
			if tt.accelerator != "" {
				isvc.Spec.ModelRef = "qwen3-coder-model"
				objs = append(objs, &inferencev1alpha1.Model{
					ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder-model", Namespace: testBuilderNs},
					Spec:       inferencev1alpha1.ModelSpec{Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: tt.accelerator}},
				})
			}
			r := newRouterReconcilerForTest(t, mr, objs...)
			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compileRouterConfig: %v", err)
			}
			var raw struct {
				Backends []map[string]any `json:"backends"`
			}
			if err := json.Unmarshal(compiled.JSON, &raw); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			got, present := raw.Backends[0]["concurrencyLimit"]
			if tt.want == 0 {
				if present {
					t.Errorf("concurrencyLimit = %v, want the key absent", got)
				}
				return
			}
			if got != float64(tt.want) {
				t.Errorf("concurrencyLimit = %v, want %d", got, tt.want)
			}
		})
	}
}

// TestCompileRouterConfigConcurrencyLimitLookupError: an endpoint backend
// whose InferenceService lookup fails with anything but NotFound fails the
// compile, so a transient error cannot drop concurrencyLimit and roll the
// proxy twice.
func TestCompileRouterConfigConcurrencyLimitLookupError(t *testing.T) {
	mr := canonicalModelRouter()
	mr.Spec.Backends[0].Resolution = inferencev1alpha1.RouterBackendResolutionEndpoint
	limit := int32(128)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: &limit},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
		Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
	}
	r := newRouterReconcilerForTest(t, mr, isvc, secret)
	// keyedBackends reads the InferenceService first; resolveBackend's
	// lookup is the second Get, and it fails.
	var gets atomic.Int32
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*inferencev1alpha1.InferenceService); ok && gets.Add(1) == 2 {
				return apierrors.NewServiceUnavailable("apiserver unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := r.compileRouterConfig(context.Background(), mr); err == nil || !strings.Contains(err.Error(), "apiserver unavailable") {
		t.Fatalf("compile err = %v, want the InferenceService lookup error", err)
	}
}

// TestServedConcurrencyLimit pins the per-runtime flag each limit is read
// from, extraArgs first because the runtime keeps their value.
func TestServedConcurrencyLimit(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }
	tests := []struct {
		name  string
		spec  inferencev1alpha1.InferenceServiceSpec
		metal bool
		want  int64
	}{
		{"vLLM extraArgs win over parallelSlots", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(8), ExtraArgs: []string{"--max-num-seqs=104"}}, false, 104},
		{"vLLM parallelSlots", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(128)}, false, 128},
		{"vLLM with neither is the engine's own", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM}, false, 0},
		{"vLLM unparseable extraArgs value is unknown", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(8), ExtraArgs: []string{"--max-num-seqs", "$(SEQS)"}}, false, 0},
		{"SGLang maxRunningRequests", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG, SGLangConfig: &inferencev1alpha1.SGLangConfig{MaxRunningRequests: i32(64)}}, false, 64},
		{"SGLang extraArgs win", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG, SGLangConfig: &inferencev1alpha1.SGLangConfig{MaxRunningRequests: i32(64)}, ExtraArgs: []string{"--max-running-requests", "32"}}, false, 32},
		{"llama.cpp parallelSlots", inferencev1alpha1.InferenceServiceSpec{ParallelSlots: i32(4)}, false, 4},
		{"llama.cpp --parallel in extraArgs", inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp", ExtraArgs: []string{"--parallel", "6"}}, false, 6},
		{"llama.cpp -np is unknown", inferencev1alpha1.InferenceServiceSpec{ParallelSlots: i32(4), ExtraArgs: []string{"-np", "6"}}, false, 0},
		{"metal-agent above one slot", inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp", ParallelSlots: i32(4)}, true, 4},
		{"metal-agent at one slot", inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp", ParallelSlots: i32(1)}, true, 0},
		{"metal-agent with runtime unset is the agent's --runtime", inferencev1alpha1.InferenceServiceSpec{ParallelSlots: i32(4)}, true, 0},
		{"metal-agent omlx renders no slot flag", inferencev1alpha1.InferenceServiceSpec{Runtime: inferencev1alpha1.RuntimeOMLX, ParallelSlots: i32(8)}, true, 0},
		{"metal-agent ollama renders no slot flag", inferencev1alpha1.InferenceServiceSpec{Runtime: inferencev1alpha1.RuntimeOllama, ParallelSlots: i32(8)}, true, 0},
		{"metal-agent tensorfold renders no slot flag", inferencev1alpha1.InferenceServiceSpec{Runtime: inferencev1alpha1.RuntimeTensorFold, ParallelSlots: i32(8)}, true, 0},
		{"metal-agent llama.cpp extraArgs win", inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp", ParallelSlots: i32(4), ExtraArgs: []string{"--parallel", "8"}}, true, 8},
		{"metal-agent mlx-server extraArgs win", inferencev1alpha1.InferenceServiceSpec{Runtime: inferencev1alpha1.RuntimeMLXServer, ParallelSlots: i32(4), ExtraArgs: []string{"--max-slots", "8"}}, true, 8},
		{"metal-agent vllm-swift extraArgs win", inferencev1alpha1.InferenceServiceSpec{Runtime: inferencev1alpha1.RuntimeVLLMSwift, ParallelSlots: i32(4), ExtraArgs: []string{"--max-num-seqs", "8"}}, true, 8},
		{"a runtime without a known flag", inferencev1alpha1.InferenceServiceSpec{Runtime: "tgi", ParallelSlots: i32(4)}, false, 0},
		{"vLLM --max_num_seqs is --max-num-seqs", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"--max_num_seqs", "256"}}, false, 256},
		{"vLLM --max_num_seqs= is --max-num-seqs", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"--max_num_seqs=256"}}, false, 256},
		{"metal-agent vllm-swift --max_num_seqs is --max-num-seqs", inferencev1alpha1.InferenceServiceSpec{Runtime: inferencev1alpha1.RuntimeVLLMSwift, ParallelSlots: i32(4), ExtraArgs: []string{"--max_num_seqs", "8"}}, true, 8},
		{"vLLM --data-parallel-size multiplies the per-rank limit", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"--data-parallel-size", "4"}}, false, 256},
		{"vLLM -dp multiplies the per-rank limit", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ExtraArgs: []string{"--max-num-seqs", "32", "-dp", "2"}}, false, 64},
		{"vLLM --data_parallel_size= multiplies the per-rank limit", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"--data_parallel_size=4"}}, false, 256},
		{"vLLM data-parallel size of one", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"--data-parallel-size", "1"}}, false, 64},
		{"vLLM data-parallel ranks placed elsewhere are unknown", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"--data-parallel-size", "4", "--data-parallel-size-local", "2"}}, false, 0},
		{"vLLM external data-parallel load balancing is unknown", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ParallelSlots: i32(64), ExtraArgs: []string{"-dp", "4", "-dpe", "-dpn", "0"}}, false, 0},
		{"vLLM data-parallel product past int32 is unknown", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ExtraArgs: []string{"--max-num-seqs", "65536", "-dp", "65536"}}, false, 0},
		{"vLLM spec.command leaves parallelSlots unrendered", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, Command: []string{"vllm", "serve"}, ParallelSlots: i32(128)}, false, 0},
		{"vLLM spec.command reads spec.args", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, Command: []string{"vllm", "serve"}, Args: []string{"m", "--max-num-seqs", "96"}, ParallelSlots: i32(128)}, false, 96},
		{"SGLang spec.command reads spec.args", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG, Command: []string{"python3", "-m", "sglang.launch_server"}, Args: []string{"--max-running-requests", "48"}}, false, 48},
		{"SGLang spec.command leaves sglangConfig unrendered", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG, Command: []string{"python3", "-m", "sglang.launch_server"}, SGLangConfig: &inferencev1alpha1.SGLangConfig{MaxRunningRequests: i32(64)}}, false, 0},
		{"llama.cpp spec.command keeps the rendered args, not spec.args", inferencev1alpha1.InferenceServiceSpec{Command: []string{"/app/llama-server"}, Args: []string{"--parallel", "8"}, ParallelSlots: i32(4)}, false, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{Spec: tt.spec}
			if got := servedConcurrencyLimit(isvc, tt.metal); got != tt.want {
				t.Errorf("servedConcurrencyLimit = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestServedContextLengthReadsVLLMFlagsAsVLLMDoes: vLLM normalizes "_" in flag
// names, and under spec.command renders neither vllmConfig nor anything but
// spec.args and extraArgs.
func TestServedContextLengthReadsVLLMFlagsAsVLLMDoes(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }
	cfg := &inferencev1alpha1.VLLMConfig{MaxModelLen: i32(524288)}
	tests := []struct {
		name string
		spec inferencev1alpha1.InferenceServiceSpec
		want int64
	}{
		{"--max_model_len is --max-model-len", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, VLLMConfig: cfg, ExtraArgs: []string{"--max_model_len", "131072"}}, 131072},
		{"--max_model_len= is --max-model-len", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, VLLMConfig: cfg, ExtraArgs: []string{"--max_model_len=131072"}}, 131072},
		{"spec.command leaves vllmConfig unrendered", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, Command: []string{"vllm", "serve"}, VLLMConfig: cfg}, 0},
		{"spec.command reads spec.args", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, Command: []string{"vllm", "serve"}, Args: []string{"m", "--max-model-len", "65536"}, VLLMConfig: cfg}, 65536},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{Spec: tt.spec}
			if got := servedContextLength(isvc); got != tt.want {
				t.Errorf("servedContextLength = %d, want %d", got, tt.want)
			}
		})
	}
}

// Production-shaped vLLM specs: the limit as separate extraArgs elements among
// JSON-valued and boolean flags, the context in vllmConfig.maxModelLen.
func TestServedLimitsForProductionShapedVLLMSpecs(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }
	agentArgs := func(seqs string) []string {
		return []string{
			"--served-model-name", "m",
			"--enable-auto-tool-choice",
			"--speculative-config", `{"method":"mtp","num_speculative_tokens":1}`,
			"--max-num-seqs", seqs,
			"--max-num-batched-tokens", "32768",
			"--long-prefill-token-threshold", "8192",
			"--long-prefill-token-threshold-adaptive",
		}
	}
	tests := []struct {
		name      string
		spec      inferencev1alpha1.InferenceServiceSpec
		wantLimit int64
		wantCtx   int64
	}{
		{"moe-tp4", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM,
			VLLMConfig: &inferencev1alpha1.VLLMConfig{TensorParallelSize: i32(4), MaxModelLen: i32(524288)},
			ExtraArgs:  agentArgs("104")}, 104, 524288},
		{"moe-tp4-1m-context", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM,
			VLLMConfig: &inferencev1alpha1.VLLMConfig{TensorParallelSize: i32(4), MaxModelLen: i32(1048576)},
			ExtraArgs:  agentArgs("128")}, 128, 1048576},
		{"dense-tp1", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM,
			VLLMConfig: &inferencev1alpha1.VLLMConfig{TensorParallelSize: i32(1), MaxModelLen: i32(262144)},
			ExtraArgs:  agentArgs("32")}, 32, 262144},
		{"pooling-embedding", inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM,
			VLLMConfig: &inferencev1alpha1.VLLMConfig{MaxModelLen: i32(8192)},
			ExtraArgs:  []string{"--runner", "pooling", "--limit-mm-per-prompt", `{"image":0}`, "--kv-cache-memory-bytes", "1073741824"}}, 0, 8192},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{Spec: tt.spec}
			if got := servedConcurrencyLimit(isvc, false); got != tt.wantLimit {
				t.Errorf("servedConcurrencyLimit = %d, want %d", got, tt.wantLimit)
			}
			if got := servedContextLength(isvc); got != tt.wantCtx {
				t.Errorf("servedContextLength = %d, want %d", got, tt.wantCtx)
			}
		})
	}
}
