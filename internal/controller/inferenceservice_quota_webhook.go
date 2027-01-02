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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/internal/webhook/quota"
	"github.com/defilantech/llmkube/pkg/apiutil"
)

// +kubebuilder:webhook:path=/validate-inference-llmkube-dev-v1alpha1-inferenceservice-quota,mutating=false,failurePolicy=fail,sideEffects=None,groups=inference.llmkube.dev,resources=inferenceservices,verbs=create;update,versions=v1alpha1,name=vinferenceservicequota.inference.llmkube.dev,admissionReviewVersions=v1

// kueueQueueNameLabel marks an InferenceService as Kueue-managed. Quota
// admission for such services is owned by Kueue (ClusterQueue quota via the
// llmkube-kueue integration); the GPUQuota webhook defers so the two
// systems never double-gate the same object (a suspended service being
// unsuspended by Kueue admission would otherwise be re-denied here when
// the namespace quota is tight, deadlocking admission). See #1251.
const kueueQueueNameLabel = "kueue.x-k8s.io/queue-name"

// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=gpuquotas,verbs=get;list;watch
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=inferenceservices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// InferenceServiceQuotaValidator validates InferenceService CRs against
// GPUQuota admission rules. It rejects an InferenceService whose GPU
// allocation would exceed an applicable quota.
//
// NOTE: This webhook does NOT update GPUQuota.Status.AdmissionDenials.
// A validating webhook is sideEffects=None, so writing status from it
// would violate the admission webhook contract. The denial counter is
// a documented follow-up (a metric or a reconciler-observed counter).
type InferenceServiceQuotaValidator struct {
	Client client.Client
	// APIReader avoids stale Namespace existence and labels during admission.
	APIReader client.Reader
	// VRAMPerDeviceGiB is the fleet-level device memory per whole GPU
	// (--gpu-sharing-vram-per-device-gib), used to derive the VRAM footprint
	// of exclusive-mode workloads for vramBytes accounting. Zero means
	// unconfigured: exclusive footprints are then unknowable, and admission
	// against a quota that declares a vramBytes cap is denied with an
	// actionable message rather than silently waved through.
	VRAMPerDeviceGiB int
	// GPUSharingSharedPool mirrors the reconciler's shared-pool node
	// selector (--gpu-sharing-shared-pool-selector) so gpuSharing specs are
	// validated at admission with the same rules the reconciler applies:
	// a shared-mode InferenceService on a fleet with no configured pool is
	// rejected at kubectl apply instead of sitting Phase=Failed (#1196
	// story 5).
	GPUSharingSharedPool map[string]string
}

// InferenceServiceQuotaWebhookOptions carries the fleet-level configuration
// the quota webhook shares with the reconcilers.
type InferenceServiceQuotaWebhookOptions struct {
	VRAMPerDeviceGiB     int
	GPUSharingSharedPool map[string]string
}

var _ admission.Validator[*inferencev1alpha1.InferenceService] = &InferenceServiceQuotaValidator{}

// SetupInferenceServiceQuotaWebhookWithManager registers the InferenceService
// GPUQuota validating webhook.
//
// The custom path is REQUIRED and must match the +kubebuilder:webhook marker
// above (and therefore config/webhook + the chart's ValidatingWebhookConfiguration).
// Without it, the builder registers the handler at controller-runtime's default
// path for InferenceService (/validate-inference-llmkube-dev-v1alpha1-inferenceservice),
// while the generated webhook config points admission at
// /validate-inference-llmkube-dev-v1alpha1-inferenceservice-quota. The API
// server would then call a path the server does not serve and, with
// failurePolicy=Fail, fail closed on EVERY InferenceService admission whenever
// multitenancy is enabled. The distinct -quota suffix keeps this webhook from
// colliding with any future default-path InferenceService webhook.
func SetupInferenceServiceQuotaWebhookWithManager(mgr ctrl.Manager, opts InferenceServiceQuotaWebhookOptions) error {
	return ctrl.NewWebhookManagedBy(mgr, &inferencev1alpha1.InferenceService{}).
		WithValidator(&InferenceServiceQuotaValidator{
			Client:               mgr.GetClient(),
			APIReader:            mgr.GetAPIReader(),
			VRAMPerDeviceGiB:     opts.VRAMPerDeviceGiB,
			GPUSharingSharedPool: opts.GPUSharingSharedPool,
		}).
		WithValidatorCustomPath("/validate-inference-llmkube-dev-v1alpha1-inferenceservice-quota").
		Complete()
}

// ValidateCreate validates an InferenceService on creation.
func (v *InferenceServiceQuotaValidator) ValidateCreate(ctx context.Context, isvc *inferencev1alpha1.InferenceService) (admission.Warnings, error) {
	log.FromContext(ctx).V(1).Info("validating InferenceService create against GPUQuota", "name", isvc.Name, "namespace", isvc.Namespace)
	return multiNodeAutoscalingWarnings(isvc), v.validate(ctx, isvc)
}

