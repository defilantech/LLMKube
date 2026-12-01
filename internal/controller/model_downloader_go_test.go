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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

// --model-downloader (#2619). Slice 2 and 3 of the fetch engine proved that
// modelfetch.Run and the generated shell stage the same bytes from the same
// plan (model_fetch_single_parity_test.go, model_fetch_multifile_parity_test.go).
// What these tests prove is the other half: that the controller renders the
// plan, the container and the security context the two modes call for, and that
// the shell default renders exactly what it rendered before the flag existed.

const downloaderShellImage = "docker.io/curlimages/curl:8.18.0"

const downloaderGoImage = "registry.example.com/llmkube:test-downloader"

func shellOptions() storageDownloaderOptions {
	return storageDownloaderOptions{mode: ModelDownloaderShell}
}

func goOptions(prefetchStager bool) storageDownloaderOptions {
	return storageDownloaderOptions{mode: ModelDownloaderGo, image: downloaderGoImage, prefetchStager: prefetchStager}
}

// downloaderFixture is one storage scenario both modes are rendered for.
type downloaderFixture struct {
	name string
	// model and isvc are the inputs; both are cloned per render so a test that
	// mutates one cannot leak into the next.
	model *inferencev1alpha1.Model
	isvc  *inferencev1alpha1.InferenceService
	// prefetched renders the read-only config a pod gets when its Model was
	// already staged, instead of the storage builder.
	prefetched bool
	staged     []string
	useCache   bool
	cacheMode  string
	caCert     string
	fsGroup    int64
	prep       string
	roots      []string
	hfEndpoint string
}

func (fx downloaderFixture) cache() effectiveModelCache {
	return resolveEffectiveModelCache(fx.isvc, fx.model)
}

func (fx downloaderFixture) cacheModeOrShared() string {
	if fx.cacheMode == "" {
		return ModelCacheModeShared
	}
	return fx.cacheMode
}

// render builds the storage config for this fixture in one downloader mode.
func (fx downloaderFixture) render(opts storageDownloaderOptions) modelStorageConfig {
	model := fx.model.DeepCopy()
	isvc := (*inferencev1alpha1.InferenceService)(nil)
	if fx.isvc != nil {
		isvc = fx.isvc.DeepCopy()
	}
	prep := fx.prep
	if prep == "" {
		prep = ModelCachePrepAlways
	}
	if fx.prefetched {
		return buildPrefetchedStorageConfigFor(model, isvc, fx.cache(), fx.cacheModeOrShared(),
			downloaderShellImage, fx.staged, false, opts)
	}
	return buildStorageConfig(model, isvc, fx.cache(), model.Namespace, fx.useCache, fx.cacheModeOrShared(),
		fx.caCert, downloaderShellImage, fx.fsGroup, prep, DefaultInitContainerUser, fx.roots, fx.hfEndpoint, opts)
}

// downloaderModel is a named Model with a cache key already resolved, so the
// cache paths are stable across renders.
func downloaderModel(name, source string, files ...string) *inferencev1alpha1.Model {
	m := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       inferencev1alpha1.ModelSpec{Source: source, Files: files},
	}
	m.Status.CacheKey = "deadbeefdeadbeef"
	return m
}

// downloaderFixtures is the matrix both modes are checked against: every branch
// of the storage dispatch that emits an init container.
func downloaderFixtures() []downloaderFixture {
	sha := strings.Repeat("A", 64)
	multi := downloaderModel("multi", "https://example.com/repo/", "config.json", "shards/model.safetensors")
	multi.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"shards/model.safetensors": inferencev1alpha1.SHA256Digest(sha),
	}
	multi.Spec.DownloadConcurrency = 3
	multi.Spec.DownloadMaxInFlightSize = "64Ki"
	multi.Spec.RefreshPolicy = RefreshPolicyOnChange

	mixed := downloaderModel("mixed", "", "https://example.com/a.bin", "s3://bucket/b.bin")

	pvc := downloaderModel("pvc", "pvc://weights/cache/model.gguf")
	pvc.Spec.SHA256 = sha

	local := downloaderModel("local", "/data/models/model.gguf")

	invalid := downloaderModel("invalid", "pvc://weights/cache/model.gguf", "https://example.com/x.bin")

	stale := downloaderModel("stale", "https://example.com/repo/", "*.safetensors")

	oci := downloaderModel("oci", "oci://registry.example.com/models/test:v1")
	ociInvalid := downloaderModel("oci-invalid", "oci://not a valid reference")

	cachedSingle := downloaderModel("cached-single", "https://example.com/models/model-1.gguf")
	cachedSingle.Spec.SHA256 = sha

	prefetchModel := downloaderModel("prefetched", "https://example.com/repo/", "config.json", "model.safetensors")

	return []downloaderFixture{
		{name: "single-file-http-cached", model: cachedSingle, useCache: true},
		{name: "single-file-http-cached-ca", model: cachedSingle, useCache: true, caCert: "llmkube-ca"},
		{name: "multi-file-cached", model: multi, useCache: true},
		{name: "multi-file-mixed-sources", model: mixed, useCache: true},
		{name: "single-file-emptydir", model: cachedSingle, useCache: false},
		{name: "multi-file-emptydir", model: multi, useCache: false},
		{name: "pvc-verify", model: pvc, useCache: true},
		{name: "oci-image-volume", model: oci, useCache: true},
		{name: "oci-invalid-source", model: ociInvalid, useCache: true},
		{name: "local-cached", model: local, useCache: true, roots: []string{"/data/models"}},
		{name: "local-not-allowed", model: local, useCache: true},
		{name: "invalid-file-set", model: invalid, useCache: true},
		{name: "stale-staged-files", model: stale, useCache: true},
		{name: "prefetched-read-only", model: prefetchModel, useCache: true, prefetched: true,
			staged: []string{"config.json", "model.safetensors"}},
	}
}

// TestModelDownloader_ShellDefaultUnchanged pins that no input renders a
// different pod in shell mode than it did before the flag existed.
func TestModelDownloader_ShellDefaultUnchanged(t *testing.T) {
	for _, fx := range downloaderFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			want := fx.render(shellOptions())
			for _, opts := range []storageDownloaderOptions{
				{},
				{mode: ModelDownloaderShell},
				{mode: ModelDownloaderShell, image: "ignored:1"},
			} {
				if got := fx.render(opts); !reflect.DeepEqual(got, want) {
					t.Fatalf("mode %q rendered a different config than the shell default:\ngot  %#v\nwant %#v", opts.mode, got, want)
				}
			}
			// The long-form entry point every existing caller uses must render the
			// same thing, so a test literal or an embedding that constructs a
			// reconciler by hand keeps the shell path.
			model := fx.model.DeepCopy()
			if fx.prefetched {
				got := buildPrefetchedStorageConfig(model, fx.isvc, fx.cache(), fx.cacheModeOrShared(),
					downloaderShellImage, fx.staged, false)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("buildPrefetchedStorageConfig diverged from the dispatch:\ngot  %#v\nwant %#v", got, want)
				}
				return
			}
			prep := fx.prep
			if prep == "" {
				prep = ModelCachePrepAlways
			}
			got := buildModelStorageConfig(model, fx.isvc, fx.cache(), model.Namespace, fx.useCache,
				fx.cacheModeOrShared(), fx.caCert, downloaderShellImage, fx.fsGroup, prep,
				DefaultInitContainerUser, fx.roots, fx.hfEndpoint)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("buildModelStorageConfig diverged from the dispatch:\ngot  %#v\nwant %#v", got, want)
			}
		})
	}
}

// shellSnapshot is the part of a rendered storage config that decides what the
// pod does. TestModelDownloader_ShellRenderMatchesBase pins a digest of it per
// input, so a change to the shell render fails a test instead of shipping a
// different pod.
type shellSnapshot struct {
	ModelPath  string
	StagedDir  string
	ReadsCache bool
	Volumes    []corev1.Volume
	Mounts     []corev1.VolumeMount
	Inits      []corev1.Container
	Job        any
}

func snapshotOf(cfg modelStorageConfig) shellSnapshot {
	return shellSnapshot{
		ModelPath:  cfg.modelPath,
		StagedDir:  cfg.stagedDir,
		ReadsCache: cfg.readsPrefetchedCache,
		Volumes:    cfg.volumes,
		Mounts:     cfg.volumeMounts,
		Inits:      cfg.initContainers,
	}
}

