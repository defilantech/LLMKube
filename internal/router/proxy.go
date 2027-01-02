/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/netip"
	pathpkg "path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	otelattribute "go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"

	prommetrics "github.com/defilantech/llmkube/internal/metrics"
)

// Proxy is the router-proxy HTTP application. Construct via NewProxy and
// register handlers with Mount; the proxy is safe for concurrent use.
type Proxy struct {
	cfg        *Config
	matcher    *Matcher
	disp       *Dispatcher
	logger     *slog.Logger
	routerName string
	// trustedProxies is policy.auditLog.trustedProxyCIDRs, parsed once.
	trustedProxies []netip.Prefix
	activator      *Activator
	budgets        *BudgetStore
	// hasUSDBudget is set when any configured budget carries a dollar cap.
	// It gates the residual no_pricing counter for a request served by an
	// unpriced backend, a config that bypassed validation.
	hasUSDBudget bool
	// randN draws the per-request order of a weighted rule. Tests replace it
	// with a seeded source.
	randN randInt64N
	// shadows runs the copies a shadow rule mirrors to its other backends.
	shadows *shadower
	// budgetGauge runs observeBudgets off the request path, at most once per
	// budgetGaugeInterval and always after the last budgeted request.
	budgetGauge *gaugePublisher
	// budgetGaugeMu serializes observeBudgets, so budgetGaugeKeys matches the
	// token budget gauge series this proxy has published.
	budgetGaugeMu   sync.Mutex
	budgetGaugeKeys map[budgetGaugeKey]struct{}
	// budgetGaugeRepublishes counts observeBudgets runs, each a full walk of
	// the budget store and a write of every gauge series.
	budgetGaugeRepublishes atomic.Int64
	// teamOverflowLogged makes the first team-key overflow log once.
	teamOverflowLogged atomic.Bool
	// requiredListeners are the ports /readyz requires a LISTEN socket on,
	// read from procNetTCP and procNetTCP6. listeners is nil when none are
	// required.
	requiredListeners []uint16
	procNetTCP        string
	procNetTCP6       string
	listeners         *listenerChecker
	// memberRedialInterval paces the redials to a pooled member that is
	// Serving but whose Service still refuses the connection, and
	// memberRouteGrace bounds them (#2647). Tests shorten both.
	memberRedialInterval time.Duration
	memberRouteGrace     time.Duration
	// flow holds the request-level flow-control scheduler. Nil when
	// policy.flowControl is unset.
	flow *flowScheduler
	// guardrails is the gRPC classification callout client when
	// policy.classification.guardrails is set. guardrailsErr records a
	// construction failure; requests fail closed while it is non-nil.
	guardrails    *guardrailsClient
	guardrailsErr error
}

// budgetGaugeKey identifies one published token budget gauge series.
type budgetGaugeKey struct {
	budget, scope string
}

// ProxyOption customizes a Proxy at construction time. The proxy
// owns the Dispatcher, so options that affect dispatching (eg
// quarantine duration) are forwarded through.
type ProxyOption func(*Proxy)

// WithDispatcherOptions threads DispatcherOption values down to the
// proxy's owned Dispatcher. Used to set --quarantine-duration from
// the CLI without leaking Dispatcher construction up to callers.
func WithDispatcherOptions(opts ...DispatcherOption) ProxyOption {
	return func(p *Proxy) {
		// Rebuild the dispatcher with the requested options. NewProxy
		// runs WithDispatcherOptions *after* NewDispatcher already
		// constructed a default-options dispatcher; rebuilding here
		// keeps the option API uniform without making callers care
		// about construction order.
		p.disp = NewDispatcher(p.cfg, opts...)
	}
}

// Dispatcher returns the proxy's dispatcher, so the endpoint watcher can feed
// it live endpoint sets.
func (p *Proxy) Dispatcher() *Dispatcher { return p.disp }

// WithRouterName sets the router name used in metric labels. Defaults to
// "default" when omitted.
func WithRouterName(name string) ProxyOption {
	return func(p *Proxy) { p.routerName = name }
}

// WithActivator enables ModelPool activation: pooled backends are made
// resident (scaled up, incumbent drained) before dispatch. Omit it and pooled
// backends dispatch as ordinary local backends (no scale-from-zero), which is
// the behavior when the proxy runs without --enable-activation.
func WithActivator(a *Activator) ProxyOption {
	return func(p *Proxy) { p.activator = a }
}

// WithReadinessRequiredListeners makes GET /readyz answer 503 while any of
// ports has no LISTEN socket in the pod's network namespace. Without it
// /readyz always answers 200.
func WithReadinessRequiredListeners(ports []uint16) ProxyOption {
	return func(p *Proxy) { p.requiredListeners = ports }
}

// NewProxy constructs a Proxy from a loaded Config.
func NewProxy(cfg *Config, logger *slog.Logger, opts ...ProxyOption) *Proxy {
	if logger == nil {
		logger = slog.Default()
	}
	p := &Proxy{
		cfg:        cfg,
		matcher:    NewMatcher(cfg),
		disp:       NewDispatcher(cfg),
		logger:     logger,
		routerName: "default",
		budgets:    NewBudgetStore(compileBudgetRules(cfg.Policy.Budgets), time.Now),
		randN:      defaultRandInt64N,
		shadows:    newShadower(maxShadowInFlight),

		procNetTCP:  defaultProcNetTCP,
		procNetTCP6: defaultProcNetTCP6,

		memberRedialInterval: defaultMemberRedialInterval,
		memberRouteGrace:     defaultMemberRouteGrace,
	}
	// Config.Validate rejects an unparseable entry, so the error is not
	// checked again here.
	p.trustedProxies, _ = ParseTrustedProxies(cfg.Policy.AuditLog.TrustedProxyCIDRs)
	for _, b := range cfg.Policy.Budgets {
		if b.MaxUSD > 0 {
			p.hasUSDBudget = true
			break
		}
	}
	for _, opt := range opts {
		opt(p)
	}
	if cfg.Policy.FlowControl != nil {
		p.flow = newFlowScheduler(cfg.Policy.FlowControl, p.routerName)
	}
	if len(p.requiredListeners) > 0 {
		p.listeners = newListenerChecker(p.requiredListeners, p.procNetTCP, p.procNetTCP6, logger)
	}
	p.disp.logger = logger
	p.disp.onPollTransition = func(backend string) {
		p.refreshBackendHealth(backend)
		p.updateActiveBackendsMetrics()
	}
	p.budgets.onTeamOverflow = p.observeTeamOverflow
	p.budgetGauge = newGaugePublisher(budgetGaugeInterval, p.observeBudgets)
	if gcfg := cfg.Policy.Classification.Guardrails; gcfg != nil {
		p.guardrails, p.guardrailsErr = newGuardrailsClient(gcfg)
	}
	return p
}

// observeTeamOverflow records a request whose team value was charged to the
// shared overflow key. It runs under the budget store's lock, so it only
// counts and logs.
func (p *Proxy) observeTeamOverflow(budget string) {
	prommetrics.RouterBudgetTeamOverflowTotal.WithLabelValues(p.routerName, budget).Inc()
	if p.teamOverflowLogged.CompareAndSwap(false, true) {
		p.logger.Warn("team budget value cap reached; new team values share the overflow budget key",
			"budget", budget, "maxTeamKeys", maxTeamKeys, "overflowValue", teamOverflowValue)
	}
}

// compileBudgetRules turns wire budgets into the engine's rule shape,
// resolving each to the scope key the proxy looks up at request time:
// "router", "rule:<name>", or (for a team cap) "team:<headerKey>". See
// BudgetStore.ruleFor for how a team rule then governs each concrete
// "team:<headerKey>:<value>" request key.
func compileBudgetRules(budgets []Budget) []BudgetRule {
	rules := make([]BudgetRule, 0, len(budgets))
	for _, b := range budgets {
		r := BudgetRule{
			Name:      b.Name,
			MaxTokens: b.MaxTokens,
			MaxUSD:    b.MaxUSD,
			Window:    b.Window,
		}
		switch b.Scope {
		case BudgetScopeRouter:
			r.ScopeKey = "router"
		case BudgetScopeRule:
			r.ScopeKey = "rule:" + b.RuleName
		case BudgetScopeTeam:
			hk := b.HeaderKey
			if hk == "" {
				hk = DefaultTeamHeaderKey
			}
			r.ScopeKey = "team:" + hk
		default:
			// Config.Validate rejects unknown scopes; skip defensively rather
			// than constructing a rule no request key can ever match.
			continue
		}
		rules = append(rules, r)
	}
	return rules
}

// Mount registers handlers on mux. It does not guard the mux: serve
// Handler(mux) or wrap mux with Guard so runtime control paths and POST /v1
// requests whose decoded path leaves /v1 are rejected before routing.
// handleOtherV1 rejects encoded escaping paths that reach it for direct mux use.
func (p *Proxy) Mount(mux *http.ServeMux) {
	for _, path := range namedPaths {
		mux.HandleFunc("POST "+path, p.handleCompletion(path))
	}
	// Every other POST /v1 path goes to the model the request names, on the
	// same path (#2470): the runtimes serve more /v1 endpoints than the
	// router names, and handleCompletion reads only model and stream.
	mux.HandleFunc("POST /v1/", p.handleOtherV1)
	mux.HandleFunc("GET /v1/models", p.handleModels)
	mux.HandleFunc("GET /health", p.handleHealth)
	mux.HandleFunc("GET /healthz", p.handleHealth)
	mux.HandleFunc("GET /readyz", p.handleReady)
	if p.cfg.MCP != nil {
		p.mountMCP(mux)
	}
}

