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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	// Not sigs.k8s.io/yaml: it follows YAML 1.1 and would render a user's
	// `weight-prefetch: off` as `false`, silently changing Radiance settings.
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// RuntimeRadiance is the InferenceService.Spec.Runtime value that selects the
// Radiance backend.
const RuntimeRadiance = "radiance"

const (
	// radianceConfigDir is where the rendered config's ConfigMap is mounted.
	// A directory mount, not a subPath, so each pod keeps the file of the
	// immutable ConfigMap its template names.
	radianceConfigDir    = "/etc/llmkube/radiance"
	radianceConfigFile   = "config.yaml"
	radianceConfigVolume = "llmkube-radiance-config"
	radianceConfigLabel  = "inference.llmkube.dev/radiance-config"
	// radianceAdditionalPrefix names the volumes and mount paths of
	// spec.radianceConfig.additionalModels (radiance-m1, radiance-m2, ...).
	radianceAdditionalPrefix = "radiance-m"
	// radianceMaxRenderedBytes bounds what the operator writes, well under the
	// 1 MiB object limit of the ConfigMap that carries it.
	radianceMaxRenderedBytes = 512 << 10
	// radianceMaxConfigDepth bounds nesting in the user config. yaml.v3
	// re-indents every level, so output grows with the square of the depth:
	// 45 KB of nested flow mappings marshal to 162 MB (1.2 GB allocated)
	// before the rendered-size check could refuse them. Radiance's deepest
	// key (models.<id>.flex.kv.min-tokens) is 5 levels.
	radianceMaxConfigDepth = 16
	// radianceHealthPath answers without a key once Radiance is listening,
	// even with server.api-key-env set.
	radianceHealthPath = "/health"
)

// radianceConfigMapName is content-addressed: a config edit makes a new
// ConfigMap, so the pod template changes exactly when the config does and a
// running pod never sees a file it did not start with.
func radianceConfigMapName(isvc *inferencev1alpha1.InferenceService, data []byte) string {
	sum := sha256.Sum256(data)
	return sanitizeDNSName(isvc.Name) + "-radiance-" + hex.EncodeToString(sum[:])[:10]
}

// RadianceBackend runs Radiance (codeberg.org/Perire/radiance), an AMD GPU
// server for .rad model files. It reads one YAML file and takes no other
// command-line options, so everything the operator decides goes into the
// config LLMKube renders into a ConfigMap (renderRadianceConfig).
type RadianceBackend struct{}

func (b *RadianceBackend) ContainerName() string { return "radiance" }

// DefaultImage pins 2.4.1 by digest, the latest tag (same digest as latest) on
// Docker Hub 2026-12-03. It is built for amd64 only, and the 2.x CLI takes
// only --config. Its ENTRYPOINT is radiance, so there is no CommandBuilder.
func (b *RadianceBackend) DefaultImage() string {
	return "docker.io/stilldeadcode/radiance:2.4.1@sha256:35eeee1966e4f6e04173922e0acbe277ec6f3dc63f123adf43943273b7247db7"
}

func (b *RadianceBackend) DefaultPort() int32 { return 8000 }

// NeedsModelInit: the operator stages the .rad file Radiance serves.
func (b *RadianceBackend) NeedsModelInit() bool { return true }

func (b *RadianceBackend) SupportedArchitectures() []string { return []string{"amd64"} }

func (b *RadianceBackend) DefaultHPAMetric() string { return "vllm:num_requests_running" }

// IdleProbe: Radiance exports the vLLM-compatible vllm:num_requests_running
// gauge on /metrics. A server.api-key-env in the config gates /metrics, and
// the probe's error then counts the replica as busy.
func (b *RadianceBackend) IdleProbe(isvc *inferencev1alpha1.InferenceService, client *http.Client) func(ctx context.Context, baseURL string) (bool, error) {
	return (&VLLMBackend{}).IdleProbe(isvc, client)
}

// BuildArgs points Radiance at the rendered config. The model and draft paths
// go into that file, not argv, and spec.extraArgs is rejected by CEL.
func (b *RadianceBackend) BuildArgs(_ *inferencev1alpha1.InferenceService, _ *inferencev1alpha1.Model, _ string, _ string, _ int32) []string {
	return []string{"--config", radianceConfigDir + "/" + radianceConfigFile}
}

