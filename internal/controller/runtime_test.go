package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// containsArg reports whether args contains the given flag. When value is
// non-empty, it also requires the immediately following entry to equal value
// (i.e. `--flag value` as separate slice elements, which is how BuildArgs
// emits everything).
// flagValue returns the value following the first occurrence of flag, and
// whether the flag was present (argValue cannot tell absent from "").
func flagValue(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func containsArg(args []string, flag, value string) bool {
	for i, a := range args {
		if a != flag {
			continue
		}
		if value == "" {
			return true
		}
		if i+1 < len(args) && args[i+1] == value {
			return true
		}
	}
	return false
}

// countFlagAnyForm counts flag in both the separate form (--flag value) and
// the inline form (--flag=value). countArg matches only the verbatim form,
// which tests that tell --metrics=true from a bare --metrics rely on.
func countFlagAnyForm(args []string, flag string) int {
	n := 0
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			n++
		}
	}
	return n
}

// indexOfFlag returns the position of flag in args, or -1.
func indexOfFlag(args []string, flag string) int {
	for i, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return i
		}
	}
	return -1
}

// ptrString, ptrBool, ptrInt32 are local helpers so tests read naturally.
func ptrBool(b bool) *bool          { return &b }
func ptrFloat64(f float64) *float64 { return &f }
func ptrInt32(i int32) *int32       { return &i }
func ptrString(s string) *string    { return &s }

type FlagCheck struct {
	flag  string
	value string
}

func TestRuntimeNameLabel(t *testing.T) {
	cases := []struct {
		name     string
		runtime  string
		expected string
	}{
		{name: "empty runtime defaults to llamacpp", runtime: "", expected: "llamacpp"},
		{name: "vllm passes through", runtime: "vllm", expected: "vllm"},
		{name: "tgi passes through", runtime: "tgi", expected: "tgi"},
		{name: "personaplex passes through", runtime: "personaplex", expected: "personaplex"},
		{name: "generic passes through", runtime: "generic", expected: "generic"},
		{name: "llamacpp-router passes through", runtime: "llamacpp-router", expected: "llamacpp-router"},
		// Future runtimes (vllm-swift on metal, etc.) pass through
		// untouched: the label is the user-declared identifier, not a
		// validated enum, so new backends do not need to update this map.
		{name: "unknown runtime passes through verbatim", runtime: "future-thing", expected: "future-thing"},
		{name: "sglang passes through", runtime: "sglang", expected: "sglang"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{Runtime: tc.runtime},
			}
			if got := runtimeNameLabel(isvc); got != tc.expected {
				t.Errorf("runtimeNameLabel(%q) = %q, want %q", tc.runtime, got, tc.expected)
			}
		})
	}

	t.Run("nil isvc returns llamacpp", func(t *testing.T) {
		if got := runtimeNameLabel(nil); got != "llamacpp" {
			t.Errorf("runtimeNameLabel(nil) = %q, want %q", got, "llamacpp")
		}
	})
}

func TestResolveGPUCount(t *testing.T) {
	cases := []struct {
		expected int32
		isvc     *inferencev1alpha1.InferenceService
		model    *inferencev1alpha1.Model
		name     string
	}{
		{
			expected: 1,
			isvc:     &inferencev1alpha1.InferenceService{},
			model: &inferencev1alpha1.Model{
				Spec: inferencev1alpha1.ModelSpec{
					Hardware: &inferencev1alpha1.HardwareSpec{
						GPU: &inferencev1alpha1.GPUSpec{
							Count: 1,
						},
					},
				},
			},
			name: "model.Spec.Hardware.GPU.Count set resolve GPU count",
		},
		{
			expected: 1,
			isvc: &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Resources: &inferencev1alpha1.InferenceResourceRequirements{
						GPU: 1,
					},
				},
			},
			model: &inferencev1alpha1.Model{},
			name:  "isvc.Spec.Resources.GPU set resolve GPU count",
		},
		{
			expected: 1,
			isvc: &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Resources: &inferencev1alpha1.InferenceResourceRequirements{
						GPU: 2,
					},
				},
			},
			model: &inferencev1alpha1.Model{
				Spec: inferencev1alpha1.ModelSpec{
					Hardware: &inferencev1alpha1.HardwareSpec{
						GPU: &inferencev1alpha1.GPUSpec{
							Count: 1,
						},
					},
				},
			},
			name: "model.Spec.Hardware.GPU.Count have precedence over isvc.Spec.Resources.GPU",
		},
		{
			expected: 0,
			isvc:     &inferencev1alpha1.InferenceService{},
			model:    &inferencev1alpha1.Model{},
			name:     "no GPU set resolve to 0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := resolveGPUCount(tc.isvc, tc.model)
			if actual != tc.expected {
				t.Errorf("expected %d GPU count, got: %d", tc.expected, actual)
			}
		})
	}
}

