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
	"maps"
	"math"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// ReasonInvalidDRIRenderGIDLabel is the Warning Event reason for a node whose
// llmkube.dev/dri-render-gid label is not a usable GID. The node is then
// treated as unlabeled, and without the Event its pods would fall back to CPU
// with nothing naming the typo (#1560).
const ReasonInvalidDRIRenderGIDLabel = "InvalidDRIRenderGIDLabel"

// takesNodeRenderGID reports whether the operator chooses the render group of
// isvc's pods: they request the DRI render node, and the user did not take
// over the pod security context (see inferPodSecurityContext).
func (r *InferenceServiceReconciler) takesNodeRenderGID(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) bool {
	if isvc.Spec.PodSecurityContext != nil {
		return false
	}
	sharing, err := resolveGPUSharing(isvc, model, r.GPUSharingSharedPool)
	return err == nil && sharing.resourceName == vulkanDRIResourceName
}

// renderGIDNodes lists the nodes isvc's render group is resolved from, or none
// when the operator does not choose it. A failed list is an error rather than
// an empty fleet: rendering without the labels would roll the pods onto a
// group that cannot open the device.
func (r *InferenceServiceReconciler) renderGIDNodes(ctx context.Context, isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) ([]corev1.Node, error) {
	if !r.takesNodeRenderGID(isvc, model) {
		return nil, nil
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list nodes for the DRI render GID: %w", err)
	}
	return nodes.Items, nil
}

// reportInvalidRenderGIDLabels emits a Warning Event on isvc for each node whose
// unusable label would otherwise have given one of its pods a group. A bad label
// anywhere else in the cluster is not this service's problem.
func (r *InferenceServiceReconciler) reportInvalidRenderGIDLabels(isvc *inferencev1alpha1.InferenceService, nodes []corev1.Node, specs ...*corev1.PodSpec) {
	if r.Recorder == nil {
		return
	}
	reported := map[string]struct{}{}
	for _, spec := range specs {
		for _, node := range renderGIDCandidates(spec, nodes) {
			value, labeled := node.Labels[inferencev1alpha1.LabelDRIRenderGID]
			_, valid := nodeRenderGID(node)
			_, done := reported[node.Name]
			if !labeled || valid || done {
				continue
			}
			reported[node.Name] = struct{}{}
			r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, ReasonInvalidDRIRenderGIDLabel, "Reconcile",
				"Ignoring label %s=%q on node %s: want a GID between 1 and %d (stat -c '%%g' /dev/dri/renderD128). "+
					"The node is treated as unlabeled.", inferencev1alpha1.LabelDRIRenderGID, value, node.Name, math.MaxInt32)
		}
	}
}

// nodeRenderGID reads the node's render GID label. GID 0 is refused along with
// malformed values: a kubelet can label its own Node, and that must not be a
// way to put pods in the root group.
func nodeRenderGID(node *corev1.Node) (int64, bool) {
	gid, err := strconv.ParseInt(node.Labels[inferencev1alpha1.LabelDRIRenderGID], 10, 32)
	return gid, err == nil && gid > 0
}

// advertisesRenderNode goes by the presence of the resource, not its quantity:
// the quantity drops to 0 whenever the device plugin restarts, and the pod
// template must not change with it.
func advertisesRenderNode(node *corev1.Node) bool {
	_, ok := node.Status.Allocatable[vulkanDRIResourceName]
	return ok
}

// renderGIDCandidates returns the nodes whose render group a pod with this spec
// can need: those its nodeSelector and required affinity allow and that
// advertise the render device. Taints are not evaluated.
//
// The device is required because a kubelet can set this label on its own Node
// (NodeRestriction does not cover llmkube.dev/*). Without it any node of the
// cluster, CPU-only ones included, could choose a group for pods that run on
// other nodes, or restart them by changing its label.
//
// A pod pinned with nodeName runs on that node and no other, so its label only
// affects its own pods and counts before the device plugin has registered.
func renderGIDCandidates(spec *corev1.PodSpec, nodes []corev1.Node) []*corev1.Node {
	required := nodeaffinity.GetRequiredNodeAffinity(&corev1.Pod{Spec: *spec})
	var candidates []*corev1.Node
	for i := range nodes {
		node := &nodes[i]
		if spec.NodeName != "" {
			if node.Name == spec.NodeName {
				candidates = append(candidates, node)
			}
			continue
		}
		// An unparseable term matches no node for the scheduler either.
		if ok, err := required.Match(node); err == nil && ok && advertisesRenderNode(node) {
			candidates = append(candidates, node)
		}
	}
	return candidates
}

