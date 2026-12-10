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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

const (
	reclaimTestNS     = "test"
	reclaimTestSource = "https://example.com/weights.gguf"
)

// reclaimTestKey is the cache key of reclaimTestSource, and reclaimTestDir
// its directory under the cache mount.
var (
	reclaimTestKey = cachekey.Compute(reclaimTestSource)
	reclaimTestDir = "/models/" + reclaimTestKey
)

func reclaimTestModel(name, policy string) *inferencev1alpha1.Model {
	return &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: reclaimTestNS, UID: types.UID(name + "-uid"), Generation: 1},
		Spec:       inferencev1alpha1.ModelSpec{Source: reclaimTestSource, ReclaimPolicy: policy},
		Status:     inferencev1alpha1.ModelStatus{CacheKey: reclaimTestKey},
	}
}

// reclaimTestClaim is the shared cache claim.
func reclaimTestClaim() *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: ModelCachePVCName, Namespace: reclaimTestNS},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
}

func reclaimTestService(name, modelRef string) *inferencev1alpha1.InferenceService {
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: reclaimTestNS},
		Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: modelRef},
	}
}

// reclaimFixture is a ModelReconciler on a fake client holding objs, with a
// recorder whose events the test reads.
func reclaimFixture(t *testing.T, objs ...client.Object) (*ModelReconciler, *events.FakeRecorder) {
	t.Helper()
	return reclaimFixtureWith(t, interceptor.Funcs{}, objs...)
}

// reclaimFixtureWith is reclaimFixture with client calls intercepted.
func reclaimFixtureWith(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) (*ModelReconciler, *events.FakeRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, batchv1.AddToScheme, inferencev1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&inferencev1alpha1.Model{}, &batchv1.Job{}, &corev1.Pod{}).
		WithInterceptorFuncs(funcs).
		WithObjects(objs...).Build()
	recorder := events.NewFakeRecorder(64)
	return &ModelReconciler{Client: c, Scheme: scheme, InitContainerImage: defaultPrefetchImage, Recorder: recorder}, recorder
}

// reclaimPass reads the Model "m" and runs the reclaim step on it. gone reports
// that the Model no longer exists: its finalizer was removed in an earlier
// pass and the API server let it go.
func reclaimPass(t *testing.T, r *ModelReconciler) (handled bool, result ctrl.Result, gone bool) {
	t.Helper()
	const name = "m"
	ctx := context.Background()
	model := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: reclaimTestNS}, model); err != nil {
		if apierrors.IsNotFound(err) {
			return false, ctrl.Result{}, true
		}
		t.Fatal(err)
	}
	handled, result, err := r.reconcileReclaim(ctx, model)
	if err != nil {
		t.Fatalf("reconcileReclaim: %v", err)
	}
	return handled, result, false
}

// deleteReclaimModel gives the Model "m" its finalizer, as a reconcile of the
// live Model does, and deletes it, so it is held with a deletion timestamp.
func deleteReclaimModel(t *testing.T, r *ModelReconciler) {
	const name = "m"
	t.Helper()
	ctx := context.Background()
	if handled, _, gone := reclaimPass(t, r); !handled || gone {
		t.Fatalf("the pass that adds the finalizer: handled=%v gone=%v, want it to end the reconcile", handled, gone)
	}
	model := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: reclaimTestNS}, model); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(model, ModelReclaimFinalizer) {
		t.Fatalf("a Model with reclaimPolicy %q got no finalizer", model.Spec.ReclaimPolicy)
	}
	if err := r.Delete(ctx, model); err != nil {
		t.Fatal(err)
	}
}

func reclaimModelExists(t *testing.T, r *ModelReconciler) bool {
	const name = "m"
	t.Helper()
	err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: reclaimTestNS}, &inferencev1alpha1.Model{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func reclaimJobs(t *testing.T, r *ModelReconciler) []batchv1.Job {
	t.Helper()
	jobs := &batchv1.JobList{}
	if err := r.List(context.Background(), jobs, client.InNamespace(reclaimTestNS),
		client.MatchingLabels{"app.kubernetes.io/component": reclaimComponent}); err != nil {
		t.Fatal(err)
	}
	return jobs.Items
}

func finishReclaimJob(t *testing.T, r *ModelReconciler, job *batchv1.Job, cond batchv1.JobConditionType) {
	t.Helper()
	job.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue, Reason: "Test", Message: "set by the test"}}
	if err := r.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
}

// eventWith reports whether one drained event ("<type> <reason> <note>")
// contains every part.
func eventWith(evts []string, parts ...string) bool {
	for _, e := range evts {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(e, p)
		}
		if all {
			return true
		}
	}
	return false
}

// The finalizer follows the policy: absent under Retain and under the empty
// default, present under Delete, and removed when the policy goes back.
func TestReclaimFinalizerFollowsThePolicy(t *testing.T) {
	for _, policy := range []string{"", ReclaimPolicyRetain} {
		r, _ := reclaimFixture(t, reclaimTestModel("m", policy))
		if handled, _, _ := reclaimPass(t, r); handled {
			t.Errorf("policy %q: a live Model was handled", policy)
		}
		model := &inferencev1alpha1.Model{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: "m", Namespace: reclaimTestNS}, model); err != nil {
			t.Fatal(err)
		}
		if len(model.Finalizers) != 0 {
			t.Errorf("policy %q: finalizers = %v, want none", policy, model.Finalizers)
		}
	}

	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete))
	ctx := context.Background()
	key := types.NamespacedName{Name: "m", Namespace: reclaimTestNS}
	// The pass that changes the finalizer ends the reconcile: its patch
	// brings the next one. A pass that finds the finalizer in step goes on.
	if handled, _, _ := reclaimPass(t, r); !handled {
		t.Errorf("the pass that added the finalizer did not end the reconcile")
	}
	model := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, key, model); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(model, ModelReclaimFinalizer) {
		t.Fatalf("policy Delete: finalizers = %v, want %s", model.Finalizers, ModelReclaimFinalizer)
	}
	if handled, _, _ := reclaimPass(t, r); handled {
		t.Errorf("a live Model whose finalizer is in step was handled")
	}
	model.Spec.ReclaimPolicy = ReclaimPolicyRetain
	if err := r.Update(ctx, model); err != nil {
		t.Fatal(err)
	}
	if handled, _, _ := reclaimPass(t, r); !handled {
		t.Errorf("the pass that removed the finalizer did not end the reconcile")
	}
	if err := r.Get(ctx, key, model); err != nil {
		t.Fatal(err)
	}
	if controllerutil.ContainsFinalizer(model, ModelReclaimFinalizer) {
		t.Errorf("back to Retain: the finalizer is still there: %v", model.Finalizers)
	}
}

// A Model that is being deleted without the reclaim finalizer (another
// finalizer holds it) is not the reclaim's business: no Job, not handled.
func TestReclaimLeavesARetainModelAlone(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyRetain)
	model.Finalizers = []string{"example.com/other"}
	r, _ := reclaimFixture(t, model, reclaimTestClaim())
	if err := r.Delete(context.Background(), model); err != nil {
		t.Fatal(err)
	}
	handled, _, gone := reclaimPass(t, r)
	if handled || gone {
		t.Errorf("handled=%v gone=%v, want a deleting Retain Model left to the rest of the reconcile", handled, gone)
	}
	if jobs := reclaimJobs(t, r); len(jobs) != 0 {
		t.Errorf("a Retain Model got %d cleanup Job(s)", len(jobs))
	}
}

// The plain case: nothing else uses the directory, so one Job removes it from
// the shared claim, and the Model goes when the Job has succeeded.
func TestReclaimRemovesTheDirectoryAndReleasesTheModel(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim(),
		// A service that references another Model keeps nothing.
		reclaimTestService("other-svc", "another-model"))
	deleteReclaimModel(t, r)

	handled, result, _ := reclaimPass(t, r)
	if !handled || result.RequeueAfter <= 0 {
		t.Fatalf("handled=%v requeue=%v, want the deletion handled with a requeue", handled, result.RequeueAfter)
	}
	jobs := reclaimJobs(t, r)
	if len(jobs) != 1 {
		t.Fatalf("cleanup Jobs = %d, want 1", len(jobs))
	}
	job := jobs[0]
	spec := job.Spec.Template.Spec
	if claim := cacheClaimName(&spec); claim != ModelCachePVCName {
		t.Errorf("the Job mounts claim %q, want %q", claim, ModelCachePVCName)
	}
	script := strings.Join(spec.Containers[0].Command, " ")
	if !strings.Contains(script, "'"+reclaimTestDir+"'") {
		t.Errorf("the Job's script does not name %s:\n%s", reclaimTestDir, script)
	}
	if !metav1.IsControlledBy(&job, reclaimTestModel("m", "")) {
		t.Errorf("the Job is not controlled by the Model: %v", job.OwnerReferences)
	}
	if d := job.Spec.ActiveDeadlineSeconds; d == nil || *d < 1 || *d > int64(DefaultModelReclaimTimeout/time.Second) {
		t.Errorf("activeDeadlineSeconds = %v, want what is left of the %s reclaim timeout", d, DefaultModelReclaimTimeout)
	}

	// Still running: the Model is held and no second Job appears.
	reclaimPass(t, r)
	if !reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 1 {
		t.Fatalf("with the Job running: model exists=%v, jobs=%d; want held with one Job", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
	}

	finishReclaimJob(t, r, &job, batchv1.JobComplete)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is still held after its cleanup Job succeeded")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, corev1.EventTypeNormal, ReasonModelCacheReclaimed, reclaimTestDir, ModelCachePVCName) {
		t.Errorf("no %s event naming the directory and the claim; events: %q", ReasonModelCacheReclaimed, evts)
	}
	if eventWith(evts, ReasonModelCacheLeftBehind) {
		t.Errorf("a clean reclaim recorded a left-behind event: %q", evts)
	}
}

// Reconcile is where the step is wired in: a deleted Model reaches the
// reclaim through it and nothing after it.
func TestReconcileRunsTheReclaimOnADeletedModel(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "m", Namespace: reclaimTestNS}}
	deleteReclaimModel(t, r)
	result, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if jobs := reclaimJobs(t, r); len(jobs) != 1 {
		t.Fatalf("cleanup Jobs after Reconcile = %d, want 1", len(jobs))
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > reclaimPollInterval {
		t.Errorf("requeue = %v, want the reclaim's own wait of at most %s", result.RequeueAfter, reclaimPollInterval)
	}
	model := &inferencev1alpha1.Model{}
	if err := r.Get(context.Background(), req.NamespacedName, model); err != nil {
		t.Fatal(err)
	}
	if model.Status.Phase != "" || len(model.Status.Conditions) != 0 {
		t.Errorf("the rest of the reconcile ran on a Model being reclaimed: phase %q, conditions %v",
			model.Status.Phase, model.Status.Conditions)
	}
}

