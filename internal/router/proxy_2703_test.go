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
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// formPart is one part of a multipart/form-data request body. An empty
// filename writes a plain form field; a filename writes a file part.
type formPart struct {
	name     string
	content  string
	filename string
}

// multipartRequestBody builds a multipart/form-data body with the parts in the
// order given, and returns it with the matching Content-Type header value.
func multipartRequestBody(t *testing.T, parts ...formPart) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		if p.filename == "" {
			if err := mw.WriteField(p.name, p.content); err != nil {
				t.Fatalf("write field %q: %v", p.name, err)
			}
			continue
		}
		fw, err := mw.CreateFormFile(p.name, p.filename)
		if err != nil {
			t.Fatalf("create file part %q: %v", p.name, err)
		}
		if _, err := io.WriteString(fw, p.content); err != nil {
			t.Fatalf("write file part %q: %v", p.name, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return buf.Bytes(), mw.FormDataContentType()
}

// seenTranscription is what the whisper backend received for one request.
type seenTranscription struct {
	method, path, contentType string
	raw                       []byte
	model, filename, file     string
}

// whisperBackend stands in for a whisper transcription runtime: it records
// what it received and answers 200 with a JSON transcript.
type whisperBackend struct {
	srv   *httptest.Server
	calls atomic.Int64
	mu    sync.Mutex
	last  seenTranscription
}

func newWhisperBackend(t *testing.T) *whisperBackend {
	t.Helper()
	b := &whisperBackend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		seen := seenTranscription{
			method:      r.Method,
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			raw:         raw,
		}
		if mt, params, err := mime.ParseMediaType(seen.contentType); err == nil && mt == "multipart/form-data" {
			mr := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				val, _ := io.ReadAll(part)
				switch part.FormName() {
				case "model":
					seen.model = string(val)
				case "file":
					seen.filename = part.FileName()
					seen.file = string(val)
				}
				_ = part.Close()
			}
		}
		b.mu.Lock()
		b.last = seen
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hello world"}`)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *whisperBackend) Last() seenTranscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.last
}

// TestProxy2703_MultipartTranscriptionForwardsToModelBackend is #2703: OpenAI
// transcription clients send multipart/form-data with the model in a form
// field. The router must route the request on that field and forward it, body
// intact, to the matching backend on the same path. Before the fix the router
// parsed the multipart body as JSON and answered 400 "invalid character '-'".
func TestProxy2703_MultipartTranscriptionForwardsToModelBackend(t *testing.T) {
	file := formPart{name: "file", filename: "clip.wav", content: "RIFF-fake-wav"}
	model := formPart{name: "model", content: "whisper"}
	for _, tc := range []struct {
		name  string
		parts []formPart
	}{
		{"model field before file", []formPart{model, file}},
		{"file part before model field", []formPart{file, model}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whisper := newWhisperBackend(t)
			other := newWhisperBackend(t)
			cfg := &Config{
				Backends: []Backend{
					{Name: "other", Tier: "local", Address: other.srv.URL, ServedModel: "other"},
					{Name: "whisper", Tier: "local", Address: whisper.srv.URL, ServedModel: "whisper"},
				},
				DefaultRouteStrategy: DefaultRouteStrategyBackendNameMatch,
				Policy:               Policy{Classification: ClassificationPolicy{Mode: "header-only"}},
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("config: %v", err)
			}
			mux := http.NewServeMux()
			NewProxy(cfg, slog.Default()).Mount(mux)

			body, ct := multipartRequestBody(t, tc.parts...)
			req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(body))
			req.Header.Set("Content-Type", ct)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
			}
			if got := rec.Body.String(); got != `{"text":"hello world"}` {
				t.Errorf("response body = %q, want the backend's transcript", got)
			}
			if got := other.calls.Load(); got != 0 {
				t.Errorf("wrong backend got %d calls, want 0", got)
			}
			if got := whisper.calls.Load(); got != 1 {
				t.Fatalf("whisper backend calls = %d, want 1", got)
			}
			got := whisper.Last()
			if got.method != http.MethodPost || got.path != "/v1/audio/transcriptions" {
				t.Errorf("backend got %s %s, want POST /v1/audio/transcriptions", got.method, got.path)
			}
			if got.contentType != ct {
				t.Errorf("backend Content-Type = %q, want %q", got.contentType, ct)
			}
			if !bytes.Equal(got.raw, body) {
				t.Errorf("backend body = %q, want the client's multipart body unchanged: %q", got.raw, body)
			}
			if got.model != "whisper" || got.filename != "clip.wav" || got.file != "RIFF-fake-wav" {
				t.Errorf("backend parsed model=%q file=%q content=%q, want the client's form fields intact",
					got.model, got.filename, got.file)
			}
		})
	}
}

// TestProxy2703_BadMultipartBodyIsA400: a multipart body the router cannot
// parse is a request error in the OpenAI error shape, as a malformed JSON body
// is, and never dispatches.
func TestProxy2703_BadMultipartBodyIsA400(t *testing.T) {
	h := newProxyHarness(t)
	for _, tc := range []struct {
		name, contentType, body string
	}{
		{"missing boundary", "multipart/form-data", "--x\r\n"},
		{"truncated part", "multipart/form-data; boundary=abc",
			"--abc\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nwhisper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)

			var e struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &e) != nil ||
				e.Error.Code != http.StatusBadRequest || !strings.Contains(e.Error.Message, "request body:") {
				t.Fatalf("status %d body %q, want a 400 OpenAI error with a request body message", rec.Code, rec.Body.String())
			}
			if got := h.localBack.calls.Load(); got != 0 {
				t.Errorf("backend got %d calls, want 0", got)
			}
		})
	}
}
