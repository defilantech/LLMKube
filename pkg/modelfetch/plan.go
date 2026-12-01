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
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Mode and source-kind values a Plan carries. Mode exists so a later slice can
// add the verify, cache-prep and fail modes without changing the JSON shape.
const (
	ModeStage = "stage"

	// ModeVerifyPVC checks a pre-staged pvc:// artifact in place and writes no
	// stamp, because the mount is read-only.
	ModeVerifyPVC = "verify-pvc"
	// ModeVerifyPrefetch checks the files a prefetch Job staged on a read-only
	// cache mount.
	ModeVerifyPrefetch = "verify-prefetch"
	// ModeCachePrep takes ownership of the cache mount root for the downloader.
	ModeCachePrep = "cache-prep"
	// ModeDone is the prefetch Job's success container.
	ModeDone = "done"
	// ModeFail prints the controller's fail-closed message and exits non-zero.
	ModeFail = "fail"

	SourceKindHTTP  = "http"
	SourceKindHF    = "hf"
	SourceKindS3    = "s3"
	SourceKindLocal = "local"
)

// Auth values a FileSpec may carry. Auth is explicit per file so the downloader
// never infers a strategy from a URL's host.
const (
	AuthPlain = "plain"
	AuthHF    = "hf"
	AuthS3    = "s3"
)

// defaultPrepPath is the mount root cache-prep takes ownership of.
const defaultPrepPath = "/models"

// FileSpec is one file of a multi-file staging plan. Path is the
// cache-relative destination and must stay inside the cache directory. URL is
// the file's own source when it differs from the plan's base source; Auth says
// which credentials the transfer carries. A pinned file carries SHA256. An
// S3 file names either its full s3:// URL (a mixed set) or its bucket and key
// (a single-bucket set).
type FileSpec struct {
	Path     string `json:"path"`
	URL      string `json:"url,omitempty"`
	Auth     string `json:"auth"`
	SHA256   string `json:"sha256,omitempty"`
	S3Bucket string `json:"s3Bucket,omitempty"`
	S3Key    string `json:"s3Key,omitempty"`
}

// RefreshPolicyOnChange is the only refresh policy that changes the staging
// strategy. Every other value, including the empty string, behaves as
// IfNotPresent, because the generated shell only compares against this one.
const RefreshPolicyOnChange = "OnChange"

// The ModelCacheLockUnsupported remedies, one per source kind. They are the
// same strings the generated shell prints (cacheLockRemedy in
// internal/controller/model_storage.go), because the transfer diagnosis lifts
// the remedy out of the message and into the ModelTransferHealthy condition,
// so the two must not drift.
const (
	RemedyPrefetch = "set spec.modelCache.prefetch: true on every InferenceService using this claim, " +
		"or use storage with cross-node flock support"
	RemedyS3 = "s3:// sources do not support prefetch; use storage with cross-node flock support, " +
		"or pre-stage the files and use a pvc:// source"
	RemedyLocal = "local sources do not support prefetch; use storage with cross-node flock support, " +
		"or pre-stage the file and use a pvc:// source"
)

// defaultLocalSourcePath is where the controller mounts a hostPath model.
const defaultLocalSourcePath = "/host-model/model.gguf"

