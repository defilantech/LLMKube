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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// DefaultImagePullerImage is the container the keepImagesPulled DaemonSet runs
// beside the member image it mounts. The pod only has to stay up so the
// kubelet keeps the mounted image referenced; pause does that and nothing else.
const DefaultImagePullerImage = "registry.k8s.io/pause:3.10"

const (
	// imagePullerComponent labels every keepImagesPulled DaemonSet and its Pods,
	// so the reconciler can list the ones it may have to delete.
	imagePullerComponent      = "modelpool-image-puller"
	labelImagePuller          = "inference.llmkube.dev/image-puller"
	annotationImagePullerFor  = "inference.llmkube.dev/modelpool-member"
	annotationImagePullerHash = "inference.llmkube.dev/image-puller-spec-hash"
	imagePullerVolume         = "member-image"

	// imagePullerNameMax keeps the DaemonSet name a valid label value, since it
	// is also the selector label.
	imagePullerNameMax = 63

	// modelPoolImagePullerRetry is how soon a pass whose puller writes failed,
	// or whose DRA member names a claim, claim template or device class that
	// does not exist yet, tries again. Neither holds up the slot, so the retry
	// rides a requeue rather than a returned error.
	modelPoolImagePullerRetry = 30 * time.Second
)

// imagePullerName is the DaemonSet name for one pool member, shortened with a
// hash suffix when pool and member names together exceed a label value.
func imagePullerName(pool, member string) string {
	name := sanitizeDNSName(fmt.Sprintf("%s-pull-%s", pool, member))
	if len(name) <= imagePullerNameMax {
		return name
	}
	sum := sha256.Sum256([]byte(pool + "/" + member))
	suffix := hex.EncodeToString(sum[:])[:8]
	return strings.TrimRight(name[:imagePullerNameMax-len(suffix)-1], "-.") + "-" + suffix
}

// imageVolumeSupported reports whether the control plane serves the image
// volume type the puller mounts. It shares the oci:// source floor, and fails
// open on a version it cannot read for the same reason.
func imageVolumeSupported(serverVersion string) bool {
	minor, ok := parseKubernetesMinor(serverVersion)
	return !ok || minor >= ociImageVolumeFloorMinor
}

// imagePullerState collects, per outcome, the members a keepImagesPulled pass
// could not report pulled.
type imagePullerState struct {
	nameTaken   []string
	unsupported []string
	noNodes     []string
	notRendered []string
	pulling     []string
	// awaitingDRA is set when a member names a ResourceClaim,
	// ResourceClaimTemplate or DeviceClass that does not exist yet. The pool
	// does not watch those kinds, so nothing else would reconcile it when an
	// apply creates them after the pool.
	awaitingDRA bool
}

