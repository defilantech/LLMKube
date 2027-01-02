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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/defilantech/llmkube/pkg/downloadprogress"
)

// These tests are cross-platform: the origin, the FUSE answer and the cache
// filesystem are all substituted. The parity tests that compare this engine
// against the generated shell live in
// internal/controller/model_fetch_multifile_parity_test.go and need the init
// image's shell environment.

// tempOrigin serves fixed per-file bodies and can hold a transfer until the
// test releases it, so a case proves what started, not what a sleep guessed.
type tempOrigin struct {
	srv   *httptest.Server
	files map[string][]byte

	mu       sync.Mutex
	gets     map[string]int
	heads    map[string]int
	gates    map[string]chan struct{}
	inFlight int
	maxSeen  int
}

func newTempOrigin(t *testing.T, files map[string][]byte) *tempOrigin {
	t.Helper()
	o := &tempOrigin{
		files: files,
		gets:  map[string]int{},
		heads: map[string]int{},
		gates: map[string]chan struct{}{},
	}
	for name := range files {
		o.gates[name] = make(chan struct{})
	}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		body, ok := o.files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("%q", name))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		o.mu.Lock()
		if r.Method == http.MethodHead {
			o.heads[name]++
			o.mu.Unlock()
			return
		}
		o.gets[name]++
		o.inFlight++
		if o.inFlight > o.maxSeen {
			o.maxSeen = o.inFlight
		}
		gate := o.gates[name]
		o.mu.Unlock()
		defer func() {
			o.mu.Lock()
			o.inFlight--
			o.mu.Unlock()
		}()
		// The first byte reaches the client before the gate, so a transfer the
		// test holds has already created its partial on disk.
		_, _ = w.Write(body[:1])
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write(body[1:])
	}))
	t.Cleanup(o.srv.Close)
	t.Cleanup(o.releaseAll)
	return o
}

func (o *tempOrigin) release(name string) {
	o.mu.Lock()
	if gate, ok := o.gates[name]; ok {
		close(gate)
		delete(o.gates, name)
	}
	o.mu.Unlock()
}

func (o *tempOrigin) releaseAll() {
	o.mu.Lock()
	names := make([]string, 0, len(o.gates))
	for name := range o.gates {
		names = append(names, name)
	}
	o.mu.Unlock()
	for _, name := range names {
		o.release(name)
	}
}

func (o *tempOrigin) getCount(name string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.gets[name]
}

func (o *tempOrigin) headCount(name string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heads[name]
}

func (o *tempOrigin) maxInFlight() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.maxSeen
}

// await polls cond until it holds or the deadline passes, so a case ends at
// the event rather than at a guessed duration.
func await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10s for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runMultiPlan runs one plan through Run and returns what it printed.
func runMultiPlan(t *testing.T, plan Plan, fs CacheFS) (string, string, error) {
	t.Helper()
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), []string{"--plan", string(data)},
		WithWriters(&stdout, &stderr), WithCacheFS(fs))
	return stdout.String(), stderr.String(), err
}

// runHandle is one background run: what it printed, whether it finished, and
// the error it returned.
type runHandle struct {
	done   chan struct{}
	err    error
	stdout *syncBuffer
	stderr *syncBuffer
}

// startMultiPlan runs a plan in the background so the test can drive the
// origin's gates while it runs.
func startMultiPlan(t *testing.T, plan Plan, fs CacheFS) *runHandle {
	t.Helper()
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	h := &runHandle{done: make(chan struct{}), stdout: &syncBuffer{}, stderr: &syncBuffer{}}
	go func() {
		h.err = Run(context.Background(), []string{"--plan", string(data)},
			WithWriters(h.stdout, h.stderr), WithCacheFS(fs))
		close(h.done)
	}()
	t.Cleanup(func() {
		select {
		case <-h.done:
		case <-time.After(30 * time.Second):
			t.Errorf("the plan did not finish in 30s\nstdout:\n%s\nstderr:\n%s",
				h.stdout.String(), h.stderr.String())
		}
	})
	return h
}

