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
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/metrics"
	"github.com/defilantech/llmkube/pkg/cachekey"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

const (
	sweepNS         = "team"
	sweepGrace      = 24 * time.Hour
	sweepLiveSource = "hf://org/live"
	sweepModelLabel = "inference.llmkube.dev/model"
)

var (
	sweepStart = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	// sweepLive is the cache key of the Model sweepModel builds from
	// sweepLiveSource; sweepGone and sweepOther are keys of no Model.
	sweepLive  = cachekey.Compute(sweepLiveSource)
	sweepGone  = cachekey.Compute("hf://org/gone")
	sweepOther = cachekey.Compute("hf://org/other")
)

func sweepClaimObj(namespace, name string, modes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, UID: types.UID("uid-" + namespace + "-" + name),
			Labels: map[string]string{labelComponent: "model-cache"},
		},
		Spec:   corev1.PersistentVolumeClaimSpec{AccessModes: modes},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

func sweepModel(name, source string) *inferencev1alpha1.Model {
	return &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: name},
		Spec:       inferencev1alpha1.ModelSpec{Source: source, Files: []string{"a.gguf"}},
	}
}

// sweepClock is the annotations of a claim the sweep looked at at sweepStart
// and recorded raw on.
func sweepClock(raw string) map[string]string {
	return map[string]string{AnnotationOrphanFirstSeen: raw, AnnotationOrphanLastLook: sweepStart.Format(time.RFC3339)}
}

func sweepPod(name, claim, node string, labels map[string]string, args ...string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			NodeName:   node,
			Containers: []corev1.Container{{Name: "c", Args: args}},
			Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// sweepHarness is a sweeper on a fake client whose Jobs do not run: listing
// is what the listing Job reports, and each removal Job is recorded in swept
// and answered by sweep.
type sweepHarness struct {
	*OrphanSweeper
	client   client.Client
	recorder *events.FakeRecorder
	clock    time.Time
	listing  []string
	more     bool
	listErr  error
	sweepErr error
	jobs     []*batchv1.Job
	swept    [][]string
	sweep    func(paths []string) string
}

func newSweepHarness(t *testing.T, objs ...client.Object) *sweepHarness {
	t.Helper()
	return newSweepHarnessWith(t, interceptor.Funcs{}, objs...)
}

// newSweepHarnessWith is newSweepHarness on a client whose calls go through
// funcs first.
func newSweepHarnessWith(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *sweepHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, batchv1.AddToScheme, inferencev1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&batchv1.Job{}, &corev1.Pod{}).
		WithIndex(&corev1.PersistentVolumeClaim{}, "metadata.name", func(o client.Object) []string { return []string{o.GetName()} }).
		WithInterceptorFuncs(funcs).
		WithObjects(objs...).Build()
	h := &sweepHarness{client: c, recorder: events.NewFakeRecorder(256), clock: sweepStart}
	h.sweep = func(paths []string) string {
		out := ""
		for _, p := range paths {
			out += "removed " + p + " 1024\n"
		}
		return out
	}
	h.OrphanSweeper = &OrphanSweeper{
		Client: c, Recorder: h.recorder, Log: logr.Discard(), GracePeriod: sweepGrace,
		now: func() time.Time { return h.clock },
		runJob: func(_ context.Context, job *batchv1.Job) (string, error) {
			h.jobs = append(h.jobs, job)
			if job.Labels[labelComponent] == orphanListComponent {
				if h.listErr != nil {
					return "", h.listErr
				}
				msg := cachekey.ListHeader + "\n" + strings.Join(h.listing, "\n")
				if h.more {
					msg += "\n" + cachekey.ListMore
				}
				return msg, nil
			}
			paths := strings.Split(job.Annotations[annotationReclaimPaths], ",")
			h.swept = append(h.swept, paths)
			return h.sweep(paths), h.sweepErr
		},
	}
	return h
}

// pass runs one sweep after moving the clock on by d.
func (h *sweepHarness) pass(d time.Duration) {
	h.clock = h.clock.Add(d)
	h.Sweep(context.Background())
}

func (h *sweepHarness) seen(t *testing.T, namespace, name string) map[string]string {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, pvc); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	if raw := pvc.Annotations[AnnotationOrphanFirstSeen]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &seen); err != nil {
			t.Fatalf("annotation %q: %v", raw, err)
		}
	}
	return seen
}

func (h *sweepHarness) events() []string {
	var out []string
	for {
		select {
		case e := <-h.recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func hasEvent(evs []string, parts ...string) bool {
	for _, e := range evs {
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

func TestOrphanSweepInterval(t *testing.T) {
	for grace, want := range map[time.Duration]time.Duration{
		time.Second:    time.Minute,
		2 * time.Hour:  30 * time.Minute,
		24 * time.Hour: time.Hour,
	} {
		if got := OrphanSweepInterval(grace); got != want {
			t.Errorf("OrphanSweepInterval(%s) = %s, want %s", grace, got, want)
		}
	}
}

// The sweep acts on the operator's claims, by label and the shared claim by
// name, and on no claim a service or a Model brings.
func TestOrphanSweepCacheClaims(t *testing.T) {
	unlabeledShared := sweepClaimObj("old", ModelCachePVCName)
	unlabeledShared.Labels = nil
	other := sweepClaimObj(sweepNS, "data")
	other.Labels = nil
	userOfService := sweepClaimObj(sweepNS, "users-own")
	userOfModel := sweepClaimObj(sweepNS, "models-own")
	deleting := sweepClaimObj(sweepNS, "going")
	now := metav1.NewTime(sweepStart)
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"kubernetes.io/pvc-protection"}

	svc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: "svc"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "m", ModelCache: &inferencev1alpha1.ModelCacheSpec{ClaimName: "users-own"},
		},
	}
	model := sweepModel("m", sweepLiveSource)
	model.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: "models-own"}

	h := newSweepHarness(t, sweepClaimObj(sweepNS, "svc-model-cache"), sweepClaimObj(sweepNS, ModelCachePVCName),
		unlabeledShared, other, userOfService, userOfModel, deleting, svc, model)
	claims, err := h.cacheClaims(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(claims))
	for _, c := range claims {
		got = append(got, c.Namespace+"/"+c.Name)
	}
	want := []string{"old/" + ModelCachePVCName, sweepNS + "/" + ModelCachePVCName, sweepNS + "/svc-model-cache"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("claims = %v, want %v", got, want)
	}
}

// An orphaned entry is recorded when first seen, kept through the grace
// period and removed after it; a referenced entry is never touched.
func TestOrphanSweepRemovesAfterGrace(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName), sweepModel("m", sweepLiveSource))
	h.listing = []string{sweepGone, sweepLive}
	counter := metrics.ModelCacheOrphanReclaimedBytesTotal.WithLabelValues(sweepNS, ModelCachePVCName)
	before := testutil.ToFloat64(counter)

	h.pass(0)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != 1 || seen[sweepGone] != sweepStart.Format(time.RFC3339) {
		t.Fatalf("first seen = %v, want %s at the start", seen, sweepGone)
	}
	if ev := h.events(); !hasEvent(ev, "Normal", ReasonOrphanCacheFound, sweepGone, "24h0m0s") || len(ev) != 1 {
		t.Errorf("events after the first pass = %v, want one %s", ev, ReasonOrphanCacheFound)
	}

	h.pass(sweepGrace - time.Minute)
	if len(h.swept) != 0 {
		t.Fatalf("removed %v before the grace period was over", h.swept)
	}
	if ev := h.events(); len(ev) != 0 {
		t.Errorf("events while waiting = %v, want none", ev)
	}

	h.pass(time.Minute)
	if want := [][]string{{"/models/" + sweepGone}}; !reflect.DeepEqual(h.swept, want) {
		t.Fatalf("removed = %v, want %v", h.swept, want)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Namespace: sweepNS, Name: ModelCachePVCName}, pvc); err != nil {
		t.Fatal(err)
	}
	if raw, there := pvc.Annotations[AnnotationOrphanFirstSeen]; there {
		t.Errorf("annotation after the removal = %q, want it gone", raw)
	}
	if ev := h.events(); !hasEvent(ev, "Normal", ReasonOrphanCacheReclaimed, sweepGone, "1Mi", ModelCachePVCName) {
		t.Errorf("events = %v, want %s with the key, the size and the claim", ev, ReasonOrphanCacheReclaimed)
	}
	if got := testutil.ToFloat64(counter) - before; got != 1024*1024 {
		t.Errorf("bytes reclaimed went up by %v, want %d", got, 1024*1024)
	}
}

// A restart does not start the grace period over, and the first pass after
// it removes nothing, however long an entry has been orphaned.
func TestOrphanSweepFirstPassOnlyRecords(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	longAgo := sweepStart.Add(-10 * sweepGrace).Format(time.RFC3339)
	pvc.Annotations = sweepClock(`{"` + sweepGone + `":"` + longAgo + `"}`)
	h := newSweepHarness(t, pvc)
	h.listing = []string{sweepGone}

	h.pass(0)
	if len(h.swept) != 0 {
		t.Fatalf("the first pass removed %v", h.swept)
	}
	if seen := h.seen(t, sweepNS, ModelCachePVCName); seen[sweepGone] != longAgo {
		t.Errorf("first seen = %v, want the time on the claim kept", seen)
	}
	if ev := h.events(); len(ev) != 0 {
		t.Errorf("events = %v, want none for an entry already recorded", ev)
	}
	h.pass(time.Minute)
	if len(h.swept) != 1 {
		t.Fatalf("the second pass removed %v, want the entry", h.swept)
	}
}

// An entry a Model references again loses its clock, and so does one that is
// no longer on the claim.
func TestOrphanSweepClockStartsOver(t *testing.T) {
	ctx := context.Background()
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepLive, sweepGone}
	h.pass(0)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != 2 {
		t.Fatalf("first seen = %v, want both entries", seen)
	}

	if err := h.client.Create(ctx, sweepModel("m", sweepLiveSource)); err != nil {
		t.Fatal(err)
	}
	h.listing = []string{sweepLive}
	h.pass(time.Hour)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != 0 {
		t.Fatalf("first seen = %v, want empty: one entry is referenced, the other gone", seen)
	}

	if err := h.client.Delete(ctx, sweepModel("m", sweepLiveSource)); err != nil {
		t.Fatal(err)
	}
	h.pass(sweepGrace)
	want := h.clock.Format(time.RFC3339)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); seen[sweepLive] != want {
		t.Errorf("first seen = %v, want %s at %s: the clock starts when it is orphaned again", seen, sweepLive, want)
	}
	if len(h.swept) != 0 {
		t.Errorf("removed %v, want nothing", h.swept)
	}
}

