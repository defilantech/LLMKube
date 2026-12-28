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
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// classifierRouter builds a pii fail-closed router to a local backend with a
// cloud defaultRoute and the given classification mode.
func classifierRouter(ns, name, isvcName, mode string) *inferencev1alpha1.ModelRouter {
	return &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane: inferencev1alpha1.ModelRouterDataPlaneProxy,
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "local", Tier: "local", InferenceServiceRef: corev1LocalRef(isvcName)},
				{
					Name: "cloud",
					Tier: "cloud",
					External: &inferencev1alpha1.ExternalProvider{
						Provider: "anthropic",
						Model:    "claude-opus-4-7",
						URL:      "https://api.anthropic.com",
					},
				},
			},
			Rules: []inferencev1alpha1.RouterRule{{
				Name:       "pii-stays-local",
				Match:      &inferencev1alpha1.RuleMatch{DataClassification: []string{"pii"}},
				Route:      inferencev1alpha1.RuleRoute{Backends: []string{"local"}},
				FailClosed: true,
			}},
			DefaultRoute: "cloud",
			Policy: &inferencev1alpha1.RouterPolicy{
				Classification: &inferencev1alpha1.ClassificationPolicy{Mode: mode},
			},
		},
	}
}

// makeLocalBackend creates the InferenceService a classifierRouter's local
// backend references, so the backend resolves to a Service address and the
// router compiles.
func makeLocalBackend(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: name,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
		},
	}
	if err := c.Create(context.Background(), isvc); err != nil {
		t.Fatalf("create backend isvc %s: %v", name, err)
	}
}

// assertProxyProvisioned checks the router reports Validated=True and its
// router-proxy ConfigMap and Deployment exist.
func assertProxyProvisioned(t *testing.T, c client.Client, ns, name string) (*corev1.ConfigMap, *appsv1.Deployment) {
	t.Helper()
	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterConditionValidated)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Validated = %+v, want True", cond)
	}
	key := types.NamespacedName{Name: routerProxyResourceName(name), Namespace: ns}
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), key, cm); err != nil {
		t.Fatalf("router-proxy ConfigMap: %v", err)
	}
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(), key, deploy); err != nil {
		t.Fatalf("router-proxy Deployment: %v", err)
	}
	return cm, deploy
}

// compiledClassificationMode reads the classification mode out of the
// router-proxy ConfigMap, the bytes the proxy loads at startup.
func compiledClassificationMode(t *testing.T, cm *corev1.ConfigMap) string {
	t.Helper()
	var wire struct {
		Policy struct {
			Classification struct {
				Mode string `json:"mode"`
			} `json:"classification"`
		} `json:"policy"`
	}
	if err := json.Unmarshal([]byte(cm.Data[routerProxyConfigKey]), &wire); err != nil {
		t.Fatalf("parse router-proxy config: %v", err)
	}
	return wire.Policy.Classification.Mode
}

// TestModelRouterProxyCompilesClassificationModes: a Proxy router that asks
// for detector or hybrid is Validated and gets a router-proxy config naming
// that mode.
func TestModelRouterProxyCompilesClassificationModes(t *testing.T) {
	c, _, stop := startBudgetTestEnv(t)
	defer stop()

	for _, mode := range []string{"detector", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			ns := newTestNamespace(t, c)
			makeLocalBackend(t, c, ns, "qwen")
			mr := classifierRouter(ns, "pii-router", "qwen", mode)
			if err := c.Create(context.Background(), mr); err != nil {
				t.Fatalf("create modelrouter: %v", err)
			}

			r := &ModelRouterReconciler{Client: c, Scheme: scheme.Scheme, RouterProxyImage: "test-image"}
			reconcileRouterOnce(t, r, ns, mr.Name)

			cm, _ := assertProxyProvisioned(t, c, ns, mr.Name)
			if got := compiledClassificationMode(t, cm); got != mode {
				t.Errorf("compiled mode = %q, want %q", got, mode)
			}
		})
	}
}

