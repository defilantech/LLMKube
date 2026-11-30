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

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/downloadprogress"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

// The Go fetcher is a second implementation of the init container's contract,
// so every behavior here is proved by running the SAME fixture through both:
// the generated shell from buildModelInitCommand, executed the way the init
// container runs it, and modelfetch.Run. The assertions compare the two output
// streams, the exit status, the whole artifact tree each side leaves behind,
// and the reason model_transfer_diag reports.
//
// These tests need the init image's shell environment (Linux curl, flock,
// stat -c, sha256sum), so they run under lk-linux and skip on macOS. The
// package still compiles on both, which is what a macOS `go test` proves.

// fetchFixture is every input both sides are built from. Deriving the shell
// flags and the Plan from one struct is what stops the two sides being
// configured differently, which would make the comparison prove nothing.
type fetchFixture struct {
	source      string
	kind        string
	useCache    bool
	refresh     string
	sha256      string
	localSource string
	prefetch    bool
}

func (fx fetchFixture) basename() string { return "model.gguf" }

// dest is where the artifact lands inside a run's directory.
func (fx fetchFixture) dest(dir string) string { return filepath.Join(dir, fx.basename()) }

// command is the generated init script this fixture renders.
func (fx fetchFixture) command() string {
	return buildModelInitCommand(
		fx.kind == modelfetch.SourceKindLocal,
		fx.kind == modelfetch.SourceKindS3,
		fx.useCache,
		fx.kind == modelfetch.SourceKindHF,
		fx.sha256 != "",
		fx.refresh,
	)
}

// plan is the JSON plan the Go fetcher consumes for the same fixture.
func (fx fetchFixture) plan(dir string) modelfetch.Plan {
	plan := modelfetch.Plan{
		Mode:           modelfetch.ModeStage,
		UseCache:       fx.useCache,
		RefreshPolicy:  fx.refresh,
		Source:         fx.source,
		SourceKind:     fx.kind,
		DestPath:       fx.dest(dir),
		SHA256:         fx.sha256,
		PrefetchStager: fx.prefetch,
	}
	if fx.useCache {
		plan.CacheDir = dir
	}
	if fx.kind == modelfetch.SourceKindLocal {
		plan.LocalSourcePath = fx.localSource
	}
	return plan
}

// fetchResult is one side's run: what it printed, whether it failed, and where
// its artifacts are.
type fetchResult struct {
	dir    string
	stdout string
	stderr string
	err    error
}

func (r fetchResult) failed() bool { return r.err != nil }

// fetchEnv is the process environment both sides get. An absent key is not set.
type fetchEnv map[string]string

