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
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

const (
	radTestPrimaryPath = "/models/f047232a7c24db73/inkling-2-mini-iq4r-v4.rad"
	radTestQwenPath    = "/radiance-m1/models/914951ec7d617dec/qwen3.8-27b-iq4r-s-v4.rad"
)

func radISvc(config string, mut func(*inferencev1alpha1.InferenceServiceSpec)) *inferencev1alpha1.InferenceService {
	isvc := &inferencev1alpha1.InferenceService{}
	isvc.Name = "inkling2-mini"
	isvc.Spec.Runtime = RuntimeRadiance
	isvc.Spec.ModelRef = "inkling2-mini"
	isvc.Spec.RadianceConfig = &inferencev1alpha1.RadianceConfig{
		Config:           config,
		AdditionalModels: []inferencev1alpha1.RadianceModel{{Name: "qwen-3.8", ModelRef: "qwen38-27b"}},
	}
	if mut != nil {
		mut(&isvc.Spec)
	}
	return isvc
}

func radPaths() []radianceModelPath {
	return []radianceModelPath{{Name: "inkling2-mini", Path: radTestPrimaryPath}, {Name: "qwen-3.8", Path: radTestQwenPath}}
}

// renderRadianceParsed renders and parses the result back with yaml.v3, so
// assertions are on what Radiance's parser sees, not on string layout.
func renderRadianceParsed(t *testing.T, isvc *inferencev1alpha1.InferenceService, port int32, models []radianceModelPath) map[string]any {
	t.Helper()
	out, err := renderRadianceConfig(isvc, port, models)
	if err != nil {
		t.Fatalf("renderRadianceConfig: %v", err)
	}
	var got map[string]any
	if err := yaml.Unmarshal(out, &got); err != nil {
		t.Fatalf("rendered config does not parse: %v\n%s", err, out)
	}
	return got
}

func TestRadianceBackendDefaults(t *testing.T) {
	b := &RadianceBackend{}
	if got := b.ContainerName(); got != "radiance" {
		t.Errorf("ContainerName = %q", got)
	}
	if got := b.DefaultImage(); got != "" {
		t.Errorf("DefaultImage = %q, want none: spec.image names the Radiance release", got)
	}
	if got := b.DefaultPort(); got != 8000 {
		t.Errorf("DefaultPort = %d", got)
	}
	if !b.NeedsModelInit() {
		t.Error("NeedsModelInit = false, want true")
	}
	if got := b.DefaultHPAMetric(); got != "vllm:num_requests_running" {
		t.Errorf("DefaultHPAMetric = %q", got)
	}
	// The ENTRYPOINT is radiance; a command override would replace it.
	if _, ok := any(b).(CommandBuilder); ok {
		t.Error("RadianceBackend implements CommandBuilder, want the image ENTRYPOINT")
	}
	// The paths and extraArgs never reach argv: Radiance takes only --config.
	isvc := radISvc("", func(s *inferencev1alpha1.InferenceServiceSpec) { s.ExtraArgs = []string{"--foo"} })
	got := b.BuildArgs(isvc, &inferencev1alpha1.Model{}, "/models/x.rad", "/draft/d.rad", 8000)
	if want := []string{"--config", "/etc/llmkube/radiance/config.yaml"}; !slices.Equal(got, want) {
		t.Errorf("BuildArgs = %v, want %v", got, want)
	}
}