func TestResolveBackend_SGLang(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{Runtime: "sglang"},
	}
	backend := resolveBackend(isvc)
	if _, ok := backend.(*SGLangBackend); !ok {
		t.Errorf("resolveBackend(sglang) = %T, want *SGLangBackend", backend)
	}
}

func TestResolveBackend_LlamaCppRouter(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{Runtime: "llamacpp-router"},
	}
	backend := resolveBackend(isvc)
	if _, ok := backend.(*LlamaCppRouterBackend); !ok {
		t.Errorf("resolveBackend(llamacpp-router) = %T, want *LlamaCppRouterBackend", backend)
	}
}

// An unknown runtime falls through to llama.cpp, so a missing case would
// silently serve a .rad file with the wrong engine.
func TestResolveBackend_Radiance(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{Runtime: RuntimeRadiance},
	}
	backend := resolveBackend(isvc)
	if _, ok := backend.(*RadianceBackend); !ok {
		t.Errorf("resolveBackend(radiance) = %T, want *RadianceBackend", backend)
	}
}

func TestVLLMIdleProbe(t *testing.T) {
	backend := &VLLMBackend{}
	client := &http.Client{Timeout: 5 * time.Second}
	cases := []struct {
		name     string
		body     string
		status   int
		wantErr  bool
		wantIdle bool
	}{
		{"idle when sum is 0", "vllm:num_requests_running{m=\"a\"} 0\n", 200, false, true},
		{"busy when sum > 0", "vllm:num_requests_running 3\n", 200, false, false},
		{"busy when absent", "other_metric 5\n", 200, false, false},
		{"error on non-200", "", 500, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			probe := backend.IdleProbe(nil, client)
			idle, err := probe(context.Background(), server.URL)
			if tc.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
			if idle != tc.wantIdle {
				t.Errorf("idle = %v, want %v", idle, tc.wantIdle)
			}
		})
	}
}

func TestTGIIdleProbe(t *testing.T) {
	backend := &TGIBackend{}
	client := &http.Client{Timeout: 5 * time.Second}
	cases := []struct {
		name     string
		body     string
		status   int
		wantErr  bool
		wantIdle bool
	}{
		{"idle when value is 0", "tgi_batch_current_size 0\n", 200, false, true},
		{"busy when value > 0", "tgi_batch_current_size 3\n", 200, false, false},
		{"busy when absent", "other_metric 5\n", 200, false, false},
		{"error on non-200", "", 500, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			probe := backend.IdleProbe(nil, client)
			idle, err := probe(context.Background(), server.URL)
			if tc.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
			if idle != tc.wantIdle {
				t.Errorf("idle = %v, want %v", idle, tc.wantIdle)
			}
		})
	}
}

func TestSGLangIdleProbe(t *testing.T) {
	backend := &SGLangBackend{}
	client := &http.Client{Timeout: 5 * time.Second}
	cases := []struct {
		name     string
		body     string
		status   int
		wantErr  bool
		wantIdle bool
	}{
		{"idle when sum is 0", "sglang:num_running_reqs{model_name=\"llama\"} 0\n", 200, false, true},
		{"busy when sum > 0", "sglang:num_running_reqs{model_name=\"llama\"} 3\n", 200, false, false},
		{"busy when absent", "other_metric 5\n", 200, false, false},
		{"error on non-200", "", 500, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			probe := backend.IdleProbe(nil, client)
			idle, err := probe(context.Background(), server.URL)
			if tc.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
			if idle != tc.wantIdle {
				t.Errorf("idle = %v, want %v", idle, tc.wantIdle)
			}
		})
	}
}

