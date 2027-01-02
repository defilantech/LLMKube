/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package router

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const (
	kmcMember = "coder"
	kmcNS     = "lab"
)

func kubeMCScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := inferencev1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add inference scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := discoveryv1.AddToScheme(s); err != nil {
		t.Fatalf("add discovery scheme: %v", err)
	}
	return s
}

func memberISVC(name string, replicas *int32, phase string) *inferencev1alpha1.InferenceService {
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kmcNS},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Replicas: replicas},
		Status:     inferencev1alpha1.InferenceServiceStatus{Phase: phase},
	}
}

// memberSlice is an EndpointSlice of the Service service in kmcNS with one
// endpoint whose ready condition is ready (nil leaves it unset).
func memberSlice(name, service string, ready *bool) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: kmcNS,
			Labels: map[string]string{discoveryv1.LabelServiceName: service},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.0.0.7"},
			Conditions: discoveryv1.EndpointConditions{Ready: ready},
		}},
	}
}

// liveReplicas reads kmcMember's spec.replicas, -1 when unset.
func liveReplicas(t *testing.T, c client.Client, member string) int32 {
	t.Helper()
	got := &inferencev1alpha1.InferenceService{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: kmcNS, Name: member}, got); err != nil {
		t.Fatalf("get %s/%s: %v", kmcNS, member, err)
	}
	return ptr.Deref(got.Spec.Replicas, -1)
}

func TestKubeMemberControllerActivate(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
		WithObjects(memberISVC(kmcMember, ptr.To(int32(0)), "Stopped")).Build()
	k := NewKubeMemberController(c, 10*time.Millisecond)

	if err := k.Activate(context.Background(), kmcNS, kmcMember); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if got := liveReplicas(t, c, kmcMember); got != 1 {
		t.Errorf("replicas after Activate = %d, want 1", got)
	}

	// Already scaled up: idempotent no-op, no error.
	if err := k.Activate(context.Background(), kmcNS, kmcMember); err != nil {
		t.Fatalf("Activate (already up): %v", err)
	}
	if got := liveReplicas(t, c, kmcMember); got != 1 {
		t.Errorf("replicas after second Activate = %d, want 1", got)
	}

	// Missing member surfaces an error.
	if err := k.Activate(context.Background(), kmcNS, "ghost"); err == nil {
		t.Error("Activate of missing member = nil error, want error")
	}
}

func TestKubeMemberControllerDeactivate(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
		WithObjects(memberISVC(kmcMember, ptr.To(int32(1)), "Ready")).Build()
	k := NewKubeMemberController(c, 10*time.Millisecond)

	if err := k.Deactivate(context.Background(), kmcNS, kmcMember); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	if got := liveReplicas(t, c, kmcMember); got != 0 {
		t.Errorf("replicas after Deactivate = %d, want 0", got)
	}

	// Already zero: idempotent no-op.
	if err := k.Deactivate(context.Background(), kmcNS, kmcMember); err != nil {
		t.Fatalf("Deactivate (already zero): %v", err)
	}

	if err := k.Deactivate(context.Background(), kmcNS, "ghost"); err == nil {
		t.Error("Deactivate of missing member = nil error, want error")
	}
}

// TestKubeMemberControllerWriteConflict: another writer changes the member
// between the router's read and its patch (#1477). The router decides again
// from the new state instead of overwriting it, and a write that leaves the
// decision standing, such as a status update, does not fail the swap.
func TestKubeMemberControllerWriteConflict(t *testing.T) {
	scaleToTwo := func(m *inferencev1alpha1.InferenceService) { m.Spec.Replicas = ptr.To(int32(2)) }
	unrelated := func(m *inferencev1alpha1.InferenceService) {
		m.Annotations = map[string]string{"touched": "true"}
	}
	for _, tc := range []struct {
		name        string
		start       int32
		write       func(MemberController) error
		concurrent  func(*inferencev1alpha1.InferenceService)
		want        int32
		wantPatches int
	}{
		{"activate keeps a concurrent scale-up", 0, func(k MemberController) error {
			return k.Activate(context.Background(), kmcNS, kmcMember)
		}, scaleToTwo, 2, 1},
		{"activate retries past an unrelated write", 0, func(k MemberController) error {
			return k.Activate(context.Background(), kmcNS, kmcMember)
		}, unrelated, 1, 2},
		{"deactivate retries past an unrelated write", 1, func(k MemberController) error {
			return k.Deactivate(context.Background(), kmcNS, kmcMember)
		}, unrelated, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := 0
			c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
				WithObjects(memberISVC(kmcMember, ptr.To(tc.start), "")).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						patches++
						if patches == 1 {
							updateMember(t, cl, tc.concurrent)
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			if err := tc.write(NewKubeMemberController(c, 0)); err != nil {
				t.Fatalf("write racing another writer: %v", err)
			}
			if got := liveReplicas(t, c, kmcMember); got != tc.want {
				t.Errorf("replicas = %d, want %d", got, tc.want)
			}
			if patches != tc.wantPatches {
				t.Errorf("sent %d patches, want %d", patches, tc.wantPatches)
			}
		})
	}
}

