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
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/watchscope"
)

// renderGIDNode is a node with the given llmkube.dev/dri-render-gid value ("" for no
// label), advertising devic.es/dri-render when advertises is set.
func renderGIDNode(name, gid string, advertises bool, extra map[string]string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	for k, v := range extra {
		n.Labels[k] = v
	}
	if gid != "" {
		n.Labels[inferencev1alpha1.LabelDRIRenderGID] = gid
	}
	if advertises {
		n.Status.Allocatable = corev1.ResourceList{vulkanDRIResourceName: resource.MustParse("1")}
	}
	return n
}

func renderGIDModel(ns string) *inferencev1alpha1.Model {
	return &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "vulkan-model", Namespace: ns},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "https://example.com/model.gguf", Format: "gguf", Quantization: "Q4_K_M",
			Hardware: &inferencev1alpha1.HardwareSpec{GPU: &inferencev1alpha1.GPUSpec{
				Enabled: true, Count: 1, Vendor: "amd", Runtime: "vulkan",
			}},
		},
		Status: inferencev1alpha1.ModelStatus{Phase: PhaseReady},
	}
}

func renderGIDService(ns string, nodeSelector map[string]string) *inferencev1alpha1.InferenceService {
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "vulkan-svc", Namespace: ns},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			ModelRef: "vulkan-model", Replicas: ptr.To(int32(1)), NodeSelector: nodeSelector,
			Resources: &inferencev1alpha1.InferenceResourceRequirements{GPU: 1},
		},
	}
}

// TestApplyNodeRenderGIDs pins which nodes a pod's render groups come from
// (#1572). The flag's group is already in the spec, as the builder leaves it.
func TestApplyNodeRenderGIDs(t *testing.T) {
	const flag = int64(500)
	strix := map[string]string{"gpu": "strix"}
	affinityTo := func(value string) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
					{Key: "gpu", Operator: corev1.NodeSelectorOpIn, Values: []string{value}},
				}}},
			},
		}}
	}
	mixed := []*corev1.Node{
		renderGIDNode("a", "991", true, strix),
		renderGIDNode("b", "109", true, nil),
	}
	cases := []struct {
		name     string
		nodes    []*corev1.Node
		spec     corev1.PodSpec
		fallback int64
		want     []int64
	}{
		{name: "no nodes keeps the flag", fallback: flag, want: []int64{flag}},
		{name: "an unlabeled fleet keeps the flag", nodes: []*corev1.Node{renderGIDNode("a", "", true, nil)}, fallback: flag, want: []int64{flag}},
		{name: "an unlabeled fleet with no flag gets nothing", nodes: []*corev1.Node{renderGIDNode("a", "", true, nil)}},
		{name: "the label replaces the flag", nodes: mixed[:1], fallback: flag, want: []int64{991}},
		{name: "the label works with the flag off", nodes: mixed[:1], want: []int64{991}},
		{name: "nodes that disagree are all covered, sorted", nodes: mixed, fallback: flag, want: []int64{109, 991}},
		{name: "nodes that agree give one group", nodes: []*corev1.Node{mixed[0], renderGIDNode("c", "991", true, nil)}, want: []int64{991}},
		{name: "nodeSelector narrows", nodes: mixed, spec: corev1.PodSpec{NodeSelector: strix}, fallback: flag, want: []int64{991}},
		{name: "required affinity narrows", nodes: mixed, spec: corev1.PodSpec{Affinity: affinityTo("strix")}, fallback: flag, want: []int64{991}},
		{name: "a selector no labeled node matches keeps the flag", nodes: mixed, spec: corev1.PodSpec{NodeSelector: map[string]string{"gpu": "none"}}, fallback: flag, want: []int64{flag}},
		{name: "nodeName is exact", nodes: mixed, spec: corev1.PodSpec{NodeName: "b"}, fallback: flag, want: []int64{109}},
		{name: "an unlabeled render node keeps the flag beside the labels", nodes: []*corev1.Node{mixed[0], renderGIDNode("c", "", true, nil)}, fallback: flag, want: []int64{flag, 991}},
		{name: "an unlabeled node without the device adds nothing", nodes: []*corev1.Node{mixed[0], renderGIDNode("cpu", "", false, nil)}, fallback: flag, want: []int64{991}},
		{name: "a label on a node without the device is ignored", nodes: []*corev1.Node{mixed[0], renderGIDNode("cpu", "1234", false, strix)}, spec: corev1.PodSpec{NodeSelector: strix}, fallback: flag, want: []int64{991}},
		{name: "a label on a node without the device does not replace the flag", nodes: []*corev1.Node{renderGIDNode("cpu", "1234", false, nil)}, fallback: flag, want: []int64{flag}},
		{name: "a pinned node's label counts before the device plugin registers", nodes: []*corev1.Node{mixed[0], renderGIDNode("c", "109", false, nil)}, spec: corev1.PodSpec{NodeName: "c"}, fallback: flag, want: []int64{109}},
		{name: "a malformed label counts as unlabeled", nodes: []*corev1.Node{mixed[0], renderGIDNode("c", "render", true, nil)}, fallback: flag, want: []int64{flag, 991}},
		{name: "the root group is refused", nodes: []*corev1.Node{renderGIDNode("a", "0", true, nil)}, fallback: flag, want: []int64{flag}},
		{name: "a GID past the Kubernetes maximum is refused", nodes: []*corev1.Node{renderGIDNode("a", "2147483648", true, nil)}, fallback: flag, want: []int64{flag}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.spec
			spec.SecurityContext = inferPodSecurityContext(&inferencev1alpha1.InferenceService{}, 102, tc.fallback, true)
			nodes := make([]corev1.Node, 0, len(tc.nodes))
			for _, n := range tc.nodes {
				nodes = append(nodes, *n)
			}
			applyNodeRenderGIDs(&spec, nodes, tc.fallback)
			if got := spec.SecurityContext.SupplementalGroups; !slices.Equal(got, tc.want) {
				t.Errorf("supplementalGroups = %v, want %v", got, tc.want)
			}
			if spec.SecurityContext.FSGroup == nil || *spec.SecurityContext.FSGroup != 102 {
				t.Errorf("fsGroup = %v, want 102 untouched", spec.SecurityContext.FSGroup)
			}
		})
	}
}