// runShellFetch executes the generated script under sh with the fixture's env.
// A local source's mount path is substituted with the fixture's file: the
// script hardcodes /host-model/model.gguf because that is where the controller
// mounts it, and the test cannot create that path.
func runShellFetch(t *testing.T, fx fetchFixture, dir string, env fetchEnv, pathPrefix string) fetchResult {
	t.Helper()
	cacheDir := ""
	if fx.useCache {
		cacheDir = dir
	}
	script := fx.command()
	if fx.kind == modelfetch.SourceKindLocal {
		script = strings.ReplaceAll(script, "/host-model/model.gguf", fx.localSource)
	}
	cmd := exec.Command("sh", "-c", script)
	path := os.Getenv("PATH")
	if pathPrefix != "" {
		path = pathPrefix + ":" + path
	}
	cmd.Env = []string{
		"PATH=" + path,
		"MODEL_SOURCE=" + fx.source,
		"MODEL_PATH=" + fx.dest(dir),
		"CACHE_DIR=" + cacheDir,
		"LLMKUBE_PREFETCH_STAGER=" + strconv.FormatBool(fx.prefetch),
	}
	if pathPrefix != "" {
		cmd.Env = append(cmd.Env, "REAL_STAT="+statPath(t))
	}
	if fx.sha256 != "" {
		cmd.Env = append(cmd.Env, "MODEL_SHA256="+fx.sha256)
	}
	if fx.kind == modelfetch.SourceKindS3 {
		bucket, key, err := modelfetch.ParseS3Source(fx.source)
		if err != nil {
			t.Fatalf("parse s3 source: %v", err)
		}
		cmd.Env = append(cmd.Env, "S3_BUCKET="+bucket, "S3_KEY="+key)
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return fetchResult{dir: dir, stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// runGoFetch runs the same fixture through modelfetch.Run.
func runGoFetch(t *testing.T, fx fetchFixture, dir string, fs modelfetch.CacheFS, env fetchEnv) fetchResult {
	t.Helper()
	// Clear every variable a run could inherit from the developer's shell, then
	// set the fixture's. The Go side reads the process environment because that
	// is how the source Secret reaches it.
	for _, key := range []string{
		"HF_TOKEN", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_REGION",
		"AWS_ENDPOINT_URL", "PROGRESS_INTERVAL",
	} {
		t.Setenv(key, env[key])
	}
	data, err := json.Marshal(fx.plan(dir))
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	var stdout, stderr bytes.Buffer
	err = modelfetch.Run(context.Background(), []string{"--plan", string(data)},
		modelfetch.WithWriters(&stdout, &stderr), modelfetch.WithCacheFS(fs))
	return fetchResult{dir: dir, stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// hostFS is the real filesystem with FUSE detection as the host reports it.
func hostFS() modelfetch.CacheFS { return modelfetch.OSCacheFS{} }

// fuseFS presents a FUSE cache, which a test host cannot mount.
type fuseFS struct{ modelfetch.OSCacheFS }

func (fuseFS) IsFUSE(string) (bool, bool) { return true, true }

// parity runs one fixture through both sides on separate directories and
// asserts the exit status, the tree each left, and, for a failure, the
// diagnosis the controller would report.
func parity(
	t *testing.T, fx fetchFixture, env fetchEnv, fs modelfetch.CacheFS, shellPath string,
) (fetchResult, fetchResult) {
	t.Helper()
	shell := runShellFetch(t, fx, t.TempDir(), env, shellPath)
	jar := runGoFetch(t, fx, t.TempDir(), fs, env)
	if shell.failed() != jar.failed() {
		t.Fatalf("exit status differs: shell err=%v, go err=%v\nshell stdout:\n%s\nshell stderr:\n%s\n"+
			"go stdout:\n%s\ngo stderr:\n%s",
			shell.err, jar.err, shell.stdout, shell.stderr, jar.stdout, jar.stderr)
	}
	assertSameTree(t, shell, jar)
	if shell.failed() {
		shellFailure, shellOK := matchModelTransferFailure(shell.stderr)
		goFailure, goOK := matchModelTransferFailure(jar.stderr)
		switch {
		case shellOK != goOK:
			t.Errorf("diagnosis differs: shell found=%v (%s), go found=%v (%s)\nshell stderr:\n%s\ngo stderr:\n%s",
				shellOK, shellFailure.reason, goOK, goFailure.reason, shell.stderr, jar.stderr)
		case shellOK && shellFailure.reason != goFailure.reason:
			t.Errorf("diagnosis reason differs: shell %s, go %s\nshell stderr:\n%s\ngo stderr:\n%s",
				shellFailure.reason, goFailure.reason, shell.stderr, jar.stderr)
		}
	}
	return shell, jar
}

// assertSameTree compares every file both runs left, relative to their own
// directories. A stamp's mtime is checked against its file on each side and
// then normalized, because two runs a second apart can honestly differ there.
func assertSameTree(t *testing.T, shell, jar fetchResult) {
	t.Helper()
	want := snapshotTree(t, shell.dir)
	got := snapshotTree(t, jar.dir)
	if reflect.DeepEqual(want, got) {
		return
	}
	for path, content := range want {
		other, ok := got[path]
		if !ok {
			t.Errorf("%s: the shell left it, the Go run did not", path)
			continue
		}
		if other != content {
			t.Errorf("%s: shell %q, go %q", path, content, other)
		}
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			t.Errorf("%s: the Go run left it, the shell did not", path)
		}
	}
}

// snapshotTree maps every file under dir to its content, with stamps reduced to
// their digest and size.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = normalizeStamp(t, path, rel, string(data))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return files
}

// normalizeStamp checks a stamp describes its file and replaces the mtime with
// a placeholder, the one field two runs cannot agree on.
func normalizeStamp(t *testing.T, path, rel, content string) string {
	t.Helper()
	if !strings.HasSuffix(rel, ".sha256") {
		return content
	}
	fields := strings.Fields(content)
	if len(fields) != 3 {
		t.Fatalf("%s: stamp %q is not a digest+size+mtime triple", rel, content)
	}
	target := strings.TrimSuffix(path, ".sha256")
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatalf("%s: stat the stamped file: %v", rel, err)
	}
	if fields[1] != strconv.FormatInt(fi.Size(), 10) || fields[2] != strconv.FormatInt(fi.ModTime().Unix(), 10) {
		t.Fatalf("%s: stamp %q does not describe %s (%d bytes, mtime %d)",
			rel, content, target, fi.Size(), fi.ModTime().Unix())
	}
	return fields[0] + " " + fields[1] + " <mtime>"
}

// requireLines asserts the operator-visible lines appear on both sides.
func requireLines(t *testing.T, shell, jar fetchResult, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(shell.stdout, line) {
			t.Errorf("shell stdout lacks %q:\n%s", line, shell.stdout)
		}
		if !strings.Contains(jar.stdout, line) {
			t.Errorf("go stdout lacks %q:\n%s", line, jar.stdout)
		}
	}
}

// digestOf is the lowercase SHA256 of data.
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// setupCacheDir creates a run directory, optionally seeded with files.
func setupCacheDir(t *testing.T, seed map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range seed {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	return dir
}

// tempPartials lists the *.tmp files a run left.
func tempPartials(t *testing.T, dir string) []string {
	t.Helper()
	partials, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil {
		t.Fatalf("glob partials: %v", err)
	}
	return partials
}

func TestFetchParity_SingleFileHTTPAndResume(t *testing.T) {
	requireInitShellEnvironment(t)

	t.Run("cold download", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		requireLines(t, shell, jar, "Downloading model...", "Model downloaded successfully")
		if got := string(readOrFailBytes(t, filepath.Join(jar.dir, "model.gguf"))); got != string(o.content()) {
			t.Errorf("go dest = %d bytes, want the origin's %d", len(got), len(o.content()))
		}
	})

	t.Run("emptyDir download", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: false, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		requireLines(t, shell, jar, "Model downloaded successfully")
	})

	t.Run("warm cache makes no request", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		seed := map[string][]byte{"model.gguf": o.content()}
		beforeFull, beforeRanged := o.fullFromZero.Load(), o.rangeRequests.Load()
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("warm cache failed: shell %v, go %v", shell.err, jar.err)
		}
		if full, ranged := o.fullFromZero.Load(), o.rangeRequests.Load(); full != beforeFull || ranged != beforeRanged {
			t.Errorf("the origin was asked %d more full and %d more ranged transfers; a warm cache must make none",
				full-beforeFull, ranged-beforeRanged)
		}
		requireLines(t, shell, jar, "Model already cached, skipping download")
	})

	t.Run("resume keeps the bytes already held", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		body := o.content()
		offset := 5000
		// The seeded prefix is a byte the origin never serves, so a re-download
		// from zero would overwrite it and a resume would keep it.
		seeded := bytes.Repeat([]byte("Z"), offset)
		validator := shellValidator(strconv.Itoa(len(body)), o.validator())
		partial := "model.gguf." + partialKey(validator) + ".tmp"
		seed := map[string][]byte{partial: seeded}
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("resume failed: shell %v, go %v", shell.err, jar.err)
		}
		for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
			got := readOrFailBytes(t, filepath.Join(dir, "model.gguf"))
			if !bytes.Equal(got[:offset], seeded) {
				t.Errorf("%s: the held prefix was re-fetched", name)
			}
			if !bytes.Equal(got[offset:], body[offset:]) {
				t.Errorf("%s: the resumed tail is not the origin's bytes", name)
			}
		}
		if o.rangeRequests.Load() == 0 {
			t.Error("the origin was never asked for a range; the transfer restarted from zero")
		}
		assertSameTree(t, shell, jar)
	})

	t.Run("a changed ETag evicts the stale partial without splicing", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		staleKey := "model.gguf." + partialKey(shellValidator(strconv.Itoa(contentALen), `"vA"`)) + ".tmp"
		stale := map[string][]byte{staleKey: bytes.Repeat([]byte("A"), 1000)}
		o.version.Store("B")
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell := runShellFetch(t, fx, setupCacheDir(t, stale), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, stale), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("the re-download failed: shell %v, go %v", shell.err, jar.err)
		}
		for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
			if partials := tempPartials(t, dir); len(partials) != 0 {
				t.Errorf("%s left partials %v", name, partials)
			}
			got := readOrFailBytes(t, filepath.Join(dir, "model.gguf"))
			if len(got) != contentBLen {
				t.Errorf("%s: dest is %d bytes, want %d (a splice of A onto B would be a third size)", name, len(got), contentBLen)
			}
		}
		assertSameTree(t, shell, jar)
	})

	t.Run("an origin without Accept-Ranges drops the stale partial", func(t *testing.T) {
		body := bytes.Repeat([]byte("C"), 20000)
		var mu sync.Mutex
		var ranges []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				return
			}
			if rng := r.Header.Get("Range"); rng != "" {
				mu.Lock()
				ranges = append(ranges, rng)
				mu.Unlock()
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		partial := "model.gguf." + partialKey(shellValidator(strconv.Itoa(len(body)), "")) + ".tmp"
		seed := map[string][]byte{partial: []byte("junk")}
		fx := fetchFixture{source: srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("an origin without Accept-Ranges must succeed: shell %v, go %v\n%s\n%s",
				shell.err, jar.err, shell.stderr, jar.stderr)
		}
		mu.Lock()
		sent := append([]string(nil), ranges...)
		mu.Unlock()
		if len(sent) != 0 {
			t.Errorf("ranges sent = %v; the stale partial must be dropped before the transfer", sent)
		}
		assertSameTree(t, shell, jar)
	})

	t.Run("a truncated transfer keeps the partial", func(t *testing.T) {
		const total = 40000
		body := bytes.Repeat([]byte("D"), total)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.Itoa(total))
				w.Header().Set("Accept-Ranges", "bytes")
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(total))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body[:total/2])
		}))
		t.Cleanup(srv.Close)

		fx := fetchFixture{source: srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		if !shell.failed() || !jar.failed() {
			t.Fatalf("a truncated transfer must fail: shell %v, go %v", shell.err, jar.err)
		}
		for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
			partials := tempPartials(t, dir)
			if len(partials) != 1 {
				t.Fatalf("%s: partials = %v, want the interrupted partial kept", name, partials)
			}
			fi, err := os.Stat(partials[0])
			if err != nil {
				t.Fatal(err)
			}
			if fi.Size() != total/2 {
				t.Errorf("%s: partial is %d bytes, want the %d the origin sent", name, fi.Size(), total/2)
			}
		}
		assertSameTree(t, shell, jar)
	})
}

