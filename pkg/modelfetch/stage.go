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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// weightPerm is the mode a staged weight file is created with: a serving
	// container running under another uid must be able to read it.
	weightPerm = 0o644
	// sidecarPerm is the mode of a stamp or a rejection marker, for the same
	// reason.
	sidecarPerm = 0o644
	// cacheDirPerm is the mode a cache directory is created with, matching
	// mkdir -p under the image's umask.
	cacheDirPerm = 0o775
	// atomicDebrisAge is how old an interrupted atomic write must be before the
	// sweep removes it, matching find's -mmin +10.
	atomicDebrisAge = 10 * time.Minute
	// onChangeProbeFallback is what the OnChange probe yields when the origin
	// does not answer, the same default the generated shell uses.
	onChangeProbeFallback = "CL0ET"
)

// errAlreadyComplete reports a 416 that named a total equal to the partial's
// size: the bytes are all there and only the publish is left.
var errAlreadyComplete = errors.New("partial already complete")

// errReported is a failure whose line is already on the stream the generated
// shell writes it to, so Run must not print it again.
var errReported = errors.New("failure already reported")

// fetcher stages one Plan.
type fetcher struct {
	plan       *Plan
	fs         CacheFS
	stdout     *lineWriter
	stderr     *lineWriter
	getenv     func(string) string
	client     *http.Client
	target     string
	token      string
	progress   time.Duration
	onMultiRun func(*multiRun)
}

// stage runs the plan. The branch order mirrors buildModelInitCommand in
// internal/controller/model_storage.go and must not be reordered: local and S3
// sources come before the refresh policy, so they ignore it.
func (f *fetcher) stage(ctx context.Context) error {
	p := f.plan
	if p.SourceKind == SourceKindLocal && !p.UseCache {
		// The generated shell writes this one line to stdout rather than stderr.
		f.info("ERROR: Local model source requires model cache to be configured.")
		return errReported
	}
	if p.SHA256 != "" {
		done, err := f.precheck()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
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
	}
	switch p.SourceKind {
	case SourceKindLocal:
		return f.stageLocal(fuseReader)
	case SourceKindS3:
		return f.stageS3(ctx, fuseReader)
	}
	if p.onChange() {
		return f.stageOnChange(ctx, fuseReader)
	}
	return f.stageIfNotPresent(ctx, fuseReader)
}

// precheck fails closed on a pin whose bytes were already rejected, before any
// sweep, probe or transfer, and reports whether a still-valid pinned cached
// copy made the run a no-op.
func (f *fetcher) precheck() (bool, error) {
	p := f.plan
	if !HasRejectionMarker(p.DestPath, p.SHA256) {
		return false, nil
	}
	if fileExists(p.DestPath) && f.checkSHA256(p.DestPath) {
		f.info("spec.sha256 no longer matches the upstream bytes; kept the pinned cached copy")
		return true, nil
	}
	return false, fmt.Errorf(
		"spec.sha256 mismatch: the bytes for %s were rejected against %s; fix the Model or delete %s to retry",
		p.DestPath, p.SHA256, RejectionMarkerPath(p.DestPath, p.SHA256))
}

// prologue decides where staging may run. It reports whether this process is a
// serving pod on a FUSE cache, which may read a warm cache but must not write,
// and returns the lock release to call once the run is over.
func (f *fetcher) prologue() (bool, func(), error) {
	p := f.plan
	isFUSE, known := f.fs.IsFUSE(p.CacheDir)
	if !known {
		f.warn("WARNING: cannot determine the filesystem of %s; staging under the directory lock, "+
			"which does not exclude pods on other nodes on a FUSE cache", p.CacheDir)
	}
	if isFUSE && !p.PrefetchStager {
		return true, nil, nil
	}
	if err := os.MkdirAll(p.CacheDir, cacheDirPerm); err != nil {
		return false, nil, err
	}
	if isFUSE {
		SweepAtomicDebris(p.CacheDir, atomicDebrisAge)
		return false, nil, nil
	}
	unlock, err := f.fs.LockDir(p.CacheDir, func() {
		f.info("Waiting for the download lock held by another pod...")
	})
	switch {
	case errors.Is(err, ErrCacheDirNotWritable):
		f.warn("WARNING: %s is not writable by uid %d; skipping the download lock", p.CacheDir, os.Getuid())
	case err != nil:
		return false, nil, err
	}
	SweepAtomicDebris(p.CacheDir, atomicDebrisAge)
	return false, unlock, nil
}

