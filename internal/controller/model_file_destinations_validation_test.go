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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// These specs exercise the Model CRD's server-side CEL rules for
// spec.fileDestinations (#2654): the map renames where each staged artifact
// lands, so its keys must name files the spec actually stages, its entries
// must be concrete (a glob cannot be keyed to an unknown expanded name), and
// the two sources that carry their own layout already — a pre-staged oci://
// artifact and a prefetchOCI publication — must be rejected at admission
// rather than have the destinations silently ignored.
var _ = Describe("Model fileDestinations CRD validation", func() {
	ctx := context.Background()
	const digest = "d9ba44419f2a73ed1a666885066c65a235ab70f337e2b31cbb3d062a5f5b8d4b"

	newDestModel := func(name string, files []string, mmproj string, dests map[string]inferencev1alpha1.CacheDestPath) *inferencev1alpha1.Model {
		return &inferencev1alpha1.Model{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: inferencev1alpha1.ModelSpec{
				Source:           "hf://org/repo",
				Files:            files,
				Mmproj:           mmproj,
				FileDestinations: dests,
			},
		}
	}

	It("admits destinations naming staged files and mmproj", func() {
		m := newDestModel("dest-ok", []string{"weights/model.gguf", "vision/mmproj.gguf"}, "vision/mmproj.gguf",
			map[string]inferencev1alpha1.CacheDestPath{"weights/model.gguf": "model.gguf", "vision/mmproj.gguf": "mmproj.gguf"})
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		Expect(k8sClient.Delete(ctx, m)).To(Succeed())
	})

	It("admits a destination equal to the derived path", func() {
		m := newDestModel("dest-same", []string{"model.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"model.gguf": "model.gguf"})
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		Expect(k8sClient.Delete(ctx, m)).To(Succeed())
	})

	It("admits destinations on a nested source path", func() {
		m := newDestModel("dest-nested", []string{"shards/model-00001-of-00002.gguf"}, "",
			map[string]inferencev1alpha1.CacheDestPath{"shards/model-00001-of-00002.gguf": "model-00001-of-00002.gguf"})
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		Expect(k8sClient.Delete(ctx, m)).To(Succeed())
	})

	It("rejects fileDestinations without files", func() {
		m := newDestModel("dest-nofiles", nil, "", map[string]inferencev1alpha1.CacheDestPath{"a.gguf": "model.gguf"})
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("fileDestinations requires spec.files"))
	})

	It("rejects a destination key on mmproj when files is empty", func() {
		// The key names mmproj, so the membership rule admits it; only the
		// "requires files" rule can reject this, which is what distinguishes
		// that rule from the others.
		m := newDestModel("dest-mmproj-nofiles", nil, "proj.gguf", map[string]inferencev1alpha1.CacheDestPath{"proj.gguf": "mmproj.gguf"})
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("fileDestinations requires spec.files"))
	})

	It("rejects a destination key that is not a staged file", func() {
		m := newDestModel("dest-orphankey", []string{"a.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"b.gguf": "model.gguf"})
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("every fileDestinations key must name a spec.files entry or spec.mmproj"))
	})

	It("rejects a glob in files when fileDestinations is set", func() {
		// The key equals the glob entry, so the membership rule is satisfied
		// and only the no-glob rule can reject this.
		m := newDestModel("dest-glob", []string{"*.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"*.gguf": "model.gguf"})
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("a glob cannot be keyed"))
	})

	It("rejects a destination key containing whitespace", func() {
		// The file entry carries the leading space so the membership rule is
		// satisfied; only the whitespace rule can reject this.
		m := newDestModel("dest-ws", []string{" a.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{" a.gguf": "model.gguf"})
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("fileDestinations keys must not contain whitespace"))
	})

	It("rejects fileDestinations on an oci:// source", func() {
		m := newDestModel("dest-oci", []string{"model.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"model.gguf": "model.gguf"})
		m.Spec.Source = "oci://registry.example.com/models/llama-3.1-8b@sha256:" + digest
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("fileDestinations cannot name destinations for a pre-staged oci:// artifact"))
	})

	It("rejects fileDestinations combined with prefetchOCI", func() {
		m := newDestModel("dest-prefetchoci", []string{"model.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"model.gguf": "model.gguf"})
		m.Spec.PrefetchOCI = &inferencev1alpha1.OCIPrefetchSpec{Image: "registry.example.com/models/llama-3.1-8b:tag", EphemeralStorage: "1Gi"}
		err := k8sClient.Create(ctx, m)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("prefetchOCI cannot be combined with fileDestinations"))
	})

	// The CacheDestPath pattern enforces the destination shape at admission;
	// resolution re-checks it fail-closed, but a bad destination should never
	// reach a Model that is merely invalid rather than one that failed.
	DescribeTable("rejects destination values that are not cache-relative paths",
		func(dest inferencev1alpha1.CacheDestPath) {
			m := newDestModel("dest-value", []string{"a.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"a.gguf": dest})
			err := k8sClient.Create(ctx, m)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("fileDestinations"))
		},
		Entry("escapes with ..", inferencev1alpha1.CacheDestPath("../escape.gguf")),
		Entry("is absolute", inferencev1alpha1.CacheDestPath("/models/a.gguf")),
		Entry("has a trailing slash", inferencev1alpha1.CacheDestPath("trail/")),
		Entry("has an empty segment", inferencev1alpha1.CacheDestPath("a//b.gguf")),
		Entry("is the cache directory itself", inferencev1alpha1.CacheDestPath(".")),
		Entry("has a dot segment", inferencev1alpha1.CacheDestPath("a/./b.gguf")),
		Entry("ends a segment with a dot", inferencev1alpha1.CacheDestPath("a/.")),
		Entry("is empty", inferencev1alpha1.CacheDestPath("")),
		Entry("contains a tab", inferencev1alpha1.CacheDestPath("a\tb.gguf")),
		Entry("begins its first segment with a dot", inferencev1alpha1.CacheDestPath(".a.gguf")),
		Entry("begins a middle segment with a dot", inferencev1alpha1.CacheDestPath("sub/.hidden.gguf")),
		Entry("begins with a space", inferencev1alpha1.CacheDestPath(" a.gguf")),
		Entry("ends with a space", inferencev1alpha1.CacheDestPath("a.gguf ")),
		Entry("exceeds 512 characters", inferencev1alpha1.CacheDestPath(strings.Repeat("a", 513))),
	)

	It("admits a destination with dots inside a segment", func() {
		// The segment rules refuse segments that begin with "."; dots
		// inside one ("a..b.gguf") are an ordinary file name.
		m := newDestModel("dest-dotseg", []string{"a.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{"a.gguf": "a..b.gguf"})
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		Expect(k8sClient.Delete(ctx, m)).To(Succeed())
	})

	It("admits a nested destination and a destination with a dot segment", func() {
		m := newDestModel("dest-nested-ok", []string{"a.gguf", "b.gguf"}, "", map[string]inferencev1alpha1.CacheDestPath{
			"a.gguf": "shards/model.gguf",
			"b.gguf": "v1.2/model.gguf",
		})
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		Expect(k8sClient.Delete(ctx, m)).To(Succeed())
	})
})
