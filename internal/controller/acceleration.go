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
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const (
	// ConditionAcceleratorOffloaded reports whether a service that was given
	// an accelerator actually offloaded model layers onto it, as the engine
	// reported at load (status.acceleration). Diagnostic only: it never feeds
	// phase or Available, because a CPU fallback still answers requests and
	// failing the service outright is too aggressive (#1385). Absent when no
	// accelerator was requested, since CPU serving by design must stay quiet,
	// and when the offload result is unknown.
	ConditionAcceleratorOffloaded = "AcceleratorOffloaded"

	// ReasonNoLayersOffloaded is set when AcceleratorOffloaded=False: the pod
	// was given an accelerator and the engine loaded every layer on CPU. Also
	// the reason of the Warning event emitted on that transition, so one
	// string serves kubectl field-selectors and condition queries alike.
	ReasonNoLayersOffloaded = "NoLayersOffloaded"

	// ReasonLayersOffloaded is set when AcceleratorOffloaded=True: the engine
	// reported at least one layer on the accelerator.
	ReasonLayersOffloaded = "LayersOffloaded"
)

// Surface actual GPU offload in InferenceService status (#1385). A service can
// report Ready and answer requests while every layer runs on CPU — the
// silent-fallback failure the operator was blind to because nothing in status
// said where the weights actually landed. The serving engine already reports
// the result at load (llama.cpp prints "load_tensors: offloaded N/M layers to
// GPU" and, just before it, the device it loaded onto); this reads that from
// the ready pod's logs and stamps it on status.acceleration so the fallback is
// visible in the API.
//
// The read is advisory and best-effort: it never fails a reconcile. When the
// offload result is unknown (no ready pod, a runtime that does not report it,
// or an unparseable log) status.acceleration keeps its last observed value, so
// a service that has already reported an offload does not lose it to a later
// read that found nothing.

// offloadLogHeadLines bounds how many leading lines of a ready pod's serving
// log the offload read inspects. The offload result is printed at load — both
// the device line and the tensor summary land within the first few dozen lines
// of llama-server's output, long before the readiness probe passes — so the
// window is taken from the head. A tail window silently loses the value on any
// pod that has served real traffic: the Vulkan pod measured in #1585 was
// 11,412 lines by the time it was checked, and its startup banner was still
// the first retained line. Bounded so the read stays cheap.
const offloadLogHeadLines = 2048

// PodLogReader reads a serving pod's container log. The operator needs this to
// surface the engine's own offload result (#1385); it is a seam so unit tests
// supply logs without a live cluster and the reader itself (the kubernetes
// clientset) stays out of the reconcile hot path.
type PodLogReader interface {
	// ReadPodLogs returns the first headLines lines of a container's log, or
	// an error if the log cannot be read. An empty string with nil error means
	// the log is present but empty.
	ReadPodLogs(ctx context.Context, namespace, podName, containerName string, headLines int64) (string, error)
}

// readPodLogs delegates to the configured PodLogReader for the load-time window
// of a serving pod's log. When no reader is configured (e.g. a test that does
// not exercise the offload path) it returns an empty string so the caller
// leaves status.acceleration untouched rather than failing the reconcile.
func (r *InferenceServiceReconciler) readPodLogs(ctx context.Context, namespace, podName, containerName string) (string, error) {
	if r.PodLogReader == nil {
		return "", nil
	}
	return r.PodLogReader.ReadPodLogs(ctx, namespace, podName, containerName, offloadLogHeadLines)
}

// llamaTimestampRe matches the prefix llama.cpp's own logger stamps on every
// line of server output: a dotted elapsed-time field and a single-letter log
// level, as in "0.10.832.593 I srv  llama_server: model loaded". Lines the
// engine wrote itself always carry it; lines captured from stdout by something
// else (a harness, a wrapper) do not.
var llamaTimestampRe = regexp.MustCompile(`^[\d.]+ [A-Z] `)