// reconcileImagePullers keeps one image-puller DaemonSet per member while
// spec.keepImagesPulled is set and deletes the pool's pullers otherwise (#2648).
// It returns the ImagesPulled condition to report, or nil to remove it, and
// how soon to look again when a member waits on a DRA object no watch covers.
// One member's failed write does not stop the others or the cleanup; the
// errors come back joined, and the caller reports them without returning
// early.
//
// The image and the scheduling constraints are read from the member's own
// Deployment rather than recomputed: the InferenceService controller keeps it
// at zero replicas while the member is stopped, and its template is exactly
// what a swap would schedule, operator image defaults and runtime overrides
// included. A change to it re-renders the DaemonSet, whose surge-first rolling
// update pulls the new image before releasing the old one.
func (r *ModelPoolReconciler) reconcileImagePullers(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	members map[string]*inferencev1alpha1.InferenceService,
) (*metav1.Condition, time.Duration, error) {
	desired := map[string]bool{}
	var cond *metav1.Condition
	var retry time.Duration
	var errs []error
	switch {
	case !pool.Spec.KeepImagesPulled:
	case !imageVolumeSupported(r.ServerVersion):
		cond = &metav1.Condition{
			Type:   inferencev1alpha1.ConditionModelPoolImagesPulled,
			Status: metav1.ConditionFalse,
			Reason: "ImageVolumeUnsupported",
			Message: fmt.Sprintf("keepImagesPulled mounts each member image as an image volume, which needs "+
				"Kubernetes >= 1.%d (ImageVolume GA); this cluster reports %s", ociImageVolumeFloorMinor, r.ServerVersion),
		}
	default:
		var state imagePullerState
		for _, name := range memberNames(pool) {
			isvc, ok := members[name]
			if !ok {
				continue
			}
			dsName := imagePullerName(pool.Name, name)
			keep, err := r.ensureImagePuller(ctx, pool, isvc, dsName, &state)
			if keep {
				desired[dsName] = true
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
		cond = state.condition()
		if state.awaitingDRA {
			retry = modelPoolImagePullerRetry
		}
	}
	if err := r.deleteStaleImagePullers(ctx, pool, desired); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		cond = &metav1.Condition{
			Type:    inferencev1alpha1.ConditionModelPoolImagesPulled,
			Status:  metav1.ConditionFalse,
			Reason:  "ReconcileFailed",
			Message: err.Error(),
		}
		if !pool.Spec.KeepImagesPulled {
			// Only the cleanup failed; report nothing for an option that is off.
			cond = nil
		}
	}
	if cond != nil {
		cond.ObservedGeneration = pool.Generation
	}
	return cond, retry, errors.Join(errs...)
}

// ensureImagePuller creates or updates one member's DaemonSet and records the
// member in state when its image is not yet pulled everywhere. keep reports
// whether the member should still have a puller: false for a member that
// cannot have one, so a puller left from before is deleted. A member whose
// Deployment is only missing for now keeps the one it has.
func (r *ModelPoolReconciler) ensureImagePuller(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	isvc *inferencev1alpha1.InferenceService,
	dsName string,
	state *imagePullerState,
) (keep bool, err error) {
	// A multiNode member runs per-rank Pods and never a Deployment, so there
	// is no template to read an image and placement from.
	if isvc.Spec.MultiNode != nil {
		state.unsupported = append(state.unsupported, isvc.Name)
		return false, nil
	}
	deploy := &appsv1.Deployment{}
	err = r.Get(ctx, types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Name}, deploy)
	switch {
	case apierrors.IsNotFound(err):
		metal, err := r.isMetalMember(ctx, isvc)
		if err != nil {
			return true, err
		}
		if metal {
			// The metal-agent runs a metal member on its host; the
			// InferenceService controller renders no Deployment for it.
			state.unsupported = append(state.unsupported, isvc.Name)
			return false, nil
		}
		state.notRendered = append(state.notRendered, isvc.Name)
		return true, nil
	case err != nil:
		return true, fmt.Errorf("get Deployment of pool member %q: %w", isvc.Name, err)
	}
	// Only a Deployment the member controls carries its runtime image: a
	// same-named object it refused to take over (DeploymentNameTaken) does not.
	if !metav1.IsControlledBy(deploy, isvc) {
		state.notRendered = append(state.notRendered, isvc.Name)
		return true, nil
	}
	runtime, ok := runtimeContainer(isvc, deploy.Spec.Template.Spec.Containers)
	if !ok || runtime.Image == "" {
		state.notRendered = append(state.notRendered, isvc.Name)
		return true, nil
	}
	nodes, noNode, awaiting, err := r.pullerNodes(ctx, isvc.Namespace, deploy.Spec.Template.Spec, runtime)
	if err != nil {
		return true, err
	}
	if noNode != "" {
		state.noNodes = append(state.noNodes, fmt.Sprintf("%s (%s)", isvc.Name, noNode))
		state.awaitingDRA = state.awaitingDRA || awaiting
		return false, nil
	}
	want := desiredImagePuller(pool, isvc, deploy.Spec.Template.Spec, runtime, dsName, r.imagePullerImage(), nodes)
	if err := controllerutil.SetControllerReference(pool, want, r.Scheme); err != nil {
		return true, fmt.Errorf("own image puller %q: %w", dsName, err)
	}

	existing := &appsv1.DaemonSet{}
	err = r.Get(ctx, client.ObjectKeyFromObject(want), existing)
	switch {
	case apierrors.IsNotFound(err):
		// AlreadyExists is a cache that has not seen this pass's own create
		// from an earlier pass yet; the create event reconciles again.
		if err := r.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
			return true, fmt.Errorf("create image puller %q: %w", dsName, err)
		}
		state.pulling = append(state.pulling, isvc.Name)
		return true, nil
	case err != nil:
		return true, fmt.Errorf("get image puller %q: %w", dsName, err)
	}
	// A same-named DaemonSet the pool does not control is someone else's:
	// never overwrite it.
	if !metav1.IsControlledBy(existing, pool) {
		state.nameTaken = append(state.nameTaken, isvc.Name)
		return true, nil
	}
	if existing.Annotations[annotationImagePullerHash] != want.Annotations[annotationImagePullerHash] {
		updated := existing.DeepCopy()
		updated.Labels = want.Labels
		updated.Annotations = want.Annotations
		updated.Spec.Template = want.Spec.Template
		updated.Spec.UpdateStrategy = want.Spec.UpdateStrategy
		// A conflict is a stale cached copy; the update event that made it
		// stale reconciles again.
		if err := r.Update(ctx, updated); err != nil && !apierrors.IsConflict(err) {
			return true, fmt.Errorf("update image puller %q: %w", dsName, err)
		}
		state.pulling = append(state.pulling, isvc.Name)
		return true, nil
	}

	st := existing.Status
	switch {
	case st.ObservedGeneration < existing.Generation:
		state.pulling = append(state.pulling, isvc.Name)
	case st.DesiredNumberScheduled == 0:
		state.noNodes = append(state.noNodes, isvc.Name)
	case st.UpdatedNumberScheduled < st.DesiredNumberScheduled || st.NumberAvailable < st.DesiredNumberScheduled:
		state.pulling = append(state.pulling, isvc.Name)
	}
	return true, nil
}