// ValidateUpdate validates an InferenceService on update.
func (v *InferenceServiceQuotaValidator) ValidateUpdate(ctx context.Context, oldISvc, isvc *inferencev1alpha1.InferenceService) (admission.Warnings, error) {
	log.FromContext(ctx).V(1).Info("validating InferenceService update against GPUQuota", "name", isvc.Name, "namespace", isvc.Namespace)
	return multiNodeAutoscalingWarnings(isvc), v.validate(ctx, isvc)
}

// multiNodeAutoscalingWarnings warns, without rejecting, when spec.autoscaling
// is set on a spec.multiNode service: the reconciler creates no HPA for it
// (#2094). A rejection would strand existing objects that already carry both
// fields, since every later update would fail admission. Pure (isvc.Spec only).
func multiNodeAutoscalingWarnings(isvc *inferencev1alpha1.InferenceService) admission.Warnings {
	if isvc.Spec.MultiNode == nil || isvc.Spec.Autoscaling == nil {
		return nil
	}
	return admission.Warnings{"spec.autoscaling has no effect with spec.multiNode: no HorizontalPodAutoscaler is created for a " +
		"multiNode group, and the AutoscalingReady condition reports UnsupportedForMultiNode; remove spec.autoscaling"}
}

// ValidateDelete is a no-op: deleting an InferenceService is always allowed.
func (v *InferenceServiceQuotaValidator) ValidateDelete(_ context.Context, _ *inferencev1alpha1.InferenceService) (admission.Warnings, error) {
	return nil, nil
}

// validate checks the InferenceService against all applicable GPUQuotas and
// returns an error if any quota denies the admission.
func (v *InferenceServiceQuotaValidator) validate(ctx context.Context, isvc *inferencev1alpha1.InferenceService) error {
	// Fetch the referenced Model once, best-effort: the spec validations
	// below and the quota accounting all read it. At admission time the
	// Model may not exist yet; a nil Model is undecidable for cross-Model
	// checks and falls through to resources.gpu in apiutil.GPUCount, exactly
	// as the reconciler would on first sight.
	model := v.fetchModel(ctx, isvc)

	// gpuSharing spec validation first (#1196 story 5): an invalid or
	// unsatisfiable sharing spec is rejected at admission with the same
	// rules the reconciler applies, instead of being accepted and then
	// parked at Phase=Failed. These are spec errors, not quota denials, so
	// they do not touch the denial counter. The reconcile-time gate stays
	// as the backstop for installs that run without this webhook
	// (multitenancy disabled).
	if err := v.validateGPUSharing(isvc, model); err != nil {
		return fmt.Errorf("invalid gpuSharing spec: %w", err)
	}

	// A metal-agent-only runtime on a non-Metal Model is a spec error too
	// (#525): reject it here instead of letting the reconciler park it at
	// Phase=Failed. The Model is best-effort; an absent one is re-checked at
	// reconcile.
	if err := validateRuntimePlacement(isvc, model); err != nil {
		return fmt.Errorf("invalid runtime: %w", err)
	}

	// The operator renders spec.radianceConfig.config into the pod's config
	// file; reject what it would refuse to render here rather than park the
	// service at Phase=Failed. The reconciler runs the same check.
	if err := validateRadianceConfig(isvc); err != nil {
		return fmt.Errorf("invalid radianceConfig: %w", err)
	}

	// spec.multiNode cannot run on a Model that allocates GPUs through DRA
	// resourceClaims (#2061): CEL on the InferenceService cannot see the
	// Model, so reject it here like the spec errors above and let the
	// reconciler backstop installs that run without this webhook.
	if err := multiNodeResourceClaimsConflict(isvc, model); err != nil {
		return fmt.Errorf("invalid multiNode spec: %w", err)
	}

	// Kueue-managed services defer quota gating to Kueue. Spec validation
	// above still applies; only the GPUQuota accounting is skipped. The
	// GPUQuota status reconciler continues to include these services in
	// usage aggregation for observability.
	if isvc.Labels[kueueQueueNameLabel] != "" {
		log.FromContext(ctx).V(1).Info("skipping GPUQuota gating for Kueue-managed InferenceService",
			"name", isvc.Name, "namespace", isvc.Namespace)
		return nil
	}

	quotas, err := v.listApplicableQuotas(ctx, isvc)
	if err != nil {
		return fmt.Errorf("listing applicable GPUQuotas: %w", err)
	}

	for _, q := range quotas {
		allow, reason := v.decide(ctx, q, isvc, model)
		if !allow {
			// Record the denial as a metric (#416): a sideEffects=None
			// validating webhook cannot mutate the GPUQuota status counter,
			// so the per-quota denial count is surfaced here instead.
			llmkubemetrics.GPUQuotaAdmissionDenialsTotal.WithLabelValues(q.Name, q.Namespace).Inc()
			return fmt.Errorf("GPUQuota %q denied: %s", q.Name, reason)
		}
	}

	return nil
}