// TestKubeMemberControllerWriteConflictGivesUp: a member rewritten before every
// attempt surfaces the conflict rather than retrying forever, since a
// deactivate runs under the activator's lock.
func TestKubeMemberControllerWriteConflictGivesUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start int32
		write func(MemberController) error
	}{
		{"activate", 0, func(k MemberController) error {
			return k.Activate(context.Background(), kmcNS, kmcMember)
		}},
		{"deactivate", 1, func(k MemberController) error {
			return k.Deactivate(context.Background(), kmcNS, kmcMember)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := 0
			c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
				WithObjects(memberISVC(kmcMember, ptr.To(tc.start), "")).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						patches++
						updateMember(t, cl, func(m *inferencev1alpha1.InferenceService) {
							m.Annotations = map[string]string{"touched": strconv.Itoa(patches)}
						})
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			if err := tc.write(NewKubeMemberController(c, 0)); !apierrors.IsConflict(err) {
				t.Errorf("write that always conflicts = %v, want a conflict error", err)
			}
			if got := liveReplicas(t, c, kmcMember); got != tc.start {
				t.Errorf("replicas = %d, want %d untouched", got, tc.start)
			}
		})
	}
}

// updateMember writes kmcMember as another client would.
func updateMember(t *testing.T, c client.Client, mutate func(*inferencev1alpha1.InferenceService)) {
	t.Helper()
	cur := &inferencev1alpha1.InferenceService{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: kmcNS, Name: kmcMember}, cur); err != nil {
		t.Fatalf("concurrent get: %v", err)
	}
	mutate(cur)
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatalf("concurrent update: %v", err)
	}
}

// TestKubeMemberControllerServing pins what counts as Serving: the Ready phase
// and a ready endpoint in the member Service's EndpointSlices (#2647).
func TestKubeMemberControllerServing(t *testing.T) {
	elsewhere := memberSlice("s1", kmcMember, ptr.To(true))
	elsewhere.Namespace = "other"
	for _, tc := range []struct {
		name   string
		member string
		phase  string
		slices []*discoveryv1.EndpointSlice
		want   bool
	}{
		{"ready with a ready endpoint", kmcMember, "Ready",
			[]*discoveryv1.EndpointSlice{memberSlice("s1", kmcMember, ptr.To(true))}, true},
		{"unset ready condition counts as ready", kmcMember, "Ready",
			[]*discoveryv1.EndpointSlice{memberSlice("s1", kmcMember, nil)}, true},
		{"ready before the Service lists the pod", kmcMember, "Ready", nil, false},
		{"ready with only an unready endpoint", kmcMember, "Ready",
			[]*discoveryv1.EndpointSlice{memberSlice("s1", kmcMember, ptr.To(false))}, false},
		{"ready endpoint of another Service", kmcMember, "Ready",
			[]*discoveryv1.EndpointSlice{memberSlice("s1", "judge", ptr.To(true))}, false},
		{"ready endpoint of a same-name Service in another namespace", kmcMember, "Ready",
			[]*discoveryv1.EndpointSlice{elsewhere}, false},
		{"routed but not Ready", kmcMember, "Progressing",
			[]*discoveryv1.EndpointSlice{memberSlice("s1", kmcMember, ptr.To(true))}, false},
		{"reads the Service it is given", "coder.v2", "Ready",
			[]*discoveryv1.EndpointSlice{memberSlice("s1", "coder-v2", ptr.To(true))}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
				WithObjects(memberISVC(tc.member, ptr.To(int32(1)), tc.phase))
			for _, sl := range tc.slices {
				b = b.WithObjects(sl)
			}
			k := NewKubeMemberController(b.Build(), 0) // exercise the default pollInterval branch

			got, err := k.Serving(context.Background(), kmcNS, tc.member, (&BackendPool{}).MemberService(tc.member))
			if err != nil {
				t.Fatalf("Serving: %v", err)
			}
			if got != tc.want {
				t.Errorf("Serving = %v, want %v", got, tc.want)
			}
		})
	}

	k := NewKubeMemberController(fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).Build(), 0)
	if _, err := k.Serving(context.Background(), kmcNS, "ghost", "ghost"); err == nil {
		t.Error("Serving of missing member = nil error, want error")
	}
}

