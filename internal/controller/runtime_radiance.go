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
	"cmp"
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
	// radianceMaxExpandedNodes caps the config's values with its aliases
	// expanded, checked before it is decoded: yaml.v3's own aliasing guard
	// still lets 64 KiB expand to millions. A real config is a few hundred.
	radianceMaxExpandedNodes = 1 << 16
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

// RadianceBackend runs Radiance (codeberg.org/StillDeadcode/radiance), an AMD GPU
// server for .rad model files. It reads one YAML file and takes no other
// command-line options, so everything the operator decides goes into the
// config LLMKube renders into a ConfigMap (renderRadianceConfig).
type RadianceBackend struct{}

func (b *RadianceBackend) ContainerName() string { return "radiance" }

// DefaultImage is empty: upstream releases too often for a pin here to stay
// current, so CEL requires spec.image. LLMKube renders the config for the 2.x
// CLI, which takes only --config. The image's ENTRYPOINT is radiance, so there
// is no CommandBuilder.
func (b *RadianceBackend) DefaultImage() string { return "" }

func (b *RadianceBackend) DefaultPort() int32 { return 8000 }

// NeedsModelInit: the operator stages the .rad file Radiance serves.
func (b *RadianceBackend) NeedsModelInit() bool { return true }

// SupportedArchitectures is nil: spec.image always bypasses the constraint.
func (b *RadianceBackend) SupportedArchitectures() []string { return nil }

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

// radianceServes reports whether the Radiance process answers to model id:
// spec.modelRef, an additional model, or a models: key or alias in the user
// config. A config that fails validateRadianceConfig is never rendered, so it
// adds no id.
func radianceServes(isvc *inferencev1alpha1.InferenceService, id string) bool {
	// The common case, answered without parsing the config.
	if slices.Contains(radianceOperatorNames(isvc), id) {
		return true
	}
	_, cfg, err := parseRadianceConfig(isvc)
	if err != nil {
		return false
	}
	models, _ := cfg["models"].(map[string]any)
	for key, v := range models {
		entry, _ := v.(map[string]any)
		aliases, _ := entry["aliases"].([]any)
		if key == id || slices.Contains(aliases, any(id)) {
			return true
		}
	}
	return false
}

// radianceUnservedModel explains why a router cannot address a radiance service
// as served, or returns "" when it can (or the service is not radiance).
func radianceUnservedModel(isvc *inferencev1alpha1.InferenceService, served string) string {
	if runtimeNameLabel(isvc) != RuntimeRadiance || radianceServes(isvc, served) {
		return ""
	}
	return fmt.Sprintf("Radiance InferenceService %q does not serve model %q, so every request would get a 404; "+
		"add it to models.%s.aliases in spec.radianceConfig.config, or list it in spec.radianceConfig.additionalModels",
		isvc.Name, served, radianceServedID(isvc))
}

// validateRadianceConfig checks spec.radianceConfig and the pod fields the
// radiance runtime claims. The webhook and the reconciler share it, so a
// config the webhook never saw (a webhook-less install) is still never
// rendered. Other runtimes have nothing to check.
func validateRadianceConfig(isvc *inferencev1alpha1.InferenceService) error {
	if isvc.Spec.Runtime != RuntimeRadiance {
		return nil
	}
	_, _, err := parseRadianceConfig(isvc)
	return err
}

// parseRadianceConfig validates the service and returns its config, with
// anchors, aliases and merge keys expanded, as a document node (for rendering:
// it holds the comments set off by a blank line from the first or last key)
// and decoded (for the checks), or nils for an empty config.
// The config is untrusted input parsed by the shared operator, so it is
// walked as a yaml.Node first (checkRadianceYAML), which bounds its expanded
// size and depth before the decoder expands anything.
func parseRadianceConfig(isvc *inferencev1alpha1.InferenceService) (*yaml.Node, map[string]any, error) {
	if err := validateRadiancePodFields(isvc); err != nil {
		return nil, nil, err
	}
	if isvc.Spec.RadianceConfig == nil {
		return nil, nil, nil
	}
	dec := yaml.NewDecoder(strings.NewReader(isvc.Spec.RadianceConfig.Config))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, nil // empty or comments only
		}
		return nil, nil, fmt.Errorf("parse config: %w", err)
	}
	var next yaml.Node
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("config must be one YAML document")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, errors.New("config must be a YAML mapping")
	}
	budget := radianceMaxExpandedNodes
	if err := checkRadianceYAML(root, "", 0, &budget); err != nil {
		return nil, nil, err
	}
	root = expandRadianceYAML(root)
	doc.Content[0] = root
	cfg := map[string]any{}
	if err := root.Decode(&cfg); err != nil {
		return nil, nil, fmt.Errorf("decode config: %w", err)
	}
	if err := checkRadianceOwnedKeys(isvc, cfg); err != nil {
		return nil, nil, err
	}
	return &doc, cfg, nil
}

