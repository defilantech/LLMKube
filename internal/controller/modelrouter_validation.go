/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

// Sane bounds for rule and backend timeouts. The lower bound rejects
// values too short to be meaningful (even local llama-server can't
// produce first-token in 100ms cold-start); the upper bound rejects
// values that are more likely a unit typo (eg "30s" vs "30m") than a
// legitimate request.
const (
	minRouterTimeout = 100 * time.Millisecond
	maxRouterTimeout = 30 * time.Minute
)

// ModelRouterValidationError describes a single static-validation failure on
// a ModelRouter spec. The Field is a dotted JSONPath-style locator so users
// can match it to their manifest; Message is a human-readable explanation.
type ModelRouterValidationError struct {
	Field   string
	Message string
}

func (e ModelRouterValidationError) String() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// validateModelRouter performs static validation of a ModelRouter spec.
// It checks invariants that the kubebuilder OpenAPI schema cannot express:
//
//   - Each backend must declare exactly one of inferenceServiceRef or external,
//     or neither on a router with a backendSelector (an entry overriding a
//     selected backend).
//   - Backend tier must be consistent with its kind (local for
//     inferenceServiceRef, cloud-or-omitted for external).
//   - Backend names must be unique.
//   - DefaultRoute, if set, names an existing backend.
//   - Every rule's route.backends entries reference existing backends.
//   - A weighted rule names at least one backend that can take traffic
//     (positive weight, every required capability).
//   - A shadow rule names at least two backends.
//   - Rules matching sensitive classifications (pii/phi by default, or
//     whatever policy.classification.sensitiveClassifications says) must
//     have failClosed=true AND route only to local-tier backends. This is
//     the regulated-data gate that prevents sensitive data from egressing.
//   - Budget specs are well-formed (rule scope references a real rule;
//     at least one of maxTokens or maxUSD is set; a maxUSD budget requires
//     every backend to declare pricing).
//   - policy.classification.guardrails is valid only on the Proxy data
//     plane, only with mode detector or hybrid, with a host:port address
//     and a timeout in 100ms..30s.
//
// The function is pure: no K8s API access. The caller transforms the
// returned errors into a Validated condition on the ModelRouter status.
func validateModelRouter(mr *inferencev1alpha1.ModelRouter) []ModelRouterValidationError {
	spec := &mr.Spec
	var errs []ModelRouterValidationError

	hasSelector := spec.BackendSelector != nil
	errs = append(errs, validateBackendSelector(spec)...)

	nameSet, backendsByName, backendErrs := validateBackends(spec, hasSelector)
	errs = append(errs, backendErrs...)

	// With a selector, the backend set is cluster state: a name the spec does
	// not declare may still resolve. The compile enforces every name against
	// the resolved set, so the static undefined-name checks are skipped.
	if spec.DefaultRoute != "" && !hasSelector && !nameSet[spec.DefaultRoute] {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.defaultRoute",
			Message: fmt.Sprintf("references undefined backend %q", spec.DefaultRoute),
		})
	}

	ruleNames, ruleErrs := validateRules(spec, nameSet, backendsByName, hasSelector)
	errs = append(errs, ruleErrs...)
	errs = append(errs, validateBudgets(spec, ruleNames)...)
	errs = append(errs, validateAuditLog(spec)...)
	errs = append(errs, validateProxyServiceName(mr)...)
	errs = append(errs, validateClassificationGuardrails(mr)...)
	errs = append(errs, validateFlowControl(mr, nameSet, hasSelector)...)
	errs = append(errs, validateMCPServer(mr)...)

	return errs
}

// mcpServerEnabled reports whether spec.mcpServer opts into the endpoint.
func mcpServerEnabled(mr *inferencev1alpha1.ModelRouter) bool {
	return mr.Spec.MCPServer != nil && mr.Spec.MCPServer.Enabled
}

// mcpServerUnsupportedMessage returns the refusal message for an enabled
// spec.mcpServer on a non-Proxy data plane.
func mcpServerUnsupportedMessage(dataPlane string) string {
	return fmt.Sprintf("spec.mcpServer is a Proxy-mode field with no enforcement in dataPlane: %s; "+
		"the router-proxy is not provisioned in %s mode. Use dataPlane: Proxy, or disable spec.mcpServer", dataPlane, dataPlane)
}

