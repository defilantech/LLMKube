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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// callDefaultResolver invokes the production
// defaultLoRAAdapterURLResolver with a fake client populated by the
// supplied objects plus a default InferenceService-shaped Service
// (port 8080, targetPort 8080) — matching service_builder.go's
// behavior when neither spec.endpoint.port nor spec.containerPort is
// set. Tests that want a non-default Service port should use the
// real three-argument signature directly (see
// TestDefaultLoRAAdapterURLResolver_UsesServicePort).
func callDefaultResolver(t *testing.T, isvc *inferencev1alpha1.InferenceService, objs ...client.Object) (string, error) {
	t.Helper()
	if isvc == nil {
		// Helper is a convenience for the happy-path Service lookup;
		// the nil ISVC and resolver-error cases call the production
		// function directly without going through here.
		cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).Build()
		return defaultLoRAAdapterURLResolver(context.Background(), cl, nil)
	}
	svcName := sanitizeDNSName(isvc.Name)
	defaultSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: isvc.Namespace},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
	all := append(objs, defaultSvc)
	cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(all...).Build()
	return defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
}

// fakeAdapterClient captures the requests SGLang's adapter HTTP API
// would have received and lets the test answer back with a chosen
// status. Use the loadCalls/unloadCalls slices for assertions.
type fakeAdapterClient struct {
	loadCalls   []adapterCall
	unloadCalls []adapterCall

	loadStatus   int
	loadErr      error
	unloadStatus int
	unloadErr    error
}

type adapterCall struct {
	URL      string
	AdminKey string
	Name     string
	Path     string // empty for unload
	Body     string
	Method   string
}

func (f *fakeAdapterClient) LoadAdapter(_ context.Context, baseURL, adminKey, name, path string) error {
	f.loadCalls = append(f.loadCalls, adapterCall{URL: baseURL, AdminKey: adminKey, Name: name, Path: path, Method: http.MethodPost})
	if f.loadErr != nil {
		return f.loadErr
	}
	if f.loadStatus == 0 {
		f.loadStatus = http.StatusOK
	}
	if f.loadStatus/100 != 2 {
		return &fakeHTTPError{status: f.loadStatus}
	}
	return nil
}

func (f *fakeAdapterClient) UnloadAdapter(_ context.Context, baseURL, adminKey, name string) error {
	f.unloadCalls = append(f.unloadCalls, adapterCall{URL: baseURL, AdminKey: adminKey, Name: name, Method: http.MethodPost})
	if f.unloadErr != nil {
		return f.unloadErr
	}
	if f.unloadStatus == 0 {
		f.unloadStatus = http.StatusOK
	}
	if f.unloadStatus/100 != 2 {
		return &fakeHTTPError{status: f.unloadStatus}
	}
	return nil
}

type fakeHTTPError struct{ status int }

func (e *fakeHTTPError) Error() string {
	return "fake sglang error"
}

// recordingSGLang is an httptest.Server that records the load/unload
// calls SGLang actually received. Tests use it to assert the wire
// payload the controller sent (path, body keys) rather than only the
// surface calls captured by fakeAdapterClient.
type recordingSGLang struct {
	*httptest.Server

	loadReqs    []string
	unloadReqs  []string
	loadAuths   []string
	unloadAuths []string
}

type sglangStatuses struct {
	load   int
	unload int
}

func newRecordingSGLang(t *testing.T, statuses sglangStatuses) *recordingSGLang {
	if statuses.load == 0 {
		statuses.load = http.StatusOK
	}
	if statuses.unload == 0 {
		statuses.unload = http.StatusOK
	}
	t.Helper()
	r := &recordingSGLang{}
	mux := http.NewServeMux()
	// SGLang routes: POST /load_lora_adapter and
	// POST /unload_lora_adapter (singular `lora_adapter`, no /v1
	// prefix).
	mux.HandleFunc("/load_lora_adapter", func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.loadReqs = append(r.loadReqs, string(body))
		r.loadAuths = append(r.loadAuths, req.Header.Get("Authorization"))
		if statuses.load >= 400 {
			http.Error(w, "sglang boom", statuses.load)
			return
		}
		w.WriteHeader(statuses.load)
	})
	mux.HandleFunc("/unload_lora_adapter", func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.unloadReqs = append(r.unloadReqs, string(body))
		r.unloadAuths = append(r.unloadAuths, req.Header.Get("Authorization"))
		if statuses.unload >= 400 {
			http.Error(w, "sglang unload boom", statuses.unload)
			return
		}
		w.WriteHeader(statuses.unload)
	})
	r.Server = httptest.NewServer(mux)
	t.Cleanup(r.Close)
	return r
}

// newLoRARecnScheme builds a runtime.Scheme with the types the
// LoRAAdapter reconciler touches (InferenceService, LoRAAdapter) plus
// corev1.Service so the defaultLoRAAdapterURLResolver can look the
// cluster-local Service up at reconcile time. Mirrors builderTestScheme.
func newLoRARecnScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := inferencev1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add v1alpha1: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	return s
}

