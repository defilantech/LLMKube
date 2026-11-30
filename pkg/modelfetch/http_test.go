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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestProbeValidatorAndRedirectStrip pins the resume probe's wire format and
// the partial key derived from it. The format is the one the generated shell's
// headProbeFormat emits (internal/controller/model_storage.go:1133), and the
// key is its `sha256sum | cut -c1-12`
// (internal/controller/model_storage.go:1016).
func TestProbeValidatorAndRedirectStrip(t *testing.T) {
	t.Run("format", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("ETag", `"abc"`)
			w.Header().Set("Content-Length", "140000")
			w.Header().Set("Accept-Ranges", " bytes ")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		got, err := ProbeValidator(context.Background(), srv.Client(), srv.URL+"/model.gguf", "hf_secret")
		if err != nil {
			t.Fatalf("ProbeValidator: %v", err)
		}
		if want := `CL140000ET"abc"`; got.Validator != want {
			t.Errorf("validator = %q, want %q", got.Validator, want)
		}
		if got.Size != 140000 {
			t.Errorf("size = %d, want 140000", got.Size)
		}
		if got.AcceptRanges != "bytes" {
			t.Errorf("accept-ranges = %q, want %q", got.AcceptRanges, "bytes")
		}
		if gotAuth != "Bearer hf_secret" {
			t.Errorf("HEAD Authorization = %q, want the bearer token", gotAuth)
		}
	})

	t.Run("no-token-no-header", func(t *testing.T) {
		var present bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, present = r.Header["Authorization"]
			w.Header().Set("ETag", "e")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		if _, err := ProbeValidator(context.Background(), srv.Client(), srv.URL+"/m", ""); err != nil {
			t.Fatalf("ProbeValidator: %v", err)
		}
		if present {
			t.Error("Authorization header sent with no token")
		}
	})

	t.Run("size-fallback", func(t *testing.T) {
		// A HEAD answer that carries no Content-Length header: the validator
		// falls back to the response's parsed ContentLength, exactly as the
		// metal agent always has.
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Etag": []string{"e1"}},
				ContentLength: 4096,
				Body:          io.NopCloser(strings.NewReader("")),
			}, nil
		})}
		got, err := ProbeValidator(context.Background(), client, "https://origin.test/m.gguf", "")
		if err != nil {
			t.Fatalf("ProbeValidator: %v", err)
		}
		if want := "CL4096ETe1"; got.Validator != want {
			t.Errorf("validator = %q, want %q", got.Validator, want)
		}
		if got.Size != 4096 {
			t.Errorf("size = %d, want 4096", got.Size)
		}

		// The validator carries the Content-Length header's text verbatim, the
		// way curl's %header{content-length} does, not the number Go parsed out
		// of it.
		verbatim := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Etag": []string{"e2"}, "Content-Length": []string{"0140000"}},
				ContentLength: 140000,
				Body:          io.NopCloser(strings.NewReader("")),
			}, nil
		})}
		got, err = ProbeValidator(context.Background(), verbatim, "https://origin.test/m.gguf", "")
		if err != nil {
			t.Fatalf("ProbeValidator: %v", err)
		}
		if want := "CL0140000ETe2"; got.Validator != want {
			t.Errorf("validator = %q, want the header text verbatim %q", got.Validator, want)
		}
	})

	t.Run("status-error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()
		_, err := ProbeValidator(context.Background(), srv.Client(), srv.URL+"/missing", "")
		if err == nil || !strings.Contains(err.Error(), "HEAD ") {
			t.Fatalf("error = %v, want a HEAD status error", err)
		}
	})

	t.Run("validator-key", func(t *testing.T) {
		// Independent of the implementation: the first 12 hex characters of the
		// validator's SHA256.
		for validator, want := range map[string]string{
			`CL1234ET"abc"`: "e960088466ce",
			"CL140000ETabc": "b1b91bc18366",
			"":              "e3b0c44298fc",
		} {
			if got := ValidatorKey(validator); got != want {
				t.Errorf("ValidatorKey(%q) = %q, want %q", validator, got, want)
			}
		}
	})

	t.Run("sizes", func(t *testing.T) {
		if got := ValidatorSize("CL140000ETabc"); got != 140000 {
			t.Errorf("ValidatorSize = %d, want 140000", got)
		}
		if got := ValidatorSize("CLET"); got != -1 {
			t.Errorf("ValidatorSize(CLET) = %d, want -1", got)
		}
		if got := ValidatorSize(""); got != -1 {
			t.Errorf("ValidatorSize(empty) = %d, want -1", got)
		}
		if got := ValidatorSize("CLoopsET"); got != -1 {
			t.Errorf("ValidatorSize(unparseable) = %d, want -1", got)
		}
		ranged := &http.Response{Header: http.Header{"Content-Range": []string{"bytes 10-19/140000"}}}
		if got := ProbeFullSize("CL0ETx", ranged); got != 140000 {
			t.Errorf("ProbeFullSize(Content-Range) = %d, want 140000", got)
		}
		if got := ProbeFullSize("CL140000ETx", ranged); got != 140000 {
			t.Errorf("ProbeFullSize(prefers validator) = %d, want 140000", got)
		}
		if got := ProbeFullSize("CL0ETx", &http.Response{Header: http.Header{}}); got != 0 {
			t.Errorf("ProbeFullSize(unknown) = %d, want 0", got)
		}
	})

	t.Run("accepts-ranges", func(t *testing.T) {
		for value, want := range map[string]bool{
			"bytes":   true,
			" Bytes ": true,
			"BVytes":  false,
			"none":    false,
			"":        false,
		} {
			if got := AcceptsByteRanges(value); got != want {
				t.Errorf("AcceptsByteRanges(%q) = %v, want %v", value, got, want)
			}
		}
	})
}