// Each of the fields that resolve to a Model keeps its directory.
func TestReclaimWaitsWhileAServiceReferencesTheModel(t *testing.T) {
	enabled := false
	cases := map[string]func(*inferencev1alpha1.InferenceService){
		"spec.modelRef": func(s *inferencev1alpha1.InferenceService) { s.Spec.ModelRef = "m" },
		"spec.speculativeDecoding.draftModelRef": func(s *inferencev1alpha1.InferenceService) {
			s.Spec.SpeculativeDecoding = &inferencev1alpha1.SpeculativeDecodingSpec{DraftModelRef: "m"}
		},
		// Switched off, and still a reference: one edit turns it on.
		"spec.vllmConfig.speculative.model": func(s *inferencev1alpha1.InferenceService) {
			s.Spec.VLLMConfig = &inferencev1alpha1.VLLMConfig{Speculative: &inferencev1alpha1.SpeculativeConfig{Enabled: &enabled, Model: "m"}}
		},
		// A running Radiance pod serves this Model's files.
		"spec.radianceConfig.additionalModels": func(s *inferencev1alpha1.InferenceService) {
			s.Spec.RadianceConfig = &inferencev1alpha1.RadianceConfig{
				AdditionalModels: []inferencev1alpha1.RadianceModel{{Name: "extra", ModelRef: "m"}},
			}
		},
	}
	for field, set := range cases {
		t.Run(field, func(t *testing.T) {
			svc := reclaimTestService("svc", "main-model")
			set(svc)
			r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim(), svc)
			deleteReclaimModel(t, r)

			handled, result, _ := reclaimPass(t, r)
			if !handled || result.RequeueAfter <= 0 || result.RequeueAfter > reclaimPollInterval {
				t.Errorf("handled=%v requeue=%v, want a wait of at most %s", handled, result.RequeueAfter, reclaimPollInterval)
			}
			if !reclaimModelExists(t, r) {
				t.Fatalf("the Model was released while a service references it through %s", field)
			}
			if jobs := reclaimJobs(t, r); len(jobs) != 0 {
				t.Fatalf("a cleanup Job was created while a service references the Model through %s", field)
			}
			if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "InferenceService svc") {
				t.Errorf("no waiting event naming the service; events: %q", evts)
			}

			// The service goes, and the reclaim starts.
			if err := r.Delete(context.Background(), svc); err != nil {
				t.Fatal(err)
			}
			reclaimPass(t, r)
			if jobs := reclaimJobs(t, r); len(jobs) != 1 {
				t.Errorf("cleanup Jobs after the service is gone = %d, want 1", len(jobs))
			}
		})
	}
}

// A Model with the same cache key keeps the directory for as long as it
// exists, also while it is itself being deleted, unless it asked for Delete
// too (TestReclaimTwoDeleteModelsWithTheSameSource).
func TestReclaimWaitsWhileAnotherModelSharesTheDirectory(t *testing.T) {
	sharer := reclaimTestModel("sharer", ReclaimPolicyRetain)
	sharer.Finalizers = []string{"example.com/hold"}
	// A different source is a different directory and keeps nothing.
	stranger := reclaimTestModel("stranger", ReclaimPolicyRetain)
	stranger.Spec.Source = "https://example.com/other.gguf"
	stranger.Status.CacheKey = cachekey.Compute(stranger.Spec.Source)
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), sharer, stranger, reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 0 || !reclaimModelExists(t, r) {
		t.Fatalf("a sharing Model did not keep the directory")
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "Model sharer") || eventWith(evts, "Model stranger") {
		t.Errorf("the waiting event should name the sharer and only it; events: %q", evts)
	}

	// Being deleted is not gone.
	if err := r.Delete(ctx, sharer); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 0 {
		t.Fatalf("a sharing Model that is being deleted stopped keeping the directory")
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(sharer), sharer); err != nil {
		t.Fatal(err)
	}
	sharer.Finalizers = nil
	if err := r.Update(ctx, sharer); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 1 {
		t.Errorf("no cleanup Job after the sharing Model is gone")
	}
}

// A sharer the controller has not written a status for yet is found by the
// key its source derives.
func TestSharesCacheKeyBeforeTheSharerHasAStatus(t *testing.T) {
	other := reclaimTestModel("other", ReclaimPolicyRetain)
	other.Status = inferencev1alpha1.ModelStatus{}
	if !sharesCacheKey(other, map[string]bool{reclaimTestKey: true}) {
		t.Errorf("a Model with the same source and no status does not count as sharing")
	}
	// A metal Model keeps its files on the host, whatever its source.
	metal := reclaimTestModel("metal", ReclaimPolicyRetain)
	metal.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}
	if sharesCacheKey(metal, map[string]bool{reclaimTestKey: true}) {
		t.Errorf("a metal Model with the same source counts as sharing the cache directory")
	}
	staged := reclaimTestModel("staged", ReclaimPolicyRetain)
	staged.Spec.Source = "https://example.com/moved.gguf"
	staged.Status = inferencev1alpha1.ModelStatus{
		CacheKey: cachekey.Compute(staged.Spec.Source),
		Prefetch: []inferencev1alpha1.PrefetchStatus{{ClaimName: "c", CacheKey: reclaimTestKey}},
	}
	if !sharesCacheKey(staged, map[string]bool{reclaimTestKey: true}) {
		t.Errorf("a Model whose prefetch entry recorded the key does not count as sharing")
	}
}

// Past the deadline a Model is released whatever still uses the directory,
// and the event says what was left and how to remove it.
func TestReclaimDeadlineReleasesAModelThatIsStillUsed(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim(),
		reclaimTestService("svc", "m"))
	r.ModelReclaimTimeout = time.Nanosecond
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is still held past the reclaim deadline")
	}
	if jobs := reclaimJobs(t, r); len(jobs) != 0 {
		t.Errorf("a cleanup Job was created for a directory that is still used")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, corev1.EventTypeWarning, ReasonModelCacheLeftBehind, reclaimTestDir, "claim "+ModelCachePVCName,
		"InferenceService svc", "llmkube cache clear --orphaned -n "+reclaimTestNS) {
		t.Errorf("the left-behind event does not name the directory, the claim, the user and the command; events: %q", evts)
	}
}

// A cleanup Job that fails ends the wait at once: the Model is released and
// the event carries what the pod reported.
func TestReclaimJobFailureReleasesWithWhatThePodReported(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	jobs := reclaimJobs(t, r)
	if len(jobs) != 1 {
		t.Fatalf("cleanup Jobs = %d, want 1", len(jobs))
	}
	job := jobs[0]
	ctrlTrue := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: job.Namespace,
			Labels:          map[string]string{"batch.kubernetes.io/job-name": job.Name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &ctrlTrue}},
		},
		Spec: job.Spec.Template.Spec,
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: reclaimContainer, State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "rm reported: Permission denied"},
		}}}},
	}
	if err := r.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	finishReclaimJob(t, r, &job, batchv1.JobFailed)

	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is still held after its cleanup Job failed")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, corev1.EventTypeWarning, ReasonModelCacheLeftBehind, "claim "+ModelCachePVCName, reclaimTestDir, "rm reported: Permission denied") {
		t.Errorf("the left-behind event does not carry the pod's message; events: %q", evts)
	}
	if eventWith(evts, ReasonModelCacheReclaimed) {
		t.Errorf("a failed cleanup was reported as reclaimed: %q", evts)
	}
}

// A cleanup Job that has not finished at the deadline (a claim that cannot be
// mounted, a pod that cannot start) does not hold the Model either.
func TestReclaimDeadlineReleasesAModelWhoseJobNeverFinished(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 1 || !reclaimModelExists(t, r) {
		t.Fatalf("want the Model held with one running cleanup Job")
	}
	drainEvents(recorder)

	r.ModelReclaimTimeout = time.Nanosecond
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is still held past the deadline with an unfinished cleanup Job")
	}
	if evts := drainEvents(recorder); !eventWith(evts, corev1.EventTypeWarning, ReasonModelCacheLeftBehind, reclaimTestDir, "has not finished") {
		t.Errorf("the left-behind event does not say the Job had not finished; events: %q", evts)
	}
}

// The Model's own prefetch Job is a writer: it is deleted before anything is
// removed, and no cleanup Job runs while it is still there. Its pod mounts the
// claim and so counts as a user of the directory; the Job is stopped all the
// same, or a Model deleted during its own prefetch would wait on that pod
// until the deadline (seen on hardware, 2026-11-22).
func TestReclaimStopsTheModelsPrefetchJobFirst(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	ctrlTrue := true
	prefetch := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "m-prefetch", Namespace: reclaimTestNS,
		Labels:          map[string]string{"app.kubernetes.io/component": "model-prefetch", "inference.llmkube.dev/model": "m"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: inferencev1alpha1.GroupVersion.String(), Kind: "Model", Name: "m", UID: model.UID, Controller: &ctrlTrue}},
		// Stands in for the pods a foreground deletion waits on.
		Finalizers: []string{"example.com/pods-still-terminating"},
	}}
	prefetchPod := reclaimTestPod("m-prefetch-abcde", ModelCachePVCName, corev1.PodPending)
	prefetchPod.Labels["app.kubernetes.io/component"] = "model-prefetch"
	r, recorder := reclaimFixture(t, model, prefetch, prefetchPod, reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if err := r.Get(ctx, client.ObjectKeyFromObject(prefetch), prefetch); err != nil {
		t.Fatal(err)
	}
	if prefetch.DeletionTimestamp == nil {
		t.Errorf("the Model's active prefetch Job was not deleted")
	}
	if len(reclaimJobs(t, r)) != 0 {
		t.Fatalf("a cleanup Job was created while the prefetch Job is still there")
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "m-prefetch") {
		t.Errorf("no waiting event naming the prefetch Job; events: %q", evts)
	}

	// The Job goes when its pod has gone.
	if err := r.Delete(ctx, prefetchPod); err != nil {
		t.Fatal(err)
	}
	prefetch.Finalizers = nil
	if err := r.Update(ctx, prefetch); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 1 {
		t.Errorf("no cleanup Job after the prefetch Job is gone")
	}
}

// The next pass comes at the poll interval, or at the deadline when that is
// sooner, so a Model is released when its time is up and not a poll later.
func TestReclaimWaitIsBoundedByTheDeadline(t *testing.T) {
	r := &ModelReconciler{}
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	if got := r.reclaimWait(model, time.Hour, "test").RequeueAfter; got != reclaimPollInterval {
		t.Errorf("an hour left: requeue = %v, want the poll interval %s", got, reclaimPollInterval)
	}
	if got := r.reclaimWait(model, 3*time.Second, "test").RequeueAfter; got != 3*time.Second {
		t.Errorf("three seconds left: requeue = %v, want 3s", got)
	}
}

// Setting the policy back to Retain on a Model that is already being deleted
// releases it with nothing removed.
func TestReclaimPolicyBackToRetainDuringDeletion(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)
	model := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, types.NamespacedName{Name: "m", Namespace: reclaimTestNS}, model); err != nil {
		t.Fatal(err)
	}
	model.Spec.ReclaimPolicy = ReclaimPolicyRetain
	if err := r.Update(ctx, model); err != nil {
		t.Fatal(err)
	}
	if handled, _, _ := reclaimPass(t, r); !handled {
		t.Errorf("the deletion was not handled")
	}
	if reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 0 {
		t.Errorf("model exists=%v, cleanup Jobs=%d; want released with none", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
	}
}

// A claim that does not exist holds nothing: the Model goes without a Job.
func TestReclaimWithoutTheClaimReleasesAtOnce(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete))
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 0 {
		t.Errorf("model exists=%v, cleanup Jobs=%d; want released with none", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
	}
	if evts := drainEvents(recorder); len(evts) != 0 {
		t.Errorf("a missing claim holds nothing to report, got events: %q", evts)
	}
}