// hexDigest is the digest form a Plan may pin. The CRD accepts either case
// (SHA256Digest is "64 characters, either case"), and the controller lowercases
// the digest it injects into the shell downloader, so a Model with an uppercase
// spec.sha256 stages today. validate canonicalizes to lowercase here because
// the stamp, the marker name and sha256sum output are all lowercase.
var hexDigest = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// Plan is one /manager fetch invocation, rendered by the controller as JSON
// and handed to the downloader on its command line. Credentials never travel
// here: they keep reaching the process through the Model's sourceSecretRef as
// environment variables, and internal state (the source kind, whether this is
// a prefetch stager, whether the cache is on FUSE) comes only from this struct
// and from the filesystem, never from the environment, so an EnvFrom Secret
// cannot spoof it.
type Plan struct {
	Mode           string `json:"mode,omitempty"`
	UseCache       bool   `json:"useCache,omitempty"`
	CacheDir       string `json:"cacheDir,omitempty"`
	PrefetchStager bool   `json:"prefetchStager,omitempty"`
	RefreshPolicy  string `json:"refreshPolicy,omitempty"`
	CADirectory    string `json:"caDirectory,omitempty"`

	Source          string `json:"source,omitempty"`
	SourceKind      string `json:"sourceKind,omitempty"`
	DestPath        string `json:"destPath,omitempty"`
	LocalSourcePath string `json:"localSourcePath,omitempty"`
	SHA256          string `json:"sha256,omitempty"`

	// Files turns a stage plan into a multi-file one. A non-empty list takes
	// every file's destination from Path and its source from URL or the plan's
	// base source; DestPath is then only the primary file (used by
	// verify-prefetch's digest check).
	Files []FileSpec `json:"files,omitempty"`
	// HasFileSHA256 says the controller rendered the per-file digest gates.
	// With it set, a file that carries no digest is staged unpinned and a plan
	// that carries no digest at all fails closed.
	HasFileSHA256 bool `json:"hasFileSHA256,omitempty"`
	// Concurrency is the number of files staged at once; 1 or less is serial.
	Concurrency int `json:"concurrency,omitempty"`
	// MaxInFlightBytes caps the combined size of the files a concurrent run
	// transfers at once. Zero is uncapped.
	MaxInFlightBytes int64 `json:"maxInFlightBytes,omitempty"`
	// ModelName names the Model in verify-prefetch's diagnostics.
	ModelName string `json:"modelName,omitempty"`
	// PrepFSGroup, PrepOwnerUID and PrepPath configure ModeCachePrep: the
	// group to hand the mount root when one is known, the downloader's uid
	// otherwise, and the mount root itself.
	PrepFSGroup  int64  `json:"prepFSGroup,omitempty"`
	PrepOwnerUID int64  `json:"prepOwnerUID,omitempty"`
	PrepPath     string `json:"prepPath,omitempty"`
	// FailMessage is ModeFail's line, printed verbatim so it reads exactly as
	// the fail-closed init container it replaces.
	FailMessage string `json:"failMessage,omitempty"`
}

// localSourcePath is where a local source is read from.
func (p *Plan) localSourcePath() string {
	if p.LocalSourcePath != "" {
		return p.LocalSourcePath
	}
	return defaultLocalSourcePath
}

// onChange reports whether this plan revalidates a cached artifact: S3 and
// local sources ignore the refresh policy, because the generated shell's
// branches for them come before its OnChange branch.
func (p *Plan) onChange() bool {
	return p.RefreshPolicy == RefreshPolicyOnChange
}

// remedy is the ModelCacheLockUnsupported remedy for this plan's source kind.
func (p *Plan) remedy() string {
	switch p.SourceKind {
	case SourceKindS3:
		return RemedyS3
	case SourceKindLocal:
		return RemedyLocal
	}
	return RemedyPrefetch
}

// validate rejects a plan that cannot stage anything, before any file is
// touched. It is deliberately strict about the fields this slice renders: a
// missing source kind would silently pick a fetch strategy. Each mode has its
// own required set, so a verify plan does not have to pretend to stage.
// Validate reports whether the engine would accept this plan. The controller
// runs every plan it renders through it, so a producer and the consumer cannot
// disagree about a plan only the engine rejects.
func (p *Plan) Validate() error { return p.validate() }

func (p *Plan) validate() error {
	switch p.Mode {
	case ModeVerifyPVC:
		return p.validateVerifyPVC()
	case ModeVerifyPrefetch:
		return p.validateVerifyPrefetch()
	case ModeCachePrep:
		return p.validateCachePrep()
	case ModeDone:
		return nil
	case ModeFail:
		if p.FailMessage == "" {
			return errors.New("plan has mode \"fail\" but no failMessage")
		}
		return nil
	case "", ModeStage:
	default:
		return fmt.Errorf("unsupported plan mode %q; this downloader knows %q, %q, %q, %q, %q and %q",
			p.Mode, ModeStage, ModeVerifyPVC, ModeVerifyPrefetch, ModeCachePrep, ModeDone, ModeFail)
	}
	if len(p.Files) > 0 {
		return p.validateMultiFile()
	}
	return p.validateSingleFile()
}