// handleHealth always returns 200. The Kubernetes liveness probe uses
// this; the proxy is "alive" as long as its goroutine runs. It does not
// reflect backend health: one backend with every endpoint down would take
// every replica out of rotation, along with the healthy backends.
func (p *Proxy) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleReady backs the readiness probe of a router that sets
// spec.proxy.readinessRequiredListeners: 503 naming the ports while a
// required port has no LISTEN socket, else 200. Like /health it ignores
// backend health.
func (p *Proxy) handleReady(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var missing []uint16
	if p.listeners != nil {
		missing = p.listeners.missing()
	}
	if len(missing) == 0 {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(struct {
		Status           string   `json:"status"`
		MissingListeners []uint16 `json:"missingListeners"`
	}{Status: "not ready", MissingListeners: missing})
}

// handleModels returns an OpenAI-compatible /v1/models payload listing
// every backend in the config under its published id (DisplayName, else
// Name), the id BackendNameMatch resolves. A cloud backend's upstream
// Model is not listed: a client that sent it would not reach that backend
// (#2256). A backend's ModelInfo adds context_length and an OpenRouter-style
// architecture block, which clients read to decide what to send.
func (p *Proxy) handleModels(w http.ResponseWriter, _ *http.Request) {
	type architecture struct {
		Modality         string   `json:"modality"`
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	}
	type model struct {
		ID            string        `json:"id"`
		Object        string        `json:"object"`
		Created       int64         `json:"created"`
		OwnedBy       string        `json:"owned_by"`
		ContextLength int64         `json:"context_length,omitempty"`
		Architecture  *architecture `json:"architecture,omitempty"`
	}
	now := time.Now().Unix()
	models := make([]model, 0, len(p.cfg.Backends))
	for i := range p.cfg.Backends {
		b := &p.cfg.Backends[i]
		if b.Hidden {
			continue
		}
		owned := "llmkube"
		if b.Provider != "" {
			owned = b.Provider
		}
		m := model{ID: publishedID(b), Object: "model", Created: now, OwnedBy: owned}
		if info := b.ModelInfo; info != nil {
			m.ContextLength = info.ContextLength
			if in, out := info.InputModalities, info.OutputModalities; len(in) > 0 && len(out) > 0 {
				m.Architecture = &architecture{
					Modality:         strings.Join(in, "+") + "->" + strings.Join(out, "+"),
					InputModalities:  in,
					OutputModalities: out,
				}
			}
		}
		models = append(models, m)
	}
	body, _ := json.Marshal(map[string]any{"object": "list", "data": models})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// handleCompletion is the shared handler for the OpenAI-compatible inference
// endpoints the proxy fronts (/v1/chat/completions, /v1/completions,
// /v1/embeddings, /v1/rerank). It buffers the inbound request body (needs
// the "model" field for matching), evaluates the rule set, dispatches to the
// chosen backend, and streams the response back. SSE / chunked passthrough
// is automatic.
//
// upstreamPath is forwarded verbatim to the chosen backend, so each mounted
// endpoint must pass its own path: the surface the proxy fronts is not just
// chat completions, and a hardcoded path silently turns an embeddings request
// into a chat request at the upstream.
// namedPaths are the POST paths the router names, each forwarded to any
// backend a rule picks. The Anthropic Messages API carries model and stream
// where chat completions does, so the same handler places and streams it.
var namedPaths = []string{
	"/v1/chat/completions",
	"/v1/completions",
	"/v1/embeddings",
	"/v1/rerank",
	"/v1/messages",
	"/v1/messages/count_tokens",
}

// isNamedPath reports whether path is one of namedPaths.
func isNamedPath(path string) bool {
	return slices.Contains(namedPaths, path)
}

// reachesBackend reports whether a request on path may be sent to b. A named
// path reaches every backend. Any other path reaches only local-tier
// backends: a cloud backend carries the router's provider key, and an unnamed
// path there (files, batches, fine-tuning) would spend it outside any budget.
func reachesBackend(b *Backend, path string) bool {
	return isNamedPath(path) || b.Tier == "local"
}

// ErrPathLocalOnly is the dispatch error when a request on a path the router
// does not name has no local-tier backend to go to.
var ErrPathLocalOnly = errors.New("the router forwards this path only to local-tier backends")

// ErrNotImplemented is the dispatch error when the last backend tried answered
// 501: it does not implement the request's path or method. The handler passes
// that on as a 501 rather than a 502, since nothing failed.
var ErrNotImplemented = errors.New("not implemented by the backend")

// injectsStreamUsage reports whether a budgeted stream on path gets
// stream_options.include_usage added: only chat completions and completions
// define it. An Anthropic stream always reports usage, and the Responses API
// rejects a parameter it does not know.
func injectsStreamUsage(path string) bool {
	return path == "/v1/chat/completions" || path == "/v1/completions"
}

// adapterAdminPaths are the runtime LoRA adapter administration endpoints the
// router answers itself. Forwarding them would let any router client change the
// adapters a backend serves.
var adapterAdminPaths = map[string]bool{
	"/v1/load_lora_adapter":   true,
	"/v1/unload_lora_adapter": true,
}

// controlPaths are runtime control endpoints an untrusted inference client must
// not reach through the ModelRouter data plane.
var controlPaths = map[string]bool{
	"/sleep":                     true,
	"/wake_up":                   true,
	"/is_sleeping":               true,
	"/collective_rpc":            true,
	"/release_kv_cache_memory":   true,
	"/release_memory_occupation": true,
	"/resume_memory_occupation":  true,
}

const blockedControlPathMessage = "the router blocks runtime control endpoints such as /sleep and /wake_up"

const blockedPathTraversalMessage = "the router blocks paths that leave /v1/"

// isControlPath reports whether p is a denied runtime control endpoint after
// decoding and cleaning, so encoded and dot-segment spellings match too.
func isControlPath(p string) bool {
	if p == "" {
		return false
	}
	return controlPaths[pathpkg.Clean("/"+p)]
}

// escapesV1 reports whether p, decoded and cleaned, leaves the /v1 path
// namespace. An unnamed /v1 request that escapes can reach root runtime
// endpoints through handleOtherV1.
func escapesV1(p string) bool {
	if p == "" {
		return false
	}
	clean := pathpkg.Clean("/" + p)
	return clean != "/v1" && !strings.HasPrefix(clean, "/v1/")
}

// Handler returns the data-plane handler with Guard applied before ServeMux
// routing.
func (p *Proxy) Handler(mux *http.ServeMux) http.Handler {
	return p.Guard(mux)
}

// Guard rejects runtime control endpoints and escaping POST /v1 paths before
// ServeMux routing, so encoded, literal, and cleaned spellings cannot bypass
// the check or reach a backend.
func (p *Proxy) Guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isControlPath(r.URL.Path) {
			var f RequestFeatures
			p.attributeRequest(&f, r)
			writeError(w, http.StatusForbidden, blockedControlPathMessage)
			p.audit(f, MatchResult{}, nil, http.StatusForbidden, "blocked_control_path", 0, budgetAudit{})
			p.observeRequest(r.Context(), &f, &MatchResult{}, nil, "blocked_control_path", 0)
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/") && escapesV1(r.URL.Path) {
			var f RequestFeatures
			p.attributeRequest(&f, r)
			writeError(w, http.StatusForbidden, blockedPathTraversalMessage)
			p.audit(f, MatchResult{}, nil, http.StatusForbidden, "blocked_path_traversal", 0, budgetAudit{})
			p.observeRequest(r.Context(), &f, &MatchResult{}, nil, "blocked_path_traversal", 0)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isAdapterAdminPath reports whether p (decoded request path) is one of the
// blocked adapter administration paths, including unclean or trailing-slash
// spellings that a runtime would route to the same endpoint.
func isAdapterAdminPath(p string) bool {
	if p == "" {
		return false
	}
	return adapterAdminPaths[pathpkg.Clean("/"+p)]
}

// handleOtherV1 serves a POST to a /v1 path the router does not name. The
// path goes upstream as the client escaped it, so an encoded character (a
// "%3F") stays part of the path instead of turning into a query string.
func (p *Proxy) handleOtherV1(w http.ResponseWriter, r *http.Request) {
	if isAdapterAdminPath(r.URL.Path) {
		writeError(w, http.StatusForbidden, "the router blocks runtime LoRA adapter administration paths; use a LoRAAdapter resource instead")
		p.audit(RequestFeatures{}, MatchResult{}, nil, http.StatusForbidden, "blocked_adapter_admin", 0, budgetAudit{})
		p.observeRequest(r.Context(), &RequestFeatures{}, &MatchResult{}, nil, "blocked_adapter_admin", 0)
		return
	}
	if escapesV1(r.URL.Path) {
		var f RequestFeatures
		p.attributeRequest(&f, r)
		writeError(w, http.StatusForbidden, blockedPathTraversalMessage)
		p.audit(f, MatchResult{}, nil, http.StatusForbidden, "blocked_path_traversal", 0, budgetAudit{})
		p.observeRequest(r.Context(), &f, &MatchResult{}, nil, "blocked_path_traversal", 0)
		return
	}
	p.handleCompletion(r.URL.EscapedPath())(w, r)
}

func (p *Proxy) handleCompletion(upstreamPath string) http.HandlerFunc {
	anthropic := isAnthropicPath(upstreamPath)
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
		if err != nil {
			writeErrorFor(anthropic, w, http.StatusBadRequest, "request body: "+err.Error())
			p.observeRequest(r.Context(), &RequestFeatures{}, &MatchResult{}, nil, "bad_request", 0)
			return
		}

		features, isStream, err := extractFeatures(body, r, p.cfg.ClassificationHeader())
		if err != nil {
			// The OpenAI-compatible endpoints all take JSON bodies. A body
			// that does not parse is a request error, not a routing error:
			// answering 503 "no rule matched" would send the caller to their
			// routing config instead of their request (issue #2074).
			writeErrorFor(anthropic, w, http.StatusBadRequest, "request body: "+err.Error())
			p.observeRequest(r.Context(), &RequestFeatures{}, &MatchResult{}, nil, "bad_request", 0)
			return
		}
		p.attributeRequest(&features, r)

		// Classification runs before matching, the fail-closed gate,
		// budgets, and dispatch on every POST /v1 request. A configured
		// guardrails failure rejects the request closed with no routing
		// decision and no backend contacted.
		if cerr := p.classifyRequest(r.Context(), body, r, upstreamPath, &features); cerr != nil {
			if r.Context().Err() != nil && errors.Is(cerr, context.Canceled) {
				p.audit(features, MatchResult{}, nil, statusClientClosedRequest,
					"client_cancelled", 0, budgetAudit{}, "error", cerr.Error())
				p.observeRequest(r.Context(), &features, &MatchResult{}, nil, "client_cancelled", 0)
				return
			}
			writeErrorFor(anthropic, w, http.StatusServiceUnavailable, "classification unavailable")
			p.audit(features, MatchResult{}, nil, http.StatusServiceUnavailable,
				"classification_unavailable", 0, budgetAudit{}, "error", cerr.Error())
			p.observeRequest(r.Context(), &features, &MatchResult{}, nil, "classification_unavailable", 0)
			p.observeClassifierError(cerr.Reason)
			return
		}

		decision := p.matcher.Match(&features)
		if len(decision.Backends) == 0 {
			writeErrorFor(anthropic, w, http.StatusServiceUnavailable, "no rule matched and no defaultRoute configured")
			p.audit(features, decision, nil, http.StatusServiceUnavailable, "no_route", 0, budgetAudit{})
			p.observeRequest(r.Context(), &features, &decision, nil, "no_route", 0)
			return
		}

		if err := p.enforceFailClosed(&features, &decision); err != nil {
			writeErrorFor(anthropic, w, http.StatusServiceUnavailable, err.Error())
			p.audit(features, decision, nil, http.StatusServiceUnavailable, "fail_closed", 0, budgetAudit{})
			p.observeRequest(r.Context(), &features, &decision, nil, "fail_closed", 0)
			p.observeFailClosed(r.Context(), &features, &decision)
			return
		}

		// Budget admission: a request whose resolved scope keys exhaust any
		// configured cap is rejected synchronously here, before a backend is
		// contacted. The caps are compiled from
		// ModelRouter.spec.policy.budgets; scopeKeys is "router" plus the
		// matched "rule:<name>" plus one concrete "team:<key>:<value>" per
		// team-scoped budget whose header is present.
		scopeKeys := p.budgetScopeKeys(&features, &decision)
		if len(scopeKeys) > 0 {
			if ok, retryAfter, exhausted := p.budgets.Allowed(scopeKeys); !ok {
				secs := int(math.Ceil(retryAfter.Seconds()))
				if secs < 1 {
					secs = 1
				}
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				writeErrorFor(anthropic, w, http.StatusTooManyRequests, "budget exhausted: "+exhausted)
				p.observeRequest(r.Context(), &features, &decision, nil, "budget_exceeded", 0)
				p.audit(features, decision, nil, http.StatusTooManyRequests, "budget_exceeded", 0,
					budgetAudit{Exhausted: exhausted})
				return
			}
		}

		// A budgeted stream must ask the upstream for usage, since the charge
		// is taken from the provider's own count and a stream that reports none
		// is charged zero. The rewrite is gated on a budget applying to this
		// request; unbudgeted traffic dispatches untouched.
		// An Anthropic stream always reports usage and has no stream_options.
		// Only chat completions and completions define stream_options; the
		// Responses API, for one, rejects a parameter it does not know.
		if isStream && len(scopeKeys) > 0 && injectsStreamUsage(upstreamPath) {
			if injected, changed := InjectStreamUsage(body); changed {
				body = injected
			}
		}

		tracer := otel.Tracer("model_router.dispatch")
		attrs := []otelattribute.KeyValue{
			otelattribute.String("routing.classification", features.Classification),
		}
		if decision.Rule != nil {
			attrs = append(attrs, otelattribute.String("routing.rule.matched", decision.Rule.Name))
			attrs = append(attrs, otelattribute.String("routing.strategy", decision.Rule.Route.Strategy))
		}
		ctx, span := tracer.Start(r.Context(), "model_router.dispatch", oteltrace.WithAttributes(attrs...))
		defer span.End()

		start := time.Now()
		chosen, resp, err := p.dispatchWithFallback(ctx, &decision, r.Header, body, upstreamPath)
		headerElapsed := time.Since(start)
		if err != nil {
			p.writeDispatchError(w, r, anthropic, &features, &decision, chosen, err, headerElapsed)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		// A shadow rule mirrors the request to its other backends now that
		// one has answered the client. The copies run on their own and
		// never delay or change this response.
		if decision.Strategy == strategyShadow {
			p.mirror(&features, p.filterMCPShadowDecision(ctx, &decision), chosen, r.Header, body, upstreamPath)
		}

		span.SetAttributes(
			otelattribute.String("routing.backend.selected", chosen.Name),
			otelattribute.String("routing.backend.tier", chosen.Tier),
		)

		// Capture the response body as it streams so the proxy can read the
		// upstream's token usage after the client has been served. The buffer
		// keeps the tail, where an SSE usage chunk lives.
		captured := captureForBudget(resp, scopeKeys)

		streamed, copyErr, firstByte := streamResponse(w, resp, isStream)
		end := time.Now()
		fullElapsed := end.Sub(start)
		outcome := responseOutcome(r.Context(), streamed, copyErr)
		var auditErr []any
		if copyErr != nil {
			auditErr = []any{"error", copyErr.Error()}
		}

		// Charge the served request against every resolved budget scope. When
		// the upstream reported no usage the request goes uncharged and the
		// uncharged counter records it, rather than estimating tokens that
		// would silently diverge from the provider's own count.
		ba := budgetAudit{}
		if len(scopeKeys) > 0 {
			// An unpriced backend can never charge USD, so a dollar budget it
			// serves is a no-op. Validation rejects that pairing; counting it
			// here keeps a config that bypassed validation visible.
			if p.hasUSDBudget && !chosen.pricesTokens() {
				prommetrics.RouterBudgetUnchargedTotal.WithLabelValues(p.routerName, "no_pricing").Inc()
			}
			prompt, completion, usageOK := responseUsage(anthropic, captured.Bytes(), streamed, copyErr)
			if usageOK {
				usd := CostUSD(prompt, completion, chosen.CostPerMillionTokens)
				p.budgets.Charge(scopeKeys, prompt+completion, usd)
				ba.Tokens = prompt + completion
				ba.USD = usd
			} else {
				prommetrics.RouterBudgetUnchargedTotal.WithLabelValues(p.routerName, "no_usage").Inc()
				ba.Uncharged = true
			}
			p.budgetGauge.request()
		}

		p.audit(features, decision, chosen, resp.StatusCode, outcome, fullElapsed, ba, auditErr...)
		p.observeRequest(r.Context(), &features, &decision, chosen, outcome, fullElapsed)

		// Record TTFT for streaming responses. The first token is the
		// first body byte forwarded to the client, not the arrival of the
		// upstream's headers: a backend that answers 200 before generation
		// starts would otherwise read near zero (#2677). A stream that
		// never writes a body byte falls back to copy-end time, so every
		// stream observes exactly once. Non-streaming responses skip this
		// gauge: their TTFT equals their total duration and is already
		// captured by RouterRequestDuration.
		if isStream && chosen != nil {
			ttft := firstByte
			if ttft.IsZero() {
				ttft = end
			}
			prommetrics.RouterFirstTokenSeconds.WithLabelValues(p.routerName, chosen.Name).Observe(ttft.Sub(start).Seconds())
		}

		// Record budget utilization against the resolved per-request
		// deadline. scope=rule when a rule's timeout drove the cap, else
		// scope=proxy. Values above 1.0 mean the request consumed more
		// time than the cap allowed (shouldn't happen for successful
		// dispatches, but the gauge is float so it's safe). Utilization
		// stays header-scoped: the rule/backend/proxy timeouts bound the
		// wait for response headers, so full-request elapsed would read
		// above 1.0 on every long healthy stream.
		if chosen != nil {
			resolved := resolveDispatchTimeout(&decision, chosen, p.disp.ResponseHeaderTimeout())
			if resolved > 0 {
				util := headerElapsed.Seconds() / resolved.Seconds()
				scope := "proxy"
				if decision.Rule != nil && decision.Rule.Timeout > 0 {
					scope = "rule"
				}
				prommetrics.RouterBudgetUtilization.WithLabelValues(p.routerName, scope).Set(util)
			}
		}
	}
}

// writeDispatchError answers, audits and counts a request no backend served,
// mapping the dispatch error to the status that names its cause. last is the
// backend dispatchWithFallback reached last, or nil; it labels the request
// metrics.
func (p *Proxy) writeDispatchError(
	w http.ResponseWriter,
	r *http.Request,
	anthropic bool,
	features *RequestFeatures,
	decision *MatchResult,
	last *Backend,
	err error,
	elapsed time.Duration,
) {
	// The client went away before a backend answered: nothing can be
	// written to it, and the failed attempt was its cancellation
	// reaching the upstream, not a backend fault (#2281). net/http
	// cancels the request context on a disconnect; a deadline on it
	// is a server-side timeout and takes the paths below.
	if errors.Is(r.Context().Err(), context.Canceled) {
		p.audit(*features, *decision, nil, statusClientClosedRequest,
			"client_cancelled", elapsed, budgetAudit{}, "error", err.Error())
		p.observeRequest(r.Context(), features, decision, last, "client_cancelled", elapsed)
		return
	}
	if errors.Is(err, errMCPBackendDenied) {
		if marker, ok := w.(interface{ markMCPAllowlistDenied() }); ok {
			marker.markMCPAllowlistDenied()
		}
		writeErrorFor(anthropic, w, http.StatusForbidden, err.Error())
		p.audit(*features, *decision, last, http.StatusForbidden,
			"authorization_denied", elapsed, budgetAudit{}, "error", err.Error())
		p.observeRequest(r.Context(), features, decision, last, "authorization_denied", elapsed)
		return
	}
	// Flow control rejected the request before any backend attempt: 429 when
	// the queue was full or the request was evicted for a higher priority,
	// 503 when its wait budget expired. Both are transient, retryable
	// rejections and carry Retry-After.
	var flowRej *flowRejectionError
	if errors.As(err, &flowRej) {
		status := http.StatusTooManyRequests
		if flowRej.outcome == flowControlTimeoutOutcome {
			status = http.StatusServiceUnavailable
		}
		w.Header().Set("Retry-After", flowControlRetryAfterSeconds)
		writeErrorFor(anthropic, w, status, flowRej.Error())
		p.audit(*features, *decision, nil, status, flowRej.outcome, elapsed, budgetAudit{},
			"flowPriority", flowRej.priority, "flowTenant", flowRej.tenant,
			"flowReason", flowRej.reason, "flowBackend", flowRej.backend)
		p.observeRequest(r.Context(), features, decision, last, flowRej.outcome, elapsed)
		return
	}
	// ModelPool cold-start hold exceeded its budget: the client's request
	// outlived the swap window. 503 + Retry-After is the standards-correct
	// "temporarily unavailable" signal so well-behaved clients back off
	// deterministically; 429 would wrongly imply rate limiting.
	// An abandoned swap is the same condition as an expired hold, so the
	// status here does not depend on which of the two timers fires first.
	if errors.Is(err, ErrHoldBudgetExceeded) || errors.Is(err, ErrSwapDeadlineExceeded) {
		w.Header().Set("Retry-After", modelPoolRetryAfterSeconds)
		writeErrorFor(anthropic, w, http.StatusServiceUnavailable,
			"model pool activation did not complete within the request budget; retry")
		p.audit(*features, *decision, nil, http.StatusServiceUnavailable,
			"pool_activation_timeout", elapsed, budgetAudit{})
		p.observeRequest(r.Context(), features, decision, last, "pool_activation_timeout", elapsed)
		return
	}
	// Every backend in an IfIdle rule skipped because its ModelPool incumbent
	// was busy: no preferred member is warm right now. This is the same
	// transient, retryable class as the hold-budget timeout above (the
	// incumbent will drain and a retry will serve), so give it the same 503 +
	// Retry-After treatment and its own audit reason rather than a generic
	// 502 that reads as an upstream outage.
	if errors.Is(err, ErrIncumbentBusy) {
		w.Header().Set("Retry-After", modelPoolRetryAfterSeconds)
		writeErrorFor(anthropic, w, http.StatusServiceUnavailable,
			"model pool incumbent busy; no preferred member is warm, retry")
		p.audit(*features, *decision, nil, http.StatusServiceUnavailable,
			"pool_incumbent_busy", elapsed, budgetAudit{})
		p.observeRequest(r.Context(), features, decision, last, "pool_incumbent_busy", elapsed)
		return
	}
	// spec.activeMember forces another member into the slot. The request is
	// served once an operator releases the force, so it is retryable, but it is
	// kept apart from a slow swap: waiting longer would not have helped.
	if errors.Is(err, ErrPoolPinned) {
		w.Header().Set("Retry-After", modelPoolRetryAfterSeconds)
		writeErrorFor(anthropic, w, http.StatusServiceUnavailable,
			"model pool slot is forced to another member; the requested model is unavailable until the force is released")
		p.audit(*features, *decision, nil, http.StatusServiceUnavailable,
			"pool_pinned", elapsed, budgetAudit{})
		p.observeRequest(r.Context(), features, decision, last, "pool_pinned", elapsed)
		return
	}
	// The request's path is one the router forwards only to local-tier
	// backends, and its route has none: the path is not available through
	// this route, which is what a 404 says. It comes before the fail-closed
	// case: no backend was tried, so nothing failed and nothing egressed.
	// The client is not told the backends' names; the audit line carries
	// them in the error.
	if errors.Is(err, ErrPathLocalOnly) {
		writeErrorFor(anthropic, w, http.StatusNotFound, ErrPathLocalOnly.Error()+", and this request's route has none")
		p.audit(*features, *decision, nil, http.StatusNotFound, "path_local_only", elapsed, budgetAudit{},
			"error", err.Error())
		p.observeRequest(r.Context(), features, decision, last, "path_local_only", elapsed)
		return
	}
	// The last backend tried does not implement this path or method (a 501).
	// Nothing failed, so it is a 501 to the client, not a 502 outage, and it
	// comes before the fail-closed case for the same reason.
	if errors.Is(err, ErrNotImplemented) {
		writeErrorFor(anthropic, w, http.StatusNotImplemented, err.Error())
		p.audit(*features, *decision, nil, http.StatusNotImplemented, "not_implemented", elapsed, budgetAudit{},
			"error", err.Error())
		p.observeRequest(r.Context(), features, decision, last, "not_implemented", elapsed)
		return
	}
	// Runtime fail-closed: when every backend in a fail-closed
	// rule's pool is unreachable, return 503 with a clear reason
	// rather than 502. This is the runtime counterpart to the
	// controller's static fail-closed validation: we refuse the
	// request instead of letting it spill onto an unmatched
	// backend (which dispatchWithFallback never does anyway, but
	// the status code communicates intent — sensitive data did
	// not egress because policy said so, not because of a generic
	// upstream outage).
	if decision.FailClosed {
		writeErrorFor(anthropic, w, http.StatusServiceUnavailable,
			"fail-closed: all rule backends unhealthy: "+err.Error())
		p.audit(*features, *decision, nil, http.StatusServiceUnavailable,
			"fail_closed_runtime", elapsed, budgetAudit{})
		p.observeRequest(r.Context(), features, decision, last, "fail_closed_runtime", elapsed)
		p.observeFailClosed(r.Context(), features, decision)
		return
	}
	// The last attempt ran out its header deadline (the rule, backend
	// or proxy timeout): the backend may be healthy but slow, which a
	// 502 would misreport as an outage.
	if errors.Is(err, context.DeadlineExceeded) {
		writeErrorFor(anthropic, w, http.StatusGatewayTimeout, "backend timed out: "+err.Error())
		p.audit(*features, *decision, nil, http.StatusGatewayTimeout, "timeout", elapsed, budgetAudit{}, "error", err.Error())
		p.observeRequest(r.Context(), features, decision, last, "timeout", elapsed)
		return
	}
	writeErrorFor(anthropic, w, http.StatusBadGateway, "all backends failed: "+err.Error())
	p.audit(*features, *decision, nil, http.StatusBadGateway, "all_backends_failed", elapsed, budgetAudit{}, "error", err.Error())
	p.observeRequest(r.Context(), features, decision, last, "all_backends_failed", elapsed)
}

// attributeRequest records who sent r on its features for the audit line,
// as far as policy.auditLog opts in (#2283).
func (p *Proxy) attributeRequest(f *RequestFeatures, r *http.Request) {
	a := p.cfg.Policy.AuditLog
	if a.LogClientAddress {
		f.ClientAddr = clientAddress(r, p.trustedProxies)
	}
	if a.CallerHeader != "" {
		f.Caller = callerValue(r, a.CallerHeader)
	}
}

// statusClientClosedRequest is nginx's 499, the status the audit line records
// for a client that disconnected before any response was written. It is never
// sent.
const statusClientClosedRequest = 499

const maxRequestBodyBytes = 32 << 20 // 32 MiB, generous for long prompts

// maxUsageCaptureBytes bounds the response-body buffer the proxy keeps for
// token accounting. Only the streaming tail matters (the SSE usage chunk),
// so a pathological upstream cannot grow memory without limit.
const maxUsageCaptureBytes = 4 << 20 // 4 MiB

// budgetAudit carries the token-budget outcome of a request into its audit
// line: the exhausted budget name when the request was rejected, the tokens
// and USD charged when it was served, and whether usage was unavailable.
type budgetAudit struct {
	Exhausted string
	Tokens    int64
	USD       float64
	Uncharged bool
}

// budgetScopeKeys resolves the concrete budget scope keys for a request:
// "router" always, the matched "rule:<name>", and one
// "team:<headerKey>:<value>" per team-scoped budget whose header is present
// (a long or non-UTF-8 value is hashed; see teamScopeKey).
// Returns nil when no budgets are configured, so the request path takes no
// further budget work.
func (p *Proxy) budgetScopeKeys(f *RequestFeatures, dec *MatchResult) []string {
	if len(p.cfg.Policy.Budgets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(p.cfg.Policy.Budgets)+1)
	seen := make(map[string]bool, len(p.cfg.Policy.Budgets)+1)
	add := func(k string) {
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		keys = append(keys, k)
	}
	for _, b := range p.cfg.Policy.Budgets {
		switch b.Scope {
		case BudgetScopeRouter:
			add("router")
		case BudgetScopeRule:
			if dec.Rule != nil && dec.Rule.Name == b.RuleName {
				add("rule:" + b.RuleName)
			}
		case BudgetScopeTeam:
			hk := b.HeaderKey
			if hk == "" {
				hk = DefaultTeamHeaderKey
			}
			if v := f.Headers[strings.ToLower(hk)]; v != "" {
				add(teamScopeKey(hk, v))
			}
		}
	}
	return keys
}

// parseUsageFor extracts token usage from a captured response body, in the
// shape of the API the request used: an Anthropic Messages response reports
// usage in its own fields. Streaming and non-streaming bodies need different
// parsers; a streamed response or a body that looks like SSE goes through the
// SSE scanner, everything else through the JSON parser.
func responseUsage(anthropic bool, body []byte, streamed bool, copyErr error) (prompt, completion int64, ok bool) {
	if errors.Is(copyErr, errMCPResponseTooLarge) {
		return 0, 0, false
	}
	return parseUsageFor(anthropic, body, streamed)
}

func parseUsageFor(anthropic bool, body []byte, streamed bool) (prompt, completion int64, ok bool) {
	if anthropic && len(body) > 0 {
		if streamed || looksLikeSSE(body) {
			return AnthropicUsageTokensFromSSE(body)
		}
		return AnthropicUsageTokens(body)
	}
	if len(body) == 0 {
		return 0, 0, false
	}
	if streamed || looksLikeSSE(body) {
		return UsageTokensFromSSE(body)
	}
	return UsageTokens(body)
}

// observeBudgets republishes rolling-window token utilization from the
// store's snapshot, so the gauge reflects the current window without a
// separate scrape loop. A budgeted request schedules it through budgetGauge
// rather than calling it: it walks every scope key under the store's lock and
// writes every series, which at maxTeamKeys team keys costs milliseconds. A
// series whose scope left the snapshot (a team value with no usage left in
// its window) is deleted, so the gauge neither keeps a stale value nor grows
// a series per team value ever seen.
func (p *Proxy) observeBudgets() {
	p.budgetGaugeMu.Lock()
	defer p.budgetGaugeMu.Unlock()
	p.budgetGaugeRepublishes.Add(1)

	snap := p.budgets.Snapshot()
	live := make(map[budgetGaugeKey]struct{}, len(snap))
	for _, u := range snap {
		if u.MaxTokens <= 0 {
			continue
		}
		live[budgetGaugeKey{budget: u.Name, scope: u.ScopeKey}] = struct{}{}
		prommetrics.RouterTokenBudgetUtilization.WithLabelValues(
			p.routerName, u.Name, u.ScopeKey,
		).Set(float64(u.UsedTokens) / float64(u.MaxTokens))
	}
	for k := range p.budgetGaugeKeys {
		if _, ok := live[k]; !ok {
			prommetrics.RouterTokenBudgetUtilization.DeleteLabelValues(p.routerName, k.budget, k.scope)
		}
	}
	p.budgetGaugeKeys = live
}

// capturedBody tees a response body into a bounded tail buffer so the proxy
// can read the upstream's token usage after streaming the body to the
// client. Close delegates to the wrapped reader, preserving the
// cancel-on-close chain set up by dispatchWithFallback.
type capturedBody struct {
	rc    io.ReadCloser
	buf   []byte
	limit int
}

func (c *capturedBody) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		c.buf = append(c.buf, p[:n]...)
		if len(c.buf) > c.limit {
			c.buf = c.buf[len(c.buf)-c.limit:]
		}
	}
	return n, err
}

func (c *capturedBody) Close() error { return c.rc.Close() }

// Bytes returns the captured tail of the response body.
func (c *capturedBody) Bytes() []byte { return c.buf }

// captureForBudget wraps resp.Body in the bounded tail buffer only when a
// budget applies to the request, and returns nil otherwise. The buffer exists
// for token accounting, so an unbudgeted response must not pay its allocation:
// it installs the wrapper on resp.Body and hands it back, or leaves resp.Body
// untouched.
func captureForBudget(resp *http.Response, scopeKeys []string) *capturedBody {
	if len(scopeKeys) == 0 {
		return nil
	}
	captured := &capturedBody{rc: resp.Body, limit: maxUsageCaptureBytes}
	resp.Body = captured
	return captured
}

// modelPoolRetryAfterSeconds is the Retry-After value sent with a 503 when a
// ModelPool activation hold exceeds the request budget. A few seconds is enough
// for the in-progress swap (which is not aborted) to finish and warm the member
// for the client's retry.
const modelPoolRetryAfterSeconds = "5"

// extractFeatures pulls the model name, stream flag, classification, and
// task complexity out of the inbound request. The model name comes from
// the JSON body, or from the "model" form field of a multipart/form-data
// body, which is what OpenAI's audio and image-edit endpoints send (#2703);
// the rest come from headers per the MVP header-only classification mode. A
// body that does not parse returns the error so the caller can answer 400
// instead of dispatching an empty model to the rule matcher.
func extractFeatures(body []byte, r *http.Request, classHeader string) (RequestFeatures, bool, error) {
	headers := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[strings.ToLower(k)] = vals[0]
		}
	}

	var partial struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		model, stream, err := multipartFormFeatures(body, params["boundary"])
		if err != nil {
			return RequestFeatures{}, false, err
		}
		partial.Model, partial.Stream = model, stream
	} else if err := json.Unmarshal(body, &partial); err != nil {
		return RequestFeatures{}, false, err
	}

	return RequestFeatures{
		Model:          partial.Model,
		Classification: strings.ToLower(headers[strings.ToLower(classHeader)]),
		TaskComplexity: strings.ToLower(headers["x-llmkube-task-complexity"]),
		Headers:        headers,
	}, partial.Stream, nil
}

