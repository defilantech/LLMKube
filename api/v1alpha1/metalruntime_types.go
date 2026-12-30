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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MetalRuntimeSpec describes how a metal-agent host serves a model with an
// inference engine LLMKube has no built-in executor for, in one of two
// shapes. With binary, the agent starts one engine process per
// InferenceService, in its own process group, on a port it chooses. With
// daemon, the operator runs one long-lived server that the agent loads each
// InferenceService's model into and unloads it from.
//
// The argument template takes these placeholders, each replaced by the value
// for the InferenceService: {modelPath}, {port}, {bindHost}, {contextSize},
// {servedModel}, {memoryMiB}, {name} and {namespace}. An exec lifecycle
// handler takes the same ones but {bindHost}; an exec probe takes {port},
// {servedModel}, {modelPath}, {name} and {namespace}.
// +kubebuilder:validation:XValidation:rule="has(self.binary) != has(self.daemon)",message="set exactly one of binary and daemon"
// +kubebuilder:validation:XValidation:rule="!has(self.daemon) || !has(self.args)",message="args are the argument template of binary; a daemon loads and unloads models with lifecycle.postStart and lifecycle.preStop"
// +kubebuilder:validation:XValidation:rule="!has(self.daemon) || (has(self.lifecycle) && has(self.lifecycle.postStart) && has(self.lifecycle.preStop))",message="a daemon needs lifecycle.postStart, which loads a model into it, and lifecycle.preStop, which unloads it"
type MetalRuntimeSpec struct {
	// Binary is the engine's program: a bare name, looked up on the agent's
	// $PATH with symlinks followed. A binary that resolves into a system
	// directory (/bin, /sbin, /usr/bin, /usr/sbin, and on macOS /System and
	// /Library/Apple) is refused unless the agent's --allowed-binary-roots
	// names that directory.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`
	// +optional
	Binary string `json:"binary,omitempty"`

	// Args is the argument template binary is started with. The
	// InferenceService's spec.extraArgs is refused for a MetalRuntime: these
	// are the only arguments the engine gets.
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	// +optional
	Args []string `json:"args,omitempty"`

	// Daemon is a server the operator runs, which serves every model loaded
	// into it. The agent starts no process for it: lifecycle.postStart loads
	// each InferenceService's model and lifecycle.preStop unloads it. For a
	// daemon, {servedModel} is the daemon's id for the Model:
	// hf:<owner>/<repo>/<path> for an hf://<owner>/<repo>/<path> source (or an
	// hf://<owner>/<repo> source with spec.files), as Magnitude names Hugging
	// Face files, and the Model's name for any other source. The agent does
	// not download a daemon's model.
	// +optional
	Daemon *MetalRuntimeDaemon `json:"daemon,omitempty"`

	// Routes are the requests the engine serves beyond the common
	// OpenAI-compatible routes the agent's ingress forwards to every
	// MetalRuntime (GET /health, GET /v1/models, POST /v1/chat/completions,
	// /v1/completions, /v1/embeddings and /v1/responses, GET /metrics): each
	// a method and an exact path, as clients send it.
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Routes []MetalRuntimeRoute `json:"routes,omitempty"`

	// Env is added to the environment the engine, exec lifecycle handlers and
	// exec probes run with. Values are literal.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]string `json:"env,omitempty"`

	// Memory is what memory admission charges each InferenceService. An
	// InferenceService's spec.resources.memory, when set, replaces it.
	// +required
	Memory MetalRuntimeMemory `json:"memory"`

	// StartupProbe holds back the other probes until it passes, as the
	// kubelet does; failureThreshold x periodSeconds is the startup budget.
	// With no probe set the agent probes GET /health: a startup probe every
	// 2s for up to 10 minutes, and a readiness probe with the kubelet's
	// defaults. A probe with no port probes the engine's port, or the
	// daemon's.
	// +optional
	StartupProbe *MetalRuntimeProbe `json:"startupProbe,omitempty"`

	// ReadinessProbe withdraws the host's endpoint while it fails, without
	// a restart or a load, and restores it when it passes again.
	// +optional
	ReadinessProbe *MetalRuntimeProbe `json:"readinessProbe,omitempty"`

	// LivenessProbe restarts the engine, on the agent's restart backoff,
	// when it fails failureThreshold times in a row; for a daemon, it runs
	// preStop and then postStart.
	// +optional
	LivenessProbe *MetalRuntimeProbe `json:"livenessProbe,omitempty"`

	// Lifecycle holds the hooks the agent runs, as the kubelet runs a
	// container's. With binary, postStart runs once the engine process has
	// started, alongside the startup probe, and a failure stops the engine
	// and fails the start; preStop runs before SIGTERM. With daemon, both are
	// required: postStart loads the InferenceService's model into the daemon
	// and preStop unloads it. Handlers are exec, httpGet (GET on 127.0.0.1;
	// no port means the engine's or the daemon's) and sleep.
	// +optional
	Lifecycle *MetalRuntimeLifecycle `json:"lifecycle,omitempty"`

	// TerminationGracePeriodSeconds bounds a stop, as on a Pod: preStop and
	// then, for binary, the wait between SIGTERM and SIGKILL share it.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
}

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
	// <apiPrefix>/<route>, so clients and the router keep using /v1.
	// +kubebuilder:default="/v1"
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._~-]+)+$`
	// +optional
	APIPrefix string `json:"apiPrefix,omitempty"`
}

// MetalRuntimeRoute is one request an engine serves: a method and an exact,
// canonical path, with no query.
// +kubebuilder:validation:XValidation:rule="!self.path.matches('(^|/)[.][.]?(/|$)')",message="path must be canonical: no '.' or '..' segment"
type MetalRuntimeRoute struct {
	// Method is GET or POST.
	// +kubebuilder:validation:Enum=GET;POST
	// +required
	Method string `json:"method"`

	// Path is the exact path, for example /v1/systemone: absolute, with no
	// empty segment, trailing slash or query.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._~-]+)+$`
	// +required
	Path string `json:"path"`
}

// MetalRuntimeMemory is the memory charge of a MetalRuntime per
// InferenceService. Exactly one field is set.
// +kubebuilder:validation:XValidation:rule="has(self.residentBytes) != has(self.modelFileFraction)",message="set exactly one of residentBytes and modelFileFraction"
type MetalRuntimeMemory struct {
	// ResidentBytes is a fixed charge, for example 14Gi.
	// +optional
	ResidentBytes *resource.Quantity `json:"residentBytes,omitempty"`

	// ModelFileFraction charges this fraction of the model file's size, plus
	// the agent's fixed 512 MiB engine overhead, for example "0.25".
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`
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