// validateSingleFile is the slice-2 staging contract, unchanged.
func (p *Plan) validateSingleFile() error {
	switch p.SourceKind {
	case SourceKindHTTP, SourceKindHF, SourceKindS3, SourceKindLocal:
	case "":
		return fmt.Errorf("plan has no sourceKind; expected one of %q, %q, %q or %q",
			SourceKindHTTP, SourceKindHF, SourceKindS3, SourceKindLocal)
	default:
		return fmt.Errorf("unknown plan sourceKind %q; expected one of %q, %q, %q or %q",
			p.SourceKind, SourceKindHTTP, SourceKindHF, SourceKindS3, SourceKindLocal)
	}
	if p.DestPath == "" {
		return errors.New("plan has no destPath")
	}
	if p.Source == "" && p.SourceKind != SourceKindLocal {
		return fmt.Errorf("plan has no source for a %q source", p.SourceKind)
	}
	if p.UseCache && p.CacheDir == "" {
		return errors.New("plan has no cacheDir but useCache is set")
	}
	return p.validateDigest()
}

// validateMultiFile checks a staging plan whose destinations come from Files.
// The single-bucket S3 form is the only one where SourceKind picks the branch,
// mirroring multiFileInitCommand: a mixed set (HTTP or HF base, per-file auth)
// never takes the S3 branch.
func (p *Plan) validateMultiFile() error {
	if p.CacheDir == "" {
		return errors.New("plan has files but no cacheDir")
	}
	switch p.SourceKind {
	case SourceKindHTTP, SourceKindHF, SourceKindS3:
	case SourceKindLocal:
		return fmt.Errorf("plan cannot stage files from a %q source; expected one of %q, %q or %q",
			SourceKindLocal, SourceKindHTTP, SourceKindHF, SourceKindS3)
	case "":
		return fmt.Errorf("plan has no sourceKind; expected one of %q, %q or %q",
			SourceKindHTTP, SourceKindHF, SourceKindS3)
	default:
		return fmt.Errorf("unknown plan sourceKind %q; expected one of %q, %q or %q",
			p.SourceKind, SourceKindHTTP, SourceKindHF, SourceKindS3)
	}
	if p.SHA256 != "" {
		return errors.New("plan pins spec.sha256 together with files; use the per-file digest")
	}
	if p.SourceKind == SourceKindS3 {
		for i := range p.Files {
			if p.Files[i].Auth != AuthS3 {
				return fmt.Errorf("file %q has auth %q under an s3 plan; every file of an s3 set must use %q",
					p.Files[i].Path, p.Files[i].Auth, AuthS3)
			}
		}
	}
	if p.Concurrency < 1 {
		p.Concurrency = 1
	}
	if p.MaxInFlightBytes < 0 {
		p.MaxInFlightBytes = 0
	}
	if err := p.validateFilePaths(p.HasFileSHA256); err != nil {
		return err
	}
	pinned := 0
	for i := range p.Files {
		f := &p.Files[i]
		switch f.Auth {
		case AuthPlain, AuthHF:
			if f.URL == "" && p.Source == "" {
				return fmt.Errorf("file %q has no URL and the plan has no base source", f.Path)
			}
		case AuthS3:
			hasURL := strings.HasPrefix(f.URL, "s3://")
			if f.URL != "" && !hasURL {
				return fmt.Errorf("file %q has an s3 auth but URL %q is not an s3:// object", f.Path, f.URL)
			}
			if !hasURL && (f.S3Bucket == "" || f.S3Key == "") {
				return fmt.Errorf("file %q has an s3 auth but no s3:// URL and no bucket and key", f.Path)
			}
		default:
			return fmt.Errorf("file %q has unknown auth %q; expected %q, %q or %q",
				f.Path, f.Auth, AuthPlain, AuthHF, AuthS3)
		}
		if f.SHA256 == "" {
			continue
		}
		if !hexDigest.MatchString(f.SHA256) {
			return fmt.Errorf(
				"spec.fileSha256 mismatch: %s is not a 64-character hex digest; refusing to transfer unchecked",
				f.SHA256)
		}
		f.SHA256 = strings.ToLower(f.SHA256)
		pinned++
	}
	if p.HasFileSHA256 && pinned == 0 {
		return errors.New("plan carries the per-file digest gates but no file carries a digest; " +
			"refusing to transfer unchecked")
	}
	if !p.HasFileSHA256 && pinned > 0 {
		return errors.New("plan carries a file digest but not the per-file digest gates; " +
			"refusing to drop the gate")
	}
	return nil
}