// renderGIDEnv is a direct-client reconciler on the shared API server with a
// Ready Vulkan Model and a node pool only this test's service selects.
type renderGIDEnv struct {
	t    *testing.T
	c    client.Client
	r    *InferenceServiceReconciler
	ns   string
	pool map[string]string
}

func newRenderGIDEnv(t *testing.T, flag int64) *renderGIDEnv {
	t.Helper()
	c, _, _ := sharedTestEnv(t, baseCRDPath)
	e := &renderGIDEnv{t: t, c: c, ns: testNS, pool: map[string]string{"test.llmkube.dev/pool": testNS}}
	e.r = &InferenceServiceReconciler{
		Client: c, Scheme: scheme.Scheme, InitContainerImage: "docker.io/curlimages/curl:8.18.0",
		DefaultFSGroup: 102, DRIRenderGID: flag,
	}
	model := renderGIDModel(e.ns)
	status := model.Status
	e.must(c.Create(context.Background(), model))
	model.Status = status
	e.must(c.Status().Update(context.Background(), model))
	return e
}

func (e *renderGIDEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// addNode creates a pool node that advertises the render device. Nodes are
// cluster-scoped and the server is shared, so each is deleted when the test ends.
func (e *renderGIDEnv) addNode(suffix, gid string) *corev1.Node {
	e.t.Helper()
	n := e.addNodeWithoutDevice(suffix, gid)
	e.registerDevice(n)
	return n
}

func (e *renderGIDEnv) addNodeWithoutDevice(suffix, gid string) *corev1.Node {
	e.t.Helper()
	n := renderGIDNode(e.ns+"-"+suffix, gid, false, e.pool)
	e.must(e.c.Create(context.Background(), n))
	e.t.Cleanup(func() { _ = e.c.Delete(context.Background(), n) })
	return n
}

// registerDevice is what the device plugin coming up does to the Node.
func (e *renderGIDEnv) registerDevice(n *corev1.Node) {
	e.t.Helper()
	n.Status.Allocatable = corev1.ResourceList{vulkanDRIResourceName: resource.MustParse("1")}
	e.must(e.c.Status().Update(context.Background(), n))
}

func (e *renderGIDEnv) reconcile(isvc *inferencev1alpha1.InferenceService) {
	e.t.Helper()
	_, err := e.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(isvc)})
	e.must(err)
}