func snapshotDigest(t *testing.T, s shellSnapshot) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestModelDownloader_ShellRenderMatchesBase pins one digest per shell input,
// each recorded from upstream/main before --model-downloader existed. It is the
// test that bites when shell output moves: the digests cover the volume names,
// mounts, model paths, and every container field of the fourteen storage
// fixtures plus the prefetch Job and the three OCI publish Jobs.
func TestModelDownloader_ShellRenderMatchesBase(t *testing.T) {
	want := map[string]string{
		"single-file-http-cached":     "7de95871c380e8829218bd05070c6bdd5d56e2e30042047e659492b213920293",
		"single-file-http-cached-ca":  "74a1c0a02b4c09ec57df4219ed072cad328846a7dc141a0c76a8725d2342bb39",
		"multi-file-cached":           "1ab2782dfd8f944af3f0b7440c3c8e1f96e3e0f0849f888fba28d3b6304eeb66",
		"multi-file-mixed-sources":    "13dd10451880ee3e1134947549b825210e9836194f2ac0a9ef88e6e73fb62288",
		"single-file-emptydir":        "9e7257390e48865048895c3a58a36db84a5404ed3f1485101d3d303ed86b4d33",
		"multi-file-emptydir":         "fb89b3b1919c2aedbf6685680a28b084eda678f672d52823cdc285335a5f0d44",
		"pvc-verify":                  "1f21c2635097de2e328e4ae9bda83efc6950dab039f37f6000ed22d2af0bc4af",
		"oci-image-volume":            "30d694f5e3235e435521870fb7ec86c842f08e3f049ebadacc00d8b3dbb7b5bd",
		"oci-invalid-source":          "a373fd1b30c2bf0ac56b4c6c16755796911373534eecfcd7f72d52c03522dc71",
		"local-cached":                "a543fd96d9f2e3601c400b2a24fa025172e52f430061492a9d75f5e45c478d27",
		"local-not-allowed":           "3075386dbf333d0d0ecb131926b6930f0b95fc1fceeac279daf6ab90c6b87b38",
		"invalid-file-set":            "8c88324ee7282fb789229685aa23282b162f31aa1b6376ef2857804e3a7f9ecb",
		"stale-staged-files":          "910c69d225fa53af8636e54e108593eb07ea08cd609234bbc921e62d5de928c0",
		"prefetched-read-only":        "f1a8537eabadf7593cc40fad66387e38e24ff1bd2c2dd3748a140abd294b8c14",
		"prefetch-job":                "6f12cbbd58e20ec302adf59b491dbbb338dee48520f995fc275d8d2fc441c6a6",
		"oci-publish-multi":           "595a87c89c46b675072b54f6554b3f8077c13004affde183fd76dce5ec3a47f6",
		"oci-publish-invalid-fileset": "3c9102758adcc32747a45bd933164c45c0ac769d695d5bc87d43455aa1bdd542",
		"oci-publish-local":           "750e153831258a83ff062beb483d8e7d93f972e723d5c72dc1839aacc6d9382f",
	}

	fixtures := downloaderFixtures()
	got := map[string]shellSnapshot{}
	for _, fx := range fixtures {
		got[fx.name] = snapshotOf(fx.render(shellOptions()))
	}

	r := &ModelReconciler{InitContainerImage: downloaderShellImage, ModelCachePrep: ModelCachePrepAlways,
		ModelCacheMode: ModelCacheModeShared}
	job, err := r.buildPrefetchJob(context.Background(), fixtures[0].model.DeepCopy(), ModelCachePVCName, "fp")
	if err != nil {
		t.Fatalf("buildPrefetchJob: %v", err)
	}
	got["prefetch-job"] = shellSnapshot{Job: job.Spec}

	pr := &ModelReconciler{InitContainerImage: downloaderShellImage,
		OCIPublisherImage: "registry.example.com/llmkube:publisher",
		ModelCachePrep:    ModelCachePrepAlways, ModelCacheMode: ModelCacheModeShared}
	for _, o := range []struct {
		name  string
		model *inferencev1alpha1.Model
	}{
		{"oci-publish-multi", fixtures[2].model},
		{"oci-publish-invalid-fileset", fixtures[11].model},
		{"oci-publish-local", fixtures[9].model},
	} {
		m := o.model.DeepCopy()
		m.Spec.PrefetchOCI = &inferencev1alpha1.OCIPrefetchSpec{EphemeralStorage: "2Gi",
			Image: "registry.example.com/models/test:v1"}
		pjob, _, err := pr.buildOCIPrefetchJob(context.Background(), m, "fp")
		if err != nil {
			t.Fatalf("%s: %v", o.name, err)
		}
		got[o.name] = shellSnapshot{Job: pjob.Spec}
	}

	for name, wantDigest := range want {
		s, ok := got[name]
		if !ok {
			t.Errorf("%s: no render was produced", name)
			continue
		}
		if d := snapshotDigest(t, s); d != wantDigest {
			b, _ := json.MarshalIndent(s, "", "  ")
			t.Errorf("%s no longer renders what base rendered (digest %s, want %s):\n%s",
				name, d, wantDigest, b)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: rendered but has no pinned digest", name)
		}
	}
}

// TestModelDownloader_GoModeShapeMatchesShell checks that the two modes build
// the same pod: identical volumes, serving mounts and model paths, so a cache
// either mode writes is readable by the other and only the containers differ.
func TestModelDownloader_GoModeShapeMatchesShell(t *testing.T) {
	for _, fx := range downloaderFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			shell := fx.render(shellOptions())
			goCfg := fx.render(goOptions(false))
			if goCfg.modelPath != shell.modelPath {
				t.Errorf("modelPath = %q, want %q", goCfg.modelPath, shell.modelPath)
			}
			if goCfg.stagedDir != shell.stagedDir {
				t.Errorf("stagedDir = %q, want %q", goCfg.stagedDir, shell.stagedDir)
			}
			if !reflect.DeepEqual(goCfg.volumes, shell.volumes) {
				t.Errorf("volumes differ:\ngo   %#v\nwant %#v", goCfg.volumes, shell.volumes)
			}
			if !reflect.DeepEqual(goCfg.volumeMounts, shell.volumeMounts) {
				t.Errorf("volumeMounts differ:\ngo   %#v\nwant %#v", goCfg.volumeMounts, shell.volumeMounts)
			}
			if goCfg.readsPrefetchedCache != shell.readsPrefetchedCache {
				t.Errorf("readsPrefetchedCache = %v, want %v", goCfg.readsPrefetchedCache, shell.readsPrefetchedCache)
			}
			shellByName := map[string]corev1.Container{}
			for _, c := range shell.initContainers {
				shellByName[c.Name] = c
			}
			for _, c := range goCfg.initContainers {
				sc, ok := shellByName[c.Name]
				if !ok {
					t.Fatalf("Go mode added container %q the shell path does not have", c.Name)
				}
				if !reflect.DeepEqual(c.VolumeMounts, sc.VolumeMounts) {
					t.Errorf("%s mounts differ:\ngo   %#v\nwant %#v", c.Name, c.VolumeMounts, sc.VolumeMounts)
				}
				// The transfer diagnosis reads the container's termination
				// message, and the fetch binary never writes the default one.
				if c.TerminationMessagePolicy != sc.TerminationMessagePolicy {
					t.Errorf("%s TerminationMessagePolicy = %q, want the shell's %q",
						c.Name, c.TerminationMessagePolicy, sc.TerminationMessagePolicy)
				}
			}
		})
	}
}

// planOf returns the plan a Go-mode container carries.
func planOf(t *testing.T, c corev1.Container) modelfetch.Plan {
	t.Helper()
	plan := fetchPlan(c)
	if plan == nil {
		t.Fatalf("container %q carries no plan: %#v", c.Name, c.Args)
	}
	return *plan
}

// containerNamed returns the named init container or fails.
func containerNamed(t *testing.T, cfg modelStorageConfig, name string) corev1.Container {
	t.Helper()
	for _, c := range cfg.initContainers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %q init container; have %v", name, containerNames(cfg.initContainers))
	return corev1.Container{}
}

