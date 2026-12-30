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
	"fmt"
	"net/netip"
	"os"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
)

const (
	networkIsolationPolicySuffix = "-isolation"
	networkIsolationRetryAfter   = 30 * time.Second

	EventNetworkIsolationFloorEnforced    = "NetworkIsolationFloorEnforced"
	EventNetworkIsolationNameTaken        = "NetworkIsolationPolicyNameTaken"
	EventNetworkIsolationPrefetchRequired = "NetworkIsolationPrefetchRequired"

	metricModeStrict           = "strict"
	metricModeIngressOnly      = "ingress_only"
	metricModeDisabled         = "disabled"
	metricModeUnsupported      = "unsupported"
	metricModeConflict         = "conflict"
	metricModePrefetchRequired = "prefetch_required"
)

// NetworkIsolationConfig holds operator-wide defaults and guardrails for
// controller-managed InferenceService NetworkPolicies (#2694). Populated once
// at startup and treated as immutable during reconcile.
type NetworkIsolationConfig struct {
	// DefaultMode is applied when an InferenceService leaves
	// spec.networkIsolation.mode unset. Empty means Disabled.
	DefaultMode inferencev1alpha1.NetworkIsolationMode `json:"defaultMode,omitempty"`

	// MinMode is the minimum isolation posture enforced across all services
	// (Disabled < IngressOnly < Strict). A service requesting a weaker mode is
	// clamped up to MinMode.
	MinMode inferencev1alpha1.NetworkIsolationMode `json:"minMode,omitempty"`

	// AllowServiceOverrides controls whether InferenceService.spec.networkIsolation
	// may append additionalIngress or additionalEgress peers. Nil defaults to true.
	AllowServiceOverrides *bool `json:"allowServiceOverrides,omitempty"`

	// ControllerNamespace names the namespace running controller-manager so the
	// generated NetworkPolicy permits controller idle/drain (/slots, /metrics)
	// and LoRAAdapter (/load_lora_adapter) requests.
	ControllerNamespace string `json:"controllerNamespace,omitempty"`

	// AllowedIngress lists external gateway/data-plane peers (Envoy AI Gateway,
	// AgentGateway, EndpointPicker, APISIX, cross-namespace ModelRouter proxies)
	// permitted to reach InferenceService serving ports.
	AllowedIngress []networkingv1.NetworkPolicyPeer `json:"allowedIngress,omitempty"`

	// MetricsScrapePeers lists Prometheus/metrics scraper peers permitted to
	// reach InferenceService serving ports (and Metal relay port 9090).
	MetricsScrapePeers []networkingv1.NetworkPolicyPeer `json:"metricsScrapePeers,omitempty"`

	// DNS configures the cluster DNS peer allowed on UDP/TCP 53 and 5353 in
	// Strict mode. When nil, defaults to kube-system / k8s-app=kube-dns.
	DNS *networkingv1.NetworkPolicyPeer `json:"dns,omitempty"`
}

// LoadNetworkIsolationConfig parses a JSON NetworkIsolationConfig file from disk.
func LoadNetworkIsolationConfig(path string) (NetworkIsolationConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return NetworkIsolationConfig{}, fmt.Errorf("read network isolation config %q: %w", path, err)
	}
	var cfg NetworkIsolationConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return NetworkIsolationConfig{}, fmt.Errorf("parse network isolation config %q: %w", path, err)
	}
	if err := ValidateNetworkIsolationConfig(cfg); err != nil {
		return NetworkIsolationConfig{}, err
	}
	return cfg, nil
}

// ValidateNetworkIsolationConfig rejects unknown mode names at operator startup.
func ValidateNetworkIsolationConfig(cfg NetworkIsolationConfig) error {
	if err := validateNetworkIsolationMode(cfg.DefaultMode, "defaultMode"); err != nil {
		return err
	}
	if err := validateNetworkIsolationMode(cfg.MinMode, "minMode"); err != nil {
		return err
	}
	return nil
}