// validateMCPServer performs the Proxy-mode checks on spec.mcpServer. Non-Proxy
// data planes refuse the field in their own honest-boundary checks, so they are
// skipped here. Disabled or nil MCP server keeps base behavior without checks.
func validateMCPServer(mr *inferencev1alpha1.ModelRouter) []ModelRouterValidationError {
	switch mr.Spec.DataPlane {
	case "", inferencev1alpha1.ModelRouterDataPlaneProxy:
	default:
		return nil
	}
	m := mr.Spec.MCPServer
	if m == nil || !m.Enabled {
		return nil
	}
	var errs []ModelRouterValidationError
	if err := router.ValidateMCPIssuer(m.Issuer); err != nil {
		errs = append(errs, ModelRouterValidationError{Field: "spec.mcpServer.issuer", Message: err.Error()})
	}
	if err := router.ValidateMCPResourceURL(m.ResourceURL); err != nil {
		errs = append(errs, ModelRouterValidationError{Field: "spec.mcpServer.resourceURL", Message: err.Error()})
	}
	if err := router.ValidateMCPHeaderKey(m.HeaderKey); err != nil {
		errs = append(errs, ModelRouterValidationError{Field: "spec.mcpServer.headerKey", Message: err.Error()})
	}
	if m.TeamClaim != "" && strings.TrimSpace(m.TeamClaim) != m.TeamClaim {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.mcpServer.teamClaim",
			Message: fmt.Sprintf("%q must not have surrounding whitespace", m.TeamClaim),
		})
	}
	if m.CredentialsSecretRef == nil || m.CredentialsSecretRef.Name == "" {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.mcpServer.credentialsSecretRef",
			Message: "is required when spec.mcpServer.enabled is true; name a Secret with keys " + router.MCPClientIDEnv + " and " + router.MCPClientSecretEnv,
		})
	}
	if mr.Spec.Policy != nil && mr.Spec.Policy.Auth != nil && len(mr.Spec.Policy.Auth.Allowlists) > 0 {
		errs = append(errs, validateMCPAllowlists(mr.Spec.Policy.Auth.Allowlists)...)
	}
	return errs
}

// validateMCPAllowlists applies the Gateway allowlist well-formedness rules to
// policy.auth.allowlists when enforced on /mcp.
func validateMCPAllowlists(allowlists []inferencev1alpha1.TeamModelAllowlist) []ModelRouterValidationError {
	seen := make(map[string]struct{}, len(allowlists))
	var errs []ModelRouterValidationError
	for i, entry := range allowlists {
		path := fmt.Sprintf("spec.policy.auth.allowlists[%d]", i)
		if strings.TrimSpace(entry.Team) == "" {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".team",
				Message: "every allowlist entry must name the verified team it grants access to",
			})
			continue
		}
		if entry.Team != strings.TrimSpace(entry.Team) {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".team",
				Message: fmt.Sprintf("team %q has leading or trailing whitespace and would never match the exact claim", entry.Team),
			})
		}
		if _, dup := seen[entry.Team]; dup {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".team",
				Message: fmt.Sprintf("duplicate team %q; list all its models in a single entry", entry.Team),
			})
		}
		seen[entry.Team] = struct{}{}
	}
	return errs
}

// flowControlUnsupportedMessage returns the refusal message for
// policy.flowControl on a non-Proxy data plane.
func flowControlUnsupportedMessage(dataPlane string) string {
	return fmt.Sprintf("policy.flowControl is a Proxy-mode field with no enforcement in dataPlane: %s; "+
		"the router-proxy is not provisioned in %s mode. Use dataPlane: Proxy, or remove policy.flowControl",
		dataPlane, dataPlane)
}

// rulePriorityUnsupportedMessage returns the refusal message for a rule
// priority on a non-Proxy data plane.
func rulePriorityUnsupportedMessage(dataPlane string) string {
	return fmt.Sprintf("rules[].priority is enforced only by the router-proxy in dataPlane: Proxy; "+
		"remove priority or use dataPlane: Proxy (%s mode does not run the router-proxy)", dataPlane)
}

// validateFlowControl performs the Proxy-mode checks on policy.flowControl
// and rules[].priority. Non-Proxy data planes refuse these fields in their own
// honest-boundary checks, so they are skipped here. Pure (mr.Spec only).
func validateFlowControl(mr *inferencev1alpha1.ModelRouter, nameSet map[string]bool, hasSelector bool) []ModelRouterValidationError {
	spec := &mr.Spec
	switch spec.DataPlane {
	case "", inferencev1alpha1.ModelRouterDataPlaneProxy:
	default:
		return nil
	}
	var fc *inferencev1alpha1.FlowControlPolicy
	if spec.Policy != nil {
		fc = spec.Policy.FlowControl
	}
	errs := validateFlowControlRulePriorities(spec, fc)
	if fc == nil {
		return errs
	}
	errs = append(errs, validateFlowControlPolicy(fc, nameSet, hasSelector)...)
	return errs
}

func validateFlowControlRulePriorities(spec *inferencev1alpha1.ModelRouterSpec, fc *inferencev1alpha1.FlowControlPolicy) []ModelRouterValidationError {
	const validTiers = "critical, interactive, background, batch"
	var errs []ModelRouterValidationError
	for i := range spec.Rules {
		p := spec.Rules[i].Priority
		if p == "" {
			continue
		}
		if !router.IsFlowPriority(p) {
			errs = append(errs, ModelRouterValidationError{
				Field:   fmt.Sprintf("spec.rules[%d].priority", i),
				Message: fmt.Sprintf("%q must be one of %s", p, validTiers),
			})
		}
		if fc == nil {
			errs = append(errs, ModelRouterValidationError{
				Field:   fmt.Sprintf("spec.rules[%d].priority", i),
				Message: "requires spec.policy.flowControl",
			})
		}
	}
	return errs
}

