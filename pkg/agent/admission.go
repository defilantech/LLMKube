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

// Memory admission's estimate, budget resolution and fit check live here so the
// first reconcile after adoption can reuse them instead of modelling an
// engine's memory a second way (#2535).

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// admissionContextSize is the --ctx-size admission estimates the KV cache for:
// the InferenceService's contextSize, or the agent's default.
func admissionContextSize(isvc *inferencev1alpha1.InferenceService) int {
	if isvc.Spec.ContextSize != nil && *isvc.Spec.ContextSize > 0 {
		return int(*isvc.Spec.ContextSize)
	}
	return defaultContextSize
}

// admissionEstimate estimates an InferenceService and Model with the same
// inputs a fresh admission derives from the spec, and returns the context size
// the estimate used.
func (a *MetalAgent) admissionEstimate(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model,
) (MemoryEstimate, int, error) {
	contextSize := admissionContextSize(isvc)
	cacheTypeK, cacheTypeV := resolveCacheTypes(isvc)
	estimate, err := a.estimateModelMemory(ctx, model, contextSize, cacheTypeK, cacheTypeV,
		derefInt32(isvc.Spec.ParallelSlots))
	if err != nil {
		return MemoryEstimate{}, contextSize, err
	}
	return withVMGuestMemory(estimate, isvc), contextSize, nil
}

// admissionBudget is the budget an estimate is measured against, resolved from
// the Model and this host exactly as a fresh admission resolves it.
type admissionBudget struct {
	hostWide      bool
	total         uint64
	service       uint64
	host          uint64
	agentFraction float64
	resolved      ResolvedBudget
	budget        *MemoryBudget
	clamped       bool
}

// admissionBudgetOptions tunes what resolving a budget reports. A fresh
// admission publishes this host's budget; a report's re-check decides again
// whether the charge fits and must not write an Event of its own (#2535).
type admissionBudgetOptions struct {
	publishHostBudget bool
	quiet             bool
}

// resolveAdmissionBudget resolves the budget an estimate is measured against.
// A Model's memoryBudget or memoryFraction may lower this host's limit for
// itself but not raise it, unless the agent allows overrides (#2080). Errors
// are the admission failure reasons, worded as checkMemoryAdmission words them.
// opts.publishHostBudget publishes the host-budget gauge before the Model's own
// budget is resolved, so a refusal for an unresolvable Model budget still
// reports this host's limit. opts.quiet suppresses the clamp notice.
func (a *MetalAgent) resolveAdmissionBudget(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	model *inferencev1alpha1.Model,
	estimate MemoryEstimate,
	opts admissionBudgetOptions,
) (*admissionBudget, error) {
	// This host's budget, the limit its owner set with --memory-fraction. Every
	// admitted model shares it, and a Model budget may not exceed it. An
	// engine outside the agent's cgroup is measured against the host-wide
	// budget, every other engine against the cgroup's.
	hostWide := runsOutsideAgentCgroup(a.resolveRuntime(isvc))
	provider := a.memoryProvider
	if hostWide {
		provider, _ = hostWideProvider(provider)
	}
	agentTotal, hostTotal, totalErr := a.memoryTotals()
	if totalErr != nil {
		return nil, fmt.Errorf("memory budget check failed: failed to get total memory: %v", totalErr)
	}
	total := agentTotal
	if hostWide {
		total = hostTotal
	}
	serviceBudget := uint64(float64(total) * a.memoryFraction)
	hostBudget := uint64(float64(hostTotal) * a.memoryFraction)
	if opts.publishHostBudget {
		memoryBudgetBytes.Set(float64(hostBudget))
	}

	resolved, resolveErr := ResolveMemoryBudget(model.Spec.Hardware, a.memoryFraction)
	if resolveErr != nil {
		return nil, fmt.Errorf("memory budget resolution failed: %v", resolveErr)
	}

	var budget *MemoryBudget
	switch resolved.Mode {
	case BudgetModeAbsolute:
		budget = CheckMemoryBudgetAbsolute(resolved.Bytes, estimate)
	default: // BudgetModeFraction
		var budgetErr error
		budget, budgetErr = CheckMemoryBudget(provider, estimate, resolved.Fraction)
		if budgetErr != nil {
			return nil, fmt.Errorf("memory budget check failed: %v", budgetErr)
		}
	}

	clamped := false
	if budget.BudgetBytes > serviceBudget && !a.config.AllowModelMemoryBudgetOverride {
		if !opts.quiet {
			a.emitInferenceEvent(ctx, &ManagedProcess{Namespace: isvc.Namespace, Name: isvc.Name},
				corev1.EventTypeWarning, EventReasonMemoryBudgetClamped,
				"Model %s budget %s (%s) exceeds this host's budget %s (%s total * %.0f%%); clamped to it. "+
					"Start the metal-agent with --allow-model-memory-budget-override to allow it",
				model.Name, formatMemory(budget.BudgetBytes), resolved.Source,
				formatMemory(serviceBudget), formatMemory(total), a.memoryFraction*100,
			)
		}
		budget = CheckMemoryBudgetAbsolute(serviceBudget, estimate)
		clamped = true
	}

	return &admissionBudget{
		hostWide:      hostWide,
		total:         total,
		service:       serviceBudget,
		host:          hostBudget,
		agentFraction: a.memoryFraction,
		resolved:      resolved,
		budget:        budget,
		clamped:       clamped,
	}, nil
}