func validateNetworkIsolationMode(mode inferencev1alpha1.NetworkIsolationMode, field string) error {
	switch mode {
	case "",
		inferencev1alpha1.NetworkIsolationDisabled,
		inferencev1alpha1.NetworkIsolationIngressOnly,
		inferencev1alpha1.NetworkIsolationStrict:
		return nil
	default:
		return fmt.Errorf("invalid network isolation %s %q: must be Disabled, IngressOnly, or Strict", field, mode)
	}
}

func (c NetworkIsolationConfig) overridesAllowed() bool {
	return c.AllowServiceOverrides == nil || *c.AllowServiceOverrides
}

func (c NetworkIsolationConfig) dnsPeer() networkingv1.NetworkPolicyPeer {
	if c.DNS != nil {
		return *c.DNS.DeepCopy()
	}
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"kubernetes.io/metadata.name": "kube-system",
			},
		},
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"k8s-app": "kube-dns",
			},
		},
	}
}

func networkIsolationModeRank(mode inferencev1alpha1.NetworkIsolationMode) int {
	switch mode {
	case inferencev1alpha1.NetworkIsolationIngressOnly:
		return 1
	case inferencev1alpha1.NetworkIsolationStrict:
		return 2
	default:
		return 0
	}
}

func normalizeNetworkIsolationMode(mode inferencev1alpha1.NetworkIsolationMode) inferencev1alpha1.NetworkIsolationMode {
	if mode == "" {
		return inferencev1alpha1.NetworkIsolationDisabled
	}
	return mode
}

type networkIsolationDecision struct {
	mode             inferencev1alpha1.NetworkIsolationMode
	requestedMode    inferencev1alpha1.NetworkIsolationMode
	floorApplied     bool
	overridesIgnored bool
	allowOverrides   bool
}

func resolveNetworkIsolationDecision(isvc *inferencev1alpha1.InferenceService, cfg NetworkIsolationConfig) networkIsolationDecision {
	defaultMode := normalizeNetworkIsolationMode(cfg.DefaultMode)
	minMode := normalizeNetworkIsolationMode(cfg.MinMode)

	requested := defaultMode
	if isvc.Spec.NetworkIsolation != nil && isvc.Spec.NetworkIsolation.Mode != "" {
		requested = isvc.Spec.NetworkIsolation.Mode
	}

	effective := requested
	floorApplied := false
	if networkIsolationModeRank(effective) < networkIsolationModeRank(minMode) {
		effective = minMode
		floorApplied = true
	}

	allowOverrides := cfg.overridesAllowed()
	overridesIgnored := false
	if !allowOverrides && isvc.Spec.NetworkIsolation != nil &&
		(len(isvc.Spec.NetworkIsolation.AdditionalIngress) > 0 || len(isvc.Spec.NetworkIsolation.AdditionalEgress) > 0) {
		overridesIgnored = true
	}

	return networkIsolationDecision{
		mode:             effective,
		requestedMode:    requested,
		floorApplied:     floorApplied,
		overridesIgnored: overridesIgnored,
		allowOverrides:   allowOverrides,
	}
}

func networkIsolationPolicyName(isvcName string) string {
	return sanitizeDNSName(isvcName) + networkIsolationPolicySuffix
}

func resolvedServingPort(isvc *inferencev1alpha1.InferenceService) int32 {
	port := resolveBackend(isvc).DefaultPort()
	if isvc.Spec.ContainerPort != nil {
		port = *isvc.Spec.ContainerPort
	} else if isvc.Spec.Endpoint != nil && isvc.Spec.Endpoint.Port > 0 {
		port = isvc.Spec.Endpoint.Port
	}
	return port
}

func controllerManagerPeer(controllerNS string) *networkingv1.NetworkPolicyPeer {
	if controllerNS == "" {
		return nil
	}
	return &networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"kubernetes.io/metadata.name": controllerNS,
			},
		},
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"control-plane": "controller-manager",
			},
		},
	}
}

