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

// Each of the three fields that resolve to a Model keeps its directory.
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
// exists, also while it is itself being deleted.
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
		"file":  func(m *inferencev1alpha1.Model) { m.Spec.Source = "file:///mnt/models/model.gguf" },
		"path":  func(m *inferencev1alpha1.Model) { m.Spec.Source = "/mnt/models/model.gguf" },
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
			funcs := interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if armed && tc.fails("get", obj, nil) {
						return errReclaimTest
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if armed && tc.fails("list", list, opts) {
						return errReclaimTest
					}
					return c.List(ctx, list, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if armed && tc.fails("delete", obj, nil) {
						return errReclaimTest
					}
					return c.Delete(ctx, obj, opts...)
				},
			}
			model := reclaimTestModel("m", ReclaimPolicyDelete)
			objs := []client.Object{model, reclaimTestClaim()}
			if tc.extra != nil {
				objs = append(objs, tc.extra(model)...)
			}
			r, _ := reclaimFixtureWith(t, funcs, objs...)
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
