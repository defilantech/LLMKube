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
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ProbeResult is what a resume probe learned about an origin's object: the
// validator the partial file is keyed on, the size the origin advertised, and
// its Accept-Ranges value.
type ProbeResult struct {
	Validator    string
	Size         int64
	AcceptRanges string
}

// ProbeValidator HEADs rawURL on the given client and returns the raw validator
// ("CL<len>ET<etag>"), the parsed size, and the server's Accept-Ranges value,
// mirroring the init-container probes so the same bytes produce the same
// partial key in-cluster and on the metal path. The validator is
// delimiter-free so an ETag containing "|" or a quote cannot corrupt the size
// split, and it is the partial's key, so the bytes a transfer holds are always
// the bytes its validator implies.
func ProbeValidator(
	ctx context.Context,
	httpClient *http.Client,
	rawURL, token string,
) (ProbeResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return ProbeResult{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ProbeResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return ProbeResult{}, fmt.Errorf("HEAD %s: %s", rawURL, resp.Status)
	}
	etag := resp.Header.Get("ETag")
	sizeStr := resp.Header.Get("Content-Length")
	if sizeStr == "" {
		sizeStr = fmt.Sprintf("%d", resp.ContentLength)
	}
	size, _ := strconv.ParseInt(sizeStr, 10, 64)
	return ProbeResult{
		Validator:    "CL" + sizeStr + "ET" + etag,
		Size:         size,
		AcceptRanges: strings.TrimSpace(resp.Header.Get("Accept-Ranges")),
	}, nil
}

// ValidatorKey is the partial-file key for a probe validator: the first 12
// lowercase hex characters of its SHA256, the same key the generated shell
// derives with `printf '%s' "$remote_validator" | sha256sum | cut -c1-12`.
func ValidatorKey(validator string) string {
	sum := sha256.Sum256([]byte(validator))
	return hex.EncodeToString(sum[:])[:12]
}

// ValidatorSize parses the length out of a "CL<len>ET..." validator string, or
// -1 when it is unparseable (an empty or absent probe result).
func ValidatorSize(validator string) int64 {
	if !strings.HasPrefix(validator, "CL") {
		return -1
	}
	rest := strings.TrimPrefix(validator, "CL")
	et := strings.Index(rest, "ET")
	if et < 0 {
		et = len(rest)
	}
	n, err := strconv.ParseInt(rest[:et], 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// ProbeFullSize returns the total size a ranged response implies, used to
// verify the appended bytes complete the object. It prefers the size the probe
// already read (the validator) and falls back to the instance-length in the
// response's Content-Range header, returning 0 when neither is known (nothing
// to check against).
func ProbeFullSize(validator string, resp *http.Response) int64 {
	if n := ValidatorSize(validator); n > 0 {
		return n
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if slash := strings.LastIndexByte(cr, '/'); slash >= 0 {
			if total, err := strconv.ParseInt(cr[slash+1:], 10, 64); err == nil {
				return total
			}
		}
	}
	return 0
}

// AcceptsByteRanges reports whether an origin's Accept-Ranges value says it
// serves ranges, which is what makes a resume possible.
func AcceptsByteRanges(acceptRanges string) bool {
	return strings.EqualFold(strings.TrimSpace(acceptRanges), "bytes")
}

// HFRedirectStripper returns a copy of base that removes the Authorization
// header whenever a redirect changes the host or the port, comparing the
// request's host rather than its registrable domain: Hugging Face answers a
// weights request with a redirect to its CDN, and a token scoped to
// huggingface.co has no business reaching a content host. base's own redirect
// policy runs first, and base's transport is shared, so every hop still dials
// through whatever guard base carries.
func HFRedirectStripper(base *http.Client) *http.Client {
	c := *base
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if base.CheckRedirect != nil {
			if err := base.CheckRedirect(req, via); err != nil {
				return err
			}
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
		}
		return nil
	}
	return &c
}

// WithCACertPool returns a cert pool seeded with base (or the system roots when
// base is nil) plus the supplied PEM CA bundles. When a model origin or a
// private MinIO sits behind a self-signed CA, this is what lets the download
// trust it without giving up the public roots.
func WithCACertPool(base *x509.CertPool, caCerts [][]byte) *x509.CertPool {
	pool := base
	if pool == nil {
		pool, _ = x509.SystemCertPool()
	}
	if pool == nil {
		pool = x509.NewCertPool()
	}
	for _, ca := range caCerts {
		pool.AppendCertsFromPEM(ca)
	}
	return pool
}

// LoadCADirectory returns the system roots plus the certificates in every file
// of dir, a mounted --ca-cert-configmap. Dotfiles and directories (the
// ConfigMap volume's ..data links) are skipped; a file holding no certificate
// is an error rather than a silently weaker trust store.
func LoadCADirectory(dir string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || entry.IsDir() {
			continue
		}
		pem, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no CA certificates in %s", entry.Name())
		}
	}
	return pool, nil
}
