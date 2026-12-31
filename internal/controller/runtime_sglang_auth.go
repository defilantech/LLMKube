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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const (
	sglangAPIKeyVolume     = "sglang-endpoint-key"       //nolint:gosec // G101: volume name, not a credential value
	sglangAPIKeyDir        = "/run/llmkube-endpoint-key" //nolint:gosec // G101: mount path, not a credential value
	sglangAPIKeyConfigPath = sglangAPIKeyDir + "/config.yaml"

	// sglangAdminAPIKeyEnv is the native env var SGLang v1.0.0+ reads when
	// --admin-api-key is not passed on the command line. Admin routes
	// (/load_lora_adapter, /unload_lora_adapter, weight transfer, profiling)
	// return 403 unless an admin key is configured (#2776).
	sglangAdminAPIKeyEnv = "SGLANG_ADMIN_API_KEY" //nolint:gosec // G101: env var name, not a credential value

	sglangAdminAPIKeySecretSuffix = "-sglang-admin-key" //nolint:gosec // G101: Secret name suffix, not a credential value
	sglangAdminAPIKeySecretKey    = "admin-api-key"     //nolint:gosec // G101: Secret data key name, not a credential value
	sglangAdminAPIKeyBytes        = 32

	// ReasonSGLangAdminKeySecretNotManaged is the SchedulingStatus set when a
	// foreign Secret occupies <isvc>-sglang-admin-key.
	ReasonSGLangAdminKeySecretNotManaged       = "SGLangAdminKeySecretNotManaged" //nolint:gosec // G101: status reason, not a credential value
	sglangAdminKeySecretNotManagedRequeueAfter = 30 * time.Second
)

// JSON is valid YAML and quotes arbitrary Secret bytes without interpolation.
// SGLang's --config parser supports this in v0.5.15.post1, v0.5.22, and v1.0.1.
// Merge a user's config because SGLang accepts only one config file; explicit
// CLI flags keep their precedence. SGLang v1.0.0+ also redacts api_key and
// admin_api_key from /server_info, logs, and launch_command (CVE-2026-15977).
//
//nolint:gosec // G101: launcher source reads a Secret-backed env var; contains no credential value.
const sglangAPIKeyLauncher = `import json, os, sys
path = sys.argv[1]
args = sys.argv[2:]
config = {}
user_configs = []
remaining = []
i = 0
while i < len(args):
    arg = args[i]
    if arg == "--config":
        if i + 1 == len(args):
            raise SystemExit("missing SGLang config path")
        value = args[i + 1]
        i += 2
    elif arg.startswith("--config="):
        value = arg.split("=", 1)[1]
        i += 1
    else:
        remaining.append(arg)
        i += 1
        continue
    if value != path:
        user_configs.append(value)
if len(user_configs) > 1:
    raise SystemExit("multiple SGLang config files are not supported")
if user_configs:
    import yaml
    with open(user_configs[0]) as source:
        config = yaml.safe_load(source) or {}
    if not isinstance(config, dict):
        raise SystemExit("SGLang config must contain a mapping")
key = os.environ.pop("LLMKUBE_API_KEY")
if not key:
    raise SystemExit("SGLang endpoint API key must not be empty")
config.pop("api_key", None)
config["api-key"] = key
os.umask(0o077)
with open(path, "w") as target:
    json.dump(config, target, default=str)
os.execv(sys.executable, [sys.executable, "-m", "sglang.launch_server", "--config", path] + remaining)
`

func configureSGLangAPIKey(deployment *appsv1.Deployment, isvc *inferencev1alpha1.InferenceService) {
	if isvc.Spec.Runtime != RuntimeSGLANG || len(isvc.Spec.Command) > 0 || endpointAPIKeyRef(isvc) == nil {
		return
	}
	pod := &deployment.Spec.Template.Spec
	container := &pod.Containers[0]
	container.Command = []string{"python3", "-c", sglangAPIKeyLauncher, sglangAPIKeyConfigPath}
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name: sglangAPIKeyVolume, MountPath: sglangAPIKeyDir,
	})
	// A dedicated tmpfs works with readOnlyRootFilesystem and keeps the key
	// off the container's writable layer. No other container mounts it.
	limit := resource.MustParse("1Mi")
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: sglangAPIKeyVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory, SizeLimit: &limit,
		}},
	})
}

func sglangAdminKeySecretName(isvcName string) string {
	return isvcName + sglangAdminAPIKeySecretSuffix
}

