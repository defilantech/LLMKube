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
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func vzExecutorISvc(name, modelRef string) *inferencev1alpha1.InferenceService {
	isvc := placementISvc(name, modelRef, "llamacpp")
	isvc.Spec.Executor = inferencev1alpha1.ExecutorVZ
	return isvc
}

// TestValidateExecutorPlacement: only the metal-agent runs an engine in a
// VM, so spec.executor vz is valid only on a Model the agent picks up.
func TestValidateExecutorPlacement(t *testing.T) {
	tests := []struct {
		name        string
		executor    string
		model       *inferencev1alpha1.Model
		wantErrPart string
	}{
		{name: "vz on metal", executor: inferencev1alpha1.ExecutorVZ, model: placementModel("m", "metal")},
		{name: "vz on cuda", executor: inferencev1alpha1.ExecutorVZ, model: placementModel("m", "cuda"), wantErrPart: `accelerator "cuda"`},
		{name: "vz with no hardware block", executor: inferencev1alpha1.ExecutorVZ, model: placementModel("m", ""), wantErrPart: "accelerator unset"},
		{name: "native on cuda", executor: inferencev1alpha1.ExecutorNative, model: placementModel("m", "cuda")},
		{name: "unset on cuda", executor: "", model: placementModel("m", "cuda")},
		{name: "unknown model is undecidable", executor: inferencev1alpha1.ExecutorVZ, model: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isvc := placementISvc("svc", "m", "llamacpp")
			isvc.Spec.Executor = tc.executor
			err := validateExecutorPlacement(isvc, tc.model)
			if tc.wantErrPart == "" {
				if err != nil {
					t.Fatalf("validateExecutorPlacement() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("validateExecutorPlacement() = %v, want error containing %q", err, tc.wantErrPart)
			}
		})
	}
}

func TestQuotaWebhookRejectsVZExecutorOffMetal(t *testing.T) {
	ctx := context.Background()
	scheme := builderTestScheme(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testBuilderNs}}

	t.Run("vm on a CUDA Model is denied", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(ns, placementModel("gpu-model", "cuda")).Build()
		v := &InferenceServiceQuotaValidator{Client: c}
		_, err := v.ValidateCreate(ctx, vzExecutorISvc("svc", "gpu-model"))
		if err == nil {
			t.Fatal("expected denial, got admission")
		}
		if !strings.Contains(err.Error(), "invalid executor") || !strings.Contains(err.Error(), "metal") {
			t.Fatalf("denial must name the executor and the Metal requirement, got: %v", err)
		}
	})

	t.Run("vm on a Metal Model is admitted", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(ns, placementModel("mac-model", "metal")).Build()
		v := &InferenceServiceQuotaValidator{Client: c}
		if _, err := v.ValidateCreate(ctx, vzExecutorISvc("svc", "mac-model")); err != nil {
			t.Fatalf("vm on a metal Model must be admitted, got: %v", err)
		}
	})
}

// TestReconcileDeploymentRefusesVZExecutorOffMetal is the backstop for
// installs without the validating webhook: off Metal the reconciler would
// otherwise build a Pod and drop the executor the CR asked for.
func TestReconcileDeploymentRefusesVZExecutorOffMetal(t *testing.T) {
	ctx := context.Background()
	scheme := builderTestScheme(t)
	model := placementModel("gpu-model", "cuda")
	isvc := vzExecutorISvc("vm-on-gpu", "gpu-model")

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(model, isvc).
		WithStatusSubresource(&inferencev1alpha1.InferenceService{}).
		Build()
	r := &InferenceServiceReconciler{Client: c, Scheme: scheme, InitContainerImage: "docker.io/curlimages/curl:8.18.0"}

	cache := resolveEffectiveModelCache(isvc, model)
	dep, _, _, result, err := r.reconcileDeployment(ctx, isvc, cache, model, nil, nil, 1, true, false, r.runtimeCachePlan(isvc, model, cache, resolveBackend(isvc)))
	if err != nil {
		t.Fatalf("reconcileDeployment() error = %v", err)
	}
	if dep != nil || result == nil {
		t.Fatalf("reconcileDeployment() must stop with a result and no Deployment, got dep=%v result=%v",
			dep != nil, result)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: testBuilderNs}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("no Deployment may be created for spec.executor vz off Metal, Get err = %v", err)
	}

	stored := &inferencev1alpha1.InferenceService{}
	if err := c.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: testBuilderNs}, stored); err != nil {
		t.Fatalf("get InferenceService: %v", err)
	}
	if stored.Status.Phase != PhaseFailed {
		t.Errorf("status.phase = %q, want %q", stored.Status.Phase, PhaseFailed)
	}
	degraded := meta.FindStatusCondition(stored.Status.Conditions, ConditionDegraded)
	if degraded == nil || !strings.Contains(degraded.Message, "executor") {
		t.Errorf("Degraded condition = %+v, want a message naming spec.executor", degraded)
	}
}
