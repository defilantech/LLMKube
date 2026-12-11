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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/downloadprogress"
	"github.com/defilantech/llmkube/pkg/modelfetch"
)

// The multi-file engine is a second implementation of multiFileInitCommand, so
// every behavior here runs the SAME fixture through both: the generated command
// executed the way the init container runs it, and modelfetch.Run. The fixture
// is a real Model, and both sides are rendered from it by the controller's own
// env builders, so the comparison cannot drift with the test's own idea of the
// contract. TestFetchPlan_LooksLikeTheRenderedEnv checks that the plan the test
// hands the Go side says what the rendered env says.
//
// Parity matrix. Cells this suite does not run, and why:
//
//   - emptyDir (useCache=false): the generated command differs only in its base
//     path, which render rewrites to the fixture's dir; slice 2's single-file
//     parity covers the emptyDir branch.
//   - a base-level HF repo source with empty Sources: the mixed row carries an
//     explicit HF URL; the base-derived spelling's URL and auth are pinned by
//     TestFetchPlan_LooksLikeTheRenderedEnv.
//   - OnChange: a pinned offline keep, a pinned fail-closed missing file and a
//     warm FUSE reader under IfNotPresent are not run here. Follow-up.
//   - concurrent workers not deleting each other's partials runs only as the
//     Go-only TestMultiFile_OwnSweepSparesAnotherFilesPartial. Follow-up: a
//     parity cell that gates two files at once.
//   - failure classes slice 2 already runs through both sides: 401, 403, an
//     untrusted CA, DNS failure, disk full.
//   - starting states: an invalid .llmkube-size is covered by
//     TestMultiFile_SizeRecordBackfillAndStale, and an existing own partial
//     (resume) by the stage tests. A pre-existing rejection marker runs below.
//
// These tests need the init image's shell environment (Linux curl, flock,
// stat -c, sha256sum), so they run under lk-linux and skip on macOS.

// multiFixture is every input both sides are built from.
type multiFixture struct {
	model      *inferencev1alpha1.Model
	useCache   bool
	prefetch   bool
	hfEndpoint string
}

// newMultiModel builds a named Model with a multi-file spec.
func newMultiModel(source string, files []string) *inferencev1alpha1.Model {
	return &inferencev1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
		Spec: inferencev1alpha1.ModelSpec{
			Source: source,
			Files:  files,
		},
	}
}

// render returns the generated command and the env the controller builds for
// this fixture, plus the plan the Go side consumes.
func (fx multiFixture) render(t *testing.T, dir string) (string, []corev1.EnvVar) {
	t.Helper()
	staging, err := modelStagingPlan(fx.model)
	if err != nil || staging == nil {
		t.Fatalf("modelStagingPlan: %v (plan %v)", err, staging)
	}
	base := stagingRepoBase(fx.model.Spec.Source, fx.hfEndpoint)
	cmd, env := stagingDownloadConfig(fx.model, staging, base, dir, fx.hfEndpoint, fx.useCache)
	env = append(env, corev1.EnvVar{Name: "LLMKUBE_PREFETCH_STAGER", Value: strconv.FormatBool(fx.prefetch)})
	if !fx.useCache {
		// The generated emptyDir command names /models; the fixture's cache dir
		// stands in for it so the test can run as an unprivileged user.
		cmd = strings.ReplaceAll(cmd, "/models", filepath.Dir(dir))
	}
	return cmd, env
}

// plan returns the Plan the Go engine consumes for the same fixture.
func (fx multiFixture) plan(t *testing.T, dir string) modelfetch.Plan {
	t.Helper()
	staging, err := modelStagingPlan(fx.model)
	if err != nil || staging == nil {
		t.Fatalf("modelStagingPlan: %v (plan %v)", err, staging)
	}
	base := stagingRepoBase(fx.model.Spec.Source, fx.hfEndpoint)
	digests := digestsByPath(t, fx.model)
	plan := modelfetch.Plan{
		Mode:           modelfetch.ModeStage,
		UseCache:       fx.useCache,
		CacheDir:       dir,
		PrefetchStager: fx.prefetch,
		RefreshPolicy:  fx.model.Spec.RefreshPolicy,
		DestPath:       filepath.Join(dir, staging.Files[0]),
		HasFileSHA256:  len(digests) > 0,
		Concurrency:    int(fx.model.Spec.DownloadConcurrency),
	}
	if q, ok := maxInFlightBytes(fx.model); ok {
		plan.MaxInFlightBytes = q
	}
	// Production names the base source on every plan, mixed set included:
	// goMultiFilePlan sets Source: base unconditionally, and the engine
	// joins it with the path of a file the base serves (no explicit URL).
	plan.Source = base
	if len(staging.Sources) == 0 {
		plan.SourceKind = fixtureSourceKind(base, fx.hfEndpoint)
	} else {
		// A mixed set takes the HTTP branch with per-file auth, as
		// stagingDownloadConfig renders it.
		plan.SourceKind = modelfetch.SourceKindHTTP
	}
	mixed := len(staging.Sources) > 0
	for _, name := range staging.Files {
		spec := modelfetch.FileSpec{Path: name, SHA256: digests[name]}
		source := staging.Sources[name]
		// effective and urlOut mirror goMultiFilePlan and the shell manifest:
		// detection uses the base-resolved fetch URL; the URL field is the
		// source as-is when absolute, the base-joined source for a repo-
		// relative rename, and "" when the base serves the file (the engine
		// joins plan.Source with its path at fetch time).
		effective := staging.fetchURL(name, base)
		urlOut := source
		if source != "" && !strings.Contains(source, "://") {
			urlOut = effective
		}
		switch {
		case isS3Source(effective):
			spec.Auth = modelfetch.AuthS3
			if mixed {
				// A mixed set hands every file its own s3:// URL — a
				// repo-relative rename onto an S3 base included — the
				// way goMultiFilePlan's mixed branch and the shell
				// manifest do.
				spec.URL = effective
			} else {
				bucket, key, err := parseS3Source(base + "/" + name)
				if err != nil {
					t.Fatalf("parseS3Source(%q): %v", base+"/"+name, err)
				}
				spec.S3Bucket, spec.S3Key = bucket, key
			}
		case isHFAuthSourceForEndpoint(effective, fx.hfEndpoint):
			spec.Auth = modelfetch.AuthHF
			spec.URL = urlOut
		default:
			spec.Auth = modelfetch.AuthPlain
			spec.URL = urlOut
		}
		plan.Files = append(plan.Files, spec)
	}
	return plan
}

func fixtureSourceKind(base, hfEndpoint string) string {
	switch {
	case isS3Source(base):
		return modelfetch.SourceKindS3
	case isHFAuthSourceForEndpoint(base, hfEndpoint):
		return modelfetch.SourceKindHF
	default:
		return modelfetch.SourceKindHTTP
	}
}

func digestsByPath(t *testing.T, model *inferencev1alpha1.Model) map[string]string {
	t.Helper()
	out := map[string]string{}
	for entry, digest := range model.Spec.FileSHA256 {
		// Keyed by the destination the file stages under: a spec.fileDestinations
		// rename keeps its digest under the new name, as stagingDownloadConfig
		// and goMultiFilePlan key it (#2654).
		name := stagedNameFor(model, entry)
		if name == "" {
			t.Fatalf("stagedNameFor(%q): derived no staged name", entry)
		}
		out[name] = strings.ToLower(string(digest))
	}
	return out
}

func maxInFlightBytes(model *inferencev1alpha1.Model) (int64, bool) {
	if model.Spec.DownloadMaxInFlightSize == "" {
		return 0, false
	}
	q, err := resource.ParseQuantity(model.Spec.DownloadMaxInFlightSize)
	if err != nil || q.Value() <= 0 {
		return 0, false
	}
	return q.Value(), true
}

