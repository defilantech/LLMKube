/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

// Package router implements the LLMKube router-proxy: a small HTTP server
// that fronts multiple LLM backends (in-cluster InferenceServices, external
// providers like Anthropic / OpenAI / a LiteLLM proxy) and dispatches
// OpenAI-compatible chat completion requests across them according to
// declarative rules.
//
// The router-proxy is intentionally decoupled from the ModelRouter CRD
// types in api/v1alpha1. The ModelRouterReconciler (internal/controller)
// compiles a ModelRouter spec into a flat JSON config shape and writes it
// to a ConfigMap; the proxy reads that config from disk on startup. This
// keeps the binary small (no kubebuilder/client-go in the inference hot
// path) and makes the proxy testable in isolation.
package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// ErrUnknownBackend reports a config that names a backend it does not define.
// The controller distinguishes it from the other validation failures to add
// its spec.backendSelector hint.
var ErrUnknownBackend = errors.New("does not name an existing backend")

// Default-route strategies. These mirror the CRD enum and decide what the
// matcher does for a request that no rule accepted.
const (
	// DefaultRouteStrategyStatic routes unmatched requests straight to
	// DefaultRoute. The zero value, so an absent field behaves this way.
	DefaultRouteStrategyStatic = "Static"

	// DefaultRouteStrategyBackendNameMatch tries to match the request model
	// to a backend's published id (DisplayName, else Name) before falling
	// back to DefaultRoute.
	DefaultRouteStrategyBackendNameMatch = "BackendNameMatch"
)

// Config is the on-disk representation read by the router-proxy. The
// controller produces this from a ModelRouter spec; the wire shape is a
// stable contract between the two components.
type Config struct {
	// Backends is the resolved list of dispatch destinations.
	Backends []Backend `json:"backends"`

	// Rules are evaluated in declaration order on every request. The first
	// rule whose Match expression accepts the request wins.
	Rules []Rule `json:"rules,omitempty"`

	// DefaultRoute names the backend used when no rule matches.
	DefaultRoute string `json:"defaultRoute,omitempty"`

	// DefaultRouteStrategy decides how unmatched requests resolve before
	// DefaultRoute. Empty or "Static" routes straight to DefaultRoute;
	// "BackendNameMatch" first tries to match the request model to a backend's
	// published id (DisplayName, else Name). See the DefaultRouteStrategy*
	// constants.
	DefaultRouteStrategy string `json:"defaultRouteStrategy,omitempty"`

	// Policy holds cross-cutting controls (classification, audit, budgets).
	// Budget persistence lands in #440.
	Policy Policy `json:"policy"`

	// MCP, when non-nil, exposes the stateless Model Context Protocol
	// endpoint at /mcp and its OAuth discovery documents. Nil omits every
	// MCP route and leaves the compiled config identical to base.
	MCP *MCPServer `json:"mcp,omitempty"`
}

// MCPServer is the compiled MCP endpoint configuration. Pointer presence
// means enabled; the controller emits it only for spec.mcpServer.enabled.
type MCPServer struct {
	// Issuer is the authorization server issuer identifier URL.
	Issuer string `json:"issuer"`

	// ResourceURL is the canonical URI of this MCP endpoint, used as the
	// Protected Resource Metadata resource and expected token audience.
	ResourceURL string `json:"resourceURL"`

	// TeamClaim names the token claim carrying the team identity. Empty
	// means DefaultMCPTeamClaim.
	TeamClaim string `json:"teamClaim,omitempty"`

	// HeaderKey is the trusted header the verified team claim overwrites.
	// Empty means DefaultMCPHeaderKey.
	HeaderKey string `json:"headerKey,omitempty"`

	// Allowlists restricts which verified team may reach which published
	// model id on /mcp. Empty disables authorization.
	Allowlists []TeamModelAllowlist `json:"allowlists,omitempty"`
}

// TeamModelAllowlist grants one team access to a set of model ids.
type TeamModelAllowlist struct {
	Team   string   `json:"team"`
	Models []string `json:"models,omitempty"`
}

// MCP credential environment variable names and defaults. The controller's
// Secret key checks and Deployment envFrom use the same names.
const (
	MCPClientIDEnv      = "OAUTH_CLIENT_ID"
	MCPClientSecretEnv  = "OAUTH_CLIENT_SECRET" //nolint:gosec // G101: env var name, not a credential value
	DefaultMCPTeamClaim = "team"
	DefaultMCPHeaderKey = "x-llmkube-team"
)

// TeamClaimOrDefault returns the configured claim name or the default.
func (m *MCPServer) TeamClaimOrDefault() string {
	if m != nil && strings.TrimSpace(m.TeamClaim) != "" {
		return strings.TrimSpace(m.TeamClaim)
	}
	return DefaultMCPTeamClaim
}

// HeaderKeyOrDefault returns the configured trusted team header or the default.
func (m *MCPServer) HeaderKeyOrDefault() string {
	if m != nil && strings.TrimSpace(m.HeaderKey) != "" {
		return strings.TrimSpace(m.HeaderKey)
	}
	return DefaultMCPHeaderKey
}