func validateFlowControlPolicy(fc *inferencev1alpha1.FlowControlPolicy, nameSet map[string]bool, hasSelector bool) []ModelRouterValidationError {
	const validTiers = "critical, interactive, background, batch"
	var errs []ModelRouterValidationError
	if dp := fc.DefaultPriority; dp != "" && !router.IsFlowPriority(dp) {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.flowControl.defaultPriority",
			Message: fmt.Sprintf("%q must be one of %s", dp, validTiers),
		})
	}
	errs = append(errs, validateFlowControlHeader("spec.policy.flowControl.priorityHeader", fc.PriorityHeader)...)
	errs = append(errs, validateFlowControlHeader("spec.policy.flowControl.tenantHeader", fc.TenantHeader)...)
	if fc.MaxWait == nil {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.flowControl.maxWait",
			Message: fmt.Sprintf("is required; must be between %s and %s", minRouterTimeout, maxRouterTimeout),
		})
	} else if d := fc.MaxWait.Duration; d < minRouterTimeout || d > maxRouterTimeout {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.flowControl.maxWait",
			Message: fmt.Sprintf("%s must be between %s and %s", d, minRouterTimeout, maxRouterTimeout),
		})
	}
	errs = append(errs, validateFlowControlTiers(fc.Tiers)...)
	errs = append(errs, validateFlowControlBackends(fc.Backends, nameSet, hasSelector)...)
	return errs
}

func validateFlowControlHeader(field, value string) []ModelRouterValidationError {
	if value == "" {
		return nil
	}
	var errs []ModelRouterValidationError
	if len(value) > 64 || !httpguts.ValidHeaderFieldName(value) {
		errs = append(errs, ModelRouterValidationError{
			Field:   field,
			Message: fmt.Sprintf("%q must be an HTTP header token of at most 64 characters", value),
		})
	}
	if router.IsCredentialHeader(value) {
		errs = append(errs, ModelRouterValidationError{
			Field:   field,
			Message: fmt.Sprintf("%q carries a credential; its value would land in audit logs and metric labels", value),
		})
	}
	return errs
}

func validateFlowControlTiers(tiers []inferencev1alpha1.FlowControlTier) []ModelRouterValidationError {
	const validTiers = "critical, interactive, background, batch"
	var errs []ModelRouterValidationError
	seen := make(map[string]bool, len(tiers))
	for i, t := range tiers {
		path := fmt.Sprintf("spec.policy.flowControl.tiers[%d]", i)
		name := strings.ToLower(strings.TrimSpace(t.Name))
		if !router.IsFlowPriority(name) {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".name",
				Message: fmt.Sprintf("%q must be one of %s", t.Name, validTiers),
			})
		} else if seen[name] {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".name",
				Message: fmt.Sprintf("duplicate tier %q", name),
			})
		} else {
			seen[name] = true
		}
		if t.MaxWait != nil && (t.MaxWait.Duration < minRouterTimeout || t.MaxWait.Duration > maxRouterTimeout) {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".maxWait",
				Message: fmt.Sprintf("%s must be between %s and %s", t.MaxWait.Duration, minRouterTimeout, maxRouterTimeout),
			})
		}
	}
	return errs
}

func validateFlowControlBackends(backends []inferencev1alpha1.FlowControlBackend, nameSet map[string]bool, hasSelector bool) []ModelRouterValidationError {
	if len(backends) == 0 {
		return []ModelRouterValidationError{{
			Field:   "spec.policy.flowControl.backends",
			Message: "must name at least one backend",
		}}
	}
	var errs []ModelRouterValidationError
	seen := make(map[string]bool, len(backends))
	for i, b := range backends {
		path := fmt.Sprintf("spec.policy.flowControl.backends[%d]", i)
		if b.Name == "" {
			errs = append(errs, ModelRouterValidationError{Field: path + ".name", Message: "is required"})
		} else if seen[b.Name] {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".name",
				Message: fmt.Sprintf("duplicate backend %q", b.Name),
			})
		} else {
			seen[b.Name] = true
			if !hasSelector && !nameSet[b.Name] {
				errs = append(errs, ModelRouterValidationError{
					Field:   path + ".name",
					Message: fmt.Sprintf("references undefined backend %q", b.Name),
				})
			}
		}
		if b.MaxConcurrent < 1 {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".maxConcurrent",
				Message: "must be at least 1",
			})
		}
		if b.MaxQueueDepth < 0 {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".maxQueueDepth",
				Message: fmt.Sprintf("must not be negative, got %d", b.MaxQueueDepth),
			})
		}
	}
	return errs
}