// BuildProbes follows upstream's compose healthcheck (GET /health, timeout 5s,
// start_period 15m): /health answers without a key once listening. Liveness is
// slower and more patient than readiness so a model swap does not restart the
// pod; scheduler.stuck-exit already ends a wedged engine.
func (b *RadianceBackend) BuildProbes(port int32) (*corev1.Probe, *corev1.Probe, *corev1.Probe) {
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: radianceHealthPath, Port: intstr.FromInt32(port)}}
	startup := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 90}
	liveness := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 30, TimeoutSeconds: 10, FailureThreshold: 3}
	readiness := &corev1.Probe{ProbeHandler: health, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 3}
	return startup, liveness, readiness
}

// radianceModelPath is one models: entry LLMKube writes: the id requests use
// and the .rad file's path inside the pod.
type radianceModelPath struct{ Name, Path string }

// radianceServedID is the primary models: key, the id spec.modelRef is served
// under. Other public names are Radiance aliases in the user's config.
func radianceServedID(isvc *inferencev1alpha1.InferenceService) string {
	return isvc.Spec.ModelRef
}

// radianceAdditionalModelRefs lists the Models a Radiance service serves
// beside spec.modelRef, for the Model watch mapping.
func radianceAdditionalModelRefs(isvc *inferencev1alpha1.InferenceService) []string {
	if isvc.Spec.RadianceConfig == nil {
		return nil
	}
	refs := make([]string, 0, len(isvc.Spec.RadianceConfig.AdditionalModels))
	for _, m := range isvc.Spec.RadianceConfig.AdditionalModels {
		refs = append(refs, m.ModelRef)
	}
	return refs
}

// radianceOperatorNames are the models: entries LLMKube writes a model: into.
func radianceOperatorNames(isvc *inferencev1alpha1.InferenceService) []string {
	names := []string{radianceServedID(isvc)}
	if cfg := isvc.Spec.RadianceConfig; cfg != nil {
		for _, m := range cfg.AdditionalModels {
			names = append(names, m.Name)
		}
	}
	return names
}

// radianceServedNames is every model id the Radiance process answers to:
// spec.modelRef, each additional model, each models: key in the user config
// and each of their aliases, deduplicated in first-seen order. A config that
// fails validateRadianceConfig is never rendered, so it contributes nothing.
func radianceServedNames(isvc *inferencev1alpha1.InferenceService) []string {
	var names []string
	add := func(n string) {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, n := range radianceOperatorNames(isvc) {
		add(n)
	}
	root, err := parseRadianceConfig(isvc)
	if err != nil {
		return names
	}
	if models := yamlMapValue(root, "models"); models != nil {
		for i := 0; i < len(models.Content); i += 2 {
			add(models.Content[i].Value)
			aliases := yamlMapValue(models.Content[i+1], "aliases")
			if aliases == nil || aliases.Kind != yaml.SequenceNode {
				continue
			}
			for _, a := range aliases.Content {
				if a.Kind == yaml.ScalarNode {
					add(a.Value)
				}
			}
		}
	}
	return names
}

// validateRadianceConfig checks spec.radianceConfig and the pod fields the
// radiance runtime claims. The webhook and the reconciler share it, so a
// config the webhook never saw (a webhook-less install) is still never
// rendered.
func validateRadianceConfig(isvc *inferencev1alpha1.InferenceService) error {
	_, err := parseRadianceConfig(isvc)
	return err
}

// parseRadianceConfig validates the service and returns the config's top-level
// mapping node, or nil for an empty config. The config is untrusted input
// parsed by the shared operator, so it is decoded to a yaml.Node (which never
// expands aliases) and anchors, aliases and merge keys are refused before
// anything decodes it further: alias expansion lets a few KB allocate
// ~100 MB.
func parseRadianceConfig(isvc *inferencev1alpha1.InferenceService) (*yaml.Node, error) {
	if err := validateRadiancePodFields(isvc); err != nil {
		return nil, err
	}
	if isvc.Spec.RadianceConfig == nil {
		return nil, nil
	}
	dec := yaml.NewDecoder(strings.NewReader(isvc.Spec.RadianceConfig.Config))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil // empty or comments only
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var next yaml.Node
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, errors.New("config must be one YAML document")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("config must be a YAML mapping")
	}
	if err := checkRadianceYAML(root, "", 0); err != nil {
		return nil, err
	}
	if err := checkRadianceOwnedKeys(isvc, root); err != nil {
		return nil, err
	}
	return root, nil
}

