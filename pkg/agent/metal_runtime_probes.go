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
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Probe field defaults, as the kubelet applies them.
const (
	probeDefaultPeriodSeconds    = 10
	probeDefaultTimeoutSeconds   = 1
	probeDefaultSuccessThreshold = 1
	probeDefaultFailureThreshold = 3
)

// The probes a MetalRuntime gets when it sets none: a startup probe on GET
// /health every 2s for up to 10 minutes, and a readiness probe on the same
// path with the kubelet defaults.
const (
	defaultProbePath                    = "/health"
	defaultStartupProbePeriodSeconds    = 2
	defaultStartupProbeFailureThreshold = 300
)

// Probe kinds, as messages name them.
const (
	probeKindStartup   = "startup"
	probeKindReadiness = "readiness"
	probeKindLiveness  = "liveness"
)

// Lifecycle hooks, as messages name them.
const (
	lifecycleHookPostStart = "postStart"
	lifecycleHookPreStop   = "preStop"
)

// errProbeFailed reports a probe that reached its failureThreshold.
var errProbeFailed = errors.New("probe failed")

// metalRuntimeProbes are the probes the agent runs for one MetalRuntime
// service, each in corev1.Probe semantics.
type metalRuntimeProbes struct {
	Startup   *corev1.Probe `json:"startup,omitempty"`
	Readiness *corev1.Probe `json:"readiness,omitempty"`
	Liveness  *corev1.Probe `json:"liveness,omitempty"`
}

// metalRuntimeProbeTarget is what one MetalRuntime service is probed at, and
// what its exec probes and exec lifecycle handlers run with.
type metalRuntimeProbeTarget struct {
	// Port is the engine's or the daemon's port: the port of a probe or an
	// httpGet handler that names none, and the {port} of an exec probe.
	Port int
	// Values fill an exec probe command's other placeholders.
	Values templateValues
	// Env is the environment an exec probe or handler runs with: the
	// engine's.
	Env []string
	// Programs resolves an exec command's command[0].
	Programs binaryRules
}

// defaultMetalRuntimeProbes returns the probes of a MetalRuntime that sets
// none.
func defaultMetalRuntimeProbes() metalRuntimeProbes {
	httpGet := func() corev1.ProbeHandler {
		return corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: defaultProbePath}}
	}
	startup := &corev1.Probe{
		ProbeHandler:     httpGet(),
		PeriodSeconds:    defaultStartupProbePeriodSeconds,
		FailureThreshold: defaultStartupProbeFailureThreshold,
	}
	return metalRuntimeProbes{
		Startup:   withProbeDefaults(startup),
		Readiness: withProbeDefaults(&corev1.Probe{ProbeHandler: httpGet()}),
	}
}

// withProbeDefaults returns a copy of probe with every unset period, timeout
// and threshold at the kubelet default. Nil stays nil.
func withProbeDefaults(probe *corev1.Probe) *corev1.Probe {
	if probe == nil {
		return nil
	}
	p := probe.DeepCopy()
	if p.PeriodSeconds == 0 {
		p.PeriodSeconds = probeDefaultPeriodSeconds
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = probeDefaultTimeoutSeconds
	}
	if p.SuccessThreshold == 0 {
		p.SuccessThreshold = probeDefaultSuccessThreshold
	}
	if p.FailureThreshold == 0 {
		p.FailureThreshold = probeDefaultFailureThreshold
	}
	return p
}

// probeAuthor is who wrote a probe, which decides what it may do.
type probeAuthor int

const (
	// probeFromMetalRuntime is a probe of a MetalRuntime, written by whoever
	// may edit MetalRuntimes.
	probeFromMetalRuntime probeAuthor = iota
	// probeFromInferenceService is a spec.probeOverrides probe, written by
	// whoever may edit InferenceServices.
	probeFromInferenceService
)