// shortfallMessage words why an estimate does not fit its own budget.
func (b *admissionBudget) shortfallMessage() string {
	switch {
	case b.clamped:
		return fmt.Sprintf("estimated %s required, budget %s (the Model's budget, clamped to this host's: %s total * %.0f%%)",
			formatMemory(b.budget.EstimateBytes),
			formatMemory(b.budget.BudgetBytes),
			formatMemory(b.total),
			b.agentFraction*100,
		)
	case b.resolved.Mode == BudgetModeAbsolute:
		return fmt.Sprintf("estimated %s required, budget %s (absolute from CRD)",
			formatMemory(b.budget.EstimateBytes),
			formatMemory(b.budget.BudgetBytes),
		)
	default:
		return fmt.Sprintf("estimated %s required, budget %s (%s total * %.0f%%)",
			formatMemory(b.budget.EstimateBytes),
			formatMemory(b.budget.BudgetBytes),
			formatMemory(b.budget.TotalBytes),
			b.resolved.Fraction*100,
		)
	}
}

// admissionFit is the outcome of the fit check: whether the estimate fits on
// its own and next to committed memory, the refusal message when it does not,
// the log fields that go with that message, and the committed total the pass
// log reports.
type admissionFit struct {
	fits      bool
	message   string
	logKV     []interface{}
	committed uint64
}

// fitAdmissionLocked reports whether estimate fits on its own and next to every
// running and starting process. Caller holds a.mu: the fit and the reservation
// it guards share one critical section. key is excluded from committed memory
// because its own charge is being replaced.
func (a *MetalAgent) fitAdmissionLocked(key string, b *admissionBudget, estimate MemoryEstimate) admissionFit {
	if !b.budget.Fits {
		return admissionFit{message: b.shortfallMessage(), logKV: []interface{}{"source", b.resolved.Source}}
	}

	// The model fits on its own; it must also fit next to every running and
	// starting process. A respawn is checked against everything but its own
	// key: its previous engine is already stopped. An override-raised Model
	// budget raises the shared limit for this admission too. Every service
	// counts against the host-wide budget; a service in the agent's cgroup
	// must also fit next to the other in-cgroup services under the cgroup's
	// budget.
	committed, holders := a.committedMemoryLocked(key, false)
	if msg, ok := memoryRefusal(estimate.TotalBytes, committed, max(b.host, b.budget.BudgetBytes), holders); !ok {
		return admissionFit{message: msg, logKV: []interface{}{"committed", formatMemory(committed)}}
	}
	if !b.hostWide {
		inCgroup, inCgroupHolders := a.committedMemoryLocked(key, true)
		capacity := max(b.service, b.budget.BudgetBytes)
		if msg, ok := memoryRefusal(estimate.TotalBytes, inCgroup, capacity, inCgroupHolders); !ok {
			return admissionFit{message: msg, logKV: []interface{}{"committed", formatMemory(inCgroup)}}
		}
	}
	return admissionFit{fits: true, committed: committed}
}

