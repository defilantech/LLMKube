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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/metalnode"
)

// metalRuntimeListTimeout bounds the MetalRuntime list adoption makes for a
// record of a MetalRuntime service.
const metalRuntimeListTimeout = 5 * time.Second

// sharedAgentRoleName is the Role deployment/macos/metal-agent-rbac.yaml
// grants the agent.
const sharedAgentRoleName = "llmkube-metal-agent"

// metalRuntimeListWarnInterval rate-limits the warning of a failing
// MetalRuntime list.
const metalRuntimeListWarnInterval = 5 * time.Minute

// MetalRuntimeUnavailableError is why a MetalRuntime service cannot start on
// this host: its MetalRuntime is missing, unreadable or invalid, or a program
// it runs does not resolve.
type MetalRuntimeUnavailableError struct {
	MetalRuntime string
	Namespace    string
	// Missing is true when the latest list found no MetalRuntime of that
	// name.
	Missing bool
	Err     error
}

func (e *MetalRuntimeUnavailableError) Error() string {
	if e.Missing {
		return fmt.Sprintf("no built-in runtime or MetalRuntime named %q exists in namespace %q",
			e.MetalRuntime, e.Namespace)
	}
	return fmt.Sprintf("MetalRuntime %s/%s: %v", e.Namespace, e.MetalRuntime, e.Err)
}

func (e *MetalRuntimeUnavailableError) Unwrap() error { return e.Err }

// isMetalRuntimeService reports whether isvc's runtime names a MetalRuntime.
func (a *MetalAgent) isMetalRuntimeService(isvc *inferencev1alpha1.InferenceService) bool {
	return inferencev1alpha1.IsMetalRuntimeName(a.resolveRuntime(isvc))
}

// resolveMetalRuntime validates mr and resolves every program it runs on
// this host.
func (a *MetalAgent) resolveMetalRuntime(mr inferencev1alpha1.MetalRuntime) (resolvedMetalRuntime, error) {
	rt, err := newResolvedMetalRuntime(mr.Name, mr.Spec)
	if err != nil {
		return resolvedMetalRuntime{}, err
	}
	spec := rt.Spec
	rt.ProgramPaths = map[string]string{}
	if spec.Binary != "" {
		if spec.Binary == agentBinaryName {
			return resolvedMetalRuntime{}, fmt.Errorf("spec.binary %q is the agent's own binary, which a "+
				"MetalRuntime runs only as an exec %q", agentBinaryName, agentBinaryName+" "+ProbeCommand)
		}
		path, err := a.binaryRules.resolve(spec.Binary)
		if err != nil {
			return resolvedMetalRuntime{}, fmt.Errorf("spec.binary: %w", err)
		}
		rt.ProgramPaths[spec.Binary] = path
	}
	for _, template := range rt.templates()[1:] {
		path, err := a.binaryRules.checkCommand(template)
		if err != nil {
			return resolvedMetalRuntime{}, err
		}
		rt.ProgramPaths[template[0]] = path
	}
	return rt, nil
}

// metalRuntimeOf returns the MetalRuntime isvc's runtime names, resolved on
// this host. It is nil, with no error, for a built-in runtime.
func (a *MetalAgent) metalRuntimeOf(isvc *inferencev1alpha1.InferenceService) (*resolvedMetalRuntime, error) {
	name := a.resolveRuntime(isvc)
	if !inferencev1alpha1.IsMetalRuntimeName(name) {
		return nil, nil
	}
	found := a.metalRuntimes.lookup(isvc.Namespace, name)
	unavailable := &MetalRuntimeUnavailableError{MetalRuntime: name, Namespace: isvc.Namespace}
	switch {
	case found.unlisted:
		unavailable.Err = errors.New("this agent has not listed MetalRuntimes yet")
		if found.listErr != nil {
			unavailable.Err = fmt.Errorf("this agent cannot list MetalRuntimes (its Role %s needs list on "+
				"metalruntimes, as deployment/macos/metal-agent-rbac.yaml grants): %w", sharedAgentRoleName, found.listErr)
		}
		return nil, unavailable
	case !found.found:
		unavailable.Missing = true
		return nil, unavailable
	}
	rt, err := a.resolveMetalRuntime(found.runtime)
	if err != nil {
		unavailable.Err = err
		return nil, unavailable
	}
	return &rt, nil
}

