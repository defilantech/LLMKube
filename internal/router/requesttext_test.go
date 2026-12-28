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
	"mime/multipart"
	"strings"
	"testing"
)

func TestRequestTextJSONValues(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"SSN 123-45-6789"}],"n":42,"escaped":"\u0034\u0031\u0031\u0031"}`)
	var got []string
	if err := WalkRequestText(body, "application/json", func(s string) { got = append(got, s) }); err != nil {
		t.Fatalf("WalkRequestText: %v", err)
	}
	joined := strings.Join(got, "|")
	for _, want := range []string{"content", "SSN 123-45-6789", "42", "4111"} {
		if !strings.Contains(joined, want) {
			t.Errorf("request text %q missing %q", joined, want)
		}
	}
}

func TestRequestTextMultipartSkipsFiles(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", "m"); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("prompt", "SSN 123-45-6789"); err != nil {
		t.Fatal(err)
	}
	fw, err := mw.CreateFormFile("file", "upload.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("file SSN 987-65-4321")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := WalkRequestText(buf.Bytes(), mw.FormDataContentType(), func(s string) { got = append(got, s) }); err != nil {
		t.Fatalf("WalkRequestText: %v", err)
	}
	joined := strings.Join(got, "|")
	if !strings.Contains(joined, "SSN 123-45-6789") {
		t.Errorf("request text %q missing form prompt", joined)
	}
	if !strings.Contains(joined, "m") {
		t.Errorf("request text %q missing model form value", joined)
	}
	if strings.Contains(joined, "987-65-4321") {
		t.Errorf("request text %q included uploaded file content", joined)
	}
}

func TestRequestTextMalformedJSON(t *testing.T) {
	err := WalkRequestText([]byte("{not json"), "application/json", func(string) {})
	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}