// TestModelRouterProxyCompilesClassificationGuardrails: guardrails address and
// timeout reach the proxy config, with the default timeout applied when unset.
func TestModelRouterProxyCompilesClassificationGuardrails(t *testing.T) {
	c, _, stop := startBudgetTestEnv(t)
	defer stop()
	ns := newTestNamespace(t, c)

	makeLocalBackend(t, c, ns, "qwen")
	mr := classifierRouter(ns, "guardrails-router", "qwen", "hybrid")
	mr.Spec.Policy.Classification.Guardrails = &inferencev1alpha1.GuardrailsPolicy{
		Address: "guardrails.platform.svc:50051",
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}
	r := &ModelRouterReconciler{Client: c, Scheme: scheme.Scheme, RouterProxyImage: "test-image"}
	reconcileRouterOnce(t, r, ns, mr.Name)

	cm, deploy := assertProxyProvisioned(t, c, ns, mr.Name)
	var wire struct {
		Policy struct {
			Classification struct {
				Guardrails *struct {
					Address string        `json:"address"`
					Timeout time.Duration `json:"timeout"`
				} `json:"guardrails"`
			} `json:"classification"`
		} `json:"policy"`
	}
	if err := json.Unmarshal([]byte(cm.Data[routerProxyConfigKey]), &wire); err != nil {
		t.Fatalf("parse router-proxy config: %v", err)
	}
	g := wire.Policy.Classification.Guardrails
	if g == nil || g.Address != "guardrails.platform.svc:50051" {
		t.Fatalf("compiled guardrails = %+v, want address guardrails.platform.svc:50051", g)
	}
	if g.Timeout != 2*time.Second {
		t.Errorf("default guardrails timeout = %s, want 2s", g.Timeout)
	}

	hashBefore := deploy.Spec.Template.Annotations[routerProxyConfigHashAnnotation]
	if hashBefore == "" {
		t.Fatal("Deployment config hash annotation is empty")
	}
	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: mr.Name, Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	fresh.Spec.Policy.Classification.Guardrails.Address = "guardrails.platform.svc:50052"
	fresh.Spec.Policy.Classification.Guardrails.Timeout = &metav1.Duration{Duration: 3 * time.Second}
	if err := c.Update(context.Background(), fresh); err != nil {
		t.Fatalf("update guardrails config: %v", err)
	}
	reconcileRouterOnce(t, r, ns, mr.Name)
	cmAfter, deployAfter := assertProxyProvisioned(t, c, ns, mr.Name)
	if err := json.Unmarshal([]byte(cmAfter.Data[routerProxyConfigKey]), &wire); err != nil {
		t.Fatalf("parse router-proxy config after update: %v", err)
	}
	if g := wire.Policy.Classification.Guardrails; g == nil || g.Address != "guardrails.platform.svc:50052" || g.Timeout != 3*time.Second {
		t.Errorf("compiled guardrails after update = %+v, want address guardrails.platform.svc:50052 and timeout 3s", g)
	}
	if got := deployAfter.Spec.Template.Annotations[routerProxyConfigHashAnnotation]; got == hashBefore {
		t.Errorf("Deployment config hash stayed %q after guardrails change", got)
	}
}

// TestModelRouterProxyInvalidClassificationKeepsLastConfig: an invalid spec
// leaves the router-proxy objects as they were, so an edit that breaks
// guardrails validation keeps serving the last good config.
func TestModelRouterProxyInvalidClassificationKeepsLastConfig(t *testing.T) {
	c, _, stop := startBudgetTestEnv(t)
	defer stop()
	ns := newTestNamespace(t, c)

	makeLocalBackend(t, c, ns, "qwen")
	mr := classifierRouter(ns, "edited-router", "qwen", "detector")
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}
	r := &ModelRouterReconciler{Client: c, Scheme: scheme.Scheme, RouterProxyImage: "test-image"}
	reconcileRouterOnce(t, r, ns, mr.Name)

	key := types.NamespacedName{Name: routerProxyResourceName(mr.Name), Namespace: ns}
	before := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), key, before); err != nil {
		t.Fatalf("router-proxy ConfigMap: %v", err)
	}
	deployBefore := &appsv1.Deployment{}
	if err := c.Get(context.Background(), key, deployBefore); err != nil {
		t.Fatalf("router-proxy Deployment: %v", err)
	}

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: mr.Name, Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	fresh.Spec.Policy.Classification.Guardrails = &inferencev1alpha1.GuardrailsPolicy{
		Address: "not-a-host-port",
	}
	if err := c.Update(context.Background(), fresh); err != nil {
		t.Fatalf("edit guardrails invalid: %v", err)
	}
	reconcileRouterOnce(t, r, ns, mr.Name)

	got := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: mr.Name, Namespace: ns}, got); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, ModelRouterConditionValidated)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ModelRouterReasonSpecInvalid {
		t.Fatalf("Validated = %+v, want False/SpecInvalid", cond)
	}
	if !strings.Contains(cond.Message, "spec.policy.classification.guardrails.address") {
		t.Errorf("Validated message %q does not name guardrails.address", cond.Message)
	}
	after := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), key, after); err != nil {
		t.Fatalf("router-proxy ConfigMap after invalid edit: %v", err)
	}
	if after.Data[routerProxyConfigKey] != before.Data[routerProxyConfigKey] {
		t.Errorf("router-proxy config changed after the refused edit")
	}
	deployAfter := &appsv1.Deployment{}
	if err := c.Get(context.Background(), key, deployAfter); err != nil {
		t.Fatalf("router-proxy Deployment after invalid edit: %v", err)
	}
	if hashBefore, hashAfter := deployBefore.Spec.Template.Annotations[routerProxyConfigHashAnnotation],
		deployAfter.Spec.Template.Annotations[routerProxyConfigHashAnnotation]; hashAfter != hashBefore {
		t.Errorf("Deployment config hash moved from %q to %q", hashBefore, hashAfter)
	}
}