// validateMetalRuntimeProbe refuses a probe the agent cannot run as the
// kubelet would, or one its author may not write.
func validateMetalRuntimeProbe(kind string, probe *corev1.Probe, author probeAuthor) error {
	if probe == nil {
		return nil
	}
	h := probe.ProbeHandler
	handlers := 0
	for _, set := range []bool{h.HTTPGet != nil, h.TCPSocket != nil, h.Exec != nil, h.GRPC != nil} {
		if set {
			handlers++
		}
	}
	if handlers != 1 {
		return fmt.Errorf("%s probe sets %d of httpGet, tcpSocket, exec and grpc; set exactly one", kind, handlers)
	}
	if err := validateProbeTiming(kind, probe); err != nil {
		return err
	}
	switch {
	case h.GRPC != nil:
		return fmt.Errorf("%s probe uses grpc, which MetalRuntimes do not support; use httpGet, tcpSocket or exec", kind)
	case h.HTTPGet != nil:
		if err := validateHTTPGetAction(kind+" probe", h.HTTPGet); err != nil {
			return err
		}
		return validateProbePort(kind, "httpGet", h.HTTPGet.Port, author)
	case h.TCPSocket != nil:
		if h.TCPSocket.Host != "" {
			return fmt.Errorf("%s probe tcpSocket host %q: MetalRuntime engines are probed on 127.0.0.1; remove host",
				kind, h.TCPSocket.Host)
		}
		return validateProbePort(kind, "tcpSocket", h.TCPSocket.Port, author)
	}
	return validateExecCommand(kind+" probe", h.Exec.Command, execProbePlaceholderNames)
}

// validateHTTPGetAction refuses an httpGet the agent cannot send: one over
// HTTPS or to another host than 127.0.0.1.
func validateHTTPGetAction(what string, action *corev1.HTTPGetAction) error {
	if action.Scheme != "" && action.Scheme != corev1.URISchemeHTTP {
		return fmt.Errorf("%s httpGet scheme %s is not supported; MetalRuntime engines are reached over HTTP",
			what, action.Scheme)
	}
	if action.Host != "" {
		return fmt.Errorf("%s httpGet host %q: MetalRuntime engines are reached on 127.0.0.1; remove host",
			what, action.Host)
	}
	return nil
}

// validateExecCommand refuses an empty exec command, a command[0] that is not
// a bare program name, and a placeholder outside allowed.
func validateExecCommand(what string, command, allowed []string) error {
	if len(command) == 0 {
		return fmt.Errorf("%s exec command is empty", what)
	}
	if !bareProgramNameRE.MatchString(command[0]) {
		return fmt.Errorf("%s exec command[0] %q must be a bare program name, looked up on the agent's $PATH, "+
			"with no directory or placeholder", what, command[0])
	}
	return checkPlaceholders(what+" exec command", command, allowed)
}

// validateLifecycleHandler refuses a lifecycle handler the agent cannot run as
// the kubelet would: none or several of exec, httpGet and sleep, a tcpSocket
// handler, which Kubernetes deprecated, and a sleep of no time.
func validateLifecycleHandler(hook string, h *corev1.LifecycleHandler) error {
	if h == nil {
		return nil
	}
	what := "lifecycle." + hook
	if h.TCPSocket != nil {
		return fmt.Errorf("%s uses tcpSocket, which Kubernetes deprecated for lifecycle hooks and MetalRuntimes do "+
			"not support; use exec, httpGet or sleep", what)
	}
	handlers := 0
	for _, set := range []bool{h.Exec != nil, h.HTTPGet != nil, h.Sleep != nil} {
		if set {
			handlers++
		}
	}
	if handlers != 1 {
		return fmt.Errorf("%s sets %d of exec, httpGet and sleep; set exactly one", what, handlers)
	}
	switch {
	case h.HTTPGet != nil:
		if err := validateHTTPGetAction(what, h.HTTPGet); err != nil {
			return err
		}
		if p := h.HTTPGet.Port; p.Type == intstr.Int && p.IntVal < 0 {
			return fmt.Errorf("%s httpGet port %d is negative", what, p.IntVal)
		}
		return nil
	case h.Sleep != nil:
		if h.Sleep.Seconds <= 0 {
			return fmt.Errorf("%s sleep seconds %d must be positive", what, h.Sleep.Seconds)
		}
		return nil
	}
	return validateExecCommand(what, h.Exec.Command, lifecyclePlaceholderNames)
}

// validateProbeTiming refuses a negative delay, period, timeout or threshold,
// and, as the API server does for a pod, a successThreshold above 1 on a
// startup or liveness probe.
func validateProbeTiming(kind string, probe *corev1.Probe) error {
	fields := []struct {
		name  string
		value int32
	}{
		{"initialDelaySeconds", probe.InitialDelaySeconds}, {"periodSeconds", probe.PeriodSeconds},
		{"timeoutSeconds", probe.TimeoutSeconds}, {"successThreshold", probe.SuccessThreshold},
		{"failureThreshold", probe.FailureThreshold},
	}
	for _, f := range fields {
		if f.value < 0 {
			return fmt.Errorf("%s probe %s %d is negative", kind, f.name, f.value)
		}
	}
	if kind != probeKindReadiness && probe.SuccessThreshold > 1 {
		return fmt.Errorf("%s probe successThreshold must be 1", kind)
	}
	return nil
}

