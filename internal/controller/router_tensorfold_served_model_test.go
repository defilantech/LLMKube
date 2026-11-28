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

// TestTensorFoldBackendServedModel: TensorFold serves the name it was given
// with --name (spec.modelRef by default, on the agent and in-cluster alike),
// so the router must rewrite requests to that name, not to the
// InferenceService name. spec.command replaces only the entrypoint (the
// backend has no CommandBuilder), so the generated flags, --name included,
// still reach the container.
func TestTensorFoldBackendServedModel(t *testing.T) {
	cases := []struct {
		name    string
		extra   []string
		command []string
		want    string
	}{
		{name: "modelRef", want: "qwen38-27b"},
		{name: "user --name", extra: []string{"--name", "foo"}, want: "foo"},
		{name: "user --name=", extra: []string{"--name=foo"}, want: "foo"},
		{name: "custom command keeps the generated flags", command: []string{"tensorfold-native"}, want: "qwen38-27b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "tf-svc", Namespace: testBuilderNs},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					Runtime:   inferencev1alpha1.RuntimeTensorFold,
					ModelRef:  "qwen38-27b",
					ExtraArgs: tc.extra,
					Command:   tc.command,
				},
			}
			mr := &inferencev1alpha1.ModelRouter{
				ObjectMeta: metav1.ObjectMeta{Name: "tf-router", Namespace: testBuilderNs},
				Spec: inferencev1alpha1.ModelRouterSpec{
					Backends: []inferencev1alpha1.RouterBackend{{
						Name:                "chat",
						InferenceServiceRef: &corev1.LocalObjectReference{Name: "tf-svc"},
						Tier:                "local",
					}},
					DefaultRoute: "chat",
				},
			}
			r := newRouterReconcilerForTest(t, mr, isvc)
			compiled, err := r.compileRouterConfig(context.Background(), mr)
			if err != nil {
				t.Fatalf("compileRouterConfig: %v", err)
			}
			var cfg router.Config
			if err := json.Unmarshal(compiled.JSON, &cfg); err != nil {
				t.Fatalf("unmarshal compiled JSON: %v", err)
			}
			if got := cfg.Backends[0].ServedModel; got != tc.want {
				t.Errorf("ServedModel = %q, want %q", got, tc.want)
			}
		})
	}
}
