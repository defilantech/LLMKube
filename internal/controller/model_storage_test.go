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
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

var _ = Describe("buildModelInitCommand (s3)", func() {
	It("should emit the --aws-sigv4 curl line for s3 source with cache", func() {
		cmd := buildModelInitCommand(false, true, true, false, false, "")
		Expect(cmd).To(ContainSubstring("curl --aws-sigv4"))
		Expect(cmd).To(ContainSubstring("${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}"))
		Expect(cmd).To(ContainSubstring("Downloading model from S3"))
		Expect(cmd).To(ContainSubstring("Model downloaded successfully"))
		Expect(cmd).To(ContainSubstring("Model already cached, skipping download"))
		Expect(cmd).To(ContainSubstring(`-o "$MODEL_PATH.tmp"`))
		Expect(cmd).To(ContainSubstring(`&& mv "$MODEL_PATH.tmp" "$MODEL_PATH"`))
	})

	It("should emit the --aws-sigv4 curl line for s3 source without cache", func() {
		cmd := buildModelInitCommand(false, true, false, false, false, "")
		Expect(cmd).To(ContainSubstring("curl --aws-sigv4"))
		Expect(cmd).To(ContainSubstring("${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}"))
		Expect(cmd).To(ContainSubstring("Downloading model from S3"))
		Expect(cmd).To(ContainSubstring("Model downloaded successfully"))
		Expect(cmd).To(ContainSubstring("Model already exists, skipping download"))
		Expect(cmd).To(ContainSubstring(`-o "$MODEL_PATH.tmp"`))
		Expect(cmd).To(ContainSubstring(`&& mv "$MODEL_PATH.tmp" "$MODEL_PATH"`))
	})

	It("should NOT emit --aws-sigv4 for non-s3 source", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, "")
		Expect(cmd).ToNot(ContainSubstring("aws-sigv4"))
		Expect(cmd).To(ContainSubstring(`download_with_progress "$MODEL_PARTIAL" "$remote_size" curl -f -L -C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE" --no-progress-meter`))
		Expect(cmd).To(ContainSubstring(`&& mv "$MODEL_PARTIAL" "$MODEL_PATH"`))
	})

	// A truncated transfer must never be published at $MODEL_PATH: the guard
	// is a bare existence check, so a non-atomic write would be cached as
	// complete forever (#1428).
	It("should never write the download target directly for any non-OnChange variant", func() {
		for _, tc := range [][3]bool{
			{false, false, true},  // https, cached
			{false, false, false}, // https, uncached
			{false, true, true},   // s3, cached
			{false, true, false},  // s3, uncached
			{true, false, true},   // local, cached
		} {
			cmd := buildModelInitCommand(tc[0], tc[1], tc[2], false, false, "")
			Expect(cmd).ToNot(ContainSubstring(`-o "$MODEL_PATH" `), cmd)
			Expect(cmd).ToNot(ContainSubstring(`cp /host-model/model.gguf "$MODEL_PATH" `), cmd)
		}
	})

	It("should emit the --aws-sigv4 curl line for s3 source with OnChange refresh", func() {
		cmd := buildModelInitCommand(false, true, true, false, false, RefreshPolicyOnChange)
		Expect(cmd).To(ContainSubstring("curl --aws-sigv4"))
		Expect(cmd).To(ContainSubstring("${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}"))
	})
})

