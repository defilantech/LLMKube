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
	"strings"
	"testing"

	prometheus "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
)

func phase2ISVCReconciler(c client.Client, cfg NetworkIsolationConfig) *InferenceServiceReconciler {
	return &InferenceServiceReconciler{
		Client:               c,
		Scheme:               c.Scheme(),
		Recorder:             events.NewFakeRecorder(50),
		ModelCachePath:       "/models",
		ModelCacheSize:       "10Gi",
		ModelCacheAccessMode: "ReadWriteOnce",
		ModelCacheMode:       ModelCacheModeShared,
		InitContainerImage:   "docker.io/curlimages/curl:8.18.0",
		DefaultFSGroup:       102,
		NetworkIsolation:     cfg,
	}
}

func phase2ModelReconciler(c client.Client) *ModelReconciler {
	return &ModelReconciler{
		Client:               c,
		Scheme:               c.Scheme(),
		Recorder:             events.NewFakeRecorder(50),
		InitContainerImage:   "docker.io/curlimages/curl:8.18.0",
		DefaultFSGroup:       102,
		ModelCacheSize:       "10Gi",
		ModelCacheAccessMode: "ReadWriteOnce",
		ModelCacheMode:       ModelCacheModeShared,
		ModelCachePath:       "/models",
	}
}

func networkIsolatedSeries(t *testing.T, name, ns, mode string) (float64, bool) {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	go func() {
		llmkubemetrics.InferenceServiceNetworkIsolated.Collect(ch)
		close(ch)
	}()
	var (
		value float64
		found bool
	)
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatalf("write network isolation metric: %v", err)
		}
		labels := map[string]string{}
		for _, l := range pb.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["inferenceservice"] == name && labels["namespace"] == ns && labels["mode"] == mode {
			value, found = pb.GetGauge().GetValue(), true
		}
	}
	return value, found
}

func createPhase2ReadyModel(t *testing.T, ctx context.Context, c client.Client, ns, name, source string, mutate func(*inferencev1alpha1.Model)) *inferencev1alpha1.Model {
	t.Helper()
	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       inferencev1alpha1.ModelSpec{Source: source, Format: "gguf"},
	}
	if mutate != nil {
		mutate(m)
	}
	if err := c.Create(ctx, m); err != nil {
		t.Fatalf("create Model %s: %v", name, err)
	}
	key := types.NamespacedName{Name: name, Namespace: ns}
	fresh := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, key, fresh); err != nil {
		t.Fatalf("get Model %s: %v", name, err)
	}
	fresh.Status.Phase = PhaseReady
	fresh.Status.CacheKey = "phase2-" + name
	fresh.Status.Path = "/models/phase2-" + name + "/model.gguf"
	if err := c.Status().Update(ctx, fresh); err != nil {
		t.Fatalf("update Model %s status: %v", name, err)
	}
	if err := c.Get(ctx, key, fresh); err != nil {
		t.Fatalf("re-get Model %s: %v", name, err)
	}
	return fresh
}

func phase2ReconcileISVC(t *testing.T, ctx context.Context, c client.Client, r *InferenceServiceReconciler, ns, name string) *inferencev1alpha1.InferenceService {
	t.Helper()
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}}); err != nil {
		t.Fatalf("reconcile InferenceService %s: %v", name, err)
	}
	got := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, got); err != nil {
		t.Fatalf("get InferenceService %s: %v", name, err)
	}
	return got
}

func phase2SetStrictService(t *testing.T, ctx context.Context, c client.Client, ns, name, modelName string) *inferencev1alpha1.InferenceService {
	t.Helper()
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:         modelName,
			Replicas:         ptr.To(int32(1)),
			NetworkIsolation: &inferencev1alpha1.NetworkIsolationSpec{Mode: inferencev1alpha1.NetworkIsolationStrict},
		},
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatalf("create InferenceService %s: %v", name, err)
	}
	return isvc
}