// modelListHook serves Model lists from Reader and calls after with how many
// namespaced ones it has served so far.
type modelListHook struct {
	client.Reader
	served int
	after  func(served int)
}

func (l *modelListHook) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := l.Reader.List(ctx, list, opts...)
	if _, ok := list.(*inferencev1alpha1.ModelList); ok && len(opts) > 0 {
		l.served++
		l.after(l.served)
	}
	return err
}

// A Model created between the listing and the removal keeps its entry.
func TestOrphanSweepRechecksBeforeRemoving(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepLive, sweepGone}
	h.pass(0)

	// A pass reads the namespace's Models once to decide what is orphaned and
	// once more right before the removal. The Model arrives in between.
	hook := &modelListHook{Reader: h.client}
	hook.after = func(served int) {
		if served == 1 {
			if err := h.client.Create(context.Background(), sweepModel("m", sweepLiveSource)); err != nil {
				t.Error(err)
			}
		}
	}
	h.APIReader = hook
	h.pass(sweepGrace)
	if hook.served != 2 {
		t.Fatalf("the pass read the Models %d times, want 2", hook.served)
	}
	if want := [][]string{{"/models/" + sweepGone}}; !reflect.DeepEqual(h.swept, want) {
		t.Fatalf("removed = %v, want only %v: the other entry has a Model again", h.swept, want)
	}
}

// A due entry is kept while a pod uses it: one that names the key, or one of
// a Model that is gone.
func TestOrphanSweepWaitsForPods(t *testing.T) {
	cases := map[string]struct {
		pod  *corev1.Pod
		want string
	}{
		"a pod that names the key": {
			pod:  sweepPod("reader", ModelCachePVCName, "", nil, "--model", "/models/"+sweepGone+"/a.gguf"),
			want: "Pod reader uses it",
		},
		"a pod of a deleted Model": {
			pod: sweepPod("svc-0", ModelCachePVCName, "", map[string]string{sweepModelLabel: "deleted"},
				"--model", "/models/"+sweepOther+"/a.gguf"),
			want: "Pod svc-0 of the deleted Model deleted still has the claim mounted",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName), tc.pod)
			h.listing = []string{sweepGone}
			h.pass(0)
			h.events()
			h.pass(sweepGrace)
			if len(h.swept) != 0 {
				t.Fatalf("removed %v under a pod", h.swept)
			}
			if ev := h.events(); !hasEvent(ev, "Normal", ReasonOrphanCacheWaiting, sweepGone, tc.want) {
				t.Errorf("events = %v, want %s: %s", ev, ReasonOrphanCacheWaiting, tc.want)
			}
			if seen := h.seen(t, sweepNS, ModelCachePVCName); seen[sweepGone] == "" {
				t.Errorf("first seen = %v, want the entry kept on the clock", seen)
			}

			if err := h.client.Delete(context.Background(), tc.pod); err != nil {
				t.Fatal(err)
			}
			h.pass(time.Minute)
			if len(h.swept) != 1 {
				t.Errorf("removed %v once the pod was gone, want the entry", h.swept)
			}
		})
	}
}

// A pod that carries the key in an init container's command or in an
// environment variable uses the entry as well.
func TestPodNames(t *testing.T) {
	inInit := corev1.PodSpec{InitContainers: []corev1.Container{{Command: []string{"sh", "-c", "ls /models/" + sweepGone}}}}
	inEnv := corev1.PodSpec{Containers: []corev1.Container{{Env: []corev1.EnvVar{{Name: "MODEL_DIR", Value: "/models/" + sweepGone}}}}}
	none := corev1.PodSpec{Containers: []corev1.Container{{Args: []string{"/models/" + sweepOther}}}}
	if !podNames(&inInit, sweepGone) || !podNames(&inEnv, sweepGone) || podNames(&none, sweepGone) {
		t.Errorf("podNames: init %v, env %v, none %v; want true, true, false",
			podNames(&inInit, sweepGone), podNames(&inEnv, sweepGone), podNames(&none, sweepGone))
	}
}

// Pods that do not hold an entry: a stopped one, a live Model's, one that
// mounts another claim, a cleanup pod, the sweep's own.
func TestOrphanSweepIgnoresOtherPods(t *testing.T) {
	stopped := sweepPod("done", ModelCachePVCName, "", nil, "/models/"+sweepGone)
	stopped.Status.Phase = corev1.PodSucceeded
	live := sweepPod("live-0", ModelCachePVCName, "", map[string]string{sweepModelLabel: "m"}, "/models/"+sweepLive)
	elsewhere := sweepPod("elsewhere", "another-claim", "", nil, "/models/"+sweepGone)
	cleanup := sweepPod("cleanup", ModelCachePVCName, "", map[string]string{
		labelComponent: reclaimComponent, sweepModelLabel: "deleted",
	})
	own := sweepPod("own", ModelCachePVCName, "", map[string]string{labelOrphanSweep: "true"}, "/models/"+sweepGone)
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName), sweepModel("m", sweepLiveSource),
		stopped, live, elsewhere, cleanup, own)
	h.listing = []string{sweepGone, sweepLive}
	h.pass(0)
	h.pass(sweepGrace)
	if want := [][]string{{"/models/" + sweepGone}}; !reflect.DeepEqual(h.swept, want) {
		t.Errorf("removed = %v, want %v", h.swept, want)
	}
}

// What the Job could not remove stays on the clock with a Warning; what was
// already gone is forgotten without an event; what the pod did not report
// stays on the clock.
func TestOrphanSweepLeftBehindAndAbsent(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepGone, sweepOther, sweepLive}
	h.sweep = func([]string) string {
		return "left /models/" + sweepGone + "\nabsent /models/" + sweepOther + "\n"
	}
	h.pass(0)
	h.events()
	h.pass(sweepGrace)
	ev := h.events()
	if !hasEvent(ev, "Warning", ReasonOrphanCacheLeftBehind, sweepGone, "llmkube cache clear --orphaned -n "+sweepNS) {
		t.Errorf("events = %v, want a %s Warning for %s", ev, ReasonOrphanCacheLeftBehind, sweepGone)
	}
	if hasEvent(ev, sweepOther) || hasEvent(ev, ReasonOrphanCacheReclaimed) {
		t.Errorf("events = %v, want none for the absent entry and no removal", ev)
	}
	seen := h.seen(t, sweepNS, ModelCachePVCName)
	if len(seen) != 2 || seen[sweepGone] == "" || seen[sweepLive] == "" {
		t.Errorf("first seen = %v, want the left and the unreported entry", seen)
	}
}

