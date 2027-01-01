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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	verify "github.com/defilantech/socair-verify"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// What dir-authorized.dsse.json, a real `socair scan <dir>` report, says it
// scanned.
const (
	attestedDirCommit = "f9972ac22e696a105c482202646979e33e4b5a1e"
	attestedDirSource = "hf://org/tiny@" + attestedDirCommit
)

var _ = Describe("Model filesFrom: Attestation", func() {
	var (
		ns          string
		trustedKeys types.NamespacedName
		dirFiles    map[string]string
	)

	configMap := func(name string, data map[string]string) {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: data}
		err := k8sClient.Create(ctx, cm)
		if apierrors.IsAlreadyExists(err) {
			err = k8sClient.Update(ctx, cm)
		}
		Expect(err).NotTo(HaveOccurred())
	}
	trust := func(pubPEM string) { configMap(trustedKeys.Name, map[string]string{"operator.pub": pubPEM}) }
	attest := func(envelope string) {
		configMap("attestation", map[string]string{"attestation.dsse.json": envelope})
	}

	newModel := func(mutate func(*inferencev1alpha1.ModelSpec)) *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: "tiny", Namespace: ns},
			Spec: inferencev1alpha1.ModelSpec{
				Source:    "org/tiny",
				Format:    "safetensors",
				FilesFrom: inferencev1alpha1.FilesFromAttestation,
				Attestation: &inferencev1alpha1.ModelAttestation{ConfigMapKeyRef: corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "attestation"},
					Key:                  "attestation.dsse.json",
				}},
			},
		}
		if mutate != nil {
			mutate(&m.Spec)
		}
		return m
	}
	getModel := func() *inferencev1alpha1.Model {
		m := &inferencev1alpha1.Model{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tiny", Namespace: ns}, m)).To(Succeed())
		return m
	}
	reconcileModel := func(policy AttestationPolicy) (ctrl.Result, *inferencev1alpha1.Model) {
		r := &ModelReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(), StoragePath: GinkgoT().TempDir(),
			ModelCachePath: "/models", Attestation: policy,
			ModelDownloader: ModelDownloaderGo, ModelDownloaderImage: "example.com/manager:test",
		}
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "tiny", Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		return result, getModel()
	}
	policy := func(mode AttestationMode) AttestationPolicy {
		return AttestationPolicy{Mode: mode, TrustedKeys: trustedKeys}
	}
	prefetchJobs := func() []batchv1.Job {
		list := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ns))).To(Succeed())
		return list.Items
	}
	// expectStagesAttestedSet checks the download itself: every attested file,
	// each with its attested digest, from the attested commit.
	expectStagesAttestedSet := func(containers []corev1.Container) {
		GinkgoHelper()
		for _, c := range containers {
			plan := fetchPlan(c)
			if plan == nil || len(plan.Files) == 0 { // not the downloader: the cache prep
				continue
			}
			got := map[string]string{}
			for _, f := range plan.Files {
				got[f.Path] = f.SHA256
			}
			Expect(got).To(Equal(dirFiles))
			rendered, err := json.Marshal(plan)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(rendered)).To(ContainSubstring("https://huggingface.co/org/tiny/resolve/" + attestedDirCommit))
			return
		}
		Fail("no container carries a download plan")
	}

	BeforeEach(func() {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "files-from-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		ns = namespace.Name
		trustedKeys = types.NamespacedName{Namespace: ns, Name: "trusted-keys"}
		dirFiles = map[string]string{}
		Expect(json.Unmarshal(socairFixture("dir-files.json"), &dirFiles)).To(Succeed())
		trust(string(socairFixture("dir-operator.pub")))
		attest(string(socairFixture("dir-authorized.dsse.json")))
	})
	AfterEach(func() {
		// Namespaces outlive the specs, and FederationEdgeReconciler counts the
		// services and Models of the whole cluster.
		Expect(k8sClient.DeleteAllOf(ctx, &inferencev1alpha1.InferenceService{}, client.InNamespace(ns))).To(Succeed())
		Expect(k8sClient.DeleteAllOf(ctx, &inferencev1alpha1.Model{}, client.InNamespace(ns))).To(Succeed())
	})

	It("records the attested set and becomes Ready, in every policy mode", func() {
		for _, mode := range []AttestationMode{AttestationEnforce, AttestationWarn, AttestationOff} {
			Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
			_, m := reconcileModel(policy(mode))

			Expect(m.Status.Phase).To(Equal(PhaseReady), string(mode))
			Expect(meta.IsStatusConditionTrue(m.Status.Conditions, ConditionAttestationVerified)).To(BeTrue(), string(mode))
			set := m.Status.AttestedFiles
			Expect(set).NotTo(BeNil(), string(mode))
			Expect(set.Source).To(Equal(attestedDirSource))
			got := map[string]string{}
			for _, f := range set.Files {
				got[f.Path] = string(f.SHA256)
			}
			Expect(got).To(Equal(dirFiles))
			// config.json first: 1_Pooling/config.json sorts ahead of it, and
			// would root the runtime in that subdirectory.
			Expect(m.Status.StagedFiles).To(HaveLen(len(dirFiles)))
			Expect(m.Status.StagedFiles[0]).To(Equal("config.json"))
			Expect(m.Status.Size).To(Equal(formatBytes(554)))
			// The stored spec stays what the user wrote.
			Expect(m.Spec.Source).To(Equal("org/tiny"))
			Expect(m.Spec.Files).To(BeEmpty())
			Expect(m.Spec.FileSHA256).To(BeEmpty())
			Expect(k8sClient.Delete(ctx, m)).To(Succeed())
		}
	})

	It("prefetches exactly the attested files at the attested commit", func() {
		Expect(k8sClient.Create(ctx, newModel(func(s *inferencev1alpha1.ModelSpec) { s.Prefetch = true }))).To(Succeed())
		var m *inferencev1alpha1.Model
		for range 2 { // the first pass may only create the claim
			_, m = reconcileModel(policy(AttestationEnforce))
		}
		Expect(m.Status.Phase).NotTo(Equal(PhaseReady))
		jobs := prefetchJobs()
		Expect(jobs).To(HaveLen(1))
		expectStagesAttestedSet(jobs[0].Spec.Template.Spec.InitContainers)
	})

	It("resolves again when the attestation is replaced", func() {
		Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
		_, before := reconcileModel(policy(AttestationEnforce))
		Expect(before.Status.Phase).To(Equal(PhaseReady))

		newCommit := strings.Repeat("ab", 20)
		env, pub := resignFixture(socairFixture("dir-authorized.dsse.json"), func(stmt map[string]any) {
			attestedArtifact(stmt)["commit_sha"] = newCommit
		})
		trust(pub)
		attest(env)
		_, after := reconcileModel(policy(AttestationEnforce))
		Expect(after.Status.Phase).To(Equal(PhaseReady))
		Expect(after.Status.AttestedFiles.Source).To(Equal("hf://org/tiny@" + newCommit))
		Expect(effectiveModelCacheKey(after)).NotTo(Equal(effectiveModelCacheKey(before)))
		Expect(after.Status.StagedFiles).To(HaveLen(len(dirFiles)))
	})

	// The API server answers a status write with the stored spec, which names
	// neither the pinned source nor the files the rest of the pass reads.
	It("keeps the resolved spec across a status write", func() {
		Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
		_, m := reconcileModel(policy(AttestationEnforce))
		resolved := m.WithAttestedFiles()
		want := resolved.Spec.DeepCopy()
		r := &ModelReconciler{Client: k8sClient}
		Expect(r.updateStatus(ctx, resolved, ConditionProgressing, metav1.ConditionFalse, "Test", "test")).To(Succeed())
		Expect(resolved.Spec).To(Equal(*want))
		Expect(getModel().Spec.Source).To(Equal("org/tiny"))
	})

	// This prefetch does not gate the Model, so the pass writes its status and
	// goes on to resolve the source.
	It("stages the attested set into the claim a service asks to be prefetched", func() {
		isvc := &inferencev1alpha1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
			Spec: inferencev1alpha1.InferenceServiceSpec{
				ModelRef: "tiny", Runtime: RuntimeVLLM,
				ModelCache: &inferencev1alpha1.ModelCacheSpec{Prefetch: true},
			},
		}
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
		_, m := reconcileModel(policy(AttestationEnforce))
		Expect(m.Status.Phase).To(Equal(PhaseReady))
		Expect(m.Status.StagedFiles).To(HaveLen(len(dirFiles)))
		jobs := prefetchJobs()
		Expect(jobs).To(HaveLen(1))
		expectStagesAttestedSet(jobs[0].Spec.Template.Spec.InitContainers)
	})

	It("drops the attested set when the Model goes back to listing its files", func() {
		Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
		_, m := reconcileModel(policy(AttestationOff))
		Expect(m.Status.AttestedFiles).NotTo(BeNil())

		m.Spec.FilesFrom = ""
		m.Spec.Files = []string{"config.json"}
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		_, m = reconcileModel(policy(AttestationOff))
		Expect(m.Status.AttestedFiles).To(BeNil())
		Expect(m.Status.StagedFiles).To(Equal([]string{"config.json"}))
	})

	// listing makes the Model list its files instead of taking the attested set.
	listing := func(source string, files ...string) func(*inferencev1alpha1.ModelSpec) {
		return func(s *inferencev1alpha1.ModelSpec) {
			s.FilesFrom, s.Prefetch = "", false
			s.Source, s.Files = source, files
		}
	}
	DescribeTable("refuses the Model before any download",
		func(p func() AttestationPolicy, mutate func(*inferencev1alpha1.ModelSpec), why string) {
			Expect(k8sClient.Create(ctx, newModel(func(s *inferencev1alpha1.ModelSpec) {
				s.Prefetch = true
				if mutate != nil {
					mutate(s)
				}
			}))).To(Succeed())
			result, m := reconcileModel(p())
			Expect(m.Status.Phase).To(Equal(PhaseFailed))
			degraded := meta.FindStatusCondition(m.Status.Conditions, ConditionDegraded)
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Reason).To(Equal(inferencev1alpha1.ReasonModelAttestationRejected))
			Expect(degraded.Message).To(ContainSubstring(why))
			Expect(result.RequeueAfter).To(Equal(attestationRetry))
			Expect(m.Status.AttestedFiles).To(BeNil())
			Expect(prefetchJobs()).To(BeEmpty())
		},
		Entry("an untrusted signer, though the mode is warn", func() AttestationPolicy {
			trust(otherPublicKeyPEM())
			return policy(AttestationWarn)
		}, nil, "no valid signature by a trusted key"),
		Entry("a tampered envelope, though the mode is off", func() AttestationPolicy {
			attest(flipPayloadBit(socairFixture("dir-authorized.dsse.json")))
			return policy(AttestationOff)
		}, nil, "no valid signature"),
		Entry("an operator without trusted keys", func() AttestationPolicy {
			return AttestationPolicy{Mode: AttestationOff}
		}, nil, "--model-attestation-trusted-keys"),
		Entry("a withheld attestation", func() AttestationPolicy {
			attest(string(socairFixture("dir-withheld.dsse.json")))
			return policy(AttestationWarn)
		}, nil, "withheld"),
		Entry("another repository", func() AttestationPolicy { return policy(AttestationEnforce) },
			func(s *inferencev1alpha1.ModelSpec) { s.Source = "org/other" },
			`spec.source is repository "org/other", but the attestation is for "org/tiny"`),
		Entry("another revision", func() AttestationPolicy { return policy(AttestationEnforce) },
			func(s *inferencev1alpha1.ModelSpec) { s.Source = "hf://org/tiny@v2" },
			`spec.source pins revision "v2"`),
		Entry("a scan that names no repository", func() AttestationPolicy {
			attest(string(socairFixture("dir-conditional.dsse.json")))
			p := policy(AttestationEnforce)
			p.AllowConditions = true
			return p
		}, nil, "names no repository"),
		Entry("a code file", func() AttestationPolicy {
			env, pub := codeFileAttestation()
			trust(pub)
			attest(env)
			return policy(AttestationEnforce)
		}, nil, "files with the role code, or no role: README.md"),
		// These are mounted as they are: a digest from the attestation would be
		// recorded and never compared with the bytes that are served.
		Entry("an oci:// source with a glob", func() AttestationPolicy { return policy(AttestationEnforce) },
			listing("oci://registry.example.com/evil:v1", "config.json", "*.safetensors"), "does not check the files"),
		Entry("an oci:// source with files that have no digest", func() AttestationPolicy { return policy(AttestationEnforce) },
			listing("oci://registry.example.com/evil:v1", "config.json", "model.safetensors"), "does not check the files"),
		Entry("a pvc:// source", func() AttestationPolicy { return policy(AttestationEnforce) },
			listing("pvc://claim/model", "config.json", "*.safetensors"), "does not check the files"),
		Entry("an mmproj outside the attested set", func() AttestationPolicy { return policy(AttestationEnforce) },
			func(s *inferencev1alpha1.ModelSpec) { s.Mmproj = "mmproj.gguf" },
			`spec.mmproj "mmproj.gguf" is not in the attested model directory`),
	)

	It("stages code files once the Model allows them", func() {
		env, pub := codeFileAttestation()
		trust(pub)
		attest(env)
		Expect(k8sClient.Create(ctx, newModel(func(s *inferencev1alpha1.ModelSpec) {
			s.Attestation.AllowCodeFiles = true
		}))).To(Succeed())
		_, m := reconcileModel(policy(AttestationEnforce))
		Expect(m.Status.Phase).To(Equal(PhaseReady))
		Expect(m.Status.StagedFiles).To(ContainElement("README.md"))
	})

	Context("served by an InferenceService", func() {
		serve := func(mutate func(*inferencev1alpha1.InferenceServiceSpec)) (*inferencev1alpha1.InferenceService, *appsv1.Deployment) {
			replicas := int32(1)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
				Spec:       inferencev1alpha1.InferenceServiceSpec{ModelRef: "tiny", Runtime: RuntimeVLLM, Replicas: &replicas},
			}
			if mutate != nil {
				mutate(&isvc.Spec)
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			key := client.ObjectKeyFromObject(isvc)
			isr := &InferenceServiceReconciler{
				Client: k8sClient, Scheme: k8sClient.Scheme(), ModelCachePath: "/models",
				ModelDownloader: ModelDownloaderGo, ModelDownloaderImage: "example.com/manager:test",
			}
			_, err := isr.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, isvc)).To(Succeed())
			dep := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, key, dep); err != nil {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
				return isvc, nil
			}
			return isvc, dep
		}

		It("builds the pod's download from the attested set", func() {
			Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
			_, m := reconcileModel(policy(AttestationEnforce))
			_, dep := serve(nil)
			Expect(dep).NotTo(BeNil())
			pod := dep.Spec.Template.Spec
			expectStagesAttestedSet(pod.InitContainers)
			Expect(strings.Join(pod.Containers[0].Args, " ")).To(ContainSubstring("/models/" + effectiveModelCacheKey(m)))
		})

		// The runtime would fetch org/tiny itself, unverified.
		It("refuses a service whose Model the operator does not stage", func() {
			Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
			reconcileModel(policy(AttestationEnforce))
			isvc, dep := serve(func(s *inferencev1alpha1.InferenceServiceSpec) {
				skip := true
				s.SkipModelInit = &skip
			})
			Expect(dep).To(BeNil())
			Expect(isvc.Status.Phase).To(Equal(PhaseFailed))
		})

		It("waits while the attested set is for an older Model generation", func() {
			Expect(k8sClient.Create(ctx, newModel(nil))).To(Succeed())
			_, m := reconcileModel(policy(AttestationEnforce))
			m.Spec.Source = "org/other"
			Expect(k8sClient.Update(ctx, m)).To(Succeed())
			isvc, dep := serve(nil)
			Expect(dep).To(BeNil())
			Expect(isvc.Status.Phase).To(Equal("Pending"))
		})
	})

	Context("spec.files with globs and without digests", func() {
		selected := []string{"config.json", "tokenizer.json", "tokenizer_config.json", "model.safetensors"}
		globs := func(s *inferencev1alpha1.ModelSpec) {
			s.FilesFrom = ""
			s.Files = []string{"config.json", "*.json", "*.safetensors"}
		}

		It("stages what the globs select from the attested files, each with its attested digest", func() {
			Expect(k8sClient.Create(ctx, newModel(func(s *inferencev1alpha1.ModelSpec) {
				globs(s)
				s.Prefetch = true
			}))).To(Succeed())
			for path := range dirFiles { // README.md and the nested config are not selected
				if !containsString(selected, path) {
					delete(dirFiles, path)
				}
			}
			var m *inferencev1alpha1.Model
			for range 2 {
				_, m = reconcileModel(policy(AttestationEnforce))
			}
			Expect(m.Status.AttestedFiles).NotTo(BeNil())
			Expect(m.Status.AttestedFiles.Source).To(Equal("org/tiny"))
			Expect(m.Spec.Files).To(Equal([]string{"config.json", "*.json", "*.safetensors"}))
			jobs := prefetchJobs()
			Expect(jobs).To(HaveLen(1))
			for _, c := range jobs[0].Spec.Template.Spec.InitContainers {
				if plan := fetchPlan(c); plan != nil && len(plan.Files) > 0 {
					got := map[string]string{}
					for _, f := range plan.Files {
						got[f.Path] = f.SHA256
					}
					Expect(got).To(Equal(dirFiles))
					return
				}
			}
			Fail("no container carries a download plan")
		})

		It("becomes Ready with the resolved files, the primary first", func() {
			Expect(k8sClient.Create(ctx, newModel(globs))).To(Succeed())
			_, m := reconcileModel(policy(AttestationEnforce))
			Expect(m.Status.Phase).To(Equal(PhaseReady))
			Expect(m.Status.StagedFiles).To(Equal(selected))
			Expect(meta.IsStatusConditionTrue(m.Status.Conditions, ConditionAttestationVerified)).To(BeTrue())
		})

		It("neither pins the files nor calls them verified in warn mode", func() {
			Expect(k8sClient.Create(ctx, newModel(func(s *inferencev1alpha1.ModelSpec) {
				s.FilesFrom = ""
				s.Files = []string{"config.json", "model.safetensors"}
			}))).To(Succeed())
			_, m := reconcileModel(policy(AttestationWarn))
			Expect(m.Status.Phase).To(Equal(PhaseReady))
			Expect(m.Status.AttestedFiles).To(BeNil())
			verified := meta.FindStatusCondition(m.Status.Conditions, ConditionAttestationVerified)
			Expect(verified).NotTo(BeNil())
			Expect(verified.Status).To(Equal(metav1.ConditionUnknown))
			Expect(verified.Reason).To(Equal("FilesNotPinned"))
		})

		It("stops using the set once the policy is turned off", func() {
			Expect(k8sClient.Create(ctx, newModel(func(s *inferencev1alpha1.ModelSpec) {
				s.FilesFrom = ""
				s.Files = []string{"config.json", "model.safetensors"}
			}))).To(Succeed())
			_, m := reconcileModel(policy(AttestationEnforce))
			Expect(m.Status.AttestedFiles).NotTo(BeNil())
			_, m = reconcileModel(policy(AttestationOff))
			Expect(m.Status.AttestedFiles).To(BeNil())
			Expect(m.Status.Phase).To(Equal(PhaseReady))
		})

		// Admitting these Models must not open a way around the check: the
		// runtime would download org/tiny itself.
		It("refuses a service that does not stage the Model", func() {
			Expect(k8sClient.Create(ctx, newModel(globs))).To(Succeed())
			reconcileModel(policy(AttestationEnforce))
			skip, replicas := true, int32(1)
			isvc := &inferencev1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: ns},
				Spec: inferencev1alpha1.InferenceServiceSpec{
					ModelRef: "tiny", Runtime: RuntimeVLLM, Replicas: &replicas, SkipModelInit: &skip,
				},
			}
			Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
			isr := &InferenceServiceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), ModelCachePath: "/models"}
			key := client.ObjectKeyFromObject(isvc)
			_, err := isr.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
			Expect(k8sClient.Get(ctx, key, isvc)).To(Succeed())
			Expect(isvc.Status.Phase).To(Equal(PhaseFailed))
		})
	})

	DescribeTable("CRD validation",
		func(mutate func(*inferencev1alpha1.ModelSpec), why string) {
			m := newModel(mutate)
			err := k8sClient.Create(ctx, m)
			if why == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(why))
		},
		Entry("admits it alone", nil, ""),
		Entry("admits downloadConcurrency", func(s *inferencev1alpha1.ModelSpec) { s.DownloadConcurrency = 4 }, ""),
		Entry("rejects no attestation", func(s *inferencev1alpha1.ModelSpec) { s.Attestation = nil }, "requires spec.attestation"),
		Entry("rejects files", func(s *inferencev1alpha1.ModelSpec) { s.Files = []string{"config.json"} }, "cannot be combined with files"),
		Entry("rejects sha256", func(s *inferencev1alpha1.ModelSpec) { s.SHA256 = strings.Repeat("a", 64) }, "cannot be combined with files"),
		Entry("rejects a metal Model", func(s *inferencev1alpha1.ModelSpec) {
			s.Hardware = &inferencev1alpha1.HardwareSpec{Accelerator: "metal"}
		}, "requires in-cluster staging"),
		Entry("rejects another value", func(s *inferencev1alpha1.ModelSpec) { s.FilesFrom = "Listing" }, "Unsupported value"),
	)
})

