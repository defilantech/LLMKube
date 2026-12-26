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
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/internal/router"
)

// The proxy reads a pool member's EndpointSlices by the name of the Service in
// front of it (#2647). The compiled config, loaded by the proxy's own
// LoadConfig, names for every member the Service the InferenceService
// controller creates, dotted names included.
func TestCompiledPoolNamesEachMemberService(t *testing.T) {
	isvc := func(name string) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "m"},
		}
	}
	members := []*inferencev1alpha1.InferenceService{isvc("coder.v2"), isvc("judge")}
	pool := &inferencev1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"},
		Spec: inferencev1alpha1.ModelPoolSpec{
			SwapPolicy: inferencev1alpha1.ModelPoolSwapPolicySticky,
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder.v2"}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "judge"}},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(routerScheme(t)).WithObjects(members[0], members[1], pool).Build()
	compiled, err := (&ModelRouterReconciler{Client: c}).compileRouterConfig(context.Background(), routerWithLocal("coder", "coder.v2"))
	if err != nil {
		t.Fatalf("compileRouterConfig: %v", err)
	}
	// Forcing a member must not replace the proxy Pod, which a changed config
	// hash does: the proxy reads spec.activeMember itself (#2533).
	pool.Spec.ActiveMember = "judge"
	if err := c.Update(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	forced, err := (&ModelRouterReconciler{Client: c}).compileRouterConfig(context.Background(), routerWithLocal("coder", "coder.v2"))
	if err != nil {
		t.Fatalf("compileRouterConfig with a forced member: %v", err)
	}
	if forced.Hash != compiled.Hash {
		t.Error("config hash changed with spec.activeMember: forcing a member would re-roll the proxy")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, compiled.JSON, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := router.LoadConfig(path)
	if err != nil {
		t.Fatalf("the proxy refused the compiled config: %v", err)
	}
	if len(cfg.Backends) != 1 || cfg.Backends[0].Pool == nil {
		t.Fatalf("compiled backends = %+v, want one pooled backend", cfg.Backends)
	}
	got := cfg.Backends[0].Pool.Services
	for _, m := range members {
		want := (&InferenceServiceReconciler{}).constructService(m).Name
		if got[m.Name] != want {
			t.Errorf("pool services[%q] = %q, want %q, the Service the controller creates", m.Name, got[m.Name], want)
		}
	}
}