// The controller's claim: a local-source Model of any namespace references
// its copy there, and the controller removes an orphaned entry itself, before
// any Job, and counts what it held.
func TestOrphanSweepControllerClaim(t *testing.T) {
	const operatorNS = "llmkube-system"
	const local = "/models/local-src/a.gguf"
	localKey := cachekey.Compute(local)
	localModel := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: "local"},
		Spec:       inferencev1alpha1.ModelSpec{Source: local},
	}
	h := newSweepHarness(t, sweepClaimObj(operatorNS, ModelCachePVCName), sweepClaimObj(sweepNS, ModelCachePVCName), localModel)
	root := t.TempDir()
	for _, key := range []string{localKey, sweepGone} {
		if err := os.MkdirAll(filepath.Join(root, key, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, size := range map[string]int{"a.gguf": 1000, "sub/b.bin": 24} {
		if err := os.WriteFile(filepath.Join(root, sweepGone, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.ControllerClaim = types.NamespacedName{Namespace: operatorNS, Name: ModelCachePVCName}
	h.ControllerCachePath = root
	h.listing = []string{localKey, sweepGone, sweepOther}
	h.sweep = func(paths []string) string {
		out := ""
		for _, p := range paths {
			out += "left " + p + "\n"
		}
		return out
	}
	counter := metrics.ModelCacheOrphanReclaimedBytesTotal.WithLabelValues(operatorNS, ModelCachePVCName)
	before := testutil.ToFloat64(counter)

	h.pass(0)
	for _, ns := range []string{operatorNS, sweepNS} {
		seen := h.seen(t, ns, ModelCachePVCName)
		if len(seen) != 2 || seen[sweepGone] == "" || seen[sweepOther] == "" {
			t.Fatalf("first seen on the claim of %s = %v, want the two entries no Model has: the third is a local Model's", ns, seen)
		}
	}
	h.events()

	h.pass(sweepGrace)
	if _, err := os.Lstat(filepath.Join(root, sweepGone)); !os.IsNotExist(err) {
		t.Errorf("the orphaned entry the controller can remove is still there (err %v)", err)
	}
	if _, err := os.Lstat(filepath.Join(root, localKey)); err != nil {
		t.Errorf("the live local Model's copy is gone: %v", err)
	}
	// Only what the controller does not see goes to a Job: the entry that is
	// not under its cache path, and everything on the other claim.
	want := [][]string{{"/models/" + sweepOther}, {"/models/" + sweepGone, "/models/" + sweepOther}}
	if !reflect.DeepEqual(h.swept, want) {
		t.Errorf("removal Jobs = %v, want %v", h.swept, want)
	}
	ev := h.events()
	if !hasEvent(ev, "Normal", ReasonOrphanCacheReclaimed, sweepGone+" (1Ki, by the controller)", "claim "+ModelCachePVCName) {
		t.Errorf("events = %v, want the controller's removal with its size", ev)
	}
	if !hasEvent(ev, "Warning", ReasonOrphanCacheLeftBehind, "2 orphaned cache entries", sweepGone, "-n "+sweepNS) ||
		!hasEvent(ev, "Warning", ReasonOrphanCacheLeftBehind, "could not remove orphaned cache entry "+sweepOther, "-n "+operatorNS) {
		t.Errorf("events = %v, want what each Job left behind", ev)
	}
	if got := testutil.ToFloat64(counter) - before; got != 1024 {
		t.Errorf("bytes reclaimed went up by %v, want the 1024 the controller removed", got)
	}
	if seen := h.seen(t, operatorNS, ModelCachePVCName); len(seen) != 1 || seen[sweepOther] == "" {
		t.Errorf("first seen on the controller's claim = %v, want only the entry that was left", seen)
	}
}

// The total of a pass is in whole units too, when the controller removed
// entries whose sizes are not.
func TestOrphanSweepControllerTotal(t *testing.T) {
	const operatorNS = "llmkube-system"
	h := newSweepHarness(t, sweepClaimObj(operatorNS, ModelCachePVCName))
	root := t.TempDir()
	for key, size := range map[string]int{sweepGone: 1000, sweepOther: 700} {
		if err := os.MkdirAll(filepath.Join(root, key), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, key, "a.gguf"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.ControllerClaim = types.NamespacedName{Namespace: operatorNS, Name: ModelCachePVCName}
	h.ControllerCachePath = root
	h.listing = []string{sweepGone, sweepOther}

	h.pass(0)
	h.events()
	h.pass(sweepGrace)
	ev := h.events()
	if !hasEvent(ev, "Normal", ReasonOrphanCacheReclaimed, "Removed 2 orphaned cache entries (2Ki in all)",
		sweepGone+" (1Ki, by the controller)", sweepOther+" (1Ki, by the controller)") {
		t.Errorf("events = %v, want both removals and a total of 1700 bytes as 2Ki", ev)
	}
}

// sweepJobNode is the node a Job's pod is bound to by name, or "".
func sweepJobNode(spec *corev1.PodSpec) string {
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil ||
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchFields) != 1 || len(terms[0].MatchExpressions) != 0 {
		return ""
	}
	field := terms[0].MatchFields[0]
	if field.Key != "metadata.name" || field.Operator != corev1.NodeSelectorOpIn || len(field.Values) != 1 {
		return ""
	}
	return field.Values[0]
}

// A ReadWriteOncePod claim with a pod on it is left alone; on a ReadWriteOnce
// claim the Jobs run on the node of the pod that has it.
func TestOrphanSweepPlacement(t *testing.T) {
	t.Run("ReadWriteOncePod in use", func(t *testing.T) {
		pvc := sweepClaimObj(sweepNS, "svc-model-cache", corev1.ReadWriteOncePod)
		pvc.Annotations = sweepClock(`{"` + sweepGone + `":"2026-01-01T00:00:00Z"}`)
		h := newSweepHarness(t, pvc, sweepPod("svc-0", "svc-model-cache", "node-a", nil))
		h.pass(0)
		h.pass(sweepGrace)
		if len(h.jobs) != 0 {
			t.Errorf("ran %d Jobs on a ReadWriteOncePod claim a pod is on", len(h.jobs))
		}
		if seen := h.seen(t, sweepNS, "svc-model-cache"); seen[sweepGone] == "" {
			t.Errorf("first seen = %v, want the clock kept", seen)
		}
	})
	t.Run("ReadWriteOnce in use", func(t *testing.T) {
		h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName, corev1.ReadWriteOnce),
			sweepModel("m", sweepLiveSource),
			sweepPod("live-0", ModelCachePVCName, "node-a", map[string]string{sweepModelLabel: "m"}, "/models/"+sweepLive))
		h.listing = []string{sweepGone}
		h.pass(0)
		h.pass(sweepGrace)
		if len(h.jobs) != 3 {
			t.Fatalf("ran %d Jobs, want two listings and a removal", len(h.jobs))
		}
		for _, job := range h.jobs {
			spec := job.Spec.Template.Spec
			if got := sweepJobNode(&spec); got != "node-a" || spec.NodeSelector != nil || len(spec.Tolerations) != 1 ||
				spec.Tolerations[0].Operator != corev1.TolerationOpExists {
				t.Errorf("Job %s: node %q, nodeSelector %v, tolerations %v; want node-a by name and tolerate everything",
					job.Name, got, spec.NodeSelector, spec.Tolerations)
			}
		}
	})
	t.Run("ReadWriteOncePod free", func(t *testing.T) {
		h := newSweepHarness(t, sweepClaimObj(sweepNS, "svc-model-cache", corev1.ReadWriteOncePod),
			sweepPod("elsewhere", "another-claim", "node-a", nil))
		h.pass(0)
		if len(h.jobs) != 1 {
			t.Errorf("ran %d Jobs on a free ReadWriteOncePod claim, want the listing", len(h.jobs))
		}
	})
	t.Run("free", func(t *testing.T) {
		h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName, corev1.ReadWriteOnce))
		h.pass(0)
		if spec := h.jobs[0].Spec.Template.Spec; spec.Affinity != nil || spec.NodeSelector != nil || spec.Tolerations != nil {
			t.Errorf("a free claim's Job is placed: affinity %v, tolerations %v", spec.Affinity, spec.Tolerations)
		}
	})
}

// A listing that was cut short keeps the clock of an entry past its end,
// unless a Model references that entry again.
func TestOrphanSweepTruncatedListing(t *testing.T) {
	const first = "0000000000000000"
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	at := sweepStart.Add(-time.Hour).Format(time.RFC3339)
	pvc.Annotations = sweepClock(`{"` + sweepOther + `":"` + at + `","` + sweepLive + `":"` + at + `"}`)
	h := newSweepHarness(t, pvc, sweepModel("m", sweepLiveSource))
	h.listing, h.more = []string{first}, true
	h.pass(0)
	want := map[string]string{first: sweepStart.Format(time.RFC3339), sweepOther: at}
	if seen := h.seen(t, sweepNS, ModelCachePVCName); !reflect.DeepEqual(seen, want) {
		t.Errorf("first seen = %v, want %v: the entry past the listing kept, the listed one added, the referenced one dropped", seen, want)
	}
}

// A listing that failed, or a pod that reported something else, changes
// nothing: an unreadable claim is never read as an empty one.
func TestOrphanSweepListingFailure(t *testing.T) {
	for name, fail := range map[string]func(h *sweepHarness){
		"the Job failed": func(h *sweepHarness) { h.listErr = errors.New("did not succeed") },
		"not a listing": func(h *sweepHarness) {
			h.runJob = func(context.Context, *batchv1.Job) (string, error) { return "", nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
			raw := `{"` + sweepGone + `":"2026-01-01T00:00:00Z"}`
			pvc.Annotations = sweepClock(raw)
			h := newSweepHarness(t, pvc)
			fail(h)
			h.pass(0)
			h.pass(sweepGrace)
			got := &corev1.PersistentVolumeClaim{}
			if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(pvc), got); err != nil {
				t.Fatal(err)
			}
			if got.Annotations[AnnotationOrphanFirstSeen] != raw || len(h.swept) != 0 {
				t.Errorf("annotation %q, removed %v; want both untouched", got.Annotations[AnnotationOrphanFirstSeen], h.swept)
			}
		})
	}
}

// An annotation that does not parse, or carries something that is not a cache
// key, is dropped and never names a directory to remove.
func TestOrphanSweepFirstSeenParsing(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	pvc.Annotations = sweepClock(`{"../etc":"2026-01-01T00:00:00Z","` + sweepGone + `":"yesterday"}`)
	if seen, stale := firstSeen(pvc, sweepStart, time.Hour); len(seen) != 0 || stale {
		t.Errorf("firstSeen = %v, stale %v; want empty and not stale", seen, stale)
	}
	pvc.Annotations[AnnotationOrphanFirstSeen] = "not json"
	if seen, stale := firstSeen(pvc, sweepStart, time.Hour); len(seen) != 0 || stale {
		t.Errorf("firstSeen = %v, stale %v; want empty and not stale", seen, stale)
	}
}

// Both Jobs meet the restricted profile, run as the init image's user with
// the cache's group, belong to the claim and do not outlive a controller that
// could not delete them.
func TestOrphanSweepJobsAreRestricted(t *testing.T) {
	s := &OrphanSweeper{InitContainerUser: 4242, DefaultFSGroup: 3000}
	pvc := sweepClaimObj(sweepNS, "a-very-long-claim-name-that-would-not-fit-a-job-name-if-it-were-used-as-is")
	list, sweep := s.buildListJob(pvc, "", ""), s.buildSweepJob(pvc, "", []string{"/models/" + sweepGone})
	if list.Name == sweep.Name {
		t.Errorf("the two Jobs share the name %s", list.Name)
	}
	for _, job := range []*batchv1.Job{list, sweep} {
		if len(job.Name) > 63 || job.Namespace != sweepNS {
			t.Errorf("Job %s/%s: want the claim's namespace and a name of at most 63 characters", job.Namespace, job.Name)
		}
		if refs := job.OwnerReferences; len(refs) != 1 || refs[0].Kind != "PersistentVolumeClaim" || refs[0].UID != pvc.UID {
			t.Errorf("Job %s: owners %v, want the claim", job.Name, refs)
		}
		if job.Labels[labelOrphanSweep] != "true" || job.Spec.Template.Labels[labelOrphanSweep] != "true" {
			t.Errorf("Job %s: want the sweep label on the Job and its pod", job.Name)
		}
		spec := job.Spec.Template.Spec
		c := spec.Containers[0]
		if problems := restrictedProblems(&spec); len(problems) != 0 || *c.SecurityContext.RunAsUser != 4242 {
			t.Errorf("Job %s does not meet the restricted profile as user 4242: %v", job.Name, problems)
		}
		if fs := spec.SecurityContext.FSGroup; fs == nil || *fs != 3000 {
			t.Errorf("Job %s: fsGroup %v, want 3000: the listing reads what the removal removes", job.Name, fs)
		}
		if *spec.AutomountServiceAccountToken || spec.RestartPolicy != corev1.RestartPolicyNever {
			t.Errorf("Job %s: want no token and no restart", job.Name)
		}
		if *job.Spec.BackoffLimit != 0 || *job.Spec.ActiveDeadlineSeconds != int64(orphanJobDeadline/time.Second) ||
			*job.Spec.TTLSecondsAfterFinished != int32(orphanJobTTL/time.Second) {
			t.Errorf("Job %s: want one attempt, the deadline and the time to live", job.Name)
		}
		if c.Image != defaultPrefetchImage || cacheClaimName(&spec) != pvc.Name || c.VolumeMounts[0].MountPath != "/models" {
			t.Errorf("Job %s: image %s, claim %s, mount %v", job.Name, c.Image, cacheClaimName(&spec), c.VolumeMounts)
		}
	}
	custom := (&OrphanSweeper{InitContainerImage: "registry.local/curl:1"}).buildListJob(pvc, "", "")
	if got := custom.Spec.Template.Spec.Containers[0].Image; got != "registry.local/curl:1" {
		t.Errorf("image = %s, want the configured init image", got)
	}
	if fs := custom.Spec.Template.Spec.SecurityContext.FSGroup; fs != nil {
		t.Errorf("fsGroup = %v without a default group, want none", *fs)
	}
}

// restrictedProblems names what keeps a pod spec out of the restricted Pod
// Security profile, as far as the sweep's Jobs set it.
func restrictedProblems(spec *corev1.PodSpec) []string {
	var problems []string
	sc := spec.Containers[0].SecurityContext
	if sc == nil {
		return []string{"no security context"}
	}
	for name, ok := range map[string]bool{
		"runAsNonRoot":             sc.RunAsNonRoot != nil && *sc.RunAsNonRoot,
		"allowPrivilegeEscalation": sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation,
		"readOnlyRootFilesystem":   sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem,
		"capabilities":             sc.Capabilities != nil && len(sc.Capabilities.Drop) == 1 && sc.Capabilities.Drop[0] == "ALL",
		"seccomp": spec.SecurityContext != nil && spec.SecurityContext.SeccompProfile != nil &&
			spec.SecurityContext.SeccompProfile.Type == corev1.SeccompProfileTypeRuntimeDefault,
	} {
		if !ok {
			problems = append(problems, name)
		}
	}
	sort.Strings(problems)
	return problems
}

// The listing Job only reads; the removal Job is what a prefetch waits for.
func TestOrphanSweepJobsDiffer(t *testing.T) {
	s := &OrphanSweeper{}
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	paths := []string{"/models/" + sweepGone, "/models/" + sweepOther}
	list, sweep := s.buildListJob(pvc, "", sweepOther), s.buildSweepJob(pvc, "", paths)

	listSpec := list.Spec.Template.Spec
	if list.Labels[labelComponent] != orphanListComponent || list.Spec.Template.Labels[labelComponent] != orphanListComponent {
		t.Errorf("the listing Job: component %q, want its own", list.Labels[labelComponent])
	}
	if !listSpec.Containers[0].VolumeMounts[0].ReadOnly || !listSpec.Volumes[0].PersistentVolumeClaim.ReadOnly {
		t.Errorf("the listing Job mounts the claim read-write")
	}
	if got := listSpec.Containers[0].Command[2]; got != cachekey.ListScript("/models", sweepOther) {
		t.Errorf("the listing Job runs %q, want the list script from %s", got, sweepOther)
	}

	sweepSpec := sweep.Spec.Template.Spec
	if sweep.Labels[labelComponent] != reclaimComponent || sweep.Spec.Template.Labels[labelComponent] != reclaimComponent ||
		!reclaimRemoves(sweep.Annotations, paths[0]) || !reclaimRemoves(sweep.Spec.Template.Annotations, paths[1]) {
		t.Errorf("the removal Job: want the reclaim component and paths on the Job and its pod, for a waiting prefetch")
	}
	if sweepSpec.Containers[0].VolumeMounts[0].ReadOnly || sweepSpec.Volumes[0].PersistentVolumeClaim.ReadOnly {
		t.Errorf("the removal Job mounts the claim read-only")
	}
	if got := sweepSpec.Containers[0].Command[2]; got != cachekey.SweepScript(paths) {
		t.Errorf("the removal Job runs %q, want the sweep script", got)
	}
}

// runToCompletion replaces a Job left behind, returns what the pod of the new
// one reported, and deletes it.
func TestOrphanSweepRunToCompletion(t *testing.T) {
	// It owns its fake client and waits on the wall clock, so it runs beside
	// the script tests (the rule in script_tests_parallel_test.go matches the
	// sweeper's run by name).
	t.Parallel()
	ctx := context.Background()
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	h := newSweepHarness(t, pvc)
	h.runJob = nil
	h.poll = 5 * time.Millisecond
	job := h.buildListJob(pvc, "", "")
	podKey := types.NamespacedName{Namespace: sweepNS, Name: job.Name + "-x"}
	stale := job.DeepCopy()
	stale.Annotations = map[string]string{"stale": "true"}
	if err := h.client.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}

	// finish stands in for the Job controller and the kubelet: once the new
	// Job is there, it gets a pod with a terminated container and a condition.
	finish := func(exit int32, message string) {
		go func() {
			live := &batchv1.Job{}
			for {
				time.Sleep(2 * time.Millisecond)
				if err := h.client.Get(ctx, client.ObjectKeyFromObject(job), live); err == nil && live.Annotations["stale"] == "" {
					break
				}
			}
			controller := true
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: podKey.Namespace, Name: podKey.Name,
				Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "batch/v1", Kind: "Job", Name: live.Name, UID: live.UID, Controller: &controller,
				}},
			}}
			_ = h.client.Create(ctx, pod)
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: reclaimContainer, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: message},
			}}}
			_ = h.client.Status().Update(ctx, pod)
			condition := batchv1.JobComplete
			if exit != 0 {
				condition = batchv1.JobFailed
			}
			live.Status.Conditions = []batchv1.JobCondition{{
				Type: condition, Status: corev1.ConditionTrue, Reason: "Because", Message: "of this",
			}}
			_ = h.client.Status().Update(ctx, live)
		}()
	}

	fresh := func() *batchv1.Job {
		j := job.DeepCopy()
		j.UID = types.UID("job-" + time.Now().Format(time.RFC3339Nano))
		return j
	}

	// A pod an earlier Job of the same name left: its report is not this Job's.
	theirs := true
	leftover := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: sweepNS, Name: "a-leftover",
		Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: "an-earlier-job", Controller: &theirs,
		}},
	}}
	if err := h.client.Create(ctx, leftover); err != nil {
		t.Fatal(err)
	}
	leftover.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: reclaimContainer, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "an earlier report"},
	}}}
	if err := h.client.Status().Update(ctx, leftover); err != nil {
		t.Fatal(err)
	}
	bounded, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()

	finish(0, "the report")
	got, err := h.runToCompletion(bounded, fresh())
	if err != nil || got != "the report" {
		t.Fatalf("runToCompletion = %q, %v; want the pod's message", got, err)
	}
	if err := h.client.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Job is still there after the run (err %v)", err)
	}

	if err := h.client.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: podKey.Namespace, Name: podKey.Name}}); err != nil {
		t.Fatal(err)
	}
	finish(1, "boom")
	if got, err := h.runToCompletion(bounded, fresh()); err == nil || !strings.Contains(err.Error(), "did not succeed (Because: of this)") || got != "boom" {
		t.Errorf("a failed Job: %q, err = %v; want its message, did not succeed and the Job's reason", got, err)
	}
	// A listing is believed only from a Job that succeeded.
	if err := h.client.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: podKey.Namespace, Name: podKey.Name}}); err != nil {
		t.Fatal(err)
	}
	finish(1, cachekey.ListHeader)
	if got, err := h.run(bounded, fresh()); err == nil || got != "" {
		t.Errorf("run of a failed Job = %q, %v; want no message and an error", got, err)
	}

	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := h.runToCompletion(short, fresh()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a Job that never finishes: err = %v, want the context's", err)
	}
}