// maxFormFieldBytes bounds how much of a multipart form field the proxy reads
// while extracting routing features. Model ids and flags are short; a part
// named "model" carrying more than this is not one.
const maxFormFieldBytes = 1024

// multipartFormFeatures reads the "model" and "stream" fields from a
// multipart/form-data body without consuming it for dispatch: the caller
// already buffered the body and forwards those same bytes upstream. Parts are
// inspected in order and the first value of each field wins, matching what the
// backend's own form parser will see. A body that is not valid multipart
// returns the parse error.
func multipartFormFeatures(body []byte, boundary string) (string, bool, error) {
	if boundary == "" {
		return "", false, errors.New("multipart/form-data body has no boundary")
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	var model string
	var stream bool
	var haveModel, haveStream bool
	for !haveModel || !haveStream {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false, err
		}
		name := part.FormName()
		// A part carrying a filename is a file upload, not a field value; a
		// form parser puts it in the file map, so neither side reads it as
		// model or stream.
		field := part.FileName() == "" &&
			((name == "model" && !haveModel) || (name == "stream" && !haveStream))
		if !field {
			_ = part.Close()
			continue
		}
		val, err := io.ReadAll(io.LimitReader(part, maxFormFieldBytes))
		_ = part.Close()
		if err != nil {
			return "", false, err
		}
		switch name {
		case "model":
			model, haveModel = string(val), true
		case "stream":
			stream, _ = strconv.ParseBool(strings.TrimSpace(string(val)))
			haveStream = true
		}
	}
	return model, stream, nil
}