// pullerNodes returns the nodes to pin a member's puller to, nil to leave it
// to the copied placement, or a non-empty noNode saying why no node can hold
// the member. awaiting is set with noNode when the reason is a DRA object
// that does not exist yet, which only a retry will notice.
//
// The member's Pod reaches only nodes that have the devices it asks for, but
// the puller asks for none, and a toleration permits a node without
// restricting to it. A default GPU member has no node selector (the device
// request alone keeps it off CPU nodes), and neither, often, does a member
// that gets its GPU from a DRA claim, so without this the puller, and a copy
// of the image the kubelet cannot collect, would land on every node the
// toleration lets it onto. Both device sources narrow it: the nodes whose
// allocatable covers the extended resources, and the nodes that publish a
// device the claims can be allocated from.
func (r *ModelPoolReconciler) pullerNodes(
	ctx context.Context,
	namespace string,
	tmpl corev1.PodSpec,
	runtime corev1.Container,
) (nodes []string, noNode string, awaiting bool, err error) {
	pinned := false
	if want := extendedResourceRequests(runtime); len(want) > 0 {
		nodes, err = r.nodesAdvertising(ctx, want)
		if err != nil {
			return nil, "", false, err
		}
		if len(nodes) == 0 {
			return nil, "no node advertises " + strings.Join(resourceNames(want), ", "), false, nil
		}
		pinned = true
	}
	if len(tmpl.ResourceClaims) > 0 {
		var reach draNodeReach
		reach, err = r.draNodes(ctx, namespace, tmpl.ResourceClaims)
		if err != nil {
			return nil, "", false, err
		}
		if reach.problem != "" {
			return nil, reach.problem, true, nil
		}
		if reach.bounded {
			if pinned {
				nodes = intersectSorted(nodes, reach.nodes)
			} else {
				nodes = reach.nodes
			}
			if len(nodes) == 0 {
				return nil, "no node publishes a DRA device its resource claims can be allocated from", false, nil
			}
		} else {
			logf.FromContext(ctx).V(1).Info("image puller follows the copied placement: every resource claim "+
				"request can use a device not tied to a node, or its device class does not name a driver",
				"namespace", namespace)
		}
	}
	return nodes, "", false, nil
}

func intersectSorted(a, b []string) []string {
	in := make(map[string]bool, len(b))
	for _, s := range b {
		in[s] = true
	}
	var out []string
	for _, s := range a {
		if in[s] {
			out = append(out, s)
		}
	}
	return out
}

