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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

func TestCompileAdapterProbe_VLLMAndSGLangLoadAwareOnly(t *testing.T) {
	for _, tc := range []struct {
		name         string
		runtime      string
		resolution   string
		balancing    *inferencev1alpha1.BackendBalancing
		wantProbeNil bool
	}{
		{name: "vllm load aware endpoint", runtime: "vllm", resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			balancing: &inferencev1alpha1.BackendBalancing{Mode: inferencev1alpha1.BalancingModeLoadAware}},
		{name: "sglang load aware endpoint", runtime: "sglang", resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			balancing: &inferencev1alpha1.BackendBalancing{Mode: inferencev1alpha1.BalancingModeLoadAware}},
		{name: "llamacpp load aware endpoint", runtime: "llamacpp", resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			balancing: &inferencev1alpha1.BackendBalancing{Mode: inferencev1alpha1.BalancingModeLoadAware}, wantProbeNil: true},
		{name: "vllm round robin endpoint", runtime: "vllm", resolution: inferencev1alpha1.RouterBackendResolutionEndpoint,
			balancing: &inferencev1alpha1.BackendBalancing{Mode: inferencev1alpha1.BalancingModeRoundRobin}, wantProbeNil: true},
		{name: "vllm service DNS", runtime: "vllm", resolution: inferencev1alpha1.RouterBackendResolutionService,
			balancing: &inferencev1alpha1.BackendBalancing{Mode: inferencev1alpha1.BalancingModeLoadAware}, wantProbeNil: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mr := canonicalModelRouter()
			mr.Spec.Backends[0].Resolution = tc.resolution
			mr.Spec.Backends[0].Balancing = tc.balancing
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen3-coder", Namespace: testBuilderNs},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					ModelRef: "qwen3-coder", Runtime: tc.runtime,
					Endpoint: &inferencev1alpha1.EndpointSpec{Port: 8080},
				},
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "anthropic-key", Namespace: testBuilderNs},
				Data:       map[string][]byte{"ANTHROPIC_API_KEY": []byte("test")},
			}
			r := newRouterReconcilerForTest(t, mr, isvc, secret, endpointSliceFor(true, "10.0.0.1"))
			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			var cfg router.Config
			if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
				t.Fatal(err)
			}
			probe := cfg.Backends[0].AdapterProbe
			if tc.wantProbeNil {
				if probe != nil {
					t.Errorf("AdapterProbe = %+v, want nil", probe)
				}
				return
			}
			if probe == nil || probe.Path != "/v1/models" {
				t.Errorf("AdapterProbe = %+v, want /v1/models", probe)
			}
		})
	}
}

func TestResolveBackendNoAdapterProbeForNonEligibleBackends(t *testing.T) {
	var cfg router.Config
	old := `{"backends":[{"name":"old","tier":"local","address":"http://svc","endpointSource":{"namespace":"ns","service":"svc","port":8000},"balancing":{"mode":"LoadAware"}}]}`
	if err := json.Unmarshal([]byte(old), &cfg); err != nil {
		t.Fatalf("decode old config: %v", err)
	}
	if cfg.Backends[0].AdapterProbe != nil {
		t.Errorf("old config decoded AdapterProbe = %+v, want nil", cfg.Backends[0].AdapterProbe)
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) == "" || json.Valid(out) == false {
		t.Fatal("re-marshaled config invalid")
	}
}
