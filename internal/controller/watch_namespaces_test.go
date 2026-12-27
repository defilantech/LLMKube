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
	"slices"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/watchscope"
)

// namespacedOperator sets up the shape a --watch-namespaces install has
// (#1600): an identity whose only grants are a Role in the watched namespace,
// and a second namespace it holds nothing in. It returns a rest.Config that
// acts as that identity, the watched namespace and the unwatched one. envtest
// itself runs as cluster-admin, so the restricted identity is what makes a
// list across all namespaces fail here the way it does in a real install.
func namespacedOperator(t *testing.T) (admin client.Client, restricted *rest.Config, watched, unwatched string) {
	t.Helper()
	return namespacedOperatorWith(t, []string{baseCRDPath})
}

// namespacedOperatorWith is namespacedOperator on the control plane for
// crdPaths, with extra added to the watched namespace's Role.
func namespacedOperatorWith(t *testing.T, crdPaths []string, extra ...rbacv1.PolicyRule) (admin client.Client, restricted *rest.Config, watched, unwatched string) {
	t.Helper()
	admin, cfg, _ := sharedTestEnv(t, crdPaths...)
	ctx := context.Background()
	watched = testNS
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "llmkube-unwatched-"}}
	if err := admin.Create(ctx, other); err != nil {
		t.Fatalf("create the unwatched namespace: %v", err)
	}
	unwatched = other.Name

	user := "watch-namespaces-" + watched
	readOnly := []string{"get", "list", "watch"}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "namespaced-operator", Namespace: watched},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{inferencev1alpha1.GroupVersion.Group}, Resources: []string{"models", "metalnodes"}, Verbs: readOnly},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: readOnly},
			{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: readOnly},
		},
	}
	role.Rules = append(role.Rules, extra...)
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "namespaced-operator", Namespace: watched},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T: %v", obj, err)
		}
	}
	restricted = rest.CopyConfig(cfg)
	restricted.Impersonate = rest.ImpersonationConfig{UserName: user}
	return admin, restricted, watched, unwatched
}

// startAndSync registers an informer for obj, runs c until the test ends, and
// reports whether the informer synced within d. The informer is registered
// before the start so the wait covers it: an informer that cannot list (a
// forbidden list is retried forever) leaves the wait to run out.
func startAndSync(t *testing.T, c cache.Cache, obj client.Object, d time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := c.GetInformer(ctx, obj); err != nil {
		cancel()
		t.Fatalf("register the %T informer: %v", obj, err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	syncCtx, cancelSync := context.WithTimeout(ctx, d)
	defer cancelSync()
	return c.WaitForCacheSync(syncCtx)
}

// TestWatchNamespacesCacheSyncsUnderNamespacedRoles is the feature's
// acceptance case: an operator that holds only a Role in its watched
// namespace gets a synced cache holding that namespace's objects and nothing
// else. The unscoped cache at the end is the control that shows the Role
// really is all the identity has: it is what every install ran before, and
// under the same Role it cannot sync.
//
// Falsification: make watchscope.DefaultNamespaces return nil. The scoped
// cache then lists Models across all namespaces, is forbidden, and the first
// GetInformer times out.
func TestWatchNamespacesCacheSyncsUnderNamespacedRoles(t *testing.T) {
	admin, restricted, watched, unwatched := namespacedOperator(t)
	ctx := context.Background()
	for _, ns := range []string{watched, unwatched} {
		model := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: "scoped", Namespace: ns},
			Spec:       inferencev1alpha1.ModelSpec{Source: "https://example.com/model.gguf"},
		}
		if err := admin.Create(ctx, model); err != nil {
			t.Fatalf("create Model in %s: %v", ns, err)
		}
	}

	scoped, err := cache.New(restricted, cache.Options{
		Scheme:            scheme.Scheme,
		DefaultNamespaces: watchscope.DefaultNamespaces([]string{watched}),
	})
	if err != nil {
		t.Fatalf("new scoped cache: %v", err)
	}
	if !startAndSync(t, scoped, &inferencev1alpha1.Model{}, 30*time.Second) {
		t.Fatalf("the namespace-scoped Model informer did not sync under a Role in %s", watched)
	}
	models := &inferencev1alpha1.ModelList{}
	if err := scoped.List(ctx, models); err != nil {
		t.Fatalf("list Models from the scoped cache: %v", err)
	}
	if len(models.Items) != 1 || models.Items[0].Namespace != watched {
		t.Errorf("scoped cache holds %d Models, want only %s/scoped: %v", len(models.Items), watched, modelKeys(models))
	}
	if err := scoped.Get(ctx, client.ObjectKey{Namespace: unwatched, Name: "scoped"}, &inferencev1alpha1.Model{}); err == nil {
		t.Errorf("the scoped cache served a Model from unwatched namespace %s", unwatched)
	}

	clusterWide, err := cache.New(restricted, cache.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatalf("new cluster-wide cache: %v", err)
	}
	if startAndSync(t, clusterWide, &inferencev1alpha1.Model{}, 5*time.Second) {
		t.Fatalf("a cluster-wide Model informer synced under a Role in one namespace; the fixture is not restricting anything")
	}
}