// validateProbePort refuses a negative port, and a numeric port in a probe
// from an InferenceService: it may probe only the engine's own port.
func validateProbePort(kind, handler string, port intstr.IntOrString, author probeAuthor) error {
	if port.Type == intstr.Int && port.IntVal < 0 {
		return fmt.Errorf("%s probe %s port %d is negative", kind, handler, port.IntVal)
	}
	if author == probeFromInferenceService && port.Type == intstr.Int && port.IntVal != 0 {
		return fmt.Errorf("%s probe %s port %d: a probe from the InferenceService may probe only the "+
			"engine's port; leave port unset, 0 or a name", kind, handler, port.IntVal)
	}
	return nil
}

// probePort is the port a probe dials: its own numeric port, or for an unset,
// zero or named port the engine's.
func probePort(port intstr.IntOrString, enginePort int) int {
	if port.Type == intstr.Int && port.IntVal > 0 {
		return int(port.IntVal)
	}
	return enginePort
}

// runMetalRuntimeProbe runs probe once against target, within its
// timeoutSeconds, and returns nil when it succeeds as the kubelet decides: an
// HTTP status of 200-399, a TCP connection, an exit status of 0.
func runMetalRuntimeProbe(ctx context.Context, probe *corev1.Probe, target metalRuntimeProbeTarget) error {
	timeout := time.Duration(max(probe.TimeoutSeconds, 1)) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	h := probe.ProbeHandler
	switch {
	case h.HTTPGet != nil:
		return runHTTPGetProbe(ctx, h.HTTPGet, target.Port)
	case h.TCPSocket != nil:
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(probePort(h.TCPSocket.Port, target.Port)))
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		return conn.Close()
	case h.Exec != nil:
		values := target.Values
		values.Port = target.Port
		command, err := renderTemplate(h.Exec.Command, values)
		if err != nil {
			return err
		}
		return runExecCommand(ctx, "exec probe", command, target)
	}
	return errors.New("probe sets no supported handler")
}

func runHTTPGetProbe(ctx context.Context, action *corev1.HTTPGetAction, enginePort int) error {
	path := action.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	url := fmt.Sprintf("http://127.0.0.1:%d%s", probePort(action.Port, enginePort), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for _, header := range action.HTTPHeaders {
		req.Header.Add(header.Name, header.Value)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	return nil
}

// runExecCommand runs command, with command[0] resolved by target.Programs,
// in the engine's environment until it exits or ctx ends. A nonzero exit is
// an error carrying the command's output.
func runExecCommand(ctx context.Context, what string, command []string, target metalRuntimeProbeTarget) error {
	program, err := target.Programs.checkCommand(command)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, program, command[1:]...) //nolint:gosec // G204: binaryRules resolved it
	cmd.Env = target.Env
	if deadline, ok := ctx.Deadline(); ok {
		if cmd.Env == nil {
			cmd.Env = os.Environ()
		}
		cmd.Env = append(slices.Clone(cmd.Env), ProbeTimeoutEnvVar+"="+time.Until(deadline).String())
	}
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s %q timed out: %w", what, command[0], ctx.Err())
		}
		return fmt.Errorf("%s %q: %w: %s", what, command[0], err, lastLine(out))
	}
	return nil
}

// lastLine is the last non-empty line of out, at most 512 bytes.
func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	line := lines[len(lines)-1]
	if len(line) > 512 {
		line = line[len(line)-512:]
	}
	return line
}

// renderLifecycleHandler returns a copy of h with its exec command's
// placeholders replaced by values.
func renderLifecycleHandler(h *corev1.LifecycleHandler, values templateValues) (*corev1.LifecycleHandler, error) {
	if h == nil {
		return nil, nil
	}
	rendered := h.DeepCopy()
	if rendered.Exec != nil {
		command, err := renderTemplate(rendered.Exec.Command, values)
		if err != nil {
			return nil, err
		}
		rendered.Exec.Command = command
	}
	return rendered, nil
}

