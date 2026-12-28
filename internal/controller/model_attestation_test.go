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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	verify "github.com/defilantech/socair-verify"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// The attestations under testdata/socair are real Socair output (socair scan,
// then socair sign), so these specs feed the controller the producer's bytes,
// not envelopes built from the verifier's own types.
func socairFixture(name string) []byte {
	b, err := os.ReadFile(filepath.Join("testdata", "socair", name))
	Expect(err).NotTo(HaveOccurred())
	return b
}

func otherPublicKeyPEM() string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	der, err := x509.MarshalPKIXPublicKey(pub)
	Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// resignFixture mutates the JSON statement inside a fixture DSSE envelope and
// re-signs it with a freshly generated Ed25519 key, returning the new envelope
// and public key PEM.
func resignFixture(env []byte, mutate func(stmt map[string]any)) (string, string) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	Expect(err).NotTo(HaveOccurred())
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	sum := sha256.Sum256(pubDER)
	keyID := hex.EncodeToString(sum[:])

	var e struct {
		PayloadType string `json:"payloadType"`
		Payload     string `json:"payload"`
	}
	Expect(json.Unmarshal(env, &e)).To(Succeed())
	raw, err := base64.StdEncoding.DecodeString(e.Payload)
	Expect(err).NotTo(HaveOccurred())
	var stmt map[string]any
	Expect(json.Unmarshal(raw, &stmt)).To(Succeed())
	if pred, ok := stmt["predicate"].(map[string]any); ok {
		if ver, ok := pred["verification"].(map[string]any); ok {
			ver["signer_key_id"] = keyID
		}
	}
	mutate(stmt)
	newRaw, err := json.Marshal(stmt)
	Expect(err).NotTo(HaveOccurred())

	pae := fmt.Sprintf("DSSEv1 %d %s %d ", len(e.PayloadType), e.PayloadType, len(newRaw))
	msg := append([]byte(pae), newRaw...)
	sig := ed25519.Sign(priv, msg)
	out, err := json.Marshal(map[string]any{
		"payloadType": e.PayloadType,
		"payload":     base64.StdEncoding.EncodeToString(newRaw),
		"signatures": []map[string]string{{
			"keyid": keyID,
			"sig":   base64.StdEncoding.EncodeToString(sig),
		}},
	})
	Expect(err).NotTo(HaveOccurred())
	return string(out), pubPEM
}

// flipPayloadBit returns the envelope with one bit of its signed payload
// changed: the smallest possible tamper.
func flipPayloadBit(env []byte) string {
	var e map[string]any
	Expect(json.Unmarshal(env, &e)).To(Succeed())
	p, err := base64.StdEncoding.DecodeString(e["payload"].(string))
	Expect(err).NotTo(HaveOccurred())
	p[len(p)/2] ^= 1
	e["payload"] = base64.StdEncoding.EncodeToString(p)
	out, err := json.Marshal(e)
	Expect(err).NotTo(HaveOccurred())
	return string(out)
}