// offloadSummaryRe matches llama.cpp's per-model offload summary line, printed
// once the tensors are loaded:
//
//	0.04.123.456 I load_tensors: offloaded 63/63 layers to GPU
//
// The tag is anchored at a token boundary so it matches both the current loader
// tag and its "llm_" predecessor, but never a substring of unrelated text: bare
// matching is what let #1585 go unnoticed, since an unanchored pattern silently
// keeps matching whatever surrounds it (a captured request body, an echoed
// prompt). This is the only line carrying both the final offloaded count and the
// model's total layer count, so it decides whether an offload happened at all.
var offloadSummaryRe = regexp.MustCompile(`(?:^|[\s\]])\S*load_tensors: offloaded (\d+)/(\d+) layers to GPU`)

// deviceInfoLineRe matches one per-device line of the device block llama.cpp
// prints before loading, e.g.
//
//	0.00.025.305 I   - Vulkan0 : Radeon 8060S Graphics (RADV STRIX_HALO) (133120 MiB, 132954 MiB free)
//
// The block is what names the accelerator the engine can see. Its header
// ("device_info:") carries no device, and host entries are skipped by name in
// isAcceleratorDevice, so a CPU-only block yields nothing.
//
// The memory tail has to be consumed rather than asserted: an entry's description
// is itself parenthesized ("Radeon 8060S Graphics (RADV STRIX_HALO)"), so a
// lazy capture would stop inside it and leave the byte counts in the device name.
var deviceInfoLineRe = regexp.MustCompile(`-\s*([A-Za-z][\w-]*)\s*:\s*(.*?)\s*\(\d+ MiB, \d+ MiB free\)`)

// deviceInfoHeaderRe matches the block header, which is printed with its own tag
// ("device_info:") on every line of the block.
var deviceInfoHeaderRe = regexp.MustCompile(`(?:^|[\s\]])device_info:`)

// usingDeviceRe matches the line naming the device a model was actually loaded
// onto:
//
//	llama_model_load_from_file_impl: using device Vulkan0 (AMD Radeon 8060S Graphics) (0000:c5:00.0) - 125029 MiB free
//
// Preferred over the device block because it names the device the load used
// rather than every device present; the trailing PCI address or "(unknown id)"
// is not captured.
var usingDeviceRe = regexp.MustCompile(`using device (\S+) \(([^)]*)\)`)

// llamaOffloadResult is the parsed offload result of one serving log.
type llamaOffloadResult struct {
	device          string
	layersOffloaded int
	layersTotal     int
}

// parseLlamaOffload extracts the offload result from a llama.cpp serving log.
// It returns found=false when no offload summary line is present (the log does
// not report a result — e.g. an engine that never loaded, or a runtime the
// reader did not recognize), in which case the other fields are meaningless.
//
// device is the accelerator the engine named for the load ("Vulkan0", "CUDA0",
// …), or "CPU" when the model loaded with zero offloaded layers and no
// accelerator was involved. The latter is the silent-fallback state: the service
// is Ready and serving but every layer is on CPU.
func parseLlamaOffload(logText string) (res llamaOffloadResult, found bool) {
	// Walk the summary lines; a router-mode server loads more than one model,
	// each emitting its own line, and the most recent load is the one serving
	// now, so keep the last.
	summary := offloadSummaryRe.FindAllStringSubmatch(logText, -1)
	if len(summary) == 0 {
		return llamaOffloadResult{}, false
	}
	last := summary[len(summary)-1]
	off, _ := strconv.Atoi(last[1])
	total, _ := strconv.Atoi(last[2])

	device := deviceFromLog(logText)
	if off == 0 && !hasAcceleratorName(logText) {
		// Nothing landed on an accelerator and the log names none: this is the
		// CPU fallback #1385 exists to make visible. A log that does name one
		// keeps it, so "GPU present, zero layers offloaded" stays distinguishable
		// from "no GPU at all".
		device = "CPU"
	}
	return llamaOffloadResult{device: device, layersOffloaded: off, layersTotal: total}, true
}

