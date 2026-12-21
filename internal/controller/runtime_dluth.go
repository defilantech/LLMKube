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
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// RuntimeDluth is the InferenceService.Spec.Runtime value that selects the
// Dlúth backend.
const RuntimeDluth = "dluth"

// dluthAPIKeyEnv is the environment variable Dlúth reads its API key from:
// when set, requests under /v1/ must carry it as a bearer token, while
// /health, /metrics and /idle stay open.
const dluthAPIKeyEnv = "DLUTH_API_KEY" //nolint:gosec // G101: env var name, not a credential value

// DluthBackend runs Dlúth's AOT-kernel CUDA engine (github.com/defilantech/dluth)
// in-cluster: the image's ENTRYPOINT is /usr/local/bin/dluth-cuda, so there is
// no CommandBuilder. The engine serves one staged model directory over an
// OpenAI-compatible HTTP API, on one node or across a spec.multiNode group.
// Dlúth has no Metal backend yet; a Metal Model with runtime dluth is refused
// by the metal-agent (no executor registered) until one lands.
type DluthBackend struct{}

func (b *DluthBackend) ContainerName() string { return "dluth" }

// DefaultImage pins Dlúth's GB10 image by tag and digest: its kernels are
// compiled ahead of time for compute capability 12.1 (GB10) and the server
// refuses any other GPU architecture at startup. v0.1.9 checked on GHCR
// 2026-12-21 (tag and digest both from the release notes).
func (b *DluthBackend) DefaultImage() string {
	return "ghcr.io/defilantech/dluth-cuda-gb10:v0.1.9@sha256:efb02713d81575a4c9d09fc0f299b915f1880a6c532814f6c0efc7ede28a38ad"
}

func (b *DluthBackend) DefaultPort() int32 { return 8080 }

// NeedsModelInit: the engine reads a staged checkpoint directory and never
// reaches for the Hub.
func (b *DluthBackend) NeedsModelInit() bool { return true }

// SupportedArchitectures: the default image's kernels are built for the GB10's
// arm64 host only. A user-chosen image bypasses the constraint, whether it
// arrives as spec.image (#1479) or as a fleet runtimeImages.dluth override.
func (b *DluthBackend) SupportedArchitectures() []string { return []string{"arm64"} }

// DefaultHPAMetric: Dlúth exports the dluth_requests_waiting gauge on /metrics
// (chat requests queued; the request being answered is not waiting).
func (b *DluthBackend) DefaultHPAMetric() string { return "dluth_requests_waiting" }

// BuildArgs follows the image's entrypoint (dluth-cuda serve). Each flag the
// operator sets is skipped when spec.extraArgs already passes it, and
// extraArgs come last so user flags win.
func (b *DluthBackend) BuildArgs(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model, modelPath string, draftPath string, port int32) []string {
	extra := isvc.Spec.ExtraArgs
	// Dlúth takes the checkpoint as --model <directory>. With skipModelInit
	// nothing is staged: a Model whose source is an absolute container path,
	// or a file:// URL naming one, flows through as the directory; a scheme
	// source that needs the operator's staging (pvc://, s3://, a bare repo id)
	// does not, and a --model in spec.extraArgs supplies the directory instead
	// (it wins anyway). An empty source leaves --model out and Dlúth answers
	// "--model is needed".
	source := modelPath
	if source == "" && model != nil {
		if dir, ok := dluthUnstagedSource(model.Spec.Source); ok {
			source = dir
		}
	}
	args := []string{"serve"}
	if source != "" && !hasMatchingExtraArg(extra, "model") {
		args = append(args, "--model", source)
	}
	// Dlúth's own listen default is loopback (127.0.0.1:8080), which a Service
	// cannot reach, so --listen is always emitted unless extraArgs carries it.
	// spec.bindAddress overrides the host for nodes where the :: default does
	// not fit (for example a kernel with IPv6 disabled).
	if !hasMatchingExtraArg(extra, "listen") {
		host := "::"
		if isvc.Spec.BindAddress != "" {
			host = isvc.Spec.BindAddress
		}
		args = append(args, "--listen", net.JoinHostPort(host, strconv.Itoa(int(port))))
	}
	if name := servedModelName(isvc, nil); name != "" && !hasMatchingExtraArg(extra, "name") {
		args = append(args, "--name", name)
	}
	if isvc.Spec.ContextSize != nil && !hasMatchingExtraArg(extra, "context") {
		args = append(args, "--context", strconv.Itoa(int(*isvc.Spec.ContextSize)))
	}
	// Only Qwen4 supports continuous batching: Inkling and DeepSeek-V4.1
	// refuse --max-batch above 1, so the flag is emitted only when the service
	// asks for it explicitly. Unset leaves Dlúth's conservative default of 1.
	if isvc.Spec.ParallelSlots != nil && !hasMatchingExtraArg(extra, "max-batch") {
		args = append(args, "--max-batch", strconv.Itoa(int(*isvc.Spec.ParallelSlots)))
	}
	if draftPath != "" && !hasMatchingExtraArg(extra, "draft") {
		args = append(args, "--draft", draftPath)
	}
	cfg := isvc.Spec.DluthConfig
	if cfg != nil {
		if cfg.CacheMB != nil && !hasMatchingExtraArg(extra, "cache-mb") {
			args = append(args, "--cache-mb", strconv.Itoa(int(*cfg.CacheMB)))
		}
		if cfg.Queue != nil && !hasMatchingExtraArg(extra, "queue") {
			args = append(args, "--queue", strconv.Itoa(int(*cfg.Queue)))
		}
		if cfg.Effort != "" && !hasMatchingExtraArg(extra, "effort") {
			args = append(args, "--effort", cfg.Effort)
		}
		if cfg.ThinkingBudget != nil && !hasMatchingExtraArg(extra, "thinking-budget") {
			args = append(args, "--thinking-budget", strconv.Itoa(int(*cfg.ThinkingBudget)))
		}
		if cfg.Comm != "" && !hasMatchingExtraArg(extra, "comm") {
			args = append(args, "--comm", cfg.Comm)
		}
	}
	return append(args, extra...)
}