func TestFetchParity_SingleFileHFAuthAndRedirect(t *testing.T) {
	requireInitShellEnvironment(t)

	// newHop records the Authorization header of every request it serves and
	// optionally redirects to another origin.
	newHop := func(t *testing.T, redirect string) (*httptest.Server, *tokenRecorder) {
		t.Helper()
		recorder := &tokenRecorder{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recorder.record(r.Header.Get("Authorization"), r.Method)
			if redirect != "" {
				http.Redirect(w, r, redirect, http.StatusFound)
				return
			}
			body := []byte("weights-from-cdn")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		return srv, recorder
	}

	t.Run("the token stops at the CDN hop", func(t *testing.T) {
		cdn, cdnAuth := newHop(t, "")
		origin, originAuth := newHop(t, cdn.URL+"/blob")
		fx := fetchFixture{source: origin.URL + "/model.gguf", kind: modelfetch.SourceKindHF,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, fetchEnv{"HF_TOKEN": "hf_secret"}, hostFS(), "")
		if shell.failed() || jar.failed() {
			t.Fatalf("the redirecting download failed: shell %v, go %v", shell.err, jar.err)
		}
		if !originAuth.sawToken() {
			t.Errorf("the origin never saw the token: %v", originAuth.auth())
		}
		if cdnAuth.sawToken() {
			t.Errorf("the token reached the CDN: %v", cdnAuth.auth())
		}
	})

	t.Run("no token on an ungated repository", func(t *testing.T) {
		cdn, cdnAuth := newHop(t, "")
		origin, originAuth := newHop(t, cdn.URL+"/blob")
		fx := fetchFixture{source: origin.URL + "/model.gguf", kind: modelfetch.SourceKindHF,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		if shell.failed() || jar.failed() {
			t.Fatalf("an ungated download failed: shell %v, go %v", shell.err, jar.err)
		}
		if originAuth.sawToken() || cdnAuth.sawToken() {
			t.Errorf("a token was sent with none configured: %v %v", originAuth.auth(), cdnAuth.auth())
		}
	})

	t.Run("a gated origin refuses the anonymous request", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Length", "7")
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write([]byte("weights"))
		}))
		t.Cleanup(srv.Close)
		fx := fetchFixture{source: srv.URL + "/model.gguf", kind: modelfetch.SourceKindHF,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		if !shell.failed() || !jar.failed() {
			t.Fatalf("an anonymous request to a gated origin must fail: shell %v, go %v", shell.err, jar.err)
		}
		for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
			failure, ok := matchModelTransferFailure(msg)
			if !ok || failure.reason != ReasonModelSourceUnauthorized {
				t.Errorf("%s: reason = %q (found %v), want %q\n%s",
					name, failure.reason, ok, ReasonModelSourceUnauthorized, msg)
			}
		}
	})
}

