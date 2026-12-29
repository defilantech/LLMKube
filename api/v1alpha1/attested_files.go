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

package v1alpha1

// WithAttestedFiles returns the Model as its downloads see it. When its files
// come from its attestation, that is a copy whose source, files and fileSha256
// are the set status.attestedFiles records; any other Model, and one whose set
// is not resolved yet, is returned as it is. So is a Model that lists
// spec.files and was edited since, because the set is for the older list.
//
// Everything that derives something from the file list (the staging plan, the
// cache key, the prefetch fingerprint) has to read the Model through this, or
// it sees a Model that lists no files.
func (m *Model) WithAttestedFiles() *Model {
	if m == nil || m.Status.AttestedFiles == nil {
		return m
	}
	set := m.Status.AttestedFiles
	if m.Spec.FilesFrom != FilesFromAttestation && set.ObservedGeneration != m.Generation {
		return m
	}
	out := m.DeepCopy()
	out.Spec.Source = set.Source
	out.Spec.Files = make([]string, 0, len(set.Files))
	out.Spec.FileSHA256 = make(map[string]SHA256Digest, len(set.Files))
	for _, f := range set.Files {
		out.Spec.Files = append(out.Spec.Files, f.Path)
		out.Spec.FileSHA256[f.Path] = f.SHA256
	}
	return out
}