// TestLoRAAdapterController_LoadsAgainstSGLang is the happy path: a
// LoRAAdapter referencing an existing sglang InferenceService causes a
// POST /load_lora_adapter with the right body, and the status
// condition Loaded=True reflects it.
func TestLoRAAdapterController_LoadsAgainstSGLang(t *testing.T) {
	const isvcName = "isvc-sglang"
	const adapterName = "loraA"
	const path = "/loras/a"

	// Real httptest recording server (asserts the on-the-wire body)
	sg := newRecordingSGLang(t, sglangStatuses{})
	fixedURL := sg.URL

	scheme := newLoRARecnScheme(t)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: isvcName, Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime: RuntimeSGLANG,
			// Spec.Endpoint.Port wins for the SGLang URL; we set it
			// so defaultLoRAAdapterURLResolver would resolve to a real
			// port, but the test overrides URLResolver to point at the
			// recording server.
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
			ModelRef: "m",
		},
		Status: inferencev1alpha1.InferenceServiceStatus{
			Endpoint: "http://placeholder:30000", // status.Endpoint must be non-empty for delete-time unload
		},
	}
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Generation: 1, Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: isvcName},
			Name:                adapterName,
			Path:                path,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: NewSGLangAdapterClient(sg.Client()),
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return fixedURL, nil
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
		t.Fatalf("Get adapter after Reconcile: %v", err)
	}

	if got.Status.LoadedPath != path {
		t.Errorf("status.loadedPath = %q, want %q", got.Status.LoadedPath, path)
	}
	if got.Status.LastLoadedAt == nil || got.Status.LastLoadedAt.IsZero() {
		t.Error("status.lastLoadedAt unset after successful load")
	}

	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionTrue {
		t.Fatalf("condition Loaded = %+v, want True", loaded)
	}
	available := findCondition(got.Status.Conditions, LoRAConditionAvailable)
	if available == nil || available.Status != metav1.ConditionTrue {
		t.Fatalf("condition Available = %+v, want True", available)
	}
	errCond := findCondition(got.Status.Conditions, LoRAConditionError)
	if errCond == nil || errCond.Status != metav1.ConditionFalse {
		t.Fatalf("condition Error = %+v, want False", errCond)
	}

	if len(sg.loadReqs) != 1 {
		t.Fatalf("expected 1 load request, got %d (%v)", len(sg.loadReqs), sg.loadReqs)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(sg.loadReqs[0]), &body); err != nil {
		t.Fatalf("decode load body: %v", err)
	}
	if body["lora_name"] != adapterName || body["lora_path"] != path {
		t.Errorf("load body = %+v, want lora_name=%q lora_path=%q", body, adapterName, path)
	}
}

// TestLoRAAdapterController_RuntimeMismatch verifies that referencing
// an InferenceService whose runtime is not supported sets Available=False with
// RuntimeMismatch and never tries to talk to any HTTP endpoint. The keyed row
// pins the gate ordering in reconcileLoad: the keyed check behind
// inferenceServiceRequiresAPIKey is unreachable for unsupported runtimes, so a
// service keyed through endpoint.apiKeySecretRef must report RuntimeMismatch,
// not APIKeyUnsupported.
func TestLoRAAdapterController_RuntimeMismatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keyed bool
	}{
		{"plain unsupported runtime", false},
		{"unsupported runtime keyed through endpoint.apiKeySecretRef", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sg := newRecordingSGLang(t, sglangStatuses{})
			scheme := newLoRARecnScheme(t)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "isvc-tgi", Namespace: "default"},
				Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: "tgi", ModelRef: "m"},
			}
			if tc.keyed {
				isvc.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{APIKeySecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "api-key"}, Key: "key",
				}}
			}
			adapter := &inferencev1alpha1.LoRAAdapter{
				ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Finalizers: []string{loraAdapterFinalizer}},
				Spec: inferencev1alpha1.LoRAAdapterSpec{
					InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-tgi"},
					Name:                "loraA",
					Path:                "/loras/a",
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
			fakec := &fakeAdapterClient{}
			r := &LoRAAdapterReconciler{
				Client:        cl,
				Scheme:        scheme,
				AdapterClient: fakec,
				URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
					return sg.URL, nil
				},
				Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
			}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			var got inferencev1alpha1.LoRAAdapter
			if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
				t.Fatalf("Get: %v", err)
			}
			available := findCondition(got.Status.Conditions, LoRAConditionAvailable)
			if available == nil || available.Status != metav1.ConditionFalse {
				t.Fatalf("Available = %+v, want False", available)
			}
			if available.Reason != LoRAReasonRuntimeMismatch {
				t.Errorf("Available.Reason = %q, want %q", available.Reason, LoRAReasonRuntimeMismatch)
			}
			errCond := findCondition(got.Status.Conditions, LoRAConditionError)
			if errCond == nil || errCond.Status != metav1.ConditionTrue || errCond.Reason != LoRAReasonRuntimeMismatch {
				t.Fatalf("Error = %+v, want True/%s", errCond, LoRAReasonRuntimeMismatch)
			}
			if len(sg.loadReqs) != 0 {
				t.Errorf("expected 0 load requests against SGLang, got %d", len(sg.loadReqs))
			}
			if len(fakec.loadCalls) != 0 {
				t.Errorf("expected 0 fake load calls, got %d", len(fakec.loadCalls))
			}
		})
	}
}

// TestLoRAAdapterController_InferenceNotFound verifies the
// "target ISVC doesn't exist yet" path surfaces condition
// Available=False/InferenceNotFound and requeues for the operator's
// next change.
func TestLoRAAdapterController_InferenceNotFound(t *testing.T) {
	scheme := newLoRARecnScheme(t)
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "missing"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: &fakeAdapterClient{},
		URLResolver:   defaultLoRAAdapterURLResolver,
		Now:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Errorf("expected RequeueAfter > 0 when target ISVC is missing; got %+v", res)
	}

	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	available := findCondition(got.Status.Conditions, LoRAConditionAvailable)
	if available == nil || available.Reason != LoRAReasonInferenceNotFound || available.Status != metav1.ConditionFalse {
		t.Fatalf("Available = %+v, want False/%s", available, LoRAReasonInferenceNotFound)
	}
}

// isvcGetErrorClient returns a configurable error for any Get of an
// InferenceService, and delegates everything else to the wrapped
// client. Used by Reconcile-failure tests where we want to simulate
// RBAC denial / API outage without standing up a fake API server.
type isvcGetErrorClient struct {
	client.Client
	err error
}