func TestFetchParity_SingleFileS3(t *testing.T) {
	requireInitShellEnvironment(t)

	// newS3Origin serves path-style objects and refuses an empty access key the
	// way S3 does.
	newS3Origin := func(t *testing.T, body []byte) (*httptest.Server, *tokenRecorder) {
		t.Helper()
		recorder := &tokenRecorder{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			recorder.record(auth, r.Method)
			if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=") ||
				strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=/") {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code></Error>"))
				return
			}
			if r.URL.Path != "/bucket/model.gguf" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)
		return srv, recorder
	}
	s3Env := func(srv *httptest.Server) fetchEnv {
		return fetchEnv{
			"AWS_ENDPOINT_URL":      srv.URL,
			"AWS_REGION":            "us-east-1",
			"AWS_ACCESS_KEY_ID":     "AKIAEXAMPLE0000000",
			"AWS_SECRET_ACCESS_KEY": "secretaccesskeyvalue0000000000000",
		}
	}

	t.Run("cached download carries a SigV4 signature", func(t *testing.T) {
		srv, seen := newS3Origin(t, []byte("s3-weights"))
		fx := fetchFixture{source: "s3://bucket/model.gguf", kind: modelfetch.SourceKindS3,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, s3Env(srv), hostFS(), "")
		if shell.failed() || jar.failed() {
			t.Fatalf("S3 download failed: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Downloading model from S3...", "Model downloaded successfully")
		if !seen.sawSigV4() {
			t.Errorf("no SigV4 Authorization header reached the endpoint: %v", seen.auth())
		}
	})

	t.Run("emptyDir download", func(t *testing.T) {
		srv, _ := newS3Origin(t, []byte("s3-weights"))
		fx := fetchFixture{source: "s3://bucket/model.gguf", kind: modelfetch.SourceKindS3,
			useCache: false, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, s3Env(srv), hostFS(), "")
		requireLines(t, shell, jar, "Model downloaded successfully")
	})

	t.Run("cache hit makes no request", func(t *testing.T) {
		srv, seen := newS3Origin(t, []byte("s3-weights"))
		seed := map[string][]byte{"model.gguf": []byte("s3-weights")}
		fx := fetchFixture{source: "s3://bucket/model.gguf", kind: modelfetch.SourceKindS3,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), s3Env(srv), "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), s3Env(srv))
		if shell.failed() || jar.failed() {
			t.Fatalf("warm cache failed: shell %v, go %v", shell.err, jar.err)
		}
		if seen.count() != 0 {
			t.Errorf("the endpoint saw %d requests for a warm cache", seen.count())
		}
		requireLines(t, shell, jar, "Model already cached, skipping download")
	})

	t.Run("OnChange on an S3 source still behaves as a cache check", func(t *testing.T) {
		srv, seen := newS3Origin(t, []byte("s3-weights"))
		seed := map[string][]byte{"model.gguf": []byte("s3-weights")}
		fx := fetchFixture{source: "s3://bucket/model.gguf", kind: modelfetch.SourceKindS3,
			useCache: true, refresh: RefreshPolicyOnChange}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), s3Env(srv), "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), s3Env(srv))
		if shell.failed() || jar.failed() {
			t.Fatalf("warm cache failed: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Model already cached, skipping download")
		if seen.count() != 0 {
			t.Errorf("the endpoint saw %d requests; the S3 branch must come before the OnChange one", seen.count())
		}
	})

	t.Run("missing credentials are refused by the endpoint", func(t *testing.T) {
		srv, _ := newS3Origin(t, []byte("s3-weights"))
		fx := fetchFixture{source: "s3://bucket/model.gguf", kind: modelfetch.SourceKindS3,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		env := fetchEnv{"AWS_ENDPOINT_URL": srv.URL, "AWS_REGION": "us-east-1"}
		shell, jar := parity(t, fx, env, hostFS(), "")
		if !shell.failed() || !jar.failed() {
			t.Fatalf("an empty access key must fail: shell %v, go %v", shell.err, jar.err)
		}
		for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
			failure, ok := matchModelTransferFailure(msg)
			if !ok || failure.reason != ReasonModelSourceUnauthorized {
				t.Errorf("%s: reason = %q (found %v), want %q\n%s",
					name, failure.reason, ok, ReasonModelSourceUnauthorized, msg)
			}
		}
	})
}