// Which claims, and which directory on each.
func TestReclaimTargets(t *testing.T) {
	dir := func(key string) string { return "/models/" + key }

	shared := reclaimTargets(reclaimTestModel("m", ReclaimPolicyDelete))
	if len(shared) != 1 || shared[0].claim != ModelCachePVCName || len(shared[0].paths) != 1 || shared[0].paths[0] != reclaimTestDir {
		t.Errorf("no claim named anywhere: targets = %+v, want %s on the shared cache", shared, reclaimTestDir)
	}

	// The Model's own claim alone, before any prefetch recorded it.
	ownOnly := reclaimTestModel("m", ReclaimPolicyDelete)
	ownOnly.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: "own-claim"}
	if targets := reclaimTargets(ownOnly); len(targets) != 1 || targets[0].claim != "own-claim" || targets[0].paths[0] != reclaimTestDir {
		t.Errorf("spec.modelCache.claimName alone: targets = %+v, want %s on own-claim", targets, reclaimTestDir)
	}

	// The Model's own claim and the claims its prefetch recorded, each with
	// the key recorded there; the shared cache is then not consulted.
	oldKey := cachekey.Compute("https://example.com/old.gguf")
	named := reclaimTestModel("m", ReclaimPolicyDelete)
	named.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: "own-claim"}
	named.Status.Prefetch = []inferencev1alpha1.PrefetchStatus{
		{ClaimName: "own-claim", CacheKey: reclaimTestKey},
		{ClaimName: "svc-claim", CacheKey: oldKey},
		{ClaimName: "keyless-claim"},
	}
	got := map[string]string{}
	for _, target := range reclaimTargets(named) {
		got[target.claim] = strings.Join(target.paths, ",")
	}
	want := map[string]string{"own-claim": reclaimTestDir, "svc-claim": dir(oldKey), "keyless-claim": reclaimTestDir}
	if len(got) != len(want) {
		t.Errorf("targets = %v, want %v", got, want)
	}
	for claim, paths := range want {
		if got[claim] != paths {
			t.Errorf("claim %s: paths = %q, want %q", claim, got[claim], paths)
		}
	}

	// A local source: a serving pod copies it into its cache claim under the
	// key the controller wrote to the status, so the shared cache is a target
	// like for a download. The controller's own copy is not a claim target
	// (TestReclaimRemovesTheControllersCopyOfALocalSource).
	for _, source := range []string{"file:///mnt/models/model.gguf", "/mnt/models/model.gguf"} {
		local := reclaimTestModel("m", ReclaimPolicyDelete)
		local.Spec.Source = source
		local.Status.CacheKey = cachekey.Compute(source)
		targets := reclaimTargets(local)
		if len(targets) != 1 || targets[0].claim != ModelCachePVCName ||
			len(targets[0].paths) != 1 || targets[0].paths[0] != dir(cachekey.Compute(source)) {
			t.Errorf("local source %q: targets = %+v, want %s on the shared cache", source, targets, dir(cachekey.Compute(source)))
		}
	}

	// Only a key of the form the operator writes becomes a path: not a
	// traversal, and not another directory of the claim either.
	for _, bad := range []string{"..", "a/b", "-rf", "", "a b", "a'b", "models", "lost+found", "ABCDEF0123456789"} {
		unsafe := reclaimTestModel("m", ReclaimPolicyDelete)
		unsafe.Status.CacheKey = bad
		unsafe.Status.Prefetch = []inferencev1alpha1.PrefetchStatus{{ClaimName: "c", CacheKey: bad}}
		unsafe.Spec.Files = nil
		if bad == "" {
			// No status key and a single file: no key at all.
			unsafe.Status.Prefetch = nil
		}
		if targets := reclaimTargets(unsafe); len(targets) != 0 {
			t.Errorf("cache key %q produced targets %+v", bad, targets)
		}
	}
}

// Delete removes nothing for a Model whose files are not in a cache directory
// on a claim, and such a Model is released without a Job.
func TestReclaimDoesNotApplyToSourcesOutsideTheCache(t *testing.T) {
	cases := map[string]func(*inferencev1alpha1.Model){
		"metal": func(m *inferencev1alpha1.Model) {
			m.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}
		},
		"hailo": func(m *inferencev1alpha1.Model) { m.Spec.Source = "hailo://qwen2:1.5b" },
		"pvc":   func(m *inferencev1alpha1.Model) { m.Spec.Source = "pvc://my-models/model.gguf" },
		"oci":   func(m *inferencev1alpha1.Model) { m.Spec.Source = "oci://registry.example.com/models/m:v1" },
		// A metal Model with a local path serves it in place: no copy anywhere.
		"metal local path": func(m *inferencev1alpha1.Model) {
			m.Spec.Source = "/mnt/models/model.gguf"
			m.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}
		},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			model := reclaimTestModel("m", ReclaimPolicyDelete)
			set(model)
			if targets := reclaimTargets(model); len(targets) != 0 {
				t.Fatalf("targets = %+v, want none", targets)
			}
			r, _ := reclaimFixture(t, model, reclaimTestClaim())
			deleteReclaimModel(t, r)
			reclaimPass(t, r)
			if reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 0 {
				t.Errorf("model exists=%v, cleanup Jobs=%d; want released with none", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
			}
		})
	}
}

// The cleanup Job takes the Model's prefetch placement, so it can reach a
// node-pinned claim, and runs as the configured init image and uid.
func TestBuildReclaimJobPlacementImageAndUser(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	model.Spec.PrefetchNodeSelector = map[string]string{"disk": "nvme"}
	model.Spec.PrefetchTolerations = []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists}}
	model.Spec.PrefetchAffinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}}
	r := &ModelReconciler{InitContainerImage: "mirror.example.com/curl:1", InitContainerUser: 1000, DefaultFSGroup: 102}
	job := r.buildReclaimJob(model, reclaimTarget{claim: "c", paths: []string{reclaimTestDir}}, 90*time.Second)
	spec := job.Spec.Template.Spec
	if spec.NodeSelector["disk"] != "nvme" || len(spec.Tolerations) != 1 || spec.Affinity == nil {
		t.Errorf("the Job did not take the prefetch placement: selector=%v tolerations=%v affinity=%v", spec.NodeSelector, spec.Tolerations, spec.Affinity)
	}
	c := spec.Containers[0]
	if c.Image != "mirror.example.com/curl:1" {
		t.Errorf("image = %q, want the init container image", c.Image)
	}
	if c.SecurityContext == nil || c.SecurityContext.RunAsUser == nil || *c.SecurityContext.RunAsUser != 1000 {
		t.Errorf("the Job does not run as the init container user: %+v", c.SecurityContext)
	}
	if ro := c.SecurityContext.ReadOnlyRootFilesystem; ro == nil || !*ro {
		t.Errorf("the Job's container has a writable root filesystem")
	}
	if got := job.Annotations[annotationReclaimPaths]; got != reclaimTestDir {
		t.Errorf("annotation %s = %q, want %q", annotationReclaimPaths, got, reclaimTestDir)
	}
	if got := job.Spec.Template.Annotations[annotationReclaimPaths]; got != reclaimTestDir {
		t.Errorf("pod annotation %s = %q, want %q: a prefetch reads it from a pod whose Job is gone", annotationReclaimPaths, got, reclaimTestDir)
	}
	if ttl := job.Spec.TTLSecondsAfterFinished; ttl != nil {
		t.Errorf("ttlSecondsAfterFinished = %d, want unset: the Job goes with the Model that owns it", *ttl)
	}
	if spec.SecurityContext == nil || spec.SecurityContext.FSGroup == nil || *spec.SecurityContext.FSGroup != 102 {
		t.Errorf("the Job's pod does not carry the default fsGroup: %+v", spec.SecurityContext)
	}
	if d := job.Spec.ActiveDeadlineSeconds; d == nil || *d != 90 {
		t.Errorf("activeDeadlineSeconds = %v, want 90", d)
	}
	if b := job.Spec.BackoffLimit; b == nil || *b != 0 {
		t.Errorf("backoffLimit = %v, want 0", b)
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Errorf("the Job's pod mounts a service account token")
	}

	unset := (&ModelReconciler{}).buildReclaimJob(model, reclaimTarget{claim: "c", paths: []string{reclaimTestDir}}, time.Millisecond)
	uc := unset.Spec.Template.Spec.Containers[0]
	if uc.Image != defaultPrefetchImage || *uc.SecurityContext.RunAsUser != DefaultInitContainerUser {
		t.Errorf("defaults: image=%q uid=%d, want %q and %d", uc.Image, *uc.SecurityContext.RunAsUser, defaultPrefetchImage, DefaultInitContainerUser)
	}
	if d := unset.Spec.ActiveDeadlineSeconds; d == nil || *d != 1 {
		t.Errorf("activeDeadlineSeconds for under a second left = %v, want 1", d)
	}
}

// The API server's own Pod Security admission, whatever --model-cache-prep
// says: the cleanup pod is admitted in a namespace that enforces restricted.
func TestReclaimJobAdmittedInRestrictedNamespace(t *testing.T) {
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	psaPriorityClass(t, c)
	psaNamespace(t, c)

	for _, r := range []*ModelReconciler{{}, {DefaultFSGroup: 102, ModelCachePrep: ModelCachePrepNever}} {
		job := r.buildReclaimJob(reclaimTestModel("m", ReclaimPolicyDelete),
			reclaimTarget{claim: ModelCachePVCName, paths: []string{reclaimTestDir}}, time.Minute)
		if err := submitPodTemplate(c, job.Spec.Template); err != nil {
			t.Errorf("the cleanup pod (fsGroup %d) was rejected in a restricted namespace: %v", r.DefaultFSGroup, err)
		}
	}
}

// reclaimTestPod is a pod of Model "m" with a claim mounted.
func reclaimTestPod(name, claim string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: reclaimTestNS, Labels: map[string]string{"inference.llmkube.dev/model": "m"}},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Image: "i"}},
			Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// The pods of a service deleted with the Model still read or download the
// files while they terminate: the directory is kept until they have stopped.
// A pod that has finished, a pod on another claim and the cleanup pod itself
// keep nothing.
func TestReclaimWaitsForThePodsOfTheModel(t *testing.T) {
	serving := reclaimTestPod("svc-7d9f-abcde", ModelCachePVCName, corev1.PodRunning)
	finished := reclaimTestPod("m-prefetch-done", ModelCachePVCName, corev1.PodSucceeded)
	elsewhere := reclaimTestPod("svc-other-claim", "another-claim", corev1.PodRunning)
	cleanup := reclaimTestPod("m-reclaim-pod", ModelCachePVCName, corev1.PodRunning)
	cleanup.Labels["app.kubernetes.io/component"] = reclaimComponent
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim(), serving, finished, elsewhere, cleanup)
	ctx := context.Background()
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 0 || !reclaimModelExists(t, r) {
		t.Fatalf("a cleanup Job was created while a pod of the Model still mounts the claim")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheReclaimWaiting, "Pod svc-7d9f-abcde") {
		t.Errorf("no waiting event naming the pod; events: %q", evts)
	}
	for _, other := range []string{"m-prefetch-done", "svc-other-claim", "m-reclaim-pod"} {
		if eventWith(evts, other) {
			t.Errorf("pod %s was counted as a user; events: %q", other, evts)
		}
	}

	if err := r.Delete(ctx, serving); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 1 {
		t.Errorf("no cleanup Job after the serving pod is gone")
	}
}

// A user that appears after the cleanup Job was created (a service created
// against a Model that is being deleted) stops the Job, and the reclaim
// starts again when the user is gone.
func TestReclaimStopsItsJobWhenAUserAppears(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	jobs := reclaimJobs(t, r)
	if len(jobs) != 1 {
		t.Fatalf("cleanup Jobs = %d, want 1", len(jobs))
	}
	// Stands in for the pod a foreground deletion waits on.
	held := jobs[0]
	held.Finalizers = []string{"example.com/pod-still-terminating"}
	if err := r.Update(ctx, &held); err != nil {
		t.Fatal(err)
	}

	svc := reclaimTestService("late", "m")
	if err := r.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if err := r.Get(ctx, client.ObjectKeyFromObject(&held), &held); err != nil {
		t.Fatal(err)
	}
	if held.DeletionTimestamp == nil {
		t.Fatalf("the unfinished cleanup Job was left running after a service started to reference the Model")
	}

	// The service goes while the old Job is still terminating: no second
	// Job under the same name, and the Model is still held.
	if err := r.Delete(ctx, svc); err != nil {
		t.Fatal(err)
	}
	_, result, _ := reclaimPass(t, r)
	if !reclaimModelExists(t, r) || result.RequeueAfter <= 0 {
		t.Fatalf("the Model was not held while its stopped cleanup Job terminates")
	}
	held.Finalizers = nil
	if err := r.Update(ctx, &held); err != nil {
		t.Fatal(err)
	}
	if jobs = reclaimJobs(t, r); len(jobs) != 0 {
		t.Fatalf("the stopped cleanup Job is still there: %d job(s)", len(jobs))
	}
	reclaimPass(t, r)
	if jobs = reclaimJobs(t, r); len(jobs) != 1 || jobs[0].DeletionTimestamp != nil {
		t.Errorf("no fresh cleanup Job after the user and the stopped Job are gone: %d job(s)", len(jobs))
	}
}

