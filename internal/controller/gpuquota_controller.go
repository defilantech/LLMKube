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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/internal/watchscope"
	"github.com/defilantech/llmkube/pkg/apiutil"
)

const (
	gpuQuotaControllerName = "gpuquota"
)

// GPUQuotaReconciler reconciles the GPUQuota CRD. It aggregates GPU and VRAM
// usage from InferenceServices in the quota's scope and writes the totals to
// Status.UsedGPUCount / Status.UsedVRAMBytes. This is a status-only
// reconciler: it never rejects anything or owns external resources.
type GPUQuotaReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// VRAMPerDeviceGiB mirrors the admission webhook's fleet-level device
	// memory per whole GPU (--gpu-sharing-vram-per-device-gib) so observed
	// usage and admission accounting can never disagree about the same
	// object. Zero means exclusive-mode footprints are unknowable and
	// contribute zero to UsedVRAMBytes.
	VRAMPerDeviceGiB int
	// WatchNamespaces is the operator's --watch-namespaces list (#1600). The
	// manager cache holds only these namespaces, so a quota whose scope reaches
	// further counts usage in the watched namespaces only. Empty means
	// cluster-wide.
	WatchNamespaces []string
}

// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=gpuquotas,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=gpuquotas/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inference.llmkube.dev,resources=inferenceservices,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

func (r *GPUQuotaReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reconcileStart := time.Now()
	defer func() {
		llmkubemetrics.ReconcileDuration.WithLabelValues(gpuQuotaControllerName).
			Observe(time.Since(reconcileStart).Seconds())
	}()

	logger := log.FromContext(ctx)
	logger.Info("Reconciling GPUQuota", "name", req.Name, "namespace", req.Namespace)

	gq := &inferencev1alpha1.GPUQuota{}
	if err := r.Get(ctx, req.NamespacedName, gq); err != nil {
		if errors.IsNotFound(err) {
			llmkubemetrics.DeleteGPUQuotaSeries(req.Name, req.Namespace)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get GPUQuota")
		return ctrl.Result{}, err
	}

	// Resolve scope: which namespaces are in-scope for this quota?
	var inScopeNamespaces []string
	switch {
	case gq.Spec.NamespaceRef != "":
		// NamespaceRef set: single namespace scope.
		inScopeNamespaces = []string{gq.Spec.NamespaceRef}
	case gq.Spec.Selector != nil:
		// Selector set: label-selector scope across multiple namespaces.
		sel, err := metav1.LabelSelectorAsSelector(gq.Spec.Selector)
		if err != nil {
			logger.Error(err, "failed to convert GPUQuota selector")
			return ctrl.Result{}, err
		}
		nsList := &corev1.NamespaceList{}
		if err := r.List(ctx, nsList, client.MatchingLabelsSelector{Selector: sel}); err != nil {
			logger.Error(err, "failed to list namespaces for selector")
			return ctrl.Result{}, err
		}
		for _, ns := range nsList.Items {
			inScopeNamespaces = append(inScopeNamespaces, ns.Name)
		}
	default:
		// Both/neither set: no in-scope namespaces. The CEL rule already
		// enforces exactly-one, so this is defensive.
		return ctrl.Result{}, nil
	}

	// A namespace-scoped install only caches the watched namespaces, and the
	// cache refuses a list in any other one. Failing the whole reconcile on
	// that would leave the status stale for the watched namespaces too, so
	// namespaces outside the list are skipped (#1600).
	watched := inScopeNamespaces[:0]
	for _, ns := range inScopeNamespaces {
		if watchscope.Watched(r.WatchNamespaces, ns) {
			watched = append(watched, ns)
		} else {
			logger.V(1).Info("skipping namespace outside --watch-namespaces", "namespace", ns)
		}
	}
	inScopeNamespaces = watched

	// Aggregate GPU and VRAM usage from InferenceServices in the in-scope
	// namespaces. VRAM is derived per service by serviceVRAMBytesFor (the
	// same helper the admission webhook uses): partition profile, shared
	// memoryLimitGiB / Model memory, or exclusive count x fleet
	// VRAMPerDeviceGiB. Services whose footprint cannot be derived
	// contribute zero; they were admitted before the footprint was
	// declarable and the webhook ratchets on new admissions instead.
	var usedGPUCount int32
	var usedVRAMBytes int64
	for _, nsName := range inScopeNamespaces {
		isvcList := &inferencev1alpha1.InferenceServiceList{}
		if err := r.List(ctx, isvcList, client.InNamespace(nsName)); err != nil {
			logger.Error(err, "failed to list InferenceServices", "namespace", nsName)
			return ctrl.Result{}, err
		}
		for _, isvc := range isvcList.Items {
			// Fetch the referenced Model best-effort so the per-pod GPU
			// count matches the pod spec (which prefers hardware.gpu.count).
			// A nil Model falls through to resources.gpu in apiutil.GPUCount.
			var model *inferencev1alpha1.Model
			if isvc.Spec.ModelRef != "" {
				m := &inferencev1alpha1.Model{}
				if err := r.Get(ctx, types.NamespacedName{Name: isvc.Spec.ModelRef, Namespace: isvc.Namespace}, m); err == nil {
					model = m
				}
			}
			// Replicas: nil means 1. When autoscaling is configured, charge
			// maxReplicas (the HPA ceiling) rather than spec.replicas so
			// status.usedGPUCount reflects the worst-case headroom the service
			// can reach, matching the admission-time accounting (#1311).
			replicas := int32(1)
			if isvc.Spec.Autoscaling != nil {
				replicas = isvc.Spec.Autoscaling.MaxReplicas
			} else if isvc.Spec.Replicas != nil {
				replicas = *isvc.Spec.Replicas
			}
			usedGPUCount += apiutil.GPUCount(&isvc, model) * replicas

			if vram, known := serviceVRAMBytesFor(ctx, r.Client, &isvc, r.VRAMPerDeviceGiB); known {
				usedVRAMBytes += vram
			}
		}
	}

	// Write status.
	desired := gq.DeepCopy()
	desired.Status.UsedGPUCount = usedGPUCount
	desired.Status.UsedVRAMBytes = usedVRAMBytes

	if err := r.Status().Patch(ctx, desired, client.MergeFrom(gq)); err != nil {
		logger.Error(err, "failed to update GPUQuota status")
		return ctrl.Result{}, err
	}

	// Publish per-quota usage and cap gauges (#416) so the multi-tenancy
	// dashboard can plot utilization = used / limit.
	llmkubemetrics.GPUQuotaUsedGPUCount.WithLabelValues(gq.Name, gq.Namespace).Set(float64(usedGPUCount))
	llmkubemetrics.GPUQuotaGPUCountLimit.WithLabelValues(gq.Name, gq.Namespace).Set(float64(gq.Spec.GPUCount))
	llmkubemetrics.GPUQuotaUsedVRAMBytes.WithLabelValues(gq.Name, gq.Namespace).Set(float64(usedVRAMBytes))
	llmkubemetrics.GPUQuotaVRAMBytesLimit.WithLabelValues(gq.Name, gq.Namespace).Set(float64(gq.Spec.VRAMBytes))

	return ctrl.Result{}, nil
}

// SetupWithManager wires up the GPUQuota primary watch and the secondary
// watch on InferenceService so a changed InferenceService triggers
// re-aggregation of all GPUQuotas whose scope covers the changed service's
// namespace.
func (r *GPUQuotaReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&inferencev1alpha1.GPUQuota{}).
		Watches(
			&inferencev1alpha1.InferenceService{},
			handler.EnqueueRequestsFromMapFunc(r.findGPUQuotasForInferenceService),
		).
		Named(gpuQuotaControllerName).
		Complete(r)
}

