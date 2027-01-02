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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// poolPoll is how often a full pool is rechecked, the tenth of a second the
	// generated dispatcher sleeps.
	poolPoll = 100 * time.Millisecond

	// maxSizeDigits is the longest advertised size the pool compares against its
	// byte cap; anything longer counts as the whole cap.
	maxSizeDigits = 18

	// defaultSizeProbeTimeout is the sizing probe's budget when
	// MODEL_SIZE_PROBE_TIMEOUT is absent, the shell's -max-time 30.
	defaultSizeProbeTimeout = 30 * time.Second

	// onChangeMultiFallback is what a failed multi-file OnChange probe yields,
	// the shell's `|| remote_head='CLET'`. Letting the probe fail is not fatal:
	// the file is then re-downloaded from byte 0.
	onChangeMultiFallback = "CLET"
)

// multiRun is one multi-file staging run. inflight and bytesInFlight are the
// pool's admission state: a file starts only while fewer than concurrency
// workers run and its clamped size still fits the cap. The sizes are counted
// once at dispatch and released when the worker ends, never recomputed, so a
// worker cannot hold a slot its predecessor's number no longer describes.
type multiRun struct {
	specs      []FileSpec
	base       string
	transport  *http.Transport
	conc       int
	cap        int64
	fuseReader bool
	logged     bool

	mu            sync.Mutex
	inFlight      int
	bytesInFlight int64
	failed        bool
}

// count is the number of workers in flight, which the pooled progress line
// reports.
func (r *multiRun) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inFlight
}

// hasFailed reports whether a worker has failed.
func (r *multiRun) hasFailed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

// stageMultiFile runs a plan whose Files are non-empty. The branch order
// mirrors multiFileInitCommand: the S3 sweep runs before the loop and every
// other variant sweeps after it, because only the S3 body publishes <dest>.tmp
// names the loop never names again.
func (f *fetcher) stageMultiFile(ctx context.Context) error {
	p := f.plan
	fuseReader := false
	if p.UseCache {
		var unlock func()
		var err error
		fuseReader, unlock, err = f.prologue()
		if err != nil {
			return err
		}
		if unlock != nil {
			defer unlock()
		}
	} else if err := os.MkdirAll(p.CacheDir, cacheDirPerm); err != nil {
		return err
	}
	transport, err := f.baseTransport()
	if err != nil {
		return err
	}
	run := &multiRun{
		specs:      p.Files,
		base:       strings.TrimSuffix(normalizeHFRepoSource(p.Source), "/"),
		transport:  transport,
		conc:       p.Concurrency,
		cap:        p.MaxInFlightBytes,
		fuseReader: fuseReader,
		logged:     p.Concurrency > 1,
	}
	if f.onMultiRun != nil {
		f.onMultiRun(run)
	}
	if p.SourceKind == SourceKindS3 && !fuseReader {
		f.sweepPartialsTree(p.CacheDir)
	}
	if run.conc > 1 {
		err = f.stageAllConcurrent(ctx, run)
	} else {
		err = f.stageAllSerial(ctx, run)
	}
	if err != nil {
		return err
	}
	if p.SourceKind != SourceKindS3 && !fuseReader {
		f.sweepPartialsTree(p.CacheDir)
	}
	return nil
}

// stageAllSerial stages the files in list order, one at a time.
func (f *fetcher) stageAllSerial(ctx context.Context, run *multiRun) error {
	for _, spec := range run.specs {
		if err := f.stageOne(ctx, run, spec); err != nil {
			return err
		}
	}
	return nil
}