var _ = Describe("Model attestation gate", func() {
	const ns = "default"
	attestedSHA := strings.TrimSpace(string(socairFixture("model.sha256")))
	trustedKeys := types.NamespacedName{Namespace: ns, Name: "socair-trusted-keys"}

	var created []client.Object

	track := func(o client.Object) {
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		created = append(created, o)
	}

	setTrustedKeys := func(pubPEM string) {
		cm := &corev1.ConfigMap{}
		err := k8sClient.Get(ctx, trustedKeys, cm)
		if apierrors.IsNotFound(err) {
			track(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: trustedKeys.Name, Namespace: ns},
				Data:       map[string]string{"operator.pub": pubPEM},
			})
			return
		}
		Expect(err).NotTo(HaveOccurred())
		cm.Data = map[string]string{"operator.pub": pubPEM}
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
	}

	attestationCM := func(name, envelope string) {
		track(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Data:       map[string]string{"attestation.dsse.json": envelope},
		})
	}

	// A HuggingFace repo-ID source is runtime-resolved: past the gate the
	// controller marks it Ready without downloading, so Ready versus Failed
	// isolates the gate's decision.
	newModel := func(name, sha string, ref *string) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: inferencev1alpha1.ModelSpec{
				Source:   "acme/attested-model",
				SHA256:   sha,
				Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
			},
		}
		if ref != nil {
			m.Spec.Attestation = &inferencev1alpha1.ModelAttestation{
				ConfigMapKeyRef: corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: *ref},
					Key:                  "attestation.dsse.json",
				},
			}
		}
		track(m)
		return m
	}

	reconcileModel := func(name string, policy AttestationPolicy) (ctrl.Result, *inferencev1alpha1.Model) {
		r := &ModelReconciler{
			Client:      k8sClient,
			Scheme:      k8sClient.Scheme(),
			StoragePath: GinkgoT().TempDir(),
			Attestation: policy,
		}
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		m := &inferencev1alpha1.Model{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, m)).To(Succeed())
		return result, m
	}

	condition := func(m *inferencev1alpha1.Model, t string) *metav1.Condition {
		for i := range m.Status.Conditions {
			if m.Status.Conditions[i].Type == t {
				return &m.Status.Conditions[i]
			}
		}
		return nil
	}

	enforce := AttestationPolicy{Mode: AttestationEnforce, TrustedKeys: trustedKeys}

	expectRefused := func(m *inferencev1alpha1.Model, result ctrl.Result, why string) {
		Expect(m.Status.Phase).To(Equal(PhaseFailed))
		degraded := condition(m, ConditionDegraded)
		Expect(degraded).NotTo(BeNil())
		Expect(degraded.Reason).To(Equal(inferencev1alpha1.ReasonModelAttestationRejected))
		Expect(degraded.Message).To(ContainSubstring(why))
		verified := condition(m, ConditionAttestationVerified)
		Expect(verified).NotTo(BeNil())
		Expect(verified.Status).To(Equal(metav1.ConditionFalse))
		// The fix is usually a ConfigMap this controller does not watch, so
		// a refusal must come back on its own.
		Expect(result.RequeueAfter).To(Equal(attestationRetry))
	}

	BeforeEach(func() {
		created = nil
		setTrustedKeys(string(socairFixture("operator.pub")))
	})

	AfterEach(func() {
		for i := len(created) - 1; i >= 0; i-- {
			_ = k8sClient.Delete(ctx, created[i])
		}
	})

	It("leaves Models alone when the policy is off", func() {
		newModel("att-off", "", nil)
		_, m := reconcileModel("att-off", AttestationPolicy{})
		Expect(m.Status.Phase).To(Equal(PhaseReady))
		Expect(condition(m, ConditionAttestationVerified)).To(BeNil())
	})

	It("admits a Model whose attestation a trusted key signed for its digest", func() {
		attestationCM("att-good", string(socairFixture("authorized.dsse.json")))
		ref := "att-good"
		newModel("att-good", attestedSHA, &ref)
		_, m := reconcileModel("att-good", enforce)
		Expect(m.Status.Phase).To(Equal(PhaseReady))
		verified := condition(m, ConditionAttestationVerified)
		Expect(verified).NotTo(BeNil())
		Expect(verified.Status).To(Equal(metav1.ConditionTrue))
		Expect(verified.Message).To(ContainSubstring("state authorized"))
	})

	DescribeTable("refuses a Model the policy does not admit",
		func(setup func() (string, string, *string), policy AttestationPolicy, why string) {
			name, sha, ref := setup()
			newModel(name, sha, ref)
			result, m := reconcileModel(name, policy)
			expectRefused(m, result, why)
		},
		Entry("no attestation", func() (string, string, *string) {
			return "att-missing", attestedSHA, nil
		}, enforce, "spec.attestation is not set"),
		Entry("no spec.sha256", func() (string, string, *string) {
			attestationCM("att-nosha", string(socairFixture("authorized.dsse.json")))
			ref := "att-nosha"
			return "att-nosha", "", &ref
		}, enforce, "requires spec.sha256"),
		Entry("attestation ConfigMap missing", func() (string, string, *string) {
			ref := "att-nocm"
			return "att-nocm", attestedSHA, &ref
		}, enforce, "read attestation ConfigMap"),
		Entry("one flipped bit in the signed payload", func() (string, string, *string) {
			attestationCM("att-tamper", flipPayloadBit(socairFixture("authorized.dsse.json")))
			ref := "att-tamper"
			return "att-tamper", attestedSHA, &ref
		}, enforce, "no valid signature"),
		Entry("an attestation for another artifact", func() (string, string, *string) {
			attestationCM("att-digest", string(socairFixture("authorized.dsse.json")))
			ref := "att-digest"
			return "att-digest", strings.Repeat("a", 64), &ref
		}, enforce, "not the artifact"),
		Entry("a withheld attestation", func() (string, string, *string) {
			attestationCM("att-withheld", string(socairFixture("withheld.dsse.json")))
			ref := "att-withheld"
			return "att-withheld", attestedSHA, &ref
		}, enforce, "withheld"),
		Entry("a conditional attestation without allowConditions", func() (string, string, *string) {
			attestationCM("att-cond", string(socairFixture("conditional.dsse.json")))
			ref := "att-cond"
			return "att-cond", attestedSHA, &ref
		}, enforce, "ciso@example.com"),
	)

	It("refuses an attestation signed by a key the cluster does not trust", func() {
		setTrustedKeys(otherPublicKeyPEM())
		attestationCM("att-untrusted", string(socairFixture("authorized.dsse.json")))
		ref := "att-untrusted"
		newModel("att-untrusted", attestedSHA, &ref)
		result, m := reconcileModel("att-untrusted", enforce)
		expectRefused(m, result, "no valid signature by a trusted key")
	})

	It("admits a conditional attestation when allowConditions is set", func() {
		attestationCM("att-cond-ok", string(socairFixture("conditional.dsse.json")))
		ref := "att-cond-ok"
		newModel("att-cond-ok", attestedSHA, &ref)
		_, m := reconcileModel("att-cond-ok", AttestationPolicy{Mode: AttestationEnforce, TrustedKeys: trustedKeys, AllowConditions: true})
		Expect(m.Status.Phase).To(Equal(PhaseReady))
	})

	It("handles LEAD-reviewed conditional attestations according to allowConditions", func() {
		dummyReview := base64.StdEncoding.EncodeToString([]byte(`{"payloadType":"application/vnd.in-toto+json","payload":"e30=","signatures":[]}`))
		env, pubPEM := resignFixture(socairFixture("authorized.dsse.json"), func(st map[string]any) {
			pred := st["predicate"].(map[string]any)
			pred["checks"] = []map[string]any{
				{"name": "Format and structure", "status": "PASS"},
				{"name": "Chat template", "status": "LEAD"},
			}
			pa := pred["promotion_authorization"].(map[string]any)
			pa["state"] = verify.StateAuthorizedWithConditions
			pa["authorized"] = true
			pa["reviewed_by"] = "Reviewer Name"
			pa["reviewed_leads"] = []string{"Chat template"}
			pa["review_expires"] = "2027-06-01T00:00:00Z"
			pa["lead_review"] = dummyReview
		})
		setTrustedKeys(pubPEM)
		attestationCM("att-lead-rev", env)
		ref := "att-lead-rev"
		newModel("att-lead-rev", attestedSHA, &ref)

		// Refused without allowConditions, naming the reviewer.
		result, m := reconcileModel("att-lead-rev", enforce)
		expectRefused(m, result, "Reviewer Name")

		// Admitted with allowConditions.
		_, m = reconcileModel("att-lead-rev", AttestationPolicy{Mode: AttestationEnforce, TrustedKeys: trustedKeys, AllowConditions: true})
		Expect(m.Status.Phase).To(Equal(PhaseReady))
		verified := condition(m, ConditionAttestationVerified)
		Expect(verified).NotTo(BeNil())
		Expect(verified.Status).To(Equal(metav1.ConditionTrue))
	})

	It("reports but does not block in warn mode", func() {
		newModel("att-warn", attestedSHA, nil)
		_, m := reconcileModel("att-warn", AttestationPolicy{Mode: AttestationWarn, TrustedKeys: trustedKeys})
		Expect(m.Status.Phase).To(Equal(PhaseReady))
		verified := condition(m, ConditionAttestationVerified)
		Expect(verified).NotTo(BeNil())
		Expect(verified.Status).To(Equal(metav1.ConditionFalse))
		Expect(verified.Reason).To(Equal(inferencev1alpha1.ReasonModelAttestationRejected))
	})

	// The gate runs ahead of the Ready short-circuit, so taking a key out of
	// the trusted set refuses a Model that was already admitted.
	It("refuses an admitted Model once its signer is no longer trusted", func() {
		attestationCM("att-revoke", string(socairFixture("authorized.dsse.json")))
		ref := "att-revoke"
		newModel("att-revoke", attestedSHA, &ref)
		_, m := reconcileModel("att-revoke", enforce)
		Expect(m.Status.Phase).To(Equal(PhaseReady))

		setTrustedKeys(otherPublicKeyPEM())
		result, m := reconcileModel("att-revoke", enforce)
		expectRefused(m, result, "no valid signature by a trusted key")
	})

	// The issue's acceptance: deploying a model with a tampered attestation is
	// denied. The refused Model stays Failed, so an InferenceService that
	// references it creates no Deployment.
	It("leaves no Deployment for an InferenceService over a refused Model", func() {
		attestationCM("att-deploy", flipPayloadBit(socairFixture("authorized.dsse.json")))
		ref := "att-deploy"
		newModel("att-deploy", attestedSHA, &ref)
		_, m := reconcileModel("att-deploy", enforce)
		Expect(m.Status.Phase).To(Equal(PhaseFailed))

		replicas := int32(1)
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "att-deploy-svc", Namespace: ns},
			Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "att-deploy", Replicas: &replicas},
		}
		track(isvc)
		isr := &InferenceServiceReconciler{
			Client:             k8sClient,
			Scheme:             k8sClient.Scheme(),
			InitContainerImage: "docker.io/curlimages/curl:8.18.0",
		}
		_, err := isr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "att-deploy-svc", Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		depErr := k8sClient.Get(ctx, types.NamespacedName{Name: "att-deploy-svc", Namespace: ns}, &appsv1.Deployment{})
		Expect(apierrors.IsNotFound(depErr)).To(BeTrue(), fmt.Sprintf("a refused Model must not be deployed, got %v", depErr))
	})

	Context("multi-file Models (Socair model directory attestations)", func() {
		var dirFiles map[string]string
		var dirKeyPEM string

		BeforeEach(func() {
			dirFiles = map[string]string{}
			Expect(json.Unmarshal(socairFixture("dir-files.json"), &dirFiles)).To(Succeed())
			dirKeyPEM = string(socairFixture("dir-operator.pub"))
			setTrustedKeys(dirKeyPEM)
		})

		stagedFiles := []string{
			"config.json",
			"1_Pooling/config.json",
			"model.safetensors",
			"tokenizer.json",
			"tokenizer_config.json",
		}

		pinnedMap := func(paths ...string) map[string]inferencev1alpha1.SHA256Digest {
			out := make(map[string]inferencev1alpha1.SHA256Digest, len(paths))
			for _, p := range paths {
				out[p] = inferencev1alpha1.SHA256Digest(dirFiles[p])
			}
			return out
		}

		newMultiFileModel := func(
			name string,
			files []string,
			fileSHA map[string]inferencev1alpha1.SHA256Digest,
			ref *string,
			mutate func(*inferencev1alpha1.ModelSpec),
		) *inferencev1alpha1.Model {
			m := &inferencev1alpha1.Model{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: inferencev1alpha1.ModelSpec{
					Source:     "acme/attested-dir-model",
					Format:     "safetensors",
					Files:      files,
					FileSHA256: fileSHA,
					Hardware:   &inferencev1alpha1.HardwareSpec{Accelerator: "cpu"},
				},
			}
			if ref != nil {
				m.Spec.Attestation = &inferencev1alpha1.ModelAttestation{
					ConfigMapKeyRef: corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: *ref},
						Key:                  "attestation.dsse.json",
					},
				}
			}
			if mutate != nil {
				mutate(&m.Spec)
			}
			track(m)
			return m
		}

		It("admits a multi-file Model whose staged subset matches a real Socair directory attestation", func() {
			// README.md is in the attested directory (dir-files.json) but not in
			// stagedFiles, mirroring real Models that omit docs when staging.
			Expect(dirFiles).To(HaveKey("README.md"))
			attestationCM("dir-good", string(socairFixture("dir-authorized.dsse.json")))
			ref := "dir-good"
			newMultiFileModel("dir-good", stagedFiles, pinnedMap(stagedFiles...), &ref, nil)

			_, m := reconcileModel("dir-good", enforce)
			Expect(m.Status.Phase).To(Equal(PhaseReady))
			verified := condition(m, ConditionAttestationVerified)
			Expect(verified).NotTo(BeNil())
			Expect(verified.Status).To(Equal(metav1.ConditionTrue))
			Expect(verified.Message).To(ContainSubstring("state authorized"))
		})

		It("admits a multi-file Model with uppercase fileSha256 and spec.mmproj pinned", func() {
			attestationCM("dir-mmproj", string(socairFixture("dir-authorized.dsse.json")))
			ref := "dir-mmproj"
			files := []string{"config.json", "model.safetensors"}
			digests := pinnedMap("config.json", "model.safetensors", "tokenizer.json")
			digests["model.safetensors"] = inferencev1alpha1.SHA256Digest(strings.ToUpper(string(digests["model.safetensors"])))
			newMultiFileModel("dir-mmproj", files, digests, &ref, func(s *inferencev1alpha1.ModelSpec) {
				s.Mmproj = "tokenizer.json"
			})

			_, m := reconcileModel("dir-mmproj", enforce)
			Expect(m.Status.Phase).To(Equal(PhaseReady))
			verified := condition(m, ConditionAttestationVerified)
			Expect(verified).NotTo(BeNil())
			Expect(verified.Status).To(Equal(metav1.ConditionTrue))
		})

		It("admits a conditional directory attestation when allowConditions is set", func() {
			attestationCM("dir-cond-ok", string(socairFixture("dir-conditional.dsse.json")))
			ref := "dir-cond-ok"
			newMultiFileModel("dir-cond-ok", stagedFiles, pinnedMap(stagedFiles...), &ref, nil)

			_, m := reconcileModel("dir-cond-ok", AttestationPolicy{
				Mode:            AttestationEnforce,
				TrustedKeys:     trustedKeys,
				AllowConditions: true,
			})
			Expect(m.Status.Phase).To(Equal(PhaseReady))
			verified := condition(m, ConditionAttestationVerified)
			Expect(verified).NotTo(BeNil())
			Expect(verified.Status).To(Equal(metav1.ConditionTrue))
			Expect(verified.Message).To(ContainSubstring("state authorized_with_conditions"))
		})

		DescribeTable("refuses a multi-file Model the policy does not admit",
			func(setup func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)), policy AttestationPolicy, why string) {
				name, files, digests, ref, mutate := setup()
				newMultiFileModel(name, files, digests, ref, mutate)
				result, m := reconcileModel(name, policy)
				expectRefused(m, result, why)
			},
			Entry("unpinned file in spec.files", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-unpinned", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-unpinned"
				digests := pinnedMap("config.json", "model.safetensors")
				return "dir-unpinned", stagedFiles, digests, &ref, nil
			}, enforce, "unpinned: 1_Pooling/config.json, tokenizer.json, tokenizer_config.json"),
			Entry("unpinned spec.mmproj", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-mmproj-unpinned", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-mmproj-unpinned"
				files := []string{"config.json", "model.safetensors"}
				return "dir-mmproj-unpinned", files, pinnedMap(files...), &ref, func(s *inferencev1alpha1.ModelSpec) {
					s.Mmproj = "tokenizer.json"
				}
			}, enforce, "unpinned: tokenizer.json"),
			Entry("spec.mmproj without spec.files", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-mmproj-only", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-mmproj-only"
				return "dir-mmproj-only", nil, nil, &ref, func(s *inferencev1alpha1.ModelSpec) {
					s.Mmproj = "tokenizer.json"
				}
			}, enforce, "requires spec.files and spec.fileSha256"),
			Entry("mismatched fileSha256 digest", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-wrong-sha", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-wrong-sha"
				digests := pinnedMap(stagedFiles...)
				digests["model.safetensors"] = inferencev1alpha1.SHA256Digest(strings.Repeat("b", 64))
				return "dir-wrong-sha", stagedFiles, digests, &ref, nil
			}, enforce, `spec.fileSha256["model.safetensors"]`),
			Entry("staged file absent from attested directory", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-extra-file", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-extra-file"
				files := append(append([]string(nil), stagedFiles...), "unattested.py")
				digests := pinnedMap(stagedFiles...)
				digests["unattested.py"] = inferencev1alpha1.SHA256Digest(strings.Repeat("c", 64))
				return "dir-extra-file", files, digests, &ref, nil
			}, enforce, `staged file "unattested.py" is not in the attested model directory`),
			Entry("single-file attestation given for a multi-file Model", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				setTrustedKeys(string(socairFixture("operator.pub")))
				attestationCM("dir-single-att", string(socairFixture("authorized.dsse.json")))
				ref := "dir-single-att"
				return "dir-single-att", stagedFiles, pinnedMap(stagedFiles...), &ref, nil
			}, enforce, "not a model directory"),
			Entry("spec.fileDestinations renaming staged files", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-rename", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-rename"
				return "dir-rename", stagedFiles, pinnedMap(stagedFiles...), &ref, func(s *inferencev1alpha1.ModelSpec) {
					s.FileDestinations = map[string]inferencev1alpha1.CacheDestPath{
						"1_Pooling/config.json": "pooling.json",
					}
				}
			}, enforce, "spec.fileDestinations is not supported"),
			Entry("glob pattern in spec.files", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-glob", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-glob"
				return "dir-glob", []string{"*.safetensors"}, nil, &ref, nil
			}, enforce, "glob pattern"),
			Entry("explicit URL in spec.files", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-url", string(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-url"
				url := "https://models.example.com/tiny/model.safetensors"
				digests := map[string]inferencev1alpha1.SHA256Digest{
					url: inferencev1alpha1.SHA256Digest(dirFiles["model.safetensors"]),
				}
				return "dir-url", []string{url}, digests, &ref, nil
			}, enforce, "explicit URL"),
			Entry("tampered directory attestation payload", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-tamper", flipPayloadBit(socairFixture("dir-authorized.dsse.json")))
				ref := "dir-tamper"
				return "dir-tamper", stagedFiles, pinnedMap(stagedFiles...), &ref, nil
			}, enforce, "no valid signature"),
			Entry("withheld directory attestation", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-withheld", string(socairFixture("dir-withheld.dsse.json")))
				ref := "dir-withheld"
				return "dir-withheld", stagedFiles, pinnedMap(stagedFiles...), &ref, nil
			}, enforce, "withheld"),
			Entry("conditional directory attestation without allowConditions", func() (string, []string, map[string]inferencev1alpha1.SHA256Digest, *string, func(*inferencev1alpha1.ModelSpec)) {
				attestationCM("dir-cond", string(socairFixture("dir-conditional.dsse.json")))
				ref := "dir-cond"
				return "dir-cond", stagedFiles, pinnedMap(stagedFiles...), &ref, nil
			}, enforce, "ciso@example.com"),
		)

		It("leaves no Deployment for an InferenceService over a refused multi-file Model", func() {
			attestationCM("dir-deploy-refused", string(socairFixture("dir-authorized.dsse.json")))
			ref := "dir-deploy-refused"
			// Omit config.json from fileSha256 so the Model is refused.
			newMultiFileModel("dir-deploy-refused", stagedFiles, pinnedMap("model.safetensors"), &ref, nil)
			_, m := reconcileModel("dir-deploy-refused", enforce)
			Expect(m.Status.Phase).To(Equal(PhaseFailed))

			replicas := int32(1)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "dir-deploy-refused-svc", Namespace: ns},
				Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "dir-deploy-refused", Replicas: &replicas},
			}
			track(isvc)
			isr := &InferenceServiceReconciler{
				Client:             k8sClient,
				Scheme:             k8sClient.Scheme(),
				InitContainerImage: "docker.io/curlimages/curl:8.18.0",
			}
			_, err := isr.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "dir-deploy-refused-svc", Namespace: ns}})
			Expect(err).NotTo(HaveOccurred())
			depErr := k8sClient.Get(ctx, types.NamespacedName{Name: "dir-deploy-refused-svc", Namespace: ns}, &appsv1.Deployment{})
			Expect(apierrors.IsNotFound(depErr)).To(BeTrue(), fmt.Sprintf("a refused multi-file Model must not be deployed, got %v", depErr))
		})
	})
})

