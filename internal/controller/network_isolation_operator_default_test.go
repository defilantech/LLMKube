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
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
)

func TestStrictAutoPrefetchOperatorDefaultMode(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	model := createPhase2ReadyModel(t, ctx, c, ns, "strict-config-model", "https://huggingface.co/example/repo/resolve/main/model.gguf", nil)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "strict-config-svc", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: model.Name,
			Replicas: ptr.To(int32(1)),
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create InferenceService: %v", err)
	}
	t.Cleanup(func() {
		cleanupPrefetchJobsForTest(t, ctx, c, ns)
		llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns)
	})

	cfg := NetworkIsolationConfig{
		DefaultMode:         inferencev1alpha1.NetworkIsolationStrict,
		ControllerNamespace: "llmkube-system",
	}
	ir := phase2ISVCReconciler(c, cfg)
	mr := &ModelReconciler{
		Client:               c,
		Scheme:               c.Scheme(),
		Recorder:             events.NewFakeRecorder(50),
		InitContainerImage:   "docker.io/curlimages/curl:8.18.0",
		DefaultFSGroup:       102,
		ModelCacheSize:       "10Gi",
		ModelCacheAccessMode: "ReadWriteOnce",
		ModelCacheMode:       ModelCacheModeShared,
		ModelCachePath:       "/models",
		NetworkIsolation:     cfg,
	}

	got := phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	assertHeldForStrictAutoPrefetch(t, ctx, c, got, ns, isvc.Name)
	modelGot := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: model.Name, Namespace: ns}, modelGot); err != nil {
		t.Fatalf("get Model: %v", err)
	}
	if _, _, err := mr.reconcilePrefetch(ctx, modelGot); err != nil {
		t.Fatalf("Model reconcilePrefetch: %v", err)
	}
	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(ns), client.MatchingLabels{"inference.llmkube.dev/model": model.Name}); err != nil {
		t.Fatalf("list prefetch jobs: %v", err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("prefetch Jobs under operator defaultMode Strict = %d, want 1", len(jobs.Items))
	}
}