// TestHFRedirectStripper pins where the bearer token may follow a redirect:
// net/http already drops Authorization across domains, but keeps it for a
// subdomain and for a new port on the same host, so the stripper decides from
// the Host (host and port) instead.
func TestHFRedirectStripper(t *testing.T) {
	newClient := func() *http.Client {
		return &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	}

	t.Run("policy", func(t *testing.T) {
		base := newClient()
		client := HFRedirectStripper(base)
		for _, tc := range []struct {
			name string
			from string
			to   string
		}{
			{name: "same-origin", from: "https://hf.test/a/resolve/x", to: "https://hf.test/b/resolve/x"},
			{name: "new-port", from: "https://hf.test/a", to: "https://hf.test:8443/a"},
			{name: "subdomain", from: "https://hf.test/a", to: "https://cdn.hf.test/a"},
			{name: "other-host", from: "https://hf.test/a", to: "https://elsewhere.test/a"},
		} {
			from, err := http.NewRequest(http.MethodGet, tc.from, nil)
			if err != nil {
				t.Fatal(err)
			}
			to, err := http.NewRequest(http.MethodGet, tc.to, nil)
			if err != nil {
				t.Fatal(err)
			}
			to.Header.Set("Authorization", "Bearer hf_secret")
			if err := client.CheckRedirect(to, []*http.Request{from}); err != nil {
				t.Fatalf("%s: CheckRedirect: %v", tc.name, err)
			}
			kept := to.Header.Get("Authorization") != ""
			wantKept := tc.name == "same-origin"
			if kept != wantKept {
				t.Errorf("%s: Authorization present = %v, want %v", tc.name, kept, wantKept)
			}
		}
	})

	t.Run("base-policy-runs-first", func(t *testing.T) {
		sentinel := errors.New("hop cap")
		base := newClient()
		base.CheckRedirect = func(*http.Request, []*http.Request) error { return sentinel }
		client := HFRedirectStripper(base)

		from, err := http.NewRequest(http.MethodGet, "https://hf.test/a", nil)
		if err != nil {
			t.Fatal(err)
		}
		to, err := http.NewRequest(http.MethodGet, "https://hf.test/b", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.CheckRedirect(to, []*http.Request{from}); !errors.Is(err, sentinel) {
			t.Errorf("CheckRedirect error = %v, want the base client's policy error", err)
		}
	})

	t.Run("same-host-new-port", func(t *testing.T) {
		var mu sync.Mutex
		var secondAuth string
		second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			secondAuth = r.Header.Get("Authorization")
			mu.Unlock()
			_, _ = w.Write([]byte("weights"))
		}))
		defer second.Close()
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, second.URL+"/moved", http.StatusTemporaryRedirect)
		}))
		defer first.Close()

		client := HFRedirectStripper(newClient())
		req, err := http.NewRequest(http.MethodGet, first.URL+"/model.gguf", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer hf_secret")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		mu.Lock()
		defer mu.Unlock()
		if secondAuth != "" {
			t.Errorf("redirect to a new port on the same host carried Authorization %q", secondAuth)
		}
	})

	t.Run("same-origin-keeps", func(t *testing.T) {
		var mu sync.Mutex
		var hopAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/model.gguf" {
				http.Redirect(w, r, "/moved/model.gguf", http.StatusTemporaryRedirect)
				return
			}
			mu.Lock()
			hopAuth = r.Header.Get("Authorization")
			mu.Unlock()
			_, _ = w.Write([]byte("weights"))
		}))
		defer srv.Close()

		client := HFRedirectStripper(newClient())
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/model.gguf", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer hf_secret")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		mu.Lock()
		defer mu.Unlock()
		if hopAuth != "Bearer hf_secret" {
			t.Errorf("same-origin redirect hop Authorization = %q, want the token", hopAuth)
		}
	})
}