func TestFetchParity_SingleFileLocal(t *testing.T) {
	requireInitShellEnvironment(t)

	src := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(src, []byte("local-weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	localFixture := func(useCache bool) fetchFixture {
		return fetchFixture{source: src, kind: modelfetch.SourceKindLocal,
			useCache: useCache, refresh: RefreshPolicyIfNotPresent, localSource: src}
	}

	t.Run("copy into the cache", func(t *testing.T) {
		shell, jar := parity(t, localFixture(true), nil, hostFS(), "")
		requireLines(t, shell, jar, "Copying model from local source...", "Model copied successfully")
	})

	t.Run("warm cache skips the copy", func(t *testing.T) {
		seed := map[string][]byte{"model.gguf": []byte("cached")}
		fx := localFixture(true)
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("warm cache failed: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Model already cached, skipping copy")
	})

	t.Run("uncached local source is refused", func(t *testing.T) {
		shell, jar := parity(t, localFixture(false), nil, hostFS(), "")
		if !shell.failed() || !jar.failed() {
			t.Fatalf("an uncached local source must fail: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Local model source requires model cache to be configured.")
	})
}

// sha256Case is the fixture set the digest subtests share.
type sha256Case struct {
	body     []byte
	pinned   fetchFixture
	wrongPin fetchFixture
	digest   string
	marker   string
}

func newSHA256Case(t *testing.T) sha256Case {
	t.Helper()
	body := []byte("pinned-weights")
	source, _ := servedOnce(t, body)
	digest := digestOf(body)
	wrong := digestOf([]byte("other bytes"))
	return sha256Case{
		body:   body,
		digest: digest,
		pinned: fetchFixture{source: source, kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent, sha256: digest},
		wrongPin: fetchFixture{source: source, kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent, sha256: wrong},
		marker: "model.gguf." + wrong + ".sha256-rejected",
	}
}

// servedOnce serves content with the headers a resumable origin sends.
func servedOnce(t *testing.T, content []byte) (string, *tokenRecorder) {
	t.Helper()
	recorder := &tokenRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record("", r.Method)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(content)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/model.gguf", recorder
}

// writeStampFor records the digest+size+mtime triple that makes a stamp hit.
func writeStampFor(t *testing.T, dir, name, digest string) {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	stamp := fmt.Sprintf("%s %d %d", digest, fi.Size(), fi.ModTime().Unix())
	if err := os.WriteFile(filepath.Join(dir, name+".sha256"), []byte(stamp), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFetchParity_SingleFileSHA256(t *testing.T) {
	requireInitShellEnvironment(t)
	t.Run("a verified publish writes the stamp", paritySHA256Publish)
	t.Run("a warm cache hits the stamp without reading the file", paritySHA256StampHit)
	t.Run("a mismatch discards the partial and records the rejection", paritySHA256Mismatch)
	t.Run("a co-tenant copy survives the rejection", paritySHA256CoTenant)
	t.Run("a pinned copy is kept when the marker is on file", paritySHA256PinnedKept)
}

func paritySHA256Publish(t *testing.T) {
	tc := newSHA256Case(t)
	shell, jar := parity(t, tc.pinned, nil, hostFS(), "")
	if shell.failed() || jar.failed() {
		t.Fatalf("pinned download failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Model downloaded successfully")
	// A cold download that succeeds says nothing on stderr: the digest gate
	// must not hash a destination that does not exist yet.
	if jar.stderr != "" {
		t.Errorf("go stderr = %q; a successful cold download must be quiet", jar.stderr)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if stamp := readOrFail(t, filepath.Join(dir, "model.gguf.sha256")); !strings.HasPrefix(stamp, tc.digest+" ") {
			t.Errorf("%s: stamp = %q, want the digest first", name, stamp)
		}
	}
	fi, err := os.Stat(filepath.Join(jar.dir, "model.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o044 != 0o044 {
		t.Errorf("mode = %v; a serving container under another uid must read it", fi.Mode().Perm())
	}
}

func paritySHA256StampHit(t *testing.T) {
	// A stamp hit needs only stat. Mode 000 makes a re-hash fail, so a
	// success proves the bytes were not read.
	tc := newSHA256Case(t)
	seed := map[string][]byte{"model.gguf": tc.body}
	shellDir := setupCacheDir(t, seed)
	goDir := setupCacheDir(t, seed)
	for _, dir := range []string{shellDir, goDir} {
		writeStampFor(t, dir, "model.gguf", tc.digest)
		modelPath := filepath.Join(dir, "model.gguf")
		//nolint:gosec // G302: a mode-000 file is the fixture, not a shipped file
		if err := os.Chmod(modelPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			//nolint:gosec // G302: restoring the fixture's mode so the temp dir can be removed
			_ = os.Chmod(modelPath, 0o644)
		})
	}
	shell := runShellFetch(t, tc.pinned, shellDir, nil, "")
	jar := runGoFetch(t, tc.pinned, goDir, hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("stamp hit failed: shell %v, go %v\n%s\n%s", shell.err, jar.err, shell.stderr, jar.stderr)
	}
	requireLines(t, shell, jar, "Model verified against spec.sha256 (stamp hit, skipped re-hashing)")
}

func paritySHA256Mismatch(t *testing.T) {
	tc := newSHA256Case(t)
	shell, jar := parity(t, tc.wrongPin, nil, hostFS(), "")
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a digest mismatch must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if _, err := os.Stat(filepath.Join(dir, tc.marker)); err != nil {
			t.Errorf("%s: marker missing: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "model.gguf")); !os.IsNotExist(err) {
			t.Errorf("%s: dest exists (err %v); a rejected pin must not publish", name, err)
		}
		if partials := tempPartials(t, dir); len(partials) != 0 {
			t.Errorf("%s: partials = %v", name, partials)
		}
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != inferencev1alpha1.ReasonModelDigestMismatch {
			t.Errorf("%s: reason = %q (found %v), want %q\n%s",
				name, failure.reason, ok, inferencev1alpha1.ReasonModelDigestMismatch, msg)
		}
	}

	t.Run("the marker fails the retry before any transfer", func(t *testing.T) {
		source, seen := servedOnce(t, tc.body)
		retry := tc.wrongPin
		retry.source = source
		seed := map[string][]byte{tc.marker: []byte(tc.wrongPin.sha256)}
		shellAgain := runShellFetch(t, retry, setupCacheDir(t, seed), nil, "")
		jarAgain := runGoFetch(t, retry, setupCacheDir(t, seed), hostFS(), nil)
		if !shellAgain.failed() || !jarAgain.failed() {
			t.Fatalf("the retry must fail fast: shell %v, go %v", shellAgain.err, jarAgain.err)
		}
		for name, out := range map[string][2]string{
			"shell": {shellAgain.stdout, shellAgain.stderr},
			"go":    {jarAgain.stdout, jarAgain.stderr},
		} {
			if !strings.Contains(out[0]+out[1], "fix the Model or delete") {
				t.Errorf("%s: no retry instruction in stdout %q stderr %q", name, out[0], out[1])
			}
		}
		if seen.count() != 0 {
			t.Errorf("the retry made %d requests; a rejected pin must fail before any transfer", seen.count())
		}
	})
}

func paritySHA256CoTenant(t *testing.T) {
	tc := newSHA256Case(t)
	coTenant := map[string][]byte{"model.gguf": []byte("co-tenant-weights")}
	shell := runShellFetch(t, tc.wrongPin, setupCacheDir(t, coTenant), nil, "")
	jar := runGoFetch(t, tc.wrongPin, setupCacheDir(t, coTenant), hostFS(), nil)
	if !shell.failed() || !jar.failed() {
		t.Fatalf("the mismatch must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if got := string(readOrFailBytes(t, filepath.Join(dir, "model.gguf"))); got != "co-tenant-weights" {
			t.Errorf("%s: co-tenant copy = %q; a rejected pin must not delete it", name, got)
		}
	}
	assertSameTree(t, shell, jar)
}

func paritySHA256PinnedKept(t *testing.T) {
	tc := newSHA256Case(t)
	shellDir := setupCacheDir(t, map[string][]byte{"model.gguf": tc.body})
	goDir := setupCacheDir(t, map[string][]byte{"model.gguf": tc.body})
	for _, dir := range []string{shellDir, goDir} {
		writeStampFor(t, dir, "model.gguf", tc.digest)
		if err := os.WriteFile(filepath.Join(dir, "model.gguf."+tc.digest+".sha256-rejected"),
			[]byte(tc.digest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	shell := runShellFetch(t, tc.pinned, shellDir, nil, "")
	jar := runGoFetch(t, tc.pinned, goDir, hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a valid pinned copy must be served: shell %v, go %v\n%s\n%s",
			shell.err, jar.err, shell.stderr, jar.stderr)
	}
	requireLines(t, shell, jar, "spec.sha256 no longer matches the upstream bytes; kept the pinned cached copy")
}

func TestFetchParity_SingleFileOnChange(t *testing.T) {
	requireInitShellEnvironment(t)

	deadOrigin := func(t *testing.T) string {
		t.Helper()
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL + "/model.gguf"
		dead.Close()
		return url
	}

	t.Run("an unchanged origin skips the download", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		seed := map[string][]byte{"model.gguf": o.content()}
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyOnChange}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("revalidation failed: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Model revalidated (unchanged, skipped download)")
		if o.fullFromZero.Load() != 0 {
			t.Errorf("%d full transfers; an unchanged origin must skip the body", o.fullFromZero.Load())
		}
	})

	t.Run("a changed origin re-downloads", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		o.version.Store("B")
		seed := map[string][]byte{"model.gguf": bytes.Repeat([]byte("A"), contentALen)}
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyOnChange}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("revalidation failed: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Model revalidated (downloaded)")
		assertSameTree(t, shell, jar)
	})

	t.Run("an unreachable origin keeps the cached copy", func(t *testing.T) {
		seed := map[string][]byte{"model.gguf": []byte("cached")}
		fx := fetchFixture{source: deadOrigin(t), kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyOnChange}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("an unreachable origin must keep the cache: shell %v, go %v", shell.err, jar.err)
		}
		requireLines(t, shell, jar, "Revalidation unreachable; kept cached copy")
	})

	t.Run("an unreachable origin with a wrong cached digest fails closed", func(t *testing.T) {
		seed := map[string][]byte{"model.gguf": []byte("wrong bytes")}
		fx := fetchFixture{source: deadOrigin(t), kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyOnChange, sha256: digestOf([]byte("the pinned bytes"))}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if !shell.failed() || !jar.failed() {
			t.Fatalf("a wrong cached digest must fail closed: shell %v, go %v", shell.err, jar.err)
		}
		for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
			failure, ok := matchModelTransferFailure(msg)
			if !ok || failure.reason != inferencev1alpha1.ReasonModelDigestMismatch {
				t.Errorf("%s: reason = %q (found %v), want %q\n%s",
					name, failure.reason, ok, inferencev1alpha1.ReasonModelDigestMismatch, msg)
			}
		}
	})

	t.Run("a pinned copy is kept when the upstream drifts past the pin", func(t *testing.T) {
		o := newRangeOrigin(t, true)
		pinnedBody := []byte("the pinned bytes")
		o.version.Store("B")
		fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyOnChange, sha256: digestOf(pinnedBody)}
		seed := map[string][]byte{"model.gguf": pinnedBody}
		shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, "")
		jar := runGoFetch(t, fx, setupCacheDir(t, seed), hostFS(), nil)
		if shell.failed() || jar.failed() {
			t.Fatalf("a pinned cached copy must be kept: shell %v, go %v\n%s\n%s",
				shell.err, jar.err, shell.stderr, jar.stderr)
		}
		requireLines(t, shell, jar, "spec.sha256 no longer matches the upstream bytes; kept the pinned cached copy")
		assertSameTree(t, shell, jar)
	})
}

