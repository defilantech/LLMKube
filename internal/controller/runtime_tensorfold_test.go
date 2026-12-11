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
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func tfISvc(mut func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
	isvc := &inferencev1alpha1.InferenceService{}
	isvc.Name = "qwen-tf"
	isvc.Spec.Runtime = inferencev1alpha1.RuntimeTensorFold
	isvc.Spec.ModelRef = "qwen38-27b"
	if mut != nil {
		mut(&isvc.Spec)
	}
	return isvc
}

func TestTensorFoldBackendDefaults(t *testing.T) {
	b := &TensorFoldBackend{}
	if got := b.ContainerName(); got != "tensorfold" {
		t.Errorf("ContainerName = %q", got)
	}
	want := "ghcr.io/ashhart/tensorfold:v1.3.7@sha256:731b8a91797e8b666266a4f7dba077e99eb42bf09174523bcb5834ec37ed5c93"
	if got := b.DefaultImage(); got != want {
		t.Errorf("DefaultImage = %q, want %q", got, want)
	}
	if got := b.DefaultPort(); got != 8080 {
		t.Errorf("DefaultPort = %d", got)
	}
	if !b.NeedsModelInit() {
		t.Error("NeedsModelInit = false, want true")
	}
	if got := b.SupportedArchitectures(); got != nil {
		t.Errorf("SupportedArchitectures = %v, want nil (multi-arch image)", got)
	}
}

func TestResolveBackendTensorFold(t *testing.T) {
	if _, ok := resolveBackend(tfISvc(nil)).(*TensorFoldBackend); !ok {
		t.Fatalf("resolveBackend(tensorfold) = %T", resolveBackend(tfISvc(nil)))
	}
	if !directoryOrientedRuntime(inferencev1alpha1.RuntimeTensorFold) {
		t.Error("directoryOrientedRuntime(tensorfold) = false")
	}
}

