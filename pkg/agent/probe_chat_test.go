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

package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestProbeChatCompletion: the probe passes only on a 200 with a non-empty
// choices array, and sends a one-token completion for the model to the path
// prefix.
func TestProbeChatCompletion(t *testing.T) {
	var gotPath string
	var gotRequest probeChatRequest
	reply := func(status int, body string) int {
		return healthServerPort(t, func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&gotRequest)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		})
	}
	ctx := context.Background()
	ok := reply(http.StatusOK, `{"choices":[{"message":{"content":"p"}}]}`)
	if err := ProbeChatCompletion(ctx, ok, "/inference/v1", "glimmer"); err != nil {
		t.Fatalf("a completion with a choice: %v", err)
	}
	if gotPath != "/inference/v1/chat/completions" || gotRequest.Model != "glimmer" || gotRequest.MaxTokens != 1 ||
		len(gotRequest.Messages) != 1 || gotRequest.Messages[0].Role != "user" {
		t.Errorf("request %s %+v, want one user message for glimmer with max_tokens 1", gotPath, gotRequest)
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"no choices", http.StatusOK, `{"choices":[]}`, "no choices"},
		{"not a completion", http.StatusOK, `engine aborted`, "not a chat completion"},
		{"a server error", http.StatusInternalServerError, "Metal kernel aborted", "status 500: Metal kernel aborted"},
		{"loading", http.StatusServiceUnavailable, "", "status 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ProbeChatCompletion(ctx, reply(tc.status, tc.body), "/v1", "m")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("probe = %v, want a failure containing %q", err, tc.want)
			}
		})
	}
	if err := ProbeChatCompletion(ctx, closedPort(t), "/v1", "m"); err == nil {
		t.Error("a refused connection passed")
	}
	slow := healthServerPort(t, func(w http.ResponseWriter, _ *http.Request) { time.Sleep(2 * time.Second) })
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := ProbeChatCompletion(short, slow, "/v1", "m"); err == nil {
		t.Error("a completion slower than the deadline passed")
	}
}
