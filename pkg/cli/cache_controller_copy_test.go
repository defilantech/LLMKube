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
// set, and fails a list of Deployments with deploymentsDenied when that is
// set.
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
// for. An entry the namespace's own Models already account for keeps their
// names, is not replaced, and gains the Models of other namespaces that
// share its source: a user who reads the listing before `cache clear
// --model own` sees whose copy that removes. A Model of the namespace is
// named without the prefix, as the entry's own are.
func TestAddControllerCopies(t *testing.T) {
	key, own := cachekey.Compute(copyLocal), cachekey.Compute("/models/local-src/own.gguf")
	seeded := &CacheEntry{CacheKey: own, ModelNames: []string{"own"}, Status: statusActive, SizeHuman: "1 GiB"}
	entries := map[string]*CacheEntry{own: seeded}
	copies := map[string]*CacheEntry{
		key: {CacheKey: key, ModelNames: []string{"team-a/local"}, Status: statusActive},
		own: {CacheKey: own, Status: statusActive, ModelNames: []string{
			// "own" is the entry's own Model; "unseeded" is a Model of the
			// namespace the entry does not name; the last two are elsewhere, one
			// of them with the name of the entry's own Model.
			copyOperatorNS + "/own", copyOperatorNS + "/unseeded", "team-a/own", "team-b/shared",
		}},
	}
	addControllerCopies(entries, copies, copyOperatorNS)
	if len(entries) != 2 || entries[key] != copies[key] {
		t.Errorf("entries = %+v, want the copy of another namespace's Model added", entries)
	}
	want := []string{"own", "unseeded", "team-a/own", "team-b/shared"}
	if entries[own] != seeded || seeded.SizeHuman != "1 GiB" || !reflect.DeepEqual(seeded.ModelNames, want) {
		t.Errorf("the namespace's own entry = %+v, want it kept and naming %v", entries[own], want)
	}
}

// answerPrompt replaces the confirmation prompt for the test: it counts the
// prompts and answers with what during returns.
func answerPrompt(t *testing.T, prompts *int, during func() bool) {
	t.Helper()
	orig := confirm
	t.Cleanup(func() { confirm = orig })
	confirm = func(string) bool {
		*prompts++
		return during()
	}
}

// The prompt stays open for as long as the user reads it. A local-source
// Model created meanwhile has a copy on the claim, so the keys to keep are
// the ones read after the answer, not the ones the prompt was shown on.
func TestConfirmedOrphanActiveKeysReadsAgainAfterThePrompt(t *testing.T) {
	ctx := context.Background()
	const late = "/models/local-src/late.gguf"
	lists, prompts := 0, 0
	c := copyClient(nil, nil, &lists,
		copyCacheClaim(copyOperatorNS),
		copyController(copyOperatorNS, modelCachePVCName),
		copyModel("team-a", "local", copyLocal),
	)
	answerPrompt(t, &prompts, func() bool {
		if lists != 1 {
			t.Errorf("the Models of every namespace were listed %d times before the prompt, want 1", lists)
		}
		if err := c.Create(ctx, copyModel("team-b", "late", late)); err != nil {
			t.Fatalf("create the Model during the prompt: %v", err)
		}
		return true
	})

	active, confirmed, err := confirmedOrphanActiveKeys(ctx, c, copyOperatorNS, false)
	if err != nil || !confirmed {
		t.Fatalf("confirmed = %v, err = %v; want a yes", confirmed, err)
	}
	want := map[string]bool{cachekey.Compute(copyLocal): true, cachekey.Compute(late): true}
	if !reflect.DeepEqual(active, want) {
		t.Errorf("active = %v, want %v: the copy of the Model created during the prompt is kept", active, want)
	}
	if prompts != 1 || lists != 2 {
		t.Errorf("prompts = %d, cluster-wide lists = %d; want 1 and 2", prompts, lists)
	}
}

// What the prompt does not change: no prompt and one read with force, no
// keys after a no, and no prompt at all when the first read is refused.
func TestConfirmedOrphanActiveKeysWithoutASecondRead(t *testing.T) {
	ctx := context.Background()
	objs := []client.Object{
		copyCacheClaim(copyOperatorNS),
		copyController(copyOperatorNS, modelCachePVCName),
		copyModel("team-a", "local", copyLocal),
	}
	want := map[string]bool{cachekey.Compute(copyLocal): true}

	lists, prompts := 0, 0
	answerPrompt(t, &prompts, func() bool { return false })
	active, confirmed, err := confirmedOrphanActiveKeys(ctx, copyClient(nil, nil, &lists, objs...), copyOperatorNS, true)
	if err != nil || !confirmed || !reflect.DeepEqual(active, want) || prompts != 0 || lists != 1 {
		t.Errorf("force: active = %v, confirmed = %v, err = %v, prompts = %d, lists = %d; want %v, no prompt, one read",
			active, confirmed, err, prompts, lists, want)
	}

	lists, prompts = 0, 0
	active, confirmed, err = confirmedOrphanActiveKeys(ctx, copyClient(nil, nil, &lists, objs...), copyOperatorNS, false)
	if err != nil || confirmed || active != nil || prompts != 1 || lists != 1 {
		t.Errorf("a no: active = %v, confirmed = %v, err = %v, prompts = %d, lists = %d; want no keys, one prompt, one read",
			active, confirmed, err, prompts, lists)
	}

	lists, prompts = 0, 0
	denied := copyClient(errors.New("models is forbidden"), nil, &lists, objs...)
	active, confirmed, err = confirmedOrphanActiveKeys(ctx, denied, copyOperatorNS, false)
	if err == nil || confirmed || active != nil || prompts != 0 || lists != 1 {
		t.Errorf("refused: active = %v, confirmed = %v, err = %v, prompts = %d, lists = %d; want an error and no prompt",
			active, confirmed, err, prompts, lists)
	}
}