func (e *renderGIDEnv) deployment() *appsv1.Deployment {
	e.t.Helper()
	dep := &appsv1.Deployment{}
	e.must(e.c.Get(context.Background(), types.NamespacedName{Namespace: e.ns, Name: "vulkan-svc"}, dep))
	return dep
}

func (e *renderGIDEnv) wantGroups(step string, want ...int64) *appsv1.Deployment {
	e.t.Helper()
	dep := e.deployment()
	if got := dep.Spec.Template.Spec.SecurityContext.SupplementalGroups; !slices.Equal(got, want) {
		e.t.Fatalf("%s: Deployment supplementalGroups = %v, want %v", step, got, want)
	}
	return dep
}

func (e *renderGIDEnv) updateService(isvc *inferencev1alpha1.InferenceService, change func(*inferencev1alpha1.InferenceService)) {
	e.t.Helper()
	e.must(e.c.Get(context.Background(), client.ObjectKeyFromObject(isvc), isvc))
	change(isvc)
	e.must(e.c.Update(context.Background(), isvc))
}

// A node that leaves the fleet must not restart the services running on the
// others: its group stays on the Deployment until the template changes for
// another reason. A corrected label does roll, because the pods need the group.
func TestNodeRenderGIDsOnTheDeployment(t *testing.T) {
	ctx := context.Background()
	e := newRenderGIDEnv(t, 0)
	a := e.addNode("a", "991")
	b := e.addNode("b", "109")
	isvc := renderGIDService(e.ns, e.pool)
	e.must(e.c.Create(ctx, isvc))

	e.reconcile(isvc)
	created := e.wantGroups("create", 109, 991)

	e.must(e.c.Delete(ctx, b))
	e.reconcile(isvc)
	kept := e.wantGroups("after a node left", 109, 991)
	if kept.Generation != created.Generation {
		t.Errorf("a node leaving changed the Deployment spec (generation %d -> %d): every pod restarts", created.Generation, kept.Generation)
	}

	e.updateService(isvc, func(i *inferencev1alpha1.InferenceService) {
		i.Spec.PodAnnotations = map[string]string{"example.com/changed": "true"}
	})
	e.reconcile(isvc)
	e.wantGroups("after an unrelated template change", 991)

	a.Labels[inferencev1alpha1.LabelDRIRenderGID] = "992"
	e.must(e.c.Update(ctx, a))
	e.reconcile(isvc)
	e.wantGroups("after the label was corrected", 992)
}

// A node that matches the service's placement but has no render device must not
// choose a group for the pods on the other nodes, nor restart them by changing
// its label: a kubelet can label its own Node.
func TestLabelOnNodeWithoutTheDeviceDoesNotReachTheDeployment(t *testing.T) {
	ctx := context.Background()
	e := newRenderGIDEnv(t, 0)
	e.addNode("gpu", "991")
	cpu := e.addNodeWithoutDevice("cpu", "1234")
	isvc := renderGIDService(e.ns, e.pool)
	e.must(e.c.Create(ctx, isvc))

	e.reconcile(isvc)
	created := e.wantGroups("create", 991)

	cpu.Labels[inferencev1alpha1.LabelDRIRenderGID] = "1235"
	e.must(e.c.Update(ctx, cpu))
	e.reconcile(isvc)
	if after := e.wantGroups("after the label changed", 991); after.Generation != created.Generation {
		t.Errorf("a label on a node without the device changed the Deployment spec (generation %d -> %d): every pod restarts", created.Generation, after.Generation)
	}
}

