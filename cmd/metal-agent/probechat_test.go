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

package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// completionServerPort serves body with status on every request and returns
// its port.
func completionServerPort(t *testing.T, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// TestRunProbeCommand: probe chat exits 0 on a completion with a choice, 1
// with a one-line reason otherwise, and 2 for bad arguments.
func TestRunProbeCommand(t *testing.T) {
	ok := completionServerPort(t, http.StatusOK, `{"choices":[{"text":"x"}]}`)
	failing := completionServerPort(t, http.StatusInternalServerError, "engine aborted\nat line 2")
	for _, tc := range []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{"a completion", []string{"chat", "--port", ok, "--model", "m"}, 0, ""},
		{"a failed completion", []string{"chat", "--port", failing, "--model", "m", "--timeout", "5s"}, 1,
			"status 500"},
		{"no kind", nil, 2, "probe chat"},
		{"another kind", []string{"health"}, 2, "probe chat"},
		{"no model", []string{"chat", "--port", ok}, 2, "--model is required"},
		{"no port", []string{"chat", "--model", "m"}, 2, "--port 0"},
		{"a relative path prefix", []string{"chat", "--port", ok, "--model", "m", "--path-prefix", "v1"}, 2,
			"--path-prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := runProbeCommand(tc.args, &stderr); code != tc.wantCode {
				t.Fatalf("exit = %d (stderr %q), want %d", code, stderr.String(), tc.wantCode)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr %q, want it to contain %q", stderr.String(), tc.wantStderr)
			}
			if tc.wantCode == 1 && strings.Count(strings.TrimSpace(stderr.String()), "\n") != 0 {
				t.Errorf("stderr %q, want one line", stderr.String())
			}
		})
	}
}

// TestDefaultProbeChatTimeout: inside a probe, the completion may take what
// the probe's timeoutSeconds leaves, minutes included, less a margin; outside
// one, 30s.
func TestDefaultProbeChatTimeout(t *testing.T) {
	env := func(value string, set bool) func(string) (string, bool) {
		return func(string) (string, bool) { return value, set }
	}
	for _, tc := range []struct {
		value string
		set   bool
		want  time.Duration
	}{
		{"", false, 30 * time.Second},
		{"3m0s", true, 3*time.Minute - 500*time.Millisecond},
		{"800ms", true, 800 * time.Millisecond},
		{"not-a-duration", true, 30 * time.Second},
	} {
		if got := defaultProbeChatTimeout(env(tc.value, tc.set)); got != tc.want {
			t.Errorf("%s=%q (set %v): default timeout %s, want %s", "LLMKUBE_PROBE_TIMEOUT", tc.value, tc.set, got,
				tc.want)
		}
	}
}
