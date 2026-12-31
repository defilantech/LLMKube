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
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// Per-member cache claims (#1752). In perService mode the service's one
// ReadWriteOnce claim cannot serve a group that spans nodes, so every member
// that names no claim of its own gets one from the operator, with the size and
// class the service claim would have had.
//
// Member pods set spec.nodeName, which bypasses the scheduler, and it is the
// scheduler that binds a WaitForFirstConsumer claim. A member pod alone would
// therefore wait forever on its claim. Something scheduled has to consume each
// claim first, on the member's node: the prefetch Job when the service asks for
// a prefetch, else a binder pod that exists only until the claim is bound.

const (
	// annotationMemberClaimNode records the node a member claim was created
	// for. A bound claim cannot follow its rank to another node.
	annotationMemberClaimNode = "inference.llmkube.dev/multinode-node"
	// labelMemberClaimBinder marks a binder pod with its InferenceService. It
	// is not LabelMultiNodeGroup: a binder is not a member.
	labelMemberClaimBinder = "inference.llmkube.dev/multinode-claim-binder"

	// multiNodeReasonBindingClaims is the group condition while member claims
	// wait to be bound to their nodes.
	multiNodeReasonBindingClaims = "BindingClaims"
)

// memberCacheClaimName is <isvc>-mn-<rank>-model-cache.
func memberCacheClaimName(isvcName string, rank int) string {
	return fmt.Sprintf("%s-mn-%d-model-cache", isvcName, rank)
}

// managesMemberClaims reports whether the operator provides the cache claims of
// a group's members. A service-level claimName, or the shared cache, is one
// claim the user or the platform chose for every member, and stays so.
func managesMemberClaims(isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, mode string) bool {
	return isvc != nil && isvc.Spec.MultiNode != nil &&
		cache.claimName() == "" && !cache.isEphemeral() &&
		resolveCacheMode(mode) == ModelCacheModePerService
}

// cacheMount is one operator-resolved cache claim a service's pods mount, and
// the node its weights must land on ("" when any node will do).
type cacheMount struct {
	claim string
	node  string
}

// serviceCacheMounts lists the cache claims a service's pods mount: the
// operator's claim of each member for a group that has them, else the one
// service-level claim. A member's own claimName is not listed; no prefetch
// stages it (classifyPrefetchRequest).
func serviceCacheMounts(isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, mode string) []cacheMount {
	if !managesMemberClaims(isvc, cache, mode) {
		return []cacheMount{{claim: cache.pvcName(mode)}}
	}
	var mounts []cacheMount
	for rank, m := range isvc.Spec.MultiNode.Members {
		if memberClaimOverride(m) == "" {
			mounts = append(mounts, cacheMount{claim: memberCacheClaimName(isvc.Name, rank), node: m.Node})
		}
	}
	return mounts
}

// memberClaimOverride returns members[i].modelCache.claimName, or "".
func memberClaimOverride(m inferencev1alpha1.MultiNodeMember) string {
	if m.ModelCache == nil {
		return ""
	}
	return m.ModelCache.ClaimName
}

// mountMemberClaim points a member pod at its own cache claim. An explicit
// claimName replaces every claim in the pod, a pvc:// source included, which is
// how pre-staged groups name one volume per node. The operator's claim replaces
// only the service cache claim it stands in for.
func mountMemberClaim(spec *corev1.PodSpec, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache, mode string, rank int) {
	override := memberClaimOverride(isvc.Spec.MultiNode.Members[rank])
	managed := managesMemberClaims(isvc, cache, mode)
	for i := range spec.Volumes {
		pvc := spec.Volumes[i].PersistentVolumeClaim
		switch {
		case pvc == nil:
		case override != "":
			pvc.ClaimName = override
		case managed && pvc.ClaimName == cache.pvcName(mode):
			pvc.ClaimName = memberCacheClaimName(isvc.Name, rank)
		}
	}
}

