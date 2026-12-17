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

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func s3PrefetchModelReconciler(c client.Client) *ModelReconciler {
	return &ModelReconciler{
		Client:               c,
		Scheme:               c.Scheme(),
		InitContainerImage:   "docker.io/curlimages/curl:8.18.0",
		DefaultFSGroup:       102,
		ModelCacheSize:       "10Gi",
		ModelCacheAccessMode: "ReadWriteOnce",
		ModelCacheMode:       ModelCacheModeShared,
		ModelCachePath:       "/models",
	}
}

func cleanupPrefetchJobsForTest(t *testing.T, ctx context.Context, c client.Client, ns string) {
	t.Helper()
	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(ns), client.MatchingLabels{"app.kubernetes.io/component": "model-prefetch"}); err != nil {
		return
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if len(job.Finalizers) > 0 {
			job.Finalizers = nil
			_ = c.Update(ctx, job)
		}
		_ = c.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))
	}
}

func markPrefetchJobCompleteForTest(t *testing.T, ctx context.Context, c client.Client, name types.NamespacedName) {
	t.Helper()
	job := &batchv1.Job{}
	if err := c.Get(ctx, name, job); err != nil {
		t.Fatalf("get prefetch job %s: %v", name, err)
	}
	now := metav1.Now()
	job.Status.StartTime = &now
	job.Status.CompletionTime = &now
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
	}
	job.Status.Succeeded = 1
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatalf("mark prefetch job %s complete: %v", name, err)
	}
}

func envVar(c corev1.Container, name string) (string, bool) {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

func downloaderContainer(t *testing.T, spec *corev1.PodSpec) *corev1.Container {
	t.Helper()
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == "model-downloader" {
			return &spec.InitContainers[i]
		}
	}
	t.Fatalf("no model-downloader init container; init containers: %v", spec.InitContainers)
	return nil
}

func createS3CredsSecret(t *testing.T, ctx context.Context, c client.Client, ns, name string) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		StringData: map[string]string{
			"AWS_ENDPOINT_URL":      "http://minio.example:9000",
			"AWS_REGION":            "us-east-1",
			"AWS_ACCESS_KEY_ID":     "test-key",
			"AWS_SECRET_ACCESS_KEY": "test-secret",
		},
	}
	if err := c.Create(ctx, secret); err != nil {
		t.Fatalf("create S3 source secret: %v", err)
	}
}

func prefetchJobForModel(t *testing.T, ctx context.Context, c client.Client, ns, modelName string) *batchv1.Job {
	t.Helper()
	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(ns), client.MatchingLabels{"inference.llmkube.dev/model": modelName}); err != nil {
		t.Fatalf("list prefetch jobs: %v", err)
	}
	if len(jobs.Items) == 0 {
		t.Fatalf("no prefetch job created for Model %s", modelName)
	}
	return &jobs.Items[0]
}

func TestS3PrefetchStagesIntoCache(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	createS3CredsSecret(t, ctx, c, ns, "s3-creds")

	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-single-prefetch", Namespace: ns},
		Spec: inferencev1alpha1.ModelSpec{
			Source:          "s3://bucket/models/llama.gguf",
			Format:          "gguf",
			Prefetch:        true,
			SourceSecretRef: &corev1.LocalObjectReference{Name: "s3-creds"},
		},
	}
	if err := c.Create(ctx, m); err != nil {
		t.Fatalf("create S3 Model: %v", err)
	}
	t.Cleanup(func() { cleanupPrefetchJobsForTest(t, ctx, c, ns) })

	fresh := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: m.Name, Namespace: ns}, fresh); err != nil {
		t.Fatalf("get S3 Model: %v", err)
	}
	if _, _, err := s3PrefetchModelReconciler(c).reconcilePrefetch(ctx, fresh); err != nil {
		t.Fatalf("reconcilePrefetch on S3 Model: %v", err)
	}

	got := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: m.Name, Namespace: ns}, got); err != nil {
		t.Fatalf("get reconciled S3 Model: %v", err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, ConditionPrefetchSkipped); cond != nil {
		t.Fatalf("s3:// prefetch was skipped instead of staged: %+v", cond)
	}

	job := prefetchJobForModel(t, ctx, c, ns, m.Name)
	dl := downloaderContainer(t, &job.Spec.Template.Spec)
	if v, ok := envVar(*dl, "S3_BUCKET"); !ok || v != "bucket" {
		t.Errorf("S3_BUCKET = %q (present=%v), want bucket", v, ok)
	}
	if v, ok := envVar(*dl, "S3_KEY"); !ok || v != "models/llama.gguf" {
		t.Errorf("S3_KEY = %q (present=%v), want models/llama.gguf", v, ok)
	}
	if v, ok := envVar(*dl, "LLMKUBE_PREFETCH_STAGER"); !ok || v != "true" {
		t.Errorf("LLMKUBE_PREFETCH_STAGER = %q (present=%v), want true", v, ok)
	}
	if len(dl.EnvFrom) == 0 || dl.EnvFrom[0].SecretRef == nil || dl.EnvFrom[0].SecretRef.Name != "s3-creds" {
		t.Errorf("model-downloader EnvFrom = %+v, want sourceSecretRef s3-creds", dl.EnvFrom)
	}
	if len(dl.Command) < 3 || !strings.Contains(dl.Command[2], "AWS_ENDPOINT_URL") {
		t.Errorf("model-downloader command does not render the S3 downloader: %v", dl.Command)
	}
}