// envStrings flattens the rendered env for exec.
func envStrings(env []corev1.EnvVar, extra map[string]string) []string {
	out := make([]string, 0, len(env)+len(extra)+2)
	out = append(out, "PATH="+os.Getenv("PATH"))
	for _, e := range env {
		out = append(out, e.Name+"="+e.Value)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// shellFor runs the generated command under sh with the rendered env, bounded
// so a hang fails its own test instead of the whole package.
func shellFor(ctx context.Context, t *testing.T, fx multiFixture, dir string, extra map[string]string, pathPrefix string) *exec.Cmd {
	t.Helper()
	script, env := fx.render(t, dir)
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Env = envStrings(env, extra)
	if pathPrefix != "" {
		cmd.Env = append(cmd.Env, "REAL_STAT="+statPath(t))
		for i, kv := range cmd.Env {
			if strings.HasPrefix(kv, "PATH=") {
				cmd.Env[i] = "PATH=" + pathPrefix + ":" + os.Getenv("PATH")
			}
		}
	}
	return cmd
}

// runShellMulti executes the generated command to completion.
func runShellMulti(t *testing.T, fx multiFixture, dir string, extra map[string]string, pathPrefix string) fetchResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := shellFor(ctx, t, fx, dir, extra, pathPrefix)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return fetchResult{dir: dir, stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// setMultiEnv gives the Go side the process environment the source Secret
// carries, and clears the pool's shell-only variables so a plan, not the
// environment, decides.
func setMultiEnv(t *testing.T, extra map[string]string) {
	t.Helper()
	for _, key := range []string{
		"HF_TOKEN", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_REGION",
		"AWS_ENDPOINT_URL", "PROGRESS_INTERVAL", "MODEL_SIZE_PROBE_TIMEOUT",
		"MODEL_DOWNLOAD_CONCURRENCY", "MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES",
	} {
		t.Setenv(key, extra[key])
	}
}

// runGoMulti runs the fixture through modelfetch.Run.
func runGoMulti(t *testing.T, fx multiFixture, dir string, fs modelfetch.CacheFS, extra map[string]string) fetchResult {
	t.Helper()
	setMultiEnv(t, extra)
	data, err := json.Marshal(fx.plan(t, dir))
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err = modelfetch.Run(ctx, []string{"--plan", string(data)},
		modelfetch.WithWriters(&stdout, &stderr), modelfetch.WithCacheFS(fs))
	return fetchResult{dir: dir, stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// parityMulti runs one fixture through both sides and compares the exit status,
// the tree each left, and, for a failure, the diagnosis the controller reports.
func parityMulti(
	t *testing.T, fx multiFixture, fs modelfetch.CacheFS,
) (fetchResult, fetchResult) {
	t.Helper()
	shell := runShellMulti(t, fx, t.TempDir(), nil, "")
	jar := runGoMulti(t, fx, t.TempDir(), fs, nil)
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

// asyncRun is one background run whose output the test reads while it runs.
type asyncRun struct {
	done   chan struct{}
	out    strings.Builder
	mu     sync.Mutex
	stderr strings.Builder
	errMu  sync.Mutex
	err    error
}

func (r *asyncRun) output() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.out.String()
}

// stderrText is the run's stderr alone, where the shell and the Go writer both
// put the transfer diagnosis.
func (r *asyncRun) stderrText() string {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.stderr.String()
}

// builderWriter is one goroutine-safe stream the test reads while a run writes.
type builderWriter struct {
	mu *sync.Mutex
	w  *strings.Builder
}

func (b *builderWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.w.Write(p)
}

func (r *asyncRun) awaitOutput(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(r.output(), want) {
		select {
		case <-r.done:
			t.Fatalf("the run ended before it logged %q:\n%s", want, r.output())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("waited 10s for the log to carry %q:\n%s", want, r.output())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *asyncRun) wait(t *testing.T) (string, error) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(90 * time.Second):
		t.Fatalf("the run did not finish in 90s:\n%s", r.output())
	}
	return r.output(), r.err
}

// startShellMulti starts the generated command in the background.
func startShellMulti(t *testing.T, fx multiFixture, dir string, extra map[string]string) *asyncRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	r := &asyncRun{done: make(chan struct{})}
	cmd := shellFor(ctx, t, fx, dir, extra, "")
	merged := &builderWriter{mu: &r.mu, w: &r.out}
	errStream := &builderWriter{mu: &r.errMu, w: &r.stderr}
	cmd.Stdout, cmd.Stderr = merged, io.MultiWriter(merged, errStream)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the generated command: %v", err)
	}
	go func() {
		r.err = cmd.Wait()
		cancel()
		close(r.done)
	}()
	t.Cleanup(func() {
		select {
		case <-r.done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
		}
	})
	return r
}

// startGoMulti starts modelfetch.Run in the background.
func startGoMulti(t *testing.T, fx multiFixture, dir string, fs modelfetch.CacheFS, extra map[string]string) *asyncRun {
	t.Helper()
	setMultiEnv(t, extra)
	data, err := json.Marshal(fx.plan(t, dir))
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	r := &asyncRun{done: make(chan struct{})}
	merged := &builderWriter{mu: &r.mu, w: &r.out}
	errStream := &builderWriter{mu: &r.errMu, w: &r.stderr}
	go func() {
		r.err = modelfetch.Run(ctx, []string{"--plan", string(data)},
			modelfetch.WithWriters(merged, io.MultiWriter(merged, errStream)), modelfetch.WithCacheFS(fs))
		cancel()
		close(r.done)
	}()
	t.Cleanup(func() {
		select {
		case <-r.done:
		case <-time.After(30 * time.Second):
			t.Errorf("the Go run did not finish in 30s:\n%s", r.output())
		}
	})
	return r
}

// TestFetchPlan_LooksLikeTheRenderedEnv checks that the plan the parity suite
// hands the Go engine says what the controller's own env says. Without it, the
// comparison could pass while both sides were fed different fixtures.
func TestFetchPlan_LooksLikeTheRenderedEnv(t *testing.T) {
	o := newGatedOrigin(t, concurrencyFixture("a.bin", "b.bin"))
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"a.bin", "shards/b.bin"})
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"shards/b.bin": inferencev1alpha1.SHA256Digest(strings.Repeat("A", 64)),
	}
	model.Spec.DownloadConcurrency = 3
	model.Spec.DownloadMaxInFlightSize = "64Ki"
	model.Spec.RefreshPolicy = RefreshPolicyOnChange
	dir := t.TempDir()
	fx := multiFixture{model: model, useCache: true}
	_, env := fx.render(t, dir)
	plan := fx.plan(t, dir)
	values := map[string]string{}
	for _, e := range env {
		values[e.Name] = e.Value
	}

	if got := values["MODEL_FILES"]; got != "a.bin\nshards/b.bin" {
		t.Errorf("MODEL_FILES = %q", got)
	}
	if got := values["MODEL_DIGEST_FIELD"]; got != "spec.fileSha256" {
		t.Errorf("MODEL_DIGEST_FIELD = %q", got)
	}
	if !plan.HasFileSHA256 || !strings.Contains(values["MODEL_FILE_SHA256"], "shards/b.bin") {
		t.Errorf("the digest gate is not rendered on both sides: plan %v, env %q",
			plan.HasFileSHA256, values["MODEL_FILE_SHA256"])
	}
	if got := values["MODEL_DOWNLOAD_CONCURRENCY"]; got != strconv.Itoa(plan.Concurrency) {
		t.Errorf("MODEL_DOWNLOAD_CONCURRENCY = %q, plan carries %d", got, plan.Concurrency)
	}
	if got := values["MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES"]; got != strconv.FormatInt(plan.MaxInFlightBytes, 10) {
		t.Errorf("MODEL_DOWNLOAD_MAX_INFLIGHT_BYTES = %q, plan carries %d", got, plan.MaxInFlightBytes)
	}
	if values["MODEL_SOURCE"] != plan.Source {
		t.Errorf("MODEL_SOURCE = %q, plan carries %q", values["MODEL_SOURCE"], plan.Source)
	}
	if got := values["CACHE_DIR"]; got != plan.CacheDir {
		t.Errorf("CACHE_DIR = %q, plan carries %q", got, plan.CacheDir)
	}
	if got := values["LLMKUBE_PREFETCH_STAGER"]; got != strconv.FormatBool(plan.PrefetchStager) {
		t.Errorf("LLMKUBE_PREFETCH_STAGER = %q, plan carries %v", got, plan.PrefetchStager)
	}
	if plan.SourceKind != modelfetch.SourceKindHTTP {
		t.Errorf("SourceKind = %q, want http for an http base", plan.SourceKind)
	}
	for _, spec := range plan.Files {
		if spec.Auth != modelfetch.AuthPlain {
			t.Errorf("%s carried auth %q, want plain", spec.Path, spec.Auth)
		}
	}
	if got := plan.Files[1].SHA256; got != strings.Repeat("a", 64) {
		t.Errorf("the plan's digest = %q, want the canonical lowercase form", got)
	}

	// A mixed set: each file's line in MODEL_DOWNLOADS names the same URL and
	// auth the plan carries.
	mixed := newMultiModel("", []string{o.srv.URL + "/a.bin", "s3://bucket/b.bin"})
	mixedFixture := multiFixture{model: mixed, useCache: true}
	_, env = mixedFixture.render(t, dir)
	plan = mixedFixture.plan(t, dir)
	values = map[string]string{}
	for _, e := range env {
		values[e.Name] = e.Value
	}
	lines := strings.Split(strings.TrimRight(values["MODEL_DOWNLOADS"], "\n"), "\n")
	if len(lines) != len(plan.Files) {
		t.Fatalf("MODEL_DOWNLOADS has %d lines, the plan %d: %q", len(lines), len(plan.Files), lines)
	}
	for i, line := range lines {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("MODEL_DOWNLOADS line %q is not rel, url, auth", line)
		}
		spec := plan.Files[i]
		if fields[0] != spec.Path || fields[2] != spec.Auth {
			t.Errorf("line %d = %q, plan carries %s/%s", i, line, spec.Path, spec.Auth)
		}
		url := spec.URL
		if spec.Auth == modelfetch.AuthS3 && url == "" {
			url = "s3://" + spec.S3Bucket + "/" + spec.S3Key
		}
		if fields[1] != url {
			t.Errorf("line %d URL = %q, plan carries %q", i, fields[1], url)
		}
	}
}