func TestRadianceBackendProbes(t *testing.T) {
	startup, liveness, readiness := (&RadianceBackend{}).BuildProbes(8000)
	cases := []struct {
		name                       string
		probe                      *corev1.Probe
		period, timeout, threshold int32
	}{
		// 90 x 10s is upstream's 15m start_period.
		{"startup", startup, 10, 5, 90},
		{"liveness", liveness, 30, 10, 3},
		{"readiness", readiness, 10, 5, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.probe.HTTPGet
			if h == nil || h.Path != "/health" || h.Port.IntVal != 8000 {
				t.Fatalf("handler = %+v, want GET /health on 8000", tc.probe.ProbeHandler)
			}
			if tc.probe.PeriodSeconds != tc.period || tc.probe.TimeoutSeconds != tc.timeout || tc.probe.FailureThreshold != tc.threshold {
				t.Errorf("period/timeout/threshold = %d/%d/%d, want %d/%d/%d",
					tc.probe.PeriodSeconds, tc.probe.TimeoutSeconds, tc.probe.FailureThreshold, tc.period, tc.timeout, tc.threshold)
			}
		})
	}
}

func TestRadianceIdleProbe(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantIdle bool
		wantErr  bool
	}{
		{"idle at 0", 200, "vllm:num_requests_running{model_name=\"x\"} 0\n", true, false},
		{"busy at 2", 200, "vllm:num_requests_running{model_name=\"x\"} 2\n", false, false},
		{"busy when absent", 200, "radiance:kv_blocks_used 3\n", false, false},
		// What /metrics answers once server.api-key-env is set: the error
		// counts the replica as busy.
		{"error on 401", 401, "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			idle, err := (&RadianceBackend{}).IdleProbe(radISvc("", nil), srv.Client())(context.Background(), srv.URL)
			if (err != nil) != tc.wantErr || idle != tc.wantIdle {
				t.Errorf("idle, err = %v, %v; want idle %v, error %v", idle, err, tc.wantIdle, tc.wantErr)
			}
		})
	}
}

func TestRenderRadianceConfig(t *testing.T) {
	primaryOnly := []radianceModelPath{{Name: "inkling2-mini", Path: radTestPrimaryPath}}
	cases := []struct {
		name   string
		isvc   *inferencev1alpha1.InferenceService
		port   int32 // 8000 when unset
		models []radianceModelPath
		want   map[string]any
	}{
		{
			name: "minimal: only the port and the primary model",
			isvc: radISvc("", func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.RadianceConfig = nil
			}),
			models: primaryOnly,
			want: map[string]any{
				"server": map[string]any{"port": 8000, "host": "::"},
				"models": map[string]any{"inkling2-mini": map[string]any{"model": radTestPrimaryPath}},
			},
		},
		{
			name: "port, contextSize, parallelSlots and bindAddress",
			isvc: radISvc("", func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.RadianceConfig = nil
				s.ContextSize = ptrInt32(65536)
				s.ParallelSlots = ptrInt32(4)
				s.BindAddress = "0.0.0.0"
			}),
			port:   9000,
			models: primaryOnly,
			want: map[string]any{
				"server":   map[string]any{"port": 9000, "host": "0.0.0.0"},
				"defaults": map[string]any{"max-model-len": 65536, "max-num-seqs": 4},
				"models":   map[string]any{"inkling2-mini": map[string]any{"model": radTestPrimaryPath}},
			},
		},
		{
			name: "user mappings merge, user scalars replace, user-only sections kept",
			isvc: radISvc(`
server: {kernels: libr4d, api-key-env: RADIANCE_KEY}
defaults: {kv-cache-dtype: i8, max-model-len: 262144}
memory: {gpu-headroom-mib: 2048}
scheduler: {warm-up: false}
groups: {big: [qwen-3.8]}
models:
  inkling2-mini: {aliases: [inkling-2-mini, default], max-num-seqs: 8}
  qwen-3.8: {max-num-seqs: 6}
`, func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.ContextSize = ptrInt32(65536)
				s.ParallelSlots = ptrInt32(2)
			}),
			models: radPaths(),
			want: map[string]any{
				"server":    map[string]any{"port": 8000, "host": "::", "kernels": "libr4d", "api-key-env": "RADIANCE_KEY"},
				"defaults":  map[string]any{"kv-cache-dtype": "i8", "max-model-len": 262144, "max-num-seqs": 2},
				"memory":    map[string]any{"gpu-headroom-mib": 2048},
				"scheduler": map[string]any{"warm-up": false},
				"groups":    map[string]any{"big": []any{"qwen-3.8"}},
				"models": map[string]any{
					"inkling2-mini": map[string]any{"model": radTestPrimaryPath, "aliases": []any{"inkling-2-mini", "default"}, "max-num-seqs": 8},
					"qwen-3.8":      map[string]any{"model": radTestQwenPath, "max-num-seqs": 6},
				},
			},
		},
		{
			// sigs.k8s.io/yaml follows YAML 1.1 and turns these into false/true.
			name:   "YAML 1.1 words stay strings",
			isvc:   radISvc("defaults: {weight-prefetch: off}\nx: yes\n", nil),
			models: radPaths(),
			want: map[string]any{
				"server":   map[string]any{"port": 8000, "host": "::"},
				"defaults": map[string]any{"weight-prefetch": "off"},
				"x":        "yes",
				"models": map[string]any{
					"inkling2-mini": map[string]any{"model": radTestPrimaryPath},
					"qwen-3.8":      map[string]any{"model": radTestQwenPath},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port := cmp.Or(tc.port, 8000)
			if got := renderRadianceParsed(t, tc.isvc, port, tc.models); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("rendered\n%#v\nwant\n%#v", got, tc.want)
			}
		})
	}
}