// fetchModel returns the Model referenced by isvc.Spec.ModelRef, or nil when
// the reference is empty or the Model cannot be read. Admission-time Model
// absence is expected (the reconciler backstops with the real Model); a nil
// Model resolves with the NVIDIA-default vendor exactly as the reconciler
// would on first sight.
func (v *InferenceServiceQuotaValidator) fetchModel(ctx context.Context, isvc *inferencev1alpha1.InferenceService) *inferencev1alpha1.Model {
	if isvc.Spec.ModelRef == "" {
		return nil
	}
	m := &inferencev1alpha1.Model{}
	if err := v.Client.Get(ctx, types.NamespacedName{Name: isvc.Spec.ModelRef, Namespace: isvc.Namespace}, m); err != nil {
		return nil
	}
	return m
}

// validateGPUSharing runs the resolver's sharing rules plus the explicit
// parallelism cross-checks against the incoming InferenceService. The Model
// is fetched once by validate, best-effort: at admission time it may not
// exist yet, and a nil Model resolves with the NVIDIA-default vendor exactly
// as the reconciler would on first sight.
func (v *InferenceServiceQuotaValidator) validateGPUSharing(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) error {
	if _, err := resolveGPUSharing(isvc, model, v.GPUSharingSharedPool); err != nil {
		return err
	}
	if err := gpuSharingParallelismConflict(isvc); err != nil {
		return err
	}
	return parallelismExceedsGPUCount(isvc, model)
}

// listApplicableQuotas returns all GPUQuotas whose scope covers the given
// InferenceService's namespace. A quota covers a namespace when:
//   - NamespaceRef == the namespace, OR
//   - Selector matches the Namespace's labels.
func (v *InferenceServiceQuotaValidator) listApplicableQuotas(ctx context.Context, isvc *inferencev1alpha1.InferenceService) ([]inferencev1alpha1.GPUQuota, error) {
	var quotaList inferencev1alpha1.GPUQuotaList
	if err := v.Client.List(ctx, &quotaList); err != nil {
		return nil, err
	}

	var ns corev1.Namespace
	reader := v.APIReader
	if reader == nil {
		reader = v.Client
	}
	if err := reader.Get(ctx, types.NamespacedName{Name: isvc.Namespace}, &ns); err != nil {
		return nil, err
	}

	nsLabels := labels.Set(ns.Labels)

	var applicable []inferencev1alpha1.GPUQuota
	for _, q := range quotaList.Items {
		if q.Spec.NamespaceRef == isvc.Namespace {
			applicable = append(applicable, q)
			continue
		}
		if q.Spec.Selector != nil {
			selector, err := metav1.LabelSelectorAsSelector(q.Spec.Selector)
			if err != nil {
				// Malformed selector: skip this quota rather than failing the
				// entire validation. The reconciler will surface this as a
				// status condition.
				continue
			}
			if selector.Matches(nsLabels) {
				applicable = append(applicable, q)
			}
		}
	}

	return applicable, nil
}

// decide evaluates a single InferenceService against a single GPUQuota using
// the pure quota.Decide function. It computes current usage by listing
// InferenceServices in the quota's scope and summing their GPU and VRAM
// allocations.
func (v *InferenceServiceQuotaValidator) decide(ctx context.Context, q inferencev1alpha1.GPUQuota, isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) (bool, string) {
	currentUsage, err := v.currentUsage(ctx, q, isvc)
	if err != nil {
		// If we cannot read current usage, deny to be safe.
		return false, fmt.Sprintf("failed to read current usage: %v", err)
	}

	// Derive the incoming VRAM footprint from the gpuSharing spec (partition
	// profile / shared memory limit / exclusive fleet config; see
	// podVRAMBytes). A quota that declares a vramBytes cap cannot admit a
	// workload whose footprint is unknowable: waving it through would let
	// undeclared workloads consume the very budget the cap exists to protect.
	vramBytes, vramKnown := v.serviceVRAMBytes(ctx, isvc)
	if !vramKnown && q.Spec.VRAMBytes > 0 {
		return false, fmt.Sprintf(
			"cannot derive the VRAM footprint required by this quota's vramBytes cap: " +
				"declare gpuSharing.memoryLimitGiB (shared), a partition profile (partitioned), " +
				"or configure --gpu-sharing-vram-per-device-gib for exclusive workloads")
	}

	incoming := quota.Incoming{
		GPUCount:  gpuCount(isvc, model),
		VRAMBytes: vramBytes,
		Priority:  isvc.Spec.Priority,
	}

	// CostBudgetRef integration is a documented follow-up; for now we always
	// pass costBudgetBreached=false.
	return quota.Decide(q.Spec, currentUsage, incoming, false)
}