// One removal Job takes at most cachekey.MaxSwept entries; the rest wait for
// the next pass.
func TestOrphanSweepBatches(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	for i := 0; i < cachekey.MaxSwept+5; i++ {
		h.listing = append(h.listing, cachekey.Compute(strings.Repeat("x", i+1)))
	}
	h.pass(0)
	h.pass(sweepGrace)
	if len(h.swept) != 1 || len(h.swept[0]) != cachekey.MaxSwept {
		t.Fatalf("removals = %d, want one of %d entries", len(h.swept), cachekey.MaxSwept)
	}
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != 5 {
		t.Errorf("first seen = %d entries, want the 5 that wait", len(seen))
	}
}

func TestOrphanSweeperNeedsLeaderElection(t *testing.T) {
	if !(&OrphanSweeper{}).NeedLeaderElection() {
		t.Error("the sweep must run on the leader only")
	}
}

func sweepJobObj(name, claim string, labels map[string]string, args ...string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: name, Labels: labels},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy:  corev1.RestartPolicyNever,
			InitContainers: []corev1.Container{{Name: "model-downloader", Args: args}},
			Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		}}},
	}
}

// listScripts returns the script of every listing Job the harness ran.
func (h *sweepHarness) listScripts() []string {
	var out []string
	for _, job := range h.jobs {
		if job.Labels[labelComponent] == orphanListComponent {
			out = append(out, job.Spec.Template.Spec.Containers[0].Command[2])
		}
	}
	return out
}

// A claim that is not bound is left alone: where the volume is made for the
// first pod, a Job on it would make one.
func TestOrphanSweepSkipsAnUnboundClaim(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	pvc.Status.Phase = corev1.ClaimPending
	h := newSweepHarness(t, pvc)
	h.listing = []string{sweepGone}
	h.pass(0)
	h.pass(sweepGrace)
	if len(h.jobs) != 0 {
		t.Errorf("ran %d Jobs on a claim that is not bound", len(h.jobs))
	}
}

// The first look at a claim only records, also when it is not the first pass:
// a claim whose listing failed until now is not swept on the clock an earlier
// process left.
func TestOrphanSweepFirstLookAtEachClaimOnlyRecords(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	longAgo := sweepStart.Add(-10 * sweepGrace).Format(time.RFC3339)
	pvc.Annotations = sweepClock(`{"` + sweepGone + `":"` + longAgo + `"}`)
	h := newSweepHarness(t, pvc)
	h.listing = []string{sweepGone}
	h.listErr = errors.New("did not succeed")
	h.pass(0)
	h.listErr = nil
	h.pass(time.Minute)
	if len(h.swept) != 0 {
		t.Fatalf("the first listing that worked removed %v", h.swept)
	}
	h.pass(time.Minute)
	if len(h.swept) != 1 {
		t.Fatalf("the pass after it removed %v, want the entry", h.swept)
	}
}

// A due entry is kept while an unfinished Job names it, before that Job has a
// pod; a finished one does not hold it.
func TestOrphanSweepWaitsForJobs(t *testing.T) {
	job := sweepJobObj("m-prefetch", ModelCachePVCName, nil, "--plan", `{"cacheDir":"/models/`+sweepGone+`"}`)
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName), job)
	h.listing = []string{sweepGone}
	h.pass(0)
	h.events()
	h.pass(sweepGrace)
	if len(h.swept) != 0 {
		t.Fatalf("removed %v under an unfinished Job", h.swept)
	}
	if ev := h.events(); !hasEvent(ev, "Normal", ReasonOrphanCacheWaiting, sweepGone, "Job m-prefetch uses it") {
		t.Errorf("events = %v, want %s naming the Job", ev, ReasonOrphanCacheWaiting)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := h.client.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	h.pass(time.Minute)
	if len(h.swept) != 1 {
		t.Errorf("removed %v once the Job had finished, want the entry", h.swept)
	}
}

