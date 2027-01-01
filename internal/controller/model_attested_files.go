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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	verify "github.com/defilantech/socair-verify"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// Files taken from a Socair model-directory attestation (#2137): all of them
// for spec.filesFrom: Attestation, or, under the enforce policy, what the globs
// and undigested entries of spec.files resolve to in it.
//
// The Model controller verifies the envelope and records the resolved set in
// status.attestedFiles. Everything downstream (staging, prefetch, the cache
// key, the serving pods) reads the Model through WithAttestedFiles, which puts
// that set where spec.source, spec.files and spec.fileSha256 are read, so the
// downloaders pin and verify it exactly as they do a hand-written list.

// maxAttestedFiles is spec.files' MaxItems: the downloaders are sized for it.
const maxAttestedFiles = 256

// roleCode is the role Socair's report gives a file a loader would execute.
const roleCode = "code"

var (
	gitCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	ggufShardPattern = regexp.MustCompile(`-(\d{5})-of-\d{5}\.gguf$`)
)

// resolveAttestedFiles verifies the attestation of a spec.filesFrom:
// Attestation Model and adopts the file set it lists. A rejected attestation
// fails the Model whatever the policy mode.
func (r *ModelReconciler) resolveAttestedFiles(ctx context.Context, model *inferencev1alpha1.Model) (handled bool, result ctrl.Result, err error) {
	att, set, rejectErr := r.admitAttestedFiles(ctx, model)
	if rejectErr != nil {
		return r.refuseAttestation(ctx, model, rejectErr)
	}
	return r.adoptAttestedFiles(ctx, model, att, set)
}

// adoptAttestedFiles records an admitted attestation's file set in status and
// puts it in the in-memory spec for the rest of the reconcile.
func (r *ModelReconciler) adoptAttestedFiles(ctx context.Context, model *inferencev1alpha1.Model, att *verify.Attestation, set *inferencev1alpha1.AttestedFileSet) (handled bool, result ctrl.Result, err error) {
	msg := verifiedMessage(att)
	changed := recordAttestedFiles(model, set)
	if changed || !conditionIs(model, ConditionAttestationVerified, metav1.ConditionTrue, msg) {
		if statusErr := r.updateStatus(ctx, model, ConditionAttestationVerified, metav1.ConditionTrue, "Verified", msg); statusErr != nil {
			return true, ctrl.Result{}, statusErr
		}
	}
	model.Spec = model.WithAttestedFiles().Spec
	return false, ctrl.Result{}, nil
}

// recordAttestedFiles stores set in the Model's status and reports whether that
// changed it. A different source or file list means whatever the status says was
// staged is not this set, so the Model stops being Ready until it is resolved
// again; replacing the attestation does not change the Model's generation, so
// nothing else would notice.
func recordAttestedFiles(model *inferencev1alpha1.Model, set *inferencev1alpha1.AttestedFileSet) bool {
	previous := model.Status.AttestedFiles
	sameFiles := previous != nil && previous.Source == set.Source && slices.Equal(previous.Files, set.Files)
	if sameFiles && previous.DocumentID == set.DocumentID && previous.ObservedGeneration == set.ObservedGeneration {
		return false
	}
	if !sameFiles {
		forgetStagedFiles(model)
	}
	model.Status.AttestedFiles = set
	return true
}

// clearAttestedFiles drops a set the Model no longer takes its files from. It
// is written at once: a Model that is otherwise settled writes no status, and
// its services would keep the old set.
func (r *ModelReconciler) clearAttestedFiles(ctx context.Context, model *inferencev1alpha1.Model) error {
	if model.Status.AttestedFiles == nil {
		return nil
	}
	model.Status.AttestedFiles = nil
	forgetStagedFiles(model)
	return r.writeStatus(ctx, model)
}

// forgetStagedFiles takes the Model out of Ready until its files are resolved
// again.
func forgetStagedFiles(model *inferencev1alpha1.Model) {
	model.Status.Phase = "Pending"
	model.Status.CacheKey = ""
	model.Status.StagedFiles = nil
	model.Status.Size = ""
	model.Status.GGUF = nil
}