// refuseStaging is the ModelCacheLockUnsupported failure a serving pod reports
// instead of writing to a FUSE cache.
func (f *fetcher) refuseStaging() error {
	return fmt.Errorf("ModelCacheLockUnsupported: FUSE cache cannot guarantee cross-node file locking for staging %s; %s",
		filepath.Base(f.plan.DestPath), f.plan.remedy())
}

// stageLocal copies a hostPath-staged model into the cache.
func (f *fetcher) stageLocal(fuseReader bool) error {
	p := f.plan
	partial := p.DestPath + ".tmp"
	if !fuseReader {
		_ = os.Remove(partial)
	}
	if f.cached() {
		f.info("Model already cached, skipping copy")
		return nil
	}
	if fuseReader {
		return f.refuseStaging()
	}
	f.info("Copying model from local source...")
	if err := f.copyLocal(partial); err != nil {
		return err
	}
	if err := f.publish(partial, p.DestPath); err != nil {
		return err
	}
	f.info("Model copied successfully")
	return nil
}

// stageS3 downloads an s3:// object. It does not resume: the generated shell
// keeps a plain transfer for S3, because a ranged SigV4 read is unverified.
func (f *fetcher) stageS3(ctx context.Context, fuseReader bool) error {
	p := f.plan
	partial := p.DestPath + ".tmp"
	if !fuseReader {
		_ = os.Remove(partial)
	}
	if f.cached() {
		f.info("%s", f.cachedMessage())
		return nil
	}
	if fuseReader {
		return f.refuseStaging()
	}
	f.info("Downloading model from S3...")
	stop := startProgress(f.stdout, partial, 0, f.progress)
	err := f.get(ctx, f.client, f.target, f.token, partial, 0, true, "")
	stop()
	if err != nil {
		return err
	}
	if err := f.publish(partial, p.DestPath); err != nil {
		return err
	}
	f.info("Model downloaded successfully")
	return nil
}

// stageIfNotPresent downloads the artifact only when the cache does not
// already hold it, so a warm cache makes no network request at all.
func (f *fetcher) stageIfNotPresent(ctx context.Context, fuseReader bool) error {
	if f.cached() {
		f.info("%s", f.cachedMessage())
		return nil
	}
	if fuseReader {
		return f.refuseStaging()
	}
	f.info("Downloading model...")
	probe := f.probe(ctx, f.client, f.target, f.token, "")
	if err := f.fetchResumable(ctx, probe); err != nil {
		return err
	}
	f.info("Model downloaded successfully")
	return nil
}

// stageOnChange revalidates the cached artifact against the origin and keeps a
// usable cached copy when the origin cannot be reached.
func (f *fetcher) stageOnChange(ctx context.Context, fuseReader bool) error {
	p := f.plan
	if p.UseCache && !fuseReader {
		f.sweepPartials(filepath.Dir(p.DestPath), "")
	}
	f.info("Revalidating model against upstream (RefreshPolicy=OnChange)...")
	probe := f.probe(ctx, f.client, f.target, f.token, onChangeProbeFallback)
	total := ValidatorSize(probe.Validator)
	if fileExists(p.DestPath) && sizeOf(p.DestPath) == total && total > 0 && f.cached() {
		f.info("Model revalidated (unchanged, skipped download)")
		return nil
	}
	if fuseReader {
		return f.keepOrRefuse(total)
	}
	if err := f.fetchResumable(ctx, probe); err != nil {
		return f.keepCached(err)
	}
	f.info("Model revalidated (downloaded)")
	return nil
}

// keepOrRefuse is what a serving pod on a FUSE cache does when the origin
// changed or did not answer: it keeps a cached copy it can read, and refuses
// to stage when there is none.
func (f *fetcher) keepOrRefuse(total int64) error {
	if !f.cached() {
		return f.refuseStaging()
	}
	name := filepath.Base(f.plan.DestPath)
	if total <= 0 {
		f.info("Revalidation unreachable for %s; kept cached copy", name)
		return nil
	}
	f.info("Upstream changed for %s; a serving pod does not stage on a FUSE cache, so it kept the cached copy", name)
	return nil
}

