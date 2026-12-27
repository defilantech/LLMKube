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

// TestModelRouterGateway_FlowControlFailsLoud covers the flow-control honest
// boundary: a dataPlane: Gateway router with policy.flowControl is refused
// loudly (GatewayReady=False) and generates nothing, because the router-proxy
// that enforces flow control is not provisioned in Gateway mode.
func TestModelRouterGateway_FlowControlFailsLoud(t *testing.T) {
	c, cfg, stop := startGatewayTestEnv(t, true)
	defer stop()
	ns := newTestNamespace(t, c)

	makeBackendISvcInNamespace(t, c, ns, "flow-cuda")

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "flow-router", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane:  inferencev1alpha1.ModelRouterDataPlaneGateway,
			GatewayRef: &inferencev1alpha1.GatewayReference{Name: "ai-gateway", Namespace: "ai-gateway"},
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "flow-cuda", InferenceServiceRef: corev1LocalRef("flow-cuda"), Tier: "local"},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:  "r",
					Match: &inferencev1alpha1.RuleMatch{Models: []string{"qwen35-27b"}},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"flow-cuda"}},
				},
			},
			Policy: &inferencev1alpha1.RouterPolicy{
				FlowControl: &inferencev1alpha1.FlowControlPolicy{
					MaxWait:  &metav1.Duration{Duration: time.Second},
					Backends: []inferencev1alpha1.FlowControlBackend{{Name: "flow-cuda", MaxConcurrent: 1}},
				},
			},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}

	r := newModelRouterGatewayReconciler(t, cfg)
	reconcileRouter(t, r, mr)

	assertNotExistsInNamespace(t, c, backendGVK(), ns, "flow-cuda")
	assertNotExistsInNamespace(t, c, aiServiceBackendGVK(), ns, "flow-cuda")
	assertNotExistsInNamespace(t, c, aiGatewayRouteGVK(), ns, "flow-router")
	assertNotExistsInNamespace(t, c, securityPolicyGVK(), ns, "flow-router")
	assertNotExistsInNamespace(t, c, btpGVK(), ns, "flow-router")

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "flow-router", Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterGatewayReasonUnsupportedFlowControl {
		t.Errorf("expected GatewayReady=False/%s, got %+v", modelRouterGatewayReasonUnsupportedFlowControl, cond)
	}
}

// TestModelRouterAgentGateway_FlowControlFailsLoud is the AgentGateway twin:
// policy.flowControl is refused loudly and nothing is generated.
func TestModelRouterAgentGateway_FlowControlFailsLoud(t *testing.T) {
	c, cfg, stop := startAgentGatewayTestEnv(t, true)
	defer stop()
	ns := newTestNamespace(t, c)

	makeBackendISvcInNamespace(t, c, ns, "flow-cuda")
	makeGateway(t, c, ns, "ai-gateway", nil, nil)

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "flow-router", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane: inferencev1alpha1.ModelRouterDataPlaneAgentGateway,
			AgentGatewayRef: &inferencev1alpha1.AgentGatewayReference{
				Name: "ai-gateway", EndpointPicker: "epp", EndpointPickerPort: 9002,
			},
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "flow-cuda", InferenceServiceRef: corev1LocalRef("flow-cuda"), Tier: "local"},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:  "r",
					Match: &inferencev1alpha1.RuleMatch{Models: []string{"qwen35-27b"}},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"flow-cuda"}},
				},
			},
			Policy: &inferencev1alpha1.RouterPolicy{
				FlowControl: &inferencev1alpha1.FlowControlPolicy{
					MaxWait:  &metav1.Duration{Duration: time.Second},
					Backends: []inferencev1alpha1.FlowControlBackend{{Name: "flow-cuda", MaxConcurrent: 1}},
				},
			},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}

	r := newModelRouterAgentGatewayReconciler(t, cfg)
	reconcileAgentGatewayRouter(t, r, mr)

	assertNotExistsInNamespace(t, c, inferencePoolGVK(), ns, "flow-cuda")
	assertNotExistsInNamespace(t, c, agentGatewayPolicyGVK(), ns, "flow-router")
	assertNotExistsInNamespace(t, c, gatewayHTTPRouteGVK(), ns, "flow-router")

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "flow-router", Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterAgentGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterAgentGatewayReasonUnsupportedFlowControl {
		t.Errorf("expected AgentGatewayReady=False/%s, got %+v", modelRouterAgentGatewayReasonUnsupportedFlowControl, cond)
	}
}