// A finished cleanup Job is not touched when a user appears: there is nothing
// left to stop.
func TestReclaimLeavesAFinishedJobWhenAUserAppears(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	jobs := reclaimJobs(t, r)
	if len(jobs) != 1 {
		t.Fatalf("cleanup Jobs = %d, want 1", len(jobs))
	}
	finishReclaimJob(t, r, &jobs[0], batchv1.JobComplete)
	if err := r.Create(ctx, reclaimTestService("late", "m")); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if jobs = reclaimJobs(t, r); len(jobs) != 1 || jobs[0].DeletionTimestamp != nil {
		t.Errorf("the finished cleanup Job was deleted")
	}
}

// A Job at the cleanup Job's name that the Model does not own is not waited
// for until the deadline: the Model is released and told why.
func TestReclaimForeignJobAtTheName(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	foreign := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: reclaimJobName(model, ModelCachePVCName), Namespace: reclaimTestNS}}
	r, recorder := reclaimFixture(t, model, reclaimTestClaim(), foreign)
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is held for a Job it does not own")
	}
	if evts := drainEvents(recorder); !eventWith(evts, corev1.EventTypeWarning, ReasonModelCacheLeftBehind, reclaimTestDir, "does not own") {
		t.Errorf("the left-behind event does not say a foreign Job is in the way; events: %q", evts)
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(foreign), foreign); err != nil || foreign.DeletionTimestamp != nil {
		t.Errorf("the foreign Job was touched: err=%v deletionTimestamp=%v", err, foreign.DeletionTimestamp)
	}
}

// A Job the API server will not take: a refused template ends the wait at
// once, any other error is a reason to wait that the deadline still ends, and
// neither is returned as an error, which would leave the next pass to the
// workqueue's backoff and not to the deadline.
func TestReclaimJobCreateErrors(t *testing.T) {
	failJobCreate := func(err error) interceptor.Funcs {
		return interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				return err
			}
			return c.Create(ctx, obj, opts...)
		}}
	}

	t.Run("refused", func(t *testing.T) {
		refused := apierrors.NewInvalid(schema.GroupKind{Group: "batch", Kind: "Job"}, "m-reclaim", nil)
		r, recorder := reclaimFixtureWith(t, failJobCreate(refused), reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
		deleteReclaimModel(t, r)
		reclaimPass(t, r)
		if reclaimModelExists(t, r) {
			t.Fatalf("the Model is held for a Job the API server refuses")
		}
		if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheLeftBehind, reclaimTestDir, "was refused") {
			t.Errorf("the left-behind event does not say the Job was refused; events: %q", evts)
		}
	})

	t.Run("other error", func(t *testing.T) {
		r, recorder := reclaimFixtureWith(t, failJobCreate(errors.New("quota exceeded")), reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
		deleteReclaimModel(t, r)
		_, result, _ := reclaimPass(t, r)
		if !reclaimModelExists(t, r) || result.RequeueAfter <= 0 || result.RequeueAfter > reclaimPollInterval {
			t.Fatalf("exists=%v requeue=%v, want the Model held with a wait of at most %s", reclaimModelExists(t, r), result.RequeueAfter, reclaimPollInterval)
		}
		if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "quota exceeded") {
			t.Errorf("no waiting event carrying the error; events: %q", evts)
		}
		r.ModelReclaimTimeout = time.Nanosecond
		reclaimPass(t, r)
		if reclaimModelExists(t, r) {
			t.Errorf("the Model is still held past the deadline when its Job cannot be created")
		}
	})
}

// Two claims with different outcomes: the Model waits for the slower one, and
// the events then say which directory is gone and which was left.
func TestReclaimSeveralClaimsWithMixedOutcomes(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	model.Status.Prefetch = []inferencev1alpha1.PrefetchStatus{
		{ClaimName: "claim-a", CacheKey: reclaimTestKey},
		{ClaimName: "claim-b", CacheKey: reclaimTestKey},
		{ClaimName: "claim-gone", CacheKey: reclaimTestKey},
	}
	a, b := reclaimTestClaim(), reclaimTestClaim()
	a.Name, b.Name = "claim-a", "claim-b"
	r, recorder := reclaimFixture(t, model, a, b)
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	jobs := reclaimJobs(t, r)
	if len(jobs) != 2 {
		t.Fatalf("cleanup Jobs = %d, want one for each of the two claims that exist", len(jobs))
	}
	for i := range jobs {
		if cacheClaimName(&jobs[i].Spec.Template.Spec) == "claim-a" {
			finishReclaimJob(t, r, &jobs[i], batchv1.JobComplete)
		}
	}
	reclaimPass(t, r)
	if !reclaimModelExists(t, r) {
		t.Fatalf("the Model was released while the cleanup Job of claim-b has not finished")
	}
	drainEvents(recorder)
	for i := range jobs {
		if cacheClaimName(&jobs[i].Spec.Template.Spec) == "claim-b" {
			finishReclaimJob(t, r, &jobs[i], batchv1.JobFailed)
		}
	}
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is still held after both cleanup Jobs finished")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheReclaimed, "claim claim-a") || eventWith(evts, ReasonModelCacheReclaimed, "claim-b") {
		t.Errorf("the reclaimed event should name claim-a only; events: %q", evts)
	}
	if !eventWith(evts, ReasonModelCacheLeftBehind, "claim claim-b") || eventWith(evts, ReasonModelCacheLeftBehind, "claim claim-a (") {
		t.Errorf("the left-behind event should name claim-b only; events: %q", evts)
	}
	if eventWith(evts, "claim-gone") {
		t.Errorf("a claim that does not exist was reported; events: %q", evts)
	}
}

// A prefetch into a directory waits for an unfinished cleanup Job that
// removes it, so a download never starts under an rm.
func TestActiveStagerWaitsForAReclaimJob(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	r, _ := reclaimFixture(t, model, reclaimTestClaim())
	ctx := context.Background()
	job := r.buildReclaimJob(model, reclaimTarget{claim: ModelCachePVCName, paths: []string{reclaimTestDir}}, time.Minute)
	if err := r.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	prefetchSpec := func(claim, dir string) *corev1.PodSpec {
		return &corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "model-downloader", Env: []corev1.EnvVar{{Name: "CACHE_DIR", Value: dir}}}},
			Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		}
	}
	blocker, err := r.activeStager(ctx, reclaimTestNS, prefetchSpec(ModelCachePVCName, reclaimTestDir))
	if err != nil || !strings.Contains(blocker, "reclaim job") || !strings.Contains(blocker, job.Name) {
		t.Errorf("blocker = %q, err = %v; want the reclaim Job named", blocker, err)
	}
	for name, spec := range map[string]*corev1.PodSpec{
		"another directory": prefetchSpec(ModelCachePVCName, "/models/"+cachekey.Compute("https://example.com/other.gguf")),
		"another claim":     prefetchSpec("another-claim", reclaimTestDir),
	} {
		if blocker, err := r.activeStager(ctx, reclaimTestNS, spec); err != nil || blocker != "" {
			t.Errorf("%s: blocker = %q, err = %v; want none", name, blocker, err)
		}
	}
	finishReclaimJob(t, r, job, batchv1.JobComplete)
	if blocker, err := r.activeStager(ctx, reclaimTestNS, prefetchSpec(ModelCachePVCName, reclaimTestDir)); err != nil || blocker != "" {
		t.Errorf("a finished reclaim Job still blocks: blocker = %q, err = %v", blocker, err)
	}
}

// A claim that is being deleted is on its way out with everything on it: no
// Job is created for it.
func TestReclaimSkipsAClaimThatIsBeingDeleted(t *testing.T) {
	claim := reclaimTestClaim()
	claim.Finalizers = []string{"kubernetes.io/pvc-protection"}
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), claim)
	if err := r.Delete(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 0 {
		t.Errorf("model exists=%v, cleanup Jobs=%d; want released with none", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
	}
	if evts := drainEvents(recorder); len(evts) != 0 {
		t.Errorf("a claim being deleted holds nothing to report, got events: %q", evts)
	}
}

// The finalizer patch carries the resourceVersion, so it never writes a
// finalizers list read before another controller added its own.
func TestReclaimFinalizerPatchDoesNotDropAnotherFinalizer(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete))
	ctx := context.Background()
	key := types.NamespacedName{Name: "m", Namespace: reclaimTestNS}
	stale, fresh := &inferencev1alpha1.Model{}, &inferencev1alpha1.Model{}
	if err := r.Get(ctx, key, stale); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, key, fresh); err != nil {
		t.Fatal(err)
	}
	fresh.Finalizers = []string{"example.com/other"}
	if err := r.Update(ctx, fresh); err != nil {
		t.Fatal(err)
	}

	// A stale read is not an error: the pass ends and comes back shortly.
	result, err := r.setReclaimFinalizer(ctx, stale, true)
	if err != nil || result.RequeueAfter != reclaimConflictRetry {
		t.Errorf("patch from a stale read: result = %+v, err = %v; want a retry after %s and no error", result, err, reclaimConflictRetry)
	}
	if err := r.Get(ctx, key, fresh); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(fresh, "example.com/other") {
		t.Fatalf("the other controller's finalizer was dropped: %v", fresh.Finalizers)
	}
	// The next reconcile reads the Model again and adds its own.
	reclaimPass(t, r)
	if err := r.Get(ctx, key, fresh); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(fresh, "example.com/other") || !controllerutil.ContainsFinalizer(fresh, ModelReclaimFinalizer) {
		t.Errorf("finalizers = %v, want both", fresh.Finalizers)
	}
}

// What uses the directory is read from the API server, not from the cache: a
// service the cache has not seen yet still keeps its files.
func TestReclaimReadsUsersUncached(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	live, _ := reclaimFixture(t, reclaimTestService("just-created", "m"))
	r.APIReader = live.Client
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 0 || !reclaimModelExists(t, r) {
		t.Errorf("a service only the API server knows did not keep the directory")
	}
}

// Reconcile on a new Model with reclaimPolicy Delete: the first pass adds the
// finalizer and writes nothing else, so it cannot race the pass its own patch
// brings; the next one reconciles the Model as usual.
func TestReconcileAddsTheFinalizerInAPassOfItsOwn(t *testing.T) {
	// A pvc:// source: its reconcile needs no network.
	fresh := reclaimTestModel("m", ReclaimPolicyDelete)
	fresh.Spec.Source = "pvc://no-such-claim/model.gguf"
	fresh.Status = inferencev1alpha1.ModelStatus{}
	r, _ := reclaimFixture(t, fresh)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "m", Namespace: reclaimTestNS}}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	model := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(model, ModelReclaimFinalizer) {
		t.Fatalf("finalizers after the first pass = %v", model.Finalizers)
	}
	if model.Status.Phase != "" {
		t.Errorf("the pass that added the finalizer also wrote the status: phase %q", model.Status.Phase)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		t.Fatal(err)
	}
	if model.Status.Phase == "" {
		t.Errorf("the second pass did not reconcile the Model: no phase")
	}
}

// errReclaimTest is the API failure the tests below inject.
var errReclaimTest = errors.New("the API server is unavailable")