// classificationGuardrailsSet reports whether policy.classification.guardrails
// is configured.
func classificationGuardrailsSet(mr *inferencev1alpha1.ModelRouter) bool {
	return mr.Spec.Policy != nil && mr.Spec.Policy.Classification != nil &&
		mr.Spec.Policy.Classification.Guardrails != nil
}

// guardrailsUnsupportedMessage returns the refusal message for
// policy.classification.guardrails on a non-Proxy data plane.
func guardrailsUnsupportedMessage(dataPlane string) string {
	return fmt.Sprintf("policy.classification.guardrails is a Proxy-mode field with no enforcement in dataPlane: %s; "+
		"the router-proxy is not provisioned in %s mode. Use dataPlane: Proxy, or remove policy.classification.guardrails",
		dataPlane, dataPlane)
}

// validateClassificationGuardrails performs the Proxy-mode checks on
// policy.classification.guardrails. Non-Proxy data planes refuse the field in
// their own honest-boundary checks, so they are skipped here. Pure.
func validateClassificationGuardrails(mr *inferencev1alpha1.ModelRouter) []ModelRouterValidationError {
	switch mr.Spec.DataPlane {
	case "", inferencev1alpha1.ModelRouterDataPlaneProxy:
	default:
		return nil
	}
	if !classificationGuardrailsSet(mr) {
		return nil
	}
	cp := mr.Spec.Policy.Classification
	mode := classificationMode(mr)
	if mode != classificationModeDetector && mode != classificationModeHybrid {
		return []ModelRouterValidationError{{
			Field: "spec.policy.classification.guardrails",
			Message: fmt.Sprintf("requires policy.classification.mode %q or %q",
				classificationModeDetector, classificationModeHybrid),
		}}
	}
	var errs []ModelRouterValidationError
	if err := router.ValidateGuardrailsAddress(cp.Guardrails.Address); err != nil {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.classification.guardrails.address",
			Message: err.Error(),
		})
	}
	if cp.Guardrails.Timeout != nil {
		if err := router.ValidateGuardrailsTimeout(cp.Guardrails.Timeout.Duration); err != nil {
			errs = append(errs, ModelRouterValidationError{
				Field:   "spec.policy.classification.guardrails.timeout",
				Message: err.Error(),
			})
		} else if cp.Guardrails.Timeout.Duration == 0 {
			errs = append(errs, ModelRouterValidationError{
				Field:   "spec.policy.classification.guardrails.timeout",
				Message: fmt.Sprintf("timeout 0s must be between %s and %s", router.MinGuardrailsTimeout, router.MaxGuardrailsTimeout),
			})
		}
	}
	return errs
}

// validateProxyServiceName rejects a spec.proxy.serviceName equal to the
// router's own admin Service name, the one collision the ownership gate
// cannot catch: both Services are controlled by this router, so each
// reconcile would rewrite one as the other. The CRD schema already enforces
// the DNS-1035 shape; any other taken name is a RouterProxyNameTaken refusal
// at reconcile time, not a spec error.
func validateProxyServiceName(mr *inferencev1alpha1.ModelRouter) []ModelRouterValidationError {
	if mr.Spec.Proxy == nil || mr.Spec.Proxy.ServiceName == "" {
		return nil
	}
	if admin := routerProxyAdminResourceName(mr.Name); mr.Spec.Proxy.ServiceName == admin {
		return []ModelRouterValidationError{{
			Field:   "spec.proxy.serviceName",
			Message: fmt.Sprintf("%q is this router's admin Service; choose another name", admin),
		}}
	}
	return nil
}

// validateAuditLog checks the client attribution settings in
// spec.policy.auditLog (#2283). The CIDRs are parsed here, not by a CEL
// rule, because CEL's isCIDR() needs Kubernetes 1.31; the proxy's
// Config.Validate repeats the checks for a config written by hand.
func validateAuditLog(spec *inferencev1alpha1.ModelRouterSpec) []ModelRouterValidationError {
	if spec.Policy == nil || spec.Policy.AuditLog == nil {
		return nil
	}
	a := spec.Policy.AuditLog
	var errs []ModelRouterValidationError
	if _, err := router.ParseTrustedProxies(a.TrustedProxyCIDRs); err != nil {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.auditLog.trustedProxyCIDRs",
			Message: err.Error(),
		})
	}
	if len(a.TrustedProxyCIDRs) > 0 && !a.LogClientAddress {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.auditLog.trustedProxyCIDRs",
			Message: "has no effect unless logClientAddress is true",
		})
	}
	if router.IsCredentialHeader(a.CallerHeader) {
		errs = append(errs, ModelRouterValidationError{
			Field:   "spec.policy.auditLog.callerHeader",
			Message: fmt.Sprintf("%q carries a credential; logging it would write the secret into every audit entry", a.CallerHeader),
		})
	}
	return errs
}

