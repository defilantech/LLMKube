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
	"encoding/json"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// With the field unset the pod template must carry no key at all, so
// desiredTemplateHash stays where it was and no Pod rolls on an upgrade.
func TestTerminationGracePeriodUnsetTemplateUnchanged(t *testing.T) {
	tmpl := cacheBackedServingTemplate(cachePrepTripwireISvcReconciler(), cachePrepTripwireIsvc(), cachePrepTripwireModel())
	raw, err := json.Marshal(tmpl)
	if err != nil {
		t.Fatalf("marshal pod template: %v", err)
	}
	if strings.Contains(string(raw), `"terminationGracePeriodSeconds"`) {
		t.Fatalf("the unset field still renders terminationGracePeriodSeconds: %s", raw)
	}
}

// multiNode member Pods are built from the serving template: each must carry
// the field, and a change must recreate the group.
func TestTerminationGracePeriodOnMultiNodeMemberPods(t *testing.T) {
	isvc, model := multiNodeFixture()
	r := &InferenceServiceReconciler{ModelCachePath: "/models", ModelCacheMode: ModelCacheModePerService}
	cache := resolveEffectiveModelCache(isvc, model)

	_, unsetHash, err := r.memberPodsFor(isvc, model, cache, nil, "", "")
	if err != nil {
		t.Fatalf("build member pods: %v", err)
	}
	isvc.Spec.TerminationGracePeriodSeconds = ptr.To(int64(90))
	pods, setHash, err := r.memberPodsFor(isvc, model, cache, nil, "", "")
	if err != nil {
		t.Fatalf("build member pods: %v", err)
	}
	if len(pods) == 0 {
		t.Fatal("no member pods built")
	}
	for _, pod := range pods {
		if got := ptr.Deref(pod.Spec.TerminationGracePeriodSeconds, 0); got != 90 {
			t.Fatalf("member pod %s terminationGracePeriodSeconds = %d, want 90", pod.Name, got)
		}
	}
	if unsetHash == setHash {
		t.Fatalf("the group hash did not change when the field was set (%s); the group would not be recreated", setHash)
	}
}

func terminationGraceISvc(name, model string, seconds *int64) *inferencev1alpha1.InferenceService {
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:                      model,
			Runtime:                       "llamacpp",
			Image:                         schedulerNameFixtureImage,
			TerminationGracePeriodSeconds: seconds,
		},
	}
}

func TestTerminationGracePeriodAdmission(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()

	for _, tc := range []struct {
		name         string
		seconds      int64
		wantAdmitted bool
	}{
		{"minimum", 1, true},
		{"maximum", 3600, true},
		{"zero", 0, false},
		{"over-maximum", 3601, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isvc := terminationGraceISvc("grace-admission-"+tc.name, "grace-admission-model", ptr.To(tc.seconds))
			err := c.Create(ctx, isvc)
			if tc.wantAdmitted {
				if err != nil {
					t.Fatalf("%d should be admitted: %v", tc.seconds, err)
				}
				return
			}
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.terminationGracePeriodSeconds") {
				t.Fatalf("%d should be rejected as Invalid on spec.terminationGracePeriodSeconds, got: %v", tc.seconds, err)
			}
		})
	}
}

// Setting and clearing the field must each reach the live Deployment. Cleared,
// the API server fills in the Kubernetes default.
func TestTerminationGracePeriodFollowsSpecOnDeployment(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	schedulerNameModel(t, c, "grace-deploy-model")
	r := schedulerNameReconciler(c)

	isvc := terminationGraceISvc("grace-deploy", "grace-deploy-model", nil)
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create isvc: %v", err)
	}
	key := client.ObjectKeyFromObject(isvc)

	for _, step := range []struct {
		name string
		set  *int64
		want int64
	}{
		{"set", ptr.To(int64(90)), 90},
		{"cleared", nil, 30},
	} {
		if err := c.Get(ctx, key, isvc); err != nil {
			t.Fatalf("%s: get isvc: %v", step.name, err)
		}
		isvc.Spec.TerminationGracePeriodSeconds = step.set
		if err := c.Update(ctx, isvc); err != nil {
			t.Fatalf("%s: update isvc: %v", step.name, err)
		}
		reconcileSchedulerNameISvc(t, r, isvc.Name)

		var dep appsv1.Deployment
		if err := c.Get(ctx, key, &dep); err != nil {
			t.Fatalf("%s: get deployment: %v", step.name, err)
		}
		if got := ptr.Deref(dep.Spec.Template.Spec.TerminationGracePeriodSeconds, 0); got != step.want {
			t.Fatalf("%s: deployment terminationGracePeriodSeconds = %d, want %d", step.name, got, step.want)
		}
	}
}
