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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// MetalRuntimeProbe mirrors a Kubernetes probe (corev1.Probe) field for field,
// except that a port may be left unset (unset, 0 or a name is the engine's
// port, or the daemon's) and that it has no terminationGracePeriodSeconds:
// spec.terminationGracePeriodSeconds bounds a stop. Exactly one of exec,
// httpGet and tcpSocket is set, and an exec command names a program.
// +kubebuilder:validation:XValidation:rule="!has(self.grpc)",message="grpc probes are not supported for a MetalRuntime; use httpGet, tcpSocket or exec"
// +kubebuilder:validation:XValidation:rule="has(self.grpc) || (has(self.exec) ? 1 : 0) + (has(self.httpGet) ? 1 : 0) + (has(self.tcpSocket) ? 1 : 0) == 1",message="a probe needs exactly one of exec, httpGet and tcpSocket"
// +kubebuilder:validation:XValidation:rule="!has(self.exec) || (has(self.exec.command) && size(self.exec.command) > 0 && size(self.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty"
type MetalRuntimeProbe struct {
	// Exec runs a command on the host; exit status 0 passes.
	// +optional
	Exec *corev1.ExecAction `json:"exec,omitempty"`

	// HTTPGet sends a GET to 127.0.0.1; a status of 200-399 passes.
	// +optional
	HTTPGet *MetalRuntimeHTTPGetAction `json:"httpGet,omitempty"`

	// TCPSocket connects to 127.0.0.1; a connection passes.
	// +optional
	TCPSocket *MetalRuntimeTCPSocketAction `json:"tcpSocket,omitempty"`

	// GRPC is not supported for a MetalRuntime.
	// +optional
	GRPC *corev1.GRPCAction `json:"grpc,omitempty"`

	// InitialDelaySeconds is how long after the start the probe first runs.
	// +kubebuilder:validation:Minimum=0
	// +optional
	InitialDelaySeconds int32 `json:"initialDelaySeconds,omitempty"`

	// TimeoutSeconds bounds one probe. Default 1.
	// +kubebuilder:validation:Minimum=0
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// PeriodSeconds is how often the probe runs. Default 10.
	// +kubebuilder:validation:Minimum=0
	// +optional
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`

	// SuccessThreshold is how many passes in a row count as passing after a
	// failure. Default 1; must be 1 for startup and liveness probes.
	// +kubebuilder:validation:Minimum=0
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`

	// FailureThreshold is how many failures in a row count as failing.
	// Default 3.
	// +kubebuilder:validation:Minimum=0
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// MetalRuntimeHTTPGetAction is corev1.HTTPGetAction with an optional port.
type MetalRuntimeHTTPGetAction struct {
	// Path is the request path.
	// +optional
	Path string `json:"path,omitempty"`

	// Port is the port on 127.0.0.1; unset, 0 or a name is the engine's
	// port, or the daemon's.
	// +optional
	Port *intstr.IntOrString `json:"port,omitempty"`

	// Host must be empty: the agent reaches engines on 127.0.0.1.
	// +kubebuilder:validation:XValidation:rule="self == ''",message="httpGet.host must be empty: the agent sends the GET to 127.0.0.1"
	// +optional
	Host string `json:"host,omitempty"`

	// Scheme must be HTTP or empty.
	// +kubebuilder:validation:XValidation:rule="self == '' || self == 'HTTP'",message="httpGet.scheme must be HTTP or empty: the agent sends the GET over plain HTTP to 127.0.0.1"
	// +optional
	Scheme corev1.URIScheme `json:"scheme,omitempty"`

	// HTTPHeaders are sent with the request.
	// +optional
	// +listType=atomic
	HTTPHeaders []corev1.HTTPHeader `json:"httpHeaders,omitempty"`
}

// MetalRuntimeTCPSocketAction is corev1.TCPSocketAction with an optional
// port.
type MetalRuntimeTCPSocketAction struct {
	// Port is the port on 127.0.0.1; unset, 0 or a name is the engine's
	// port, or the daemon's.
	// +optional
	Port *intstr.IntOrString `json:"port,omitempty"`

	// Host must be empty: the agent reaches engines on 127.0.0.1.
	// +kubebuilder:validation:XValidation:rule="self == ''",message="tcpSocket.host must be empty: the agent connects to 127.0.0.1"
	// +optional
	Host string `json:"host,omitempty"`
}

// MetalRuntimeLifecycle is corev1.Lifecycle's postStart and preStop.
type MetalRuntimeLifecycle struct {
	// PostStart runs once a binary has started, or loads a model into a
	// daemon.
	// +optional
	PostStart *MetalRuntimeLifecycleHandler `json:"postStart,omitempty"`

	// PreStop runs before a binary is stopped, or unloads a model from a
	// daemon.
	// +optional
	PreStop *MetalRuntimeLifecycleHandler `json:"preStop,omitempty"`
}

// MetalRuntimeLifecycleHandler is a Kubernetes lifecycle handler
// (corev1.LifecycleHandler) with the handlers a MetalRuntime supports.
// Exactly one of exec, httpGet and sleep is set, and an exec command names a
// program.
// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket)",message="tcpSocket lifecycle handlers are deprecated in Kubernetes and not supported for a MetalRuntime; use exec, httpGet or sleep"
// +kubebuilder:validation:XValidation:rule="has(self.tcpSocket) || (has(self.exec) ? 1 : 0) + (has(self.httpGet) ? 1 : 0) + (has(self.sleep) ? 1 : 0) == 1",message="a lifecycle handler needs exactly one of exec, httpGet and sleep"
// +kubebuilder:validation:XValidation:rule="!has(self.exec) || (has(self.exec.command) && size(self.exec.command) > 0 && size(self.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty"
type MetalRuntimeLifecycleHandler struct {
	// Exec runs a command on the host, which must exit 0.
	// +optional
	Exec *corev1.ExecAction `json:"exec,omitempty"`

	// HTTPGet sends a GET to 127.0.0.1, which must answer 200-399.
	// +optional
	HTTPGet *MetalRuntimeHTTPGetAction `json:"httpGet,omitempty"`

	// Sleep waits.
	// +optional
	Sleep *corev1.SleepAction `json:"sleep,omitempty"`

	// TCPSocket is not supported: Kubernetes deprecated it for lifecycle
	// hooks.
	// +optional
	TCPSocket *MetalRuntimeTCPSocketAction `json:"tcpSocket,omitempty"`
}

// CoreV1Probe returns p as a corev1.Probe, an unset port as port 0. Nil stays
// nil.
func (p *MetalRuntimeProbe) CoreV1Probe() *corev1.Probe {
	if p == nil {
		return nil
	}
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec:      p.Exec.DeepCopy(),
			HTTPGet:   p.HTTPGet.coreV1(),
			TCPSocket: p.TCPSocket.coreV1(),
			GRPC:      p.GRPC.DeepCopy(),
		},
		InitialDelaySeconds: p.InitialDelaySeconds,
		TimeoutSeconds:      p.TimeoutSeconds,
		PeriodSeconds:       p.PeriodSeconds,
		SuccessThreshold:    p.SuccessThreshold,
		FailureThreshold:    p.FailureThreshold,
	}
}

