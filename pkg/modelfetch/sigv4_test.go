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

package modelfetch

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// AWS's published SigV4 example credentials, not a secret.
const (
	awsExampleAccessKey = "AKIAIOSFODNN7EXAMPLE"                     //nolint:gosec // published example key
	awsExampleSecretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" //nolint:gosec // published example key
)

// TestSigV4RoundTripper pins the signer against the AWS SigV4 specification.
// The expected Authorization is computed from the specification for this
// exact request (GET /test.txt, host, x-amz-content-sha256 and x-amz-date only)
// at a fixed clock, not from this package's own output; the same computation
// reproduces AWS's published "Example: GET Object" signature
// f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41 for the
// documented request that also signs Range.
func TestSigV4RoundTripper(t *testing.T) {
	fixedNow := func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }

	t.Run("aws-vector", func(t *testing.T) {
		var got http.Header
		base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			got = req.Header.Clone()
			return okResponse(), nil
		})
		signer := &SigV4RoundTripper{
			Base:      base,
			Endpoint:  &url.URL{Scheme: "https", Host: "examplebucket.s3.amazonaws.com"},
			AccessKey: awsExampleAccessKey,
			SecretKey: awsExampleSecretKey,
			Region:    "us-east-1",
			Now:       fixedNow,
		}
		req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := signer.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		const wantAuth = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
			"SignedHeaders=host;x-amz-content-sha256;x-amz-date, " +
			"Signature=df548e2ce037944d03f3e68682813b093763996d597cf890ca3d9037fd231eb4"
		if auth := got.Get("Authorization"); auth != wantAuth {
			t.Errorf("Authorization = %q, want %q", auth, wantAuth)
		}
		if date := got.Get("x-amz-date"); date != "20130524T000000Z" {
			t.Errorf("x-amz-date = %q, want 20130524T000000Z", date)
		}
		const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		if payload := got.Get("x-amz-content-sha256"); payload != emptyHash {
			t.Errorf("x-amz-content-sha256 = %q, want %q", payload, emptyHash)
		}
		// The caller's request is never modified.
		if len(req.Header) != 0 {
			t.Errorf("signer wrote %v into the caller's request", req.Header)
		}
	})

	t.Run("deterministic", func(t *testing.T) {
		sign := func() string {
			var got string
			signer := &SigV4RoundTripper{
				Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					got = req.Header.Get("Authorization")
					return okResponse(), nil
				}),
				Endpoint:  &url.URL{Scheme: "https", Host: "minio.lan"},
				AccessKey: "AKIAEXAMPLE",
				SecretKey: "secret",
				Region:    "us-east-1",
				Now:       fixedNow,
			}
			req, err := http.NewRequest(http.MethodGet, "https://minio.lan/bucket/key", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := signer.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			_ = resp.Body.Close()
			return got
		}
		if first, second := sign(), sign(); first != second {
			t.Errorf("signatures differ for the same clock: %q vs %q", first, second)
		}
	})

	t.Run("cross-origin", func(t *testing.T) {
		var got http.Header
		signer := &SigV4RoundTripper{
			Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				got = req.Header.Clone()
				return okResponse(), nil
			}),
			Endpoint:  &url.URL{Scheme: "https", Host: "minio.lan"},
			AccessKey: "AKIAEXAMPLE",
			SecretKey: "secret",
			Region:    "us-east-1",
			Now:       fixedNow,
		}
		for _, raw := range []string{
			"https://elsewhere.example/bucket/key?X-Amz-Signature=x",
			"https://minio.lan:9000/bucket/key",
			"http://minio.lan/bucket/key",
		} {
			got = nil
			req, err := http.NewRequest(http.MethodGet, raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := signer.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip(%s): %v", raw, err)
			}
			_ = resp.Body.Close()
			if signed := signingHeaders(got); len(signed) > 0 {
				t.Errorf("%s: unsigned request carried %v", raw, signed)
			}
		}
	})

	t.Run("close-forwards", func(t *testing.T) {
		base := &closingTransport{}
		signer := &SigV4RoundTripper{Base: base, Endpoint: &url.URL{Scheme: "https", Host: "minio.lan"}}
		signer.CloseIdleConnections()
		if !base.closed {
			t.Error("CloseIdleConnections did not reach the wrapped transport")
		}
	})

	t.Run("s3-helpers", func(t *testing.T) {
		for source, want := range map[string]bool{
			"s3://bucket/key/model.gguf": true,
			"S3://bucket/key":            true,
			"https://bucket/key":         false,
			"":                           false,
			"s3:/bucket/key":             false,
		} {
			if got := IsS3Source(source); got != want {
				t.Errorf("IsS3Source(%q) = %v, want %v", source, got, want)
			}
		}

		for _, tc := range []struct {
			source     string
			bucket     string
			key        string
			wantErr    bool
			errContain string
		}{
			{source: "s3://bucket/key/model.gguf", bucket: "bucket", key: "key/model.gguf"},
			{source: "S3://Bucket/Key", bucket: "Bucket", key: "Key"},
			{source: "https://bucket/key", wantErr: true, errContain: "not an S3 source"},
			{source: "s3://", wantErr: true, errContain: "empty S3 source"},
			{source: "s3://bucket", wantErr: true, errContain: "must include a key"},
			{source: "s3:///key", wantErr: true, errContain: "empty bucket"},
			{source: "s3://bucket/", wantErr: true, errContain: "empty key"},
		} {
			bucket, key, err := ParseS3Source(tc.source)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), tc.errContain) {
					t.Errorf("ParseS3Source(%q) error = %v, want it to contain %q", tc.source, err, tc.errContain)
				}
				continue
			}
			if err != nil {
				t.Errorf("ParseS3Source(%q) error: %v", tc.source, err)
				continue
			}
			if bucket != tc.bucket || key != tc.key {
				t.Errorf("ParseS3Source(%q) = (%q, %q), want (%q, %q)", tc.source, bucket, key, tc.bucket, tc.key)
			}
		}

		if got, want := S3ObjectURL("http://minio.lan:9000/", "models", "org/repo/m.gguf"),
			"http://minio.lan:9000/models/org/repo/m.gguf"; got != want {
			t.Errorf("S3ObjectURL = %q, want %q", got, want)
		}
		if got, want := S3ObjectURL("http://minio.lan:9000", "b", "k"), "http://minio.lan:9000/b/k"; got != want {
			t.Errorf("S3ObjectURL = %q, want %q", got, want)
		}
	})
}

// signingHeaders lists the headers the signer adds, for the unsigned checks.
func signingHeaders(hdr http.Header) []string {
	var found []string
	for k := range hdr {
		if strings.EqualFold(k, "Authorization") || strings.HasPrefix(strings.ToLower(k), "x-amz-") {
			found = append(found, k)
		}
	}
	return found
}

func okResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
	}
}

// closingTransport records whether CloseIdleConnections was called.
type closingTransport struct{ closed bool }

func (c *closingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return okResponse(), nil
}

func (c *closingTransport) CloseIdleConnections() { c.closed = true }