// sglangLoRAEnabled reports whether an SGLang InferenceService configures LoRA
// support (typed SGLangConfig LoRA fields or --enable-lora / --lora-paths in
// extraArgs/args). Only LoRA-enabled SGLang services receive an operator-managed
// admin key so non-LoRA services keep SGLang v1.0.0+ admin routes hard-disabled
// with 403 (#2776).
func sglangLoRAEnabled(isvc *inferencev1alpha1.InferenceService) bool {
	if isvc == nil || isvc.Spec.Runtime != RuntimeSGLANG {
		return false
	}
	if cfg := isvc.Spec.SGLangConfig; cfg != nil {
		if len(cfg.LoraAdapters) > 0 || len(cfg.LoraModules) > 0 ||
			cfg.MaxLoraRank != nil || len(cfg.LoraTargetModules) > 0 {
			return true
		}
	}
	if hasMatchingExtraArg(isvc.Spec.ExtraArgs, "enable-lora") ||
		hasMatchingExtraArg(isvc.Spec.ExtraArgs, "lora-paths") {
		return true
	}
	if len(isvc.Spec.Command) > 0 &&
		(hasMatchingExtraArg(isvc.Spec.Args, "enable-lora") ||
			hasMatchingExtraArg(isvc.Spec.Args, "lora-paths")) {
		return true
	}
	return false
}

// sglangHasUserAdminKey reports whether the user already supplies an SGLang
// admin API key via --admin-api-key in extraArgs/args or SGLANG_ADMIN_API_KEY
// in spec.env.
func sglangHasUserAdminKey(isvc *inferencev1alpha1.InferenceService) bool {
	if isvc == nil {
		return false
	}
	if hasMatchingExtraArg(isvc.Spec.ExtraArgs, "admin-api-key") ||
		hasMatchingExtraArg(isvc.Spec.ExtraArgs, "admin_api_key") {
		return true
	}
	if len(isvc.Spec.Command) > 0 &&
		(hasMatchingExtraArg(isvc.Spec.Args, "admin-api-key") ||
			hasMatchingExtraArg(isvc.Spec.Args, "admin_api_key")) {
		return true
	}
	return slices.ContainsFunc(isvc.Spec.Env, func(e corev1.EnvVar) bool {
		return e.Name == sglangAdminAPIKeyEnv
	})
}

// sglangNeedsManagedAdminKey reports whether LLMKube should generate and wire
// a per-service SGLANG_ADMIN_API_KEY Secret so LoRAAdapter can authenticate to
// SGLang v1.0.0+ admin endpoints without requiring manual Secret setup.
func sglangNeedsManagedAdminKey(isvc *inferencev1alpha1.InferenceService) bool {
	return sglangLoRAEnabled(isvc) && len(isvc.Spec.Command) == 0 && !sglangHasUserAdminKey(isvc)
}

func sglangAdminKeySecretManagedBy(s *corev1.Secret, isvc *inferencev1alpha1.InferenceService) bool {
	if s == nil || isvc == nil {
		return false
	}
	return s.Labels[inferencev1alpha1.LabelManagedBy] == inferencev1alpha1.ManagedByController &&
		metav1.IsControlledBy(s, isvc)
}

// sglangAdminKeySecretNotManagedError reports a Secret occupying
// <isvc>-sglang-admin-key that the controller did not create for this
// InferenceService. Refusing to adopt it stops someone who can create Secrets
// without reading them from planting a known admin token (mirrors #1957).
type sglangAdminKeySecretNotManagedError struct {
	key types.NamespacedName
}

func (e *sglangAdminKeySecretNotManagedError) Error() string {
	return fmt.Sprintf("Secret %s exists without the label %s=%s and controller ownerReference for this InferenceService, "+
		"so the controller did not create it and will not use it as SGLANG_ADMIN_API_KEY. "+
		"Delete it so the controller can recreate it, or set SGLANG_ADMIN_API_KEY explicitly in spec.env",
		e.key, inferencev1alpha1.LabelManagedBy, inferencev1alpha1.ManagedByController)
}