// TestStagingDownloadConfig_DestinationRenames pins the rendered contract of
// spec.fileDestinations (#2654): MODEL_FILES and the digest map are keyed by
// the destination, the manifest fetches a renamed file from its repo path,
// and the Go plan names the same URL, destination and digest. The shell's
// orphan precheck refuses a digest whose path is not in MODEL_FILES, so a
// source-keyed digest map would abort the download instead of verifying it.
func TestStagingDownloadConfig_DestinationRenames(t *testing.T) {
	o := newGatedOrigin(t, map[string][]byte{
		"UD-IQ4_XS/model-00001.gguf": []byte("shard"),
		"mmproj-BF16.gguf":           []byte("projector"),
	})
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"UD-IQ4_XS/model-00001.gguf", "mmproj-BF16.gguf"})
	model.Spec.Mmproj = "mmproj-BF16.gguf"
	model.Spec.FileDestinations = map[string]inferencev1alpha1.CacheDestPath{
		"mmproj-BF16.gguf": "UD-IQ4_XS/mmproj-BF16.gguf",
	}
	const digest = "db3ccef727493272bd338ca87a3e186caaf5fe442118de1c561f7e07ac15a70e"
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"mmproj-BF16.gguf": inferencev1alpha1.SHA256Digest(digest),
	}
	staging, err := modelStagingPlan(model)
	if err != nil || staging == nil {
		t.Fatalf("modelStagingPlan: %v (plan %v)", err, staging)
	}
	base := stagingRepoBase(model.Spec.Source, "")
	// The production join: the base never keeps its trailing slash, and a
	// fetched path is appended to it with exactly one "/".
	join := func(p string) string { return strings.TrimRight(base, "/") + "/" + p }
	dir := t.TempDir()
	_, env := stagingDownloadConfig(model, staging, base, dir, "", true)
	values := map[string]string{}
	for _, e := range env {
		values[e.Name] = e.Value
	}

	if got, want := values["MODEL_FILES"], "UD-IQ4_XS/model-00001.gguf\nUD-IQ4_XS/mmproj-BF16.gguf"; got != want {
		t.Errorf("MODEL_FILES = %q, want %q", got, want)
	}
	// The digest stays keyed on the source path in the spec, and is looked up
	// by the destination it stages to.
	if got := values["MODEL_FILE_SHA256"]; !strings.Contains(got, digest+" UD-IQ4_XS/mmproj-BF16.gguf") {
		t.Errorf("MODEL_FILE_SHA256 = %q, want the digest under the destination", got)
	}
	// The manifest fetches the projector from its repo path and publishes it
	// at the destination; the shard keeps its own path on both sides.
	lines := strings.Split(strings.TrimRight(values["MODEL_DOWNLOADS"], "\n"), "\n")
	byDest := map[string][]string{}
	for _, line := range lines {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("MODEL_DOWNLOADS line %q is not dest, url, auth", line)
		}
		byDest[fields[0]] = fields
	}
	if got := byDest["UD-IQ4_XS/mmproj-BF16.gguf"]; len(got) != 3 ||
		got[1] != join("mmproj-BF16.gguf") || got[2] != "plain" {
		t.Errorf("the projector's manifest row = %v, want %q plain", got, join("mmproj-BF16.gguf"))
	}
	if got := byDest["UD-IQ4_XS/model-00001.gguf"]; len(got) != 3 ||
		got[1] != join("UD-IQ4_XS/model-00001.gguf") {
		t.Errorf("the shard's manifest row = %v, want its own path %q", got, join("UD-IQ4_XS/model-00001.gguf"))
	}

	// The Go plan names the same URL, destination and digest.
	plan := goMultiFilePlan(model, staging, base, dir, true, false, "", "")
	got := map[string]modelfetch.FileSpec{}
	for _, f := range plan.Files {
		got[f.Path] = f
	}
	// The shard keeps the single-source contract: no URL of its own, the
	// engine joins the base source at fetch time (fetcher.fileSource).
	shard := got["UD-IQ4_XS/model-00001.gguf"]
	if shard.URL != "" || shard.Auth != modelfetch.AuthPlain {
		t.Errorf("the shard spec = %+v, want no URL and plain auth", shard)
	}
	proj := got["UD-IQ4_XS/mmproj-BF16.gguf"]
	if proj.URL != join("mmproj-BF16.gguf") {
		t.Errorf("the projector URL = %q, want it fetched from the repo path %q", proj.URL, join("mmproj-BF16.gguf"))
	}
	if proj.SHA256 != digest {
		t.Errorf("the projector digest = %q, want %q: a renamed file keeps its pinned digest", proj.SHA256, digest)
	}
	if _, ok := got["mmproj-BF16.gguf"]; ok {
		t.Errorf("the plan still names the projector at its repo path")
	}
}

// TestStagingDownloadConfig_S3BaseWithRenames pins the S3 shape of a
// spec.fileDestinations rename (#2654): a rename onto an s3:// base makes
// the set mixed, so every file carries its own s3:// URL on both the shell
// manifest and the Go plan — the renamed one fetched from its repo path —
// with S3 auth. Nothing in admission rejects an s3:// source with
// destinations, so this shape is reachable.
func TestStagingDownloadConfig_S3BaseWithRenames(t *testing.T) {
	model := newMultiModel("s3://bucket/models/repo", []string{"UD-IQ4_XS/model-00001.gguf", "mmproj-BF16.gguf"})
	model.Spec.Mmproj = "mmproj-BF16.gguf"
	model.Spec.FileDestinations = map[string]inferencev1alpha1.CacheDestPath{
		"mmproj-BF16.gguf": "UD-IQ4_XS/mmproj-BF16.gguf",
	}
	staging, err := modelStagingPlan(model)
	if err != nil || staging == nil {
		t.Fatalf("modelStagingPlan: %v (plan %v)", err, staging)
	}
	base := stagingRepoBase(model.Spec.Source, "")
	dir := t.TempDir()
	_, env := stagingDownloadConfig(model, staging, base, dir, "", true)
	values := map[string]string{}
	for _, e := range env {
		values[e.Name] = e.Value
	}

	// The manifest fetches the projector from its repo path under the S3
	// prefix with s3 auth, and publishes it at the destination.
	byDest := map[string][]string{}
	for _, line := range strings.Split(strings.TrimRight(values["MODEL_DOWNLOADS"], "\n"), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("MODEL_DOWNLOADS line %q is not dest, url, auth", line)
		}
		byDest[fields[0]] = fields
	}
	if got := byDest["UD-IQ4_XS/mmproj-BF16.gguf"]; len(got) != 3 ||
		got[1] != "s3://bucket/models/repo/mmproj-BF16.gguf" || got[2] != "s3" {
		t.Errorf("the projector's manifest row = %v, want [s3://bucket/models/repo/mmproj-BF16.gguf s3]", got)
	}

	// The Go plan names the same URLs with S3 auth: a mixed set keeps the
	// HTTP source kind and hands every file its own s3:// object.
	plan := goMultiFilePlan(model, staging, base, dir, true, false, "", "")
	if plan.SourceKind != modelfetch.SourceKindHTTP {
		t.Errorf("SourceKind = %q, want HTTP for a mixed set", plan.SourceKind)
	}
	got := map[string]modelfetch.FileSpec{}
	for _, f := range plan.Files {
		got[f.Path] = f
	}
	proj := got["UD-IQ4_XS/mmproj-BF16.gguf"]
	if proj.Auth != modelfetch.AuthS3 || proj.URL != "s3://bucket/models/repo/mmproj-BF16.gguf" {
		t.Errorf("the projector spec = %+v, want s3 auth at s3://bucket/models/repo/mmproj-BF16.gguf", proj)
	}
	shard := got["UD-IQ4_XS/model-00001.gguf"]
	if shard.Auth != modelfetch.AuthS3 || shard.URL != "s3://bucket/models/repo/UD-IQ4_XS/model-00001.gguf" {
		t.Errorf("the shard spec = %+v, want s3 auth at its own repo path", shard)
	}
}

func TestFetchParity_MultiFileSerialAndMixedSources(t *testing.T) {
	// serial: runGoMulti and runGoPlan set the process environment the Go engine reads (setMultiEnv), and Go refuses t.Setenv in a parallel test.
	requireLinuxShell(t)

	t.Run("a cold serial run publishes every file and its size record", caseAColdSerialRunPublishesEveryFileAndItsSizeRecord)

	t.Run("a warm cache makes no request and backfills a missing record", caseAWarmCacheMakesNoRequestAndBackfillsAMissingRecord)

	t.Run("a stale size record re-downloads", caseAStaleSizeRecordReDownloads)

	t.Run("a post-loop sweep removes a dropped file's partial", caseAPostLoopSweepRemovesADroppedFileSPartial)

	t.Run("a truncated transfer fails and keeps the partial", caseATruncatedTransferFailsAndKeepsThePartial)

	t.Run("mixed sources carry each file's own auth", caseMixedSourcesCarryEachFileSOwnAuth)

	t.Run("fileDestinations stage a renamed file beside the shards", caseFileDestinationsStageRenamedFilesBesideTheShards)
}

// authOrigin is an origin that records the Authorization header and can serve
// any basename it was given.
type authOrigin struct {
	srv     *httptest.Server
	files   map[string][]byte
	require string
	mu      sync.Mutex
	bearer  int
	signed  int
}

// authCounts is one origin's request tally, read between runs so each side is
// judged on its own requests.
type authCounts struct {
	bearer int
	signed int
}

