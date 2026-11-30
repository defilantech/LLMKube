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

// AWS SigV4 support for s3:// model sources. The controller learned about
// s3:// in #1098 / #1450 (internal/controller/source.go, model_controller.go),
// and the metal agent fetches on-node instead of deferring to the init
// container, so both need the same path-style endpoint shape and the same
// signer. This package is that one implementation (#2616).

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/defilantech/llmkube/internal/safehttp"
)

// IsS3Source reports whether source is an s3:// URL. Case-folded to agree with
// the controller's isS3Source (internal/controller/source.go): url.Parse
// lowercases schemes, so a case-variant scheme ("S3://...") must not dodge this
// classifier and fall through to the plain-GET path.
func IsS3Source(source string) bool {
	return len(source) >= len("s3://") && strings.EqualFold(source[:len("s3://")], "s3://")
}

// ParseS3Source splits s3://bucket/key into bucket and key. Endpoint, region,
// and credentials are NOT in the URL; they come from the sourceSecretRef env
// (AWS_ENDPOINT_URL, AWS_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY).
func ParseS3Source(source string) (bucket, key string, err error) {
	if !IsS3Source(source) {
		return "", "", fmt.Errorf("not an S3 source: %s", source)
	}

	// Slice off the scheme by length rather than TrimPrefix: IsS3Source already
	// guarantees the prefix is present and case-folded, and slicing (unlike a
	// case-sensitive TrimPrefix) leaves a case-variant scheme ("S3://...") with
	// its bucket/key intact. S3 bucket and key are case-sensitive, so the rest
	// of the source must not be lower-cased.
	rest := source[len("s3://"):]
	if rest == "" {
		return "", "", fmt.Errorf("empty S3 source: %s", source)
	}

	slashIdx := strings.Index(rest, "/")
	if slashIdx < 0 {
		return "", "", fmt.Errorf("S3 source must include a key: %s (expected s3://bucket/key)", source)
	}

	bucket = rest[:slashIdx]
	key = rest[slashIdx+1:]

	if bucket == "" {
		return "", "", fmt.Errorf("S3 source has empty bucket: %s", source)
	}
	if key == "" {
		return "", "", fmt.Errorf("S3 source has empty key: %s", source)
	}

	return bucket, key, nil
}

// S3ObjectURL builds the path-style endpoint a caller should GET:
// <endpoint>/<bucket>/<key>. The signed curl in the init container uses the
// same shape (${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}).
func S3ObjectURL(endpoint, bucket, key string) string {
	return strings.TrimRight(endpoint, "/") + "/" + bucket + "/" + key
}

// SigV4RoundTripper signs each request to Endpoint with AWS Signature Version 4
// for the s3 service, then delegates to the wrapped transport. It is the
// in-process equivalent of the init container's s3_curl helper (s3AuthFn in
// internal/controller/model_storage.go), which passes the AWS keys to curl as
// config on stdin rather than -u arguments (#2097), and shares the origin check
// with the controller's signer, safehttp.SameOrigin.
//
// A request to any other origin (a redirect the store answered with) passes
// through unsigned and unmodified. Signing there would hand the access key ID
// and a signature to whatever host the store named (#1955). A presigned-URL
// redirect still works: it carries its own query-string signature.
type SigV4RoundTripper struct {
	Base      http.RoundTripper
	Endpoint  *url.URL
	AccessKey string
	SecretKey string
	Region    string
	// Now supplies the clock, for deterministic signature tests. Nil means
	// time.Now. The value is normalized to UTC before it is formatted.
	Now func() time.Time
}

// RoundTrip signs a same-origin request and passes every other request
// through untouched.
func (t *SigV4RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !safehttp.SameOrigin(req.URL, t.Endpoint) {
		return t.Base.RoundTrip(req)
	}
	// Sign a clone: a RoundTripper must not modify the caller's request.
	req = req.Clone(req.Context())

	now := time.Now().UTC()
	if t.Now != nil {
		now = t.Now().UTC()
	}
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	// S3 GET/HEAD carry no body; the payload hash is the SHA256 of the empty
	// string. Model downloads are body-less GETs.
	payloadHash := sha256Hex(nil)

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	canonicalHeaders, signedHeaders := canonicalHeaders(req)
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		canonicalQuery(req.URL),
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := dateStamp + "/" + t.Region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := hmacSHA256([]byte("AWS4"+t.SecretKey), dateStamp)
	signingKey = hmacSHA256(signingKey, t.Region)
	signingKey = hmacSHA256(signingKey, "s3")
	signingKey = hmacSHA256(signingKey, "aws4_request")

	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))

	auth := "AWS4-HMAC-SHA256 Credential=" + t.AccessKey + "/" + scope +
		", SignedHeaders=" + signedHeaders +
		", Signature=" + signature
	req.Header.Set("Authorization", auth)

	return t.Base.RoundTrip(req)
}

// CloseIdleConnections forwards to the wrapped transport, so
// (*http.Client).CloseIdleConnections reaches the connections the signer's base
// transport holds.
func (t *SigV4RoundTripper) CloseIdleConnections() {
	if c, ok := t.Base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// canonicalURI percent-encodes each path segment, matching AWS SigV4's
// requirement that the path be URI-encoded (S3 path-style bucket included).
func canonicalURI(u *url.URL) string {
	segments := strings.Split(u.EscapedPath(), "/")
	for i, s := range segments {
		if s == "" {
			continue
		}
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// canonicalQuery sorts and URI-encodes the query parameters per SigV4.
func canonicalQuery(u *url.URL) string {
	vals := u.Query()
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(vals[k][0]))
	}
	return b.String()
}

// canonicalHeaders returns the SigV4 canonical headers block and the
// semicolon-joined signed-header list. Only the host and x-amz-* headers are
// signed, which is sufficient for S3 and keeps the signature stable.
func canonicalHeaders(req *http.Request) (string, string) {
	headers := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-date":           req.Header.Get("x-amz-date"),
		"x-amz-content-sha256": req.Header.Get("x-amz-content-sha256"),
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strings.TrimSpace(headers[k]))
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(keys, ";")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(data))
	return h.Sum(nil)
}