func TestTensorFoldBuildArgs(t *testing.T) {
	base := []string{"serve", "/models/qwen", "--host", "::", "--port", "8080", "--name", "qwen38-27b", "--no-update-check"}
	ctx, slots := int32(262144), int32(8)
	cases := []struct {
		name  string
		mut   func(*inferencev1alpha1.InferenceServiceSpec)
		draft string
		want  []string
	}{
		{name: "base", want: base},
		{name: "context", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.ContextSize = &ctx },
			want: append(slices.Clone(base), "--context", "262144")},
		{name: "parallel", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.ParallelSlots = &slots },
			want: append(slices.Clone(base), "--parallel", "8")},
		{name: "drafter", draft: "/models/draft",
			want: append(slices.Clone(base), "--drafter", "/models/draft")},
		{name: "bind address", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.BindAddress = "0.0.0.0" },
			want: []string{"serve", "/models/qwen", "--host", "0.0.0.0", "--port", "8080", "--name", "qwen38-27b", "--no-update-check"}},
		{name: "user name", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.ExtraArgs = []string{"--name", "foo"} },
			want: []string{"serve", "/models/qwen", "--host", "::", "--port", "8080", "--no-update-check", "--name", "foo"}},
		{name: "user name equals form", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.ExtraArgs = []string{"--name=foo"} },
			want: []string{"serve", "/models/qwen", "--host", "::", "--port", "8080", "--no-update-check", "--name=foo"}},
		{name: "user host", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.ExtraArgs = []string{"--host", "x"} },
			want: []string{"serve", "/models/qwen", "--port", "8080", "--name", "qwen38-27b", "--no-update-check", "--host", "x"}},
		{name: "user context", mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.ContextSize = &ctx
			s.ExtraArgs = []string{"--context", "1"}
		}, want: append(slices.Clone(base), "--context", "1")},
		{name: "user drafter", draft: "/models/draft",
			mut:  func(s *inferencev1alpha1.InferenceServiceSpec) { s.ExtraArgs = []string{"--drafter", "d"} },
			want: append(slices.Clone(base), "--drafter", "d")},
		{name: "extra args last, in order", mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.ExtraArgs = []string{"--kv-cache", "fp8", "--thinking"}
		}, want: append(slices.Clone(base), "--kv-cache", "fp8", "--thinking")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := (&TensorFoldBackend{}).BuildArgs(tfISvc(tc.mut), nil, "/models/qwen", tc.draft, 8080)
			if !slices.Equal(got, tc.want) {
				t.Errorf("BuildArgs =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

// With skipModelInit nothing is staged and modelPath is empty. The native
// engine never downloads: it reads a Hugging Face cache the user mounts at the
// image's HF_HOME (/huggingface), where it resolves a bare repo id through
// refs/main and rejects "org/name@rev". So a commit pin becomes that commit's
// snapshot directory, and any other revision is dropped to the repo id.
func TestTensorFoldBuildArgsUnstagedHubSource(t *testing.T) {
	cases := []struct{ source, want string }{
		{"https://huggingface.co/TensorFold/Qwen3.8-27B-MLX-4bit", "TensorFold/Qwen3.8-27B-MLX-4bit"},
		{"TensorFold/Qwen3.8-27B-MLX-4bit@22d8d538154e0e5b6f8dcb1fcc74a60a0798104c",
			"/huggingface/hub/models--TensorFold--Qwen3.8-27B-MLX-4bit/snapshots/22d8d538154e0e5b6f8dcb1fcc74a60a0798104c"},
		{"TensorFold/Qwen3.8-27B-MLX-4bit@main", "TensorFold/Qwen3.8-27B-MLX-4bit"},
	}
	for _, tc := range cases {
		model := &inferencev1alpha1.Model{}
		model.Spec.Source = tc.source
		got := (&TensorFoldBackend{}).BuildArgs(tfISvc(nil), model, "", "", 8080)
		if len(got) < 2 || got[1] != tc.want {
			t.Errorf("%s: BuildArgs[1] = %q, want %q", tc.source, got[1], tc.want)
		}
	}
}

// The engine never downloads, so spec.hubOffline cannot break a tensorfold
// start the way it breaks a runtime that fetches the Hub itself.
func TestTensorFoldHubOfflineIsNotARuntimeDownload(t *testing.T) {
	yes := true
	isvc := tfISvc(func(s *inferencev1alpha1.InferenceServiceSpec) {
		s.HubOffline = &yes
		s.SkipModelInit = &yes
	})
	model := &inferencev1alpha1.Model{}
	model.Spec.Source = "TensorFold/Qwen3.8-27B-MLX-4bit"
	if hubOfflineRuntimeDownload(isvc, model, &TensorFoldBackend{}) {
		t.Error("hubOfflineRuntimeDownload(tensorfold) = true, want false: the engine does not download")
	}
}

// A bare repo id with no spec.files is not staged as a directory, and setting
// skipModelInit (what MissingSkipModelInit advises for vLLM) does not help an
// engine that never downloads, so tensorfold gets its own warning instead.
func TestTensorFoldUnstagedRepoWarnings(t *testing.T) {
	yes := true
	readyRepo := func(files ...string) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{}
		m.Spec.Source = "TensorFold/Qwen3.8-27B-MLX-4bit"
		m.Spec.Files = files
		m.Status.Phase = PhaseReady
		return m
	}
	tf := tfISvc(nil)
	if shouldWarnMissingSkipModelInit(readyRepo(), tf) {
		t.Error("MissingSkipModelInit fires for tensorfold; its advice cannot work for an engine that never downloads")
	}
	if !shouldWarnTensorFoldUnstagedRepo(readyRepo(), tf) {
		t.Error("no tensorfold warning for a bare repo id without spec.files")
	}
	if shouldWarnTensorFoldUnstagedRepo(readyRepo("*.json", "*.safetensors"), tf) {
		t.Error("tensorfold warning fires although spec.files stages the repo")
	}
	if shouldWarnTensorFoldUnstagedRepo(readyRepo(), tfISvc(func(s *inferencev1alpha1.InferenceServiceSpec) { s.SkipModelInit = &yes })) {
		t.Error("tensorfold warning fires with skipModelInit, where the user mounts the cache")
	}
	vllm := tfISvc(func(s *inferencev1alpha1.InferenceServiceSpec) { s.Runtime = RuntimeVLLM })
	if shouldWarnTensorFoldUnstagedRepo(readyRepo(), vllm) || !shouldWarnMissingSkipModelInit(readyRepo(), vllm) {
		t.Error("vLLM keeps MissingSkipModelInit and never gets the tensorfold warning")
	}
}

// With any API key configured the native server gates every route but /,
// /health and /slide (v1.3.7 auth.zig gated()), so a /v1/models probe would
// never pass on a keyed service. Pointing the probes back at /v1/models fails
// this test.
func TestTensorFoldBuildProbes(t *testing.T) {
	startup, liveness, readiness := (&TensorFoldBackend{}).BuildProbes(8080)
	for name, p := range map[string]*corev1.Probe{"startup": startup, "readiness": readiness} {
		if p.HTTPGet == nil || p.HTTPGet.Path != "/health" || p.HTTPGet.Port.IntValue() != 8080 {
			t.Errorf("%s probe = %+v, want HTTP GET /health on 8080", name, p.ProbeHandler)
		}
	}
	if startup.PeriodSeconds != 10 || startup.FailureThreshold != 180 {
		t.Errorf("startup period/threshold = %d/%d, want 10/180", startup.PeriodSeconds, startup.FailureThreshold)
	}
	if readiness.FailureThreshold != 3 {
		t.Errorf("readiness threshold = %d, want 3", readiness.FailureThreshold)
	}
	if liveness.TCPSocket == nil || liveness.TCPSocket.Port.IntValue() != 8080 {
		t.Errorf("liveness = %+v, want TCP on 8080", liveness.ProbeHandler)
	}
}

func TestTensorFoldBuildEnv(t *testing.T) {
	um := &inferencev1alpha1.TensorFoldConfig{UnifiedMemory: true}
	res := func(mem, limit, host string) func(*inferencev1alpha1.InferenceServiceSpec) {
		return func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.TensorFoldConfig = um
			s.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: mem, MemoryLimit: limit, HostMemory: host}
		}
	}
	cases := []struct {
		name    string
		mut     func(*inferencev1alpha1.InferenceServiceSpec)
		wantCap string // "" means no cap entry
	}{
		{name: "100Gi", mut: res("100Gi", "", ""), wantCap: "90"},
		{name: "32Gi keeps 4 GiB", mut: res("32Gi", "", ""), wantCap: "28"},
		{name: "8Gi", mut: res("8Gi", "", ""), wantCap: "4"},
		{name: "4Gi leaves nothing", mut: res("4Gi", "", "")},
		{name: "memoryLimit above request", mut: res("64Gi", "100Gi", ""), wantCap: "90"},
		{name: "memoryLimit below request is ignored", mut: res("64Gi", "32Gi", ""), wantCap: "57"},
		{name: "hostMemory", mut: res("", "", "100Gi"), wantCap: "90"},
		{name: "unifiedMemory false", mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.TensorFoldConfig = &inferencev1alpha1.TensorFoldConfig{}
			s.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: "100Gi"}
		}},
		{name: "no config", mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.Resources = &inferencev1alpha1.InferenceResourceRequirements{Memory: "100Gi"}
		}},
		{name: "user env wins", mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
			res("100Gi", "", "")(s)
			s.Env = []corev1.EnvVar{{Name: "TENSORFOLD_CUDA_MEMORY_LIMIT_GB", Value: "70"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := (&TensorFoldBackend{}).BuildEnv(tfISvc(tc.mut))
			got := map[string]string{}
			for _, e := range env {
				if _, dup := got[e.Name]; dup {
					t.Fatalf("duplicate env %s", e.Name)
				}
				got[e.Name] = e.Value
			}
			// v1.3.7's native binary reads no update-check variable, so the
			// cap is the only entry the backend may add.
			for name := range got {
				if name != "TENSORFOLD_CUDA_MEMORY_LIMIT_GB" {
					t.Errorf("unexpected env %s: the native binary does not read it", name)
				}
			}
			cap, ok := got["TENSORFOLD_CUDA_MEMORY_LIMIT_GB"]
			if tc.wantCap == "" && ok {
				t.Errorf("cap = %q, want none", cap)
			}
			if tc.wantCap != "" && cap != tc.wantCap {
				t.Errorf("cap = %q, want %q", cap, tc.wantCap)
			}
		})
	}
}