// The user's YAML reaches Radiance as written: scalars keep their text, keys
// their order, comments stay, and merge keys are written out as plain keys.
func TestRenderRadianceConfigKeepsTheUserYAML(t *testing.T) {
	config := `# fleet
scheduler:
  zeta: 1.0 # stays 1.0
  mode: 0755
  since: 2026-01-01
  alpha: off
models:
  qwen-3.8: &q {kv-cache-dtype: i8}
  inkling2-mini:
    <<: *q
    kv-cache-dtype: bf16
`
	out, err := renderRadianceConfig(radISvc(config, nil), 8000, radPaths())
	if err != nil {
		t.Fatalf("renderRadianceConfig: %v", err)
	}
	for _, want := range []string{"# fleet", "zeta: 1.0 # stays 1.0", "mode: 0755", "since: 2026-01-01", "alpha: off"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("rendered config lost %q", want)
		}
	}
	if strings.Index(string(out), "zeta") > strings.Index(string(out), "alpha") {
		t.Error("rendered config reordered the user's keys")
	}
	if strings.Contains(string(out), "<<") || strings.Contains(string(out), "&q") {
		t.Error("rendered config kept a merge key or an anchor")
	}
	models := renderRadianceParsed(t, radISvc(config, nil), 8000, radPaths())["models"].(map[string]any)
	// A key set next to a merge key wins over the merged one.
	if got := models["inkling2-mini"].(map[string]any); got["kv-cache-dtype"] != "bf16" || got["model"] != radTestPrimaryPath {
		t.Errorf("models.inkling2-mini = %#v, want its own kv-cache-dtype and the staged model", got)
	}
	if q := models["qwen-3.8"].(map[string]any); q["kv-cache-dtype"] != "i8" || q["model"] != radTestQwenPath {
		t.Errorf("models.qwen-3.8 = %#v, want its own kv-cache-dtype and model", q)
	}
}

