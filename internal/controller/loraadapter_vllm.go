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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// vllmAdapterResyncInterval bounds how long a pod that restarted or joined a
// vLLM service waits before the controller re-applies its adapters.
const vllmAdapterResyncInterval = 30 * time.Second

// vllmAllowedRuntimeLoraEnv gates vLLM's dynamic LoRA endpoints on the server.
const vllmAllowedRuntimeLoraEnv = "VLLM_ALLOW_RUNTIME_LORA_UPDATING"

// VLLMAdapterClient is the HTTP surface LoRAAdapterReconciler uses for vLLM's
// dynamic LoRA endpoints. Requests carry the bearer token when the target
// InferenceService requires one; tests inject a fake.
type VLLMAdapterClient interface {
	// ListAdapters returns the adapter id to root path map reported by GET
	// /v1/models; base model cards are excluded.
	ListAdapters(ctx context.Context, baseURL, apiKey string) (map[string]string, error)
	// LoadAdapter posts /v1/load_lora_adapter. inPlace sets load_inplace true
	// so an existing adapter at a different path is replaced.
	LoadAdapter(ctx context.Context, baseURL, apiKey, name, path string, inPlace bool) error
	// UnloadAdapter posts /v1/unload_lora_adapter; a 404 (not loaded) is not an
	// error.
	UnloadAdapter(ctx context.Context, baseURL, apiKey, name string) error
}

// vllmAdapterClient is the default HTTP-backed VLLMAdapterClient. It is
// stateless and safe for concurrent use.
type vllmAdapterClient struct {
	httpClient *http.Client
}

// NewVLLMAdapterClient builds a VLLMAdapterClient suitable for production.
func NewVLLMAdapterClient(c *http.Client) VLLMAdapterClient {
	return &vllmAdapterClient{httpClient: c}
}