// checkFetchContainer asserts the shape every Go-mode container has: the
// downloader image, the fetch binary, a plan argument, no internal state in the
// environment, and a hardened security context.
func checkFetchContainer(t *testing.T, c corev1.Container) {
	t.Helper()
	if c.Image != downloaderGoImage {
		t.Errorf("%s Image = %q, want the downloader image %q", c.Name, c.Image, downloaderGoImage)
	}
	if len(c.Command) != 2 || c.Command[0] != "/manager" || c.Command[1] != "fetch" {
		t.Errorf("%s Command = %q, want [/manager fetch]", c.Name, c.Command)
	}
	if len(c.Args) != 2 || c.Args[0] != "--plan" {
		t.Errorf("%s Args = %q, want [--plan <json>]", c.Name, c.Args)
	}
	// The transfer diagnosis reads the termination message; /manager fetch never
	// writes the default one, so the kubelet must fall back to the log.
	if c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
		t.Errorf("%s TerminationMessagePolicy = %q, want FallbackToLogsOnError", c.Name, c.TerminationMessagePolicy)
	}
	// No internal state travels in the environment: a source Secret reaches the
	// container through EnvFrom for credentials only.
	for _, env := range c.Env {
		switch env.Name {
		case "CACHE_DIR", "MODEL_PATH", "MODEL_SOURCE", "MODEL_FILES", "MODEL_SHA256",
			"MODEL_FILE_SHA256", "MODEL_DOWNLOAD_CONCURRENCY", "MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES",
			"MODEL_DOWNLOADS", "LLMKUBE_PREFETCH_STAGER":
			t.Errorf("%s emits internal state env %s=%q", c.Name, env.Name, env.Value)
		}
	}
	if c.Name == "model-cache-prep" {
		// The prep keeps the root-run context that lets it chown.
		if c.SecurityContext == nil || c.SecurityContext.RunAsUser == nil || *c.SecurityContext.RunAsUser != 0 {
			t.Errorf("model-cache-prep is not running as root: %#v", c.SecurityContext)
		}
		return
	}
	if c.SecurityContext == nil || c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Errorf("%s does not set ReadOnlyRootFilesystem", c.Name)
	}
	if c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Errorf("%s allows privilege escalation", c.Name)
	}
}

// TestModelDownloader_GoModeContainersAndPlans renders every branch in Go mode
// and checks the container shape and the plan each one carries.
func TestModelDownloader_GoModeContainersAndPlans(t *testing.T) {
	for _, fx := range downloaderFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			for _, c := range fx.render(goOptions(false)).initContainers {
				checkFetchContainer(t, c)
			}
		})
	}
	t.Run("a cached multi-file model", checkGoMultiFilePlan)
	t.Run("a cached single-file model stages at its model path", checkGoSingleFilePlan)
	t.Run("every rendered plan validates", checkPlansValidate)
	t.Run("credentials still arrive through EnvFrom", checkGoEnvFrom)
	t.Run("a custom CA is mounted, not concatenated", checkGoCA)
	t.Run("a prefetched pod verifies instead of downloading", checkGoPrefetched)
	t.Run("a pinned single-file prefetch verifies the digest", checkGoPinnedPrefetch)
	t.Run("a pvc:// model verifies in place", checkGoPVC)
	t.Run("a fail-closed source prints the shell's line", checkGoFailClosed)
	t.Run("stale staged files name the Model without a shell", checkGoStale)
	t.Run("a local source without a cache refuses like the shell", checkGoLocalUncached)
	t.Run("the draft model gets its own container and a valid plan", checkGoDraft)
}

// checkGoSingleFilePlan pins the plan of the most common staging path: one
// file, cached. Its destination is the model path the pod mounts, not a name
// the plan invents.
func checkGoSingleFilePlan(t *testing.T) {
	fx := downloaderFixtures()[0] // single-file-http-cached
	cfg := fx.render(goOptions(false))
	plan := planOf(t, containerNamed(t, cfg, "model-downloader"))
	if plan.DestPath != cfg.modelPath {
		t.Errorf("DestPath = %q, want the model path %q", plan.DestPath, cfg.modelPath)
	}
	if plan.CacheDir != "/models/deadbeefdeadbeef" {
		t.Errorf("CacheDir = %q", plan.CacheDir)
	}
	if plan.Source != "https://example.com/models/model-1.gguf" {
		t.Errorf("Source = %q", plan.Source)
	}
}

// checkPlansValidate runs every rendered plan through the consumer's own
// validation, which is what catches a plan the engine would refuse, such as an
// s3 auth carrying a URL that is not an s3:// object.
func checkPlansValidate(t *testing.T) {
	for _, fx := range downloaderFixtures() {
		for _, c := range fx.render(goOptions(false)).initContainers {
			plan := fetchPlan(c)
			if plan == nil {
				continue
			}
			if err := plan.Validate(); err != nil {
				t.Errorf("%s/%s: %v", fx.name, c.Name, err)
			}
		}
	}
	model := downloaderFixtures()[0].model
	r := &ModelReconciler{ModelDownloader: ModelDownloaderGo, ModelDownloaderImage: downloaderGoImage,
		ModelCachePrep: ModelCachePrepAlways, ModelCacheMode: ModelCacheModeShared}
	job, err := r.buildPrefetchJob(context.Background(), model, ModelCachePVCName, "fp")
	if err != nil {
		t.Fatalf("buildPrefetchJob: %v", err)
	}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		plan := fetchPlan(c)
		if plan == nil {
			continue
		}
		if err := plan.Validate(); err != nil {
			t.Errorf("prefetch/%s: %v", c.Name, err)
		}
	}
}

// TestModelDownloader_MixedS3PlanMatchesTheShell pins the per-file URL of a
// mixed s3 set, and executes the plan. The shell trims the base's trailing
// slash and lowercases the scheme; S3 treats a doubled slash as a different
// key, so a URL that differs here is a 404 in Go mode only.
func TestModelDownloader_MixedS3PlanMatchesTheShell(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Length", "4")
		_, _ = w.Write([]byte("data"))
	}))
	defer origin.Close()
	t.Setenv("AWS_ENDPOINT_URL", origin.URL)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE0000000")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secretaccesskeyvalue0000000000000")

	// One file from a base with a trailing slash, one with its own source whose
	// scheme is spelled in upper case. Admission accepts both.
	model := downloaderModel("s3mixed", "s3://bucket/models/", "a.gguf", "S3://bucket/other/c.gguf")
	fx := downloaderFixture{name: "s3mixed", model: model, useCache: true}
	cfg := fx.render(goOptions(false))
	plan := planOf(t, containerNamed(t, cfg, "model-downloader"))
	if err := plan.Validate(); err != nil {
		t.Fatalf("the rendered plan does not validate: %v", err)
	}
	for _, f := range plan.Files {
		if f.Auth != modelfetch.AuthS3 {
			t.Errorf("%s Auth = %q, want %q", f.Path, f.Auth, modelfetch.AuthS3)
		}
		if !strings.HasPrefix(f.URL, "s3://") {
			t.Errorf("%s URL = %q, want a lowercase s3:// object", f.Path, f.URL)
		}
		if strings.Contains(strings.TrimPrefix(f.URL, "s3://"), "//") {
			t.Errorf("%s URL = %q has a doubled slash", f.Path, f.URL)
		}
	}

	dir := t.TempDir()
	executable := rewritePlanRoot(t, containerNamed(t, cfg, "model-downloader").Args[1], "/models", dir)
	if err := runPlan(context.Background(), executable); err != nil {
		t.Fatalf("the rendered plan failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := map[string]bool{"/bucket/models/a.gguf": false, "/bucket/other/c.gguf": false}
	for _, p := range paths {
		if _, ok := want[p]; ok {
			want[p] = true
		}
	}
	for p, seen := range want {
		if !seen {
			t.Errorf("the plan never requested %s; requested %v", p, paths)
		}
	}
}

// TestModelDownloader_ServingStorageUsesTheMode pins the wiring at the one
// place a serving pod gets its storage. A reconciler with the flag set must
// render Go containers for the target and for the draft, and a shell reconciler
// must render the shell ones; a serving path that ignores the flag would leave
// every pod on the shell downloader with nothing else failing.
func TestModelDownloader_ServingStorageUsesTheMode(t *testing.T) {
	stage := true
	isvc := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec:       inferencev1alpha1.InferenceServiceSpec{StageModel: &stage},
	}
	model := downloaderModel("served", "https://example.com/models/m.gguf")
	draft := downloaderModel("draft-model", "https://example.com/models/d.gguf")
	cache := resolveEffectiveModelCache(isvc, model)

	for _, tc := range []struct {
		mode string
		goOn bool
	}{
		{ModelDownloaderGo, true},
		{ModelDownloaderShell, false},
		{"", false},
	} {
		t.Run("mode="+tc.mode, func(t *testing.T) {
			r := &InferenceServiceReconciler{
				ModelDownloader: tc.mode, ModelDownloaderImage: downloaderGoImage,
				InitContainerImage: downloaderShellImage, ModelCacheMode: ModelCacheModeShared,
			}
			cfg, modelPath, draftPath, optIn := r.servingStorage(isvc, cache, model, draft,
				&GenericBackend{}, "", "", false)
			// Generic does not need a model init container, so a service that sets
			// stageModel opts in and gets one anyway.
			if !optIn {
				t.Fatal("the service did not opt in to operator staging")
			}
			if modelPath == "" || draftPath == "" {
				t.Fatalf("modelPath/draftPath = %q/%q", modelPath, draftPath)
			}
			var draftSeen bool
			for _, c := range cfg.initContainers {
				if strings.HasPrefix(c.Name, draftResourcePrefix) {
					draftSeen = true
				}
				if tc.goOn {
					checkFetchContainer(t, c)
					continue
				}
				if c.Image != downloaderShellImage {
					t.Errorf("%s Image = %q, want the shell image %q", c.Name, c.Image, downloaderShellImage)
				}
			}
			if !draftSeen {
				t.Errorf("the draft contributed no container: %v", containerNames(cfg.initContainers))
			}
		})
	}

	// The prefetched consumer is a second place a serving pod gets its storage,
	// and it takes a different call. A go-mode service in front of a prefetched
	// claim must verify with the operator image too, or the one pod that cannot
	// pull the curl mirror is the one an air-gapped cluster opted in to avoid.
	t.Run("a prefetched consumer verifies with the mode", func(t *testing.T) {
		prefetched := isvc.DeepCopy()
		prefetched.Spec.ModelCache = &inferencev1alpha1.ModelCacheSpec{ClaimName: "weights", Prefetch: true}
		m := downloaderModel("prefetched-served", "https://example.com/models/pm.gguf")
		m.Status.Prefetch = []inferencev1alpha1.PrefetchStatus{{
			ClaimName:          "weights",
			Phase:              inferencev1alpha1.PrefetchPhaseSucceeded,
			ObservedGeneration: m.Generation,
			CacheKey:           "deadbeefdeadbeef",
			Files:              []string{"pm.gguf"},
			JobName:            "prefetched-served",
		}}
		cache := resolveEffectiveModelCache(prefetched, m)
		r := &InferenceServiceReconciler{ModelDownloader: ModelDownloaderGo,
			ModelDownloaderImage: downloaderGoImage, InitContainerImage: downloaderShellImage,
			ModelCacheMode: ModelCacheModeShared, ModelCachePath: "/models"}
		cfg, modelPath, _, _ := r.servingStorage(prefetched, cache, m, nil, &GenericBackend{}, "", "", false)
		if modelPath == "" {
			t.Fatal("the prefetched consumer got no model path")
		}
		checkFetchContainer(t, containerNamed(t, cfg, "model-verify"))
	})
}