// hasAcceleratorName reports whether the log names an accelerator anywhere — in
// a "using device" line or in a device_info block.
func hasAcceleratorName(logText string) bool {
	return usingDeviceRe.MatchString(logText) || len(acceleratorDevicesFromDeviceInfo(logText)) > 0
}

// deviceFromLog returns the accelerator the engine reported for this load, or
// "" when the log names none. The "using device" line wins because it is the
// engine naming the device the model went onto; the device_info block is the
// fallback for builds whose load-time detail lines are logged below the server's
// verbosity. A log with several accelerator devices (multi-GPU, or a Vulkan and
// a CUDA device on the same host) has no single answer in these lines, so it
// reports none rather than guessing one — leaving status.acceleration's device
// empty is honest, picking an arbitrary device is not.
func deviceFromLog(logText string) string {
	if using := usingDeviceRe.FindAllStringSubmatch(logText, -1); len(using) > 0 {
		// Last wins: with a router-mode server that loaded several models, the
		// most recent load is the one serving now.
		last := using[len(using)-1]
		if dev := deviceFromID(last[1]); isAcceleratorDevice(dev) {
			if desc := strings.TrimSpace(last[2]); desc != "" && desc != "unknown id" {
				return dev + " (" + desc + ")"
			}
			return dev
		}
		return ""
	}

	devices := acceleratorDevicesFromDeviceInfo(logText)
	if len(devices) == 1 {
		return devices[0]
	}
	return ""
}

// acceleratorDevicesFromDeviceInfo returns the accelerator entries of the last
// device_info block in the log, formatted as "Vulkan0 (Radeon 8060S Graphics
// (RADV STRIX_HALO))". The CPU entry is skipped: it names the host, not an
// offload target, and counting it would make a CPU-only build look accelerated.
func acceleratorDevicesFromDeviceInfo(logText string) []string {
	// Scan line by line so the block boundaries are explicit: entries belong to
	// the most recent "device_info:" header, and anything after the last one is
	// unrelated log output that happens to start with a dash.
	var devices []string
	inBlock := false
	for _, line := range strings.Split(logText, "\n") {
		if deviceInfoHeaderRe.MatchString(line) {
			inBlock = true
			devices = nil
			continue
		}
		if !inBlock {
			continue
		}
		m := deviceInfoLineRe.FindStringSubmatch(line)
		if m == nil {
			// The block is contiguous: a line that is not an entry ends it.
			inBlock = false
			continue
		}
		dev := deviceFromID(m[1])
		if !isAcceleratorDevice(dev) {
			continue
		}
		if desc := strings.TrimSpace(m[2]); desc != "" {
			devices = append(devices, dev+" ("+desc+")")
			continue
		}
		devices = append(devices, dev)
	}
	return devices
}

// deviceFromID normalizes a device identifier as the engine printed it, dropping
// any ":<index>" suffix ("CUDA0:0" → "CUDA0"). An empty input yields "".
func deviceFromID(id string) string {
	if i := strings.IndexByte(id, ':'); i >= 0 {
		return id[:i]
	}
	return id
}

// hostDevicePrefixes are the device_info entries that name the machine or a
// CPU-side library rather than an accelerator. Counting them would make a
// CPU-only build look accelerated — the exact false positive this field must
// never produce, since its whole purpose is to distinguish "no GPU" from "GPU
// silently unused".
var hostDevicePrefixes = []string{"CPU", "BLAS"}

// isAcceleratorDevice reports whether a device_info entry names an accelerator.
// The engine's accelerator IDs are the backend name plus an index ("Vulkan0",
// "CUDA0", "HIP0", "Metal0", "RPC0"); everything else is host or library.
func isAcceleratorDevice(id string) bool {
	for _, host := range hostDevicePrefixes {
		if strings.HasPrefix(id, host) {
			return false
		}
	}
	return true
}