// Issue #1435: interrupted transfers leave orphaned .tmp files that nothing
// cleans up. The init command must remove stale .tmp files before starting a
// new download so they do not accumulate on the shared cache PVC. The HTTP
// branches keep-one sweep (#1765) rather than the unconditional rm: it removes
// every .tmp except the current transfer's content-keyed partial, so resumable
// progress survives while debris is still swept. The S3 and local branches,
// which do not resume, keep the original `rm -f "$MODEL_PATH.tmp"`.
var _ = Describe("buildModelInitCommand (orphan .tmp cleanup, #1435)", func() {
	It("should sweep stale .tmp but keep the current partial in the cached remote HTTP path", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, RefreshPolicyIfNotPresent)
		Expect(cmd).ToNot(ContainSubstring(`rm -f "$MODEL_PATH.tmp"`))
		Expect(cmd).To(ContainSubstring(`find "$(dirname "$MODEL_PATH")" -maxdepth 1 -name '*.tmp' ! -name "$(basename "$MODEL_PARTIAL")" -delete`))
	})

	It("should keep the unconditional rm in the cached S3 path (S3 does not resume)", func() {
		cmd := buildModelInitCommand(false, true, true, false, false, RefreshPolicyIfNotPresent)
		Expect(cmd).To(ContainSubstring(`rm -f "$MODEL_PATH.tmp"`))
		Expect(cmd).ToNot(ContainSubstring(`! -name "$(basename "$MODEL_PARTIAL")" -delete`))
	})

	It("should keep the unconditional rm in the cached local path (local copy does not resume)", func() {
		cmd := buildModelInitCommand(true, false, true, false, false, RefreshPolicyIfNotPresent)
		Expect(cmd).To(ContainSubstring(`rm -f "$MODEL_PATH.tmp"`))
		Expect(cmd).ToNot(ContainSubstring(`! -name "$(basename "$MODEL_PARTIAL")" -delete`))
	})

	It("should sweep stale .tmp but keep the current partial in the cached OnChange path", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, RefreshPolicyOnChange)
		Expect(cmd).ToNot(ContainSubstring(`rm -f "$MODEL_PATH.tmp"`))
		Expect(cmd).To(ContainSubstring(`find "$(dirname "$MODEL_PATH")" -maxdepth 1 -name '*.tmp' ! -name "$(basename "$MODEL_PARTIAL")" -delete`))
	})
})

// Issue #1765: an interrupted single-file HTTP download must resume from where it
// stopped. The non-S3 HTTP transfers write into "$MODEL_PARTIAL" (a validator-
// keyed partial that survives the keep-one sweep) with `-C -`, and mv onto
// "$MODEL_PATH" on success. S3 and the local cp branch keep their pre-resume
// behaviour: no `-C -`, transfer into "$MODEL_PATH.tmp".
var _ = Describe("buildModelInitCommand (resume into content-keyed partial, #1765)", func() {
	It("cached HTTP download resumes into MODEL_PARTIAL and mv's onto MODEL_PATH", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, RefreshPolicyIfNotPresent)
		Expect(cmd).To(ContainSubstring(`-C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE"`))
		Expect(cmd).To(ContainSubstring(`mv "$MODEL_PARTIAL" "$MODEL_PATH"`))
	})

	It("uncached HTTP download resumes into MODEL_PARTIAL and mv's onto MODEL_PATH", func() {
		cmd := buildModelInitCommand(false, false, false, false, false, RefreshPolicyIfNotPresent)
		Expect(cmd).To(ContainSubstring(`-C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE"`))
		Expect(cmd).To(ContainSubstring(`mv "$MODEL_PARTIAL" "$MODEL_PATH"`))
	})

	It("cached OnChange revalidate transfer resumes into MODEL_PARTIAL and mv's onto MODEL_PATH", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, RefreshPolicyOnChange)
		Expect(cmd).To(ContainSubstring(`-C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE"`))
		Expect(cmd).To(ContainSubstring(`mv "$MODEL_PARTIAL" "$MODEL_PATH"`))
	})

	It("uncached OnChange revalidate transfer resumes into MODEL_PARTIAL and mv's onto MODEL_PATH", func() {
		cmd := buildModelInitCommand(false, false, false, false, false, RefreshPolicyOnChange)
		Expect(cmd).To(ContainSubstring(`-C - -o "$MODEL_PARTIAL" "$MODEL_SOURCE"`))
		Expect(cmd).To(ContainSubstring(`mv "$MODEL_PARTIAL" "$MODEL_PATH"`))
	})

	It("the partial key is derived from the upstream validator, not a Go-computed env var", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, RefreshPolicyIfNotPresent)
		// The validator is only knowable at run time, so the name is computed in
		// the shell from sha256($remote_validator). Dropping the validator from
		// the key is what makes a same-length content change splice.
		Expect(cmd).To(ContainSubstring(`key=$(printf '%s' "$remote_validator" | sha256sum | cut -c1-12)`))
		Expect(cmd).To(ContainSubstring(`MODEL_PARTIAL="$MODEL_PATH.$key.tmp"`))
	})

	It("OnChange reads the ETag, Content-Length and Accept-Ranges in the same single HEAD", func() {
		cmd := buildModelInitCommand(false, false, true, false, false, RefreshPolicyOnChange)
		Expect(cmd).To(ContainSubstring(`-w 'CL%header{content-length}ET%header{etag}\n%header{accept-ranges}'`))
		// A server that does not advertise bytes cannot resume, so the partial
		// is dropped and `curl -C -` restarts from zero instead of exiting 33.
		Expect(cmd).To(ContainSubstring(`[ "$accept_ranges" = bytes ] || rm -f "$MODEL_PARTIAL"`))
	})

	It("s3 branches carry no -C - and still write to MODEL_PATH.tmp", func() {
		for _, useCache := range []bool{true, false} {
			cmd := buildModelInitCommand(false, true, useCache, false, false, RefreshPolicyIfNotPresent)
			Expect(cmd).ToNot(ContainSubstring("-C -"))
			Expect(cmd).To(ContainSubstring(`-o "$MODEL_PATH.tmp"`))
			Expect(cmd).To(ContainSubstring(`mv "$MODEL_PATH.tmp" "$MODEL_PATH"`))
		}
	})

	It("local cp branch carries no -C -", func() {
		cmd := buildModelInitCommand(true, false, true, false, false, RefreshPolicyIfNotPresent)
		Expect(cmd).ToNot(ContainSubstring("-C -"))
		Expect(cmd).To(ContainSubstring(`cp /host-model/model.gguf "$MODEL_PATH.tmp"`))
	})
})

