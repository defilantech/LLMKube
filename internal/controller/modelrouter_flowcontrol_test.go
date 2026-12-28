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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

func flowControlRouter() *inferencev1alpha1.ModelRouter {
	mr := validRouter()
	mr.Spec.Policy = &inferencev1alpha1.RouterPolicy{
		FlowControl: &inferencev1alpha1.FlowControlPolicy{
			MaxWait: &metav1.Duration{Duration: 30 * time.Second},
			Backends: []inferencev1alpha1.FlowControlBackend{
				{Name: testRouterLocalBackend, MaxConcurrent: 2, MaxQueueDepth: 4},
			},
		},
	}
	mr.Spec.Rules[0].Priority = "critical"
	return mr
}

func flowControlErrors(errs []ModelRouterValidationError) string {
	return formatValidationErrors(errs)
}

func TestValidateModelRouterFlowControl(t *testing.T) {
	if errs := validateModelRouter(flowControlRouter()); len(errs) != 0 {
		t.Fatalf("valid flow-control router rejected: %s", flowControlErrors(errs))
	}
	// A tier entry without maxWait is valid: it inherits the policy maxWait.
	inherit := flowControlRouter()
	inherit.Spec.Policy.FlowControl.Tiers = []inferencev1alpha1.FlowControlTier{{Name: "batch"}}
	if errs := validateModelRouter(inherit); len(errs) != 0 {
		t.Fatalf("tier without maxWait rejected, want inherit: %s", flowControlErrors(errs))
	}

	cases := []struct {
		name       string
		mutate     func(*inferencev1alpha1.ModelRouter)
		wantSubstr string
	}{
		{
			name: "invalid rule priority",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Rules[0].Priority = "urgent"
			},
			wantSubstr: "spec.rules[0].priority",
		},
		{
			name: "rule priority without flowControl",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy = nil
			},
			wantSubstr: "requires spec.policy.flowControl",
		},
		{
			name: "invalid defaultPriority",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.DefaultPriority = "urgent"
			},
			wantSubstr: "spec.policy.flowControl.defaultPriority",
		},
		{
			name: "missing maxWait",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.MaxWait = nil
			},
			wantSubstr: "spec.policy.flowControl.maxWait",
		},
		{
			name: "maxWait too short",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.MaxWait = &metav1.Duration{Duration: 50 * time.Millisecond}
			},
			wantSubstr: "spec.policy.flowControl.maxWait",
		},
		{
			name: "maxWait too long",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.MaxWait = &metav1.Duration{Duration: 31 * time.Minute}
			},
			wantSubstr: "spec.policy.flowControl.maxWait",
		},
		{
			name: "invalid priorityHeader",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.PriorityHeader = "x priority"
			},
			wantSubstr: "spec.policy.flowControl.priorityHeader",
		},
		{
			name: "credential priorityHeader",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.PriorityHeader = "Authorization"
			},
			wantSubstr: "carries a credential",
		},
		{
			name: "credential tenantHeader",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.TenantHeader = "Authorization"
			},
			wantSubstr: "carries a credential",
		},
		{
			name: "tier invalid name",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Tiers = []inferencev1alpha1.FlowControlTier{
					{Name: "urgent", MaxWait: &metav1.Duration{Duration: time.Second}},
				}
			},
			wantSubstr: "tiers[0].name",
		},
		{
			name: "tier duplicate",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Tiers = []inferencev1alpha1.FlowControlTier{
					{Name: "batch", MaxWait: &metav1.Duration{Duration: time.Second}},
					{Name: "batch", MaxWait: &metav1.Duration{Duration: time.Second}},
				}
			},
			wantSubstr: "duplicate tier",
		},
		{
			name: "tier maxWait too short",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Tiers = []inferencev1alpha1.FlowControlTier{
					{Name: "batch", MaxWait: &metav1.Duration{Duration: 50 * time.Millisecond}},
				}
			},
			wantSubstr: "tiers[0].maxWait",
		},
		{
			name: "no backends",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Backends = nil
			},
			wantSubstr: "spec.policy.flowControl.backends",
		},
		{
			name: "empty backend name",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Backends[0].Name = ""
			},
			wantSubstr: "backends[0].name",
		},
		{
			name: "duplicate backend bound",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Backends = append(mr.Spec.Policy.FlowControl.Backends,
					inferencev1alpha1.FlowControlBackend{Name: testRouterLocalBackend, MaxConcurrent: 1})
			},
			wantSubstr: "duplicate backend",
		},
		{
			name: "unknown backend",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Backends[0].Name = "missing"
			},
			wantSubstr: "references undefined backend",
		},
		{
			name: "maxConcurrent zero",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Backends[0].MaxConcurrent = 0
			},
			wantSubstr: "maxConcurrent",
		},
		{
			name: "negative queue depth",
			mutate: func(mr *inferencev1alpha1.ModelRouter) {
				mr.Spec.Policy.FlowControl.Backends[0].MaxQueueDepth = -1
			},
			wantSubstr: "maxQueueDepth",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := flowControlRouter()
			tc.mutate(mr)
			errs := validateModelRouter(mr)
			if len(errs) == 0 {
				t.Fatalf("validateModelRouter accepted invalid flow-control spec, want error containing %q", tc.wantSubstr)
			}
			if got := formatValidationErrors(errs); !strings.Contains(got, tc.wantSubstr) {
				t.Fatalf("errors = %q, want substring %q", got, tc.wantSubstr)
			}
		})
	}
}