// stageAllConcurrent runs stageOne in up to concurrency workers. Files start in
// list order; the first failure stops new dispatches, the workers already
// running finish and keep their partials for the next attempt, and a failed
// worker's buffered stderr is written once at the join, where the termination
// message's tail and the transfer diagnosis find it.
func (f *fetcher) stageAllConcurrent(ctx context.Context, run *multiRun) error {
	if !run.fuseReader {
		f.announcePool(run)
	}
	failedStderr := make([][]byte, len(run.specs))
	waited := make([]bool, len(run.specs))
	var failedIdx []int
	var wg sync.WaitGroup

dispatch:
	for i, spec := range run.specs {
		size := int64(0)
		if run.cap > 0 {
			size = f.poolFileSize(ctx, run, spec)
		}
		for {
			run.mu.Lock()
			ok := run.inFlight < run.conc && (run.cap == 0 || run.bytesInFlight+size <= run.cap)
			failed, inFlight, bytesInFlight := run.failed, run.inFlight, run.bytesInFlight
			run.mu.Unlock()
			if failed {
				break dispatch
			}
			if ok {
				break
			}
			if !waited[i] && inFlight < run.conc {
				f.info("Waiting to start %s: %d MiB in flight, %d MiB needed, %d MiB allowed (concurrency: %d)",
					spec.Path, bytesInFlight/mebibyte, size/mebibyte, run.cap/mebibyte, inFlight)
				waited[i] = true
			}
			select {
			case <-ctx.Done():
				f.warn("ERROR: interrupted while waiting to start %s: %v", spec.Path, ctx.Err())
				run.mu.Lock()
				run.failed = true
				run.mu.Unlock()
				break dispatch
			case <-time.After(poolPoll):
			}
		}
		run.mu.Lock()
		run.inFlight++
		run.bytesInFlight += size
		run.mu.Unlock()
		wg.Add(1)
		go func(idx int, spec FileSpec, size int64) {
			defer wg.Done()
			var buf bytes.Buffer
			worker := *f
			worker.stderr = &lineWriter{w: &buf}
			err := worker.stageOne(ctx, run, spec)
			if err == nil {
				f.stderr.write(buf.Bytes())
			}
			run.mu.Lock()
			run.inFlight--
			run.bytesInFlight -= size
			if err != nil {
				run.failed = true
				failedIdx = append(failedIdx, idx)
				failedStderr[idx] = buf.Bytes()
			}
			run.mu.Unlock()
		}(i, spec, size)
	}
	wg.Wait()
	if !run.hasFailed() {
		return nil
	}
	for _, idx := range failedIdx {
		f.stderr.write(failedStderr[idx])
	}
	return errReported
}

// announcePool prints the pool's width, and its byte cap when one is set.
func (f *fetcher) announcePool(run *multiRun) {
	if run.cap > 0 {
		f.info("Staging up to %d files at once, up to %d MiB in flight",
			run.conc, run.cap/mebibyte)
		return
	}
	f.info("Staging up to %d files at once", run.conc)
}

// poolFileSize is the size the pool reserves for spec before it dispatches it.
// A present file under IfNotPresent is sized from its size record without a
// request, because it is then kept as it is; a present file whose record does
// not vouch for it counts as the whole cap, and an absent file is probed. Every
// size is clamped to the cap, so a file larger than it, or one whose size could
// not be read, starts alone.
func (f *fetcher) poolFileSize(ctx context.Context, run *multiRun, spec FileSpec) int64 {
	if !f.plan.onChange() {
		dest := filepath.Join(f.plan.CacheDir, spec.Path)
		if fi, err := f.fs.Stat(dest); err == nil && fi.Mode().IsRegular() {
			if raw, ok := readSizeRecord(dest); ok && raw == strconv.FormatInt(fi.Size(), 10) {
				return clampPoolSize(fi.Size(), run.cap)
			}
			return run.cap
		}
	}
	size, err := f.probeFileSize(ctx, spec, run)
	if err != nil {
		return run.cap
	}
	return clampPoolSize(size, run.cap)
}

// clampPoolSize mirrors the shell's llmkube_pool_clamp: a size that is negative,
// too long to compare, or larger than the cap counts as the whole cap, so the
// file runs alone instead of waiting for room it can never have.
func clampPoolSize(size, limit int64) int64 {
	if size < 0 || size > limit || len(strconv.FormatInt(size, 10)) > maxSizeDigits {
		return limit
	}
	return size
}