// observedMultiPlan is a run started through stageAllConcurrent directly so a
// test can observe the pool's failure state before releasing a held transfer.
type observedMultiPlan struct {
	*runHandle
	run *multiRun
}

func (o *observedMultiPlan) failed() bool { return o.run.hasFailed() }

// startMultiPlanObserved mirrors stageMultiFile's setup but exposes the
// multiRun so a test can wait for a worker failure deterministically.
func startMultiPlanObserved(t *testing.T, plan Plan, fs CacheFS) *observedMultiPlan {
	t.Helper()
	if err := plan.validate(); err != nil {
		t.Fatalf("validate plan: %v", err)
	}
	h := &runHandle{done: make(chan struct{}), stdout: &syncBuffer{}, stderr: &syncBuffer{}}
	f := &fetcher{
		plan:     &plan,
		fs:       fs,
		stdout:   &lineWriter{w: h.stdout},
		stderr:   &lineWriter{w: h.stderr},
		getenv:   os.Getenv,
		progress: progressInterval(os.Getenv),
	}
	fuseReader := false
	var unlock func()
	if plan.UseCache {
		var err error
		fuseReader, unlock, err = f.prologue()
		if err != nil {
			t.Fatalf("prologue: %v", err)
		}
	} else if err := os.MkdirAll(plan.CacheDir, cacheDirPerm); err != nil {
		t.Fatalf("mkdir cache dir: %v", err)
	}
	transport, err := f.baseTransport()
	if err != nil {
		if unlock != nil {
			unlock()
		}
		t.Fatalf("base transport: %v", err)
	}
	run := &multiRun{
		specs:      plan.Files,
		base:       strings.TrimSuffix(normalizeHFRepoSource(plan.Source), "/"),
		transport:  transport,
		conc:       plan.Concurrency,
		cap:        plan.MaxInFlightBytes,
		fuseReader: fuseReader,
		logged:     plan.Concurrency > 1,
	}
	observed := &observedMultiPlan{runHandle: h, run: run}
	go func() {
		defer close(h.done)
		if unlock != nil {
			defer unlock()
		}
		h.err = f.stageAllConcurrent(context.Background(), run)
		if h.err == nil && plan.SourceKind != SourceKindS3 && !fuseReader {
			f.sweepPartialsTree(plan.CacheDir)
		}
	}()
	t.Cleanup(func() {
		select {
		case <-h.done:
		case <-time.After(30 * time.Second):
			t.Errorf("the observed plan did not finish in 30s\nstdout:\n%s\nstderr:\n%s",
				h.stdout.String(), h.stderr.String())
		}
	})
	return observed
}

// wait blocks until the run finished and returns its error.
func (h *runHandle) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the plan did not finish in 30s\nstdout:\n%s\nstderr:\n%s",
			h.stdout.String(), h.stderr.String())
	}
	return h.err
}

// syncBuffer is a bytes.Buffer safe to read while a run writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// multiPlan is a staging plan over one HTTP origin.
func multiPlan(dir, base string, conc int, capBytes int64, specs ...FileSpec) Plan {
	return Plan{
		Mode:             ModeStage,
		UseCache:         true,
		CacheDir:         dir,
		Source:           base,
		SourceKind:       SourceKindHTTP,
		Concurrency:      conc,
		MaxInFlightBytes: capBytes,
		Files:            specs,
	}
}

func plainFile(path string) FileSpec {
	return FileSpec{Path: path, Auth: AuthPlain}
}