// What was in use before the prompt is still kept after it, whatever the
// second read says: a Model deleted while the prompt is open, and an
// operator whose Deployment is gone at the second read (a reinstall, a
// replace), cost no copy in this run.
func TestConfirmedOrphanActiveKeysKeepsWhatEitherReadSaw(t *testing.T) {
	ctx := context.Background()
	const late = "/models/local-src/late.gguf"
	for name, during := range map[string]func(t *testing.T, c client.Client){
		"a Model deleted during the prompt": func(t *testing.T, c client.Client) {
			if err := c.Delete(ctx, copyModel("team-a", "local", copyLocal)); err != nil {
				t.Fatalf("delete the Model: %v", err)
			}
		},
		"the operator's Deployment gone at the second read": func(t *testing.T, c client.Client) {
			if err := c.Delete(ctx, copyController(copyOperatorNS, modelCachePVCName)); err != nil {
				t.Fatalf("delete the Deployment: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			lists, prompts := 0, 0
			c := copyClient(nil, nil, &lists,
				copyCacheClaim(copyOperatorNS),
				copyController(copyOperatorNS, modelCachePVCName),
				copyModel("team-a", "local", copyLocal),
				copyModel("team-b", "late", late),
			)
			answerPrompt(t, &prompts, func() bool {
				during(t, c)
				return true
			})
			active, confirmed, err := confirmedOrphanActiveKeys(ctx, c, copyOperatorNS, false)
			if err != nil || !confirmed || prompts != 1 {
				t.Fatalf("confirmed = %v, err = %v, prompts = %d; want a yes after one prompt", confirmed, err, prompts)
			}
			want := map[string]bool{cachekey.Compute(copyLocal): true, cachekey.Compute(late): true}
			if !reflect.DeepEqual(active, want) {
				t.Errorf("active = %v, want %v: what the first read saw in use is kept", active, want)
			}
		})
	}
}

// The MODELS cell is cut at 40 characters, but never where a namespace's
// listing names Models of other namespaces: a cut there hides whose copy a
// `cache clear --model` takes.
func TestModelsColumn(t *testing.T) {
	local := []string{"qwen-coder-32b-q4", "qwen-coder-32b-q8", "qwen-coder-32b-f16"}
	shared := []string{"qwen-coder-32b-q4", "qwen-coder-32b-q8", "team-ml/qwen"}
	every := []string{"llmkube-system/qwen-coder-32b-q4", "team-ml/qwen-coder"}
	for _, tc := range []struct {
		name          string
		names         []string
		allNamespaces bool
		want          string
	}{
		{"short", []string{"own", "team-a/local"}, false, "own, team-a/local"},
		{"long, the namespace's own Models only", local, false, "qwen-coder-32b-q4, qwen-coder-32b-q8,..."},
		{"long, with a Model of another namespace", shared, false, "qwen-coder-32b-q4, qwen-coder-32b-q8, team-ml/qwen"},
		{"long, in the listing of all namespaces", every, true, "llmkube-system/qwen-coder-32b-q4, tea..."},
	} {
		if got := modelsColumn(tc.names, tc.allNamespaces); got != tc.want {
			t.Errorf("%s: modelsColumn = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A user who loses the right to list the Models of every namespace while the
// prompt is open cannot tell the copies from orphans any more: the yes is
// not acted on with the keys read before it.
func TestConfirmedOrphanActiveKeysRefusesWhenTheSecondReadFails(t *testing.T) {
	ctx := context.Background()
	var denied error
	scheme := newCLIScheme()
	_ = appsv1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		copyCacheClaim(copyOperatorNS),
		copyController(copyOperatorNS, modelCachePVCName),
		copyModel("team-a", "local", copyLocal),
	).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lo := &client.ListOptions{}
			lo.ApplyOptions(opts)
			if _, ok := list.(*inferencev1alpha1.ModelList); ok && lo.Namespace == "" && denied != nil {
				return denied
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	prompts := 0
	answerPrompt(t, &prompts, func() bool {
		denied = errors.New("models is forbidden")
		return true
	})

	active, confirmed, err := confirmedOrphanActiveKeys(ctx, c, copyOperatorNS, false)
	if err == nil || confirmed || active != nil || prompts != 1 {
		t.Fatalf("active = %v, confirmed = %v, err = %v, prompts = %d; want a refusal after the one prompt",
			active, confirmed, err, prompts)
	}
	for _, want := range []string{"refusing to clear orphaned entries", "models is forbidden"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}
