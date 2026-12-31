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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	verify "github.com/defilantech/socair-verify"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	llmkubemetrics "github.com/defilantech/llmkube/internal/metrics"
)

// AttestationMode is how the Model controller treats Socair attestations.
type AttestationMode string

const (
	// AttestationOff ignores attestations (the default).
	AttestationOff AttestationMode = "off"
	// AttestationWarn verifies and reports on the AttestationVerified
	// condition, but never blocks a Model.
	AttestationWarn AttestationMode = "warn"
	// AttestationEnforce fails a Model whose attestation is missing or not
	// admitted, so it never becomes Ready and no InferenceService serves it.
	AttestationEnforce AttestationMode = "enforce"
)

// ConditionAttestationVerified reports the attestation result on a Model when
// the policy is warn or enforce.
const ConditionAttestationVerified = "AttestationVerified"

// attestationRetry is how soon a Model refused for its attestation is looked
// at again. The usual fix is creating or correcting a ConfigMap, which this
// controller does not watch, so a refusal requeues rather than waiting for the
// Model itself to change.
const attestationRetry = time.Minute

// AttestationPolicy is the operator-configured policy for Model attestations.
type AttestationPolicy struct {
	Mode AttestationMode
	// TrustedKeys is the ConfigMap whose values under keys ending in ".pub"
	// are the PEM Ed25519 public keys whose signatures are trusted.
	TrustedKeys types.NamespacedName
	// AllowConditions admits an authorized_with_conditions attestation (some
	// checks NOT_TESTED, accepted by a named person) as well as authorized.
	AllowConditions bool
	// MaxAge, when positive, refuses an attestation issued longer ago.
	MaxAge time.Duration
}

// ParseAttestationMode validates the --model-attestation flag.
func ParseAttestationMode(s string) (AttestationMode, error) {
	switch m := AttestationMode(strings.ToLower(strings.TrimSpace(s))); m {
	case "", AttestationOff:
		return AttestationOff, nil
	case AttestationWarn, AttestationEnforce:
		return m, nil
	}
	return "", fmt.Errorf("invalid --model-attestation %q: want off, warn, or enforce", s)
}

// checkAttestation applies the attestation policy before any source is
// fetched. It runs on every reconcile, ahead of the Ready short-circuit, so a
// key removed from the trusted set or an attestation replaced in its
// ConfigMap takes effect on the next reconcile.
//
// The gate is in the controller rather than an admission webhook because the
// Model webhooks are failurePolicy=Ignore: an unreachable webhook would let an
// unattested Model through. The spec fields it reads (sha256, attestation) are
// client-controlled; everything that decides admission (the trusted keys and
// the policy) is operator-controlled.
func (r *ModelReconciler) checkAttestation(ctx context.Context, model *inferencev1alpha1.Model) (handled bool, result ctrl.Result, err error) {
	p := r.Attestation
	// The attestation is this Model's file list, so it is verified in every
	// mode: warn and off have no unattested list to go on with.
	if model.Spec.FilesFrom == inferencev1alpha1.FilesFromAttestation {
		return r.resolveAttestedFiles(ctx, model)
	}
	if p.Mode == "" || p.Mode == AttestationOff {
		clearErr := r.clearAttestedFiles(ctx, model)
		return clearErr != nil, ctrl.Result{}, clearErr
	}
	logger := log.FromContext(ctx)

	att, set, rejectErr := r.admitAttestation(ctx, model)
	if rejectErr == nil && set != nil && p.Mode == AttestationEnforce {
		return r.adoptAttestedFiles(ctx, model, att, set)
	}
	if clearErr := r.clearAttestedFiles(ctx, model); clearErr != nil {
		return true, ctrl.Result{}, clearErr
	}
	if rejectErr == nil && set != nil {
		// Pinning the files would let a changed one fail its download, and warn
		// never blocks. Unpinned, nothing checks them, so this is not Verified.
		msg := verifiedMessage(att) + "; spec.files has globs or files without a spec.fileSha256 digest, which are checked against the attestation only in enforce mode"
		if !conditionIs(model, ConditionAttestationVerified, metav1.ConditionUnknown, msg) {
			if statusErr := r.updateStatus(ctx, model, ConditionAttestationVerified, metav1.ConditionUnknown, "FilesNotPinned", msg); statusErr != nil {
				return true, ctrl.Result{}, statusErr
			}
		}
		return false, ctrl.Result{}, nil
	}
	if rejectErr == nil {
		msg := verifiedMessage(att)
		if !conditionIs(model, ConditionAttestationVerified, metav1.ConditionTrue, msg) {
			if statusErr := r.updateStatus(ctx, model, ConditionAttestationVerified, metav1.ConditionTrue, "Verified", msg); statusErr != nil {
				return true, ctrl.Result{}, statusErr
			}
		}
		return false, ctrl.Result{}, nil
	}

	if p.Mode == AttestationWarn {
		msg := attestationRejectedMessage(rejectErr)
		logger.Info("model attestation not admitted (warn mode, not blocking)", "reason", rejectErr.Error())
		if !conditionIs(model, ConditionAttestationVerified, metav1.ConditionFalse, msg) {
			if statusErr := r.updateStatus(ctx, model, ConditionAttestationVerified, metav1.ConditionFalse, inferencev1alpha1.ReasonModelAttestationRejected, msg); statusErr != nil {
				return true, ctrl.Result{}, statusErr
			}
		}
		return false, ctrl.Result{}, nil
	}

	return r.refuseAttestation(ctx, model, rejectErr)
}

