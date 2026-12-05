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
	"sort"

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

// addControllerCopies marks the controller's copies as active in a namespace's
// listing: an entry no Model of the namespace references is added with the
// Models of the other namespaces that it is the copy for.
func addControllerCopies(entries, copies map[string]*CacheEntry) {
	for key, entry := range copies {
		if _, ok := entries[key]; !ok {
			entries[key] = entry
		}
	}
}