// keepCached is the offline fallback of the OnChange path. A cached copy that
// passes the local checks is served instead of failing the pod, and a pinned
// copy the upstream moved past is named as such.
func (f *fetcher) keepCached(transferErr error) error {
	p := f.plan
	if !fileExists(p.DestPath) {
		// The generated shell fails with curl's own line on stderr, and that
		// line is what model_transfer_diag classifies, so the cause has to
		// reach the failure message.
		return fmt.Errorf("model missing and revalidation failed: %w", transferErr)
	}
	f.warn("WARNING: keeping the cached copy: %v", transferErr)
	if p.SHA256 == "" {
		f.info("Revalidation unreachable; kept cached copy")
		return nil
	}
	if HasRejectionMarker(p.DestPath, p.SHA256) {
		f.info("spec.sha256 no longer matches the upstream bytes; kept the pinned cached copy")
		return nil
	}
	if f.checkSHA256(p.DestPath) {
		f.info("Revalidation unreachable; kept cached copy")
		return nil
	}
	return transferErr
}

// fetchResumable resumes into the content-keyed partial the probe implies,
// sweeps the abandoned partials in the destination's directory, and publishes.
func (f *fetcher) fetchResumable(ctx context.Context, probe ProbeResult) error {
	partial, err := f.assemble(ctx, f.client, f.target, f.token, f.plan.DestPath, probe, false, "", nil, false)
	if err != nil {
		return err
	}
	return f.publish(partial, f.plan.DestPath)
}

// assemble writes the origin's bytes into dest's content-keyed partial,
// resuming what is already there, and fails a partial the origin's advertised
// length does not describe. labeled adds the pooled progress label; own
// restricts the abandoned-partial sweep to dest's own stale partials, which is
// what lets concurrent workers share one directory.
func (f *fetcher) assemble(
	ctx context.Context, client *http.Client, target, token, dest string, probe ProbeResult,
	labeled bool, rel string, inFlight func() int, own bool,
) (string, error) {
	partial := dest + "." + ValidatorKey(probe.Validator) + ".tmp"
	if !AcceptsByteRanges(probe.AcceptRanges) {
		_ = os.Remove(partial)
	}
	if own {
		f.sweepPartialsOwn(filepath.Dir(dest), filepath.Base(dest), filepath.Base(partial))
	} else {
		f.sweepPartials(filepath.Dir(dest), filepath.Base(partial))
	}
	total := ValidatorSize(probe.Validator)
	var stop func()
	if labeled {
		stop = startProgressLabeled(f.stdout, partial, total, f.progress, rel, inFlight)
	} else {
		stop = startProgress(f.stdout, partial, total, f.progress)
	}
	err := f.get(ctx, client, target, token, partial, sizeOf(partial), false, probe.Validator)
	stop()
	if errors.Is(err, errAlreadyComplete) {
		err = nil
	}
	if err != nil {
		return "", err
	}
	if err := f.sizeGuard(partial, total); err != nil {
		return "", err
	}
	return partial, nil
}