func TestValidateModelRouterFlowControlProxyOnly(t *testing.T) {
	mr := flowControlRouter()
	mr.Spec.DataPlane = inferencev1alpha1.ModelRouterDataPlaneGateway
	// Invalid inner flow-control values are the gateway refusal's concern, not
	// validateModelRouter's.
	mr.Spec.Policy.FlowControl.MaxWait = nil
	mr.Spec.Policy.FlowControl.Backends[0].Name = "missing"
	if errs := validateModelRouter(mr); len(errs) != 0 {
		t.Fatalf("gateway dataPlane should skip proxy flow-control validation, got: %s", flowControlErrors(errs))
	}
}

func TestTranslateFlowControl(t *testing.T) {
	if got := translateFlowControl(nil); got != nil {
		t.Fatalf("translateFlowControl(nil) = %+v, want nil", got)
	}
	in := &inferencev1alpha1.FlowControlPolicy{
		MaxWait: &metav1.Duration{Duration: 20 * time.Second},
		Tiers: []inferencev1alpha1.FlowControlTier{
			{Name: "batch", MaxWait: &metav1.Duration{Duration: 5 * time.Second}},
		},
		Backends: []inferencev1alpha1.FlowControlBackend{
			{Name: "b", MaxConcurrent: 3, MaxQueueDepth: 7},
		},
	}
	got := translateFlowControl(in)
	if got.DefaultPriority != router.DefaultFlowPriority {
		t.Errorf("DefaultPriority = %q, want %q", got.DefaultPriority, router.DefaultFlowPriority)
	}
	if got.TenantHeader != router.DefaultTeamHeaderKey {
		t.Errorf("TenantHeader = %q, want %q", got.TenantHeader, router.DefaultTeamHeaderKey)
	}
	if got.MaxWait != 20*time.Second {
		t.Errorf("MaxWait = %s, want 20s", got.MaxWait)
	}
	if len(got.Tiers) != 1 || got.Tiers[0].Name != "batch" || got.Tiers[0].MaxWait != 5*time.Second {
		t.Errorf("Tiers = %+v, want batch/5s", got.Tiers)
	}
	if len(got.Backends) != 1 || got.Backends[0] != (router.FlowBackend{Name: "b", MaxConcurrent: 3, MaxQueueDepth: 7}) {
		t.Errorf("Backends = %+v, want b/3/7", got.Backends)
	}

	explicit := &inferencev1alpha1.FlowControlPolicy{
		DefaultPriority: "background",
		PriorityHeader:  "X-Priority",
		TenantHeader:    "X-Team",
		MaxWait:         &metav1.Duration{Duration: time.Second},
		Backends:        []inferencev1alpha1.FlowControlBackend{{Name: "b", MaxConcurrent: 1}},
	}
	got = translateFlowControl(explicit)
	if got.DefaultPriority != "background" || got.PriorityHeader != "X-Priority" || got.TenantHeader != "X-Team" {
		t.Errorf("explicit fields not copied: %+v", got)
	}

	rule := translateRule(&inferencev1alpha1.RouterRule{
		Name:     "r",
		Route:    inferencev1alpha1.RuleRoute{Backends: []string{"b"}},
		Priority: "batch",
	})
	if rule.Priority != "batch" {
		t.Errorf("translated rule priority = %q, want batch", rule.Priority)
	}
}