func newAuthOrigin(t *testing.T, files map[string][]byte, require string) *authOrigin {
	t.Helper()
	o := &authOrigin{files: files, require: require}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		o.mu.Lock()
		if strings.Contains(auth, "Bearer ") {
			o.bearer++
		}
		if strings.HasPrefix(auth, "AWS4-HMAC-SHA256") {
			o.signed++
		}
		o.mu.Unlock()
		if o.require == "bearer" && !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		if o.require == "sigv4" && !strings.HasPrefix(auth, "AWS4-HMAC-SHA256") {
			http.Error(w, "missing signature", http.StatusForbidden)
			return
		}
		body, ok := o.files[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *authOrigin) counts() authCounts {
	o.mu.Lock()
	defer o.mu.Unlock()
	return authCounts{bearer: o.bearer, signed: o.signed}
}

// eachPoolSide runs the same pool case once through the generated shell and
// once through the Go engine, each against its own gated origin and cache dir,
// and lets check drive and assert. The two sides never share an origin, so a
// gate released for one cannot free the other.
func eachPoolSide(
	t *testing.T, files map[string][]byte, model func(base string) *inferencev1alpha1.Model,
	conc int32, capSize string, extra map[string]string,
	check func(t *testing.T, o *gatedOrigin, dir string, run *asyncRun),
) {
	t.Helper()
	for _, side := range []string{"shell", "go"} {
		t.Run(side, func(t *testing.T) {
			o := newGatedOrigin(t, files)
			m := model(o.srv.URL)
			m.Spec.DownloadConcurrency = conc
			m.Spec.DownloadMaxInFlightSize = capSize
			fx := multiFixture{model: m, useCache: true}
			dir := t.TempDir()
			var run *asyncRun
			if side == "shell" {
				run = startShellMulti(t, fx, dir, extra)
			} else {
				run = startGoMulti(t, fx, dir, hostFS(), extra)
			}
			check(t, o, dir, run)
		})
	}
}

func filesModel(names ...string) func(string) *inferencev1alpha1.Model {
	return func(base string) *inferencev1alpha1.Model { return newMultiModel(base, names) }
}

// sizedFixture builds one origin body per file at a chosen size, so a case can
// separate list-order admission from the byte cap.
func sizedFixture(sizes map[string]int) map[string][]byte {
	out := make(map[string][]byte, len(sizes))
	for name, n := range sizes {
		if n == 0 {
			continue
		}
		out[name] = bytes.Repeat([]byte("x"), n)
	}
	return out
}

func TestFetchParity_MultiFileConcurrentAndByteCap(t *testing.T) {
	// serial: runGoMulti and runGoPlan set the process environment the Go engine reads (setMultiEnv), and Go refuses t.Setenv in a parallel test.
	requireLinuxShell(t)

	t.Run("stages up to the concurrency at once", caseStagesUpToTheConcurrencyAtOnce)

	t.Run("the cap holds the head of the line back", caseTheCapHoldsTheHeadOfTheLineBack)

	t.Run("a file larger than the cap runs alone", caseAFileLargerThanTheCapRunsAlone)

	t.Run("a warm file over the cap starts alone", caseAWarmFileOverTheCapStartsAlone)

	t.Run("no cap means no sizing probe", caseNoCapMeansNoSizingProbe)

	t.Run("a stalled sizing probe gives up at MODEL_SIZE_PROBE_TIMEOUT", caseAStalledSizingProbeGivesUpAtModelSizeProbeTimeout)

	t.Run("progress lines name the file and the count", caseProgressLinesNameTheFileAndTheCount)

	t.Run("a failure stops dispatch and keeps the in-flight file", caseAFailureStopsDispatchAndKeepsTheInFlightFile)
}

func TestFetchParity_MultiFileSHA256AndOnChange(t *testing.T) {
	// serial: runGoMulti and runGoPlan set the process environment the Go engine reads (setMultiEnv), and Go refuses t.Setenv in a parallel test.
	requireLinuxShell(t)

	t.Run("a pinned subset stamps only its file and logs in the pool", caseAPinnedSubsetStampsOnlyItsFileAndLogsInThePool)

	t.Run("a stamp hit skips re-hashing", caseAStampHitSkipsReHashing)

	t.Run("a mismatch records the marker and the digest diagnosis", caseAMismatchRecordsTheMarkerAndTheDigestDiagnosis)

	t.Run("an uppercase digest stages lowercased", caseAnUppercaseDigestStagesLowercased)

	t.Run("OnChange revalidates, replaces, and keeps", caseOnchangeRevalidatesReplacesAndKeeps)

	t.Run("a FUSE serving pod keeps on change and refuses cold", caseAFuseServingPodKeepsOnChangeAndRefusesCold)

	t.Run("OnChange creates a nested file's directory on a cold cache", caseOnchangeNestedColdCache)

	t.Run("a prefetch stager stages on a FUSE cache", caseAPrefetchStagerStagesOnAFuseCache)

	t.Run("a rejection marker keeps a pinned cached copy", caseARejectionMarkerKeepsAPinnedCachedCopy)

	t.Run("a rejection marker without a matching copy fails before any transfer", caseARejectionMarkerWithoutACopyFails)
}

// runGoPlan runs one hand-built plan, for the modes that have no Model fixture.
func runGoPlan(t *testing.T, plan modelfetch.Plan, fs modelfetch.CacheFS) fetchResult {
	t.Helper()
	setMultiEnv(t, nil)
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	var stdout, stderr bytes.Buffer
	err = modelfetch.Run(context.Background(), []string{"--plan", string(data)},
		modelfetch.WithWriters(&stdout, &stderr), modelfetch.WithCacheFS(fs))
	return fetchResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// runShellScript runs one generated command with an explicit environment.
func runShellScript(t *testing.T, script string, env []string) fetchResult {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return fetchResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

func TestFetchParity_VerifyPVCAndPrefetch(t *testing.T) {
	// serial: runGoMulti and runGoPlan set the process environment the Go engine reads (setMultiEnv), and Go refuses t.Setenv in a parallel test.
	requireLinuxShell(t)

	t.Run("pvc:// verify", casePvcVerify)

	t.Run("prefetch verify", casePrefetchVerify)
}

// setupPrefetchVerifierDir builds the cache dir one level under its mount, the
// layout the controller produces.
func setupPrefetchVerifierDir(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cache-key")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestFetchParity_HelperModes(t *testing.T) {
	// serial: runGoMulti and runGoPlan set the process environment the Go engine reads (setMultiEnv), and Go refuses t.Setenv in a parallel test.
	requireLinuxShell(t)

	t.Run("done prints the prefetch success line", func(t *testing.T) {
		shell := runShellScript(t, "echo prefetch complete", nil)
		jar := runGoPlan(t, modelfetch.Plan{Mode: modelfetch.ModeDone}, hostFS())
		if shell.failed() || jar.failed() {
			t.Fatalf("done failed: shell %v, go %v", shell.err, jar.err)
		}
		if shell.stdout != jar.stdout {
			t.Errorf("stdout differs: shell %q, go %q", shell.stdout, jar.stdout)
		}
	})

	t.Run("fail prints the controller's message verbatim", func(t *testing.T) {
		message := "ERROR: InvalidFileSet - model spec.files/spec.mmproj configuration is invalid."
		shell := runShellScript(t, `echo "`+message+`"; exit 1`, nil)
		jar := runGoPlan(t, modelfetch.Plan{Mode: modelfetch.ModeFail, FailMessage: message}, hostFS())
		if !shell.failed() || !jar.failed() {
			t.Fatalf("fail must exit non-zero: shell %v, go %v", shell.err, jar.err)
		}
		// The generated fail-closed container echoes to stdout; the Go mode
		// writes the same line to stderr. The kubelet's termination message
		// carries both streams, so the operator reads the same text.
		if shell.stdout != jar.stderr {
			t.Errorf("the message differs: shell stdout %q, go stderr %q", shell.stdout, jar.stderr)
		}
		if strings.Contains(jar.stderr, "ERROR: ERROR:") {
			t.Errorf("go stderr doubled the prefix: %q", jar.stderr)
		}
	})

	t.Run("cache-prep's plan fields mirror the generated commands", func(t *testing.T) {
		grouped := cachePrepInitContainer("image", 7, 65532)
		if want := "chown 0:7 /models && chmod g+rwX /models"; grouped.Command[2] != want {
			t.Errorf("generated fsGroup prep = %q, want %q", grouped.Command[2], want)
		}
		owned := cachePrepInitContainer("image", 0, 65532)
		if want := "chown 65532:0 /models && chmod 770 /models"; owned.Command[2] != want {
			t.Errorf("generated uid prep = %q, want %q", owned.Command[2], want)
		}
	})
}

func caseAMatchingArtifactVerifies(t *testing.T) {
	body := []byte("pre-staged-weights")
	digest := digestOf(body)
	path := seedPVCFile(t, body)
	shell := runShellScript(t, buildPVCVerifyCommand(),
		[]string{"MODEL_PATH=" + path, "MODEL_SHA256=" + digest})
	jar := runGoPlan(t, pvcVerifyPlan(path, digest), hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("verify failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Model verified against spec.sha256")
}

func caseAMissingArtifactFails(t *testing.T) {
	digest := digestOf([]byte("pre-staged-weights"))
	path := filepath.Join(t.TempDir(), "absent.gguf")
	shell := runShellScript(t, buildPVCVerifyCommand(),
		[]string{"MODEL_PATH=" + path, "MODEL_SHA256=" + digest})
	jar := runGoPlan(t, pvcVerifyPlan(path, digest), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a missing artifact must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, out := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(out, "does not exist on the mounted volume") {
			t.Errorf("%s: stderr %q, want the missing-path line", name, out)
		}
	}
}

func caseADirectoryFails(t *testing.T) {
	digest := digestOf([]byte("pre-staged-weights"))
	dir := t.TempDir()
	shell := runShellScript(t, buildPVCVerifyCommand(),
		[]string{"MODEL_PATH=" + dir, "MODEL_SHA256=" + digest})
	jar := runGoPlan(t, pvcVerifyPlan(dir, digest), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a directory must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, out := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(out, "is a directory, not a file") {
			t.Errorf("%s: stderr %q, want the directory line", name, out)
		}
	}
}

func caseAMismatchIsDiagnosed(t *testing.T) {
	digest := digestOf([]byte("pre-staged-weights"))
	path := seedPVCFile(t, []byte("other bytes"))
	shell := runShellScript(t, buildPVCVerifyCommand(),
		[]string{"MODEL_PATH=" + path, "MODEL_SHA256=" + digest})
	jar := runGoPlan(t, pvcVerifyPlan(path, digest), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a mismatch must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelPVCDigestMismatch {
			t.Errorf("%s: reason = %q (found %v), want %q", name, failure.reason, ok,
				ReasonModelPVCDigestMismatch)
		}
	}
}

func caseAnUnreadableArtifactNamesTheRunningUid(t *testing.T) {
	body := []byte("pre-staged-weights")
	digest := digestOf(body)
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0000 file")
	}
	path := seedPVCFile(t, body)
	//nolint:gosec // G302: a mode-000 file is the fixture
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	shell := runShellScript(t, buildPVCVerifyCommand(),
		[]string{"MODEL_PATH=" + path, "MODEL_SHA256=" + digest})
	jar := runGoPlan(t, pvcVerifyPlan(path, digest), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("an unreadable artifact must fail: shell %v, go %v", shell.err, jar.err)
	}
	if !strings.Contains(shell.stderr, "uid 101") {
		t.Errorf("shell stderr = %q, want the init image's literal uid", shell.stderr)
	}
	want := fmt.Sprintf("uid %d", os.Geteuid())
	if !strings.Contains(jar.stderr, want) {
		t.Errorf("go stderr = %q, want it to name %q", jar.stderr, want)
	}
	for name, out := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(out, "is not readable by the init container user") {
			t.Errorf("%s: stderr %q, want the unreadable line", name, out)
		}
	}
}

func casePvcVerify(t *testing.T) {
	t.Run("a matching artifact verifies", caseAMatchingArtifactVerifies)

	t.Run("a missing artifact fails", caseAMissingArtifactFails)

	t.Run("a directory fails", caseADirectoryFails)

	t.Run("a mismatch is diagnosed", caseAMismatchIsDiagnosed)

	t.Run("an unreadable artifact names the running uid", caseAnUnreadableArtifactNamesTheRunningUid)
}

func caseEveryStagedFilePresent(t *testing.T) {
	dir := setupPrefetchVerifierDir(t, map[string][]byte{
		"a.bin": []byte("primary"), "shards/b.bin": []byte("shard"),
	})
	files := []string{"a.bin", "shards/b.bin"}
	shell := runShellScript(t, buildPrefetchVerifyCommand(false),
		prefetchShellEnv(dir, files, "", ""))
	jar := runGoPlan(t, prefetchVerifyPlan(dir, files, ""), hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("verify failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Prefetched model files present under "+dir)
}

func caseAMissingFileIsDiagnosed(t *testing.T) {
	dir := setupPrefetchVerifierDir(t, map[string][]byte{"a.bin": []byte("primary")})
	files := []string{"a.bin", "absent.bin"}
	shell := runShellScript(t, buildPrefetchVerifyCommand(false),
		prefetchShellEnv(dir, files, "", ""))
	jar := runGoPlan(t, prefetchVerifyPlan(dir, files, ""), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a missing file must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonPrefetchedFilesMissing {
			t.Errorf("%s: reason = %q (found %v), want %q", name, failure.reason, ok,
				ReasonPrefetchedFilesMissing)
		}
	}
}

func caseAnUnsearchableDirectoryIsUnreadableNotMissing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches a mode-0000 directory")
	}
	dir := setupPrefetchVerifierDir(t, map[string][]byte{"shards/b.bin": []byte("shard")})
	blocked := filepath.Join(dir, "shards")
	//nolint:gosec // G302: a mode-000 directory is the fixture
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // G302: restoring the fixture's mode so the temp dir can be removed
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
	files := []string{"shards/b.bin"}
	shell := runShellScript(t, buildPrefetchVerifyCommand(false),
		prefetchShellEnv(dir, files, "", ""))
	jar := runGoPlan(t, prefetchVerifyPlan(dir, files, ""), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("an unreadable file must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonPrefetchedFilesUnreadable {
			t.Errorf("%s: reason = %q (found %v), want %q", name, failure.reason, ok,
				ReasonPrefetchedFilesUnreadable)
		}
		if !strings.Contains(msg, blocked) {
			t.Errorf("%s: stderr %q, want the blocking path %s", name, msg, blocked)
		}
	}
}

func caseAPinnedPrimaryVerifiesAndAMismatchFails(t *testing.T) {
	body := []byte("pre-staged-weights")
	digest := digestOf(body)
	dir := setupPrefetchVerifierDir(t, map[string][]byte{"a.bin": body})
	path := filepath.Join(dir, "a.bin")
	files := []string{"a.bin"}
	shell := runShellScript(t, buildPrefetchVerifyCommand(true),
		prefetchShellEnv(dir, files, path, digest))
	jar := runGoPlan(t, prefetchVerifyPlan(dir, files, digest), hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("verify failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Prefetched model verified against spec.sha256")

	wrong := digestOf([]byte("other"))
	shell = runShellScript(t, buildPrefetchVerifyCommand(true),
		prefetchShellEnv(dir, files, path, wrong))
	jar = runGoPlan(t, prefetchVerifyPlan(dir, files, wrong), hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a wrong pin must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(msg, "SHA256 mismatch for the prefetched") {
			t.Errorf("%s: stderr %q, want the prefetched mismatch line", name, msg)
		}
	}
}

func casePrefetchVerify(t *testing.T) {
	t.Run("every staged file present", caseEveryStagedFilePresent)

	t.Run("a missing file is diagnosed", caseAMissingFileIsDiagnosed)

	t.Run("an unsearchable directory is unreadable, not missing", caseAnUnsearchableDirectoryIsUnreadableNotMissing)

	t.Run("a pinned primary verifies and a mismatch fails", caseAPinnedPrimaryVerifiesAndAMismatchFails)
}

func caseAPinnedSubsetStampsOnlyItsFileAndLogsInThePool(t *testing.T) {
	files := concurrencyFixture("a.bin", "b.bin")
	o := newGatedOrigin(t, files)
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"a.bin", "b.bin"})
	model.Spec.DownloadConcurrency = 2
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"b.bin": inferencev1alpha1.SHA256Digest(digestOf(files["b.bin"])),
	}
	fx := multiFixture{model: model, useCache: true}
	shell, jar := parityMulti(t, fx, hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("the pinned run failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "against spec.fileSha256 (expected", "SHA256 OK for", "Published ")
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if _, err := os.Stat(filepath.Join(dir, "a.bin.sha256")); !os.IsNotExist(err) {
			t.Errorf("%s stamped an unpinned file (err %v)", name, err)
		}
		stamp, err := os.ReadFile(filepath.Join(dir, "b.bin.sha256"))
		if err != nil || !strings.HasPrefix(string(stamp), digestOf(files["b.bin"])+" ") {
			t.Errorf("%s: b.bin stamp = %q (err %v)", name, stamp, err)
		}
	}
}

func caseAStampHitSkipsReHashing(t *testing.T) {
	files := map[string][]byte{"b.bin": []byte("pinned-bytes")}
	o := newGatedOrigin(t, files)
	digest := digestOf(files["b.bin"])
	model := newMultiModel(o.srv.URL, []string{"b.bin"})
	model.Spec.DownloadConcurrency = 2
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"b.bin": inferencev1alpha1.SHA256Digest(digest),
	}
	fx := multiFixture{model: model, useCache: true}
	seed := func() string {
		dir := t.TempDir()
		path := filepath.Join(dir, "b.bin")
		if err := os.WriteFile(path, files["b.bin"], 0o644); err != nil {
			t.Fatal(err)
		}
		writeStampFor(t, dir, "b.bin", digest)
		if err := os.WriteFile(path+".llmkube-size",
			[]byte(strconv.Itoa(len(files["b.bin"]))), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shellDir, goDir := seed(), seed()
	shell := runShellMulti(t, fx, shellDir, nil, "")
	jar := runGoMulti(t, fx, goDir, hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a stamp hit failed: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shellDir, "go": goDir} {
		var out string
		if name == "shell" {
			out = shell.stdout
		} else {
			out = jar.stdout
		}
		want := "skipped re-hashing): " + filepath.Join(dir, "b.bin")
		if !strings.Contains(out, want) {
			t.Errorf("%s: stdout %q, want %q", name, out, want)
		}
	}
}

func caseAMismatchRecordsTheMarkerAndTheDigestDiagnosis(t *testing.T) {
	body := []byte("served-bytes")
	o := newGatedOrigin(t, map[string][]byte{"a.bin": body})
	o.releaseAll()
	wrong := digestOf([]byte("other bytes"))
	model := newMultiModel(o.srv.URL, []string{"a.bin"})
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"a.bin": inferencev1alpha1.SHA256Digest(wrong),
	}
	fx := multiFixture{model: model, useCache: true}
	shell, jar := parityMulti(t, fx, hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a wrong pin must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if _, err := os.Stat(filepath.Join(dir, "a.bin."+wrong+".sha256-rejected")); err != nil {
			t.Errorf("%s: marker missing: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "a.bin")); !os.IsNotExist(err) {
			t.Errorf("%s: a rejected file was published (err %v)", name, err)
		}
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelFileDigestMismatch {
			t.Errorf("%s: reason = %q (found %v), want %q", name, failure.reason, ok, ReasonModelFileDigestMismatch)
		}
	}
}

func caseAnUppercaseDigestStagesLowercased(t *testing.T) {
	body := []byte("pinned-bytes")
	o := newGatedOrigin(t, map[string][]byte{"a.bin": body})
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"a.bin"})
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"a.bin": inferencev1alpha1.SHA256Digest(strings.ToUpper(digestOf(body))),
	}
	fx := multiFixture{model: model, useCache: true}
	shell, jar := parityMulti(t, fx, hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("an uppercase pin must stage: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		stamp, err := os.ReadFile(filepath.Join(dir, "a.bin.sha256"))
		if err != nil || !strings.HasPrefix(string(stamp), digestOf(body)+" ") {
			t.Errorf("%s: stamp = %q (err %v), want the lowercase digest", name, stamp, err)
		}
	}
}