func TestStrictAutoPrefetchHoldsAndServesFromCache(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	model := createPhase2ReadyModel(t, ctx, c, ns, "strict-auto-model", "https://huggingface.co/example/repo/resolve/main/model.gguf", nil)
	isvc := phase2SetStrictService(t, ctx, c, ns, "strict-auto", model.Name)
	t.Cleanup(func() {
		cleanupPrefetchJobsForTest(t, ctx, c, ns)
		llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns)
	})

	ir := phase2ISVCReconciler(c, NetworkIsolationConfig{ControllerNamespace: "llmkube-system"})
	mr := phase2ModelReconciler(c)

	got := phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	assertHeldForStrictAutoPrefetch(t, ctx, c, got, ns, isvc.Name)

	// The Model controller stages the claim the Strict service mounts.
	runStrictPrefetchJobToSuccess(t, ctx, c, mr, ns, model.Name)

	got = phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	assertPrefetchedServingDeployment(t, ctx, c, ns, isvc.Name, got)
}

func assertHeldForStrictAutoPrefetch(t *testing.T, ctx context.Context, c client.Client, got *inferencev1alpha1.InferenceService, ns, name string) {
	t.Helper()
	if cond := meta.FindStatusCondition(got.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated); cond != nil && cond.Reason == inferencev1alpha1.ReasonNetworkIsolationPrefetchRequired {
		t.Fatalf("Strict remote service was refused with PrefetchRequired instead of auto-prefetching: %+v", cond)
	}
	if got.Status.Phase == PhaseFailed {
		t.Fatalf("Strict remote service failed instead of holding for auto-prefetch: phase=%s scheduling=%s message=%s",
			got.Status.Phase, got.Status.SchedulingStatus, got.Status.SchedulingMessage)
	}
	if got.Status.SchedulingStatus != ReasonWaitingForPrefetch {
		t.Errorf("SchedulingStatus = %q, want %q", got.Status.SchedulingStatus, ReasonWaitingForPrefetch)
	}
	prefetchCond := meta.FindStatusCondition(got.Status.Conditions, ConditionModelPrefetched)
	if prefetchCond == nil || prefetchCond.Status != metav1.ConditionFalse || prefetchCond.Reason != ReasonWaitingForPrefetch {
		t.Errorf("ModelPrefetched condition = %+v, want False/%s while held", prefetchCond, ReasonWaitingForPrefetch)
	}
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, dep); !apierrors.IsNotFound(err) {
		t.Fatalf("Deployment exists before auto-prefetch completed: err=%v", err)
	}
	// The held service still reports its isolation policy and condition.
	if cond := meta.FindStatusCondition(got.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated); cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationEnforced {
		t.Errorf("NetworkIsolated condition while held = %+v, want True/%s", cond, inferencev1alpha1.ReasonNetworkIsolationEnforced)
	}
	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: networkIsolationPolicyName(name), Namespace: ns}, np); err != nil {
		t.Errorf("NetworkPolicy not reconciled while service is held for prefetch: %v", err)
	}
}

func runStrictPrefetchJobToSuccess(t *testing.T, ctx context.Context, c client.Client, mr *ModelReconciler, ns, modelName string) {
	t.Helper()
	modelGot := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: modelName, Namespace: ns}, modelGot); err != nil {
		t.Fatalf("get Model: %v", err)
	}
	if _, _, err := mr.reconcilePrefetch(ctx, modelGot); err != nil {
		t.Fatalf("Model reconcilePrefetch: %v", err)
	}
	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(ns), client.MatchingLabels{"inference.llmkube.dev/model": modelName}); err != nil {
		t.Fatalf("list prefetch jobs: %v", err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("prefetch Jobs for Strict auto-prefetch = %d, want 1", len(jobs.Items))
	}
	markPrefetchJobCompleteForTest(t, ctx, c, types.NamespacedName{Name: jobs.Items[0].Name, Namespace: ns})

	modelGot = &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: modelName, Namespace: ns}, modelGot); err != nil {
		t.Fatalf("get Model after Job: %v", err)
	}
	if _, _, err := mr.reconcilePrefetch(ctx, modelGot); err != nil {
		t.Fatalf("Model reconcilePrefetch after Job: %v", err)
	}
	modelGot = &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: modelName, Namespace: ns}, modelGot); err != nil {
		t.Fatalf("get Model after completion: %v", err)
	}
	entry := findPrefetchStatus(modelGot, ModelCachePVCName)
	if entry == nil || entry.Phase != inferencev1alpha1.PrefetchPhaseSucceeded {
		t.Fatalf("Model prefetch entry = %+v, want Succeeded for %q", entry, ModelCachePVCName)
	}
}