// servingChargeReportPrefix opens the report a serving engine's charge writes
// when it does not fit, for an engine this agent spawned or adopted. It is how
// a later fit tells this report from any other scheduling status, so the report
// can be cleared (#2535, #2597).
const servingChargeReportPrefix = "engine is serving over its memory budget: "

// adoptedServingChargeReportPrefix is the pre-#2597 wording of the same report,
// kept recognizable so a report an older agent wrote is rewritten and cleared
// like any other.
const adoptedServingChargeReportPrefix = "adopted engine is serving over its memory budget: "

// servingCharge is the estimate and budget a serving engine's charge was
// written with, kept on the process so a report that charge produced can be
// re-fitted without recomputing the estimate (#2535, #2597).
type servingCharge struct {
	estimate MemoryEstimate
	// contextSize is the context size estimate was taken at, so a re-check
	// can word the report the way the admission or re-estimate did.
	contextSize int
	budget      *admissionBudget
	// backoff is the wait before the next re-check of a report this charge
	// wrote; it doubles to refusalRecheckMax while the cause holds.
	backoff time.Duration
}

// reestimateAdoptedCharge charges an adopted engine the estimate a fresh
// admission of its InferenceService and Model computes today, once. Adoption
// runs before the agent reaches the API server and the engine record carries no
// context size, so the first reconcile is the earliest point the current
// estimate can be computed (#2535). It reports whether it charged the engine.
func (a *MetalAgent) reestimateAdoptedCharge(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, key string, p *ManagedProcess,
) bool {
	a.mu.Lock()
	pending := p.Adopted && !p.AdmissionReestimated
	a.mu.Unlock()
	if !pending {
		return false
	}

	model, err := a.fetchModelForReconcile(ctx, isvc)
	if err != nil {
		a.logger.Warnw("keeping an adopted engine's recorded memory charge: the Model is not available",
			"key", key, "error", err)
		return false
	}
	estimate, contextSize, err := a.admissionEstimate(ctx, isvc, model)
	if err != nil {
		a.logger.Warnw("keeping an adopted engine's recorded memory charge: the model cannot be estimated",
			"key", key, "error", err)
		return false
	}

	budget, budgetErr := a.resolveAdmissionBudget(ctx, isvc, model, estimate, admissionBudgetOptions{})
	if budgetErr != nil {
		a.logger.Warnw("adopted engine's re-estimated charge cannot be checked against its budget",
			"key", key, "error", budgetErr)
	}

	a.mu.Lock()
	if a.processes[key] != p || p.AdmissionReestimated {
		a.mu.Unlock()
		return false
	}
	previous := p.AdmittedBytes
	p.AdmittedBytes = estimate.TotalBytes
	p.AdmissionReestimated = true
	var fit admissionFit
	if budget != nil {
		fit = a.fitAdmissionLocked(key, budget, estimate)
		p.servingCharge = &servingCharge{
			estimate: estimate, contextSize: contextSize, budget: budget, backoff: refusalRecheckInitial,
		}
	}
	a.updateCommittedMetricLocked()
	a.mu.Unlock()

	memoryEstimatedBytes.WithLabelValues(isvc.Name, isvc.Namespace).Set(float64(estimate.TotalBytes))
	a.logger.Infow("re-estimated an adopted engine's memory charge",
		"key", key, "previous", formatMemory(previous), "estimate", formatMemory(estimate.TotalBytes))

	if budget == nil {
		return true
	}
	if fit.fits {
		// The engine fits now, and an earlier report may still say it does not.
		a.clearServingChargeReport(ctx, isvc)
		return true
	}
	a.reportServingChargeOverBudget(ctx, isvc, key,
		servingChargeReportPrefix+fit.message+kvNotCountedNote(estimate, contextSize),
		fit.logKV...)
	return true
}