func TestS3PrefetchMultiFileStagesIntoCache(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS
	createS3CredsSecret(t, ctx, c, ns, "s3-creds-multi")

	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-multi-prefetch", Namespace: ns},
		Spec: inferencev1alpha1.ModelSpec{
			Source:          "s3://bucket/models/repo",
			Format:          "safetensors",
			Prefetch:        true,
			Files:           []string{"model-00001-of-00002.safetensors", "config.json"},
			SourceSecretRef: &corev1.LocalObjectReference{Name: "s3-creds-multi"},
		},
	}
	if err := c.Create(ctx, m); err != nil {
		t.Fatalf("create multi-file S3 Model: %v", err)
	}
	t.Cleanup(func() { cleanupPrefetchJobsForTest(t, ctx, c, ns) })

	fresh := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: m.Name, Namespace: ns}, fresh); err != nil {
		t.Fatalf("get multi-file S3 Model: %v", err)
	}
	if _, _, err := s3PrefetchModelReconciler(c).reconcilePrefetch(ctx, fresh); err != nil {
		t.Fatalf("reconcilePrefetch on multi-file S3 Model: %v", err)
	}
	got := &inferencev1alpha1.Model{}
	if err := c.Get(ctx, types.NamespacedName{Name: m.Name, Namespace: ns}, got); err != nil {
		t.Fatalf("get reconciled multi-file S3 Model: %v", err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, ConditionPrefetchSkipped); cond != nil {
		t.Fatalf("multi-file s3:// prefetch was skipped instead of staged: %+v", cond)
	}

	job := prefetchJobForModel(t, ctx, c, ns, m.Name)
	dl := downloaderContainer(t, &job.Spec.Template.Spec)
	if v, ok := envVar(*dl, "S3_BUCKET"); !ok || v != "bucket" {
		t.Errorf("S3_BUCKET = %q (present=%v), want bucket", v, ok)
	}
	if v, ok := envVar(*dl, "S3_PREFIX"); !ok || v != "models/repo" {
		t.Errorf("S3_PREFIX = %q (present=%v), want models/repo", v, ok)
	}
	if v, ok := envVar(*dl, "MODEL_FILES"); !ok || !strings.Contains(v, "model-00001-of-00002.safetensors") || !strings.Contains(v, "config.json") {
		t.Errorf("MODEL_FILES = %q, want both staged files", v)
	}
}