// metalRuntimeDigest is a digest of isvc's MetalRuntime as this host resolves
// it and of the probes the service runs with, or "" when isvc runs none or it
// does not resolve.
func (a *MetalAgent) metalRuntimeDigest(isvc *inferencev1alpha1.InferenceService) string {
	rt, err := a.metalRuntimeOf(isvc)
	if err != nil || rt == nil {
		return ""
	}
	probes, err := json.Marshal(effectiveMetalRuntimeProbes(*rt, isvc))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(rt.digest() + "\n" + string(probes)))
	return hex.EncodeToString(sum[:])
}

// effectiveMetalRuntimeProbes are the probes a MetalRuntime runs with for
// isvc: each spec.probeOverrides probe replaces the MetalRuntime's of the same
// kind, with the kubelet's field defaults, and spec.startupTimeout without a
// startup override sets the startup probe's failureThreshold to
// ceil(startupTimeout / periodSeconds), at least 1.
func effectiveMetalRuntimeProbes(rt resolvedMetalRuntime, isvc *inferencev1alpha1.InferenceService) metalRuntimeProbes {
	probes := rt.Probes
	overrides := isvc.Spec.ProbeOverrides
	if overrides != nil {
		if overrides.Startup != nil {
			probes.Startup = withProbeDefaults(overrides.Startup)
		}
		if overrides.Readiness != nil {
			probes.Readiness = withProbeDefaults(overrides.Readiness)
		}
		if overrides.Liveness != nil {
			probes.Liveness = withProbeDefaults(overrides.Liveness)
		}
	}
	timeout := isvc.Spec.StartupTimeout
	startupOverridden := overrides != nil && overrides.Startup != nil
	if timeout != nil && timeout.Duration > 0 && probes.Startup != nil && !startupOverridden {
		startup := probes.Startup.DeepCopy()
		period := time.Duration(max(startup.PeriodSeconds, 1)) * time.Second
		startup.FailureThreshold = int32(max(math.Ceil(float64(timeout.Duration)/float64(period)), 1))
		probes.Startup = startup
	}
	return probes
}

// probeOverridesRefusal is why isvc's spec.probeOverrides cannot run for a
// MetalRuntime service, or "": a probe the agent cannot run as the kubelet
// would, one naming another port than the engine's, or an exec probe whose
// command the binary rules refuse.
func (a *MetalAgent) probeOverridesRefusal(isvc *inferencev1alpha1.InferenceService) string {
	overrides := isvc.Spec.ProbeOverrides
	if overrides == nil {
		return ""
	}
	for _, p := range []struct {
		kind  string
		probe *corev1.Probe
	}{
		{probeKindStartup, overrides.Startup},
		{probeKindReadiness, overrides.Readiness},
		{probeKindLiveness, overrides.Liveness},
	} {
		if err := validateMetalRuntimeProbe(p.kind, p.probe, probeFromInferenceService); err != nil {
			return "spec.probeOverrides: " + err.Error()
		}
		if p.probe != nil && p.probe.Exec != nil {
			if _, err := a.binaryRules.checkCommand(p.probe.Exec.Command); err != nil {
				return fmt.Sprintf("spec.probeOverrides: %s probe: %v", p.kind, err)
			}
		}
	}
	return ""
}

// metalRuntimeForStart resolves the MetalRuntime of a MetalRuntime service
// about to start, with the probes it starts under, or refuses the start:
// RuntimeNotAvailable when the MetalRuntime cannot run here or needs a
// spec.contextSize the service does not set, and ProbeOverrideRejected for a
// spec.probeOverrides it cannot run. A running engine whose MetalRuntime is
// gone is stopped first.
func (a *MetalAgent) metalRuntimeForStart(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, key string, running bool,
) (*resolvedMetalRuntime, *metalRuntimeProbes, error) {
	rt, err := a.metalRuntimeOf(isvc)
	if err != nil {
		var unavailable *MetalRuntimeUnavailableError
		if running && errors.As(err, &unavailable) && unavailable.Missing {
			a.logger.Infow("stopping an engine whose MetalRuntime is gone", "key", key,
				"metalRuntime", unavailable.MetalRuntime)
			if stopErr := a.deleteProcess(ctx, key); stopErr != nil {
				return nil, nil, stopErr
			}
		}
		return nil, nil, a.refuseStart(ctx, isvc, EventReasonRuntimeNotAvailable, err.Error())
	}
	if rt.usesPlaceholder(placeholderContextSize) && (isvc.Spec.ContextSize == nil || *isvc.Spec.ContextSize <= 0) {
		return nil, nil, a.refuseStart(ctx, isvc, EventReasonRuntimeNotAvailable, fmt.Sprintf(
			"MetalRuntime %q passes {%s}: set spec.contextSize", rt.Name, placeholderContextSize))
	}
	if msg := a.probeOverridesRefusal(isvc); msg != "" {
		return nil, nil, a.refuseStart(ctx, isvc, EventReasonProbeOverrideRejected, msg)
	}
	probes := effectiveMetalRuntimeProbes(*rt, isvc)
	return rt, &probes, nil
}