// enforceFailClosed implements the runtime half of the fail-closed gate.
// For sensitive-data requests routing to a fail-closed rule, every
// backend in the route must be local-tier; otherwise we refuse. The
// static half of this check runs in the controller at apply time, but
// repeating it here defends against drift between controller and proxy
// config.
func (p *Proxy) enforceFailClosed(f *RequestFeatures, dec *MatchResult) error {
	if !dec.FailClosed {
		return nil
	}
	sensitive := p.cfg.SensitiveSet()
	if !sensitive[f.Classification] {
		return nil
	}
	for _, name := range dec.Backends {
		b := p.matcher.BackendByName(name)
		if b == nil {
			return fmt.Errorf("fail-closed: backend %q not configured", name)
		}
		if b.Tier != "local" {
			return fmt.Errorf("fail-closed: sensitive classification %q cannot route to %s-tier backend %q",
				f.Classification, b.Tier, name)
		}
	}
	return nil
}

// dispatchOrder returns the backends dispatchWithFallback tries, in order: a
// matched rule's backends that may serve it (capableBackends), in declared
// order, or for a weighted rule a fresh weighted draw per request. The default
// route and BackendNameMatch carry no rule and keep their single backend.
func (p *Proxy) dispatchOrder(dec *MatchResult) []string {
	if dec.Rule == nil {
		return dec.Backends
	}
	if dec.Strategy == strategyWeighted {
		return weightedOrder(weightedCandidates(dec.Rule, p.matcher.BackendByName), p.randN)
	}
	return capableBackends(dec.Rule, dec.Backends, p.matcher.BackendByName)
}

