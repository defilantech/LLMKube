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
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// TestModelRouterGateway_GuardrailsFailsLoud covers the guardrails honest
// boundary: a dataPlane: Gateway router with policy.classification.guardrails
// is refused loudly and generates nothing, because Gateway mode does not run
// the router-proxy that performs the callout.
func TestModelRouterGateway_GuardrailsFailsLoud(t *testing.T) {
	c, cfg, stop := startGatewayTestEnv(t, true)
	defer stop()
	ns := newTestNamespace(t, c)

	makeBackendISvcInNamespace(t, c, ns, "guardrails-cuda")

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "guardrails-router", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane:  inferencev1alpha1.ModelRouterDataPlaneGateway,
			GatewayRef: &inferencev1alpha1.GatewayReference{Name: "ai-gateway", Namespace: "ai-gateway"},
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "guardrails-cuda", InferenceServiceRef: corev1LocalRef("guardrails-cuda"), Tier: "local"},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:  "r",
					Match: &inferencev1alpha1.RuleMatch{Models: []string{"qwen35-27b"}},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"guardrails-cuda"}},
				},
			},
			Policy: &inferencev1alpha1.RouterPolicy{
				Classification: &inferencev1alpha1.ClassificationPolicy{
					Mode: "detector",
					Guardrails: &inferencev1alpha1.GuardrailsPolicy{
						Address: "guardrails.platform.svc:50051",
						Timeout: &metav1.Duration{Duration: time.Second},
					},
				},
			},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}

	r := newModelRouterGatewayReconciler(t, cfg)
	reconcileRouter(t, r, mr)

	assertNotExistsInNamespace(t, c, backendGVK(), ns, "guardrails-cuda")
	assertNotExistsInNamespace(t, c, aiServiceBackendGVK(), ns, "guardrails-cuda")
	assertNotExistsInNamespace(t, c, aiGatewayRouteGVK(), ns, "guardrails-router")
	assertNotExistsInNamespace(t, c, securityPolicyGVK(), ns, "guardrails-router")
	assertNotExistsInNamespace(t, c, btpGVK(), ns, "guardrails-router")

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "guardrails-router", Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterGatewayReasonUnsupportedGuardrails {
		t.Errorf("expected GatewayReady=False/%s, got %+v", modelRouterGatewayReasonUnsupportedGuardrails, cond)
	}
}

// TestModelRouterAgentGateway_GuardrailsFailsLoud is the AgentGateway twin:
// policy.classification.guardrails is refused loudly and nothing is
// generated.
func TestModelRouterAgentGateway_GuardrailsFailsLoud(t *testing.T) {
	c, cfg, stop := startAgentGatewayTestEnv(t, true)
	defer stop()
	ns := newTestNamespace(t, c)

	makeBackendISvcInNamespace(t, c, ns, "guardrails-cuda")
	makeGateway(t, c, ns, "ai-gateway", nil, nil)

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "guardrails-router", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane: inferencev1alpha1.ModelRouterDataPlaneAgentGateway,
			AgentGatewayRef: &inferencev1alpha1.AgentGatewayReference{
				Name: "ai-gateway", EndpointPicker: "epp", EndpointPickerPort: 9002,
			},
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "guardrails-cuda", InferenceServiceRef: corev1LocalRef("guardrails-cuda"), Tier: "local"},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:  "r",
					Match: &inferencev1alpha1.RuleMatch{Models: []string{"qwen35-27b"}},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"guardrails-cuda"}},
				},
			},
			Policy: &inferencev1alpha1.RouterPolicy{
				Classification: &inferencev1alpha1.ClassificationPolicy{
					Mode: "hybrid",
					Guardrails: &inferencev1alpha1.GuardrailsPolicy{
						Address: "guardrails.platform.svc:50051",
					},
				},
			},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}

	r := newModelRouterAgentGatewayReconciler(t, cfg)
	reconcileAgentGatewayRouter(t, r, mr)

	assertNotExistsInNamespace(t, c, inferencePoolGVK(), ns, "guardrails-cuda")
	assertNotExistsInNamespace(t, c, agentGatewayPolicyGVK(), ns, "guardrails-router")
	assertNotExistsInNamespace(t, c, gatewayHTTPRouteGVK(), ns, "guardrails-router")

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "guardrails-router", Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterAgentGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterAgentGatewayReasonUnsupportedGuardrails {
		t.Errorf("expected AgentGatewayReady=False/%s, got %+v", modelRouterAgentGatewayReasonUnsupportedGuardrails, cond)
	}
}
