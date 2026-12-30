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

package enginecontainer

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// LlamaCppVMImage is the default image of a llamacpp service with
// spec.executor: vz: llama-server with llama.cpp's Metal backend over
// metal-virtio's Linux Metal (mtlv) library, built by make
// build-llmkube-vm-image from pkg/vm/guest. Upstream's llama.cpp images have
// no Linux Metal path. The tag is the llama.cpp commit the mtlv patch applies
// to (pkg/vm/guest/LLAMA_CPP_BASE_COMMIT).
const LlamaCppVMImage = "ghcr.io/defilantech/llmkube-llama-mtlv:b1b770d"

// VMGuestSocketPath is the unix socket the engine listens on inside the VM. It
// is in the VM's writable layer, which every run creates empty.
const VMGuestSocketPath = "/run/llmkube-engine.sock"

// VMModelGuestDir is where the VM mounts the directory holding the model
// file, read-only.
const VMModelGuestDir = "/models"

// CommandAndArgs returns the container's command and args from the spec,
// the runtime's own command (builtCommand, nil for a runtime whose image
// entrypoint is the server) and the args the runtime built. A nil result
// leaves the image's entrypoint or cmd in place.
//
// A custom entrypoint owns its args, but only where the runtime would
// otherwise have injected its own CLI: a bring-your-own launcher (e.g. a tuned
// vLLM image whose entrypoint dispatches serving modes) must not be handed
// `vllm serve <model> --host …`, so honor spec.args verbatim — then still
// append spec.extraArgs, the documented escape hatch — and let a custom-image
// server run under a native runtime purely to inherit its idle probe and
// metrics scraping without adopting its CLI.
//
// Runtimes that build no command (llamacpp, generic) serve via the image
// ENTRYPOINT plus generated args, so for them spec.command overrides the
// entrypoint only and the generated args still apply. Keying the verbatim path
// on spec.command alone started llama-server with no `--model` at all (#1842).
func CommandAndArgs(
	isvc *inferencev1alpha1.InferenceService, builtCommand, builtArgs []string,
) (command, args []string) {
	if len(isvc.Spec.Command) > 0 && builtCommand != nil {
		return isvc.Spec.Command, append(append([]string{}, isvc.Spec.Args...), isvc.Spec.ExtraArgs...)
	}
	command = builtCommand
	if len(isvc.Spec.Command) > 0 {
		command = isvc.Spec.Command
	}
	return command, builtArgs
}

// HubOfflineEnv is the serving container's env for spec.hubOffline. Both
// variables are set because huggingface_hub reads HF_HUB_OFFLINE with
// TRANSFORMERS_OFFLINE as its fallback, and transformers 4.41 and older read
// only the latter.
func HubOfflineEnv(isvc *inferencev1alpha1.InferenceService) []corev1.EnvVar {
	if isvc == nil || !ptr.Deref(isvc.Spec.HubOffline, false) {
		return nil
	}
	return []corev1.EnvVar{
		{Name: "HF_HUB_OFFLINE", Value: "1"},
		{Name: "TRANSFORMERS_OFFLINE", Value: "1"},
	}
}