// desiredImagePuller renders a member's image-puller DaemonSet from the pod
// template of its Deployment and the runtime container in it. A non-empty
// nodes pins the puller to those nodes on top of the copied placement.
func desiredImagePuller(
	pool *inferencev1alpha1.ModelPool,
	isvc *inferencev1alpha1.InferenceService,
	tmpl corev1.PodSpec,
	runtime corev1.Container,
	name, pullerImage string,
	nodes []string,
) *appsv1.DaemonSet {

	labels := map[string]string{
		"app.kubernetes.io/component":  imagePullerComponent,
		"app.kubernetes.io/managed-by": "llmkube",
		labelImagePuller:               name,
	}
	// Only node placement is copied. Pod (anti-)affinity and spread
	// constraints describe the serving Pod's relation to other Pods, which a
	// per-node puller has no use for; the GPU resources, priority class,
	// scheduler and runtime class are left out too, so the puller never
	// competes with the member for the slot it is warming.
	var affinity *corev1.Affinity
	if tmpl.Affinity != nil && tmpl.Affinity.NodeAffinity != nil {
		affinity = &corev1.Affinity{NodeAffinity: tmpl.Affinity.NodeAffinity.DeepCopy()}
	}
	if len(nodes) > 0 {
		affinity = pinToNodes(affinity, nodes)
	}
	podSpec := corev1.PodSpec{
		NodeSelector:                  copyMap(tmpl.NodeSelector),
		Affinity:                      affinity,
		Tolerations:                   append([]corev1.Toleration(nil), tmpl.Tolerations...),
		ImagePullSecrets:              append([]corev1.LocalObjectReference(nil), tmpl.ImagePullSecrets...),
		AutomountServiceAccountToken:  ptr.To(false),
		EnableServiceLinks:            ptr.To(false),
		TerminationGracePeriodSeconds: ptr.To(int64(1)),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot:   ptr.To(true),
			RunAsUser:      ptr.To(int64(65535)),
			RunAsGroup:     ptr.To(int64(65535)),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{{
			Name:            "pause",
			Image:           pullerImage,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1m"),
					corev1.ResourceMemory: resource.MustParse("8Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("32Mi"),
				},
			},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false),
				ReadOnlyRootFilesystem:   ptr.To(true),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
			VolumeMounts: []corev1.VolumeMount{{
				Name:      imagePullerVolume,
				MountPath: "/member-image",
				ReadOnly:  true,
			}},
		}},
		// The image volume is what holds the member image: the kubelet pulls it
		// before the Pod starts and keeps it referenced while the Pod runs, and
		// no process from it ever executes, so an image without a shell works.
		Volumes: []corev1.Volume{{
			Name: imagePullerVolume,
			VolumeSource: corev1.VolumeSource{
				Image: &corev1.ImageVolumeSource{
					Reference:  runtime.Image,
					PullPolicy: runtime.ImagePullPolicy,
				},
			},
		}},
	}

	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: pool.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				annotationImagePullerFor: isvc.Name,
			},
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
				"app.kubernetes.io/component": imagePullerComponent,
				labelImagePuller:              name,
			}},
			// Surge first: the new Pod pulls the changed image while the old
			// one still holds the previous image, so a node never has neither.
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type: appsv1.RollingUpdateDaemonSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDaemonSet{
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: copyMap(labels)},
				Spec:       podSpec,
			},
		},
	}
	// The API server defaults fields of the stored template, so comparing it
	// with this one would read as drift on every pass. The hash of what this
	// function renders is compared instead.
	raw, _ := json.Marshal(struct {
		Template corev1.PodTemplateSpec
		Strategy appsv1.DaemonSetUpdateStrategy
		Labels   map[string]string
	}{ds.Spec.Template, ds.Spec.UpdateStrategy, labels})
	sum := sha256.Sum256(raw)
	ds.Annotations[annotationImagePullerHash] = hex.EncodeToString(sum[:])
	return ds
}

// extendedResourceRequests returns the extended resources the container
// requests (device-plugin resources such as nvidia.com/gpu), with the amount.
// An extended resource's request and limit are equal when both are set, and
// a limit alone sets the request.
func extendedResourceRequests(c corev1.Container) corev1.ResourceList {
	out := corev1.ResourceList{}
	for _, list := range []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
		for name, q := range list {
			if _, seen := out[name]; seen || q.IsZero() || !isExtendedResourceName(name) {
				continue
			}
			out[name] = q.DeepCopy()
		}
	}
	return out
}

// isExtendedResourceName mirrors the API server's definition
// (IsExtendedResourceName in k8s.io/kubernetes/pkg/apis/core/helper, which is
// not importable): a domain-prefixed name outside kubernetes.io that is not a
// quota "requests." name. cpu, memory, ephemeral-storage and hugepages-* are
// native, so they never narrow the puller.
func isExtendedResourceName(name corev1.ResourceName) bool {
	s := string(name)
	if !strings.Contains(s, "/") || strings.Contains(s, corev1.ResourceDefaultNamespacePrefix) {
		return false
	}
	return !strings.HasPrefix(s, corev1.DefaultResourceRequestsPrefix)
}