// listSelects reports whether a List call selects on a label key or value.
func listSelects(opts []client.ListOption, part string) bool {
	lo := &client.ListOptions{}
	lo.ApplyOptions(opts)
	return lo.LabelSelector != nil && strings.Contains(lo.LabelSelector.String(), part)
}

// reclaimTestPrefetchJob is a prefetch Job of the Model that has not finished.
// Its finalizer stands in for the pods a foreground deletion waits on.
func reclaimTestPrefetchJob(model *inferencev1alpha1.Model, name string, owned bool) *batchv1.Job {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: reclaimTestNS,
		Labels:     map[string]string{"app.kubernetes.io/component": "model-prefetch", "inference.llmkube.dev/model": model.Name},
		Finalizers: []string{"example.com/pods-still-terminating"},
	}}
	if owned {
		ctrlTrue := true
		job.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: inferencev1alpha1.GroupVersion.String(), Kind: "Model", Name: model.Name, UID: model.UID, Controller: &ctrlTrue,
		}}
	}
	return job
}

// reclaimJobPod is the pod of a cleanup Job, with the status the test gives it.
func reclaimJobPod(job *batchv1.Job, status corev1.PodStatus) *corev1.Pod {
	ctrlTrue := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: job.Namespace,
			Labels:          map[string]string{"batch.kubernetes.io/job-name": job.Name},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &ctrlTrue}},
		},
		Spec:   job.Spec.Template.Spec,
		Status: status,
	}
}

// failingReclaimCalls fails the Get, List and Delete calls that fails picks
// with errReclaimTest, while armed is set.
func failingReclaimCalls(armed *bool, fails func(verb string, obj any, opts []client.ListOption) bool) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if *armed && fails("get", obj, nil) {
				return errReclaimTest
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if *armed && fails("list", list, opts) {
				return errReclaimTest
			}
			return c.List(ctx, list, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if *armed && fails("delete", obj, nil) {
				return errReclaimTest
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
}

// A read or a delete that fails says nothing about who uses the directory.
// The pass returns the error, the Model keeps its finalizer and no file is
// removed on a guess: no cleanup Job is created, and one that runs is left as
// it is.
func TestReclaimKeepsTheModelWhenAnAPICallFails(t *testing.T) {
	isJob := func(obj any) bool { _, ok := obj.(*batchv1.Job); return ok }
	cases := []struct {
		name string
		// extra objects next to the Model and the shared claim.
		extra func(model *inferencev1alpha1.Model) []client.Object
		// prepare runs after the Model is deleted, before the call fails.
		prepare func(t *testing.T, r *ModelReconciler)
		fails   func(verb string, obj any, opts []client.ListOption) bool
		// wantJobs is the number of cleanup Jobs after the failed pass.
		wantJobs int
		// local gives the Model a local source with the controller's copy on
		// disk, which must survive the failed pass; noClaim leaves the shared
		// claim out.
		local, noClaim bool
	}{
		{name: "listing the InferenceServices", fails: func(_ string, obj any, _ []client.ListOption) bool {
			_, ok := obj.(*inferencev1alpha1.InferenceServiceList)
			return ok
		}},
		{name: "listing the Models", fails: func(_ string, obj any, _ []client.ListOption) bool {
			_, ok := obj.(*inferencev1alpha1.ModelList)
			return ok
		}},
		{name: "listing the pods", fails: func(_ string, obj any, _ []client.ListOption) bool {
			_, ok := obj.(*corev1.PodList)
			return ok
		}},
		{
			// The list over every namespace, not the one of the Model's own
			// namespace that looks for users.
			name:    "listing the Models that share the controller's copy",
			local:   true,
			noClaim: true,
			fails: func(_ string, obj any, opts []client.ListOption) bool {
				lo := &client.ListOptions{}
				lo.ApplyOptions(opts)
				_, ok := obj.(*inferencev1alpha1.ModelList)
				return ok && lo.Namespace == ""
			},
		},
		{
			name:    "listing the services of a Model that shares the controller's copy",
			local:   true,
			noClaim: true,
			extra:   func(*inferencev1alpha1.Model) []client.Object { return []client.Object{reclaimTestDeletingSharer()} },
			fails: func(_ string, obj any, opts []client.ListOption) bool {
				lo := &client.ListOptions{}
				lo.ApplyOptions(opts)
				_, ok := obj.(*inferencev1alpha1.InferenceServiceList)
				return ok && lo.Namespace == "another-namespace"
			},
		},
		{
			name:    "listing the pods of a Model that shares the controller's copy",
			local:   true,
			noClaim: true,
			extra:   func(*inferencev1alpha1.Model) []client.Object { return []client.Object{reclaimTestDeletingSharer()} },
			fails: func(_ string, obj any, opts []client.ListOption) bool {
				lo := &client.ListOptions{}
				lo.ApplyOptions(opts)
				_, ok := obj.(*corev1.PodList)
				return ok && lo.Namespace == "another-namespace"
			},
		},
		{
			name: "listing the prefetch Jobs of a Model deleted with it",
			extra: func(*inferencev1alpha1.Model) []client.Object {
				twin := reclaimTestModel("twin", ReclaimPolicyDelete)
				twin.Finalizers = []string{ModelReclaimFinalizer}
				now := metav1.Now()
				twin.DeletionTimestamp = &now
				return []client.Object{twin}
			},
			fails: func(_ string, obj any, opts []client.ListOption) bool {
				_, ok := obj.(*batchv1.JobList)
				return ok && listSelects(opts, "twin")
			},
		},
		{name: "reading the claim", fails: func(_ string, obj any, _ []client.ListOption) bool {
			_, ok := obj.(*corev1.PersistentVolumeClaim)
			return ok
		}},
		{name: "listing the prefetch Jobs", fails: func(_ string, obj any, opts []client.ListOption) bool {
			_, ok := obj.(*batchv1.JobList)
			return ok && listSelects(opts, "model-prefetch")
		}},
		{name: "reading the cleanup Job", fails: func(verb string, obj any, _ []client.ListOption) bool {
			return verb == "get" && isJob(obj)
		}},
		{
			name: "reading the cleanup Job while a service uses the directory",
			extra: func(*inferencev1alpha1.Model) []client.Object {
				return []client.Object{reclaimTestService("svc", "m")}
			},
			fails: func(verb string, obj any, _ []client.ListOption) bool { return verb == "get" && isJob(obj) },
		},
		{
			name: "stopping the cleanup Job when a user appears",
			prepare: func(t *testing.T, r *ModelReconciler) {
				reclaimPass(t, r)
				if err := r.Create(context.Background(), reclaimTestService("late", "m")); err != nil {
					t.Fatal(err)
				}
			},
			fails:    func(verb string, obj any, _ []client.ListOption) bool { return verb == "delete" && isJob(obj) },
			wantJobs: 1,
		},
		{
			name: "stopping the Model's prefetch Job",
			extra: func(model *inferencev1alpha1.Model) []client.Object {
				return []client.Object{reclaimTestPrefetchJob(model, "m-prefetch", true)}
			},
			fails: func(verb string, obj any, _ []client.ListOption) bool { return verb == "delete" && isJob(obj) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			armed := false
			funcs := failingReclaimCalls(&armed, tc.fails)
			model := reclaimTestModel("m", ReclaimPolicyDelete)
			if tc.local {
				model = reclaimTestLocalModel("m", reclaimTestNS)
			}
			objs := []client.Object{model}
			if !tc.noClaim {
				objs = append(objs, reclaimTestClaim())
			}
			if tc.extra != nil {
				objs = append(objs, tc.extra(model)...)
			}
			r, _ := reclaimFixtureWith(t, funcs, objs...)
			copyDir := ""
			if tc.local {
				copyDir = reclaimTestControllerCopy(t, r)
			}
			ctx := context.Background()
			deleteReclaimModel(t, r)
			if tc.prepare != nil {
				tc.prepare(t, r)
			}
			held := &inferencev1alpha1.Model{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(model), held); err != nil {
				t.Fatal(err)
			}

			armed = true
			handled, _, err := r.reconcileReclaim(ctx, held)
			armed = false

			if !handled || !errors.Is(err, errReclaimTest) {
				t.Fatalf("handled=%v err=%v, want the pass to return the API error", handled, err)
			}
			if !reclaimModelExists(t, r) {
				t.Fatalf("the Model was released on a failed API call")
			}
			jobs := reclaimJobs(t, r)
			if len(jobs) != tc.wantJobs {
				t.Fatalf("cleanup Jobs = %d, want %d", len(jobs), tc.wantJobs)
			}
			for i := range jobs {
				if jobs[i].DeletionTimestamp != nil {
					t.Errorf("cleanup Job %s is being deleted after a failed pass", jobs[i].Name)
				}
			}
			if copyDir != "" {
				if _, err := os.Stat(copyDir); err != nil {
					t.Errorf("the controller's copy was removed on a failed API call: %v", err)
				}
			}
		})
	}
}

// A prefetch Job of the Model that is on its way out, with no pod left to
// count as a user, still holds the removal: its downloader may not have
// stopped. The Model waits on it by name and is released at the deadline. A
// prefetch Job with the Model's labels that the Model does not own is not
// touched.
func TestReclaimWaitsForAPrefetchJobThatHasNotStopped(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	own := reclaimTestPrefetchJob(model, "m-prefetch", true)
	foreign := reclaimTestPrefetchJob(model, "someone-elses", false)
	r, recorder := reclaimFixture(t, model, own, foreign, reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)

	// The second pass finds the Job already being deleted.
	for pass := 1; pass <= 2; pass++ {
		_, result, _ := reclaimPass(t, r)
		if !reclaimModelExists(t, r) || result.RequeueAfter <= 0 {
			t.Fatalf("pass %d: exists=%v requeue=%v, want the Model held with a wait", pass, reclaimModelExists(t, r), result.RequeueAfter)
		}
		if n := len(reclaimJobs(t, r)); n != 0 {
			t.Fatalf("pass %d: %d cleanup Jobs while the prefetch Job has not gone", pass, n)
		}
		if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "prefetch Job m-prefetch has not stopped") {
			t.Errorf("pass %d: no waiting event naming the prefetch Job; events: %q", pass, evts)
		}
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(own), own); err != nil || own.DeletionTimestamp == nil {
		t.Errorf("the Model's prefetch Job was not deleted: err=%v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(foreign), foreign); err != nil || foreign.DeletionTimestamp != nil {
		t.Errorf("a prefetch Job the Model does not own was touched: err=%v deletionTimestamp=%v", err, foreign.DeletionTimestamp)
	}

	r.ModelReclaimTimeout = time.Nanosecond
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model is still held past the deadline by its own prefetch Job")
	}
	if evts := drainEvents(recorder); !eventWith(evts, corev1.EventTypeWarning, ReasonModelCacheLeftBehind, reclaimTestDir, "m-prefetch has not stopped") {
		t.Errorf("the left-behind event does not name the prefetch Job; events: %q", evts)
	}
}

// The API server says the cleanup Job exists although the read before the
// create did not see it: the Job is this Model's own, created a moment ago.
// That is a Job to wait for, not a foreign Job in the way.
func TestReclaimOwnJobNotYetVisibleIsWaitedFor(t *testing.T) {
	funcs := interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if err := c.Create(ctx, obj, opts...); err != nil {
			return err
		}
		if _, ok := obj.(*batchv1.Job); ok {
			return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName())
		}
		return nil
	}}
	r, recorder := reclaimFixtureWith(t, funcs, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	deleteReclaimModel(t, r)
	_, result, _ := reclaimPass(t, r)
	if !reclaimModelExists(t, r) || result.RequeueAfter <= 0 {
		t.Fatalf("exists=%v requeue=%v, want the Model held while its own Job runs", reclaimModelExists(t, r), result.RequeueAfter)
	}
	if n := len(reclaimJobs(t, r)); n != 1 {
		t.Fatalf("cleanup Jobs = %d, want 1", n)
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheReclaimWaiting, "created") || eventWith(evts, ReasonModelCacheLeftBehind) {
		t.Errorf("want a waiting event for the Model's own Job and nothing left behind; events: %q", evts)
	}
}

