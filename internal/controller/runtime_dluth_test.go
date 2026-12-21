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
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func dluthISvc(mut func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
	isvc := &inferencev1alpha1.InferenceService{}
	isvc.Name = "qwen-dluth"
	isvc.Spec.Runtime = RuntimeDluth
	isvc.Spec.ModelRef = "qwen4-35b-a3b"
	if mut != nil {
		mut(&isvc.Spec)
	}
	return isvc
}

func TestDluthBackendDefaults(t *testing.T) {
	b := &DluthBackend{}
	if got := b.ContainerName(); got != "dluth" {
		t.Errorf("ContainerName = %q", got)
	}
	want := "ghcr.io/defilantech/dluth-cuda-gb10:v0.1.9@sha256:efb02713d81575a4c9d09fc0f299b915f1880a6c532814f6c0efc7ede28a38ad"
	if got := b.DefaultImage(); got != want {
		t.Errorf("DefaultImage = %q, want %q", got, want)
	}
	if got := b.DefaultPort(); got != 8080 {
		t.Errorf("DefaultPort = %d", got)
	}
	if !b.NeedsModelInit() {
		t.Error("NeedsModelInit = false, want true")
	}
	if got := b.SupportedArchitectures(); !slices.Equal(got, []string{"arm64"}) {
		t.Errorf("SupportedArchitectures = %v, want [arm64] (the GB10 image's AOT kernels)", got)
	}
	if _, ok := interface{}(b).(RuntimeCacheProvider); ok {
		t.Error("DluthBackend implements RuntimeCacheProvider; its AOT kernels have no runtime cache to keep")
	}
}

func TestResolveBackendDluth(t *testing.T) {
	if _, ok := resolveBackend(dluthISvc(nil)).(*DluthBackend); !ok {
		t.Fatalf("resolveBackend(dluth) = %T", resolveBackend(dluthISvc(nil)))
	}
	if !directoryOrientedRuntime(RuntimeDluth) {
		t.Error("directoryOrientedRuntime(dluth) = false; Dlúth reads a model directory")
	}
}