func TestMultiFile_PlanValidation(t *testing.T) {
	dir := t.TempDir()
	base := "http://127.0.0.1:1"
	for _, tc := range []struct {
		name string
		plan Plan
		want string
	}{
		{"gates without a digest",
			Plan{Mode: ModeStage, CacheDir: dir, Source: base, SourceKind: SourceKindHTTP,
				HasFileSHA256: true, Files: []FileSpec{plainFile("a.bin")}},
			"no file carries a digest"},
		{"digest without gates",
			Plan{Mode: ModeStage, CacheDir: dir, Source: base, SourceKind: SourceKindHTTP,
				Files: []FileSpec{{Path: "a.bin", Auth: AuthPlain, SHA256: strings.Repeat("a", 64)}}},
			"refusing to drop the gate"},
		{"whitespace path",
			Plan{Mode: ModeStage, CacheDir: dir, Source: base, SourceKind: SourceKindHTTP,
				HasFileSHA256: true,
				Files:         []FileSpec{{Path: "a.bin ", Auth: AuthPlain, SHA256: strings.Repeat("a", 64)}}},
			"leading or trailing whitespace"},
		{"duplicate path",
			multiPlan(dir, base, 1, 0, plainFile("a.bin"), plainFile("a.bin")),
			"more than once"},
		{"duplicate after cleaning",
			multiPlan(dir, base, 1, 0, plainFile("a.bin"), plainFile("./a.bin")),
			"more than once"},
		{"a dot path",
			multiPlan(dir, base, 1, 0, plainFile(".")),
			"is the cache directory itself"},
		{"escaping path",
			multiPlan(dir, base, 1, 0, plainFile("../a.bin")),
			"not a relative path"},
		{"absolute path",
			multiPlan(dir, base, 1, 0, plainFile("/etc/passwd")),
			"not a relative path"},
		{"unknown auth",
			multiPlan(dir, base, 1, 0, FileSpec{Path: "a.bin", Auth: "ftp"}),
			"unknown auth"},
		{"s3 without a location",
			Plan{Mode: ModeStage, CacheDir: dir, SourceKind: SourceKindS3,
				Files: []FileSpec{{Path: "a.bin", Auth: AuthS3}}},
			"no s3:// URL and no bucket and key"},
		{"sha256 with files",
			Plan{Mode: ModeStage, CacheDir: dir, Source: base, SourceKind: SourceKindHTTP,
				SHA256: strings.Repeat("a", 64), Files: []FileSpec{plainFile("a.bin")}},
			"together with files"},
		{"files without a cache dir",
			Plan{Mode: ModeStage, Source: base, SourceKind: SourceKindHTTP,
				Files: []FileSpec{plainFile("a.bin")}},
			"no cacheDir"},
		{"s3 plan with a plain file",
			Plan{Mode: ModeStage, CacheDir: dir, SourceKind: SourceKindS3,
				Files: []FileSpec{plainFile("a.bin")}},
			"every file of an s3 set"},
		{"no source kind",
			Plan{Mode: ModeStage, CacheDir: dir, Source: base,
				Files: []FileSpec{plainFile("a.bin")}},
			"plan has no sourceKind"},
		{"a local source kind",
			Plan{Mode: ModeStage, CacheDir: dir, Source: dir, SourceKind: SourceKindLocal,
				Files: []FileSpec{plainFile("a.bin")}},
			"cannot stage files from a"},
		{"cache-prep without an owner",
			Plan{Mode: ModeCachePrep},
			"neither prepFSGroup nor prepOwnerUID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runMultiPlan(t, tc.plan, &fakeFS{known: true})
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

// liedSize is a FileInfo whose size differs from the file on disk.
type liedSize struct {
	os.FileInfo
	size int64
}

func (l liedSize) Size() int64 { return l.size }

// lyingFS reports a wrong size for one path, the object-backed FUSE rename that
// publishes a short file.
type lyingFS struct {
	*fakeFS
	path string
	size int64
}

func (l lyingFS) Stat(path string) (os.FileInfo, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if path == l.path {
		return liedSize{FileInfo: fi, size: l.size}, nil
	}
	return fi, nil
}

func TestMultiFile_PostRenameSizeMismatch(t *testing.T) {
	body := []byte("published-weights")
	o := newTempOrigin(t, map[string][]byte{"a.bin": body})
	o.releaseAll()
	dir := t.TempDir()
	digest := digestOf(body)
	plan := Plan{
		Mode: ModeStage, UseCache: true, CacheDir: dir, Source: o.srv.URL,
		SourceKind: SourceKindHTTP, HasFileSHA256: true,
		Files: []FileSpec{{Path: "a.bin", Auth: AuthPlain, SHA256: digest}},
	}
	dest := filepath.Join(dir, "a.bin")
	fs := lyingFS{fakeFS: &fakeFS{known: true}, path: dest, size: int64(len(body)) + 1}

	_, stderr, err := runMultiPlan(t, plan, fs)
	if err == nil {
		t.Fatal("a published file with the wrong size must fail the run")
	}
	if !strings.Contains(stderr, "published artifact a.bin has the wrong size") {
		t.Errorf("stderr = %q, want the wrong-size line", stderr)
	}
	if !strings.Contains(stderr, "ERROR: failed to download a.bin") {
		t.Errorf("stderr = %q, want the per-file failure line", stderr)
	}
	for _, path := range []string{dest, dest + ".sha256", dest + ".llmkube-size"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived a wrong-size publish (err %v)", path, err)
		}
	}
}

func TestMultiFile_ConcurrentWorkerFailureDrainsInFlight(t *testing.T) {
	files := map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 1024),
		"c.bin": bytes.Repeat([]byte("c"), 1024),
	}
	o := newTempOrigin(t, files)
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 2, 0,
		plainFile("a.bin"), plainFile("missing.bin"), plainFile("c.bin"))
	handle := startMultiPlanObserved(t, plan, &fakeFS{known: true})

	await(t, "a.bin's transfer to start", func() bool { return o.getCount("a.bin") > 0 })
	await(t, "missing.bin's failure to be recorded", handle.failed)
	if n := o.getCount("c.bin"); n != 0 {
		t.Errorf("c.bin started after a worker failed (%d GETs)", n)
	}
	o.releaseAll()
	if err := handle.wait(t); err == nil {
		t.Fatalf("the run must fail on missing.bin\n%s", handle.stdout.String())
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.bin")); err != nil || !bytes.Equal(got, files["a.bin"]) {
		t.Errorf("a.bin, in flight when the failure happened, did not finish (err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "c.bin")); !os.IsNotExist(err) {
		t.Errorf("c.bin was staged after the failure (err %v)", err)
	}
	out := handle.stderr.String()
	if !strings.HasSuffix(strings.TrimRight(out, "\n"), "failed to download missing.bin") {
		t.Errorf("the failure is not the last line logged, so the tail cannot diagnose it:\n%s", out)
	}
	// A failed worker exits before flushing its own stderr, as the shell's
	// subshell does, so the pool's replay is the only copy.
	if got := strings.Count(out, "failed to download missing.bin"); got != 1 {
		t.Errorf("the failure was logged %d times, want the one replayed copy:\n%s", got, out)
	}
}