func TestTensorFoldNeedsSharedMemory(t *testing.T) {
	b := &TensorFoldBackend{}
	if b.NeedsSharedMemory(tfISvc(nil), 1) {
		t.Error("NeedsSharedMemory at 1 GPU = true")
	}
	if !b.NeedsSharedMemory(tfISvc(nil), 2) {
		t.Error("NeedsSharedMemory at 2 GPUs = false")
	}
}

// The cap must follow the limit the pod actually gets, so effectiveMemory and
// buildContainerResources agree, including where memoryLimit is ignored.
func TestEffectiveMemoryMatchesPodLimit(t *testing.T) {
	for _, r := range []inferencev1alpha1.InferenceResourceRequirements{
		{Memory: "64Gi", MemoryLimit: "100Gi"},
		{Memory: "64Gi", MemoryLimit: "32Gi"},
		{HostMemory: "100Gi", Memory: "8Gi"},
	} {
		isvc := tfISvc(func(s *inferencev1alpha1.InferenceServiceSpec) { s.Resources = &r })
		_, limit := effectiveMemory(isvc)
		pod := buildContainerResources(isvc, &inferencev1alpha1.Model{}, 0, "nvidia.com/gpu").Limits[corev1.ResourceMemory]
		if limit == nil || limit.Cmp(pod) != 0 {
			t.Errorf("%+v: effectiveMemory limit %v, pod limit %v", r, limit, pod.String())
		}
	}
}