// Jobs that do not hold an entry: one on another claim, a Model's cleanup
// Job, one that names another key, and the sweep's own.
func TestOrphanSweepIgnoresOtherJobs(t *testing.T) {
	path := "/models/" + sweepGone
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName),
		sweepJobObj("elsewhere", "another-claim", nil, path),
		sweepJobObj("cleanup", ModelCachePVCName, map[string]string{labelComponent: reclaimComponent}, path),
		sweepJobObj("other-key", ModelCachePVCName, nil, "/models/"+sweepOther),
		sweepJobObj("own", ModelCachePVCName, map[string]string{labelOrphanSweep: "true"}, path))
	h.listing = []string{sweepGone}
	h.pass(0)
	h.pass(sweepGrace)
	if want := [][]string{{path}}; !reflect.DeepEqual(h.swept, want) {
		t.Errorf("removed = %v, want %v", h.swept, want)
	}
}

// A claim with more entries than one listing holds is read in turns: the next
// pass lists from where this one stopped, and starts over after the end. An
// entry a listing covered and did not report loses its clock; one outside what
// it covered keeps it.
func TestOrphanSweepListsInTurns(t *testing.T) {
	keys := []string{sweepGone, sweepOther, sweepLive, cachekey.Compute("hf://org/fourth")}
	sort.Strings(keys)
	at := sweepStart.Add(-time.Hour).Format(time.RFC3339)
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	// keys[1] is gone from the claim, keys[3] is past what the first listing reaches.
	pvc.Annotations = sweepClock(`{"` + keys[1] + `":"` + at + `","` + keys[3] + `":"` + at + `"}`)
	h := newSweepHarness(t, pvc)

	h.listing, h.more = []string{keys[0], keys[2]}, true
	h.pass(0)
	first := sweepStart.Format(time.RFC3339)
	want := map[string]string{keys[0]: first, keys[2]: first, keys[3]: at}
	if seen := h.seen(t, sweepNS, ModelCachePVCName); !reflect.DeepEqual(seen, want) {
		t.Fatalf("first seen after the first turn = %v, want %v", seen, want)
	}

	h.listing, h.more = []string{keys[3]}, false
	h.pass(time.Minute)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); !reflect.DeepEqual(seen, want) {
		t.Fatalf("first seen after the second turn = %v, want %v: the first turn's entries keep their clocks", seen, want)
	}

	h.listing, h.more = []string{keys[0], keys[2], keys[3]}, false
	h.pass(time.Minute)
	scripts := h.listScripts()
	wantScripts := []string{
		cachekey.ListScript("/models", ""), cachekey.ListScript("/models", keys[2]), cachekey.ListScript("/models", ""),
	}
	if !reflect.DeepEqual(scripts, wantScripts) {
		t.Errorf("listings = %q,\nwant from the start, from %s, from the start", scripts, keys[2])
	}
}

// One pass says once what it found on a claim, however many entries.
func TestOrphanSweepFoundEvent(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	for i := 0; i < orphanEventListed+2; i++ {
		h.listing = append(h.listing, cachekey.Compute(strings.Repeat("y", i+1)))
	}
	h.pass(0)
	ev := h.events()
	if len(ev) != 1 || !hasEvent(ev, "Normal", ReasonOrphanCacheFound, "7 cache entries on claim "+ModelCachePVCName,
		h.listing[0], h.listing[orphanEventListed-1], "and 2 more", "24h0m0s") || hasEvent(ev, h.listing[orphanEventListed]) {
		t.Errorf("events = %v, want one %s naming the first %d of 7", ev, ReasonOrphanCacheFound, orphanEventListed)
	}
}

// lockSpy is a Locker that says whether it is held.
type lockSpy struct {
	held  bool
	locks int
}

func (l *lockSpy) Lock()   { l.held, l.locks = true, l.locks+1 }
func (l *lockSpy) Unlock() { l.held = false }

// The last read of the Models is under the Model controller's stager lock,
// and the lock is free again while the removal Job runs.
func TestOrphanSweepReadsUnderTheStagerLock(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepGone}
	spy := &lockSpy{}
	h.StagerStart = spy
	var heldAtRead []bool
	hook := &modelListHook{Reader: h.client}
	hook.after = func(int) { heldAtRead = append(heldAtRead, spy.held) }
	h.APIReader = hook
	heldInJob := map[string]bool{}
	run := h.runJob
	h.runJob = func(ctx context.Context, job *batchv1.Job) (string, error) {
		heldInJob[job.Labels[labelComponent]] = heldInJob[job.Labels[labelComponent]] || spy.held
		return run(ctx, job)
	}

	h.pass(0)
	h.pass(sweepGrace)
	if want := []bool{false, false, true}; !reflect.DeepEqual(heldAtRead, want) {
		t.Errorf("lock held at the reads of the Models = %v, want %v: only the read before the removal", heldAtRead, want)
	}
	if heldInJob[orphanListComponent] || heldInJob[reclaimComponent] || len(h.swept) != 1 {
		t.Errorf("lock held while a Job ran: %v (removals %v); want it free", heldInJob, h.swept)
	}
	if spy.held || spy.locks != 1 {
		t.Errorf("after the pass: held %v, taken %d times; want free and once", spy.held, spy.locks)
	}

	// Nothing left to remove after the read: the lock is given back as well.
	if err := h.client.Create(context.Background(), sweepModel("back", "hf://org/gone")); err != nil {
		t.Fatal(err)
	}
	h.listing = []string{sweepGone, sweepOther}
	h.pass(time.Minute)
	h.runJob = func(_ context.Context, job *batchv1.Job) (string, error) {
		return cachekey.ListHeader + "\n" + sweepOther, nil
	}
	if err := h.client.Create(context.Background(), sweepModel("late", "hf://org/other")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.remove(context.Background(), sweepClaimObj(sweepNS, ModelCachePVCName), "", []string{sweepOther}); err != nil {
		t.Fatal(err)
	}
	if spy.held {
		t.Error("the lock is still held after a removal that had nothing to remove")
	}
}

// The removal Job is created under the stager lock, the lock is free while it
// runs, and a Job that does not finish is deleted.
func TestOrphanSweepCreatesTheRemovalJobUnderTheLock(t *testing.T) {
	spy := &lockSpy{}
	var created, createdHeld bool
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	h := newSweepHarnessWith(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if job, ok := obj.(*batchv1.Job); ok && job.Labels[labelComponent] == reclaimComponent {
				created, createdHeld = true, spy.held
			}
			return c.Create(ctx, obj, opts...)
		},
	}, pvc)
	h.runJob, h.poll, h.StagerStart = nil, time.Millisecond, spy

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := h.remove(ctx, pvc, "", []string{sweepGone})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("remove = %v, want the context's error: the Job never finishes here", err)
	}
	if !created || !createdHeld {
		t.Errorf("removal Job created %v, under the lock %v; want both", created, createdHeld)
	}
	if spy.held {
		t.Error("the lock is still held after the removal")
	}
	jobs := &batchv1.JobList{}
	if err := h.client.List(context.Background(), jobs); err != nil || len(jobs.Items) != 0 {
		t.Errorf("Jobs left behind: %d (err %v)", len(jobs.Items), err)
	}
}

// A removal that cannot start gives the lock back, and one whose leftover Job
// cannot be cleared never takes it.
func TestOrphanSweepRemovalThatCannotStart(t *testing.T) {
	refused := errors.New("refused")
	t.Run("the Job cannot be created", func(t *testing.T) {
		spy := &lockSpy{}
		pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
		h := newSweepHarnessWith(t, interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return refused },
		}, pvc)
		h.runJob, h.StagerStart = nil, spy
		if _, err := h.remove(context.Background(), pvc, "", []string{sweepGone}); !errors.Is(err, refused) {
			t.Fatalf("remove = %v, want the create error", err)
		}
		if spy.held || spy.locks != 1 {
			t.Errorf("held %v, taken %d times; want free and once", spy.held, spy.locks)
		}
	})
	t.Run("the leftover Job cannot be deleted", func(t *testing.T) {
		spy := &lockSpy{}
		pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
		h := newSweepHarnessWith(t, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return refused },
		}, pvc)
		h.runJob, h.poll, h.StagerStart = nil, time.Millisecond, spy
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := h.remove(ctx, pvc, "", []string{sweepGone}); !errors.Is(err, refused) {
			t.Fatalf("remove = %v, want the delete error", err)
		}
		if spy.locks != 0 {
			t.Errorf("the lock was taken %d times before the leftover Job was cleared", spy.locks)
		}
	})
}

// The controller's copy: a local-source Model created while the removal Job
// ran keeps it, and so does a copy the Model controller holds the lock of.
func TestOrphanSweepKeepsAControllerCopyInUse(t *testing.T) {
	const operatorNS = "llmkube-system"
	const local = "/models/local-src/b.gguf"
	localKey := cachekey.Compute(local)
	setup := func(t *testing.T) (*sweepHarness, string) {
		h := newSweepHarness(t, sweepClaimObj(operatorNS, ModelCachePVCName))
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, localKey), 0o755); err != nil {
			t.Fatal(err)
		}
		h.ControllerClaim = types.NamespacedName{Namespace: operatorNS, Name: ModelCachePVCName}
		h.ControllerCachePath = root
		h.listing = []string{localKey}
		h.sweep = func(paths []string) string { return "left " + paths[0] + "\n" }
		h.pass(0)
		h.events()
		return h, filepath.Join(root, localKey)
	}
	kept := func(t *testing.T, h *sweepHarness, dir string) {
		t.Helper()
		if _, err := os.Lstat(dir); err != nil {
			t.Errorf("the copy is gone: %v", err)
		}
		if ev := h.events(); len(ev) != 0 {
			t.Errorf("events = %v, want none: the copy is neither removed nor left behind", ev)
		}
	}

	t.Run("a Model created after the removal's first read", func(t *testing.T) {
		h, dir := setup(t)
		// The pass reads the namespace's Models to decide, again before the
		// removal, and a third time under the lock of the copy. The Model
		// arrives before the cluster-wide read that follows the third.
		hook := &modelListHook{Reader: h.client}
		hook.after = func(served int) {
			if served != 3 {
				return
			}
			model := &inferencev1alpha1.Model{
				ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: "late"},
				Spec:       inferencev1alpha1.ModelSpec{Source: local},
			}
			if err := h.client.Create(context.Background(), model); err != nil {
				t.Error(err)
			}
		}
		h.APIReader = hook
		h.pass(sweepGrace)
		if hook.served != 3 {
			t.Fatalf("the pass read the namespace's Models %d times, want 3", hook.served)
		}
		kept(t, h, dir)
		if len(h.swept) != 0 {
			t.Errorf("removal Jobs = %v, want none for a copy a Model has again", h.swept)
		}
		h.pass(time.Minute)
		if seen := h.seen(t, operatorNS, ModelCachePVCName); len(seen) != 0 {
			t.Errorf("first seen = %v, want empty: a Model references the copy again", seen)
		}
	})
	t.Run("the Model controller holds its lock", func(t *testing.T) {
		h, dir := setup(t)
		lock := &sync.RWMutex{}
		var asked []string
		h.LocalCopyLock = func(key string) *sync.RWMutex {
			asked = append(asked, key)
			return lock
		}
		lock.RLock()
		h.pass(sweepGrace)
		kept(t, h, dir)
		if len(h.swept) != 0 {
			t.Errorf("removal Jobs = %v, want none for a copy the controller is working on", h.swept)
		}
		lock.RUnlock()

		h.pass(time.Minute)
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("the copy is still there once the lock is free (err %v)", err)
		}
		if !reflect.DeepEqual(asked, []string{localKey, localKey}) {
			t.Errorf("locks asked for = %v, want the copy's key each time", asked)
		}
		if !lock.TryLock() {
			t.Error("the sweep kept the copy's lock")
		}
	})
}

