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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MetalRuntimeSpec describes how a metal-agent host serves a model with an
// inference engine LLMKube has no built-in executor for, in one of two
// shapes. With binary, the agent starts one engine process per
// InferenceService, in its own process group, on a port it chooses. With
// daemon, the operator runs one long-lived server that the agent loads each
// InferenceService's model into and unloads it from. The placeholders the
// templates take are documented on args.
// +kubebuilder:validation:XValidation:rule="has(self.binary) != has(self.daemon)",message="set exactly one of binary and daemon"
// +kubebuilder:validation:XValidation:rule="!has(self.daemon) || !has(self.args)",message="args are the argument template of binary; a daemon loads and unloads models with lifecycle.postStart and lifecycle.preStop"
// +kubebuilder:validation:XValidation:rule="!has(self.daemon) || (has(self.lifecycle) && has(self.lifecycle.postStart) && has(self.lifecycle.preStop))",message="a daemon needs lifecycle.postStart, which loads a model into it, and lifecycle.preStop, which unloads it"
type MetalRuntimeSpec struct {
	// Binary is the engine's program: a bare name, with no directory, that
	// each host looks up on its own $PATH.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`
	// +optional
	Binary string `json:"binary,omitempty"`

	// Args is the argument template binary is started with: each element is
	// one argument, with these placeholders replaced by the value for the
	// InferenceService:
	//   - {modelPath}: the path of the Model's file on the host;
	//   - {port}: the port the engine serves on, which the agent chooses for a
	//     binary and is daemon.port for a daemon;
	//   - {bindHost}: the address the agent binds engines to, 127.0.0.1 by
	//     default;
	//   - {contextSize}: the InferenceService's spec.contextSize;
	//   - {servedModel}: the model id clients request, the InferenceService's
	//     spec.modelRef; for a daemon, the daemon's own id for the Model;
	//   - {memoryMiB}: the charge memory admission took, in MiB;
	//   - {name} and {namespace}: the InferenceService's name and namespace.
	//
	// An exec lifecycle handler takes the same placeholders but {bindHost};
	// an exec probe takes {port}, {servedModel}, {modelPath}, {name} and
	// {namespace}.
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	// +optional
	Args []string `json:"args,omitempty"`

	// Daemon is a server the operator runs, which serves every model loaded
	// into it. The agent starts no process for it: lifecycle.postStart loads
	// each InferenceService's model and lifecycle.preStop unloads it.
	// +optional
	Daemon *MetalRuntimeDaemon `json:"daemon,omitempty"`

	// Env is added to the environment the engine, exec lifecycle handlers and
	// exec probes run with. Each variable sets a name and a literal value:
	// unlike a container's, a value's $(VAR_NAME) references are not
	// expanded, and valueFrom is not supported. Names are unique.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.valueFrom))",message="env valueFrom is not supported for a MetalRuntime: the agent resolves no ConfigMap, Secret, field, resource or file reference; set value"
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// Memory is what memory admission charges each InferenceService.
	// +required
	Memory MetalRuntimeMemory `json:"memory"`

	// StartupProbe holds back the other probes until it passes, as the
	// kubelet does; failureThreshold x periodSeconds is the startup budget.
	// With no probe set the agent probes GET /health: a startup probe every
	// 2s for up to 10 minutes, and a readiness probe with the kubelet's
	// defaults. A probe is exactly one of exec, httpGet (an HTTP/1.1 GET to
	// 127.0.0.1; 200-399 passes) and tcpSocket (a connection to 127.0.0.1).
	// An httpGet or tcpSocket port is engine, the engine's port: the one the
	// agent chooses for a binary, daemon.port for a daemon. grpc and
	// terminationGracePeriodSeconds are not supported.
	// +kubebuilder:validation:XValidation:rule="!has(self.grpc)",message="grpc probes are not supported for a MetalRuntime; use httpGet, tcpSocket or exec"
	// +kubebuilder:validation:XValidation:rule="has(self.grpc) || (has(self.exec) ? 1 : 0) + (has(self.httpGet) ? 1 : 0) + (has(self.tcpSocket) ? 1 : 0) == 1",message="a probe needs exactly one of exec, httpGet and tcpSocket"
	// +kubebuilder:validation:XValidation:rule="!has(self.exec) || (has(self.exec.command) && size(self.exec.command) > 0 && size(self.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.host) || self.httpGet.host == ''",message="httpGet.host must be empty: the agent sends the GET to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.scheme) || self.httpGet.scheme == '' || self.httpGet.scheme == 'HTTP'",message="httpGet.scheme must be HTTP or empty: the agent sends the GET over plain HTTP to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.protocol) || self.httpGet.protocol == 'HTTP1'",message="httpGet.protocol must be HTTP1 or unset: the agent sends the GET over HTTP/1.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.port) || self.httpGet.port == 'engine'",message="httpGet.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port"
	// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket) || !has(self.tcpSocket.host) || self.tcpSocket.host == ''",message="tcpSocket.host must be empty: the agent connects to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket) || !has(self.tcpSocket.port) || self.tcpSocket.port == 'engine'",message="tcpSocket.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port"
	// +kubebuilder:validation:XValidation:rule="!has(self.terminationGracePeriodSeconds)",message="a MetalRuntime probe cannot set terminationGracePeriodSeconds: spec.terminationGracePeriodSeconds bounds every stop"
	// +kubebuilder:validation:XValidation:rule="(!has(self.initialDelaySeconds) || self.initialDelaySeconds >= 0) && (!has(self.timeoutSeconds) || self.timeoutSeconds >= 0) && (!has(self.periodSeconds) || self.periodSeconds >= 0) && (!has(self.successThreshold) || self.successThreshold >= 0) && (!has(self.failureThreshold) || self.failureThreshold >= 0)",message="a probe's initialDelaySeconds, timeoutSeconds, periodSeconds, successThreshold and failureThreshold cannot be negative"
	// +optional
	StartupProbe *corev1.Probe `json:"startupProbe,omitempty"`

	// ReadinessProbe withdraws the host's endpoint while it fails, without
	// a restart or a load, and restores it when it passes again. It takes
	// the handlers and port of startupProbe.
	// +kubebuilder:validation:XValidation:rule="!has(self.grpc)",message="grpc probes are not supported for a MetalRuntime; use httpGet, tcpSocket or exec"
	// +kubebuilder:validation:XValidation:rule="has(self.grpc) || (has(self.exec) ? 1 : 0) + (has(self.httpGet) ? 1 : 0) + (has(self.tcpSocket) ? 1 : 0) == 1",message="a probe needs exactly one of exec, httpGet and tcpSocket"
	// +kubebuilder:validation:XValidation:rule="!has(self.exec) || (has(self.exec.command) && size(self.exec.command) > 0 && size(self.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.host) || self.httpGet.host == ''",message="httpGet.host must be empty: the agent sends the GET to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.scheme) || self.httpGet.scheme == '' || self.httpGet.scheme == 'HTTP'",message="httpGet.scheme must be HTTP or empty: the agent sends the GET over plain HTTP to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.protocol) || self.httpGet.protocol == 'HTTP1'",message="httpGet.protocol must be HTTP1 or unset: the agent sends the GET over HTTP/1.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.port) || self.httpGet.port == 'engine'",message="httpGet.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port"
	// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket) || !has(self.tcpSocket.host) || self.tcpSocket.host == ''",message="tcpSocket.host must be empty: the agent connects to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket) || !has(self.tcpSocket.port) || self.tcpSocket.port == 'engine'",message="tcpSocket.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port"
	// +kubebuilder:validation:XValidation:rule="!has(self.terminationGracePeriodSeconds)",message="a MetalRuntime probe cannot set terminationGracePeriodSeconds: spec.terminationGracePeriodSeconds bounds every stop"
	// +kubebuilder:validation:XValidation:rule="(!has(self.initialDelaySeconds) || self.initialDelaySeconds >= 0) && (!has(self.timeoutSeconds) || self.timeoutSeconds >= 0) && (!has(self.periodSeconds) || self.periodSeconds >= 0) && (!has(self.successThreshold) || self.successThreshold >= 0) && (!has(self.failureThreshold) || self.failureThreshold >= 0)",message="a probe's initialDelaySeconds, timeoutSeconds, periodSeconds, successThreshold and failureThreshold cannot be negative"
	// +optional
	ReadinessProbe *corev1.Probe `json:"readinessProbe,omitempty"`

	// LivenessProbe restarts the engine, on the agent's restart backoff,
	// when it fails failureThreshold times in a row; for a daemon, it runs
	// preStop and then postStart. It takes the handlers and port of
	// startupProbe.
	// +kubebuilder:validation:XValidation:rule="!has(self.grpc)",message="grpc probes are not supported for a MetalRuntime; use httpGet, tcpSocket or exec"
	// +kubebuilder:validation:XValidation:rule="has(self.grpc) || (has(self.exec) ? 1 : 0) + (has(self.httpGet) ? 1 : 0) + (has(self.tcpSocket) ? 1 : 0) == 1",message="a probe needs exactly one of exec, httpGet and tcpSocket"
	// +kubebuilder:validation:XValidation:rule="!has(self.exec) || (has(self.exec.command) && size(self.exec.command) > 0 && size(self.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.host) || self.httpGet.host == ''",message="httpGet.host must be empty: the agent sends the GET to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.scheme) || self.httpGet.scheme == '' || self.httpGet.scheme == 'HTTP'",message="httpGet.scheme must be HTTP or empty: the agent sends the GET over plain HTTP to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.protocol) || self.httpGet.protocol == 'HTTP1'",message="httpGet.protocol must be HTTP1 or unset: the agent sends the GET over HTTP/1.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.httpGet) || !has(self.httpGet.port) || self.httpGet.port == 'engine'",message="httpGet.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port"
	// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket) || !has(self.tcpSocket.host) || self.tcpSocket.host == ''",message="tcpSocket.host must be empty: the agent connects to 127.0.0.1"
	// +kubebuilder:validation:XValidation:rule="!has(self.tcpSocket) || !has(self.tcpSocket.port) || self.tcpSocket.port == 'engine'",message="tcpSocket.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port"
	// +kubebuilder:validation:XValidation:rule="!has(self.terminationGracePeriodSeconds)",message="a MetalRuntime probe cannot set terminationGracePeriodSeconds: spec.terminationGracePeriodSeconds bounds every stop"
	// +kubebuilder:validation:XValidation:rule="(!has(self.initialDelaySeconds) || self.initialDelaySeconds >= 0) && (!has(self.timeoutSeconds) || self.timeoutSeconds >= 0) && (!has(self.periodSeconds) || self.periodSeconds >= 0) && (!has(self.successThreshold) || self.successThreshold >= 0) && (!has(self.failureThreshold) || self.failureThreshold >= 0)",message="a probe's initialDelaySeconds, timeoutSeconds, periodSeconds, successThreshold and failureThreshold cannot be negative"
	// +optional
	LivenessProbe *corev1.Probe `json:"livenessProbe,omitempty"`

	// Lifecycle holds the hooks the agent runs, as the kubelet runs a
	// container's. With binary, postStart runs once the engine process has
	// started, alongside the startup probe, and a failure stops the engine
	// and fails the start; preStop runs before SIGTERM. With daemon, both are
	// required: postStart loads the InferenceService's model into the daemon
	// and preStop unloads it. A handler is exactly one of exec, httpGet (an
	// HTTP/1.1 GET to 127.0.0.1 on port engine, which must answer 200-399)
	// and sleep. tcpSocket handlers are not supported, nor is stopSignal:
	// the agent stops a binary with SIGTERM.
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || !has(self.postStart.tcpSocket)",message="tcpSocket lifecycle handlers are deprecated in Kubernetes and not supported for a MetalRuntime; use exec, httpGet or sleep",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || has(self.postStart.tcpSocket) || (has(self.postStart.exec) ? 1 : 0) + (has(self.postStart.httpGet) ? 1 : 0) + (has(self.postStart.sleep) ? 1 : 0) == 1",message="a lifecycle handler needs exactly one of exec, httpGet and sleep",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || !has(self.postStart.exec) || (has(self.postStart.exec.command) && size(self.postStart.exec.command) > 0 && size(self.postStart.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || !has(self.postStart.httpGet) || !has(self.postStart.httpGet.host) || self.postStart.httpGet.host == ''",message="httpGet.host must be empty: the agent sends the GET to 127.0.0.1",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || !has(self.postStart.httpGet) || !has(self.postStart.httpGet.scheme) || self.postStart.httpGet.scheme == '' || self.postStart.httpGet.scheme == 'HTTP'",message="httpGet.scheme must be HTTP or empty: the agent sends the GET over plain HTTP to 127.0.0.1",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || !has(self.postStart.httpGet) || !has(self.postStart.httpGet.protocol) || self.postStart.httpGet.protocol == 'HTTP1'",message="httpGet.protocol must be HTTP1 or unset: the agent sends the GET over HTTP/1.1",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.postStart) || !has(self.postStart.httpGet) || !has(self.postStart.httpGet.port) || self.postStart.httpGet.port == 'engine'",message="httpGet.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port",fieldPath=".postStart"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || !has(self.preStop.tcpSocket)",message="tcpSocket lifecycle handlers are deprecated in Kubernetes and not supported for a MetalRuntime; use exec, httpGet or sleep",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || has(self.preStop.tcpSocket) || (has(self.preStop.exec) ? 1 : 0) + (has(self.preStop.httpGet) ? 1 : 0) + (has(self.preStop.sleep) ? 1 : 0) == 1",message="a lifecycle handler needs exactly one of exec, httpGet and sleep",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || !has(self.preStop.exec) || (has(self.preStop.exec.command) && size(self.preStop.exec.command) > 0 && size(self.preStop.exec.command[0]) > 0)",message="exec needs a command whose first element, the program, is not empty",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || !has(self.preStop.httpGet) || !has(self.preStop.httpGet.host) || self.preStop.httpGet.host == ''",message="httpGet.host must be empty: the agent sends the GET to 127.0.0.1",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || !has(self.preStop.httpGet) || !has(self.preStop.httpGet.scheme) || self.preStop.httpGet.scheme == '' || self.preStop.httpGet.scheme == 'HTTP'",message="httpGet.scheme must be HTTP or empty: the agent sends the GET over plain HTTP to 127.0.0.1",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || !has(self.preStop.httpGet) || !has(self.preStop.httpGet.protocol) || self.preStop.httpGet.protocol == 'HTTP1'",message="httpGet.protocol must be HTTP1 or unset: the agent sends the GET over HTTP/1.1",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.preStop) || !has(self.preStop.httpGet) || !has(self.preStop.httpGet.port) || self.preStop.httpGet.port == 'engine'",message="httpGet.port must be engine, the name of the engine's port: the agent chooses a binary's port, and a daemon's is daemon.port",fieldPath=".preStop"
	// +kubebuilder:validation:XValidation:rule="!has(self.stopSignal)",message="lifecycle.stopSignal is not supported for a MetalRuntime: the agent stops a binary with SIGTERM, then SIGKILL once the grace period ends, and a daemon is not stopped"
	// +optional
	Lifecycle *corev1.Lifecycle `json:"lifecycle,omitempty"`

	// TerminationGracePeriodSeconds bounds a stop, as on a Pod: preStop and
	// then, for binary, the wait between SIGTERM and SIGKILL share it.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
}

// MetalRuntimeEnginePortName is the port name a MetalRuntime probe or hook
// gives for the engine's port: the port the agent chooses for a binary, or
// daemon.port.
const MetalRuntimeEnginePortName = "engine"

// MetalRuntimeDaemon is a long-lived server on the host, run by the operator,
// that models are loaded into by lifecycle.postStart and unloaded from by
// lifecycle.preStop.
type MetalRuntimeDaemon struct {
	// Port is the daemon's port on 127.0.0.1.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +required
	Port int32 `json:"port"`

	// APIPrefix is the path the daemon serves its OpenAI-compatible routes
	// under. The agent's ingress forwards each allowed /v1/<route> to
	// <apiPrefix>/<route>, so clients and the router keep using /v1. Its
	// segments cannot be . or .. (the current or the parent directory).
	// +kubebuilder:default="/v1"
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._~-]+)+$`
	// +kubebuilder:validation:XValidation:rule="!self.split('/').exists(s, s == '.' || s == '..')",message="apiPrefix cannot have . or .. segments: a dirty prefix would forward requests somewhere other than what admission checked"
	// +optional
	APIPrefix string `json:"apiPrefix,omitempty"`
}

// MetalRuntimeMemory is the memory charge of a MetalRuntime per
// InferenceService. Exactly one field is set.
// +kubebuilder:validation:XValidation:rule="has(self.residentBytes) != has(self.modelFileFraction)",message="set exactly one of residentBytes and modelFileFraction"
type MetalRuntimeMemory struct {
	// ResidentBytes is a fixed charge, for example 14Gi. It must be
	// positive.
	// +kubebuilder:validation:XValidation:rule="isQuantity(string(self)) && quantity(string(self)).isGreaterThan(quantity('0'))",message="residentBytes must be a positive quantity"
	// +optional
	ResidentBytes *resource.Quantity `json:"residentBytes,omitempty"`

	// ModelFileFraction charges this fraction of the model file's size, plus
	// the agent's fixed 512 MiB engine overhead, for example "0.25". It must
	// be greater than 0.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('^([0-9]+([.][0-9]*)?|[.][0-9]+)$') || double(self) > 0.0",message="modelFileFraction must be greater than 0"
	// +optional
	ModelFileFraction string `json:"modelFileFraction,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=metalruntimes,shortName=mrt