func checkGoMultiFilePlan(t *testing.T) {
	fx := downloaderFixtures()[2] // multi-file-cached
	cfg := fx.render(goOptions(false))
	d := containerNamed(t, cfg, "model-downloader")
	plan := planOf(t, d)
	if plan.SourceKind != modelfetch.SourceKindHTTP {
		t.Errorf("SourceKind = %q", plan.SourceKind)
	}
	if plan.CacheDir != "/models/deadbeefdeadbeef" {
		t.Errorf("CacheDir = %q", plan.CacheDir)
	}
	if !plan.UseCache {
		t.Error("UseCache is false for a cache-backed pod")
	}
	if plan.RefreshPolicy != RefreshPolicyOnChange {
		t.Errorf("RefreshPolicy = %q", plan.RefreshPolicy)
	}
	if plan.Concurrency != 3 || plan.MaxInFlightBytes != 64*1024 {
		t.Errorf("concurrency = %d/%d, want 3/65536", plan.Concurrency, plan.MaxInFlightBytes)
	}
	if len(plan.Files) != 2 {
		t.Fatalf("Files = %#v", plan.Files)
	}
	if plan.Files[0].Path != "config.json" || plan.Files[0].URL != "" || plan.Files[0].Auth != modelfetch.AuthPlain {
		t.Errorf("file 0 = %#v, want a base-joined plain file", plan.Files[0])
	}
	if !plan.HasFileSHA256 || plan.Files[1].SHA256 != strings.Repeat("a", 64) {
		t.Errorf("digest gates not carried: %#v", plan.Files)
	}
	if d.EnvFrom != nil {
		t.Errorf("EnvFrom = %#v, want none for a Model without a sourceSecretRef", d.EnvFrom)
	}
}

func checkGoEnvFrom(t *testing.T) {
	m := downloaderModel("secret", "https://example.com/models/m.gguf")
	m.Spec.SourceSecretRef = &corev1.LocalObjectReference{Name: "source-creds"}
	fx := downloaderFixture{name: "secret", model: m, useCache: true}
	d := containerNamed(t, fx.render(goOptions(false)), "model-downloader")
	if len(d.EnvFrom) != 1 || d.EnvFrom[0].SecretRef == nil || d.EnvFrom[0].SecretRef.Name != "source-creds" {
		t.Fatalf("EnvFrom = %#v", d.EnvFrom)
	}
	if strings.Contains(renderPlanArg(planOf(t, d)), "source-creds") {
		t.Errorf("the plan names the Secret: %s", renderPlanArg(planOf(t, d)))
	}
}

func checkGoCA(t *testing.T) {
	fx := downloaderFixtures()[1] // single-file-http-cached-ca
	d := containerNamed(t, fx.render(goOptions(false)), "model-downloader")
	if plan := planOf(t, d); plan.CADirectory != "/custom-certs" {
		t.Errorf("CADirectory = %q", plan.CADirectory)
	}
	var found bool
	for _, m := range d.VolumeMounts {
		if m.Name == "custom-ca-cert" && m.MountPath == "/custom-certs" && m.ReadOnly {
			found = true
		}
	}
	if !found {
		t.Errorf("the Go downloader does not mount the CA ConfigMap: %#v", d.VolumeMounts)
	}

	// A multi-file set is a separate plan, so it has to carry the directory
	// too; a private CA behind a file list would otherwise fail TLS in Go mode
	// only.
	m := downloaderModel("multi-ca", "https://example.com/repo/", "config.json", "m.safetensors")
	multi := downloaderFixture{name: "multi-ca", model: m, useCache: true, caCert: "llmkube-ca"}
	md := containerNamed(t, multi.render(goOptions(false)), "model-downloader")
	if plan := planOf(t, md); plan.CADirectory != "/custom-certs" {
		t.Errorf("multi-file CADirectory = %q", plan.CADirectory)
	}
	var multiMounted bool
	for _, m := range md.VolumeMounts {
		if m.Name == "custom-ca-cert" && m.MountPath == "/custom-certs" && m.ReadOnly {
			multiMounted = true
		}
	}
	if !multiMounted {
		t.Errorf("the multi-file Go downloader does not mount the CA ConfigMap: %#v", md.VolumeMounts)
	}
}

// TestModelDownloader_HFPlansCarryTheToken pins the two places the controller
// chooses HF handling: the plan's source kind, which picks the fetch strategy,
// and each file's auth. A private repo whose plan says plain sends no bearer
// token and gets a 401 that the shell, which exports HF_TOKEN, never sees.
func TestModelDownloader_HFPlansCarryTheToken(t *testing.T) {
	t.Run("single file", func(t *testing.T) {
		m := downloaderModel("hf-single", "hf://org/repo")
		fx := downloaderFixture{name: "hf-single", model: m, useCache: true}
		plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
		if plan.SourceKind != modelfetch.SourceKindHF {
			t.Errorf("SourceKind = %q, want %q", plan.SourceKind, modelfetch.SourceKindHF)
		}
		if plan.Source != "hf://org/repo" {
			t.Errorf("Source = %q", plan.Source)
		}
	})

	t.Run("a file list", func(t *testing.T) {
		m := downloaderModel("hf-multi", "hf://org/repo", "config.json", "model.safetensors")
		fx := downloaderFixture{name: "hf-multi", model: m, useCache: true}
		plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
		if len(plan.Files) != 2 {
			t.Fatalf("Files = %#v", plan.Files)
		}
		// In a file list the token travels per file: the engine normalizes an
		// hf:// base unconditionally and attaches HF_TOKEN from each file's
		// auth, so the plan's source kind is not the token channel here.
		for _, f := range plan.Files {
			if f.Auth != modelfetch.AuthHF {
				t.Errorf("%s Auth = %q, want %q", f.Path, f.Auth, modelfetch.AuthHF)
			}
		}
		if err := plan.Validate(); err != nil {
			t.Errorf("the HF plan does not validate: %v", err)
		}
	})
}