// Holding back a dropped group is only for groups that came from a node.
// Turning the flag off, and a user narrowing their own podSecurityContext, must
// both take effect: on OpenShift the SCC rejects the pod otherwise.
func TestRenderGIDRemovalThatMustTakeEffect(t *testing.T) {
	ctx := context.Background()
	t.Run("flag turned off", func(t *testing.T) {
		e := newRenderGIDEnv(t, 991)
		isvc := renderGIDService(e.ns, e.pool)
		e.must(e.c.Create(ctx, isvc))
		e.reconcile(isvc)
		e.wantGroups("flag 991", 991)
		e.r.DRIRenderGID = 0
		e.reconcile(isvc)
		e.wantGroups("flag 0")
	})
	t.Run("user podSecurityContext", func(t *testing.T) {
		e := newRenderGIDEnv(t, 0)
		e.addNode("a", "991")
		isvc := renderGIDService(e.ns, e.pool)
		isvc.Spec.PodSecurityContext = &corev1.PodSecurityContext{SupplementalGroups: []int64{44, 777}}
		e.must(e.c.Create(ctx, isvc))
		e.reconcile(isvc)
		e.wantGroups("the node label must not reach a user-owned context", 44, 777)
		e.updateService(isvc, func(i *inferencev1alpha1.InferenceService) {
			i.Spec.PodSecurityContext.SupplementalGroups = []int64{777}
		})
		e.reconcile(isvc)
		e.wantGroups("the user dropped a group", 777)
	})
}

// TestNodeRenderGIDLabelReachesRunningService runs the real controller: nothing
// but the Node watch can carry a new label to a service that already exists.
func TestNodeRenderGIDLabelReachesRunningService(t *testing.T) {
	ctx := context.Background()
	e := newRenderGIDEnv(t, 0)
	node := e.addNode("a", "")
	isvc := renderGIDService(e.ns, e.pool)
	e.must(e.c.Create(ctx, isvc))

	_, cfg, _ := sharedTestEnv(t, baseCRDPath)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		// Only this test's namespace: the shared server holds other tests' objects.
		Cache:   cache.Options{DefaultNamespaces: watchscope.DefaultNamespaces([]string{e.ns})},
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Another test in this package registers the same controller name.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	e.must(err)
	e.r.Client = mgr.GetClient()
	e.must(e.r.SetupWithManager(mgr))
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(runCtx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager exited with an error: %v", err)
		}
	}()

	waitFor := func(what string, want []int64) {
		t.Helper()
		var got []int64
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			dep := &appsv1.Deployment{}
			if err := e.c.Get(ctx, client.ObjectKeyFromObject(isvc), dep); err != nil {
				continue
			}
			if got = dep.Spec.Template.Spec.SecurityContext.SupplementalGroups; slices.Equal(got, want) {
				return
			}
		}
		t.Fatalf("%s: Deployment supplementalGroups = %v, want %v", what, got, want)
	}
	waitFor("unlabeled node", nil)
	// Let the reconciles the create itself caused drain, so the next one is
	// the Node watch's.
	time.Sleep(500 * time.Millisecond)

	e.must(e.c.Get(ctx, client.ObjectKeyFromObject(node), node))
	node.Labels[inferencev1alpha1.LabelDRIRenderGID] = "991"
	e.must(e.c.Update(ctx, node))
	waitFor("labeled node", []int64{991})

	// A node labeled before its device plugin is up counts from the moment the
	// plugin registers, which only a status update announces.
	joining := e.addNodeWithoutDevice("b", "109")
	time.Sleep(500 * time.Millisecond)
	waitFor("labeled node without the device", []int64{991})
	e.registerDevice(joining)
	waitFor("device registered on the labeled node", []int64{109, 991})
}

// multiNodeRenderGIDFixture is the two-member group on dgx3 and dgx1, requesting
// the render device, with a reconciler over a fake client that holds nodes.
func multiNodeRenderGIDFixture(nodes ...*corev1.Node) (*inferencev1alpha1.InferenceService, *inferencev1alpha1.Model, *InferenceServiceReconciler) {
	isvc, model := multiNodeFixture()
	isvc.UID = "ring-uid"
	model.Spec.Hardware = &inferencev1alpha1.HardwareSpec{
		Accelerator: "rocm",
		GPU:         &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1, Vendor: "amd", Runtime: "rocm"},
	}
	objs := make([]client.Object, 0, 4+len(nodes))
	objs = append(objs, isvc, model)
	for _, name := range []string{"shared-claim", "dgx1-claim"} {
		objs = append(objs, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: isvc.Namespace}})
	}
	for _, n := range nodes {
		objs = append(objs, n)
	}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).Build()
	return isvc, model, &InferenceServiceReconciler{
		Client: c, Scheme: scheme.Scheme, ModelCachePath: "/models", ModelCacheMode: ModelCacheModePerService, DRIRenderGID: 500,
	}
}

