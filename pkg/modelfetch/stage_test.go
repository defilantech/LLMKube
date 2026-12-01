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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/defilantech/llmkube/pkg/downloadprogress"
)

// These tests are cross-platform: the FUSE decision, the lock and the origin
// fixtures are all substituted, so a macOS run proves the same behavior with a
// different block-device layer underneath.
//
// The parity tests that compare this implementation against the generated
// shell live in internal/controller/model_fetch_single_parity_test.go and need
// the shell environment of the init image.

// fakeFS answers the FUSE question for a host with no FUSE mount, and can
// refuse the lock to exercise the failure branch.
type fakeFS struct {
	OSCacheFS
	isFUSE  bool
	known   bool
	lockErr error
	locks   atomic.Int32
}

func (f *fakeFS) IsFUSE(string) (bool, bool) { return f.isFUSE, f.known }

func (f *fakeFS) LockDir(dir string, onContended func()) (func(), error) {
	f.locks.Add(1)
	if f.lockErr != nil {
		return nil, f.lockErr
	}
	return f.OSCacheFS.LockDir(dir, onContended)
}

// rangeOrigin is a versioned HTTP stub that honors Range with a 206, like an
// S3 endpoint or a CDN. It counts the requests each side made.
type rangeOrigin struct {
	srv *httptest.Server

	mu           sync.Mutex
	body         []byte
	etag         string
	acceptRanges string
	headLength   int
	gets         int
	heads        int
	ranges       []string
}

func newRangeOrigin(t *testing.T, body []byte) *rangeOrigin {
	t.Helper()
	o := &rangeOrigin{body: body, etag: `"v1"`, acceptRanges: "bytes"}
	o.srv = httptest.NewServer(http.HandlerFunc(o.handle))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *rangeOrigin) counts() (gets, heads int, ranges []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.gets, o.heads, append([]string(nil), o.ranges...)
}

func (o *rangeOrigin) handle(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	body, etag, accept, headLength := o.body, o.etag, o.acceptRanges, o.headLength
	rng := r.Header.Get("Range")
	if r.Method == http.MethodHead {
		o.heads++
	} else {
		o.gets++
		if rng != "" {
			o.ranges = append(o.ranges, rng)
		}
	}
	o.mu.Unlock()

	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if accept != "" {
		w.Header().Set("Accept-Ranges", accept)
	}
	full := len(body)
	if r.Method == http.MethodHead {
		if headLength > 0 {
			full = headLength
		}
		w.Header().Set("Content-Length", strconv.Itoa(full))
		w.WriteHeader(http.StatusOK)
		return
	}
	if rng != "" {
		start := rangeStart(rng)
		if start < 0 || start >= len(body) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[start:])
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// rangeStart parses the first offset out of a Range header.
func rangeStart(rng string) int {
	spec := strings.TrimPrefix(rng, "bytes=")
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return -1
	}
	n, err := strconv.Atoi(spec[:dash])
	if err != nil {
		return -1
	}
	return n
}

// planArgs marshals p into the flags Run takes.
func planArgs(t *testing.T, p Plan) []string {
	t.Helper()
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	return []string{"--plan", string(data)}
}

// runPlanTo runs args against fs with the given streams.
func runPlanTo(ctx context.Context, args []string, fs CacheFS, stdout, stderr io.Writer) error {
	return Run(ctx, args, WithWriters(stdout, stderr), WithCacheFS(fs))
}

// runPlan marshals p and runs it through the public entry point, returning the
// two output streams and the error.
func runPlan(t *testing.T, p Plan, fs CacheFS) (string, string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := runPlanTo(context.Background(), planArgs(t, p), fs, &out, &errb)
	return out.String(), errb.String(), err
}

// signalWriter records what is written and signals when a write contains match,
// so a test can wait for a specific line instead of sleeping for it.
type signalWriter struct {
	ch    chan struct{}
	match []byte
	mu    sync.Mutex
	buf   bytes.Buffer
}