func (p *Plan) validateVerifyPVC() error {
	if p.DestPath == "" {
		return errors.New("plan has no destPath")
	}
	if p.SHA256 == "" {
		return errors.New("this downloader was built with SHA256 gates but MODEL_SHA256 is unset; " +
			"refusing to transfer unchecked")
	}
	return p.validateDigest()
}

func (p *Plan) validateVerifyPrefetch() error {
	if p.CacheDir == "" {
		return errors.New("plan has no cacheDir")
	}
	if p.ModelName == "" {
		return errors.New("plan has no modelName")
	}
	if len(p.Files) == 0 {
		return errors.New("verify-prefetch needs at least one file to check")
	}
	// The staging path gates apply here too: a dot path or two spellings of
	// one destination cannot describe a distinct set of staged files.
	if err := p.validateFilePaths(false); err != nil {
		return err
	}
	if p.SHA256 == "" {
		return nil
	}
	if p.DestPath == "" {
		return errors.New("plan pins a digest but has no destPath")
	}
	return p.validateDigest()
}

func (p *Plan) validateCachePrep() error {
	if p.PrepFSGroup <= 0 && p.PrepOwnerUID <= 0 {
		return errors.New("plan has neither prepFSGroup nor prepOwnerUID; " +
			"refusing to hand the cache to 0:0")
	}
	if p.PrepPath == "" {
		p.PrepPath = defaultPrepPath
	}
	return nil
}

// validateDigest canonicalizes the single-file digest. hexDigest accepts either
// case because the CRD does; the stamp, marker and comparisons are lowercase.
func (p *Plan) validateDigest() error {
	if p.SHA256 == "" {
		return nil
	}
	if !hexDigest.MatchString(p.SHA256) {
		return fmt.Errorf(
			"spec.sha256 mismatch: %s is not a 64-character hex digest; refusing to transfer unchecked",
			p.SHA256)
	}
	p.SHA256 = strings.ToLower(p.SHA256)
	return nil
}

// validateFilePaths rejects a file list whose destinations could escape the
// cache directory, collide, or carry a digest key that whitespace would make
// look like an unpinned file.
func (p *Plan) validateFilePaths(withWhitespace bool) error {
	seen := make(map[string]struct{}, len(p.Files))
	for i := range p.Files {
		path := p.Files[i].Path
		if path == "" {
			return fmt.Errorf("plan file %d has no path", i)
		}
		if withWhitespace && path != strings.TrimSpace(path) {
			return fmt.Errorf("spec.fileSha256 has keys with leading or trailing whitespace: [%s]; "+
				"refusing to treat them as unpinned", path)
		}
		// Compare the cleaned path: "a.bin" and "./a.bin" are one destination,
		// and "." is the cache directory itself.
		cleaned := filepath.Clean(path)
		if cleaned == "." {
			return fmt.Errorf("plan file path %q is the cache directory itself", path)
		}
		if !filepath.IsLocal(cleaned) || strings.HasSuffix(path, "/") {
			return fmt.Errorf("plan file path %q is not a relative path inside the cache directory", path)
		}
		if _, dup := seen[cleaned]; dup {
			return fmt.Errorf("plan names file path %q more than once", path)
		}
		seen[cleaned] = struct{}{}
	}
	return nil
}