// reestimatePendingAdoptedCharges re-estimates the adopted engines whose charge
// this agent has not re-estimated yet, so no admission measures its fit against
// a charge the current estimate no longer holds (#2535). It skips an engine
// whose spec changed since its InferenceService: until the reconcile that
// replaces it stops and respawns it, nothing can compute what it runs (the
// engine record holds no context size). The watcher delivers services in list
// order, so the engine that needs it may be handled after the service being
// admitted. It does not hold a.mu: each Get is I/O.
func (a *MetalAgent) reestimatePendingAdoptedCharges(ctx context.Context) {
	type pendingCharge struct {
		process  *ManagedProcess
		specHash string
	}
	a.mu.Lock()
	pending := make([]pendingCharge, 0, len(a.processes))
	for _, p := range a.processes {
		if p.Adopted && !p.AdmissionReestimated {
			pending = append(pending, pendingCharge{process: p, specHash: p.SpecHash})
		}
	}
	a.mu.Unlock()
	for _, c := range pending {
		p := c.process
		namespaced := types.NamespacedName{Namespace: p.Namespace, Name: p.Name}
		isvc := &inferencev1alpha1.InferenceService{}
		if err := a.config.K8sClient.Get(ctx, namespaced, isvc); err != nil {
			a.logger.Warnw("keeping an adopted engine's recorded memory charge: its InferenceService is not available",
				"key", namespaced.String(), "error", err)
			continue
		}
		// The reconcile that replaces this engine stops and respawns it;
		// until then the recorded charge is what the engine holds.
		if computeSpecHash(isvc) != c.specHash {
			continue
		}
		a.reestimateAdoptedCharge(ctx, isvc, namespaced.String(), p)
	}
}