// probeFileSize asks the origin for one file's Content-Length, within the
// sizing probe's budget.
func (f *fetcher) probeFileSize(ctx context.Context, spec FileSpec, run *multiRun) (int64, error) {
	client, target, token, err := f.fileTarget(run, spec)
	if err != nil {
		return -1, err
	}
	ctx, cancel := context.WithTimeout(ctx, f.sizeProbeTimeout())
	defer cancel()
	probe, err := ProbeValidator(ctx, client, target, token)
	if err != nil {
		return -1, err
	}
	return probe.Size, nil
}

// sizeProbeTimeout reads MODEL_SIZE_PROBE_TIMEOUT as a positive whole number of
// seconds, falling back to the shell's 30.
func (f *fetcher) sizeProbeTimeout() time.Duration {
	raw := strings.TrimSpace(f.getenv("MODEL_SIZE_PROBE_TIMEOUT"))
	if raw == "" {
		return defaultSizeProbeTimeout
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return defaultSizeProbeTimeout
	}
	return time.Duration(secs) * time.Second
}

// stageOne stages one file: the digest-keyed rejection guard, the cache check,
// then the transfer the plan's source kind and refresh policy select.
func (f *fetcher) stageOne(ctx context.Context, run *multiRun, spec FileSpec) error {
	p := f.plan
	dest := filepath.Join(p.CacheDir, spec.Path)
	if p.HasFileSHA256 && spec.SHA256 != "" && HasRejectionMarker(dest, spec.SHA256) {
		if f.acceptFile(run, spec, dest) {
			f.info("the origin served bytes for %s that do not match the pinned spec.fileSha256; "+
				"kept the pinned cached copy; fix the upload, then delete %s to retry",
				spec.Path, RejectionMarkerPath(dest, spec.SHA256))
			return nil
		}
		f.warn("ERROR: spec.fileSha256 mismatch for %s; the origin served bytes that do not match "+
			"the pinned digest; fix the Model or the upload, then delete %s to retry",
			spec.Path, RejectionMarkerPath(dest, spec.SHA256))
		return errReported
	}
	if p.onChange() {
		return f.revalidateOne(ctx, run, spec, dest)
	}
	if f.acceptFile(run, spec, dest) {
		f.info("Model artifact %s already cached, skipping download", spec.Path)
		return nil
	}
	if p.SourceKind == SourceKindS3 {
		return f.transferS3(ctx, run, spec, dest)
	}
	return f.transferHTTP(ctx, run, spec, dest)
}

// revalidateOne is the per-file OnChange branch: probe, keep an unchanged file,
// and re-download anything else. A serving pod on a FUSE cache keeps a cached
// copy it may read and refuses to stage otherwise.
func (f *fetcher) revalidateOne(ctx context.Context, run *multiRun, spec FileSpec, dest string) error {
	client, target, token, err := f.fileTarget(run, spec)
	if err != nil {
		return f.multiFailure(err)
	}
	probe := f.probe(ctx, client, target, token, onChangeMultiFallback)
	remoteSize := ValidatorSize(probe.Validator)
	if fi, err := f.fs.Stat(dest); err == nil && fi.Mode().IsRegular() &&
		fi.Size() == remoteSize && remoteSize != 0 && f.revalidatedUnchanged(run, spec, dest) {
		f.info("Model artifact %s revalidated (unchanged, skipped download)", spec.Path)
		return nil
	}
	if run.fuseReader {
		return f.keepOrRefuseMulti(run, spec, dest, remoteSize)
	}
	if err := f.prepareDestination(run, dest, spec.Path); err != nil {
		return err
	}
	var cause error
	if f.plan.SourceKind == SourceKindS3 {
		cause = f.downloadS3(ctx, run, spec, dest, client, target, token)
	} else {
		cause = f.downloadResumable(ctx, run, spec, dest, client, target, token, probe)
	}
	if cause != nil {
		return f.keepCachedMulti(run, spec, dest, cause)
	}
	f.info("Model artifact %s revalidated (downloaded)", spec.Path)
	return nil
}

// revalidatedUnchanged is the shell's unchanged test: the cached size already
// matched the origin, and a pinned file must also pass its digest while an
// unpinned one needs only to exist.
func (f *fetcher) revalidatedUnchanged(run *multiRun, spec FileSpec, dest string) bool {
	if spec.SHA256 == "" {
		return true
	}
	return f.acceptFile(run, spec, dest)
}