func TestMultiFile_ByteCapHeadOfLine(t *testing.T) {
	files := map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 10),
		"b.bin": bytes.Repeat([]byte("b"), 100),
		"c.bin": bytes.Repeat([]byte("c"), 10),
	}
	o := newTempOrigin(t, files)
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 3, 20,
		plainFile("a.bin"), plainFile("b.bin"), plainFile("c.bin"))
	handle := startMultiPlan(t, plan, &fakeFS{known: true})

	await(t, "a.bin's transfer to start", func() bool { return o.getCount("a.bin") > 0 })
	if n := o.getCount("b.bin") + o.getCount("c.bin"); n != 0 {
		t.Errorf("%d later file(s) started while a.bin held the cap", n)
	}
	o.release("a.bin")
	await(t, "b.bin's transfer to start", func() bool { return o.getCount("b.bin") > 0 })
	if n := o.getCount("c.bin"); n != 0 {
		t.Errorf("c.bin passed a held-back b.bin; the pool must block the head of the list")
	}
	o.release("b.bin")
	await(t, "c.bin's transfer to start", func() bool { return o.getCount("c.bin") > 0 })
	o.releaseAll()
	if err := handle.wait(t); err != nil {
		t.Fatalf("the capped run failed: %v", err)
	}
	if got := o.maxInFlight(); got != 1 {
		t.Errorf("max concurrent transfers = %d, want 1 under a cap smaller than two files", got)
	}
	if got := strings.Count(handle.stdout.String(), "Waiting to start b.bin:"); got != 1 {
		t.Errorf("b.bin's wait line printed %d times, want once:\n%s", got, handle.stdout.String())
	}
}