// BuildProbes: Dlúth binds the listener only after the weights are on the
// device, and /health answers without a key even when DLUTH_API_KEY is set.
// A large checkpoint's first load can take many minutes, so startup allows 30
// (the same budget tensorfold gives a slow weight load).
func (b *DluthBackend) BuildProbes(port int32) (*corev1.Probe, *corev1.Probe, *corev1.Probe) {
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: activeHealthCheckPath, Port: intstr.FromInt32(port)}}
	startup := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 180}
	liveness := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 30, TimeoutSeconds: 10, FailureThreshold: 3}
	readiness := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 3}
	return startup, liveness, readiness
}

// BuildEnv maps endpoint.apiKeySecretRef to DLUTH_API_KEY. A hand-set
// DLUTH_API_KEY entry in spec.env wins alone (spec.env is appended after the
// backend's env).
func (b *DluthBackend) BuildEnv(isvc *inferencev1alpha1.InferenceService) []corev1.EnvVar {
	if userSetsEnv(isvc, dluthAPIKeyEnv) {
		return nil
	}
	if ref := endpointAPIKeyRef(isvc); ref != nil {
		return []corev1.EnvVar{apiKeyEnvVar(dluthAPIKeyEnv, ref)}
	}
	return nil
}

// BuildMultiNodeArgs renders Dlúth's multi-node flags for one rank: every
// rank joins the group at rank 0's rendezvous, and rank 0 serves the HTTP
// endpoint while the workers follow its lockstep commands. The address is one
// combined --master-addr host:port, as Dlúth's CLI takes it; the combined form
// also leaves the worker pods probeless (rendezvousEndpoint in multinode.go
// finds no separate --master-port to probe), which is what Dlúth wants: rank 0
// drops its rendezvous listener once every worker has connected, so a
// repeating TCP probe on that port would restart healthy workers. A worker
// whose rank 0 dies exits instead, and MemberRestarted then recreates the
// group.
func (b *DluthBackend) BuildMultiNodeArgs(isvc *inferencev1alpha1.InferenceService, rank int32) []string {
	mn := isvc.Spec.MultiNode
	if mn == nil || len(mn.Members) == 0 {
		return nil
	}
	master := ""
	if f := mn.Members[0].Fabric; f != nil {
		master = f.Address
	}
	return []string{
		"--world-size", strconv.Itoa(len(mn.Members)),
		"--rank", strconv.Itoa(int(rank)),
		"--master-addr", net.JoinHostPort(master, strconv.Itoa(int(mn.RendezvousPortOrDefault()))),
	}
}

// BuildMultiNodeEnv renders the fabric env for one rank: which HCA carries the
// RDMA collectives (Dlúth's own names, with the NCCL ones as fallbacks), the
// RoCE v2 GID index, and the traffic class when the service sets one. Names
// differ per node for the same physical link, which is why the HCA comes from
// the member and not the service. A user env entry of the same name wins
// (the member env is prepended to the container's).
func (b *DluthBackend) BuildMultiNodeEnv(isvc *inferencev1alpha1.InferenceService, rank int32) []corev1.EnvVar {
	mn := isvc.Spec.MultiNode
	if mn == nil || rank < 0 || int(rank) >= len(mn.Members) {
		return nil
	}
	var env []corev1.EnvVar
	if f := mn.Members[rank].Fabric; f != nil && f.IBHCA != "" {
		env = append(env, corev1.EnvVar{Name: "DLUTH_RDMA_DEVS", Value: f.IBHCA})
	}
	if mn.IBGIDIndex != nil {
		env = append(env, corev1.EnvVar{Name: "DLUTH_RDMA_GID_INDEX", Value: strconv.Itoa(int(*mn.IBGIDIndex))})
	}
	if cfg := isvc.Spec.DluthConfig; cfg != nil && cfg.RdmaTrafficClass != nil {
		env = append(env, corev1.EnvVar{Name: "DLUTH_RDMA_TC", Value: strconv.Itoa(int(*cfg.RdmaTrafficClass))})
	}
	return env
}