// findGPUQuotasForInferenceService returns reconcile requests for every
// GPUQuota whose scope covers the given InferenceService's namespace.
// Mirrors the pattern used by ModelRouterReconciler.findModelRoutersForInferenceService.
func (r *GPUQuotaReconciler) findGPUQuotasForInferenceService(ctx context.Context, obj client.Object) []reconcile.Request {
	isvc, ok := obj.(*inferencev1alpha1.InferenceService)
	if !ok {
		return nil
	}

	gqList := &inferencev1alpha1.GPUQuotaList{}
	if err := r.List(ctx, gqList); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, gq := range gqList.Items {
		if gpuQuotaCoversNamespace(r.Client, &gq, isvc.Namespace) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      gq.Name,
					Namespace: gq.Namespace,
				},
			})
		}
	}
	return requests
}

// gpuQuotaCoversNamespace reports whether the GPUQuota's scope includes the
// given namespace. A quota covers a namespace when:
//   - spec.namespaceRef matches the namespace name, or
//   - spec.selector matches the namespace's labels.
func gpuQuotaCoversNamespace(r client.Client, gq *inferencev1alpha1.GPUQuota, nsName string) bool {
	switch {
	case gq.Spec.NamespaceRef != "":
		return gq.Spec.NamespaceRef == nsName
	case gq.Spec.Selector != nil:
		sel, err := metav1.LabelSelectorAsSelector(gq.Spec.Selector)
		if err != nil {
			return false
		}
		ns := &corev1.Namespace{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: nsName}, ns); err != nil {
			return false
		}
		return sel.Matches(labels.Set(ns.Labels))
	}
	return false
}