// ensureMemberCachePVCs creates the operator's cache claim of every member that
// names none. It refuses a claim another object controls, and one created for
// another node: the volume holds weights the operator must not delete, so
// moving a rank is the user's to confirm. A service scaled to zero is not held
// to the node, since suspending it is how the old claim is released.
func (r *InferenceServiceReconciler) ensureMemberCachePVCs(ctx context.Context, isvc *inferencev1alpha1.InferenceService, cache effectiveModelCache) error {
	scaledToZero := isvc.Spec.Suspend || (isvc.Spec.Replicas != nil && *isvc.Spec.Replicas == 0)
	for _, m := range serviceCacheMounts(isvc, cache, r.ModelCacheMode) {
		var pvc corev1.PersistentVolumeClaim
		err := r.Get(ctx, types.NamespacedName{Name: m.claim, Namespace: isvc.Namespace}, &pvc)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to check member cache PVC %q: %w", m.claim, err)
		}
		if err == nil {
			owner := metav1.GetControllerOf(&pvc)
			foreign := owner != nil && owner.UID != isvc.UID
			if foreign && pvc.DeletionTimestamp != nil {
				// Typically this service's own claim from before it was
				// deleted and created again.
				return fmt.Errorf("member cache PVC %q of an earlier service is still being deleted; a new one is created once it is gone", m.claim)
			}
			if foreign {
				return fmt.Errorf("member cache PVC %q belongs to %s %q: rename one of the two services, or set members[].modelCache.claimName", m.claim, owner.Kind, owner.Name)
			}
			if node := pvc.Annotations[annotationMemberClaimNode]; node != "" && node != m.node && !scaledToZero {
				return fmt.Errorf("member cache PVC %q was created for node %q, but its rank is now on node %q: "+
					"set spec.suspend to true, delete the PVC, and resume to stage the weights on the new node", m.claim, node, m.node)
			}
		}
		if err := r.ensureOperatorCachePVC(ctx, isvc, cache, m.claim, map[string]string{annotationMemberClaimNode: m.node}); err != nil {
			return err
		}
	}
	return nil
}

// bindMemberClaims holds member creation until every operator-provided claim
// the desired members mount is bound, starting a binder pod on the node of each
// one that is not. Once all are bound the binders are deleted and held is
// false.
func (r *InferenceServiceReconciler) bindMemberClaims(
	ctx context.Context,
	isvc *inferencev1alpha1.InferenceService,
	cache effectiveModelCache,
	desired []*corev1.Pod,
	existing []corev1.Pod,
	modelReady bool,
	desiredReplicas int32,
) (held bool, result *ctrl.Result, err error) {
	if !managesMemberClaims(isvc, cache, r.ModelCacheMode) {
		return false, nil, r.deleteClaimBinders(ctx, isvc)
	}
	var waiting []string
	for rank, pod := range desired {
		claim := memberCacheClaimName(isvc.Name, rank)
		if !podMountsClaim(&pod.Spec, claim) {
			continue
		}
		var pvc corev1.PersistentVolumeClaim
		if err := r.Get(ctx, types.NamespacedName{Name: claim, Namespace: isvc.Namespace}, &pvc); err != nil {
			if !apierrors.IsNotFound(err) {
				return true, nil, fmt.Errorf("multiNode: read member cache PVC %q: %w", claim, err)
			}
			waiting = append(waiting, fmt.Sprintf("claim %q of rank %d does not exist yet", claim, rank))
			continue
		}
		// A claim being deleted still reads Bound. A member created on it could
		// not mount it, and would keep it from ever finishing deletion.
		if pvc.DeletionTimestamp != nil {
			waiting = append(waiting, fmt.Sprintf("claim %q of rank %d is being deleted; a new one is created once it is gone", claim, rank))
			continue
		}
		if pvc.Status.Phase == corev1.ClaimBound {
			continue
		}
		why, err := r.ensureClaimBinder(ctx, isvc, rank, claim, pod.Spec.NodeName)
		if err != nil {
			return true, nil, err
		}
		waiting = append(waiting, fmt.Sprintf("claim %q of rank %d is not bound on node %q%s", claim, rank, pod.Spec.NodeName, why))
	}
	if len(waiting) == 0 {
		return false, nil, r.deleteClaimBinders(ctx, isvc)
	}
	setMultiNodeStatus(isvc, desired, existing, metav1.ConditionFalse, multiNodeReasonBindingClaims, strings.Join(waiting, "; "))
	res, err := r.updateStatusWithSchedulingInfo(ctx, isvc, PhaseCreating, modelReady, 0, 0, desiredReplicas, "", "", nil)
	// Claims are not watched, so a binding is noticed on this timer.
	res.RequeueAfter = earliestPositive(res.RequeueAfter, multiNodeRecreateRequeue)
	return true, &res, err
}