// dispatchWithFallback walks the backend list in dispatch order (see
// dispatchOrder) and
// returns the first successful (non-5xx, non-error) response. On
// fail-closed routes with all backends unhealthy, the last error
// propagates back to the handler as HTTP 502 or 503 (the caller in
// handleCompletion decides the surface based on dec.FailClosed). With an
// error, the backend returned is the last configured one the walk reached,
// or nil when it reached none.
//
// Per-attempt header deadline: resolveDispatchTimeout produces the cap for
// each backend attempt, with resolution order rule -> backend -> proxy
// default. It bounds only the wait for response headers, as the CRD fields
// document: once headers arrive the timer is stopped, so a healthy stream may
// run as long as it keeps producing bytes (the dispatcher's stream idle guard
// catches one that goes silent). The deadline is applied per attempt, not
// once for the whole loop, so a slow primary that timed out does NOT eat the
// fallback's budget.
//
// Per-backend retry: a pooled backend whose connection attempt failed before
// the first request byte was written (a member the controller drained inside
// the resident-resync window, a Pod that is gone, a Service that does not route
// to a new Pod yet) has the request held for that member as a cold request is
// held, bounded by swapBudget, and dispatched again; a member the hold finds
// Serving that still refuses is redialed for memberRouteGrace. A failure after
// any part of the request was written is never retried.
func (p *Proxy) dispatchWithFallback(
	ctx context.Context,
	dec *MatchResult,
	headers http.Header,
	body []byte,
	path string,
) (*Backend, *http.Response, error) {
	if dec.PoolActivation == PoolActivationAnyLoaded {
		return p.dispatchWithFallbackAnyLoaded(ctx, dec, headers, body, path)
	}
	var lastErr error
	var last *Backend
	var flowReq flowRequest
	flowActive := p.flow != nil && p.cfg.Policy.FlowControl != nil
	if flowActive {
		flowReq = classifyFlowRequest(p.cfg.Policy.FlowControl, dec, headers)
	}
	// allIncumbentBusy stays true only if every backend that was tried failed
	// specifically because its ModelPool incumbent was busy under IfIdle (no
	// swap started). Any other failure (unconfigured, unhealthy, dispatch error,
	// 5xx) makes it false. When it holds, the aggregate is a transient,
	// retryable condition (503 + Retry-After) rather than a generic upstream
	// outage (502).
	allIncumbentBusy := true
	tracer := otel.Tracer("model_router.dispatch")
	for i, name := range p.dispatchOrder(dec) {
		// A client that went away cancels every remaining attempt: a fallback
		// would only fail on the cancelled context.
		if err := ctx.Err(); err != nil {
			return last, nil, err
		}
		b := p.matcher.BackendByName(name)
		if b == nil {
			lastErr = fmt.Errorf("backend %q not configured", name)
			allIncumbentBusy = false
			continue
		}
		if !reachesBackend(b, path) {
			// Keep a real failure of an earlier backend as the cause.
			if lastErr == nil {
				lastErr = fmt.Errorf("%w; backend %q is %s-tier", ErrPathLocalOnly, name, b.Tier)
			}
			allIncumbentBusy = false
			continue
		}
		if !mcpBackendAllowed(ctx, b) {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: backend %q", errMCPBackendDenied, name)
			}
			allIncumbentBusy = false
			continue
		}
		last = b
		if !p.disp.IsHealthy(name) {
			p.updateBackendHealthMetrics(name, false)
			lastErr = fmt.Errorf("backend %q marked unhealthy", name)
			allIncumbentBusy = false
			continue
		}

		var flowRelease func()
		if flowActive && p.flow.bounded(name) {
			releaseSlot, err := p.flow.admit(ctx, name, flowReq.priority, flowReq.tenant)
			if err != nil {
				return last, nil, err
			}
			flowRelease = releaseSlot
			if !p.disp.IsHealthy(name) {
				flowRelease()
				p.updateBackendHealthMetrics(name, false)
				lastErr = fmt.Errorf("backend %q marked unhealthy", name)
				allIncumbentBusy = false
				continue
			}
		}

		resp, err, release, cancel := p.attemptBackend(ctx, tracer, dec, b, headers, body, path, i)
		if err != nil {
			if flowRelease != nil {
				flowRelease()
			}
			p.refreshBackendHealth(name)
			lastErr = err
			if !errors.Is(err, ErrIncumbentBusy) {
				allIncumbentBusy = false
			}
			continue
		}
		if resp.StatusCode >= 500 {
			// Drain and close so the connection is reusable.
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if release != nil {
				release()
			}
			if flowRelease != nil {
				flowRelease()
			}
			cancel()
			p.refreshBackendHealth(name)
			if resp.StatusCode == http.StatusNotImplemented {
				lastErr = fmt.Errorf("%w: %s returned %d", ErrNotImplemented, name, resp.StatusCode)
			} else {
				lastErr = fmt.Errorf("%s returned %d", name, resp.StatusCode)
			}
			allIncumbentBusy = false
			continue
		}
		// Successful response: wrap the body so its Close also
		// cancels the per-attempt context and releases the pool slot.
		// The caller's existing `defer resp.Body.Close()` is enough: no
		// separate cancel plumbing needed, and streaming dispatches keep
		// the deadline (and the pool residency in-flight count) alive
		// until the client finishes reading.
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: func() {
			if release != nil {
				release()
			}
			if flowRelease != nil {
				flowRelease()
			}
			cancel()
		}}
		return b, resp, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no backends attempted")
	} else if allIncumbentBusy {
		// Every backend skipped under IfIdle because its incumbent was busy.
		// Return the sentinel unwrapped so the handler maps it to 503 +
		// Retry-After like the sibling hold-budget timeout, not a 502.
		return last, nil, ErrIncumbentBusy
	}
	return last, nil, lastErr
}