func TestParseAttestedDirFiles_RejectsInvalidManifest(t *testing.T) {
	t.Parallel()
	validSHA := strings.Repeat("a", 64)
	tests := []struct {
		name      string
		predicate string
		wantErr   string
	}{
		{
			name:      "empty files",
			predicate: `{"artifact":{"format":"gguf"}}`,
			wantErr:   "not a model directory",
		},
		{
			name:      "duplicate path",
			predicate: fmt.Sprintf(`{"artifact":{"files":[{"path":"a.json","sha256":%q,"size_bytes":1},{"path":"a.json","sha256":%q,"size_bytes":1}]}}`, validSHA, validSHA),
			wantErr:   "duplicate path",
		},
		{
			name:      "invalid sha256",
			predicate: `{"artifact":{"files":[{"path":"a.json","sha256":"not-hex","size_bytes":1}]}}`,
			wantErr:   "invalid sha256",
		},
		{
			name:      "negative size",
			predicate: fmt.Sprintf(`{"artifact":{"files":[{"path":"a.json","sha256":%q,"size_bytes":-1}]}}`, validSHA),
			wantErr:   "negative size",
		},
		{
			name:      "newline in path",
			predicate: fmt.Sprintf(`{"artifact":{"files":[{"path":"a\nb.json","sha256":%q,"size_bytes":1}]}}`, validSHA),
			wantErr:   "invalid file path",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseAttestedDirFiles([]byte(tc.predicate))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parseAttestedDirFiles() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestAdmitDirectoryAttestation_RealFixtureMatchesSubjectDigest(t *testing.T) {
	t.Parallel()
	pubPEM, err := os.ReadFile(filepath.Join("testdata", "socair", "dir-operator.pub"))
	if err != nil {
		t.Fatalf("read dir-operator.pub: %v", err)
	}
	env, err := os.ReadFile(filepath.Join("testdata", "socair", "dir-authorized.dsse.json"))
	if err != nil {
		t.Fatalf("read dir-authorized.dsse.json: %v", err)
	}
	ring, err := verify.ParseKeyring(pubPEM)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}
	verified, err := verify.Verify(env, ring)
	if err != nil {
		t.Fatalf("verify.Verify: %v", err)
	}
	_, dirDigest, err := parseAttestedDirFiles(verified.Predicate)
	if err != nil {
		t.Fatalf("parseAttestedDirFiles: %v", err)
	}
	if dirDigest != verified.SHA256 {
		t.Fatalf("recomputed socair.modeldir/v1 digest = %s, want signed subject %s", dirDigest, verified.SHA256)
	}
}

func TestAdmitDirectoryAttestation_ReviewedLeadUnderConditions(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	ring, err := verify.ParseKeyring(pubPEM)
	if err != nil {
		t.Fatalf("ParseKeyring: %v", err)
	}
	var keyID string
	for id := range ring {
		keyID = id
	}

	const fileSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	files := []attestedDirFile{{Path: "model.safetensors", SHA256: fileSHA, SizeBytes: 128}}
	dirDigest := socairModelDirDigest(files)
	dummyReview := base64.StdEncoding.EncodeToString([]byte(`{"payloadType":"application/vnd.in-toto+json","payload":"e30=","signatures":[]}`))

	stmt := map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []map[string]any{{"name": "demo-model", "digest": map[string]string{"sha256": dirDigest}}},
		"predicateType": "https://socair.ai/attestation/v1",
		"predicate": map[string]any{
			"schema_version": "socair.report/v1",
			"header":         map[string]any{"document_id": "SOCAIR-20261226-TEST", "issued_utc": "2026-12-26T00:00:00Z"},
			"artifact": map[string]any{
				"file_name": "demo-model",
				"sha256":    dirDigest,
				"format":    "modeldir",
				"files":     files,
			},
			"checks": []map[string]any{
				{"name": "Format and structure", "status": "PASS"},
				{"name": "File inventory and payloads", "status": "LEAD"},
			},
			"promotion_authorization": map[string]any{
				"state":          verify.StateAuthorizedWithConditions,
				"authorized":     true,
				"reviewed_by":    "Alice Reviewer",
				"reviewed_leads": []string{"File inventory and payloads"},
				"review_expires": "2027-03-25T00:00:00Z",
				"lead_review":    dummyReview,
			},
			"verification": map[string]any{
				"signer_key_id": keyID,
			},
		},
	}
	payload, err := json.Marshal(stmt)
	if err != nil {
		t.Fatalf("marshal statement: %v", err)
	}
	const payloadType = "application/vnd.in-toto+json"
	pae := fmt.Sprintf("DSSEv1 %d %s %d ", len(payloadType), payloadType, len(payload))
	sig := ed25519.Sign(priv, append([]byte(pae), payload...))
	env, err := json.Marshal(map[string]any{
		"payloadType": payloadType,
		"payload":     base64.StdEncoding.EncodeToString(payload),
		"signatures":  []map[string]any{{"keyid": keyID, "sig": base64.StdEncoding.EncodeToString(sig)}},
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}

	pinned := map[string]inferencev1alpha1.SHA256Digest{"model.safetensors": fileSHA}

	// Strict policy (AllowConditions=false) must refuse the conditional attestation.
	if _, err := admitDirectoryAttestation(verify.Policy{Keys: ring}, env, []string{"model.safetensors"}, pinned); err == nil {
		t.Fatal("strict policy admitted reviewed LEAD attestation, want refusal")
	}

	// Policy with AllowConditions=true must admit the reviewed LEAD attestation.
	att, err := admitDirectoryAttestation(verify.Policy{Keys: ring, AllowConditions: true}, env, []string{"model.safetensors"}, pinned)
	if err != nil {
		t.Fatalf("AllowConditions policy rejected reviewed LEAD attestation: %v", err)
	}
	if att.State != verify.StateAuthorizedWithConditions || att.ReviewedBy != "Alice Reviewer" {
		t.Fatalf("unexpected admitted attestation: %+v", att)
	}
}

var _ = Describe("ParseAttestationMode", func() {
	DescribeTable("parses the flag",
		func(in string, want AttestationMode, ok bool) {
			got, err := ParseAttestationMode(in)
			if !ok {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("empty is off", "", AttestationOff, true),
		Entry("off", "off", AttestationOff, true),
		Entry("warn", "warn", AttestationWarn, true),
		Entry("enforce, any case", "ENFORCE", AttestationEnforce, true),
		Entry("anything else is an error", "strict", AttestationMode(""), false),
	)
})