// recheckServingCharge re-fits a serving engine's charge against the budget
// its Model sets today, for every engine this agent serves, spawned or adopted
// (#2597): a Model edit never moves an InferenceService's resourceVersion, so
// nothing else would look at a running engine's budget again. Each check reads
// the Model and re-resolves the budget the way admission does, keeping the
// estimate stored at the admission or the re-estimate. A check that fits
// clears the report; one that does not fit reports it through the same status
// and Warning Event a start refusal uses the first time, and rewrites the
// standing report's message without an Event after that, arming the next check
// on the same backoff a start refusal uses. An engine stored without a charge
// record is fitted with its recorded bytes at the context size its service
// asks for. The engine itself is never touched.
func (a *MetalAgent) recheckServingCharge(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, key string, p *ManagedProcess,
) {
	a.mu.RLock()
	current := a.processes[key] == p
	pendingAdoption := p.Adopted && !p.AdmissionReestimated
	charge := p.servingCharge
	admitted := p.AdmittedBytes
	a.mu.RUnlock()
	if !current {
		// The engine was replaced or stopped; the next pass or reconcile
		// rechecks whichever process serves the key now.
		return
	}
	if pendingAdoption {
		// An adopted engine whose charge has not been re-estimated yet is
		// reestimateAdoptedCharge's job: fitting the pre-restart bytes here
		// could clear a valid report on stale numbers. The next pass retries
		// the re-estimate.
		return
	}
	if charge == nil && admitted == 0 {
		return
	}
	if charge == nil {
		derived := &servingCharge{
			estimate:    MemoryEstimate{TotalBytes: admitted},
			contextSize: admissionContextSize(isvc),
			backoff:     refusalRecheckInitial,
		}
		// Materialize the derived record on the process, so the backoff and a
		// resolved budget persist into the next check instead of starting from
		// zero every pass. A concurrent pass may have published one between
		// this pass's read and the store below; its record wins, carrying the
		// state both passes share. A process replaced meanwhile is caught by
		// the re-validation below, before any I/O.
		a.mu.Lock()
		charge = derived
		if a.processes[key] != p {
			a.mu.Unlock()
			return
		}
		if published := p.servingCharge; published != nil {
			charge = published
		} else {
			p.servingCharge = derived
		}
		a.mu.Unlock()
	}

	// A Model that has gone away, or a budget that will not resolve, keeps the
	// report on the numbers that wrote it and tries again next time.
	budget, err := a.recheckServingBudget(ctx, isvc, charge.estimate)
	if err != nil {
		a.logger.Warnw("keeping a serving engine's memory report: its budget cannot be re-resolved",
			"key", key, "error", err)
	}

	a.mu.Lock()
	if a.processes[key] != p {
		// The engine was replaced or stopped while this pass read the Model;
		// the next pass or reconcile rechecks whichever process serves the key
		// now, so a status write here would name an engine that is gone.
		a.mu.Unlock()
		return
	}
	if published := p.servingCharge; published != nil && published != charge {
		if published.estimate.TotalBytes != charge.estimate.TotalBytes {
			// A concurrent pass re-estimated the charge while this pass read
			// the Model: the budget resolved here belongs to the old estimate,
			// and installing it on the new record would pair a Fits computed
			// for the wrong bytes. The pass that published owns the next
			// check (#2597).
			a.mu.Unlock()
			return
		}
		// Same estimate: the published record's state wins and this pass fits
		// it with the budget it resolved.
		charge = published
	}
	if budget != nil {
		charge.budget = budget
	}
	if charge.budget == nil {
		// Neither the stored charge nor this check resolved a budget: there is
		// nothing to fit against, and a standing report keeps its numbers. Arm
		// the next check on the refusal ladder (5s first, then doubling), so
		// an engine whose budget never resolves is looked at again (#2597).
		wait := charge.backoff
		charge.backoff = min(2*charge.backoff, refusalRecheckMax)
		a.mu.Unlock()
		a.requeueAt(key, a.clock().Add(wait))
		return
	}
	fit := a.fitAdmissionLocked(key, charge.budget, charge.estimate)
	msg := servingChargeReportPrefix + fit.message + kvNotCountedNote(charge.estimate, charge.contextSize)
	if !fit.fits && hasServingChargeReport(isvc) {
		// A standing report's re-check steps the wait up toward the cap; the
		// first report leaves the ladder at its start for publishRefusal's
		// 5s arm, and a fit resets it for the next episode.
		charge.backoff = min(2*charge.backoff, refusalRecheckMax)
	}
	if fit.fits {
		charge.backoff = refusalRecheckInitial
	}
	wait := charge.backoff
	a.mu.Unlock()

	if fit.fits {
		if a.clearServingChargeReport(ctx, isvc) {
			return
		}
		a.requeueAt(key, a.clock().Add(wait))
		return
	}
	if hasServingChargeReport(isvc) {
		// A standing report keeps its single Event and its own backoff: the
		// re-check rewrites the message when the numbers moved and arms the
		// next check, emitting nothing. ensureProcess forgets the refusal
		// record after every successful reconcile, so the report on the
		// object, not the record, is what marks a re-check (#2597).
		a.rewriteServingChargeReport(ctx, isvc, msg)
		a.requeueAt(key, a.clock().Add(wait))
		return
	}
	// The first report: publishRefusal writes the status, notes the refusal
	// for dedup and arms the 5s re-check, and the Warning Event follows only
	// when that write stuck.
	a.reportServingChargeOverBudget(ctx, isvc, key, msg, fit.logKV...)
}

// recheckServingBudget reads the Model and resolves the budget it sets today
// with the function admission uses, so a host-wide or cgroup limit that moved
// is picked up too. It resolves quietly: a re-check writes no Event of its own.
func (a *MetalAgent) recheckServingBudget(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, estimate MemoryEstimate,
) (*admissionBudget, error) {
	model, err := a.fetchModelForReconcile(ctx, isvc)
	if err != nil {
		return nil, err
	}
	return a.resolveAdmissionBudget(ctx, isvc, model, estimate, admissionBudgetOptions{quiet: true})
}