// applyNodeRenderGIDs replaces the --dri-render-gid group the builder rendered
// into spec with the groups of the nodes the pod can run on (#1572), as
// renderGIDCandidates picks them.
//
// supplementalGroups is fixed when the pod is created and the node is chosen
// after that, so a pod several nodes qualify for carries the group of each of
// them. A nodeSelector or required affinity narrows the set, and a pod pinned
// with nodeName gets exactly its node's group.
//
// fallback (--dri-render-gid) stands in for every qualifying node that carries
// no label, and for the whole fleet when no qualifying node is labeled. A
// cluster that labels nothing therefore renders exactly what the builder did.
func applyNodeRenderGIDs(spec *corev1.PodSpec, nodes []corev1.Node, fallback int64) {
	if spec.SecurityContext == nil {
		return
	}
	gids := map[int64]struct{}{}
	unlabeled := false
	for _, node := range renderGIDCandidates(spec, nodes) {
		if gid, ok := nodeRenderGID(node); ok {
			gids[gid] = struct{}{}
		} else {
			unlabeled = true
		}
	}
	if len(gids) == 0 {
		return
	}
	if unlabeled && fallback > 0 {
		gids[fallback] = struct{}{}
	}
	others := slices.DeleteFunc(slices.Clone(spec.SecurityContext.SupplementalGroups),
		func(g int64) bool { return g == fallback })
	// Sorted: the order is part of the template hash.
	spec.SecurityContext.SupplementalGroups = append(slices.Sorted(maps.Keys(gids)), others...)
}

// liveRenderGIDs returns the live Deployment's pod security context when the
// only change desired would make is to drop groups from it, and nil otherwise.
//
// A Node object that goes away (an autoscaler scale-down, a node being
// replaced) takes its label with it. Dropping its group right away would
// restart every service that could have run there, to remove a group that does
// no harm, and restart them again when the node returns. The group goes with
// the next template change instead.
//
// An empty desired set is not held back, so setting --dri-render-gid to 0
// still takes effect (OpenShift's SCC rejects a pod with a foreign group).
func liveRenderGIDs(desired, live corev1.PodTemplateSpec, storedHash string) *corev1.PodSecurityContext {
	want, have := desired.Spec.SecurityContext, live.Spec.SecurityContext
	if want == nil || have == nil || len(want.SupplementalGroups) == 0 {
		return nil
	}
	for _, g := range want.SupplementalGroups {
		if !slices.Contains(have.SupplementalGroups, g) {
			return nil
		}
	}
	kept := want.DeepCopy()
	kept.SupplementalGroups = slices.Clone(have.SupplementalGroups)
	desired.Spec.SecurityContext = kept
	if desiredTemplateHash(desired) != storedHash {
		return nil
	}
	return kept
}

// findInferenceServicesForNode enqueues the services whose render group is
// resolved from node labels, so labeling a node reaches a running service
// without waiting for a resync. The Models are listed once rather than read per
// service, and a cluster with no DRI Model stops there.
func (r *InferenceServiceReconciler) findInferenceServicesForNode(ctx context.Context, _ client.Object) []reconcile.Request {
	models := &inferencev1alpha1.ModelList{}
	if err := r.List(ctx, models); err != nil {
		return nil
	}
	onRenderNode := map[types.NamespacedName]*inferencev1alpha1.Model{}
	for i := range models.Items {
		if model := &models.Items[i]; gpuResourceNameForSpec(model) == vulkanDRIResourceName {
			onRenderNode[client.ObjectKeyFromObject(model)] = model
		}
	}
	if len(onRenderNode) == 0 {
		return nil
	}
	services := &inferencev1alpha1.InferenceServiceList{}
	if err := r.List(ctx, services); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range services.Items {
		isvc := &services.Items[i]
		model := onRenderNode[types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Spec.ModelRef}]
		if model != nil && r.takesNodeRenderGID(isvc, model) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(isvc)})
		}
	}
	return requests
}

// nodeRenderGIDChanged passes the Node events that can change a render group.
// Any label can, since a service's nodeSelector may read it; the status
// heartbeats that make up nearly all Node updates cannot.
var nodeRenderGIDChanged = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return isRenderNode(e.Object) },
	DeleteFunc: func(e event.DeleteEvent) bool { return isRenderNode(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldNode, okOld := e.ObjectOld.(*corev1.Node)
		newNode, okNew := e.ObjectNew.(*corev1.Node)
		if !okOld || !okNew || !(isRenderNode(oldNode) || isRenderNode(newNode)) {
			return false
		}
		return !maps.Equal(oldNode.Labels, newNode.Labels) ||
			advertisesRenderNode(oldNode) != advertisesRenderNode(newNode)
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func isRenderNode(obj client.Object) bool {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return false
	}
	_, labeled := node.Labels[inferencev1alpha1.LabelDRIRenderGID]
	return labeled || advertisesRenderNode(node)
}