// checkRadianceYAML refuses what could reach the decoder or the merge in a
// form the owned-key checks cannot see: anchors, aliases, merge keys,
// non-string keys (a key like 1 turns a section into a map the checks do not
// match), duplicate keys (a second server: the checks would not look at) and
// nesting past radianceMaxConfigDepth.
func checkRadianceYAML(n *yaml.Node, at string, depth int) error {
	if depth > radianceMaxConfigDepth {
		return fmt.Errorf("%s: nested deeper than %d levels", yamlPathOrRoot(at), radianceMaxConfigDepth)
	}
	if n.Kind == yaml.AliasNode {
		return fmt.Errorf("%s: YAML aliases are not allowed", yamlPathOrRoot(at))
	}
	if n.Anchor != "" {
		return fmt.Errorf("%s: YAML anchors are not allowed (&%s)", yamlPathOrRoot(at), n.Anchor)
	}
	switch n.Kind {
	case yaml.MappingNode:
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if err := checkRadianceYAML(k, at, depth+1); err != nil {
				return err
			}
			if k.Kind == yaml.ScalarNode && k.ShortTag() == "!!merge" {
				return fmt.Errorf("%s: YAML merge keys (<<) are not allowed", yamlPathOrRoot(at))
			}
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return fmt.Errorf("%s: key %q is not a string; quote it", yamlPathOrRoot(at), k.Value)
			}
			if seen[k.Value] {
				return fmt.Errorf("%s: key is set twice", yamlPath(at, k.Value))
			}
			seen[k.Value] = true
			if err := checkRadianceYAML(n.Content[i+1], yamlPath(at, k.Value), depth+1); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkRadianceYAML(c, fmt.Sprintf("%s[%d]", yamlPathOrRoot(at), i), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRadianceOwnedKeys refuses keys LLMKube sets, and sections the merge
// could not combine with the mapping LLMKube generates for them.
func checkRadianceOwnedKeys(isvc *inferencev1alpha1.InferenceService, root *yaml.Node) error {
	for _, section := range []string{"server", "defaults", "models"} {
		if v := yamlMapValue(root, section); v != nil && v.Kind != yaml.MappingNode {
			return fmt.Errorf("%s must be a mapping: LLMKube merges its own %s settings into it", section, section)
		}
	}
	if server := yamlMapValue(root, "server"); server != nil {
		owned := map[string]string{
			"port":    "LLMKube sets it to the container port",
			"host":    "LLMKube sets it from spec.bindAddress",
			"api-key": "it would put the key in a ConfigMap; keep it in a Secret, expose it through spec.env and name that variable in server.api-key-env",
		}
		for _, k := range []string{"port", "host", "api-key"} {
			if yamlMapValue(server, k) != nil {
				return fmt.Errorf("server.%s cannot be set: %s", k, owned[k])
			}
		}
	}
	models := yamlMapValue(root, "models")
	if models == nil {
		return nil
	}
	served := radianceOperatorNames(isvc)
	for i := 0; i < len(models.Content); i += 2 {
		name, entry := models.Content[i].Value, models.Content[i+1]
		at := yamlPath("models", name)
		if slices.Contains(served, name) {
			if entry.Kind != yaml.MappingNode {
				return fmt.Errorf("%s must be a mapping: LLMKube writes the model file of this entry into it", at)
			}
			for _, k := range []string{"model", "pool"} {
				if yamlMapValue(entry, k) != nil {
					return fmt.Errorf("%s.%s cannot be set: LLMKube serves the staged Model file under this id", at, k)
				}
			}
			continue
		}
		// An entry LLMKube does not serve must name its own file or be a pool:
		// Radiance refuses one with neither at start. This is mostly a leftover
		// or misspelled id.
		if entry.Kind != yaml.MappingNode || (yamlMapValue(entry, "model") == nil && yamlMapValue(entry, "pool") == nil) {
			return fmt.Errorf("%s sets neither model nor pool, and LLMKube serves no Model under that id; "+
				"to give a served model another id, add it to models.%s.aliases",
				at, radianceServedID(isvc))
		}
	}
	return nil
}

// validateRadiancePodFields refuses extraVolumes and extraVolumeMounts that
// would collide with the config volume or the additional-model volumes.
func validateRadiancePodFields(isvc *inferencev1alpha1.InferenceService) error {
	for i, v := range isvc.Spec.ExtraVolumes {
		if v.Name == radianceConfigVolume || strings.HasPrefix(v.Name, radianceAdditionalPrefix) {
			return fmt.Errorf("spec.extraVolumes[%d]: name %q is reserved by the radiance runtime (%s, %s*)",
				i, v.Name, radianceConfigVolume, radianceAdditionalPrefix)
		}
	}
	for i, m := range isvc.Spec.ExtraVolumeMounts {
		if p := path.Clean(m.MountPath); p == radianceConfigDir || strings.HasPrefix(p, radianceConfigDir+"/") {
			return fmt.Errorf("spec.extraVolumeMounts[%d]: mountPath %q is at or under %s, where LLMKube mounts the radiance config",
				i, m.MountPath, radianceConfigDir)
		}
	}
	return nil
}

// renderRadianceConfig is the file Radiance reads: the user's config merged
// over what LLMKube generates (models[0] is spec.modelRef). Mappings merge key
// by key and any other user value replaces the generated one; the owned-key
// checks keep a user value from replacing a generated mapping. yaml.v3 sorts
// map keys, so equal input gives equal bytes and so an equal ConfigMap name.
// Comments in the user's YAML are not carried over.
func renderRadianceConfig(isvc *inferencev1alpha1.InferenceService, port int32, models []radianceModelPath) ([]byte, error) {
	root, err := parseRadianceConfig(isvc)
	if err != nil {
		return nil, err
	}

	server := map[string]any{"port": port}
	if isvc.Spec.BindAddress != "" {
		server["host"] = isvc.Spec.BindAddress
	}
	base := map[string]any{"server": server}
	// Under defaults:, which Radiance merges under every model, so a user's
	// per-model value still wins. Nothing is emitted when unset: Radiance's
	// own defaults apply.
	defaults := map[string]any{}
	if isvc.Spec.ContextSize != nil {
		defaults["max-model-len"] = *isvc.Spec.ContextSize
	}
	if isvc.Spec.ParallelSlots != nil {
		defaults["max-num-seqs"] = *isvc.Spec.ParallelSlots
	}
	if len(defaults) > 0 {
		base["defaults"] = defaults
	}
	served := map[string]any{}
	for _, m := range models {
		served[m.Name] = map[string]any{"model": m.Path}
	}
	base["models"] = served

	user := map[string]any{}
	if root != nil {
		if err := root.Decode(&user); err != nil {
			return nil, fmt.Errorf("decode config: %w", err)
		}
	}
	out, err := yaml.Marshal(mergeRadianceYAML(base, user))
	if err != nil {
		return nil, fmt.Errorf("render radiance config: %w", err)
	}
	if len(out) > radianceMaxRenderedBytes {
		return nil, fmt.Errorf("rendered radiance config is %d bytes, over the %d byte limit", len(out), radianceMaxRenderedBytes)
	}
	return out, nil
}

// mergeRadianceYAML returns base with over merged in: a key in both merges
// two mappings and otherwise takes over's value. Neither input is mutated.
func mergeRadianceYAML(base, over map[string]any) map[string]any {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range over {
		bm, bok := out[k].(map[string]any)
		om, ook := v.(map[string]any)
		if bok && ook {
			out[k] = mergeRadianceYAML(bm, om)
			continue
		}
		out[k] = v
	}
	return out
}

// yamlMapValue returns the value of key in mapping node m, or nil when m is
// not a mapping or has no such key.
func yamlMapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func yamlPath(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}

func yamlPathOrRoot(at string) string {
	if at == "" {
		return "config"
	}
	return at
}
