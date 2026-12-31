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

package v1alpha1

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

// TestMetalRuntimeProbeCoreV1: a probe or handler with no port converts to
// port 0, the engine's; a set port and every other field carry over.
func TestMetalRuntimeProbeCoreV1(t *testing.T) {
	var probe MetalRuntimeProbe
	if err := yaml.UnmarshalStrict([]byte(`{tcpSocket: {}, periodSeconds: 2, failureThreshold: 450}`), &probe); err != nil {
		t.Fatal(err)
	}
	got := probe.CoreV1Probe()
	if got.TCPSocket == nil || got.TCPSocket.Port != (intstr.IntOrString{}) || got.PeriodSeconds != 2 ||
		got.FailureThreshold != 450 {
		t.Errorf("tcpSocket {} = %+v, want port 0 with the probe's timing", got)
	}
	named := intstr.FromString("http")
	probe = MetalRuntimeProbe{HTTPGet: &MetalRuntimeHTTPGetAction{Path: "/health", Port: &named,
		HTTPHeaders: []corev1.HTTPHeader{{Name: "X", Value: "y"}}}, TimeoutSeconds: 180}
	got = probe.CoreV1Probe()
	if got.HTTPGet.Path != "/health" || got.HTTPGet.Port != named || len(got.HTTPGet.HTTPHeaders) != 1 ||
		got.TimeoutSeconds != 180 {
		t.Errorf("httpGet = %+v, want its path, named port, header and timeout", got)
	}
	handler := MetalRuntimeLifecycleHandler{HTTPGet: &MetalRuntimeHTTPGetAction{Path: "/warm"}}
	if h := handler.CoreV1LifecycleHandler(); h.HTTPGet.Port != (intstr.IntOrString{}) || h.HTTPGet.Path != "/warm" {
		t.Errorf("lifecycle httpGet = %+v, want port 0", h.HTTPGet)
	}
	var none *MetalRuntimeProbe
	if none.CoreV1Probe() != nil {
		t.Error("a nil probe converted to a probe")
	}
}