// A warm file whose recorded size exceeds the cap must be clamped to the cap
// and dispatched alone, as the shell's llmkube_pool_clamp does. Unclamped, the
// pool can never admit it and the run never finishes.
func TestMultiFile_WarmOversizedFileUnderCapStartsAlone(t *testing.T) {
	files := map[string][]byte{"a.bin": bytes.Repeat([]byte("a"), 10)}
	o := newTempOrigin(t, files)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), files["a.bin"], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.bin.llmkube-size"), []byte("10"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := multiPlan(dir, o.srv.URL, 2, 4, plainFile("a.bin"))
	handle := startMultiPlan(t, plan, &fakeFS{known: true})

	await(t, "the warm file to be dispatched and kept", func() bool {
		return strings.Contains(handle.stdout.String(), "already cached, skipping download")
	})
	if err := handle.wait(t); err != nil {
		t.Fatalf("the capped warm run failed: %v", err)
	}
	if got := o.getCount("a.bin") + o.headCount("a.bin"); got != 0 {
		t.Errorf("a warm file under the cap made %d request(s)", got)
	}
	if got := strings.Count(handle.stdout.String(), "Waiting to start"); got != 0 {
		t.Errorf("a file clamped to the cap waited %d time(s) instead of starting alone:\n%s",
			got, handle.stdout.String())
	}
}

func TestClampPoolSize(t *testing.T) {
	limit := int64(4)
	for _, tc := range []struct {
		name string
		size int64
		want int64
	}{
		{"over the cap", 10, limit},
		{"under the cap", 3, 3},
		{"zero", 0, 0},
		{"exactly the cap", 4, 4},
		{"negative", -1, limit},
		{"too many digits to compare", 1000000000000000000, limit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampPoolSize(tc.size, limit); got != tc.want {
				t.Errorf("clampPoolSize(%d, %d) = %d, want %d", tc.size, limit, got, tc.want)
			}
		})
	}
}

// The shell keeps curl's -w output as the validator when a HEAD fails, so an
// origin that answers HEAD 4xx but serves GET 200 fails every attempt there.
// The Go probe falls back to an empty validator, so it stages. Pinned as a
// deliberate divergence: a failed HEAD does not block a GET that works.
func TestMultiFile_SizeProbeFailureStillStages(t *testing.T) {
	body := []byte("weights")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			http.Error(w, "no size for you", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	plan := multiPlan(dir, srv.URL, 2, 64, plainFile("a.bin"))
	if _, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true}); err != nil {
		t.Fatalf("a failed sizing probe must not block the transfer: %v\n%s", err, stderr)
	}
	got, err := os.ReadFile(filepath.Join(dir, "a.bin"))
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("a.bin not staged (err %v)", err)
	}
}

// plainInfo is a FileInfo the test shapes, so a cache path can present as a
// directory or another non-regular entry without touching the disk.
type plainInfo struct {
	mode os.FileMode
	size int64
}

func (p plainInfo) Name() string       { return "fixture" }
func (p plainInfo) Size() int64        { return p.size }
func (p plainInfo) Mode() os.FileMode  { return p.mode }
func (p plainInfo) ModTime() time.Time { return time.Time{} }
func (p plainInfo) IsDir() bool        { return p.mode.IsDir() }
func (p plainInfo) Sys() any           { return nil }

// dirAtFS reports one path as a non-regular file, the way a destination that
// a previous run left as a directory or a device would look.
type dirAtFS struct {
	*fakeFS
	path string
	info os.FileInfo
}