// hasEngineOutput reports whether a log looks like llama.cpp's own output: any
// line carries the engine's timestamp prefix, as in
// "0.10.832.593 I srv  llama_server: model loaded". A read that returned no
// engine lines (an empty log, or a container whose stdout is not the engine)
// must not be mistaken for "loaded with nothing offloaded".
func hasEngineOutput(logText string) bool {
	for _, line := range strings.Split(logText, "\n") {
		if llamaTimestampRe.MatchString(line) {
			return true
		}
	}
	return false
}

// reconcileAccelerationStatus stamps status.acceleration from the ready pod's
// serving log. It is called on the Deployment path, just before the status
// update, so the value is persisted with the phase/conditions in the same
// Status().Update.
//
// It is deliberately conservative about what it writes:
//   - a runtime that does not report offload (everything but llama.cpp) clears
//     the field,
//   - no ready pod leaves the last observed value alone, and
//   - a ready pod whose log does not report a result also leaves it alone.
//
// In all three cases the field keeps its last observed value, except for a
// non-llama.cpp runtime, which clears it because that value was never this
// runtime's to report. The offload result is a load-time fact: once the engine
// has printed it, nothing about a later reconcile makes it less true, and
// clearing on every miss made the field flap back to empty (#1585) — the same
// silence that hid the CPU fallback in #1572. A genuinely new load prints a new
// summary line and overwrites the value; a restart that loses the accelerator
// reports zero offloaded layers and overwrites it too.
//
// It returns the pod whose log produced status.acceleration on this pass, or
// nil when the value was cleared or retained rather than freshly observed.
// reconcileAcceleratorOffloadedCondition judges only a fresh observation, so a
// retained value from a pod that has since gone never raises a diagnosis.
func (r *InferenceServiceReconciler) reconcileAccelerationStatus(ctx context.Context, isvc *inferencev1alpha1.InferenceService) *corev1.Pod {
	// Only llama.cpp reports the offload result in the format we parse. Other
	// runtimes clear the field rather than keep a value they did not produce.
	switch resolveBackend(isvc).(type) {
	case *LlamaCppBackend, *LlamaCppRouterBackend:
	default:
		isvc.Status.Acceleration = nil
		return nil
	}

	podList := &corev1.PodList{}
	labels := client.MatchingLabels{
		"app":                           isvc.Name,
		"inference.llmkube.dev/service": isvc.Name,
	}
	if err := r.List(ctx, podList, client.InNamespace(isvc.Namespace), labels); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list pods for offload read")
		return nil
	}

	containerName := resolveBackend(isvc).ContainerName()
	pod := readyRuntimePod(podList.Items, containerName)
	if pod == nil {
		return nil
	}

	logText, err := r.readPodLogs(ctx, isvc.Namespace, pod.Name, containerName)
	if err != nil || logText == "" {
		// Reading the log is advisory: a transient read failure or an empty log
		// means "not known right now", not "no acceleration". Retain.
		return nil
	}

	res, found := parseLlamaOffload(logText)
	if !found {
		// The window held no offload summary. If it also held none of the
		// engine's own output, the read told us nothing about a load and the
		// last observed value stands. If it did hold engine output, the engine
		// loaded without ever reporting an offload — a CPU-only build prints no
		// summary line at all — which is precisely the fallback worth naming.
		if !hasEngineOutput(logText) {
			return nil
		}
		device := "CPU"
		if devices := acceleratorDevicesFromDeviceInfo(logText); len(devices) == 1 {
			// An accelerator is visible but nothing was offloaded onto it: name
			// the device so a service that could have used the GPU and did not
			// stays distinguishable from one with no GPU at all.
			device = devices[0]
		}
		isvc.Status.Acceleration = &inferencev1alpha1.AccelerationStatus{Device: device}
		return pod
	}
	off := clampInt32(res.layersOffloaded)
	total := clampInt32(res.layersTotal)
	isvc.Status.Acceleration = &inferencev1alpha1.AccelerationStatus{
		Device:          res.device,
		LayersOffloaded: &off,
		LayersTotal:     &total,
	}
	return pod
}