func TestGenericIdleProbe(t *testing.T) {
	client := &http.Client{Timeout: 5 * time.Second}
	cases := []struct {
		name            string
		isvc            *inferencev1alpha1.InferenceService
		status          int
		wantErr         bool
		wantUnsupported bool
		wantIdle        bool
	}{
		{
			name: "idle on 200 with annotation",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						inferencev1alpha1.AnnotationIdleEndpoint: "/health",
					},
				},
			},
			status: 200, wantErr: false, wantIdle: true,
		},
		{
			name: "busy on 404 with annotation",
			isvc: &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						inferencev1alpha1.AnnotationIdleEndpoint: "/health",
					},
				},
			},
			status: 404, wantErr: false, wantIdle: false,
		},
		{
			name:    "unsupported when annotation absent",
			isvc:    &inferencev1alpha1.InferenceService{},
			wantErr: true, wantUnsupported: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &GenericBackend{}
			var server *httptest.Server
			if tc.status != 0 {
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
				}))
				defer server.Close()
			}

			probe := backend.IdleProbe(tc.isvc, client)
			var idle bool
			var err error
			if server != nil {
				idle, err = probe(context.Background(), server.URL)
			} else {
				idle, err = probe(context.Background(), "http://example.com")
			}

			if tc.wantUnsupported {
				if !errors.Is(err, errIdleUnsupported) {
					t.Errorf("expected errIdleUnsupported, got: %v", err)
				}
			} else if tc.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
			if idle != tc.wantIdle {
				t.Errorf("idle = %v, want %v", idle, tc.wantIdle)
			}
		})
	}
}

func TestGenericMetricIdleProbe(t *testing.T) {
	client := &http.Client{Timeout: 5 * time.Second}
	metricAnno := func(extra map[string]string) *inferencev1alpha1.InferenceService {
		anno := map[string]string{inferencev1alpha1.AnnotationIdleMetric: "vllm:num_requests_running"}
		for k, v := range extra {
			anno[k] = v
		}
		return &inferencev1alpha1.InferenceService{ObjectMeta: metav1.ObjectMeta{Annotations: anno}}
	}
	cases := []struct {
		name     string
		isvc     *inferencev1alpha1.InferenceService
		body     string
		status   int
		wantErr  bool
		wantIdle bool
	}{
		{"idle when gauge sum is 0", metricAnno(nil), "vllm:num_requests_running{m=\"a\"} 0\n", 200, false, true},
		{"busy when gauge sum > 0", metricAnno(nil), "vllm:num_requests_running 2\n", 200, false, false},
		{"idle at threshold", metricAnno(map[string]string{inferencev1alpha1.AnnotationIdleMetricThreshold: "1"}), "vllm:num_requests_running 1\n", 200, false, true},
		{"busy above threshold", metricAnno(map[string]string{inferencev1alpha1.AnnotationIdleMetricThreshold: "1"}), "vllm:num_requests_running 2\n", 200, false, false},
		{"busy when gauge absent (fail closed)", metricAnno(nil), "other_metric 0\n", 200, false, false},
		{"error on non-200", metricAnno(nil), "", 503, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			probe := (&GenericBackend{}).IdleProbe(tc.isvc, client)
			idle, err := probe(context.Background(), server.URL)
			if tc.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if idle != tc.wantIdle {
				t.Errorf("idle = %v, want %v", idle, tc.wantIdle)
			}
			if gotPath != "/metrics" {
				t.Errorf("scraped path = %q, want /metrics", gotPath)
			}
		})
	}

	t.Run("custom metrics path", func(t *testing.T) {
		var gotPath string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.WriteHeader(200)
			_, _ = w.Write([]byte("vllm:num_requests_running 0\n"))
		}))
		defer server.Close()
		isvc := metricAnno(map[string]string{inferencev1alpha1.AnnotationIdleMetricPath: "/proxy/metrics"})
		idle, err := (&GenericBackend{}).IdleProbe(isvc, client)(context.Background(), server.URL)
		if err != nil || !idle {
			t.Errorf("idle=%v err=%v, want idle with no error", idle, err)
		}
		if gotPath != "/proxy/metrics" {
			t.Errorf("scraped path = %q, want /proxy/metrics", gotPath)
		}
	})

	t.Run("metric annotation takes precedence over idle-endpoint", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/metrics" {
				t.Errorf("expected /metrics scrape, got %q", r.URL.Path)
			}
			w.WriteHeader(200)
			_, _ = w.Write([]byte("vllm:num_requests_running 0\n"))
		}))
		defer server.Close()
		isvc := metricAnno(map[string]string{inferencev1alpha1.AnnotationIdleEndpoint: "/health"})
		idle, err := (&GenericBackend{}).IdleProbe(isvc, client)(context.Background(), server.URL)
		if err != nil || !idle {
			t.Errorf("idle=%v err=%v, want metric mode to win", idle, err)
		}
	})
}