func caseOnchangeRevalidatesReplacesAndKeeps(t *testing.T) {
	o := newRangeOrigin(t, true)
	model := newMultiModel(o.srv.URL, []string{"model.gguf"})
	model.Spec.RefreshPolicy = RefreshPolicyOnChange
	fx := multiFixture{model: model, useCache: true}
	cached := map[string][]byte{"model.gguf": o.content()}
	seed := func(seed map[string][]byte) string {
		dir := t.TempDir()
		for name, body := range seed {
			if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	shellDir, goDir := seed(cached), seed(cached)
	shell := runShellMulti(t, fx, shellDir, nil, "")
	jar := runGoMulti(t, fx, goDir, hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("an unchanged origin failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Model artifact model.gguf revalidated (unchanged, skipped download)")
	if o.fullFromZero.Load() != 0 {
		t.Errorf("%d full transfers; an unchanged origin must skip the body", o.fullFromZero.Load())
	}

	o.version.Store("B")
	shell = runShellMulti(t, fx, shellDir, nil, "")
	jar = runGoMulti(t, fx, goDir, hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a changed origin failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Model artifact model.gguf revalidated (downloaded)")
	assertSameTree(t, shell, jar)

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/model.gguf"
	dead.Close()
	offline := multiFixture{model: func() *inferencev1alpha1.Model {
		m := newMultiModel(deadURL, []string{"model.gguf"})
		m.Spec.RefreshPolicy = RefreshPolicyOnChange
		return m
	}(), useCache: true}
	shell = runShellMulti(t, offline, seed(cached), nil, "")
	jar = runGoMulti(t, offline, seed(cached), hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("an unreachable origin must keep the cache: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Revalidation unreachable for model.gguf; kept cached copy")
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if _, ok := matchModelTransferFailure(msg); !ok {
			t.Errorf("%s: stderr %q carries no diagnosis; the cause must survive the kept copy", name, msg)
		}
	}
	assertSameTree(t, shell, jar)
}

func caseAFuseServingPodKeepsOnChangeAndRefusesCold(t *testing.T) {
	o := newRangeOrigin(t, true)
	model := newMultiModel(o.srv.URL, []string{"model.gguf"})
	model.Spec.RefreshPolicy = RefreshPolicyOnChange
	fx := multiFixture{model: model, useCache: true}

	o.version.Store("B")
	seed := func() string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "model.gguf"),
			bytes.Repeat([]byte("A"), contentALen), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shell := runShellMulti(t, fx, seed(), nil, fuseShellPath(t))
	jar := runGoMulti(t, fx, seed(), fuseFS{}, nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a serving pod must keep its copy: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "a serving pod does not stage on a FUSE cache, so it kept the cached copy")
	assertSameTree(t, shell, jar)

	cold := multiFixture{model: func() *inferencev1alpha1.Model {
		m := newMultiModel(o.srv.URL, []string{"model.gguf"})
		return m
	}(), useCache: true}
	shell = runShellMulti(t, cold, t.TempDir(), nil, fuseShellPath(t))
	jar = runGoMulti(t, cold, t.TempDir(), fuseFS{}, nil)
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a cold FUSE serving pod must refuse: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		failure, ok := matchModelTransferFailure(msg)
		if !ok || failure.reason != ReasonModelCacheLockUnsupported {
			t.Errorf("%s: reason = %q (found %v), want the lock refusal", name, failure.reason, ok)
		}
		if failure.remedy != cacheLockRemedyPrefetch {
			t.Errorf("%s: remedy = %q", name, failure.remedy)
		}
	}

	// A nested spec.files entry is named by its full relative path in the
	// refusal, not its basename, so the message points at the staged path.
	nested := multiFixture{model: func() *inferencev1alpha1.Model {
		m := newMultiModel(o.srv.URL, []string{"shards/model.gguf"})
		return m
	}(), useCache: true}
	shell = runShellMulti(t, nested, t.TempDir(), nil, fuseShellPath(t))
	jar = runGoMulti(t, nested, t.TempDir(), fuseFS{}, nil)
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a cold nested FUSE serving pod must refuse: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(msg, "for staging shards/model.gguf") {
			t.Errorf("%s: stderr %q, want the refusal to name the full relative path", name, msg)
		}
	}
}

func caseOnchangeNestedColdCache(t *testing.T) {
	// gatedOrigin serves by basename; the cache path is the nested spec path.
	files := map[string][]byte{"a.bin": []byte("nested-weights")}
	o := newGatedOrigin(t, files)
	o.releaseAll()
	s3Extra := map[string]string{
		"AWS_ENDPOINT_URL":      o.srv.URL,
		"AWS_REGION":            "us-east-1",
		"AWS_ACCESS_KEY_ID":     "AKIAEXAMPLE0000000",
		"AWS_SECRET_ACCESS_KEY": "secretaccesskeyvalue0000000000000",
	}
	for _, tc := range []struct {
		name   string
		source string
		conc   int32
	}{
		{"http serial", o.srv.URL, 1},
		{"http pool", o.srv.URL, 2},
		{"s3 pool", "s3://bucket", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMultiModel(tc.source, []string{"shards/a.bin"})
			m.Spec.RefreshPolicy = RefreshPolicyOnChange
			m.Spec.DownloadConcurrency = tc.conc
			fx := multiFixture{model: m, useCache: true}
			var extra map[string]string
			if strings.HasPrefix(tc.source, "s3://") {
				extra = s3Extra
			}
			shell := runShellMulti(t, fx, t.TempDir(), extra, "")
			jar := runGoMulti(t, fx, t.TempDir(), hostFS(), extra)
			if shell.failed() || jar.failed() {
				t.Fatalf("a cold OnChange run must create the nested dir: shell %v, go %v\nshell stderr:\n%s\ngo stderr:\n%s",
					shell.err, jar.err, shell.stderr, jar.stderr)
			}
			got, err := os.ReadFile(filepath.Join(jar.dir, "shards", "a.bin"))
			if err != nil || !bytes.Equal(got, files["a.bin"]) {
				t.Errorf("nested file not published (err %v)", err)
			}
			assertSameTree(t, shell, jar)
		})
	}
}