// What holds or ended the cleanup pod reaches the event: a container that
// cannot start, a pod that cannot be scheduled, and a container that died
// without a termination message.
func TestReclaimEventSaysWhatHappenedToTheCleanupPod(t *testing.T) {
	cases := []struct {
		name   string
		status corev1.PodStatus
		failed bool
		want   string
	}{
		{
			name: "the image cannot be pulled",
			status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: reclaimContainer, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "back-off pulling the image"},
			}}}},
			want: "ImagePullBackOff back-off pulling the image",
		},
		{
			name: "the pod cannot be scheduled",
			status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available",
			}}},
			want: "Unschedulable 0/3 nodes are available",
		},
		{
			name: "the container died without a message",
			status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: reclaimContainer, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"},
			}}}},
			failed: true,
			want:   "its pod exited 137 (OOMKilled)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
			deleteReclaimModel(t, r)
			reclaimPass(t, r)
			jobs := reclaimJobs(t, r)
			if len(jobs) != 1 {
				t.Fatalf("cleanup Jobs = %d, want 1", len(jobs))
			}
			if err := r.Create(context.Background(), reclaimJobPod(&jobs[0], tc.status)); err != nil {
				t.Fatal(err)
			}
			if tc.failed {
				finishReclaimJob(t, r, &jobs[0], batchv1.JobFailed)
			}
			drainEvents(recorder)

			reclaimPass(t, r)
			evts := drainEvents(recorder)
			if tc.failed {
				if reclaimModelExists(t, r) || !eventWith(evts, ReasonModelCacheLeftBehind, reclaimTestDir, tc.want) {
					t.Errorf("exists=%v, want the Model released with %q in the left-behind event; events: %q", reclaimModelExists(t, r), tc.want, evts)
				}
				return
			}
			if !reclaimModelExists(t, r) || !eventWith(evts, ReasonModelCacheReclaimWaiting, "has not finished", tc.want) {
				t.Errorf("exists=%v, want the Model held with %q in the waiting event; events: %q", reclaimModelExists(t, r), tc.want, evts)
			}
		})
	}
}

// The cleanup pod's state is only a detail for the event. When it cannot be
// read the Model goes on waiting for its Job, and the event says so.
func TestReclaimGoesOnWhenTheCleanupPodCannotBeRead(t *testing.T) {
	funcs := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*corev1.PodList); ok && listSelects(opts, "batch.kubernetes.io/job-name") {
			return errReclaimTest
		}
		return c.List(ctx, list, opts...)
	}}
	r, recorder := reclaimFixtureWith(t, funcs, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	drainEvents(recorder)

	_, result, _ := reclaimPass(t, r)
	if !reclaimModelExists(t, r) || result.RequeueAfter <= 0 {
		t.Fatalf("exists=%v requeue=%v, want the Model held with a wait", reclaimModelExists(t, r), result.RequeueAfter)
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "has not finished", "its pod could not be read") {
		t.Errorf("the waiting event does not say the pod could not be read; events: %q", evts)
	}
}

// A prefetch must not start on a guess either: when the cleanup Jobs cannot
// be listed, the check for a writer fails and no blocker is reported as none.
func TestActiveStagerFailsWhenReclaimJobsCannotBeListed(t *testing.T) {
	funcs := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*batchv1.JobList); ok && listSelects(opts, reclaimComponent) {
			return errReclaimTest
		}
		return c.List(ctx, list, opts...)
	}}
	r, _ := reclaimFixtureWith(t, funcs, reclaimTestClaim())
	spec := &corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "model-downloader", Env: []corev1.EnvVar{{Name: "CACHE_DIR", Value: reclaimTestDir}}}},
		Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ModelCachePVCName},
		}}},
	}
	blocker, err := r.activeStager(context.Background(), reclaimTestNS, spec)
	if !errors.Is(err, errReclaimTest) || !strings.Contains(err.Error(), "listing reclaim jobs") || blocker != "" {
		t.Errorf("blocker = %q, err = %v; want the list error", blocker, err)
	}
}

// A cleanup Job is only created with the Model as its owner: an unowned Job
// would never be collected, and the next pass would take it for a foreign Job
// in the way. When the owner cannot be set, the pass fails and creates nothing.
func TestReclaimCreatesNoJobItCannotOwn(t *testing.T) {
	r, _ := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)
	held := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, types.NamespacedName{Name: "m", Namespace: reclaimTestNS}, held); err != nil {
		t.Fatal(err)
	}
	// A scheme that does not know the Model kind cannot build the owner reference.
	r.Scheme = runtime.NewScheme()
	if handled, _, err := r.reconcileReclaim(ctx, held); !handled || err == nil {
		t.Fatalf("handled=%v err=%v, want the pass to fail", handled, err)
	}
	if n := len(reclaimJobs(t, r)); n != 0 || !reclaimModelExists(t, r) {
		t.Errorf("cleanup Jobs = %d, Model exists = %v; want no Job and the Model held", n, reclaimModelExists(t, r))
	}
}

const reclaimTestLocalSource = "file:///mnt/models/model.gguf"

// reclaimTestLocalKey is the cache key of reclaimTestLocalSource.
var reclaimTestLocalKey = cachekey.Compute(reclaimTestLocalSource)

// reclaimTestLocalModel is a Model with reclaimPolicy Delete whose source is a
// local file, with the status the controller writes after copying it.
func reclaimTestLocalModel(name, namespace string) *inferencev1alpha1.Model {
	model := reclaimTestModel(name, ReclaimPolicyDelete)
	model.Namespace = namespace
	model.Spec.Source = reclaimTestLocalSource
	model.Status.CacheKey = reclaimTestLocalKey
	return model
}

// reclaimTestDeletingSharer is a Model in another namespace with the same local
// source that is itself being deleted with reclaimPolicy Delete.
func reclaimTestDeletingSharer() *inferencev1alpha1.Model {
	sharer := reclaimTestLocalModel("theirs", "another-namespace")
	sharer.Finalizers = []string{ModelReclaimFinalizer}
	now := metav1.Now()
	sharer.DeletionTimestamp = &now
	return sharer
}

// reclaimTestControllerCopy points the reconciler's cache path at a temporary
// directory and puts the controller's copy of reclaimTestLocalSource there,
// as copying the source does. It returns the copy's directory.
func reclaimTestControllerCopy(t *testing.T, r *ModelReconciler) string {
	t.Helper()
	r.StoragePath = t.TempDir()
	dir := filepath.Join(r.StoragePath, reclaimTestLocalKey)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model.gguf"), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The controller copies a local source into its own cache volume, under the
// default install the chart's shared cache claim. Delete removes that copy as
// well: with no claim in the namespace it is all there is, and the event says
// it is gone.
func TestReclaimRemovesTheControllersCopyOfALocalSource(t *testing.T) {
	// Another source is another directory, and it stays.
	r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS))
	copyDir := reclaimTestControllerCopy(t, r)
	other := filepath.Join(r.StoragePath, reclaimTestKey)
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 0 {
		t.Fatalf("model exists=%v, cleanup Jobs=%d; want released with no Job", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
	}
	if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
		t.Errorf("the controller's copy %s is still there (stat error: %v)", copyDir, err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("the directory of another source was removed: %v", err)
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheReclaimed, "the controller's copy "+copyDir) || eventWith(evts, ReasonModelCacheLeftBehind) {
		t.Errorf("want one event saying the controller's copy is gone; events: %q", evts)
	}
	// The removal let go of the copy's lock: a Model created with this source
	// later can copy it again.
	lock := r.localCopyLock(reclaimTestLocalKey)
	if !lock.TryRLock() {
		t.Fatalf("the reclaim still holds the lock of the copy it removed")
	}
	lock.RUnlock()
}

// Where the controller's copy is: under --model-cache-path, which defaults
// like the copy itself does, in the directory of the source's key. A source
// that is not local, and a metal Model, have none.
func TestReclaimControllerCopyDir(t *testing.T) {
	local := reclaimTestLocalModel("m", reclaimTestNS)
	if got, want := (&ModelReconciler{}).controllerCopyDir(local), filepath.Join(DefaultModelCachePath, reclaimTestLocalKey); got != want {
		t.Errorf("with no cache path set: %q, want %q", got, want)
	}
	if got, want := (&ModelReconciler{StoragePath: "/cache"}).controllerCopyDir(local), filepath.Join("/cache", reclaimTestLocalKey); got != want {
		t.Errorf("with --model-cache-path=/cache: %q, want %q", got, want)
	}
	// The status key is not what names the directory.
	local.Status.CacheKey = reclaimTestKey
	if got, want := (&ModelReconciler{StoragePath: "/cache"}).controllerCopyDir(local), filepath.Join("/cache", reclaimTestLocalKey); got != want {
		t.Errorf("with another key in the status: %q, want %q", got, want)
	}
	metal := reclaimTestLocalModel("m", reclaimTestNS)
	metal.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}
	for name, model := range map[string]*inferencev1alpha1.Model{"remote": reclaimTestModel("m", ReclaimPolicyDelete), "metal": metal} {
		if got := (&ModelReconciler{StoragePath: "/cache"}).controllerCopyDir(model); got != "" {
			t.Errorf("%s: %q, want no copy", name, got)
		}
	}
}

// A local source the controller never copied (a Model deleted before its first
// copy) has nothing to remove and nothing to report.
func TestReclaimOfALocalSourceWithoutACopyReportsNothing(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS))
	r.StoragePath = t.TempDir()
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model was held with nothing to remove")
	}
	if evts := drainEvents(recorder); len(evts) != 0 {
		t.Errorf("no copy holds nothing to report, got events: %q", evts)
	}
}

// With the shared cache claim in the namespace, a local source is in two
// places: the copy a serving pod made on the claim, which a cleanup Job
// removes, and the controller's own. The controller's copy goes first, in the
// pass that creates the Job, and is reported at once; the release then
// reports the claim's directory.
func TestReclaimOfALocalSourceRemovesBothCopies(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS), reclaimTestClaim())
	copyDir := reclaimTestControllerCopy(t, r)
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	jobs := reclaimJobs(t, r)
	if len(jobs) != 1 {
		t.Fatalf("cleanup Jobs = %d, want one for the shared cache claim", len(jobs))
	}
	claimDir := "/models/" + reclaimTestLocalKey
	if got := jobs[0].Annotations[annotationReclaimPaths]; got != claimDir {
		t.Errorf("the cleanup Job removes %q, want %q", got, claimDir)
	}
	if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
		t.Errorf("the controller's copy %s is still there when the cleanup Job is created (stat error: %v)", copyDir, err)
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimed, "the controller's copy "+copyDir) {
		t.Errorf("want the removal of the controller's copy reported in the pass that did it; events: %q", evts)
	}

	// The passes that wait for the Job have no copy left to report.
	reclaimPass(t, r)
	if evts := drainEvents(recorder); eventWith(evts, "the controller's copy") {
		t.Errorf("the controller's copy was reported a second time; events: %q", evts)
	}

	finishReclaimJob(t, r, &jobs[0], batchv1.JobComplete)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model was not released after its cleanup Job finished")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheReclaimed, claimDir+" on claim "+ModelCachePVCName) || eventWith(evts, ReasonModelCacheLeftBehind) {
		t.Errorf("want one reclaimed event naming the claim's directory; events: %q", evts)
	}
}