// sameNamespaceRouterProxyPeer matches ModelRouter router-proxy pods in the
// InferenceService's own namespace only (no namespaceSelector), so a tenant in
// another namespace cannot spoof the model-router label to bypass isolation.
func sameNamespaceRouterProxyPeer() networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      "inference.llmkube.dev/model-router",
					Operator: metav1.LabelSelectorOpExists,
				},
			},
		},
	}
}

func tcpPort(port int32) networkingv1.NetworkPolicyPort {
	proto := corev1.ProtocolTCP
	p := intstr.FromInt32(port)
	return networkingv1.NetworkPolicyPort{
		Protocol: &proto,
		Port:     &p,
	}
}

func dnsEgressRule(dnsPeer networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicyEgressRule {
	udp := corev1.ProtocolUDP
	tcp := corev1.ProtocolTCP
	p53 := intstr.FromInt32(53)
	p5353 := intstr.FromInt32(5353)
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{dnsPeer},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &udp, Port: &p53},
			{Protocol: &tcp, Port: &p53},
			{Protocol: &udp, Port: &p5353},
			{Protocol: &tcp, Port: &p5353},
		},
	}
}

func clonePeers(in []networkingv1.NetworkPolicyPeer) []networkingv1.NetworkPolicyPeer {
	if len(in) == 0 {
		return nil
	}
	out := make([]networkingv1.NetworkPolicyPeer, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}

func cloneEgressRules(in []networkingv1.NetworkPolicyEgressRule) []networkingv1.NetworkPolicyEgressRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]networkingv1.NetworkPolicyEgressRule, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}

func buildInferenceNetworkPolicy(
	isvc *inferencev1alpha1.InferenceService,
	cfg NetworkIsolationConfig,
	decision networkIsolationDecision,
) *networkingv1.NetworkPolicy {
	servingPort := resolvedServingPort(isvc)

	peers := make([]networkingv1.NetworkPolicyPeer, 0, 2+len(cfg.AllowedIngress)+len(cfg.MetricsScrapePeers))
	if ctrlPeer := controllerManagerPeer(cfg.ControllerNamespace); ctrlPeer != nil {
		peers = append(peers, *ctrlPeer)
	}
	peers = append(peers, sameNamespaceRouterProxyPeer())
	peers = append(peers, clonePeers(cfg.AllowedIngress)...)
	peers = append(peers, clonePeers(cfg.MetricsScrapePeers)...)
	if decision.allowOverrides && isvc.Spec.NetworkIsolation != nil {
		peers = append(peers, clonePeers(isvc.Spec.NetworkIsolation.AdditionalIngress)...)
	}

	policyTypes := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	var egressRules []networkingv1.NetworkPolicyEgressRule
	if decision.mode == inferencev1alpha1.NetworkIsolationStrict {
		policyTypes = append(policyTypes, networkingv1.PolicyTypeEgress)
		egressRules = append(egressRules, dnsEgressRule(cfg.dnsPeer()))
		if decision.allowOverrides && isvc.Spec.NetworkIsolation != nil {
			egressRules = append(egressRules, cloneEgressRules(isvc.Spec.NetworkIsolation.AdditionalEgress)...)
		}
	}

	labels := deploymentSelectorLabels(isvc)
	labels["app.kubernetes.io/managed-by"] = "llmkube-controller"

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      networkIsolationPolicyName(isvc.Name),
			Namespace: isvc.Namespace,
			Labels:    labels,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: deploymentSelectorLabels(isvc),
			},
			PolicyTypes: policyTypes,
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From:  peers,
					Ports: []networkingv1.NetworkPolicyPort{tcpPort(servingPort)},
				},
			},
			Egress: egressRules,
		},
	}
}