// serviceVRAMBytes derives the total VRAM footprint of an InferenceService
// for this validator's fleet configuration. Thin wrapper over the shared
// serviceVRAMBytesFor used by both the webhook and the GPUQuota reconciler.
func (v *InferenceServiceQuotaValidator) serviceVRAMBytes(ctx context.Context, isvc *inferencev1alpha1.InferenceService) (int64, bool) {
	return serviceVRAMBytesFor(ctx, v.Client, isvc, v.VRAMPerDeviceGiB)
}

// currentUsage lists InferenceServices in the quota's scope and sums their
// GPU allocations. When called for an update, the incoming object is excluded
// from the sum (it is already stored).
func (v *InferenceServiceQuotaValidator) currentUsage(ctx context.Context, q inferencev1alpha1.GPUQuota, isvc *inferencev1alpha1.InferenceService) (quota.Usage, error) {
	var isvcList inferencev1alpha1.InferenceServiceList

	if q.Spec.NamespaceRef != "" {
		// Namespace-scoped quota: only list ISVCs in that namespace.
		if err := v.Client.List(ctx, &isvcList, client.InNamespace(q.Spec.NamespaceRef)); err != nil {
			return quota.Usage{}, err
		}
	} else if q.Spec.Selector != nil {
		// Selector-scoped quota: list ISVCs across all namespaces.
		if err := v.Client.List(ctx, &isvcList); err != nil {
			return quota.Usage{}, err
		}
	} else {
		// No scope defined (should not happen due to CRD validation, but be safe).
		return quota.Usage{}, nil
	}

	var usage quota.Usage
	for _, i := range isvcList.Items {
		// Exclude the incoming object from the sum (it is already stored on
		// update, so including it would double-count).
		if i.Namespace == isvc.Namespace && i.Name == isvc.Name {
			continue
		}
		// Fetch the referenced Model best-effort so the per-pod GPU count
		// matches the pod spec (which prefers hardware.gpu.count). A nil
		// Model falls through to resources.gpu in apiutil.GPUCount.
		model := v.fetchModel(ctx, &i)
		usage.GPUCount += gpuCount(&i, model)
		// Stored objects whose VRAM footprint cannot be derived contribute
		// zero: they were admitted before the cap (or before their footprint
		// was declarable) and cannot be retroactively rejected. The cap
		// ratchets on new admissions instead (see decide's unknown-denial).
		if vram, known := v.serviceVRAMBytes(ctx, &i); known {
			usage.VRAMBytes += vram
		}
	}

	return usage, nil
}

// gpuCount returns the total GPU count for an InferenceService across all
// replicas, routing through apiutil.GPUCount so a Model-declared
// hardware.gpu.count is charged per replica however the GPUs are allocated:
// on the device-plugin path count is also the pod's resource limit, while on
// the DRA path the pod requests no device-plugin GPU (resourceClaims
// allocate the devices, #2059) and the quota still charges count, so a DRA
// workload costs the same against the cap as the equivalent device-plugin
// one. Charging the declared count rather than the rendered pod requests is
// deliberate (#2061). A Model with claims but no count is charged only the
// isvc.spec.resources.gpu fallback in apiutil.GPUCount, and nothing when
// that is also unset; the claimed devices themselves are not yet declarable
// (see the DRA guide's GPU-quota note). The Model argument is nil-safe; when
// nil the count falls back to isvc.Spec.Resources.GPU.
//
// When autoscaling is configured, the replica count used for quota
// accounting is the autoscaling maxReplicas (the worst-case headroom the
// service can reach under HPA), not spec.replicas. The HPA targets the
// Deployment directly, so HPA-driven scale-up never re-enters the
// InferenceService admission webhook; charging spec.replicas would let a
// service admitted at 1 GPU scale to maxReplicas GPU-consuming pods with no
// further quota check (#1311). maxReplicas is capped at 100 by the CRD, so
// this is the ceiling the quota must cover. Scale-to-zero (minReplicas 0,
// maxReplicas 1) also caps spec.replicas at 1 by CRD validation, so
// maxReplicas 1 is its ceiling as well.
func gpuCount(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) int32 {
	perPod := apiutil.GPUCount(isvc, model)
	replicas := int32(1)
	if isvc.Spec.Autoscaling != nil {
		// maxReplicas is a required field of AutoscalingSpec (no pointer),
		// so it is always present when autoscaling is configured.
		replicas = isvc.Spec.Autoscaling.MaxReplicas
	} else if isvc.Spec.Replicas != nil {
		replicas = *isvc.Spec.Replicas
	}
	return perPod * replicas
}