// metalRuntimeServedModelName is the model a service of rt is told to serve
// as {servedModel}: for a daemon its id for model,
// inferencev1alpha1.MetalRuntimeDaemonModelID, which the router compiles as
// the backend's served model too; otherwise servedModelName, the modelRef.
func metalRuntimeServedModelName(rt *resolvedMetalRuntime, model *inferencev1alpha1.Model,
	servedModelName string) string {
	if rt == nil || !rt.isDaemon() {
		return servedModelName
	}
	return inferencev1alpha1.MetalRuntimeDaemonModelID(model)
}

// metalRuntimeProbeTarget is what the agent probes proc at, and what its
// exec probes and lifecycle handlers run with, after its start.
func (a *MetalAgent) metalRuntimeProbeTarget(proc *ManagedProcess) metalRuntimeProbeTarget {
	var env []string
	if proc.MetalRuntime != nil {
		env = proc.MetalRuntime.Env
	}
	return metalRuntimeProbeTarget{
		Port: proc.Port,
		Values: templateValues{
			ModelPath: proc.ModelPath, Port: proc.Port, ServedModel: proc.ModelID,
			Name: proc.Name, Namespace: proc.Namespace,
		},
		Env:      buildEngineEnv(os.Environ(), a.config.EngineEnvPassthrough, env...),
		Programs: a.binaryRules,
	}
}

// stopMetalRuntimeEngine stops a MetalRuntime service within its grace
// period, as the kubelet stops a container: lifecycle.preStop first, then,
// for a binary, SIGTERM and after what is left of the grace period (at least
// minimumGraceAfterPreStop) SIGKILL. For a daemon, preStop unloads the model
// and its failure is the stop's.
func (a *MetalAgent) stopMetalRuntimeEngine(process *ManagedProcess) error {
	engine := process.MetalRuntime
	deadline := time.Now().Add(engine.gracePeriod())
	if engine.PreStop != nil {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		err := runLifecycleHandler(ctx, lifecycleHookPreStop, engine.PreStop, a.metalRuntimeProbeTarget(process))
		cancel()
		switch {
		case err != nil && engine.Daemon:
			return fmt.Errorf("MetalRuntime %q daemon failed its lifecycle.preStop, which unloads model %q: %w",
				engine.Name, process.ModelID, err)
		case err != nil:
			a.logger.Warnw("MetalRuntime engine failed its lifecycle.preStop; stopping it anyway",
				"namespace", process.Namespace, "name", process.Name, "metalRuntime", engine.Name, "error", err)
		}
	}
	if engine.Daemon {
		return nil
	}
	grace := max(time.Until(deadline), minimumGraceAfterPreStop)
	if process.Adopted {
		if err := stopEngineGroupWithin(process.PID, process.PGID, process.StartToken, a.inspect, grace); err != nil {
			return fmt.Errorf("failed to stop adopted engine: %w", err)
		}
		return nil
	}
	if a.metalRuntimeExecutor == nil {
		return fmt.Errorf("no MetalRuntime executor to stop PID %d", process.PID)
	}
	if err := a.metalRuntimeExecutor.stopChildWithin(process.PID, grace); err != nil {
		return fmt.Errorf("failed to stop process: %w", err)
	}
	return nil
}

// metalRuntimeServing reports whether an adopted MetalRuntime service answers
// its readiness probe, or its startup probe when it has none, once.
func (a *MetalAgent) metalRuntimeServing(ctx context.Context, rec engineRecord) bool {
	probe := rec.MetalRuntime.Probes.Readiness
	if probe == nil {
		probe = rec.MetalRuntime.Probes.Startup
	}
	if probe == nil {
		return true
	}
	proc := &ManagedProcess{Name: rec.Name, Namespace: rec.Namespace, Port: rec.Port, ModelPath: rec.ModelPath,
		ModelID: rec.ModelID, MetalRuntime: rec.MetalRuntime}
	return runMetalRuntimeProbe(ctx, probe, a.metalRuntimeProbeTarget(proc)) == nil
}