func assertPrefetchedServingDeployment(t *testing.T, ctx context.Context, c client.Client, ns, name string, got *inferencev1alpha1.InferenceService) {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, dep); err != nil {
		t.Fatalf("Deployment not created after prefetch succeeded: %v", err)
	}
	names := initContainerNames(&dep.Spec.Template.Spec)
	hasVerify, hasDownloader := false, false
	for _, n := range names {
		if n == "model-verify" {
			hasVerify = true
		}
		if n == "model-downloader" {
			hasDownloader = true
		}
	}
	if !hasVerify || hasDownloader {
		t.Fatalf("prefetched Deployment init containers = %v, want model-verify and no model-downloader", names)
	}
	foundReadOnlyModels := false
	for _, ctr := range dep.Spec.Template.Spec.Containers {
		for _, vm := range ctr.VolumeMounts {
			if vm.MountPath == "/models" && vm.ReadOnly {
				foundReadOnlyModels = true
			}
		}
	}
	if !foundReadOnlyModels {
		t.Errorf("serving container does not mount /models read-only")
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated); cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationEnforced {
		t.Errorf("NetworkIsolated condition = %+v, want True/%s", cond, inferencev1alpha1.ReasonNetworkIsolationEnforced)
	}
}

func TestStrictAutoPrefetchReconcilesIsolationWhileHeld(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	model := createPhase2ReadyModel(t, ctx, c, ns, "strict-held-model", "https://huggingface.co/example/repo/resolve/main/model.gguf", nil)
	isvc := phase2SetStrictService(t, ctx, c, ns, "strict-held", model.Name)
	t.Cleanup(func() {
		cleanupPrefetchJobsForTest(t, ctx, c, ns)
		llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns)
	})

	ir := phase2ISVCReconciler(c, NetworkIsolationConfig{ControllerNamespace: "llmkube-system"})
	got := phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	if got.Status.Phase == PhaseFailed {
		t.Fatalf("service failed instead of holding: %s", got.Status.SchedulingMessage)
	}
	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: networkIsolationPolicyName(isvc.Name), Namespace: ns}, np); err != nil {
		t.Fatalf("NetworkPolicy not reconciled while service is held for prefetch: %v", err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("NetworkIsolated condition while held = %+v, want True", cond)
	}
}

