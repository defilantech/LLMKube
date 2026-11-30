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

// S3 support for the metal fetch path. The controller learned about s3:// in
// #1098 / #1450 (internal/controller/source.go, model_controller.go), but the
// metal-agent fetches on-node instead of deferring to the init container, so it
// needs its own in-process sigv4 downloader. This mirrors that controller code
// rather than inventing a second signing implementation: the same four secret
// keys, the same path-style endpoint shape, the same SigV4 round-tripper.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/defilantech/llmkube/pkg/hfsource"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

// s3Credentials holds the resolved AWS credentials/endpoint for an s3:// source.
// Mirrors the controller's s3Creds (internal/controller/model_controller.go).
type s3Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	Region          string
	Endpoint        string
}

// sourceSecretKey locates the Secret a Model's spec.sourceSecretRef names: the
// reference's name in the Model's own namespace, since a LocalObjectReference
// resolves in the namespace of the object that holds it. Nil means the Model
// names no Secret. It is a plain alias so the executor signatures stay within
// the line limit.
type sourceSecretKey = *types.NamespacedName

// sourceSecretKeyFor returns the key of the Secret ref names for a Model in
// namespace, or nil when ref is nil or names nothing. The namespace is the
// Model's, never the agent's --namespace flag: that flag is empty when the
// agent watches every namespace, and a Model in another namespace would
// otherwise have its credentials looked up in the wrong place.
func sourceSecretKeyFor(namespace string, ref *corev1.LocalObjectReference) sourceSecretKey {
	if ref == nil || ref.Name == "" {
		return nil
	}
	return &types.NamespacedName{Namespace: namespace, Name: ref.Name}
}

// isS3Source reports whether source is an s3:// URL. Case-folded to agree with
// the controller's isS3Source (internal/controller/source.go): url.Parse
// lowercases schemes, so a case-variant scheme ("S3://...") must not dodge this
// classifier and fall through to the plain-GET path.
func isS3Source(source string) bool {
	return modelfetch.IsS3Source(source)
}

// parseS3Source splits s3://bucket/key into bucket and key. Endpoint, region,
// and credentials are NOT in the URL; they come from the sourceSecretRef env
// (AWS_ENDPOINT_URL, AWS_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY).
// Mirrors the controller's parseS3Source (internal/controller/source.go).
func parseS3Source(source string) (bucket, key string, err error) {
	return modelfetch.ParseS3Source(source)
}

// isHFAuthHostForEndpoint reports whether a bearer token should be attached to
// this source on the metal path: the Hugging Face hosts (hf:// or
// huggingface.co, since #1759 the metal fetch path resolves hf:// to
// huggingface.co itself), or a source on the host named by HF_ENDPOINT in the
// same sourceSecretRef that holds the token (#1900). It delegates to the same
// predicate the controller-side builder uses, so the in-cluster downloader and
// the metal agent cannot disagree about which hosts see the token.
func isHFAuthHostForEndpoint(source, hfEndpoint string) bool {
	return hfsource.IsHFAuthSourceForEndpoint(source, hfEndpoint)
}

// resolveHFAuth reads HF_TOKEN and HF_ENDPOINT out of the Model's
// sourceSecretRef, the same secret the AWS_* keys come from. One read serves
// both keys so the gate cannot see a token without the endpoint it was paired
// with. Both are trimmed: an env-projected Secret routinely carries a trailing
// newline, which would send a malformed token or close the mirror gate
// silently. A Model with no sourceSecretRef, or a Secret without either key,
// yields empty values and the request goes out unauthenticated: ungated
// repositories are the common case. But once the Model names a Secret, a
// Secret the agent may not read (getSourceSecret: unmarked, missing, or the
// relay token Secret) is a *SourceSecretNotAllowedError and any other read
// failure an error, never a silent unauthenticated download: the Model asked
// for credentials, and a download without them could fetch something else.
func (e *MetalExecutor) resolveHFAuth(ctx context.Context, key sourceSecretKey) (token, endpoint string, err error) {
	if e.k8sClient == nil || key == nil {
		return "", "", nil
	}
	secret, err := e.getSourceSecret(ctx, *key)
	if err != nil {
		return "", "", err
	}
	token = strings.TrimSpace(string(secret.Data["HF_TOKEN"]))
	endpoint = strings.TrimSpace(string(secret.Data["HF_ENDPOINT"]))
	return token, endpoint, nil
}