// refuseAttestation fails the Model with rejectErr as the reason and requeues.
func (r *ModelReconciler) refuseAttestation(ctx context.Context, model *inferencev1alpha1.Model, rejectErr error) (handled bool, result ctrl.Result, err error) {
	log.FromContext(ctx).Error(rejectErr, "model refused by attestation policy")
	msg := attestationRejectedMessage(rejectErr)
	llmkubemetrics.ReconcileTotal.WithLabelValues("model", "error").Inc()
	model.Status.Phase = PhaseFailed
	setCondition(model, ConditionAttestationVerified, metav1.ConditionFalse, inferencev1alpha1.ReasonModelAttestationRejected, msg)
	if statusErr := r.updateStatus(ctx, model, ConditionDegraded, metav1.ConditionTrue, inferencev1alpha1.ReasonModelAttestationRejected, msg); statusErr != nil {
		return true, ctrl.Result{}, statusErr
	}
	return true, ctrl.Result{RequeueAfter: attestationRetry}, nil
}

func attestationRejectedMessage(rejectErr error) string {
	return "attestation rejected: " + rejectErr.Error()
}

func verifiedMessage(att *verify.Attestation) string {
	return fmt.Sprintf("signed by trusted key %s, state %s, attestation %s", shortKeyID(att.KeyID), att.State, att.DocumentID)
}

