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
	"os"
	"path"
	"strings"
	"testing"

	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// The radiance sample must pass what the webhook and the reconciler run on it
// (make validate-samples checks only the CRD schema), and every model it
// serves must be a .rad Model in the sample, staged under its file name.
func TestRadianceSampleRenders(t *testing.T) {
	raw, err := os.ReadFile("../../config/samples/inferenceservice_radiance.yaml")
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]inferencev1alpha1.Model{}
	var isvc *inferencev1alpha1.InferenceService
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			t.Fatal(err)
		}
		switch head.Kind {
		case "Model":
			var m inferencev1alpha1.Model
			if err := yaml.UnmarshalStrict([]byte(doc), &m); err != nil {
				t.Fatal(err)
			}
			models[m.Name] = m
		case "InferenceService":
			isvc = &inferencev1alpha1.InferenceService{}
			if err := yaml.UnmarshalStrict([]byte(doc), isvc); err != nil {
				t.Fatal(err)
			}
		}
	}
	if isvc == nil || isvc.Spec.Runtime != RuntimeRadiance || isvc.Spec.RadianceConfig == nil {
		t.Fatalf("the sample has no radiance InferenceService with a radianceConfig: %+v", isvc)
	}

	if err := validateRadianceConfig(isvc); err != nil {
		t.Fatalf("validateRadianceConfig: %v", err)
	}

	// Each served Model, keyed by the id it is served under, at the path the
	// staged file would have; the render only places the strings.
	additional := isvc.Spec.RadianceConfig.AdditionalModels
	served := make([]radianceModelPath, 0, 1+len(additional))
	served = append(served, radianceModelPath{Name: radianceServedID(isvc)})
	refs := make([]string, 0, 1+len(additional))
	refs = append(refs, isvc.Spec.ModelRef)
	for _, am := range additional {
		served = append(served, radianceModelPath{Name: am.Name})
		refs = append(refs, am.ModelRef)
	}
	for i, ref := range refs {
		m, ok := models[ref]
		if !ok {
			t.Fatalf("%s names Model %q, which the sample does not define", served[i].Name, ref)
		}
		if m.Spec.Format != "custom" || len(m.Spec.Files) == 0 || path.Ext(m.Spec.Files[0]) != ".rad" {
			t.Errorf("Model %s: format %q, files %v; a .rad Model is format custom with its .rad file first in spec.files",
				m.Name, m.Spec.Format, m.Spec.Files)
			continue
		}
		served[i].Path = "/models/" + m.Spec.Files[0]
	}

	port := (&RadianceBackend{}).DefaultPort()
	out, err := renderRadianceConfig(isvc, port, served)
	if err != nil {
		t.Fatalf("renderRadianceConfig: %v", err)
	}
	t.Logf("rendered:\n%s", out)
	var got struct {
		Server struct {
			Port int32 `yaml:"port"`
		} `yaml:"server"`
		Scheduler map[string]any            `yaml:"scheduler"`
		Models    map[string]map[string]any `yaml:"models"`
	}
	if err := yamlv3.Unmarshal(out, &got); err != nil {
		t.Fatalf("rendered config does not parse: %v", err)
	}
	if got.Server.Port != port {
		t.Errorf("server.port = %d, want %d", got.Server.Port, port)
	}
	for _, s := range served {
		if p := got.Models[s.Name]["model"]; p != s.Path {
			t.Errorf("models.%s.model = %v, want %s", s.Name, p, s.Path)
		}
	}
	if v, ok := got.Scheduler["warm-up"]; !ok || v != false {
		t.Errorf("scheduler.warm-up = %#v, want the sample's false", v)
	}
}