var _ = Describe("modelInitEnvVars (s3)", func() {
	It("should include S3_BUCKET and S3_KEY for s3 source", func() {
		envs := modelInitEnvVars("s3://my-bucket/models/model.gguf", "/models/cache", "/models/cache/model.gguf", "")
		Expect(envs).To(HaveLen(5))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "S3_BUCKET", Value: "my-bucket"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "S3_KEY", Value: "models/model.gguf"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "MODEL_SOURCE", Value: "s3://my-bucket/models/model.gguf"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "CACHE_DIR", Value: "/models/cache"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "MODEL_PATH", Value: "/models/cache/model.gguf"}))
		// The partial name is computed in the shell at run time from the upstream
		// validator, so no MODEL_PARTIAL env var is emitted (#1765).
		Expect(envs).ToNot(ContainElement(corev1.EnvVar{Name: "MODEL_PARTIAL"}))
	})

	It("should NOT include S3_BUCKET and S3_KEY for non-s3 source", func() {
		envs := modelInitEnvVars("https://example.com/model.gguf", "/models/cache", "/models/cache/model.gguf", "")
		Expect(envs).To(HaveLen(3))
		Expect(envs).ToNot(ContainElement(corev1.EnvVar{Name: "S3_BUCKET"}))
		Expect(envs).ToNot(ContainElement(corev1.EnvVar{Name: "S3_KEY"}))
	})
})

var _ = Describe("buildMultiFileInitCommand (s3)", func() {
	It("should emit --aws-sigv4 for s3 source with cache (IfNotPresent)", func() {
		cmd := buildMultiFileInitCommand(true, true, false, false, false, "")
		Expect(cmd).To(ContainSubstring("curl --aws-sigv4"))
		Expect(cmd).To(ContainSubstring("${AWS_ENDPOINT_URL}/${S3_BUCKET}/"))
		Expect(cmd).To(ContainSubstring("${S3_PREFIX:+${S3_PREFIX}/}"))
		Expect(cmd).To(ContainSubstring("Downloading model artifact"))
		Expect(cmd).To(ContainSubstring("Model artifact"))
		Expect(cmd).To(ContainSubstring(`-o "$dest.tmp"`))
		Expect(cmd).To(ContainSubstring(`&& mv "$dest.tmp" "$dest"`))
	})

	It("should emit --aws-sigv4 for s3 source without cache (emptyDir)", func() {
		cmd := buildMultiFileInitCommand(false, true, false, false, false, "")
		Expect(cmd).To(ContainSubstring("curl --aws-sigv4"))
		Expect(cmd).To(ContainSubstring("${AWS_ENDPOINT_URL}/${S3_BUCKET}/"))
		Expect(cmd).To(ContainSubstring("${S3_PREFIX:+${S3_PREFIX}/}"))
	})

	It("should emit --aws-sigv4 for s3 source with OnChange refresh", func() {
		cmd := buildMultiFileInitCommand(true, true, false, false, false, RefreshPolicyOnChange)
		Expect(cmd).To(ContainSubstring("curl --aws-sigv4"))
		Expect(cmd).To(ContainSubstring("${AWS_ENDPOINT_URL}/${S3_BUCKET}/"))
		Expect(cmd).To(ContainSubstring("${S3_PREFIX:+${S3_PREFIX}/}"))
		Expect(cmd).To(ContainSubstring("revalidated"))
	})

	It("should NOT emit --aws-sigv4 for non-s3 source (HTTP regression)", func() {
		cmd := buildMultiFileInitCommand(true, false, false, false, false, "")
		Expect(cmd).ToNot(ContainSubstring("aws-sigv4"))
		Expect(cmd).To(ContainSubstring(`curl -f -L -C - -o "$MODEL_PARTIAL" "$url"`))
		Expect(cmd).To(ContainSubstring("${SOURCE%/}/$rel"))
	})

	It("should NOT emit --aws-sigv4 for non-s3 source with OnChange (HTTP regression)", func() {
		cmd := buildMultiFileInitCommand(true, false, false, false, false, RefreshPolicyOnChange)
		Expect(cmd).ToNot(ContainSubstring("aws-sigv4"))
		Expect(cmd).To(ContainSubstring(`curl -fsSL -C - -o "$MODEL_PARTIAL" "$url"`))
		Expect(cmd).To(ContainSubstring("${SOURCE%/}/$rel"))
	})
})

