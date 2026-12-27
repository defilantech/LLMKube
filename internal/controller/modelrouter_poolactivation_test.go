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
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

var modelRouterPoolActivationCRDs = []string{
	"../../config/crd/bases/inference.llmkube.dev_modelrouters.yaml",
	"../../charts/llmkube/templates/crds/modelrouters.yaml",
}

func modelRouterPoolActivationProp(t *testing.T, crdPath string) apiextensionsv1.JSONSchemaProps {
	t.Helper()
	raw, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatalf("read %s: %v", crdPath, err)
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "{{") {
			continue
		}
		kept = append(kept, line)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal([]byte(strings.Join(kept, "\n")), &crd); err != nil {
		t.Fatalf("decode %s: %v", crdPath, err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha1" || v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		spec := v.Schema.OpenAPIV3Schema.Properties["spec"]
		rules, ok := spec.Properties["rules"]
		if !ok || rules.Items == nil || rules.Items.Schema == nil {
			t.Fatalf("%s: no spec.rules schema", crdPath)
		}
		route, ok := rules.Items.Schema.Properties["route"]
		if !ok {
			t.Fatalf("%s: no spec.rules[].route schema", crdPath)
		}
		prop, ok := route.Properties["poolActivation"]
		if !ok {
			t.Fatalf("%s: no spec.rules[].route.poolActivation schema", crdPath)
		}
		return prop
	}
	t.Fatalf("%s: no v1alpha1 schema", crdPath)
	return apiextensionsv1.JSONSchemaProps{}
}

func TestModelRouterPoolActivationCRDEnum(t *testing.T) {
	var first []string
	for _, path := range modelRouterPoolActivationCRDs {
		prop := modelRouterPoolActivationProp(t, path)
		got := make([]string, 0, len(prop.Enum))
		for _, raw := range prop.Enum {
			var v string
			if err := yaml.Unmarshal(raw.Raw, &v); err != nil {
				t.Fatalf("%s: decode enum %s: %v", path, raw.Raw, err)
			}
			got = append(got, v)
		}
		want := []string{"Wait", "IfIdle", "AnyLoaded"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s poolActivation enum = %v, want %v", path, got, want)
		}
		if first == nil {
			first = got
		} else if !reflect.DeepEqual(first, got) {
			t.Errorf("%s poolActivation enum = %v, differs from config CRD %v", path, got, first)
		}
	}
}

// TestGatewayIgnoresAnyLoadedActivation pins that dataPlane: Gateway ignores
// route.poolActivation: AnyLoaded compiles exactly as Wait does.
func TestGatewayIgnoresAnyLoadedActivation(t *testing.T) {
	var baseline []routerRuleResource
	for _, mode := range []string{"Wait", "IfIdle", "AnyLoaded"} {
		mr := validRouter()
		mr.Spec.Rules[0].Route.PoolActivation = mode
		got, err := compileRouterRules(mr)
		if err != nil {
			t.Fatalf("mode %q: compileRouterRules: %v", mode, err)
		}
		if baseline == nil {
			baseline = got
			continue
		}
		if !reflect.DeepEqual(got, baseline) {
			t.Errorf("mode %q compiled rules differ from Wait baseline", mode)
		}
	}
}
