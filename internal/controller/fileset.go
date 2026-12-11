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
	"fmt"
	"net/url"
	"path"
	"strings"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// stagedNameFor returns the cache-relative name a file entry stages under:
// its spec.fileDestinations destination when declared, else the name
// fileEntryPath derives from the entry. Digest maps and destination-keyed
// lookups agree on it, so a pinned file keeps its digest when renamed.
func stagedNameFor(model *inferencev1alpha1.Model, entry string) string {
	if dest, ok := model.Spec.FileDestinations[entry]; ok {
		return string(dest)
	}
	name, _ := fileEntryPath(entry)
	return name
}

// StagingPlan describes the resolved set of model files to stage from a source.
type StagingPlan struct {
	// Primary is the first file, passed to the runtime as the model path.
	Primary string
	// Files is the ordered, deduplicated list of all files to stage, by their
	// cache-relative destinations.
	Files []string
	// Sources maps cache-relative destinations to explicitly supplied sources:
	// the absolute URL for URL file entries, or the original repo-relative
	// path for entries renamed through spec.fileDestinations.
	Sources map[string]string
	// Mmproj is the multimodal projector file, if set.
	Mmproj string
	// MmprojDest is the mmproj's cache-relative destination. It equals Mmproj
	// when spec.fileDestinations does not rename it, and "" with Mmproj.
	MmprojDest string
}

// ResolveFileSet turns declared spec.files, spec.mmproj and
// spec.fileDestinations into a staging plan. It validates the primary file
// resolves to exactly one match, expands globs against repoFileList, applies
// per-file destinations, deduplicates entries, and appends mmproj if present.
// destinations maps a source entry (a spec.files element or spec.mmproj) to
// the cache-relative path it stages to; an entry with no destination keeps the
// path it derives from its source today.
func ResolveFileSet(files []string, mmproj string, repoFileList []string, destinations map[string]inferencev1alpha1.CacheDestPath) (*StagingPlan, error) {
	if len(files) == 0 && mmproj == "" {
		return nil, nil
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("spec.files must include a primary model file when spec.mmproj is set")
	}
	if len(destinations) > 0 {
		if err := validateFileDestinations(destinations, files, mmproj); err != nil {
			return nil, err
		}
	}

	primaryMatches, err := expandFilePattern(files[0], repoFileList)
	if err != nil {
		return nil, fmt.Errorf("resolve primary file %q: %w", files[0], err)
	}
	if len(primaryMatches) != 1 {
		return nil, fmt.Errorf("primary file %q must resolve to exactly one file, matched %d", files[0], len(primaryMatches))
	}

	seen := map[string]string{}
	var sources map[string]string
	resolved := make([]string, 0, len(files)+1)
	for _, entry := range files {
		if len(destinations) > 0 && hasGlob(entry) {
			return nil, fmt.Errorf("spec.fileDestinations needs concrete file paths, got glob %q", entry)
		}
		matches, err := expandFilePattern(entry, repoFileList)
		if err != nil {
			return nil, fmt.Errorf("resolve file %q: %w", entry, err)
		}
		for _, match := range matches {
			name, err := stagedEntryName(entry, match, destinations)
			if err != nil {
				return nil, err
			}
			if previous, ok := seen[path.Clean(name)]; ok {
				if previous != match {
					return nil, fmt.Errorf("files %q and %q stage to the same path %q", previous, match, name)
				}
				continue
			}
			seen[path.Clean(name)] = match
			if name != match {
				if sources == nil {
					sources = make(map[string]string)
				}
				sources[name] = match
			}
			resolved = append(resolved, name)
		}
	}

	mmprojDest := mmproj
	if dest, ok := destinations[mmproj]; ok && mmproj != "" {
		mmprojDest = string(dest)
	}
	if mmproj != "" {
		if err := validateMmprojDestination(mmproj, mmprojDest, repoFileList); err != nil {
			return nil, err
		}
		if original, ok := seen[path.Clean(mmprojDest)]; ok && original != mmproj {
			return nil, fmt.Errorf("spec.mmproj conflicts with file %q", original)
		} else if !ok {
			resolved = append(resolved, mmprojDest)
			if mmprojDest != mmproj {
				if sources == nil {
					sources = make(map[string]string)
				}
				sources[mmprojDest] = mmproj
			}
		}
	}

	if err := checkStagedDirectoryCollisions(resolved); err != nil {
		return nil, err
	}

	return &StagingPlan{Primary: resolved[0], Files: resolved, Sources: sources, Mmproj: mmproj, MmprojDest: mmprojDest}, nil
}