var _ = Describe("multiFileInitEnvVars (s3)", func() {
	It("should include S3_BUCKET and S3_PREFIX for s3 source", func() {
		envs := multiFileInitEnvVars("s3://my-bucket/models/model.gguf", "/models/cache", []string{"model.gguf", "mmproj.gguf"}, nil)
		Expect(envs).To(HaveLen(5))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "S3_BUCKET", Value: "my-bucket"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "S3_PREFIX", Value: "models/model.gguf"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "MODEL_SOURCE", Value: "s3://my-bucket/models/model.gguf"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "CACHE_DIR", Value: "/models/cache"}))
		Expect(envs).To(ContainElement(corev1.EnvVar{Name: "MODEL_FILES", Value: "model.gguf\nmmproj.gguf"}))
	})

	It("should NOT include S3_BUCKET and S3_PREFIX for non-s3 source", func() {
		envs := multiFileInitEnvVars("https://example.com/models/", "/models/cache", []string{"model.gguf"}, nil)
		Expect(envs).To(HaveLen(3))
		Expect(envs).ToNot(ContainElement(corev1.EnvVar{Name: "S3_BUCKET"}))
		Expect(envs).ToNot(ContainElement(corev1.EnvVar{Name: "S3_PREFIX"}))
	})
})

var _ = Describe("modelEnvFrom", func() {
	It("should return nil when SourceSecretRef is nil", func() {
		model := &inferencev1alpha1.Model{}
		envFrom := modelEnvFrom(model)
		Expect(envFrom).To(BeNil())
	})

	It("should return EnvFrom with SecretRef when SourceSecretRef is set", func() {
		model := &inferencev1alpha1.Model{
			Spec: inferencev1alpha1.ModelSpec{
				SourceSecretRef: &corev1.LocalObjectReference{Name: "s3-credentials"},
			},
		}
		envFrom := modelEnvFrom(model)
		Expect(envFrom).To(HaveLen(1))
		Expect(envFrom[0].SecretRef).ToNot(BeNil())
		Expect(envFrom[0].SecretRef.Name).To(Equal("s3-credentials"))
	})
})