// skippedPoolBackend is one pooled backend skipped during the AnyLoaded
// resident pass, kept with its dispatch depth for fallback ordering and spans.
type skippedPoolBackend struct {
	b     *Backend
	depth int
}

// dispatchWithFallbackAnyLoaded implements poolActivation AnyLoaded. It skips
// pooled backends that are not resident without starting a swap, serves a
// resident or non-pooled backend normally, and loads skipped pooled backends
// under Wait semantics only when no backend in the rule served.
func (p *Proxy) dispatchWithFallbackAnyLoaded(
	ctx context.Context,
	dec *MatchResult,
	headers http.Header,
	body []byte,
	path string,
) (*Backend, *http.Response, error) {
	var lastErr error
	var last *Backend
	skipped := make([]skippedPoolBackend, 0)
	skippedSeen := make(map[string]bool)
	flowActive := p.flow != nil && p.cfg.Policy.FlowControl != nil
	var flowReq flowRequest
	if flowActive {
		flowReq = classifyFlowRequest(p.cfg.Policy.FlowControl, dec, headers)
	}
	tracer := otel.Tracer("model_router.dispatch")
	for i, name := range p.dispatchOrder(dec) {
		if err := ctx.Err(); err != nil {
			return last, nil, err
		}
		b := p.matcher.BackendByName(name)
		if b == nil {
			lastErr = fmt.Errorf("backend %q not configured", name)
			continue
		}
		if !reachesBackend(b, path) {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w; backend %q is %s-tier", ErrPathLocalOnly, name, b.Tier)
			}
			continue
		}
		if !mcpBackendAllowed(ctx, b) {
			if lastErr == nil {
				lastErr = fmt.Errorf("%w: backend %q", errMCPBackendDenied, name)
			}
			continue
		}
		last = b
		if !p.disp.IsHealthy(name) {
			p.updateBackendHealthMetrics(name, false)
			lastErr = fmt.Errorf("backend %q marked unhealthy", name)
			continue
		}
		pooled := b.Pool != nil && p.activator != nil
		var holdDeadline time.Time
		var release func()
		if pooled {
			holdDeadline = time.Now().Add(resolveSwapBudget(b.Pool, p.disp.ResponseHeaderTimeout()))
			holdCtx, holdCancel := context.WithDeadline(ctx, holdDeadline)
			rel, aerr := p.activator.acquire(holdCtx, b.Pool, dec.PoolActivation, false)
			holdCancel()
			if aerr != nil {
				if errors.Is(aerr, ErrNoResidentMember) {
					// Skipping an unloaded member is not a backend failure: no
					// health refresh, quarantine, or busy-skip accounting.
					if !skippedSeen[name] {
						skippedSeen[name] = true
						skipped = append(skipped, skippedPoolBackend{b: b, depth: i})
					}
					continue
				}
				p.refreshBackendHealth(name)
				lastErr = aerr
				continue
			}
			release = rel
		}
		flowRelease, ferr := p.admitFlow(ctx, name, flowActive, flowReq, release)
		if ferr != nil {
			var rej *flowRejectionError
			if errors.As(ferr, &rej) {
				return last, nil, ferr
			}
			lastErr = ferr
			continue
		}
		reacquire := func(rehold bool) (func(), error) {
			hctx, cancel := context.WithDeadline(ctx, holdDeadline)
			defer cancel()
			return p.activator.acquire(hctx, b.Pool, dec.PoolActivation, rehold)
		}
		canRetry := pooled && dec.PoolActivation != PoolActivationIfIdle
		resp, err, rel, cancel := p.attemptBackendWithRelease(ctx, tracer, dec, b, headers, body, path, i,
			release, reacquire, canRetry, holdDeadline)
		if err != nil {
			if flowRelease != nil {
				flowRelease()
			}
			if errors.Is(err, ErrNoResidentMember) {
				if !skippedSeen[name] {
					skippedSeen[name] = true
					skipped = append(skipped, skippedPoolBackend{b: b, depth: i})
				}
				continue
			}
			p.refreshBackendHealth(name)
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if rel != nil {
				rel()
			}
			if flowRelease != nil {
				flowRelease()
			}
			cancel()
			p.refreshBackendHealth(name)
			if resp.StatusCode == http.StatusNotImplemented {
				lastErr = fmt.Errorf("%w: %s returned %d", ErrNotImplemented, name, resp.StatusCode)
			} else {
				lastErr = fmt.Errorf("%s returned %d", name, resp.StatusCode)
			}
			continue
		}
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: func() {
			if rel != nil {
				rel()
			}
			if flowRelease != nil {
				flowRelease()
			}
			cancel()
		}}
		return b, resp, nil
	}

	return p.dispatchAnyLoadedSkipped(ctx, dec, headers, body, path, tracer, skipped, lastErr, last)
}

func (p *Proxy) admitFlow(ctx context.Context, backend string, active bool, req flowRequest, releasePool func()) (func(), error) {
	if !active || !p.flow.bounded(backend) {
		return nil, nil
	}
	releaseSlot, err := p.flow.admit(ctx, backend, req.priority, req.tenant)
	if err != nil {
		if releasePool != nil {
			releasePool()
		}
		return nil, err
	}
	if !p.disp.IsHealthy(backend) {
		releaseSlot()
		if releasePool != nil {
			releasePool()
		}
		p.updateBackendHealthMetrics(backend, false)
		return nil, fmt.Errorf("backend %q marked unhealthy", backend)
	}
	return releaseSlot, nil
}

// skippedMemberIndex returns the position of member's skipped entry in the
// pool identified by poolKey, or -1.
func skippedMemberIndex(skipped []skippedPoolBackend, poolKey, member string) int {
	for i, entry := range skipped {
		if entry.b.Pool != nil && entry.b.Pool.Namespace+"/"+entry.b.Pool.Name == poolKey &&
			entry.b.Pool.Member == member {
			return i
		}
	}
	return -1
}

// filterHealthySkipped drops skipped backends that became unhealthy while the
// resident pass ran, preserving the remaining order and updating lastErr.
func (p *Proxy) filterHealthySkipped(skipped []skippedPoolBackend, lastErr error) ([]skippedPoolBackend, error) {
	kept := skipped[:0]
	for _, entry := range skipped {
		if !p.disp.IsHealthy(entry.b.Name) {
			p.updateBackendHealthMetrics(entry.b.Name, false)
			lastErr = fmt.Errorf("backend %q marked unhealthy", entry.b.Name)
			continue
		}
		kept = append(kept, entry)
	}
	return kept, lastErr
}

// dispatchAnyLoadedSkipped attempts the skipped pooled backends after the
// resident pass served nothing, using acquireAnyLoaded per pool so a member
// that becomes resident during the wait serves the request instead of a swap.
func (p *Proxy) dispatchAnyLoadedSkipped(
	ctx context.Context,
	dec *MatchResult,
	headers http.Header,
	body []byte,
	path string,
	tracer oteltrace.Tracer,
	skipped []skippedPoolBackend,
	lastErr error,
	last *Backend,
) (*Backend, *http.Response, error) {
	flowActive := p.flow != nil && p.cfg.Policy.FlowControl != nil
	var flowReq flowRequest
	if flowActive {
		flowReq = classifyFlowRequest(p.cfg.Policy.FlowControl, dec, headers)
	}
	for len(skipped) > 0 {
		if err := ctx.Err(); err != nil {
			return last, nil, err
		}
		// A backend quarantined while the resident pass ran must not be
		// activated or dispatched by the load pass.
		skipped, lastErr = p.filterHealthySkipped(skipped, lastErr)
		if len(skipped) == 0 {
			break
		}
		first := skipped[0]
		if first.b.Pool == nil || p.activator == nil {
			skipped = skipped[1:]
			continue
		}
		poolKey := first.b.Pool.Namespace + "/" + first.b.Pool.Name
		members := make([]string, 0)
		memberSeen := make(map[string]bool)
		rest := make([]skippedPoolBackend, 0, len(skipped))
		groupHead := first.b
		for _, entry := range skipped {
			if entry.b.Pool != nil && entry.b.Pool.Namespace+"/"+entry.b.Pool.Name == poolKey {
				m := entry.b.Pool.Member
				if !memberSeen[m] {
					memberSeen[m] = true
					members = append(members, m)
				}
				continue
			}
			rest = append(rest, entry)
		}
		holdDeadline := time.Now().Add(resolveSwapBudget(first.b.Pool, p.disp.ResponseHeaderTimeout()))
		holdCtx, holdCancel := context.WithDeadline(ctx, holdDeadline)
		chosenMember, release, attempted, aerr := p.activator.acquireAnyLoaded(holdCtx, first.b.Pool, members)
		holdCancel()
		if aerr != nil {
			lastErr = aerr
			if attempted == "" || errors.Is(aerr, ErrHoldBudgetExceeded) || ctx.Err() != nil {
				// No candidate was allowed by spec.activeMember, or the hold
				// budget is spent: drop this pool's remaining skipped backends
				// instead of starting another full-budget hold on the same slot.
				skipped = rest
				last = groupHead
				continue
			}
			idx := skippedMemberIndex(skipped, poolKey, attempted)
			if idx < 0 {
				idx = 0
			}
			last = skipped[idx].b
			skipped = append(skipped[:idx], skipped[idx+1:]...)
			continue
		}
		idx := skippedMemberIndex(skipped, poolKey, chosenMember)
		if idx < 0 {
			if release != nil {
				release()
			}
			skipped = rest
			last = groupHead
			lastErr = fmt.Errorf("pool %s chosen member %q has no skipped backend", poolKey, chosenMember)
			continue
		}
		chosen := skipped[idx]
		skipped = append(skipped[:idx], skipped[idx+1:]...)
		last = chosen.b
		flowRelease, ferr := p.admitFlow(ctx, chosen.b.Name, flowActive, flowReq, release)
		if ferr != nil {
			var rej *flowRejectionError
			if errors.As(ferr, &rej) {
				return last, nil, ferr
			}
			lastErr = ferr
			continue
		}
		reacquire := func(rehold bool) (func(), error) {
			hctx, cancel := context.WithDeadline(ctx, holdDeadline)
			defer cancel()
			return p.activator.acquire(hctx, chosen.b.Pool, PoolActivationWait, rehold)
		}
		resp, err, rel, cancel := p.attemptBackendWithRelease(ctx, tracer, dec, chosen.b,
			headers, body, path, chosen.depth, release, reacquire, true, holdDeadline)
		if err != nil {
			if flowRelease != nil {
				flowRelease()
			}
			p.refreshBackendHealth(chosen.b.Name)
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if rel != nil {
				rel()
			}
			if flowRelease != nil {
				flowRelease()
			}
			cancel()
			p.refreshBackendHealth(chosen.b.Name)
			if resp.StatusCode == http.StatusNotImplemented {
				lastErr = fmt.Errorf("%w: %s returned %d", ErrNotImplemented, chosen.b.Name, resp.StatusCode)
			} else {
				lastErr = fmt.Errorf("%s returned %d", chosen.b.Name, resp.StatusCode)
			}
			continue
		}
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: func() {
			if rel != nil {
				rel()
			}
			if flowRelease != nil {
				flowRelease()
			}
			cancel()
		}}
		return chosen.b, resp, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no backends attempted")
	}
	return last, nil, lastErr
}