// TestKubeMemberControllerServingSliceListErrors: a denied EndpointSlice list
// falls back to the phase, with one WARN per Service naming the missing
// permission; any other list error still fails the check.
func TestKubeMemberControllerServingSliceListErrors(t *testing.T) {
	listErr := func(err error) client.Client {
		return fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
			WithObjects(memberISVC(kmcMember, ptr.To(int32(1)), "Ready")).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*discoveryv1.EndpointSliceList); ok {
						return err
					}
					return cl.List(ctx, list, opts...)
				},
			}).Build()
	}

	var logs bytes.Buffer
	k := NewKubeMemberController(listErr(apierrors.NewForbidden(discoveryv1.Resource("endpointslices"), "", errors.New("no list verb"))), 0)
	k.(*kubeMemberController).logger = slog.New(slog.NewTextHandler(&logs, nil))
	for range 3 {
		got, err := k.Serving(context.Background(), kmcNS, kmcMember, kmcMember)
		if err != nil || !got {
			t.Fatalf("Serving with the list denied = (%v, %v), want (true, nil) from the Ready phase", got, err)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("logged %d WARN lines over three checks, want 1:\n%s", n, logs.String())
	}
	for _, want := range []string{"verb=list", "group=discovery.k8s.io", "resource=endpointslices", "namespace=" + kmcNS} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("WARN does not name %s:\n%s", want, logs.String())
		}
	}

	k = NewKubeMemberController(listErr(apierrors.NewInternalError(errors.New("etcd down"))), 0)
	if _, err := k.Serving(context.Background(), kmcNS, kmcMember, kmcMember); err == nil ||
		!strings.Contains(err.Error(), "list EndpointSlices of member "+kmcNS+"/"+kmcMember) {
		t.Errorf("Serving with the list failing = %v, want the list error", err)
	}
}

func TestBackendPoolMemberService(t *testing.T) {
	p := &BackendPool{Services: map[string]string{"coder.v2": "coder-svc"}}
	if got := p.MemberService("coder.v2"); got != "coder-svc" {
		t.Errorf("MemberService of a listed member = %q, want coder-svc", got)
	}
	if got := p.MemberService("judge.v1"); got != "judge-v1" {
		t.Errorf("MemberService of an unlisted member = %q, want judge-v1", got)
	}
}

func TestKubeMemberControllerWaitReadySucceeds(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
		WithObjects(memberISVC(kmcMember, ptr.To(int32(1)), "Ready"), memberSlice("s1", kmcMember, ptr.To(true))).Build()
	k := NewKubeMemberController(c, 10*time.Millisecond)

	if err := k.WaitReady(context.Background(), kmcNS, kmcMember, kmcMember); err != nil {
		t.Fatalf("WaitReady on a Serving member: %v", err)
	}
}

func TestKubeMemberControllerWaitReadyTimesOut(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).
		WithObjects(memberISVC(kmcMember, ptr.To(int32(1)), "Pending")).Build()
	k := NewKubeMemberController(c, 10*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := k.WaitReady(ctx, kmcNS, kmcMember, kmcMember); err == nil {
		t.Fatal("WaitReady on a never-Ready member = nil, want context deadline error")
	}
}

func TestKubeMemberControllerWaitReadyPhaseError(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).Build() // no member present
	k := NewKubeMemberController(c, 10*time.Millisecond)

	if err := k.WaitReady(context.Background(), kmcNS, "ghost", "ghost"); err == nil {
		t.Error("WaitReady when the member does not exist = nil, want error")
	}
}

