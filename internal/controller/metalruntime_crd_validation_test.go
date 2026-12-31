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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// These specs run MetalRuntimes, and InferenceServices naming them, through
// the envtest apiserver, so they pin the CRDs' rules.
var _ = Describe("MetalRuntime CRD validation", func() {
	ctx := context.Background()

	resident := resource.MustParse("1Gi")
	binarySpec := func() inferencev1alpha1.MetalRuntimeSpec {
		return inferencev1alpha1.MetalRuntimeSpec{
			Binary: "strata",
			Args:   []string{"serve", "--profile", "{modelPath}", "--port", "{port}"},
			Memory: inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &resident},
		}
	}
	execHandler := func(command ...string) *inferencev1alpha1.MetalRuntimeLifecycleHandler {
		return &inferencev1alpha1.MetalRuntimeLifecycleHandler{Exec: &corev1.ExecAction{Command: command}}
	}
	daemonSpec := func() inferencev1alpha1.MetalRuntimeSpec {
		return inferencev1alpha1.MetalRuntimeSpec{
			Daemon: &inferencev1alpha1.MetalRuntimeDaemon{Port: 10100, APIPrefix: "/inference/v1"},
			Lifecycle: &inferencev1alpha1.MetalRuntimeLifecycle{
				PostStart: execHandler("magnitude", "models", "load", "{servedModel}"),
				PreStop:   execHandler("magnitude", "models", "stop", "{servedModel}"),
			},
			Memory: inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &resident},
		}
	}
	newMetalRuntime := func(name string, spec inferencev1alpha1.MetalRuntimeSpec) *inferencev1alpha1.MetalRuntime {
		return &inferencev1alpha1.MetalRuntime{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       spec,
		}
	}
	// The typed client drops empty lists and strings (omitempty); these send
	// the spec verbatim.
	createUnstructuredMetalRuntime := func(name string, spec map[string]any) error {
		return k8sClient.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": inferencev1alpha1.GroupVersion.String(),
			"kind":       "MetalRuntime",
			"metadata":   map[string]any{"name": name, "namespace": "default"},
			"spec":       spec,
		}})
	}
	unstructuredBinarySpec := func() map[string]any {
		return map[string]any{"binary": "strata", "memory": map[string]any{"residentBytes": "1Gi"}}
	}

	It("admits a binary MetalRuntime and defaults its grace period", func() {
		mr := newMetalRuntime("strata", binarySpec())
		Expect(k8sClient.Create(ctx, mr)).To(Succeed())
		Expect(mr.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
		Expect(*mr.Spec.TerminationGracePeriodSeconds).To(Equal(int64(10)))
		Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
	})

	It("admits a daemon MetalRuntime and keeps its apiPrefix", func() {
		mr := newMetalRuntime("magnitude", daemonSpec())
		Expect(k8sClient.Create(ctx, mr)).To(Succeed())
		Expect(mr.Spec.Daemon.APIPrefix).To(Equal("/inference/v1"))
		Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
	})

	// The examples of #2759 leave probe and handler ports unset: the engine's.
	It("admits probes and handlers with no port", func() {
		spec := binarySpec()
		spec.StartupProbe = &inferencev1alpha1.MetalRuntimeProbe{TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{},
			PeriodSeconds: 2, FailureThreshold: 450}
		spec.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{
			HTTPGet: &inferencev1alpha1.MetalRuntimeHTTPGetAction{Path: "/health"}}
		spec.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
			HTTPGet: &inferencev1alpha1.MetalRuntimeHTTPGetAction{Path: "/warm"}}}
		mr := newMetalRuntime("no-ports", spec)
		Expect(k8sClient.Create(ctx, mr)).To(Succeed())
		Expect(mr.Spec.StartupProbe.TCPSocket.Port).To(BeNil())
		Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
	})

	It("admits an exec probe and a sleep hook", func() {
		spec := binarySpec()
		spec.LivenessProbe = &inferencev1alpha1.MetalRuntimeProbe{
			Exec: &corev1.ExecAction{Command: []string{"strata", "ping", "{port}"}}}
		spec.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
			Sleep: &corev1.SleepAction{Seconds: 2}}}
		mr := newMetalRuntime("exec-probe-sleep-hook", spec)
		Expect(k8sClient.Create(ctx, mr)).To(Succeed())
		Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
	})

	for _, tc := range []struct{ name, apiPrefix string }{
		{"daemon-prefix-v1", "/v1"},
		{"daemon-prefix-dotted-name", "/api.v2"},
		{"daemon-prefix-dots-in-name", "/v1/..x/x.."},
	} {
		It("admits the apiPrefix "+tc.apiPrefix, func() {
			spec := daemonSpec()
			spec.Daemon.APIPrefix = tc.apiPrefix
			mr := newMetalRuntime(tc.name, spec)
			Expect(k8sClient.Create(ctx, mr)).To(Succeed())
			Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
		})
	}

	It("admits an httpGet with scheme HTTP and an explicitly empty host", func() {
		spec := unstructuredBinarySpec()
		spec["readinessProbe"] = map[string]any{"httpGet": map[string]any{"path": "/health", "host": "", "scheme": "HTTP"}}
		spec["lifecycle"] = map[string]any{"postStart": map[string]any{
			"httpGet": map[string]any{"path": "/warm", "host": "", "scheme": "HTTP"}}}
		Expect(createUnstructuredMetalRuntime("http-scheme-host", spec)).To(Succeed())
		Expect(k8sClient.Delete(ctx, newMetalRuntime("http-scheme-host", binarySpec()))).To(Succeed())
	})

	for _, tc := range []struct {
		name   string
		memory map[string]any
	}{
		{"memory-resident-integer", map[string]any{"residentBytes": int64(1073741824)}},
		{"memory-fraction-leading-dot", map[string]any{"modelFileFraction": ".25"}},
		{"memory-fraction-over-one", map[string]any{"modelFileFraction": "1.5"}},
	} {
		It("admits the memory charge "+tc.name, func() {
			spec := unstructuredBinarySpec()
			spec["memory"] = tc.memory
			Expect(createUnstructuredMetalRuntime(tc.name, spec)).To(Succeed())
			Expect(k8sClient.Delete(ctx, newMetalRuntime(tc.name, binarySpec()))).To(Succeed())
		})
	}

	It("refuses a fraction that is not a number by its pattern alone", func() {
		spec := binarySpec()
		spec.Memory = inferencev1alpha1.MetalRuntimeMemory{ModelFileFraction: "a quarter"}
		err := k8sClient.Create(ctx, newMetalRuntime("mr-fraction-words", spec))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.memory.modelFileFraction in body should match"))
		Expect(err.Error()).NotTo(ContainSubstring("evaluating rule"))
	})

	It("defaults a daemon's apiPrefix to /v1", func() {
		spec := daemonSpec()
		spec.Daemon.APIPrefix = ""
		mr := newMetalRuntime("daemon-default-prefix", spec)
		Expect(k8sClient.Create(ctx, mr)).To(Succeed())
		Expect(mr.Spec.Daemon.APIPrefix).To(Equal("/v1"))
		Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
	})

	for _, reserved := range inferencev1alpha1.ReservedRuntimeNames {
		It("rejects the built-in runtime name "+reserved, func() {
			err := k8sClient.Create(ctx, newMetalRuntime(reserved, binarySpec()))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("metadata.name is a built-in runtime name"))
		})
	}

	It("rejects a name that is not a DNS label", func() {
		err := k8sClient.Create(ctx, newMetalRuntime("strata.v2", binarySpec()))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("metadata.name must be a DNS label"))
	})

	for _, tc := range []struct {
		desc   string
		name   string
		mutate func(*inferencev1alpha1.MetalRuntimeSpec)
		want   string
	}{
		{"neither binary nor daemon", "mr-neither", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Binary = ""
		}, "set exactly one of binary and daemon"},
		{"both binary and daemon", "mr-both", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon = daemonSpec().Daemon
			s.Lifecycle = daemonSpec().Lifecycle
		}, "set exactly one of binary and daemon"},
		{"a binary with a directory", "mr-binary-path", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Binary = "/usr/bin/sh"
		}, "spec.binary"},
		{"a binary with a placeholder", "mr-binary-placeholder", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Binary = "{modelPath}"
		}, "spec.binary"},
		{"both memory charges", "mr-memory-both", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Memory.ModelFileFraction = "0.25"
		}, "set exactly one of residentBytes and modelFileFraction"},
		{"no memory charge", "mr-memory-none", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Memory = inferencev1alpha1.MetalRuntimeMemory{}
		}, "set exactly one of residentBytes and modelFileFraction"},
		{"a fraction that is not a number", "mr-memory-fraction", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Memory = inferencev1alpha1.MetalRuntimeMemory{ModelFileFraction: "a quarter"}
		}, "spec.memory.modelFileFraction"},
		{"a zero residentBytes", "mr-resident-zero", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			zero := resource.MustParse("0")
			s.Memory = inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &zero}
		}, "residentBytes must be a positive quantity"},
		{"a negative residentBytes", "mr-resident-negative", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			negative := resource.MustParse("-10Gi")
			s.Memory = inferencev1alpha1.MetalRuntimeMemory{ResidentBytes: &negative}
		}, "residentBytes must be a positive quantity"},
		{"a zero fraction", "mr-fraction-zero", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Memory = inferencev1alpha1.MetalRuntimeMemory{ModelFileFraction: "0"}
		}, "modelFileFraction must be greater than 0"},
		{"a zero fraction with decimals", "mr-fraction-zero-decimal", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Memory = inferencev1alpha1.MetalRuntimeMemory{ModelFileFraction: "0.0"}
		}, "modelFileFraction must be greater than 0"},
		{"a grpc probe", "mr-grpc", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{GRPC: &corev1.GRPCAction{Port: 50051}}
		}, "grpc probes are not supported for a MetalRuntime"},
		{"a grpc startup probe", "mr-grpc-startup", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.StartupProbe = &inferencev1alpha1.MetalRuntimeProbe{GRPC: &corev1.GRPCAction{Port: 50051}}
		}, "grpc probes are not supported for a MetalRuntime"},
		{"a grpc liveness probe", "mr-grpc-liveness", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.LivenessProbe = &inferencev1alpha1.MetalRuntimeProbe{GRPC: &corev1.GRPCAction{Port: 50051}}
		}, "grpc probes are not supported for a MetalRuntime"},
		{"a tcpSocket postStart", "mr-tcp-poststart", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{}}}
		}, "tcpSocket lifecycle handlers are deprecated"},
		{"a tcpSocket preStop", "mr-tcp-prestop", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{}}}
		}, "tcpSocket lifecycle handlers are deprecated"},
		{"a probe with no handler", "mr-probe-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{PeriodSeconds: 5}
		}, "a probe needs exactly one of exec, httpGet and tcpSocket"},
		{"a probe with two handlers", "mr-probe-two", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.StartupProbe = &inferencev1alpha1.MetalRuntimeProbe{
				Exec:      &corev1.ExecAction{Command: []string{"true"}},
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{}}
		}, "a probe needs exactly one of exec, httpGet and tcpSocket"},
		{"a grpc probe with another handler", "mr-grpc-and-exec", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{
				GRPC: &corev1.GRPCAction{Port: 50051},
				Exec: &corev1.ExecAction{Command: []string{"true"}}}
		}, "grpc probes are not supported for a MetalRuntime"},
		{"an exec probe with no command", "mr-probe-exec-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.LivenessProbe = &inferencev1alpha1.MetalRuntimeProbe{Exec: &corev1.ExecAction{}}
		}, "exec needs a command whose first element, the program, is not empty"},
		{"an exec probe with an empty program", "mr-probe-exec-blank", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.LivenessProbe = &inferencev1alpha1.MetalRuntimeProbe{Exec: &corev1.ExecAction{Command: []string{""}}}
		}, "exec needs a command whose first element, the program, is not empty"},
		{"a postStart with no handler", "mr-poststart-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{}}
		}, "a lifecycle handler needs exactly one of exec, httpGet and sleep"},
		{"a preStop with two handlers", "mr-prestop-two", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				Exec:  &corev1.ExecAction{Command: []string{"true"}},
				Sleep: &corev1.SleepAction{Seconds: 1}}}
		}, "a lifecycle handler needs exactly one of exec, httpGet and sleep"},
		{"a tcpSocket hook with another handler", "mr-tcp-and-sleep", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{},
				Sleep:     &corev1.SleepAction{Seconds: 1}}}
		}, "tcpSocket lifecycle handlers are deprecated"},
		{"an exec hook with no command", "mr-hook-exec-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				Exec: &corev1.ExecAction{}}}
		}, "exec needs a command whose first element, the program, is not empty"},
		{"an exec hook with an empty program", "mr-hook-exec-blank", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: execHandler("", "load")}
		}, "exec needs a command whose first element, the program, is not empty"},
		{"an httpGet probe with a host", "mr-probe-http-host", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{
				HTTPGet: &inferencev1alpha1.MetalRuntimeHTTPGetAction{Path: "/health", Host: "169.254.169.254"}}
		}, "httpGet.host must be empty"},
		{"an httpGet probe over HTTPS", "mr-probe-http-https", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{
				HTTPGet: &inferencev1alpha1.MetalRuntimeHTTPGetAction{Path: "/health", Scheme: corev1.URISchemeHTTPS}}
		}, "httpGet.scheme must be HTTP or empty"},
		{"an httpGet hook with a host", "mr-hook-http-host", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				HTTPGet: &inferencev1alpha1.MetalRuntimeHTTPGetAction{Path: "/warm", Host: "example.com"}}}
		}, "httpGet.host must be empty"},
		{"an httpGet hook over HTTPS", "mr-hook-http-https", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				HTTPGet: &inferencev1alpha1.MetalRuntimeHTTPGetAction{Path: "/unload", Scheme: corev1.URISchemeHTTPS}}}
		}, "httpGet.scheme must be HTTP or empty"},
		{"a tcpSocket probe with a host", "mr-probe-tcp-host", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.StartupProbe = &inferencev1alpha1.MetalRuntimeProbe{
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{Host: "10.0.0.1"}}
		}, "tcpSocket.host must be empty"},
		{"a zero grace period", "mr-grace-zero", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			zero := int64(0)
			s.TerminationGracePeriodSeconds = &zero
		}, "spec.terminationGracePeriodSeconds"},
	} {
		It("rejects "+tc.desc, func() {
			spec := binarySpec()
			tc.mutate(&spec)
			err := k8sClient.Create(ctx, newMetalRuntime(tc.name, spec))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}

	for _, tc := range []struct {
		desc   string
		name   string
		mutate func(*inferencev1alpha1.MetalRuntimeSpec)
		want   string
	}{
		{"a daemon without postStart", "daemon-no-poststart", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle.PostStart = nil
		}, "a daemon needs lifecycle.postStart"},
		{"a daemon without preStop", "daemon-no-prestop", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle.PreStop = nil
		}, "a daemon needs lifecycle.postStart"},
		{"a daemon without lifecycle", "daemon-no-lifecycle", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = nil
		}, "a daemon needs lifecycle.postStart"},
		{"a daemon with an empty postStart", "daemon-poststart-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle.PostStart = &inferencev1alpha1.MetalRuntimeLifecycleHandler{}
		}, "a lifecycle handler needs exactly one of exec, httpGet and sleep"},
		{"a daemon with an empty preStop", "daemon-prestop-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle.PreStop = &inferencev1alpha1.MetalRuntimeLifecycleHandler{}
		}, "a lifecycle handler needs exactly one of exec, httpGet and sleep"},
		{"a daemon with args", "daemon-args", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Args = []string{"serve"}
		}, "args are the argument template of binary"},
		{"a daemon without a port", "daemon-no-port", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon.Port = 0
		}, "spec.daemon.port"},
		{"an apiPrefix that does not start with /", "daemon-prefix-relative", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon.APIPrefix = "inference/v1"
		}, "spec.daemon.apiPrefix"},
		{"an apiPrefix ending in /", "daemon-prefix-slash", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon.APIPrefix = "/inference/v1/"
		}, "spec.daemon.apiPrefix"},
		{"an apiPrefix of /..", "daemon-prefix-dotdot", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon.APIPrefix = "/.."
		}, "apiPrefix cannot have . or .. segments"},
		{"an apiPrefix with a .. segment", "daemon-prefix-dotdot-mid", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon.APIPrefix = "/v1/../x"
		}, "apiPrefix cannot have . or .. segments"},
		{"an apiPrefix with a . segment", "daemon-prefix-dot", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Daemon.APIPrefix = "/v1/./x"
		}, "apiPrefix cannot have . or .. segments"},
	} {
		It("rejects "+tc.desc, func() {
			spec := daemonSpec()
			tc.mutate(&spec)
			err := k8sClient.Create(ctx, newMetalRuntime(tc.name, spec))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}

	for _, tc := range []struct {
		desc   string
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"an exec probe with an empty command list", "raw-probe-exec-none", func(s map[string]any) {
			s["readinessProbe"] = map[string]any{"exec": map[string]any{"command": []any{}}}
		}, "exec needs a command whose first element, the program, is not empty"},
		{"an exec hook with an empty command list", "raw-hook-exec-none", func(s map[string]any) {
			s["lifecycle"] = map[string]any{"postStart": map[string]any{"exec": map[string]any{"command": []any{}}}}
		}, "exec needs a command whose first element, the program, is not empty"},
	} {
		It("rejects "+tc.desc, func() {
			spec := unstructuredBinarySpec()
			tc.mutate(spec)
			err := createUnstructuredMetalRuntime(tc.name, spec)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}
})

// runtimesTheEnumAccepted is the spec.runtime enum the DNS-label pattern
// replaced, copied literally so a narrowed pattern fails here.
var runtimesTheEnumAccepted = []string{
	"llamacpp", "llamacpp-router", "personaplex", "vllm", "tgi", "sglang", "radiance", "generic",
	"mlx-server", "omlx", "vllm-swift", "ollama", "tensorfold", "dluth",
}

var _ = Describe("InferenceService spec.runtime naming a MetalRuntime", func() {
	ctx := context.Background()

	newRuntimeISvc := func(name, runtime string) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "runtime-pattern-model", Runtime: runtime},
		}
	}

	// An object stored under the enum is updated under the pattern, so an
	// update that leaves spec.runtime alone must still be admitted.
	for _, runtime := range runtimesTheEnumAccepted {
		It("keeps the runtime "+runtime+" valid on create and on update", func() {
			isvc := newRuntimeISvc("rt-"+runtime, runtime)
			if runtime == RuntimeRadiance {
				isvc.Spec.Image = "example.com/radiance:1"
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			replicas := int32(2)
			isvc.Spec.Replicas = &replicas
			Expect(k8sClient.Update(ctx, isvc)).To(Succeed())

			stored := &inferencev1alpha1.InferenceService{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: isvc.Name, Namespace: "default"}, stored)).To(Succeed())
			Expect(stored.Spec.Runtime).To(Equal(runtime))
			Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
		})
	}

	It("admits a runtime that names a MetalRuntime", func() {
		isvc := newRuntimeISvc("rt-strata", "strata")
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, isvc)).To(Succeed())
	})

	for _, tc := range []struct{ desc, name, runtime string }{
		{"an uppercase runtime", "rt-upper", "Strata"},
		{"a runtime with a dot", "rt-dot", "strata.v2"},
		{"a runtime with an underscore", "rt-underscore", "llama_server"},
		{"a runtime that ends in a dash", "rt-dash", "strata-"},
		{"a runtime over 63 characters", "rt-long", strings.Repeat("a", 64)},
	} {
		It("rejects "+tc.desc, func() {
			err := k8sClient.Create(ctx, newRuntimeISvc(tc.name, tc.runtime))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.runtime"))
		})
	}
})