func (d dirAtFS) Stat(path string) (os.FileInfo, error) {
	if path == d.path {
		return d.info, nil
	}
	return d.fakeFS.Stat(path)
}

// The shell's [ -f ] is false for a directory, so the pool probes the origin
// rather than sizing the destination from disk.
func TestMultiFile_NonRegularDestinationIsProbed(t *testing.T) {
	body := []byte("0123456789")
	o := newTempOrigin(t, map[string][]byte{"a.bin": body})
	o.releaseAll()
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 2, 64, plainFile("a.bin"))
	fs := dirAtFS{fakeFS: &fakeFS{known: true}, path: filepath.Join(dir, "a.bin"),
		info: plainInfo{mode: os.ModeDir | 0o755, size: int64(len(body))}}
	if _, _, err := runMultiPlan(t, plan, fs); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	// Two HEADs prove the pool probed it: one sizing probe (only for an
	// absent or non-regular destination) and the transfer's own probe.
	if got := o.headCount("a.bin"); got != 2 {
		t.Errorf("a non-regular destination saw %d HEADs, want the sizing probe plus the transfer probe", got)
	}
}

// OnChange must not call a non-regular destination unchanged just because its
// reported size matches: the shell's [ -f ] test fails first.
func TestMultiFile_OnChangeNonRegularDestinationRevalidates(t *testing.T) {
	body := []byte("0123456789")
	o := newTempOrigin(t, map[string][]byte{"a.bin": body})
	o.releaseAll()
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 1, 0, plainFile("a.bin"))
	plan.RefreshPolicy = RefreshPolicyOnChange
	fs := dirAtFS{fakeFS: &fakeFS{known: true}, path: filepath.Join(dir, "a.bin"),
		info: plainInfo{mode: os.ModeDir | 0o755, size: int64(len(body))}}
	if _, _, err := runMultiPlan(t, plan, fs); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if got := o.getCount("a.bin"); got == 0 {
		t.Error("a non-regular destination was treated as unchanged; it must be re-downloaded")
	}
}

// A cancelled pool must say why it exits non-zero.
func TestMultiFile_PoolInterruptionNamesTheFile(t *testing.T) {
	o := newTempOrigin(t, map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 1024),
		"b.bin": bytes.Repeat([]byte("b"), 1024),
	})
	dir := t.TempDir()
	// A cap keeps b.bin waiting on bytes, not on a free slot, so the pool is
	// parked in the interruption select when the context is cancelled.
	plan := multiPlan(dir, o.srv.URL, 2, 4, plainFile("a.bin"), plainFile("b.bin"))
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []string{"--plan", string(data)},
			WithWriters(&stdout, &stderr), WithCacheFS(&fakeFS{known: true}))
	}()
	await(t, "a.bin's transfer to start", func() bool { return o.getCount("a.bin") > 0 })
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled pool must exit non-zero")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled run did not finish")
	}
	if !strings.Contains(stderr.String(), "b.bin") || !strings.Contains(stderr.String(), "interrupted") {
		t.Errorf("stderr = %q, want an ERROR naming the interruption and b.bin", stderr.String())
	}
}

func TestMultiFile_NoCapMeansNoSizeProbe(t *testing.T) {
	o := newTempOrigin(t, map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 10),
		"b.bin": bytes.Repeat([]byte("b"), 10),
	})
	o.releaseAll()
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 2, 0, plainFile("a.bin"), plainFile("b.bin"))
	if _, _, err := runMultiPlan(t, plan, &fakeFS{known: true}); err != nil {
		t.Fatalf("the uncapped run failed: %v", err)
	}
	for _, name := range []string{"a.bin", "b.bin"} {
		if got := o.headCount(name); got != 1 {
			t.Errorf("%s saw %d HEADs; without a cap only the resume probe runs", name, got)
		}
	}
}