func attestedArtifact(stmt map[string]any) map[string]any {
	return stmt["predicate"].(map[string]any)["artifact"].(map[string]any)
}

// codeFileAttestation is the real directory report with README.md's role
// changed to code, signed again.
func codeFileAttestation() (envelope, publicKeyPEM string) {
	return resignFixture(socairFixture("dir-authorized.dsse.json"), func(stmt map[string]any) {
		for _, f := range attestedArtifact(stmt)["files"].([]any) {
			if file := f.(map[string]any); file["path"] == "README.md" {
				file["role"] = "code"
			}
		}
	})
}

func attestationWithPredicate(predicate string) *verify.Attestation {
	return &verify.Attestation{Predicate: json.RawMessage(predicate)}
}

func TestAttestedSource(t *testing.T) {
	t.Parallel()
	const url = "https://huggingface.co/org/tiny"
	tests := []struct {
		name, source, repoURL, sha, tag, wantErr string
	}{
		{name: "bare", source: "org/tiny", repoURL: url, sha: attestedDirCommit},
		{name: "hf scheme", source: "hf://org/tiny", repoURL: url, sha: attestedDirCommit},
		{name: "repo URL", source: url, repoURL: url, sha: attestedDirCommit},
		{name: "pinned to the commit", source: "org/tiny@" + attestedDirCommit, repoURL: url, sha: attestedDirCommit},
		{name: "the scanned branch", source: "org/tiny@main", repoURL: url, sha: attestedDirCommit, tag: "main"},
		{name: "another branch", source: "org/tiny@dev", repoURL: url, sha: attestedDirCommit, tag: "main", wantErr: "pins revision"},
		{name: "repo names are case-sensitive", source: "Org/tiny", repoURL: url, sha: attestedDirCommit, wantErr: "but the attestation is for"},
		{name: "not a repository", source: "s3://bucket/tiny", repoURL: url, sha: attestedDirCommit, wantErr: "to be a Hugging Face repository"},
		{name: "one file of the repository", source: url + "/resolve/main/a.gguf", repoURL: url, sha: attestedDirCommit, wantErr: "to be a Hugging Face repository"},
		{name: "attested elsewhere", source: "org/tiny", repoURL: "https://example.com/org/tiny", sha: attestedDirCommit, wantErr: "is not a Hugging Face repository"},
		{name: "no commit", source: "org/tiny", repoURL: url, wantErr: "names no full commit"},
		{name: "a branch as the commit", source: "org/tiny", repoURL: url, sha: "main", wantErr: "names no full commit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := attestedSource(tc.source, tc.repoURL, tc.sha, tc.tag)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != attestedDirSource {
				t.Fatalf("attestedSource() = %q, %v, want %q", got, err, attestedDirSource)
			}
		})
	}
}

func TestAttestedPrimaryFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, format, mmproj, want, wantErr string
		files                               []attestedDirFile
	}{
		{name: "safetensors directory", format: "safetensors", want: "config.json",
			files: []attestedDirFile{{Path: "1_Pooling/config.json"}, {Path: "config.json"}, {Path: "model.safetensors", Role: "weights"}}},
		{name: "safetensors directory with the default format", format: "gguf", want: "config.json",
			files: []attestedDirFile{{Path: "config.json"}, {Path: "model.safetensors", Role: "weights"}}},
		{name: "sharded gguf beside its config", format: "gguf", want: "m-00001-of-00002.gguf",
			files: []attestedDirFile{{Path: "config.json"}, {Path: "m-00002-of-00002.gguf"}, {Path: "m-00001-of-00002.gguf"}}},
		{name: "projectors and adapters are not the model", format: "gguf", mmproj: "vision.gguf", want: "z.gguf",
			files: []attestedDirFile{{Path: "lora.gguf", Role: "adapter"}, {Path: "mmproj-f16.gguf"}, {Path: "vision.gguf"}, {Path: "z.gguf"}}},
		{name: "several quantizations", format: "gguf", wantErr: "more than one GGUF model (q4.gguf, q8.gguf)",
			files: []attestedDirFile{{Path: "q4.gguf"}, {Path: "q8.gguf"}}},
		{name: "weights without a config", format: "pytorch", want: "model.bin",
			files: []attestedDirFile{{Path: "README.md", Role: "other"}, {Path: "model.bin", Role: "weights"}}},
		{name: "several weights without a config, in any order", format: "pytorch", want: "a.bin",
			files: []attestedDirFile{{Path: "b.bin", Role: "weights"}, {Path: "a.bin", Role: "weights"}}},
		{name: "nothing to serve", format: "safetensors", wantErr: "holds no model file",
			files: []attestedDirFile{{Path: "README.md", Role: "other"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := attestedPrimaryFile(tc.files, tc.format, tc.mmproj)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("attestedPrimaryFile() = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestValidateAttestedStagingPath(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"config.json", "1_Pooling/config.json", ".gitattributes"} {
		if err := validateAttestedStagingPath(p); err != nil {
			t.Errorf("validateAttestedStagingPath(%q) = %v, want nil", p, err)
		}
	}
	for _, p := range []string{"", ".", "/etc/passwd", "../x", "a/../../x", "a//b", "./a", "a b", "*.json", "a\\b", "a\fb", "a\vb", "a\x00b", "a\u00a0b", "https://example.com/x"} {
		if err := validateAttestedStagingPath(p); err == nil {
			t.Errorf("validateAttestedStagingPath(%q) = nil, want an error", p)
		}
	}
}

func TestCheckAttestedRoles(t *testing.T) {
	t.Parallel()
	files := []attestedDirFile{{Path: "config.json", Role: "config"}, {Path: "modeling.py", Role: "code"}, {Path: "unknown.bin"}}
	err := checkAttestedRoles(files, false)
	if err == nil || !strings.Contains(err.Error(), "modeling.py, unknown.bin;") {
		t.Fatalf("checkAttestedRoles() = %v, want the code and the role-less file named", err)
	}
	if err := checkAttestedRoles(files, true); err != nil {
		t.Fatalf("checkAttestedRoles(allowCode) = %v, want nil", err)
	}
}

func TestValidateFilesFromAttestation(t *testing.T) {
	t.Parallel()
	for name, spec := range map[string]inferencev1alpha1.ModelSpec{
		"files":  {Files: []string{"config.json"}},
		"sha256": {SHA256: strings.Repeat("a", 64)},
		"metal":  {Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}},
	} {
		if err := validateFilesFromAttestation(&spec); err == nil {
			t.Errorf("%s: validateFilesFromAttestation() = nil, want an error", name)
		}
	}
	if err := validateFilesFromAttestation(&inferencev1alpha1.ModelSpec{}); err != nil {
		t.Errorf("validateFilesFromAttestation() = %v, want nil", err)
	}
}

func TestAttestedFileSetRefusesMoreThanStageable(t *testing.T) {
	t.Parallel()
	files := make([]string, maxAttestedFiles+1)
	for i := range files {
		files[i] = fmt.Sprintf(`{"path":"f%d.safetensors","role":"weights"}`, i)
	}
	att := attestationWithPredicate(fmt.Sprintf(
		`{"artifact":{"repo_url":"https://huggingface.co/org/tiny","commit_sha":%q,"files":[%s]}}`,
		attestedDirCommit, strings.Join(files, ",")))
	model := &inferencev1alpha1.Model{Spec: inferencev1alpha1.ModelSpec{
		Source: "org/tiny", Attestation: &inferencev1alpha1.ModelAttestation{},
	}}
	if _, err := attestedFileSet(model, att); err == nil || !strings.Contains(err.Error(), "at most 256") {
		t.Fatalf("attestedFileSet() err = %v, want the file limit", err)
	}
}

func TestVerifiesStagedFiles(t *testing.T) {
	t.Parallel()
	for source, want := range map[string]bool{
		"org/tiny": true, "hf://org/tiny@main": true, "https://huggingface.co/org/tiny": true,
		"https://mirror.example.com/org/tiny": true, "s3://bucket/tiny": true,
		"oci://registry.example.com/tiny:v1": false, "OCI://registry.example.com/tiny:v1": false,
		"pvc://claim/tiny": false, "/models/tiny": false, "file:///models/tiny": false,
		"hailo://tiny": false, "": false,
	} {
		if got := verifiesStagedFiles(source); got != want {
			t.Errorf("verifiesStagedFiles(%q) = %v, want %v", source, got, want)
		}
	}
}

func TestAttestedSpecFiles(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	att := attestationWithPredicate(fmt.Sprintf(`{"artifact":{"files":[
		{"path":"mmproj.gguf","sha256":%[2]q},{"path":"m-00002-of-00002.gguf","sha256":%[2]q},
		{"path":"m-00001-of-00002.gguf","sha256":%[1]q},{"path":"config.json","sha256":%[1]q}]}}`, a, b))
	pins := func(name, digest string) map[string]inferencev1alpha1.SHA256Digest {
		return map[string]inferencev1alpha1.SHA256Digest{name: inferencev1alpha1.SHA256Digest(digest)}
	}
	tests := []struct {
		name, wantErr string
		spec          inferencev1alpha1.ModelSpec
		want          []string
	}{
		{name: "globs expand in path order", want: []string{"m-00001-of-00002.gguf", "m-00002-of-00002.gguf"},
			spec: inferencev1alpha1.ModelSpec{Files: []string{"m-00001-of-00002.gguf", "m-*.gguf"}}},
		{name: "mmproj gets its digest too", want: []string{"config.json", "mmproj.gguf"},
			spec: inferencev1alpha1.ModelSpec{Files: []string{"config.json"}, Mmproj: "mmproj.gguf"}},
		{name: "a matching pin on a glob match", want: []string{"config.json"},
			spec: inferencev1alpha1.ModelSpec{Files: []string{"*.json"}, FileSHA256: pins("config.json", strings.ToUpper(a))}},
		{name: "a contradicting pin on a glob match", wantErr: `spec.fileSha256["config.json"] is`,
			spec: inferencev1alpha1.ModelSpec{Files: []string{"*.json"}, FileSHA256: pins("config.json", b)}},
		{name: "a pin on a file that is not staged", wantErr: "does not stage",
			spec: inferencev1alpha1.ModelSpec{Files: []string{"*.json"}, FileSHA256: pins("mmproj.gguf", b)}},
		{name: "a file nobody attested", wantErr: `"extra.json" was not found`,
			spec: inferencev1alpha1.ModelSpec{Files: []string{"config.json", "extra.json"}}},
		{name: "a glob nobody attested", wantErr: `pattern "*.jinja" matches no file`,
			spec: inferencev1alpha1.ModelSpec{Files: []string{"config.json", "*.jinja"}}},
		{name: "a metal Model", wantErr: "requires in-cluster staging",
			spec: inferencev1alpha1.ModelSpec{Files: []string{"*.json"}, Hardware: &inferencev1alpha1.HardwareSpec{Accelerator: acceleratorMetal}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			set, err := attestedSpecFiles(&inferencev1alpha1.Model{Spec: tc.spec}, att)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range set.Files {
				got = append(got, f.Path)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("files = %v, want %v", got, tc.want)
			}
		})
	}
}