// checkStagedDirectoryCollisions fails when a staged path is the directory
// another staged file needs: {"a.gguf": "sub"} beside "sub/b.gguf" resolves
// to [sub sub/b.gguf], and only fails inside the downloader when the
// directory write lands on the staged file. Fail the Model here with a
// clear message instead.
func checkStagedDirectoryCollisions(resolved []string) error {
	for _, name := range resolved {
		for _, other := range resolved {
			if name != other && strings.HasPrefix(other, name+"/") {
				return fmt.Errorf("staged paths %q and %q collide: %q cannot be both a file and a directory", name, other, name)
			}
		}
	}
	return nil
}

// stagedEntryName returns the cache-relative name a repo match stages under:
// its spec.fileDestinations destination when the entry declared one, else the
// path the match derives from.
func stagedEntryName(entry, match string, destinations map[string]inferencev1alpha1.CacheDestPath) (string, error) {
	name, err := fileEntryPath(match)
	if err != nil {
		return "", err
	}
	if dest, ok := destinations[entry]; ok {
		name = string(dest)
	}
	return name, nil
}

// validateMmprojDestination re-checks the mmproj and its destination where
// the files loop checks its entries: the source must be a concrete repo path
// the listing knows, and the destination a safe cache-relative path.
func validateMmprojDestination(mmproj, mmprojDest string, repoFileList []string) error {
	if err := validateRepoRelativePath(mmproj); err != nil {
		return fmt.Errorf("spec.mmproj: %w", err)
	}
	if hasGlob(mmproj) {
		return fmt.Errorf("spec.mmproj must be a concrete repo-relative path, got glob %q", mmproj)
	}
	if len(repoFileList) > 0 && !containsString(repoFileList, mmproj) {
		return fmt.Errorf("spec.mmproj %q was not found in repository file list", mmproj)
	}
	if err := validateDestinationPath(mmprojDest); err != nil {
		return fmt.Errorf("spec.fileDestinations[%q]: %w", mmproj, err)
	}
	return nil
}

// validateFileDestinations re-checks at resolution time what admission already
// enforces, so a stale object or a client that bypassed the API server's CEL
// rules never stages to a path its spec never named. It mirrors the
// fileSha256 re-check in validateMultiFileStagingSource (#1978).
func validateFileDestinations(destinations map[string]inferencev1alpha1.CacheDestPath, files []string, mmproj string) error {
	for entry, dest := range destinations {
		if entry == "" {
			return fmt.Errorf("spec.fileDestinations has an empty key")
		}
		if !containsString(files, entry) && !(mmproj != "" && entry == mmproj) {
			return fmt.Errorf("spec.fileDestinations key %q does not name a spec.files entry or spec.mmproj", entry)
		}
		if err := validateDestinationPath(string(dest)); err != nil {
			return fmt.Errorf("spec.fileDestinations[%q]: %w", entry, err)
		}
	}
	return nil
}

// planHasRenames reports whether the plan stages a file under a name its
// source spelling does not derive: a spec.fileDestinations rename. A URL
// entry renames only when its destination differs from the name the URL
// derives, so a mixed set without renames — and any Model without
// destinations — keeps the fingerprint it had before spec.fileDestinations
// existed, and upgrading the operator does not re-run its completed
// prefetches.
func planHasRenames(plan *StagingPlan) bool {
	for name, source := range plan.Sources {
		if !strings.Contains(source, "://") {
			// A repo-relative source is a rename by construction:
			// resolution only records one when the staged name differs.
			if source != name {
				return true
			}
			continue
		}
		derived, err := fileEntryPath(source)
		if err != nil {
			// Unreachable for a resolved plan; fail closed toward a
			// re-stage rather than a layout the fingerprint cannot see.
			return true
		}
		if derived != name {
			return true
		}
	}
	return plan.Mmproj != "" && plan.MmprojDest != plan.Mmproj
}

// validateDestinationPath rejects destinations that could escape the model's
// cache directory or break the cache layout: an empty path, an empty segment
// (a leading, trailing, or doubled "/"), a segment beginning with "." (which
// covers ".", ".." and dotfiles), and any whitespace. It mirrors the
// CacheDestPath pattern segment for segment, so admission and resolution
// refuse the same values; resolution re-checks fail-closed for a stale object
// that bypassed the API server's schema.
func validateDestinationPath(dest string) error {
	if dest == "" {
		return fmt.Errorf("invalid destination path %q", dest)
	}
	for _, segment := range strings.Split(dest, "/") {
		if segment == "" || strings.HasPrefix(segment, ".") || strings.ContainsAny(segment, " \t\r\n\f") {
			return fmt.Errorf("invalid destination path %q", dest)
		}
	}
	return nil
}

// validateRepoRelativePath rejects empty, absolute, and path-traversal paths.
func validateRepoRelativePath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.ContainsAny(p, "\t\r\n") {
		return fmt.Errorf("invalid repo-relative path %q", p)
	}
	return nil
}