// validateBackendSelector rejects a router with neither spec.backendSelector
// nor a spec.backends entry. The CRD's CEL rule refuses it at the API server;
// this repeats the check so the Validated condition explains a stored object
// that predates the rule. It also resolves the selector, so an unknown operator
// or an In expression with no values fails at admission rather than at
// reconcile.
func validateBackendSelector(spec *inferencev1alpha1.ModelRouterSpec) []ModelRouterValidationError {
	if spec.BackendSelector == nil {
		if len(spec.Backends) > 0 {
			return nil
		}
		return []ModelRouterValidationError{{
			Field:   "spec.backends",
			Message: "must declare at least one backend or set spec.backendSelector",
		}}
	}
	if _, err := metav1.LabelSelectorAsSelector(spec.BackendSelector); err != nil {
		return []ModelRouterValidationError{{
			Field:   "spec.backendSelector",
			Message: err.Error(),
		}}
	}
	return nil
}

// backendSelectorUnsupportedMessage reports the one data-plane limit that
// applies to spec.backendSelector: only the Proxy data plane resolves it.
// The Gateway and AgentGateway reconcilers and the webhook call this same
// function, so admission and reconcile cannot diverge.
func backendSelectorUnsupportedMessage(mr *inferencev1alpha1.ModelRouter) string {
	if mr.Spec.BackendSelector == nil {
		return ""
	}
	plane := string(mr.Spec.DataPlane)
	if plane == "" {
		plane = string(inferencev1alpha1.ModelRouterDataPlaneProxy)
	}
	return fmt.Sprintf("spec.backendSelector is a Proxy data-plane field; dataPlane %q cannot add "+
		"InferenceServices by label", plane)
}

// backendModelIDUnsupportedMessage reports the one data-plane limit that
// applies to spec.backends[].backendModelID: only the Proxy rewrites the
// outbound model field. The Gateway and AgentGateway reconcilers and the
// webhook call this same function, so admission and reconcile cannot diverge.
func backendModelIDUnsupportedMessage(mr *inferencev1alpha1.ModelRouter) string {
	plane := string(mr.Spec.DataPlane)
	if plane == "" || plane == string(inferencev1alpha1.ModelRouterDataPlaneProxy) {
		return ""
	}
	for i := range mr.Spec.Backends {
		if mr.Spec.Backends[i].BackendModelID != "" {
			return fmt.Sprintf("spec.backends[%d].backendModelID is a Proxy data-plane field; "+
				"dataPlane %q does not rewrite the outbound model field", i, plane)
		}
	}
	return ""
}

// validateBackends checks each RouterBackend in spec.backends and returns
// the resolved name set, a name-to-backend lookup map, and any errors.
func validateBackends(spec *inferencev1alpha1.ModelRouterSpec, hasSelector bool) (
	map[string]bool,
	map[string]*inferencev1alpha1.RouterBackend,
	[]ModelRouterValidationError,
) {
	nameSet := make(map[string]bool, len(spec.Backends))
	byName := make(map[string]*inferencev1alpha1.RouterBackend, len(spec.Backends))
	var errs []ModelRouterValidationError

	for i := range spec.Backends {
		b := &spec.Backends[i]
		path := fmt.Sprintf("spec.backends[%d]", i)
		errs = append(errs, validateBackendKindExclusivity(b, path, hasSelector)...)

		// Tier consistency: an InferenceServiceRef backend is by definition
		// local, and so is a selected one an entry without a reference
		// overrides. Allowing cloud tier here would let users bypass the
		// fail-closed gate by mislabelling a local backend.
		if b.InferenceServiceRef != nil && b.Tier == backendTierCloud {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".tier",
				Message: "tier=cloud is invalid for a backend with inferenceServiceRef (use tier=local)",
			})
		}
		if hasSelector && b.InferenceServiceRef == nil && b.External == nil && b.Tier == backendTierCloud {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".tier",
				Message: "tier=cloud is invalid for an entry that overrides a backend selected by spec.backendSelector (use tier=local)",
			})
		}

		if b.Name == "" {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".name",
				Message: "name is required",
			})
		} else if nameSet[b.Name] {
			errs = append(errs, ModelRouterValidationError{
				Field:   path + ".name",
				Message: fmt.Sprintf("duplicate backend name %q", b.Name),
			})
		}
		nameSet[b.Name] = true
		byName[b.Name] = b

		errs = append(errs, validateBackendTimeout(b, path)...)
		errs = append(errs, validateBackendModelID(b, path)...)
	}
	return nameSet, byName, errs
}

// validateBackendModelID checks spec.backends[].backendModelID. The CEL rule
// on RouterBackend refuses the external conflict at the API server; this
// repeats it so the Validated condition explains a stored object that predates
// the rule. A blank value, or one with leading or trailing whitespace, is
// refused rather than trimmed: it is a typo, and the proxy would otherwise
// forward it verbatim.
func validateBackendModelID(
	b *inferencev1alpha1.RouterBackend,
	path string,
) []ModelRouterValidationError {
	if b.BackendModelID == "" {
		return nil
	}
	field := path + ".backendModelID"
	switch {
	case b.External != nil:
		return []ModelRouterValidationError{{
			Field:   field,
			Message: "backendModelID and external are mutually exclusive: an external backend names its upstream model in external.model",
		}}
	case strings.TrimSpace(b.BackendModelID) == "":
		return []ModelRouterValidationError{{
			Field:   field,
			Message: "must not be blank",
		}}
	case strings.TrimSpace(b.BackendModelID) != b.BackendModelID:
		return []ModelRouterValidationError{{
			Field:   field,
			Message: "must not have leading or trailing whitespace",
		}}
	}
	return nil
}

