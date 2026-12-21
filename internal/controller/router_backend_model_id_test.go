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
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

// TestCompileRouterConfigBackendModelID pins the precedence rule of #2610: an
// explicit backendModelID becomes the wire servedModel, and a backend without
// one keeps the identifier the runtime classifier derives.
func TestCompileRouterConfigBackendModelID(t *testing.T) {
	cases := []struct {
		name       string
		runtime    string
		extraArgs  []string
		backendID  string
		additional []inferencev1alpha1.RadianceModel
		seedModel  bool
		wantServed string
		// wantUnserved is the backend status message naming an id the
		// radiance config does not serve; "" means the backend is not flagged.
		wantUnserved string
	}{
		{
			name:       "vllm override wins over the served model name",
			runtime:    RuntimeVLLM,
			extraArgs:  []string{"--served-model-name", "org/glm"},
			backendID:  "qwen3.8-27b-radiance",
			wantServed: "qwen3.8-27b-radiance",
		},
		{
			name:       "vllm without an override keeps the served model name",
			runtime:    RuntimeVLLM,
			extraArgs:  []string{"--served-model-name", "org/glm"},
			wantServed: "org/glm",
		},
		{
			// The Model is deliberately not seeded: an override must not depend
			// on the identifier the runtime classifier would have resolved.
			name:       "omlx override applies with no Model to read",
			runtime:    inferencev1alpha1.RuntimeOMLX,
			backendID:  "qwen3.8-27b-pro-radiance",
			wantServed: "qwen3.8-27b-pro-radiance",
		},
		{
			name:       "omlx without an override derives the store basename",
			runtime:    inferencev1alpha1.RuntimeOMLX,
			seedModel:  true,
			wantServed: "Qwen3.8-27B-4bit",
		},
		{
			// LLMKube writes spec.modelRef as the primary models: key.
			name:       "radiance without an override serves its modelRef",
			runtime:    RuntimeRadiance,
			wantServed: "glm",
		},
		{
			// Dlúth answers the --name DluthBackend.BuildArgs emits: the
			// modelRef unless the user passes one.
			name:       "dluth without an override serves its modelRef",
			runtime:    RuntimeDluth,
			wantServed: "glm",
		},
		{
			name:       "dluth --name override wins over the modelRef",
			runtime:    RuntimeDluth,
			extraArgs:  []string{"--name", "qwen4-served"},
			wantServed: "qwen4-served",
		},
		{
			// An additional model is reached by naming it in backendModelID.
			name:       "radiance override names an additional model",
			runtime:    RuntimeRadiance,
			backendID:  "qwen-3.8",
			additional: []inferencev1alpha1.RadianceModel{{Name: "qwen-3.8", ModelRef: "qwen"}},
			wantServed: "qwen-3.8",
		},
		{
			// The proxy forwards the id as is, so the backend reports it.
			name:         "radiance override the config does not serve",
			runtime:      RuntimeRadiance,
			backendID:    "qwen-typo",
			wantServed:   "qwen-typo",
			wantUnserved: `does not serve model "qwen-typo"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := &inferencev1alpha1.ModelRouter{
				ObjectMeta: metav1.ObjectMeta{Name: "radiance-router", Namespace: testBuilderNs},
				Spec: inferencev1alpha1.ModelRouterSpec{
					Backends: []inferencev1alpha1.RouterBackend{{
						Name:                "chat",
						InferenceServiceRef: &corev1.LocalObjectReference{Name: "radiance"},
						Tier:                "local",
						BackendModelID:      tc.backendID,
					}},
					DefaultRoute: "chat",
				},
			}
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "radiance", Namespace: testBuilderNs},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime: tc.runtime, ModelRef: "glm", ExtraArgs: tc.extraArgs,
				},
			}
			if tc.additional != nil {
				isvc.Spec.RadianceConfig = &inferencev1alpha1.RadianceConfig{AdditionalModels: tc.additional}
			}
			seeds := []client.Object{isvc}
			if tc.seedModel {
				seeds = append(seeds, &inferencev1alpha1.Model{
					ObjectMeta: metav1.ObjectMeta{Name: "glm", Namespace: testBuilderNs},
					Spec: inferencev1alpha1.ModelSpec{
						Source: "/models/mlx-community/Qwen3.8-27B-4bit",
					},
				})
			}
			r := newRouterReconcilerForTest(t, mr, seeds...)

			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compileRouterConfig: %v", err)
			}
			var cfg router.Config
			if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
				t.Fatalf("unmarshal compiled JSON: %v", err)
			}
			if got := cfg.Backends[0].ServedModel; got != tc.wantServed {
				t.Errorf("ServedModel = %q, want %q", got, tc.wantServed)
			}
			st := compiled.Backends[0]
			flagged := strings.Contains(st.Message, "does not serve model")
			if tc.wantUnserved == "" && flagged {
				t.Errorf("backend status flags a served id: %q", st.Message)
			}
			if tc.wantUnserved != "" && (st.Healthy || !strings.Contains(st.Message, tc.wantUnserved)) {
				t.Errorf("backend status healthy=%v message %q, want unhealthy naming %s", st.Healthy, st.Message, tc.wantUnserved)
			}
			// The wire tag is what an operator reads in the ConfigMap.
			if tc.backendID != "" && !strings.Contains(string(compiled.JSON), `"servedModel": "`+tc.backendID+`"`) {
				t.Errorf("compiled config does not carry servedModel %q:\n%s", tc.backendID, compiled.JSON)
			}
		})
	}
}

// TestCompileRouterConfigBackendModelIDChangesHash pins that an edit to
// backendModelID rolls the router-proxy, which reads its config once at
// startup.
func TestCompileRouterConfigBackendModelIDChangesHash(t *testing.T) {
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "radiance-router", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{{
				Name:                "chat",
				InferenceServiceRef: &corev1.LocalObjectReference{Name: "radiance"},
				Tier:                "local",
				BackendModelID:      "qwen3.8-27b-radiance",
			}},
			DefaultRoute: "chat",
		},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "radiance", Namespace: testBuilderNs},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ModelRef: "glm"},
	}
	r := newRouterReconcilerForTest(t, mr, isvc)

	before, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	mr.Spec.Backends[0].BackendModelID = "qwen3.8-27b-pro-radiance"
	after, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig after edit: %v", err)
	}
	if before.Hash == after.Hash {
		t.Errorf("config hash unchanged after editing backendModelID (%s); the proxy would keep the old model id", before.Hash)
	}
}

// TestCompileRouterConfigBackendModelIDSelectorOverlay pins that an entry
// overriding a backend spec.backendSelector selected carries its
// backendModelID into the compiled config. Without the overlay copy the field
// would be silently dropped.
func TestCompileRouterConfigBackendModelIDSelectorOverlay(t *testing.T) {
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "selected-router", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.ModelRouterSpec{
			BackendSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"router": "selected"}},
			Backends: []inferencev1alpha1.RouterBackend{{
				Name:           "radiance",
				BackendModelID: "qwen3.8-27b-pro-radiance",
			}},
		},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Name: "radiance", Namespace: testBuilderNs,
			Labels: map[string]string{"router": "selected"},
		},
		Spec: inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ModelRef: "glm"},
	}
	r := newRouterReconcilerForTest(t, mr, isvc)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	if len(cfg.Backends) != 1 {
		t.Fatalf("compiled %d backends, want 1: %s", len(cfg.Backends), compiled.JSON)
	}
	if got := cfg.Backends[0].ServedModel; got != "qwen3.8-27b-pro-radiance" {
		t.Errorf("overlay ServedModel = %q, want qwen3.8-27b-pro-radiance", got)
	}
}

// TestRouterForwardsBackendModelIDPerAlias is the #2610 contract end to end, on
// the shape the issue asks for: two backend aliases pointing at one multi-model
// InferenceService, resolved by displayName, each forwarding its own
// backendModelID. The proxy runs on the config the controller compiles.
func TestRouterForwardsBackendModelIDPerAlias(t *testing.T) {
	// docs/site/concepts/model-router.md shows this router; keep the two in step.
	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "llmkube-router", Namespace: testBuilderNs},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DefaultRouteStrategy: inferencev1alpha1.DefaultRouteStrategyBackendNameMatch,
			Backends: []inferencev1alpha1.RouterBackend{
				{
					Name:                "qwen3-8-27b",
					DisplayName:         "qwen3.8-27b",
					InferenceServiceRef: &corev1.LocalObjectReference{Name: "qwen-radiance"},
					BackendModelID:      "qwen3.8-27b-radiance",
				},
				{
					Name:                "qwen3-8-27b-pro",
					DisplayName:         "qwen3.8-27b-pro",
					InferenceServiceRef: &corev1.LocalObjectReference{Name: "qwen-radiance"},
					BackendModelID:      "qwen3.8-27b-pro-radiance",
				},
			},
		},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-radiance", Namespace: testBuilderNs},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeVLLM, ModelRef: "glm"},
	}
	r := newRouterReconcilerForTest(t, mr, isvc)

	compiled, err := r.compileRouterConfig(context.Background(), mr)
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	var cfg router.Config
	if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
		t.Fatalf("unmarshal compiled JSON: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("compiled config: %v", err)
	}

	// One engine serves both ids, as a multi-model engine does.
	const (
		plainID = "qwen3.8-27b-radiance"
		proID   = "qwen3.8-27b-pro-radiance"
	)
	engine, got := fakeEngine(t, []string{plainID, proID})
	for i := range cfg.Backends {
		cfg.Backends[i].Address = engine.URL
		cfg.Backends[i].Endpoints = nil
		cfg.Backends[i].EndpointSource = nil
	}
	mux := http.NewServeMux()
	router.NewProxy(&cfg, slog.New(slog.NewTextHandler(io.Discard, nil))).Mount(mux)

	for _, tc := range []struct{ alias, wantID string }{
		{"qwen3.8-27b", plainID},
		{"qwen3.8-27b-pro", proID},
	} {
		*got = nil
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+tc.alias+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("alias %q: status %d, body %s", tc.alias, rec.Code, rec.Body.String())
		}
		if len(*got) != 1 || (*got)[0] != tc.wantID {
			t.Errorf("alias %q: engine saw models %q, want [%q]", tc.alias, *got, tc.wantID)
		}
	}

	// /v1/models keeps publishing the aliases; a backendModelID is a dispatch
	// detail, and a client that sent it would not reach a backend by name match.
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode /v1/models: %v (body %s)", err, rec.Body.String())
	}
	ids := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		ids = append(ids, m.ID)
	}
	for _, id := range ids {
		if id == plainID || id == proID {
			t.Errorf("/v1/models published the backendModelID %q; ids %q", id, ids)
		}
	}
	for _, want := range []string{"qwen3.8-27b", "qwen3.8-27b-pro"} {
		found := false
		for _, id := range ids {
			if id == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("/v1/models ids %q do not include the displayName %q", ids, want)
		}
	}
}

// TestBackendModelIDCELIsEnforced pins the RouterBackend XValidation rule at
// the API server, where it holds even when the validating webhook is not
// running: a stored ModelRouter cannot carry both backendModelID and external,
// while the same field on a local backend is accepted.
func TestBackendModelIDCELIsEnforced(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()

	conflicting := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "cel-backend-model-id-", Namespace: testNS},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{{
				Name: "cloud",
				External: &inferencev1alpha1.ExternalProvider{
					Provider: "openai", Model: "gpt-5", URL: "https://api.openai.com",
				},
				BackendModelID: "gpt-5",
			}},
			DefaultRoute: "cloud",
		},
	}
	err := c.Create(ctx, conflicting)
	if err == nil {
		t.Cleanup(func() { _ = c.Delete(ctx, conflicting) })
		t.Fatal("API server accepted backendModelID beside external; the XValidation rule is not enforced")
	}
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("create error = %v, want an Invalid error naming the mutual exclusion", err)
	}

	local := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "cel-backend-model-id-ok-", Namespace: testNS},
		Spec: inferencev1alpha1.ModelRouterSpec{
			Backends: []inferencev1alpha1.RouterBackend{{
				Name:                "local",
				InferenceServiceRef: &corev1.LocalObjectReference{Name: "radiance"},
				BackendModelID:      "qwen3.8-27b-radiance",
			}},
			DefaultRoute: "local",
		},
	}
	if err := c.Create(ctx, local); err != nil {
		t.Fatalf("API server rejected backendModelID on a local backend: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, local) })
}

// TestBackendModelIDRefusedOnGateway is the reconciler half of the data-plane
// boundary: with the webhook off, a Gateway-plane router still reports
// GatewayReady=False naming backendModelID instead of generating resources that
// would forward the request's own model.
func TestBackendModelIDRefusedOnGateway(t *testing.T) {
	c, cfg, stop := startBudgetTestEnv(t)
	defer stop()
	ns := newTestNamespace(t, c)

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-model-id", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane:  inferencev1alpha1.ModelRouterDataPlaneGateway,
			GatewayRef: &inferencev1alpha1.GatewayReference{Name: "ai-gateway", Namespace: "ai-gateway"},
			Backends: []inferencev1alpha1.RouterBackend{{
				Name:                "radiance",
				InferenceServiceRef: &corev1.LocalObjectReference{Name: "radiance"},
				BackendModelID:      "qwen3.8-27b-radiance",
			}},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create ModelRouter: %v", err)
	}
	reconcileRouter(t, newModelRouterGatewayReconciler(t, cfg), mr)

	cond := apimeta.FindStatusCondition(fetchTypedRouter(t, c, ns, "gw-model-id").Status.Conditions,
		ModelRouterGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterGatewayReasonUnsupported {
		t.Fatalf("GatewayReady = %+v, want False/%s", cond, modelRouterGatewayReasonUnsupported)
	}
	if !strings.Contains(cond.Message, "backendModelID") {
		t.Errorf("GatewayReady message = %q, want it to name backendModelID", cond.Message)
	}
}

// TestBackendModelIDRefusedOnAgentGateway is the AgentGateway sibling.
func TestBackendModelIDRefusedOnAgentGateway(t *testing.T) {
	c, cfg, stop := startAgentGatewayTestEnv(t, false)
	defer stop()
	ns := newTestNamespace(t, c)

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "agw-model-id", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane:       inferencev1alpha1.ModelRouterDataPlaneAgentGateway,
			AgentGatewayRef: &inferencev1alpha1.AgentGatewayReference{Name: "ai-gateway", Namespace: "ai-gateway"},
			Backends: []inferencev1alpha1.RouterBackend{{
				Name:                "radiance",
				InferenceServiceRef: &corev1.LocalObjectReference{Name: "radiance"},
				BackendModelID:      "qwen3.8-27b-radiance",
			}},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create ModelRouter: %v", err)
	}
	reconcileAgentGatewayRouter(t, newModelRouterAgentGatewayReconciler(t, cfg), mr)

	cond := apimeta.FindStatusCondition(fetchTypedRouter(t, c, ns, "agw-model-id").Status.Conditions,
		ModelRouterAgentGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterAgentGatewayReasonUnsupported {
		t.Fatalf("AgentGatewayReady = %+v, want False/%s", cond, modelRouterAgentGatewayReasonUnsupported)
	}
	if !strings.Contains(cond.Message, "backendModelID") {
		t.Errorf("AgentGatewayReady message = %q, want it to name backendModelID", cond.Message)
	}
}