// podMountsClaim reports whether the pod has a volume on claim.
func podMountsClaim(spec *corev1.PodSpec, claim string) bool {
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim {
			return true
		}
	}
	return false
}

// ensureClaimBinder makes sure the binder pod of one member claim exists, and
// returns the scheduler's reason, as a message suffix, when it cannot be
// placed.
func (r *InferenceServiceReconciler) ensureClaimBinder(ctx context.Context, isvc *inferencev1alpha1.InferenceService, rank int, claim, node string) (string, error) {
	want := r.claimBinderPod(isvc, rank, claim, node)
	var pod corev1.Pod
	err := r.Get(ctx, client.ObjectKeyFromObject(want), &pod)
	if apierrors.IsNotFound(err) {
		if err := setControllerReferenceUnblocked(isvc, want, r.Scheme); err != nil {
			return "", err
		}
		if err := r.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("multiNode: create claim binder %s: %w", want.Name, err)
		}
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("multiNode: read claim binder %s: %w", want.Name, err)
	}
	// A binder that finished without binding its claim, or that was made for
	// the rank's previous node, is replaced on the next pass.
	finished := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	if metav1.IsControlledBy(&pod, isvc) && (finished || pod.Annotations[annotationMemberClaimNode] != node) {
		if err := r.Delete(ctx, &pod); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("multiNode: replace claim binder %s: %w", pod.Name, err)
		}
		return "", nil
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			return ": " + c.Message, nil
		}
	}
	return "", nil
}

// claimBinderPod is the scheduled pod that makes the scheduler bind claim on
// node. It only has to be scheduled, so what it runs does not matter; it
// carries the Pod Security restricted context.
func (r *InferenceServiceReconciler) claimBinderPod(isvc *inferencev1alpha1.InferenceService, rank int, claim, node string) *corev1.Pod {
	image := r.InitContainerImage
	if image == "" {
		image = defaultPrefetchImage
	}
	security := restrictedPrefetchSecurityContext(resolveInitContainerUser(r.InitContainerUser))
	security.ReadOnlyRootFilesystem = boolPtr(true)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        memberPodName(isvc, rank) + "-bind",
			Namespace:   isvc.Namespace,
			Labels:      map[string]string{labelMemberClaimBinder: isvc.Name},
			Annotations: map[string]string{annotationMemberClaimNode: node},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: boolPtr(false),
			SecurityContext: &corev1.PodSecurityContext{
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Affinity:    nodeNameAffinity(node),
			Tolerations: memberNodeTolerations(),
			Containers: []corev1.Container{{
				Name:            "bind",
				Image:           image,
				Command:         []string{"sh", "-c", "true"},
				SecurityContext: security,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("16Mi"),
					},
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "claim", MountPath: DefaultModelCachePath}},
			}},
			Volumes: []corev1.Volume{{
				Name: "claim",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
				},
			}},
		},
	}
}

// deleteClaimBinders removes the service's binder pods.
func (r *InferenceServiceReconciler) deleteClaimBinders(ctx context.Context, isvc *inferencev1alpha1.InferenceService) error {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(isvc.Namespace), client.MatchingLabels{labelMemberClaimBinder: isvc.Name}); err != nil {
		return fmt.Errorf("multiNode: list claim binders: %w", err)
	}
	for i := range pods.Items {
		if !metav1.IsControlledBy(&pods.Items[i], isvc) {
			continue
		}
		if err := r.Delete(ctx, &pods.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("multiNode: delete claim binder %s: %w", pods.Items[i].Name, err)
		}
	}
	return nil
}

// nodeNameAffinity requires one node by name. It matches the object's name
// rather than the kubernetes.io/hostname label, which can differ from it.
func nodeNameAffinity(node string) *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node},
				}},
			}},
		},
	}}
}

// memberNodeTolerations tolerates every taint. The member pod the staging is
// for sets spec.nodeName and so runs on the node whatever its NoSchedule
// taints; a staging pod that the taint kept off would strand the group.
func memberNodeTolerations() []corev1.Toleration {
	return []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
}