func TestIdleDetectorConformance(t *testing.T) {
	backends := []struct {
		name    string
		backend RuntimeBackend
	}{
		{"llamacpp", &LlamaCppBackend{}},
		{"llamacpp-router", &LlamaCppRouterBackend{}},
		{"vllm", &VLLMBackend{}},
		{"tgi", &TGIBackend{}},
		{"sglang", &SGLangBackend{}},
		{"generic", &GenericBackend{}},
		{"radiance", &RadianceBackend{}},
		{"dluth", &DluthBackend{}},
	}
	for _, tc := range backends {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := tc.backend.(IdleDetector); !ok {
				t.Errorf("%T does not implement IdleDetector", tc.backend)
			}
		})
	}

	t.Run("personaplex must NOT implement IdleDetector", func(t *testing.T) {
		if reflect.TypeOf(&PersonaPlexBackend{}).Implements(reflect.TypeOf((*IdleDetector)(nil)).Elem()) {
			t.Error("PersonaPlexBackend must NOT implement IdleDetector")
		}
	})
}

// errorRoundTripper always returns a transport error.
type errorRoundTripper struct{}

func (e *errorRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("simulated transport failure")
}

// errorReadCloser implements io.ReadCloser that always fails on Read.
type errorReadCloser struct{}

func (e *errorReadCloser) Read(_ []byte) (int, error) {
	return 0, fmt.Errorf("simulated read failure")
}

func (e *errorReadCloser) Close() error { return nil }

// errorBodyRoundTripper returns a 200 response whose Body fails on Read.
type errorBodyRoundTripper struct{}

func (e *errorBodyRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(&errorReadCloser{}),
	}, nil
}

// malformedJSONRoundTripper returns a 200 response with non-JSON body.
type malformedJSONRoundTripper struct{}

func (m *malformedJSONRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("not json")),
	}, nil
}