func (w *signalWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	w.buf.Write(b)
	hit := bytes.Contains(b, w.match)
	w.mu.Unlock()
	if hit {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
	return len(b), nil
}

func (w *signalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// cachedPlan is the default single-file cached plan the tests start from.
func cachedPlan(source, kind, dest, cacheDir string) Plan {
	return Plan{
		Mode:       ModeStage,
		UseCache:   true,
		CacheDir:   cacheDir,
		Source:     source,
		SourceKind: kind,
		DestPath:   dest,
	}
}

func TestStage_PlanValidation(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "m.gguf")
	for _, tc := range []struct {
		name string
		plan Plan
		want string
	}{
		{"unknown mode",
			Plan{Mode: "verify-oci", SourceKind: SourceKindHTTP, Source: "http://x/m", DestPath: dest},
			"unsupported plan mode"},
		{"verify-pvc without a digest",
			Plan{Mode: ModeVerifyPVC, DestPath: dest},
			"this downloader was built with SHA256 gates but MODEL_SHA256 is unset"},
		{"missing source kind", Plan{Source: "http://x/m", DestPath: dest}, "has no sourceKind"},
		{"unknown source kind", Plan{SourceKind: "ftp", Source: "http://x/m", DestPath: dest}, "unknown plan sourceKind"},
		{"missing dest", Plan{SourceKind: SourceKindHTTP, Source: "http://x/m"}, "has no destPath"},
		{"missing source", Plan{SourceKind: SourceKindHTTP, DestPath: dest}, "has no source"},
		{"useCache without a dir",
			Plan{UseCache: true, SourceKind: SourceKindHTTP, Source: "http://x/m", DestPath: dest},
			"has no cacheDir"},
		{"short digest", Plan{SourceKind: SourceKindHTTP, Source: "http://x/m", DestPath: dest,
			SHA256: "abc"}, "not a 64-character hex digest"},
		{"non-hex digest", Plan{SourceKind: SourceKindHTTP, Source: "http://x/m", DestPath: dest,
			SHA256: strings.Repeat("g", 64)}, "not a 64-character hex digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runPlan(t, tc.plan, &fakeFS{known: true})
			if err == nil {
				t.Fatalf("Run accepted an invalid plan: %+v", tc.plan)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to contain %q", err, tc.want)
			}
			if !strings.HasPrefix(stderr, "ERROR: ") {
				t.Errorf("stderr = %q, want the failure reported on stderr", stderr)
			}
		})
	}
}

func TestStage_FUSEDetection(t *testing.T) {
	// A host path is a real classification, and it is not FUSE on either test
	// platform.
	if isFUSE, known := (OSCacheFS{}).IsFUSE(t.TempDir()); !known || isFUSE {
		t.Fatalf("IsFUSE(tempdir) = %v, %v; want false, true", isFUSE, known)
	}

	// An unknown filesystem warns and stages under the directory lock.
	origin := newRangeOrigin(t, []byte("weights"))
	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	out, stderr, err := runPlan(t, cachedPlan(origin.srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: false})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "cannot determine the filesystem of") {
		t.Errorf("stderr = %q, want the unknown-filesystem warning", stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, lockFileName)); err != nil {
		t.Errorf("no lockfile: %v; the unknown filesystem must still lock", err)
	}
	if !strings.Contains(out, "Model downloaded successfully") {
		t.Errorf("stdout = %q, want the success line", out)
	}
}