// transferHTTP is the per-file IfNotPresent HTTP/HF transfer.
func (f *fetcher) transferHTTP(ctx context.Context, run *multiRun, spec FileSpec, dest string) error {
	if err := f.prepareDestination(run, dest, spec.Path); err != nil {
		return err
	}
	client, target, token, err := f.fileTarget(run, spec)
	if err != nil {
		return f.multiFailure(err)
	}
	f.info("Downloading model artifact %s...", spec.Path)
	probe := f.probe(ctx, client, target, token, "")
	if cause := f.downloadResumable(ctx, run, spec, dest, client, target, token, probe); cause != nil {
		return f.downloadFailed(spec.Path, cause)
	}
	return nil
}

// transferS3 is the per-file IfNotPresent S3 transfer. It does not resume: the
// generated shell keeps a plain transfer for S3, because a ranged SigV4 read is
// unverified.
func (f *fetcher) transferS3(ctx context.Context, run *multiRun, spec FileSpec, dest string) error {
	if err := f.prepareDestination(run, dest, spec.Path); err != nil {
		return err
	}
	client, target, token, err := f.fileTarget(run, spec)
	if err != nil {
		return f.multiFailure(err)
	}
	f.info("Downloading model artifact %s...", spec.Path)
	if cause := f.downloadS3(ctx, run, spec, dest, client, target, token); cause != nil {
		return f.downloadFailed(spec.Path, cause)
	}
	return nil
}

// prepareDestination is the shell's llmkube_prepare_download: a serving pod on
// a FUSE cache refuses before it writes anything, and every other run creates
// the file's directory. rel is the plan's path, which the refusal names.
func (f *fetcher) prepareDestination(run *multiRun, dest, rel string) error {
	if run.fuseReader {
		return f.refuseStagingRel(rel)
	}
	if err := os.MkdirAll(filepath.Dir(dest), cacheDirPerm); err != nil {
		return f.multiFailure(err)
	}
	return nil
}

// downloadResumable assembles one file's bytes and publishes them.
func (f *fetcher) downloadResumable(
	ctx context.Context, run *multiRun, spec FileSpec, dest string,
	client *http.Client, target, token string, probe ProbeResult,
) error {
	partial, err := f.assemble(ctx, client, target, token, dest, probe, run.logged, spec.Path, run.count, run.conc > 1)
	if err != nil {
		return err
	}
	return f.publishMultiFile(run, partial, dest, spec.Path, spec.SHA256)
}

// downloadS3 streams one S3 object into <dest>.tmp and publishes it.
func (f *fetcher) downloadS3(
	ctx context.Context, run *multiRun, spec FileSpec, dest string,
	client *http.Client, target, token string,
) error {
	partial := dest + ".tmp"
	var stop func()
	if run.logged {
		stop = startProgressLabeled(f.stdout, partial, 0, f.progress, spec.Path, run.count)
	} else {
		stop = startProgress(f.stdout, partial, 0, f.progress)
	}
	err := f.get(ctx, client, target, token, partial, 0, true, "")
	stop()
	if err != nil {
		return err
	}
	return f.publishMultiFile(run, partial, dest, spec.Path, spec.SHA256)
}

// acceptFile reports whether dest is a usable copy of spec: a pinned file must
// pass its stamp or hash check, and an unpinned one its size record.
func (f *fetcher) acceptFile(run *multiRun, spec FileSpec, dest string) bool {
	if fi, err := f.fs.Stat(dest); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if spec.SHA256 != "" {
		return f.checkFileSHA256(run, spec, dest)
	}
	return f.cachedSizeMatches(run, dest, spec.Path)
}

