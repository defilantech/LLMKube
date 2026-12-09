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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func objectKeyOf(opts *poolSwapOptions) types.NamespacedName {
	return types.NamespacedName{Name: opts.pool, Namespace: opts.namespace}
}

func poolTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	if err := inferencev1alpha1.AddToScheme(s); err != nil {
		panic(err)
	}
	return s
}

func TestNewPoolCommand(t *testing.T) {
	cmd := NewPoolCommand()

	if cmd.Use != "pool" {
		t.Errorf("Use = %q, want %q", cmd.Use, "pool")
	}

	subs := cmd.Commands()
	if len(subs) != 1 {
		t.Fatalf("pool has %d subcommands, want 1", len(subs))
	}
	if subs[0].Name() != "swap" {
		t.Errorf("subcommand = %q, want %q", subs[0].Name(), "swap")
	}
}

func TestNewPoolSwapCommand(t *testing.T) {
	cmd := NewPoolSwapCommand()

	if cmd.Use != "swap <POOL>" {
		t.Errorf("Use = %q, want %q", cmd.Use, "swap <POOL>")
	}

	f := cmd.Flags().Lookup("member")
	if f == nil {
		t.Fatal("Missing --member flag")
	}
	if f.DefValue != "" {
		t.Errorf("member default = %q, want empty (empty releases the force)", f.DefValue)
	}

	nf := cmd.Flags().Lookup("namespace")
	if nf == nil {
		t.Fatal("Missing --namespace flag")
	}
	if nf.Shorthand != "n" {
		t.Errorf("namespace shorthand = %q, want %q", nf.Shorthand, "n")
	}
	if nf.DefValue != testDefaultNamespace {
		t.Errorf("namespace default = %q, want %q", nf.DefValue, testDefaultNamespace)
	}
}

func TestPoolSwapCommandRequiresMember(t *testing.T) {
	// An omitted --member defaults to the empty string, which is the release
	// value, so requiredness is the only guard between forcing a member and
	// releasing the force. cobra validates it before RunE, so the command is
	// refused before runPoolSwap reads the kubeconfig.
	cmd := NewPoolSwapCommand()
	cmd.SetArgs([]string{"coder-pool"})
	cmd.SetOut(nil)
	cmd.SetErr(nil)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("Expected an error when --member is omitted")
	}
	if !strings.Contains(err.Error(), "member") {
		t.Errorf("error = %q, want it to name the member flag", err.Error())
	}
}

func TestPoolSwapCommandRequiresArg(t *testing.T) {
	cmd := NewPoolSwapCommand()
	cmd.SetArgs([]string{})
	err := cmd.Execute()
	if err == nil {
		t.Error("Expected error when no argument provided")
	}
}

func TestPoolSwapCommandRejectsExtraArgs(t *testing.T) {
	cmd := NewPoolSwapCommand()
	cmd.SetArgs([]string{"pool-a", "pool-b"})
	cmd.SetOut(nil)
	cmd.SetErr(nil)
	err := cmd.Execute()
	if err == nil {
		t.Error("Expected error when two arguments provided")
	}
}

func TestApplyPoolSwapForcesMember(t *testing.T) {
	pool := &inferencev1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "coder-pool", Namespace: "default"},
		Spec: inferencev1alpha1.ModelPoolSpec{
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder-small"}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder-large"}},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(poolTestScheme()).WithObjects(pool).Build()

	opts := &poolSwapOptions{pool: "coder-pool", member: "coder-large", namespace: "default"}
	if err := applyPoolSwap(context.Background(), cl, opts); err != nil {
		t.Fatalf("applyPoolSwap() error = %v", err)
	}

	got := &inferencev1alpha1.ModelPool{}
	if err := cl.Get(context.Background(), objectKeyOf(opts), got); err != nil {
		t.Fatalf("get patched pool: %v", err)
	}
	if got.Spec.ActiveMember != "coder-large" {
		t.Errorf("spec.activeMember = %q, want %q", got.Spec.ActiveMember, "coder-large")
	}
}

func TestApplyPoolSwapClearsForce(t *testing.T) {
	pool := &inferencev1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "coder-pool", Namespace: "default"},
		Spec: inferencev1alpha1.ModelPoolSpec{
			ActiveMember: "coder-large",
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder-small"}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder-large"}},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(poolTestScheme()).WithObjects(pool).Build()

	opts := &poolSwapOptions{pool: "coder-pool", member: "", namespace: "default"}
	if err := applyPoolSwap(context.Background(), cl, opts); err != nil {
		t.Fatalf("applyPoolSwap() error = %v", err)
	}

	got := &inferencev1alpha1.ModelPool{}
	if err := cl.Get(context.Background(), objectKeyOf(opts), got); err != nil {
		t.Fatalf("get patched pool: %v", err)
	}
	if got.Spec.ActiveMember != "" {
		t.Errorf("spec.activeMember = %q, want empty (force released)", got.Spec.ActiveMember)
	}
}

func TestApplyPoolSwapUnknownMember(t *testing.T) {
	pool := &inferencev1alpha1.ModelPool{
		ObjectMeta: metav1.ObjectMeta{Name: "coder-pool", Namespace: "default"},
		Spec: inferencev1alpha1.ModelPoolSpec{
			Members: []inferencev1alpha1.ModelPoolMember{
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder-small"}},
				{InferenceServiceRef: corev1.LocalObjectReference{Name: "coder-large"}},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(poolTestScheme()).WithObjects(pool).Build()

	opts := &poolSwapOptions{pool: "coder-pool", member: "gpt-next", namespace: "default"}
	err := applyPoolSwap(context.Background(), cl, opts)
	if err == nil {
		t.Fatal("Expected error for a member outside spec.members")
	}
	for _, want := range []string{"gpt-next", "coder-small", "coder-large"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err.Error(), want)
		}
	}
}

func TestApplyPoolSwapMissingPool(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(poolTestScheme()).Build()

	opts := &poolSwapOptions{pool: "no-such-pool", member: "coder-large", namespace: "default"}
	err := applyPoolSwap(context.Background(), cl, opts)
	if err == nil {
		t.Fatal("Expected error for a missing ModelPool")
	}
	if !strings.Contains(err.Error(), "no-such-pool") {
		t.Errorf("error %q does not name the pool", err.Error())
	}
}