// reconcileAcceleratorOffloadedCondition turns status.acceleration into the
// AcceleratorOffloaded condition, plus a Warning event when a service that was
// given an accelerator loaded every layer on CPU (#1385). source is the pod
// whose log reconcileAccelerationStatus read on this pass, or nil.
//
// The verdict is keyed on the pod that produced the log, not only on the spec.
// status.acceleration outlives the pod it was read from, and during a rollout
// the first ready pod can still be one built from an older spec. Adding a GPU
// to a CPU service would otherwise judge the old CPU pod's "0 layers" against
// the new GPU request and warn about a fallback that never happened. So:
//   - nothing requested, or nothing known: no condition, since CPU serving by
//     design stays quiet and a stale diagnosis must not outlive its premise;
//   - no fresh read, or a read from a pod that was not given the accelerator:
//     leave the condition as it stands;
//   - otherwise judge that pod's load.
func (r *InferenceServiceReconciler) reconcileAcceleratorOffloadedCondition(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model, source *corev1.Pod) {
	acc := isvc.Status.Acceleration
	if acc == nil || !acceleratorRequested(isvc, model) {
		meta.RemoveStatusCondition(&isvc.Status.Conditions, ConditionAcceleratorOffloaded)
		return
	}
	if source == nil || !r.podGivenAccelerator(source, isvc, model) {
		return
	}

	now := metav1.NewTime(time.Now())
	if acc.LayersOffloaded != nil && *acc.LayersOffloaded > 0 {
		meta.SetStatusCondition(&isvc.Status.Conditions, metav1.Condition{
			Type:               ConditionAcceleratorOffloaded,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: isvc.Generation,
			LastTransitionTime: now,
			Reason:             ReasonLayersOffloaded,
			Message:            offloadedMessage(acc),
		})
		return
	}
	if acc.LayersOffloaded == nil {
		// No summary line. On the single-model server that means the engine
		// loaded the model without ever offloading (a CPU-only build prints no
		// summary). Router mode reaches Ready before it loads any model, so
		// there the same log means only "nothing loaded yet".
		if _, router := resolveBackend(isvc).(*LlamaCppRouterBackend); router {
			return
		}
	}

	message := noOffloadMessage(acc)
	transitioned := !meta.IsStatusConditionFalse(isvc.Status.Conditions, ConditionAcceleratorOffloaded)
	meta.SetStatusCondition(&isvc.Status.Conditions, metav1.Condition{
		Type:               ConditionAcceleratorOffloaded,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: isvc.Generation,
		LastTransitionTime: now,
		Reason:             ReasonNoLayersOffloaded,
		Message:            message,
	})
	// Warning event on transition only, so a service that stays on CPU emits
	// one event per episode instead of one per reconcile.
	if transitioned && r.Recorder != nil {
		r.Recorder.Eventf(isvc, nil, corev1.EventTypeWarning, ReasonNoLayersOffloaded, "Reconcile", "%s", message)
	}
}

// acceleratorRequested reports whether the service asked for its layers to run
// on an accelerator: it requests a GPU (device plugin or DRA claims) and does
// not itself turn offload off with a zero GPU-layer count in extraArgs. The
// controller's own --n-gpu-layers comes first on the command line and
// extraArgs last, so the user's value is the one llama.cpp keeps.
func acceleratorRequested(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) bool {
	if model == nil || !hasGPUPresent(isvc, model) {
		return false
	}
	return !extraArgsDisableOffload(isvc.Spec.ExtraArgs)
}

// gpuLayersFlags are the spellings llama.cpp accepts for the GPU layer count.
var gpuLayersFlags = []string{"-ngl", "--gpu-layers", "--n-gpu-layers"}

// extraArgsDisableOffload reports whether the last GPU-layer count extraArgs
// sets, in either the "--flag value" or "--flag=value" form, is zero: the user
// asked for CPU-only serving on a GPU pod, so zero offload is not a fallback.
func extraArgsDisableOffload(args []string) bool {
	value, found := "", false
	for i, a := range args {
		for _, flag := range gpuLayersFlags {
			if v, ok := strings.CutPrefix(a, flag+"="); ok {
				value, found = v, true
			} else if a == flag && i+1 < len(args) {
				value, found = args[i+1], true
			}
		}
	}
	return found && strings.TrimSpace(value) == "0"
}