// fuseShellPath installs the fake stat that reports a FUSE filesystem, the same
// stub the shell's own FUSE tests use.
func fuseShellPath(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "stat"), []byte(fakeStatScript("fuse")), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestFetchParity_SingleFileFUSE(t *testing.T) {
	requireInitShellEnvironment(t)
	t.Run("a serving pod refuses cold staging", parityFUSERefusesCold)
	t.Run("the remedy follows the source kind", parityFUSERemedyByKind)
	t.Run("a stale cached digest is reported before the refusal", parityFUSEStaleDigest)
	t.Run("a warm cache is served without writing", parityFUSEWarmCache)
	t.Run("a prefetch stager stages without the lock", parityFUSEPrefetch)
}

func parityFUSERefusesCold(t *testing.T) {
	o := newRangeOrigin(t, true)
	fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
		useCache: true, refresh: RefreshPolicyIfNotPresent}
	shell, jar := parity(t, fx, nil, fuseFS{}, fuseShellPath(t))
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a cold FUSE serving pod must refuse: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelCacheLockUnsupported {
			t.Errorf("%s: reason = %q (found %v), want %q\n%s",
				name, failure.reason, ok, ReasonModelCacheLockUnsupported, msg)
		}
		if failure.remedy != cacheLockRemedyPrefetch {
			t.Errorf("%s: remedy = %q, want the prefetch remedy", name, failure.remedy)
		}
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("%s: cache dir = %v; a serving pod on FUSE must not write", name, entries)
		}
	}
}