func caseAPrefetchStagerStagesOnAFuseCache(t *testing.T) {
	files := map[string][]byte{"model.gguf": []byte("cold-weights")}
	o := newGatedOrigin(t, files)
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"model.gguf"})
	fx := multiFixture{model: model, useCache: true, prefetch: true}
	shell := runShellMulti(t, fx, t.TempDir(), nil, fuseShellPath(t))
	jar := runGoMulti(t, fx, t.TempDir(), fuseFS{}, nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a prefetch stager must stage on FUSE: shell %v, go %v\nshell stderr:\n%s\ngo stderr:\n%s",
			shell.err, jar.err, shell.stderr, jar.stderr)
	}
	got, err := os.ReadFile(filepath.Join(jar.dir, "model.gguf"))
	if err != nil || !bytes.Equal(got, files["model.gguf"]) {
		t.Errorf("the stager did not publish model.gguf (err %v)", err)
	}
	assertSameTree(t, shell, jar)
}

func rejectableMutation(t *testing.T, o *gatedOrigin, files map[string][]byte) multiFixture {
	t.Helper()
	digest := digestOf(files["a.bin"])
	m := newMultiModel(o.srv.URL, []string{"a.bin"})
	m.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"a.bin": inferencev1alpha1.SHA256Digest(digest),
	}
	return multiFixture{model: m, useCache: true}
}

func caseARejectionMarkerKeepsAPinnedCachedCopy(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("pinned-bytes")}
	o := newGatedOrigin(t, files)
	o.releaseAll()
	fx := rejectableMutation(t, o, files)
	digest := digestOf(files["a.bin"])
	seed := func() string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), files["a.bin"], 0o644); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(dir, "a.bin."+digest+".sha256-rejected")
		if err := os.WriteFile(marker, []byte(digest), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shell := runShellMulti(t, fx, seed(), nil, "")
	jar := runGoMulti(t, fx, seed(), hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a pin-valid marker cache must be kept: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "kept the pinned cached copy")
	if got := o.requested("a.bin"); got != 0 {
		t.Errorf("a pin-valid cached copy under a marker made %d request(s)", got)
	}
	assertSameTree(t, shell, jar)
}

func caseARejectionMarkerWithoutACopyFails(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("pinned-bytes")}
	o := newGatedOrigin(t, files)
	o.releaseAll()
	fx := rejectableMutation(t, o, files)
	digest := digestOf(files["a.bin"])
	seed := func() string {
		dir := t.TempDir()
		marker := filepath.Join(dir, "a.bin."+digest+".sha256-rejected")
		if err := os.WriteFile(marker, []byte(digest), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shell := runShellMulti(t, fx, seed(), nil, "")
	jar := runGoMulti(t, fx, seed(), hostFS(), nil)
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a marker with no valid copy must fail before any transfer: shell %v, go %v", shell.err, jar.err)
	}
	for name, msg := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(msg, "spec.fileSha256 mismatch for a.bin") {
			t.Errorf("%s: stderr %q, want the mismatch line", name, msg)
		}
	}
	if got := o.requested("a.bin"); got != 0 {
		t.Errorf("the marker guard made %d request(s); it must fail before any transfer", got)
	}
}

func caseStagesUpToTheConcurrencyAtOnce(t *testing.T) {
	names := []string{"a.bin", "b.bin", "c.bin", "d.bin"}
	files := concurrencyFixture(names...)
	eachPoolSide(t, files, filesModel(names...), 3, "", nil,
		func(t *testing.T, o *gatedOrigin, dir string, run *asyncRun) {
			o.awaitInFlight(t, 3)
			for _, name := range names[:3] {
				o.awaitGet(t, name)
			}
			if n := o.requested("d.bin"); n != 0 {
				t.Errorf("d.bin started while three files were in flight (%d GETs)", n)
			}
			o.release("a.bin")
			if !o.eventually(t, func() bool { return o.requested("d.bin") > 0 }) {
				t.Fatalf("d.bin did not start after a worker freed:\n%s", run.output())
			}
			o.releaseAll()
			out, err := run.wait(t)
			if err != nil {
				t.Fatalf("the pool failed: %v\n%s", err, out)
			}
			if got := o.maxInFlight(); got != 3 {
				t.Errorf("max concurrent transfers = %d, want 3", got)
			}
			for name, want := range files {
				got, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s not published intact (err %v)", name, err)
				}
			}
		})
}

func caseTheCapHoldsTheHeadOfTheLineBack(t *testing.T) {
	// Mixed sizes pin list order against a scan for any fitting file: b is
	// clamped to the whole cap, so only list order keeps the smaller c behind
	// it.
	names := []string{"a.bin", "b.bin", "c.bin"}
	files := sizedFixture(map[string]int{"a.bin": 10, "b.bin": 100, "c.bin": 10})
	eachPoolSide(t, files, filesModel(names...), 3, "20", nil,
		func(t *testing.T, o *gatedOrigin, dir string, run *asyncRun) {
			o.awaitGet(t, "a.bin")
			if n := o.requested("b.bin") + o.requested("c.bin"); n != 0 {
				t.Errorf("%d later file(s) started while a.bin held the cap", n)
			}
			o.release("a.bin")
			o.awaitGet(t, "b.bin")
			if n := o.requested("c.bin"); n != 0 {
				t.Errorf("c.bin passed a held-back b.bin; the pool must block the head of the line")
			}
			o.releaseAll()
			out, err := run.wait(t)
			if err != nil {
				t.Fatalf("the capped pool failed: %v\n%s", err, out)
			}
			if got := o.maxInFlight(); got != 1 {
				t.Errorf("max concurrent transfers = %d, want 1 under a one-file cap", got)
			}
			if got := strings.Count(out, "Waiting to start b.bin:"); got != 1 {
				t.Errorf("b.bin's wait line printed %d times, want once:\n%s", got, out)
			}
			if got := strings.Count(out, "Staging up to 3 files at once, up to 0 MiB in flight"); got != 1 {
				t.Errorf("the pool did not announce its cap:\n%s", out)
			}
		})
}

func caseAFileLargerThanTheCapRunsAlone(t *testing.T) {
	eachPoolSide(t, concurrencyFixture("a.bin", "b.bin"), filesModel("a.bin", "b.bin"), 2, "32Ki", nil,
		func(t *testing.T, o *gatedOrigin, dir string, run *asyncRun) {
			o.awaitGet(t, "a.bin")
			if n := o.requested("b.bin"); n != 0 {
				t.Errorf("b.bin started beside an oversized a.bin")
			}
			o.releaseAll()
			if _, err := run.wait(t); err != nil {
				t.Fatalf("the run failed: %v\n%s", err, run.output())
			}
			if got := o.maxInFlight(); got != 1 {
				t.Errorf("max concurrent transfers = %d, want 1", got)
			}
		})
}