// podGivenAccelerator reports whether pod was scheduled with the accelerator
// the service requests: a DRA claim, or the GPU extended resource the
// deployment builder puts on the runtime container (the same resolution,
// including gpuSharing, so a shared or partitioned seat counts).
func (r *InferenceServiceReconciler) podGivenAccelerator(pod *corev1.Pod, isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) bool {
	if len(pod.Spec.ResourceClaims) > 0 {
		return true
	}
	resourceName := gpuResourceNameForSpec(model)
	if sharing, err := resolveGPUSharing(isvc, model, r.GPUSharingSharedPool); err == nil {
		resourceName = sharing.resourceName
	}
	containerName := resolveBackend(isvc).ContainerName()
	for _, c := range pod.Spec.Containers {
		if c.Name != containerName {
			continue
		}
		if q, ok := c.Resources.Limits[resourceName]; ok && !q.IsZero() {
			return true
		}
		if q, ok := c.Resources.Requests[resourceName]; ok && !q.IsZero() {
			return true
		}
	}
	return false
}

func offloadedMessage(acc *inferencev1alpha1.AccelerationStatus) string {
	device := acc.Device
	if device == "" {
		device = "the accelerator"
	}
	if acc.LayersTotal != nil {
		return fmt.Sprintf("Engine offloaded %d/%d layers to %s", *acc.LayersOffloaded, *acc.LayersTotal, device)
	}
	return fmt.Sprintf("Engine offloaded %d layers to %s", *acc.LayersOffloaded, device)
}

// noOffloadMessage names what the engine saw, because the two causes are fixed
// in different places: a device the engine saw but put nothing on points at
// the load (layer count, device memory), while no device at all points at the
// pod (render group, device mount, an image without a GPU backend).
func noOffloadMessage(acc *inferencev1alpha1.AccelerationStatus) string {
	layers := "every layer is"
	if acc.LayersTotal != nil {
		layers = fmt.Sprintf("all %d layers are", *acc.LayersTotal)
	}
	if acc.Device != "" && acc.Device != "CPU" {
		return fmt.Sprintf("The pod was given an accelerator and the engine saw %s, but it offloaded 0 layers; "+
			"%s running on CPU. Check the GPU layer count and the device's free memory.", acc.Device, layers)
	}
	return fmt.Sprintf("The pod was given an accelerator but the engine found no usable GPU; %s running on CPU. "+
		"Check that the container can open the device (for Vulkan or ROCm, podSecurityContext.supplementalGroups "+
		"must include the host's render group) and that the runtime image has a GPU backend.", layers)
}

// readyRuntimePod returns the pod with the lowest name among those whose
// runtime container (the one named containerName) is Ready, or nil. The offload
// read is keyed on readiness because that is when the engine has finished
// loading and printed the offload summary; a not-ready pod may be mid-load and
// its log would understate the offload. The pick is by name, not list order,
// because the cache lists in no fixed order: with replicas that loaded
// differently, a first-in-list pick would flip status.acceleration and the
// AcceleratorOffloaded condition between them, and warn on every flip.
func readyRuntimePod(pods []corev1.Pod, containerName string) *corev1.Pod {
	var picked *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if !runtimeContainerIsReady(pod, containerName) {
			continue
		}
		if picked == nil || pod.Name < picked.Name {
			picked = pod
		}
	}
	return picked
}

// runtimeContainerIsReady reports whether pod's container named containerName
// is Ready.
func runtimeContainerIsReady(pod *corev1.Pod, containerName string) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName && cs.Ready {
			return true
		}
	}
	return false
}

// clampInt32 converts an int to int32, saturating at the int32 bounds. A layer
// count is small in practice, but the value comes from the container's own log
// text, so a corrupt or adversarial log must not panic the controller with an
// overflow; saturation keeps the field a sane non-negative count.
func clampInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}