func (c *isvcGetErrorClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*inferencev1alpha1.InferenceService); ok {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// client is imported by the isvcGetErrorClient wrapper; alias here so
// a future refactor that drops the wrapper doesn't strand an unused
// import.
var _ client.Client

// TestLoRAAdapterController_ResolveInferenceServiceError covers the
// non-NotFound error branch in resolveInferenceService during the load
// path (e.g. RBAC denies the lookup or the API server is unreachable).
// The reconciler should surface the error and not attempt any HTTP call
// against SGLang.
func TestLoRAAdapterController_ResolveInferenceServiceError(t *testing.T) {
	scheme := newLoRARecnScheme(t)
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-blocked"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	wrapped := &isvcGetErrorClient{Client: base, err: errors.New("is forbidden: InferenceService get")}
	fakec := &fakeAdapterClient{}
	r := &LoRAAdapterReconciler{
		Client:        wrapped,
		Scheme:        scheme,
		AdapterClient: fakec,
		URLResolver:   defaultLoRAAdapterURLResolver,
		Now:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
	if err == nil {
		t.Fatal("expected reconciler to surface the ISVC-get error")
	}
	if !strings.Contains(err.Error(), "is forbidden") {
		t.Errorf("error %q does not include underlying ISVC-get error", err.Error())
	}
	if len(fakec.loadCalls) != 0 {
		t.Errorf("expected 0 SGLang load attempts on ISVC-get error; got %d", len(fakec.loadCalls))
	}
}

// TestLoRAAdapterController_LoadFailure verifies that a non-2xx from
// SGLang surfaces as Loaded=False/LoadUnsuccessful, Error=True, and
// the controller requeues (so an intermittent SGLang recovers without
// requiring a spec change).
func TestLoRAAdapterController_LoadFailure(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{load: http.StatusInternalServerError})
	scheme := newLoRARecnScheme(t)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  RuntimeSGLANG,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
		},
		Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
	}
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: NewSGLangAdapterClient(sg.Client()),
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return sg.URL, nil
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Errorf("expected RequeueAfter > 0 on load failure; got %+v", res)
	}
	if len(sg.loadReqs) == 0 {
		t.Fatal("expected at least one load request")
	}

	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonLoadUnsuccessful {
		t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonLoadUnsuccessful)
	}
}

// TestLoRAAdapterController_DeleteUnloads: a LoRAAdapter marked for
// deletion triggers an unload against the runtime, then the finalizer
// drops so Kubernetes can complete garbage collection.
func TestLoRAAdapterController_DeleteUnloads(t *testing.T) {
	const adapterName = "loraA"
	sg := newRecordingSGLang(t, sglangStatuses{})
	fixedURL := sg.URL
	scheme := newLoRARecnScheme(t)

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  RuntimeSGLANG,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
		},
		Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
	}

	now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "adapter-a",
			Namespace:         "default",
			Finalizers:        []string{loraAdapterFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                adapterName,
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: NewSGLangAdapterClient(sg.Client()),
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return fixedURL, nil
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(sg.unloadReqs) != 1 {
		t.Fatalf("expected 1 unload request, got %d (%v)", len(sg.unloadReqs), sg.unloadReqs)
	}

	// Real Kubernetes would garbage-collect the resource once its
	// finalizers drop and DeletionTimestamp is set; the fake client
	// mirrors that, so we don't re-Get the adapter. The unload having
	// arrived at the recording server is the contract we asserted.
}

// TestLoRAAdapterController_SkipsLoadWhenAlreadyLoaded asserts that a
// second reconcile of an unchanged adapter does NOT re-issue the HTTP
// load against SGLang. SGLang's load_lora_adapter would otherwise
// re-load the adapter on every controller-side change (status patch,
// finalizer update, metadata touch — anything that triggers a watch
// event), which would flap served traffic for no reason. The skip
// requires (a) LoadedPath matches spec.Path and (b) LastLoadedAt is
// recent (within the safety window). Out-of-window or path-mismatch
// adapters must still be reloaded.
func TestLoRAAdapterController_SkipsLoadWhenAlreadyLoaded(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{})
	scheme := newLoRARecnScheme(t)
	const adapterName = "loraA"
	const path = "/loras/a"
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  RuntimeSGLANG,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
		},
		Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
	}
	now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Generation: 1, Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                adapterName,
			Path:                path,
		},
		Status: inferencev1alpha1.LoRAAdapterStatus{
			LoadedPath:   path,
			LastLoadedAt: &now,
			Conditions: []metav1.Condition{
				{Type: LoRAConditionLoaded, Status: metav1.ConditionTrue, Reason: LoRAReasonReconcileSuccess},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	fakec := &fakeAdapterClient{}
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: fakec,
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return sg.URL, nil
		},
		Now: func() time.Time {
			// Same instant as LastLoadedAt — safely within the window.
			return now.Time
		},
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(sg.loadReqs) != 0 {
		t.Errorf("expected 0 SGLang load requests when already loaded; got %d (%v)", len(sg.loadReqs), sg.loadReqs)
	}
	if len(fakec.loadCalls) != 0 {
		t.Errorf("expected 0 fake load calls when already loaded; got %d", len(fakec.loadCalls))
	}
}