func resourceNames(list corev1.ResourceList) []string {
	names := make([]string, 0, len(list))
	for name := range list {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return names
}

// nodesAdvertising lists, sorted, the nodes whose allocatable covers every
// resource in want. It is the device-fit half of what the scheduler checks for
// the member's Pod; the DaemonSet controller still does the selector, affinity
// and taint half from the copied placement.
func (r *ModelPoolReconciler) nodesAdvertising(ctx context.Context, want corev1.ResourceList) ([]string, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var names []string
	for i := range nodes.Items {
		if nodeAdvertises(&nodes.Items[i], want) {
			names = append(names, nodes.Items[i].Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func nodeAdvertises(node *corev1.Node, want corev1.ResourceList) bool {
	for name, q := range want {
		have, ok := node.Status.Allocatable[name]
		if !ok || have.Cmp(q) < 0 {
			return false
		}
	}
	return true
}

// pinToNodes narrows the required node affinity to the given nodes. Terms are
// ORed, so the pin is ANDed into each one, the way applyArchNodeAffinity
// narrows a member. The API server accepts a metadata.name field requirement
// with exactly one value, so a term cannot carry "In [a, b]": each term is
// repeated once per node, pinned to that node, which is how the DaemonSet
// controller pins its own Pods. An empty term matches no node, and pinning it
// would make it match these, so it is kept as it is.
func pinToNodes(affinity *corev1.Affinity, nodes []string) *corev1.Affinity {
	out := affinity.DeepCopy()
	if out == nil {
		out = &corev1.Affinity{}
	}
	if out.NodeAffinity == nil {
		out.NodeAffinity = &corev1.NodeAffinity{}
	}
	if out.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		out.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{}
	}
	selector := out.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	base := selector.NodeSelectorTerms
	if len(base) == 0 {
		// No terms means every node qualifies: the pin alone is the narrowing.
		base = []corev1.NodeSelectorTerm{{}}
	}
	terms := make([]corev1.NodeSelectorTerm, 0, len(base)*len(nodes))
	for _, term := range base {
		if len(selector.NodeSelectorTerms) > 0 && len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0 {
			terms = append(terms, term)
			continue
		}
		for _, node := range nodes {
			pinned := *term.DeepCopy()
			pinned.MatchFields = append(pinned.MatchFields, corev1.NodeSelectorRequirement{
				Key:      metav1.ObjectNameField,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{node},
			})
			terms = append(terms, pinned)
		}
	}
	selector.NodeSelectorTerms = terms
	return out
}

// isMetalMember reports whether the member's Model runs on the metal-agent.
// A Model that does not exist yet is not metal: the member waits like any
// other unrendered one.
func (r *ModelPoolReconciler) isMetalMember(ctx context.Context, isvc *inferencev1alpha1.InferenceService) (bool, error) {
	if isvc.Spec.ModelRef == "" {
		return false, nil
	}
	model := &inferencev1alpha1.Model{}
	err := r.Get(ctx, types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Spec.ModelRef}, model)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("get Model of pool member %q: %w", isvc.Name, err)
	}
	return isMetalModel(model), nil
}

// runtimeContainer finds the serving container in a member's pod template by
// the backend's container name, falling back to the first container.
func runtimeContainer(isvc *inferencev1alpha1.InferenceService, containers []corev1.Container) (corev1.Container, bool) {
	if len(containers) == 0 {
		return corev1.Container{}, false
	}
	want := resolveBackend(isvc).ContainerName()
	for _, c := range containers {
		if c.Name == want {
			return c, true
		}
	}
	return containers[0], true
}

// deleteStaleImagePullers deletes the pool's image-puller DaemonSets that are
// not in desired: every one when keepImagesPulled is off, else those of
// members that left spec.members.
func (r *ModelPoolReconciler) deleteStaleImagePullers(ctx context.Context, pool *inferencev1alpha1.ModelPool, desired map[string]bool) error {
	list := &appsv1.DaemonSetList{}
	if err := r.List(ctx, list, client.InNamespace(pool.Namespace),
		client.MatchingLabels{"app.kubernetes.io/component": imagePullerComponent}); err != nil {
		return fmt.Errorf("list image pullers: %w", err)
	}
	for i := range list.Items {
		ds := &list.Items[i]
		if desired[ds.Name] || !metav1.IsControlledBy(ds, pool) {
			continue
		}
		logf.FromContext(ctx).Info("deleting image puller", "pool", pool.Name, "daemonSet", ds.Name)
		if err := r.Delete(ctx, ds); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete image puller %q: %w", ds.Name, err)
		}
	}
	return nil
}

// condition summarizes a pass. The reason names the most actionable problem:
// one the operator must fix before one that only needs time.
func (s imagePullerState) condition() *metav1.Condition {
	type part struct {
		reason, label string
		members       []string
	}
	parts := []part{
		{"DaemonSetNameTaken", "image puller name held by another DaemonSet", s.nameTaken},
		{"MemberTypeUnsupported", "not covered by keepImagesPulled (metal and multiNode members run no Deployment)", s.unsupported},
		{"NoSchedulableNode", "no node to pull on", s.noNodes},
		{"MemberNotRendered", "no member Deployment to read the image from yet", s.notRendered},
		{"Pulling", "pulling", s.pulling},
	}
	reason := ""
	var msgs []string
	for _, p := range parts {
		if len(p.members) == 0 {
			continue
		}
		if reason == "" {
			reason = p.reason
		}
		names := append([]string(nil), p.members...)
		sort.Strings(names)
		msgs = append(msgs, fmt.Sprintf("%s: %v", p.label, names))
	}
	if reason == "" {
		return &metav1.Condition{
			Type:    inferencev1alpha1.ConditionModelPoolImagesPulled,
			Status:  metav1.ConditionTrue,
			Reason:  "Pulled",
			Message: "Every member image is pulled on every node its puller targets",
		}
	}
	return &metav1.Condition{
		Type:    inferencev1alpha1.ConditionModelPoolImagesPulled,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: strings.Join(msgs, "; "),
	}
}

// setImagesPulledCondition applies the condition reconcileImagePullers
// returned, removing it when keepImagesPulled is off.
func setImagesPulledCondition(pool *inferencev1alpha1.ModelPool, cond *metav1.Condition) {
	if cond == nil {
		apimeta.RemoveStatusCondition(&pool.Status.Conditions, inferencev1alpha1.ConditionModelPoolImagesPulled)
		return
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, *cond)
}

func (r *ModelPoolReconciler) imagePullerImage() string {
	if r.ImagePullerImage != "" {
		return r.ImagePullerImage
	}
	return DefaultImagePullerImage
}

// findModelPoolsForDeployment maps a member's Deployment to the pools that keep
// its image pulled. An operator upgrade that changes a runtime's default image
// rewrites the Deployment without changing the InferenceService, so without
// this watch the puller would keep the old image until something else
// reconciled the pool.
func (r *ModelPoolReconciler) findModelPoolsForDeployment(ctx context.Context, obj client.Object) []reconcile.Request {
	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.Kind != "InferenceService" ||
		!strings.HasPrefix(owner.APIVersion, inferencev1alpha1.GroupVersion.Group+"/") {
		return nil
	}
	pools := &inferencev1alpha1.ModelPoolList{}
	if err := r.List(ctx, pools, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range pools.Items {
		p := &pools.Items[i]
		if !p.Spec.KeepImagesPulled {
			continue
		}
		for _, m := range p.Spec.Members {
			if m.InferenceServiceRef.Name == owner.Name {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace},
				})
				break
			}
		}
	}
	return requests
}

// findModelPoolsKeepingImages maps a Node or ResourceSlice to every pool that
// keeps member images pulled: any of them may have a puller pinned to the
// nodes advertising a device resource or publishing a DRA device.
func (r *ModelPoolReconciler) findModelPoolsKeepingImages(ctx context.Context, _ client.Object) []reconcile.Request {
	pools := &inferencev1alpha1.ModelPoolList{}
	if err := r.List(ctx, pools); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range pools.Items {
		if pools.Items[i].Spec.KeepImagesPulled {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pools.Items[i])})
		}
	}
	return requests
}

// nodeAllocatableChanged passes a Node's create and delete, and an update only
// when its allocatable changed: the rest of a Node's status churns on every
// kubelet heartbeat, and only allocatable decides where a puller is pinned.
var nodeAllocatableChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldNode, okOld := e.ObjectOld.(*corev1.Node)
		newNode, okNew := e.ObjectNew.(*corev1.Node)
		if !okOld || !okNew {
			return true
		}
		return !apiequality.Semantic.DeepEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable)
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}