func TestFlowControlDocsExample(t *testing.T) {
	const example = `
apiVersion: inference.llmkube.dev/v1alpha1
kind: ModelRouter
metadata:
  name: example
spec:
  backends:
    - name: qwen3-vllm
      inferenceServiceRef:
        name: qwen3-vllm
      tier: local
  rules:
    - name: batch-jobs
      match:
        headers:
          X-Job-Class: batch
      priority: batch
      route:
        backends:
          - qwen3-vllm
  policy:
    flowControl:
      maxWait: 30s
      backends:
        - name: qwen3-vllm
          maxConcurrent: 4
          maxQueueDepth: 32
`
	var mr inferencev1alpha1.ModelRouter
	if err := yaml.Unmarshal([]byte(example), &mr); err != nil {
		t.Fatalf("unmarshal docs example: %v", err)
	}
	if errs := validateModelRouter(&mr); len(errs) != 0 {
		t.Fatalf("docs example invalid: %s", flowControlErrors(errs))
	}
	policy := translatePolicy(mr.Spec.Policy)
	if policy.FlowControl == nil {
		t.Fatal("docs example produced nil wire FlowControl")
	}
	if policy.FlowControl.DefaultPriority != router.DefaultFlowPriority {
		t.Errorf("default priority = %q, want %q", policy.FlowControl.DefaultPriority, router.DefaultFlowPriority)
	}
	if policy.FlowControl.TenantHeader != router.DefaultTeamHeaderKey {
		t.Errorf("tenant header = %q, want %q", policy.FlowControl.TenantHeader, router.DefaultTeamHeaderKey)
	}
	if policy.FlowControl.PriorityHeader != "" {
		t.Errorf("priority header = %q, want empty", policy.FlowControl.PriorityHeader)
	}
	if policy.FlowControl.MaxWait != 30*time.Second {
		t.Errorf("maxWait = %s, want 30s", policy.FlowControl.MaxWait)
	}
	if len(policy.FlowControl.Backends) != 1 || policy.FlowControl.Backends[0].MaxConcurrent != 4 ||
		policy.FlowControl.Backends[0].MaxQueueDepth != 32 {
		t.Errorf("backends = %+v, want qwen3-vllm/4/32", policy.FlowControl.Backends)
	}
	cfg := &router.Config{
		Backends: []router.Backend{{Name: "qwen3-vllm", Tier: "local", Address: "http://127.0.0.1:1"}},
		Rules:    []router.Rule{translateRule(&mr.Spec.Rules[0])},
		Policy:   policy,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("docs example wire config invalid: %v", err)
	}
}

func TestUnsupportedFlowControlMessage(t *testing.T) {
	plain := validGatewayRouter()
	if msg := unsupportedFlowControlMessage(plain); msg != "" {
		t.Errorf("plain gateway router rejected: %q", msg)
	}
	if msg := agentGatewayUnsupportedFlowControlMessage(plain); msg != "" {
		t.Errorf("plain agentgateway router rejected: %q", msg)
	}

	withFC := validGatewayRouter()
	withFC.Spec.Policy = &inferencev1alpha1.RouterPolicy{FlowControl: &inferencev1alpha1.FlowControlPolicy{}}
	if msg := unsupportedFlowControlMessage(withFC); !strings.Contains(msg, "policy.flowControl") {
		t.Errorf("gateway flowControl message = %q, want policy.flowControl", msg)
	}
	if msg := agentGatewayUnsupportedFlowControlMessage(withFC); !strings.Contains(msg, "policy.flowControl") {
		t.Errorf("agentgateway flowControl message = %q, want policy.flowControl", msg)
	}

	withPriority := validGatewayRouter()
	withPriority.Spec.Rules[0].Priority = "batch"
	if msg := unsupportedFlowControlMessage(withPriority); !strings.Contains(msg, "priority") {
		t.Errorf("gateway rule priority message = %q, want priority", msg)
	}
	if msg := agentGatewayUnsupportedFlowControlMessage(withPriority); !strings.Contains(msg, "priority") {
		t.Errorf("agentgateway rule priority message = %q, want priority", msg)
	}
}

func TestModelRouterWebhookFlowControl(t *testing.T) {
	ctx := context.Background()
	v := &ModelRouterValidator{}

	// Proxy-mode valid spec accepted.
	mr := flowControlRouter()
	mr.ObjectMeta = metav1.ObjectMeta{Name: "fc", Namespace: "default"}
	if _, err := v.ValidateCreate(ctx, mr); err != nil {
		t.Fatalf("valid proxy flow-control spec rejected: %v", err)
	}

	// Invalid flow-control config rejected at admission.
	bad := flowControlRouter()
	bad.ObjectMeta = metav1.ObjectMeta{Name: "fc", Namespace: "default"}
	bad.Spec.Policy.FlowControl.MaxWait = nil
	if _, err := v.ValidateCreate(ctx, bad); err == nil {
		t.Fatal("webhook accepted proxy flow-control spec without maxWait")
	}

	// Gateway router with flowControl refused at admission.
	gw := validGatewayRouter()
	gw.Spec.Policy = &inferencev1alpha1.RouterPolicy{
		FlowControl: &inferencev1alpha1.FlowControlPolicy{
			MaxWait:  &metav1.Duration{Duration: time.Second},
			Backends: []inferencev1alpha1.FlowControlBackend{{Name: "qwen-cuda", MaxConcurrent: 1}},
		},
	}
	if _, err := v.ValidateCreate(ctx, gw); err == nil {
		t.Fatal("webhook accepted flowControl on a Gateway router")
	}

	// Gateway router with rule priority refused at admission.
	gwPrio := validGatewayRouter()
	gwPrio.Spec.Rules[0].Priority = "batch"
	if _, err := v.ValidateCreate(ctx, gwPrio); err == nil {
		t.Fatal("webhook accepted rule priority on a Gateway router")
	}
}