func TestMultiFile_OwnSweepSparesAnotherFilesPartial(t *testing.T) {
	files := map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 1024),
	}
	o := newTempOrigin(t, files)
	dir := t.TempDir()
	// c.bin is never dispatched: the failure stops the pool first. Its stale
	// partial must survive, because only a directory-wide sweep takes another
	// file's partial with it, and the failed run has no post-loop sweep.
	other := filepath.Join(dir, "c.bin."+strings.Repeat("0", 12)+".tmp")
	if err := os.WriteFile(other, []byte("a co-tenant partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(dir, "a.bin."+strings.Repeat("1", 12)+".tmp")
	if err := os.WriteFile(own, []byte("a stale partial of a's own"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := multiPlan(dir, o.srv.URL, 2, 0,
		plainFile("a.bin"), plainFile("missing.bin"), plainFile("c.bin"))
	handle := startMultiPlanObserved(t, plan, &fakeFS{known: true})

	await(t, "a.bin's transfer to start", func() bool { return o.getCount("a.bin") > 0 })
	await(t, "missing.bin's failure to be recorded", handle.failed)
	o.releaseAll()
	if err := handle.wait(t); err == nil {
		t.Fatalf("the run must fail on missing.bin\n%s", handle.stdout.String())
	}
	// The failed worker's stderr is replayed when the pool joins, so it
	// appears once the in-flight transfer is released, not before.
	if !strings.Contains(handle.stderr.String(), "failed to download missing.bin") {
		t.Errorf("the failure was not replayed:\n%s", handle.stderr.String())
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a worker's sweep removed another file's partial: %v", err)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("a.bin's own stale partial survived its worker's sweep (err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.bin")); err != nil {
		t.Errorf("a.bin did not finish (err %v)", err)
	}
}

func TestMultiFile_FailedRunKeepsPartialsThroughWrapper(t *testing.T) {
	o := newTempOrigin(t, map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 1024),
	})
	dir := t.TempDir()
	partial := filepath.Join(dir, "kept.bin."+strings.Repeat("0", 12)+".tmp")
	if err := os.WriteFile(partial, []byte("resumable partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := multiPlan(dir, o.srv.URL, 2, 0, plainFile("missing.bin"))

	_, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
	if err == nil {
		t.Fatal("the run must fail on missing.bin")
	}
	if _, statErr := os.Stat(partial); statErr != nil {
		t.Errorf("a failed run removed a partial through the wrapper: %v", statErr)
	}
	if !strings.Contains(stderr, "failed to download missing.bin") {
		t.Errorf("the failure was not reported:\n%s", stderr)
	}
}

func TestMultiFile_SizeRecordBackfillAndStale(t *testing.T) {
	body := []byte("origin-weights")
	o := newTempOrigin(t, map[string][]byte{"a.bin": body})
	o.releaseAll()
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 1, 0, plainFile("a.bin"))

	if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("origin-weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runMultiPlan(t, plan, &fakeFS{known: true})
	if err != nil {
		t.Fatalf("a warm legacy cache must be kept: %v", err)
	}
	if o.getCount("a.bin") != 0 {
		t.Errorf("a warm cache made %d requests", o.getCount("a.bin"))
	}
	if !strings.Contains(stderr, "no valid size record for a.bin") {
		t.Errorf("stderr = %q, want the missing-record warning", stderr)
	}
	record, err := os.ReadFile(filepath.Join(dir, "a.bin.llmkube-size"))
	if err != nil || string(record) != strconv.Itoa(len(body)) {
		t.Errorf("backfilled record = %q (err %v), want %d with no newline", record, err, len(body))
	}

	if err := os.WriteFile(filepath.Join(dir, "a.bin.llmkube-size"), []byte("999"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runMultiPlan(t, plan, &fakeFS{known: true}); err != nil {
		t.Fatalf("a stale record must re-download: %v", err)
	}
	if o.getCount("a.bin") != 1 {
		t.Errorf("a stale record made %d requests, want one re-download", o.getCount("a.bin"))
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.bin")); err != nil || !bytes.Equal(got, body) {
		t.Errorf("the re-downloaded file = %q (err %v)", got, err)
	}
	if !strings.Contains(stdout, "Model artifact a.bin already cached, skipping download") {
		t.Errorf("stdout = %q, want the warm-cache line from the first run", stdout)
	}
}

func TestMultiFile_PostLoopSweepScope(t *testing.T) {
	o := newTempOrigin(t, map[string][]byte{"a.bin": []byte("weights")})
	o.releaseAll()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(dir, "sub", "dropped.bin.0123456789ab.tmp")
	if err := os.WriteFile(inside, []byte("debris"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "neighbour.bin.tmp")
	if err := os.WriteFile(outside, []byte("neighbour"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := multiPlan(dir, o.srv.URL, 1, 0, plainFile("a.bin"))
	if _, _, err := runMultiPlan(t, plan, &fakeFS{known: true}); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Errorf("the post-loop sweep left %s (err %v)", inside, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("the post-loop sweep reached outside the cache dir: %v", err)
	}
}

func TestMultiFile_ProgressLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		have  int64
		total int64
		file  string
	}{
		{"with a total", 2 << 20, 4 << 20, "shards/a.bin"},
		{"without a total", 2 << 20, 0, "shards/b.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := formatLabeledProgressLine(tc.have, tc.total, tc.file, 2)
			got, ok := downloadprogress.Parse(line)
			if !ok {
				t.Fatalf("downloadprogress.Parse(%q) failed", line)
			}
			if got.File != tc.file {
				t.Errorf("File = %q, want %q", got.File, tc.file)
			}
			if got.HasTotal != (tc.total > 0) {
				t.Errorf("HasTotal = %v, want %v", got.HasTotal, tc.total > 0)
			}
			if !strings.HasSuffix(line, "(concurrency: 2)") {
				t.Errorf("line %q does not end with the pool label", line)
			}
		})
	}
}

func TestMultiFile_S3URLSpellings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		spec     FileSpec
		want     string
	}{
		{"single bucket", "http://h:9000",
			FileSpec{Path: "a.bin", Auth: AuthS3, S3Bucket: "b", S3Key: "p/a.bin"},
			"http://h:9000/b/p/a.bin"},
		{"single bucket keeps a trailing slash", "http://h:9000/",
			FileSpec{Path: "a.bin", Auth: AuthS3, S3Bucket: "b", S3Key: "p/a.bin"},
			"http://h:9000//b/p/a.bin"},
		{"mixed trims one trailing slash", "http://h:9000/",
			FileSpec{Path: "a.bin", Auth: AuthS3, URL: "s3://b/p/a.bin"},
			"http://h:9000/b/p/a.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s3ObjectURL(tc.endpoint, tc.spec)
			if err != nil {
				t.Fatalf("s3ObjectURL: %v", err)
			}
			if got != tc.want {
				t.Errorf("s3ObjectURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMultiFile_PlanIsAuthoritativeOverEnv(t *testing.T) {
	o := newTempOrigin(t, map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 16),
		"b.bin": bytes.Repeat([]byte("b"), 16),
	})
	// The env asks for a pool; a plan that says serial must ignore it.
	t.Setenv("MODEL_DOWNLOAD_CONCURRENCY", "4")
	dir := t.TempDir()
	plan := multiPlan(dir, o.srv.URL, 1, 0, plainFile("a.bin"), plainFile("b.bin"))
	handle := startMultiPlan(t, plan, &fakeFS{known: true})
	await(t, "a.bin's transfer to start", func() bool { return o.getCount("a.bin") > 0 })
	if n := o.getCount("b.bin"); n != 0 {
		t.Errorf("b.bin started while a serial plan held a.bin (%d GETs)", n)
	}
	o.releaseAll()
	if err := handle.wait(t); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if got := o.maxInFlight(); got != 1 {
		t.Errorf("max concurrent transfers = %d; the plan's concurrency, not the env's, decides", got)
	}
	if strings.Contains(handle.stdout.String(), "Staging up to") {
		t.Errorf("a serial run announced a pool:\n%s", handle.stdout.String())
	}
}