// In the operator's own namespace the controller's cache volume is the
// namespace's shared cache claim: the controller's copy is the directory the
// serving pods read. So it waits like the claim's directory does, with or
// without a claim to clean, and at the deadline it is left where it is, named
// in the event with what uses it.
func TestReclaimKeepsTheControllersCopyWhileAServiceUsesTheModel(t *testing.T) {
	for name, objs := range map[string][]client.Object{
		"with the shared claim": {reclaimTestClaim()},
		"with no claim":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			service := reclaimTestService("svc", "m")
			r, recorder := reclaimFixture(t, append(objs, reclaimTestLocalModel("m", reclaimTestNS), service)...)
			copyDir := reclaimTestControllerCopy(t, r)
			ctx := context.Background()
			deleteReclaimModel(t, r)

			reclaimPass(t, r)
			if !reclaimModelExists(t, r) || len(reclaimJobs(t, r)) != 0 {
				t.Fatalf("model exists=%v, cleanup Jobs=%d; want the Model held with no Job", reclaimModelExists(t, r), len(reclaimJobs(t, r)))
			}
			if _, err := os.Stat(filepath.Join(copyDir, "model.gguf")); err != nil {
				t.Fatalf("the controller's copy was removed under a service that uses the Model: %v", err)
			}
			if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "InferenceService svc") {
				t.Errorf("no waiting event naming the service; events: %q", evts)
			}

			// At the deadline the Model goes and the files stay.
			r.ModelReclaimTimeout = time.Nanosecond
			reclaimPass(t, r)
			if reclaimModelExists(t, r) {
				t.Fatalf("the Model was held past the deadline")
			}
			if _, err := os.Stat(filepath.Join(copyDir, "model.gguf")); err != nil {
				t.Fatalf("the controller's copy was removed at the deadline under a service that uses the Model: %v", err)
			}
			evts := drainEvents(recorder)
			if !eventWith(evts, ReasonModelCacheLeftBehind, "the controller's copy "+copyDir+" (still used by InferenceService svc)") {
				t.Errorf("want a left-behind event naming the copy and the service; events: %q", evts)
			}
			if eventWith(evts, ReasonModelCacheReclaimed) {
				t.Errorf("nothing was removed; events: %q", evts)
			}

			// The same Model again, with the service gone: now the copy goes.
			if err := r.Delete(ctx, service); err != nil {
				t.Fatal(err)
			}
			r.ModelReclaimTimeout = 0
			if err := r.Create(ctx, reclaimTestLocalModel("m", reclaimTestNS)); err != nil {
				t.Fatal(err)
			}
			deleteReclaimModel(t, r)
			reclaimPass(t, r)
			if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
				t.Errorf("the controller's copy %s is still there with no user left (stat error: %v)", copyDir, err)
			}
		})
	}
}

// The controller's copy is keyed by the source alone, so a Model in any
// namespace with the same local source shares it. It is kept while such a
// Model exists, and the event says which one, without the `cache clear` hint
// that is about cache claims. A sharer that is itself being deleted with
// reclaimPolicy Delete keeps nothing, and neither does a metal Model, which
// serves the path in place.
func TestReclaimKeepsTheControllersCopyAnotherModelUses(t *testing.T) {
	sharer := reclaimTestLocalModel("sharer", "another-namespace")
	sharer.Spec.ReclaimPolicy = ReclaimPolicyRetain
	metal := reclaimTestLocalModel("metal", "another-namespace")
	metal.Spec.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}
	leaving := reclaimTestLocalModel("leaving", "another-namespace")
	leaving.Finalizers = []string{ModelReclaimFinalizer}
	r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS), sharer, metal, leaving)
	copyDir := reclaimTestControllerCopy(t, r)
	ctx := context.Background()
	if err := r.Delete(ctx, leaving); err != nil {
		t.Fatal(err)
	}
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model was held: nothing in its namespace waits on the controller's copy")
	}
	if _, err := os.Stat(copyDir); err != nil {
		t.Fatalf("the controller's copy was removed while Model sharer uses it: %v", err)
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheLeftBehind, "the controller's copy "+copyDir, "Model sharer in namespace another-namespace") {
		t.Errorf("want a left-behind event naming the copy and the sharer; events: %q", evts)
	}
	for _, not := range []string{"Model metal", "Model leaving", "cache clear", ReasonModelCacheReclaimed} {
		if eventWith(evts, not) {
			t.Errorf("the event should not carry %q; events: %q", not, evts)
		}
	}

	// With the sharer gone, the next Model deleted with Delete removes it.
	if err := r.Delete(ctx, sharer); err != nil {
		t.Fatal(err)
	}
	last := reclaimTestLocalModel("m", reclaimTestNS)
	if err := r.Create(ctx, last); err != nil {
		t.Fatal(err)
	}
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
		t.Errorf("the controller's copy %s is still there with no live sharer (stat error: %v)", copyDir, err)
	}
}

// A copy the controller cannot remove does not hold the Model: it is released
// and the Warning names the copy and the error. With a directory left on a
// claim as well, the one event carries both and the `cache clear` hint.
func TestReclaimReportsAControllersCopyItCannotRemove(t *testing.T) {
	// A cache path that is a file, not a directory: nothing under it can be
	// read or removed, whoever runs the test.
	brokenRoot := func(t *testing.T, r *ModelReconciler) string {
		t.Helper()
		root := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(root, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		r.StoragePath = root
		return filepath.Join(root, reclaimTestLocalKey)
	}

	r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS))
	copyDir := brokenRoot(t, r)
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("a copy that cannot be removed held the Model")
	}
	evts := drainEvents(recorder)
	if !eventWith(evts, ReasonModelCacheLeftBehind, "the controller's copy "+copyDir, "the controller could not remove it") {
		t.Errorf("want a left-behind event naming the copy and the failure; events: %q", evts)
	}
	if eventWith(evts, "cache clear") || eventWith(evts, ReasonModelCacheReclaimed) {
		t.Errorf("only the controller's copy was left, on no claim; events: %q", evts)
	}

	// A service keeps the claim's directory until the deadline as well.
	r, recorder = reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS), reclaimTestClaim(), reclaimTestService("svc", "m"))
	r.ModelReclaimTimeout = time.Nanosecond
	copyDir = brokenRoot(t, r)
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	if reclaimModelExists(t, r) {
		t.Fatalf("the Model was held past the deadline")
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheLeftBehind, "InferenceService svc", "cache clear --orphaned",
		"Also left: the controller's copy "+copyDir) {
		t.Errorf("want one left-behind event with the claim's directory, the hint and the controller's copy; events: %q", evts)
	}
}

// Two Models with the same source and reclaimPolicy Delete, deleted together,
// do not wait on each other until the deadline: neither is a user of the
// directory, so the first reclaim to run removes it. What the other Model
// still waits on is counted, though: a service or a pod of either reads the
// one directory.
func TestReclaimTwoDeleteModelsWithTheSameSource(t *testing.T) {
	twin := reclaimTestModel("twin", ReclaimPolicyDelete)
	twin.Finalizers = []string{ModelReclaimFinalizer}
	twinPod := reclaimTestPod("twin-svc-abcde", ModelCachePVCName, corev1.PodRunning)
	twinPod.Labels["inference.llmkube.dev/model"] = "twin"
	twinService := reclaimTestService("twin-svc", "twin")
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), twin, twinPod, twinService, reclaimTestClaim())
	ctx := context.Background()
	deleteReclaimModel(t, r)

	// The twin is live: it is a user like any sharing Model.
	reclaimPass(t, r)
	if evts := drainEvents(recorder); len(reclaimJobs(t, r)) != 0 || !eventWith(evts, ReasonModelCacheReclaimWaiting, "still used by Model twin") {
		t.Fatalf("a live Model with the same source did not keep the directory; events: %q", evts)
	}

	// Deleted too, the twin itself no longer counts, but its service and its
	// pod do, named with the Model they belong to.
	if err := r.Delete(ctx, twin); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	evts := drainEvents(recorder)
	if len(reclaimJobs(t, r)) != 0 {
		t.Fatalf("the directory was removed under the other Model's service and pod")
	}
	if !eventWith(evts, ReasonModelCacheReclaimWaiting, "InferenceService twin-svc of Model twin", "Pod twin-svc-abcde of Model twin") {
		t.Errorf("the waiting event should name the twin's service and pod; events: %q", evts)
	}
	if eventWith(evts, "by Model twin") || eventWith(evts, ", Model twin") {
		t.Errorf("a Model being deleted with Delete was counted as a user; events: %q", evts)
	}

	// With those gone, this Model's reclaim runs while the twin still exists.
	if err := r.Delete(ctx, twinService); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, twinPod); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 1 {
		t.Fatalf("cleanup Jobs = %d, want one: two Models deleted with Delete must not wait on each other", len(reclaimJobs(t, r)))
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(twin), twin); err != nil {
		t.Fatalf("the test's twin Model should still be held by its finalizer: %v", err)
	}

	// The twin's own pass is the same from its side: it does not wait on
	// "m", and its cleanup Job removes the same directory under its own name.
	if handled, _, err := r.reconcileReclaim(ctx, twin); !handled || err != nil {
		t.Fatalf("the twin's pass: handled=%v err=%v", handled, err)
	}
	jobs := reclaimJobs(t, r)
	if len(jobs) != 2 || jobs[0].Name == jobs[1].Name {
		t.Fatalf("cleanup Jobs = %d, want one of each Model", len(jobs))
	}
	for i := range jobs {
		if got := jobs[i].Annotations[annotationReclaimPaths]; got != reclaimTestDir {
			t.Errorf("cleanup Job %s removes %q, want %q", jobs[i].Name, got, reclaimTestDir)
		}
	}
	if evts := drainEvents(recorder); eventWith(evts, "Model m") {
		t.Errorf("the twin waits on the Model it is deleted with; events: %q", evts)
	}
}

// The other Model's prefetch may not have a pod yet. Its own reclaim stops
// it, but this Model's reclaim can run first, and a cleanup Job must not
// start under a downloader: the prefetch Job is a user until it has stopped.
func TestReclaimWaitsForThePrefetchOfAModelDeletedWithIt(t *testing.T) {
	twin := reclaimTestModel("twin", ReclaimPolicyDelete)
	twin.Finalizers = []string{ModelReclaimFinalizer}
	prefetch := reclaimTestPrefetchJob(twin, "twin-prefetch", true)
	r, recorder := reclaimFixture(t, reclaimTestModel("m", ReclaimPolicyDelete), twin, prefetch, reclaimTestClaim())
	ctx := context.Background()
	if err := r.Delete(ctx, twin); err != nil {
		t.Fatal(err)
	}
	deleteReclaimModel(t, r)

	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 0 {
		t.Fatalf("a cleanup Job was created while the other Model's prefetch Job has not stopped")
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheReclaimWaiting, "prefetch Job twin-prefetch of Model twin") {
		t.Errorf("the waiting event should name the other Model's prefetch Job; events: %q", evts)
	}
	// This Model does not stop a Job that is not its own.
	if err := r.Get(ctx, client.ObjectKeyFromObject(prefetch), prefetch); err != nil || prefetch.DeletionTimestamp != nil {
		t.Errorf("the other Model's prefetch Job was touched: err=%v deletionTimestamp=%v", err, prefetch.DeletionTimestamp)
	}

	prefetch.Finalizers = nil
	if err := r.Update(ctx, prefetch); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, prefetch); err != nil {
		t.Fatal(err)
	}
	reclaimPass(t, r)
	if len(reclaimJobs(t, r)) != 1 {
		t.Errorf("no cleanup Job after the other Model's prefetch Job is gone")
	}
}