func TestRenderRadianceConfigDeterministic(t *testing.T) {
	render := func(config string) []byte {
		t.Helper()
		out, err := renderRadianceConfig(radISvc(config, nil), 8000, radPaths())
		if err != nil {
			t.Fatalf("renderRadianceConfig: %v", err)
		}
		return out
	}
	a := render("memory: {gpu-headroom-mib: 2048}\ndefaults: {kv-cache-dtype: i8, park: {ram: never}}\n")
	if b := render("memory: {gpu-headroom-mib: 2048}\ndefaults: {kv-cache-dtype: i8, park: {ram: never}}\n"); string(a) != string(b) {
		t.Errorf("two renders differ:\n%s\n---\n%s", a, b)
	}
	c := render("memory: {gpu-headroom-mib: 4096}\ndefaults: {kv-cache-dtype: i8, park: {ram: never}}\n")

	isvc := &inferencev1alpha1.InferenceService{}
	isvc.Name = "inkling.2-mini"
	nameA, nameC := radianceConfigMapName(isvc, a), radianceConfigMapName(isvc, c)
	if !regexp.MustCompile(`^inkling-2-mini-radiance-[0-9a-f]{10}$`).MatchString(nameA) {
		t.Errorf("radianceConfigMapName = %q, want <sanitized name>-radiance-<10 hex>", nameA)
	}
	if nameA != radianceConfigMapName(isvc, slices.Clone(a)) {
		t.Error("equal bytes give different ConfigMap names")
	}
	if nameA == nameC {
		t.Errorf("different configs share ConfigMap name %q", nameA)
	}
}

func TestRenderRadianceConfigSizeCap(t *testing.T) {
	isvc := radISvc("x-pad: "+strings.Repeat("a", radianceMaxRenderedBytes)+"\n", nil)
	if _, err := renderRadianceConfig(isvc, 8000, radPaths()); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("err = %v, want the rendered-size limit", err)
	}
}