func parityFUSERemedyByKind(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name   string
		fx     fetchFixture
		env    fetchEnv
		remedy string
	}{
		{"s3", fetchFixture{source: "s3://bucket/model.gguf", kind: modelfetch.SourceKindS3,
			useCache: true, refresh: RefreshPolicyIfNotPresent},
			fetchEnv{"AWS_ENDPOINT_URL": srv.URL, "AWS_REGION": "us-east-1"}, cacheLockRemedyS3},
		{"local", fetchFixture{source: "/tmp/model.gguf", kind: modelfetch.SourceKindLocal,
			useCache: true, refresh: RefreshPolicyIfNotPresent, localSource: "/tmp/model.gguf"},
			nil, cacheLockRemedyLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shell, jar := parity(t, tc.fx, tc.env, fuseFS{}, fuseShellPath(t))
			if !shell.failed() || !jar.failed() {
				t.Fatalf("a cold FUSE serving pod must refuse: shell %v, go %v", shell.err, jar.err)
			}
			for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
				failure, ok := matchModelTransferFailure(msg)
				if !ok || failure.remedy != tc.remedy {
					t.Errorf("%s: remedy = %q (found %v), want %q\n%s", name, failure.remedy, ok, tc.remedy, msg)
				}
			}
		})
	}
}

func parityFUSEStaleDigest(t *testing.T) {
	o := newRangeOrigin(t, true)
	fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
		useCache: true, refresh: RefreshPolicyIfNotPresent, sha256: digestOf([]byte("the pinned bytes"))}
	seed := map[string][]byte{"model.gguf": []byte("stale bytes")}
	shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, fuseShellPath(t))
	jar := runGoFetch(t, fx, setupCacheDir(t, seed), fuseFS{}, nil)
	if !shell.failed() || !jar.failed() {
		t.Fatalf("the refusal must fail the run: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		staleAt := strings.Index(msg, "mismatch for the cached")
		lockAt := strings.Index(msg, "ModelCacheLockUnsupported")
		if staleAt < 0 || lockAt < 0 || staleAt > lockAt {
			t.Errorf("%s: want the digest line before the lock refusal, got:\n%s", name, msg)
		}
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelCacheLockUnsupported {
			t.Errorf("%s: reason = %q (found %v), want the lock refusal", name, failure.reason, ok)
		}
	}
}

func parityFUSEWarmCache(t *testing.T) {
	o := newRangeOrigin(t, true)
	seed := map[string][]byte{"model.gguf": o.content()}
	fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
		useCache: true, refresh: RefreshPolicyIfNotPresent}
	shell := runShellFetch(t, fx, setupCacheDir(t, seed), nil, fuseShellPath(t))
	jar := runGoFetch(t, fx, setupCacheDir(t, seed), fuseFS{}, nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a warm cache must be served: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Model already cached, skipping download")
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if _, err := os.Stat(filepath.Join(dir, cacheLockName)); !os.IsNotExist(err) {
			t.Errorf("%s: lockfile exists (err %v); a serving pod on FUSE takes no lock", name, err)
		}
	}
}

func parityFUSEPrefetch(t *testing.T) {
	o := newRangeOrigin(t, true)
	fx := fetchFixture{source: o.srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
		useCache: true, refresh: RefreshPolicyIfNotPresent, prefetch: true}
	shell, jar := parity(t, fx, nil, fuseFS{}, fuseShellPath(t))
	if shell.failed() || jar.failed() {
		t.Fatalf("a prefetch stager must stage: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if _, err := os.Stat(filepath.Join(dir, cacheLockName)); !os.IsNotExist(err) {
			t.Errorf("%s: lockfile exists (err %v); a prefetch stager on FUSE takes no lock", name, err)
		}
	}
}

func TestFetchParity_Progress(t *testing.T) {
	requireInitShellEnvironment(t)

	body := bytes.Repeat([]byte("A"), 3<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body[:1<<20])
		w.(http.Flusher).Flush()
		time.Sleep(1200 * time.Millisecond)
		_, _ = w.Write(body[1<<20:])
	}))
	t.Cleanup(srv.Close)

	fx := fetchFixture{source: srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
		useCache: true, refresh: RefreshPolicyIfNotPresent}
	shell, jar := parity(t, fx, fetchEnv{"PROGRESS_INTERVAL": "1"}, hostFS(), "")
	if shell.failed() || jar.failed() {
		t.Fatalf("the stalled transfer failed: shell %v, go %v", shell.err, jar.err)
	}
	for name, out := range map[string]string{"shell": shell.stdout, "go": jar.stdout} {
		if strings.ContainsRune(out, '\r') {
			t.Errorf("%s: output carries a carriage return:\n%q", name, out)
		}
		if !strings.Contains(out, "Downloaded ") {
			t.Fatalf("%s: no progress line for a 1.2s transfer at PROGRESS_INTERVAL=1:\n%s", name, out)
		}
		progress, ok := downloadprogress.Last(out)
		if !ok {
			t.Errorf("%s: downloadprogress could not parse:\n%s", name, out)
			continue
		}
		if !progress.HasTotal || progress.TotalMiB != 3 {
			t.Errorf("%s: progress = %+v, want a 3 MiB total", name, progress)
		}
		// The sampled MiB at a tick depends on when the transfer flushed, so
		// only the line's shape and the total are pinned here; the sampled
		// value is pinned by the Go-only test, where the writer is ours.
		if progress.DownloadedMiB > progress.TotalMiB {
			t.Errorf("%s: progress = %+v, want a sampled value within the total", name, progress)
		}
	}
}

