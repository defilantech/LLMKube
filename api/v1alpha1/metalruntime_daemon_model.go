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

import "strings"

// huggingFaceSourceScheme is the Model spec.source scheme of a Hugging Face
// repository or file, and huggingFaceDaemonModelIDPrefix the prefix of a
// daemon's id for a Hugging Face file, as Magnitude forms it.
const (
	huggingFaceSourceScheme        = "hf://"
	huggingFaceDaemonModelIDPrefix = "hf:"
)

// MetalRuntimeDaemonModelID returns the model id a daemon MetalRuntime serves
// model under, which its hooks and probes get as {servedModel} and which the
// ModelRouter compiles as the backend's served model. Both call this one
// function so the router never rewrites a request to a name the daemon does
// not serve.
//
// A Hugging Face file source maps to the daemon's id for that file,
// hf:<owner>/<repo>/<path> as Magnitude forms it: an hf://<owner>/<repo>/<path>
// source, or an hf://<owner>/<repo> source whose spec.files[0] is the path.
// A revision (@rev) is not part of the id. Any other source, and a nil
// model, maps to the Model's name, as for a binary MetalRuntime: a daemon with
// another id scheme needs a mapping of its own.
func MetalRuntimeDaemonModelID(model *Model) string {
	if model == nil {
		return ""
	}
	source := model.Spec.Source
	if len(source) < len(huggingFaceSourceScheme) ||
		!strings.EqualFold(source[:len(huggingFaceSourceScheme)], huggingFaceSourceScheme) {
		return model.Name
	}
	var segments []string
	for _, segment := range strings.Split(source[len(huggingFaceSourceScheme):], "/") {
		if segment != "" {
			segments = append(segments, segment)
		}
	}
	if len(segments) < 2 {
		return model.Name
	}
	segments[1], _, _ = strings.Cut(segments[1], "@")
	if len(segments) == 2 && len(model.Spec.Files) > 0 {
		segments = append(segments, strings.Trim(model.Spec.Files[0], "/"))
	}
	if len(segments) < 3 || segments[0] == "" || segments[1] == "" || segments[len(segments)-1] == "" {
		return model.Name
	}
	return huggingFaceDaemonModelIDPrefix + strings.Join(segments, "/")
}
