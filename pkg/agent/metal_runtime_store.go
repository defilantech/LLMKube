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

package agent

import (
	"context"
	"slices"
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// metalRuntimeStore holds the MetalRuntimes of the agent's namespace as the
// latest successful list found them. A failed list keeps the previous
// contents and records the error, so a running engine keeps its last-known
// MetalRuntime through an API outage.
type metalRuntimeStore struct {
	mu sync.RWMutex
	// listed is true once a list has succeeded.
	listed   bool
	runtimes map[types.NamespacedName]inferencev1alpha1.MetalRuntime
	// listErr is the error of the latest list, nil after a success.
	listErr error
}

// metalRuntimeLookup is what the store knows about one MetalRuntime name.
type metalRuntimeLookup struct {
	runtime inferencev1alpha1.MetalRuntime
	found   bool
	// unlisted is true while no list has succeeded, so a MetalRuntime that
	// is not found may still exist; listErr is then the latest list's error,
	// nil before the first list.
	unlisted bool
	listErr  error
}

// refresh lists the MetalRuntimes in namespace ("" for every namespace) and
// replaces the store's contents with them.
func (s *metalRuntimeStore) refresh(ctx context.Context, c client.Client, namespace string) error {
	list := &inferencev1alpha1.MetalRuntimeList{}
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	err := c.List(ctx, list, opts...)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listErr = err
	if err != nil {
		return err
	}
	runtimes := make(map[types.NamespacedName]inferencev1alpha1.MetalRuntime, len(list.Items))
	for _, mr := range list.Items {
		runtimes[types.NamespacedName{Namespace: mr.Namespace, Name: mr.Name}] = mr
	}
	s.runtimes = runtimes
	s.listed = true
	return nil
}

// lookup returns what the store knows about the MetalRuntime namespace/name.
func (s *metalRuntimeStore) lookup(namespace, name string) metalRuntimeLookup {
	s.mu.RLock()
	defer s.mu.RUnlock()
	mr, found := s.runtimes[types.NamespacedName{Namespace: namespace, Name: name}]
	if found {
		return metalRuntimeLookup{runtime: *mr.DeepCopy(), found: true}
	}
	if !s.listed {
		return metalRuntimeLookup{unlisted: true, listErr: s.listErr}
	}
	return metalRuntimeLookup{}
}

// inNamespace returns the stored MetalRuntimes of namespace, sorted by name.
func (s *metalRuntimeStore) inNamespace(namespace string) []inferencev1alpha1.MetalRuntime {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []inferencev1alpha1.MetalRuntime
	for key, mr := range s.runtimes {
		if key.Namespace == namespace {
			out = append(out, *mr.DeepCopy())
		}
	}
	slices.SortFunc(out, func(a, b inferencev1alpha1.MetalRuntime) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})
	return out
}