// A warm file whose recorded size is over the cap is clamped to the cap and
// dispatched alone. Unclamped, the pool would wait for room that never frees.
func caseAWarmFileOverTheCapStartsAlone(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("warm-bytes")}
	model := newMultiModel("", []string{"a.bin"})
	fx := multiFixture{model: model, useCache: true}
	seed := func() string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), files["a.bin"], 0o644); err != nil {
			t.Fatal(err)
		}
		record := strconv.Itoa(len(files["a.bin"]))
		if err := os.WriteFile(filepath.Join(dir, "a.bin.llmkube-size"), []byte(record), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	for _, side := range []string{"shell", "go"} {
		t.Run(side, func(t *testing.T) {
			o := newGatedOrigin(t, files)
			o.releaseAll()
			m := fx.model.DeepCopy()
			m.Spec.Source = o.srv.URL
			m.Spec.DownloadConcurrency = 2
			m.Spec.DownloadMaxInFlightSize = "4"
			sideFixture := multiFixture{model: m, useCache: true}
			dir := seed()
			var result fetchResult
			if side == "shell" {
				result = runShellMulti(t, sideFixture, dir, nil, "")
			} else {
				result = runGoMulti(t, sideFixture, dir, hostFS(), nil)
			}
			if result.failed() {
				t.Fatalf("the warm capped run failed: %v\n%s", result.err, result.stderr)
			}
			if got := o.requested("a.bin"); got != 0 {
				t.Errorf("a warm file under the cap made %d request(s)", got)
			}
			if !strings.Contains(result.stdout, "already cached, skipping download") {
				t.Errorf("stdout %q, want the cache-hit line", result.stdout)
			}
			if strings.Contains(result.stdout, "Waiting to start") {
				t.Errorf("the file waited for room instead of starting alone:\n%s", result.stdout)
			}
		})
	}
}

func caseNoCapMeansNoSizingProbe(t *testing.T) {
	eachPoolSide(t, concurrencyFixture("a.bin", "b.bin"), filesModel("a.bin", "b.bin"), 2, "", nil,
		func(t *testing.T, o *gatedOrigin, dir string, run *asyncRun) {
			o.releaseAll()
			if _, err := run.wait(t); err != nil {
				t.Fatalf("the run failed: %v\n%s", err, run.output())
			}
			for _, name := range []string{"a.bin", "b.bin"} {
				if got := o.probed(name); got != 1 {
					t.Errorf("%s saw %d HEADs; without a cap only the resume probe runs", name, got)
				}
			}
		})
}

func caseAStalledSizingProbeGivesUpAtModelSizeProbeTimeout(t *testing.T) {
	files := concurrencyFixture("a.bin", "stalled.bin")
	extra := map[string]string{"MODEL_SIZE_PROBE_TIMEOUT": "1"}
	for _, side := range []string{"shell", "go"} {
		t.Run(side, func(t *testing.T) {
			o := newGatedOrigin(t, files)
			// Set before the server handles anything, so the handler reads it
			// without a race, and a run that misses the stall cannot pass.
			o.stallFirstHead["stalled.bin"] = true
			m := newMultiModel(o.srv.URL, []string{"a.bin", "stalled.bin"})
			m.Spec.DownloadConcurrency = 2
			m.Spec.DownloadMaxInFlightSize = "64Ki"
			fx := multiFixture{model: m, useCache: true}
			dir := t.TempDir()
			start := time.Now()
			var run *asyncRun
			if side == "shell" {
				run = startShellMulti(t, fx, dir, extra)
			} else {
				run = startGoMulti(t, fx, dir, hostFS(), extra)
			}
			o.releaseAll()
			out, err := run.wait(t)
			took := time.Since(start)
			if err != nil {
				t.Fatalf("the run failed: %v\n%s", err, out)
			}
			// The origin gives up on the stall by itself at 20s, so a probe
			// that ignored MODEL_SIZE_PROBE_TIMEOUT would take that long.
			if took > 10*time.Second {
				t.Errorf("the run took %s; the stalled sizing probe must give up at MODEL_SIZE_PROBE_TIMEOUT=1", took)
			}
			if got := o.maxInFlight(); got != 1 {
				t.Errorf("max concurrent transfers = %d; a probe that gave up counts the whole cap", got)
			}
		})
	}
}

func caseProgressLinesNameTheFileAndTheCount(t *testing.T) {
	eachPoolSide(t, concurrencyFixture("a.bin", "b.bin"), filesModel("a.bin", "b.bin"), 2, "",
		map[string]string{"PROGRESS_INTERVAL": "1"},
		func(t *testing.T, o *gatedOrigin, dir string, run *asyncRun) {
			o.awaitInFlight(t, 2)
			run.awaitOutput(t, "MiB of a.bin (")
			run.awaitOutput(t, "(concurrency: 2)")
			o.releaseAll()
			out, err := run.wait(t)
			if err != nil {
				t.Fatalf("the run failed: %v\n%s", err, out)
			}
			reports := 0
			for _, line := range strings.Split(out, "\n") {
				if !strings.HasPrefix(line, "Downloaded ") {
					continue
				}
				reports++
				p, ok := downloadprogress.Parse(line)
				if !ok || (p.File != "a.bin" && p.File != "b.bin") || !p.HasTotal {
					t.Errorf("downloadprogress.Parse(%q) = %+v, %v", line, p, ok)
				}
			}
			if reports == 0 {
				t.Errorf("no progress report to parse:\n%s", out)
			}
		})
}

func caseAFailureStopsDispatchAndKeepsTheInFlightFile(t *testing.T) {
	files := concurrencyFixture("a.bin", "c.bin", "d.bin")
	for _, side := range []string{"shell", "go"} {
		t.Run(side, func(t *testing.T) {
			o := newGatedOrigin(t, files)
			m := newMultiModel(o.srv.URL, []string{"missing.bin", "a.bin", "c.bin", "d.bin"})
			m.Spec.DownloadConcurrency = 2
			// Pinning a.bin makes its worker log after missing.bin failed, so
			// the replay, not just the absence of later logs, must put the
			// failure last.
			m.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
				"a.bin": inferencev1alpha1.SHA256Digest(digestOf(files["a.bin"])),
			}
			fx := multiFixture{model: m, useCache: true}
			dir := t.TempDir()
			var run *asyncRun
			if side == "shell" {
				run = startShellMulti(t, fx, dir, nil)
			} else {
				run = startGoMulti(t, fx, dir, hostFS(), nil)
			}
			o.awaitGet(t, "a.bin")
			o.releaseAll()
			out, err := run.wait(t)
			if err == nil {
				t.Fatalf("the run must fail on missing.bin:\n%s", out)
			}
			if n := o.requested("c.bin") + o.requested("d.bin"); n != 0 {
				t.Errorf("%d file(s) dispatched after a worker failed", n)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "a.bin")); err != nil || !bytes.Equal(got, files["a.bin"]) {
				t.Errorf("a.bin, in flight when missing.bin failed, did not finish (err %v)", err)
			}
			if f, ok := matchModelTransferFailure(run.stderrText()); !ok || f.reason != ReasonModelSourceNotFound {
				t.Errorf("stderr does not classify as %s:\n%s", ReasonModelSourceNotFound, run.stderrText())
			}
			if !strings.Contains(out, "Published ") {
				t.Fatalf("a.bin did not log its publish:\n%s", out)
			}
			// A failed worker exits before flushing its own stderr, so this
			// text exists only because the pool replayed it at the join.
			if strings.TrimSpace(run.stderrText()) == "" {
				t.Errorf("the failed worker's stderr was never replayed:\n%s", out)
			}
		})
	}
}

func caseAColdSerialRunPublishesEveryFileAndItsSizeRecord(t *testing.T) {
	files := map[string][]byte{
		"a.bin": bytes.Repeat([]byte("a"), 3000),
		"b.bin": bytes.Repeat([]byte("b"), 4000),
	}
	o := newGatedOrigin(t, files)
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"shards/a.bin", "b.bin"})
	fx := multiFixture{model: model, useCache: true}
	shell, jar := parityMulti(t, fx, hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("cold run failed: shell %v, go %v", shell.err, jar.err)
	}
	requireLines(t, shell, jar, "Downloading model artifact shards/a.bin...",
		"Downloading model artifact b.bin...")
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		for rel, body := range map[string][]byte{"shards/a.bin": files["a.bin"], "b.bin": files["b.bin"]} {
			got, err := os.ReadFile(filepath.Join(dir, rel))
			if err != nil || !bytes.Equal(got, body) {
				t.Errorf("%s: %s is %d bytes (err %v), want %d", name, rel, len(got), err, len(body))
			}
			record, err := os.ReadFile(filepath.Join(dir, rel+".llmkube-size"))
			if err != nil || string(record) != strconv.Itoa(len(body)) {
				t.Errorf("%s: %s size record = %q (err %v), want %d", name, rel, record, err, len(body))
			}
		}
		if partials := allTempPartials(t, dir); len(partials) != 0 {
			t.Errorf("%s left partials %v", name, partials)
		}
	}
}