func TestDluthBuildArgs(t *testing.T) {
	b := &DluthBackend{}
	tests := []struct {
		name string
		mut  func(*inferencev1alpha1.InferenceServiceSpec)
		want []string
	}{
		{
			name: "minimal spec gets serve, the staged path as --model, a reachable listen address and the served name",
			mut:  nil,
			want: []string{"serve", "--model", "/models/qwen4", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b"},
		},
		{
			name: "bindAddress maps to --listen",
			mut:  func(s *inferencev1alpha1.InferenceServiceSpec) { s.BindAddress = "10.0.0.1" },
			want: []string{"serve", "--model", "/models/qwen4", "--listen", "10.0.0.1:8080", "--name", "qwen4-35b-a3b"},
		},
		{
			name: "contextSize, parallelSlots and a draft path map to their flags",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.ContextSize = ptrInt32(262144)
				s.ParallelSlots = ptrInt32(4)
			},
			want: []string{"serve", "--model", "/models/qwen4", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b",
				"--context", "262144", "--max-batch", "4", "--draft", "/models/dflash2"},
		},
		{
			name: "unset contextSize and parallelSlots leave Dlúth's own defaults",
			mut:  nil,
			want: []string{"serve", "--model", "/models/qwen4", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b"},
		},
		{
			name: "every dluthConfig field maps to its flag",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.DluthConfig = &inferencev1alpha1.DluthConfig{
					CacheMB:        ptrInt32(4096),
					Queue:          ptrInt32(16),
					Effort:         "high",
					ThinkingBudget: ptrInt32(2048),
					Comm:           "rdma",
				}
			},
			want: []string{"serve", "--model", "/models/qwen4", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b",
				"--cache-mb", "4096", "--queue", "16", "--effort", "high", "--thinking-budget", "2048", "--comm", "rdma"},
		},
		{
			name: "cacheMB 0 is emitted: it disables the cache, which unset would not",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.DluthConfig = &inferencev1alpha1.DluthConfig{CacheMB: ptrInt32(0)}
			},
			want: []string{"serve", "--model", "/models/qwen4", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b", "--cache-mb", "0"},
		},
		{
			name: "extraArgs win: an operator flag already passed is skipped and extraArgs come last",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.BindAddress = "10.0.0.1"
				s.ContextSize = ptrInt32(4096)
				s.ExtraArgs = []string{"--model", "/mnt/custom", "--listen", "0.0.0.0:9099", "--context", "8192", "--guesses", "2"}
			},
			want: []string{"serve", "--name", "qwen4-35b-a3b",
				"--model", "/mnt/custom", "--listen", "0.0.0.0:9099", "--context", "8192", "--guesses", "2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isvc := dluthISvc(tc.mut)
			draftPath := ""
			if tc.name == "contextSize, parallelSlots and a draft path map to their flags" {
				draftPath = "/models/dflash2"
			}
			got := b.BuildArgs(isvc, nil, "/models/qwen4", draftPath, 8080)
			if !slices.Equal(got, tc.want) {
				t.Errorf("BuildArgs =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// With skipModelInit nothing is staged: a Model whose source is an absolute
// container path, or a file:// URL naming one, flows through as the --model
// directory. A scheme source (pvc://, s3://, a bare repo id) does not, so
// --model stays out and Dlúth answers "--model is needed" unless
// spec.extraArgs supplies it.
func TestDluthBuildArgsUnstagedSource(t *testing.T) {
	absolute := &inferencev1alpha1.Model{}
	absolute.Spec.Source = "/models/qwen4-weights"
	got := (&DluthBackend{}).BuildArgs(dluthISvc(nil), absolute, "", "", 8080)
	want := []string{"serve", "--model", "/models/qwen4-weights", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b"}
	if !slices.Equal(got, want) {
		t.Errorf("BuildArgs(absolute source) = %q, want %q", got, want)
	}

	fileURL := &inferencev1alpha1.Model{}
	fileURL.Spec.Source = "file:///models/qwen4-weights"
	got = (&DluthBackend{}).BuildArgs(dluthISvc(nil), fileURL, "", "", 8080)
	if !slices.Equal(got, want) {
		t.Errorf("BuildArgs(file:// source) = %q, want %q", got, want)
	}

	// The classifier folds the scheme's case: FILE:// resolves like file://.
	upperFile := &inferencev1alpha1.Model{}
	upperFile.Spec.Source = "FILE:///models/qwen4-weights"
	got = (&DluthBackend{}).BuildArgs(dluthISvc(nil), upperFile, "", "", 8080)
	if !slices.Equal(got, want) {
		t.Errorf("BuildArgs(FILE:// source) = %q, want %q", got, want)
	}

	scheme := &inferencev1alpha1.Model{}
	scheme.Spec.Source = "pvc://models-pvc/Qwen4-35B-A3B-BE-NVFP4"
	got = (&DluthBackend{}).BuildArgs(dluthISvc(nil), scheme, "", "", 8080)
	want = []string{"serve", "--listen", "[::]:8080", "--name", "qwen4-35b-a3b"}
	if !slices.Equal(got, want) {
		t.Errorf("BuildArgs(scheme source) = %q, want %q", got, want)
	}
}

// Dlúth binds the listener only after the weights are on the device, and
// /health answers without a key even when DLUTH_API_KEY is set, so all three
// probes are HTTP GET /health on the container port.
func TestDluthBuildProbes(t *testing.T) {
	startup, liveness, readiness := (&DluthBackend{}).BuildProbes(8080)
	for name, p := range map[string]*corev1.Probe{"startup": startup, "liveness": liveness, "readiness": readiness} {
		if p == nil {
			t.Fatalf("%s probe is nil", name)
		}
		get := p.HTTPGet
		if get == nil || get.Path != "/health" || get.Port.IntValue() != 8080 {
			t.Errorf("%s probe = %+v, want HTTP GET /health on 8080", name, p)
		}
	}
	// A large checkpoint's first load takes many minutes: the startup budget
	// must outlast it (180 x 10s = 30m, the tensorfold budget).
	if startup.FailureThreshold < 60 {
		t.Errorf("startup FailureThreshold = %d, want a generous budget for a slow weight load", startup.FailureThreshold)
	}
}

func TestDluthBuildEnv(t *testing.T) {
	b := &DluthBackend{}
	ref := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "dluth-api-key"}, Key: "key"}

	isvc := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.Endpoint = &inferencev1alpha1.EndpointSpec{APIKeySecretRef: ref}
	})
	env := b.BuildEnv(isvc)
	if len(env) != 1 || env[0].Name != dluthAPIKeyEnv {
		t.Fatalf("BuildEnv = %+v, want one DLUTH_API_KEY entry", env)
	}
	if env[0].ValueFrom == nil || env[0].ValueFrom.SecretKeyRef == nil || env[0].ValueFrom.SecretKeyRef.Name != "dluth-api-key" {
		t.Errorf("DLUTH_API_KEY = %+v, want the Secret key reference", env[0])
	}
	// A missing Secret must fail the container rather than start the server
	// unauthenticated: apiKeyEnvVar clears Optional.
	if env[0].ValueFrom.SecretKeyRef.Optional != nil && *env[0].ValueFrom.SecretKeyRef.Optional {
		t.Error("DLUTH_API_KEY secretKeyRef is optional; a missing Secret would start Dlúth unauthenticated")
	}

	// A hand-set DLUTH_API_KEY in spec.env wins alone: no operator entry.
	handSet := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.Endpoint = &inferencev1alpha1.EndpointSpec{APIKeySecretRef: ref}
		s.Env = []corev1.EnvVar{{Name: dluthAPIKeyEnv, Value: "manual"}}
	})
	if got := b.BuildEnv(handSet); len(got) != 0 {
		t.Errorf("BuildEnv with a hand-set DLUTH_API_KEY = %+v, want none (spec.env wins)", got)
	}

	// No key configured: no env.
	if got := b.BuildEnv(dluthISvc(nil)); len(got) != 0 {
		t.Errorf("BuildEnv without a key = %+v, want none", got)
	}
}