func (c *vllmAdapterClient) ListAdapters(ctx context.Context, baseURL, apiKey string) (map[string]string, error) {
	body, err := c.do(ctx, http.MethodGet, baseURL, "/v1/models", apiKey, nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Parent string `json:"parent"`
			Root   string `json:"root"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decode vllm /v1/models: %w", err)
	}
	adapters := make(map[string]string, len(list.Data))
	for _, m := range list.Data {
		if m.ID == "" || m.Parent == "" {
			continue
		}
		adapters[m.ID] = m.Root
	}
	return adapters, nil
}

type vllmLoadAdapterRequest struct {
	LoraName    string `json:"lora_name"`
	LoraPath    string `json:"lora_path"`
	LoadInPlace bool   `json:"load_inplace,omitempty"`
}

func (c *vllmAdapterClient) LoadAdapter(ctx context.Context, baseURL, apiKey, name, path string, inPlace bool) error {
	_, err := c.do(ctx, http.MethodPost, baseURL, "/v1/load_lora_adapter", apiKey, vllmLoadAdapterRequest{
		LoraName:    name,
		LoraPath:    path,
		LoadInPlace: inPlace,
	})
	return err
}

func (c *vllmAdapterClient) UnloadAdapter(ctx context.Context, baseURL, apiKey, name string) error {
	_, err := c.do(ctx, http.MethodPost, baseURL, "/v1/unload_lora_adapter", apiKey, struct {
		LoraName string `json:"lora_name"`
	}{LoraName: name})
	var statusErr *vllmHTTPError
	if errors.As(err, &statusErr) && statusErr.code == http.StatusNotFound {
		return nil
	}
	return err
}

type vllmHTTPError struct {
	method string
	url    string
	status string
	code   int
	body   string
}

func (e *vllmHTTPError) Error() string {
	return fmt.Sprintf("vllm %s %s: %s: %s", e.method, e.url, e.status, e.body)
}

func (c *vllmAdapterClient) do(ctx context.Context, method, baseURL, path, apiKey string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal request: %w", err)
		}
		body = bytes.NewReader(buf)
	}
	url := strings.TrimRight(baseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vllm %s %s: %w", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return nil, &vllmHTTPError{method: method, url: url, status: resp.Status, code: resp.StatusCode, body: string(data)}
	}
	return data, nil
}

// VLLMReplicaURLResolver builds the per-pod base URLs of a vLLM
// InferenceService. Tests override it with httptest server URLs.
type VLLMReplicaURLResolver func(ctx context.Context, c client.Client, isvc *inferencev1alpha1.InferenceService) ([]string, error)

// defaultVLLMReplicaURLResolver lists the ready endpoints behind the
// InferenceService's Service. Dynamic adapter state lives in each vLLM process,
// so the reconciler must talk to every pod rather than the Service IP.
func defaultVLLMReplicaURLResolver(ctx context.Context, c client.Client, isvc *inferencev1alpha1.InferenceService) ([]string, error) {
	if isvc == nil {
		return nil, errors.New("nil InferenceService")
	}
	svcName := sanitizeDNSName(isvc.Name)
	slices := &discoveryv1.EndpointSliceList{}
	if err := c.List(ctx, slices,
		client.InNamespace(isvc.Namespace),
		client.MatchingLabels{"kubernetes.io/service-name": svcName}); err != nil {
		return nil, fmt.Errorf("list EndpointSlices for %s/%s: %w", isvc.Namespace, svcName, err)
	}
	return collectReadyReplicaURLs(slices, resolvedServingPort(isvc)), nil
}

// vllmDynamicLoraEnabled reports whether the target vLLM service will accept
// the dynamic load/unload endpoints: LoRA is enabled and runtime updating is on.
func vllmDynamicLoraEnabled(isvc *inferencev1alpha1.InferenceService) (bool, string) {
	cfg := isvc.Spec.VLLMConfig
	if !vllmLoraEnabled(cfg, isvc.Spec.ExtraArgs) {
		return false, fmt.Sprintf("referenced InferenceService/%s/%s does not have vLLM LoRA enabled: set spec.vllmConfig.enableLora: true "+
			"(or pass --enable-lora in spec.extraArgs)", isvc.Namespace, isvc.Name)
	}
	var envEntry *corev1.EnvVar
	for i := range isvc.Spec.Env {
		if isvc.Spec.Env[i].Name == vllmAllowedRuntimeLoraEnv {
			envEntry = &isvc.Spec.Env[i]
		}
	}
	dynamic := false
	if envEntry != nil {
		if envEntry.Value != "" {
			v := strings.TrimSpace(strings.ToLower(envEntry.Value))
			dynamic = v == "1" || v == "true"
		}
	} else {
		dynamic = cfg != nil && cfg.EnableLora != nil && *cfg.EnableLora &&
			!vllmExtraArgsSetsFlag(isvc.Spec.ExtraArgs, "no-enable-lora")
	}
	if !dynamic {
		return false, fmt.Sprintf("referenced InferenceService/%s/%s does not have dynamic LoRA updating enabled: set "+
			"spec.vllmConfig.enableLora: true, or set VLLM_ALLOW_RUNTIME_LORA_UPDATING=true in spec.env "+
			"(remove a false override)", isvc.Namespace, isvc.Name)
	}
	return true, ""
}

// resolveVLLMAdapterKey resolves the bearer token the target vLLM service
// requires. keyed reports whether the service requires one; an unresolvable
// keyed configuration returns an error naming what cannot be resolved.
func resolveVLLMAdapterKey(ctx context.Context, c client.Client, isvc *inferencev1alpha1.InferenceService) (string, error) {
	cliArgs := append([]string{}, isvc.Spec.ExtraArgs...)
	if len(isvc.Spec.Command) > 0 {
		cliArgs = append(cliArgs, isvc.Spec.Args...)
	}
	if val, found, templated := vllmAPIKeyFlag(cliArgs); found {
		if templated {
			return "", errors.New("--api-key in spec.extraArgs/spec.args uses a $(VAR) reference the controller cannot resolve; use spec.endpoint.apiKeySecretRef or a literal value")
		}
		if val == "" {
			return "", errors.New("--api-key in spec.extraArgs/spec.args has no value; use spec.endpoint.apiKeySecretRef or VLLM_API_KEY")
		}
		return val, nil
	}
	var envEntry *corev1.EnvVar
	for i := range isvc.Spec.Env {
		if isvc.Spec.Env[i].Name == vllmAPIKeyEnv {
			envEntry = &isvc.Spec.Env[i]
		}
	}
	if envEntry != nil {
		if envEntry.Value != "" {
			return envEntry.Value, nil
		}
		if envEntry.ValueFrom != nil && envEntry.ValueFrom.SecretKeyRef != nil {
			val, err := readSecretKey(ctx, c, isvc.Namespace, envEntry.ValueFrom.SecretKeyRef)
			return val, err
		}
		return "", fmt.Errorf("%s in spec.env cannot be resolved from a literal value or Secret key reference", vllmAPIKeyEnv)
	}
	if ref := endpointAPIKeyRef(isvc); ref != nil {
		val, err := readSecretKey(ctx, c, isvc.Namespace, ref)
		return val, err
	}
	if inferenceServiceRequiresAPIKey(isvc) {
		return "", errors.New("the InferenceService requires an API key in a form the controller cannot resolve; use spec.endpoint.apiKeySecretRef")
	}
	return "", nil
}

// vllmAPIKeyFlag extracts the value of --api-key from args. It reports found
// and templated when the value references an unresolved $(VAR); repeated flags
// follow argparse last-wins semantics.
func vllmAPIKeyFlag(args []string) (value string, found, templated bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		var v string
		switch {
		case a == "--api-key" || a == "--api_key":
			if i+1 < len(args) {
				v = args[i+1]
				i++
			}
		default:
			if rest, ok := strings.CutPrefix(a, "--api-key="); ok {
				v = rest
			} else if rest, ok := strings.CutPrefix(a, "--api_key="); ok {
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

func readSecretKey(ctx context.Context, c client.Client, namespace string, sel *corev1.SecretKeySelector) (string, error) {
	if sel == nil {
		return "", errors.New("nil SecretKeySelector")
	}
	if c == nil {
		return "", errors.New("no client for Secret lookup")
	}
	sec := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: sel.Name, Namespace: namespace}, sec); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("secret %s/%s not found", namespace, sel.Name)
		}
		return "", fmt.Errorf("get secret %s/%s: %w", namespace, sel.Name, err)
	}
	val, ok := sec.Data[sel.Key]
	if !ok {
		return "", fmt.Errorf("secret %s/%s has no key %q", namespace, sel.Name, sel.Key)
	}
	return string(val), nil
}

// reconcileVLLMLoad drives the per-pod vLLM adapter lifecycle: refuse when the
// service cannot accept dynamic loads, then make every ready pod serve the
// adapter and requeue to catch pod restarts and scale-up.
func (r *LoRAAdapterReconciler) reconcileVLLMLoad(
	ctx context.Context,
	logc ctrlLog,
	adapter *inferencev1alpha1.LoRAAdapter,
	isvc *inferencev1alpha1.InferenceService,
) (ctrl.Result, error) {
	before := adapter.DeepCopy().Status

	enabled, msg := vllmDynamicLoraEnabled(isvc)
	if !enabled {
		r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionFalse, LoRAReasonLoRADisabled, msg)
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonLoRADisabled, msg)
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionTrue, LoRAReasonLoRADisabled, msg)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
	}

	apiKey, err := resolveVLLMAdapterKey(ctx, r.Client, isvc)
	if err != nil {
		msg := fmt.Sprintf("cannot authenticate to InferenceService/%s/%s: %v", isvc.Namespace, isvc.Name, err)
		r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionFalse, LoRAReasonAPIKeyUnsupported, msg)
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonAPIKeyUnsupported, msg)
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionTrue, LoRAReasonAPIKeyUnsupported, msg)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
	}

	resolver := r.ReplicaURLResolver
	if resolver == nil {
		resolver = defaultVLLMReplicaURLResolver
	}
	urls, err := resolver(ctx, r.Client, isvc)
	if err != nil {
		r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionTrue, LoRAReasonReconcilerError, "spec is well-formed but pod endpoint resolution failed")
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonReconcilerError, err.Error())
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionTrue, LoRAReasonReconcilerError, err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
	}
	if len(urls) == 0 {
		r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionTrue, LoRAReasonReconcileSuccess, "InferenceService exists and is vllm")
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonNoReadyReplicas, "no ready pods for the referenced InferenceService")
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionFalse, LoRAReasonNoReadyReplicas, "waiting for ready pods")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
	}

	vc := r.VLLMClient
	if vc == nil {
		vc = NewVLLMAdapterClient(&http.Client{Timeout: 30 * time.Second})
	}

	var failures []string
	loadedAny := false
	for _, baseURL := range urls {
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		adapters, err := vc.ListAdapters(ctx, baseURL, apiKey)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: list adapters: %v", baseURL, err))
			continue
		}
		currentPath, present := adapters[adapter.Spec.Name]
		if present && (currentPath == adapter.Spec.Path ||
			(currentPath == "" && adapter.Status.LoadedPath == adapter.Spec.Path)) {
			continue
		}
		inPlace := present
		if err := vc.LoadAdapter(ctx, baseURL, apiKey, adapter.Spec.Name, adapter.Spec.Path, inPlace); err != nil {
			failures = append(failures, fmt.Sprintf("%s: load adapter: %v", baseURL, err))
			continue
		}
		loadedAny = true
	}
	if ctx.Err() != nil {
		return ctrl.Result{}, ctx.Err()
	}
	if len(failures) > 0 {
		msg := fmt.Sprintf("failed to load %q on %d of %d pods: %s",
			adapter.Spec.Name, len(failures), len(urls), strings.Join(failures, "; "))
		logc.Error(errors.New(msg), "vllm adapter load failed")
		r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionTrue, LoRAReasonReconcileSuccess, "InferenceService exists and is vllm")
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonLoadUnsuccessful, msg)
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionTrue, LoRAReasonLoadUnsuccessful, msg)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
	}

	if loadedAny || adapter.Status.LoadedPath != adapter.Spec.Path || adapter.Status.LastLoadedAt == nil {
		now := metav1.NewTime(r.Now())
		adapter.Status.LoadedPath = adapter.Spec.Path
		adapter.Status.LastLoadedAt = &now
	}
	r.setCondition(adapter, LoRAConditionAvailable, metav1.ConditionTrue, LoRAReasonReconcileSuccess, "InferenceService exists and is vllm")
	r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionTrue, LoRAReasonReconcileSuccess,
		fmt.Sprintf("loaded as %q at %s on %d ready pods", adapter.Spec.Name, adapter.Spec.Path, len(urls)))
	r.setCondition(adapter, LoRAConditionError, metav1.ConditionFalse, LoRAReasonReconcileSuccess, "no error")
	return ctrl.Result{RequeueAfter: vllmAdapterResyncInterval}, r.updateLoRAStatusIfChanged(ctx, adapter, &before)
}

// reconcileVLLMDelete asks every ready pod to unload the adapter. Unload
// errors are logged and surfaced on the still-extant CR; the finalizer is
// removed regardless, matching the SGLang delete contract.
func (r *LoRAAdapterReconciler) reconcileVLLMDelete(
	ctx context.Context,
	logc ctrlLog,
	adapter *inferencev1alpha1.LoRAAdapter,
	isvc *inferencev1alpha1.InferenceService,
) {
	enabled, _ := vllmDynamicLoraEnabled(isvc)
	if !enabled {
		return
	}
	apiKey, err := resolveVLLMAdapterKey(ctx, r.Client, isvc)
	if err != nil {
		logc.Error(err, "cannot resolve vLLM API key for unload; skipping", "loraAdapter", adapter.Name)
		return
	}
	resolver := r.ReplicaURLResolver
	if resolver == nil {
		resolver = defaultVLLMReplicaURLResolver
	}
	urls, err := resolver(ctx, r.Client, isvc)
	if err != nil {
		logc.Error(err, "cannot resolve vLLM pod endpoints for unload; skipping", "loraAdapter", adapter.Name)
		return
	}
	if len(urls) == 0 {
		return
	}
	vc := r.VLLMClient
	if vc == nil {
		vc = NewVLLMAdapterClient(&http.Client{Timeout: 30 * time.Second})
	}
	var failures []string
	for _, baseURL := range urls {
		if ctx.Err() != nil {
			break
		}
		if err := vc.UnloadAdapter(ctx, baseURL, apiKey, adapter.Spec.Name); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", baseURL, err))
		}
	}
	if len(failures) > 0 {
		msg := fmt.Sprintf("failed to unload %q on %d of %d pods: %s",
			adapter.Spec.Name, len(failures), len(urls), strings.Join(failures, "; "))
		logc.Error(errors.New(msg), "vllm /v1/unload_lora_adapter failed; dropping finalizer", "loraAdapter", adapter.Name)
		r.setCondition(adapter, LoRAConditionLoaded, metav1.ConditionFalse, LoRAReasonUnloadUnsuccessful, msg)
		r.setCondition(adapter, LoRAConditionError, metav1.ConditionTrue, LoRAReasonUnloadUnsuccessful, msg)
		_ = r.Status().Update(ctx, adapter)
	}
}

// updateLoRAStatusIfChanged writes status only when a periodic resync observed
// no change, avoiding a status write every interval.
func (r *LoRAAdapterReconciler) updateLoRAStatusIfChanged(
	ctx context.Context,
	adapter *inferencev1alpha1.LoRAAdapter,
	before *inferencev1alpha1.LoRAAdapterStatus,
) error {
	if before != nil && reflect.DeepEqual(*before, adapter.Status) {
		return nil
	}
	return r.Status().Update(ctx, adapter)
}