func TestStrictPrefetchRequiredReportsIncompatibleSpec(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	cases := []struct {
		name         string
		source       string
		modelMut     func(*inferencev1alpha1.Model)
		isvcMut      func(*inferencev1alpha1.InferenceService)
		disableCache bool
		wantText     string
	}{
		{name: "ephemeral", source: "https://huggingface.co/example/repo/resolve/main/model.gguf", isvcMut: func(s *inferencev1alpha1.InferenceService) {
			s.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{Persistence: inferencev1alpha1.ModelCachePersistenceEphemeral}
		}, wantText: "Ephemeral"},
		{name: "bare-hf-repo", source: "Qwen/Qwen2.5-0.5B-Instruct", modelMut: func(m *inferencev1alpha1.Model) {
			m.Spec.Format = "safetensors"
		}, wantText: "spec.files"},
		{name: "cache-disabled", source: "https://huggingface.co/example/repo/resolve/main/model.gguf", disableCache: true, wantText: "--model-cache-path"},
		{name: "runtime-not-staged", source: "https://huggingface.co/example/repo/resolve/main/model.gguf", isvcMut: func(s *inferencev1alpha1.InferenceService) {
			s.Spec.Runtime = "tgi"
		}, wantText: "tgi"},
		{name: "skip-model-init", source: "https://huggingface.co/example/repo/resolve/main/model.gguf", isvcMut: func(s *inferencev1alpha1.InferenceService) {
			s.Spec.Runtime = RuntimeVLLM
			s.Spec.SkipModelInit = ptr.To(true)
		}, wantText: "skipModelInit"},
		{name: "draft-model", source: "https://huggingface.co/example/repo/resolve/main/model.gguf", isvcMut: func(s *inferencev1alpha1.InferenceService) {
			s.Spec.SpeculativeDecoding = &inferencev1alpha1.SpeculativeDecodingSpec{Type: "draft-simple", DraftModelRef: "strict-incompatible-draft-weights"}
		}, wantText: "strict-incompatible-draft-weights"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modelName := "strict-incompatible-" + strings.ReplaceAll(tc.name, "_", "-")
			if tc.name == "draft-model" {
				createPhase2ReadyModel(t, ctx, c, ns, "strict-incompatible-draft-weights", "https://huggingface.co/example/draft/resolve/main/draft.gguf", nil)
			}
			model := createPhase2ReadyModel(t, ctx, c, ns, modelName, tc.source, tc.modelMut)
			isvc := phase2SetStrictService(t, ctx, c, ns, modelName+"-svc", model.Name)
			t.Cleanup(func() {
				cleanupPrefetchJobsForTest(t, ctx, c, ns)
				llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns)
			})
			if tc.isvcMut != nil {
				tc.isvcMut(isvc)
				if err := c.Update(ctx, isvc); err != nil {
					t.Fatalf("update InferenceService: %v", err)
				}
			}
			cfg := NetworkIsolationConfig{ControllerNamespace: "llmkube-system"}
			rec := events.NewFakeRecorder(32)
			ir := phase2ISVCReconciler(c, cfg)
			ir.Recorder = rec
			if tc.disableCache {
				ir.ModelCachePath = ""
			}
			if serviceRequestsPrefetch(isvc, model, resolveEffectiveModelCache(isvc, model), cfg, ir.ModelCachePath) {
				t.Errorf("serviceRequestsPrefetch reported true for incompatible Strict spec %q", tc.name)
			}
			got := phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
			if got.Status.Phase != PhaseFailed {
				t.Errorf("Phase = %q, want %q", got.Status.Phase, PhaseFailed)
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationPrefetchRequired {
				t.Fatalf("NetworkIsolated condition = %+v, want False/%s", cond, inferencev1alpha1.ReasonNetworkIsolationPrefetchRequired)
			}
			if !strings.Contains(cond.Message, tc.wantText) {
				t.Errorf("PrefetchRequired message %q does not name %q", cond.Message, tc.wantText)
			}
			if v, ok := networkIsolatedSeries(t, isvc.Name, ns, metricModePrefetchRequired); !ok || v != 0 {
				t.Errorf("prefetch_required metric = %v (present=%v), want present at 0", v, ok)
			}
			if _, ok := networkIsolatedSeries(t, isvc.Name, ns, metricModeStrict); ok {
				t.Errorf("strict metric series exists for a refused service")
			}
			eventFound := false
			for _, ev := range drainEvents(rec) {
				if strings.Contains(ev, EventNetworkIsolationPrefetchRequired) {
					eventFound = true
					if !strings.Contains(ev, tc.wantText) {
						t.Errorf("warning event %q does not name %q", ev, tc.wantText)
					}
				}
			}
			if !eventFound {
				t.Errorf("no %s warning event recorded", EventNetworkIsolationPrefetchRequired)
			}
			dep := &appsv1.Deployment{}
			if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: ns}, dep); !apierrors.IsNotFound(err) {
				t.Errorf("Deployment created for incompatible Strict service: err=%v", err)
			}

			mr := phase2ModelReconciler(c)
			if tc.disableCache {
				mr.ModelCachePath = ""
			}
			freshModel := &inferencev1alpha1.Model{}
			if err := c.Get(ctx, types.NamespacedName{Name: model.Name, Namespace: ns}, freshModel); err != nil {
				t.Fatalf("get Model before prefetch reconcile: %v", err)
			}
			if _, _, err := mr.reconcilePrefetch(ctx, freshModel); err != nil {
				t.Fatalf("Model reconcilePrefetch: %v", err)
			}
			gotModel := &inferencev1alpha1.Model{}
			if err := c.Get(ctx, types.NamespacedName{Name: model.Name, Namespace: ns}, gotModel); err != nil {
				t.Fatalf("get Model after prefetch reconcile: %v", err)
			}
			if len(gotModel.Status.Prefetch) != 0 {
				t.Errorf("Model status.prefetch = %+v, want empty for incompatible Strict service", gotModel.Status.Prefetch)
			}
			jobs := &batchv1.JobList{}
			if err := c.List(ctx, jobs, client.InNamespace(ns), client.MatchingLabels{"inference.llmkube.dev/model": model.Name}); err != nil {
				t.Fatalf("list prefetch jobs: %v", err)
			}
			if len(jobs.Items) != 0 {
				t.Errorf("prefetch Jobs created for incompatible Strict service: %d", len(jobs.Items))
			}
		})
	}
}