func TestDluthDefaultHPAMetric(t *testing.T) {
	if got := (&DluthBackend{}).DefaultHPAMetric(); got != "dluth_requests_waiting" {
		t.Errorf("DefaultHPAMetric = %q", got)
	}
}

// GET /idle answers 200 when no reply is being written and nothing waits, 503
// when the model is busy, and anything else is a failed check: drain-before-roll
// defers (fail-closed) rather than rolling over live work.
func TestDluthIdleProbe(t *testing.T) {
	tests := []struct {
		status   int
		wantIdle bool
		wantErr  bool
	}{
		{http.StatusOK, true, false},
		{http.StatusServiceUnavailable, false, false},
		{http.StatusInternalServerError, false, true},
	}
	for _, tc := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/idle" {
				t.Errorf("idle probe hit %s, want /idle", r.URL.Path)
			}
			w.WriteHeader(tc.status)
		}))
		idle, err := (&DluthBackend{}).IdleProbe(dluthISvc(nil), srv.Client())(context.Background(), srv.URL)
		srv.Close()
		if (err != nil) != tc.wantErr {
			t.Errorf("status %d: err = %v, wantErr %v", tc.status, err, tc.wantErr)
		}
		if idle != tc.wantIdle {
			t.Errorf("status %d: idle = %v, want %v", tc.status, idle, tc.wantIdle)
		}
	}
}

func TestDluthBuildMultiNodeArgs(t *testing.T) {
	b := &DluthBackend{}
	members := []inferencev1alpha1.MultiNodeMember{
		{Node: "spark-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "192.168.1.28", IBHCA: "rocep1s0f0"}},
		{Node: "spark-2", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{IBHCA: "rocep1s0f0"}},
		{Node: "spark-3"},
	}
	isvc := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: members}
	})
	for rank, want := range map[int32][]string{
		0: {"--world-size", "3", "--rank", "0", "--master-addr", "192.168.1.28:29500"},
		1: {"--world-size", "3", "--rank", "1", "--master-addr", "192.168.1.28:29500"},
		2: {"--world-size", "3", "--rank", "2", "--master-addr", "192.168.1.28:29500"},
	} {
		if got := b.BuildMultiNodeArgs(isvc, rank); !slices.Equal(got, want) {
			t.Errorf("rank %d: BuildMultiNodeArgs = %q, want %q", rank, got, want)
		}
	}

	// A custom rendezvous port is honored.
	custom := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: members, RendezvousPort: ptrInt32(29501)}
	})
	got := b.BuildMultiNodeArgs(custom, 1)
	if !slices.Contains(got, "192.168.1.28:29501") {
		t.Errorf("rendezvousPort 29501 not in %q", got)
	}

	// Without multiNode there are no multi-node flags.
	if got := b.BuildMultiNodeArgs(dluthISvc(nil), 0); len(got) != 0 {
		t.Errorf("BuildMultiNodeArgs without multiNode = %q, want none", got)
	}
}

