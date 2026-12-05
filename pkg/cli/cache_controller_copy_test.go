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

package cli

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

const (
	copyOperatorNS = "llmkube-system"
	copyLocal      = "/models/local-src/a.gguf"
)

// copyDeployment is a Deployment in namespace whose pods mount an emptyDir
// and, when claim is set, that claim. podLabels are its pod template's.
func copyDeployment(namespace, name string, podLabels map[string]string, claim string) *appsv1.Deployment {
	spec := corev1.PodSpec{
		Containers: []corev1.Container{{Name: "manager", Image: "example.com/manager:1"}},
		Volumes: []corev1.Volume{
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
	if claim != "" {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: "model-cache", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}})
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32),
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels}, Spec: spec},
		},
	}
}

// copyController is the operator's Deployment as the chart renders it in the
// shared cache mode, scaled to zero: its copies are in use all the same.
func copyController(namespace, claim string) *appsv1.Deployment {
	return copyDeployment(namespace, "llmkube-controller-manager",
		map[string]string{controllerPodLabel: controllerPodLabelValue}, claim)
}

func copyCacheClaim(namespace string) *corev1.PersistentVolumeClaim {
	pvc := cacheClaim()
	pvc.Namespace = namespace
	return pvc
}

func copyModel(namespace, name, source string) *inferencev1alpha1.Model {
	return &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       inferencev1alpha1.ModelSpec{Source: source},
	}
}

