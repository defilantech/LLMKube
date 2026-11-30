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
	"regexp"
	"strings"
)

// Mode and source-kind values a Plan carries. Mode exists so a later slice can
// add the verify, cache-prep and fail modes without changing the JSON shape.
const (
	ModeStage = "stage"

	SourceKindHTTP  = "http"
	SourceKindHF    = "hf"
	SourceKindS3    = "s3"
	SourceKindLocal = "local"
)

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
// missing source kind would silently pick a fetch strategy.
func (p *Plan) validate() error {
	if p.Mode != "" && p.Mode != ModeStage {
		return fmt.Errorf("unsupported plan mode %q; this downloader knows %q", p.Mode, ModeStage)
	}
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
	if p.SHA256 != "" {
		if !hexDigest.MatchString(p.SHA256) {
			return fmt.Errorf(
				"spec.sha256 mismatch: %s is not a 64-character hex digest; refusing to transfer unchecked",
				p.SHA256)
		}
		p.SHA256 = strings.ToLower(p.SHA256)
	}
	return nil
}
