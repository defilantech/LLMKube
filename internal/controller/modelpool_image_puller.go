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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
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

	// modelPoolImagePullerRetry is how soon a pass whose puller writes failed
	// tries again. The failure does not hold up the slot, so the retry rides a
	// requeue rather than a returned error.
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
	notRendered []string
	noNodes     []string
	pulling     []string
}

// reconcileImagePullers keeps one image-puller DaemonSet per member while
// spec.keepImagesPulled is set and deletes the pool's pullers otherwise (#2648).
// It returns the ImagesPulled condition to report, or nil to remove it. One
// member's failed write does not stop the others or the cleanup; the errors
// come back joined, and the caller reports them without returning early.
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
) (*metav1.Condition, error) {
	desired := map[string]bool{}
	var cond *metav1.Condition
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
			desired[dsName] = true
			if err := r.ensureImagePuller(ctx, pool, isvc, dsName, &state); err != nil {
				errs = append(errs, err)
			}
		}
		cond = state.condition()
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
	return cond, errors.Join(errs...)
}

// ensureImagePuller creates or updates one member's DaemonSet and records the
// member in state when its image is not yet pulled everywhere.
func (r *ModelPoolReconciler) ensureImagePuller(
	ctx context.Context,
	pool *inferencev1alpha1.ModelPool,
	isvc *inferencev1alpha1.InferenceService,
	dsName string,
	state *imagePullerState,
) error {
	deploy := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Namespace: isvc.Namespace, Name: isvc.Name}, deploy)
	switch {
	case apierrors.IsNotFound(err):
		state.notRendered = append(state.notRendered, isvc.Name)
		return nil
	case err != nil:
		return fmt.Errorf("get Deployment of pool member %q: %w", isvc.Name, err)
	}
	// Only a Deployment the member controls carries its runtime image: a
	// same-named object it refused to take over (DeploymentNameTaken) does not.
	if !metav1.IsControlledBy(deploy, isvc) {
		state.notRendered = append(state.notRendered, isvc.Name)
		return nil
	}
	want, ok := desiredImagePuller(pool, isvc, deploy, dsName, r.imagePullerImage())
	if !ok {
		state.notRendered = append(state.notRendered, isvc.Name)
		return nil
	}
	if err := controllerutil.SetControllerReference(pool, want, r.Scheme); err != nil {
		return fmt.Errorf("own image puller %q: %w", dsName, err)
	}

	existing := &appsv1.DaemonSet{}
	err = r.Get(ctx, client.ObjectKeyFromObject(want), existing)
	switch {
	case apierrors.IsNotFound(err):
		// AlreadyExists is a cache that has not seen this pass's own create
		// from an earlier pass yet; the create event reconciles again.
		if err := r.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create image puller %q: %w", dsName, err)
		}
		state.pulling = append(state.pulling, isvc.Name)
		return nil
	case err != nil:
		return fmt.Errorf("get image puller %q: %w", dsName, err)
	}
	// A same-named DaemonSet the pool does not control is someone else's:
	// never overwrite it.
	if !metav1.IsControlledBy(existing, pool) {
		state.nameTaken = append(state.nameTaken, isvc.Name)
		return nil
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
			return fmt.Errorf("update image puller %q: %w", dsName, err)
		}
		state.pulling = append(state.pulling, isvc.Name)
		return nil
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
	return nil
}

// desiredImagePuller renders a member's image-puller DaemonSet from its
// Deployment. It returns false when the Deployment has no container to read
// an image from.
func desiredImagePuller(
	pool *inferencev1alpha1.ModelPool,
	isvc *inferencev1alpha1.InferenceService,
	deploy *appsv1.Deployment,
	name, pullerImage string,
) (*appsv1.DaemonSet, bool) {
	tmpl := deploy.Spec.Template.Spec
	runtime, ok := runtimeContainer(isvc, tmpl.Containers)
	if !ok || runtime.Image == "" {
		return nil, false
	}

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
	return ds, true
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
			Message: "Every member image is pulled on every node its Pod can schedule to",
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