// ensureSGLangAdminKeySecret creates the per-service SGLANG_ADMIN_API_KEY
// Secret when missing. An existing managed Secret owned by isvc is left
// untouched so operators can rotate the token in place; deleting it causes the
// next reconcile to generate a fresh token. An existing unmanaged or foreign
// Secret is refused rather than adopted.
func (r *InferenceServiceReconciler) ensureSGLangAdminKeySecret(ctx context.Context, isvc *inferencev1alpha1.InferenceService) error {
	key := types.NamespacedName{Name: sglangAdminKeySecretName(isvc.Name), Namespace: isvc.Namespace}
	existing := &corev1.Secret{}
	err := r.Get(ctx, key, existing)
	if err == nil {
		if !sglangAdminKeySecretManagedBy(existing, isvc) {
			return &sglangAdminKeySecretNotManagedError{key: key}
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get SGLang admin key Secret %s: %w", key, err)
	}

	raw := make([]byte, sglangAdminAPIKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("generate SGLang admin key: %w", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: isvc.Namespace,
			Labels: map[string]string{
				inferencev1alpha1.LabelManagedBy: inferencev1alpha1.ManagedByController,
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			sglangAdminAPIKeySecretKey: []byte(hex.EncodeToString(raw)),
		},
	}
	if err := setControllerReferenceUnblocked(isvc, secret, r.Scheme); err != nil {
		return fmt.Errorf("set controller reference on SGLang admin key Secret %s: %w", key, err)
	}
	err = r.Create(ctx, secret)
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create SGLang admin key Secret %s: %w", key, err)
	}
	if err := r.Get(ctx, key, existing); err != nil {
		return fmt.Errorf("get SGLang admin key Secret %s: %w", key, err)
	}
	if !sglangAdminKeySecretManagedBy(existing, isvc) {
		return &sglangAdminKeySecretNotManagedError{key: key}
	}
	return nil
}

// resolveSGLangAdminKey resolves the bearer token for SGLang v1.0.0+ admin
// routes (/load_lora_adapter, /unload_lora_adapter). configured reports whether
// an admin key is configured on the InferenceService (user flag, user env, or
// operator-managed Secret). When configured is false, the caller falls back to
// unauthenticated calls (matching pre-1.0 SGLang or a mock test server) unless
// an endpoint API key blocks it.
func resolveSGLangAdminKey(ctx context.Context, c client.Client, isvc *inferencev1alpha1.InferenceService) (key string, configured bool, err error) {
	cliArgs := append([]string{}, isvc.Spec.ExtraArgs...)
	if len(isvc.Spec.Command) > 0 {
		cliArgs = append(cliArgs, isvc.Spec.Args...)
	}
	if val, found, templated := sglangAdminAPIKeyFlag(cliArgs); found {
		if templated {
			return "", true, errors.New("--admin-api-key in spec.extraArgs/spec.args uses a $(VAR) reference the controller cannot resolve; set SGLANG_ADMIN_API_KEY via spec.env secretKeyRef instead")
		}
		if val == "" {
			return "", true, errors.New("--admin-api-key in spec.extraArgs/spec.args has no value; set SGLANG_ADMIN_API_KEY in spec.env")
		}
		return val, true, nil
	}
	var envEntry *corev1.EnvVar
	for i := range isvc.Spec.Env {
		if isvc.Spec.Env[i].Name == sglangAdminAPIKeyEnv {
			envEntry = &isvc.Spec.Env[i]
		}
	}
	if envEntry != nil {
		if envEntry.Value != "" {
			return envEntry.Value, true, nil
		}
		if envEntry.ValueFrom != nil && envEntry.ValueFrom.SecretKeyRef != nil {
			val, err := readSecretKey(ctx, c, isvc.Namespace, envEntry.ValueFrom.SecretKeyRef)
			if err != nil {
				return "", true, err
			}
			if val == "" {
				return "", true, fmt.Errorf("secret %s/%s key %q for %s is empty", isvc.Namespace, envEntry.ValueFrom.SecretKeyRef.Name, envEntry.ValueFrom.SecretKeyRef.Key, sglangAdminAPIKeyEnv)
			}
			return val, true, nil
		}
		return "", true, fmt.Errorf("%s in spec.env cannot be resolved from a literal value or Secret key reference", sglangAdminAPIKeyEnv)
	}
	if sglangNeedsManagedAdminKey(isvc) {
		if c == nil {
			return "", true, errors.New("no client for managed SGLang admin key Secret lookup")
		}
		secKey := types.NamespacedName{Name: sglangAdminKeySecretName(isvc.Name), Namespace: isvc.Namespace}
		sec := &corev1.Secret{}
		if err := c.Get(ctx, secKey, sec); err != nil {
			if apierrors.IsNotFound(err) {
				return "", true, fmt.Errorf("managed SGLang admin key Secret %s not found yet; waiting for InferenceService controller", secKey)
			}
			return "", true, fmt.Errorf("get managed SGLang admin key Secret %s: %w", secKey, err)
		}
		if !sglangAdminKeySecretManagedBy(sec, isvc) {
			return "", true, &sglangAdminKeySecretNotManagedError{key: secKey}
		}
		val := string(sec.Data[sglangAdminAPIKeySecretKey])
		if val == "" {
			return "", true, fmt.Errorf("managed SGLang admin key Secret %s has empty key %q", secKey, sglangAdminAPIKeySecretKey)
		}
		return val, true, nil
	}
	return "", false, nil
}

// sglangAdminAPIKeyFlag extracts the value of --admin-api-key / --admin_api_key
// from args using argparse last-wins semantics.
func sglangAdminAPIKeyFlag(args []string) (value string, found, templated bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		var v string
		switch {
		case a == "--admin-api-key" || a == "--admin_api_key":
			if i+1 < len(args) {
				v = args[i+1]
				i++
			}
		default:
			if rest, ok := strings.CutPrefix(a, "--admin-api-key="); ok {
				v = rest
			} else if rest, ok := strings.CutPrefix(a, "--admin_api_key="); ok {
				v = rest
			} else {
				continue
			}
		}
		found = true
		if strings.Contains(v, "$(") {
			value, templated = "", true
			continue
		}
		value, templated = v, false
	}
	return value, found, templated
}
