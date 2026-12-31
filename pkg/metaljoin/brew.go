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

package metaljoin

// BrewFormula is the Homebrew formula hack/publish-homebrew-formula.sh
// publishes for the agent, and the name brew services knows its service by.
const BrewFormula = "llmkube-metal-agent"

// BrewConfigFile is the agent config file the formula's service block passes
// to --config, relative to the Homebrew prefix. llmkube metal join --service
// brew writes it.
const BrewConfigFile = "etc/llmkube/metal-agent.yaml"