func checkGoPrefetched(t *testing.T) {
	fx := downloaderFixtures()[13] // prefetched-read-only
	plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-verify"))
	if plan.Mode != modelfetch.ModeVerifyPrefetch {
		t.Errorf("Mode = %q", plan.Mode)
	}
	if len(plan.Files) != 2 || plan.Files[0].Path != "config.json" {
		t.Errorf("Files = %#v", plan.Files)
	}
	if plan.ModelName != "prefetched" {
		t.Errorf("ModelName = %q", plan.ModelName)
	}
	if plan.CacheDir != "/models/deadbeefdeadbeef" {
		t.Errorf("CacheDir = %q", plan.CacheDir)
	}
}

func checkGoPinnedPrefetch(t *testing.T) {
	m := downloaderModel("pinned", "https://example.com/models/m.gguf")
	m.Spec.SHA256 = strings.Repeat("B", 64)
	fx := downloaderFixture{name: "pinned", model: m, useCache: true, prefetched: true, staged: []string{"m.gguf"}}
	plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-verify"))
	if plan.SHA256 != strings.Repeat("b", 64) {
		t.Errorf("SHA256 = %q, want the lowercase pin", plan.SHA256)
	}
	if plan.DestPath != plan.CacheDir+"/m.gguf" {
		t.Errorf("DestPath = %q for CacheDir %q", plan.DestPath, plan.CacheDir)
	}
}

func checkGoPVC(t *testing.T) {
	fx := downloaderFixtures()[6] // pvc-verify
	plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
	if plan.Mode != modelfetch.ModeVerifyPVC {
		t.Errorf("Mode = %q", plan.Mode)
	}
	if plan.DestPath != "/model-source/cache/model.gguf" {
		t.Errorf("DestPath = %q", plan.DestPath)
	}
	if plan.SHA256 != strings.Repeat("a", 64) {
		t.Errorf("SHA256 = %q", plan.SHA256)
	}
}

func checkGoFailClosed(t *testing.T) {
	for _, tc := range []struct {
		fixture int
		want    string
	}{
		{10, msgSourceNotAllowed},
		{11, msgInvalidFileSet},
		{8, msgInvalidOCISource},
	} {
		fx := downloaderFixtures()[tc.fixture]
		plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
		if plan.Mode != modelfetch.ModeFail {
			t.Errorf("%s: Mode = %q, want fail", fx.name, plan.Mode)
		}
		if plan.FailMessage != tc.want {
			t.Errorf("%s: FailMessage = %q, want %q", fx.name, plan.FailMessage, tc.want)
		}
	}
}

func checkGoStale(t *testing.T) {
	fx := downloaderFixtures()[12] // stale-staged-files
	plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
	if plan.Mode != modelfetch.ModeFail {
		t.Fatalf("Mode = %q", plan.Mode)
	}
	want := fmt.Sprintf(msgStagedFilesNotCurrent, "stale", "stale")
	if plan.FailMessage != want {
		t.Errorf("FailMessage = %q, want %q", plan.FailMessage, want)
	}
}

func checkGoLocalUncached(t *testing.T) {
	m := downloaderModel("local-empty", "/data/models/model.gguf")
	fx := downloaderFixture{name: "local-empty", model: m, useCache: false, roots: []string{"/data/models"}}
	plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
	if plan.SourceKind != modelfetch.SourceKindLocal || plan.UseCache {
		t.Fatalf("plan = %#v", plan)
	}
	var out bytes.Buffer
	err := modelfetch.Run(context.Background(), []string{"--plan", renderPlanArg(plan)}, modelfetch.WithWriters(&out, &out))
	if err == nil {
		t.Fatal("a local source without a cache must fail")
	}
	if !strings.Contains(out.String(), "Local model source requires model cache to be configured") {
		t.Errorf("message = %q", out.String())
	}
}

func checkGoDraft(t *testing.T) {
	target := downloaderModel("target", "https://example.com/models/target.gguf")
	draft := downloaderModel("draft", "https://example.com/models/draft.gguf")
	cache := resolveEffectiveModelCache(nil, target)
	build := func(m *inferencev1alpha1.Model) modelStorageConfig {
		return buildStorageConfig(m, nil, cache, "default", true, ModelCacheModeShared, "", downloaderShellImage, 0, ModelCachePrepAlways, DefaultInitContainerUser, nil, "", goOptions(false))
	}
	merged, placed := mergeStorageConfigs(build(target), build(draft))
	var drafts []corev1.Container
	for _, c := range merged.initContainers {
		if strings.HasPrefix(c.Name, draftResourcePrefix) {
			drafts = append(drafts, c)
		}
	}
	if len(drafts) == 0 {
		t.Fatalf("the draft contributed no container: %v", containerNames(merged.initContainers))
	}
	for _, c := range drafts {
		if c.Image != downloaderGoImage || len(c.Command) != 2 || c.Command[1] != "fetch" {
			t.Errorf("%s is not a fetch container: %#v", c.Name, c)
		}
		planOf(t, c)
	}
	if placed.modelPath == "" {
		t.Error("the placed draft lost its model path")
	}
}

// TestModelDownloader_GoModePreparedOwnerAndUID pins the uid the prep hands an
// fsGroup-less cache root to: the operator image's own user.
func TestModelDownloader_GoModePreparedOwnerAndUID(t *testing.T) {
	model := downloaderModel("prep", "https://example.com/models/m.gguf")
	runAsUser := int64(1234)
	withUser := &inferencev1alpha1.InferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "default"},
		Spec: inferencev1alpha1.InferenceServiceSpec{
			PodSecurityContext: &corev1.PodSecurityContext{RunAsUser: &runAsUser},
		},
	}
	cases := []struct {
		name     string
		isvc     *inferencev1alpha1.InferenceService
		fsGroup  int64
		wantFS   int64
		wantUser int64
	}{
		{name: "fsGroup enabled", fsGroup: 102, wantFS: 102, wantUser: 0},
		{name: "no fsGroup", fsGroup: 0, wantFS: 0, wantUser: int64(65532)},
		{name: "no fsGroup, service picks a uid", isvc: withUser, fsGroup: 0, wantFS: 0, wantUser: 1234},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := downloaderFixture{name: tc.name, model: model, isvc: tc.isvc, useCache: true, fsGroup: tc.fsGroup}
			plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-cache-prep"))
			if plan.Mode != modelfetch.ModeCachePrep {
				t.Fatalf("Mode = %q", plan.Mode)
			}
			if plan.PrepFSGroup != tc.wantFS || plan.PrepOwnerUID != tc.wantUser {
				t.Errorf("prep = %d:%d, want %d:%d", plan.PrepFSGroup, plan.PrepOwnerUID, tc.wantFS, tc.wantUser)
			}
			if plan.PrepPath != "/models" {
				t.Errorf("PrepPath = %q", plan.PrepPath)
			}
		})
	}

	t.Run("the prep is omitted under --model-cache-prep=never", func(t *testing.T) {
		fx := downloaderFixture{name: "never", model: model, useCache: true, prep: ModelCachePrepNever}
		for _, c := range fx.render(goOptions(true)).initContainers {
			if c.Name == "model-cache-prep" {
				t.Fatalf("the prep was rendered under %s", ModelCachePrepNever)
			}
		}
	})

	t.Run("the serving downloader inherits the service's uid and pins none", func(t *testing.T) {
		plain := downloaderFixture{name: "plain", model: model, useCache: true}
		c := containerNamed(t, plain.render(goOptions(false)), "model-downloader")
		if c.SecurityContext.RunAsUser != nil {
			t.Errorf("RunAsUser = %d, want unset so an SCC can assign one", *c.SecurityContext.RunAsUser)
		}
		withCtx := downloaderFixture{name: "with-ctx", model: model, isvc: withUser, useCache: true}
		c = containerNamed(t, withCtx.render(goOptions(false)), "model-downloader")
		if c.SecurityContext.RunAsUser == nil || *c.SecurityContext.RunAsUser != 1234 {
			t.Errorf("RunAsUser = %v, want the service's 1234", c.SecurityContext.RunAsUser)
		}
	})
}

