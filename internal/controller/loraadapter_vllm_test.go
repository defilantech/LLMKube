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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

type vllmLoadCall struct {
	URL     string
	APIKey  string
	Name    string
	Path    string
	InPlace bool
}

type vllmUnloadCall struct {
	URL    string
	APIKey string
	Name   string
}

type fakeVLLMClient struct {
	listByURL   map[string]map[string]string
	listErr     map[string]error
	loadErr     map[string]error
	unloadErr   map[string]error
	listCalls   []string
	loadCalls   []vllmLoadCall
	unloadCalls []vllmUnloadCall
	afterList   func()
}

func (f *fakeVLLMClient) ListAdapters(_ context.Context, baseURL, apiKey string) (map[string]string, error) {
	f.listCalls = append(f.listCalls, baseURL)
	if f.afterList != nil {
		f.afterList()
	}
	if err := f.listErr[baseURL]; err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range f.listByURL[baseURL] {
		out[k] = v
	}
	return out, nil
}

func (f *fakeVLLMClient) LoadAdapter(_ context.Context, baseURL, apiKey, name, path string, inPlace bool) error {
	f.loadCalls = append(f.loadCalls, vllmLoadCall{URL: baseURL, APIKey: apiKey, Name: name, Path: path, InPlace: inPlace})
	return f.loadErr[baseURL]
}

func (f *fakeVLLMClient) UnloadAdapter(_ context.Context, baseURL, apiKey, name string) error {
	f.unloadCalls = append(f.unloadCalls, vllmUnloadCall{URL: baseURL, APIKey: apiKey, Name: name})
	return f.unloadErr[baseURL]
}

func vllmLoRAISVC() *inferencev1alpha1.InferenceService {
	on := true
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-vllm", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime:    RuntimeVLLM,
			ModelRef:   "m",
			VLLMConfig: &inferencev1alpha1.VLLMConfig{EnableLora: &on},
		},
	}
}

func vllmAdapter(path, isvcName string) *inferencev1alpha1.LoRAAdapter {
	return &inferencev1alpha1.LoRAAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name: "adapter-a", Namespace: "default",
			Finalizers: []string{loraAdapterFinalizer},
		},
		Spec: inferencev1alpha1.LoRAAdapterSpec{
			InferenceServiceRef: inferencev1alpha1.LocalInferenceServiceReference{Name: isvcName},
			Name:                "loraA",
			Path:                path,
		},
	}
}

func newVLLMReconciler(t *testing.T, objs []client.Object, vc VLLMAdapterClient, urls []string) (*LoRAAdapterReconciler, client.Client) {
	t.Helper()
	scheme := newLoRARecnScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	return &LoRAAdapterReconciler{
		Client:     cl,
		Scheme:     scheme,
		VLLMClient: vc,
		ReplicaURLResolver: func(context.Context, client.Client, *inferencev1alpha1.InferenceService) ([]string, error) {
			return urls, nil
		},
		Now: func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}, cl
}

func reconcileAdapter(t *testing.T, r *LoRAAdapterReconciler, adapter *inferencev1alpha1.LoRAAdapter) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: adapter.Namespace}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func getAdapter(t *testing.T, cl client.Client, name string) inferencev1alpha1.LoRAAdapter {
	t.Helper()
	var got inferencev1alpha1.LoRAAdapter
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &got); err != nil {
		t.Fatalf("Get adapter: %v", err)
	}
	return got
}