// validateBackendTimeout enforces the same sane bounds as rule.timeout
// (see validateRuleTimeout). Backend-level timeouts override the proxy
// default but are themselves overridden by rule-level timeouts at
// dispatch time.
func validateBackendTimeout(
	b *inferencev1alpha1.RouterBackend,
	path string,
) []ModelRouterValidationError {
	if b.Timeout == nil {
		return nil
	}
	d := b.Timeout.Duration
	if d < minRouterTimeout {
		return []ModelRouterValidationError{{
			Field:   path + ".timeout",
			Message: fmt.Sprintf("must be >= %s; got %s", minRouterTimeout, d),
		}}
	}
	if d > maxRouterTimeout {
		return []ModelRouterValidationError{{
			Field:   path + ".timeout",
			Message: fmt.Sprintf("must be <= %s; got %s (probable unit typo)", maxRouterTimeout, d),
		}}
	}
	return nil
}

// validateBackendKindExclusivity enforces exactly-one-of(inferenceServiceRef,
// external) on a single backend. On a router with a backendSelector an entry
// may set neither: it then overrides the fields of the selected backend of the
// same name.
func validateBackendKindExclusivity(
	b *inferencev1alpha1.RouterBackend,
	path string,
	hasSelector bool,
) []ModelRouterValidationError {
	hasLocal := b.InferenceServiceRef != nil
	hasExt := b.External != nil
	switch {
	case hasLocal && hasExt:
		return []ModelRouterValidationError{{
			Field:   path,
			Message: "exactly one of inferenceServiceRef or external must be set, not both",
		}}
	case !hasLocal && !hasExt && !hasSelector:
		return []ModelRouterValidationError{{
			Field:   path,
			Message: "exactly one of inferenceServiceRef or external must be set",
		}}
	}
	return nil
}

// validateRules checks each RouterRule and returns the set of rule names
// (for budget cross-references) plus any errors.
func validateRules(
	spec *inferencev1alpha1.ModelRouterSpec,
	nameSet map[string]bool,
	byName map[string]*inferencev1alpha1.RouterBackend,
	hasSelector bool,
) (map[string]bool, []ModelRouterValidationError) {
	sensitiveSet := sensitiveClassificationSet(spec.Policy)
	ruleNames := make(map[string]bool, len(spec.Rules))
	errs := make([]ModelRouterValidationError, 0, len(spec.Rules))

	for i := range spec.Rules {
		rule := &spec.Rules[i]
		path := fmt.Sprintf("spec.rules[%d]", i)

		if rule.Name != "" {
			ruleNames[rule.Name] = true
		}
		errs = append(errs, validateRuleRoute(rule, path, nameSet, hasSelector)...)
		errs = append(errs, validateRuleWeights(rule, path, byName, nameSet, hasSelector)...)
		errs = append(errs, validateRuleShadow(rule, path)...)
		errs = append(errs, validateFailClosedNames(rule, path, byName, hasSelector)...)
		errs = append(errs, validateRuleSensitiveData(rule, path, sensitiveSet, byName)...)
		errs = append(errs, validateRuleTimeout(rule, path)...)
	}
	return ruleNames, errs
}

// validateRuleTimeout enforces sane bounds on rule.timeout. Too short
// (<100ms) is almost certainly a config error: even local llama-server
// can't first-token in under that. Too long (>30m) is a smell for any
// LLM request and is more likely a unit typo (eg "30s" intended as
// "30m") than a legitimate ask.
func validateRuleTimeout(
	rule *inferencev1alpha1.RouterRule,
	path string,
) []ModelRouterValidationError {
	if rule.Timeout == nil {
		return nil
	}
	d := rule.Timeout.Duration
	if d < minRouterTimeout {
		return []ModelRouterValidationError{{
			Field:   path + ".timeout",
			Message: fmt.Sprintf("must be >= %s; got %s", minRouterTimeout, d),
		}}
	}
	if d > maxRouterTimeout {
		return []ModelRouterValidationError{{
			Field:   path + ".timeout",
			Message: fmt.Sprintf("must be <= %s; got %s (probable unit typo)", maxRouterTimeout, d),
		}}
	}
	return nil
}