// metalAgentEgressRule derives tight /32 or /128 ipBlock egress rules from the
// live <isvc>-agent EndpointSlice so the Metal relay pod can reach only its
// paired Mac ingress IP and port.
func metalAgentEgressRule(slice *discoveryv1.EndpointSlice) *networkingv1.NetworkPolicyEgressRule {
	if slice == nil {
		return nil
	}
	seenCIDRs := make(map[string]struct{})
	var cidrs []string
	for _, ep := range slice.Endpoints {
		for _, raw := range ep.Addresses {
			addr, err := netip.ParseAddr(raw)
			if err != nil {
				continue
			}
			addr = addr.Unmap()
			bits := 32
			if addr.Is6() {
				bits = 128
			}
			cidr := fmt.Sprintf("%s/%d", addr.String(), bits)
			if _, ok := seenCIDRs[cidr]; ok {
				continue
			}
			seenCIDRs[cidr] = struct{}{}
			cidrs = append(cidrs, cidr)
		}
	}
	if len(cidrs) == 0 {
		return nil
	}
	sort.Strings(cidrs)

	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(cidrs))
	for _, cidr := range cidrs {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{CIDR: cidr},
		})
	}

	seenPorts := make(map[int32]struct{})
	var portNums []int32
	for _, p := range slice.Ports {
		if p.Port == nil || *p.Port <= 0 {
			continue
		}
		if _, ok := seenPorts[*p.Port]; ok {
			continue
		}
		seenPorts[*p.Port] = struct{}{}
		portNums = append(portNums, *p.Port)
	}
	sort.Slice(portNums, func(i, j int) bool { return portNums[i] < portNums[j] })

	ports := make([]networkingv1.NetworkPolicyPort, 0, len(portNums))
	for _, pn := range portNums {
		ports = append(ports, tcpPort(pn))
	}

	return &networkingv1.NetworkPolicyEgressRule{
		To:    peers,
		Ports: ports,
	}
}

func buildMetalRelayNetworkPolicy(
	isvc *inferencev1alpha1.InferenceService,
	cfg NetworkIsolationConfig,
	decision networkIsolationDecision,
	agentSlice *discoveryv1.EndpointSlice,
) *networkingv1.NetworkPolicy {
	servingPeers := make([]networkingv1.NetworkPolicyPeer, 0, 2+len(cfg.AllowedIngress))
	if ctrlPeer := controllerManagerPeer(cfg.ControllerNamespace); ctrlPeer != nil {
		servingPeers = append(servingPeers, *ctrlPeer)
	}
	servingPeers = append(servingPeers, sameNamespaceRouterProxyPeer())
	servingPeers = append(servingPeers, clonePeers(cfg.AllowedIngress)...)
	if decision.allowOverrides && isvc.Spec.NetworkIsolation != nil {
		servingPeers = append(servingPeers, clonePeers(isvc.Spec.NetworkIsolation.AdditionalIngress)...)
	}

	ingressRules := []networkingv1.NetworkPolicyIngressRule{
		{
			From:  servingPeers,
			Ports: []networkingv1.NetworkPolicyPort{tcpPort(relayListenPort)},
		},
	}

	// Relay exposes metrics on a dedicated listener (9090), so Prometheus
	// scrapers do not need access to the inference listener (8080).
	metricsPeers := make([]networkingv1.NetworkPolicyPeer, 0, 1+len(cfg.MetricsScrapePeers))
	if ctrlPeer := controllerManagerPeer(cfg.ControllerNamespace); ctrlPeer != nil {
		metricsPeers = append(metricsPeers, *ctrlPeer)
	}
	metricsPeers = append(metricsPeers, clonePeers(cfg.MetricsScrapePeers)...)
	if len(metricsPeers) > 0 {
		ingressRules = append(ingressRules, networkingv1.NetworkPolicyIngressRule{
			From:  metricsPeers,
			Ports: []networkingv1.NetworkPolicyPort{tcpPort(relayMetricsPort)},
		})
	}

	policyTypes := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	var egressRules []networkingv1.NetworkPolicyEgressRule
	if decision.mode == inferencev1alpha1.NetworkIsolationStrict {
		policyTypes = append(policyTypes, networkingv1.PolicyTypeEgress)
		egressRules = append(egressRules, dnsEgressRule(cfg.dnsPeer()))
		if agentRule := metalAgentEgressRule(agentSlice); agentRule != nil {
			egressRules = append(egressRules, *agentRule)
		}
		if decision.allowOverrides && isvc.Spec.NetworkIsolation != nil {
			egressRules = append(egressRules, cloneEgressRules(isvc.Spec.NetworkIsolation.AdditionalEgress)...)
		}
	}

	labels := relayPodSelector(isvc.Name)
	labels["app.kubernetes.io/managed-by"] = "llmkube-controller"

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      networkIsolationPolicyName(isvc.Name),
			Namespace: isvc.Namespace,
			Labels:    labels,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: relayPodSelector(isvc.Name),
			},
			PolicyTypes: policyTypes,
			Ingress:     ingressRules,
			Egress:      egressRules,
		},
	}
}