// ValidateMCPIssuer checks an authorization server issuer identifier URL:
// absolute https, or http only on a loopback host, with no query, fragment
// or userinfo.
func ValidateMCPIssuer(issuer string) error {
	if issuer == "" {
		return fmt.Errorf("issuer is required")
	}
	if strings.TrimSpace(issuer) != issuer {
		return fmt.Errorf("issuer %q must not have surrounding whitespace", issuer)
	}
	u, err := url.Parse(issuer)
	if err != nil {
		return fmt.Errorf("issuer %q is not a valid URL: %v", issuer, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("issuer %q must use https (or http on loopback)", issuer)
	}
	if u.Host == "" {
		return fmt.Errorf("issuer %q must have a host", issuer)
	}
	if u.User != nil {
		return fmt.Errorf("issuer %q must not carry userinfo", issuer)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("issuer %q must not have a query or fragment", issuer)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("issuer %q must use https unless the host is loopback", issuer)
	}
	return nil
}

// ValidateMCPResourceURL checks the canonical MCP resource URI: absolute
// http or https with a host, path /mcp, and no query, fragment or userinfo.
func ValidateMCPResourceURL(resource string) error {
	if resource == "" {
		return fmt.Errorf("resourceURL is required")
	}
	if strings.TrimSpace(resource) != resource {
		return fmt.Errorf("resourceURL %q must not have surrounding whitespace", resource)
	}
	u, err := url.Parse(resource)
	if err != nil {
		return fmt.Errorf("resourceURL %q is not a valid URL: %v", resource, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("resourceURL %q must be an absolute http or https URL", resource)
	}
	if u.Host == "" {
		return fmt.Errorf("resourceURL %q must have a host", resource)
	}
	if u.User != nil {
		return fmt.Errorf("resourceURL %q must not carry userinfo", resource)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("resourceURL %q must not have a query or fragment", resource)
	}
	if u.Path != "/mcp" || u.RawPath != "" {
		return fmt.Errorf("resourceURL %q must have path /mcp", resource)
	}
	return nil
}

// ValidateMCPHeaderKey checks the trusted team header name. Empty is allowed
// and means DefaultMCPHeaderKey.
func ValidateMCPHeaderKey(header string) error {
	if header == "" {
		return nil
	}
	if len(header) > maxFlowHeaderLen || !httpguts.ValidHeaderFieldName(header) {
		return fmt.Errorf("headerKey %q must be an HTTP header token of at most %d characters", header, maxFlowHeaderLen)
	}
	if IsCredentialHeader(header) {
		return fmt.Errorf("headerKey %q carries a credential", header)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateMCPAllowlists(allowlists []TeamModelAllowlist) error {
	seen := make(map[string]struct{}, len(allowlists))
	for i, entry := range allowlists {
		if strings.TrimSpace(entry.Team) == "" {
			return fmt.Errorf("policy.auth.allowlists[%d] has an empty team", i)
		}
		if entry.Team != strings.TrimSpace(entry.Team) {
			return fmt.Errorf("policy.auth.allowlists team %q has leading or trailing whitespace", entry.Team)
		}
		if _, dup := seen[entry.Team]; dup {
			return fmt.Errorf("policy.auth.allowlists has duplicate team %q", entry.Team)
		}
		seen[entry.Team] = struct{}{}
	}
	return nil
}

// validateMCP guards a hand-edited ConfigMap with an mcp block.
func (c *Config) validateMCP() error {
	m := c.MCP
	if m == nil {
		return nil
	}
	if err := ValidateMCPIssuer(m.Issuer); err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	if err := ValidateMCPResourceURL(m.ResourceURL); err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	if err := ValidateMCPHeaderKey(m.HeaderKey); err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	if tc := m.TeamClaim; tc != "" && strings.TrimSpace(tc) != tc {
		return fmt.Errorf("mcp: teamClaim %q must not have surrounding whitespace", tc)
	}
	if err := validateMCPAllowlists(m.Allowlists); err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	return nil
}

// Backend is one dispatch destination. The controller resolves an
// InferenceServiceRef to an in-cluster URL before writing the ConfigMap;
// the proxy only ever sees resolved addresses.
type Backend struct {
	Name string `json:"name"`

	// DisplayName is the user-facing model id published on /v1/models
	// and used by BackendNameMatch to resolve a request's model field.
	// When empty, Name is used for both purposes (current behavior).
	DisplayName string `json:"displayName,omitempty"`

	// ModelInfo is published on this backend's /v1/models entry. Nil
	// publishes the bare entry.
	ModelInfo *ModelInfo `json:"modelInfo,omitempty"`

	// ConcurrencyLimit is the requests one pod of the backend serves at once,
	// compiled from its InferenceService. Zero when unknown or the runtime
	// picks its own; the proxy then records no slot utilization.
	ConcurrencyLimit int32 `json:"concurrencyLimit,omitempty"`

	// Tier is "local" or "cloud". Used by the fail-closed gate: sensitive-
	// data rules cannot route to cloud-tier backends.
	Tier string `json:"tier"`

	// Address is the upstream base URL the proxy sends requests to. For
	// local backends this is the InferenceService cluster URL (e.g.
	// http://qwen3-coder.platform.svc.cluster.local:8080). For external
	// providers it is the provider base URL.
	Address string `json:"address"`

	// Endpoints are the per-pod base URLs the proxy balances requests
	// across when a backend declares endpoint resolution. When non-empty
	// they supersede Address for dispatch; Address remains the fallback
	// (the Service DNS) for a backend whose endpoint set is empty.
	Endpoints []string `json:"endpoints,omitempty"`

	// EndpointSource names the Service whose ready pods the proxy balances
	// across, for a backend that declares endpoint resolution. The proxy
	// watches the Service's EndpointSlices and keeps the set current; Address
	// stays the fallback while the set is empty or the watch has not synced.
	// When both are present, EndpointSource wins over Endpoints.
	EndpointSource *EndpointSource `json:"endpointSource,omitempty"`

	// Balancing selects how the proxy places requests across an
	// endpoint-resolution backend's pods. Nil keeps round-robin.
	Balancing *Balancing `json:"balancing,omitempty"`

	// Metrics names the engine metrics the proxy scrapes from each pod for
	// LoadAware placement. Set by the controller only for runtimes with a
	// known profile; without it, LoadAware uses in-flight counts alone.
	Metrics *MetricsProfile `json:"metrics,omitempty"`

	// Provider identifies the upstream API surface for external backends
	// ("anthropic", "openai", "litellm", etc.). Empty for local backends.
	Provider string `json:"provider,omitempty"`

	// Model is the upstream model identifier passed to the provider.
	// Empty for local backends (the request body carries the model name).
	Model string `json:"model,omitempty"`

	// ServedModel is the model identifier the upstream engine actually
	// serves. It is the backend's explicit ModelRouter backendModelID when one
	// is set, else the identifier the controller resolves: for vLLM and SGLang
	// backends their --served-model-name (by default the modelRef), for oMLX
	// backends the model-store directory basename, and for Ollama backends the
	// tag the executor pulls for the Model name (a mapped Model name is not a
	// tag Ollama resolves). Empty for other backends, where InferenceService is
	// the fallback.
	ServedModel string `json:"servedModel,omitempty"`

	// InferenceService is the name of the InferenceService this backend
	// resolves to. The proxy uses it to rewrite the outbound "model" field
	// when a request reaches this backend under a different client-facing
	// alias (a rule fall-through, an IfIdle skip) and ServedModel is empty;
	// llama.cpp ignores the field. Empty for external backends, which carry
	// Model instead.
	InferenceService string `json:"inferenceService,omitempty"`

	// Capabilities advertised by this backend (e.g. ["tools", "vision"]).
	// Rules can require capabilities to filter candidates.
	Capabilities []string `json:"capabilities,omitempty"`

	// Weight is this backend's share of a "weighted" rule's traffic. Nil
	// (absent) means 1, the CRD default. 0 drains the backend from weighted
	// rules: it takes no traffic from them, even when the rule's other
	// backends are all down, the Gateway API meaning of a zero weight. Other
	// strategies ignore it. Compiled from ModelRouter.spec.backends[].weight.
	Weight *int32 `json:"weight,omitempty"`

	// CredentialsEnv names an environment variable holding the bearer or
	// API key for this backend. The proxy reads the value at request time
	// and injects it into the upstream request as Authorization or
	// x-api-key, depending on Provider. Empty for local backends.
	CredentialsEnv string `json:"credentialsEnv,omitempty"`

	// Timeout caps how long the proxy waits for THIS backend to begin
	// sending response headers. Zero means "use the proxy default".
	// Compiled from ModelRouter.spec.backends[].timeout. Per-rule
	// timeouts (see Rule.Timeout) win over this.
	Timeout time.Duration `json:"timeout,omitempty"`

	// Pool is set when this backend's InferenceService is a member of a
	// ModelPool: N single-model services sharing one exclusive GPU slot.
	// When present and the proxy runs with activation enabled, the proxy
	// makes this member resident (scaling it up and draining the incumbent)
	// before dispatching. Nil for backends that are not pooled.
	Pool *BackendPool `json:"pool,omitempty"`

	// CostPerMillionTokens prices this backend's traffic for USD budget
	// accounting. Nil means the proxy cannot compute cost for this backend
	// and charges 0 USD against dollar budgets. Compiled from
	// ModelRouter.spec.backends[].costPerMillionTokens.
	CostPerMillionTokens *TokenCost `json:"costPerMillionTokens,omitempty"`

	// Hidden keeps a backend out of `/v1/models` without taking it out of
	// dispatch; the controller sets it for a backend spec.backendSelector
	// produced whose InferenceService is scaled to zero or suspended, never for
	// an explicit entry or a ModelPool member.
	Hidden bool `json:"hidden,omitempty"`

	// AdapterProbe names a runtime endpoint the proxy polls per pod to learn
	// which LoRA adapters it advertises (typically /v1/models). Set by the
	// controller only for endpoint-resolution LoadAware vLLM or SGLang
	// backends. Nil keeps base behavior: no adapter polling or adapter-aware
	// placement.
	AdapterProbe *AdapterProbe `json:"adapterProbe,omitempty"`
}

// AdapterProbe names the path the proxy polls on each pod to read the LoRA
// adapters it advertises.
type AdapterProbe struct {
	Path string `json:"path"`
}

// EndpointSource identifies the Service behind an endpoint-resolution backend.
type EndpointSource struct {
	Namespace string `json:"namespace"`
	Service   string `json:"service"`
	Port      int32  `json:"port"`
}

// Balancing modes.
const (
	BalancingRoundRobin = "RoundRobin"
	BalancingLoadAware  = "LoadAware"
)

// Bounds on Balancing.SessionIdleTimeout, mirroring the CRD's validation.
const (
	minSessionIdleTimeout = time.Minute
	maxSessionIdleTimeout = 24 * time.Hour
)

// Balancing is a backend's placement policy.
type Balancing struct {
	// Mode is RoundRobin (also when empty) or LoadAware.
	Mode string `json:"mode,omitempty"`
	// SessionHeaders name the request headers that identify a session, in
	// priority order; the first present with a non-empty value is the key.
	SessionHeaders []string `json:"sessionHeaders,omitempty"`
	// SessionIdleTimeout is how long a session's pod binding survives with
	// no request. 0 means the picker's default. A 0.10.7 controller also
	// writes maxLoadPercent; the field is no longer read and is ignored on
	// decode.
	SessionIdleTimeout time.Duration `json:"sessionIdleTimeout,omitempty"`
	// PrefixBlockBytes turns on prefix affinity: the prompt is hashed in
	// blocks of this many bytes, and pods that already hold a request's
	// leading blocks are preferred. 0 leaves it off.
	PrefixBlockBytes int `json:"prefixBlockBytes,omitempty"`
	// PrefixMaxBlocks bounds the blocks remembered per pod. 0 means
	// defaultPrefixMaxBlocks.
	PrefixMaxBlocks int `json:"prefixMaxBlocks,omitempty"`
}

// DefaultPrefixBlockBytes is the CRD's default prefixAffinity.blockBytes.
const DefaultPrefixBlockBytes = 1024

// Bounds on Balancing's prefix settings, mirroring the CRD's validation.
const (
	minPrefixBlockBytes    = 256
	maxPrefixBlockBytes    = 16384
	minPrefixMaxBlocks     = 1024
	maxPrefixMaxBlocks     = 262144
	defaultPrefixMaxBlocks = 16384
)

// HasLoadAware reports whether any backend balances LoadAware, so the proxy
// needs the prefill janitor.
func (c *Config) HasLoadAware() bool {
	for _, b := range c.Backends {
		if b.Balancing != nil && b.Balancing.Mode == BalancingLoadAware {
			return true
		}
	}
	return false
}

// HasSessionAffinity reports whether any LoadAware backend names session
// headers, so the proxy needs the session sweeper.
func (c *Config) HasSessionAffinity() bool {
	for _, b := range c.Backends {
		if b.Balancing != nil && b.Balancing.Mode == BalancingLoadAware && len(b.Balancing.SessionHeaders) > 0 {
			return true
		}
	}
	return false
}

// MetricsProfile names the engine gauges the proxy reads from each pod.
type MetricsProfile struct {
	Path    string `json:"path"`
	Running string `json:"running"`
	Waiting string `json:"waiting"`
	KVUsage string `json:"kvUsage,omitempty"`
}

// TokenCost prices prompt and completion tokens per million, in USD. The
// controller parses the CRD's decimal-string form into these floats.
type TokenCost struct {
	// PromptUSD is the cost per million prompt (input) tokens.
	PromptUSD float64 `json:"promptUSD,omitempty"`

	// CompletionUSD is the cost per million completion (output) tokens.
	CompletionUSD float64 `json:"completionUSD,omitempty"`
}

// ModelInfo is client-facing model metadata, compiled from
// ModelRouter.spec.backends[].modelInfo. The controller fills both modality
// lists, so the proxy publishes them as they are.
type ModelInfo struct {
	InputModalities  []string `json:"inputModalities,omitempty"`
	OutputModalities []string `json:"outputModalities,omitempty"`
	ContextLength    int64    `json:"contextLength,omitempty"`
}

// BackendPool carries the ModelPool membership a pooled backend belongs to.
// The controller compiles it from the ModelPool CR; the proxy uses it to
// activate the member on demand and to enforce the sticky, anti-thrash swap
// policy across the shared slot.
type BackendPool struct {
	// Name is the ModelPool name.
	Name string `json:"name"`

	// Namespace is the ModelPool (and member InferenceService) namespace.
	Namespace string `json:"namespace"`

	// Member is this backend's member InferenceService name within the pool.
	Member string `json:"member"`

	// Members lists every member InferenceService name in the pool. The proxy
	// uses it to seed which member is currently resident on a cold start.
	Members []string `json:"members,omitempty"`

	// Groups maps each ModelPool member group to its members, in declaration
	// order. The members of a group own the slot together, so the proxy serves
	// a request for any of them without a swap while the group is resident,
	// and a swap to the group activates and waits on all of them. Compiled from
	// ModelPool.spec.members[].group; empty when the pool has no groups.
	Groups map[string][]string `json:"groups,omitempty"`

	// ResidentSets lists the sets of units (members without a group, and
	// groups) that can be resident at the same time. A swap keeps the
	// residents that share a set with its target, so the proxy waits only for
	// the others to go idle, and serves a kept resident while the swap runs.
	// Compiled from ModelPool.spec.residentSets; empty when the pool has none,
	// which keeps one unit resident at a time.
	ResidentSets [][]string `json:"residentSets,omitempty"`

	// SwapBudget bounds how long the proxy holds a cross-model request open
	// while it drains the incumbent and cold-loads this member, decoupled from
	// the response-header (generation) timeout so a slow cold load does not
	// force operators to inflate the generation cap. Compiled from
	// ModelPool.spec.swapBudget. Zero means fall back to the dispatch default.
	SwapBudget time.Duration `json:"swapBudget,omitempty"`

	// SwapDelay is how long a cross-model request must wait before it may
	// start a swap away from an idle resident member, so a client that gives
	// up sooner never unloads it. Compiled from ModelPool.spec.swapDelay. Zero
	// means no delay.
	SwapDelay time.Duration `json:"swapDelay,omitempty"`

	// Services maps each member InferenceService name to the Service in
	// front of it, whose EndpointSlices tell the proxy the member is
	// routable (#2647).
	Services map[string]string `json:"services,omitempty"`
}

// MemberService names the Service in front of member.
func (p *BackendPool) MemberService(member string) string {
	if s, ok := p.Services[member]; ok {
		return s
	}
	// A controller older than Services sends none; it names the Service after
	// the InferenceService with dots replaced, as its sanitizeDNSName does.
	return strings.ReplaceAll(member, ".", "-")
}

// Rule pairs a Match expression with a Route action.
type Rule struct {
	Name  string    `json:"name"`
	Match RuleMatch `json:"match,omitempty"`
	Route RuleRoute `json:"route"`

	// FailClosed, when true, rejects the request with HTTP 503 if no
	// backend in Route.Backends is healthy or eligible. The regulated-
	// data gate that prevents fallback to cloud on local outage.
	FailClosed bool `json:"failClosed,omitempty"`

	// Timeout caps how long the proxy waits for the upstream to begin
	// sending response headers on dispatches matched by this rule.
	// Zero means "fall back to backend.Timeout, then proxy default".
	// Compiled from ModelRouter.spec.rules[].timeout. Per-rule timeout
	// is the strictest level of override (wins over backend + proxy
	// default) so platform policy (eg PII fail-fast) can't be defeated
	// by a generous backend-level timeout.
	Timeout time.Duration `json:"timeout,omitempty"`

	// Priority assigns a flow-control priority tier to requests this rule
	// matches. Empty means unset. Compiled from
	// ModelRouter.spec.rules[].priority.
	Priority string `json:"priority,omitempty"`
}

// RuleMatch declares the conditions under which a Rule fires. All declared
// fields are ANDed. Empty fields are not considered.
type RuleMatch struct {
	// DataClassification matches when the request's classification (from
	// header, see Policy.Classification) is one of these values.
	DataClassification []string `json:"dataClassification,omitempty"`

	// TaskComplexity matches when the inbound x-llmkube-task-complexity
	// header equals this value.
	TaskComplexity string `json:"taskComplexity,omitempty"`

	// RequiredCapabilities filters Route.Backends to those advertising
	// every listed capability. The rule matches when at least one backend
	// qualifies, and every strategy dispatches only to the ones that do.
	RequiredCapabilities []string `json:"requiredCapabilities,omitempty"`

	// Headers performs exact-match equality on inbound headers.
	Headers map[string]string `json:"headers,omitempty"`

	// Models matches against the OpenAI "model" field in the request
	// body. Glob patterns are supported (e.g. "qwen3-*").
	Models []string `json:"models,omitempty"`
}

// RuleRoute names the backends a matched rule dispatches to and how.
type RuleRoute struct {
	Backends []string `json:"backends"`

	// Strategy is "primary-fallback" (default), "weighted", or "shadow".
	// primary-fallback tries Backends in declared order. weighted draws a
	// backend per request in proportion to Backend.Weight among the ones
	// that can serve now, and on a failure fails over to another drawn the
	// same way (see weightedOrder). shadow serves the client exactly as
	// primary-fallback does and mirrors each request to the backends after
	// the one that served it (see Proxy.mirror).
	Strategy string `json:"strategy,omitempty"`

	// PoolActivation is "Wait" (default), "IfIdle", or "AnyLoaded". Under
	// IfIdle a pooled backend whose incumbent is busy is skipped rather than
	// held, so the dispatch loop falls through to the next backend in
	// Backends. Under AnyLoaded a pooled backend whose member is not
	// resident is skipped while another listed member is resident, and a
	// load runs only when none of the rule's backends is resident. Compiled
	// from ModelRouter.spec.rules[].route.poolActivation.
	PoolActivation string `json:"poolActivation,omitempty"`
}

// Pool activation modes for RuleRoute.PoolActivation. See the CRD field
// documentation for the semantics of each.
const (
	PoolActivationWait      = "Wait"
	PoolActivationIfIdle    = "IfIdle"
	PoolActivationAnyLoaded = "AnyLoaded"
)

// Budget scope kinds. These mirror the ModelRouterBudgetSpec.Scope enum and
// decide how the proxy resolves a request into scope keys.
const (
	BudgetScopeRouter = "router"
	BudgetScopeRule   = "rule"
	BudgetScopeTeam   = "team"
)

// DefaultTeamHeaderKey is the request header carrying the team identifier
// for a team-scoped budget when Budget.HeaderKey is unset. Mirrors the CRD
// default.
const DefaultTeamHeaderKey = "x-llmkube-team"

// Policy holds cross-cutting controls.
type Policy struct {
	Classification ClassificationPolicy `json:"classification"`
	AuditLog       AuditLogPolicy       `json:"auditLog"`

	// Budgets are the compiled caps the proxy enforces synchronously in the
	// request path. Empty means no budget enforcement. Compiled from
	// ModelRouter.spec.policy.budgets.
	Budgets []Budget `json:"budgets,omitempty"`

	// FlowControl is the compiled request-level admission policy. Nil
	// disables flow control entirely, preserving base behavior. Compiled
	// from ModelRouter.spec.policy.flowControl.
	FlowControl *FlowControl `json:"flowControl,omitempty"`
}

// FlowControl is the compiled request-level flow-control policy. The
// controller produces this from ModelRouter.spec.policy.flowControl; nil
// disables flow control.
type FlowControl struct {
	// DefaultPriority is the tier for requests no rule or configured
	// header classifies. Empty means DefaultFlowPriority.
	DefaultPriority string `json:"defaultPriority,omitempty"`

	// PriorityHeader names the request header whose value is a priority
	// tier, honoured because the operator explicitly opted in. Empty means
	// no header is trusted for priority.
	PriorityHeader string `json:"priorityHeader,omitempty"`

	// TenantHeader names the request header carrying the fair-share tenant
	// identifier. Empty means DefaultTeamHeaderKey.
	TenantHeader string `json:"tenantHeader,omitempty"`

	// MaxWait is the queue wait budget for tiers without an override.
	MaxWait time.Duration `json:"maxWait,omitempty"`

	// Tiers override MaxWait per priority tier.
	Tiers []FlowTier `json:"tiers,omitempty"`

	// Backends bounds concurrency and queue depth. A backend not listed
	// bypasses flow control.
	Backends []FlowBackend `json:"backends,omitempty"`
}

// FlowTier overrides the queue wait budget for one priority tier.
type FlowTier struct {
	Name    string        `json:"name"`
	MaxWait time.Duration `json:"maxWait,omitempty"`
}

// FlowBackend bounds one backend's concurrent dispatches and queue depth.
type FlowBackend struct {
	Name          string `json:"name"`
	MaxConcurrent int32  `json:"maxConcurrent"`
	MaxQueueDepth int32  `json:"maxQueueDepth,omitempty"`
}

// defaultPriority returns the effective default priority tier.
func (f *FlowControl) defaultPriority() string {
	if p := strings.ToLower(strings.TrimSpace(f.DefaultPriority)); IsFlowPriority(p) {
		return p
	}
	return DefaultFlowPriority
}

// priorityHeader returns the configured trusted priority header, or "" when
// no header is trusted for priority.
func (f *FlowControl) priorityHeader() string {
	return strings.TrimSpace(f.PriorityHeader)
}

// tenantHeader returns the configured fair-share tenant header, or the
// budget team default when unset.
func (f *FlowControl) tenantHeader() string {
	if h := strings.TrimSpace(f.TenantHeader); h != "" {
		return h
	}
	return DefaultTeamHeaderKey
}

// waitFor returns the queue wait budget for the named priority tier: the
// tier's configured override when present, else MaxWait. A tier entry whose
// MaxWait is zero inherits MaxWait.
func (f *FlowControl) waitFor(priority string) time.Duration {
	for _, t := range f.Tiers {
		if strings.EqualFold(strings.TrimSpace(t.Name), priority) {
			if t.MaxWait != 0 {
				return t.MaxWait
			}
			return f.MaxWait
		}
	}
	return f.MaxWait
}

// Budget is one compiled cap over a rolling window. The proxy enforces it
// in the request path: a request whose resolved scope keys exhaust any cap
// is rejected with HTTP 429 before dispatch.
type Budget struct {
	// Name identifies this budget for metrics and audit logs.
	Name string `json:"name"`

	// Scope is "router", "rule", or "team".
	Scope string `json:"scope"`

	// RuleName names the rule a rule-scoped budget caps. Only set for
	// Scope=rule.
	RuleName string `json:"ruleName,omitempty"`

	// HeaderKey names the request header carrying the team identifier for a
	// team-scoped budget. The proxy resolves it per request into a concrete
	// "team:<headerKey>:<value>" scope key. Defaults to
	// DefaultTeamHeaderKey when empty.
	HeaderKey string `json:"headerKey,omitempty"`

	// Window is the rolling window over which the cap is evaluated.
	Window time.Duration `json:"window"`

	// MaxTokens caps total tokens (prompt + completion) over the window.
	// Zero means no token cap.
	MaxTokens int64 `json:"maxTokens,omitempty"`

	// MaxUSD caps total estimated cost in USD over the window. Zero means no
	// USD cap.
	MaxUSD float64 `json:"maxUSD,omitempty"`
}

// Classification modes accepted by policy.classification.mode.
const (
	classificationModeHeaderOnly = "header-only"
	classificationModeDetector   = "detector"
	classificationModeHybrid     = "hybrid"
)

// Guardrails timeout defaults and bounds. The controller applies the same
// bounds; Config.Validate guards a hand-edited ConfigMap.
const (
	DefaultGuardrailsTimeout = 2 * time.Second
	MinGuardrailsTimeout     = 100 * time.Millisecond
	MaxGuardrailsTimeout     = 30 * time.Second
)

// ClassificationPolicy configures how the proxy determines the
// classification of an inbound request. "header-only" (or empty Mode) reads
// only the header; "detector" ignores the header and classifies request
// content; "hybrid" prefers a sensitive header and otherwise or by elevation
// uses request content. Guardrails is allowed only with detector or hybrid.
type ClassificationPolicy struct {
	Mode       string      `json:"mode"`
	HeaderKey  string      `json:"headerKey,omitempty"`
	Sensitive  []string    `json:"sensitiveClassifications,omitempty"`
	Guardrails *Guardrails `json:"guardrails,omitempty"`
}

// Guardrails configures the external gRPC classification callout. The
// controller compiles it from ModelRouter.spec.policy.classification.guardrails.
type Guardrails struct {
	Address string        `json:"address"`
	Timeout time.Duration `json:"timeout,omitempty"`
}

// TimeoutOrDefault returns the configured call timeout or the default.
func (g *Guardrails) TimeoutOrDefault() time.Duration {
	if g == nil || g.Timeout <= 0 {
		return DefaultGuardrailsTimeout
	}
	return g.Timeout
}

// ValidateGuardrailsAddress checks that address is a host:port target.
func ValidateGuardrailsAddress(address string) error {
	if address == "" || strings.TrimSpace(address) != address ||
		strings.ContainsAny(address, " \t\r\n/") {
		return fmt.Errorf("address %q must be host:port", address)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || port == "" {
		return fmt.Errorf("address %q must be host:port", address)
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return fmt.Errorf("address %q has invalid port", address)
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("address %q has invalid port", address)
	}
	return nil
}

// ValidateGuardrailsTimeout checks timeout; zero means the default.
func ValidateGuardrailsTimeout(timeout time.Duration) error {
	if timeout == 0 {
		return nil
	}
	if timeout < MinGuardrailsTimeout || timeout > MaxGuardrailsTimeout {
		return fmt.Errorf("timeout %s must be between %s and %s", timeout, MinGuardrailsTimeout, MaxGuardrailsTimeout)
	}
	return nil
}

// AuditLogPolicy configures audit log emission. The proxy always emits
// one structured log line per routing decision; this configures the sink
// and the opt-in client attribution on that line.
type AuditLogPolicy struct {
	Sink               string   `json:"sink"`
	FilePath           string   `json:"filePath,omitempty"`
	IncludeRequestBody bool     `json:"includeRequestBody,omitempty"`
	LogClientAddress   bool     `json:"logClientAddress,omitempty"`
	TrustedProxyCIDRs  []string `json:"trustedProxyCIDRs,omitempty"`
	CallerHeader       string   `json:"callerHeader,omitempty"`
}

// LoadConfig reads and parses a router-proxy config from path. The proxy
// reads its config once at startup; hot-reload via file-watcher lands in
// a follow-up (the controller already triggers a pod rollout when the
// ConfigMap changes, so for the MVP a restart is sufficient).
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path comes from a flag, not user input
	if err != nil {
		return nil, fmt.Errorf("read router config %s: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse router config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid router config %s: %w", path, err)
	}
	return &cfg, nil
}

// Validate performs runtime sanity checks beyond what the controller's
// static validation enforces. The controller validates the CRD; this
// catches drift between controller and proxy (e.g. a manually edited
// ConfigMap on a debugging cluster) and protects the dispatch loop from
// surprises.
func (c *Config) Validate() error {
	if len(c.Backends) == 0 {
		return fmt.Errorf("backends must be non-empty")
	}
	names := make(map[string]bool, len(c.Backends))
	for i, b := range c.Backends {
		if b.Name == "" {
			return fmt.Errorf("backends[%d]: name is required", i)
		}
		if names[b.Name] {
			return fmt.Errorf("backends[%d]: duplicate name %q", i, b.Name)
		}
		names[b.Name] = true
		if b.Tier != "local" && b.Tier != "cloud" {
			return fmt.Errorf("backends[%d] %s: tier must be local or cloud, got %q", i, b.Name, b.Tier)
		}
		if b.Address == "" && len(b.Endpoints) == 0 {
			return fmt.Errorf("backends[%d] %s: address is required", i, b.Name)
		}
		if s := b.EndpointSource; s != nil && (s.Namespace == "" || s.Service == "" || s.Port <= 0) {
			return fmt.Errorf("backends[%d] %s: endpointSource needs namespace, service and a positive port", i, b.Name)
		}
		if err := validateBalancing(i, b); err != nil {
			return err
		}
		if b.Weight != nil && *b.Weight < 0 {
			return fmt.Errorf("backends[%d] %s: weight must not be negative, got %d", i, b.Name, *b.Weight)
		}
	}
	if c.DefaultRoute != "" && !names[c.DefaultRoute] {
		return fmt.Errorf("defaultRoute %q %w", c.DefaultRoute, ErrUnknownBackend)
	}
	switch c.DefaultRouteStrategy {
	case "", DefaultRouteStrategyStatic, DefaultRouteStrategyBackendNameMatch:
	default:
		return fmt.Errorf("defaultRouteStrategy %q must be %q or %q",
			c.DefaultRouteStrategy, DefaultRouteStrategyStatic, DefaultRouteStrategyBackendNameMatch)
	}
	ruleNames := make(map[string]bool, len(c.Rules))
	for i, r := range c.Rules {
		if r.Name == "" {
			return fmt.Errorf("rules[%d]: name is required", i)
		}
		ruleNames[r.Name] = true
		if len(r.Route.Backends) == 0 {
			return fmt.Errorf("rules[%d] %s: route.backends must be non-empty", i, r.Name)
		}
		for j, name := range r.Route.Backends {
			if !names[name] {
				return fmt.Errorf("rules[%d] %s: route.backends[%d] %q %w",
					i, r.Name, j, name, ErrUnknownBackend)
			}
		}
		switch r.Route.PoolActivation {
		case "", PoolActivationWait, PoolActivationIfIdle, PoolActivationAnyLoaded:
		default:
			return fmt.Errorf("rules[%d] %s: route.poolActivation %q must be %q, %q or %q",
				i, r.Name, r.Route.PoolActivation, PoolActivationWait, PoolActivationIfIdle, PoolActivationAnyLoaded)
		}
		if err := c.validateRuleStrategy(i, &c.Rules[i]); err != nil {
			return err
		}
	}
	if err := c.validateClassification(); err != nil {
		return err
	}
	if err := c.Policy.AuditLog.validate(); err != nil {
		return err
	}
	if err := c.validateBudgets(ruleNames); err != nil {
		return err
	}
	if err := c.validateMCP(); err != nil {
		return err
	}
	return c.validateFlowControl()
}

// validateClassification accepts the implemented classification modes and
// validates guardrails only in modes that consult it. The controller applies
// the same checks at admission; this guards a hand-edited ConfigMap.
func (c *Config) validateClassification() error {
	mode := c.Policy.Classification.Mode
	switch mode {
	case "", classificationModeHeaderOnly:
		if c.Policy.Classification.Guardrails != nil {
			return fmt.Errorf("policy.classification.guardrails requires policy.classification.mode %q or %q",
				classificationModeDetector, classificationModeHybrid)
		}
		return nil
	case classificationModeDetector, classificationModeHybrid:
		g := c.Policy.Classification.Guardrails
		if g == nil {
			return nil
		}
		if err := ValidateGuardrailsAddress(g.Address); err != nil {
			return fmt.Errorf("policy.classification.guardrails: %w", err)
		}
		if err := ValidateGuardrailsTimeout(g.Timeout); err != nil {
			return fmt.Errorf("policy.classification.guardrails: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("policy.classification.mode %q must be %q, %q or %q",
			mode, classificationModeHeaderOnly, classificationModeDetector, classificationModeHybrid)
	}
}

// validateRuleStrategy checks a rule's route.strategy, and a weighted rule's
// backends (see validateWeightedRule).
func (c *Config) validateRuleStrategy(i int, r *Rule) error {
	switch r.Route.Strategy {
	case "", strategyPrimaryFallback:
		return nil
	case strategyShadow:
		return c.validateShadowRule(i, r)
	case strategyWeighted:
		byName := make(map[string]*Backend, len(c.Backends))
		for j := range c.Backends {
			byName[c.Backends[j].Name] = &c.Backends[j]
		}
		return validateWeightedRule(i, r, byName)
	default:
		return fmt.Errorf("rules[%d] %s: route.strategy %q must be %q, %q or %q",
			i, r.Name, r.Route.Strategy, strategyPrimaryFallback, strategyWeighted, strategyShadow)
	}
}

// validateShadowRule checks a shadow rule: it needs a backend to serve and at
// least one to mirror to, and no backend it mirrors to (any but the first) may
// be a ModelPool member. A copy to a pool member would have to make it
// resident, draining the member that serves clients from the pool's single GPU
// slot, and a mirror must never change what serves clients.
func (c *Config) validateShadowRule(i int, r *Rule) error {
	if len(r.Route.Backends) < 2 {
		return fmt.Errorf("rules[%d] %s: strategy shadow needs at least two backends: the first serves, the rest receive copies", i, r.Name)
	}
	for _, name := range r.Route.Backends[1:] {
		if b := c.BackendByName(name); b != nil && b.Pool != nil {
			return fmt.Errorf("rules[%d] %s: strategy shadow cannot mirror to backend %q, a member of ModelPool %s/%s;"+
				" list a pooled backend first or use another strategy", i, r.Name, name, b.Pool.Namespace, b.Pool.Name)
		}
	}
	return nil
}

// validate checks the client attribution settings. The controller rejects
// the same values at admission; this guards a config written by hand.
func (a AuditLogPolicy) validate() error {
	if _, err := ParseTrustedProxies(a.TrustedProxyCIDRs); err != nil {
		return fmt.Errorf("policy.auditLog.%w", err)
	}
	if IsCredentialHeader(a.CallerHeader) {
		return fmt.Errorf("policy.auditLog.callerHeader %q carries a credential and must not be logged", a.CallerHeader)
	}
	return nil
}

// validateBalancing checks a backend's balancing and metrics-profile settings.
// maxSessionHeaderNameLen matches the CRD's items MaxLength on
// sessionAffinity.headers.
const maxSessionHeaderNameLen = 256

func validateBalancing(i int, b Backend) error {
	if bal := b.Balancing; bal != nil {
		switch bal.Mode {
		case "", BalancingRoundRobin, BalancingLoadAware:
		default:
			return fmt.Errorf("backends[%d] %s: balancing mode %q must be %s or %s", i, b.Name, bal.Mode, BalancingRoundRobin, BalancingLoadAware)
		}
		if t := bal.SessionIdleTimeout; t != 0 && (t < minSessionIdleTimeout || t > maxSessionIdleTimeout) {
			return fmt.Errorf("backends[%d] %s: balancing sessionIdleTimeout %s must be between %s and %s",
				i, b.Name, t, minSessionIdleTimeout, maxSessionIdleTimeout)
		}
		if n := bal.PrefixBlockBytes; n != 0 && (n < minPrefixBlockBytes || n > maxPrefixBlockBytes) {
			return fmt.Errorf("backends[%d] %s: balancing prefixBlockBytes %d must be between %d and %d",
				i, b.Name, n, minPrefixBlockBytes, maxPrefixBlockBytes)
		}
		if n := bal.PrefixMaxBlocks; n != 0 && (n < minPrefixMaxBlocks || n > maxPrefixMaxBlocks) {
			return fmt.Errorf("backends[%d] %s: balancing prefixMaxBlocks %d must be between %d and %d",
				i, b.Name, n, minPrefixMaxBlocks, maxPrefixMaxBlocks)
		}
		for _, h := range bal.SessionHeaders {
			// Mirrors the CRD's items pattern and length bound: an RFC 7230
			// token, so surrounding whitespace or a stray character fails
			// here rather than never matching a request header.
			if len(h) > maxSessionHeaderNameLen || !httpguts.ValidHeaderFieldName(h) {
				return fmt.Errorf("backends[%d] %s: balancing session header name %q must be an HTTP header token of at most %d characters",
					i, b.Name, h, maxSessionHeaderNameLen)
			}
		}
	}
	if m := b.Metrics; m != nil && (m.Path == "" || m.Running == "" || m.Waiting == "") {
		return fmt.Errorf("backends[%d] %s: metrics profile needs path, running and waiting", i, b.Name)
	}
	return nil
}

// validateBudgets mirrors the controller's validateBudgets so a hand-edited
// ConfigMap fails loudly here rather than silently under-enforcing at request
// time. A maxUSD budget also requires every backend to declare usable pricing,
// because an unpriced backend charges 0 USD and would never trip the cap.
func (c *Config) validateBudgets(ruleNames map[string]bool) error {
	budgetNames := make(map[string]bool, len(c.Policy.Budgets))
	for i, b := range c.Policy.Budgets {
		if b.Name == "" {
			return fmt.Errorf("policy.budgets[%d]: name is required", i)
		}
		if budgetNames[b.Name] {
			return fmt.Errorf("policy.budgets[%d]: duplicate name %q", i, b.Name)
		}
		budgetNames[b.Name] = true
		switch b.Scope {
		case BudgetScopeRouter, BudgetScopeTeam:
		case BudgetScopeRule:
			if b.RuleName == "" {
				return fmt.Errorf("policy.budgets[%d] %s: ruleName is required when scope=rule", i, b.Name)
			}
			if !ruleNames[b.RuleName] {
				return fmt.Errorf("policy.budgets[%d] %s: ruleName %q does not name an existing rule",
					i, b.Name, b.RuleName)
			}
		default:
			return fmt.Errorf("policy.budgets[%d] %s: scope must be %q, %q, or %q, got %q",
				i, b.Name, BudgetScopeRouter, BudgetScopeRule, BudgetScopeTeam, b.Scope)
		}
		if b.Window <= 0 {
			return fmt.Errorf("policy.budgets[%d] %s: window must be positive", i, b.Name)
		}
		if b.MaxTokens <= 0 && b.MaxUSD <= 0 {
			return fmt.Errorf("policy.budgets[%d] %s: must set at least one of maxTokens or maxUSD", i, b.Name)
		}
		if b.MaxUSD > 0 {
			for j := range c.Backends {
				if !c.Backends[j].pricesTokens() {
					return fmt.Errorf("backends[%d] %s: costPerMillionTokens is required when any budget sets maxUSD",
						j, c.Backends[j].Name)
				}
			}
		}
	}
	return nil
}

// validateFlowControl mirrors the controller's flow-control validation so a
// hand-edited ConfigMap fails loudly here rather than silently under-enforcing
// at request time. Without policy.flowControl no rule may set a priority;
// with it, tiers, headers, wait bounds and backend references must be valid.
func (c *Config) validateFlowControl() error {
	fc := c.Policy.FlowControl
	if fc == nil {
		for i, r := range c.Rules {
			if r.Priority != "" {
				return fmt.Errorf("rules[%d] %s: priority requires policy.flowControl", i, r.Name)
			}
		}
		return nil
	}
	validTiers := strings.Join(flowPriorityOrder[:], ", ")
	for i, r := range c.Rules {
		if r.Priority != "" && !IsFlowPriority(r.Priority) {
			return fmt.Errorf("rules[%d] %s: priority %q must be one of %s", i, r.Name, r.Priority, validTiers)
		}
	}
	if dp := fc.DefaultPriority; dp != "" && !IsFlowPriority(dp) {
		return fmt.Errorf("policy.flowControl.defaultPriority %q must be one of %s", dp, validTiers)
	}
	for _, h := range []struct{ field, value string }{
		{"priorityHeader", fc.PriorityHeader},
		{"tenantHeader", fc.TenantHeader},
	} {
		if h.value == "" {
			continue
		}
		if len(h.value) > maxFlowHeaderLen || !httpguts.ValidHeaderFieldName(h.value) {
			return fmt.Errorf("policy.flowControl.%s %q must be an HTTP header token of at most %d characters",
				h.field, h.value, maxFlowHeaderLen)
		}
		if IsCredentialHeader(h.value) {
			return fmt.Errorf("policy.flowControl.%s %q carries a credential", h.field, h.value)
		}
	}
	if fc.MaxWait < minFlowWait || fc.MaxWait > maxFlowWait {
		return fmt.Errorf("policy.flowControl.maxWait %s must be between %s and %s",
			fc.MaxWait, minFlowWait, maxFlowWait)
	}
	seenTiers := make(map[string]bool, len(fc.Tiers))
	for i, t := range fc.Tiers {
		name := strings.ToLower(strings.TrimSpace(t.Name))
		if !IsFlowPriority(name) {
			return fmt.Errorf("policy.flowControl.tiers[%d]: name %q must be one of %s", i, t.Name, validTiers)
		}
		if seenTiers[name] {
			return fmt.Errorf("policy.flowControl.tiers[%d]: duplicate tier %q", i, name)
		}
		seenTiers[name] = true
		if t.MaxWait != 0 && (t.MaxWait < minFlowWait || t.MaxWait > maxFlowWait) {
			return fmt.Errorf("policy.flowControl.tiers[%d] %s: maxWait %s must be between %s and %s",
				i, name, t.MaxWait, minFlowWait, maxFlowWait)
		}
	}
	if len(fc.Backends) == 0 {
		return fmt.Errorf("policy.flowControl.backends must be non-empty")
	}
	seenBackends := make(map[string]bool, len(fc.Backends))
	for i, fb := range fc.Backends {
		if fb.Name == "" {
			return fmt.Errorf("policy.flowControl.backends[%d]: name is required", i)
		}
		if seenBackends[fb.Name] {
			return fmt.Errorf("policy.flowControl.backends[%d]: duplicate backend %q", i, fb.Name)
		}
		seenBackends[fb.Name] = true
		if c.BackendByName(fb.Name) == nil {
			return fmt.Errorf("policy.flowControl.backends[%d] %q %w", i, fb.Name, ErrUnknownBackend)
		}
		if fb.MaxConcurrent < 1 {
			return fmt.Errorf("policy.flowControl.backends[%d] %s: maxConcurrent must be at least 1", i, fb.Name)
		}
		if fb.MaxQueueDepth < 0 {
			return fmt.Errorf("policy.flowControl.backends[%d] %s: maxQueueDepth must not be negative, got %d",
				i, fb.Name, fb.MaxQueueDepth)
		}
	}
	return nil
}

// pricesTokens reports whether this backend's declared pricing can charge a
// nonzero USD amount. A nil cost, or one whose prompt and completion rates
// are both zero, prices every request at zero and cannot feed a maxUSD
// budget.
func (b *Backend) pricesTokens() bool {
	return b.CostPerMillionTokens != nil &&
		(b.CostPerMillionTokens.PromptUSD > 0 || b.CostPerMillionTokens.CompletionUSD > 0)
}

// BackendByName returns the backend with the given name, or nil. The
// dispatch loop uses this on every request, so it does a linear scan
// against typical config sizes (10s of backends). Switch to a map cache
// if profiles ever show it matters.
func (c *Config) BackendByName(name string) *Backend {
	for i := range c.Backends {
		if c.Backends[i].Name == name {
			return &c.Backends[i]
		}
	}
	return nil
}

// SensitiveSet returns the set of classification values that trigger the
// fail-closed gate. Defaults to {pii, phi}; overridable via policy.
func (c *Config) SensitiveSet() map[string]bool {
	out := make(map[string]bool, 2)
	if len(c.Policy.Classification.Sensitive) > 0 {
		for _, s := range c.Policy.Classification.Sensitive {
			out[s] = true
		}
		return out
	}
	out["pii"] = true
	out["phi"] = true
	return out
}

// classificationMetricLabel bounds the classification label on the
// classified-requests metric. Unknown client-supplied header values collapse
// to "other"; configured sensitive values, rule-declared values, and built-in
// detector labels stay literal.
func (c *Config) classificationMetricLabel(value string) string {
	if value == "" {
		return ""
	}
	if value == detectorClassificationPII || value == detectorClassificationPHI {
		return value
	}
	for _, s := range c.Policy.Classification.Sensitive {
		if value == s {
			return value
		}
	}
	for _, r := range c.Rules {
		for _, s := range r.Match.DataClassification {
			if value == s {
				return value
			}
		}
	}
	return "other"
}

// ClassificationHeader returns the request header name carrying the
// classification, defaulting to x-llmkube-classification.
func (c *Config) ClassificationHeader() string {
	if h := strings.TrimSpace(c.Policy.Classification.HeaderKey); h != "" {
		return h
	}
	return "x-llmkube-classification"
}