func TestStage_FUSEAndLockContention(t *testing.T) {
	dir := t.TempDir()

	t.Run("a second lock waits for the first", func(t *testing.T) {
		held := make(chan struct{})
		release := make(chan struct{})
		attempted := make(chan struct{}, 1)
		contended := make(chan struct{}, 1)
		var wg sync.WaitGroup
		var unlockSecond func()
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := lockDir(dir, func() { contended <- struct{}{} })
			if err != nil {
				t.Errorf("first lock: %v", err)
				return
			}
			close(held)
			<-release
			unlock()
		}()
		<-held

		second := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			attempted <- struct{}{}
			unlock, err := lockDir(dir, func() { contended <- struct{}{} })
			if err != nil {
				t.Errorf("second lock: %v", err)
				return
			}
			unlockSecond = unlock
			close(second)
		}()
		<-attempted
		// Either the second caller is waiting and said so, or it already took
		// the lock. A no-op lock takes the second branch, so this fails fast
		// instead of blocking the whole package.
		select {
		case <-second:
			t.Fatal("the second caller took the lock while the first held it")
		case <-contended:
		}
		select {
		case <-second:
			t.Fatal("the second caller took the lock while the first held it")
		default:
		}
		close(release)
		<-second
		if unlockSecond != nil {
			unlockSecond()
		}
		wg.Wait()
	})

	t.Run("an unwritable directory is not an error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes into any directory, so the branch cannot be exercised")
		}
		readOnly := filepath.Join(t.TempDir(), "ro")
		if err := os.Mkdir(readOnly, 0o555); err != nil {
			t.Fatal(err)
		}
		unlock, err := lockDir(readOnly, nil)
		if !errors.Is(err, ErrCacheDirNotWritable) {
			t.Fatalf("lockDir returned (%T, %v); want ErrCacheDirNotWritable", unlock, err)
		}
	})

	t.Run("the warning is reported on an unwritable cache", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes into any directory, so the branch cannot be exercised")
		}
		cacheDir := filepath.Join(t.TempDir(), "ro")
		if err := os.Mkdir(cacheDir, 0o555); err != nil {
			t.Fatal(err)
		}
		origin := newRangeOrigin(t, []byte("weights"))
		_, stderr, err := runPlan(t, cachedPlan(origin.srv.URL, SourceKindHTTP,
			filepath.Join(cacheDir, "m.gguf"), cacheDir), &fakeFS{known: true})
		if err == nil {
			t.Fatal("a fetch into a read-only cache must fail")
		}
		if !strings.Contains(stderr, "is not writable by uid") {
			t.Errorf("stderr = %q, want the not-writable warning", stderr)
		}
	})

	t.Run("a serving pod on FUSE touches nothing", func(t *testing.T) {
		cacheDir := t.TempDir()
		dest := filepath.Join(cacheDir, "m.gguf")
		origin := newRangeOrigin(t, []byte("weights"))
		fs := &fakeFS{isFUSE: true, known: true}
		_, stderr, err := runPlan(t, cachedPlan(origin.srv.URL, SourceKindHTTP, dest, cacheDir), fs)
		if err == nil || !strings.Contains(err.Error(), "ModelCacheLockUnsupported") {
			t.Fatalf("err = %v; want ModelCacheLockUnsupported\n%s", err, stderr)
		}
		if !strings.Contains(err.Error(), RemedyPrefetch) {
			t.Errorf("err = %v; want the prefetch remedy", err)
		}
		entries, readErr := os.ReadDir(cacheDir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(entries) != 0 {
			t.Errorf("cache dir = %v; a serving pod on FUSE must not write", entries)
		}
		if gets, heads, _ := origin.counts(); gets != 0 || heads != 0 {
			t.Errorf("origin saw %d GETs and %d HEADs; a serving pod on a cold FUSE cache must make no request", gets, heads)
		}
		if fs.locks.Load() != 0 {
			t.Errorf("took the download lock %d times on FUSE", fs.locks.Load())
		}
	})

	t.Run("a prefetch stager on FUSE stages without the lock", func(t *testing.T) {
		cacheDir := t.TempDir()
		dest := filepath.Join(cacheDir, "m.gguf")
		origin := newRangeOrigin(t, []byte("weights"))
		plan := cachedPlan(origin.srv.URL, SourceKindHTTP, dest, cacheDir)
		plan.PrefetchStager = true
		fs := &fakeFS{isFUSE: true, known: true}
		if _, stderr, err := runPlan(t, plan, fs); err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if _, err := os.Stat(dest); err != nil {
			t.Errorf("staged file missing: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cacheDir, lockFileName)); !os.IsNotExist(err) {
			t.Errorf("lockfile exists (err %v); a prefetch stager on FUSE takes no lock", err)
		}
		if fs.locks.Load() != 0 {
			t.Errorf("took the download lock %d times", fs.locks.Load())
		}
	})
}

func TestStage_ResumeOutcomes(t *testing.T) {
	body := bytes.Repeat([]byte("A"), 4000)

	t.Run("a 200 to a range request restarts from zero", func(t *testing.T) {
		var gotRange string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				return
			}
			gotRange = r.Header.Get("Range")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		validator := "CL" + strconv.Itoa(len(body)) + `ET"v1"`
		partial := dest + "." + ValidatorKey(validator) + ".tmp"
		if err := os.WriteFile(partial, bytes.Repeat([]byte("B"), 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		out, stderr, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true})
		if err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if gotRange != "bytes=1000-" {
			t.Errorf("Range = %q, want bytes=1000-", gotRange)
		}
		if !strings.Contains(out, "Restarting") {
			t.Errorf("stdout = %q, want the restart line", out)
		}
		if got := readFile(t, dest); !bytes.Equal(got, body) {
			t.Errorf("dest holds %d bytes, want the %d-byte body", len(got), len(body))
		}
	})

	t.Run("a 416 naming the partial's size publishes it", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}))
		t.Cleanup(srv.Close)

		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		validator := "CL" + strconv.Itoa(len(body)) + `ET"v1"`
		partial := dest + "." + ValidatorKey(validator) + ".tmp"
		if err := os.WriteFile(partial, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true}); err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if got := readFile(t, dest); !bytes.Equal(got, body) {
			t.Errorf("dest holds %d bytes, want %d", len(got), len(body))
		}
	})

	t.Run("a 416 without a Content-Range publishes a complete partial", func(t *testing.T) {
		// The probe already read the total, so a 416 on a resume of a complete
		// file is success even when the response omits Content-Range. The
		// generated shell treats a 416 on -C - the same way and publishes.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				return
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}))
		t.Cleanup(srv.Close)

		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		validator := "CL" + strconv.Itoa(len(body)) + `ET"v1"`
		partial := dest + "." + ValidatorKey(validator) + ".tmp"
		if err := os.WriteFile(partial, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true}); err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if got := readFile(t, dest); !bytes.Equal(got, body) {
			t.Errorf("dest holds %d bytes, want %d", len(got), len(body))
		}
	})

	t.Run("a 416 on a short partial discards it", func(t *testing.T) {
		// A complete partial publishes on a 416; a short one cannot, so the
		// partial goes and the run fails with the size guard's line. Keeping it
		// would make every restart ask for the same range and fail again.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				return
			}
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}))
		t.Cleanup(srv.Close)

		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		validator := "CL" + strconv.Itoa(len(body)) + `ET"v1"`
		partial := dest + "." + ValidatorKey(validator) + ".tmp"
		if err := os.WriteFile(partial, body[:1000], 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true})
		if err == nil {
			t.Fatal("a 416 on a short partial must fail")
		}
		if !strings.Contains(err.Error(), "but the origin advertised") {
			t.Errorf("err = %v, want the size guard's line", err)
		}
		if _, statErr := os.Stat(partial); !os.IsNotExist(statErr) {
			t.Errorf("the partial survived (err %v); it must go so the next start begins at 0", statErr)
		}
		if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
			t.Errorf("dest exists (err %v); nothing was published", statErr)
		}
	})

	t.Run("a 200 to a range request restarts and succeeds", func(t *testing.T) {
		// Go restarts from byte 0 where curl exits 33 and leaves the partial.
		// That divergence is deliberate and pinned against the shell in the
		// parity suite; this row pins the Go half.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}))
		t.Cleanup(srv.Close)

		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		validator := "CL" + strconv.Itoa(len(body)) + `ET"v1"`
		partial := dest + "." + ValidatorKey(validator) + ".tmp"
		if err := os.WriteFile(partial, bytes.Repeat([]byte("B"), 1000), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true}); err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if got := readFile(t, dest); !bytes.Equal(got, body) {
			t.Errorf("dest holds %d bytes, want %d", len(got), len(body))
		}
	})

}

