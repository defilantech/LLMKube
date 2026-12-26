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

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

type poolSwapOptions struct {
	pool      string
	member    string
	namespace string
}

// NewPoolCommand creates the pool command group for ModelPool operations.
func NewPoolCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pool",
		Short: "Manage ModelPools",
		Long: `Commands for managing ModelPools: pools of InferenceServices that
share a single exclusive GPU slot, with at most one member resident at a
time.`,
	}

	cmd.AddCommand(NewPoolSwapCommand())

	return cmd
}

// NewPoolSwapCommand creates the command that forces a chosen member into a
// ModelPool's shared GPU slot (#2533).
func NewPoolSwapCommand() *cobra.Command {
	opts := &poolSwapOptions{}

	cmd := &cobra.Command{
		Use:   "swap <POOL>",
		Short: "Force a member resident in a ModelPool",
		Long: `Force a chosen member of a ModelPool into the pool's shared GPU slot.

The command sets spec.activeMember on the ModelPool. While it names a
member, the operator makes that member the slot owner and drains every
other member to zero replicas (a busy incumbent defers its drain until
it goes idle). A ModelRouter in front of the pool sends requests for the
other members to their rule's next backend, or answers 503 when there is
none. Clear the force by running the command again with an empty
--member, which resumes normal swap selection. The forced member keeps the
slot once it is resident; a swap still in flight completes.

Examples:
  # Force coder-large into the slot, draining coder-small
  llmkube pool swap coder-pool --member coder-large

  # Same, in another namespace
  llmkube pool swap coder-pool --member coder-large --namespace production

  # Release the force (normal swap selection resumes)
  llmkube pool swap coder-pool --member ""`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.pool = args[0]
			return runPoolSwap(cmd.Context(), opts)
		},
	}

	cmd.Flags().StringVar(&opts.member, "member", "",
		"Member InferenceService to force resident; pass an empty string to release the force")
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "default", "Kubernetes namespace")
	if err := cmd.MarkFlagRequired("member"); err != nil {
		// MarkFlagRequired only fails on a flag-name typo, a programming error.
		// An omitted --member is the release value, so the required behavior is
		// the guard between forcing and releasing; TestPoolSwapCommandRequiresMember
		// pins that it is refused rather than silently releasing the force.
		panic(err)
	}

	return cmd
}

func runPoolSwap(ctx context.Context, opts *poolSwapOptions) error {
	cfg, err := config.GetConfig()
	if err != nil {
		return fmt.Errorf("failed to get kubeconfig: %w", err)
	}

	if err := inferencev1alpha1.AddToScheme(scheme.Scheme); err != nil {
		return fmt.Errorf("failed to add scheme: %w", err)
	}

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}

	return applyPoolSwap(ctx, k8sClient, opts)
}

// applyPoolSwap patches spec.activeMember on the named ModelPool. The local
// member check exists to produce a better error than the API server's CEL
// rejection; the patch writes the same field the ModelPool controller reads.
func applyPoolSwap(ctx context.Context, k8sClient client.Client, opts *poolSwapOptions) error {
	pool := &inferencev1alpha1.ModelPool{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: opts.pool, Namespace: opts.namespace}, pool); err != nil {
		return fmt.Errorf("failed to get ModelPool '%s': %w", opts.pool, err)
	}

	var names []string
	for _, m := range pool.Spec.Members {
		names = append(names, m.InferenceServiceRef.Name)
	}
	if opts.member != "" && !slices.Contains(names, opts.member) {
		return fmt.Errorf("member '%s' is not in ModelPool '%s'; members: %v", opts.member, opts.pool, names)
	}

	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"activeMember": opts.member,
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("failed to marshal patch: %w", err)
	}

	if err := k8sClient.Patch(ctx, pool, client.RawPatch(types.MergePatchType, patchBytes)); err != nil {
		return fmt.Errorf("failed to force-swap ModelPool '%s': %w", opts.pool, err)
	}

	if opts.member == "" {
		fmt.Printf("Released the forced member on ModelPool '%s'; normal swap selection resumes\n", opts.pool)
	} else {
		fmt.Printf("Forced member '%s' into ModelPool '%s'; the other members are"+
			" drained as they go idle\n", opts.member, opts.pool)
	}
	fmt.Printf("Watch the swap with: kubectl get modelpool %s -n %s -w\n", opts.pool, opts.namespace)
	return nil
}