// rewriteServingChargeReport updates a standing report's message when a
// re-check resolved a budget that words it differently, so the status quotes
// the numbers the Model has now. It emits no Event and leaves any other status
// alone.
func (a *MetalAgent) rewriteServingChargeReport(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, msg string,
) {
	namespaced := types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Name}
	fresh := &inferencev1alpha1.InferenceService{}
	if err := a.config.K8sClient.Get(ctx, namespaced, fresh); err != nil {
		a.logger.Warnw("failed to fetch InferenceService to update a serving engine's memory report",
			"key", namespaced.String(), "error", err)
		return
	}
	if !hasServingChargeReport(fresh) || fresh.Status.SchedulingMessage == msg {
		return
	}
	fresh.Status.SchedulingMessage = msg
	if err := a.config.K8sClient.Status().Update(ctx, fresh); err != nil {
		a.logger.Warnw("failed to update a serving engine's memory report",
			"key", namespaced.String(), "error", err)
	}
}

// hasServingChargeReport reports whether isvc carries the report a serving
// engine's charge writes, under either the current or the pre-#2597 prefix.
func hasServingChargeReport(isvc *inferencev1alpha1.InferenceService) bool {
	if isvc.Status.SchedulingStatus != EventReasonInsufficientMemory {
		return false
	}
	msg := isvc.Status.SchedulingMessage
	return strings.HasPrefix(msg, servingChargeReportPrefix) ||
		strings.HasPrefix(msg, adoptedServingChargeReportPrefix)
}

// clearServingChargeReport clears that report once a fit passes: its cause is
// gone. It reads the object fresh because the controller may have written since
// the list, and leaves any other status alone. It reports whether no report of
// ours is left on the object.
func (a *MetalAgent) clearServingChargeReport(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService,
) bool {
	if !hasServingChargeReport(isvc) {
		return true
	}
	namespaced := types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Name}
	fresh := &inferencev1alpha1.InferenceService{}
	if err := a.config.K8sClient.Get(ctx, namespaced, fresh); err != nil {
		a.logger.Warnw("failed to fetch InferenceService to clear a serving engine's memory report",
			"key", namespaced.String(), "error", err)
		return false
	}
	if !hasServingChargeReport(fresh) {
		return true
	}
	fresh.Status.SchedulingStatus = ""
	fresh.Status.SchedulingMessage = ""
	if err := a.config.K8sClient.Status().Update(ctx, fresh); err != nil {
		a.logger.Warnw("failed to clear a serving engine's memory report",
			"key", namespaced.String(), "error", err)
		return false
	}
	// The report's lifecycle ends here: a later report for the same engine is
	// a new one and gets its own Event, even on the refit loop's path, where
	// no successful reconcile forgets the record (#2597).
	a.refusals.forget(namespaced.String())
	return true
}

// reportServingChargeOverBudget reports a serving engine whose charge does not
// fit, through the status and Warning event admission refusals use. The text
// says serving over budget, not refused: the engine keeps running. It writes a
// freshly read object: the copy the watcher listed may be behind the
// controller's own write, which the status update would refuse. An object that
// already carries the report gets the message kept current without a second
// Event, so a concurrent pass or a wiped refusal record cannot double-report.
func (a *MetalAgent) reportServingChargeOverBudget(
	ctx context.Context, isvc *inferencev1alpha1.InferenceService, key, msg string, logKV ...interface{},
) {
	a.logger.Warnw("engine is serving over its memory budget",
		append([]interface{}{"key", key, "reason", msg}, logKV...)...)
	namespaced := types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Name}
	fresh := &inferencev1alpha1.InferenceService{}
	if err := a.config.K8sClient.Get(ctx, namespaced, fresh); err != nil {
		a.logger.Warnw("failed to fetch InferenceService to report an engine over budget",
			"key", key, "error", err)
		return
	}
	prev := statusBeforeRefusal(fresh)
	if hasServingChargeReport(fresh) {
		// The live object already carries the report. Keep its message
		// current when the numbers moved; the pass that wrote the report owns
		// its requeue, and no second Event goes out (#2597).
		if prev.message != msg {
			fresh.Status.SchedulingMessage = msg
			if err := a.config.K8sClient.Status().Update(ctx, fresh); err != nil {
				a.logger.Warnw("failed to update a serving engine's memory report",
					"key", key, "error", err)
			}
		}
		return
	}
	fresh.Status.SchedulingStatus = EventReasonInsufficientMemory
	fresh.Status.SchedulingMessage = msg
	// The Warning Event follows only when the status write stuck: a failed
	// write leaves the retry to report again, and the single Event goes out
	// once with the status that lands (#2597).
	emitted, statusOK := a.publishRefusal(ctx, fresh, prev, servingChargeReportPrefix)
	if emitted && statusOK {
		a.emitInferenceEvent(ctx, &ManagedProcess{Namespace: fresh.Namespace, Name: fresh.Name},
			corev1.EventTypeWarning, EventReasonInsufficientMemory, "%s", msg)
	}
	if !statusOK {
		// The status did not stick: drop the record the failed attempt noted,
		// so the retry reports the episode again and its Event is not swallowed
		// by the dedup of an attempt that emitted nothing.
		a.refusals.forget(namespaced.String())
	}
}