// checkRadianceYAML refuses what the decoded value would hide from the
// owned-key checks: non-string keys (a key like 1 turns a section into a map
// the checks do not match) and duplicate keys (a second server: the decoder
// would keep one). It follows aliases, so the depth cap and the budget of
// values it spends apply to the config as decoded, before anything decodes
// it. A merge key (<<) is the one non-string key allowed, and must name what
// yaml.v3 would merge: the expansion replaces yaml.v3's own check, which would
// otherwise refuse a merged scalar.
func checkRadianceYAML(n *yaml.Node, at string, depth int, budget *int) error {
	if *budget--; *budget < 0 {
		return fmt.Errorf("config expands to more than %d values once its aliases are expanded", radianceMaxExpandedNodes)
	}
	if depth > radianceMaxConfigDepth {
		return fmt.Errorf("%s: nested deeper than %d levels", cmp.Or(at, "config"), radianceMaxConfigDepth)
	}
	switch n.Kind {
	case yaml.AliasNode:
		return checkRadianceYAML(n.Alias, at, depth, budget)
	case yaml.MappingNode:
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if err := checkRadianceYAML(k, at, depth+1, budget); err != nil {
				return err
			}
			if k.Kind == yaml.ScalarNode && k.ShortTag() == "!!merge" {
				if !radianceMergeable(n.Content[i+1]) {
					return fmt.Errorf("%s: << must merge a mapping or a list of mappings", cmp.Or(at, "config"))
				}
				if err := checkRadianceYAML(n.Content[i+1], at, depth, budget); err != nil {
					return err
				}
				continue
			}
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return fmt.Errorf("%s: key %q is not a string; quote it", cmp.Or(at, "config"), k.Value)
			}
			if seen[k.Value] {
				return fmt.Errorf("%s: key is set twice", yamlPath(at, k.Value))
			}
			seen[k.Value] = true
			if err := checkRadianceYAML(n.Content[i+1], yamlPath(at, k.Value), depth+1, budget); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkRadianceYAML(c, fmt.Sprintf("%s[%d]", cmp.Or(at, "config"), i), depth+1, budget); err != nil {
				return err
			}
		}
	}
	return nil
}

// radianceMergeable reports whether v, through aliases, is a mapping or a list
// of mappings.
func radianceMergeable(v *yaml.Node) bool {
	mapping := func(n *yaml.Node) bool {
		if n.Kind == yaml.AliasNode {
			n = n.Alias
		}
		return n.Kind == yaml.MappingNode
	}
	if v.Kind == yaml.AliasNode {
		v = v.Alias
	}
	if v.Kind == yaml.SequenceNode {
		return !slices.ContainsFunc(v.Content, func(c *yaml.Node) bool { return !mapping(c) })
	}
	return mapping(v)
}