func TestStrictPrefetchRequiredClearsStalePrefetchStatus(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	model := createPhase2ReadyModel(t, ctx, c, ns, "strict-stale-model", "https://huggingface.co/example/repo/resolve/main/model.gguf", nil)
	isvc := phase2SetStrictService(t, ctx, c, ns, "strict-stale", model.Name)
	t.Cleanup(func() {
		cleanupPrefetchJobsForTest(t, ctx, c, ns)
		llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns)
	})

	ir := phase2ISVCReconciler(c, NetworkIsolationConfig{ControllerNamespace: "llmkube-system"})
	got := phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	assertHeldForStrictAutoPrefetch(t, ctx, c, got, ns, isvc.Name)

	fresh := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: ns}, fresh); err != nil {
		t.Fatalf("get InferenceService before incompatible edit: %v", err)
	}
	fresh.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{Persistence: inferencev1alpha1.ModelCachePersistenceEphemeral}
	if err := c.Update(ctx, fresh); err != nil {
		t.Fatalf("update InferenceService to Ephemeral: %v", err)
	}

	got = phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	if got.Status.Phase != PhaseFailed {
		t.Errorf("Phase = %q, want %q", got.Status.Phase, PhaseFailed)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, inferencev1alpha1.ConditionNetworkIsolated)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != inferencev1alpha1.ReasonNetworkIsolationPrefetchRequired {
		t.Fatalf("NetworkIsolated condition = %+v, want False/%s", cond, inferencev1alpha1.ReasonNetworkIsolationPrefetchRequired)
	}
	if got.Status.SchedulingStatus != "" || got.Status.SchedulingMessage != "" || got.Status.WaitingFor != "" {
		t.Errorf("stale scheduling status after PrefetchRequired: status=%q message=%q waitingFor=%q",
			got.Status.SchedulingStatus, got.Status.SchedulingMessage, got.Status.WaitingFor)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, ConditionModelPrefetched); cond != nil {
		t.Errorf("stale ModelPrefetched condition after PrefetchRequired: %+v", cond)
	}
	if _, ok := networkIsolatedSeries(t, isvc.Name, ns, metricModeStrict); ok {
		t.Errorf("stale strict metric series after PrefetchRequired refusal")
	}
}

func TestStrictAutoPrefetchS3ModelHoldsAndServesFromCache(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	model := createPhase2ReadyModel(t, ctx, c, ns, "strict-auto-s3-model", "s3://bucket/models/llama.gguf", nil)
	isvc := phase2SetStrictService(t, ctx, c, ns, "strict-auto-s3", model.Name)
	t.Cleanup(func() {
		cleanupPrefetchJobsForTest(t, ctx, c, ns)
		llmkubemetrics.DeleteInferenceServiceSeries(isvc.Name, ns)
	})

	ir := phase2ISVCReconciler(c, NetworkIsolationConfig{ControllerNamespace: "llmkube-system"})
	mr := phase2ModelReconciler(c)
	got := phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	assertHeldForStrictAutoPrefetch(t, ctx, c, got, ns, isvc.Name)

	runStrictPrefetchJobToSuccess(t, ctx, c, mr, ns, model.Name)

	got = phase2ReconcileISVC(t, ctx, c, ir, ns, isvc.Name)
	assertPrefetchedServingDeployment(t, ctx, c, ns, isvc.Name, got)
}