func modelKeys(list *inferencev1alpha1.ModelList) []string {
	out := make([]string, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, list.Items[i].Namespace+"/"+list.Items[i].Name)
	}
	return out
}

// TestMetalNodeLeaseCacheFollowsWatchNamespaces pins the one cache the
// manager's scope does not reach. The MetalNode controller builds a Lease
// cache of its own, so under per-namespace Roles it must be given the same
// namespaces or it lists Leases across the cluster, is forbidden, and never
// syncs; an unsynced cache holds the manager's start (#1597).
//
// Falsification: drop DefaultNamespaces from the cache.New call in
// MetalNodeReconciler.SetupWithManager. The Lease cache does not sync within
// the deadline.
func TestMetalNodeLeaseCacheFollowsWatchNamespaces(t *testing.T) {
	admin, restricted, watched, unwatched := namespacedOperator(t)
	ctx := context.Background()
	for _, ns := range []string{watched, unwatched} {
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Name: "mac-heartbeat", Namespace: ns,
			Labels: map[string]string{inferencev1alpha1.LabelMetalNode: "mac"},
		}}
		if err := admin.Create(ctx, lease); err != nil {
			t.Fatalf("create Lease in %s: %v", ns, err)
		}
	}

	namespaces := []string{watched}
	mgr, err := ctrl.NewManager(restricted, ctrl.Options{
		Scheme:  scheme.Scheme,
		Cache:   cache.Options{DefaultNamespaces: watchscope.DefaultNamespaces(namespaces)},
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Another test in this package registers the same controller name.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	r := &MetalNodeReconciler{
		Client:             mgr.GetClient(),
		Scheme:             mgr.GetScheme(),
		WatchNamespaces:    namespaces,
		InitContainerImage: "registry.local/curl:1",
		AllowedCIDRs:       mustAllowedCIDRs(t, DefaultMetalNodeAllowedCIDRs),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("set up the MetalNode controller: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(runCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("manager exited with an error: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Errorf("manager did not stop")
		}
	})

	leaseCache, ok := r.leaseReader.(cache.Cache)
	if !ok {
		t.Fatalf("leaseReader is %T, want the controller's Lease cache", r.leaseReader)
	}
	syncCtx, cancelSync := context.WithTimeout(ctx, 30*time.Second)
	defer cancelSync()
	if !leaseCache.WaitForCacheSync(syncCtx) {
		t.Fatalf("the MetalNode Lease cache did not sync under a Role in %s", watched)
	}
	// A read registers the Lease informer if the controller has not yet, and
	// waits for it, so it runs under the same deadline as the sync.
	if err := leaseCache.Get(syncCtx, client.ObjectKey{Namespace: watched, Name: "mac-heartbeat"}, &coordinationv1.Lease{}); err != nil {
		t.Errorf("the Lease in watched namespace %s is not in the Lease cache: %v", watched, err)
	}
	if err := leaseCache.Get(syncCtx, client.ObjectKey{Namespace: unwatched, Name: "mac-heartbeat"}, &coordinationv1.Lease{}); err == nil {
		t.Errorf("the Lease cache served a Lease from unwatched namespace %s", unwatched)
	}
}