// checkRadianceOwnedKeys refuses keys LLMKube sets, and sections the merge
// could not combine with the mapping LLMKube generates for them. It reads the
// expanded config, so a key pulled in through a merge key counts too.
func checkRadianceOwnedKeys(isvc *inferencev1alpha1.InferenceService, cfg map[string]any) error {
	for _, section := range []string{"server", "defaults", "models"} {
		if v, ok := cfg[section]; ok {
			if _, isMap := v.(map[string]any); !isMap {
				return fmt.Errorf("%s must be a mapping: LLMKube merges its own %s settings into it", section, section)
			}
		}
	}
	if server, ok := cfg["server"].(map[string]any); ok {
		for _, o := range []struct{ key, why string }{
			{"port", "LLMKube sets it to the container port"},
			{"host", "LLMKube sets it from spec.bindAddress"},
			{"api-key", "it would put the key in a ConfigMap; keep it in a Secret, expose it through spec.env and name that variable in server.api-key-env"},
		} {
			if _, set := server[o.key]; set {
				return fmt.Errorf("server.%s cannot be set: %s", o.key, o.why)
			}
		}
	}
	models, _ := cfg["models"].(map[string]any)
	served := radianceOperatorNames(isvc)
	for _, name := range slices.Sorted(maps.Keys(models)) {
		entry, isMap := models[name].(map[string]any)
		at := yamlPath("models", name)
		if slices.Contains(served, name) {
			if !isMap {
				return fmt.Errorf("%s must be a mapping: LLMKube writes the model file of this entry into it", at)
			}
			for _, k := range []string{"model", "pool"} {
				if _, set := entry[k]; set {
					return fmt.Errorf("%s.%s cannot be set: LLMKube serves the staged Model file under this id", at, k)
				}
			}
			continue
		}
		// An entry LLMKube does not serve must name its own file or be a pool:
		// Radiance refuses one with neither at start. This is mostly a leftover
		// or misspelled id.
		_, hasModel := entry["model"]
		_, hasPool := entry["pool"]
		if !isMap || (!hasModel && !hasPool) {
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
// checks keep a user value from replacing a generated mapping. The user's
// YAML is kept as written (mergeRadianceYAML); equal input gives equal bytes
// and so an equal ConfigMap name.
func renderRadianceConfig(isvc *inferencev1alpha1.InferenceService, port int32, models []radianceModelPath) ([]byte, error) {
	user, _, err := parseRadianceConfig(isvc)
	if err != nil {
		return nil, err
	}

	// Radiance binds 0.0.0.0 (IPv4 only) when host is unset, which an
	// IPv6-only cluster cannot reach. "::" is dual-stack there, as for vLLM
	// (#972): cpp-httplib clears IPV6_V6ONLY.
	server := map[string]any{"port": port, "host": cmp.Or(isvc.Spec.BindAddress, "::")}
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

	var gen yaml.Node
	if err := gen.Encode(base); err != nil {
		return nil, fmt.Errorf("render radiance config: %w", err)
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{&gen}}
	if user != nil {
		user.Content[0] = mergeRadianceYAML(&gen, user.Content[0])
		doc = user
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("render radiance config: %w", err)
	}
	if len(out) > radianceMaxRenderedBytes {
		return nil, fmt.Errorf("rendered radiance config is %d bytes, over the %d byte limit", len(out), radianceMaxRenderedBytes)
	}
	return out, nil
}

// mergeRadianceYAML returns over merged onto base: a key in both merges two
// mappings and otherwise takes over's node. over's keys keep their order and
// base-only keys follow. over's nodes are reused as they are, so the user's
// scalars (1.0, 0755, a date), styles and comments reach Radiance as written.
func mergeRadianceYAML(base, over *yaml.Node) *yaml.Node {
	if over == nil {
		return base
	}
	if base.Kind != yaml.MappingNode || over.Kind != yaml.MappingNode {
		return over
	}
	out := *over
	out.Content = nil
	for i := 0; i < len(over.Content); i += 2 {
		k, v := over.Content[i], over.Content[i+1]
		if b := radianceMapValue(base, k.Value); b != nil {
			v = mergeRadianceYAML(b, v)
		}
		out.Content = append(out.Content, k, v)
	}
	for i := 0; i < len(base.Content); i += 2 {
		if radianceMapValue(over, base.Content[i].Value) == nil {
			out.Content = append(out.Content, base.Content[i], base.Content[i+1])
		}
	}
	return &out
}

// radianceMapValue is the value of key in mapping m, or nil.
func radianceMapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// expandRadianceYAML returns a copy of n with aliases replaced by what they
// name and merge keys (<<) replaced by the keys they pull in, so the encoder
// writes plain YAML (a node round-trip would write "!!merge <<:"). A key set
// next to a merge key wins over it, and among merged mappings the first wins.
// checkRadianceYAML has already bounded the expanded size.
func expandRadianceYAML(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return expandRadianceYAML(n.Alias)
	}
	out := *n
	out.Anchor = ""
	out.Content = nil
	if n.Kind != yaml.MappingNode {
		for _, c := range n.Content {
			out.Content = append(out.Content, expandRadianceYAML(c))
		}
		return &out
	}
	set := map[string]bool{}
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].ShortTag() != "!!merge" {
			set[n.Content[i].Value] = true
		}
	}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], expandRadianceYAML(n.Content[i+1])
		if k.ShortTag() != "!!merge" {
			out.Content = append(out.Content, expandRadianceYAML(k), v)
			continue
		}
		sources := []*yaml.Node{v}
		if v.Kind == yaml.SequenceNode {
			sources = v.Content
		}
		for _, src := range sources {
			for j := 0; j+1 < len(src.Content); j += 2 {
				if key := src.Content[j].Value; !set[key] {
					set[key] = true
					out.Content = append(out.Content, src.Content[j], src.Content[j+1])
				}
			}
		}
	}
	return &out
}

func yamlPath(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}
