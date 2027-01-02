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
	"testing"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestGPUCountScaleToZero(t *testing.T) {
	isvc := &inferencev1alpha1.InferenceService{
		Spec: inferencev1alpha1.InferenceServiceSpec{
			Replicas: int32Ptr(1),
			Autoscaling: &inferencev1alpha1.AutoscalingSpec{
				MinReplicas: int32Ptr(0),
				MaxReplicas: 1,
			},
			Resources: &inferencev1alpha1.InferenceResourceRequirements{GPU: 1},
		},
	}
	if got := gpuCount(isvc, nil); got != 1 {
		t.Fatalf("gpuCount for scale-to-zero = %d, want 1", got)
	}
}