func TestFetchParity_DiagnosticErrors(t *testing.T) {
	requireInitShellEnvironment(t)

	t.Run("http status rows classify identically", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
			t.Run(strconv.Itoa(status), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(status)
				}))
				t.Cleanup(srv.Close)
				fx := fetchFixture{source: srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
					useCache: true, refresh: RefreshPolicyIfNotPresent}
				shell, jar := parity(t, fx, nil, hostFS(), "")
				if !shell.failed() || !jar.failed() {
					t.Fatalf("status %d must fail: shell %v, go %v", status, shell.err, jar.err)
				}
				shellFailure, shellOK := matchModelTransferFailure(shell.stderr)
				goFailure, goOK := matchModelTransferFailure(jar.stderr)
				if !shellOK || !goOK || shellFailure.reason != goFailure.reason {
					t.Errorf("status %d: shell %q (found %v), go %q (found %v)\nshell:\n%s\ngo:\n%s",
						status, shellFailure.reason, shellOK, goFailure.reason, goOK, shell.stderr, jar.stderr)
				}
			})
		}
	})

	t.Run("an untrusted CA classifies identically", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "7")
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write([]byte("weights"))
		}))
		t.Cleanup(srv.Close)
		fx := fetchFixture{source: srv.URL + "/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		if !shell.failed() || !jar.failed() {
			t.Fatalf("an untrusted CA must fail: shell %v, go %v", shell.err, jar.err)
		}
		shellFailure, shellOK := matchModelTransferFailure(shell.stderr)
		goFailure, goOK := matchModelTransferFailure(jar.stderr)
		if !shellOK || !goOK || shellFailure.reason != goFailure.reason {
			t.Errorf("shell %q (found %v), go %q (found %v)\nshell:\n%s\ngo:\n%s",
				shellFailure.reason, shellOK, goFailure.reason, goOK, shell.stderr, jar.stderr)
		}
	})

	t.Run("an unresolvable host classifies identically", func(t *testing.T) {
		fx := fetchFixture{source: "http://nonexistent.invalid/model.gguf", kind: modelfetch.SourceKindHTTP,
			useCache: true, refresh: RefreshPolicyIfNotPresent}
		shell, jar := parity(t, fx, nil, hostFS(), "")
		if !shell.failed() || !jar.failed() {
			t.Fatalf("an unresolvable host must fail: shell %v, go %v", shell.err, jar.err)
		}
		for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
			failure, ok := matchModelTransferFailure(msg)
			if !ok || failure.reason != ReasonModelSourceUnreachable {
				t.Errorf("%s: reason = %q (found %v), want %q\n%s",
					name, failure.reason, ok, ReasonModelSourceUnreachable, msg)
			}
		}
	})

	t.Run("a full disk classifies as out of space", func(t *testing.T) {
		// A full disk is the one input a test host cannot produce. The Go error
		// goes through the same classifier the shell's line does, so the
		// signature list stays the contract.
		msg := modelfetch.TransferError(syscall.ENOSPC).Error()
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelTransferOutOfSpace {
			t.Errorf("message %q classified as %q (found %v), want %q",
				msg, failure.reason, ok, ReasonModelTransferOutOfSpace)
		}
	})
}

func TestFetchParity_FUSERemedyStrings(t *testing.T) {
	for _, tc := range []struct{ name, goRemedy, shellRemedy string }{
		{"prefetch", modelfetch.RemedyPrefetch, cacheLockRemedyPrefetch},
		{"s3", modelfetch.RemedyS3, cacheLockRemedyS3},
		{"local", modelfetch.RemedyLocal, cacheLockRemedyLocal},
	} {
		if tc.goRemedy != tc.shellRemedy {
			t.Errorf("%s remedy differs:\n go: %q\nshell: %q", tc.name, tc.goRemedy, tc.shellRemedy)
		}
	}
}

// tokenRecorder records the Authorization header of each request it serves.
type tokenRecorder struct {
	mu   sync.Mutex
	hops []string
}

func (r *tokenRecorder) record(auth, method string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hops = append(r.hops, method+" "+auth)
}

func (r *tokenRecorder) auth() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.hops...)
}

func (r *tokenRecorder) sawToken() bool {
	for _, hop := range r.auth() {
		if strings.Contains(hop, "Bearer ") {
			return true
		}
	}
	return false
}

func (r *tokenRecorder) sawSigV4() bool {
	for _, hop := range r.auth() {
		if strings.Contains(hop, "AWS4-HMAC-SHA256") {
			return true
		}
	}
	return false
}

func (r *tokenRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.hops)
}

// cacheLockName is the cache-wide lock the generated shell takes and the Go
// fetcher must take (or deliberately skip) too.
const cacheLockName = ".llmkube-download.lock"

// statPath is the real stat the fake stub defers to.
func statPath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("stat")
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	return path
}

// readOrFailBytes reads path or fails the test.
func readOrFailBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}
