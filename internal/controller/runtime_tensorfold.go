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
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const (
	tensorFoldCUDALimitEnv = "TENSORFOLD_CUDA_MEMORY_LIMIT_GB"
	gibBytes               = int64(1) << 30
)

// TensorFoldBackend runs TensorFold's native engine (no Python) in-cluster on
// a non-Metal Model. Metal Models with runtime tensorfold go to the
// metal-agent's executor instead.
type TensorFoldBackend struct{}

func (b *TensorFoldBackend) ContainerName() string { return "tensorfold" }

// DefaultImage pins upstream's release image by digest: it packages the signed
// Linux release archive (checksum and signature checked at build) in one
// manifest for amd64 and arm64, so there is nothing for LLMKube to rebuild.
// Upstream publishes no rolling tag. v1.3.7 checked on GHCR 2026-11-28.
func (b *TensorFoldBackend) DefaultImage() string {
	return "ghcr.io/ashhart/tensorfold:v1.3.7@sha256:731b8a91797e8b666266a4f7dba077e99eb42bf09174523bcb5834ec37ed5c93"
}

func (b *TensorFoldBackend) DefaultPort() int32 { return 8080 }

// NeedsModelInit: the engine reads a staged checkpoint directory and is run
// without reaching the Hub.
func (b *TensorFoldBackend) NeedsModelInit() bool { return true }

func (b *TensorFoldBackend) SupportedArchitectures() []string { return nil }

// NeedsSharedMemory: BuildArgs starts no tensor-parallel ranks, but a user who
// passes --tp through extraArgs on a multi-GPU pod gets NCCL, which needs more
// /dev/shm than the container runtime's 64 MiB default; on one GPU it is unused.
func (b *TensorFoldBackend) NeedsSharedMemory(_ *inferencev1alpha1.InferenceService, gpuCount int32) bool {
	return gpuCount > 1
}

// BuildArgs follows the image's entrypoint (tensorfold-native). Each flag the
// operator sets is skipped when spec.extraArgs already passes it, and
// extraArgs come last.
func (b *TensorFoldBackend) BuildArgs(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model, modelPath string, draftPath string, port int32) []string {
	extra := isvc.Spec.ExtraArgs
	source := modelPath
	if source == "" && model != nil {
		source = tensorFoldUnstagedSource(model.Spec.Source)
	}
	args := []string{"serve", source}
	if !hasMatchingExtraArg(extra, "host") {
		host := "::"
		if isvc.Spec.BindAddress != "" {
			host = isvc.Spec.BindAddress
		}
		args = append(args, "--host", host)
	}
	if !hasMatchingExtraArg(extra, "port") {
		args = append(args, "--port", fmt.Sprintf("%d", port))
	}
	if name := servedModelName(isvc, nil); name != "" && !hasMatchingExtraArg(extra, "name") {
		args = append(args, "--name", name)
	}
	// A no-op on the native binary, which never checks; it keeps a Python-engine
	// image given through spec.image from checking.
	if !hasMatchingExtraArg(extra, "no-update-check") {
		args = append(args, "--no-update-check")
	}
	if isvc.Spec.ContextSize != nil && !hasMatchingExtraArg(extra, "context") {
		args = append(args, "--context", fmt.Sprintf("%d", *isvc.Spec.ContextSize))
	}
	// A number is a fixed count the engine refuses at load when fewer fit;
	// unset leaves the engine's own "auto", up to 8 that fit.
	if isvc.Spec.ParallelSlots != nil && !hasMatchingExtraArg(extra, "parallel") {
		args = append(args, "--parallel", fmt.Sprintf("%d", *isvc.Spec.ParallelSlots))
	}
	if draftPath != "" && !hasMatchingExtraArg(extra, "drafter") {
		args = append(args, "--drafter", draftPath)
	}
	return append(args, extra...)
}

// BuildProbes: the server listens only after the model is loaded, and /health
// is the route it answers without a key once any API key is configured
// (/v1/models is gated then). A large checkpoint's first load can take many
// minutes, so startup allows 30.
func (b *TensorFoldBackend) BuildProbes(port int32) (*corev1.Probe, *corev1.Probe, *corev1.Probe) {
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(port)}}
	startup := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 180}
	liveness := &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(port)}},
		PeriodSeconds: 15, TimeoutSeconds: 5, FailureThreshold: 4,
	}
	readiness := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 3}
	return startup, liveness, readiness
}