// +kubebuilder:printcolumn:name="Binary",type=string,JSONPath=`.spec.binary`
// +kubebuilder:printcolumn:name="Daemon Port",type=integer,JSONPath=`.spec.daemon.port`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="!(self.metadata.name in ['llamacpp', 'llamacpp-router', 'personaplex', 'vllm', 'tgi', 'sglang', 'radiance', 'generic', 'mlx-server', 'omlx', 'vllm-swift', 'ollama', 'tensorfold', 'dluth', 'llama-server'])",message="metadata.name is a built-in runtime name, which an InferenceService's spec.runtime selects the built-in runtime by; choose another name"
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="metadata.name must be a DNS label (at most 63 lowercase letters, digits and '-'), the form of an InferenceService's spec.runtime"

// MetalRuntime is a host inference engine that metal-agent hosts run for the
// InferenceServices in its namespace whose Model is a Metal Model and whose
// spec.runtime names it. It picks programs and their arguments, so grant
// create and update on metalruntimes as you would the right to create
// privileged Pods.
type MetalRuntime struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines how hosts run the engine
	// +required
	Spec MetalRuntimeSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// MetalRuntimeList contains a list of MetalRuntime.
type MetalRuntimeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MetalRuntime `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MetalRuntime{}, &MetalRuntimeList{})
}