// resolveS3Credentials reads the AWS_* keys out of the Model's sourceSecretRef,
// which key locates in the Model's own namespace. This mirrors the
// controller's s3Credentials
// (internal/controller/model_controller.go), but reads through the agent's
// controller-runtime client instead of a rest.Config. A missing secret or a
// secret without both access keys is a hard error: it is better to fail here
// with a clear message than to hand the raw source to an anonymous GET that
// 403s confusingly (the bug this file exists to fix).
func (e *MetalExecutor) resolveS3Credentials(
	ctx context.Context, source string, key sourceSecretKey,
) (s3Credentials, error) {
	if e.k8sClient == nil {
		return s3Credentials{}, fmt.Errorf("s3 source %q requires a Kubernetes client to resolve sourceSecretRef; "+
			"the metal-agent could not resolve credentials", source)
	}
	if key == nil {
		return s3Credentials{}, fmt.Errorf("s3 source %q requires spec.sourceSecretRef; "+
			"no secret was provided to the agent", source)
	}

	secret, err := e.getSourceSecret(ctx, *key)
	if err != nil {
		return s3Credentials{}, err
	}

	creds := s3Credentials{
		AccessKeyID:     string(secret.Data["AWS_ACCESS_KEY_ID"]),
		SecretAccessKey: string(secret.Data["AWS_SECRET_ACCESS_KEY"]),
		Region:          string(secret.Data["AWS_REGION"]),
		Endpoint:        string(secret.Data["AWS_ENDPOINT_URL"]),
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return s3Credentials{}, fmt.Errorf("s3 source %q: secret %q is missing AWS_ACCESS_KEY_ID and/or "+
			"AWS_SECRET_ACCESS_KEY; a signed request cannot be produced, so refusing to fall back to an "+
			"anonymous GET", source, key.Name)
	}
	return creds, nil
}

// s3DownloadClient builds an *http.Client that signs every request to the
// configured endpoint with AWS SigV4 for the s3 service (a redirect to another
// host is followed unsigned), routing through a transport that trusts the
// configured custom CA (when any). objectURL is the path-style endpoint the
// caller should GET: <endpoint>/<bucket>/<key>, matching the controller's
// parseS3GGUFMetadata shape (internal/controller/model_controller.go).
func (e *MetalExecutor) s3DownloadClient(source string, creds s3Credentials) (*http.Client, string, error) {
	if creds.Endpoint == "" {
		return nil, "", fmt.Errorf("s3 source %q: AWS_ENDPOINT_URL not set in secret; "+
			"the agent cannot reach the object store without an endpoint", source)
	}

	// Path-style endpoint: <endpoint>/<bucket>/<key>. The init container's
	// signed curl uses the same shape (${AWS_ENDPOINT_URL}/${S3_BUCKET}/${S3_KEY}).
	bucket, key, perr := parseS3Source(source)
	if perr != nil {
		return nil, "", perr
	}
	objectURL := modelfetch.S3ObjectURL(creds.Endpoint, bucket, key)
	endpoint, err := url.Parse(creds.Endpoint)
	if err != nil || endpoint.Host == "" {
		return nil, "", fmt.Errorf("s3 source %q: AWS_ENDPOINT_URL %q is not an absolute URL", source, creds.Endpoint)
	}

	// The endpoint comes from the Model's sourceSecretRef, which anyone who can
	// write Secrets in the namespace controls, so it dials through the SSRF
	// guard like any other source: a LAN MinIO must be named in
	// --allowed-download-hosts. The custom CA trust is applied to the guarded
	// transport and the signer wraps it, so both survive unchanged.
	guarded := e.downloadClient()
	transport := guarded.Transport
	if len(e.caCerts) > 0 {
		transport = withCACerts(transport, e.caCerts)
	}

	signer := &sigv4RoundTripper{
		base:      transport,
		endpoint:  endpoint,
		accessKey: creds.AccessKeyID,
		secretKey: creds.SecretAccessKey,
		region:    creds.Region,
	}
	guarded.Transport = signer
	return guarded, objectURL, nil
}

// withCACerts returns a RoundTripper whose TLS config trusts the supplied PEM CA
// bundles, in addition to the system roots. When the s3 endpoint is a private
// MinIO behind a self-signed CA, this is what lets the agent trust it: the
// in-process equivalent of the init container's CURL_CA_BUNDLE (addCACertVolume,
// internal/controller/model_storage.go).
func withCACerts(base http.RoundTripper, caCerts [][]byte) http.RoundTripper {
	t, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{} //nolint:gosec // zero MinVersion means Go's client default, TLS 1.2
	}
	t.TLSClientConfig.RootCAs = modelfetch.WithCACertPool(t.TLSClientConfig.RootCAs, caCerts)
	return t
}

// sigv4RoundTripper signs each request to endpoint with AWS Signature Version 4
// for the s3 service, then delegates to the wrapped transport. The signing
// itself lives in pkg/modelfetch.SigV4RoundTripper, the one implementation the
// controller and the agent share (#2616); this type keeps the agent's field
// shape so every caller and test constructs it the same way it always has.
//
// A request to any other origin (a redirect the store answered with) passes
// through unsigned and unmodified. The client runs every redirect hop through
// this RoundTripper after it has already dropped Authorization for a
// cross-host redirect, so signing there would hand the access key ID and a
// signature to whatever host the store named (#1955). A presigned-URL redirect
// still works: it carries its own query-string signature.
type sigv4RoundTripper struct {
	base      http.RoundTripper
	endpoint  *url.URL
	accessKey string
	secretKey string
	region    string
}

func (t *sigv4RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return (&modelfetch.SigV4RoundTripper{
		Base:      t.base,
		Endpoint:  t.endpoint,
		AccessKey: t.accessKey,
		SecretKey: t.secretKey,
		Region:    t.region,
	}).RoundTrip(req)
}

// CloseIdleConnections forwards to the wrapped transport, so
// (*http.Client).CloseIdleConnections reaches the connections the signer's
// base transport holds.
func (t *sigv4RoundTripper) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}