// CoreV1LifecycleHandler returns h as a corev1.LifecycleHandler, an unset
// port as port 0. Nil stays nil.
func (h *MetalRuntimeLifecycleHandler) CoreV1LifecycleHandler() *corev1.LifecycleHandler {
	if h == nil {
		return nil
	}
	return &corev1.LifecycleHandler{
		Exec:      h.Exec.DeepCopy(),
		HTTPGet:   h.HTTPGet.coreV1(),
		TCPSocket: h.TCPSocket.coreV1(),
		Sleep:     h.Sleep.DeepCopy(),
	}
}

func (a *MetalRuntimeHTTPGetAction) coreV1() *corev1.HTTPGetAction {
	if a == nil {
		return nil
	}
	action := &corev1.HTTPGetAction{Path: a.Path, Host: a.Host, Scheme: a.Scheme}
	if a.Port != nil {
		action.Port = *a.Port
	}
	action.HTTPHeaders = append(action.HTTPHeaders, a.HTTPHeaders...)
	return action
}

func (a *MetalRuntimeTCPSocketAction) coreV1() *corev1.TCPSocketAction {
	if a == nil {
		return nil
	}
	action := &corev1.TCPSocketAction{Host: a.Host}
	if a.Port != nil {
		action.Port = *a.Port
	}
	return action
}