// strictPrefetchRequiredMessage returns a non-empty actionable reason when a
// Strict InferenceService needs a prefetch its spec cannot honour. Inputs the
// operator can prefetch ahead of time return "": the service is held until the
// Model stages its claim. Pre-staged sources (pvc://, oci://, local), Metal,
// multiNode, explicitly prefetched services, and services with explicit
// additionalEgress (when allowed) also pass.
func (r *InferenceServiceReconciler) strictPrefetchRequiredMessage(
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	cache effectiveModelCache,
	isMetal bool,
) string {
	if isMetal || isvc.Spec.MultiNode != nil || model == nil {
		return ""
	}
	if !strictIsolationPrefetchNeeded(isvc, model, r.NetworkIsolation) {
		return ""
	}
	if cache.prefetchRequested() {
		return ""
	}
	if cache.isEphemeral() {
		return fmt.Sprintf("Strict network isolation blocks pod egress, but Model %q downloads over the network at serve time and modelCache.persistence Ephemeral cannot be prefetched; use persistence Cached, a pre-staged pvc:// or oci:// source, configure additionalEgress for an internal mirror, or switch to IngressOnly", model.Name)
	}
	kind, why := classifyPrefetchRequest(isvc, model, r.ModelCachePath)
	switch kind {
	case prefetchApplies, prefetchPending:
		return ""
	}
	if isHFRepoSource(model.Spec.Source) && !hasMultiFileStaging(model) {
		return fmt.Sprintf("Strict network isolation blocks pod egress, and Model %q (%q) is a bare Hugging Face repository ID that the operator stages only when spec.files lists the files to prefetch; set spec.files, use a pre-staged pvc:// or oci:// source, configure additionalEgress for an internal mirror, or switch to IngressOnly", model.Name, model.Spec.Source)
	}
	return fmt.Sprintf("Strict network isolation blocks pod egress, and Model %q (%q) cannot be prefetched: %s; use a pre-staged pvc:// or oci:// source, configure additionalEgress for an internal mirror, or switch to IngressOnly", model.Name, model.Spec.Source, why)
}

// agentSliceForEgressPin picks the agent EndpointSlice whose address the relay
// egress rule pins: the most recent slice with a parseable heartbeat, whether
// fresh or stale. Matching decideMetalMode rule 3, a heartbeat that briefly
// goes stale must not strip the relay's only egress route, or the policy itself
// turns a slow agent into an outage that lasts until the next slice event. The
// pin stays a single /32 or /128 on the agent port either way.
func (r *InferenceServiceReconciler) agentSliceForEgressPin(ctx context.Context, namespace, serviceName string) (*discoveryv1.EndpointSlice, error) {
	slices := &discoveryv1.EndpointSliceList{}
	if err := r.List(ctx, slices,
		client.InNamespace(namespace),
		client.MatchingLabels{
			"kubernetes.io/service-name":     serviceName,
			inferencev1alpha1.LabelManagedBy: inferencev1alpha1.ManagedByMetalAgent,
		},
	); err != nil {
		return nil, fmt.Errorf("list EndpointSlices for %s/%s: %w", namespace, serviceName, err)
	}
	var (
		latest   *discoveryv1.EndpointSlice
		latestTS time.Time
	)
	for i := range slices.Items {
		ts, err := time.Parse(time.RFC3339, slices.Items[i].Annotations[inferencev1alpha1.AnnotationAgentHeartbeat])
		if err != nil {
			continue
		}
		if latest == nil || ts.After(latestTS) {
			latest = &slices.Items[i]
			latestTS = ts
		}
	}
	return latest, nil
}