// metalRuntimeGoneAtAdoption reports whether the MetalRuntime of rec is known
// to be deleted: a list, made once per adoption pass within
// metalRuntimeListTimeout, succeeded and does not hold it. A failed list
// knows nothing, and the reconcile decides once a list succeeds.
func (a *MetalAgent) metalRuntimeGoneAtAdoption(ctx context.Context, rec engineRecord) bool {
	if a.config.K8sClient == nil {
		return false
	}
	if !a.adoptionListedMetalRuntimes {
		a.adoptionListedMetalRuntimes = true
		listCtx, cancel := context.WithTimeout(ctx, metalRuntimeListTimeout)
		if err := a.metalRuntimes.refresh(listCtx, a.config.K8sClient, a.config.Namespace); err != nil {
			a.logger.Warnw("cannot list MetalRuntimes before adopting their engines; adopting them, and "+
				"stopping any whose MetalRuntime is gone once a list succeeds", "error", err)
		}
		cancel()
	}
	found := a.metalRuntimes.lookup(rec.Namespace, rec.MetalRuntime.Name)
	return !found.unlisted && !found.found
}

// stopAdoptedDaemonModel unloads the model of a daemon record that is not
// adopted, with its recorded lifecycle.preStop.
func (a *MetalAgent) stopAdoptedDaemonModel(rec engineRecord, why string) (outcome string, keepRecord bool) {
	proc := &ManagedProcess{Name: rec.Name, Namespace: rec.Namespace, Port: rec.Port, ModelPath: rec.ModelPath,
		ModelID: rec.ModelID, MetalRuntime: rec.MetalRuntime}
	if err := a.stopMetalRuntimeEngine(proc); err != nil {
		a.logger.Warnw("failed to unload a daemon model the agent does not adopt; keeping its record",
			"key", rec.Namespace+"/"+rec.Name, "reason", why, "error", err)
		return adoptionStopped, true
	}
	a.logger.Infow("unloaded a daemon model the agent does not adopt",
		"key", rec.Namespace+"/"+rec.Name, "reason", why)
	return adoptionStopped, false
}

// refreshMetalRuntimes lists the MetalRuntimes of the agent's namespace and
// asks the watcher to deliver again every running MetalRuntime service whose
// MetalRuntime changed, was deleted or resolves to another program, so its
// reconcile restarts or stops it. The watcher runs it after each successful
// InferenceService list.
func (a *MetalAgent) refreshMetalRuntimes(ctx context.Context) {
	if a.config.K8sClient == nil {
		return
	}
	if err := a.metalRuntimes.refresh(ctx, a.config.K8sClient, a.config.Namespace); err != nil {
		if ctx.Err() != nil {
			return
		}
		now := a.clock()
		if now.Sub(a.metalRuntimeListWarnedAt) >= metalRuntimeListWarnInterval {
			a.metalRuntimeListWarnedAt = now
			hint := ""
			if apierrors.IsForbidden(err) {
				hint = "; the agent's Role " + sharedAgentRoleName + " needs list on metalruntimes, " +
					"as deployment/macos/metal-agent-rbac.yaml grants"
			}
			a.logger.Warnw("cannot list MetalRuntimes; services that name one keep their last-known MetalRuntime"+hint,
				"error", err)
		}
		return
	}
	a.metalRuntimeListWarnedAt = time.Time{}
	a.mu.RLock()
	var changed []string
	for key, proc := range a.processes {
		if proc.MetalRuntime == nil {
			continue
		}
		found := a.metalRuntimes.lookup(proc.Namespace, proc.MetalRuntime.Name)
		if !found.found {
			changed = append(changed, key)
			continue
		}
		rt, err := a.resolveMetalRuntime(found.runtime)
		if err != nil || rt.digest() != proc.MetalRuntime.Digest {
			changed = append(changed, key)
		}
	}
	a.mu.RUnlock()
	for _, key := range changed {
		a.requeue(key)
	}
}