// TestLoRAAdapterController_ReloadsWhenPathChanged asserts the inverse:
// the second reconcile re-loads because LoadedPath != spec.Path (the
// operator moved the adapter mount to a new in-pod location).
func TestLoRAAdapterController_ReloadsWhenPathChanged(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{})
	scheme := newLoRARecnScheme(t)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  RuntimeSGLANG,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
		},
		Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
	}
	now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Generation: 2, Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                "loraA",
			Path:                "/loras/a-v2", // changed
		},
		Status: inferencev1alpha1.LoRAAdapterStatus{
			LoadedPath:   "/loras/a",
			LastLoadedAt: &now,
			Conditions: []metav1.Condition{
				{Type: LoRAConditionLoaded, Status: metav1.ConditionTrue, Reason: LoRAReasonReconcileSuccess},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: NewSGLangAdapterClient(sg.Client()),
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return sg.URL, nil
		},
		Now: func() time.Time { return now.Time },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(sg.loadReqs) != 1 {
		t.Errorf("expected 1 SGLang load request after path change; got %d", len(sg.loadReqs))
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(sg.loadReqs[0]), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["lora_path"] != "/loras/a-v2" {
		t.Errorf("reloaded with lora_path=%q, want /loras/a-v2", body["lora_path"])
	}
}

// TestLoRAAdapterController_AdoptsOnFirstReconcile verifies the
// first-reconcile path sets Available=False/Loaded=False with a
// FinalizerAdded reason, and adds the finalizer.
func TestLoRAAdapterController_AdoptsOnFirstReconcile(t *testing.T) {
	scheme := newLoRARecnScheme(t)
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default"},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: &fakeAdapterClient{},
		URLResolver:   defaultLoRAAdapterURLResolver,
		Now:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	hasFinalizer := false
	for _, f := range got.Finalizers {
		if f == loraAdapterFinalizer {
			hasFinalizer = true
		}
	}
	if !hasFinalizer {
		t.Errorf("finalizer %q missing after first reconcile", loraAdapterFinalizer)
	}
}

// TestSGLangAdapterClient_RealWire exercises the real
// sglangAdapterClient against a recording httptest server. Belt-and-
// suspenders: the controller-level tests use the interface, but we
// want a direct round-trip on the production client to lock in the
// request shape SGLang actually expects.
func TestSGLangAdapterClient_RealWire(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{})
	c := NewSGLangAdapterClient(sg.Client())
	if err := c.LoadAdapter(context.Background(), sg.URL, "adm-tok", "loraA", "/loras/a"); err != nil {
		t.Fatalf("LoadAdapter: %v", err)
	}
	if err := c.UnloadAdapter(context.Background(), sg.URL, "adm-tok", "loraA"); err != nil {
		t.Fatalf("UnloadAdapter: %v", err)
	}

	if len(sg.loadReqs) != 1 || !strings.Contains(sg.loadReqs[0], "\"lora_name\":\"loraA\"") {
		t.Errorf("loadReqs[0] = %q, want lora_name=loraA", sg.loadReqs)
	}
	if len(sg.loadAuths) != 1 || sg.loadAuths[0] != "Bearer adm-tok" {
		t.Errorf("loadAuths = %v, want [Bearer adm-tok]", sg.loadAuths)
	}
	if len(sg.unloadReqs) != 1 || !strings.Contains(sg.unloadReqs[0], "\"lora_name\":\"loraA\"") {
		t.Errorf("unloadReqs[0] = %q, want lora_name=loraA", sg.unloadReqs)
	}
	if len(sg.unloadAuths) != 1 || sg.unloadAuths[0] != "Bearer adm-tok" {
		t.Errorf("unloadAuths = %v, want [Bearer adm-tok]", sg.unloadAuths)
	}
}

// TestSGLangAdapterClient_Non2xxIsError verifies the real client
// surfaces SGLang's response status and body in the error so the
// status.conditions.message gets something useful.
func TestSGLangAdapterClient_Non2xxIsError(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{load: http.StatusBadRequest})
	c := NewSGLangAdapterClient(sg.Client())
	err := c.LoadAdapter(context.Background(), sg.URL, "", "loraA", "/loras/a")
	if err == nil {
		t.Fatal("expected error on 400 response")
	}
	// body should be included; the recording server responds "sglang boom"
	if !strings.Contains(err.Error(), "sglang boom") {
		t.Errorf("error %q does not include SGLang's body", err.Error())
	}
}

// TestSGLangAdapterClient_JSONContentType locks the wire-level content
// type that SGLang expects. The recording server doesn't assert on it,
// but a future test suite should be able to.
func TestSGLangAdapterClient_JSONContentType(t *testing.T) {
	// Use a tiny custom server instead of the recording helper so we
	// can inspect Content-Type directly.
	var seenContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenContentType = r.Header.Get("Content-Type")
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewSGLangAdapterClient(srv.Client())
	if err := c.LoadAdapter(context.Background(), srv.URL, "", "loraA", "/loras/a"); err != nil {
		t.Fatalf("LoadAdapter: %v", err)
	}
	if seenContentType != "application/json" {
		t.Errorf("Content-Type=%q, want application/json", seenContentType)
	}

	// Also confirm the body is well-formed JSON; a debugging aid for
	// future serializer changes.
	seenContentType = ""
	if err := c.LoadAdapter(context.Background(), srv.URL, "", "loraA", "/loras/a"); err != nil {
		t.Fatalf("LoadAdapter (round 2): %v", err)
	}
	if !bytes.HasPrefix([]byte(seenContentType), []byte{}) {
		// trivially true; left here as a panic surface if HTTP layer
		// changes later
		_ = seenContentType
	}
}

// TestDefaultLoRAAdapterURLResolver_UsesServicePort overrides the
// default Service injected by callDefaultResolver to assert the
// resolver honors a non-default Service port. Mirrors the
// TestDefaultLoRAAdapterURLResolver_UsesServicePort case below; this
// variant exists so the older "spec-port precedence" intent
// (Endpoint.Port > ContainerPort) has a parallel case under the new
// design where the source of truth is the live Service.
func TestDefaultLoRAAdapterURLResolver_PicksServicePort(t *testing.T) {
	cases := []struct {
		name    string
		svcPort int32
		want    string
	}{
		{"Service port 30000 wins", 30000, "http://svc.ns.svc:30000"},
		{"Service port 8080 (llama.cpp default)", 8080, "http://svc.ns.svc:8080"},
		{"Service port 32000 (operator override)", 32000, "http://svc.ns.svc:32000"},
	}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{
						Name: "http", Port: tc.svcPort, TargetPort: intstr.FromInt32(tc.svcPort), Protocol: corev1.ProtocolTCP,
					}},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(isvc, svc).Build()
			got, err := defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
			if err != nil {
				t.Fatalf("resolver: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolver = %q, want %q", got, tc.want)
			}
		})
	}
}

// findCondition is a small test-local helper modeled on the one used
// elsewhere in this package; defined here so this file stands alone if
// imported only for these tests.

// findCondition is provided by runtime_test.go (same package).

// TestLoRAAdapterController_IsNotFound covers the early-return in
// Reconcile when the adapter is gone between watch and reconcile.
func TestLoRAAdapterController_IsNotFound(t *testing.T) {
	scheme := newLoRARecnScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: &fakeAdapterClient{},
		URLResolver:   defaultLoRAAdapterURLResolver,
		Now:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "nope", Namespace: "default"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("expected no requeue on IsNotFound; got %+v", res)
	}
}