func TestVLLMIdleProbeTransportError(t *testing.T) {
	backend := &VLLMBackend{}
	client := &http.Client{
		Transport: &errorRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestVLLMIdleProbeBodyReadError(t *testing.T) {
	backend := &VLLMBackend{}
	client := &http.Client{
		Transport: &errorBodyRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected body read error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestTGIIdleProbeTransportError(t *testing.T) {
	backend := &TGIBackend{}
	client := &http.Client{
		Transport: &errorRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestTGIIdleProbeBodyReadError(t *testing.T) {
	backend := &TGIBackend{}
	client := &http.Client{
		Transport: &errorBodyRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected body read error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestSGLangIdleProbeTransportError(t *testing.T) {
	backend := &SGLangBackend{}
	client := &http.Client{
		Transport: &errorRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestSGLangIdleProbeBodyReadError(t *testing.T) {
	backend := &SGLangBackend{}
	client := &http.Client{
		Transport: &errorBodyRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected body read error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestLlamaCppIdleProbeTransportError(t *testing.T) {
	backend := &LlamaCppBackend{}
	client := &http.Client{
		Transport: &errorRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestLlamaCppIdleProbeBodyReadError(t *testing.T) {
	backend := &LlamaCppBackend{}
	client := &http.Client{
		Transport: &errorBodyRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected body read error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestLlamaCppIdleProbeJSONUnmarshalError(t *testing.T) {
	backend := &LlamaCppBackend{}
	client := &http.Client{
		Transport: &malformedJSONRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(nil, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8000")
	if err == nil {
		t.Fatal("expected JSON unmarshal error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

func TestGenericIdleProbeTransportError(t *testing.T) {
	backend := &GenericBackend{}
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				inferencev1alpha1.AnnotationIdleEndpoint: "/health",
			},
		},
	}
	client := &http.Client{
		Transport: &errorRoundTripper{},
		Timeout:   5 * time.Second,
	}
	probe := backend.IdleProbe(isvc, client)
	idle, err := probe(context.Background(), "http://10.0.0.1:8080")
	if err == nil {
		t.Fatal("expected transport error, got nil")
	}
	if idle {
		t.Errorf("expected idle=false on error")
	}
}

// TestIdleProbeRequestCreationError exercises the defensive error-handling
// branch after http.NewRequestWithContext in each backend's IdleProbe. A URL
// with a null byte causes request construction to fail.
func TestIdleProbeRequestCreationError(t *testing.T) {
	cases := []struct {
		name    string
		backend IdleDetector
		isvc    *inferencev1alpha1.InferenceService
	}{
		{"llamacpp", &LlamaCppBackend{}, nil},
		{"llamacpp-router", &LlamaCppRouterBackend{}, nil},
		{"vllm", &VLLMBackend{}, nil},
		{"tgi", &TGIBackend{}, nil},
		{"sglang", &SGLangBackend{}, nil},
		{"radiance", &RadianceBackend{}, nil},
		{"dluth", &DluthBackend{}, nil},
		{"generic", &GenericBackend{}, &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					inferencev1alpha1.AnnotationIdleEndpoint: "/health",
				},
			},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := tc.backend.IdleProbe(tc.isvc, &http.Client{Timeout: 5 * time.Second})
			idle, err := probe(context.Background(), "http://\x00bad")
			if err == nil {
				t.Fatal("expected request creation error, got nil")
			}
			if idle {
				t.Errorf("expected idle=false on error")
			}
		})
	}
}

func TestLlamaCppRouterBackend_BuildArgs(t *testing.T) {
	backend := &LlamaCppRouterBackend{}
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{},
	}
	model := &inferencev1alpha1.Model{}
	args := backend.BuildArgs(isvc, model, "", "", 8080)

	// Router mode should use --models-dir instead of --model
	if !containsArg(args, "--models-dir", "/models") {
		t.Error("BuildArgs should include --models-dir /models")
	}

	// Should include standard host and port flags
	if !containsArg(args, "--host", "::") {
		t.Error("BuildArgs should include --host ::")
	}
	if !containsArg(args, "--port", "8080") {
		t.Error("BuildArgs should include --port 8080")
	}

	// Should include metrics flag
	if !containsArg(args, "--metrics", "") {
		t.Error("BuildArgs should include --metrics")
	}

	// Should NOT include --model flag (router mode uses --models-dir)
	if containsArg(args, "--model", "") {
		t.Error("BuildArgs should NOT include --model in router mode")
	}
}

func TestLlamaCppRouterBackend_NeedsModelInit(t *testing.T) {
	backend := &LlamaCppRouterBackend{}
	if backend.NeedsModelInit() {
		t.Error("LlamaCppRouterBackend should not need model init container")
	}
}

func TestLlamaCppRouterBackend_Defaults(t *testing.T) {
	backend := &LlamaCppRouterBackend{}

	if backend.ContainerName() != "llama-server" {
		t.Errorf("ContainerName = %q, want \"llama-server\"", backend.ContainerName())
	}

	if backend.DefaultImage() != llamaCppCPUImage {
		t.Errorf("DefaultImage = %q, want %q", backend.DefaultImage(), llamaCppCPUImage)
	}

	if backend.DefaultPort() != 8080 {
		t.Errorf("DefaultPort = %d, want 8080", backend.DefaultPort())
	}

	if backend.DefaultHPAMetric() != "llamacpp:requests_processing" {
		t.Errorf("DefaultHPAMetric = %q, want \"llamacpp:requests_processing\"", backend.DefaultHPAMetric())
	}
}

func TestLlamaCppRouterBackend_BuildProbes(t *testing.T) {
	backend := &LlamaCppRouterBackend{}
	startup, liveness, readiness := backend.BuildProbes(8080)

	// Verify startup probe
	if startup == nil {
		t.Fatal("startup probe should not be nil")
	}
	if startup.ProbeHandler.HTTPGet == nil {
		t.Fatal("startup probe HTTPGet should not be nil")
	}
	if startup.ProbeHandler.HTTPGet.Path != "/health" {
		t.Errorf("startup probe path = %q, want \"/health\"", startup.ProbeHandler.HTTPGet.Path)
	}
	if startup.PeriodSeconds != 10 {
		t.Errorf("startup probe period = %d, want 10", startup.PeriodSeconds)
	}
	if startup.FailureThreshold != 180 {
		t.Errorf("startup probe failure threshold = %d, want 180", startup.FailureThreshold)
	}

	// Verify liveness probe
	if liveness == nil {
		t.Fatal("liveness probe should not be nil")
	}
	if liveness.ProbeHandler.HTTPGet == nil {
		t.Fatal("liveness probe HTTPGet should not be nil")
	}
	if liveness.ProbeHandler.HTTPGet.Path != "/health" {
		t.Errorf("liveness probe path = %q, want \"/health\"", liveness.ProbeHandler.HTTPGet.Path)
	}
	if liveness.PeriodSeconds != 15 {
		t.Errorf("liveness probe period = %d, want 15", liveness.PeriodSeconds)
	}
	if liveness.FailureThreshold != 3 {
		t.Errorf("liveness probe failure threshold = %d, want 3", liveness.FailureThreshold)
	}

	// Verify readiness probe
	if readiness == nil {
		t.Fatal("readiness probe should not be nil")
	}
	if readiness.ProbeHandler.HTTPGet == nil {
		t.Fatal("readiness probe HTTPGet should not be nil")
	}
	if readiness.ProbeHandler.HTTPGet.Path != "/health" {
		t.Errorf("readiness probe path = %q, want \"/health\"", readiness.ProbeHandler.HTTPGet.Path)
	}
	if readiness.PeriodSeconds != 10 {
		t.Errorf("readiness probe period = %d, want 10", readiness.PeriodSeconds)
	}
	if readiness.FailureThreshold != 3 {
		t.Errorf("readiness probe failure threshold = %d, want 3", readiness.FailureThreshold)
	}
}

// TestBindAddressAcrossRuntimes verifies that spec.bindAddress is wired into
// every runtime builder with the correct flag name and that the default "::"
// is preserved when bindAddress is unset. It also checks that extraArgs
// precedence is respected (extraArgs wins).
func TestBindAddressAcrossRuntimes(t *testing.T) {
	model := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "test-model", Namespace: "default"},
	}
	const modelPath = "/models/test"
	const port = int32(8000)

	cases := []struct {
		name       string
		runtime    string
		bindAddr   string
		extraArgs  []string
		wantFlag   string // the flag name (--host or --hostname)
		wantValue  string
		wantAbsent bool // when true, the flag must NOT appear (extraArgs took precedence)
	}{
		// radiance is absent: its bind address goes into the rendered config,
		// not a flag (TestRenderRadianceConfig covers it).

		// --- Default: bindAddress unset → "::" ---
		{
			name:      "llamacpp default bindAddress",
			runtime:   "llamacpp",
			bindAddr:  "",
			wantFlag:  "--host",
			wantValue: "::",
		},
		{
			name:      "llamacpp-router default bindAddress",
			runtime:   "llamacpp-router",
			bindAddr:  "",
			wantFlag:  "--host",
			wantValue: "::",
		},
		{
			name:      "vllm default bindAddress",
			runtime:   "vllm",
			bindAddr:  "",
			wantFlag:  "--host",
			wantValue: "::",
		},
		{
			name:      "sglang default bindAddress",
			runtime:   "sglang",
			bindAddr:  "",
			wantFlag:  "--host",
			wantValue: "",
		},
		{
			name:      "tgi default bindAddress",
			runtime:   "tgi",
			bindAddr:  "",
			wantFlag:  "--hostname",
			wantValue: "::",
		},

		// --- Custom bindAddress ---
		{
			name:      "llamacpp custom bindAddress",
			runtime:   "llamacpp",
			bindAddr:  "0.0.0.0",
			wantFlag:  "--host",
			wantValue: "0.0.0.0",
		},
		{
			name:      "llamacpp-router custom bindAddress",
			runtime:   "llamacpp-router",
			bindAddr:  "0.0.0.0",
			wantFlag:  "--host",
			wantValue: "0.0.0.0",
		},
		{
			name:      "vllm custom bindAddress",
			runtime:   "vllm",
			bindAddr:  "0.0.0.0",
			wantFlag:  "--host",
			wantValue: "0.0.0.0",
		},
		{
			name:      "sglang custom bindAddress",
			runtime:   "sglang",
			bindAddr:  "0.0.0.0",
			wantFlag:  "--host",
			wantValue: "0.0.0.0",
		},
		{
			name:      "tgi custom bindAddress",
			runtime:   "tgi",
			bindAddr:  "0.0.0.0",
			wantFlag:  "--hostname",
			wantValue: "0.0.0.0",
		},

		// --- extraArgs precedence: flag in extraArgs → skip declarative ---
		{
			name:      "llamacpp extraArgs --host takes precedence",
			runtime:   "llamacpp",
			bindAddr:  "0.0.0.0",
			extraArgs: []string{"--host", "127.0.0.1"},
			wantFlag:  "--host",
			wantValue: "127.0.0.1",
		},
		{
			name:      "llamacpp-router extraArgs --host takes precedence",
			runtime:   "llamacpp-router",
			bindAddr:  "0.0.0.0",
			extraArgs: []string{"--host", "127.0.0.1"},
			wantFlag:  "--host",
			wantValue: "127.0.0.1",
		},
		{
			name:      "vllm extraArgs --host takes precedence",
			runtime:   "vllm",
			bindAddr:  "0.0.0.0",
			extraArgs: []string{"--host", "127.0.0.1"},
			wantFlag:  "--host",
			wantValue: "127.0.0.1",
		},
		{
			name:      "sglang extraArgs --host takes precedence",
			runtime:   "sglang",
			bindAddr:  "0.0.0.0",
			extraArgs: []string{"--host", "127.0.0.1"},
			wantFlag:  "--host",
			wantValue: "127.0.0.1",
		},
		{
			name:      "tgi extraArgs --hostname takes precedence",
			runtime:   "tgi",
			bindAddr:  "0.0.0.0",
			extraArgs: []string{"--hostname", "127.0.0.1"},
			wantFlag:  "--hostname",
			wantValue: "127.0.0.1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:     tc.runtime,
					ModelRef:    "test-model",
					BindAddress: tc.bindAddr,
					ExtraArgs:   tc.extraArgs,
				},
			}

			var args []string
			switch tc.runtime {
			case "llamacpp":
				args = (&LlamaCppBackend{}).BuildArgs(isvc, model, modelPath, "", port)
			case "llamacpp-router":
				args = (&LlamaCppRouterBackend{}).BuildArgs(isvc, model, modelPath, "", port)
			case "vllm":
				args = (&VLLMBackend{}).BuildArgs(isvc, model, modelPath, "", port)
			case "sglang":
				args = (&SGLangBackend{}).BuildArgs(isvc, model, modelPath, "", port)
			case "tgi":
				args = (&TGIBackend{}).BuildArgs(isvc, model, modelPath, "", port)
			default:
				t.Fatalf("unknown runtime %q", tc.runtime)
			}

			// Exact value: containsArg would accept any value for an empty
			// wantValue, which hides the sglang default (#2027).
			if got, ok := flagValue(args, tc.wantFlag); !ok || got != tc.wantValue {
				t.Errorf("%s = %q (present %v), want %q; args: %v", tc.wantFlag, got, ok, tc.wantValue, args)
			}

			// When extraArgs sets the flag, the declarative bindAddress value
			// must NOT appear (it was skipped).
			if tc.extraArgs != nil && tc.bindAddr != "" && tc.wantValue != tc.bindAddr {
				if containsArg(args, tc.wantFlag, tc.bindAddr) {
					t.Errorf("bindAddress %q should have been skipped (extraArgs took precedence), but found %s %s in args", tc.bindAddr, tc.wantFlag, tc.bindAddr)
				}
			}
		})
	}
}

// TestExtraArgsAppendedExactlyOnce is the regression test for #1305: the TGI
// backend appended spec.extraArgs four times.
//
// The containsArg helper in this file cannot catch that. It returns on the
// first match, so it is blind to repeats, and nothing else here asserts arg
// counts. Counting occurrences is the point of this test; do not rewrite it in
// terms of containsArg.
//
// Covers every runtime that consumes extraArgs, so a copy-paste into any of
// them fails here rather than shipping.
func TestExtraArgsAppendedExactlyOnce(t *testing.T) {
	extra := []string{"--seed", "42", "--log-disable"}

	backends := []struct {
		runtime string
		backend RuntimeBackend
	}{
		{"llamacpp", &LlamaCppBackend{}},
		{"llamacpp-router", &LlamaCppRouterBackend{}},
		{"vllm", &VLLMBackend{}},
		{"tgi", &TGIBackend{}},
		{"sglang", &SGLangBackend{}},
		{"tensorfold", &TensorFoldBackend{}},
		{"dluth", &DluthBackend{}},
	}

	for _, tc := range backends {
		t.Run(tc.runtime, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				Spec: inferencev1alpha1.InferenceServiceSpec{
					ModelRef:  "m",
					Runtime:   tc.runtime,
					ExtraArgs: extra,
				},
			}
			model := &inferencev1alpha1.Model{
				Spec: inferencev1alpha1.ModelSpec{Source: "hf://org/model"},
			}
			args := tc.backend.BuildArgs(isvc, model, "/models/model.gguf", "", 8080)

			for _, want := range extra {
				n := 0
				for _, a := range args {
					if a == want {
						n++
					}
				}
				if n != 1 {
					t.Errorf("runtime %s: arg %q appears %d times, want exactly 1\nargs: %v",
						tc.runtime, want, n, args)
				}
			}
		})
	}
}

// TestBackendDefaultHPAMetric covers DefaultHPAMetric for every backend,
// including the generic and personaplex backends whose metric is empty.
func TestBackendDefaultHPAMetric(t *testing.T) {
	cases := []struct {
		name     string
		backend  RuntimeBackend
		expected string
	}{
		{"llamacpp", &LlamaCppBackend{}, "llamacpp:requests_processing"},
		{"llamacpp-router", &LlamaCppRouterBackend{}, "llamacpp:requests_processing"},
		{"vllm", &VLLMBackend{}, "vllm:num_requests_running"},
		{"tgi", &TGIBackend{}, "tgi:queue_size"},
		{"sglang", &SGLangBackend{}, "sglang:num_running_reqs"},
		{"radiance", &RadianceBackend{}, "vllm:num_requests_running"},
		{"dluth", &DluthBackend{}, "dluth_requests_waiting"},
		{"generic", &GenericBackend{}, ""},
		{"personaplex", &PersonaPlexBackend{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := tc.backend.(HPAMetricProvider)
			if !ok {
				t.Fatalf("%T does not implement HPAMetricProvider", tc.backend)
			}
			if got := p.DefaultHPAMetric(); got != tc.expected {
				t.Errorf("DefaultHPAMetric() = %q, want %q", got, tc.expected)
			}
		})
	}
}

// TestBackendSupportedArchitectures covers SupportedArchitectures for every
// backend. Most built-in backends return nil (no architecture constraint)
// because their operator-chosen images are genuinely multi-arch or cannot be
// verified across every variant the operator may pick (#1479). Dlúth is the
// exception: its pinned default image is built for the GB10's arm64 host only.
func TestBackendSupportedArchitectures(t *testing.T) {
	backends := []struct {
		name    string
		backend RuntimeBackend
		want    []string
	}{
		{"llamacpp", &LlamaCppBackend{}, nil},
		{"llamacpp-router", &LlamaCppRouterBackend{}, nil},
		{"vllm", &VLLMBackend{}, nil},
		{"tgi", &TGIBackend{}, nil},
		{"sglang", &SGLangBackend{}, nil},
		{"generic", &GenericBackend{}, nil},
		{"personaplex", &PersonaPlexBackend{}, nil},
		{"radiance", &RadianceBackend{}, nil},
		{"tensorfold", &TensorFoldBackend{}, nil},
		// Dlúth's default image is built for the GB10's arm64 host only.
		{"dluth", &DluthBackend{}, []string{"arm64"}},
	}
	for _, tc := range backends {
		if got := tc.backend.SupportedArchitectures(); !equalStrings(got, tc.want) {
			t.Errorf("%s: SupportedArchitectures() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
