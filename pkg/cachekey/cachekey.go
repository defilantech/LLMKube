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

// Package cachekey provides the single source of truth for deriving a model's
// cache key from its spec.source. Both the controller and the CLI consult this
// package so `serve`, `cache list`, and `delete --purge-cache` can never
// disagree about which directory on the cache PVC owns a given model.
//
// The scoped decision (Status.CacheKey wins; otherwise only a non-metal
// multi-file model derives a key from its source) lives in EffectiveKey here,
// so the controller's effectiveModelCacheKey() and the CLI's cache list /
// delete --purge-cache paths all resolve a model's key the same way. Compute()
// is the unconditional SHA256 fingerprint the derivation is built on.
package cachekey

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	hfsource "github.com/defilantech/llmkube/pkg/hfsource"
)

// Compute returns a stable, short fingerprint of source. It is the single
// function the controller and CLI agree on when they need to derive a cache
// key from a model source URL (or local path) without consulting status.
//
// The fingerprint covers the source's canonical spelling (see
// hfsource.CanonicalSource), so hf://org/repo/ shares a cache directory with
// hf://org/repo, and org/repo/ with org/repo. Every spelling that worked before
// canonicalizes to itself, so no existing key changes; URL-shaped sources
// (https, s3, pvc, file, absolute paths) are hashed verbatim.
//
// The output is the first 16 hex characters of SHA-256(canonical source),
// matching the historical convention used by both the controller and the CLI
// before this package existed. Keeping the prefix short keeps PVC directory
// names manageable while the full 64-char digest is still recoverable by
// callers that need it.
func Compute(source string) string {
	hash := sha256.Sum256([]byte(hfsource.CanonicalSource(source)))
	return hex.EncodeToString(hash[:])[:16]
}

// EffectiveKey is the single source of truth for the cache key a model
// resolves to, shared by the controller and the CLI so serve, cache
// list, and delete --purge-cache never disagree about whether a model
// is cached or which directory owns it. Status.CacheKey wins when the
// controller has set it. Otherwise only a non-metal, multi-file model
// derives a key from its source (hf:// repo IDs leave Status.CacheKey
// empty yet still cache; see the controller's effectiveModelCacheKey).
// Metal models and single-file models are not cached under a derived
// key and return "".
func EffectiveKey(model *inferencev1alpha1.Model) string {
	if model == nil {
		return ""
	}
	if model.Status.CacheKey != "" {
		return model.Status.CacheKey
	}
	// The files of a spec.filesFrom Model are in its status.
	model = model.WithAttestedFiles()
	multiFile := len(model.Spec.Files) > 0 || model.Spec.Mmproj != ""
	// The "metal" literal mirrors internal/controller.acceleratorMetal; it is
	// duplicated here rather than imported because cachekey is a low-level
	// utility that must not depend on the controller package. Keep the two in
	// sync: if the accelerator value is ever renamed, update this literal too,
	// or metal models will silently start deriving (and caching under) a key.
	metal := model.Spec.Hardware != nil && model.Spec.Hardware.Accelerator == "metal"
	if multiFile && !metal {
		return ModelSourceKey(model)
	}
	return ""
}

// ModelSourceKey includes explicit file origins and per-file destinations so
// replacing an artifact URL, or staging different files under the same
// cache-relative name, cannot reuse another origin's (or another rename's)
// cached bytes under IfNotPresent.
func ModelSourceKey(model *inferencev1alpha1.Model) string {
	model = model.WithAttestedFiles()
	key := model.Spec.Source
	for _, entry := range model.Spec.Files {
		if strings.Contains(entry, "://") {
			key = model.Spec.Source + "\n" + strings.Join(model.Spec.Files, "\n")
			break
		}
	}
	if pairs := destinationPairs(model.Spec.FileDestinations); len(pairs) > 0 {
		key += "\n" + strings.Join(pairs, "\n")
	}
	return Compute(key)
}

// destinationPairs renders spec.fileDestinations as sorted
// "source -> destination" lines, the key material that keeps two Models
// renaming files differently out of one cache directory. Models without
// destinations return no pairs and keep their source-only key.
func destinationPairs(destinations map[string]inferencev1alpha1.CacheDestPath) []string {
	if len(destinations) == 0 {
		return nil
	}
	pairs := make([]string, 0, len(destinations))
	for source, dest := range destinations {
		pairs = append(pairs, source+" -> "+string(dest))
	}
	sort.Strings(pairs)
	return pairs
}