// TestModelDownloader_GoModeEndToEndPlanExecution runs the plan the controller
// rendered, byte for byte, through the fetch engine. The absolute /models paths
// are rewritten into a temporary directory, which is the only change: the plan
// the controller produced is the plan the binary executes.
func TestModelDownloader_GoModeEndToEndPlanExecution(t *testing.T) {
	body := bytes.Repeat([]byte("model-bytes"), 512)
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		_, _ = w.Write(body)
	}))
	defer origin.Close()

	model := downloaderModel("e2e", origin.URL+"/", "config.json", "model.safetensors")
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"model.safetensors": inferencev1alpha1.SHA256Digest(digest),
	}
	fx := downloaderFixture{name: "e2e", model: model, useCache: true}
	cfg := fx.render(goOptions(false))
	rendered := containerNamed(t, cfg, "model-downloader").Args[1]

	dir := t.TempDir()
	plan := rewritePlanRoot(t, rendered, "/models", dir)
	if err := runPlan(context.Background(), plan); err != nil {
		t.Fatalf("the rendered plan failed: %v", err)
	}
	staged := strings.ReplaceAll(cfg.stagedDir, "/models", dir)
	for _, name := range []string{"config.json", "model.safetensors"} {
		got, err := os.ReadFile(filepath.Join(staged, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, body) {
			t.Errorf("%s holds %d bytes, want the %d the origin served", name, len(got), len(body))
		}
	}
	// The pinned file's stamp is what a warm hit reads, so it must land beside it.
	if _, err := os.Stat(filepath.Join(staged, "model.safetensors.sha256")); err != nil {
		t.Errorf("no stamp beside the pinned file: %v", err)
	}

	t.Run("a prefetch Job's plan executes too", func(t *testing.T) {
		r := &ModelReconciler{ModelDownloader: ModelDownloaderGo, ModelDownloaderImage: downloaderGoImage,
			ModelCachePrep: ModelCachePrepAlways, ModelCacheMode: ModelCacheModeShared}
		job, err := r.buildPrefetchJob(context.Background(), model, ModelCachePVCName, "fp")
		if err != nil {
			t.Fatalf("buildPrefetchJob: %v", err)
		}
		rendered := containerNamedFromJob(t, job, "model-downloader").Args[1]
		dir := t.TempDir()
		plan := rewritePlanRoot(t, rendered, "/models", dir)
		if !plan.PrefetchStager {
			t.Fatal("the Job's plan is not a stager plan")
		}
		if err := runPlan(context.Background(), plan); err != nil {
			t.Fatalf("the prefetch plan failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "deadbeefdeadbeef", "model.safetensors")); err != nil {
			t.Errorf("the prefetch job did not stage the file: %v", err)
		}
	})
}

// rewritePlanRoot moves a rendered plan's cache paths under dir and returns the
// decoded plan.
func rewritePlanRoot(t *testing.T, rendered, from, to string) modelfetch.Plan {
	t.Helper()
	plan := *fetchPlan(corev1.Container{Args: []string{"--plan", rendered}})
	plan.CacheDir = strings.ReplaceAll(plan.CacheDir, from, to)
	plan.DestPath = strings.ReplaceAll(plan.DestPath, from, to)
	return plan
}

// runPlan executes one plan through the fetch engine with its output captured.
func runPlan(ctx context.Context, plan modelfetch.Plan) error {
	var out bytes.Buffer
	return modelfetch.Run(ctx, []string{"--plan", renderPlanArg(plan)},
		modelfetch.WithWriters(&out, &out))
}

// containerNamedFromJob returns a prefetch Job's named init container.
func containerNamedFromJob(t *testing.T, job *batchv1.Job, name string) corev1.Container {
	t.Helper()
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the Job has no %q init container: %v", name, containerNames(job.Spec.Template.Spec.InitContainers))
	return corev1.Container{}
}

// TestModelDownloader_PrefetchJobGoMode pins the Job-level fields a Go-mode
// stager needs, including the one #2252 reads back off the pod template.
func TestModelDownloader_PrefetchJobGoMode(t *testing.T) {
	model := downloaderModel("pf", "https://example.com/models/m.gguf")
	build := func(downloader, prep string) *batchv1.Job {
		r := &ModelReconciler{ModelDownloader: downloader, ModelDownloaderImage: downloaderGoImage,
			InitContainerImage: downloaderShellImage, ModelCachePrep: prep, ModelCacheMode: ModelCacheModeShared}
		job, err := r.buildPrefetchJob(context.Background(), model, ModelCachePVCName, "fp")
		if err != nil {
			t.Fatalf("buildPrefetchJob: %v", err)
		}
		return job
	}

	t.Run("a stager is deleted in the foreground", func(t *testing.T) {
		job := build(ModelDownloaderGo, ModelCachePrepAlways)
		if job.Spec.PodReplacementPolicy == nil || *job.Spec.PodReplacementPolicy != "Failed" {
			t.Errorf("PodReplacementPolicy = %v, want Failed", job.Spec.PodReplacementPolicy)
		}
		if !prefetchJobIsStager(job) {
			t.Error("prefetchJobIsStager does not recognize a Go-mode stager, so its deletion would orphan the writer")
		}
	})

	t.Run("the completion container runs the fetch binary", func(t *testing.T) {
		job := build(ModelDownloaderGo, ModelCachePrepAlways)
		if len(job.Spec.Template.Spec.Containers) != 1 {
			t.Fatalf("containers = %v", job.Spec.Template.Spec.Containers)
		}
		done := job.Spec.Template.Spec.Containers[0]
		if done.Name != "prefetch-done" || done.Image != downloaderGoImage {
			t.Errorf("prefetch-done = %#v", done)
		}
		if len(done.Command) != 2 || done.Command[0] != "/manager" || done.Command[1] != "fetch" {
			t.Errorf("prefetch-done Command = %q, want the fetch binary", done.Command)
		}
		plan := planOf(t, done)
		if plan.Mode != modelfetch.ModeDone {
			t.Errorf("prefetch-done Mode = %q", plan.Mode)
		}
	})

	t.Run("nothing runs as root under --model-cache-prep=never", func(t *testing.T) {
		job := build(ModelDownloaderGo, ModelCachePrepNever)
		pod := job.Spec.Template.Spec
		if pod.SecurityContext == nil || pod.SecurityContext.SeccompProfile == nil {
			t.Fatalf("pod security context = %#v", pod.SecurityContext)
		}
		containers := append([]corev1.Container{pod.Containers[0]}, pod.InitContainers...)
		for _, c := range containers {
			sc := c.SecurityContext
			if sc == nil {
				t.Fatalf("%s has no security context", c.Name)
			}
			if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
				t.Errorf("%s does not set runAsNonRoot", c.Name)
			}
			if sc.RunAsUser == nil || *sc.RunAsUser != DefaultGoDownloaderUser {
				t.Errorf("%s runAsUser = %v, want %d", c.Name, sc.RunAsUser, DefaultGoDownloaderUser)
			}
			if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
				t.Errorf("%s root filesystem is writable", c.Name)
			}
		}
	})

	t.Run("the shell Job is unchanged", func(t *testing.T) {
		job := build(ModelDownloaderShell, ModelCachePrepAlways)
		done := job.Spec.Template.Spec.Containers[0]
		if len(done.Command) != 3 || done.Command[0] != "sh" {
			t.Errorf("prefetch-done Command = %q, want the shell echo", done.Command)
		}
		if !prefetchJobIsStager(job) {
			t.Error("a shell stager must still be recognized")
		}
	})
}

