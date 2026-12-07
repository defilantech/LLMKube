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

package cachekey

import (
	"strings"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
	hfsource "github.com/defilantech/llmkube/pkg/hfsource"
)

// ReferencedKeys returns the cache keys the Models resolve to under
// EffectiveKey. A Model that resolves to no key (metal, or a single-file
// model the runtime resolves) contributes nothing.
//
// Together with Orphaned this is the rule for "no Model references this
// entry" that `cache clear --orphaned` removes by; `cache list` marks as
// active the same keys.
func ReferencedKeys(models []inferencev1alpha1.Model) map[string]bool {
	keys := make(map[string]bool, len(models))
	for i := range models {
		if key := EffectiveKey(&models[i]); key != "" {
			keys[key] = true
		}
	}
	return keys
}

// Orphaned splits the entry names found at the top of a cache claim. orphans
// are the cache-key directories no Model references, in the order given.
// skipped are the names that are not cache-key directories (the operator's
// own _runtime-cache, something a user made): they are the cache of no Model
// and are never removed as one. A referenced key is in neither.
func Orphaned(names []string, referenced map[string]bool) (orphans, skipped []string) {
	for _, name := range names {
		switch {
		case !IsKey(name):
			skipped = append(skipped, name)
		case !referenced[name]:
			orphans = append(orphans, name)
		}
	}
	return orphans, skipped
}

// LocalCopyKey is the cache key of the controller's own copy of the Model's
// source, or "" for a Model that has none: the controller finds its copy
// through this function, and so does the CLI. The controller copies a local
// source (an absolute path or a file:// URL) of a Model that is not a metal
// one into <--model-cache-path>/<key> on the volume its own pod mounts, with
// the key computed from the source alone. So the directory is in the
// operator's namespace whichever namespace the Model is in, and Models in
// different namespaces with the same source share it.
func LocalCopyKey(model *inferencev1alpha1.Model) string {
	if model == nil {
		return ""
	}
	if model.Spec.Hardware != nil && model.Spec.Hardware.Accelerator == "metal" {
		return ""
	}
	source := model.Spec.Source
	if !strings.HasPrefix(source, "/") && !hfsource.HasSchemeFold(source, "file://") {
		return ""
	}
	return Compute(source)
}