// get streams target into partial. A resumed request appends at offset. A 416
// is success only when the total the probe already read, or the response's
// Content-Range, equals the partial's size: then the bytes are all there. A
// server that answers a range request with the whole object restarts the file
// and succeeds, where curl exits 33 and leaves the partial; that divergence is
// deliberate and pinned by the parity suite.
func (f *fetcher) get(
	ctx context.Context, client *http.Client, target, token, partial string,
	offset int64, truncate bool, validator string,
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return TransferError(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return TransferError(err)
	}
	defer func() { _ = resp.Body.Close() }()

	restart := truncate
	switch {
	case resp.StatusCode == http.StatusPartialContent:
	case resp.StatusCode == http.StatusOK:
		if offset > 0 {
			f.info("Restarting %s from byte 0: the origin answered the range request with the whole object",
				filepath.Base(partial))
			offset, restart = 0, true
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0:
		total := ProbeFullSize(validator, resp)
		if total > 0 && total == offset {
			return errAlreadyComplete
		}
		_ = os.Remove(partial)
		if total > 0 {
			return fmt.Errorf("%s is %d bytes but the origin advertised %d; discarded it",
				partial, offset, total)
		}
		return fmt.Errorf("%s: %s; discarded the partial, which the origin would not resume",
			f.failureName(target), resp.Status)
	default:
		return fmt.Errorf("%s: %s", f.failureName(target), resp.Status)
	}

	flags := os.O_WRONLY | os.O_CREATE
	if restart {
		flags |= os.O_TRUNC
	}
	out, err := os.OpenFile(partial, flags, weightPerm)
	if err != nil {
		return TransferError(err)
	}
	if offset == 0 {
		_ = out.Chmod(weightPerm)
	}
	if offset > 0 {
		if _, err := out.Seek(offset, io.SeekStart); err != nil {
			_ = out.Close()
			return err
		}
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		_ = out.Close()
		return TransferError(err)
	}
	return out.Close()
}

// copyLocal copies the hostPath-mounted model, leaving a partial behind on a
// failure so the next start replaces it.
func (f *fetcher) copyLocal(partial string) error {
	src, err := os.Open(f.plan.localSourcePath())
	if err != nil {
		return fmt.Errorf("could not read %s: %w", f.plan.localSourcePath(), err)
	}
	defer func() { _ = src.Close() }()
	out, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, weightPerm)
	if err != nil {
		return err
	}
	if err := out.Chmod(weightPerm); err != nil {
		_ = out.Close()
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// sizeGuard discards a partial the origin's advertised length does not
// describe, so the next start begins from byte 0.
func (f *fetcher) sizeGuard(partial string, total int64) error {
	if total <= 0 {
		return nil
	}
	if n := sizeOf(partial); n != total {
		_ = os.Remove(partial)
		return fmt.Errorf("%s is %d bytes but the origin advertised %d; discarded it",
			partial, n, total)
	}
	return nil
}

// publish moves the assembled bytes onto the destination. A pinned Model
// verifies first: a mismatch discards the partial and records a digest-keyed
// marker, and never touches an existing destination, because the cache
// directory is keyed on the source alone and may hold a co-tenant's copy.
func (f *fetcher) publish(partial, dest string) error {
	p := f.plan
	if p.SHA256 == "" {
		return renamePublished(partial, dest)
	}
	actual, err := HashFile(partial)
	if err != nil {
		return fmt.Errorf("could not compute the SHA256 of %s: %w", partial, err)
	}
	if actual != p.SHA256 {
		_ = os.Remove(partial)
		_ = WriteRejectionMarker(dest, p.SHA256, sidecarPerm)
		return fmt.Errorf("spec.sha256 mismatch: expected %s, computed %s; discarded %s; recorded %s",
			p.SHA256, actual, partial, RejectionMarkerPath(dest, p.SHA256))
	}
	if err := renamePublished(partial, dest); err != nil {
		return err
	}
	if err := WriteStamp(dest, p.SHA256, sidecarPerm); err != nil {
		return fmt.Errorf("could not record the SHA256 stamp for %s: %w", dest, err)
	}
	_ = os.Remove(RejectionMarkerPath(dest, p.SHA256))
	return nil
}

// renamePublished replaces dest with partial and makes it world readable, so a
// serving container running under another uid can load it.
func renamePublished(partial, dest string) error {
	if err := os.Rename(partial, dest); err != nil {
		return err
	}
	_ = os.Chmod(dest, weightPerm)
	return nil
}

// checkSHA256 reports whether path is the pinned artifact, using the stamp
// triple to skip re-hashing and re-stamping after a pass.
func (f *fetcher) checkSHA256(path string) bool {
	expected := f.plan.SHA256
	if ok, err := StampMatchesExact(path, expected); err == nil && ok {
		f.info("Model verified against spec.sha256 (stamp hit, skipped re-hashing)")
		return true
	}
	actual, err := HashFile(path)
	if err != nil {
		f.warn("ERROR: could not compute the SHA256 of %s", path)
		return false
	}
	if actual != expected {
		f.warn("ERROR: spec.sha256 mismatch for the cached %s: expected %s, computed %s; "+
			"leaving it in place (the cache dir may be shared); a fresh download replaces it",
			path, expected, actual)
		return false
	}
	return WriteStamp(path, expected, sidecarPerm) == nil
}

// cached reports whether the destination already holds the artifact this plan
// wants. An unhashed Model accepts any file; a pinned one needs the digest, and
// only an existing file is hashed, the way the shell's [ -f ] && check does.
func (f *fetcher) cached() bool {
	if !fileExists(f.plan.DestPath) {
		return false
	}
	if f.plan.SHA256 != "" {
		return f.checkSHA256(f.plan.DestPath)
	}
	return true
}

// cachedMessage is what a cache hit logs, with the wording the shell uses on
// the cache volume against the wording it uses on an emptyDir.
func (f *fetcher) cachedMessage() string {
	if f.plan.UseCache {
		return "Model already cached, skipping download"
	}
	return "Model already exists, skipping download"
}

// probe asks the origin for its validator. A failed probe is not fatal: it
// yields fallback, and the transfer then starts from byte 0.
func (f *fetcher) probe(
	ctx context.Context, client *http.Client, target, token, fallback string,
) ProbeResult {
	res, err := ProbeValidator(ctx, client, target, token)
	if err != nil {
		return ProbeResult{Validator: fallback, Size: ValidatorSize(fallback)}
	}
	return res
}

// failureName is what an HTTP status failure names: a single-file plan's
// source, so the signed request URL and its endpoint stay out of the
// termination message, and the per-file target otherwise. A transport failure
// still carries the request URL; the shell's curl prints only its own error.
func (f *fetcher) failureName(target string) string {
	if len(f.plan.Files) == 0 && f.plan.Source != "" {
		return f.plan.Source
	}
	return target
}

// sweepPartials removes the *.tmp files in dir except keep, the directory-wide
// debris sweep the shell runs before a transfer.
func (f *fetcher) sweepPartials(dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".tmp") || name == keep {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// info writes an informational line to stdout.
func (f *fetcher) info(format string, args ...any) { f.stdout.line(format, args...) }

// warn writes a warning or a digest diagnostic to stderr.
func (f *fetcher) warn(format string, args ...any) { f.stderr.line(format, args...) }

// fileExists reports whether path is a regular file, the way the shell's [ -f ]
// tests it.
func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// sizeOf returns path's size, or 0 when it does not exist, matching the shell's
// stat fallback.
func sizeOf(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// TransferError wraps an error so the controller's transfer diagnosis
// classifies a Go failure the way it classifies curl's: a TLS trust failure
// reads as one, and a name that does not resolve reads as one.
func TransferError(err error) error {
	if err == nil {
		return nil
	}
	var verifyErr *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var invalidCert x509.CertificateInvalidError
	var hostname x509.HostnameError
	if errors.As(err, &verifyErr) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &invalidCert) || errors.As(err, &hostname) {
		return fmt.Errorf("%w: certificate verify failed", err)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("%w: could not resolve host", err)
	}
	return err
}

// baseTransport is the transport every request of this plan dials through: the
// default transport plus the plan's custom CA bundle. Both the single-file
// client and every file of a multi-file run share one.
func (f *fetcher) baseTransport() (*http.Transport, error) {
	p := f.plan
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if p.CADirectory != "" {
		pool, err := LoadCADirectory(p.CADirectory)
		if err != nil {
			return nil, fmt.Errorf("could not load the CA certificates in %s: %w", p.CADirectory, err)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return transport, nil
}

// buildClient prepares the HTTP client, the URL to fetch and the bearer token
// for this plan's source kind.
func (f *fetcher) buildClient() error {
	p := f.plan
	transport, err := f.baseTransport()
	if err != nil {
		return err
	}
	base := &http.Client{Transport: transport}
	switch p.SourceKind {
	case SourceKindS3:
		bucket, key, err := ParseS3Source(p.Source)
		if err != nil {
			return err
		}
		endpoint := strings.TrimSpace(f.getenv("AWS_ENDPOINT_URL"))
		if endpoint == "" {
			return errors.New("s3:// sources require AWS_ENDPOINT_URL from spec.sourceSecretRef")
		}
		target := S3ObjectURL(endpoint, bucket, key)
		origin, err := url.Parse(target)
		if err != nil || origin.Host == "" {
			return fmt.Errorf("AWS_ENDPOINT_URL %q is not a URL with a host", endpoint)
		}
		f.client = &http.Client{Transport: &SigV4RoundTripper{
			Base:      transport,
			Endpoint:  origin,
			AccessKey: f.getenv("AWS_ACCESS_KEY_ID"),
			SecretKey: f.getenv("AWS_SECRET_ACCESS_KEY"),
			Region:    f.getenv("AWS_REGION"),
		}}
		f.target = target
		return nil
	case SourceKindHF:
		f.client = HFRedirectStripper(base)
		f.target = p.Source
		f.token = strings.TrimSpace(f.getenv("HF_TOKEN"))
		return nil
	case SourceKindLocal:
		return nil
	}
	f.client = base
	f.target = p.Source
	return nil
}