// checkFileSHA256 is the per-file equivalent of checkSHA256. The pooled command
// logs each hash it runs; the serial one stays quiet, as the shell does.
func (f *fetcher) checkFileSHA256(run *multiRun, spec FileSpec, dest string) bool {
	if ok, err := StampMatchesExact(dest, spec.SHA256); err == nil && ok {
		line := "Model verified against spec.fileSha256 (stamp hit, skipped re-hashing)"
		if run.logged {
			line += ": " + dest
		}
		f.info("%s", line)
		return true
	}
	start := time.Now()
	if run.logged {
		f.info("Verifying the SHA256 of %s against spec.fileSha256 (expected %s)...", dest, spec.SHA256)
	}
	actual, err := HashFile(dest)
	if err != nil {
		f.warn("ERROR: could not compute the SHA256 of %s", dest)
		return false
	}
	if actual != spec.SHA256 {
		f.warn("ERROR: spec.fileSha256 mismatch for the cached %s: expected %s, computed %s; "+
			"leaving it in place (the cache dir may be shared); a fresh download replaces it",
			dest, spec.SHA256, actual)
		return false
	}
	if run.logged {
		f.info("SHA256 OK for %s: %s (%d MiB in %d s)",
			dest, actual, sizeOf(dest)/mebibyte, int(time.Since(start).Seconds()))
	}
	return WriteStamp(dest, spec.SHA256, sidecarPerm) == nil
}

// cachedSizeMatches reports whether dest is the copy its size record describes.
// A missing or invalid record keeps the file and backfills the record, unless a
// serving pod on a FUSE cache would have to write it.
func (f *fetcher) cachedSizeMatches(run *multiRun, dest, rel string) bool {
	fi, err := f.fs.Stat(dest)
	if err != nil {
		return false
	}
	localSize := fi.Size()
	if raw, ok := readSizeRecord(dest); ok {
		return raw == strconv.FormatInt(localSize, 10)
	}
	f.warn("WARNING: no valid size record for %s; keeping cached copy without size validation", rel)
	if !run.fuseReader && !f.plan.onChange() {
		if err := writeSizeRecord(dest, localSize); err != nil {
			f.warn("WARNING: could not record cached size for %s", rel)
		}
	}
	return true
}

// readSizeRecord returns the raw contents of a file's size record when they are
// a bare decimal number, the shape the shell's string comparison expects.
func readSizeRecord(path string) (string, bool) {
	data, err := os.ReadFile(SizeRecordPath(path))
	if err != nil {
		return "", false
	}
	// The shell reads the record with $(cat), which strips trailing newlines.
	raw := strings.TrimRight(string(data), "\r\n")
	if raw == "" || !decimalDigits(raw) {
		return "", false
	}
	return raw, true
}

// writeSizeRecord records what the mount reported for a published file, bare
// and without a trailing newline, so the next start can compare it verbatim.
func writeSizeRecord(path string, size int64) error {
	return AtomicWrite(SizeRecordPath(path), []byte(strconv.FormatInt(size, 10)), sidecarPerm)
}

// publishMultiFile moves one file's assembled bytes onto its destination and
// records the size the mount reported after the rename. An object-backed FUSE
// filesystem may implement rename as copy and delete, so a published file can
// be short; the re-stat catches that before a prefetch Job reports success.
func (f *fetcher) publishMultiFile(run *multiRun, partial, dest, rel, digest string) error {
	fi, err := f.fs.Stat(partial)
	if err != nil {
		return err
	}
	publishedSize := fi.Size()
	if digest != "" {
		if err := f.verifyAndRename(run, partial, dest, digest); err != nil {
			return err
		}
	} else if err := renamePublished(partial, dest); err != nil {
		return err
	}
	published, err := f.fs.Stat(dest)
	if err != nil || published.Size() != publishedSize {
		_ = os.Remove(dest)
		_ = os.Remove(StampPath(dest))
		_ = os.Remove(SizeRecordPath(dest))
		return fmt.Errorf("published artifact %s has the wrong size", rel)
	}
	if err := writeSizeRecord(dest, publishedSize); err != nil {
		f.warn("WARNING: could not record staged size for %s", rel)
	}
	return nil
}