func TestDluthBuildMultiNodeEnv(t *testing.T) {
	b := &DluthBackend{}
	members := []inferencev1alpha1.MultiNodeMember{
		{Node: "spark-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "192.168.1.28", IBHCA: "rocep1s0f0,rocep1s0f1"}},
		{Node: "spark-2", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{IBHCA: "rocep2s0f0"}},
	}
	isvc := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: members, IBGIDIndex: ptrInt32(3)}
		s.DluthConfig = &inferencev1alpha1.DluthConfig{RdmaTrafficClass: ptrInt32(106)}
	})

	env := b.BuildMultiNodeEnv(isvc, 1)
	want := []corev1.EnvVar{
		{Name: "DLUTH_RDMA_DEVS", Value: "rocep2s0f0"},
		{Name: "DLUTH_RDMA_GID_INDEX", Value: "3"},
		{Name: "DLUTH_RDMA_TC", Value: "106"},
	}
	if !slices.Equal(env, want) {
		t.Errorf("BuildMultiNodeEnv(rank 1) = %+v, want %+v", env, want)
	}

	// Rank 0 gets its own member's HCA.
	env0 := b.BuildMultiNodeEnv(isvc, 0)
	if len(env0) == 0 || env0[0].Name != "DLUTH_RDMA_DEVS" || env0[0].Value != "rocep1s0f0,rocep1s0f1" {
		t.Errorf("rank 0 fabric env = %+v, want DLUTH_RDMA_DEVS from members[0]", env0)
	}

	// Unset fields emit nothing: Dlúth's own defaults apply.
	plain := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: []inferencev1alpha1.MultiNodeMember{
			{Node: "spark-1"}, {Node: "spark-2"},
		}}
	})
	if got := b.BuildMultiNodeEnv(plain, 0); len(got) != 0 {
		t.Errorf("BuildMultiNodeEnv without fabric, GID index or traffic class = %+v, want none", got)
	}

	// An out-of-range rank emits nothing.
	if got := b.BuildMultiNodeEnv(isvc, 7); len(got) != 0 {
		t.Errorf("BuildMultiNodeEnv(rank 7) = %+v, want none", got)
	}
}

// The worker pods must stay probeless: Dlúth's rank 0 drops its rendezvous
// TcpListener once every worker has connected (comm.rs accept_workers), so a
// repeating TCP probe on that port would restart healthy workers. The combined
// --master-addr host:port form is what leaves rendezvousEndpoint without a
// separate port to probe.
func TestDluthMemberPodsWorkersProbeless(t *testing.T) {
	members := []inferencev1alpha1.MultiNodeMember{
		{Node: "spark-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "192.168.1.28"}},
		{Node: "spark-2"},
	}
	isvc := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: members}
	})
	tmpl := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "dluth",
				Image: "ghcr.io/defilantech/dluth-cuda-gb10:v0.1.9",
				Args:  []string{"serve", "/models/deepseek"},
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
				StartupProbe: &corev1.Probe{
					ProbeHandler:     corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8080)}},
					FailureThreshold: 180, PeriodSeconds: 10, TimeoutSeconds: 5,
				},
				LivenessProbe: &corev1.Probe{
					ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8080)}},
					PeriodSeconds: 30, TimeoutSeconds: 10, FailureThreshold: 3,
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8080)}},
					PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 3,
				},
			}},
		},
	}
	b := &DluthBackend{}

	head := memberPodFromTemplate(tmpl, isvc, members[0], 0, b, "docker.io/curlimages/curl:8.18.0")
	headC := head.Spec.Containers[0]
	if headC.StartupProbe == nil || headC.LivenessProbe == nil || headC.ReadinessProbe == nil {
		t.Errorf("rank 0 lost the template's probes: %+v", headC)
	}
	if !slices.Contains(headC.Args, "--world-size") || !slices.Contains(headC.Args, "--rank") {
		t.Errorf("rank 0 args lack the multi-node flags: %q", headC.Args)
	}

	worker := memberPodFromTemplate(tmpl, isvc, members[1], 1, b, "docker.io/curlimages/curl:8.18.0")
	workerC := worker.Spec.Containers[0]
	if workerC.StartupProbe != nil || workerC.LivenessProbe != nil || workerC.ReadinessProbe != nil {
		t.Errorf("worker probes = startup %v liveness %v readiness %v, want all nil (probeless workers)",
			workerC.StartupProbe, workerC.LivenessProbe, workerC.ReadinessProbe)
	}
	if len(workerC.Ports) != 0 {
		t.Errorf("worker ports = %v, want none (a headless worker serves no HTTP)", workerC.Ports)
	}
	for _, flag := range []string{"--world-size", "--rank", "--master-addr"} {
		if !slices.Contains(workerC.Args, flag) {
			t.Errorf("worker args lack %s: %q", flag, workerC.Args)
		}
	}
	// No exec probe dialing the rendezvous port slipped in.
	for _, p := range []*corev1.Probe{workerC.StartupProbe, workerC.LivenessProbe, workerC.ReadinessProbe} {
		if p != nil && p.Exec != nil {
			t.Errorf("worker carries an exec probe %v, want none", p.Exec.Command)
		}
	}
}