// Each member is pinned to a node, so it carries that node's group and not the
// other's, and the group hash follows a label change so the members recreate.
func TestMultiNodeMembersCarryTheirOwnNodesRenderGID(t *testing.T) {
	ctx := context.Background()
	isvc, model, r := multiNodeRenderGIDFixture(renderGIDNode("dgx3", "991", true, nil), renderGIDNode("dgx1", "109", true, nil))
	mCache := resolveEffectiveModelCache(isvc, model)
	plan := r.runtimeCachePlan(isvc, model, mCache, resolveBackend(isvc))
	if _, _, err := r.reconcileMultiNodeGroup(ctx, isvc, mCache, model, nil, 1, true, plan); err != nil {
		t.Fatalf("reconcileMultiNodeGroup: %v", err)
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelMultiNodeGroup: isvc.Name}); err != nil {
		t.Fatal(err)
	}
	want := map[string][]int64{"dgx3": {991}, "dgx1": {109}}
	if len(pods.Items) != len(want) {
		t.Fatalf("got %d member pods, want %d", len(pods.Items), len(want))
	}
	hash := ""
	for _, p := range pods.Items {
		if got := p.Spec.SecurityContext.SupplementalGroups; !slices.Equal(got, want[p.Spec.NodeName]) {
			t.Errorf("member on %s: supplementalGroups = %v, want %v", p.Spec.NodeName, got, want[p.Spec.NodeName])
		}
		hash = p.Annotations[AnnotationMultiNodeGroupHash]
	}

	relabeled := []corev1.Node{*renderGIDNode("dgx3", "991", true, nil), *renderGIDNode("dgx1", "110", true, nil)}
	_, newHash, err := r.constructMemberPods(isvc, model, mCache, nil, "", "", plan, relabeled)
	if err != nil {
		t.Fatal(err)
	}
	if newHash == hash {
		t.Error("the group hash did not follow a node's label: the running members would keep the old group")
	}
}

// invalidRenderGIDEvents drains rec and returns its InvalidDRIRenderGIDLabel events.
func invalidRenderGIDEvents(rec *events.FakeRecorder) []string {
	close(rec.Events)
	var got []string
	for e := range rec.Events {
		if strings.Contains(e, ReasonInvalidDRIRenderGIDLabel) {
			got = append(got, e)
		}
	}
	return got
}

// A typo in the label would otherwise be the silent CPU fallback of #1560. Only
// the services whose pods could take a group from that node hear about it.
func TestInvalidRenderGIDLabelIsReported(t *testing.T) {
	ctx := context.Background()
	e := newRenderGIDEnv(t, 0)
	rec := events.NewFakeRecorder(100)
	e.r.Recorder = rec
	e.addNode("good", "991")
	typo := e.addNode("typo", "render")
	e.addNodeWithoutDevice("cpu", "render")
	pool := e.pool
	e.pool = map[string]string{"test.llmkube.dev/pool": "not-" + e.ns}
	e.addNode("other-pool", "render")
	isvc := renderGIDService(e.ns, pool)
	e.must(e.c.Create(ctx, isvc))

	e.reconcile(isvc)
	got := invalidRenderGIDEvents(rec)
	if len(got) != 1 || !strings.Contains(got[0], "node "+typo.Name+":") {
		t.Errorf("events = %q, want one %s naming node %s", got, ReasonInvalidDRIRenderGIDLabel, typo.Name)
	}
}