// admitAttestation loads the trusted keys and the Model's attestation and
// applies the policy. Every error names what to fix.
//
// Single-file Models bind the attestation subject to spec.sha256. Multi-file
// Models (spec.files or spec.mmproj) bind a Socair model-directory attestation:
// every staged file must be in the attested directory, with the digest
// spec.fileSha256 pins it to. When spec.files holds a glob or a file without a
// digest, the returned set is what it resolves to in the attested directory;
// the set is nil when the spec already pins every file.
func (r *ModelReconciler) admitAttestation(ctx context.Context, model *inferencev1alpha1.Model) (*verify.Attestation, *inferencev1alpha1.AttestedFileSet, error) {
	multiFile := len(model.Spec.Files) > 0 || model.Spec.Mmproj != ""
	var staged []string
	if multiFile {
		var err error
		staged, err = validateMultiFileAttestationSpec(model)
		if err != nil {
			return nil, nil, err
		}
	} else if model.Spec.SHA256 == "" {
		return nil, nil, fmt.Errorf("the attestation policy requires spec.sha256, the digest the attestation must be for")
	}
	policy, envelope, err := r.loadAttestation(ctx, model)
	if err != nil {
		return nil, nil, err
	}
	if !multiFile {
		att, err := policy.Admit(envelope, model.Spec.SHA256)
		return att, nil, err
	}
	if specPinsEveryFile(model, staged) {
		att, err := admitDirectoryAttestation(policy, envelope, staged, model.Spec.FileSHA256)
		return att, nil, err
	}
	att, err := admitDirectoryAttestation(policy, envelope, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	set, err := attestedSpecFiles(model, att)
	if err != nil {
		return nil, nil, err
	}
	return att, set, nil
}

// loadAttestation reads the operator's trusted keys and the Model's envelope,
// and returns the policy to admit the envelope with.
func (r *ModelReconciler) loadAttestation(ctx context.Context, model *inferencev1alpha1.Model) (verify.Policy, []byte, error) {
	var none verify.Policy
	if model.Spec.Attestation == nil {
		return none, nil, fmt.Errorf("spec.attestation is not set; sign the model's Socair report with `socair sign` and reference the envelope from a ConfigMap")
	}
	reader := r.attestationReader()

	var keysCM corev1.ConfigMap
	if err := reader.Get(ctx, r.Attestation.TrustedKeys, &keysCM); err != nil {
		return none, nil, fmt.Errorf("read trusted keys ConfigMap %s: %w", r.Attestation.TrustedKeys, err)
	}
	var pems [][]byte
	for k, v := range keysCM.Data {
		if strings.HasSuffix(k, ".pub") {
			pems = append(pems, []byte(v))
		}
	}
	for k, v := range keysCM.BinaryData {
		if strings.HasSuffix(k, ".pub") {
			pems = append(pems, v)
		}
	}
	ring, err := verify.ParseKeyring(pems...)
	if err != nil {
		return none, nil, fmt.Errorf("trusted keys ConfigMap %s: %w", r.Attestation.TrustedKeys, err)
	}

	ref := model.Spec.Attestation.ConfigMapKeyRef
	var envCM corev1.ConfigMap
	if err := reader.Get(ctx, types.NamespacedName{Namespace: model.Namespace, Name: ref.Name}, &envCM); err != nil {
		return none, nil, fmt.Errorf("read attestation ConfigMap %s/%s: %w", model.Namespace, ref.Name, err)
	}
	envelope, ok := envCM.Data[ref.Key]
	if !ok {
		b, bok := envCM.BinaryData[ref.Key]
		if !bok {
			return none, nil, fmt.Errorf("attestation ConfigMap %s/%s has no key %q", model.Namespace, ref.Name, ref.Key)
		}
		envelope = string(b)
	}

	policy := verify.Policy{Keys: ring, AllowConditions: r.Attestation.AllowConditions, MaxAge: r.Attestation.MaxAge}
	return policy, []byte(envelope), nil
}

// validateMultiFileAttestationSpec checks that every file a multi-file Model
// stages can be bound to an entry in a Socair model-directory attestation:
// repo-relative paths or globs, and no destination renaming (Socair classifies
// and checks files by path and extension). It returns the entries to bind.
func validateMultiFileAttestationSpec(model *inferencev1alpha1.Model) ([]string, error) {
	if !verifiesStagedFiles(model.Spec.Source) {
		return nil, fmt.Errorf("the operator does not check the files of spec.source %q against their digests, so an attestation cannot vouch for them: use a Hugging Face repository, its HF_ENDPOINT mirror or an s3:// source", model.Spec.Source)
	}
	if len(model.Spec.Files) == 0 {
		return nil, fmt.Errorf("the attestation policy requires spec.files when spec.mmproj is set, so every staged file is matched to an attested one")
	}
	if len(model.Spec.FileDestinations) > 0 {
		return nil, fmt.Errorf("spec.fileDestinations is not supported with model attestations: renaming staged files changes the directory layout Socair scanned")
	}

	entries := make([]string, 0, len(model.Spec.Files)+1)
	seen := make(map[string]bool, len(model.Spec.Files)+1)
	for _, f := range model.Spec.Files {
		if seen[f] {
			continue
		}
		seen[f] = true
		entries = append(entries, f)
	}
	if model.Spec.Mmproj != "" && !seen[model.Spec.Mmproj] {
		entries = append(entries, model.Spec.Mmproj)
	}

	for _, entry := range entries {
		if err := validateAttestedFilePath(entry); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// verifiesStagedFiles reports whether the operator downloads a multi-file
// Model's files from source one by one, comparing each with its digest. An
// oci://, pvc:// or local source is mounted as it is, so a digest adopted from
// an attestation would never be compared with the bytes that are served. It
// lists the sources that qualify, so that a new kind is refused until it does.
func verifiesStagedFiles(source string) bool {
	return isHFRepoSource(source) || isS3Source(source) || isRemoteHTTPSource(source)
}

// specPinsEveryFile reports whether spec.files and spec.fileSha256 alone say
// what to stage: concrete paths, each with a digest.
func specPinsEveryFile(model *inferencev1alpha1.Model, entries []string) bool {
	for _, entry := range entries {
		if hasGlob(entry) || strings.TrimSpace(string(model.Spec.FileSHA256[entry])) == "" {
			return false
		}
	}
	return true
}

// validateAttestedFilePath rejects explicit URLs and non-canonical paths in
// spec.files / spec.mmproj: every entry is matched against the repo-relative
// paths of Socair's directory manifest.
func validateAttestedFilePath(entry string) error {
	if entry == "" {
		return fmt.Errorf("spec.files contains an empty entry")
	}
	if strings.Contains(entry, "://") {
		return fmt.Errorf("explicit URL %q in spec.files is not supported with model attestations: use repo-relative paths against spec.source so each entry matches the attested directory", entry)
	}
	if strings.ContainsAny(entry, "\\\r\n\t ") || strings.HasPrefix(entry, "/") || path.Clean(entry) != entry || entry == "." || entry == ".." || strings.HasPrefix(entry, "../") {
		return fmt.Errorf("staged file %q must be a clean repo-relative path to match an attested model directory", entry)
	}
	return nil
}

// attestedDirPredicate is the directory-file portion of a verified Socair
// report predicate (socair.report/v1).
type attestedDirPredicate struct {
	Artifact struct {
		Format      string            `json:"format"`
		RepoURL     string            `json:"repo_url"`
		CommitOrTag string            `json:"commit_or_tag"`
		CommitSHA   string            `json:"commit_sha"`
		Files       []attestedDirFile `json:"files"`
	} `json:"artifact"`
}

// attestedDirFile mirrors Socair's report.ArtifactFile JSON schema.
type attestedDirFile struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Role      string `json:"role"`
}

// admitDirectoryAttestation verifies env as a Socair model-directory
// attestation, confirms its artifact.files list hashes to the signed subject
// digest (socair.modeldir/v1), applies policy (AllowConditions, MaxAge), and
// checks that every staged file's pinned SHA-256 matches the attested file.
func admitDirectoryAttestation(
	policy verify.Policy,
	env []byte,
	staged []string,
	fileSHA256 map[string]inferencev1alpha1.SHA256Digest,
) (*verify.Attestation, error) {
	// Verify the Ed25519 signature and statement schema before parsing
	// untrusted predicate JSON.
	verified, err := verify.Verify(env, policy.Keys)
	if err != nil {
		return nil, err
	}
	attestedFiles, dirDigest, err := parseAttestedDirFiles(verified.Predicate)
	if err != nil {
		return nil, err
	}
	// Policy.Admit checks that the signed subject digest equals dirDigest
	// (binding artifact.files to the attested subject) alongside AllowConditions
	// and MaxAge.
	admitted, err := policy.Admit(env, dirDigest)
	if err != nil {
		return nil, err
	}
	for _, entry := range staged {
		attestedSHA, ok := attestedFiles[entry]
		if !ok {
			return nil, fmt.Errorf("staged file %q is not in the attested model directory", entry)
		}
		pinnedSHA := strings.ToLower(strings.TrimSpace(string(fileSHA256[entry])))
		if pinnedSHA != attestedSHA {
			return nil, fmt.Errorf("spec.fileSha256[%q] is %s, but the attestation is for %s", entry, pinnedSHA, attestedSHA)
		}
	}
	return admitted, nil
}

// parseAttestedDirFiles extracts artifact.files from a verified Socair report
// predicate, validates every entry, and returns both the path->sha256 map and
// the canonical socair.modeldir/v1 manifest digest.
func parseAttestedDirFiles(predicate []byte) (map[string]string, string, error) {
	var pred attestedDirPredicate
	if err := json.Unmarshal(predicate, &pred); err != nil {
		return nil, "", fmt.Errorf("decode Socair report predicate: %w", err)
	}
	if len(pred.Artifact.Files) == 0 {
		return nil, "", fmt.Errorf("attestation is for a single file, not a model directory (artifact.files is empty); scan the model directory with `socair scan <dir>`")
	}

	files := make([]attestedDirFile, len(pred.Artifact.Files))
	copy(files, pred.Artifact.Files)
	byPath := make(map[string]string, len(files))
	for i := range files {
		f := &files[i]
		if f.Path == "" || strings.ContainsAny(f.Path, "\r\n") {
			return nil, "", fmt.Errorf("attested directory contains an invalid file path %q", f.Path)
		}
		if f.SizeBytes < 0 {
			return nil, "", fmt.Errorf("attested file %q has negative size %d", f.Path, f.SizeBytes)
		}
		sha := strings.ToLower(strings.TrimSpace(f.SHA256))
		if !isLowerHex64(sha) {
			return nil, "", fmt.Errorf("attested file %q has invalid sha256 %q", f.Path, f.SHA256)
		}
		f.SHA256 = sha
		if _, dup := byPath[f.Path]; dup {
			return nil, "", fmt.Errorf("attested directory lists duplicate path %q", f.Path)
		}
		byPath[f.Path] = sha
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return byPath, socairModelDirDigest(files), nil
}

// socairModelDirDigest computes Socair's canonical directory manifest digest
// (github.com/defilantech/socair/internal/modeldir.Digest):
//
//	socair.modeldir/v1\n
//	<sha256 hex> <size> <path>\n   (sorted by path bytes)
func socairModelDirDigest(sortedFiles []attestedDirFile) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "socair.modeldir/v1\n")
	for _, f := range sortedFiles {
		_, _ = fmt.Fprintf(h, "%s %d %s\n", f.SHA256, f.SizeBytes, f.Path)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// attestationReader reads the two ConfigMaps uncached when the manager's API
// reader is wired, so the controller does not hold an informer over every
// ConfigMap in the cluster.
func (r *ModelReconciler) attestationReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func shortKeyID(id string) string {
	if len(id) > 16 {
		return id[:16]
	}
	return id
}

// conditionIs reports whether the Model already carries this condition, so a
// steady-state reconcile does not rewrite status every time.
func conditionIs(model *inferencev1alpha1.Model, condType string, status metav1.ConditionStatus, message string) bool {
	for _, c := range model.Status.Conditions {
		if c.Type == condType {
			return c.Status == status && c.Message == message && c.ObservedGeneration == model.Generation
		}
	}
	return false
}

// setCondition sets a condition in memory; the caller persists it with the
// next status update.
func setCondition(model *inferencev1alpha1.Model, condType string, status metav1.ConditionStatus, reason, message string) {
	cond := metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: model.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}
	for i, c := range model.Status.Conditions {
		if c.Type == condType {
			model.Status.Conditions[i] = cond
			return
		}
	}
	model.Status.Conditions = append(model.Status.Conditions, cond)
}