// A single-file S3 transfer failure names the plan's source, not the request
// URL, so the endpoint from AWS_ENDPOINT_URL never reaches the termination
// message.
func TestStage_TransferFailureNamesTheSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE0000000")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secretaccesskeyvalue0000000000000")

	dir := t.TempDir()
	plan := Plan{
		Mode: ModeStage, UseCache: true, CacheDir: dir,
		Source: "s3://bucket/model.gguf", SourceKind: SourceKindS3,
		DestPath: filepath.Join(dir, "model.gguf"),
	}
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), []string{"--plan", string(data)},
		WithWriters(&stdout, &stderr), WithCacheFS(&fakeFS{known: true}))
	if err == nil {
		t.Fatal("a 500 response must fail the transfer")
	}
	msg := err.Error() + stderr.String()
	if strings.Contains(msg, srv.URL) {
		t.Errorf("the endpoint leaked into the failure: %q", msg)
	}
	if !strings.Contains(msg, "s3://bucket/model.gguf") {
		t.Errorf("the failure does not name the plan source: %q", msg)
	}
}

func TestStage_PartialSizeGuard(t *testing.T) {
	// The probe advertises 100 bytes and the transfer completes with 60: the
	// object changed between the two, so the partial must not be published.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "100")
			w.Header().Set("Accept-Ranges", "bytes")
			return
		}
		w.Header().Set("Content-Length", "60")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("A"), 60))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	_, _, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true})
	if err == nil || !strings.Contains(err.Error(), "discarded it") {
		t.Fatalf("err = %v; want the size-guard rejection", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("dest exists (err %v); a short transfer must not be published", statErr)
	}
	partials, globErr := filepath.Glob(dest + ".*.tmp")
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(partials) != 0 {
		t.Errorf("partials = %v; the size guard must delete them", partials)
	}
}