// The drafter rides the existing speculativeDecoding API: draft-dflash with a
// draftModelRef stages the draft Model in the same pod, and the rendered
// container hands its staged directory to --drafter.
func TestTensorFoldDeploymentPassesStagedDrafter(t *testing.T) {
	model := placementModel("qwen38-27b", "cuda")
	model.Spec.Source = "TensorFold/Qwen3.8-27B-MLX-4bit"
	model.Spec.Format = "safetensors"
	model.Spec.Files = []string{"config.json", "model.safetensors", "tokenizer.json"}
	draft := placementModel("qwen38-27b-dflash2", "cuda")
	draft.Spec.Source = "z-lab/Qwen3.8-27B-DFlash2"
	draft.Spec.Format = "safetensors"
	draft.Spec.Files = []string{"config.json", "model.safetensors"}
	isvc := placementISvc("tf", "qwen38-27b", "tensorfold")
	isvc.Spec.Image = ""
	isvc.Spec.SpeculativeDecoding = &inferencev1alpha1.SpeculativeDecodingSpec{
		Type:          "draft-dflash",
		DraftModelRef: "qwen38-27b-dflash2",
	}
	r := &InferenceServiceReconciler{ModelCachePath: "/models", InitContainerImage: "docker.io/curlimages/curl:8.18.0"}
	dep := r.deploymentFor(isvc, model, resolveEffectiveModelCache(isvc, model), draft, 1, "", "")
	args := dep.Spec.Template.Spec.Containers[0].Args
	i := slices.Index(args, "--drafter")
	if i < 0 || i+1 >= len(args) || args[i+1] == "" {
		t.Fatalf("args = %q, want --drafter <staged dir>", args)
	}
	if args[1] == "" || args[1] == args[i+1] {
		t.Errorf("model dir %q and drafter dir %q must both be set and differ", args[1], args[i+1])
	}
	// The engine loads a checkpoint directory; a single-file path means the
	// Model was not staged as a repository.
	for _, p := range []string{args[1], args[i+1]} {
		if strings.HasSuffix(p, ".gguf") || strings.HasSuffix(p, ".safetensors") {
			t.Errorf("path %q is a file, want the staged checkpoint directory", p)
		}
	}
}