func TestValidateRadianceConfig(t *testing.T) {
	rejected := []struct {
		name    string
		config  string
		mut     func(*inferencev1alpha1.InferenceServiceSpec)
		wantErr string
	}{
		{name: "not a mapping", config: "- a", wantErr: "mapping"},
		{name: "invalid YAML", config: "server: [", wantErr: "parse config"},
		{name: "two documents", config: "server: {}\n---\nmodels: {}\n", wantErr: "one YAML document"},
		// Owned keys are checked after anchors and merge keys are expanded.
		{name: "server.port through a merge key", config: "scheduler: &s {port: 9000}\nserver: {<<: *s}\n", wantErr: "server.port"},
		{name: "served model through a merge key", config: "models: {other: &o {model: /x.rad}, inkling2-mini: {<<: *o}}", wantErr: "models.inkling2-mini.model"},
		// yaml.v3 refuses these when it decodes a merge key itself; the
		// expansion runs first, so it has to refuse them too.
		{name: "merge of a scalar", config: "x-s: &s 1\nscheduler: {<<: *s}\n", wantErr: "scheduler: << must merge a mapping or a list of mappings"},
		{name: "merge of a list holding a scalar", config: "x-s: &s 1\nscheduler: {<<: [*s]}\n", wantErr: "scheduler: << must merge a mapping or a list of mappings"},
		{name: "self-referencing anchor", config: "scheduler: &s {loop: *s}", wantErr: "nested deeper than"},
		// A wide anchor referenced many times stays shallow and under yaml.v3's
		// aliasing ratio, so only the expansion budget refuses it.
		{name: "wide alias expansion", config: "scheduler:\n  a: &a [" + strings.TrimSuffix(strings.Repeat("x, ", 1000), ", ") + "]\n  b: [" +
			strings.TrimSuffix(strings.Repeat("*a, ", 100), ", ") + "]\n", wantErr: "expands to more than"},
		{name: "non-string key", config: "server: {1: x}", wantErr: `server: key "1" is not a string`},
		{name: "duplicate key", config: "server: {}\nserver: {port: 1}\n", wantErr: "server: key is set twice"},
		{name: "server null", config: "server: null", wantErr: "server must be a mapping"},
		{name: "defaults scalar", config: "defaults: 1", wantErr: "defaults must be a mapping"},
		{name: "models list", config: "models: []", wantErr: "models must be a mapping"},
		{name: "served entry null", config: "models: {inkling2-mini: ~}", wantErr: "models.inkling2-mini must be a mapping"},
		{name: "server.port", config: "server: {port: 9000}", wantErr: "server.port"},
		{name: "server.host", config: "server: {host: 0.0.0.0}", wantErr: "server.host"},
		{name: "server.api-key", config: "server: {api-key: hunter2}", wantErr: "server.api-key"},
		{name: "primary model", config: "models: {inkling2-mini: {model: /x.rad}}", wantErr: "models.inkling2-mini.model"},
		{name: "additional model", config: "models: {qwen-3.8: {model: /x.rad}}", wantErr: "models.qwen-3.8.model"},
		{name: "primary pool", config: "models: {inkling2-mini: {pool: [a]}}", wantErr: "models.inkling2-mini.pool"},
		{name: "unserved entry without model or pool", config: "models: {typo: {max-num-seqs: 4}}", wantErr: "models.typo sets neither model nor pool"},
		{name: "unserved entry null", config: "models: {typo: ~}", wantErr: "models.typo"},
		{name: "nested past the depth cap", config: strings.Repeat("{a: ", 9000) + "1" + strings.Repeat("}", 9000), wantErr: "nested deeper than"},
		{
			name: "extraVolumes config volume", wantErr: "spec.extraVolumes[0]",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.ExtraVolumes = []corev1.Volume{{Name: "llmkube-radiance-config"}}
			},
		},
		{
			name: "extraVolumes additional-model prefix", wantErr: "spec.extraVolumes[1]",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.ExtraVolumes = []corev1.Volume{{Name: "chat-templates"}, {Name: "radiance-m1-x"}}
			},
		},
		{
			name: "extraVolumeMounts under the config dir", wantErr: "spec.extraVolumeMounts[0]",
			mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
				s.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "v", MountPath: "/etc/llmkube/radiance/config.yaml"}}
			},
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRadianceConfig(radISvc(tc.config, tc.mut))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}

	accepted := []struct {
		name   string
		config string
		mut    func(*inferencev1alpha1.InferenceServiceSpec)
	}{
		{name: "empty", config: ""},
		{name: "comments only", config: "# nothing yet\n"},
		{name: "no radianceConfig", mut: func(s *inferencev1alpha1.InferenceServiceSpec) { s.RadianceConfig = nil }},
		{name: "server.api-key-env", config: "server: {api-key-env: RADIANCE_KEY}"},
		{name: "unserved pool entry", config: "models: {fast: {pool: [inkling2-mini]}}"},
		{name: "unserved entry with its own file", config: "models: {extra: {model: org/repo}}"},
		{name: "a quoted numeric key", config: `defaults: {"1": x}`},
		{name: "a mount beside the config dir", mut: func(s *inferencev1alpha1.InferenceServiceSpec) {
			s.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "v", MountPath: "/etc/llmkube/radiance-extra"}}
		}},
	}
	for _, tc := range accepted {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			if err := validateRadianceConfig(radISvc(tc.config, tc.mut)); err != nil {
				t.Errorf("err = %v, want nil", err)
			}
		})
	}
}

// A few KB of nested aliases would expand to gigabytes if anything decoded
// them; validation must refuse them from the yaml.Node without expanding.
func TestValidateRadianceConfigAliasBomb(t *testing.T) {
	var b strings.Builder
	b.WriteString("l0: &l0 [lol, lol, lol, lol, lol, lol, lol, lol, lol, lol]\n")
	for i := 1; i < 70; i++ {
		fmt.Fprintf(&b, "l%d: &l%d [", i, i)
		for j := range 10 {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "*l%d", i-1)
		}
		b.WriteString("]\n")
	}
	if b.Len() < 4<<10 {
		t.Fatalf("bomb is %d bytes, want ~5 KB", b.Len())
	}
	start := time.Now()
	err := validateRadianceConfig(radISvc(b.String(), nil))
	if err == nil {
		t.Fatal("alias bomb accepted")
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("rejecting the alias bomb took %v", d)
	}
	if _, err := renderRadianceConfig(radISvc(b.String(), nil), 8000, radPaths()); err == nil {
		t.Error("renderRadianceConfig accepted the alias bomb")
	}
}