func TestStage_ProgressLine(t *testing.T) {
	for _, tc := range []struct {
		have, total int64
		want        string
	}{
		{0, 0, "Downloaded 0 MiB"},
		{3 << 20, 0, "Downloaded 3 MiB"},
		{2 << 20, 4 << 20, "Downloaded 2 MiB of 4 MiB (50%)"},
		{1 << 20, 3 << 20, "Downloaded 1 MiB of 3 MiB (33%)"},
	} {
		if got := formatProgressLine(tc.have, tc.total); got != tc.want {
			t.Errorf("formatProgressLine(%d, %d) = %q, want %q", tc.have, tc.total, got, tc.want)
		}
	}

	t.Run("a stalled transfer reports the bytes on disk", func(t *testing.T) {
		body := bytes.Repeat([]byte("A"), 3<<20)
		release := make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		defer unblock()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Header().Set("Accept-Ranges", "bytes")
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write(body[:1<<20])
			w.(http.Flusher).Flush()
			<-release
			_, _ = w.Write(body[1<<20:])
		}))
		t.Cleanup(srv.Close)
		t.Setenv("PROGRESS_INTERVAL", "1")

		dir := t.TempDir()
		args := planArgs(t, cachedPlan(srv.URL, SourceKindHTTP, filepath.Join(dir, "m.gguf"), dir))
		out := &signalWriter{ch: make(chan struct{}, 4), match: []byte("Downloaded ")}
		var errb bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- runPlanTo(context.Background(), args, &fakeFS{known: true}, out, &errb) }()

		select {
		case <-out.ch:
		case <-time.After(20 * time.Second):
			unblock()
			t.Fatalf("no heartbeat during a stalled transfer")
		}
		line := lastProgressLine(out.String())
		progress, ok := downloadprogress.Parse(line)
		if !ok || !progress.HasTotal || progress.TotalMiB != 3 {
			t.Errorf("progress line %q parsed as %+v, %v; want a 3 MiB total", line, progress, ok)
		}
		if progress.DownloadedMiB < 0 || progress.DownloadedMiB > 1 {
			t.Errorf("progress line %q reports %d MiB; only 1 MiB was written", line, progress.DownloadedMiB)
		}
		if strings.ContainsRune(out.String(), '\r') {
			t.Errorf("output carries a carriage return:\n%q", out.String())
		}

		unblock()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v\n%s", err, errb.String())
		}
	})

	t.Run("a fast transfer prints nothing and does not wait", func(t *testing.T) {
		origin := newRangeOrigin(t, []byte("weights"))
		t.Setenv("PROGRESS_INTERVAL", "10")
		dir := t.TempDir()
		start := time.Now()
		out, stderr, err := runPlan(t, cachedPlan(origin.srv.URL, SourceKindHTTP, filepath.Join(dir, "m.gguf"), dir),
			&fakeFS{known: true})
		took := time.Since(start)
		if err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if lines := progressLines(out); len(lines) != 0 {
			t.Errorf("progress lines for a fast transfer: %v", lines)
		}
		if took > 2*time.Second {
			t.Errorf("Run took %s for a fast transfer; the reporter must not wait for a tick", took.Round(time.Millisecond))
		}
	})

	t.Run("the interval is honored above one second", func(t *testing.T) {
		// A transfer shorter than the interval prints nothing at all, which is
		// what makes the interval, rather than the one-second poll, the cadence.
		// The origin holds the last 2 MiB until the test releases it, so the
		// only clock this row depends on is the reporting interval itself.
		body := bytes.Repeat([]byte("A"), 3<<20)
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		var startOnce sync.Once
		signalStarted := func() { startOnce.Do(func() { close(started) }) }
		defer unblock()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Header().Set("Accept-Ranges", "bytes")
			if r.Method == http.MethodHead {
				return
			}
			_, _ = w.Write(body[:1<<20])
			w.(http.Flusher).Flush()
			signalStarted()
			<-release
			_, _ = w.Write(body[1<<20:])
		}))
		t.Cleanup(srv.Close)
		t.Setenv("PROGRESS_INTERVAL", "3")

		dir := t.TempDir()
		args := planArgs(t, cachedPlan(srv.URL, SourceKindHTTP, filepath.Join(dir, "m.gguf"), dir))
		// The run writes stdout from its own goroutine while this row reads it at
		// the 1.5s mark, so the buffer has to be safe to read mid-run.
		var out lockedBuffer
		var errb bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- runPlanTo(context.Background(), args, &fakeFS{known: true}, &out, &errb) }()

		select {
		case <-started:
		case <-time.After(20 * time.Second):
			unblock()
			t.Fatalf("the origin never served the first MiB")
		}
		time.Sleep(1500 * time.Millisecond)
		if lines := progressLines(out.String()); len(lines) != 0 {
			t.Errorf("progress lines at PROGRESS_INTERVAL=3 after 1.5s: %v", lines)
		}
		unblock()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v\n%s", err, errb.String())
		}
	})

}