// servableMetalRuntimes are the names of the MetalRuntimes of the agent's
// namespace this host can run: valid, with every program they run resolving
// under the binary rules. At most metalnode.MaxServableMetalRuntimes, sorted.
func (a *MetalAgent) servableMetalRuntimes() []string {
	var names []string
	for _, mr := range a.metalRuntimes.inNamespace(a.config.Namespace) {
		if _, err := a.resolveMetalRuntime(mr); err == nil {
			names = append(names, mr.Name)
		}
		if len(names) == metalnode.MaxServableMetalRuntimes {
			break
		}
	}
	return names
}

// probeAdoptedMetalRuntimes runs the probes of every adopted MetalRuntime
// service.
func (a *MetalAgent) probeAdoptedMetalRuntimes(ctx context.Context) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for key, proc := range a.processes {
		if proc.Adopted && proc.MetalRuntime != nil {
			go a.runMetalRuntimeProbes(ctx, key, proc)
		}
	}
}

// probeState is one probe of a running MetalRuntime service: when it runs next
// and its consecutive results.
type probeState struct {
	probe     *corev1.Probe
	next      time.Time
	successes int32
	failures  int32
}

func newProbeState(probe *corev1.Probe, now time.Time) *probeState {
	return &probeState{probe: probe, next: now.Add(time.Duration(probe.InitialDelaySeconds) * time.Second)}
}

// record counts one result. It reports whether the probe passed and how many
// results of that kind came in a row.
func (s *probeState) record(probeErr error) (passed bool, consecutive int32) {
	if probeErr == nil {
		s.successes, s.failures = s.successes+1, 0
		return true, s.successes
	}
	s.successes, s.failures = 0, s.failures+1
	return false, s.failures
}

// runMetalRuntimeProbes runs proc's readiness and liveness probes, each on its
// own period after its initial delay, while proc is the process tracked under
// key. Readiness failing failureThreshold times in a row marks proc not
// healthy and withdraws its endpoint, which the heartbeat then keeps
// withdrawn; successThreshold successes in a row mark it healthy and register
// the endpoint again. Readiness never starts, loads or restarts anything.
// Liveness failing failureThreshold times in a row stops the engine (for a
// daemon, runs preStop) for a restart on the service's restart backoff.
func (a *MetalAgent) runMetalRuntimeProbes(ctx context.Context, key string, proc *ManagedProcess) {
	if proc.MetalRuntime == nil {
		return
	}
	probes := proc.MetalRuntime.Probes
	if probes.Readiness == nil && probes.Liveness == nil {
		return
	}
	target := a.metalRuntimeProbeTarget(proc)
	now := time.Now()
	var readiness, liveness *probeState
	var states []*probeState
	if probes.Readiness != nil {
		readiness = newProbeState(probes.Readiness, now)
		states = append(states, readiness)
	}
	if probes.Liveness != nil {
		liveness = newProbeState(probes.Liveness, now)
		states = append(states, liveness)
	}
	for {
		due := states[0]
		for _, s := range states[1:] {
			if s.next.Before(due.next) {
				due = s
			}
		}
		if !sleepOrExit(ctx, time.Until(due.next), nil) || !a.tracksProcess(key, proc) {
			return
		}
		passed, consecutive := due.record(runMetalRuntimeProbe(ctx, due.probe, target))
		due.next = time.Now().Add(time.Duration(max(due.probe.PeriodSeconds, 1)) * time.Second)
		if ctx.Err() != nil {
			return
		}
		switch {
		case due == liveness:
			if !passed && consecutive >= max(due.probe.FailureThreshold, 1) {
				a.restartFailedLiveness(ctx, key, proc, int(consecutive))
				return
			}
		case passed && consecutive >= max(due.probe.SuccessThreshold, 1):
			a.setMetalRuntimeReady(ctx, key, proc, true)
		case !passed && consecutive >= max(due.probe.FailureThreshold, 1):
			a.setMetalRuntimeReady(ctx, key, proc, false)
		}
	}
}

// tracksProcess reports whether proc is the process tracked under key.
func (a *MetalAgent) tracksProcess(key string, proc *ManagedProcess) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.processes[key] == proc
}

