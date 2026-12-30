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

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/agent/ingress"
)

// Placeholders a MetalRuntime template may carry, each replaced by the value
// of the InferenceService it serves.
const (
	placeholderModelPath   = "modelPath"
	placeholderPort        = "port"
	placeholderBindHost    = "bindHost"
	placeholderContextSize = "contextSize"
	placeholderServedModel = "servedModel"
	placeholderName        = "name"
	placeholderNamespace   = "namespace"
	placeholderMemoryMiB   = "memoryMiB"
)

// argsPlaceholderNames are the placeholders spec.args takes.
var argsPlaceholderNames = []string{
	placeholderModelPath, placeholderPort, placeholderBindHost, placeholderContextSize,
	placeholderServedModel, placeholderName, placeholderNamespace, placeholderMemoryMiB,
}

// lifecyclePlaceholderNames are the placeholders an exec lifecycle handler
// takes: spec.args's but {bindHost}, which only a process the agent starts
// binds.
var lifecyclePlaceholderNames = []string{
	placeholderModelPath, placeholderPort, placeholderContextSize, placeholderServedModel,
	placeholderName, placeholderNamespace, placeholderMemoryMiB,
}

// execProbePlaceholderNames are the placeholders an exec probe takes: the
// values a probe of an adopted engine can still be given.
var execProbePlaceholderNames = []string{
	placeholderPort, placeholderServedModel, placeholderModelPath, placeholderName, placeholderNamespace,
}

// placeholderRE matches a placeholder in a template element. Braces around
// anything but an identifier (a JSON object, for example) are literal.
var placeholderRE = regexp.MustCompile(`\{([A-Za-z][A-Za-z0-9]*)\}`)

// minimumGraceAfterPreStop is the least time an engine gets between SIGTERM
// and SIGKILL when preStop used up its grace period, as the kubelet gives.
const minimumGraceAfterPreStop = 2 * time.Second

// resolvedMetalRuntime is a MetalRuntime as this host runs it: its spec, its
// probes and lifecycle handlers as Kubernetes types with the probe defaults
// applied, and the path each program it runs resolved to.
type resolvedMetalRuntime struct {
	Name string
	Spec inferencev1alpha1.MetalRuntimeSpec
	// Probes are the spec's probes, or defaultMetalRuntimeProbes when it
	// sets none, with the kubelet's field defaults.
	Probes metalRuntimeProbes
	// PostStart and PreStop are the spec's lifecycle handlers.
	PostStart *corev1.LifecycleHandler
	PreStop   *corev1.LifecycleHandler
	// ProgramPaths maps spec.binary and the command[0] of every exec probe
	// and exec lifecycle handler to the path it resolved to.
	ProgramPaths map[string]string
}

// newResolvedMetalRuntime converts spec's probes and lifecycle handlers and
// validates the result; ProgramPaths is left for the caller to fill.
func newResolvedMetalRuntime(name string, spec inferencev1alpha1.MetalRuntimeSpec) (resolvedMetalRuntime, error) {
	rt := resolvedMetalRuntime{
		Name: name,
		Spec: *spec.DeepCopy(),
		Probes: withMetalRuntimeProbeDefaults(metalRuntimeProbes{
			Startup:   spec.StartupProbe.CoreV1Probe(),
			Readiness: spec.ReadinessProbe.CoreV1Probe(),
			Liveness:  spec.LivenessProbe.CoreV1Probe(),
		}),
	}
	if lc := spec.Lifecycle; lc != nil {
		rt.PostStart, rt.PreStop = lc.PostStart.CoreV1LifecycleHandler(), lc.PreStop.CoreV1LifecycleHandler()
	}
	if err := validateMetalRuntime(rt); err != nil {
		return resolvedMetalRuntime{}, err
	}
	return rt, nil
}

// isDaemon reports whether the MetalRuntime is a daemon the agent loads
// models into rather than a binary it starts.
func (rt resolvedMetalRuntime) isDaemon() bool {
	return rt.Spec.Daemon != nil
}