// The combined --master-addr host:port form leaves rendezvousEndpoint without
// the separate --master-port it looks for, which is what keeps the workers
// probeless. A future change that splits the flags must re-pin the worker
// probe behavior here.
func TestDluthRendezvousEndpointShape(t *testing.T) {
	args := (&DluthBackend{}).BuildMultiNodeArgs(dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.MultiNode = &inferencev1alpha1.MultiNodeSpec{Members: []inferencev1alpha1.MultiNodeMember{
			{Node: "spark-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "192.168.1.28"}},
			{Node: "spark-2"},
		}}
	}), 1)
	if _, _, ok := rendezvousEndpoint(args); ok {
		t.Errorf("rendezvousEndpoint(%q) = ok, want false: the combined --master-addr form has no separate --master-port to probe", args)
	}
}

func TestDluthDropPageCacheBeforeBoot(t *testing.T) {
	render := func(drop bool) []corev1.Container {
		model := placementModel("qwen4-35b", "cuda")
		model.Spec.Source = "defilantech/Qwen4-35B-A3B-BE-NVFP4"
		model.Spec.Format = "safetensors"
		model.Spec.Files = []string{"config.json", "model.safetensors"}
		isvc := placementISvc("dl", "qwen4-35b", RuntimeDluth)
		isvc.Spec.Image = ""
		isvc.Spec.DluthConfig = &inferencev1alpha1.DluthConfig{DropPageCacheBeforeBoot: drop}
		r := &InferenceServiceReconciler{ModelCachePath: "/models", InitContainerImage: "docker.io/curlimages/curl:8.18.0"}
		return r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 1, "", "").Spec.Template.Spec.InitContainers
	}
	without := render(false)
	for _, c := range without {
		if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			t.Fatalf("init container %s is privileged without dropPageCacheBeforeBoot", c.Name)
		}
	}
	with := render(true)
	if len(with) != len(without)+1 {
		t.Fatalf("init containers = %d, want %d (one more)", len(with), len(without)+1)
	}
	last := with[len(with)-1]
	if last.Name != dluthMemoryPrepContainer {
		t.Errorf("last init container = %q, want %q", last.Name, dluthMemoryPrepContainer)
	}
	if last.SecurityContext == nil || last.SecurityContext.Privileged == nil || !*last.SecurityContext.Privileged {
		t.Errorf("last init container %s is not privileged", last.Name)
	}
	drop := ""
	for _, e := range last.Env {
		if e.Name == "DROP_PAGE_CACHE" {
			drop = e.Value
		}
	}
	if drop != "1" {
		t.Errorf("DROP_PAGE_CACHE = %q, want 1", drop)
	}
	if !slices.ContainsFunc(with[:len(with)-1], func(c corev1.Container) bool { return c.Name == "model-downloader" }) {
		t.Errorf("staging must run before the drop: %v", with)
	}
}