// The claim the controller mounts is read from its own pod. Until the pod has
// been read no claim of its namespace is swept; after it, the local-source
// Models of every namespace reference their copies on that claim alone.
func TestOrphanSweepReadsTheControllersClaim(t *testing.T) {
	const operatorNS = "llmkube-system"
	const local = "/models/local-src/c.gguf"
	localKey := cachekey.Compute(local)
	controllerPod := func(volume corev1.VolumeSource) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: "manager-0"},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "manager", VolumeMounts: []corev1.VolumeMount{
					{Name: "tmp", MountPath: "/tmp"}, {Name: "cache", MountPath: "/models"}, {Name: "data", MountPath: "/data"},
				}}},
				Volumes: []corev1.Volume{
					{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					{Name: "cache", VolumeSource: volume},
					{Name: "data", VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
					}},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}
	localModel := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: "local"},
		Spec:       inferencev1alpha1.ModelSpec{Source: local},
	}
	newHarness := func(t *testing.T) *sweepHarness {
		h := newSweepHarness(t, sweepClaimObj(operatorNS, "release-model-cache"), sweepClaimObj(operatorNS, ModelCachePVCName),
			sweepClaimObj(sweepNS, ModelCachePVCName), localModel)
		h.ControllerPod = types.NamespacedName{Namespace: operatorNS, Name: "manager-0"}
		h.ControllerCachePath = "/models/"
		h.listing = []string{localKey}
		return h
	}

	t.Run("a claim named after the release", func(t *testing.T) {
		h := newHarness(t)
		h.pass(0)
		if len(h.jobs) != 1 || h.jobs[0].Namespace != sweepNS {
			t.Fatalf("with the pod unread: %d Jobs; want one, in the other namespace", len(h.jobs))
		}
		for _, name := range []string{"release-model-cache", ModelCachePVCName} {
			if seen := h.seen(t, operatorNS, name); len(seen) != 0 {
				t.Errorf("first seen on %s with the pod unread = %v, want nothing recorded", name, seen)
			}
		}

		pod := controllerPod(corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "release-model-cache"},
		})
		if err := h.client.Create(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		h.pass(time.Minute)
		if want := (types.NamespacedName{Namespace: operatorNS, Name: "release-model-cache"}); h.ControllerClaim != want {
			t.Fatalf("ControllerClaim = %v, want %v", h.ControllerClaim, want)
		}
		if seen := h.seen(t, operatorNS, "release-model-cache"); len(seen) != 0 {
			t.Errorf("first seen on the controller's claim = %v, want empty: the entry is a local Model's copy", seen)
		}
		if seen := h.seen(t, operatorNS, ModelCachePVCName); seen[localKey] == "" {
			t.Errorf("first seen on the namespace's other claim = %v, want the entry: no Model of that namespace has it", seen)
		}

		// Read once: a pod that is gone later changes nothing.
		if err := h.client.Delete(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		before := len(h.jobs)
		h.pass(time.Minute)
		if len(h.jobs)-before != 3 {
			t.Errorf("%d Jobs in the pass after the pod was deleted, want all three claims listed", len(h.jobs)-before)
		}
	})
	t.Run("no claim at the cache path", func(t *testing.T) {
		h := newHarness(t)
		if err := h.client.Create(context.Background(),
			controllerPod(corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}})); err != nil {
			t.Fatal(err)
		}
		h.pass(0)
		if h.ControllerClaim != (types.NamespacedName{}) || len(h.jobs) != 3 {
			t.Errorf("ControllerClaim = %v, %d Jobs; want none and every claim listed", h.ControllerClaim, len(h.jobs))
		}
	})
}

// Start runs a pass at once and one every Interval, and returns when its
// context is done.
func TestOrphanSweeperStart(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	var listings atomic.Int32
	h.runJob = func(context.Context, *batchv1.Job) (string, error) {
		listings.Add(1)
		return cachekey.ListHeader + "\n", nil
	}
	h.Interval = 2 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Start(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for listings.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start = %v, want nil when its context is done", err)
	}
	if got := listings.Load(); got < 3 {
		t.Errorf("%d passes, want the one at the start and one per interval", got)
	}

	// Without an Interval it is the grace period's: one pass, then it waits.
	listings.Store(0)
	h.Interval = 0
	ctx, cancel = context.WithCancel(context.Background())
	go func() { done <- h.Start(ctx) }()
	for listings.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; err != nil || listings.Load() != 1 {
		t.Errorf("Start = %v after %d passes, want nil after one", err, listings.Load())
	}
}

// refusingReader fails the nth and later List of one kind.
type refusingReader struct {
	client.Reader
	kind   string
	from   int
	served int
}

func (r *refusingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if reflect.TypeOf(list).Elem().Name() == r.kind {
		r.served++
		if r.served >= r.from {
			return errors.New("list refused")
		}
	}
	return r.Reader.List(ctx, list, opts...)
}

// A read that fails stops the pass for that claim before anything is removed
// or recorded.
func TestOrphanSweepReadFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		kind string
		from int
	}{
		"the claims":                    {"PersistentVolumeClaimList", 1},
		"the services":                  {"InferenceServiceList", 1},
		"the Models of every namespace": {"ModelList", 1},
		"the Models of the claim":       {"ModelList", 2},
		"the Models before the removal": {"ModelList", 3},
		"the pods":                      {"PodList", 1},
		"the pods before the removal":   {"PodList", 2},
		"the Jobs before the removal":   {"JobList", 1},
	} {
		t.Run(name, func(t *testing.T) {
			pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
			raw := `{"` + sweepGone + `":"2026-01-01T00:00:00Z"}`
			pvc.Annotations = sweepClock(raw)
			h := newSweepHarness(t, pvc)
			h.listing = []string{sweepGone}
			h.pass(0)
			h.APIReader = &refusingReader{Reader: h.client, kind: tc.kind, from: tc.from}
			h.pass(time.Minute)
			if len(h.swept) != 0 {
				t.Errorf("removed %v after a failed read", h.swept)
			}
			got := &corev1.PersistentVolumeClaim{}
			if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(pvc), got); err != nil {
				t.Fatal(err)
			}
			if got.Annotations[AnnotationOrphanFirstSeen] != raw {
				t.Errorf("annotation = %q, want it untouched", got.Annotations[AnnotationOrphanFirstSeen])
			}
			h.APIReader = nil
			h.pass(time.Minute)
			if len(h.swept) != 1 {
				t.Errorf("removed %v once the reads work again, want the entry", h.swept)
			}
		})
	}
}

// A clock that cannot be written is not announced, and the claim is looked at
// as new the next time.
func TestOrphanSweepRecordFailure(t *testing.T) {
	fail := true
	h := newSweepHarnessWith(t, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if fail {
				return errors.New("patch refused")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepGone}
	h.pass(0)
	if ev := h.events(); len(ev) != 0 {
		t.Errorf("events = %v, want none for an entry that was not recorded", ev)
	}
	fail = false
	h.pass(sweepGrace)
	if ev := h.events(); !hasEvent(ev, ReasonOrphanCacheFound, sweepGone) || len(h.swept) != 0 {
		t.Errorf("events = %v, removed %v; want the entry found now and nothing removed", ev, h.swept)
	}
}

// A Model holds more keys than the one it resolves to: the one its source
// derives, before the controller has written its status, and those of its
// prefetch entries.
func TestOrphanSweepKeysAModelHolds(t *testing.T) {
	const single = "https://models.example.com/one.gguf"
	unwritten := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: "unwritten"},
		Spec:       inferencev1alpha1.ModelSpec{Source: single},
	}
	if key := cachekey.EffectiveKey(unwritten); key != "" {
		t.Fatalf("EffectiveKey of a single-file Model without a status = %q; this test needs one that has no key yet", key)
	}
	statusKey, prefetchKey := cachekey.Compute("status"), cachekey.Compute("prefetch")
	written := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: sweepNS, Name: "written"},
		Spec:       inferencev1alpha1.ModelSpec{Source: "https://models.example.com/two.gguf"},
		Status: inferencev1alpha1.ModelStatus{
			CacheKey: statusKey,
			Prefetch: []inferencev1alpha1.PrefetchStatus{{ClaimName: ModelCachePVCName, CacheKey: prefetchKey}},
		},
	}
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName), unwritten, written)
	h.listing = []string{cachekey.Compute(single), statusKey, prefetchKey, sweepGone}
	h.pass(0)
	h.pass(sweepGrace)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != 0 {
		t.Errorf("first seen = %v, want empty after the removal", seen)
	}
	if want := [][]string{{"/models/" + sweepGone}}; !reflect.DeepEqual(h.swept, want) {
		t.Errorf("removed = %v, want only %v", h.swept, want)
	}
}