func TestRadianceServes(t *testing.T) {
	cases := []struct {
		name         string
		config       string
		serves, lack []string
	}{
		{
			name: "primary, additional, user keys and aliases",
			config: `models:
  inkling2-mini: {aliases: [inkling-2-mini, default]}
  qwen-3.8: {aliases: [qwen]}
  fast: {pool: [inkling2-mini], aliases: [quick]}
`,
			serves: []string{"inkling2-mini", "qwen-3.8", "fast", "quick", "inkling-2-mini", "default", "qwen"},
			lack:   []string{"models", "slow"},
		},
		{name: "no config", serves: []string{"inkling2-mini", "qwen-3.8"}, lack: []string{"default"}},
		{name: "invalid config yields only the operator names", config: "models: {inkling2-mini: {aliases: [x]}}\nserver: {port: 1}\n",
			serves: []string{"inkling2-mini", "qwen-3.8"}, lack: []string{"x"}},
		{name: "YAML aliases are expanded", config: "models: {inkling2-mini: {aliases: &a [x]}, other: {model: m, aliases: *a}}",
			serves: []string{"inkling2-mini", "qwen-3.8", "x", "other"}, lack: []string{"m"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := radISvc(tc.config, nil)
			for _, id := range tc.serves {
				if !radianceServes(isvc, id) {
					t.Errorf("radianceServes(%q) = false, want true", id)
				}
			}
			for _, id := range tc.lack {
				if radianceServes(isvc, id) {
					t.Errorf("radianceServes(%q) = true, want false", id)
				}
			}
		})
	}
}

// A comment above the first key and one after the last, each set off by a blank
// line, belong to the YAML document rather than to a key; they stay too.
func TestRenderRadianceConfigKeepsDocumentComments(t *testing.T) {
	config := "# fleet notes\n\nscheduler:\n  warm-up: false\n\n# end of fleet\n"
	out, err := renderRadianceConfig(radISvc(config, nil), 8000, radPaths())
	if err != nil {
		t.Fatalf("renderRadianceConfig: %v", err)
	}
	for _, want := range []string{"# fleet notes", "# end of fleet"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("rendered config lost %q:\n%s", want, out)
		}
	}
}

// expandRadianceYAML replaces yaml.v3's own merge-key handling, so it must
// resolve the same values: a key set beside << wins wherever it sits, and in
// <<: [...] the first source that sets a key wins.
func TestExpandRadianceYAMLMatchesYAMLv3(t *testing.T) {
	for _, src := range []string{
		"a: &a {x: 1, y: 1}\nb: {<<: *a, x: 2}\n",
		"a: &a {x: 1, y: 1}\nb: {x: 2, <<: *a}\n",
		"a: &a {x: 1}\nc: &c {x: 3, z: 3}\nb: {<<: [*a, *c]}\n",
		"a: &a {x: 1}\nb: &b {<<: *a, y: 2}\nc: {<<: *b, x: 4}\n",
	} {
		var want map[string]any
		if err := yaml.Unmarshal([]byte(src), &want); err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		var got map[string]any
		if err := expandRadianceYAML(doc.Content[0]).Decode(&got); err != nil {
			t.Fatalf("%q: decode expanded: %v", src, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q expands to %v, yaml.v3 decodes %v", src, got, want)
		}
	}
	// The cases above only bite if yaml.v3 itself resolves them this way.
	var first map[string]map[string]int
	if err := yaml.Unmarshal([]byte("a: &a {x: 1}\nc: &c {x: 3}\nb: {x: 2, <<: [*a, *c]}\nd: {<<: [*a, *c]}\n"), &first); err != nil {
		t.Fatal(err)
	}
	if first["b"]["x"] != 2 || first["d"]["x"] != 1 {
		t.Errorf("yaml.v3 resolved b.x = %d, d.x = %d; want the explicit 2 and the first source's 1", first["b"]["x"], first["d"]["x"])
	}
}