// setMetalRuntimeReady records a readiness change of proc and withdraws or
// registers its endpoint. An unchanged readiness does nothing.
func (a *MetalAgent) setMetalRuntimeReady(ctx context.Context, key string, proc *ManagedProcess, ready bool) {
	a.mu.Lock()
	if a.processes[key] != proc || proc.Healthy == ready {
		a.mu.Unlock()
		return
	}
	proc.Healthy = ready
	a.mu.Unlock()
	if ready {
		a.logger.Infow("MetalRuntime service passed its readiness probe; registering its endpoint",
			"key", key, "metalRuntime", proc.MetalRuntime.Name)
		processHealthy.WithLabelValues(proc.Name, proc.Namespace).Set(1)
		a.registerEndpoint(ctx, key, proc)
		return
	}
	a.logger.Warnw("MetalRuntime service failed its readiness probe; withdrawing its endpoint",
		"key", key, "metalRuntime", proc.MetalRuntime.Name)
	processHealthy.WithLabelValues(proc.Name, proc.Namespace).Set(0)
	a.withdrawEndpoint(ctx, proc.Name, proc.Namespace)
}

// restartFailedLiveness stops proc after it failed its liveness probe
// failures times in a row and schedules its restart (restartUnhealthy).
func (a *MetalAgent) restartFailedLiveness(ctx context.Context, key string, proc *ManagedProcess, failures int) {
	a.mu.Lock()
	if a.processes[key] != proc {
		a.mu.Unlock()
		return
	}
	proc.Healthy = false
	a.mu.Unlock()
	a.logger.Warnw("MetalRuntime service failed its liveness probe; restarting it",
		"key", key, "metalRuntime", proc.MetalRuntime.Name, "failures", failures)
	processHealthy.WithLabelValues(proc.Name, proc.Namespace).Set(0)
	a.withdrawEndpoint(ctx, proc.Name, proc.Namespace)
	a.restartUnhealthy(ctx, key, proc, failures)
}

// estimateServiceMemory is the estimate memory admission charges isvc: for a
// MetalRuntime service its spec.resources.memory, else its MetalRuntime's
// spec.memory; estimateModelMemory for every other runtime.
func (a *MetalAgent) estimateServiceMemory(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	contextSize int,
	cacheTypeK, cacheTypeV string,
) (MemoryEstimate, error) {
	if !a.isMetalRuntimeService(isvc) {
		return a.estimateModelMemory(ctx, model, contextSize, cacheTypeK, cacheTypeV,
			derefInt32(isvc.Spec.ParallelSlots))
	}
	if r := isvc.Spec.Resources; r != nil && r.Memory != "" {
		quantity, err := resource.ParseQuantity(r.Memory)
		if err != nil || quantity.Sign() <= 0 {
			return MemoryEstimate{}, fmt.Errorf("spec.resources.memory %q is not a positive quantity", r.Memory)
		}
		return metalRuntimeMemoryEstimate(inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &quantity}, 0), nil
	}
	rt, err := a.metalRuntimeOf(isvc)
	if err != nil {
		return MemoryEstimate{}, err
	}
	if rt.Spec.Memory.ResidentBytes != nil {
		return metalRuntimeMemoryEstimate(rt.Spec.Memory, 0), nil
	}
	modelFileBytes, err := a.metalRuntimeModelFileSize(ctx, model)
	if err != nil {
		return MemoryEstimate{}, err
	}
	return metalRuntimeMemoryEstimate(rt.Spec.Memory, modelFileBytes), nil
}

// metalRuntimeModelFileSize is the size of the model a MetalRuntime loads:
// the path MetalRuntimeExecutor.resolveModelPath resolves for a local, model
// store or empty source when it is on disk, otherwise the size
// estimateModelMemory finds (the model store cache slot, the Model status, a
// remote probe).
func (a *MetalAgent) metalRuntimeModelFileSize(ctx context.Context, model *inferencev1alpha1.Model) (uint64, error) {
	source := model.Spec.Source
	var modelPath string
	switch {
	case source == "":
		modelPath = filepath.Join(a.config.ModelStorePath, model.Name)
	case isLocalModelSource(source):
		modelPath = filepath.Clean(localSourcePath(source))
	case isDownloadedModelSource(source):
	default:
		modelPath = filepath.Join(a.config.ModelStorePath, source)
	}
	if modelPath != "" {
		if size, err := localModelSize(modelPath); err == nil && size > 0 {
			return size, nil
		}
	}
	sized, err := a.estimateModelMemory(ctx, model, defaultContextSize, "", "", 0)
	if err != nil {
		return 0, err
	}
	return sized.WeightsBytes, nil
}
