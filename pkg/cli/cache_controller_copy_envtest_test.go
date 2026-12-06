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
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

// These tests drive the commands' entry points against a namespace shaped
// like the operator's: the operator's Deployment mounts the shared cache
// claim, and a local-source Model lives in another namespace.

const copyStale = "deadbeef01234567"

func copyEnvClient(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	scheme := cacheListEnvScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return c
}

// seedOperatorNamespace creates namespace with the shared cache claim and the
// operator's Deployment that mounts it, and a local-source Model in
// modelNamespace. It returns the cache key of the controller's copy.
func seedOperatorNamespace(t *testing.T, cfg *rest.Config, namespace, modelNamespace, source string) string {
	t.Helper()
	ctx := context.Background()
	c := copyEnvClient(t, cfg)
	for _, name := range []string{namespace, modelNamespace} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatalf("create namespace: %v", err)
		}
	}
	pvc := cacheClaim()
	pvc.Namespace = namespace
	if err := c.Create(ctx, pvc); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	if err := c.Create(ctx, copyController(namespace, modelCachePVCName)); err != nil {
		t.Fatalf("create the operator's Deployment: %v", err)
	}
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: modelNamespace},
		Spec:       inferencev1alpha1.ModelSpec{Source: source},
	}
	if err := c.Create(ctx, model); err != nil {
		t.Fatalf("create model: %v", err)
	}
	return cachekey.Compute(source)
}

// The reported failure: `cache clear --orphaned` in the operator's namespace
// removed the controller's copy of a local-source Model of another namespace.
func TestCacheClearOrphanedKeepsTheControllerCopy(t *testing.T) {
	cfg := cacheListEnvtest(t)
	pointKubeconfigAt(t, cfg)
	ns := "copy-clear-operator"
	key := seedOperatorNamespace(t, cfg, ns, "copy-clear-team", "/models/local-src/clear.gguf")

	var removals []string
	fakePurgeExec(t, func(command []string) (string, error) {
		if len(command) < 3 || command[1] != "-c" {
			return "", nil
		}
		if strings.Contains(command[2], "ls -1 /models") {
			return key + "\n" + copyStale + "\n", nil
		}
		removals = append(removals, command[2])
		return "", nil
	}, &[][]string{})

	var err error
	captureStdout(t, func() {
		err = runCacheClear(&cacheClearOptions{namespace: ns, orphaned: true, force: true})
	})
	if err != nil {
		t.Fatalf("runCacheClear: %v", err)
	}
	removed := strings.Join(removals, "\n")
	if !strings.Contains(removed, "'/models/"+copyStale+"'") {
		t.Errorf("the entry no Model uses was not removed: %q", removed)
	}
	if strings.Contains(removed, key) {
		t.Errorf("the controller's copy %s was removed: %q", key, removed)
	}
}

// The same through the prompt: a local-source Model created while the prompt
// is open keeps its copy, though the command had read the Models before it
// asked.
func TestCacheClearOrphanedKeepsACopyMadeDuringThePrompt(t *testing.T) {
	cfg := cacheListEnvtest(t)
	pointKubeconfigAt(t, cfg)
	ns := "copy-prompt-operator"
	key := seedOperatorNamespace(t, cfg, ns, "copy-prompt-team", "/models/local-src/prompt.gguf")
	const late = "/models/local-src/prompt-late.gguf"
	lateKey := cachekey.Compute(late)

	prompts := 0
	answerPrompt(t, &prompts, func() bool {
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: "copy-prompt-team"},
			Spec:       inferencev1alpha1.ModelSpec{Source: late},
		}
		if err := copyEnvClient(t, cfg).Create(context.Background(), model); err != nil {
			t.Fatalf("create the Model during the prompt: %v", err)
		}
		return true
	})
	var removals []string
	fakePurgeExec(t, func(command []string) (string, error) {
		if len(command) < 3 || command[1] != "-c" {
			return "", nil
		}
		if strings.Contains(command[2], "ls -1 /models") {
			return key + "\n" + lateKey + "\n" + copyStale + "\n", nil
		}
		removals = append(removals, command[2])
		return "", nil
	}, &[][]string{})

	var err error
	captureStdout(t, func() {
		err = runCacheClear(&cacheClearOptions{namespace: ns, orphaned: true})
	})
	if err != nil {
		t.Fatalf("runCacheClear: %v", err)
	}
	removed := strings.Join(removals, "\n")
	if prompts != 1 || !strings.Contains(removed, "'/models/"+copyStale+"'") {
		t.Errorf("prompts = %d, removed %q; want one prompt and the entry no Model uses removed", prompts, removed)
	}
	if strings.Contains(removed, key) || strings.Contains(removed, lateKey) {
		t.Errorf("a copy in use was removed (%s before the prompt, %s during it): %q", key, lateKey, removed)
	}
}

// A no at the prompt: nothing is run on the claim.
func TestCacheClearOrphanedDoesNothingOnANo(t *testing.T) {
	cfg := cacheListEnvtest(t)
	pointKubeconfigAt(t, cfg)
	ns := "copy-no-operator"
	seedOperatorNamespace(t, cfg, ns, "copy-no-team", "/models/local-src/no.gguf")

	prompts := 0
	answerPrompt(t, &prompts, func() bool { return false })
	var commands [][]string
	fakePurgeExec(t, func([]string) (string, error) { return copyStale + "\n", nil }, &commands)

	var err error
	out := captureStdout(t, func() {
		err = runCacheClear(&cacheClearOptions{namespace: ns, orphaned: true})
	})
	if err != nil || prompts != 1 || !strings.Contains(out, "Cancelled.") {
		t.Errorf("err = %v, prompts = %d, output %q; want one prompt and a cancel", err, prompts, out)
	}
	if len(commands) != 0 {
		t.Errorf("commands were run on the claim after a no: %v", commands)
	}
}