// The grace clock counts only while the sweep keeps looking. After a gap of
// more than three passes (the sweep off, the controller down, a claim that
// could not be listed) a Model may have used an entry unseen, so every clock
// of the claim starts over; every look writes its time.
func TestOrphanSweepClocksStartOverAfterAGap(t *testing.T) {
	longAgo := sweepStart.Add(-10 * sweepGrace).Format(time.RFC3339)
	raw := `{"` + sweepGone + `":"` + longAgo + `"}`
	interval := OrphanSweepInterval(sweepGrace)
	for name, tc := range map[string]struct {
		lastLook string
		want     string
	}{
		"looked at within three passes": {sweepStart.Add(-orphanLookGaps * interval).Format(time.RFC3339), longAgo},
		"not looked at for longer":      {sweepStart.Add(-orphanLookGaps*interval - time.Second).Format(time.RFC3339), sweepStart.Format(time.RFC3339)},
		"never looked at":               {"", sweepStart.Format(time.RFC3339)},
		"a look that does not parse":    {"yesterday", sweepStart.Format(time.RFC3339)},
	} {
		t.Run(name, func(t *testing.T) {
			pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
			pvc.Annotations = map[string]string{AnnotationOrphanFirstSeen: raw}
			if tc.lastLook != "" {
				pvc.Annotations[AnnotationOrphanLastLook] = tc.lastLook
			}
			h := newSweepHarness(t, pvc)
			h.listing = []string{sweepGone}
			h.pass(0)
			if seen := h.seen(t, sweepNS, ModelCachePVCName); seen[sweepGone] != tc.want {
				t.Errorf("first seen = %v, want %s", seen, tc.want)
			}
			got := &corev1.PersistentVolumeClaim{}
			if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(pvc), got); err != nil {
				t.Fatal(err)
			}
			if look := got.Annotations[AnnotationOrphanLastLook]; look != sweepStart.Format(time.RFC3339) {
				t.Errorf("last look = %q, want the time of this pass", look)
			}
		})
	}

	// A sweep that keeps looking removes on time, and takes the time of its
	// looks with the clock when nothing is left.
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepGone}
	h.pass(0)
	for i := 0; i < int(sweepGrace/interval); i++ {
		if len(h.swept) != 0 {
			t.Fatalf("removed %v after %d passes, before the grace period was over", h.swept, i)
		}
		h.pass(interval)
	}
	if len(h.swept) != 1 {
		t.Fatalf("removed %v after the grace period of passes, want the entry", h.swept)
	}
	got := &corev1.PersistentVolumeClaim{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Namespace: sweepNS, Name: ModelCachePVCName}, got); err != nil {
		t.Fatal(err)
	}
	if look, there := got.Annotations[AnnotationOrphanLastLook]; there {
		t.Errorf("last look = %q on a claim with no clocks, want the annotation gone", look)
	}
}

// The clock holds a bounded number of entries: one more is not recorded, or
// announced, until there is room.
func TestOrphanSweepClockIsBounded(t *testing.T) {
	const first = "0000000000000000"
	at := sweepStart.Add(-time.Hour).Format(time.RFC3339)
	clocks := map[string]string{}
	for i := 0; len(clocks) < orphanMaxClocks; i++ {
		clocks[cachekey.Compute(strings.Repeat("z", i+1))] = at
	}
	raw, err := json.Marshal(clocks)
	if err != nil {
		t.Fatal(err)
	}
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	pvc.Annotations = sweepClock(string(raw))
	h := newSweepHarness(t, pvc)
	h.listing, h.more = []string{first}, true
	h.pass(0)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != orphanMaxClocks || seen[first] != "" {
		t.Errorf("first seen holds %d entries, the new one %q; want %d and not the new one", len(seen), seen[first], orphanMaxClocks)
	}
	if ev := h.events(); len(ev) != 0 {
		t.Errorf("events = %v, want none for an entry that got no clock", ev)
	}
}

// A pass says once what it removed from a claim, once what is in use and
// once what it could not remove, however many entries: Kubernetes folds
// events on one object that differ only in their text.
func TestOrphanSweepSaysOnceWhatAPassDid(t *testing.T) {
	var keys []string
	for i := 0; i < 9; i++ {
		keys = append(keys, cachekey.Compute(strings.Repeat("w", i+1)))
	}
	sort.Strings(keys)
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName),
		sweepPod("reader-a", ModelCachePVCName, "", nil, "/models/"+keys[7]),
		sweepPod("reader-b", ModelCachePVCName, "", nil, "/models/"+keys[8]))
	h.listing = keys
	h.sweep = func(paths []string) string {
		out := ""
		for i, p := range paths {
			switch {
			case i < 3:
				out += "removed " + p + " 1024\n"
			case i < 5:
				out += "left " + p + "\n"
			default:
				out += "absent " + p + "\n"
			}
		}
		return out
	}
	h.pass(0)
	h.events()
	h.pass(sweepGrace)
	ev := h.events()
	if len(ev) != 3 {
		t.Fatalf("%d events, want three: %v", len(ev), ev)
	}
	if !hasEvent(ev, "Normal", ReasonOrphanCacheReclaimed, "Removed 3 orphaned cache entries (3Mi in all) from claim "+ModelCachePVCName,
		keys[0]+" (1Mi), "+keys[1]+" (1Mi), "+keys[2]+" (1Mi)") {
		t.Errorf("events = %v, want one removal event with the three entries and their sizes", ev)
	}
	if !hasEvent(ev, "Normal", ReasonOrphanCacheWaiting, "2 orphaned cache entries on claim "+ModelCachePVCName+" are kept",
		keys[7]+" (Pod reader-a uses it), "+keys[8]+" (Pod reader-b uses it)") {
		t.Errorf("events = %v, want one event for the two entries in use", ev)
	}
	if !hasEvent(ev, "Warning", ReasonOrphanCacheLeftBehind, "could not remove 2 orphaned cache entries from claim "+ModelCachePVCName,
		"("+keys[3]+", "+keys[4]+")", "llmkube cache clear --orphaned -n "+sweepNS) {
		t.Errorf("events = %v, want one Warning for the two entries left", ev)
	}
	// Removed and absent entries are off the clock; left and used ones stay.
	seen := h.seen(t, sweepNS, ModelCachePVCName)
	if len(seen) != 4 || seen[keys[3]] == "" || seen[keys[4]] == "" || seen[keys[7]] == "" || seen[keys[8]] == "" {
		t.Errorf("first seen = %v, want the two left and the two in use", seen)
	}
}

// A removal Job that failed half way has still reported what it removed:
// that is counted, announced and taken off the clock.
func TestOrphanSweepRemovalStoppedHalfWay(t *testing.T) {
	keys := []string{sweepGone, sweepOther}
	sort.Strings(keys)
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = keys
	h.sweep = func(paths []string) string { return "removed " + paths[0] + " 2048\n" }
	h.sweepErr = errors.New("did not succeed")
	counter := metrics.ModelCacheOrphanReclaimedBytesTotal.WithLabelValues(sweepNS, ModelCachePVCName)
	before := testutil.ToFloat64(counter)
	h.pass(0)
	h.events()
	h.pass(sweepGrace)
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != 1 || seen[keys[1]] == "" {
		t.Errorf("first seen = %v, want only the entry that was not reported", seen)
	}
	if ev := h.events(); !hasEvent(ev, "Normal", ReasonOrphanCacheReclaimed, keys[0]+" (2Mi)") || len(ev) != 1 {
		t.Errorf("events = %v, want the one removal", ev)
	}
	if got := testutil.ToFloat64(counter) - before; got != 2048*1024 {
		t.Errorf("bytes reclaimed went up by %v, want %d", got, 2048*1024)
	}
	// The pass over the claim fails, so the log names it.
	pvc := &corev1.PersistentVolumeClaim{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Namespace: sweepNS, Name: ModelCachePVCName}, pvc); err != nil {
		t.Fatal(err)
	}
	if err := h.sweepClaim(context.Background(), pvc); !errors.Is(err, h.sweepErr) {
		t.Errorf("sweepClaim = %v, want the error of the removal", err)
	}
}

// On a claim the controller does not mount, a directory of the same name
// under its own cache path is not the entry: the controller leaves it and the
// Job removes the entry.
func TestOrphanSweepControllerRemovesOnlyOnItsClaim(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, sweepGone), 0o755); err != nil {
		t.Fatal(err)
	}
	h.ControllerClaim = types.NamespacedName{Namespace: "llmkube-system", Name: ModelCachePVCName}
	h.ControllerCachePath = root
	h.listing = []string{sweepGone}
	h.pass(0)
	h.pass(sweepGrace)
	if _, err := os.Stat(filepath.Join(root, sweepGone)); err != nil {
		t.Errorf("the controller removed a directory for another claim's entry: %v", err)
	}
	if want := [][]string{{"/models/" + sweepGone}}; !reflect.DeepEqual(h.swept, want) {
		t.Errorf("removal Jobs took %v, want %v", h.swept, want)
	}
}

// The Job goes to the node of a pod that is on one, also when the first pod
// on the claim has none yet.
func TestOrphanSweepPlacementSkipsAPendingPod(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName, corev1.ReadWriteOnce)
	pods := []corev1.Pod{*sweepPod("pending", pvc.Name, "", nil), *sweepPod("serving", pvc.Name, "node-b", nil)}
	if node, ok := placement(pvc, pods); !ok || node != "node-b" {
		t.Errorf("placement = %q, %v; want node-b", node, ok)
	}
}

// What both Jobs carry beside the restricted profile: the group change only
// where the root differs, the report read from the file, and a memory limit.
func TestOrphanSweepJobFields(t *testing.T) {
	s := &OrphanSweeper{DefaultFSGroup: 3000}
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	for _, job := range []*batchv1.Job{s.buildListJob(pvc, "", ""), s.buildSweepJob(pvc, "", []string{"/models/" + sweepGone})} {
		spec := job.Spec.Template.Spec
		if p := spec.SecurityContext.FSGroupChangePolicy; p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
			t.Errorf("Job %s: fsGroupChangePolicy %v, want OnRootMismatch: a full walk of a model cache takes minutes", job.Name, p)
		}
		c := spec.Containers[0]
		if c.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
			t.Errorf("Job %s: termination message policy %s, want File: the report is the file, never the log", job.Name, c.TerminationMessagePolicy)
		}
		if c.Resources.Limits.Memory().IsZero() || c.Resources.Requests.Memory().IsZero() {
			t.Errorf("Job %s: resources %v, want a memory request and limit", job.Name, c.Resources)
		}
	}
}

// A Job that finished without a pod that reported is not a success.
func TestOrphanSweepJobWithoutAReport(t *testing.T) {
	ctx := context.Background()
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	h := newSweepHarness(t, pvc)
	h.runJob, h.poll = nil, time.Millisecond
	job := h.buildListJob(pvc, "", "")
	if err := h.client.Create(ctx, job); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := h.client.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	bounded, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	if got, err := h.finishJob(bounded, job); err == nil || !strings.Contains(err.Error(), "did not succeed") || got != "" {
		t.Errorf("finishJob = %q, %v; want no message and did not succeed", got, err)
	}
	if err := h.client.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Job is still there (err %v)", err)
	}
}

