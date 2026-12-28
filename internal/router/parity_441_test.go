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

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestParity441HeaderOnlyClassification is a base-parity check: header-only
// mode reads only the classification header, ignores sensitive content in the
// body, and emits audit lines without classificationSource or
// classificationConfidence.
func TestParity441HeaderOnlyClassification(t *testing.T) {
	local := newRepro441Backend(t)
	cloud := newRepro441Backend(t)
	h, logs := repro441Proxy(t, repro441Config(local, cloud, "header-only"))

	rec := repro441Post(t, h, map[string]string{
		"X-LLMKube-Classification": "pii",
	}, `{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("header request status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if local.calls.Load() != 1 || cloud.calls.Load() != 0 {
		t.Fatalf("header request calls local=%d cloud=%d, want 1/0", local.calls.Load(), cloud.calls.Load())
	}

	rec = repro441Post(t, h, nil, `{"model":"m","messages":[{"role":"user","content":"SSN 123-45-6789"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("body request status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if local.calls.Load() != 1 || cloud.calls.Load() != 1 {
		t.Fatalf("body request calls local=%d cloud=%d, want 1/1 (header-only ignores body content)",
			local.calls.Load(), cloud.calls.Load())
	}

	for _, line := range strings.Split(logs.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		if obj["msg"] != "router.dispatch" {
			continue
		}
		if _, ok := obj["classificationSource"]; ok {
			t.Errorf("header-only audit carries classificationSource: %v", obj["classificationSource"])
		}
		if _, ok := obj["classificationConfidence"]; ok {
			t.Errorf("header-only audit carries classificationConfidence: %v", obj["classificationConfidence"])
		}
	}
}