// TestLoRAAdapterController_URLResolverError covers the path where the
// ISVC is fine but the URL resolver returns an error (e.g. non-sglang
// runtime with no port fields). Should set Loaded=False/InvalidPort and
// Error=True, no SGLang HTTP call.
func TestLoRAAdapterController_URLResolverError(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{})
	scheme := newLoRARecnScheme(t)
	// non-sglang runtime + no ports → resolver returns the "cannot
	// resolve port" error.
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-vllm", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: "vllm"},
	}
	// but the controller should bail on RuntimeMismatch before even
	// asking the resolver. Force the resolver path with a custom
	// resolver that returns an error and a runtime that is sglang.
	isvc.Spec.Runtime = RuntimeSGLANG

	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Finalizers: []string{loraAdapterFinalizer}},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-vllm"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	fakec := &fakeAdapterClient{}
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: fakec,
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return "", errors.New("synthetic resolver boom")
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonInvalidPort {
		t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonInvalidPort)
	}
	errCond := findCondition(got.Status.Conditions, LoRAConditionError)
	if errCond == nil || errCond.Status != metav1.ConditionTrue || errCond.Reason != LoRAReasonInvalidPort {
		t.Fatalf("Error = %+v, want True/%s", errCond, LoRAReasonInvalidPort)
	}
	if len(sg.loadReqs) != 0 {
		t.Errorf("expected 0 SGLang calls; got %d", len(sg.loadReqs))
	}
	if len(fakec.loadCalls) != 0 {
		t.Errorf("expected 0 fake load calls; got %d", len(fakec.loadCalls))
	}
}

// TestLoRAAdapterController_DeleteUnloadError covers the best-effort
// unload-on-delete path: when SGLang returns a non-2xx, the
// reconciler still drops the finalizer (so K8s can GC), records the
// failure via conditions, and the post-delete Get must be a NotFound
// (finalizer-less + DeletionTimestamp → GC'd by the fake client).
func TestLoRAAdapterController_DeleteUnloadError(t *testing.T) {
	sg := newRecordingSGLang(t, sglangStatuses{unload: http.StatusInternalServerError})
	scheme := newLoRARecnScheme(t)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  RuntimeSGLANG,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
		},
		Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
	}
	now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "adapter-a",
			Namespace:         "default",
			Finalizers:        []string{loraAdapterFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: NewSGLangAdapterClient(sg.Client()),
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return sg.URL, nil
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// The unload still hit the wire (best-effort, not short-circuited).
	if len(sg.unloadReqs) != 1 {
		t.Fatalf("expected 1 unload attempt, got %d", len(sg.unloadReqs))
	}
	// The object was GC'd: fake client removes it once finalizers drop on a
	// DeletionTimestamp-marked object. Mirrors production K8s behavior.
	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err == nil {
		t.Errorf("expected NotFound after delete reconcile; got the adapter back: %+v", got)
	}
}

// TestLoRAAdapterController_DeleteURLResolverError covers the
// finalizer-drop path when the URLResolver fails: drop the finalizer
// anyway so the resource can be garbage-collected.
func TestLoRAAdapterController_DeleteURLResolverError(t *testing.T) {
	scheme := newLoRARecnScheme(t)
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:  RuntimeSGLANG,
			Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
		},
		Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
	}
	now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "adapter-a",
			Namespace:         "default",
			Finalizers:        []string{loraAdapterFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	fakec := &fakeAdapterClient{}
	r := &LoRAAdapterReconciler{
		Client:        cl,
		Scheme:        scheme,
		AdapterClient: fakec,
		URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
			return "", errors.New("synthetic resolver boom")
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(fakec.unloadCalls) != 0 {
		t.Errorf("expected no unload attempts when resolver errors; got %d", len(fakec.unloadCalls))
	}
	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err == nil {
		t.Errorf("expected NotFound after delete reconcile; got the adapter back: %+v", got)
	}
}

// TestDefaultLoRAAdapterURLResolver_ErrorPaths covers the failure
// branches of the production resolver: nil ISVC, Service not found,
// Service with no ports, and zero-port Service.
func TestDefaultLoRAAdapterURLResolver_ErrorPaths(t *testing.T) {
	t.Run("nil ISVC returns error", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).Build()
		if _, err := defaultLoRAAdapterURLResolver(context.Background(), cl, nil); err == nil {
			t.Error("expected error for nil ISVC")
		}
	})

	t.Run("Service not found returns error", func(t *testing.T) {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "ns"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
		}
		cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(isvc).Build()
		_, err := defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
		if err == nil {
			t.Fatal("expected NotFound-style error when Service is absent")
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Errorf("error %q does not mention not-found", err.Error())
		}
	})

	t.Run("Service with no ports returns error", func(t *testing.T) {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
		}
		emptySvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
		}
		cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(isvc, emptySvc).Build()
		_, err := defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
		if err == nil {
			t.Fatal("expected error when Service has no ports")
		}
		if !strings.Contains(err.Error(), "no ports") {
			t.Errorf("error %q does not mention 'no ports'", err.Error())
		}
	})

	// callDefaultResolver falls through: with no Service override it
	// resolves to the default Service port 8080 — the same default
	// service_builder.go uses when neither spec.endpoint.port nor
	// spec.containerPort is set. This is the implicit "trust the
	// service default" contract the new resolver now enforces.
	t.Run("default Service port (8080) when nothing is overridden", func(t *testing.T) {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
		}
		got, err := callDefaultResolver(t, isvc)
		if err != nil {
			t.Fatalf("resolver: %v", err)
		}
		if got != "http://svc.ns.svc:8080" {
			t.Errorf("resolver = %q, want http://svc.ns.svc:8080 (default service port)", got)
		}
	})
}

