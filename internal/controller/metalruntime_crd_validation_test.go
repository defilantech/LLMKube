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

	It("admits a route the engine serves", func() {
		spec := binarySpec()
		spec.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "/v1/systemone"}}
		mr := newMetalRuntime("with-routes", spec)
		Expect(k8sClient.Create(ctx, mr)).To(Succeed())
		Expect(k8sClient.Delete(ctx, mr)).To(Succeed())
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
		{"a grpc probe", "mr-grpc", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.ReadinessProbe = &inferencev1alpha1.MetalRuntimeProbe{GRPC: &corev1.GRPCAction{Port: 50051}}
		}, "grpc probes are not supported for a MetalRuntime"},
		{"a tcpSocket postStart", "mr-tcp-poststart", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PostStart: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{}}}
		}, "tcpSocket lifecycle handlers are deprecated"},
		{"a tcpSocket preStop", "mr-tcp-prestop", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Lifecycle = &inferencev1alpha1.MetalRuntimeLifecycle{PreStop: &inferencev1alpha1.MetalRuntimeLifecycleHandler{
				TCPSocket: &inferencev1alpha1.MetalRuntimeTCPSocketAction{}}}
		}, "tcpSocket lifecycle handlers are deprecated"},
		{"a route with a .. segment", "mr-route-dotdot", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "/v1/../admin"}}
		}, "spec.routes[0]"},
		{"a route with an empty segment", "mr-route-empty", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "/v1//systemone"}}
		}, "spec.routes[0].path"},
		{"a route with a trailing slash", "mr-route-slash", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "/v1/systemone/"}}
		}, "spec.routes[0].path"},
		{"a route with a query", "mr-route-query", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "/v1/systemone?x=1"}}
		}, "spec.routes[0].path"},
		{"a route with a relative path", "mr-route-relative", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "POST", Path: "v1/systemone"}}
		}, "spec.routes[0].path"},
		{"a route with a PUT method", "mr-route-put", func(s *inferencev1alpha1.MetalRuntimeSpec) {
			s.Routes = []inferencev1alpha1.MetalRuntimeRoute{{Method: "PUT", Path: "/v1/systemone"}}
		}, "spec.routes[0].method"},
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
	} {
		It("rejects "+tc.desc, func() {
			spec := daemonSpec()
			tc.mutate(&spec)
			err := k8sClient.Create(ctx, newMetalRuntime(tc.name, spec))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(tc.want))
		})
	}
})

var _ = Describe("InferenceService spec.runtime naming a MetalRuntime", func() {
	ctx := context.Background()

	newRuntimeISvc := func(name, runtime string) *inferencev1alpha1.InferenceService {
		return &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "runtime-pattern-model", Runtime: runtime},
		}
	}

	for _, runtime := range inferencev1alpha1.BuiltInRuntimes {
		It("admits the built-in runtime "+runtime, func() {
			isvc := newRuntimeISvc("rt-"+runtime, runtime)
			if runtime == RuntimeRadiance {
				isvc.Spec.Image = "example.com/radiance:1"
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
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
		{"a runtime over 63 characters", "rt-long", strings.Repeat("a", 64)},
	} {
		It("rejects "+tc.desc, func() {
			err := k8sClient.Create(ctx, newRuntimeISvc(tc.name, tc.runtime))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.runtime"))
		})
	}
})