func TestS3PrefetchServiceGate(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	ns := testNS

	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-gate-model", Namespace: ns},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "s3://bucket/models/llama.gguf",
			Format: "gguf",
		},
	}
	if err := c.Create(ctx, m); err != nil {
		t.Fatalf("create S3 gate Model: %v", err)
	}
	m.Status.CacheKey = "s3-gate-key"
	if err := c.Status().Update(ctx, m); err != nil {
		t.Fatalf("update S3 gate Model status: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: m.Name, Namespace: ns}, m); err != nil {
		t.Fatalf("get S3 gate Model: %v", err)
	}
	svc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-gate-service", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef:   m.Name,
			ModelCache: &inferencev1alpha1.ModelCacheSpec{Prefetch: true},
		},
	}
	r := &InferenceServiceReconciler{
		Client:             c,
		Scheme:             c.Scheme(),
		ModelCachePath:     "/models",
		ModelCacheMode:     ModelCacheModeShared,
		InitContainerImage: "docker.io/curlimages/curl:8.18.0",
		DefaultFSGroup:     102,
	}
	g := r.prefetchGate(svc, m, resolveEffectiveModelCache(svc, m))
	if !g.requested {
		t.Fatalf("prefetchGate did not mark the s3 Model's prefetch request as requested: %+v", g)
	}
	if g.unsupported {
		t.Fatalf("prefetchGate refused s3:// prefetch: %s", g.message)
	}
	if g.reason != ReasonWaitingForPrefetch {
		t.Fatalf("prefetchGate reason = %q (%s), want %q", g.reason, g.message, ReasonWaitingForPrefetch)
	}
}

func TestPrefetchOCIRejectsS3Unchanged(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	ctx := context.Background()
	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-oci-refused", Namespace: testNS},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "s3://bucket/models/llama.gguf",
			Format: "gguf",
			PrefetchOCI: &inferencev1alpha1.OCIPrefetchSpec{
				EphemeralStorage: "1Gi",
				Image:            "registry.example.com/models/s3-test:v1",
			},
		},
	}
	r := &ModelReconciler{
		Client:             c,
		Scheme:             c.Scheme(),
		OCIPublisherImage:  "operator:test",
		InitContainerImage: defaultPrefetchImage,
	}
	if _, err := r.reconcileOCIPrefetch(ctx, m); err != nil {
		t.Fatalf("reconcileOCIPrefetch: %v", err)
	}
	if m.Status.PrefetchOCI == nil || m.Status.PrefetchOCI.Phase != inferencev1alpha1.PrefetchPhaseFailed {
		t.Fatalf("prefetchOCI status = %+v, want Failed", m.Status.PrefetchOCI)
	}
	if !strings.Contains(m.Status.PrefetchOCI.Message, "requires an HTTP(S)/HF source") {
		t.Fatalf("prefetchOCI message = %q, want the HTTP(S)/HF source refusal", m.Status.PrefetchOCI.Message)
	}
}

// TestS3ServingDownloaderTemplateUnchanged pins the serving downloader's S3
// contract: prefetch support must not alter the init container a serving pod
// renders for an s3:// Model.
func TestS3ServingDownloaderTemplateUnchanged(t *testing.T) {
	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-serving", Namespace: "default"},
		Spec: inferencev1alpha1.ModelSpec{
			Source:          "s3://bucket/models/llama.gguf",
			Format:          "gguf",
			SourceSecretRef: &corev1.LocalObjectReference{Name: "s3-creds"},
		},
		Status: inferencev1alpha1.ModelStatus{CacheKey: "s3-serving-key"},
	}
	cfg := buildModelStorageConfig(m, nil, resolveEffectiveModelCache(nil, m), "default", true,
		ModelCacheModeShared, "", defaultPrefetchImage, 102, ModelCachePrepAlways, DefaultInitContainerUser, nil, "")
	dl := downloaderContainer(t, &corev1.PodSpec{InitContainers: cfg.initContainers})
	if v, ok := envVar(*dl, "S3_BUCKET"); !ok || v != "bucket" {
		t.Errorf("S3_BUCKET = %q (present=%v), want bucket", v, ok)
	}
	if v, ok := envVar(*dl, "S3_KEY"); !ok || v != "models/llama.gguf" {
		t.Errorf("S3_KEY = %q (present=%v), want models/llama.gguf", v, ok)
	}
	if v, ok := envVar(*dl, "LLMKUBE_PREFETCH_STAGER"); !ok || v != "false" {
		t.Errorf("LLMKUBE_PREFETCH_STAGER = %q (present=%v), want false", v, ok)
	}
	if len(dl.EnvFrom) == 0 || dl.EnvFrom[0].SecretRef == nil || dl.EnvFrom[0].SecretRef.Name != "s3-creds" {
		t.Errorf("model-downloader EnvFrom = %+v, want sourceSecretRef s3-creds", dl.EnvFrom)
	}
	if len(dl.Command) < 3 || !strings.Contains(dl.Command[2], "${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}") {
		t.Errorf("model-downloader command does not render the S3 downloader: %v", dl.Command)
	}
}