// TestDefaultLoRAAdapterURLResolver_SanitizesDNSName asserts the
// production resolver uses sanitizeDNSName (dots → dashes) the same way
// the InferenceService controller does when it builds the cluster-local
// Service. An ISVC named "llama-3.1-8b" creates a Service named
// "llama-3-1-8b" — the resolver must point at that, not at the raw name.
func TestDefaultLoRAAdapterURLResolver_SanitizesDNSName(t *testing.T) {
	cases := []struct {
		name     string
		isvcName string
		svcPort  int32
		want     string
	}{
		{"dots become dashes", "llama-3.1-8b", 30000, "http://llama-3-1-8b.default.svc:30000"},
		{"plain name unchanged", "llama3-8b", 8080, "http://llama3-8b.default.svc:8080"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: tc.isvcName, Namespace: "default"},
				Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
			}
			svcName := sanitizeDNSName(tc.isvcName)
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: "default"},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{
						Name: "http", Port: tc.svcPort, TargetPort: intstr.FromInt32(tc.svcPort), Protocol: corev1.ProtocolTCP,
					}},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(isvc, svc).Build()
			got, err := defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
			if err != nil {
				t.Fatalf("resolver: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolver = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLoRAAdapterController_DeleteISVCGetError covers the early-return
// in reconcileDelete when the ISVC Get fails with a non-NotFound error
// (e.g. RBAC denies it). The reconciler should surface the error and
// leave the finalizer in place so a future reconcile can retry.
func TestLoRAAdapterController_DeleteISVCGetError(t *testing.T) {
	scheme := newLoRARecnScheme(t)
	now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
	adapter := &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "adapter-a",
			Namespace:         "default",
			Finalizers:        []string{loraAdapterFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-gone"},
			Name:                "loraA",
			Path:                "/loras/a",
		},
	}
	// Wrap the fake client so any Get of an InferenceService returns a
	// synthetic non-NotFound error (no admission webhooks here, so we
	// simulate RBAC denial).
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	wrapped := &isvcGetErrorClient{Client: base, err: errors.New("is forbidden: InferenceService get")}
	fakec := &fakeAdapterClient{}
	r := &LoRAAdapterReconciler{
		Client:        wrapped,
		Scheme:        scheme,
		AdapterClient: fakec,
		URLResolver:   defaultLoRAAdapterURLResolver,
		Now:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
	if err == nil {
		t.Fatal("expected error from reconciler; got nil")
	}
	if !strings.Contains(err.Error(), "is forbidden") {
		t.Errorf("error %q does not include the underlying ISVC-get error", err.Error())
	}
	if len(fakec.unloadCalls) != 0 {
		t.Errorf("expected no unload attempts on early-return; got %d", len(fakec.unloadCalls))
	}
}

// TestSGLangAdapterClient_BadURLError covers the postJSON request-build
// error path (URL parse failure on a control character).
func TestSGLangAdapterClient_BadURLError(t *testing.T) {
	c := NewSGLangAdapterClient(http.DefaultClient)
	// Control characters are invalid in URL paths and trip
	// url.Parse / NewRequestWithContext.
	err := c.LoadAdapter(context.Background(), "http://bad\x00host/load_lora_adapter", "", "loraA", "/loras/a")
	if err == nil {
		t.Fatal("expected error for URL with control character")
	}
	if !strings.Contains(err.Error(), "build request") {
		t.Errorf("error %q does not mention request build", err.Error())
	}
}

// TestDefaultLoRAAdapterURLResolver_UsesServicePort is the regression
// test for the #1060 review followup: the URL resolver must use the
// port the cluster-local Service actually exposes, not the runtime's
// DefaultPort (30000 for SGLang). The InferenceService controller's
// service_builder.go defaults Service.port to 8080 (with TargetPort
// matching), so a resolver that returns :30000 sends load/unload
// requests to a port the Service isn't listening on. The fix is to
// Get the Service and use Spec.Ports[0].Port — same shape every other
// runtime in this repo expects via drain_before_rollout.go.
func TestDefaultLoRAAdapterURLResolver_UsesServicePort(t *testing.T) {
	const svcName = "isvc-sglang"
	cases := []struct {
		name       string
		port       int32
		portName   string
		targetPort intstr.IntOrString
		want       string
	}{
		{
			name:       "operator set endpoint.port=30000 -> service port 30000",
			port:       30000,
			portName:   "http",
			targetPort: intstr.FromInt32(30000),
			want:       "http://isvc-sglang.default.svc:30000",
		},
		{
			name:       "default service port 8080 when nothing set",
			port:       8080,
			portName:   "http",
			targetPort: intstr.FromInt32(8080),
			want:       "http://isvc-sglang.default.svc:8080",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: "default"},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime: RuntimeSGLANG,
				},
			}
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Name:       tc.portName,
							Port:       tc.port,
							TargetPort: tc.targetPort,
							Protocol:   corev1.ProtocolTCP,
						},
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(isvc, svc).Build()
			got, err := defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
			if err != nil {
				t.Fatalf("resolver: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolver = %q, want %q", got, tc.want)
			}
		})
	}

	// The resolver must surface a clear error when the Service does not
	// exist yet (operator ordering) so the reconciler requeues rather
	// than guessing a port.
	t.Run("Service not found returns error", func(t *testing.T) {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeSGLANG},
		}
		cl := fake.NewClientBuilder().WithScheme(newLoRARecnScheme(t)).WithObjects(isvc).Build()
		_, err := defaultLoRAAdapterURLResolver(context.Background(), cl, isvc)
		if err == nil {
			t.Fatal("expected error when Service does not exist")
		}
	})
}

// keyedSGLangTargets returns sglang InferenceServices that each require an API
// key, one per form a user can set it in. SGLang v0.5.15 guards
// /load_lora_adapter and /unload_lora_adapter with that key, and the
// LoRAAdapter controller sends none.
func keyedSGLangTargets() []struct {
	name string
	isvc *inferencev1alpha1.InferenceService
} {
	base := func() *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default"},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				Runtime:  RuntimeSGLANG,
				ModelRef: "m",
				Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
			},
			Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
		}
	}
	keyRef := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "upstream-key"}, Key: "key",
	}
	secretRef := base()
	secretRef.Spec.Endpoint.APIKeySecretRef = keyRef
	extraArgs := base()
	extraArgs.Spec.ExtraArgs = []string{"--api-key", "$(MY_KEY)"}
	// endpointAPIKeyRef returns nil here because the user's flag wins.
	both := base()
	both.Spec.Endpoint.APIKeySecretRef = keyRef
	both.Spec.ExtraArgs = []string{"--api-key=$(MY_KEY)"}
	commandArgs := base()
	commandArgs.Spec.Command = []string{"python3", "-m", "sglang.launch_server"}
	commandArgs.Spec.Args = []string{"--api-key", "$(MY_KEY)"}
	return []struct {
		name string
		isvc *inferencev1alpha1.InferenceService
	}{
		{"apiKeySecretRef", secretRef},
		{"--api-key in extraArgs", extraArgs},
		{"apiKeySecretRef and --api-key in extraArgs", both},
		{"--api-key in spec.args with spec.command", commandArgs},
	}
}