// validateRuleRoute checks that rule.route.backends references real backends.
// With a backendSelector a name the spec does not declare may resolve, so the
// undefined-name check moves to the compile, which sees the resolved set.
func validateRuleRoute(
	rule *inferencev1alpha1.RouterRule,
	path string,
	nameSet map[string]bool,
	hasSelector bool,
) []ModelRouterValidationError {
	var errs []ModelRouterValidationError
	if len(rule.Route.Backends) == 0 {
		errs = append(errs, ModelRouterValidationError{
			Field:   path + ".route.backends",
			Message: "must reference at least one backend",
		})
	}
	if hasSelector {
		return errs
	}
	for j, name := range rule.Route.Backends {
		if !nameSet[name] {
			errs = append(errs, ModelRouterValidationError{
				Field:   fmt.Sprintf("%s.route.backends[%d]", path, j),
				Message: fmt.Sprintf("references undefined backend %q", name),
			})
		}
	}
	return errs
}

// validateFailClosedNames refuses a failClosed rule whose backend set depends
// on the selector: the fail-closed guarantee has to be checkable without the
// cluster, so such a rule may name only spec.backends entries that carry
// their own reference.
func validateFailClosedNames(
	rule *inferencev1alpha1.RouterRule,
	path string,
	byName map[string]*inferencev1alpha1.RouterBackend,
	hasSelector bool,
) []ModelRouterValidationError {
	if !hasSelector || !rule.FailClosed {
		return nil
	}
	var errs []ModelRouterValidationError
	for j, name := range rule.Route.Backends {
		b := byName[name]
		if b != nil && (b.InferenceServiceRef != nil || b.External != nil) {
			continue
		}
		errs = append(errs, ModelRouterValidationError{
			Field: fmt.Sprintf("%s.route.backends[%d]", path, j),
			Message: fmt.Sprintf(
				"a failClosed rule may name only spec.backends entries; %q comes from spec.backendSelector",
				name),
		})
	}
	return errs
}

// validateRuleWeights rejects a weighted rule none of whose backends can take
// traffic: every backend it names has weight 0 or lacks a capability the rule
// requires. Both data planes would serve such a rule nothing (a zero weight
// carries no traffic on either), so it fails here instead of at request time.
// Undefined backend names are validateRuleRoute's to report.
func validateRuleWeights(
	rule *inferencev1alpha1.RouterRule,
	path string,
	byName map[string]*inferencev1alpha1.RouterBackend,
	nameSet map[string]bool,
	hasSelector bool,
) []ModelRouterValidationError {
	if rule.Route.Strategy != weightedStrategy {
		return nil
	}
	// A rule over a name only the selector can produce cannot be checked
	// statically; the compile runs the same check over the resolved set.
	if hasSelector {
		for _, name := range rule.Route.Backends {
			b := byName[name]
			if !nameSet[name] || (b != nil && b.InferenceServiceRef == nil && b.External == nil) {
				return nil
			}
		}
	}
	var required []string
	if rule.Match != nil {
		required = rule.Match.RequiredCapabilities
	}
	for _, name := range rule.Route.Backends {
		b := byName[name]
		if b == nil || (b.Weight != nil && *b.Weight == 0) {
			continue
		}
		if hasEveryCapability(b.Capabilities, required) {
			return nil
		}
	}
	return []ModelRouterValidationError{{
		Field: path + ".route.backends",
		Message: "strategy weighted needs at least one backend with a positive weight " +
			"(unset means 1) that advertises every required capability",
	}}
}

// shadowStrategy is the RuleRoute strategy that serves from the first backend
// and mirrors each request to the others.
const shadowStrategy = "shadow"

// validateRuleShadow rejects a shadow rule with fewer than two backends: the
// first serves the client, and a rule with nothing to mirror to is a
// primary-fallback rule under another name. Whether a mirror target is a
// ModelPool member needs the pools, so the compile checks that (the
// router-proxy's Config.Validate).
func validateRuleShadow(rule *inferencev1alpha1.RouterRule, path string) []ModelRouterValidationError {
	// An empty list is validateRuleRoute's to report.
	if rule.Route.Strategy != shadowStrategy || len(rule.Route.Backends) != 1 {
		return nil
	}
	return []ModelRouterValidationError{{
		Field:   path + ".route.backends",
		Message: "strategy shadow needs at least two backends: the first serves, the rest receive copies",
	}}
}