// copyClient is a fake client that counts the lists of Models in every
// namespace, returns them last first, fails them with modelsDenied when it is
// set, and fails a list
// of Deployments with deploymentsDenied when that is set.
func copyClient(modelsDenied, deploymentsDenied error, clusterLists *int, objs ...client.Object) client.Client {
	scheme := newCLIScheme()
	_ = appsv1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				switch l := list.(type) {
				case *inferencev1alpha1.ModelList:
					lo := &client.ListOptions{}
					lo.ApplyOptions(opts)
					if lo.Namespace == "" {
						*clusterLists++
						if modelsDenied != nil {
							return modelsDenied
						}
						// In no order a caller may count on.
						err := c.List(ctx, list, opts...)
						slices.Reverse(l.Items)
						return err
					}
				case *appsv1.DeploymentList:
					if deploymentsDenied != nil {
						return deploymentsDenied
					}
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
}

// Where the operator mounts a cache claim, its copies of the local-source
// Models of every namespace are entries in use, not orphans (the bug: `cache
// clear --orphaned` in the operator's namespace removed them). That holds
// with no controller pod running.
func TestOrphanActiveKeysKeepsControllerCopies(t *testing.T) {
	inNamespace := copyModel(copyOperatorNS, "here", "hf://org/here")
	inNamespace.Spec.Files = []string{"a.gguf"}
	metal := copyModel("team-b", "metal", "/models/local-src/metal.gguf")
	metal.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: "metal"}
	lists := 0
	c := copyClient(nil, nil, &lists,
		copyCacheClaim(copyOperatorNS),
		copyController(copyOperatorNS, modelCachePVCName),
		inNamespace,
		copyModel("team-b", "local-too", copyLocal),
		copyModel("team-a", "local", copyLocal),
		copyModel("team-b", "remote", "https://example.com/a.gguf"),
		metal,
	)

	active, err := orphanActiveKeys(context.Background(), c, copyOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{cachekey.Compute("hf://org/here"): true, cachekey.Compute(copyLocal): true}
	if !reflect.DeepEqual(active, want) {
		t.Errorf("active = %v, want %v", active, want)
	}

	copies, err := controllerCopyEntries(context.Background(), c, copyOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	entry := copies[cachekey.Compute(copyLocal)]
	if len(copies) != 1 || entry == nil || entry.Status != statusActive || entry.Source != copyLocal ||
		!reflect.DeepEqual(entry.ModelNames, []string{"team-a/local", "team-b/local-too"}) {
		t.Errorf("copies = %+v, want one active entry naming both Models", entry)
	}
}

// A namespace where the operator mounts no cache claim holds none of its
// copies, and the Models of other namespaces are not read there: a
// namespace-scoped user keeps working.
func TestOrphanActiveKeysWithoutController(t *testing.T) {
	controller := map[string]string{controllerPodLabel: controllerPodLabelValue}
	for name, objs := range map[string][]client.Object{
		"no Deployment": {copyCacheClaim("team-a")},
		"a controller without a claim": {
			copyCacheClaim("team-a"), copyController("team-a", ""),
		},
		"a controller on a claim that is not a cache claim": {
			copyCacheClaim("team-a"), copyController("team-a", "its-own-claim"),
		},
		"a controller and no cache claim": {copyController("team-a", modelCachePVCName)},
		"another Deployment on the cache claim": {
			copyCacheClaim("team-a"),
			copyDeployment("team-a", "inference", map[string]string{"app": "inference"}, modelCachePVCName),
		},
		"a controller elsewhere": {
			copyCacheClaim("team-a"), copyCacheClaim(copyOperatorNS),
			copyDeployment(copyOperatorNS, "llmkube-controller-manager", controller, modelCachePVCName),
		},
	} {
		t.Run(name, func(t *testing.T) {
			lists := 0
			objs = append(objs, copyModel("team-b", "local", copyLocal))
			c := copyClient(errors.New("forbidden"), nil, &lists, objs...)
			active, err := orphanActiveKeys(context.Background(), c, "team-a")
			if err != nil || len(active) != 0 {
				t.Errorf("active = %v, err = %v; want none and no error", active, err)
			}
			if lists != 0 {
				t.Errorf("the Models of every namespace were listed %d times, want never", lists)
			}
		})
	}
}

// Where the controller's copies cannot be told from orphans, the keys to keep
// are not known, and the error says why.
func TestOrphanActiveKeysRefusesWhenItCannotTell(t *testing.T) {
	objs := []client.Object{copyCacheClaim(copyOperatorNS), copyController(copyOperatorNS, modelCachePVCName)}
	lists := 0

	c := copyClient(errors.New("models is forbidden"), nil, &lists, objs...)
	active, err := orphanActiveKeys(context.Background(), c, copyOperatorNS)
	if err == nil || active != nil {
		t.Fatalf("active = %v, err = %v; want a refusal", active, err)
	}
	for _, want := range []string{
		"refusing to clear orphaned entries", "llmkube-controller-manager", modelCachePVCName, "models is forbidden",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}

	c = copyClient(nil, errors.New("deployments.apps is forbidden"), &lists, objs...)
	active, err = orphanActiveKeys(context.Background(), c, copyOperatorNS)
	if err == nil || active != nil {
		t.Fatalf("active = %v, err = %v; want a refusal", active, err)
	}
	for _, want := range []string{
		"refusing to clear orphaned entries", "Deployments in namespace 'llmkube-system'", "deployments.apps is forbidden",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

// A namespace without a cache claim holds no copy of the controller's, so
// nothing is asked about its Deployments: a user who may not list them, as a
// tenant may not, is not refused there.
func TestOrphanActiveKeysAsksNothingWithoutACacheClaim(t *testing.T) {
	lists := 0
	own := copyModel("team-a", "own", "https://example.com/own.gguf")
	own.Status.CacheKey = cachekey.Compute(own.Spec.Source)
	c := copyClient(nil, errors.New("deployments.apps is forbidden"), &lists, own)
	active, err := orphanActiveKeys(context.Background(), c, "team-a")
	if err != nil {
		t.Fatalf("orphanActiveKeys: %v", err)
	}
	if want := own.Status.CacheKey; len(active) != 1 || !active[want] {
		t.Errorf("active = %v, want only %s", active, want)
	}
	if lists != 0 {
		t.Errorf("the Models of every namespace were listed %d times, want 0", lists)
	}
}

// In a listing the controller's copy shows as active with the Models it is
// for; an entry the namespace's own Models already account for is not
// replaced.
func TestAddControllerCopies(t *testing.T) {
	key, own := cachekey.Compute(copyLocal), cachekey.Compute("/models/local-src/own.gguf")
	entries := map[string]*CacheEntry{own: {CacheKey: own, ModelNames: []string{"own"}, Status: statusActive}}
	copies := map[string]*CacheEntry{
		key: {CacheKey: key, ModelNames: []string{"team-a/local"}, Status: statusActive},
		own: {CacheKey: own, ModelNames: []string{copyOperatorNS + "/own"}, Status: statusActive},
	}
	addControllerCopies(entries, copies)
	if len(entries) != 2 || entries[key] != copies[key] || !reflect.DeepEqual(entries[own].ModelNames, []string{"own"}) {
		t.Errorf("entries = %+v, want the copy added and the namespace's own entry kept", entries)
	}
}
