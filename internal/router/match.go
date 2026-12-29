/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package router

import (
	"path"
	"strings"
)

// RequestFeatures captures everything a Rule can match against. The proxy
// extracts this once per request and feeds it through the matcher loop.
type RequestFeatures struct {
	// Model is the OpenAI "model" field from the request body. Empty if
	// the body omitted it (we still try to match other rule fields).
	Model string

	// Classification is the resolved data classification of the request.
	// Resolved by the proxy before the matcher runs from the configured
	// header in header-only mode, or from request content and guardrails in
	// detector and hybrid modes.
	Classification string

	// ClassificationSource is the origin of Classification in detector and
	// hybrid modes: "header", "detector" or "guardrails". Empty in
	// header-only mode so audit lines and metrics stay unchanged there.
	ClassificationSource string

	// ClassificationConfidence is the classifier confidence score when the
	// source scored one (detector or guardrails). ClassificationScored
	// distinguishes a zero score from an unscored header classification.
	ClassificationConfidence float64
	ClassificationScored     bool

	// TaskComplexity is the inbound x-llmkube-task-complexity hint.
	TaskComplexity string

	// Headers is the inbound HTTP header map (canonicalized lower-case
	// keys for case-insensitive matching).
	Headers map[string]string

	// ClientAddr and Caller are for the audit line only, and set only when
	// policy.auditLog asks for them: the resolved client address, and the
	// configured caller header's sanitized value. Rules never match on them.
	ClientAddr string
	Caller     string

	// mcpMetricClassification bounds the classification label of
	// llmkube_router_requests_total for MCP tool calls; audit keeps
	// Classification raw.
	mcpMetricClassification string
}

// MatchResult records the outcome of evaluating the rule set for one
// request. If no rule matched and Config.DefaultRoute is set, the proxy
// dispatches to the default backend with Rule == nil and Strategy ==
// "primary-fallback" semantics.
type MatchResult struct {
	// Rule is the matched rule, or nil if no rule matched (in which case
	// DefaultRoute applies).
	Rule *Rule

	// Backends is the ordered list of backend names this request may be
	// dispatched to. Derived from the matched rule's Route.Backends, or
	// from Config.DefaultRoute if no rule matched.
	Backends []string

	// Strategy is the dispatch strategy ("primary-fallback", "weighted",
	// "shadow"). Defaults to "primary-fallback" when omitted.
	Strategy string

	// FailClosed is true when a matched fail-closed rule rejects the
	// request rather than falling through if no backend is healthy.
	FailClosed bool

	// PoolActivation is the matched rule's Route.PoolActivation, or empty
	// (Wait) when no rule matched. It tells the dispatch loop whether a
	// pooled backend is held, skipped when its incumbent is busy, or served
	// only when a listed member is resident.
	PoolActivation string
}

// Matcher pre-computes lookups over a Config so the per-request hot path
// is allocation-free. Construct once at startup, reuse across requests.
type Matcher struct {
	cfg            *Config
	backendsByName map[string]*Backend
}

// NewMatcher returns a Matcher bound to the given config. The matcher
// holds a pointer to the config and assumes it is immutable; rebuild on
// config reload.
func NewMatcher(cfg *Config) *Matcher {
	byName := make(map[string]*Backend, len(cfg.Backends))
	for i := range cfg.Backends {
		byName[cfg.Backends[i].Name] = &cfg.Backends[i]
	}
	return &Matcher{cfg: cfg, backendsByName: byName}
}

// publishedID returns the user-facing model id for a backend: DisplayName
// when set, otherwise Name. This is the identifier published on /v1/models
// and used by BackendNameMatch to resolve a request's model field.
func publishedID(b *Backend) string {
	if b.DisplayName != "" {
		return b.DisplayName
	}
	return b.Name
}

// Match evaluates the rule set against the request features and returns
// the routing decision. If no rule matches, the fallback depends on
// DefaultRouteStrategy: BackendNameMatch first tries to resolve the request
// model to a backend's published id (DisplayName, else Name), then both
// strategies fall back to DefaultRoute.
// If nothing resolves, returns a MatchResult with nil Backends, which the
// proxy translates to HTTP 503.
func (m *Matcher) Match(features *RequestFeatures) MatchResult {
	for i := range m.cfg.Rules {
		rule := &m.cfg.Rules[i]
		if !m.ruleMatches(rule, features) {
			continue
		}
		return MatchResult{
			Rule:           rule,
			Backends:       rule.Route.Backends,
			Strategy:       strategyOrDefault(rule.Route.Strategy),
			FailClosed:     rule.FailClosed,
			PoolActivation: rule.Route.PoolActivation,
		}
	}

	// No rule matched. Under BackendNameMatch, try to address a backend
	// directly by its published id (DisplayName or Name) using the
	// request model before falling back to DefaultRoute. The lookup is
	// against the published id, never the upstream provider Model.
	if m.cfg.DefaultRouteStrategy == DefaultRouteStrategyBackendNameMatch && features.Model != "" {
		if b := m.backendByPublishedID(features.Model); b != nil {
			return MatchResult{
				Backends: []string{b.Name},
				Strategy: strategyPrimaryFallback,
			}
		}
	}

	if m.cfg.DefaultRoute != "" {
		return MatchResult{
			Backends: []string{m.cfg.DefaultRoute},
			Strategy: strategyPrimaryFallback,
		}
	}
	return MatchResult{}
}