func expandFilePattern(entry string, repoFileList []string) ([]string, error) {
	if strings.Contains(entry, "://") {
		if _, err := fileEntryPath(entry); err != nil {
			return nil, err
		}
		return []string{entry}, nil
	}
	if err := validateRepoRelativePath(entry); err != nil {
		return nil, err
	}
	if !hasGlob(entry) {
		// When repoFileList is nil or empty we skip existence validation.
		// The controller may call ResolveFileSet before HF listing completes.
		if len(repoFileList) > 0 && !containsString(repoFileList, entry) {
			return nil, fmt.Errorf("file %q was not found in repository file list", entry)
		}
		return []string{entry}, nil
	}

	if repoFileList == nil {
		return nil, fmt.Errorf("glob pattern %q requires a repository listing, which only an hf://, huggingface.co, or HF_ENDPOINT mirror repo source provides: use explicit file paths", entry)
	}

	matches := make([]string, 0)
	for _, candidate := range repoFileList {
		matched, err := path.Match(entry, candidate)
		if err != nil {
			return nil, fmt.Errorf("glob %q: %w", entry, err)
		}
		if matched {
			matches = append(matches, candidate)
		}
	}
	// A secondary glob that matches zero files is not an error when a repository
	// file listing is available. Without a listing, globs are rejected above so
	// production reconcile does not silently skip typoed patterns.
	return matches, nil
}

// stagedCachePath returns the absolute cache path for a repo-relative file.
func stagedCachePath(modelDir string, repoRelative string) string {
	return path.Join(modelDir, repoRelative)
}

// hasGlob reports whether value contains path.Match wildcard characters.
// The set covers the three patterns recognized by path.Match: * (match any
// sequence), ? (match any single character), and [ (start character class).
func hasGlob(value string) bool {
	return strings.ContainsAny(value, "*?[")
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

// fileEntryPath preserves HF repository paths and S3 keys; other HTTP files
// use their basename. URLs never become filesystem paths themselves.
func fileEntryPath(entry string) (string, error) {
	if !strings.Contains(entry, "://") {
		return entry, validateRepoRelativePath(entry)
	}
	u, err := url.Parse(entry)
	if err != nil {
		return "", fmt.Errorf("invalid file URL %q: %w", entry, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "s3") || u.Host == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(entry, "\t\r\n") {
		return "", fmt.Errorf("file entry must be an http(s) or s3 object URL: %q", entry)
	}
	name := path.Base(u.Path)
	if u.Scheme == "s3" {
		name = strings.TrimPrefix(u.Path, "/")
	} else if isHuggingFaceURL(entry) {
		parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 5)
		if len(parts) != 5 || parts[2] != "resolve" {
			return "", fmt.Errorf("HuggingFace file URL must name a /resolve/revision/file: %q", entry)
		}
		name = parts[4]
	}
	if strings.HasSuffix(u.Path, "/") || name == "." || hasGlob(name) {
		return "", fmt.Errorf("file URL must name a concrete file: %q", entry)
	}
	if err := validateRepoRelativePath(name); err != nil {
		return "", err
	}
	return name, nil
}

// entries returns the plan's source entries: the explicit source for every
// destination that carries one, the destination itself otherwise. It is the
// spec.files spelling of the plan, so a caller that stages from the entries
// re-resolves to the same layout.
func (p *StagingPlan) entries() []string {
	entries := append([]string(nil), p.Files...)
	for i, name := range entries {
		if source, ok := p.Sources[name]; ok {
			entries[i] = source
		}
	}
	return entries
}

// fetchURL returns the URL the file staged at name is fetched from. A source
// that is already absolute (a URL file entry) is used as-is; a repo-relative
// source (a renamed entry) and a destination with no explicit source both
// resolve against base, the repo or bucket prefix the plan stages from.
func (p *StagingPlan) fetchURL(name, base string) string {
	source := p.Sources[name]
	switch {
	case source == "":
		return strings.TrimRight(base, "/") + "/" + name
	case strings.Contains(source, "://"):
		return source
	default:
		return strings.TrimRight(base, "/") + "/" + source
	}
}

// originNames returns, per staged file, the name to look up in a repository
// listing: the source's repo path for renamed entries, the derived repo path
// for URL entries, and the destination itself when no rename applies. It is
// what a listing can size; plan.Files holds the destinations, which a renamed
// file's listing does not know.
func (p *StagingPlan) originNames() []string {
	names := make([]string, 0, len(p.Files))
	for _, name := range p.Files {
		source, ok := p.Sources[name]
		if !ok {
			names = append(names, name)
			continue
		}
		if strings.Contains(source, "://") {
			if derived, err := fileEntryPath(source); err == nil {
				names = append(names, derived)
				continue
			}
		}
		names = append(names, source)
	}
	return names
}