// On unified memory the weights a pod just staged sit in the page cache, which
// CUDA's free memory does not count: TensorFold v1.3.7 then refused a start
// whose node had 121 GB available but 32 GB free. dropPageCacheBeforeBoot
// drops it in a privileged init container that runs last, after staging.
func TestTensorFoldDropPageCacheBeforeBoot(t *testing.T) {
	render := func(drop bool) []corev1.Container {
		model := placementModel("qwen38-27b", "cuda")
		model.Spec.Source = "TensorFold/Qwen3.8-27B-MLX-4bit"
		model.Spec.Format = "safetensors"
		model.Spec.Files = []string{"config.json", "model.safetensors"}
		isvc := placementISvc("tf", "qwen38-27b", "tensorfold")
		isvc.Spec.Image = ""
		isvc.Spec.TensorFoldConfig = &inferencev1alpha1.TensorFoldConfig{DropPageCacheBeforeBoot: drop}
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

// The sample's spec.files must expand against the two repositories as the
// Model controller expands them: the first entry is the primary and must
// match exactly one file. A leading "*.json" matched 9 in the target and
// failed the Model on a live run. Listings from the Hub on 2026-11-28.
func TestTensorFoldSampleFileSetsResolve(t *testing.T) {
	listings := map[string][]string{
		"TensorFold/Qwen3.8-27B-MLX-4bit": {".gitattributes", "LICENSE", "README.md", "chat_template.jinja", "config.json",
			"generation_config.json", "model-00001-of-00003.safetensors", "model-00002-of-00003.safetensors",
			"model-00003-of-00003.safetensors", "model.safetensors.index.json", "preprocessor_config.json",
			"processor_config.json", "qwen-logo.png", "tokenizer.json", "tokenizer_config.json",
			"video_preprocessor_config.json", "vocab.json"},
		"z-lab/Qwen3.8-27B-DFlash2": {".gitattributes", "README.md", "assets/dflash2-figure.png", "config.json", "model.safetensors"},
	}
	raw, err := os.ReadFile("../../config/samples/inferenceservice_tensorfold_spark.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var m inferencev1alpha1.Model
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil || m.Kind != "Model" {
			continue
		}
		seen++
		plan, err := ResolveFileSet(m.Spec.Files, m.Spec.Mmproj, listings[m.Spec.Source], m.Spec.FileDestinations)
		if err != nil {
			t.Errorf("Model %s: %v", m.Name, err)
			continue
		}
		if plan.Primary != "config.json" {
			t.Errorf("Model %s: primary %q, want config.json", m.Name, plan.Primary)
		}
		for _, want := range []string{"config.json", "model.safetensors"} {
			if m.Spec.Source == "z-lab/Qwen3.8-27B-DFlash2" && !slices.Contains(plan.Files, want) {
				t.Errorf("drafter misses %s: %v", want, plan.Files)
			}
		}
		if m.Spec.Source == "TensorFold/Qwen3.8-27B-MLX-4bit" {
			for _, want := range []string{"chat_template.jinja", "tokenizer.json", "model-00003-of-00003.safetensors", "model.safetensors.index.json"} {
				if !slices.Contains(plan.Files, want) {
					t.Errorf("target misses %s: %v", want, plan.Files)
				}
			}
		}
	}
	if seen != 2 {
		t.Fatalf("found %d Models in the sample, want 2", seen)
	}
}