// `cache list` in the operator's namespace shows the controller's copy as
// active with the Model it is for, and `--orphaned` leaves it out.
func TestCacheListShowsTheControllerCopyAsActive(t *testing.T) {
	cfg := cacheListEnvtest(t)
	pointKubeconfigAt(t, cfg)
	ns := "copy-list-operator"
	key := seedOperatorNamespace(t, cfg, ns, "copy-list-team", "/models/local-src/list.gguf")

	fakePurgeExec(t, func(command []string) (string, error) {
		if len(command) == 3 && strings.Contains(command[2], "du -sb") {
			return "1024\t/models/" + key + "/\n2048\t/models/" + copyStale + "/\n", nil
		}
		return "", nil
	}, &[][]string{})

	var err error
	out := captureStdout(t, func() { err = runCacheList(ns, false, false) })
	if err != nil {
		t.Fatalf("runCacheList: %v", err)
	}
	var copyLine, staleLine string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.Contains(line, key):
			copyLine = line
		case strings.Contains(line, copyStale):
			staleLine = line
		}
	}
	if !strings.Contains(copyLine, "copy-list-team/local") || strings.Contains(copyLine, statusOrphaned) {
		t.Errorf("the controller's copy is listed as %q, want active for copy-list-team/local\n%s", copyLine, out)
	}
	if !strings.Contains(staleLine, statusOrphaned) {
		t.Errorf("the entry no Model uses is listed as %q, want orphaned\n%s", staleLine, out)
	}

	out = captureStdout(t, func() { err = runCacheList(ns, false, true) })
	if err != nil {
		t.Fatalf("runCacheList --orphaned: %v", err)
	}
	if strings.Contains(out, key) || !strings.Contains(out, copyStale) {
		t.Errorf("--orphaned lists the controller's copy or misses the real orphan:\n%s", out)
	}
}

// A Model of the operator's namespace and a Model of another namespace on the
// same source share one copy. `cache list` names both on its line: it is
// what a user reads before `cache clear --model`.
func TestCacheListNamesEveryModelOfASharedCopy(t *testing.T) {
	cfg := cacheListEnvtest(t)
	pointKubeconfigAt(t, cfg)
	ns := "copy-shared-operator"
	const source = "/models/local-src/shared.gguf"
	key := seedOperatorNamespace(t, cfg, ns, "copy-shared-team", source)

	ctx := context.Background()
	c := copyEnvClient(t, cfg)
	own := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "own-with-a-long-model-name", Namespace: ns},
		Spec:       inferencev1alpha1.ModelSpec{Source: source},
	}
	if err := c.Create(ctx, own); err != nil {
		t.Fatalf("create model: %v", err)
	}
	own.Status.CacheKey = key
	if err := c.Status().Update(ctx, own); err != nil {
		t.Fatalf("set the cache key: %v", err)
	}

	fakePurgeExec(t, func(command []string) (string, error) {
		if len(command) == 3 && strings.Contains(command[2], "du -sb") {
			return "1024\t/models/" + key + "/\n", nil
		}
		return "", nil
	}, &[][]string{})

	var err error
	out := captureStdout(t, func() { err = runCacheList(ns, false, false) })
	if err != nil {
		t.Fatalf("runCacheList: %v", err)
	}
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, key) {
			line = l
		}
	}
	// Longer than the cut of the MODELS cell, and shown in full.
	const want = "own-with-a-long-model-name, copy-shared-team/local"
	if !strings.Contains(line, want) || strings.Contains(line, ns+"/own") {
		t.Errorf("the shared copy is listed as %q, want its Models as %q\n%s", line, want, out)
	}
}

// A user who may do everything in the operator's namespace and may not list
// the Models of every namespace cannot tell the controller's copies from
// orphans: `cache clear --orphaned` refuses, before it asks or removes
// anything.
func TestCacheClearOrphanedRefusesWithoutTheModelsOfEveryNamespace(t *testing.T) {
	cfg := cacheListEnvtest(t)
	ns := "copy-refuse-operator"
	seedOperatorNamespace(t, cfg, ns, "copy-refuse-team", "/models/local-src/refuse.gguf")

	ctx := context.Background()
	c := copyEnvClient(t, cfg)
	subject := rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "namespace-admin"}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "everything-here"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "everything-here"},
		Subjects:   []rbacv1.Subject{subject},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatalf("create %T: %v", obj, err)
		}
	}
	user, err := cacheListEnv.AddUser(envtest.User{Name: subject.Name}, cfg)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}
	pointKubeconfigAt(t, user.Config())

	var commands [][]string
	fakePurgeExec(t, func([]string) (string, error) { return "", nil }, &commands)

	// force is off: reaching the prompt would read stdin, which answers no,
	// and the command would return nil.
	out := captureStdout(t, func() {
		err = runCacheClear(&cacheClearOptions{namespace: ns, orphaned: true})
	})
	if err == nil || !strings.Contains(err.Error(), "refusing to clear orphaned entries") ||
		!strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("runCacheClear = %v, want a refusal that carries the API server's reason\n%s", err, out)
	}
	if len(commands) != 0 {
		t.Errorf("commands were run on the claim after the refusal: %v", commands)
	}
}
