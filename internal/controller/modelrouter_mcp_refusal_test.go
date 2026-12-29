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
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// TestModelRouterValidator_MCPRefusedOnGatewayPlanes covers the webhook
// refusal: an enabled spec.mcpServer is refused on Gateway and AgentGateway,
// accepted when disabled, and accepted in Proxy mode.
func TestModelRouterValidator_MCPRefusedOnGatewayPlanes(t *testing.T) {
	v := &ModelRouterValidator{}
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		plane inferencev1alpha1.ModelRouterDataPlane
		build func() *inferencev1alpha1.ModelRouter
	}{
		{name: "Gateway", plane: inferencev1alpha1.ModelRouterDataPlaneGateway, build: validGatewayRouter},
		{name: "AgentGateway", plane: inferencev1alpha1.ModelRouterDataPlaneAgentGateway, build: validAgentGatewayRouter},
	} {
		t.Run(tc.name+" enabled refused", func(t *testing.T) {
			mr := tc.build()
			mr.Spec.MCPServer = &inferencev1alpha1.MCPServerSpec{Enabled: true}
			_, err := v.ValidateCreate(ctx, mr)
			if err == nil {
				t.Fatalf("expected enabled mcpServer on %s to be refused", tc.plane)
			}
			if !strings.Contains(err.Error(), "spec.mcpServer") || !strings.Contains(err.Error(), "dataPlane: "+string(tc.plane)) {
				t.Errorf("error = %v, want spec.mcpServer refusal naming %s", err, tc.plane)
			}
		})
		t.Run(tc.name+" disabled accepted", func(t *testing.T) {
			mr := tc.build()
			mr.Spec.MCPServer = &inferencev1alpha1.MCPServerSpec{Enabled: false}
			if _, err := v.ValidateCreate(ctx, mr); err != nil {
				t.Errorf("disabled mcpServer on %s rejected: %v", tc.plane, err)
			}
		})
	}

	t.Run("Proxy enabled accepted", func(t *testing.T) {
		mr := validGatewayRouter()
		mr.Spec.DataPlane = inferencev1alpha1.ModelRouterDataPlaneProxy
		mr.Spec.GatewayRef = nil
		mr.Spec.MCPServer = mcpTestSpec()
		if _, err := v.ValidateCreate(ctx, mr); err != nil {
			t.Errorf("valid Proxy-mode mcpServer rejected: %v", err)
		}
	})

	t.Run("Proxy invalid rejected", func(t *testing.T) {
		mr := validGatewayRouter()
		mr.Spec.DataPlane = inferencev1alpha1.ModelRouterDataPlaneProxy
		mr.Spec.GatewayRef = nil
		mr.Spec.MCPServer = mcpTestSpec()
		mr.Spec.MCPServer.Issuer = ""
		_, err := v.ValidateCreate(ctx, mr)
		if err == nil || !strings.Contains(err.Error(), "spec.mcpServer.issuer") {
			t.Errorf("invalid Proxy-mode mcpServer error = %v, want spec.mcpServer.issuer", err)
		}
	})
}

// TestModelRouterGateway_MCPFailsLoud covers the Gateway honest boundary: an
// enabled spec.mcpServer is refused loudly and generates nothing.
func TestModelRouterGateway_MCPFailsLoud(t *testing.T) {
	c, cfg, stop := startGatewayTestEnv(t, true)
	defer stop()
	ns := newTestNamespace(t, c)

	makeBackendISvcInNamespace(t, c, ns, "mcp-cuda")

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-router", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane:  inferencev1alpha1.ModelRouterDataPlaneGateway,
			GatewayRef: &inferencev1alpha1.GatewayReference{Name: "ai-gateway", Namespace: "ai-gateway"},
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "mcp-cuda", InferenceServiceRef: corev1LocalRef("mcp-cuda"), Tier: "local"},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:  "r",
					Match: &inferencev1alpha1.RuleMatch{Models: []string{"qwen35-27b"}},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"mcp-cuda"}},
				},
			},
			MCPServer: &inferencev1alpha1.MCPServerSpec{Enabled: true},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}

	r := newModelRouterGatewayReconciler(t, cfg)
	reconcileRouter(t, r, mr)

	assertNotExistsInNamespace(t, c, backendGVK(), ns, "mcp-cuda")
	assertNotExistsInNamespace(t, c, aiServiceBackendGVK(), ns, "mcp-cuda")
	assertNotExistsInNamespace(t, c, aiGatewayRouteGVK(), ns, "mcp-router")
	assertNotExistsInNamespace(t, c, securityPolicyGVK(), ns, "mcp-router")
	assertNotExistsInNamespace(t, c, btpGVK(), ns, "mcp-router")

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "mcp-router", Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterGatewayReasonUnsupportedMCP {
		t.Errorf("expected GatewayReady=False/%s, got %+v", modelRouterGatewayReasonUnsupportedMCP, cond)
	}
}

// TestModelRouterAgentGateway_MCPFailsLoud is the AgentGateway twin: an
// enabled spec.mcpServer is refused loudly and nothing is generated.
func TestModelRouterAgentGateway_MCPFailsLoud(t *testing.T) {
	c, cfg, stop := startAgentGatewayTestEnv(t, true)
	defer stop()
	ns := newTestNamespace(t, c)

	makeBackendISvcInNamespace(t, c, ns, "mcp-cuda")
	makeGateway(t, c, ns, "ai-gateway", nil, nil)

	mr := &inferencev1alpha1.ModelRouter{
		ObjectMeta: metav1.ObjectMeta{Name: "mcp-router", Namespace: ns},
		Spec: inferencev1alpha1.ModelRouterSpec{
			DataPlane: inferencev1alpha1.ModelRouterDataPlaneAgentGateway,
			AgentGatewayRef: &inferencev1alpha1.AgentGatewayReference{
				Name: "ai-gateway", EndpointPicker: "epp", EndpointPickerPort: 9002,
			},
			Backends: []inferencev1alpha1.RouterBackend{
				{Name: "mcp-cuda", InferenceServiceRef: corev1LocalRef("mcp-cuda"), Tier: "local"},
			},
			Rules: []inferencev1alpha1.RouterRule{
				{
					Name:  "r",
					Match: &inferencev1alpha1.RuleMatch{Models: []string{"qwen35-27b"}},
					Route: inferencev1alpha1.RuleRoute{Backends: []string{"mcp-cuda"}},
				},
			},
			MCPServer: &inferencev1alpha1.MCPServerSpec{Enabled: true},
		},
	}
	if err := c.Create(context.Background(), mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}

	r := newModelRouterAgentGatewayReconciler(t, cfg)
	reconcileAgentGatewayRouter(t, r, mr)

	assertNotExistsInNamespace(t, c, inferencePoolGVK(), ns, "mcp-cuda")
	assertNotExistsInNamespace(t, c, agentGatewayPolicyGVK(), ns, "mcp-router")
	assertNotExistsInNamespace(t, c, gatewayHTTPRouteGVK(), ns, "mcp-router")

	fresh := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "mcp-router", Namespace: ns}, fresh); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(fresh.Status.Conditions, ModelRouterAgentGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterAgentGatewayReasonUnsupportedMCP {
		t.Errorf("expected AgentGatewayReady=False/%s, got %+v", modelRouterAgentGatewayReasonUnsupportedMCP, cond)
	}
}
