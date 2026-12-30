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
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
)

func TestLoadAndValidateNetworkIsolationConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	validPath := filepath.Join(dir, "config.json")
	validJSON := `{
		"defaultMode": "IngressOnly",
		"minMode": "Strict",
		"allowServiceOverrides": false,
		"controllerNamespace": "llmkube-system",
		"allowedIngress": [
			{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "gateway-ns"}}}
		]
	}`
	if err := os.WriteFile(validPath, []byte(validJSON), 0o600); err != nil {
		t.Fatalf("write valid config: %v", err)
	}

	cfg, err := LoadNetworkIsolationConfig(validPath)
	if err != nil {
		t.Fatalf("LoadNetworkIsolationConfig returned error: %v", err)
	}
	if cfg.DefaultMode != inferencev1alpha1.NetworkIsolationIngressOnly {
		t.Errorf("DefaultMode = %q, want IngressOnly", cfg.DefaultMode)
	}
	if cfg.MinMode != inferencev1alpha1.NetworkIsolationStrict {
		t.Errorf("MinMode = %q, want Strict", cfg.MinMode)
	}
	if cfg.overridesAllowed() {
		t.Errorf("overridesAllowed() = true, want false")
	}
	if len(cfg.AllowedIngress) != 1 {
		t.Errorf("AllowedIngress len = %d, want 1", len(cfg.AllowedIngress))
	}

	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"defaultMode": "Permissive"}`), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := LoadNetworkIsolationConfig(badPath); err == nil {
		t.Errorf("expected error for unknown mode Permissive, got nil")
	}

	if _, err := LoadNetworkIsolationConfig(filepath.Join(dir, "missing.json")); err == nil {
		t.Errorf("expected error for missing config file, got nil")
	}
}

func TestAutomountServiceAccountTokenDefaultAndOptIn(t *testing.T) {
	t.Parallel()

	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "m-token", Namespace: "default"},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "pvc://weights/model.gguf",
			Format: "gguf",
		},
	}
	baseIsvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-default-sa", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: model.Name},
	}

	// Default Disabled isolation: nil (preserves existing PodSpec hash on upgrade).
	rDisabled := &InferenceServiceReconciler{}
	dep, _, err := rDisabled.constructDeploymentForCache(baseIsvc, model, effectiveModelCache{}, nil, nil, 1, "", "", runtimeCachePlan{})
	if err != nil {
		t.Fatalf("constructDeploymentForCache (disabled): %v", err)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken != nil {
		t.Errorf("Disabled AutomountServiceAccountToken = %v, want nil", *dep.Spec.Template.Spec.AutomountServiceAccountToken)
	}

	// Active network isolation (Strict): defaults to false automatically.
	rStrict := &InferenceServiceReconciler{
		NetworkIsolation: NetworkIsolationConfig{DefaultMode: inferencev1alpha1.NetworkIsolationStrict},
	}
	depStrict, _, err := rStrict.constructDeploymentForCache(baseIsvc, model, effectiveModelCache{}, nil, nil, 1, "", "", runtimeCachePlan{})
	if err != nil {
		t.Fatalf("constructDeploymentForCache (strict): %v", err)
	}
	if depStrict.Spec.Template.Spec.AutomountServiceAccountToken == nil || *depStrict.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Errorf("Strict AutomountServiceAccountToken = %v, want false", depStrict.Spec.Template.Spec.AutomountServiceAccountToken)
	}

	// Explicit opt-in true overrides even under Strict isolation.
	isvcOptIn := baseIsvc.DeepCopy()
	isvcOptIn.Spec.AutomountServiceAccountToken = ptr.To(true)
	depOptIn, _, err := rStrict.constructDeploymentForCache(isvcOptIn, model, effectiveModelCache{}, nil, nil, 1, "", "", runtimeCachePlan{})
	if err != nil {
		t.Fatalf("constructDeploymentForCache (opt-in true): %v", err)
	}
	if depOptIn.Spec.Template.Spec.AutomountServiceAccountToken == nil || !*depOptIn.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Errorf("opt-in AutomountServiceAccountToken = %v, want true", depOptIn.Spec.Template.Spec.AutomountServiceAccountToken)
	}

	// Explicit false works independently even under Disabled isolation.
	isvcFalse := baseIsvc.DeepCopy()
	isvcFalse.Spec.AutomountServiceAccountToken = ptr.To(false)
	depFalse, _, err := rDisabled.constructDeploymentForCache(isvcFalse, model, effectiveModelCache{}, nil, nil, 1, "", "", runtimeCachePlan{})
	if err != nil {
		t.Fatalf("constructDeploymentForCache (explicit false): %v", err)
	}
	if depFalse.Spec.Template.Spec.AutomountServiceAccountToken == nil || *depFalse.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Errorf("explicit false AutomountServiceAccountToken = %v, want false", depFalse.Spec.Template.Spec.AutomountServiceAccountToken)
	}
}

func createReadyModelForNetIso(t *testing.T, ctx context.Context, c client.Client, ns, name string, metal bool) *inferencev1alpha1.Model {
	t.Helper()
	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "pvc://weights/model.gguf",
			Format: "gguf",
		},
	}
	if metal {
		m.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: "metal"}
	}
	if err := c.Create(ctx, m); err != nil {
		t.Fatalf("create Model %s: %v", name, err)
	}
	m.Status.Phase = PhaseReady
	if err := c.Status().Update(ctx, m); err != nil {
		t.Fatalf("update Model status %s: %v", name, err)
	}
	return m
}

func assertStrictPolicySpec(t *testing.T, np *networkingv1.NetworkPolicy, isvc *inferencev1alpha1.InferenceService) {
	t.Helper()
	if !metav1.IsControlledBy(np, isvc) {
		t.Errorf("NetworkPolicy missing ownerReference to InferenceService")
	}
	if got := np.Spec.PodSelector.MatchLabels["inference.llmkube.dev/service"]; got != isvc.Name {
		t.Errorf("podSelector service label = %q, want %q", got, isvc.Name)
	}
	if len(np.Spec.PolicyTypes) != 2 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress || np.Spec.PolicyTypes[1] != networkingv1.PolicyTypeEgress {
		t.Errorf("PolicyTypes = %v, want [Ingress Egress]", np.Spec.PolicyTypes)
	}
	if len(np.Spec.Ingress) != 1 || len(np.Spec.Ingress[0].Ports) != 1 || np.Spec.Ingress[0].Ports[0].Port.IntVal != 8000 {
		t.Fatalf("expected single ingress rule on vLLM port 8000, got %+v", np.Spec.Ingress)
	}
	assertStrictIngressPeers(t, np.Spec.Ingress[0].From)
	if len(np.Spec.Egress) != 2 {
		t.Fatalf("Strict egress rules = %d, want 2 (DNS + additionalEgress)", len(np.Spec.Egress))
	}
	if len(np.Spec.Egress[0].Ports) != 4 {
		t.Errorf("DNS egress ports = %d, want 4 (UDP/TCP 53 and 5353)", len(np.Spec.Egress[0].Ports))
	}
}

func assertStrictIngressPeers(t *testing.T, peers []networkingv1.NetworkPolicyPeer) {
	t.Helper()
	var foundRouterSameNS, foundController, foundGateway, foundProm, foundAdditional bool
	for _, peer := range peers {
		if peer.NamespaceSelector == nil && peer.PodSelector != nil && len(peer.PodSelector.MatchExpressions) == 1 &&
			peer.PodSelector.MatchExpressions[0].Key == "inference.llmkube.dev/model-router" {
			foundRouterSameNS = true
		}
		if peer.NamespaceSelector == nil {
			continue
		}
		nsName := peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
		switch nsName {
		case "llmkube-system":
			if peer.PodSelector != nil && peer.PodSelector.MatchLabels["control-plane"] == "controller-manager" {
				foundController = true
			}
		case "envoy-gateway-system":
			foundGateway = true
		case "monitoring":
			foundProm = true
		case "apps":
			foundAdditional = true
		}
	}
	if !foundRouterSameNS || !foundController || !foundGateway || !foundProm || !foundAdditional {
		t.Errorf("missing expected ingress peers: routerSameNS=%v ctrl=%v gw=%v prom=%v extra=%v",
			foundRouterSameNS, foundController, foundGateway, foundProm, foundAdditional)
	}
}

func assertCondition(t *testing.T, conds []metav1.Condition, wantStatus metav1.ConditionStatus, wantReason string) {
	t.Helper()
	cond := meta.FindStatusCondition(conds, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != wantStatus || cond.Reason != wantReason {
		t.Fatalf("NetworkIsolated condition = %+v, want %s/%s", cond, wantStatus, wantReason)
	}
}

func TestNetworkIsolationStrictIngressOnlyAndDisabledLifecycle(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	model := createReadyModelForNetIso(t, ctx, c, ns, "netiso-vllm-model", false)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-vllm", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			Runtime:  RuntimeVLLM,
			Replicas: ptr.To(int32(1)),
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationStrict,
				AdditionalIngress: []networkingv1.NetworkPolicyPeer{
					{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"kubernetes.io/metadata.name": "apps"},
						},
					},
				},
				AdditionalEgress: []networkingv1.NetworkPolicyEgressRule{
					{
						To: []networkingv1.NetworkPolicyPeer{
							{IPBlock: &networkingv1.IPBlock{CIDR: "10.20.0.0/16"}},
						},
					},
				},
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	r := &InferenceServiceReconciler{
		Client:   c,
		Scheme:   scheme.Scheme,
		Recorder: events.NewFakeRecorder(16),
		NetworkIsolation: NetworkIsolationConfig{
			DefaultMode:         inferencev1alpha1.NetworkIsolationDisabled,
			ControllerNamespace: "llmkube-system",
			AllowedIngress: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "envoy-gateway-system"}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "llm-gateway"}},
			}},
			MetricsScrapePeers: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "monitoring"}},
			}},
		},
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: isvc.Name, Namespace: ns}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile Strict: %v", err)
	}

	np := &networkingv1.NetworkPolicy{}
	npKey := types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: ns}
	if err := c.Get(ctx, npKey, np); err != nil {
		t.Fatalf("expected owned NetworkPolicy %s: %v", npKey, err)
	}
	assertStrictPolicySpec(t, np, isvc)

	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: ns}, dep); err != nil {
		t.Fatalf("get Deployment: %v", err)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken == nil || *dep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Errorf("Deployment AutomountServiceAccountToken = %v, want false", dep.Spec.Template.Spec.AutomountServiceAccountToken)
	}

	updated := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService: %v", err)
	}
	assertCondition(t, updated.Status.Conditions, metav1.ConditionTrue, inferencev1alpha1.ReasonNetworkIsolationEnforced)
	if got := testutil.ToFloat64(llmkubemetrics.InferenceServiceNetworkIsolated.WithLabelValues(isvc.Name, ns, metricModeStrict)); got != 1 {
		t.Errorf("strict metric = %v, want 1", got)
	}

	// Transition to IngressOnly: policyTypes narrows to [Ingress] and egress clears.
	updated.Spec.NetworkIsolation.Mode = inferencev1alpha1.NetworkIsolationIngressOnly
	if err := c.Update(ctx, updated); err != nil {
		t.Fatalf("update to IngressOnly: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile IngressOnly: %v", err)
	}
	if err := c.Get(ctx, npKey, np); err != nil {
		t.Fatalf("get NetworkPolicy after IngressOnly: %v", err)
	}
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress || len(np.Spec.Egress) != 0 {
		t.Errorf("IngressOnly spec = (types=%v, egress=%v), want [Ingress] and empty egress", np.Spec.PolicyTypes, np.Spec.Egress)
	}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService after IngressOnly: %v", err)
	}
	assertCondition(t, updated.Status.Conditions, metav1.ConditionFalse, inferencev1alpha1.ReasonNetworkIsolationIngressOnly)

	// Transition to Disabled: owned NetworkPolicy must be deleted.
	updated.Spec.NetworkIsolation.Mode = inferencev1alpha1.NetworkIsolationDisabled
	if err := c.Update(ctx, updated); err != nil {
		t.Fatalf("update to Disabled: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile Disabled: %v", err)
	}
	if err := c.Get(ctx, npKey, np); !apierrors.IsNotFound(err) {
		t.Errorf("expected owned NetworkPolicy to be deleted in Disabled mode, got err=%v", err)
	}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService after Disabled: %v", err)
	}
	assertCondition(t, updated.Status.Conditions, metav1.ConditionFalse, inferencev1alpha1.ReasonNetworkIsolationDisabled)
}

func TestNetworkIsolationMinModeFloorAndLockedOverrides(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	model := createReadyModelForNetIso(t, ctx, c, ns, "netiso-floor-model", false)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-floor", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			Replicas: ptr.To(int32(1)),
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationDisabled,
				AdditionalIngress: []networkingv1.NetworkPolicyPeer{
					{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}},
				},
				AdditionalEgress: []networkingv1.NetworkPolicyEgressRule{
					{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}}},
				},
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	rec := events.NewFakeRecorder(16)
	r := &InferenceServiceReconciler{
		Client:   c,
		Scheme:   scheme.Scheme,
		Recorder: rec,
		NetworkIsolation: NetworkIsolationConfig{
			DefaultMode:           inferencev1alpha1.NetworkIsolationDisabled,
			MinMode:               inferencev1alpha1.NetworkIsolationStrict,
			AllowServiceOverrides: ptr.To(false),
			ControllerNamespace:   "llmkube-system",
		},
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: isvc.Name, Namespace: ns}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: ns}, np); err != nil {
		t.Fatalf("expected floor-enforced NetworkPolicy: %v", err)
	}
	if len(np.Spec.PolicyTypes) != 2 {
		t.Errorf("PolicyTypes = %v, want [Ingress Egress] enforced by minMode=Strict", np.Spec.PolicyTypes)
	}
	// Tenant's 0.0.0.0/0 additionalIngress and additionalEgress must NOT appear.
	for _, peer := range np.Spec.Ingress[0].From {
		if peer.IPBlock != nil {
			t.Errorf("tenant additionalIngress ipBlock %q leaked when allowServiceOverrides=false", peer.IPBlock.CIDR)
		}
	}
	if len(np.Spec.Egress) != 1 {
		t.Errorf("expected only DNS egress rule when allowServiceOverrides=false, got %d rules", len(np.Spec.Egress))
	}

	updated := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService: %v", err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "operator floor Strict") {
		t.Errorf("expected floor override note in condition, got %+v", cond)
	}

	// Verify warning events were emitted.
	var sawFloorEvent bool
	close(rec.Events)
	for ev := range rec.Events {
		if strings.Contains(ev, EventNetworkIsolationFloorEnforced) {
			sawFloorEvent = true
		}
	}
	if !sawFloorEvent {
		t.Errorf("expected %s warning event", EventNetworkIsolationFloorEnforced)
	}
}

func TestNetworkIsolationPolicyNameTakenRefusesOverwriteAndDelete(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	model := createReadyModelForNetIso(t, ctx, c, ns, "netiso-taken-model", false)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-taken", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			Replicas: ptr.To(int32(1)),
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationStrict,
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	// Pre-create an unmanaged NetworkPolicy with the same name.
	unmanaged := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      networkIsolationPolicyName(isvc.Name),
			Namespace: ns,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"owner": "manual"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}
	if err := c.Create(ctx, unmanaged); err != nil {
		t.Fatalf("create unmanaged NetworkPolicy: %v", err)
	}

	r := &InferenceServiceReconciler{
		Client:   c,
		Scheme:   scheme.Scheme,
		Recorder: events.NewFakeRecorder(16),
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: isvc.Name, Namespace: ns}}
	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("reconcile name-taken: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("expected positive RequeueAfter on PolicyNameTaken, got %v", res.RequeueAfter)
	}

	// Unmanaged policy must remain untouched.
	gotNP := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: unmanaged.Name, Namespace: ns}, gotNP); err != nil {
		t.Fatalf("get unmanaged NetworkPolicy: %v", err)
	}
	if gotNP.Spec.PodSelector.MatchLabels["owner"] != "manual" {
		t.Errorf("unmanaged NetworkPolicy was overwritten: %+v", gotNP.Spec)
	}

	updated := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService: %v", err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationNameTaken {
		t.Fatalf("condition = %+v, want False/PolicyNameTaken", cond)
	}

	// Switching to Disabled must NOT delete the unmanaged NetworkPolicy.
	updated.Spec.NetworkIsolation.Mode = inferencev1alpha1.NetworkIsolationDisabled
	if err := c.Update(ctx, updated); err != nil {
		t.Fatalf("update to Disabled: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile Disabled: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: unmanaged.Name, Namespace: ns}, gotNP); err != nil {
		t.Errorf("unmanaged NetworkPolicy was deleted on Disabled: %v", err)
	}
}

func TestNetworkIsolationMultiNodeHostNetworkUnsupported(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-mn", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "mn-model",
			Runtime:  RuntimeVLLM,
			MultiNode: &inferencev1alpha1.MultiNodeSpec{
				Members: []inferencev1alpha1.MultiNodeMember{
					{Node: "node-0", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "10.0.0.1"}},
					{Node: "node-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "10.0.0.2"}},
				},
			},
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationStrict,
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create multiNode InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	r := &InferenceServiceReconciler{
		Client:   c,
		Scheme:   scheme.Scheme,
		Recorder: events.NewFakeRecorder(16),
	}
	if _, err := r.reconcileNetworkIsolation(ctx, isvc, false); err != nil {
		t.Fatalf("reconcileNetworkIsolation multiNode: %v", err)
	}
	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: ns}, np); !apierrors.IsNotFound(err) {
		t.Errorf("multiNode must not create NetworkPolicy, got err=%v", err)
	}
	cond := meta.FindStatusCondition(isvc.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationHostNetwork {
		t.Fatalf("condition = %+v, want False/HostNetworkUnsupported", cond)
	}
}

func TestNetworkIsolationMetalRelayAndLegacy(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	model := createReadyModelForNetIso(t, ctx, c, ns, "netiso-metal-model", true)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-metal", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationStrict,
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create Metal InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	r := &InferenceServiceReconciler{
		Client:   c,
		Scheme:   scheme.Scheme,
		Recorder: events.NewFakeRecorder(16),
		NetworkIsolation: NetworkIsolationConfig{
			ControllerNamespace: "llmkube-system",
			MetricsScrapePeers: []networkingv1.NetworkPolicyPeer{
				{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": "monitoring"},
					},
				},
			},
		},
	}

	// Before any metal-agent registers the service, there is no relay and no
	// agent: it reports MetalAgentNotRegistered, not legacy mode.
	if _, err := r.reconcileNetworkIsolation(ctx, isvc, true); err != nil {
		t.Fatalf("reconcileNetworkIsolation unregistered metal: %v", err)
	}
	cond := meta.FindStatusCondition(isvc.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != metav1.ConditionFalse ||
		cond.Reason != inferencev1alpha1.ReasonNetworkIsolationMetalAgentNotRegistered {
		t.Fatalf("unregistered metal condition = %+v, want False/MetalAgentNotRegistered", cond)
	}

	// Create a valid relay-mode "<isvc>-agent" EndpointSlice with SPKI pin.
	pin := base64.StdEncoding.EncodeToString(make([]byte, 32))
	sliceName := agentServiceName(isvc.Name)
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sliceName,
			Namespace: ns,
			Labels: map[string]string{
				"kubernetes.io/service-name":     sliceName,
				inferencev1alpha1.LabelManagedBy: inferencev1alpha1.ManagedByMetalAgent,
			},
			Annotations: map[string]string{
				inferencev1alpha1.AnnotationAgentHeartbeat:   time.Now().UTC().Format(time.RFC3339),
				inferencev1alpha1.AnnotationAgentIngressSPKI: pin,
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"192.0.2.42"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
		Ports: []discoveryv1.EndpointPort{{
			Name:     ptr.To("https"),
			Port:     ptr.To(int32(8443)),
			Protocol: ptr.To(corev1.ProtocolTCP),
		}},
	}
	if err := c.Create(ctx, slice); err != nil {
		t.Fatalf("create agent EndpointSlice: %v", err)
	}

	if _, err := r.reconcileNetworkIsolation(ctx, isvc, true); err != nil {
		t.Fatalf("reconcileNetworkIsolation relay metal: %v", err)
	}

	np := &networkingv1.NetworkPolicy{}
	npKey := types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: ns}
	if err := c.Get(ctx, npKey, np); err != nil {
		t.Fatalf("expected Metal relay NetworkPolicy: %v", err)
	}
	if got := np.Spec.PodSelector.MatchLabels[relayPodLabel]; got != isvc.Name {
		t.Errorf("relay podSelector label = %q, want %q", got, isvc.Name)
	}

	// Verify Prometheus metrics peer is restricted to port 9090 (not 8080).
	if len(np.Spec.Ingress) != 2 {
		t.Fatalf("relay ingress rules = %d, want 2 (8080 serving + 9090 metrics)", len(np.Spec.Ingress))
	}
	if np.Spec.Ingress[0].Ports[0].Port.IntVal != relayListenPort {
		t.Errorf("rule 0 port = %v, want %d", np.Spec.Ingress[0].Ports[0].Port, relayListenPort)
	}
	for _, peer := range np.Spec.Ingress[0].From {
		if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "monitoring" {
			t.Errorf("metrics peer should not be allowed on Metal relay serving port 8080")
		}
	}
	if np.Spec.Ingress[1].Ports[0].Port.IntVal != relayMetricsPort {
		t.Errorf("rule 1 port = %v, want %d", np.Spec.Ingress[1].Ports[0].Port, relayMetricsPort)
	}

	// Verify egress pins exact agent IP 192.0.2.42/32 on port 8443 alongside DNS.
	if len(np.Spec.Egress) != 2 {
		t.Fatalf("relay egress rules = %d, want 2 (DNS + agent IP)", len(np.Spec.Egress))
	}
	agentEgress := np.Spec.Egress[1]
	if len(agentEgress.To) != 1 || agentEgress.To[0].IPBlock == nil || agentEgress.To[0].IPBlock.CIDR != "192.0.2.42/32" {
		t.Errorf("relay agent egress To = %+v, want 192.0.2.42/32", agentEgress.To)
	}
	if len(agentEgress.Ports) != 1 || agentEgress.Ports[0].Port.IntVal != 8443 {
		t.Errorf("relay agent egress Ports = %+v, want TCP 8443", agentEgress.Ports)
	}

	// Rotate agent IP and confirm NetworkPolicy dynamically updates.
	slice.Endpoints[0].Addresses = []string{"192.0.2.99"}
	if err := c.Update(ctx, slice); err != nil {
		t.Fatalf("update agent EndpointSlice IP: %v", err)
	}
	if _, err := r.reconcileNetworkIsolation(ctx, isvc, true); err != nil {
		t.Fatalf("reconcileNetworkIsolation after IP rotation: %v", err)
	}
	if err := c.Get(ctx, npKey, np); err != nil {
		t.Fatalf("get updated Metal relay NetworkPolicy: %v", err)
	}
	if got := np.Spec.Egress[1].To[0].IPBlock.CIDR; got != "192.0.2.99/32" {
		t.Errorf("rotated relay agent egress CIDR = %q, want 192.0.2.99/32", got)
	}

	// Unused intstr import check: verify port helper matches intstr.FromInt32.
	if got := tcpPort(8080).Port.IntVal; got != intstr.FromInt32(8080).IntVal {
		t.Errorf("tcpPort(8080) = %d, want 8080", got)
	}
}

func TestNetworkIsolationStrictAutoPrefetchGate(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	remoteModel := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-remote-model", Namespace: ns},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "https://huggingface.co/example/repo/resolve/main/model.gguf",
			Format: "gguf",
		},
	}
	if err := c.Create(ctx, remoteModel); err != nil {
		t.Fatalf("create remote Model: %v", err)
	}
	remoteModel.Status.Phase = PhaseReady
	remoteModel.Status.CacheKey = "netiso-remote-key"
	remoteModel.Status.Path = "/models/netiso-remote-key/model.gguf"
	if err := c.Status().Update(ctx, remoteModel); err != nil {
		t.Fatalf("update remote Model status: %v", err)
	}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-remote", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: remoteModel.Name,
			Replicas: ptr.To(int32(1)),
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationStrict,
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	rec := events.NewFakeRecorder(16)
	r := &InferenceServiceReconciler{
		Client:               c,
		Scheme:               scheme.Scheme,
		Recorder:             rec,
		ModelCachePath:       "/models",
		ModelCacheSize:       "10Gi",
		ModelCacheAccessMode: "ReadWriteOnce",
		InitContainerImage:   "docker.io/curlimages/curl:8.18.0",
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: isvc.Name, Namespace: ns}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile Strict unprefetched remote: %v", err)
	}

	// Holds Deployment creation and requests the prefetch instead of launching
	// a pod that hangs on default-deny egress.
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: ns}, dep); !apierrors.IsNotFound(err) {
		t.Errorf("expected Deployment not to be created while Strict auto-prefetch is pending, got err=%v", err)
	}
	updated := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService: %v", err)
	}
	if updated.Status.Phase != "Pending" {
		t.Errorf("Phase = %q, want Pending while auto-prefetch is pending", updated.Status.Phase)
	}
	if updated.Status.SchedulingStatus != ReasonWaitingForPrefetch {
		t.Errorf("SchedulingStatus = %q, want %q", updated.Status.SchedulingStatus, ReasonWaitingForPrefetch)
	}
	assertCondition(t, updated.Status.Conditions, metav1.ConditionTrue, inferencev1alpha1.ReasonNetworkIsolationEnforced)
	if cond := meta.FindStatusCondition(updated.Status.Conditions, ConditionModelPrefetched); cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonWaitingForPrefetch {
		t.Errorf("ModelPrefetched condition = %+v, want False/%s", cond, ReasonWaitingForPrefetch)
	}
	if v, ok := networkIsolatedSeries(t, isvc.Name, ns, metricModeStrict); !ok || v != 1 {
		t.Errorf("strict metric = %v (present=%v), want 1", v, ok)
	}
	if _, ok := networkIsolatedSeries(t, isvc.Name, ns, metricModePrefetchRequired); ok {
		t.Errorf("prefetch_required metric series exists for an auto-prefetching service")
	}

	// Switching to IngressOnly unblocks Deployment creation and reconciles IngressOnly policy.
	updated.Spec.NetworkIsolation.Mode = inferencev1alpha1.NetworkIsolationIngressOnly
	if err := c.Update(ctx, updated); err != nil {
		t.Fatalf("update to IngressOnly: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile IngressOnly: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: ns}, dep); err != nil {
		t.Fatalf("expected Deployment after switching to IngressOnly: %v", err)
	}

	// Explicit additionalEgress under Strict also satisfies the gate (for internal mirrors).
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService: %v", err)
	}
	updated.Spec.NetworkIsolation.Mode = inferencev1alpha1.NetworkIsolationStrict
	updated.Spec.NetworkIsolation.AdditionalEgress = []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "10.0.0.0/8"}}}},
	}
	if err := c.Update(ctx, updated); err != nil {
		t.Fatalf("update to Strict + additionalEgress: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile Strict + additionalEgress: %v", err)
	}
	if err := c.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get InferenceService after Strict + additionalEgress: %v", err)
	}
	assertCondition(t, updated.Status.Conditions, metav1.ConditionTrue, inferencev1alpha1.ReasonNetworkIsolationEnforced)

	// Prefetch enabled on the InferenceService satisfies the gate without additionalEgress.
	prefetchedIsvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelCache:       &inferencev1alpha1.ModelCacheSpec{Prefetch: true},
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{Mode: inferencev1alpha1.NetworkIsolationStrict},
		},
	}
	if msg := r.strictPrefetchRequiredMessage(
		prefetchedIsvc,
		remoteModel,
		resolveEffectiveModelCache(prefetchedIsvc, remoteModel),
		false,
	); msg != "" {
		t.Errorf("expected prefetched remote service to pass Strict gate, got %q", msg)
	}
}

// TestNetworkIsolationMetalRelayKeepsPinOnStaleHeartbeat verifies end-to-end
// through reconcileNetworkIsolation that a briefly stale agent heartbeat does
// not strip the relay's only egress route while decideMetalMode rule 3 keeps
// relay mode active.
func TestNetworkIsolationMetalRelayKeepsPinOnStaleHeartbeat(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	model := createReadyModelForNetIso(t, ctx, c, ns, "netiso-stale-model", true)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-stale", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{
				Mode: inferencev1alpha1.NetworkIsolationStrict,
			},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create Metal InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })

	pin := base64.StdEncoding.EncodeToString(make([]byte, 32))
	// Seed a controller-owned relay Deployment so decideMetalMode hits rule 3
	// (keep relay mode when the agent heartbeat is stale).
	relayLabels := relayPodSelector(isvc.Name)
	relayDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      relayDeploymentName(isvc.Name),
			Namespace: ns,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: relayLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: relayLabels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  relayContainerName,
						Image: "registry.k8s.io/pause:3.10",
						Env:   []corev1.EnvVar{{Name: relayPinEnv, Value: pin}},
					}},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(isvc, relayDep, scheme.Scheme); err != nil {
		t.Fatalf("set owner reference on relay Deployment: %v", err)
	}
	if err := c.Create(ctx, relayDep); err != nil {
		t.Fatalf("create relay Deployment: %v", err)
	}

	sliceName := agentServiceName(isvc.Name)
	stale := time.Now().Add(-2 * inferencev1alpha1.DefaultAgentHeartbeatTimeout).UTC().Format(time.RFC3339)
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sliceName,
			Namespace: ns,
			Labels: map[string]string{
				"kubernetes.io/service-name":     sliceName,
				inferencev1alpha1.LabelManagedBy: inferencev1alpha1.ManagedByMetalAgent,
			},
			Annotations: map[string]string{
				inferencev1alpha1.AnnotationAgentHeartbeat:   stale,
				inferencev1alpha1.AnnotationAgentIngressSPKI: pin,
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"192.0.2.77"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
		Ports: []discoveryv1.EndpointPort{{
			Name:     ptr.To("https"),
			Port:     ptr.To(int32(8443)),
			Protocol: ptr.To(corev1.ProtocolTCP),
		}},
	}
	if err := c.Create(ctx, slice); err != nil {
		t.Fatalf("create agent EndpointSlice: %v", err)
	}

	r := &InferenceServiceReconciler{
		Client:   c,
		Scheme:   scheme.Scheme,
		Recorder: events.NewFakeRecorder(16),
	}
	if _, err := r.reconcileNetworkIsolation(ctx, isvc, true); err != nil {
		t.Fatalf("reconcileNetworkIsolation with stale heartbeat: %v", err)
	}

	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: ns}, np); err != nil {
		t.Fatalf("get relay NetworkPolicy: %v", err)
	}
	if len(np.Spec.Egress) != 2 {
		t.Fatalf("relay egress rules = %d, want 2 (DNS + stale-heartbeat agent IP pin)", len(np.Spec.Egress))
	}
	agentEgress := np.Spec.Egress[1]
	if len(agentEgress.To) != 1 || agentEgress.To[0].IPBlock == nil || agentEgress.To[0].IPBlock.CIDR != "192.0.2.77/32" {
		t.Fatalf("persisted relay agent egress To = %+v, want 192.0.2.77/32", agentEgress.To)
	}
	if len(agentEgress.Ports) != 1 || agentEgress.Ports[0].Port.IntVal != 8443 {
		t.Fatalf("persisted relay agent egress Ports = %+v, want TCP 8443", agentEgress.Ports)
	}
	assertCondition(t, isvc.Status.Conditions, metav1.ConditionTrue, inferencev1alpha1.ReasonNetworkIsolationEnforced)
}

// TestNetworkIsolationMetalLegacySliceReportsLegacy: a Metal service a
// legacy metal-agent serves directly, through a fresh "<isvc>" slice, still
// reports MetalLegacyUnsupported.
func TestNetworkIsolationMetalLegacySliceReportsLegacy(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	model := createReadyModelForNetIso(t, ctx, c, ns, "netiso-metal-legacy-model", true)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "netiso-metal-legacy", Namespace: ns},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: model.Name},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create Metal InferenceService: %v", err)
	}
	t.Cleanup(func() { llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns) })
	legacySlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sanitizeDNSName(isvc.Name),
			Namespace: ns,
			Labels: map[string]string{
				"kubernetes.io/service-name":     sanitizeDNSName(isvc.Name),
				inferencev1alpha1.LabelManagedBy: inferencev1alpha1.ManagedByMetalAgent,
			},
			Annotations: map[string]string{
				inferencev1alpha1.AnnotationAgentHeartbeat: time.Now().UTC().Format(time.RFC3339),
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"192.0.2.43"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
	}
	if err := c.Create(ctx, legacySlice); err != nil {
		t.Fatalf("create legacy EndpointSlice: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), legacySlice) })

	r := &InferenceServiceReconciler{Client: c, Scheme: scheme.Scheme, Recorder: events.NewFakeRecorder(16),
		NetworkIsolation: NetworkIsolationConfig{ControllerNamespace: "llmkube-system"}}
	if _, err := r.reconcileNetworkIsolation(ctx, isvc, true); err != nil {
		t.Fatalf("reconcileNetworkIsolation legacy metal: %v", err)
	}
	cond := meta.FindStatusCondition(isvc.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationMetalLegacy {
		t.Fatalf("legacy metal condition = %+v, want False/MetalLegacyUnsupported", cond)
	}
}