// IdleProbe: GET /idle answers 200 when no reply is being written and nothing
// waits, 503 when the model is busy. It is open like /health (no key, any
// method), so drain-before-roll needs no annotation.
func (b *DluthBackend) IdleProbe(_ *inferencev1alpha1.InferenceService, client *http.Client) func(ctx context.Context, baseURL string) (bool, error) {
	return func(ctx context.Context, baseURL string) (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/idle", nil)
		if err != nil {
			return false, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return false, err
		}
		// Drain a bounded slice of the JSON body so the transport can reuse the
		// keep-alive connection, then close.
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}()
		switch resp.StatusCode {
		case http.StatusOK:
			return true, nil
		case http.StatusServiceUnavailable:
			return false, nil
		default:
			return false, fmt.Errorf("unexpected status %d from %s/idle", resp.StatusCode, baseURL)
		}
	}
}

// dluthUnstagedSource maps a Model source to a checkpoint directory Dlúth can
// read when nothing is staged, reusing the repo's local-source classifier: an
// absolute path, or a file:// URL in any case spelling, resolves to its path
// (getLocalPath strips the scheme). A scheme source that needs the operator's
// staging (pvc://, s3://, hf://, oci://, a bare repo id, a generic http(s)
// URL) does not resolve, and the service's --model in spec.extraArgs supplies
// the directory instead. A relative file:// path resolves as a relative
// directory, which Dlúth accepts; a real Model's local sources are absolute
// anyway (validateLocalSourceAllowed requires it).
func dluthUnstagedSource(source string) (string, bool) {
	if isLocalSource(source) {
		return getLocalPath(source), true
	}
	return "", false
}

// dluthMemoryPrepContainer names the init container for
// spec.dluthConfig.dropPageCacheBeforeBoot.
const dluthMemoryPrepContainer = "dluth-memory-prep"

// dluthMemoryPrepInitContainer is the multi-node memory prep (privileged,
// root, read-only root filesystem, nothing mounted) asked to drop the page
// cache, for a single dluth pod; false when the service does not ask. When
// spec.multiNode also asks for the drop through its own memory block, the
// group's multinode-memory-prep container owns it and this one stays out, so
// a member pod never carries two containers doing the same node-wide drop.
// When the group's block carries sysctls but no drop of its own, this
// container runs first: its drop precedes the group's sysctl writes, which
// the group's own container would otherwise order (sysctls, then drop).
func dluthMemoryPrepInitContainer(isvc *inferencev1alpha1.InferenceService, image string) (corev1.Container, bool) {
	cfg := isvc.Spec.DluthConfig
	if isvc.Spec.Runtime != RuntimeDluth || cfg == nil || !cfg.DropPageCacheBeforeBoot {
		return corev1.Container{}, false
	}
	if mn := isvc.Spec.MultiNode; mn != nil && mn.Memory != nil && mn.Memory.DropPageCacheBeforeBoot {
		return corev1.Container{}, false
	}
	prep, ok := multiNodeMemoryPrepInitContainer(&inferencev1alpha1.MultiNodeMemory{DropPageCacheBeforeBoot: true}, image)
	prep.Name = dluthMemoryPrepContainer
	return prep, ok
}

// shouldWarnDluthUnstagedRepo reports a Ready Model under runtime dluth with
// staging on whose staged form is not a checkpoint directory: Dlúth reads a
// directory and never downloads, so a Model with no spec.files (a bare repo
// id, or a single-file file:// or http(s):// source) needs its files listed so
// the operator stages a directory for it. A pvc:// source is exempt: the
// operator mounts the claim at /model-source and passes /model-source/<path>
// to --model, so the source path can already name a pre-staged checkpoint
// directory, and the Model controller rejects spec.files on pvc:// sources
// anyway (multi-file staging requires HF, s3:// or oci://).
func shouldWarnDluthUnstagedRepo(model *inferencev1alpha1.Model, isvc *inferencev1alpha1.InferenceService) bool {
	if isvc.Spec.Runtime != RuntimeDluth || model.Status.Phase != PhaseReady {
		return false
	}
	if hasMultiFileStaging(model) || needsSkipModelInit(isvc) {
		return false
	}
	return !isPVCSource(model.Spec.Source)
}