// attemptBackend runs one backend turn: it holds the request until a pooled
// member is resident, dispatches under the per-attempt header deadline, and
// returns the response with the release/cancel plumbing its caller must run
// when done. Only a pooled member under the default activation whose dispatch
// failed before a request byte was written is retried. The first retry
// re-holds the member exactly as a cold member is held; a member the hold found
// Serving that still refuses is redialed for memberRouteGrace with the slot
// kept. The deadline shared with the retries keeps the whole wait inside
// swapBudget.
func (p *Proxy) attemptBackend(
	ctx context.Context,
	tracer oteltrace.Tracer,
	dec *MatchResult,
	b *Backend,
	headers http.Header,
	body []byte,
	path string,
	depth int,
) (*http.Response, error, func(), context.CancelFunc) {
	pooled := b.Pool != nil && p.activator != nil
	var holdDeadline time.Time
	if pooled {
		holdDeadline = time.Now().Add(resolveSwapBudget(b.Pool, p.disp.ResponseHeaderTimeout()))
	}
	// The swap hold has its own budget (pool.SwapBudget), decoupled from the
	// dispatch/response-header timeout so a large cold model load can take
	// minutes without loosening the per-request generation cap. The swap runs
	// under the activator's baseCtx, so cancelling holdCtx once Acquire returns
	// never aborts an in-progress load. The dispatch clock below starts only
	// after the member is resident, so the swap wait never eats the generation
	// budget.
	//
	// rehold marks the hold after a refused dispatch: it skips spec.swapDelay,
	// since the request was already admitted by the first hold.
	hold := func(rehold bool) (func(), error) {
		if !pooled {
			return nil, nil
		}
		holdCtx, holdCancel := context.WithDeadline(ctx, holdDeadline)
		defer holdCancel()
		return p.activator.acquire(holdCtx, b.Pool, dec.PoolActivation, rehold)
	}
	release, aerr := hold(false)
	if aerr != nil {
		return nil, aerr, nil, nil
	}

	// A pooled member under the default activation may retry a dispatch that
	// failed before any request byte was written. Hand off its connection
	// failures until the retry or redials end, so requests arriving while this
	// one is held are not skipped as unhealthy (#2647, #2695).
	canRetry := pooled && dec.PoolActivation != PoolActivationIfIdle
	return p.attemptBackendWithRelease(ctx, tracer, dec, b, headers, body, path, depth,
		release, hold, canRetry, holdDeadline)
}

// attemptBackendWithRelease runs the dispatch/retry loop for b with release
// already holding the member's slot. reacquire obtains a new slot on the retry
// path; it must not be called until the prior release is still held, which the
// loop keeps until the replacement is acquired.
func (p *Proxy) attemptBackendWithRelease(
	ctx context.Context,
	tracer oteltrace.Tracer,
	dec *MatchResult,
	b *Backend,
	headers http.Header,
	body []byte,
	path string,
	depth int,
	release func(),
	reacquire func(rehold bool) (func(), error),
	canRetry bool,
	holdDeadline time.Time,
) (*http.Response, error, func(), context.CancelFunc) {
	var routeDeadline time.Time
	for attempt := 0; ; attempt++ {
		attemptCtx, attemptCancel := context.WithCancel(ctx)
		attemptCtx, applyQuarantine := handOffQuarantine(attemptCtx, ctx, canRetry)
		var headerTimedOut atomic.Bool
		headerTimer := time.AfterFunc(resolveDispatchTimeout(dec, b, p.disp.ResponseHeaderTimeout()), func() {
			headerTimedOut.Store(true)
			attemptCancel()
		})
		_, span := tracer.Start(attemptCtx, "backend.request",
			oteltrace.WithAttributes(
				otelattribute.String("routing.backend.selected", b.Name),
				otelattribute.String("routing.backend.provider", b.Provider),
				otelattribute.String("routing.backend.tier", b.Tier),
				otelattribute.Int("routing.fallback.depth", depth),
			),
		)
		resp, derr := p.disp.Dispatch(attemptCtx, b, http.MethodPost, path, headers, body)
		// Headers arrived (or the attempt failed): the header deadline no
		// longer applies. If the timer fired anyway, the attempt context is
		// already cancelled and the response is unusable.
		if !headerTimer.Stop() && headerTimedOut.Load() {
			if derr == nil {
				_ = resp.Body.Close()
				resp = nil
			}
			derr = fmt.Errorf("%w: waiting for response headers from %s", context.DeadlineExceeded, b.Name)
		}
		span.End()
		if derr == nil {
			return resp, nil, release, attemptCancel
		}
		attemptCancel()
		retry := canRetry && errors.Is(derr, ErrRequestNotSent) && ctx.Err() == nil
		if retry && attempt > 0 {
			// The hold just found the member Serving, yet its Service refused
			// the connection: the EndpointSlice lists the pod before this
			// node's Service dataplane routes to it (#2647). Redial until
			// routeDeadline, keeping the pool slot: released, a request queued
			// for another member could swap this one out before it served
			// anything (#2533).
			if time.Now().Add(p.memberRedialInterval).Before(routeDeadline) {
				if attempt == 1 {
					p.logger.Info("model pool member is Serving but its Service refused the connection; redialing it",
						"router", p.routerName, "namespace", b.Pool.Namespace, "pool", b.Pool.Name, "member", b.Pool.Member,
						"grace", time.Until(routeDeadline).Round(time.Millisecond).String())
				}
				select {
				case <-time.After(p.memberRedialInterval):
					continue
				case <-ctx.Done():
				}
			}
			retry = false
		}
		// Out of grace, or failed otherwise, the last failure is quarantined
		// as any dead backend. A retry still underway leaves it unquarantined
		// for the requests that join it, and a client that left during the
		// wait leaves the backend unquarantined too.
		if !retry {
			applyQuarantine()
		}
		// On the retry path the slot is released only once the hold below has
		// taken a new one, so it is kept on every path (#2533).
		held := release
		release = nil
		if !retry && held != nil {
			held()
		}
		if b.Pool != nil && p.activator != nil && ctx.Err() == nil {
			// A connection-level failure to a pooled backend almost always
			// means its pod is gone (an out-of-band residency change the
			// activator did not drive). Force the next Acquire to re-verify
			// residency so the pool self-heals instead of serving stale 502s
			// until the periodic resync or a proxy restart. A client
			// cancellation says nothing about the pod.
			p.activator.InvalidateResident(b.Pool)
		}
		if !retry {
			return nil, derr, nil, nil
		}
		// The member was drained under the cached belief (the resync window),
		// or its Service does not route to it yet, so hold the request for it
		// rather than failing it through.
		msg := "model pool member refused a dispatch before any request byte; holding the request for it again"
		if dec.PoolActivation == PoolActivationAnyLoaded {
			msg = "model pool member refused a dispatch before any request byte; checking residency"
		}
		p.logger.Info(msg,
			"router", p.routerName, "namespace", b.Pool.Namespace, "pool", b.Pool.Name, "member", b.Pool.Member)
		rel, aerr := reacquire(true)
		if aerr == nil {
			release = rel
		}
		if held != nil {
			held()
		}
		if aerr != nil {
			return nil, aerr, nil, nil
		}
		routeDeadline = time.Now().Add(p.memberRouteGrace)
		if holdDeadline.Before(routeDeadline) {
			routeDeadline = holdDeadline
		}
	}
}

// defaultMemberRedialInterval and defaultMemberRouteGrace pace and bound the
// redials to a Serving member whose Service does not route to it yet. The wait
// is for the node's Service dataplane, not a model load, so it is short and
// independent of swapBudget.
const (
	defaultMemberRedialInterval = 250 * time.Millisecond
	defaultMemberRouteGrace     = 5 * time.Second
)

// cancelOnClose pairs a response body with the cancel func of the
// per-attempt context. The proxy's caller already does
// `defer resp.Body.Close()`, so wrapping the body ensures the
// per-attempt context is released (and the pool slot freed) no later
// than the response is fully consumed, and no sooner.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// resolveDispatchTimeout computes the per-attempt context deadline
// using the resolution order: rule.Timeout || backend.Timeout ||
// proxy default. Zero values fall through to the next level. This
// is the runtime half of #458; the controller already validated
// bounds at apply time so any non-zero value reaching here is sane.
func resolveDispatchTimeout(dec *MatchResult, backend *Backend, proxyDefault time.Duration) time.Duration {
	if dec != nil && dec.Rule != nil && dec.Rule.Timeout > 0 {
		return dec.Rule.Timeout
	}
	if backend != nil && backend.Timeout > 0 {
		return backend.Timeout
	}
	return proxyDefault
}

// resolveSwapBudget returns how long the router may hold a cross-model request
// open while it drains the incumbent and cold-loads the target member. It is
// the pool's SwapBudget when set, decoupled from the response-header
// (generation) timeout so a slow model load does not force operators to inflate
// the generation cap. Falls back to the dispatch default when a pool carries no
// explicit budget, preserving the pre-decoupling behavior.
func resolveSwapBudget(pool *BackendPool, proxyDefault time.Duration) time.Duration {
	if pool != nil && pool.SwapBudget > 0 {
		return pool.SwapBudget
	}
	return proxyDefault
}