// verifyAndRename hashes one file's assembled bytes, records a digest-keyed
// rejection marker on a mismatch, and publishes it otherwise.
func (f *fetcher) verifyAndRename(run *multiRun, partial, dest, digest string) error {
	start := time.Now()
	if run.logged {
		f.info("Verifying the SHA256 of %s against spec.fileSha256 (expected %s)...", dest, digest)
	}
	actual, err := HashFile(partial)
	if err != nil {
		return fmt.Errorf("could not compute the SHA256 of %s: %w", partial, err)
	}
	if actual != digest {
		_ = os.Remove(partial)
		mismatch := fmt.Errorf("spec.fileSha256 mismatch: expected %s, computed %s; discarded %s; recorded %s",
			digest, actual, partial, RejectionMarkerPath(dest, digest))
		if err := WriteRejectionMarker(dest, digest, sidecarPerm); err != nil {
			return fmt.Errorf("%w (could not record the marker: %v)", mismatch, err)
		}
		return mismatch
	}
	if run.logged {
		f.info("SHA256 OK for %s: %s (%d MiB in %d s)",
			dest, actual, sizeOf(partial)/mebibyte, int(time.Since(start).Seconds()))
	}
	// The shell resets its timer after the hash, so the rename line reports the
	// publish step, not the hashing.
	renameStart := time.Now()
	if err := renamePublished(partial, dest); err != nil {
		return err
	}
	if err := WriteStamp(dest, digest, sidecarPerm); err != nil {
		return fmt.Errorf("could not record the SHA256 stamp for %s: %w", dest, err)
	}
	_ = os.Remove(RejectionMarkerPath(dest, digest))
	if run.logged {
		f.info("Published %s (rename %d s)", dest, int(time.Since(renameStart).Seconds()))
	}
	return nil
}

// keepOrRefuseMulti is what a serving pod on a FUSE cache does with a file it
// may not refresh: keep a cached copy it can read, or refuse with the remedy
// for this plan's source kind.
func (f *fetcher) keepOrRefuseMulti(run *multiRun, spec FileSpec, dest string, remoteSize int64) error {
	if !f.acceptFile(run, spec, dest) {
		return f.refuseStagingRel(spec.Path)
	}
	if remoteSize <= 0 {
		f.info("Revalidation unreachable for %s; kept cached copy", spec.Path)
		return nil
	}
	f.info("Upstream changed for %s; a serving pod does not stage on a FUSE cache, "+
		"so it kept the cached copy", spec.Path)
	return nil
}

// keepCachedMulti is the offline fallback of the OnChange path. An unpinned
// file is kept unless its size is known to be wrong; a pinned one only when it
// still passes its digest check.
func (f *fetcher) keepCachedMulti(run *multiRun, spec FileSpec, dest string, cause error) error {
	f.warn("WARNING: %v", cause)
	if f.plan.HasFileSHA256 {
		if f.acceptFile(run, spec, dest) {
			if spec.SHA256 != "" && HasRejectionMarker(dest, spec.SHA256) {
				f.info("Model artifact %s: the origin served bytes that do not match the pinned "+
					"spec.fileSha256; kept the pinned cached copy", spec.Path)
				return nil
			}
			f.info("Revalidation unreachable for %s; kept cached copy", spec.Path)
			return nil
		}
		f.warn("ERROR: model artifact %s missing and revalidation failed", spec.Path)
		return errReported
	}
	if f.acceptFile(run, spec, dest) {
		f.info("Revalidation unreachable for %s; kept cached copy", spec.Path)
		return nil
	}
	f.warn("ERROR: model artifact %s could not be validated or downloaded", spec.Path)
	return errReported
}

// refuseStagingRel is the ModelCacheLockUnsupported failure for one file of a
// multi-file run.
func (f *fetcher) refuseStagingRel(rel string) error {
	f.warn("ERROR: %v", fmt.Errorf(
		"ModelCacheLockUnsupported: FUSE cache cannot guarantee cross-node file locking for staging %s; %s",
		rel, f.plan.remedy()))
	return errReported
}

// multiFailure reports a per-file failure that has no download line of its own.
func (f *fetcher) multiFailure(err error) error {
	f.warn("ERROR: %v", err)
	return errReported
}