// TestAgentGatewayPolicyCleanupUnderNamespacedRoles pins the AgentgatewayPolicy
// sweep under per-namespace Roles. The policies are unstructured, so the list
// skips the manager cache and goes to the API server; at cluster scope it is
// forbidden, which kept an AgentGateway router from reaching Ready and wedged
// one with a finalizer in Terminating. With the watch list the sweep lists
// each watched namespace and deletes the router's stale policy.
//
// Falsification: give the reconciler no WatchNamespaces. The cluster-scope
// list is forbidden, which the control case below checks.
func TestAgentGatewayPolicyCleanupUnderNamespacedRoles(t *testing.T) {
	admin, restricted, watched, _ := namespacedOperatorWith(t,
		[]string{baseCRDPath, inferenceExtensionTestCRDDir},
		rbacv1.PolicyRule{APIGroups: []string{agentGatewayPolicyGroup}, Resources: []string{"agentgatewaypolicies"}, Verbs: []string{"*"}},
	)
	ctx := context.Background()

	mr := &inferencev1alpha1.ModelRouter{ObjectMeta: metav1.ObjectMeta{Name: "scoped-router", Namespace: watched, UID: "scoped-router-uid"}}
	policy := newAgentGatewayModelExtractionPolicy(mr, &inferencev1alpha1.AgentGatewayReference{Name: "ai-gateway"})
	policy.SetNamespace(watched)
	if policy.GetLabels()[agentGatewayRouterUIDLabel] != string(mr.UID) {
		t.Fatalf("the generated policy is not labelled with the router UID: %v", policy.GetLabels())
	}
	if err := admin.Create(ctx, policy); err != nil {
		t.Fatalf("create the stale AgentgatewayPolicy: %v", err)
	}

	c, err := client.New(restricted, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatalf("new restricted client: %v", err)
	}

	clusterWide := &ModelRouterAgentGatewayReconciler{Client: c, Scheme: scheme.Scheme}
	if err := clusterWide.cleanupExtractionPolicies(ctx, mr, ""); !apierrors.IsForbidden(err) {
		t.Fatalf("a cluster-wide sweep under a Role in %s returned %v, want Forbidden; the fixture is not restricting anything", watched, err)
	}

	scoped := &ModelRouterAgentGatewayReconciler{Client: c, Scheme: scheme.Scheme, WatchNamespaces: []string{watched}}
	if err := scoped.cleanupExtractionPolicies(ctx, mr, ""); err != nil {
		t.Fatalf("the scoped sweep failed under a Role in %s: %v", watched, err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(policy), policy.DeepCopy()); !apierrors.IsNotFound(err) {
		t.Errorf("the stale AgentgatewayPolicy is still there after the scoped sweep: %v", err)
	}
}

// TestAgentGatewayNamespaceOutsideWatchList pins what a router reports when its
// Gateway is in a namespace the operator does not watch (#2673). The Gateway
// exists, but the operator has no Role there, so reading it is forbidden, and
// that error used to return before any status write: the router showed no
// condition, or kept a stale Ready one after its Gateway's namespace left the
// list. The router now names the namespace and the setting to change.
//
// Falsification: drop the watchscope.Watched check from Reconcile. The scoped
// reconcile then returns the same Forbidden error as the control case.
func TestAgentGatewayNamespaceOutsideWatchList(t *testing.T) {
	inferenceGroup := inferencev1alpha1.GroupVersion.Group
	admin, restricted, watched, unwatched := namespacedOperatorWith(t,
		[]string{baseCRDPath, inferenceExtensionTestCRDDir},
		rbacv1.PolicyRule{APIGroups: []string{inferenceGroup}, Resources: []string{"modelrouters", "modelrouters/status", "inferenceservices"}, Verbs: []string{"*"}},
		rbacv1.PolicyRule{APIGroups: []string{agentGatewayPolicyGroup}, Resources: []string{"agentgatewaypolicies"}, Verbs: []string{"*"}},
		rbacv1.PolicyRule{APIGroups: []string{gatewayBackendRefGroupAPI}, Resources: []string{"gateways"}, Verbs: []string{"get"}},
	)
	ctx := context.Background()
	makeBackendISvcInNamespace(t, admin, watched, "scoped-gw-cuda")
	makeGateway(t, admin, unwatched, "ai-gateway", nil, []interface{}{gatewayListenerAllowingAll()})
	mr := crossNamespaceRouterFixture(watched, "scoped-gw-router", unwatched, "scoped-gw-cuda")
	if err := admin.Create(ctx, mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(mr)}
	getRouter := func() *inferencev1alpha1.ModelRouter {
		t.Helper()
		got := &inferencev1alpha1.ModelRouter{}
		if err := admin.Get(ctx, req.NamespacedName, got); err != nil {
			t.Fatalf("get modelrouter: %v", err)
		}
		return got
	}
	assertNotWatched := func(got *inferencev1alpha1.ModelRouter) {
		t.Helper()
		cond := apimeta.FindStatusCondition(got.Status.Conditions, ModelRouterAgentGatewayConditionReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterAgentGatewayReasonNamespaceNotWatched {
			t.Fatalf("expected AgentGatewayReady=False/%s, got %+v", modelRouterAgentGatewayReasonNamespaceNotWatched, cond)
		}
		for _, want := range []string{unwatched + "/ai-gateway", "controllerManager.watchNamespaces", "--watch-namespaces"} {
			if !strings.Contains(cond.Message, want) {
				t.Errorf("condition message %q does not mention %q", cond.Message, want)
			}
		}
	}

	noList := newModelRouterAgentGatewayReconciler(t, restricted)
	if _, err := noList.Reconcile(ctx, req); !apierrors.IsForbidden(err) {
		t.Fatalf("reconcile without the watch list returned %v, want Forbidden; the fixture is not restricting anything", err)
	}

	scoped := newModelRouterAgentGatewayReconciler(t, restricted)
	scoped.WatchNamespaces = []string{watched}
	if _, err := scoped.Reconcile(ctx, req); err != nil {
		t.Fatalf("scoped reconcile: %v", err)
	}
	refused := getRouter()
	assertNotWatched(refused)
	if controllerutil.ContainsFinalizer(refused, modelRouterAgentGatewayFinalizer) {
		t.Errorf("finalizer present on a refused router; nothing was generated")
	}
	_, policyName := agentGatewayPolicyIdentity(mr)
	assertNotExistsInNamespace(t, admin, inferencePoolGVK(), watched, "scoped-gw-cuda")
	assertNotExistsInNamespace(t, admin, gatewayHTTPRouteGVK(), watched, mr.Name)
	assertNotExistsInNamespace(t, admin, agentGatewayPolicyGVK(), unwatched, policyName)

	// Adding the namespace, as the message says, makes the router Ready. The
	// chart would grant a Role there too; the admin identity stands in for it.
	adminCfg := rest.CopyConfig(restricted)
	adminCfg.Impersonate = rest.ImpersonationConfig{}
	both := newModelRouterAgentGatewayReconciler(t, adminCfg)
	both.WatchNamespaces = []string{watched, unwatched}
	slices.Sort(both.WatchNamespaces)
	reconcileAgentGatewayRouter(t, both, mr)
	if !apimeta.IsStatusConditionTrue(getRouter().Status.Conditions, ModelRouterAgentGatewayConditionReady) {
		t.Fatalf("router is not Ready with its Gateway's namespace on the list: %+v", getRouter().Status.Conditions)
	}
	getPolicyInNamespace(t, admin, unwatched, policyName)

	// Taking it off the list again must not leave the stale Ready condition.
	// The policy is now out of reach, so the finalizer guarding it stays.
	if _, err := scoped.Reconcile(ctx, req); err != nil {
		t.Fatalf("scoped reconcile after the namespace left the list: %v", err)
	}
	dropped := getRouter()
	assertNotWatched(dropped)
	if !controllerutil.ContainsFinalizer(dropped, modelRouterAgentGatewayFinalizer) {
		t.Errorf("finalizer dropped while the policy in %s still exists", unwatched)
	}
}

// TestAgentGatewayMoveOutsideWatchListWithdrawsPolicy covers a Ready router
// repointed from a watched Gateway namespace to an unwatched one: the refusal
// must take the Gateway-wide extraction policy off the Gateway it left.
//
// Falsification: return without cleanupExtractionPolicies from the
// GatewayNamespaceNotWatched refusal. The policy on the old Gateway survives.
func TestAgentGatewayMoveOutsideWatchListWithdrawsPolicy(t *testing.T) {
	c, cfg, stop := startAgentGatewayTestEnv(t, true)
	defer stop()
	ctx := context.Background()
	ns, oldNS, unwatched := newTestNamespace(t, c), newTestNamespace(t, c), newTestNamespace(t, c)
	makeBackendISvcInNamespace(t, c, ns, "moved-gw-cuda")
	makeGateway(t, c, oldNS, "ai-gateway", nil, []interface{}{gatewayListenerAllowingAll()})
	mr := crossNamespaceRouterFixture(ns, "moved-gw-router", oldNS, "moved-gw-cuda")
	if err := c.Create(ctx, mr); err != nil {
		t.Fatalf("create modelrouter: %v", err)
	}
	r := newModelRouterAgentGatewayReconciler(t, cfg)
	r.WatchNamespaces = []string{ns, oldNS}
	slices.Sort(r.WatchNamespaces)
	reconcileAgentGatewayRouter(t, r, mr)
	_, policyName := agentGatewayPolicyIdentity(mr)
	getPolicyInNamespace(t, c, oldNS, policyName)

	moved := &inferencev1alpha1.ModelRouter{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(mr), moved); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	moved.Spec.AgentGatewayRef.Namespace = unwatched
	if err := c.Update(ctx, moved); err != nil {
		t.Fatalf("repoint modelrouter: %v", err)
	}
	reconcileAgentGatewayRouter(t, r, mr)

	assertNoPolicyInNamespace(t, c, oldNS, policyName)
	if err := c.Get(ctx, client.ObjectKeyFromObject(mr), moved); err != nil {
		t.Fatalf("get modelrouter: %v", err)
	}
	cond := apimeta.FindStatusCondition(moved.Status.Conditions, ModelRouterAgentGatewayConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != modelRouterAgentGatewayReasonNamespaceNotWatched {
		t.Errorf("expected AgentGatewayReady=False/%s, got %+v", modelRouterAgentGatewayReasonNamespaceNotWatched, cond)
	}
}

// TestControllerCopySharersUnderNamespacedRoles pins the reclaim of a local
// source's controller copy under per-namespace Roles. The sharer check lists
// Models through the uncached APIReader; at cluster scope that is forbidden,
// and the error returned before the release, so a Model with a local source
// and reclaimPolicy Delete never finished deleting. With the watch list the
// check lists each watched namespace and still finds the sharer there.
//
// Falsification: give the reconciler no WatchNamespaces. The cluster-scope
// list is forbidden, which the control case below checks.
func TestControllerCopySharersUnderNamespacedRoles(t *testing.T) {
	admin, restricted, watched, unwatched := namespacedOperator(t)
	ctx := context.Background()

	// A Model with the same local source in each namespace. Only the watched
	// one is this operator's to count.
	for _, m := range []*inferencev1alpha1.Model{
		reclaimTestLocalModel("copy-sharer", watched),
		reclaimTestLocalModel("copy-outsider", unwatched),
	} {
		m.Finalizers = nil
		m.Status = inferencev1alpha1.ModelStatus{}
		if err := admin.Create(ctx, m); err != nil {
			t.Fatalf("create Model %s/%s: %v", m.Namespace, m.Name, err)
		}
		t.Cleanup(func() { _ = admin.Delete(context.Background(), m) })
	}

	c, err := client.New(restricted, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatalf("new restricted client: %v", err)
	}
	model := reclaimTestLocalModel("copy-owner", watched)

	clusterWide := &ModelReconciler{Client: c, APIReader: c, Scheme: scheme.Scheme}
	dir := clusterWide.controllerCopyDir(model)
	if _, err := clusterWide.controllerCopySharers(ctx, model, dir); !apierrors.IsForbidden(err) {
		t.Fatalf("a cluster-wide sharer check under a Role in %s returned %v, want Forbidden; the fixture is not restricting anything", watched, err)
	}

	scoped := &ModelReconciler{Client: c, APIReader: c, Scheme: scheme.Scheme, WatchNamespaces: []string{watched}}
	sharers, err := scoped.controllerCopySharers(ctx, model, dir)
	if err != nil {
		t.Fatalf("the scoped sharer check failed under a Role in %s: %v", watched, err)
	}
	want := []string{"Model copy-sharer in namespace " + watched}
	if len(sharers) != 1 || sharers[0] != want[0] {
		t.Errorf("sharers = %v, want %v", sharers, want)
	}
}