// A multi-node service hears about its members' nodes and no others.
func TestInvalidRenderGIDLabelIsReportedForMemberNodes(t *testing.T) {
	isvc, model, r := multiNodeRenderGIDFixture(
		renderGIDNode("dgx3", "991", true, nil), renderGIDNode("dgx1", "render", true, nil), renderGIDNode("dgx2", "render", true, nil))
	rec := events.NewFakeRecorder(100)
	r.Recorder = rec
	mCache := resolveEffectiveModelCache(isvc, model)
	plan := r.runtimeCachePlan(isvc, model, mCache, resolveBackend(isvc))
	if _, _, err := r.reconcileMultiNodeGroup(context.Background(), isvc, mCache, model, nil, 1, true, plan); err != nil {
		t.Fatalf("reconcileMultiNodeGroup: %v", err)
	}
	got := invalidRenderGIDEvents(rec)
	if len(got) != 1 || !strings.Contains(got[0], "node dgx1:") {
		t.Errorf("events = %q, want one %s naming node dgx1", got, ReasonInvalidDRIRenderGIDLabel)
	}
}

// A failed node list must fail the reconcile, not render an unlabeled fleet; a
// service that takes no render group must not list nodes at all.
func TestRenderGIDNodesListing(t *testing.T) {
	listErr := errors.New("apiserver unavailable")
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return listErr },
	}).Build()
	r := &InferenceServiceReconciler{Client: c}
	if _, err := r.renderGIDNodes(context.Background(), renderGIDService("default", nil), renderGIDModel("default")); !errors.Is(err, listErr) {
		t.Errorf("Vulkan service: err = %v, want the list error", err)
	}
	cuda := renderGIDModel("default")
	cuda.Spec.Hardware.GPU = &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1, Vendor: "nvidia"}
	if _, err := r.renderGIDNodes(context.Background(), renderGIDService("default", nil), cuda); err != nil {
		t.Errorf("CUDA service listed nodes: %v", err)
	}
}

func TestFindInferenceServicesForNode(t *testing.T) {
	named := func(name, model string) *inferencev1alpha1.InferenceService {
		s := renderGIDService("default", nil)
		s.Name, s.Spec.ModelRef = name, model
		return s
	}
	cuda := renderGIDModel("default")
	cuda.Name = "cuda-model"
	cuda.Spec.Hardware.GPU = &inferencev1alpha1.GPUSpec{Enabled: true, Count: 1, Vendor: "nvidia"}
	owned := named("own-context", "vulkan-model")
	owned.Spec.PodSecurityContext = &corev1.PodSecurityContext{}
	elsewhere := named("other-namespace", "vulkan-model")
	elsewhere.Namespace = "other"
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		renderGIDModel("default"), cuda, named("vulkan", "vulkan-model"), named("cuda", "cuda-model"), owned, elsewhere).Build()
	r := &InferenceServiceReconciler{Client: c}

	got := r.findInferenceServicesForNode(context.Background(), renderGIDNode("a", "991", true, nil))
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "default", Name: "vulkan"}}}
	if !slices.Equal(got, want) {
		t.Errorf("requests = %v, want %v", got, want)
	}
}

func TestNodeRenderGIDChangedPredicate(t *testing.T) {
	heartbeat := renderGIDNode("a", "991", true, nil)
	heartbeat.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	pluginRestart := renderGIDNode("a", "991", true, nil)
	pluginRestart.Status.Allocatable[vulkanDRIResourceName] = resource.MustParse("0")
	cases := []struct {
		name     string
		old, new *corev1.Node
		want     bool
	}{
		{"heartbeat", renderGIDNode("a", "991", true, nil), heartbeat, false},
		{"device plugin restart", renderGIDNode("a", "991", true, nil), pluginRestart, false},
		{"label added", renderGIDNode("a", "", true, nil), renderGIDNode("a", "991", true, nil), true},
		{"label removed before the plugin registered", renderGIDNode("a", "991", false, nil), renderGIDNode("a", "", false, nil), true},
		{"another label a nodeSelector may read", renderGIDNode("a", "991", true, nil), renderGIDNode("a", "991", true, map[string]string{"pool": "x"}), true},
		{"device registered", renderGIDNode("a", "", false, nil), renderGIDNode("a", "", true, nil), true},
		{"label on a node without the device", renderGIDNode("a", "", false, nil), renderGIDNode("a", "", false, map[string]string{"pool": "x"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nodeRenderGIDChanged.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
				t.Errorf("Update = %v, want %v", got, tc.want)
			}
		})
	}
}