// downloadFailed reports one file's download failure and its cause.
func (f *fetcher) downloadFailed(rel string, cause error) error {
	f.warn("ERROR: %v", cause)
	f.warn("ERROR: failed to download %s", rel)
	return errReported
}

// fileTarget resolves one file's client, URL and token. Auth comes from the
// plan, never from the URL's host: a mixed set's files each name the
// credentials their own origin takes.
func (f *fetcher) fileTarget(run *multiRun, spec FileSpec) (*http.Client, string, string, error) {
	base := &http.Client{Transport: run.transport}
	switch spec.Auth {
	case AuthS3:
		endpoint := strings.TrimSpace(f.getenv("AWS_ENDPOINT_URL"))
		if endpoint == "" {
			return nil, "", "", errors.New("s3:// sources require AWS_ENDPOINT_URL from spec.sourceSecretRef")
		}
		target, err := s3ObjectURL(endpoint, spec)
		if err != nil {
			return nil, "", "", err
		}
		origin, err := url.Parse(endpoint)
		if err != nil || origin.Host == "" {
			return nil, "", "", fmt.Errorf("AWS_ENDPOINT_URL %q is not a URL with a host", endpoint)
		}
		return &http.Client{Transport: &SigV4RoundTripper{
			Base:      run.transport,
			Endpoint:  origin,
			AccessKey: f.getenv("AWS_ACCESS_KEY_ID"),
			SecretKey: f.getenv("AWS_SECRET_ACCESS_KEY"),
			Region:    f.getenv("AWS_REGION"),
		}}, target, "", nil
	case AuthHF:
		return HFRedirectStripper(base), f.fileSource(run, spec), strings.TrimSpace(f.getenv("HF_TOKEN")), nil
	default:
		return base, f.fileSource(run, spec), "", nil
	}
}

// fileSource is one file's URL: its own when it carries one, otherwise the
// plan's base source joined with its path.
func (f *fetcher) fileSource(run *multiRun, spec FileSpec) string {
	if spec.URL != "" {
		return spec.URL
	}
	return run.base + "/" + spec.Path
}

// s3ObjectURL joins an S3 file's object name onto the configured endpoint. A
// mixed set's file carries its own s3:// URL, which the generated fragment
// joins with one trailing slash trimmed; a single-bucket file carries a bucket
// and key, which it joins without trimming, exactly as the shell does.
func s3ObjectURL(endpoint string, spec FileSpec) (string, error) {
	if strings.HasPrefix(spec.URL, "s3://") {
		return strings.TrimSuffix(endpoint, "/") + "/" + strings.TrimPrefix(spec.URL, "s3://"), nil
	}
	if spec.S3Bucket == "" || spec.S3Key == "" {
		return "", fmt.Errorf("file %q has no s3:// URL and no bucket and key", spec.Path)
	}
	return endpoint + "/" + spec.S3Bucket + "/" + spec.S3Key, nil
}

// normalizeHFRepoSource mirrors the generated normalize_hf_source: an hf://
// source becomes a resolve URL, and anything else passes through unchanged.
func normalizeHFRepoSource(source string) string {
	rest, ok := strings.CutPrefix(source, "hf://")
	if !ok {
		return source
	}
	if repo, rev, found := strings.Cut(rest, "@"); found {
		return "https://huggingface.co/" + repo + "/resolve/" + rev + "/"
	}
	return "https://huggingface.co/" + rest + "/resolve/main/"
}

// sweepPartialsOwn removes dest's stale content-keyed partials and leaves every
// other file's alone. Concurrent workers share one directory, so the
// directory-wide sweep would delete a partial another worker is filling.
func (f *fetcher) sweepPartialsOwn(dir, base, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := base + "."
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == keep || !strings.HasPrefix(name, prefix) ||
			!strings.HasSuffix(name, ".tmp") {
			continue
		}
		if len(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".tmp")) != 12 {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// sweepPartialsTree removes every *.tmp under root, the post-loop debris sweep
// of a run that published every listed file. A failed run never reaches it, so
// its partials stay resumable.
func (f *fetcher) sweepPartialsTree(root string) {
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tmp") {
			return nil
		}
		_ = os.Remove(path)
		return nil
	})
}