// runLifecycleHandler runs a rendered lifecycle handler against target until
// it completes or ctx ends: an exec command that must exit 0, a GET that must
// answer 200-399, or a sleep.
func runLifecycleHandler(ctx context.Context, hook string, h *corev1.LifecycleHandler,
	target metalRuntimeProbeTarget) error {
	what := "lifecycle." + hook
	switch {
	case h.Exec != nil:
		return runExecCommand(ctx, what, h.Exec.Command, target)
	case h.HTTPGet != nil:
		if err := runHTTPGetProbe(ctx, h.HTTPGet, target.Port); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	case h.Sleep != nil:
		if !sleepOrExit(ctx, time.Duration(h.Sleep.Seconds)*time.Second, nil) {
			return fmt.Errorf("%s sleep: %w", what, ctx.Err())
		}
		return nil
	}
	return fmt.Errorf("%s sets no supported handler", what)
}

// probeUntilResult runs probe every periodSeconds, after initialDelaySeconds,
// until it succeeds successThreshold times in a row (nil), fails
// failureThreshold times in a row (errProbeFailed), exited closes
// (errChildExited) or ctx ends. With countFailures false, failures never end
// it, as a readiness probe's failures never stop a container.
func probeUntilResult(
	ctx context.Context, probe *corev1.Probe, target metalRuntimeProbeTarget, exited <-chan struct{},
	countFailures bool,
) error {
	if !sleepOrExit(ctx, time.Duration(probe.InitialDelaySeconds)*time.Second, exited) {
		return probeWaitEnded(ctx)
	}
	period := time.Duration(max(probe.PeriodSeconds, 1)) * time.Second
	var successes, failures int32
	for {
		probeErr := runMetalRuntimeProbe(ctx, probe, target)
		if probeErr == nil {
			successes, failures = successes+1, 0
			if successes >= max(probe.SuccessThreshold, 1) {
				return nil
			}
		} else {
			successes, failures = 0, failures+1
			if countFailures && failures >= max(probe.FailureThreshold, 1) {
				return fmt.Errorf("%w %d times in a row: %w", errProbeFailed, failures, probeErr)
			}
		}
		if !sleepOrExit(ctx, period, exited) {
			if ctx.Err() != nil && probeErr != nil {
				return fmt.Errorf("%w: %w", ctx.Err(), probeErr)
			}
			return probeWaitEnded(ctx)
		}
	}
}

// probeWaitEnded is why probeUntilResult stopped before a result.
func probeWaitEnded(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errChildExited
}

// sleepOrExit waits d and reports true, or false as soon as ctx ends or
// exited closes.
func sleepOrExit(ctx context.Context, d time.Duration, exited <-chan struct{}) bool {
	select {
	case <-exited:
		return false
	case <-ctx.Done():
		return false
	default:
	}
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-exited:
		return false
	case <-ctx.Done():
		return false
	}
}

// startupBudget is how long a start may take: the startup probe's
// failureThreshold x periodSeconds plus its initialDelaySeconds, or the
// readiness probe's without one, or defaultStartupBudget with neither.
func (p metalRuntimeProbes) startupBudget() time.Duration {
	budgetProbe := p.Startup
	if budgetProbe == nil {
		budgetProbe = p.Readiness
	}
	if budgetProbe == nil {
		return defaultStartupBudget
	}
	budget := time.Duration(max(budgetProbe.FailureThreshold, 1)*max(budgetProbe.PeriodSeconds, 1)) * time.Second
	return budget + time.Duration(budgetProbe.InitialDelaySeconds)*time.Second
}

// defaultStartupBudget bounds the lifecycle.postStart of a MetalRuntime with
// neither a startup nor a readiness probe.
const defaultStartupBudget = 10 * time.Minute

// waitForMetalRuntimeStartup blocks until a new MetalRuntime service may be
// served: its startup probe passes, and then its readiness probe passes for
// the first time. The startup probe fails the start at its failureThreshold,
// as the kubelet kills a container; readiness failures do not, but the first
// pass must come within the startup budget, counted from the start. A service
// with neither probe is served at once; an engine that exits, or ctx ending,
// ends the wait.
func waitForMetalRuntimeStartup(ctx context.Context, probes metalRuntimeProbes, target metalRuntimeProbeTarget,
	exited <-chan struct{}) error {
	if probes.Startup == nil && probes.Readiness == nil {
		return nil
	}
	budget := probes.startupBudget()
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if probes.Startup != nil {
		if err := probeUntilResult(ctx, probes.Startup, target, exited, true); err != nil {
			return fmt.Errorf("%s probe: %w", probeKindStartup, err)
		}
	}
	if probes.Readiness != nil {
		if err := probeUntilResult(ctx, probes.Readiness, target, exited, false); err != nil {
			return fmt.Errorf("%s probe did not pass within the startup budget of %s: %w",
				probeKindReadiness, budget, err)
		}
	}
	return nil
}
