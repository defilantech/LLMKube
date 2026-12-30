package controller

import (
	"testing"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

func TestResolveServingMode(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		extraArgs []string
		args      []string
		path      string
		want      string
	}{
		{name: "default is chat", want: servingModeChat},
		{name: "explicit spec.mode wins", mode: servingModeEmbedding, want: servingModeEmbedding},
		{
			name:      "explicit spec.mode wins over conflicting flags",
			mode:      servingModeChat,
			extraArgs: []string{"--embedding"},
			want:      servingModeChat,
		},
		{name: "inferred from --embedding", extraArgs: []string{"--embedding", "--pooling", "last"}, want: servingModeEmbedding},
		{
			name:      "rerank inferred even though reranker also passes --embedding",
			extraArgs: []string{"--reranking", "--pooling", "rank", "--embedding"},
			want:      servingModeRerank,
		},
		{name: "inferred from generic Args", args: []string{"--embeddings"}, want: servingModeEmbedding},
		{name: "inferred from endpoint path", path: "/v1/rerank", want: servingModeRerank},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isvc := &inferencev1alpha1.InferenceService{}
			isvc.Spec.Mode = tc.mode
			isvc.Spec.ExtraArgs = tc.extraArgs
			isvc.Spec.Args = tc.args
			if tc.path != "" {
				isvc.Spec.Endpoint = &inferencev1alpha1.EndpointSpec{Path: tc.path}
			}
			if got := resolveServingMode(isvc); got != tc.want {
				t.Fatalf("resolveServingMode() = %q, want %q", got, tc.want)
			}
		})
	}
}
