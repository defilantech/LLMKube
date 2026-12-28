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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func llamaLoRAISVC() *inferencev1alpha1.InferenceService {
	return &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "isvc-llama", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{Runtime: llamaCppRuntimeName, ModelRef: "m"},
	}
}

func TestLoRAAdapterLlamaCpp_StartupLoadWhenConfigured(t *testing.T) {
	scale := 0.5
	isvc := llamaLoRAISVC()
	isvc.Spec.LoraAdapters = []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/loras/a", Scale: &scale}}
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	res := reconcileAdapter(t, r, adapter)
	if res.RequeueAfter <= 0 {
		t.Error("startup-configured adapter should requeue")
	}
	if len(fc.listCalls) != 0 || len(fc.loadCalls) != 0 {
		t.Fatalf("llama.cpp adapter touched HTTP: %v %v", fc.listCalls, fc.loadCalls)
	}
	got := getAdapter(t, cl, adapter.Name)
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionTrue || loaded.Reason != LoRAReasonStartupLoad {
		t.Fatalf("Loaded = %+v, want True/%s", loaded, LoRAReasonStartupLoad)
	}
}

func TestLoRAAdapterLlamaCpp_StartupOnlyWhenNotConfigured(t *testing.T) {
	isvc := llamaLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)
	if len(fc.listCalls) != 0 || len(fc.loadCalls) != 0 {
		t.Fatalf("unconfigured llama.cpp adapter touched HTTP")
	}
	got := getAdapter(t, cl, adapter.Name)
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonStartupOnly {
		t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonStartupOnly)
	}
}

func TestLoRAAdapterLlamaCpp_DeleteDropsFinalizerWithoutHTTP(t *testing.T) {
	isvc := llamaLoRAISVC()
	adapter := vllmAdapter("/loras/a", isvc.Name)
	now := metav1.Now()
	adapter.DeletionTimestamp = &now
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})
	reconcileAdapter(t, r, adapter)
	if len(fc.unloadCalls) != 0 || len(fc.listCalls) != 0 {
		t.Fatalf("llama.cpp delete touched HTTP: %v %v", fc.listCalls, fc.unloadCalls)
	}
	var got inferencev1alpha1.LoRAAdapter
	err := cl.Get(context.Background(), types.NamespacedName{Name: adapter.Name, Namespace: "default"}, &got)
	if err == nil && len(got.Finalizers) != 0 {
		t.Errorf("finalizer still present: %v", got.Finalizers)
	}
}

func TestLoRAAdapterLlamaCpp_ClearsLoadedPathWhenAdapterRemoved(t *testing.T) {
	isvc := llamaLoRAISVC()
	isvc.Spec.LoraAdapters = []inferencev1alpha1.LlamaCppLoRAAdapter{{Path: "/loras/a"}}
	adapter := vllmAdapter("/loras/a", isvc.Name)
	fc := &fakeVLLMClient{}
	r, cl := newVLLMReconciler(t, []client.Object{isvc, adapter}, fc, []string{"http://pod"})

	reconcileAdapter(t, r, adapter)
	if got := getAdapter(t, cl, adapter.Name); got.Status.LoadedPath != "/loras/a" {
		t.Fatalf("LoadedPath = %q, want %q after configured load", got.Status.LoadedPath, "/loras/a")
	}

	var storedISVC inferencev1alpha1.InferenceService
	if err := cl.Get(context.Background(), types.NamespacedName{Name: isvc.Name, Namespace: "default"}, &storedISVC); err != nil {
		t.Fatalf("Get InferenceService: %v", err)
	}
	storedISVC.Spec.LoraAdapters = nil
	if err := cl.Update(context.Background(), &storedISVC); err != nil {
		t.Fatalf("Update InferenceService: %v", err)
	}

	reconcileAdapter(t, r, adapter)
	got := getAdapter(t, cl, adapter.Name)
	if got.Status.LoadedPath != "" {
		t.Fatalf("LoadedPath = %q, want empty after adapter removed from spec", got.Status.LoadedPath)
	}
	loaded := findCondition(got.Status.Conditions, LoRAConditionLoaded)
	if loaded == nil || loaded.Status != metav1.ConditionFalse || loaded.Reason != LoRAReasonStartupOnly {
		t.Fatalf("Loaded = %+v, want False/%s", loaded, LoRAReasonStartupOnly)
	}
}