// lockedBuffer is a bytes.Buffer safe to read while a run writes it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lastProgressLine returns the last heartbeat in out.
func lastProgressLine(out string) string {
	lines := progressLines(out)
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func TestStage_ProgressInterval(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"", defaultProgressInterval},
		{"1", time.Second},
		{"30", 30 * time.Second},
		{"0", defaultProgressInterval},
		{"-5", defaultProgressInterval},
		{"soon", defaultProgressInterval},
	} {
		if got := progressInterval(func(string) string { return tc.raw }); got != tc.want {
			t.Errorf("progressInterval(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

func TestStage_CustomCADirectory(t *testing.T) {
	srv, caPEM := newTLSServer(t)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	if _, _, err := runPlan(t, cachedPlan(srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true}); err == nil {
		t.Fatal("a self-signed origin must fail without its CA")
	} else if !strings.Contains(err.Error(), "certificate verify failed") {
		t.Fatalf("err = %v; want the trust failure the transfer diagnosis matches", err)
	}

	caDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(caDir, "ca.crt"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	plan := cachedPlan(srv.URL, SourceKindHTTP, dest, dir)
	plan.CADirectory = caDir
	if _, stderr, err := runPlan(t, plan, &fakeFS{known: true}); err != nil {
		t.Fatalf("Run with the CA directory: %v\n%s", err, stderr)
	}
	if got := string(readFile(t, dest)); got != "weights" {
		t.Errorf("dest = %q, want the served body", got)
	}
}

func TestStage_EnvIsolation(t *testing.T) {
	// The generated shell reads both of these. The Go fetcher must take the
	// same state from the plan and from statfs only, so a source Secret that
	// carries them cannot change what the process does.
	t.Setenv("cache_fs", "65735546")
	t.Setenv("LLMKUBE_PREFETCH_STAGER", "true")

	origin := newRangeOrigin(t, []byte("weights"))
	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	_, stderr, err := runPlan(t, cachedPlan(origin.srv.URL, SourceKindHTTP, dest, dir), &fakeFS{known: true})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, stderr)
	}
	if got := string(readFile(t, dest)); got != "weights" {
		t.Errorf("dest = %q, want the served body", got)
	}
	if _, err := os.Stat(filepath.Join(dir, lockFileName)); err != nil {
		t.Errorf("no lockfile: %v; the lock must still be taken", err)
	}
}

func TestStage_LocalAndUncached(t *testing.T) {
	t.Run("an uncached local source is refused", func(t *testing.T) {
		dir := t.TempDir()
		plan := Plan{Mode: ModeStage, SourceKind: SourceKindLocal, Source: "/host/model.gguf",
			DestPath: filepath.Join(dir, "m.gguf"), LocalSourcePath: "/host-model/model.gguf"}
		stdout, _, err := runPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("an uncached local source must fail")
		}
		// The generated shell writes this refusal to stdout, so this one does.
		if !strings.Contains(stdout, "ERROR: Local model source requires model cache to be configured.") {
			t.Errorf("stdout = %q; want the uncached-local refusal", stdout)
		}
	})

	t.Run("the cache-config refusal wins over a rejection marker", func(t *testing.T) {
		// The shell's uncached-local branch emits neither the digest gate nor
		// the marker check, so the cache-config line is the only one it prints.
		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		digest := strings.Repeat("a", 64)
		plan := Plan{Mode: ModeStage, SourceKind: SourceKindLocal, Source: "/host/model.gguf",
			DestPath: dest, LocalSourcePath: "/host-model/model.gguf", SHA256: digest}
		if err := os.WriteFile(RejectionMarkerPath(dest, digest), []byte(digest), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, err := runPlan(t, plan, &fakeFS{known: true})
		if err == nil {
			t.Fatal("an uncached local source must fail")
		}
		if !strings.Contains(stdout, "requires model cache to be configured") {
			t.Errorf("stdout = %q, want the cache-config refusal", stdout)
		}
		if strings.Contains(stderr, "rejected against") {
			t.Errorf("stderr = %q; the marker must not be consulted before the cache-config refusal", stderr)
		}
	})

	t.Run("a local copy lands 0644 and a warm cache skips it", func(t *testing.T) {
		// A restrictive umask is what makes the mode assertion bite: without an
		// explicit chmod the copy would land 0600 here.
		defer syscall.Umask(syscall.Umask(0o077))
		src := filepath.Join(t.TempDir(), "model.gguf")
		if err := os.WriteFile(src, []byte("weights"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		dest := filepath.Join(dir, "m.gguf")
		plan := cachedPlan("local", SourceKindLocal, dest, dir)
		plan.LocalSourcePath = src
		out, stderr, err := runPlan(t, plan, &fakeFS{known: true})
		if err != nil {
			t.Fatalf("Run: %v\n%s", err, stderr)
		}
		if !strings.Contains(out, "Model copied successfully") {
			t.Errorf("stdout = %q", out)
		}
		fi, err := os.Stat(dest)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o044 != 0o044 {
			t.Errorf("mode = %v; a serving container under another uid must be able to read it", fi.Mode().Perm())
		}
		out, _, err = runPlan(t, plan, &fakeFS{known: true})
		if err != nil {
			t.Fatalf("second Run: %v", err)
		}
		if !strings.Contains(out, "Model already cached, skipping copy") {
			t.Errorf("stdout = %q, want the cache-hit line", out)
		}
	})
}

// TestStage_LockContentionMessage pins the text a second downloader prints
// while it waits, which is the production callback and not the test's own.
func TestStage_LockContentionMessage(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	mk := func(w io.Writer) *fetcher {
		return &fetcher{
			plan: &Plan{UseCache: true, CacheDir: dir, SourceKind: SourceKindHTTP, DestPath: dest},
			fs:   OSCacheFS{}, stdout: &lineWriter{w: w}, stderr: &lineWriter{w: io.Discard},
			getenv: func(string) string { return "" },
		}
	}
	unlock, err := firstPrologue(mk(io.Discard))
	if err != nil || unlock == nil {
		t.Fatalf("first prologue = (%v, %v); want the cache lock", unlock != nil, err)
	}
	defer unlock()

	out := &signalWriter{ch: make(chan struct{}, 4), match: []byte("Waiting for the download lock")}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, unlock, err := mk(out).prologue(); err == nil && unlock != nil {
			unlock()
		}
	}()
	select {
	case <-out.ch:
	case <-time.After(20 * time.Second):
		t.Fatal("the contended prologue printed nothing while it waited for the lock")
	}
	if got := out.String(); !strings.Contains(got, "Waiting for the download lock held by another pod...") {
		t.Errorf("contended prologue printed %q; want the waiting line", got)
	}
	// Release the lock, then wait: without this the test ends while the
	// contended goroutine is still blocked in flock on the temp dir.
	unlock()
	<-done
}

// firstPrologue runs one fetcher's cache prologue and returns its unlock.
func firstPrologue(f *fetcher) (func(), error) {
	_, unlock, err := f.prologue()
	return unlock, err
}

// TestStage_DigestCanonicalization pins that an uppercase spec.sha256 stages
// the way shell mode does: the CRD accepts either case and the controller
// lowercases the digest for the shell, so the stamp must carry lowercase.
func TestStage_DigestCanonicalization(t *testing.T) {
	body := []byte("weights")
	origin := newRangeOrigin(t, body)
	dir := t.TempDir()
	dest := filepath.Join(dir, "m.gguf")
	digest := digestOf(body)
	plan := cachedPlan(origin.srv.URL, SourceKindHTTP, dest, dir)
	plan.SHA256 = strings.ToUpper(digest)
	if _, stderr, err := runPlan(t, plan, &fakeFS{known: true}); err != nil {
		t.Fatalf("an uppercase digest must stage: %v\n%s", err, stderr)
	}
	stamp := string(readFile(t, dest+".sha256"))
	if !strings.HasPrefix(stamp, digest+" ") {
		t.Errorf("stamp = %q, want it to start with the lowercase digest %q", stamp, digest)
	}
	if markers, err := filepath.Glob(filepath.Join(dir, "*.sha256-rejected")); err != nil || len(markers) != 0 {
		t.Errorf("markers = %v (err %v); a successful publish leaves none", markers, err)
	}
}

// digestOf is the lowercase SHA256 of data.
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// progressLines returns the lines pkg/downloadprogress reads.
func progressLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Downloaded ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// readFile reads path or fails the test.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// newTLSServer starts an HTTPS origin whose certificate is self-signed, and
// returns its PEM so a run can trust it through CADirectory.
func newTLSServer(t *testing.T) (*httptest.Server, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "modelfetch-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "7")
			return
		}
		_, _ = w.Write([]byte("weights"))
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	srv.StartTLS()
	return srv, certPEM
}