// A multi-node dluth service that asks for the drop through its own memory
// block lets the group's multinode-memory-prep container own it, so a member
// pod never carries two containers doing the same node-wide drop. The dluth
// prep still owns the drop when the multi-node memory block does not ask.
func TestDluthMemoryPrepSingleOwnerWithMultiNode(t *testing.T) {
	model := placementModel("qwen4-35b", "cuda")
	model.Spec.Format = "safetensors"
	isvc := placementISvc("dl-mn", "qwen4-35b", RuntimeDluth)
	isvc.Spec.Image = ""
	isvc.Spec.DluthConfig = &inferencev1alpha1.DluthConfig{DropPageCacheBeforeBoot: true}
	isvc.Spec.MultiNode = &inferencev1alpha1.MultiNodeSpec{
		Members: []inferencev1alpha1.MultiNodeMember{
			{Node: "spark-1", Fabric: &inferencev1alpha1.MultiNodeMemberFabric{Address: "192.168.1.28"}},
			{Node: "spark-2"},
		},
		Memory: &inferencev1alpha1.MultiNodeMemory{DropPageCacheBeforeBoot: true},
	}
	r := &InferenceServiceReconciler{ModelCachePath: "/models", InitContainerImage: "docker.io/curlimages/curl:8.18.0"}
	dep := r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 1, "", "")
	tmpl := dep.Spec.Template

	countPrep := func(names []string) int {
		n := 0
		for _, name := range names {
			if strings.HasSuffix(name, "-memory-prep") {
				n++
			}
		}
		return n
	}
	containerNames := func(containers []corev1.Container) []string {
		names := make([]string, 0, len(containers))
		for _, c := range containers {
			names = append(names, c.Name)
		}
		return names
	}

	// The template itself carries no dluth prep: the multi-node memory block
	// asks for the drop, so the group's prep owns it.
	tmplNames := containerNames(tmpl.Spec.InitContainers)
	if slices.Contains(tmplNames, dluthMemoryPrepContainer) {
		t.Errorf("template init containers = %v, want %s suppressed while the multi-node memory block asks for the drop", tmplNames, dluthMemoryPrepContainer)
	}

	// The member pod gets exactly one prep container, the group's.
	member := memberPodFromTemplate(tmpl, isvc, isvc.Spec.MultiNode.Members[1], 1, &DluthBackend{}, r.InitContainerImage)
	memberNames := containerNames(member.Spec.InitContainers)
	if countPrep(memberNames) != 1 || !slices.Contains(memberNames, multiNodeMemoryPrepContainer) {
		t.Errorf("member init containers = %v, want exactly one *-memory-prep named %s", memberNames, multiNodeMemoryPrepContainer)
	}

	// Without the multi-node ask, the dluth prep owns the drop alone.
	isvc.Spec.MultiNode.Memory = nil
	dep2 := r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), nil, 1, "", "")
	names2 := containerNames(dep2.Spec.Template.Spec.InitContainers)
	if !slices.Contains(names2, dluthMemoryPrepContainer) {
		t.Errorf("init containers = %v, want %s to own the drop when the multi-node memory block does not ask", names2, dluthMemoryPrepContainer)
	}
	if countPrep(names2) != 1 {
		t.Errorf("init containers = %v, want exactly one *-memory-prep container", names2)
	}
}

// A draft Model referenced by spec.speculativeDecoding.draftModelRef is staged
// into the same pod and its directory reaches --draft, like tensorfold.
func TestDluthDeploymentPassesStagedDrafter(t *testing.T) {
	model := placementModel("qwen4-35b", "cuda")
	model.Spec.Source = "defilantech/Qwen4-35B-A3B-BE-NVFP4"
	model.Spec.Format = "safetensors"
	model.Spec.Files = []string{"config.json", "model.safetensors", "tokenizer.json"}
	draft := placementModel("qwen4-dflash2", "cuda")
	draft.Spec.Source = "defilantech/Qwen4-35B-A3B-DFlash2"
	draft.Spec.Format = "safetensors"
	draft.Spec.Files = []string{"config.json", "model.safetensors"}
	isvc := placementISvc("dl-draft", "qwen4-35b", RuntimeDluth)
	isvc.Spec.Image = ""
	isvc.Spec.SpeculativeDecoding = &inferencev1alpha1.SpeculativeDecodingSpec{
		Type:          "draft-dflash",
		DraftModelRef: "qwen4-dflash2",
	}
	r := &InferenceServiceReconciler{ModelCachePath: "/models", InitContainerImage: "docker.io/curlimages/curl:8.18.0"}
	dep := r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), draft, 1, "", "")
	args := dep.Spec.Template.Spec.Containers[0].Args
	m := slices.Index(args, "--model")
	if m < 0 || m+1 >= len(args) || args[m+1] == "" {
		t.Fatalf("args = %q, want --model <staged dir>", args)
	}
	i := slices.Index(args, "--draft")
	if i < 0 || i+1 >= len(args) || args[i+1] == "" {
		t.Fatalf("args = %q, want --draft <staged dir>", args)
	}
	if args[m+1] == args[i+1] {
		t.Errorf("model dir %q and drafter dir %q must both be set and differ", args[m+1], args[i+1])
	}
	// The engine loads a checkpoint directory; a single-file path means the
	// Model was not staged as a repository.
	for _, p := range []string{args[m+1], args[i+1]} {
		if strings.HasSuffix(p, ".gguf") || strings.HasSuffix(p, ".safetensors") {
			t.Errorf("path %q is a file, want the staged checkpoint directory", p)
		}
	}
}