func setNetworkIsolatedCondition(
	isvc *inferencev1alpha1.InferenceService,
	status metav1.ConditionStatus,
	reason, message string,
) {
	meta.SetStatusCondition(&isvc.Status.Conditions, metav1.Condition{
		Type:               inferencev1alpha1.ConditionNetworkIsolated,
		Status:             status,
		ObservedGeneration: isvc.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	})
}

func (r *InferenceServiceReconciler) deleteOwnedNetworkPolicy(ctx context.Context, isvc *inferencev1alpha1.InferenceService) error {
	existing := &networkingv1.NetworkPolicy{}
	key := types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: isvc.Namespace}
	if err := r.Get(ctx, key, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get NetworkPolicy %s: %w", key, err)
	}
	if !metav1.IsControlledBy(existing, isvc) {
		return nil
	}
	if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete owned NetworkPolicy %s: %w", key, err)
	}
	return nil
}

// reconcileNetworkIsolation ensures the controller-owned NetworkPolicy matches
// the resolved isolation posture and updates the NetworkIsolated condition and
// Prometheus gauge.
func (r *InferenceServiceReconciler) reconcileNetworkIsolation(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	isMetal bool,
) (time.Duration, error) {
	log := logf.FromContext(ctx)
	cfg := r.NetworkIsolation
	decision := resolveNetworkIsolationDecision(isvc, cfg)

	if decision.floorApplied && r.Recorder != nil {
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, EventNetworkIsolationFloorEnforced, "Reconcile",
			"Requested networkIsolation mode %s is weaker than operator minimum %s; enforcing %s",
			decision.requestedMode, decision.mode, decision.mode)
	}
	if decision.overridesIgnored && r.Recorder != nil {
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, EventNetworkIsolationFloorEnforced, "Reconcile",
			"Per-service networkIsolation additionalIngress/additionalEgress ignored by operator policy")
	}

	if isvc.Spec.MultiNode != nil {
		if err := r.deleteOwnedNetworkPolicy(ctx, isvc); err != nil {
			return 0, err
		}
		setNetworkIsolatedCondition(isvc, metav1.ConditionFalse, inferencev1alpha1.ReasonNetworkIsolationHostNetwork,
			"spec.multiNode pods run with hostNetwork: true; standard Kubernetes NetworkPolicy does not enforce traffic on host-networked pods")
		llmkubemetrics.PublishInferenceServiceNetworkIsolated(isvc.Name, isvc.Namespace, metricModeUnsupported, false)
		return 0, nil
	}

	var metalModeVal metalMode
	var agentSlice *discoveryv1.EndpointSlice
	if isMetal {
		var err error
		metalModeVal, _, err = r.decideMetalMode(ctx, isvc)
		if err != nil {
			return 0, err
		}
		if metalModeVal != metalModeRelay {
			if err := r.deleteOwnedNetworkPolicy(ctx, isvc); err != nil {
				return 0, err
			}
			reason, message := inferencev1alpha1.ReasonNetworkIsolationMetalLegacy,
				"Metal service is running in legacy direct-endpoint mode with no in-cluster pod to isolate; upgrade the metal-agent to relay mode"
			if metalModeVal == metalModeUnregistered {
				reason, message = inferencev1alpha1.ReasonNetworkIsolationMetalAgentNotRegistered,
					"Waiting for the metal-agent to register this service"
			}
			setNetworkIsolatedCondition(isvc, metav1.ConditionFalse, reason, message)
			llmkubemetrics.PublishInferenceServiceNetworkIsolated(isvc.Name, isvc.Namespace, metricModeUnsupported, false)
			return 0, nil
		}
		if decision.mode == inferencev1alpha1.NetworkIsolationStrict {
			agentSlice, err = r.agentSliceForEgressPin(ctx, isvc.Namespace, agentServiceName(isvc.Name))
			if err != nil {
				return 0, err
			}
		}
	}

	if decision.mode == inferencev1alpha1.NetworkIsolationDisabled {
		if err := r.deleteOwnedNetworkPolicy(ctx, isvc); err != nil {
			return 0, err
		}
		setNetworkIsolatedCondition(isvc, metav1.ConditionFalse, inferencev1alpha1.ReasonNetworkIsolationDisabled,
			"Network isolation is disabled")
		llmkubemetrics.PublishInferenceServiceNetworkIsolated(isvc.Name, isvc.Namespace, metricModeDisabled, false)
		return 0, nil
	}

	var desired *networkingv1.NetworkPolicy
	if isMetal {
		desired = buildMetalRelayNetworkPolicy(isvc, cfg, decision, agentSlice)
	} else {
		desired = buildInferenceNetworkPolicy(isvc, cfg, decision)
	}
	if err := controllerutil.SetControllerReference(isvc, desired, r.Scheme); err != nil {
		return 0, fmt.Errorf("set owner reference on NetworkPolicy %s: %w", desired.Name, err)
	}

	existing := &networkingv1.NetworkPolicy{}
	key := types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}
	err := r.Get(ctx, key, existing)
	switch {
	case apierrors.IsNotFound(err):
		log.Info("Creating NetworkPolicy for InferenceService", "name", desired.Name, "mode", decision.mode)
		if err := r.Create(ctx, desired); err != nil {
			return 0, fmt.Errorf("create NetworkPolicy %s: %w", key, err)
		}
	case err != nil:
		return 0, fmt.Errorf("get NetworkPolicy %s: %w", key, err)
	case !metav1.IsControlledBy(existing, isvc):
		msg := fmt.Sprintf("NetworkPolicy %q already exists and is not owned by this InferenceService", desired.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, EventNetworkIsolationNameTaken, "Reconcile", "%s", msg)
		}
		setNetworkIsolatedCondition(isvc, metav1.ConditionFalse, inferencev1alpha1.ReasonNetworkIsolationNameTaken, msg)
		llmkubemetrics.PublishInferenceServiceNetworkIsolated(isvc.Name, isvc.Namespace, metricModeConflict, false)
		return networkIsolationRetryAfter, nil
	default:
		if !equality.Semantic.DeepEqual(existing.Spec, desired.Spec) || !equality.Semantic.DeepEqual(existing.Labels, desired.Labels) {
			existing.Labels = desired.Labels
			existing.Spec = desired.Spec
			log.Info("Updating NetworkPolicy for InferenceService", "name", desired.Name, "mode", decision.mode)
			if err := r.Update(ctx, existing); err != nil {
				return 0, fmt.Errorf("update NetworkPolicy %s: %w", key, err)
			}
		}
	}

	suffix := ""
	if decision.floorApplied {
		suffix = fmt.Sprintf(" (operator floor %s overrode requested %s)", decision.mode, decision.requestedMode)
	}
	if decision.mode == inferencev1alpha1.NetworkIsolationStrict {
		setNetworkIsolatedCondition(isvc, metav1.ConditionTrue, inferencev1alpha1.ReasonNetworkIsolationEnforced,
			fmt.Sprintf("Strict NetworkPolicy %q reconciled; enforcement requires a NetworkPolicy-capable CNI%s", desired.Name, suffix))
		llmkubemetrics.PublishInferenceServiceNetworkIsolated(isvc.Name, isvc.Namespace, metricModeStrict, true)
	} else {
		setNetworkIsolatedCondition(isvc, metav1.ConditionFalse, inferencev1alpha1.ReasonNetworkIsolationIngressOnly,
			fmt.Sprintf("IngressOnly NetworkPolicy %q reconciled; egress remains open%s", desired.Name, suffix))
		llmkubemetrics.PublishInferenceServiceNetworkIsolated(isvc.Name, isvc.Namespace, metricModeIngressOnly, false)
	}
	return 0, nil
}