// A Model being deleted with Delete that no longer carries the finalizer has
// had its reclaim: another finalizer, or a foreground deletion waiting for
// the cleanup Job, holds it. It is not reconciled any further, or its next
// pass would copy or prefetch the files back with no event.
func TestReconcileLeavesAReleasedDeleteModelAlone(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	model.Spec.Prefetch = true
	model.Status = inferencev1alpha1.ModelStatus{}
	model.Finalizers = []string{"foregroundDeletion"}
	r, recorder := reclaimFixture(t, model, reclaimTestClaim())
	ctx := context.Background()
	if err := r.Delete(ctx, model); err != nil {
		t.Fatal(err)
	}
	if handled, _, gone := reclaimPass(t, r); !handled || gone {
		t.Fatalf("handled=%v gone=%v, want the reclaim step to end the reconcile of a released Model", handled, gone)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "m", Namespace: reclaimTestNS}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(reclaimTestNS)); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Errorf("a released Model got %d Job(s): its files were on their way back", len(jobs.Items))
	}
	held := &inferencev1alpha1.Model{}
	if err := r.Get(ctx, types.NamespacedName{Name: "m", Namespace: reclaimTestNS}, held); err != nil {
		t.Fatal(err)
	}
	if held.Status.Phase != "" || len(held.Finalizers) != 1 {
		t.Errorf("a released Model was reconciled: phase %q, finalizers %v", held.Status.Phase, held.Finalizers)
	}
	if evts := drainEvents(recorder); len(evts) != 0 {
		t.Errorf("a released Model has nothing to report, got events: %q", evts)
	}
}

// Where the controller's cache volume is a namespace's shared cache claim,
// the controller's copy is the directory the serving pods of that namespace
// read. A Model there that is being deleted with Delete keeps nothing itself,
// but while its service or its pod is still there, a Model in another
// namespace with the same source must not remove the directory under them.
func TestReclaimKeepsTheControllersCopyUnderAnotherNamespacesService(t *testing.T) {
	const operatorNS = "llmkube-system"
	for _, user := range []string{"service", "pod"} {
		t.Run(user, func(t *testing.T) {
			theirs := reclaimTestLocalModel("theirs", operatorNS)
			theirs.Finalizers = []string{ModelReclaimFinalizer}
			var using client.Object
			want := "InferenceService their-svc in namespace " + operatorNS + " (of Model theirs)"
			if user == "service" {
				svc := reclaimTestService("their-svc", "theirs")
				svc.Namespace = operatorNS
				using = svc
			} else {
				pod := reclaimTestPod("their-svc-abcde", ModelCachePVCName, corev1.PodRunning)
				pod.Namespace = operatorNS
				pod.Labels["inference.llmkube.dev/model"] = "theirs"
				using = pod
				want = "Pod their-svc-abcde in namespace " + operatorNS + " (of Model theirs)"
			}
			// Their finished pod, their cleanup pod, a pod of another Model next
			// to them, and a service and a pod for the same Model name in a third
			// namespace use nothing.
			finished := reclaimTestPod("their-old-pod", ModelCachePVCName, corev1.PodSucceeded)
			finished.Namespace = operatorNS
			finished.Labels["inference.llmkube.dev/model"] = "theirs"
			cleanup := reclaimTestPod("their-reclaim-pod", ModelCachePVCName, corev1.PodRunning)
			cleanup.Namespace = operatorNS
			cleanup.Labels["inference.llmkube.dev/model"] = "theirs"
			cleanup.Labels["app.kubernetes.io/component"] = reclaimComponent
			unrelated := reclaimTestPod("unrelated-pod", ModelCachePVCName, corev1.PodRunning)
			unrelated.Namespace = operatorNS
			unrelated.Labels["inference.llmkube.dev/model"] = "some-other-model"
			elsewhereSvc := reclaimTestService("elsewhere-svc", "theirs")
			elsewhereSvc.Namespace = "third"
			elsewherePod := reclaimTestPod("elsewhere-pod", ModelCachePVCName, corev1.PodRunning)
			elsewherePod.Namespace = "third"
			elsewherePod.Labels["inference.llmkube.dev/model"] = "theirs"

			r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS), theirs, using, finished, cleanup, unrelated, elsewhereSvc, elsewherePod)
			copyDir := reclaimTestControllerCopy(t, r)
			ctx := context.Background()
			if err := r.Delete(ctx, theirs); err != nil {
				t.Fatal(err)
			}
			deleteReclaimModel(t, r)

			reclaimPass(t, r)
			if reclaimModelExists(t, r) {
				t.Fatalf("the Model was held: nothing in its own namespace uses its files")
			}
			if _, err := os.Stat(filepath.Join(copyDir, "model.gguf")); err != nil {
				t.Fatalf("the controller's copy was removed under the %s of a Model in another namespace: %v", user, err)
			}
			evts := drainEvents(recorder)
			if !eventWith(evts, ReasonModelCacheLeftBehind, "the controller's copy "+copyDir, want) {
				t.Errorf("want a left-behind event naming %q; events: %q", want, evts)
			}
			for _, not := range []string{"their-old-pod", "their-reclaim-pod", "unrelated-pod", "elsewhere", "Model theirs in namespace"} {
				if eventWith(evts, not) {
					t.Errorf("the event should not carry %q; events: %q", not, evts)
				}
			}

			// With that user gone, the next Model deleted with Delete removes it.
			if err := r.Delete(ctx, using); err != nil {
				t.Fatal(err)
			}
			if err := r.Create(ctx, reclaimTestLocalModel("m", reclaimTestNS)); err != nil {
				t.Fatal(err)
			}
			deleteReclaimModel(t, r)
			reclaimPass(t, r)
			if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
				t.Errorf("the controller's copy %s is still there with no user left (stat error: %v)", copyDir, err)
			}
		})
	}
}

// The copy of a local source and its removal exclude each other. While a
// reconcile reads or writes the copy for another Model with the same source,
// the reclaim leaves it and says so. While the reclaim holds the directory,
// the reconcile of a Model with that source waits, and then copies the source
// again instead of going Ready on a file that is being removed.
func TestReclaimAndTheLocalCopyExcludeEachOther(t *testing.T) {
	r, recorder := reclaimFixture(t, reclaimTestLocalModel("m", reclaimTestNS))
	copyDir := reclaimTestControllerCopy(t, r)
	lock := r.localCopyLock(reclaimTestLocalKey)
	lock.RLock()
	deleteReclaimModel(t, r)
	reclaimPass(t, r)
	lock.RUnlock()
	if reclaimModelExists(t, r) {
		t.Fatalf("a copy in use held the Model")
	}
	if _, err := os.Stat(filepath.Join(copyDir, "model.gguf")); err != nil {
		t.Fatalf("the controller's copy was removed while a reconcile was using it: %v", err)
	}
	if evts := drainEvents(recorder); !eventWith(evts, ReasonModelCacheLeftBehind, "the controller's copy "+copyDir, "the controller is using it for another Model") {
		t.Errorf("want a left-behind event saying the copy was in use; events: %q", evts)
	}
	// The lock is free again afterwards: the reclaim released it.
	if !lock.TryLock() {
		t.Fatalf("the reclaim did not release the copy's lock")
	}
	lock.Unlock()

	// The other direction, through Reconcile, with a real file to copy.
	hostDir := t.TempDir()
	hostFile := filepath.Join(hostDir, "model.gguf")
	if err := os.WriteFile(hostFile, []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	live := reclaimTestModel("live", ReclaimPolicyRetain)
	live.Spec.Source = hostFile
	live.Status = inferencev1alpha1.ModelStatus{}
	r, _ = reclaimFixture(t, live)
	r.StoragePath = t.TempDir()
	r.AllowedHostPathRoots = []string{hostDir}
	liveDir := filepath.Join(r.StoragePath, cachekey.Compute(hostFile))
	lock = r.localCopyLock(cachekey.Compute(hostFile))
	lock.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "live", Namespace: reclaimTestNS}})
		done <- err
	}()
	select {
	case err := <-done:
		lock.Unlock()
		t.Fatalf("Reconcile of a local source finished while its copy's directory was held for removal (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Stat(liveDir); !os.IsNotExist(err) {
		t.Errorf("the copy was started while its directory was held for removal (stat error: %v)", err)
	}
	lock.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("Reconcile did not finish after the directory was released")
	}
	entries, err := os.ReadDir(liveDir)
	if err != nil || len(entries) == 0 {
		t.Errorf("the source was not copied once the directory was released: entries=%d err=%v", len(entries), err)
	}
}

// A cleanup pod whose Job is gone (a Job deleted mid-run) still removes the
// directory: a prefetch into it waits for the pod, as it waits for a prefetch
// pod that outlived its Job. A cleanup pod that has finished, one on another
// claim and one that removes another directory block nothing.
func TestActiveStagerWaitsForAReclaimPodWithoutItsJob(t *testing.T) {
	model := reclaimTestModel("m", ReclaimPolicyDelete)
	r, _ := reclaimFixture(t, model, reclaimTestClaim())
	ctx := context.Background()
	otherDir := "/models/" + cachekey.Compute("https://example.com/other.gguf")
	orphan := func(name, claim, dir string, phase corev1.PodPhase) *corev1.Pod {
		job := r.buildReclaimJob(model, reclaimTarget{claim: claim, paths: []string{dir}}, time.Minute)
		pod := &corev1.Pod{ObjectMeta: job.Spec.Template.ObjectMeta, Spec: job.Spec.Template.Spec, Status: corev1.PodStatus{Phase: phase}}
		pod.Name, pod.Namespace = name, reclaimTestNS
		pod.Labels["batch.kubernetes.io/job-name"] = job.Name
		return pod
	}
	for _, pod := range []*corev1.Pod{
		orphan("finished", ModelCachePVCName, reclaimTestDir, corev1.PodSucceeded),
		orphan("failed", ModelCachePVCName, reclaimTestDir, corev1.PodFailed),
		orphan("another-claim", "another-claim", reclaimTestDir, corev1.PodRunning),
		orphan("another-directory", ModelCachePVCName, otherDir, corev1.PodRunning),
	} {
		if err := r.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	spec := &corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "model-downloader", Env: []corev1.EnvVar{{Name: "CACHE_DIR", Value: reclaimTestDir}}}},
		Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ModelCachePVCName},
		}}},
	}
	if blocker, err := r.activeStager(ctx, reclaimTestNS, spec); err != nil || blocker != "" {
		t.Fatalf("blocker = %q, err = %v; want none from pods that do not remove this directory now", blocker, err)
	}

	running := orphan("still-removing", ModelCachePVCName, reclaimTestDir, corev1.PodRunning)
	if err := r.Create(ctx, running); err != nil {
		t.Fatal(err)
	}
	blocker, err := r.activeStager(ctx, reclaimTestNS, spec)
	if err != nil || !strings.Contains(blocker, `reclaim pod "still-removing"`) || !strings.Contains(blocker, reclaimJobName(model, ModelCachePVCName)) {
		t.Errorf("blocker = %q, err = %v; want the cleanup pod and its Job named", blocker, err)
	}
}

// As for the cleanup Jobs: when the cleanup pods cannot be listed, the check
// for a writer fails.
func TestActiveStagerFailsWhenReclaimPodsCannotBeListed(t *testing.T) {
	funcs := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*corev1.PodList); ok && listSelects(opts, reclaimComponent) {
			return errReclaimTest
		}
		return c.List(ctx, list, opts...)
	}}
	r, _ := reclaimFixtureWith(t, funcs, reclaimTestClaim())
	spec := &corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "model-downloader", Env: []corev1.EnvVar{{Name: "CACHE_DIR", Value: reclaimTestDir}}}},
		Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: ModelCachePVCName},
		}}},
	}
	blocker, err := r.activeStager(context.Background(), reclaimTestNS, spec)
	if !errors.Is(err, errReclaimTest) || !strings.Contains(err.Error(), "listing reclaim pods") || blocker != "" {
		t.Errorf("blocker = %q, err = %v; want the list error", blocker, err)
	}
}