func TestDluthUnstagedRepoWarnings(t *testing.T) {
	yes := true
	readyRepo := func(files ...string) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{}
		m.Spec.Source = "defilantech/Qwen4-35B-A3B-BE-NVFP4"
		m.Spec.Files = files
		m.Status.Phase = PhaseReady
		return m
	}
	dl := dluthISvc(nil)
	if shouldWarnMissingSkipModelInit(readyRepo(), dl) {
		t.Error("MissingSkipModelInit fires for dluth; its advice cannot work for an engine that never downloads")
	}
	if !shouldWarnDluthUnstagedRepo(readyRepo(), dl) {
		t.Error("no dluth warning for a bare repo id without spec.files")
	}
	if shouldWarnDluthUnstagedRepo(readyRepo("*.json", "*.safetensors"), dl) {
		t.Error("dluth warning fires although spec.files stages the repo")
	}
	// The warning is not HF-only: any Ready Model whose staged form is not a
	// checkpoint directory gets the same advice, because Dlúth reads a directory.
	// pvc:// is exempt: the claim is mounted at /model-source and the source
	// path itself can already name a pre-staged directory, and the Model
	// controller rejects spec.files on pvc:// sources anyway.
	for _, source := range []string{
		"s3://bucket/qwen4-checkpoint",
		"oci://registry.example.com/qwen4-checkpoint",
		"file:///models/qwen4-checkpoint",
		"https://example.com/qwen4-checkpoint.tar",
		"/mnt/models/qwen4-checkpoint",
	} {
		m := &inferencev1alpha1.Model{}
		m.Spec.Source = source
		m.Status.Phase = PhaseReady
		if !shouldWarnDluthUnstagedRepo(m, dl) {
			t.Errorf("no dluth warning for source %q without spec.files", source)
		}
	}
	pvcSingle := &inferencev1alpha1.Model{}
	pvcSingle.Spec.Source = "pvc://models-pvc/qwen4-35b"
	pvcSingle.Status.Phase = PhaseReady
	if shouldWarnDluthUnstagedRepo(pvcSingle, dl) {
		t.Error("dluth warning fires for a pvc:// source, whose path already names the mounted directory")
	}
	if shouldWarnDluthUnstagedRepo(readyRepo(), dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) { s.SkipModelInit = &yes })) {
		t.Error("dluth warning fires with skipModelInit, where the user mounts the cache")
	}
	vllm := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) { s.Runtime = RuntimeVLLM })
	if shouldWarnDluthUnstagedRepo(readyRepo(), vllm) || !shouldWarnMissingSkipModelInit(readyRepo(), vllm) {
		t.Error("vLLM keeps MissingSkipModelInit and never gets the dluth warning")
	}
}

// Dlúth reads a staged model directory and never reaches for the Hub, so
// spec.hubOffline takes nothing from it: the HubOfflineRuntimeDownload warning
// must not fire for a dluth service even with skipModelInit and an HF-repo
// Model (the user mounts the checkpoint and passes --model in extraArgs).
func TestDluthHubOfflineIsNotARuntimeDownload(t *testing.T) {
	yes := true
	isvc := dluthISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.HubOffline = &yes
		s.SkipModelInit = &yes
	})
	model := &inferencev1alpha1.Model{}
	model.Spec.Source = "defilantech/Qwen4-35B-A3B-BE-NVFP4"
	if hubOfflineRuntimeDownload(isvc, model, &DluthBackend{}) {
		t.Error("hubOfflineRuntimeDownload(dluth) = true, want false: the engine does not download")
	}
}