// TestLoadCADirectory pins the mounted-CA rule: system roots plus every
// certificate file, dotfiles and directories skipped, and a file with no
// certificate an error.
func TestLoadCADirectory(t *testing.T) {
	caPEM, caCert, caKey := makeTestCA(t)

	t.Run("system-roots", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		// A ConfigMap volume's ..data link and a stray dotfile are skipped.
		if err := os.Symlink(dir, filepath.Join(dir, "..data")); err != nil && !os.IsExist(err) {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".hidden"), []byte("not a cert"), 0o600); err != nil {
			t.Fatal(err)
		}

		pool, err := LoadCADirectory(dir)
		if err != nil {
			t.Fatalf("LoadCADirectory: %v", err)
		}
		sys, err := x509.SystemCertPool()
		if err != nil {
			t.Fatalf("SystemCertPool: %v", err)
		}
		want := WithCACertPool(sys, [][]byte{caPEM})
		if !pool.Equal(want) {
			t.Error("LoadCADirectory pool is not the system roots plus the mounted CA")
		}
		verifyWithCA(t, pool, caCert, caKey)
	})

	t.Run("non-pem", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "notpem.txt"), []byte("not a cert"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadCADirectory(dir)
		if err == nil || !strings.Contains(err.Error(), "no CA certificates in notpem.txt") {
			t.Fatalf("error = %v, want the no-certificates error", err)
		}
	})

	t.Run("with-pool", func(t *testing.T) {
		sys, err := x509.SystemCertPool()
		if err != nil {
			t.Fatalf("SystemCertPool: %v", err)
		}
		if got := WithCACertPool(sys, nil); !got.Equal(sys) {
			t.Error("WithCACertPool with no bundles changed the pool")
		}
		fresh := WithCACertPool(nil, [][]byte{caPEM})
		if fresh == nil || !fresh.Equal(WithCACertPool(sys, [][]byte{caPEM})) {
			t.Error("WithCACertPool(nil, ca) is not the system roots plus the CA")
		}
		verifyWithCA(t, fresh, caCert, caKey)
	})
}

// makeTestCA returns a self-signed CA's PEM, parsed certificate and key.
func makeTestCA(t *testing.T) ([]byte, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "llmkube-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert, key
}

// verifyWithCA proves pool trusts a leaf issued by caCert.
func verifyWithCA(t *testing.T, pool *x509.CertPool, caCert *x509.Certificate, caKey *ecdsa.PrivateKey) {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "origin.test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{"origin.test"},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse leaf certificate: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "origin.test"}); err != nil {
		t.Errorf("leaf does not verify against the loaded pool: %v", err)
	}
}

// roundTripFunc adapts a func to http.RoundTripper for tests.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