// The log has a line for every entry removed, with its key and size.
func TestOrphanSweepLogsEachRemoval(t *testing.T) {
	keys := []string{sweepGone, sweepOther}
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	var lines []string
	h.Log = funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
	h.listing = keys
	h.pass(0)
	h.pass(sweepGrace)
	for _, key := range keys {
		found := false
		for _, line := range lines {
			found = found || (strings.Contains(line, "removed an orphaned cache entry") &&
				strings.Contains(line, `"key"="`+key+`"`) && strings.Contains(line, `"bytes"=1048576`) &&
				strings.Contains(line, `"claim"="`+ModelCachePVCName+`"`) && strings.Contains(line, `"by"="job"`))
		}
		if !found {
			t.Errorf("no log line for the removal of %s in %q", key, lines)
		}
	}
}

// blockedReader serves every list but the Models', which waits for its
// context or for release.
type blockedReader struct {
	client.Reader
	release chan struct{}
}

func (b *blockedReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*inferencev1alpha1.ModelList); !ok {
		return b.Reader.List(ctx, list, opts...)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.release:
		return errors.New("released by the test")
	}
}

// What the sweep does under the stager lock is bounded: a read or a create
// that hangs ends with the time limit, and the lock is free again.
func TestOrphanSweepLockIsBounded(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	remove := func(t *testing.T, h *sweepHarness) error {
		t.Helper()
		spy := &lockSpy{}
		h.StagerStart, h.lockedTimeout = spy, 30*time.Millisecond
		done := make(chan error, 1)
		go func() {
			_, err := h.remove(context.Background(), pvc, "", []string{sweepGone})
			done <- err
		}()
		select {
		case err := <-done:
			if spy.held {
				t.Error("the lock is still held")
			}
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("the removal hangs with the lock held")
			return nil
		}
	}
	t.Run("a read that hangs", func(t *testing.T) {
		h := newSweepHarness(t, pvc)
		h.APIReader = &blockedReader{Reader: h.client, release: release}
		if err := remove(t, h); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("remove = %v, want the time limit", err)
		}
		if len(h.swept) != 0 {
			t.Errorf("removal Jobs ran: %v", h.swept)
		}
	})
	t.Run("a create that hangs", func(t *testing.T) {
		h := newSweepHarnessWith(t, interceptor.Funcs{
			Create: func(ctx context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					return errors.New("released by the test")
				}
			},
		}, pvc)
		h.runJob, h.poll = nil, time.Millisecond
		if err := remove(t, h); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("remove = %v, want the time limit", err)
		}
	})
}

// Entries a removal Job could not remove are tried after the others: they
// never fill the Jobs and keep the rest waiting.
func TestOrphanSweepLeftEntriesGoLast(t *testing.T) {
	var keys []string
	for i := 0; i < cachekey.MaxSwept+5; i++ {
		keys = append(keys, cachekey.Compute(strings.Repeat("l", i+1)))
	}
	sort.Strings(keys)
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = keys
	stuck := map[string]bool{}
	for _, key := range keys[:cachekey.MaxSwept] {
		stuck["/models/"+key] = true
	}
	h.sweep = func(paths []string) string {
		out := ""
		for _, p := range paths {
			if stuck[p] {
				out += "left " + p + "\n"
			} else {
				out += "removed " + p + " 1\n"
			}
		}
		return out
	}
	h.pass(0)
	h.pass(sweepGrace)
	h.pass(time.Minute)
	if len(h.swept) != 2 || len(h.swept[1]) != cachekey.MaxSwept {
		t.Fatalf("removal Jobs took %v, want two of %d", h.swept, cachekey.MaxSwept)
	}
	for i, key := range keys[cachekey.MaxSwept:] {
		if h.swept[0][i] == "/models/"+key || h.swept[1][i] != "/models/"+key {
			t.Fatalf("the second Job starts with %v, want the entries the first did not try: %v",
				h.swept[1][:5], keys[cachekey.MaxSwept:])
		}
	}
	if seen := h.seen(t, sweepNS, ModelCachePVCName); len(seen) != cachekey.MaxSwept {
		t.Errorf("%d clocks left, want those of the %d entries that could not be removed", len(seen), cachekey.MaxSwept)
	}
	// All of them stay last, also the ones the second Job had no room for.
	id := types.NamespacedName{Namespace: sweepNS, Name: ModelCachePVCName}
	for _, key := range keys[:cachekey.MaxSwept] {
		if !h.leftBefore[id][key] {
			t.Fatalf("%s is no longer known as left behind", key)
		}
	}
}

// A claim this process looked at on its previous pass keeps its clocks,
// however long ago that was; a pass that could not look is a gap.
func TestOrphanSweepSlowPassesKeepTheClocks(t *testing.T) {
	h := newSweepHarness(t, sweepClaimObj(sweepNS, ModelCachePVCName))
	h.listing = []string{sweepGone}
	h.pass(0)
	h.pass(sweepGrace)
	if want := [][]string{{"/models/" + sweepGone}}; !reflect.DeepEqual(h.swept, want) {
		t.Fatalf("removals = %v, want %v: the claim was looked at on the pass before", h.swept, want)
	}

	h.listing = []string{sweepOther}
	h.pass(time.Minute)
	h.listErr = errors.New("the listing pod did not start")
	h.pass(sweepGrace)
	h.listErr = nil
	h.pass(sweepGrace)
	if len(h.swept) != 1 {
		t.Errorf("removals = %v, want no second one: the pass before could not look, so the clock starts over", h.swept)
	}
	if seen := h.seen(t, sweepNS, ModelCachePVCName); seen[sweepOther] != h.clock.Format(time.RFC3339) {
		t.Errorf("first seen = %v, want %s since this pass", seen, sweepOther)
	}
}

// An entry is removed only when this process has seen it orphaned in an
// earlier listing, also where one listing does not reach every entry.
func TestOrphanSweepRemovesOnlyWhatItHasSeenBefore(t *testing.T) {
	keys := []string{sweepGone, sweepOther}
	sort.Strings(keys)
	longAgo := sweepStart.Add(-10 * sweepGrace).Format(time.RFC3339)
	raw, err := json.Marshal(map[string]string{keys[0]: longAgo, keys[1]: longAgo})
	if err != nil {
		t.Fatal(err)
	}
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	pvc.Annotations = sweepClock(string(raw))
	h := newSweepHarness(t, pvc)

	h.listing, h.more = keys[:1], true
	h.pass(0)
	h.listing, h.more = keys[1:], false
	h.pass(time.Minute)
	if len(h.swept) != 0 {
		t.Fatalf("removals = %v, want none: each entry was listed once by this process", h.swept)
	}
	h.listing = keys
	h.pass(time.Minute)
	if want := [][]string{{"/models/" + keys[0], "/models/" + keys[1]}}; !reflect.DeepEqual(h.swept, want) {
		t.Errorf("removals = %v, want %v on the second look at them", h.swept, want)
	}
}

// What the controller removes itself counts against the entries of one pass.
func TestOrphanSweepControllerRemovalsAreCapped(t *testing.T) {
	const operatorNS = "llmkube-system"
	h := newSweepHarness(t, sweepClaimObj(operatorNS, ModelCachePVCName))
	root := t.TempDir()
	for i := 0; i < cachekey.MaxSwept+5; i++ {
		key := cachekey.Compute(strings.Repeat("c", i+1))
		h.listing = append(h.listing, key)
		if err := os.Mkdir(filepath.Join(root, key), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(h.listing)
	h.ControllerClaim = types.NamespacedName{Namespace: operatorNS, Name: ModelCachePVCName}
	h.ControllerCachePath = root
	h.pass(0)
	h.pass(sweepGrace)
	left, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 5 || len(h.swept) != 0 {
		t.Errorf("%d directories left and removal Jobs %v; want 5 and none: one pass takes %d entries", len(left), h.swept, cachekey.MaxSwept)
	}
}

// A create that fails may have reached the server: the Job is deleted, so
// none runs whose report nobody reads.
func TestOrphanSweepDropsAJobWhoseCreateFailed(t *testing.T) {
	pvc := sweepClaimObj(sweepNS, ModelCachePVCName)
	var policies []metav1.DeletionPropagation
	h := newSweepHarnessWith(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*batchv1.Job); ok {
				return errors.New("the answer was lost")
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			applied := (&client.DeleteOptions{}).ApplyOptions(opts)
			if applied.PropagationPolicy != nil {
				policies = append(policies, *applied.PropagationPolicy)
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, pvc)
	h.runJob, h.poll = nil, time.Millisecond
	if _, err := h.remove(context.Background(), pvc, "", []string{sweepGone}); err == nil {
		t.Fatal("remove succeeded, want the error of the create")
	}
	// The leftover of an earlier pass and the Job itself, each in the
	// foreground: the name stays taken until the pod is gone.
	if want := []metav1.DeletionPropagation{metav1.DeletePropagationForeground, metav1.DeletePropagationForeground}; !reflect.DeepEqual(policies, want) {
		t.Errorf("deletions = %v, want %v", policies, want)
	}
	jobs := &batchv1.JobList{}
	if err := h.client.List(context.Background(), jobs); err != nil || len(jobs.Items) != 0 {
		t.Errorf("Jobs left behind: %d (err %v)", len(jobs.Items), err)
	}
}

// A Go-mode downloader names its cache directory in its plan, which is an
// argument: the pod counts as a user of that entry.
func TestPodNamesReadsAPlan(t *testing.T) {
	spec := &corev1.PodSpec{InitContainers: []corev1.Container{{
		Name: "model-downloader",
		Args: []string{"fetch", "--plan=" + renderPlanArg(modelfetch.Plan{CacheDir: "/models/" + sweepGone})},
	}}}
	if !podNames(spec, sweepGone) || podNames(spec, sweepOther) {
		t.Errorf("podNames on a plan: %v for its entry, %v for another; want true and false",
			podNames(spec, sweepGone), podNames(spec, sweepOther))
	}
}

func TestOrphanSweepSizeText(t *testing.T) {
	for bytes, want := range map[int64]string{0: "0", 1: "1Ki", 1024: "1Ki", 1185376: "1158Ki", 3 << 20: "3Mi", 5 << 30: "5Gi"} {
		if got := sizeText(bytes); got != want {
			t.Errorf("sizeText(%d) = %s, want %s", bytes, got, want)
		}
	}
}