// TestKubeMemberControllerFieldOwner pins the field manager the router writes
// member replicas under. The ModelPool reads it back from managedFields to tell
// a router activation from a scale-up by anything else (#2302); without it the
// API server names the write after the binary's user agent.
func TestKubeMemberControllerFieldOwner(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).WithReturnManagedFields().
		WithObjects(memberISVC(kmcMember, ptr.To(int32(0)), "Stopped")).Build()
	k := NewKubeMemberController(c, 10*time.Millisecond)

	replicasOwners := func() []string {
		t.Helper()
		got := &inferencev1alpha1.InferenceService{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: kmcNS, Name: kmcMember}, got); err != nil {
			t.Fatalf("get %s/%s: %v", kmcNS, kmcMember, err)
		}
		var owners []string
		for _, e := range got.ManagedFields {
			if e.FieldsV1 != nil && strings.Contains(e.FieldsV1.GetRawString(), `"f:replicas"`) {
				owners = append(owners, e.Manager)
			}
		}
		return owners
	}

	if err := k.Activate(context.Background(), kmcNS, kmcMember); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if got := replicasOwners(); !slices.Equal(got, []string{inferencev1alpha1.RouterProxyFieldManager}) {
		t.Errorf("spec.replicas owners after Activate = %v, want [%s]", got, inferencev1alpha1.RouterProxyFieldManager)
	}
	if err := k.Deactivate(context.Background(), kmcNS, kmcMember); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	if got := replicasOwners(); !slices.Equal(got, []string{inferencev1alpha1.RouterProxyFieldManager}) {
		t.Errorf("spec.replicas owners after Deactivate = %v, want [%s]", got, inferencev1alpha1.RouterProxyFieldManager)
	}
}

// TestActivatorResidentLosesReadyEndpoint: the resident re-check asks whether
// the member is Serving, not only Ready. A resident whose Service stops
// listing it as ready is no longer coalesced onto: a request for it is held
// until the Service routes again.
func TestActivatorResidentLosesReadyEndpoint(t *testing.T) {
	// The Services are named apart from their members; every EndpointSlice
	// read must be for a Service the pool names.
	var listed sync.Map
	c := fake.NewClientBuilder().WithScheme(kubeMCScheme(t)).WithObjects(
		memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
		memberISVC("coder", ptr.To(int32(0)), "Stopped"),
		memberSlice("judge-slice", "judge-svc", ptr.To(true)),
	).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if lo := (&client.ListOptions{}).ApplyOptions(opts); lo.LabelSelector != nil {
				if svc, ok := lo.LabelSelector.RequiresExactMatch(discoveryv1.LabelServiceName); ok {
					listed.Store(svc, true)
				}
			}
			return cl.List(ctx, list, opts...)
		},
	}).Build()
	t.Cleanup(func() {
		listed.Range(func(svc, _ any) bool {
			if svc != "judge-svc" && svc != "coder-svc" {
				t.Errorf("listed the EndpointSlices of Service %q, want only the Services the pool names", svc)
			}
			return true
		})
	})
	act := NewActivator(t.Context(), NewKubeMemberController(c, time.Millisecond), "r", nil)
	act.resyncInterval = 0
	pool := testPool("judge")
	pool.SwapBudget = time.Second
	pool.Services = map[string]string{"judge": "judge-svc", "coder": "coder-svc"}

	rel, err := act.Acquire(t.Context(), pool)
	if err != nil {
		t.Fatalf("Acquire on the routed resident: %v", err)
	}
	rel()

	slice := &discoveryv1.EndpointSlice{}
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: kmcNS, Name: "judge-slice"}, slice); err != nil {
		t.Fatalf("get slice: %v", err)
	}
	slice.Endpoints[0].Conditions.Ready = ptr.To(false)
	if err := c.Update(t.Context(), slice); err != nil {
		t.Fatalf("mark endpoint unready: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if rel, err := act.Acquire(ctx, pool); !errors.Is(err, ErrHoldBudgetExceeded) {
		if rel != nil {
			rel()
		}
		t.Fatalf("Acquire for a resident whose Service no longer routes = %v, want it held to ErrHoldBudgetExceeded", err)
	}
}