// digest is a hash of the spec and the resolved program paths, so an edit to
// the MetalRuntime, or a program moving on the host, changes it.
func (rt resolvedMetalRuntime) digest() string {
	b, err := json.Marshal(struct {
		Spec         inferencev1alpha1.MetalRuntimeSpec
		ProgramPaths map[string]string
	}{rt.Spec, rt.ProgramPaths})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// gracePeriod is spec.terminationGracePeriodSeconds, or stopGracePeriod.
func (rt resolvedMetalRuntime) gracePeriod() time.Duration {
	if s := rt.Spec.TerminationGracePeriodSeconds; s != nil && *s > 0 {
		return time.Duration(*s) * time.Second
	}
	return stopGracePeriod
}

// enginePort is the daemon's port, or 0 for a binary, whose port the agent
// picks.
func (rt resolvedMetalRuntime) enginePort() int {
	if rt.Spec.Daemon != nil {
		return int(rt.Spec.Daemon.Port)
	}
	return 0
}

// apiPrefix is the daemon's spec.daemon.apiPrefix, "" for /v1 and for a
// binary.
func (rt resolvedMetalRuntime) apiPrefix() string {
	if rt.Spec.Daemon == nil || rt.Spec.Daemon.APIPrefix == openAIPathPrefix {
		return ""
	}
	return rt.Spec.Daemon.APIPrefix
}

// engineRoutes returns spec.routes as the ingress takes them.
func (rt resolvedMetalRuntime) engineRoutes() []ingress.EngineRoute {
	if len(rt.Spec.Routes) == 0 {
		return nil
	}
	routes := make([]ingress.EngineRoute, 0, len(rt.Spec.Routes))
	for _, route := range rt.Spec.Routes {
		routes = append(routes, ingress.EngineRoute{Method: route.Method, Path: route.Path})
	}
	return routes
}

// openAIPathPrefix is the path prefix of the OpenAI-compatible routes clients
// and the router send.
const openAIPathPrefix = "/v1"

// templates returns every template the MetalRuntime runs: its args and the
// command of each exec lifecycle handler and exec probe.
func (rt resolvedMetalRuntime) templates() [][]string {
	out := [][]string{rt.Spec.Args}
	for _, h := range []*corev1.LifecycleHandler{rt.PostStart, rt.PreStop} {
		if h != nil && h.Exec != nil {
			out = append(out, h.Exec.Command)
		}
	}
	for _, p := range []*corev1.Probe{rt.Probes.Startup, rt.Probes.Readiness, rt.Probes.Liveness} {
		if p != nil && p.Exec != nil {
			out = append(out, p.Exec.Command)
		}
	}
	return out
}

// usesPlaceholder reports whether any template of the MetalRuntime carries
// {placeholder}.
func (rt resolvedMetalRuntime) usesPlaceholder(placeholder string) bool {
	token := "{" + placeholder + "}"
	for _, template := range rt.templates() {
		for _, element := range template {
			if strings.Contains(element, token) {
				return true
			}
		}
	}
	return false
}

// validateMetalRuntime refuses a MetalRuntime the agent cannot run as
// written: the CRD's own rules, for a server that predates them, and the
// placeholder, env, memory, probe and lifecycle rules the CRD does not check.
func validateMetalRuntime(rt resolvedMetalRuntime) error {
	spec := rt.Spec
	switch {
	case (spec.Binary == "") == (spec.Daemon == nil):
		return errors.New("set exactly one of spec.binary and spec.daemon")
	case spec.Daemon != nil && len(spec.Args) > 0:
		return errors.New("spec.args is the argument template of spec.binary; a daemon takes none")
	case spec.Daemon != nil && (spec.Lifecycle == nil || spec.Lifecycle.PostStart == nil ||
		spec.Lifecycle.PreStop == nil):
		return errors.New("a daemon needs lifecycle.postStart, which loads a model into it, " +
			"and lifecycle.preStop, which unloads it")
	}
	if err := checkPlaceholders("spec.args", spec.Args, argsPlaceholderNames); err != nil {
		return err
	}
	for i, route := range spec.Routes {
		if err := validateMetalRuntimeRoute(route); err != nil {
			return fmt.Errorf("spec.routes[%d]: %w", i, err)
		}
	}
	for name := range spec.Env {
		if !envNameRE.MatchString(name) {
			return fmt.Errorf("spec.env name %q must match %s", name, envNameRE.String())
		}
	}
	if err := validateMetalRuntimeMemory(spec.Memory); err != nil {
		return err
	}
	for _, p := range []struct {
		kind  string
		probe *corev1.Probe
	}{{probeKindStartup, rt.Probes.Startup}, {probeKindReadiness, rt.Probes.Readiness},
		{probeKindLiveness, rt.Probes.Liveness}} {
		if err := validateMetalRuntimeProbe(p.kind, p.probe, probeFromMetalRuntime); err != nil {
			return err
		}
	}
	if err := validateLifecycleHandler(lifecycleHookPostStart, rt.PostStart); err != nil {
		return err
	}
	return validateLifecycleHandler(lifecycleHookPreStop, rt.PreStop)
}

// checkPlaceholders refuses a template element carrying a placeholder not in
// allowed.
func checkPlaceholders(field string, template, allowed []string) error {
	for i, element := range template {
		for _, m := range placeholderRE.FindAllStringSubmatch(element, -1) {
			if !slices.Contains(allowed, m[1]) {
				return fmt.Errorf("%s[%d] %q has unknown placeholder {%s}; %s takes {%s}",
					field, i, element, m[1], field, strings.Join(allowed, "} {"))
			}
		}
	}
	return nil
}

// validateMetalRuntimeRoute refuses a route the CRD would: a method other
// than GET or POST, or a path that is not absolute and canonical or carries a
// query.
func validateMetalRuntimeRoute(route inferencev1alpha1.MetalRuntimeRoute) error {
	if route.Method != http.MethodGet && route.Method != http.MethodPost {
		return fmt.Errorf("method %q must be GET or POST", route.Method)
	}
	if !strings.HasPrefix(route.Path, "/") || route.Path == "/" || route.Path != path.Clean(route.Path) ||
		strings.ContainsAny(route.Path, "?#%") {
		return fmt.Errorf("path %q must be absolute and canonical, with no trailing slash or query", route.Path)
	}
	return nil
}

func validateMetalRuntimeMemory(memory inferencev1alpha1.MetalRuntimeMemory) error {
	switch {
	case memory.ResidentBytes == nil && memory.ModelFileFraction == "":
		return errors.New("spec.memory sets neither residentBytes nor modelFileFraction")
	case memory.ResidentBytes != nil && memory.ModelFileFraction != "":
		return errors.New("spec.memory sets both residentBytes and modelFileFraction; set one")
	case memory.ResidentBytes != nil:
		if memory.ResidentBytes.Sign() <= 0 {
			return fmt.Errorf("spec.memory.residentBytes %s is not positive", memory.ResidentBytes.String())
		}
		return nil
	}
	if _, err := parseModelFileFraction(memory.ModelFileFraction); err != nil {
		return err
	}
	return nil
}

func parseModelFileFraction(value string) (float64, error) {
	fraction, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(fraction) || math.IsInf(fraction, 0) || fraction <= 0 {
		return 0, fmt.Errorf("spec.memory.modelFileFraction %q is not a positive number", value)
	}
	return fraction, nil
}

// withMetalRuntimeProbeDefaults gives a MetalRuntime that sets no probe the
// default probes, and every probe it sets the kubelet's field defaults.
func withMetalRuntimeProbeDefaults(probes metalRuntimeProbes) metalRuntimeProbes {
	if probes.Startup == nil && probes.Readiness == nil && probes.Liveness == nil {
		return defaultMetalRuntimeProbes()
	}
	return metalRuntimeProbes{
		Startup:   withProbeDefaults(probes.Startup),
		Readiness: withProbeDefaults(probes.Readiness),
		Liveness:  withProbeDefaults(probes.Liveness),
	}
}

// templateValues are the values the placeholders of a MetalRuntime's
// templates take for one InferenceService.
type templateValues struct {
	ModelPath   string
	Port        int
	BindHost    string
	ContextSize int
	ServedModel string
	Name        string
	Namespace   string
	// MemoryBytes is the charge memory admission took for the service.
	MemoryBytes uint64
}

// renderTemplate returns template with every placeholder replaced by its
// value. A {contextSize} with no context size, or a {memoryMiB} with no
// memory charge, is an error.
func renderTemplate(template []string, values templateValues) ([]string, error) {
	for _, element := range template {
		if strings.Contains(element, "{"+placeholderContextSize+"}") && values.ContextSize <= 0 {
			return nil, fmt.Errorf("the MetalRuntime passes {%s} and the InferenceService sets no spec.contextSize",
				placeholderContextSize)
		}
		if strings.Contains(element, "{"+placeholderMemoryMiB+"}") && values.MemoryBytes == 0 {
			return nil, fmt.Errorf("the MetalRuntime passes {%s} and memory admission charged it nothing "+
				"(--memory-check-mode warn after a failed estimate)", placeholderMemoryMiB)
		}
	}
	placeholderValues := map[string]string{
		placeholderModelPath:   values.ModelPath,
		placeholderPort:        strconv.Itoa(values.Port),
		placeholderBindHost:    values.BindHost,
		placeholderContextSize: strconv.Itoa(values.ContextSize),
		placeholderServedModel: values.ServedModel,
		placeholderName:        values.Name,
		placeholderNamespace:   values.Namespace,
		placeholderMemoryMiB:   strconv.FormatUint(values.MemoryBytes/(1024*1024), 10),
	}
	rendered := make([]string, len(template))
	for i, element := range template {
		rendered[i] = placeholderRE.ReplaceAllStringFunc(element, func(token string) string {
			if v, ok := placeholderValues[token[1:len(token)-1]]; ok {
				return v
			}
			return token
		})
	}
	return rendered, nil
}

// metalRuntimeMemoryEstimate is the charge memory admission takes for a
// MetalRuntime service: ResidentBytes as is, or ModelFileFraction of
// modelFileBytes plus engineOverheadBytes.
func metalRuntimeMemoryEstimate(memory inferencev1alpha1.MetalRuntimeMemory, modelFileBytes uint64) MemoryEstimate {
	if memory.ResidentBytes != nil {
		resident := uint64(memory.ResidentBytes.Value()) //nolint:gosec // G115: validated positive
		return MemoryEstimate{WeightsBytes: resident, TotalBytes: resident}
	}
	fraction, _ := parseModelFileFraction(memory.ModelFileFraction)
	weights := uint64(math.Ceil(float64(modelFileBytes) * fraction))
	return MemoryEstimate{
		WeightsBytes:  weights,
		OverheadBytes: engineOverheadBytes,
		TotalBytes:    weights + engineOverheadBytes,
	}
}

// metalRuntimeEnvEntries returns spec.env as NAME=value entries, sorted by
// name.
func metalRuntimeEnvEntries(spec inferencev1alpha1.MetalRuntimeSpec) []string {
	entries := make([]string, 0, len(spec.Env))
	for name, value := range spec.Env {
		entries = append(entries, name+"="+value)
	}
	slices.Sort(entries)
	return entries
}