// These exercise the merge's own logic. The invariants that make the resulting
// pod acceptable to the apiserver are asserted at constructDeploymentForCache level in
// deployment_builder_test.go, where the inputs come from the real storage
// builders rather than from fixtures that can invent names production never
// emits.
func TestMergeStorageConfigs(t *testing.T) {
	pvcVolume := func(name, claim string) corev1.Volume {
		return corev1.Volume{
			Name: name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			},
		}
	}

	// Both models on the per-service cache: the PVC is mounted once at
	// /models and each model already lives under its own
	// effectiveModelCacheKey subdirectory, so the merged pod must carry ONE
	// model-cache volume and BOTH download init containers.
	t.Run("the same cache volume is shared", func(t *testing.T) {
		cache := pvcVolume("model-cache", "svc-model-cache")
		mount := corev1.VolumeMount{Name: "model-cache", MountPath: "/models"}
		target := modelStorageConfig{
			modelPath:      "/models/target/model.gguf",
			initContainers: []corev1.Container{{Name: "model-downloader", Image: "curl"}},
			volumes:        []corev1.Volume{cache},
			volumeMounts:   []corev1.VolumeMount{mount},
		}
		draft := modelStorageConfig{
			modelPath:      "/models/draft/model.gguf",
			initContainers: []corev1.Container{{Name: "model-downloader", Image: "curl", Env: []corev1.EnvVar{{Name: "MODEL_PATH"}}}},
			volumes:        []corev1.Volume{cache},
			volumeMounts:   []corev1.VolumeMount{mount},
		}

		got, placed := mergeStorageConfigs(target, draft)

		if len(got.volumes) != 1 {
			t.Errorf("volumes = %d, want 1 (the shared model-cache)", len(got.volumes))
		}
		if len(got.volumeMounts) != 1 {
			t.Errorf("volumeMounts = %d, want 1", len(got.volumeMounts))
		}
		if len(got.initContainers) != 2 {
			t.Errorf("initContainers = %d, want 2 (one download per model)", len(got.initContainers))
		}
		if got.initContainers[1].Name != "draft-model-downloader" {
			t.Errorf("draft init container name = %q, want %q (both builders emit the fixed name %q)",
				got.initContainers[1].Name, "draft-model-downloader", "model-downloader")
		}
		if got.modelPath != "/models/target/model.gguf" {
			t.Errorf("modelPath = %q, want the target's path unchanged", got.modelPath)
		}
		if placed.modelPath != "/models/draft/model.gguf" {
			t.Errorf("placed draft modelPath = %q, want it unchanged under the shared mount", placed.modelPath)
		}
	})

	// Two pvc:// models both arrive as a volume named "model-source" mounted
	// at /model-source. Name-only dedup dropped the draft's claim and left -md
	// pointing into the target's.
	t.Run("a colliding volume with a different source is renamed and remounted", func(t *testing.T) {
		target := modelStorageConfig{
			modelPath:    "/model-source/model.gguf",
			volumes:      []corev1.Volume{pvcVolume("model-source", "target-claim")},
			volumeMounts: []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source"}},
		}
		draft := modelStorageConfig{
			modelPath:    "/model-source/model.gguf",
			volumes:      []corev1.Volume{pvcVolume("model-source", "draft-claim")},
			volumeMounts: []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source"}},
		}

		got, placed := mergeStorageConfigs(target, draft)

		if len(got.volumes) != 2 {
			t.Fatalf("volumes = %d, want 2 (the claims differ)", len(got.volumes))
		}
		if got.volumes[1].Name != "draft-model-source" {
			t.Errorf("draft volume name = %q, want draft-model-source", got.volumes[1].Name)
		}
		if got.volumes[1].PersistentVolumeClaim.ClaimName != "draft-claim" {
			t.Errorf("draft claim = %q, want draft-claim", got.volumes[1].PersistentVolumeClaim.ClaimName)
		}
		if got.volumeMounts[1].MountPath != "/draft/model-source" {
			t.Errorf("draft mountPath = %q, want /draft/model-source", got.volumeMounts[1].MountPath)
		}
		if placed.modelPath != "/draft/model-source/model.gguf" {
			t.Errorf("placed draft modelPath = %q, want it rewritten onto the new mount", placed.modelPath)
		}
	})

	// A draft whose volume name does not collide but whose mount path does.
	t.Run("a colliding mount path is remounted under /draft", func(t *testing.T) {
		target := modelStorageConfig{
			modelPath:    "/models/target-key/target.gguf",
			volumes:      []corev1.Volume{pvcVolume("model-cache", "svc-model-cache")},
			volumeMounts: []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models"}},
		}
		draft := modelStorageConfig{
			modelPath: "/models/default-dspark.gguf",
			stagedDir: "/models",
			volumes: []corev1.Volume{{
				Name:         "model-storage",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
			volumeMounts: []corev1.VolumeMount{{Name: "model-storage", MountPath: "/models"}},
		}

		got, placed := mergeStorageConfigs(target, draft)

		if len(got.volumes) != 2 {
			t.Fatalf("volumes = %d, want 2", len(got.volumes))
		}
		if got.volumes[1].Name != "model-storage" {
			t.Errorf("draft volume name = %q, want model-storage (no name collision to resolve)", got.volumes[1].Name)
		}
		if got.volumeMounts[1].MountPath != "/draft/models" {
			t.Errorf("draft mountPath = %q, want /draft/models", got.volumeMounts[1].MountPath)
		}
		if placed.modelPath != "/draft/models/default-dspark.gguf" {
			t.Errorf("placed draft modelPath = %q, want it rewritten", placed.modelPath)
		}
		if placed.stagedDir != "/draft/models" {
			t.Errorf("placed draft stagedDir = %q, want /draft/models", placed.stagedDir)
		}
	})

	// A draft from a different source brings its own volume at its own path,
	// which must survive untouched alongside the target's.
	t.Run("distinct volumes both survive unchanged", func(t *testing.T) {
		target := modelStorageConfig{
			volumes:      []corev1.Volume{{Name: "model-cache"}},
			volumeMounts: []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models"}},
		}
		draft := modelStorageConfig{
			modelPath:    "/draft-pvc/model.gguf",
			volumes:      []corev1.Volume{{Name: "draft-pvc"}},
			volumeMounts: []corev1.VolumeMount{{Name: "draft-pvc", MountPath: "/draft-pvc"}},
		}

		got, placed := mergeStorageConfigs(target, draft)

		if len(got.volumes) != 2 {
			t.Errorf("volumes = %d, want 2", len(got.volumes))
		}
		if len(got.volumeMounts) != 2 {
			t.Errorf("volumeMounts = %d, want 2", len(got.volumeMounts))
		}
		if placed.modelPath != "/draft-pvc/model.gguf" {
			t.Errorf("placed draft modelPath = %q, want it unchanged", placed.modelPath)
		}
	})

	// The inputs are the caller's; the merge must not write through them.
	t.Run("neither input is mutated", func(t *testing.T) {
		target := modelStorageConfig{
			initContainers: []corev1.Container{{Name: "model-downloader"}},
			volumes:        []corev1.Volume{pvcVolume("model-source", "target-claim")},
			volumeMounts:   []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source"}},
		}
		draft := modelStorageConfig{
			modelPath: "/model-source/draft.gguf",
			initContainers: []corev1.Container{{
				Name:         "model-downloader",
				Image:        "curl",
				VolumeMounts: []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source"}},
			}},
			volumes:      []corev1.Volume{pvcVolume("model-source", "draft-claim")},
			volumeMounts: []corev1.VolumeMount{{Name: "model-source", MountPath: "/model-source"}},
		}

		_, _ = mergeStorageConfigs(target, draft)

		if draft.initContainers[0].Name != "model-downloader" {
			t.Errorf("draft init container was renamed in place: %q", draft.initContainers[0].Name)
		}
		if draft.initContainers[0].VolumeMounts[0].Name != "model-source" {
			t.Errorf("draft init container mount was rewritten in place: %q", draft.initContainers[0].VolumeMounts[0].Name)
		}
		if draft.volumes[0].Name != "model-source" {
			t.Errorf("draft volume was renamed in place: %q", draft.volumes[0].Name)
		}
		if draft.volumeMounts[0].MountPath != "/model-source" {
			t.Errorf("draft mount was remounted in place: %q", draft.volumeMounts[0].MountPath)
		}
		if draft.modelPath != "/model-source/draft.gguf" {
			t.Errorf("draft modelPath was rewritten in place: %q", draft.modelPath)
		}
		if len(target.initContainers) != 1 || len(target.volumes) != 1 || len(target.volumeMounts) != 1 {
			t.Errorf("target was appended to in place")
		}
	})
}

// Radiance additional models are merged one after another, each under its own
// prefix, so two extras that both arrive as a "model-cache" volume at /models
// must land on distinct names and paths, and one on the target's own claim must
// share it like a draft does.
func TestMergeStorageConfigsAsSeveralExtras(t *testing.T) {
	cacheOn := func(claim, key string, readsPrefetched bool) modelStorageConfig {
		return modelStorageConfig{
			modelPath: "/models/" + key + "/model.rad",
			initContainers: []corev1.Container{{
				Name:         "model-downloader",
				Image:        "curl",
				Env:          []corev1.EnvVar{{Name: "MODEL_PATH", Value: "/models/" + key + "/model.rad"}},
				VolumeMounts: []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models"}},
			}},
			volumes: []corev1.Volume{{
				Name: "model-cache",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
				},
			}},
			volumeMounts:         []corev1.VolumeMount{{Name: "model-cache", MountPath: "/models", ReadOnly: true}},
			readsPrefetchedCache: readsPrefetched,
		}
	}

	merged := cacheOn("shared-cache", "primary", false)
	extras := []modelStorageConfig{
		cacheOn("claim-one", "one", true),
		cacheOn("claim-two", "two", false),
		cacheOn("shared-cache", "three", false),
	}
	placed := make([]modelStorageConfig, 0, len(extras))
	for i, extra := range extras {
		n := strconv.Itoa(i + 1)
		var p modelStorageConfig
		merged, p = mergeStorageConfigsAs(merged, extra, radianceAdditionalPrefix+n+"-", "/"+radianceAdditionalPrefix+n)
		placed = append(placed, p)
	}

	wantPaths := []string{"/radiance-m1/models/one/model.rad", "/radiance-m2/models/two/model.rad", "/models/three/model.rad"}
	for i, want := range wantPaths {
		if placed[i].modelPath != want {
			t.Errorf("extra %d modelPath = %q, want %q", i+1, placed[i].modelPath, want)
		}
	}

	mounts := map[string]string{}
	for _, m := range merged.volumeMounts {
		if prev, dup := mounts[m.MountPath]; dup {
			t.Errorf("mount path %s used by %s and %s", m.MountPath, prev, m.Name)
		}
		mounts[m.MountPath] = m.Name
	}
	wantMounts := map[string]string{
		"/models":             "model-cache",
		"/radiance-m1/models": "radiance-m1-model-cache",
		"/radiance-m2/models": "radiance-m2-model-cache",
	}
	if len(mounts) != len(wantMounts) {
		t.Errorf("mounts = %v, want %v (the extra on the target's claim shares its mount)", mounts, wantMounts)
	}
	for path, name := range wantMounts {
		if mounts[path] != name {
			t.Errorf("mount at %s = %q, want %q", path, mounts[path], name)
		}
	}

	claims := map[string]string{}
	for _, v := range merged.volumes {
		if _, dup := claims[v.Name]; dup {
			t.Errorf("volume name %s is not unique", v.Name)
		}
		if len(v.Name) > 63 {
			t.Errorf("volume name %s is longer than 63 characters", v.Name)
		}
		claims[v.Name] = v.PersistentVolumeClaim.ClaimName
	}
	wantClaims := map[string]string{"model-cache": "shared-cache", "radiance-m1-model-cache": "claim-one", "radiance-m2-model-cache": "claim-two"}
	if len(claims) != len(wantClaims) {
		t.Errorf("volumes = %v, want %v", claims, wantClaims)
	}
	for name, claim := range wantClaims {
		if claims[name] != claim {
			t.Errorf("volume %s claim = %q, want %q", name, claims[name], claim)
		}
	}

	names := map[string]bool{}
	for _, c := range merged.initContainers {
		if names[c.Name] {
			t.Errorf("init container name %s is not unique", c.Name)
		}
		if len(c.Name) > 63 {
			t.Errorf("init container name %s is longer than 63 characters", c.Name)
		}
		names[c.Name] = true
	}
	if len(merged.initContainers) != 4 {
		t.Errorf("init containers = %d, want 4 (one download per model)", len(merged.initContainers))
	}
	// An init container's mounts follow its volume's rename: the second
	// extra's downloader must write into claim-two, not the target's cache.
	if got := placed[1].initContainers[0].VolumeMounts[0].Name; got != "radiance-m2-model-cache" {
		t.Errorf("extra 2 downloader mounts volume %q, want radiance-m2-model-cache", got)
	}

	if !merged.readsPrefetchedCache {
		t.Error("readsPrefetchedCache = false, want true: extra 1 mounts a prefetched claim and needs the prefetch group")
	}
}