// TestModelDownloader_OCIPrefetchUsesGoDownloader pins that the OCI prefetch
// Job stages with the same downloader as any other prefetch Job, so an
// air-gapped Go-mode cluster needs no curl mirror for it either.
func TestModelDownloader_OCIPrefetchUsesGoDownloader(t *testing.T) {
	model := downloaderModel("oci-prefetch", "https://example.com/models/m.gguf")
	model.Spec.PrefetchOCI = &inferencev1alpha1.OCIPrefetchSpec{
		EphemeralStorage: "2Gi",
		Image:            "registry.example.com/models/test:v1",
	}
	r := &ModelReconciler{
		ModelDownloader: ModelDownloaderGo, ModelDownloaderImage: downloaderGoImage,
		InitContainerImage: downloaderShellImage, OCIPublisherImage: "registry.example.com/llmkube:publisher",
		ModelCachePrep: ModelCachePrepAlways, ModelCacheMode: ModelCacheModeShared,
	}
	job, _, err := r.buildOCIPrefetchJob(context.Background(), model, "fp")
	if err != nil {
		t.Fatalf("buildOCIPrefetchJob: %v", err)
	}
	if len(job.Spec.Template.Spec.InitContainers) == 0 {
		t.Fatal("the Job stages nothing")
	}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Image == downloaderShellImage {
			t.Errorf("%s still runs --init-container-image", c.Name)
		}
		if len(c.Command) != 2 || c.Command[1] != "fetch" {
			t.Errorf("%s Command = %q, want the fetch binary", c.Name, c.Command)
		}
		if c.SecurityContext == nil || c.SecurityContext.RunAsUser == nil || *c.SecurityContext.RunAsUser != DefaultGoDownloaderUser {
			t.Errorf("%s runAsUser = %v, want %d", c.Name, c.SecurityContext, DefaultGoDownloaderUser)
		}
		if c.Resources.Limits == nil {
			t.Errorf("%s lost the publication's ephemeral-storage budget", c.Name)
		}
		planOf(t, c)
	}
}

// TestModelDownloader_OCIPrefetchKeepsTheEmptyDirStore pins that the OCI
// publish Job builds its scratch store the way it did before the flag: an
// emptyDir named model-storage, which the publisher mounts, not the
// /model-source fail-closed store the source gates would produce.
func TestModelDownloader_OCIPrefetchKeepsTheEmptyDirStore(t *testing.T) {
	// An explicit file URL beside a pvc:// source fails validateExplicitFileSources,
	// so a Job routed through buildStorageConfig would swap the volume name and
	// leave the publisher mounting a volume that does not exist.
	model := downloaderModel("oci-store", "pvc://weights/cache/model.gguf", "https://example.com/x.bin")
	model.Spec.PrefetchOCI = &inferencev1alpha1.OCIPrefetchSpec{
		EphemeralStorage: "2Gi",
		Image:            "registry.example.com/models/test:v1",
	}
	for _, mode := range []string{ModelDownloaderShell, ModelDownloaderGo} {
		t.Run(mode, func(t *testing.T) {
			r := &ModelReconciler{
				ModelDownloader: mode, ModelDownloaderImage: downloaderGoImage,
				InitContainerImage: downloaderShellImage, OCIPublisherImage: "registry.example.com/llmkube:publisher",
				ModelCachePrep: ModelCachePrepAlways, ModelCacheMode: ModelCacheModeShared,
				CACertConfigMap: "llmkube-ca",
			}
			job, _, err := r.buildOCIPrefetchJob(context.Background(), model, "fp")
			if err != nil {
				t.Fatalf("buildOCIPrefetchJob: %v", err)
			}
			pod := job.Spec.Template.Spec
			var sized bool
			volumes := map[string]struct{}{}
			for _, v := range pod.Volumes {
				volumes[v.Name] = struct{}{}
				if v.Name == "model-storage" && v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil &&
					v.EmptyDir.SizeLimit.String() == "2Gi" {
					sized = true
				}
			}
			if _, ok := volumes["model-source"]; ok {
				t.Error("the publish Job got the fail-closed /model-source store")
			}
			if !sized {
				t.Errorf("the model-storage emptyDir lost its publication budget: %#v", pod.Volumes)
			}
			// Every mount must name a volume the pod declares, or the API server
			// rejects the Job.
			for _, c := range append(append([]corev1.Container{}, pod.Containers...), pod.InitContainers...) {
				for _, m := range c.VolumeMounts {
					if _, ok := volumes[m.Name]; !ok {
						t.Errorf("%s mounts undeclared volume %q", c.Name, m.Name)
					}
				}
			}
			// The storage dispatch stamps every init container it renders, so a
			// failed fetch still reports its cause instead of a bare exit code.
			for _, c := range pod.InitContainers {
				if c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
					t.Errorf("%s TerminationMessagePolicy = %q, want FallbackToLogsOnError",
						c.Name, c.TerminationMessagePolicy)
				}
			}
			if mode == ModelDownloaderGo {
				plan := planOf(t, containerNamedFromJob(t, job, "model-downloader"))
				if plan.PrefetchStager {
					t.Error("a publish Job writes a scratch emptyDir, not a shared claim; it must not read as a stager")
				}
				if plan.UseCache {
					t.Error("the publish store is an emptyDir; the plan must not claim a cache")
				}
			}
		})
	}

	// The shell Job's containers are the ones buildEmptyDirStorageConfig renders
	// for the same inputs: the dispatch added no gate to this path.
	shell := &ModelReconciler{InitContainerImage: downloaderShellImage, OCIPublisherImage: "pub",
		ModelCachePrep: ModelCachePrepAlways, ModelCacheMode: ModelCacheModeShared,
		CACertConfigMap: "llmkube-ca"}
	job, _, err := shell.buildOCIPrefetchJob(context.Background(), model, "fp")
	if err != nil {
		t.Fatalf("buildOCIPrefetchJob: %v", err)
	}
	want := buildEmptyDirStorageConfig(model, nil, effectiveModelCache{}, model.Namespace,
		"llmkube-ca", downloaderShellImage, "")
	if len(job.Spec.Template.Spec.InitContainers) != len(want.initContainers) {
		t.Fatalf("containers = %v, want %d", containerNames(job.Spec.Template.Spec.InitContainers), len(want.initContainers))
	}
	for i, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name != want.initContainers[i].Name || c.Image != want.initContainers[i].Image {
			t.Errorf("container %d = %s/%s, want %s/%s", i, c.Name, c.Image,
				want.initContainers[i].Name, want.initContainers[i].Image)
		}
		if !reflect.DeepEqual(c.VolumeMounts, want.initContainers[i].VolumeMounts) {
			t.Errorf("%s mounts = %#v, want %#v", c.Name, c.VolumeMounts, want.initContainers[i].VolumeMounts)
		}
	}
}

// TestModelDownloader_PrefetchWriteTargetKeepsAStagedCacheDir pins that a plan
// which names no cache directory does not clear one the environment carried. A
// fail or verify plan is not a writer, and its empty CacheDir must not make an
// earlier stager look write-free.
func TestModelDownloader_PrefetchWriteTargetKeepsAStagedCacheDir(t *testing.T) {
	spec := &corev1.PodSpec{
		Volumes: []corev1.Volume{{Name: "model-cache", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "weights"},
		}}},
		InitContainers: []corev1.Container{{
			Name: "model-downloader",
			Env:  []corev1.EnvVar{{Name: "CACHE_DIR", Value: "/models/abc"}},
			Args: []string{"--plan", renderPlanArg(modelfetch.Plan{Mode: modelfetch.ModeFail, FailMessage: "boom"})},
		}},
	}
	claim, cacheDir := prefetchWriteTarget(spec)
	if claim != "weights" || cacheDir != "/models/abc" {
		t.Errorf("claim/cacheDir = %q/%q, want %q/%q", claim, cacheDir, "weights", "/models/abc")
	}
}