// hasEveryCapability reports whether have lists every entry of want.
func hasEveryCapability(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// validateRuleSensitiveData enforces the fail-closed gate: rules matching
// sensitive classifications must have failClosed=true and may only reference
// local-tier backends.
func validateRuleSensitiveData(
	rule *inferencev1alpha1.RouterRule,
	path string,
	sensitiveSet map[string]bool,
	byName map[string]*inferencev1alpha1.RouterBackend,
) []ModelRouterValidationError {
	if rule.Match == nil {
		return nil
	}

	var matched []string
	for _, cls := range rule.Match.DataClassification {
		if sensitiveSet[cls] {
			matched = append(matched, cls)
		}
	}
	if len(matched) == 0 {
		return nil
	}

	var errs []ModelRouterValidationError
	if !rule.FailClosed {
		errs = append(errs, ModelRouterValidationError{
			Field: path + ".failClosed",
			Message: fmt.Sprintf(
				"rule matches sensitive classifications %v and must set failClosed=true",
				matched),
		})
	}
	for _, name := range rule.Route.Backends {
		b, ok := byName[name]
		if !ok {
			// Already reported in validateRuleRoute.
			continue
		}
		if b.Tier == backendTierCloud {
			errs = append(errs, ModelRouterValidationError{
				Field: path + ".route.backends",
				Message: fmt.Sprintf(
					"sensitive-data rule cannot route to cloud-tier backend %q (matched classifications: %v)",
					name, matched),
			})
		}
	}
	return errs
}

// validateBudgets covers the BudgetSpec invariants: rule-scoped budgets
// must reference a real rule, every budget must set at least one of
// maxTokens / maxUSD, and a maxUSD budget requires every backend to declare
// pricing. A maxUSD budget is unenforceable unless every backend it can route
// to declares pricing, so fail loud here rather than admit a budget that
// charges 0 USD forever.
func validateBudgets(
	spec *inferencev1alpha1.ModelRouterSpec,
	ruleNames map[string]bool,
) []ModelRouterValidationError {
	if spec.Policy == nil {
		return nil
	}
	var errs []ModelRouterValidationError
	needsPricing := false
	for i, b := range spec.Policy.Budgets {
		path := fmt.Sprintf("spec.policy.budgets[%d]", i)
		if b.Scope == "rule" {
			switch {
			case b.RuleName == "":
				errs = append(errs, ModelRouterValidationError{
					Field:   path + ".ruleName",
					Message: "ruleName is required when scope=rule",
				})
			case !ruleNames[b.RuleName]:
				errs = append(errs, ModelRouterValidationError{
					Field:   path + ".ruleName",
					Message: fmt.Sprintf("references undefined rule %q", b.RuleName),
				})
			}
		}
		if b.MaxTokens == nil && strings.TrimSpace(b.MaxUSD) == "" {
			errs = append(errs, ModelRouterValidationError{
				Field:   path,
				Message: "must set at least one of maxTokens or maxUSD",
			})
		}
		if strings.TrimSpace(b.MaxUSD) != "" {
			needsPricing = true
		}
	}
	if needsPricing && spec.BackendSelector != nil {
		// A backend selected by label declares no costPerMillionTokens, so a
		// maxUSD budget on a selector router would charge 0 USD and never block.
		for i, b := range spec.Policy.Budgets {
			if strings.TrimSpace(b.MaxUSD) == "" {
				continue
			}
			errs = append(errs, ModelRouterValidationError{
				Field: fmt.Sprintf("spec.policy.budgets[%d].maxUSD", i),
				Message: "cannot be combined with spec.backendSelector: a backend the selector adds " +
					"declares no costPerMillionTokens, so the budget would charge 0 USD and never block",
			})
		}
		return errs
	}
	if needsPricing {
		for i, b := range spec.Backends {
			if !pricesTokens(b.CostPerMillionTokens) {
				errs = append(errs, ModelRouterValidationError{
					Field: fmt.Sprintf("spec.backends[%d].costPerMillionTokens", i),
					Message: "required when any budget sets maxUSD; without it that budget " +
						"charges 0 USD and never blocks",
				})
			}
		}
	}
	return errs
}

// pricesTokens reports whether a backend's declared pricing can charge a
// nonzero USD amount. A nil cost, or one whose prompt and completion rates
// both parse to zero, prices every request at zero and cannot feed a maxUSD
// budget.
func pricesTokens(c *inferencev1alpha1.TokenCost) bool {
	if c == nil {
		return false
	}
	return positiveUSD(c.PromptUSD) || positiveUSD(c.CompletionUSD)
}

// positiveUSD reports whether a validated decimal string parses to a value
// greater than zero.
func positiveUSD(s string) bool {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return err == nil && f > 0
}

// sensitiveClassificationSet returns the set of classification values that
// trigger fail-closed validation. When the policy explicitly lists
// SensitiveClassifications, those are used as-is; otherwise the default of
// {"pii", "phi"} applies. Documented in the ModelRouter concept page so
// operators can predict the gate's behavior.
func sensitiveClassificationSet(policy *inferencev1alpha1.RouterPolicy) map[string]bool {
	out := make(map[string]bool, 2)
	if policy != nil && policy.Classification != nil && len(policy.Classification.SensitiveClassifications) > 0 {
		for _, s := range policy.Classification.SensitiveClassifications {
			out[s] = true
		}
		return out
	}
	out["pii"] = true
	out["phi"] = true
	return out
}

// formatValidationErrors joins validation errors into a single status
// message. Joined by "; " so each entry stays scannable in `kubectl describe`.
func formatValidationErrors(errs []ModelRouterValidationError) string {
	if len(errs) == 0 {
		return ""
	}
	parts := make([]string, len(errs))
	for i, e := range errs {
		parts[i] = e.String()
	}
	return strings.Join(parts, "; ")
}
