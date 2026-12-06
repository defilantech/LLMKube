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
	"fmt"
	"slices"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	"github.com/defilantech/llmkube/pkg/cachekey"
)

// The chart's selector label of the controller's pods.
const (
	controllerPodLabel      = "control-plane"
	controllerPodLabelValue = "controller-manager"
)

// controllerCacheClaim names the operator's Deployment in namespace and the
// cache claim its pods mount, or is "", "" when there is none.
//
// In the default shared cache mode the chart mounts the operator namespace's
// cache claim into the controller, and the controller copies every
// local-source Model into it, whichever namespace the Model is in. So that
// claim holds directories that no Model of its namespace references and that
// are still in use.
//
// The Deployment is read, not its pods: the copies stay in use while the
// operator is scaled down or its pod is being replaced. Only a claim that
// `cache list` and `cache clear` discover counts, since no other claim is
// swept. A namespace without one has nothing to keep, so its Deployments are
// not read: a user who may not list them there is not turned away.
func controllerCacheClaim(
	ctx context.Context, k8sClient client.Client, namespace string,
) (deployment, claim string, err error) {
	pvcs, err := discoverCachePVCs(ctx, k8sClient, namespace)
	if err != nil {
		return "", "", err
	}
	if len(pvcs) == 0 {
		return "", "", nil
	}
	discovered := make(map[string]bool, len(pvcs))
	for _, pvc := range pvcs {
		discovered[pvc.Name] = true
	}

	deployments := &appsv1.DeploymentList{}
	if err = k8sClient.List(ctx, deployments, client.InNamespace(namespace)); err != nil {
		return "", "", fmt.Errorf(
			"failed to list Deployments in namespace '%s' to see whether the operator runs there: %w", namespace, err)
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if d.Spec.Template.Labels[controllerPodLabel] != controllerPodLabelValue {
			continue
		}
		for _, v := range d.Spec.Template.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && discovered[v.PersistentVolumeClaim.ClaimName] {
				return d.Name, v.PersistentVolumeClaim.ClaimName, nil
			}
		}
	}
	return "", "", nil
}

// controllerCopyEntries returns one entry per cache directory the controller
// keeps in namespace for a local-source Model, keyed by cache key, with the
// Models as "namespace/name". It is empty for a namespace where the operator
// mounts no cache claim, and only where it does are the Models of every
// namespace read, so the CLI needs no cluster-wide access anywhere else.
//
// An error means the caller cannot tell the controller's copies from orphans.
func controllerCopyEntries(
	ctx context.Context, k8sClient client.Client, namespace string,
) (map[string]*CacheEntry, error) {
	entries := map[string]*CacheEntry{}
	deployment, claim, err := controllerCacheClaim(ctx, k8sClient, namespace)
	if err != nil {
		return nil, err
	}
	if deployment == "" {
		return entries, nil
	}
	models := &inferencev1alpha1.ModelList{}
	if err := k8sClient.List(ctx, models); err != nil {
		return nil, fmt.Errorf("the operator's Deployment %s mounts cache claim %s, which holds its copies of the "+
			"local-source Models of every namespace, and the Models of all namespaces could not be listed: %w",
			deployment, claim, err)
	}
	for i := range models.Items {
		model := &models.Items[i]
		key := cachekey.LocalCopyKey(model)
		if key == "" {
			continue
		}
		entry, ok := entries[key]
		if !ok {
			entry = &CacheEntry{CacheKey: key, Source: model.Spec.Source, Status: statusActive}
			entries[key] = entry
		}
		entry.ModelNames = append(entry.ModelNames, model.Namespace+"/"+model.Name)
	}
	for _, entry := range entries {
		sort.Strings(entry.ModelNames)
	}
	return entries, nil
}

// orphanActiveKeys is the set of cache keys `cache clear --orphaned` must
// keep in namespace: cachekey.ReferencedKeys of the namespace's Models, and
// where the operator mounts a cache claim, its copies of the local-source
// Models of every namespace. It fails where those copies cannot be told from
// orphans, so nothing is removed on a guess.
func orphanActiveKeys(ctx context.Context, k8sClient client.Client, namespace string) (map[string]bool, error) {
	list := &inferencev1alpha1.ModelList{}
	if err := k8sClient.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list models: %w", err)
	}
	active := cachekey.ReferencedKeys(list.Items)
	copies, err := controllerCopyEntries(ctx, k8sClient, namespace)
	if err != nil {
		return nil, fmt.Errorf("refusing to clear orphaned entries: %w", err)
	}
	for key := range copies {
		active[key] = true
	}
	return active, nil
}

// confirmedOrphanActiveKeys is orphanActiveKeys for `cache clear --orphaned`,
// asked on both sides of the confirmation prompt. The first answer is the
// gate: a command that cannot tell what is in use asks nothing and removes
// nothing. The prompt then stays open for as long as the user reads it, and
// a local-source Model created meanwhile has a copy the first answer does not
// know, so the keys are read again once the user has said yes. What was in
// use at either read is kept: an entry is removed only when it was an orphan
// both before and after the prompt. So neither a Model created meanwhile nor
// an operator Deployment that is being replaced at the second read costs a
// copy, and the entry of a Model deleted meanwhile stays until the next run.
// confirmed is false when the user declined. With force there is no prompt
// and one read.
func confirmedOrphanActiveKeys(
	ctx context.Context, k8sClient client.Client, namespace string, force bool,
) (active map[string]bool, confirmed bool, err error) {
	active, err = orphanActiveKeys(ctx, k8sClient, namespace)
	if err != nil {
		return nil, false, err
	}
	if force {
		return active, true, nil
	}
	if !confirm("This will remove every cache entry that no Model references.") {
		return nil, false, nil
	}
	again, err := orphanActiveKeys(ctx, k8sClient, namespace)
	if err != nil {
		return nil, false, err
	}
	for key := range again {
		active[key] = true
	}
	return active, true, nil
}

// modelsColumn is the MODELS cell of a `cache list` line. A long list is cut
// short, except where one namespace's listing names Models of other
// namespaces: those are the Models the controller's copy is for, and the line
// is where a user learns whose copy `cache clear --model` would take.
func modelsColumn(names []string, allNamespaces bool) string {
	models := strings.Join(names, ", ")
	if len(models) <= 40 || (!allNamespaces && strings.Contains(models, "/")) {
		return models
	}
	return models[:37] + "..."
}

// addControllerCopies marks the controller's copies as active in the listing
// of namespace. An entry no Model of the namespace references is added with
// the Models it is the copy for, as "namespace/name". An entry the
// namespace's own Models already account for keeps their names and gains the
// Models of other namespaces that share its source: the listing is what a
// user reads before `cache clear --model`, which takes the copy from all of
// them. On such a line a Model of namespace is named as the namespace's own
// Models are, without the prefix, and not twice.
func addControllerCopies(entries, copies map[string]*CacheEntry, namespace string) {
	for key, held := range copies {
		entry, ok := entries[key]
		if !ok {
			entries[key] = held
			continue
		}
		for _, name := range held.ModelNames {
			if local, here := strings.CutPrefix(name, namespace+"/"); here {
				name = local
			}
			if !slices.Contains(entry.ModelNames, name) {
				entry.ModelNames = append(entry.ModelNames, name)
			}
		}
	}
}