// TestModelDownloader_FlagValidationAndTransferDiag pins the startup validation
// and that the transfer diagnosis still classifies what the fetch engine
// reports, including the one spelling only it produces.
func TestModelDownloader_FlagValidationAndTransferDiag(t *testing.T) {
	t.Run("flag validation", func(t *testing.T) {
		cases := []struct {
			mode, image string
			wantImage   string
			wantErr     bool
		}{
			{ModelDownloaderShell, "", "", false},
			{ModelDownloaderShell, "ignored:1", "", false},
			{ModelDownloaderGo, downloaderGoImage, downloaderGoImage, false},
			{ModelDownloaderGo, "", "", true},
			{"", "", "", true},
			{"Go", downloaderGoImage, "", true},
			{"golang", downloaderGoImage, "", true},
		}
		for _, tc := range cases {
			got, err := ModelDownloaderImageFor(tc.mode, tc.image)
			if (err != nil) != tc.wantErr {
				t.Errorf("ModelDownloaderImageFor(%q, %q) error = %v, want error %v", tc.mode, tc.image, err, tc.wantErr)
			}
			if got != tc.wantImage {
				t.Errorf("ModelDownloaderImageFor(%q, %q) = %q, want %q", tc.mode, tc.image, got, tc.wantImage)
			}
		}
		if err := func() error { _, err := ModelDownloaderImageFor("", ""); return err }(); err == nil ||
			!strings.Contains(err.Error(), "--model-downloader") {
			t.Errorf("the error does not name the flag: %v", err)
		}
	})

	t.Run("an untrusted CA is diagnosed", func(t *testing.T) {
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer origin.Close()
		msg := runAndCaptureFailure(t, origin.URL+"/model.gguf")
		failure, ok := matchModelTransferFailure(msg)
		if !ok {
			t.Fatalf("not classified: %q", msg)
		}
		if failure.reason != ReasonModelSourceUntrusted {
			t.Errorf("reason = %q, want %q (%q)", failure.reason, ReasonModelSourceUntrusted, msg)
		}
	})

	t.Run("a TLS handshake timeout is diagnosed", func(t *testing.T) {
		// A handshake that never completes keeps net's own text, which is
		// neither curl's spelling nor the dial timeout's.
		failure, ok := matchModelTransferFailure("ERROR: net/http: TLS handshake timeout")
		if !ok {
			t.Fatal("not classified")
		}
		if failure.reason != ReasonModelSourceUnreachable {
			t.Errorf("reason = %q, want %q", failure.reason, ReasonModelSourceUnreachable)
		}
	})

	t.Run("a dial timeout is diagnosed", func(t *testing.T) {
		_, err := (&net.Dialer{Timeout: time.Nanosecond}).Dial("tcp", "10.255.255.1:81")
		if err == nil {
			t.Skip("the dial did not fail, so there is no timeout message to classify")
		}
		if !strings.Contains(err.Error(), "i/o timeout") {
			t.Skipf("this platform renders the dial timeout as %q", err)
		}
		// The engine wraps a transport failure through TransferError before it
		// prints it, so classify the wrapped form.
		msg := fmt.Sprintf("ERROR: %v", modelfetch.TransferError(err))
		failure, ok := matchModelTransferFailure(msg)
		if !ok {
			t.Fatalf("not classified: %q", msg)
		}
		if failure.reason != ReasonModelSourceUnreachable {
			t.Errorf("reason = %q, want %q (%q)", failure.reason, ReasonModelSourceUnreachable, msg)
		}
	})

	t.Run("a DNS failure is diagnosed", func(t *testing.T) {
		msg := fmt.Sprintf("ERROR: %v", modelfetch.TransferError(
			fmt.Errorf("Get %q: %w", "https://nope.invalid/m.gguf",
				&net.DNSError{Err: "no such host", Name: "nope.invalid", IsNotFound: true})))
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelSourceUnreachable {
			t.Errorf("reason = %q ok = %v, want %q (%q)", failure.reason, ok, ReasonModelSourceUnreachable, msg)
		}
	})
}

// runAndCaptureFailure stages one file from origin through the fetch engine and
// returns the error line it printed.
func runAndCaptureFailure(t *testing.T, source string) string {
	t.Helper()
	model := downloaderModel("fail", source)
	fx := downloaderFixture{name: "fail", model: model, useCache: false}
	plan := planOf(t, containerNamed(t, fx.render(goOptions(false)), "model-downloader"))
	plan.DestPath = filepath.Join(t.TempDir(), "model.gguf")
	plan.UseCache = false
	var out bytes.Buffer
	err := modelfetch.Run(context.Background(), []string{"--plan", renderPlanArg(plan)},
		modelfetch.WithWriters(&out, &out))
	if err == nil {
		t.Fatalf("staging from %s succeeded", source)
	}
	return out.String()
}

// The stager serialization #2250 depends on reads the pod template, not an
// annotation or a Job field: a Go-mode stager must be recognized by the same
// scan a shell-mode one is, and the two modes must block each other.
var _ = Describe("Go-mode stager serialization (#2619)", func() {
	ctx := context.Background()
	const ns = "downloader-go-serialize"
	const claim = "go-cache"

	reconciler := func(mode string) *ModelReconciler {
		r := &ModelReconciler{
			Client:               k8sClient,
			Scheme:               k8sClient.Scheme(),
			InitContainerImage:   downloaderShellImage,
			ModelCacheSize:       "10Gi",
			ModelCacheAccessMode: "ReadWriteMany",
			ModelCacheMode:       ModelCacheModeShared,
			ModelCachePath:       "/models",
		}
		if mode == ModelDownloaderGo {
			r.ModelDownloader = ModelDownloaderGo
			r.ModelDownloaderImage = downloaderGoImage
		}
		return r
	}
	newModel := func(name, source string) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: inferencev1alpha1.ModelSpec{
				Source:     source,
				Prefetch:   true,
				ModelCache: &inferencev1alpha1.ModelCacheSpec{ClaimName: claim},
			},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, m) })
		return m
	}
	prefetch := func(r *ModelReconciler, name string) (*inferencev1alpha1.Model, time.Duration) {
		m := &inferencev1alpha1.Model{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, m)).To(Succeed())
		_, result, err := r.reconcilePrefetch(ctx, m)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, m)).To(Succeed())
		return m, result.RequeueAfter
	}
	jobOf := func(m *inferencev1alpha1.Model) (*batchv1.Job, error) {
		job := &batchv1.Job{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: prefetchJobName(m), Namespace: ns}, job)
		return job, err
	}

	BeforeEach(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))).To(Succeed())
		createCachePVC(ctx, ns, claim)
	})
	AfterEach(func() { collectPrefetchJobs(ctx, ns) })

	It("blocks a shell stager behind a Go stager on the same cache directory", func() {
		const source = "https://example.com/models/go-shared.gguf"
		first := newModel("go-first", source)
		second := newModel("shell-second", source)

		prefetch(reconciler(ModelDownloaderGo), first.Name)
		firstJob, err := jobOf(first)
		Expect(err).NotTo(HaveOccurred())
		Expect(prefetchJobIsStager(firstJob)).To(BeTrue(), "the Go Job must read back as a stager")

		got, requeue := prefetch(reconciler(ModelDownloaderShell), second.Name)
		_, err = jobOf(second)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the shell stager must not start beside a Go stager")
		Expect(requeue).To(Equal(prefetchStagerWait))
		waiting := meta.FindStatusCondition(got.Status.Conditions, ConditionPrefetchWaiting)
		Expect(waiting).NotTo(BeNil())
		Expect(waiting.Message).To(ContainSubstring(`prefetch job "` + firstJob.Name + `"`))
	})

	It("blocks a Go stager behind a Go stager on the same cache directory", func() {
		const source = "https://example.com/models/go-go-shared.gguf"
		first := newModel("go-go-first", source)
		second := newModel("go-go-second", source)

		prefetch(reconciler(ModelDownloaderGo), first.Name)
		firstJob, err := jobOf(first)
		Expect(err).NotTo(HaveOccurred())
		Expect(prefetchJobIsStager(firstJob)).To(BeTrue(), "the Go Job must read back as a stager")

		got, requeue := prefetch(reconciler(ModelDownloaderGo), second.Name)
		_, err = jobOf(second)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the second Go stager must not start")
		Expect(requeue).To(Equal(prefetchStagerWait))
		waiting := meta.FindStatusCondition(got.Status.Conditions, ConditionPrefetchWaiting)
		Expect(waiting).NotTo(BeNil())
		Expect(waiting.Message).To(ContainSubstring(`prefetch job "` + firstJob.Name + `"`))
	})

	It("blocks a Go stager behind a shell stager on the same cache directory", func() {
		const source = "https://example.com/models/shell-shared.gguf"
		first := newModel("shell-first", source)
		second := newModel("go-second", source)

		prefetch(reconciler(ModelDownloaderShell), first.Name)
		firstJob, err := jobOf(first)
		Expect(err).NotTo(HaveOccurred())

		got, requeue := prefetch(reconciler(ModelDownloaderGo), second.Name)
		_, err = jobOf(second)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Go stager must not start beside a shell stager")
		Expect(requeue).To(Equal(prefetchStagerWait))
		waiting := meta.FindStatusCondition(got.Status.Conditions, ConditionPrefetchWaiting)
		Expect(waiting).NotTo(BeNil())
		Expect(waiting.Message).To(ContainSubstring(`prefetch job "` + firstJob.Name + `"`))
	})
})