func TestLoRAAdapterVLLM_LoadsOnEveryReadyPod(t *testing.T) {
	var mu sync.Mutex
	loads := map[string]int{}
	handler := func(pod string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
				_, _ = w.Write([]byte(`{"data":[{"id":"base","parent":null,"root":"/m"}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/load_lora_adapter":
				mu.Lock()
				loads[pod]++
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}
	}
	p1 := httptest.NewServer(handler("p1"))
	defer p1.Close()
	p2 := httptest.NewServer(handler("p2"))
	defer p2.Close()

	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	r, _ := newVLLMReconciler(t, []client.Object{isvc, adapter},
		NewVLLMAdapterClient(p1.Client()), []string{p1.URL, p2.URL})
	reconcileAdapter(t, r, adapter)

	mu.Lock()
	defer mu.Unlock()
	if loads["p1"] != 1 || loads["p2"] != 1 {
		t.Fatalf("load requests = %v, want one on every ready pod", loads)
	}
}

func TestLoRAAdapterVLLM_RefusesDisabledLoRA(t *testing.T) {
	isvc := vllmLoRAISVC()
	isvc.Spec.VLLMConfig = nil // typed opt-in absent
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)

	if len(fc.listCalls) != 0 || len(fc.loadCalls) != 0 {
		t.Fatalf("HTTP was attempted with LoRA disabled: list=%v load=%v", fc.listCalls, fc.loadCalls)
	}
	got := getAdapter(t, cl, adapter.Name)
	avail := findCondition(got.Status.Conditions, LoRAConditionAvailable)
	if avail == nil || avail.Reason != LoRAReasonLoRADisabled || avail.Status != metav1.ConditionFalse {
		t.Fatalf("Available = %+v, want False/%s", avail, LoRAReasonLoRADisabled)
	}
	errCond := findCondition(got.Status.Conditions, LoRAConditionError)
	if errCond == nil || errCond.Status != metav1.ConditionTrue || errCond.Reason != LoRAReasonLoRADisabled {
		t.Fatalf("Error = %+v, want True/%s", errCond, LoRAReasonLoRADisabled)
	}
}

func TestLoRAAdapterVLLM_EffectiveLoraDetection(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name string
		cfg  *inferencev1alpha1.VLLMConfig
		args []string
		env  []corev1.EnvVar
		want bool
	}{
		{name: "typed enable", cfg: &inferencev1alpha1.VLLMConfig{EnableLora: &on}, want: true},
		{name: "unset", cfg: &inferencev1alpha1.VLLMConfig{}, want: false},
		{name: "extraArgs enable without dynamic env", cfg: &inferencev1alpha1.VLLMConfig{}, args: []string{"--enable-lora"}, want: false},
		{name: "extraArgs enable with dynamic env", cfg: &inferencev1alpha1.VLLMConfig{}, args: []string{"--enable-lora"},
			env: []corev1.EnvVar{{Name: vllmAllowedRuntimeLoraEnv, Value: "true"}}, want: true},
		{name: "extraArgs no-enable wins", cfg: &inferencev1alpha1.VLLMConfig{EnableLora: &on}, args: []string{"--no-enable-lora"}, want: false},
		{name: "typed false", cfg: &inferencev1alpha1.VLLMConfig{EnableLora: &off}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{Spec: inferencev1alpha1.InferenceServiceSpec{
				Runtime: RuntimeVLLM, VLLMConfig: tc.cfg, ExtraArgs: tc.args, Env: tc.env,
			}}
			got, _ := vllmDynamicLoraEnabled(isvc)
			if got != tc.want {
				t.Errorf("vllmDynamicLoraEnabled = %v, want %v", got, tc.want)
			}
		})
	}

	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Runtime: RuntimeVLLM, VLLMConfig: &inferencev1alpha1.VLLMConfig{EnableLora: &on},
			Env: []corev1.EnvVar{{Name: vllmAllowedRuntimeLoraEnv, Value: "false"}},
		},
	}
	if ok, _ := vllmDynamicLoraEnabled(isvc); ok {
		t.Error("a false VLLM_ALLOW_RUNTIME_LORA_UPDATING override must disable dynamic updating")
	}
}

func TestLoRAAdapterVLLM_SendsAPIKeyOnEveryRequest(t *testing.T) {
	const key = "sk-test-key"
	var mu sync.Mutex
	var auths []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/load_lora_adapter":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/unload_lora_adapter":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	isvc := vllmLoRAISVC()
	isvc.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{APIKeySecretRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "api-key"}, Key: "key",
	}}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-key", Namespace: "default"},
		Data:       map[string][]byte{"key": []byte(key)},
	}
	adapter := vllmAdapter("/loras/a", isvc.Name)
	r, cl := newVLLMReconciler(t, []client.Object{isvc, sec, adapter}, NewVLLMAdapterClient(srv.Client()), []string{srv.URL})
	adapter.Status.LoadedPath = "/loras/a"
	reconcileAdapter(t, r, adapter)

	// Then delete to exercise the unload request with the same key.
	got := getAdapter(t, cl, adapter.Name)
	if err := cl.Delete(context.Background(), &got); err != nil {
		t.Fatalf("delete adapter: %v", err)
	}
	reconcileAdapter(t, r, &got)

	mu.Lock()
	defer mu.Unlock()
	if len(auths) < 2 {
		t.Fatalf("recorded requests = %v, want list/load/unload requests", auths)
	}
	for _, line := range auths {
		if !strings.HasSuffix(line, "Bearer "+key) {
			t.Errorf("request %q lacks the bearer key", line)
		}
	}
	if len(auths) != 3 {
		t.Errorf("recorded %d requests (%v), want 3", len(auths), auths)
	}
}

func TestLoRAAdapterVLLM_RefusesUnresolvableAPIKey(t *testing.T) {
	isvc := vllmLoRAISVC()
	isvc.Spec.ExtraArgs = []string{"--api-key", "$(MY_KEY)"}
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)

	if len(fc.listCalls) != 0 {
		t.Fatalf("HTTP attempted despite unresolvable key: %v", fc.listCalls)
	}
	got := getAdapter(t, cl, adapter.Name)
	cond := findCondition(got.Status.Conditions, LoRAConditionError)
	if cond == nil || cond.Reason != LoRAReasonAPIKeyUnsupported {
		t.Fatalf("Error = %+v, want %s", cond, LoRAReasonAPIKeyUnsupported)
	}
}

func TestLoRAAdapterVLLM_NoReadyReplicas(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, nil)
	res := reconcileAdapter(t, r, adapter)
	if res.RequeueAfter <= 0 {
		t.Error("NoReadyReplicas must requeue")
	}
	if len(fc.listCalls) != 0 || len(fc.loadCalls) != 0 {
		t.Fatalf("HTTP was attempted with no ready pods")
	}
	got := getAdapter(t, cl, adapter.Name)
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Reason != LoRAReasonNoReadyReplicas || loaded.Status != metav1.ConditionFalse {
		t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonNoReadyReplicas)
	}
}

func TestLoRAAdapterVLLM_SkipsPodAlreadyServingSamePath(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{listByURL: map[string]map[string]string{"http://pod": {"loraA": "/loras/a"}}}
	r, _ := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)
	if len(fc.loadCalls) != 0 {
		t.Fatalf("loaded an already served adapter: %+v", fc.loadCalls)
	}
}

func TestLoRAAdapterVLLM_ReloadsPathChangeInPlace(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/new", isvc.Name)
	fc := &fakeVLLMClient{listByURL: map[string]map[string]string{"http://pod": {"loraA": "/loras/old"}}}
	r, _ := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)
	if len(fc.loadCalls) != 1 || !fc.loadCalls[0].InPlace || fc.loadCalls[0].Path != "/loras/new" {
		t.Fatalf("load calls = %+v, want one in-place reload", fc.loadCalls)
	}
}

func TestLoRAAdapterVLLM_ResyncsAfterPodRestart(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, _ := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	res := reconcileAdapter(t, r, adapter)
	if res.RequeueAfter != vllmAdapterResyncInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, vllmAdapterResyncInterval)
	}
	// The restarted pod reports no adapter and must be loaded again.
	reconcileAdapter(t, r, adapter)
	if len(fc.loadCalls) != 2 {
		t.Fatalf("load calls = %d, want 2 across resyncs", len(fc.loadCalls))
	}
}

func TestLoRAAdapterVLLM_PartialPodFailureAttemptsAllPods(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{loadErr: map[string]error{"http://p1": errors.New("boom")}}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://p1", "http://p2"})
	reconcileAdapter(t, r, adapter)
	if len(fc.loadCalls) != 2 {
		t.Fatalf("load calls = %+v, want both pods attempted", fc.loadCalls)
	}
	got := getAdapter(t, cl, adapter.Name)
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonLoadUnsuccessful {
		t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonLoadUnsuccessful)
	}
	errCond := findCondition(got.Status.Conditions, LoRAConditionError)
	if errCond == nil || errCond.Status != metav1.ConditionTrue {
		t.Fatalf("Error = %+v, want True", errCond)
	}
}

func TestLoRAAdapterVLLM_CancelledContextStopsLoop(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	ctx, cancel := context.WithCancel(context.Background())
	fc := &fakeVLLMClient{afterList: cancel}
	scheme := newLoRARecnScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(isvc, adapter).
		WithStatusSubresource(&inferencev1alpha1.LoRAAdapter{}).Build()
	r := &LoRAAdapterReconciler{
		Client: cl, Scheme: scheme, VLLMClient: fc,
		ReplicaURLResolver: func(context.Context, client.Client, *inferencev1alpha1.InferenceService) ([]string, error) {
			return []string{"http://p1", "http://p2"}, nil
		},
		Now: time.Now,
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: adapter.Name, Namespace: "default"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reconcile err = %v, want context.Canceled", err)
	}
	if len(fc.listCalls) != 1 {
		t.Fatalf("list calls = %v, want only the first pod", fc.listCalls)
	}
}

func TestLoRAAdapterVLLM_DeleteUnloadsEveryPod(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	now := metav1.Now()
	adapter.DeletionTimestamp = &now
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://p1", "http://p2"})
	reconcileAdapter(t, r, adapter)
	if len(fc.unloadCalls) != 2 {
		t.Fatalf("unload calls = %+v, want both pods", fc.unloadCalls)
	}
	var got inferencev1alpha1.LoRAAdapter
	err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: "default"}, &got)
	if err == nil && len(got.Finalizers) != 0 {
		t.Errorf("finalizer still present after delete: %v", got.Finalizers)
	}
}

func TestLoRAAdapterVLLM_DeleteIgnoresUnloaded404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/unload_lora_adapter" {
			http.NotFound(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	now := metav1.Now()
	adapter.DeletionTimestamp = &now
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter},
		NewVLLMAdapterClient(srv.Client()), []string{srv.URL})
	reconcileAdapter(t, r, adapter)
	var got inferencev1alpha1.LoRAAdapter
	err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: "default"}, &got)
	if err == nil && len(got.Finalizers) != 0 {
		t.Errorf("404 unload kept finalizer: %v", got.Finalizers)
	}
}

func TestLoRAAdapterVLLM_DeleteUnloadErrorDropsFinalizer(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	now := metav1.Now()
	adapter.DeletionTimestamp = &now
	fc := &fakeVLLMClient{unloadErr: map[string]error{"http://p1": errors.New("unload failed")}}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://p1"})
	reconcileAdapter(t, r, adapter)
	if len(fc.unloadCalls) != 1 {
		t.Fatalf("unload calls = %+v, want one", fc.unloadCalls)
	}
	var got inferencev1alpha1.LoRAAdapter
	err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: "default"}, &got)
	if err == nil && len(got.Finalizers) != 0 {
		t.Errorf("unload error kept finalizer: %v", got.Finalizers)
	}
}

func TestDefaultVLLMReplicaURLResolver_ServingPortAndReadyOnly(t *testing.T) {
	s := runtime.NewScheme()
	if err := inferencev1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := discoveryv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	ready := true
	notReady := false
	port := int32(9000)
	isvc := vllmLoRAISVC()
	isvc.Spec.ContainerPort = &port
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "isvc-vllm-abc",
			Namespace: "default",
			Labels:    map[string]string{"kubernetes.io/service-name": sanitizeDNSName(isvc.Name)},
		},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
			{Addresses: []string{"10.0.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: &notReady}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(isvc, slice).Build()
	urls, err := defaultVLLMReplicaURLResolver(context.Background(), cl, isvc)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	want := []string{"http://10.0.0.1:9000"}
	if fmt.Sprint(urls) != fmt.Sprint(want) {
		t.Fatalf("urls = %v, want %v", urls, want)
	}
}

func TestLoRAAdapterVLLM_ReloadsWhenRootEmptyAndPathChanged(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/v2", isvc.Name)
	adapter.Status.LoadedPath = "/loras/v1"
	fc := &fakeVLLMClient{listByURL: map[string]map[string]string{"http://pod": {"loraA": ""}}}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)

	if len(fc.loadCalls) != 1 {
		t.Fatalf("load calls = %+v, want one reload after root-empty path change", fc.loadCalls)
	}
	if !fc.loadCalls[0].InPlace || fc.loadCalls[0].Path != "/loras/v2" {
		t.Fatalf("load call = %+v, want in-place load of /loras/v2", fc.loadCalls[0])
	}
	got := getAdapter(t, cl, adapter.Name)
	if got.Status.LoadedPath != "/loras/v2" {
		t.Fatalf("LoadedPath = %q, want /loras/v2", got.Status.LoadedPath)
	}
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionTrue {
		t.Fatalf("Loaded = %+v, want True", loaded)
	}
}

func TestLoRAAdapterVLLM_NoStatusWriteWhenResyncNoop(t *testing.T) {
	isvc := vllmLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{listByURL: map[string]map[string]string{"http://pod": {"loraA": "/loras/a"}}}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})

	reconcileAdapter(t, r, adapter)
	first := getAdapter(t, cl, adapter.Name)
	if first.Status.LoadedPath != "/loras/a" {
		t.Fatalf("first reconcile LoadedPath = %q, want /loras/a", first.Status.LoadedPath)
	}
	if len(fc.loadCalls) != 0 {
		t.Fatalf("load calls = %+v, want none for already-serving pod", fc.loadCalls)
	}

	reconcileAdapter(t, r, adapter)
	second := getAdapter(t, cl, adapter.Name)
	if second.ResourceVersion != first.ResourceVersion {
		t.Errorf("no-op resync wrote status: rv %q -> %q", first.ResourceVersion, second.ResourceVersion)
	}
}

func TestVLLMAPIKeyFlag_LastWinsAndRejectsEmpty(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		value     string
		found     bool
		templated bool
	}{
		{"last literal wins", []string{"--api-key=old", "--api-key=new"}, "new", true, false},
		{"last templated wins", []string{"--api-key=old", "--api-key=$(VAR)"}, "", true, true},
		{"literal after template wins", []string{"--api-key=$(VAR)", "--api-key=new"}, "new", true, false},
		{"trailing bare flag reports no value", []string{"--api-key"}, "", true, false},
		{"empty inline reports no value", []string{"--api-key="}, "", true, false},
		{"absent", []string{"--host", "0.0.0.0"}, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, found, templated := vllmAPIKeyFlag(tc.args)
			if value != tc.value || found != tc.found || templated != tc.templated {
				t.Errorf("vllmAPIKeyFlag(%v) = (%q,%v,%v), want (%q,%v,%v)",
					tc.args, value, found, templated, tc.value, tc.found, tc.templated)
			}
		})
	}

	isvc := vllmLoRAISVC()
	isvc.Spec.ExtraArgs = []string{"--api-key"}
	if _, err := resolveVLLMAdapterKey(context.Background(), nil, isvc); err == nil {
		t.Error("resolveVLLMAdapterKey accepted an empty --api-key value")
	}
}