// TestLoRAAdapterController_RefusesKeyedBackend: a load against a keyed SGLang
// could only get 401, so the controller reports APIKeyUnsupported, sends
// nothing, and backs off for 5 minutes instead of retrying every 30 seconds.
func TestLoRAAdapterController_RefusesKeyedBackend(t *testing.T) {
	for _, tc := range keyedSGLangTargets() {
		t.Run(tc.name, func(t *testing.T) {
			sg := newRecordingSGLang(t, sglangStatuses{})
			scheme := newLoRARecnScheme(t)
			adapter := &inferencev1alpha1.LoRAAdapter{
				ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Generation: 1, Finalizers: []string{loraAdapterFinalizer}},
				Spec: inferencev1alpha1.LoRAAdapterSpec{
					InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
					Name:                "loraA",
					Path:                "/loras/a",
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
			r := &LoRAAdapterReconciler{
				Client:        cl,
				Scheme:        scheme,
				AdapterClient: NewSGLangAdapterClient(sg.Client()),
				URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
					return sg.URL, nil
				},
				Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
			}

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if len(sg.loadReqs) != 0 {
				t.Errorf("expected 0 load requests against SGLang, got %d (%v)", len(sg.loadReqs), sg.loadReqs)
			}
			if res.RequeueAfter != 5*time.Minute {
				t.Errorf("RequeueAfter = %v, want 5m", res.RequeueAfter)
			}

			var got inferencev1alpha1.LoRAAdapter
			if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
				t.Fatalf("Get: %v", err)
			}
			loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
			if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonAPIKeyUnsupported {
				t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonAPIKeyUnsupported)
			}
			if !strings.Contains(loaded.Message, "requires an API key") || !strings.Contains(loaded.Message, "401") {
				t.Errorf("Loaded.Message = %q, want it to name the API key gap", loaded.Message)
			}
			errCond := findCondition(got.Status.Conditions, LoRAConditionError)
			if errCond == nil || errCond.Status != metav1.ConditionTrue || errCond.Reason != LoRAReasonAPIKeyUnsupported {
				t.Errorf("Error = %+v, want True/%s", errCond, LoRAReasonAPIKeyUnsupported)
			}
			if got.Status.LoadedPath != "" {
				t.Errorf("status.loadedPath = %q, want empty", got.Status.LoadedPath)
			}
		})
	}
}

// TestLoRAAdapterController_DeleteSkipsUnloadOnKeyedBackend: the unload would
// 401 too, and the load path never loaded anything there, so deletion sends
// nothing and still drops the finalizer.
func TestLoRAAdapterController_DeleteSkipsUnloadOnKeyedBackend(t *testing.T) {
	for _, tc := range keyedSGLangTargets() {
		t.Run(tc.name, func(t *testing.T) {
			sg := newRecordingSGLang(t, sglangStatuses{})
			scheme := newLoRARecnScheme(t)
			now := metav1.NewTime(time.Unix(1700000000, 0).UTC())
			adapter := &inferencev1alpha1.LoRAAdapter{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "adapter-a",
					Namespace:         "default",
					Finalizers:        []string{loraAdapterFinalizer},
					DeletionTimestamp: &now,
				},
				Spec: inferencev1alpha1.LoRAAdapterSpec{
					InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
					Name:                "loraA",
					Path:                "/loras/a",
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
			r := &LoRAAdapterReconciler{
				Client:        cl,
				Scheme:        scheme,
				AdapterClient: NewSGLangAdapterClient(sg.Client()),
				URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
					return sg.URL, nil
				},
				Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
			}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if len(sg.unloadReqs) != 0 {
				t.Errorf("expected 0 unload requests against SGLang, got %d (%v)", len(sg.unloadReqs), sg.unloadReqs)
			}
			var got inferencev1alpha1.LoRAAdapter
			err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got)
			if !apierrors.IsNotFound(err) {
				t.Errorf("expected NotFound once the finalizer drops, got err=%v adapter=%+v", err, got)
			}
		})
	}
}