// streamResponse copies the upstream response to the client. Returns
// true if we treated the response as a stream (set SSE-friendly headers
// and flushed after every chunk), the copy's error (wrapped in
// errClientWrite when writing to the client failed), and the time the
// first body byte was written to the client, or the zero time when the
// body never wrote a byte (#2677). The decision is driven by the
// request's "stream": true flag and the upstream Content-Type.
func streamResponse(w http.ResponseWriter, resp *http.Response, requestedStream bool) (bool, error, time.Time) {
	upstreamCT := resp.Header.Get("Content-Type")
	isSSE := strings.HasPrefix(upstreamCT, "text/event-stream")
	isStream := requestedStream || isSSE

	// Forward upstream headers (except hop-by-hop).
	for k, vals := range resp.Header {
		if hopByHop[strings.ToLower(k)] {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	if isStream && w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(resp.StatusCode)

	cw := &clientWriter{w: w}
	if !isStream {
		_, err := io.Copy(cw, resp.Body)
		return false, cw.wrap(err), cw.firstByte()
	}

	var flush func()
	if f, ok := w.(http.Flusher); ok {
		flush = f.Flush
	}
	_, err := PipeBody(cw, resp.Body, flush)
	return true, cw.wrap(err), cw.firstByte()
}

// errClientWrite marks a response copy that failed writing to the client,
// as opposed to reading the upstream body.
var errClientWrite = errors.New("writing response to client")

// clientWriter records whether a write to the client failed, so a copy error
// can be attributed to the side that raised it, and when the first body byte
// reached the client, which is the router's time to first token (#2677).
type clientWriter struct {
	w      io.Writer
	failed bool
	// firstAt is written only from the handler goroutine: both the
	// non-streaming io.Copy and the streaming PipeBody run synchronously
	// inside streamResponse, so it needs no lock.
	firstAt time.Time
}

func (c *clientWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	// A partial write (n > 0 with an error) still delivered body bytes to
	// the client, so it counts as the first byte even though the copy is
	// already failed.
	if n > 0 && c.firstAt.IsZero() {
		c.firstAt = time.Now()
	}
	if err != nil {
		c.failed = true
	}
	return n, err
}

// firstByte returns when the client received its first body byte, or the
// zero time when no body byte was ever written.
func (c *clientWriter) firstByte() time.Time { return c.firstAt }

func (c *clientWriter) wrap(err error) error {
	if err != nil && c.failed {
		return fmt.Errorf("%w: %w", errClientWrite, err)
	}
	return err
}

// audit emits one structured log line per request. Sink configuration
// (file, OTLP) lands with #434; for the MVP we always log to the proxy
// stdout via slog.
func (p *Proxy) audit(
	f RequestFeatures,
	dec MatchResult,
	chosen *Backend,
	statusCode int,
	outcome string,
	elapsed time.Duration,
	ba budgetAudit,
	extra ...any,
) {
	attrs := []any{
		"model", f.Model,
		"classification", f.Classification,
		"taskComplexity", f.TaskComplexity,
		"status", statusCode,
		"outcome", outcome,
		"latencyMs", elapsed.Milliseconds(),
	}
	if f.ClientAddr != "" {
		attrs = append(attrs, "client", f.ClientAddr)
	}
	if f.Caller != "" {
		attrs = append(attrs, "caller", f.Caller)
	}
	if f.ClassificationSource != "" {
		attrs = append(attrs, "classificationSource", f.ClassificationSource)
	}
	if f.ClassificationScored {
		attrs = append(attrs, "classificationConfidence", f.ClassificationConfidence)
	}
	if dec.Rule != nil {
		attrs = append(attrs, "rule", dec.Rule.Name)
	}
	if chosen != nil {
		attrs = append(attrs, "backend", chosen.Name, "backendTier", chosen.Tier)
	}
	// Budget outcome: the exhausted cap on a rejected request, the charged
	// tokens and USD on a served one, or the uncharged marker when the
	// upstream reported no usage.
	if ba.Exhausted != "" {
		attrs = append(attrs, "budgetExhausted", ba.Exhausted)
	}
	if ba.Tokens > 0 || ba.USD > 0 {
		attrs = append(attrs, "budgetTokens", ba.Tokens, "budgetUSD", ba.USD)
	}
	if ba.Uncharged {
		attrs = append(attrs, "budgetUncharged", true)
	}
	// The resolved per-request deadline is informative regardless of
	// outcome: on success it shows the budget that DID land, on
	// timeout it shows the budget that DIDN'T suffice. Operators
	// debugging "why did this rule 504?" can grep audit logs for
	// `timeoutMs=<expected>` and reconcile vs the CRD spec.
	attrs = append(attrs, "timeoutMs",
		resolveDispatchTimeout(&dec, chosen, p.disp.ResponseHeaderTimeout()).Milliseconds())
	attrs = append(attrs, extra...)
	p.logger.Info("router.dispatch", attrs...)
}

// metricClassification returns the classification metric label: raw for
// non-MCP requests, bounded by config for MCP tool calls.
func (p *Proxy) metricClassification(ctx context.Context, f *RequestFeatures) string {
	if isMCPRequestContext(ctx) {
		return p.cfg.classificationMetricLabel(f.Classification)
	}
	return f.Classification
}

// observeRequest records the llmkube_router_requests_total counter and
// llmkube_router_request_duration_seconds histogram for a request the router
// answered, served or not.
func (p *Proxy) observeRequest(ctx context.Context, f *RequestFeatures, dec *MatchResult, chosen *Backend, outcome string, elapsed time.Duration) {
	ruleName := ""
	if dec.Rule != nil {
		ruleName = dec.Rule.Name
	}
	backendName := ""
	if chosen != nil {
		backendName = chosen.Name
	}
	classification := p.metricClassification(ctx, f)
	prommetrics.RouterRequestsTotal.WithLabelValues(
		p.routerName, ruleName, backendName, classification, outcome,
	).Inc()
	prommetrics.RouterRequestDuration.WithLabelValues(
		p.routerName, ruleName, backendName,
	).Observe(elapsed.Seconds())
	if f.ClassificationSource != "" {
		prommetrics.RouterClassifiedRequestsTotal.WithLabelValues(
			p.routerName, f.ClassificationSource, p.cfg.classificationMetricLabel(f.Classification),
		).Inc()
	}
	if f.ClassificationScored {
		prommetrics.RouterClassificationConfidence.WithLabelValues(
			p.routerName, f.ClassificationSource,
		).Observe(f.ClassificationConfidence)
	}
	// Refresh the per-backend health gauge to reflect the dispatcher's
	// current quarantine state. The dispatcher already flipped the
	// atomic.Bool on Dispatch return (healthy on 2xx, unhealthy on 5xx
	// or connect failure), so this just reads the live state.
	if chosen != nil {
		p.refreshBackendHealth(chosen.Name)
	}
	p.updateActiveBackendsMetrics()
}

// observeClassifierError records a failed classification stage by bounded
// reason.
func (p *Proxy) observeClassifierError(reason string) {
	if reason == "" {
		reason = classifierReasonUnavailable
	}
	prommetrics.RouterClassifierErrorsTotal.WithLabelValues(p.routerName, reason).Inc()
}

// observeFailClosed records the llmkube_router_fail_closed_total counter
// when a request is rejected by the fail-closed gate.
func (p *Proxy) observeFailClosed(ctx context.Context, f *RequestFeatures, dec *MatchResult) {
	ruleName := ""
	if dec.Rule != nil {
		ruleName = dec.Rule.Name
	}
	prommetrics.RouterFailClosedTotal.WithLabelValues(
		p.routerName, ruleName, p.metricClassification(ctx, f),
	).Inc()
}

// refreshBackendHealth sets the llmkube_router_backend_health gauge of the
// named backend from the dispatcher's current state.
func (p *Proxy) refreshBackendHealth(name string) {
	p.updateBackendHealthMetrics(name, p.disp.IsHealthy(name))
}

// updateBackendHealthMetrics sets the llmkube_router_backend_health gauge
// for the named backend to 1 (healthy) or 0 (unhealthy).
func (p *Proxy) updateBackendHealthMetrics(name string, healthy bool) {
	val := 0.0
	if healthy {
		val = 1.0
	}
	prommetrics.RouterBackendHealth.WithLabelValues(p.routerName, name).Set(val)
}

// updateActiveBackendsMetrics sets the llmkube_router_active_backends
// gauge for each tier based on the current health of backends in that
// tier. A configured tier with no healthy backend is set to 0.
func (p *Proxy) updateActiveBackendsMetrics() {
	tierCount := map[string]int{}
	for _, b := range p.cfg.Backends {
		n := tierCount[b.Tier]
		if p.disp.IsHealthy(b.Name) {
			n++
		}
		tierCount[b.Tier] = n
	}
	for tier, count := range tierCount {
		prommetrics.RouterActiveBackends.WithLabelValues(p.routerName, tier).Set(float64(count))
	}
}

// isAnthropicPath reports whether path is an Anthropic Messages API route.
func isAnthropicPath(path string) bool {
	return path == "/v1/messages" || strings.HasPrefix(path, "/v1/messages/")
}

// writeErrorFor writes an error the router itself produces in the shape of
// the API the client called: Anthropic clients parse
// {"type":"error","error":{"type","message"}}.
func writeErrorFor(anthropic bool, w http.ResponseWriter, code int, msg string) {
	if !anthropic {
		writeError(w, code, msg)
		return
	}
	errType := "api_error"
	switch {
	case code == http.StatusBadRequest:
		errType = "invalid_request_error"
	case code == http.StatusNotFound:
		errType = "not_found_error"
	case code == http.StatusRequestEntityTooLarge:
		errType = "request_too_large"
	case code == http.StatusTooManyRequests:
		errType = "rate_limit_error"
	case code == http.StatusServiceUnavailable:
		errType = "overloaded_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": msg},
	})
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"code": code, "message": msg},
	})
	_, _ = w.Write(body)
}

// responseOutcome names how a response whose headers reached the client
// ended. A client that leaves mid-response cancels the request context, and
// the upstream read then fails on that context, so the context is checked
// before the error's side. ErrStreamIdle is the idle guard aborting an
// upstream that went silent; any other read error is the upstream breaking
// off (#2281).
func responseOutcome(ctx context.Context, streamed bool, copyErr error) string {
	switch {
	case copyErr == nil && streamed:
		return "ok_stream"
	case copyErr == nil:
		return "ok"
	case errors.Is(copyErr, errMCPResponseTooLarge):
		return "upstream_error"
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(copyErr, errClientWrite):
		return "client_cancelled"
	case errors.Is(copyErr, ErrStreamIdle):
		return "timeout"
	default:
		return "upstream_error"
	}
}