// defaultServingBudgetRefitInterval is how often the agent re-fits every
// serving engine's charge against the budget its Model sets today (#2597). A
// Model edit never moves an InferenceService's resourceVersion, so the watcher
// alone would never look at a running engine's budget again. The interval
// matches the heartbeat's: responsive enough for a budget edit, and one Model
// Get per engine per tick is a fraction of the watcher's own poll load.
const defaultServingBudgetRefitInterval = 30 * time.Second

// runServingBudgetRefitLoop re-fits the serving engines on a tick until ctx
// ends (#2597). The reconcile path re-fits an engine when its InferenceService
// is delivered; this loop covers the edits no event carries, a Model's budget
// among them. An engine whose re-check arms a backoff requeue (a standing
// report, a failed clear) is delivered by the watcher as well, so the tick only
// has to notice what nothing else does.
func (a *MetalAgent) runServingBudgetRefitLoop(ctx context.Context) {
	interval := a.servingBudgetRefitInterval
	if interval <= 0 {
		interval = defaultServingBudgetRefitInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		a.refitServingBudgets(ctx)
	}
}

// refitServingBudgets re-fits one pass of every engine this agent serves,
// spawned or adopted, with a charge record or fitted from its recorded bytes
// (#2597). It snapshots the engines under mu and does the re-check's I/O
// unlocked, like the watcher's poll; a re-check that fails keeps whatever
// report stands and tries again on the next tick. A service that is deleting,
// stopped, or whose spec moved is left to the reconcile that delivers it, and
// an adopted engine is charged what admission would charge today first, so
// the loop mirrors reconcileProcess's matching-spec branch.
func (a *MetalAgent) refitServingBudgets(ctx context.Context) {
	a.mu.RLock()
	snapshot := make([]*ManagedProcess, 0, len(a.processes))
	for _, p := range a.processes {
		snapshot = append(snapshot, p)
	}
	a.mu.RUnlock()
	for _, p := range snapshot {
		if ctx.Err() != nil {
			return
		}
		namespaced := types.NamespacedName{Namespace: p.Namespace, Name: p.Name}
		isvc := &inferencev1alpha1.InferenceService{}
		if err := a.config.K8sClient.Get(ctx, namespaced, isvc); err != nil {
			a.logger.Warnw("skipping a serving engine whose InferenceService is not available; "+
				"any standing report keeps its numbers until the next pass",
				"key", namespaced.String(), "error", err)
			continue
		}
		if isvc.DeletionTimestamp != nil || isvcStopped(isvc) {
			// The reconcile that delivers this service owns a deleting or
			// stopped one; a report here would name an engine that is on its
			// way out.
			continue
		}
		key := namespaced.String()
		a.mu.RLock()
		current := a.processes[key] == p
		specHash := ""
		if current {
			specHash = p.SpecHash
		}
		a.mu.RUnlock()
		if !current {
			continue // replaced or stopped mid-pass; the next pass snapshots fresh
		}
		if !sameEngineSpec(specHash, isvc) {
			continue // the spec moved; the reconcile stops and respawns the engine
		}
		// Mirror reconcileProcess's matching-spec branch: charge an adopted
		// engine what admission would charge today, then re-fit the charge
		// against the budget its Model sets now (#2535, #2597).
		if !a.reestimateAdoptedCharge(ctx, isvc, key, p) {
			a.recheckServingCharge(ctx, isvc, key, p)
		}
	}
}