// A glob in spec.files whose expansion the Model has not recorded for its
// current generation is not a bad file list: the pod was built before the
// controller expanded it, or the listing failed. The pod must say so and name
// the Model, because the cause lives in the Model's status. A file set that is
// genuinely invalid keeps the InvalidFileSet message, which does point at
// spec.files.
func TestModelStorageConfig_StagedFilesNotCurrent(t *testing.T) {
	t.Parallel()
	stale := &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-image", Namespace: "default", Generation: 2},
		Spec: inferencev1alpha1.ModelSpec{
			Source: "hf://Qwen/Qwen-Image-2.1/",
			Files:  []string{"model_index.json", "*/*.safetensors"},
		},
		// An expansion written for generation 1 does not cover generation 2.
		Status: inferencev1alpha1.ModelStatus{
			StagedFiles: []string{"model_index.json"},
			Conditions: []metav1.Condition{{
				Type:               ConditionAvailable,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
			}},
		},
	}
	plan, err := modelStagingPlan(stale)
	if !errors.Is(err, errStagedFilesNotCurrent) {
		t.Fatalf("modelStagingPlan error = %v, want errStagedFilesNotCurrent", err)
	}
	if plan != nil {
		t.Fatalf("modelStagingPlan returned a plan alongside its error: %+v", plan)
	}

	for _, useCache := range []bool{true, false} {
		cfg := buildModelStorageConfig(stale, nil, resolveEffectiveModelCache(nil, stale), "default", useCache, "", "", "curl:8.18.0", 0, ModelCachePrepAlways, DefaultInitContainerUser, nil, "")
		if len(cfg.initContainers) != 1 {
			t.Fatalf("useCache=%v: got %d init containers, want the single fail-closed one", useCache, len(cfg.initContainers))
		}
		c := cfg.initContainers[0]
		cmd := strings.Join(c.Command, " ")
		if c.Name != "model-downloader" {
			t.Errorf("useCache=%v: init container name = %q, want model-downloader so the transfer diagnosis sees it", useCache, c.Name)
		}
		if !strings.Contains(cmd, "StagedFilesNotCurrent") || strings.Contains(cmd, "InvalidFileSet") {
			t.Errorf("useCache=%v: command = %q; want the StagedFilesNotCurrent message and not InvalidFileSet", useCache, cmd)
		}
		if got := modelNameEnv(c); got != stale.Name {
			t.Errorf("useCache=%v: MODEL_NAME = %q, want %q", useCache, got, stale.Name)
		}
	}

	// The same Model with a genuinely invalid file set keeps the generic text.
	bad := stale.DeepCopy()
	bad.Name = "bad"
	bad.Spec.Files = []string{"../../etc/passwd"}
	bad.Status.StagedFiles = nil
	for _, useCache := range []bool{true, false} {
		cfg := buildModelStorageConfig(bad, nil, resolveEffectiveModelCache(nil, bad), "default", useCache, "", "", "curl:8.18.0", 0, ModelCachePrepAlways, DefaultInitContainerUser, nil, "")
		cmd := strings.Join(cfg.initContainers[0].Command, " ")
		if !strings.Contains(cmd, "InvalidFileSet") || strings.Contains(cmd, "StagedFilesNotCurrent") {
			t.Errorf("useCache=%v: command = %q; a directory escape must keep the InvalidFileSet message", useCache, cmd)
		}
	}

	// A Model name carrying shell metacharacters must never reach the script
	// as shell syntax: it is passed through MODEL_NAME and printf, so the
	// rendered line is the message with the name printed literally.
	hostile := stale.DeepCopy()
	hostile.Name = "x'; rm -rf / #"
	cfg := buildModelStorageConfig(hostile, nil, resolveEffectiveModelCache(nil, hostile), "default", true, "", "", "curl:8.18.0", 0, ModelCachePrepAlways, DefaultInitContainerUser, nil, "")
	hc := cfg.initContainers[0]
	script := hc.Command[2]
	if strings.Contains(script, hostile.Name) {
		t.Errorf("script contains the Model name verbatim: %q", script)
	}
	if got := modelNameEnv(hc); got != hostile.Name {
		t.Errorf("MODEL_NAME = %q, want %q", got, hostile.Name)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(cmd.Environ(), "MODEL_NAME="+hostile.Name)
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Error("the fail-closed command exited 0; it must fail the pod")
	}
	got := strings.TrimSpace(string(out))
	want := "ERROR: StagedFilesNotCurrent - Model " + hostile.Name +
		" has no spec.files glob expansion recorded for its current generation. The controller expands globs from the source repository listing; run kubectl describe model " + hostile.Name + " to see the cause."
	if got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

// modelNameEnv returns the MODEL_NAME env value the fail-closed container sets.
func modelNameEnv(c corev1.Container) string {
	for _, e := range c.Env {
		if e.Name == "MODEL_NAME" {
			return e.Value
		}
	}
	return ""
}