// caseFileDestinationsStageRenamedFilesBesideTheShards is the Strata layout
// from issue #2654: a GGUF repo whose shards live under a subdirectory and
// whose vision projector sits at the repo root. spec.fileDestinations stages
// the projector beside the shards, under the name the runtime scans for; the
// digest stays keyed on the source path. Both sides must fetch the projector
// from its repo path, publish it at the destination, and verify it there —
// the origin serves only repo paths, so a destination-path fetch 404s.
func caseFileDestinationsStageRenamedFilesBesideTheShards(t *testing.T) {
	files := map[string][]byte{
		"UD-IQ4_XS/model-00001-of-00002.gguf": bytes.Repeat([]byte("s1"), 2000),
		"UD-IQ4_XS/model-00002-of-00002.gguf": bytes.Repeat([]byte("s2"), 2000),
		"mmproj-BF16.gguf":                    bytes.Repeat([]byte("p"), 1000),
	}
	o := newStrictPathOrigin(t, files)
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{
		"UD-IQ4_XS/model-00001-of-00002.gguf",
		"UD-IQ4_XS/model-00002-of-00002.gguf",
		"mmproj-BF16.gguf",
	})
	model.Spec.Mmproj = "mmproj-BF16.gguf"
	model.Spec.FileDestinations = map[string]inferencev1alpha1.CacheDestPath{
		"mmproj-BF16.gguf": "UD-IQ4_XS/mmproj-BF16.gguf",
	}
	model.Spec.FileSHA256 = map[string]inferencev1alpha1.SHA256Digest{
		"mmproj-BF16.gguf": inferencev1alpha1.SHA256Digest(digestOf(files["mmproj-BF16.gguf"])),
	}
	fx := multiFixture{model: model, useCache: true}
	shell, jar := parityMulti(t, fx, hostFS())
	if shell.failed() || jar.failed() {
		t.Fatalf("the renamed run failed: shell %v, go %v", shell.err, jar.err)
	}
	// The serial command verifies and publishes silently by design (#1965):
	// the "SHA256 OK for" and "Published" log lines belong to the concurrent
	// pool command only. The destination stamp asserted below is the proof
	// that the renamed projector was hashed against its pin and published.
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		for rel, body := range map[string][]byte{
			"UD-IQ4_XS/model-00001-of-00002.gguf": files["UD-IQ4_XS/model-00001-of-00002.gguf"],
			"UD-IQ4_XS/model-00002-of-00002.gguf": files["UD-IQ4_XS/model-00002-of-00002.gguf"],
			"UD-IQ4_XS/mmproj-BF16.gguf":          files["mmproj-BF16.gguf"],
		} {
			got, err := os.ReadFile(filepath.Join(dir, rel))
			if err != nil || !bytes.Equal(got, body) {
				t.Errorf("%s: %s is %d bytes (err %v), want %d", name, rel, len(got), err, len(body))
			}
			record, err := os.ReadFile(filepath.Join(dir, rel+".llmkube-size"))
			if err != nil || string(record) != strconv.Itoa(len(body)) {
				t.Errorf("%s: %s size record = %q (err %v)", name, rel, record, err)
			}
		}
		// The projector stages beside the shards, not at the cache root: the
		// repo's own layout must not reappear next to the renamed one.
		if _, err := os.Stat(filepath.Join(dir, "mmproj-BF16.gguf")); !os.IsNotExist(err) {
			t.Errorf("%s: the projector also staged at the repo's root path (err %v)", name, err)
		}
		stamp, err := os.ReadFile(filepath.Join(dir, "UD-IQ4_XS/mmproj-BF16.gguf.sha256"))
		if err != nil || !strings.HasPrefix(string(stamp), string(model.Spec.FileSHA256["mmproj-BF16.gguf"])+" ") {
			t.Errorf("%s: the destination stamp = %q (err %v)", name, stamp, err)
		}
	}
}

func caseAWarmCacheMakesNoRequestAndBackfillsAMissingRecord(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("cached-weights")}
	o := newGatedOrigin(t, files)
	model := newMultiModel(o.srv.URL, []string{"a.bin"})
	fx := multiFixture{model: model, useCache: true}
	seed := func() string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), files["a.bin"], 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shell := runShellMulti(t, fx, seed(), nil, "")
	jar := runGoMulti(t, fx, seed(), hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("warm cache failed: shell %v, go %v", shell.err, jar.err)
	}
	if o.requested("a.bin") != 0 {
		t.Errorf("a warm cache made %d requests", o.requested("a.bin"))
	}
	requireLines(t, shell, jar, "Model artifact a.bin already cached, skipping download")
	for name, out := range map[string]string{"shell": shell.stderr, "go": jar.stderr} {
		if !strings.Contains(out, "no valid size record for a.bin") {
			t.Errorf("%s: stderr %q, want the missing-record warning", name, out)
		}
	}
	assertSameTree(t, shell, jar)
}

func caseAStaleSizeRecordReDownloads(t *testing.T) {
	files := map[string][]byte{"a.bin": []byte("fresh-bytes")}
	o := newGatedOrigin(t, files)
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"a.bin"})
	fx := multiFixture{model: model, useCache: true}
	seed := func() string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.bin.llmkube-size"), []byte("999"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shell := runShellMulti(t, fx, seed(), nil, "")
	jar := runGoMulti(t, fx, seed(), hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("a stale record must re-download: shell %v, go %v", shell.err, jar.err)
	}
	if got := o.requested("a.bin"); got != 2 {
		t.Errorf("the origin saw %d downloads, want one per side", got)
	}
	assertSameTree(t, shell, jar)
}

func caseAPostLoopSweepRemovesADroppedFileSPartial(t *testing.T) {
	o := newGatedOrigin(t, map[string][]byte{"a.bin": []byte("weights")})
	o.releaseAll()
	model := newMultiModel(o.srv.URL, []string{"a.bin"})
	fx := multiFixture{model: model, useCache: true}
	seed := func() string {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sub", "dropped.tmp"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	shell := runShellMulti(t, fx, seed(), nil, "")
	jar := runGoMulti(t, fx, seed(), hostFS(), nil)
	if shell.failed() || jar.failed() {
		t.Fatalf("the run failed: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		if _, err := os.Stat(filepath.Join(dir, "sub", "dropped.tmp")); !os.IsNotExist(err) {
			t.Errorf("%s: the post-loop sweep left the dropped partial (err %v)", name, err)
		}
	}
}

func caseATruncatedTransferFailsAndKeepsThePartial(t *testing.T) {
	body := bytes.Repeat([]byte("t"), 40000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body[:len(body)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	model := newMultiModel(srv.URL, []string{"a.bin"})
	fx := multiFixture{model: model, useCache: true}
	shell, jar := parityMulti(t, fx, hostFS())
	if !shell.failed() || !jar.failed() {
		t.Fatalf("a truncated transfer must fail: shell %v, go %v", shell.err, jar.err)
	}
	for name, dir := range map[string]string{"shell": shell.dir, "go": jar.dir} {
		partials := allTempPartials(t, dir)
		if len(partials) != 1 {
			t.Fatalf("%s: partials = %v, want the interrupted partial kept", name, partials)
		}
	}
}

func caseMixedSourcesCarryEachFileSOwnAuth(t *testing.T) {
	plain := newAuthOrigin(t, map[string][]byte{"a.bin": []byte("plain-weights")}, "")
	hf := newAuthOrigin(t, map[string][]byte{"b.bin": []byte("hf-weights")}, "bearer")
	s3 := newAuthOrigin(t, map[string][]byte{"c.bin": []byte("s3-weights")}, "sigv4")
	extra := map[string]string{
		"HF_TOKEN":              "hf_secret",
		"AWS_ENDPOINT_URL":      s3.srv.URL,
		"AWS_REGION":            "us-east-1",
		"AWS_ACCESS_KEY_ID":     "AKIAEXAMPLE0000000",
		"AWS_SECRET_ACCESS_KEY": "secretaccesskeyvalue0000000000000",
	}
	model := newMultiModel("", []string{
		plain.srv.URL + "/a.bin",
		hf.srv.URL + "/b.bin",
		"s3://bucket/c.bin",
	})
	fx := multiFixture{model: model, useCache: true, hfEndpoint: hf.srv.URL}

	shellDir, goDir := t.TempDir(), t.TempDir()
	snapshot := func() map[string]authCounts {
		return map[string]authCounts{"plain": plain.counts(), "hf": hf.counts(), "s3": s3.counts()}
	}
	assertSide := func(t *testing.T, side string, from, to map[string]authCounts) {
		t.Helper()
		if to["hf"].bearer <= from["hf"].bearer {
			t.Errorf("%s: the hf file reached the origin without a bearer token", side)
		}
		if to["plain"].bearer != from["plain"].bearer {
			t.Errorf("%s: sent a bearer token to the plain origin", side)
		}
		if to["s3"].signed <= from["s3"].signed {
			t.Errorf("%s: the S3 file reached the origin unsigned", side)
		}
	}

	beforeShell := snapshot()
	shell := runShellMulti(t, fx, shellDir, extra, "")
	if shell.failed() {
		t.Fatalf("shell mixed run failed: %v\n%s", shell.err, shell.stderr)
	}
	afterShell := snapshot()
	assertSide(t, "shell", beforeShell, afterShell)

	jar := runGoMulti(t, fx, goDir, hostFS(), extra)
	if jar.failed() {
		t.Fatalf("go mixed run failed: %v\n%s", jar.err, jar.stderr)
	}
	assertSide(t, "go", afterShell, snapshot())
	assertSameTree(t, shell, jar)
}

// allTempPartials lists every .tmp under dir, so a partial left under a
// nested file's subdirectory is not missed.
func allTempPartials(t *testing.T, dir string) []string {
	t.Helper()
	var partials []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(path, ".tmp") {
			partials = append(partials, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk partials: %v", err)
	}
	return partials
}

// requireLinuxShell gates a shell-backed parity test to Linux, where the init
// image's GNU tools run; requireInitShellEnvironment then checks they exist.
func requireLinuxShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the shell-backed parity tests run on Linux")
	}
	requireInitShellEnvironment(t)
}

// seedPVCFile writes one pre-staged artifact and returns its full path.
func seedPVCFile(t *testing.T, content []byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.gguf"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "model.gguf")
}

func pvcVerifyPlan(path, pin string) modelfetch.Plan {
	return modelfetch.Plan{Mode: modelfetch.ModeVerifyPVC, DestPath: path, SHA256: pin}
}

func prefetchVerifyPlan(dir string, files []string, pin string) modelfetch.Plan {
	plan := modelfetch.Plan{Mode: modelfetch.ModeVerifyPrefetch, CacheDir: dir,
		ModelName: "m"}
	for _, name := range files {
		plan.Files = append(plan.Files, modelfetch.FileSpec{Path: name})
	}
	if pin != "" {
		plan.SHA256 = pin
		plan.DestPath = filepath.Join(dir, files[0])
	}
	return plan
}

func prefetchShellEnv(dir string, files []string, path, pin string) []string {
	env := []string{"CACHE_DIR=" + dir, "MODEL_FILES=" + strings.Join(files, "\n"),
		"MODEL_NAME=m"}
	if pin != "" {
		env = append(env, "MODEL_PATH="+path, "MODEL_SHA256="+pin)
	}
	return env
}
