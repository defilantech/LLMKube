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

package router

import "testing"

// TestConfigValidateLegacyPoolActivationModes pins the pre-existing mode
// values and the rejection of unknown values. It compiles and runs identically
// on base and branch.
func TestConfigValidateLegacyPoolActivationModes(t *testing.T) {
	cfg := &Config{
		Backends:     []Backend{{Name: "a", Tier: "local", Address: "http://a"}},
		DefaultRoute: "a",
		Rules: []Rule{{
			Name:  "r",
			Route: RuleRoute{Backends: []string{"a"}},
		}},
		Policy: Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
	}
	for _, ok := range []string{"", "Wait", "IfIdle"} {
		cfg.Rules[0].Route.PoolActivation = ok
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate rejected poolActivation %q: %v", ok, err)
		}
	}
	cfg.Rules[0].Route.PoolActivation = "Sometimes"
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted poolActivation \"Sometimes\"; want an error")
	}
}