// BuildEnv caps the engine's CUDA budget on unified memory: there the pod's
// memory limit does not bound CUDA allocations, and running out freezes the
// node rather than failing an allocation. A user env entry of the same name is
// left to win alone.
func (b *TensorFoldBackend) BuildEnv(isvc *inferencev1alpha1.InferenceService) []corev1.EnvVar {
	cfg := isvc.Spec.TensorFoldConfig
	if cfg == nil || !cfg.UnifiedMemory || userSetsEnv(isvc, tensorFoldCUDALimitEnv) {
		return nil
	}
	if capGiB := tensorFoldCUDACapGiB(isvc); capGiB > 0 {
		return []corev1.EnvVar{{Name: tensorFoldCUDALimitEnv, Value: strconv.FormatInt(capGiB, 10)}}
	}
	return nil
}

// tensorFoldCUDACapGiB is the pod's memory limit less a tenth of it (at least
// 4 GiB, the engine's own floor for a unified-memory reserve), in whole GiB;
// 0 when there is no limit or nothing would be left.
func tensorFoldCUDACapGiB(isvc *inferencev1alpha1.InferenceService) int64 {
	_, limit := effectiveMemory(isvc)
	if limit == nil {
		return 0
	}
	l := limit.Value()
	return (l - max(l/10, 4*gibBytes)) / gibBytes
}

func userSetsEnv(isvc *inferencev1alpha1.InferenceService, name string) bool {
	for _, e := range isvc.Spec.Env {
		if e.Name == name {
			return true
		}
	}
	return false
}

// tensorFoldServedName is the model id a TensorFold engine answers to, on the
// agent and in-cluster alike: the user's --name, else spec.modelRef.
// spec.command replaces only the entrypoint (the backend has no
// CommandBuilder), so the generated --name still reaches the container.
func tensorFoldServedName(isvc *inferencev1alpha1.InferenceService) string {
	if names, ok := extraArgValues(isvc.Spec.ExtraArgs, "name"); ok && len(names) > 0 {
		return names[0]
	}
	return servedModelName(isvc, nil)
}

// tensorFoldUnstagedSource is the checkpoint argument when nothing is staged
// (skipModelInit). The native engine never downloads: it resolves a bare repo
// id through refs/main of a Hugging Face cache mounted at the image's HF_HOME
// (/huggingface), and rejects "org/name@rev". So a pinned commit becomes that
// commit's snapshot directory in the same cache, and any other revision is
// dropped to the repo id.
func tensorFoldUnstagedSource(source string) string {
	if !isHFRepoSource(source) {
		return source
	}
	repoID, revision, err := parseHFSource(source)
	if err != nil || repoID == "" {
		return source
	}
	if isCommitSHA(revision) {
		return "/huggingface/hub/models--" + strings.ReplaceAll(repoID, "/", "--") + "/snapshots/" + revision
	}
	return repoID
}

func isCommitSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// shouldWarnTensorFoldUnstagedRepo reports a Ready Hub repo-id Model with no
// spec.files under runtime tensorfold with staging on. Such a Model is not
// staged as a checkpoint directory, and the advice MissingSkipModelInit gives
// other runtimes (let the runtime fetch it) cannot work for an engine that
// never downloads.
func shouldWarnTensorFoldUnstagedRepo(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService) bool {
	return isvc.Spec.Runtime == inferencev1alpha1.RuntimeTensorFold &&
		model.Status.Phase == PhaseReady &&
		isHFRepoSource(model.Spec.Source) && !hasMultiFileStaging(model) &&
		!needsSkipModelInit(isvc)
}

// tensorFoldMemoryPrepContainer names the init container for
// spec.tensorFoldConfig.dropPageCacheBeforeBoot.
const tensorFoldMemoryPrepContainer = "tensorfold-memory-prep"

// tensorFoldMemoryPrepInitContainer is the multi-node memory prep (privileged,
// root, read-only root filesystem, nothing mounted) asked to drop the page
// cache, for a single tensorfold pod; false when the service does not ask.
func tensorFoldMemoryPrepInitContainer(isvc *inferencev1alpha1.InferenceService, image string) (corev1.Container, bool) {
	cfg := isvc.Spec.TensorFoldConfig
	if isvc.Spec.Runtime != inferencev1alpha1.RuntimeTensorFold || cfg == nil || !cfg.DropPageCacheBeforeBoot {
		return corev1.Container{}, false
	}
	prep, ok := multiNodeMemoryPrepInitContainer(&inferencev1alpha1.MultiNodeMemory{DropPageCacheBeforeBoot: true}, image)
	prep.Name = tensorFoldMemoryPrepContainer
	return prep, ok
}