// BackendByName proxies to Config.BackendByName but uses the cached map
// so the per-request lookup is O(1).
func (m *Matcher) BackendByName(name string) *Backend {
	return m.backendsByName[name]
}

// backendByPublishedID returns the backend whose published id (DisplayName
// or Name) matches the given string, or nil. It scans the config because
// DisplayName is not unique-keyed in the map; the scan is over typical
// config sizes (10s of backends).
func (m *Matcher) backendByPublishedID(id string) *Backend {
	for i := range m.cfg.Backends {
		if publishedID(&m.cfg.Backends[i]) == id {
			return &m.cfg.Backends[i]
		}
	}
	return nil
}

const (
	strategyPrimaryFallback = "primary-fallback"
	strategyWeighted        = "weighted"
	strategyShadow          = "shadow"
)

func strategyOrDefault(s string) string {
	if s == "" {
		return strategyPrimaryFallback
	}
	return s
}

// ruleMatches reports whether every declared Match field on the rule is
// satisfied by the request features. Empty fields are not considered
// (match-all semantics on the dimension).
func (m *Matcher) ruleMatches(rule *Rule, f *RequestFeatures) bool {
	mt := &rule.Match

	if len(mt.DataClassification) > 0 && !contains(mt.DataClassification, f.Classification) {
		return false
	}
	if mt.TaskComplexity != "" && mt.TaskComplexity != f.TaskComplexity {
		return false
	}
	if !matchModels(mt.Models, f.Model) {
		return false
	}
	if !matchHeaders(mt.Headers, f.Headers) {
		return false
	}
	if !m.satisfiesRequiredCapabilities(mt.RequiredCapabilities, rule.Route.Backends) {
		return false
	}
	return true
}

// matchModels reports whether the request model matches at least one of
// the rule's model patterns. Empty pattern list matches anything; an
// empty request model only matches if a pattern is "*" or empty list.
func matchModels(patterns []string, model string) bool {
	if len(patterns) == 0 {
		return true
	}
	if model == "" {
		// An empty model can only satisfy a literal "*" wildcard.
		for _, p := range patterns {
			if p == "*" {
				return true
			}
		}
		return false
	}
	for _, p := range patterns {
		if ok, _ := path.Match(p, model); ok {
			return true
		}
	}
	return false
}

// matchHeaders performs case-insensitive equality on the header pairs the
// rule declares. Missing headers fail the match.
func matchHeaders(want, have map[string]string) bool {
	if len(want) == 0 {
		return true
	}
	for k, wantVal := range want {
		got, ok := have[strings.ToLower(k)]
		if !ok || got != wantVal {
			return false
		}
	}
	return true
}

// satisfiesRequiredCapabilities returns true when at least one backend
// named in the route advertises every required capability. This is the
// "any candidate matches" semantic: a rule with required ["vision"] will
// match if any of its route backends has vision, even if others don't.
func (m *Matcher) satisfiesRequiredCapabilities(required, backendNames []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, name := range backendNames {
		b := m.backendsByName[name]
		if b == nil {
			continue
		}
		if hasAllCapabilities(b.Capabilities, required) {
			return true
		}
	}
	return false
}

// servableBy reports whether b may serve this rule's requests: it exists and
// advertises every capability the rule requires. The rule matches when any of
// its backends qualifies (satisfiesRequiredCapabilities); dispatch then sends
// the request only to the backends that do (#2328).
func (r *Rule) servableBy(b *Backend) bool {
	return b != nil && hasAllCapabilities(b.Capabilities, r.Match.RequiredCapabilities)
}

// capableBackends returns the names, in order, whose backend may serve the
// rule (see servableBy). A rule that requires no capability gets names back
// unchanged, so its dispatch order is exactly the declared one.
func capableBackends(rule *Rule, names []string, backendByName func(string) *Backend) []string {
	if len(rule.Match.RequiredCapabilities) == 0 {
		return names
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if rule.servableBy(backendByName(name)) {
			out = append(out, name)
		}
	}
	return out
}

func hasAllCapabilities(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	set := make(map[string]bool, len(have))
	for _, c := range have {
		set[c] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