// admitAttestedFiles applies the attestation policy to the Model's envelope and
// returns the file set it lists. The envelope is verified before anything in it
// is read. Every error names what to fix.
func (r *ModelReconciler) admitAttestedFiles(ctx context.Context, model *inferencev1alpha1.Model) (*verify.Attestation, *inferencev1alpha1.AttestedFileSet, error) {
	if r.Attestation.TrustedKeys.Name == "" {
		return nil, nil, fmt.Errorf("spec.filesFrom: Attestation needs the operator's trusted keys to verify the file list, whatever the policy mode: set --model-attestation-trusted-keys (chart value modelAttestation.trustedKeysConfigMap)")
	}
	if err := validateFilesFromAttestation(&model.Spec); err != nil {
		return nil, nil, err
	}
	policy, envelope, err := r.loadAttestation(ctx, model)
	if err != nil {
		return nil, nil, err
	}
	att, err := admitDirectoryAttestation(policy, envelope, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	set, err := attestedFileSet(model, att)
	if err != nil {
		return nil, nil, err
	}
	return att, set, nil
}

// validateFilesFromAttestation re-checks what admission enforces, for an object
// stored before the CEL rules or written past them: a field that would
// otherwise be silently replaced by the attested set, or a host that would
// download spec.source without it.
func validateFilesFromAttestation(spec *inferencev1alpha1.ModelSpec) error {
	if len(spec.Files) > 0 || len(spec.FileSHA256) > 0 || len(spec.FileDestinations) > 0 || spec.SHA256 != "" {
		return fmt.Errorf("spec.filesFrom: Attestation cannot be combined with spec.files, spec.fileSha256, spec.fileDestinations or spec.sha256: the attestation names the files and their digests")
	}
	if spec.Hardware != nil && spec.Hardware.Accelerator == acceleratorMetal {
		return fmt.Errorf("spec.filesFrom: Attestation requires in-cluster staging: the metal-agent does not stage a file set")
	}
	return nil
}

// attestedFileSet turns a verified and admitted directory attestation into the
// set to stage.
func attestedFileSet(model *inferencev1alpha1.Model, att *verify.Attestation) (*inferencev1alpha1.AttestedFileSet, error) {
	var pred attestedDirPredicate
	if err := json.Unmarshal(att.Predicate, &pred); err != nil {
		return nil, fmt.Errorf("decode Socair report predicate: %w", err)
	}
	artifact := pred.Artifact
	source, err := attestedSource(model.Spec.Source, artifact.RepoURL, artifact.CommitSHA, artifact.CommitOrTag)
	if err != nil {
		return nil, err
	}
	if len(artifact.Files) > maxAttestedFiles {
		return nil, fmt.Errorf("the attestation lists %d files; at most %d can be staged", len(artifact.Files), maxAttestedFiles)
	}
	if err := checkAttestedRoles(artifact.Files, model.Spec.Attestation.AllowCodeFiles); err != nil {
		return nil, err
	}
	files := make([]inferencev1alpha1.AttestedFile, 0, len(artifact.Files))
	for _, f := range artifact.Files {
		if err := validateAttestedStagingPath(f.Path); err != nil {
			return nil, err
		}
		files = append(files, inferencev1alpha1.AttestedFile{
			Path:      f.Path,
			SHA256:    inferencev1alpha1.SHA256Digest(strings.ToLower(strings.TrimSpace(f.SHA256))),
			SizeBytes: f.SizeBytes,
		})
	}
	if m := model.Spec.Mmproj; m != "" && !slices.ContainsFunc(files, func(f inferencev1alpha1.AttestedFile) bool { return f.Path == m }) {
		return nil, fmt.Errorf("spec.mmproj %q is not in the attested model directory", m)
	}
	primary, err := attestedPrimaryFile(artifact.Files, model.Spec.Format, model.Spec.Mmproj)
	if err != nil {
		return nil, err
	}
	// The primary first, as spec.files has it, and the rest by path.
	slices.SortFunc(files, func(a, b inferencev1alpha1.AttestedFile) int {
		switch {
		case a.Path == b.Path:
			return 0
		case a.Path == primary:
			return -1
		case b.Path == primary:
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	return &inferencev1alpha1.AttestedFileSet{
		Source:             source,
		DocumentID:         att.DocumentID,
		Files:              files,
		ObservedGeneration: model.Generation,
	}, nil
}

// attestedSpecFiles resolves spec.files and spec.mmproj within a verified and
// admitted directory attestation: a glob selects from the attested files, never
// from the repository's own listing, and every file gets its attested digest.
// A file the repository has but the attestation does not is therefore never
// staged, and one whose bytes changed fails its download.
func attestedSpecFiles(model *inferencev1alpha1.Model, att *verify.Attestation) (*inferencev1alpha1.AttestedFileSet, error) {
	if model.Spec.Hardware != nil && model.Spec.Hardware.Accelerator == acceleratorMetal {
		return nil, fmt.Errorf("resolving spec.files from the attestation requires in-cluster staging: the metal-agent does not stage a file set")
	}
	var pred attestedDirPredicate
	if err := json.Unmarshal(att.Predicate, &pred); err != nil {
		return nil, fmt.Errorf("decode Socair report predicate: %w", err)
	}
	attested := make(map[string]attestedDirFile, len(pred.Artifact.Files))
	paths := make([]string, 0, len(pred.Artifact.Files))
	for _, f := range pred.Artifact.Files {
		attested[f.Path] = f
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	for _, entry := range model.Spec.Files {
		matches, err := expandFilePattern(entry, paths)
		if err != nil {
			return nil, fmt.Errorf("resolve spec.files in the attested model directory: %w", err)
		}
		// Without an attestation an unmatched glob is skipped with a warning.
		// Here it can hide a file nobody attested.
		if len(matches) == 0 {
			return nil, fmt.Errorf("spec.files pattern %q matches no file in the attested model directory", entry)
		}
	}
	plan, err := ResolveFileSet(model.Spec.Files, model.Spec.Mmproj, paths, nil)
	if err != nil {
		return nil, fmt.Errorf("resolve spec.files in the attested model directory: %w", err)
	}
	if len(plan.Files) > maxAttestedFiles {
		return nil, fmt.Errorf("spec.files resolves to %d attested files; at most %d can be staged", len(plan.Files), maxAttestedFiles)
	}
	files := make([]inferencev1alpha1.AttestedFile, 0, len(plan.Files))
	for _, name := range plan.Files {
		if err := validateAttestedStagingPath(name); err != nil {
			return nil, err
		}
		files = append(files, inferencev1alpha1.AttestedFile{
			Path:      name,
			SHA256:    inferencev1alpha1.SHA256Digest(strings.ToLower(strings.TrimSpace(attested[name].SHA256))),
			SizeBytes: attested[name].SizeBytes,
		})
	}
	// The set replaces spec.fileSha256, so a pin that disagrees with it, or
	// names a file outside it, must not disappear silently.
	for _, name := range slices.Sorted(maps.Keys(model.Spec.FileSHA256)) {
		i := slices.IndexFunc(files, func(f inferencev1alpha1.AttestedFile) bool { return f.Path == name })
		if i < 0 {
			return nil, fmt.Errorf("spec.fileSha256[%q] names a file that spec.files does not stage", name)
		}
		if pin := model.Spec.FileSHA256[name]; !strings.EqualFold(strings.TrimSpace(string(pin)), string(files[i].SHA256)) {
			return nil, fmt.Errorf("spec.fileSha256[%q] is %s, but the attestation is for %s", name, pin, files[i].SHA256)
		}
	}
	return &inferencev1alpha1.AttestedFileSet{
		Source:             model.Spec.Source,
		DocumentID:         att.DocumentID,
		Files:              files,
		ObservedGeneration: model.Generation,
	}, nil
}

// attestedSource checks that spec.source names the attested repository and
// returns it pinned to the attested commit. A mirror is configured with
// HF_ENDPOINT in spec.sourceSecretRef and does not change the repository's
// name, so it needs nothing here.
func attestedSource(source, repoURL, commitSHA, commitOrTag string) (string, error) {
	if !isHFRepoSource(source) {
		return "", fmt.Errorf("spec.filesFrom: Attestation needs spec.source to be a Hugging Face repository (org/name, hf://org/name or its huggingface.co URL), got %q", source)
	}
	repo, revision, err := parseHFSource(source)
	if err != nil {
		return "", fmt.Errorf("spec.source: %w", err)
	}
	if repoURL == "" {
		return "", fmt.Errorf("the attestation names no repository (artifact.repo_url), so its files cannot be matched to spec.source; scan the model with its repository URL and commit")
	}
	attestedRepo, _, err := parseHFSource(repoURL)
	if err != nil || !isHFRepoSource(repoURL) {
		return "", fmt.Errorf("the attested repository %q is not a Hugging Face repository", repoURL)
	}
	if repo != attestedRepo {
		return "", fmt.Errorf("spec.source is repository %q, but the attestation is for %q", repo, attestedRepo)
	}
	if !gitCommitPattern.MatchString(commitSHA) {
		return "", fmt.Errorf("the attestation names no full commit (artifact.commit_sha is %q), so the download cannot be pinned to what was scanned", commitSHA)
	}
	if revision != "" && revision != commitSHA && revision != commitOrTag {
		return "", fmt.Errorf("spec.source pins revision %q, but the attestation is for commit %s", revision, commitSHA)
	}
	return "hf://" + attestedRepo + "@" + commitSHA, nil
}

// checkAttestedRoles refuses files a loader would execute unless the Model
// allows them. A file without a role cannot be told apart from one, so it is
// held to the same rule.
func checkAttestedRoles(files []attestedDirFile, allowCode bool) error {
	if allowCode {
		return nil
	}
	var refused []string
	for _, f := range files {
		if f.Role == roleCode || f.Role == "" {
			refused = append(refused, f.Path)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return fmt.Errorf("the attested directory holds files with the role code, or no role: %s; set spec.attestation.allowCodeFiles to stage them", strings.Join(refused, ", "))
}

// validateAttestedStagingPath rejects an attested path the downloaders cannot
// stage as one literal file. The signer is trusted, but the path still becomes
// a file name in the cache and part of a URL.
func validateAttestedStagingPath(p string) error {
	if err := validateRepoRelativePath(p); err != nil {
		return fmt.Errorf("attested file cannot be staged: %w", err)
	}
	// The shell downloader refuses digest keys that start or end with
	// [[:space:]], which includes \f and \v. IsPrint is false for all of that
	// class but the plain space, and for control characters.
	unprintable := strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) })
	if path.Clean(p) != p || p == "." || hasGlob(p) || unprintable || strings.ContainsAny(p, "\\ ") || strings.Contains(p, "://") {
		return fmt.Errorf("attested file cannot be staged: %q is not a plain repo-relative path", p)
	}
	return nil
}

// attestedPrimaryFile picks the file handed to the runtime, the one spec.files
// lists first. For GGUF that is the model file, or its first shard; a directory
// with several (one per quantization) has no right answer, so the Model has to
// list its files. For the formats a runtime loads as a directory it is the
// root config.json, which places the runtime at the root of the staged set.
func attestedPrimaryFile(files []attestedDirFile, format, mmproj string) (string, error) {
	// By path, so the order of the report's JSON array decides nothing.
	files = slices.SortedFunc(slices.Values(files), func(a, b attestedDirFile) int { return strings.Compare(a.Path, b.Path) })
	if format == "" || format == "gguf" {
		var models []string
		for _, f := range files {
			base := strings.ToLower(path.Base(f.Path))
			if !strings.HasSuffix(base, ".gguf") || f.Path == mmproj || strings.Contains(base, "mmproj") || f.Role == "adapter" {
				continue
			}
			if m := ggufShardPattern.FindStringSubmatch(base); m != nil && m[1] != "00001" {
				continue
			}
			models = append(models, f.Path)
		}
		if len(models) > 1 {
			return "", fmt.Errorf("the attested directory holds more than one GGUF model (%s), and spec.filesFrom stages all of them; list the one to serve in spec.files with spec.fileSha256 instead", strings.Join(models, ", "))
		}
		if len(models) == 1 {
			return models[0], nil
		}
	}
	for _, f := range files {
		if f.Path == "config.json" {
			return f.Path, nil
		}
	}
	for _, f := range files {
		if f.Role == "weights" {
			return f.Path, nil
		}
	}
	return "", fmt.Errorf("the attested directory holds no model file to serve: no root config.json and no file with the role weights")
}

// attestedSize is the total size of the attested set, 0 when there is none.
func attestedSize(model *inferencev1alpha1.Model) int64 {
	var total int64
	if set := model.Status.AttestedFiles; set != nil {
		for _, f := range set.Files {
			total += f.SizeBytes
		}
	}
	return total
}

// writeStatus persists the Model's status and keeps the in-memory spec. The API
// server answers with the stored object, which would put back a spec without
// its attested files in the middle of a reconcile.
func (r *ModelReconciler) writeStatus(ctx context.Context, model *inferencev1alpha1.Model) error {
	if model.Status.AttestedFiles == nil {
		return r.Status().Update(ctx, model)
	}
	spec := model.Spec.DeepCopy()
	err := r.Status().Update(ctx, model)
	model.Spec = *spec
	return err
}

// attestedModelHold says why a service cannot be served from a Ready Model
// whose files come from its attestation, or "" when it can. waiting reports that the
// Model controller will clear it.
func attestedModelHold(isvc *inferencev1alpha1.InferenceService, model *inferencev1alpha1.Model) (msg string, waiting bool) {
	set := model.Status.AttestedFiles
	if set == nil && model.Spec.FilesFrom != inferencev1alpha1.FilesFromAttestation {
		return "", false
	}
	if set == nil || set.ObservedGeneration != model.Generation {
		return fmt.Sprintf("Waiting for Model %q to resolve its attested files", model.Name), true
	}
	// Without the operator's downloader the runtime fetches the repository
	// itself, and nothing checks what it gets against the attestation.
	if !operatorStagesModel(isvc, resolveBackend(isvc)) {
		return fmt.Sprintf("Model %q takes its files from an attestation, which the operator verifies while staging, but this service does not stage its Model: unset spec.skipModelInit, or set spec.stageModel for runtime %q", model.Name, resolveServingRuntime(isvc)), false
	}
	return "", false
}