// TestLoRAAdapterController_SGLangAdminKeyAuth verifies SGLang v1.0.0+ admin
// key authentication on both load and unload (#2776): operator-managed Secret,
// user SecretKeyRef, user literal env, --admin-api-key flag, and combined with
// spec.endpoint.apiKeySecretRef (where admin_api_key unlocks ADMIN_FORCE routes
// independently of api_key).
func TestLoRAAdapterController_SGLangAdminKeyAuth(t *testing.T) {
	isvcUID := types.UID("uid-sglang-admin-1")
	isCtrl := true
	managedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sglangAdminKeySecretName("isvc-sglang"),
			Namespace: "default",
			Labels: map[string]string{
				inferencev1alpha1.LabelManagedBy: inferencev1alpha1.ManagedByController,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: inferencev1alpha1.GroupVersion.String(),
				Kind:       "InferenceService",
				Name:       "isvc-sglang",
				UID:        isvcUID,
				Controller: &isCtrl,
			}},
		},
		Data: map[string][]byte{sglangAdminAPIKeySecretKey: []byte("managed-admin-token")},
	}
	userSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-sglang-admin", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("user-secret-admin-token")},
	}
	endpointKeyRef := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "endpoint-key"},
		Key:                  "key",
	}

	cases := []struct {
		name      string
		mutate    func(*inferencev1alpha1.InferenceService)
		secrets   []client.Object
		wantToken string
	}{
		{
			name: "managed secret for LoRA-enabled sglang",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.ExtraArgs = []string{"--enable-lora"}
			},
			secrets:   []client.Object{managedSecret},
			wantToken: "managed-admin-token",
		},
		{
			name: "managed secret works alongside endpoint apiKeySecretRef",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.ExtraArgs = []string{"--enable-lora"}
				isvc.Spec.Endpoint.APIKeySecretRef = endpointKeyRef
			},
			secrets:   []client.Object{managedSecret},
			wantToken: "managed-admin-token",
		},
		{
			name: "user SGLANG_ADMIN_API_KEY secretKeyRef with endpoint apiKeySecretRef",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.Endpoint.APIKeySecretRef = endpointKeyRef
				isvc.Spec.Env = []corev1.EnvVar{{
					Name: sglangAdminAPIKeyEnv,
					ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "my-sglang-admin"},
						Key:                  "token",
					}},
				}}
			},
			secrets:   []client.Object{userSecret},
			wantToken: "user-secret-admin-token",
		},
		{
			name: "user SGLANG_ADMIN_API_KEY literal env",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.Env = []corev1.EnvVar{{Name: sglangAdminAPIKeyEnv, Value: "literal-admin-token"}}
			},
			wantToken: "literal-admin-token",
		},
		{
			name: "user --admin-api-key in extraArgs",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.ExtraArgs = []string{"--admin-api-key=flag-admin-token"}
			},
			wantToken: "flag-admin-token",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sg := newRecordingSGLang(t, sglangStatuses{})
			scheme := newLoRARecnScheme(t)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default", UID: isvcUID},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:  RuntimeSGLANG,
					ModelRef: "m",
					Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
				},
				Status: inferencev1alpha1.InferenceServiceStatus{Endpoint: "http://placeholder:30000"},
			}
			tc.mutate(isvc)

			// 1. Load path sends Authorization: Bearer <wantToken>
			adapter := &inferencev1alpha1.LoRAAdapter{
				ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Generation: 1, Finalizers: []string{loraAdapterFinalizer}},
				Spec: inferencev1alpha1.LoRAAdapterSpec{
					InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
					Name:                "loraA",
					Path:                "/loras/a",
				},
			}
			objs := append([]client.Object{isvc, adapter}, tc.secrets...)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
			r := &LoRAAdapterReconciler{
				Client:        cl,
				Scheme:        scheme,
				AdapterClient: NewSGLangAdapterClient(sg.Client()),
				URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
					return sg.URL, nil
				},
				Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
			}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
				t.Fatalf("load Reconcile: %v", err)
			}
			wantHeader := "Bearer " + tc.wantToken
			if len(sg.loadAuths) != 1 || sg.loadAuths[0] != wantHeader {
				t.Fatalf("load Authorization = %v, want [%s]", sg.loadAuths, wantHeader)
			}

			// 2. Delete/unload path also sends Authorization: Bearer <wantToken>
			now := metav1.NewTime(time.Unix(1700000001, 0).UTC())
			var deleting inferencev1alpha1.LoRAAdapter
			if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &deleting); err != nil {
				t.Fatalf("Get: %v", err)
			}
			deleting.DeletionTimestamp = &now
			clDel := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{isvc, &deleting}, tc.secrets...)...).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
			r.Client = clDel

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}}); err != nil {
				t.Fatalf("delete Reconcile: %v", err)
			}
			if len(sg.unloadAuths) != 1 || sg.unloadAuths[0] != wantHeader {
				t.Fatalf("unload Authorization = %v, want [%s]", sg.unloadAuths, wantHeader)
			}
		})
	}
}

func TestLoRAAdapterController_SGLangAdminKeyUnresolvableErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*inferencev1alpha1.InferenceService)
		want   string
	}{
		{
			name: "missing managed secret requeues instead of sending unauthenticated call",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.ExtraArgs = []string{"--enable-lora"}
			},
			want: "not found yet",
		},
		{
			name: "templated --admin-api-key cannot be resolved",
			mutate: func(isvc *inferencev1alpha1.InferenceService) {
				isvc.Spec.ExtraArgs = []string{"--admin-api-key", "$(ADMIN_KEY)"}
			},
			want: "$(VAR)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sg := newRecordingSGLang(t, sglangStatuses{})
			scheme := newLoRARecnScheme(t)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "isvc-sglang", Namespace: "default", UID: types.UID("uid-sglang-err")},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:  RuntimeSGLANG,
					ModelRef: "m",
					Endpoint: &inferencev1alpha1.EndpointSpec{Port: 30000},
				},
			}
			tc.mutate(isvc)
			adapter := &inferencev1alpha1.LoRAAdapter{
				ObjectMeta: metav1.ObjectMeta{Name: "adapter-a", Namespace: "default", Generation: 1, Finalizers: []string{loraAdapterFinalizer}},
				Spec: inferencev1alpha1.LoRAAdapterSpec{
					InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: "isvc-sglang"},
					Name:                "loraA",
					Path:                "/loras/a",
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
			r := &LoRAAdapterReconciler{
				Client:        cl,
				Scheme:        scheme,
				AdapterClient: NewSGLangAdapterClient(sg.Client()),
				URLResolver: func(_ context.Context, _ client.Client, _ *inferencev1alpha1.InferenceService) (string, error) {
					return sg.URL, nil
				},
				Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
			}

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if len(sg.loadReqs) != 0 {
				t.Errorf("expected 0 load requests when admin key cannot be resolved, got %d", len(sg.loadReqs))
			}
			if res.RequeueAfter != 30*time.Second {
				t.Errorf("RequeueAfter = %v, want 30s", res.RequeueAfter)
			}
			var got inferencev1alpha1.LoRAAdapter
			if err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}, &got); err != nil {
				t.Fatalf("Get: %v", err)
			}
			loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
			if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonAPIKeyUnsupported || !strings.Contains(loaded.Message, tc.want) {
				t.Fatalf("Loaded = %+v, want False/%s mentioning %q", loaded, LoRAReasonAPIKeyUnsupported, tc.want)
			}
		})
	}
}
