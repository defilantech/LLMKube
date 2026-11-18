# Copyright 2026 The LLMKube Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# shellcheck shell=bash
# Hailo-10H suite of hack/e2e-host-agent.sh, which sources it; see the suite
# contract there. Each host's engine is the hailo-ollama simulator
# (test/hailosim), and each host serves a hailo:// Model through the ollama
# runtime. Its own checks:
#   - memory admission sizes a hailo:// source with a HEAD of its HEF on the
#     simulator's model library, before hailo-ollama pulls anything,
#   - a second hailo:// InferenceService on a host is refused with
#     DeviceInUse while the first keeps serving, and starts and serves once
#     the first is deleted,
#   - a hailo:// Model on another accelerator is Failed with InvalidSource.

HAILO_SIM_IMG=${HAILO_SIM_IMG:-localhost/llmkube-hailo-sim:dev}

# hailo_tag is the hailo-ollama model each host serves.
hailo_tag() {
	case $1 in
	host-a) echo "qwen2.5-instruct:1.5b" ;;
	host-b) echo "llama3.2:3b" ;;
	esac
}

suite_images() {
	make docker-build-hailo-sim HAILO_SIM_IMG="$HAILO_SIM_IMG"
}

suite_engine() {
	local h=$1 dir=$2
	docker run -d --name "$h-engine" "${E2E_LABELS[@]}" --hostname "$h" --network kind \
		-e HAILO_SIM_LISTEN=127.0.0.1:8000 -e HAILO_SIM_LIBRARY_LISTEN=127.0.0.1:8001 \
		"$HAILO_SIM_IMG" >/dev/null
	# The agent reads hailo-ollama's manifests to size hailo:// sources; on a
	# real host they are on its filesystem.
	rm -rf "$dir/manifests"
	docker cp "$h-engine:/usr/share/hailo-ollama/models/manifests" "$dir/manifests"
}

suite_agent_args() {
	printf '%s\n' --runtime ollama --ollama-port 8000 \
		--hailo-manifests-dir /host/manifests --hailo-library-url http://127.0.0.1:8001 \
		--allowed-download-hosts 127.0.0.1
}

# hailo_service NAMESPACE SERVICE MODEL TAG prints the Model MODEL with the
# source hailo://TAG and the InferenceService SERVICE serving it.
hailo_service() {
	cat <<EOF
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata: {name: $3, namespace: $1}
spec:
  source: hailo://$4
  hardware: {accelerator: metal}
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata: {name: $2, namespace: $1}
spec: {modelRef: $3, runtime: ollama, replicas: 1}
EOF
}

suite_model() {
	hailo_service "$1" "$1-svc" "$1-model" "$(hailo_tag "$1")"
}

suite_request_model() {
	hailo_tag "$1"
}

# The simulator answers "hailo-sim:" and the last user message, under the
# tag the request named.
suite_expect_reply() {
	printf '*"model":"%s"*hailo-sim: hello from %s*' "$(hailo_tag "$1")" "$1"
}

suite_checks() {
	local h agent_log admitted pulled message reasons reply

	suite_log "memory admission sizes hailo:// before anything is pulled"
	for h in "${HOSTS[@]}"; do
		agent_log=$(docker logs "$h-agent" 2>&1)
		admitted=$(grep -n '"memory check passed"' <<<"$agent_log" | head -1 | cut -d: -f1)
		pulled=$(grep -n '"pulling Ollama model' <<<"$agent_log" | head -1 | cut -d: -f1)
		[ -n "$admitted" ] && [ -n "$pulled" ] && [ "$admitted" -lt "$pulled" ] ||
			fail "$h agent: memory check (line '$admitted') must pass before the first pull (line '$pulled')"
	done

	suite_log "a second hailo:// service on a host is refused"
	hailo_service host-a host-a-second host-a-second-model "$(hailo_tag host-b)" | kubectl apply -f - >/dev/null
	wait_for "InferenceService host-a/host-a-second DeviceInUse" 120 \
		jsonpath_is host-a isvc/host-a-second '{.status.schedulingStatus}' DeviceInUse
	message=$(kubectl -n host-a get isvc/host-a-second -o 'jsonpath={.status.schedulingMessage}')
	case "$message" in
	*host-a/host-a-svc*) ;;
	*) fail "host-a-second's refusal message is '$message', want it to name host-a/host-a-svc" ;;
	esac
	jsonpath_is host-a isvc/host-a-svc '{.status.phase}' Ready ||
		fail "host-a-svc is not Ready after host-a-second's refusal"
	reply=$(chat host-a) || fail "chat with host-a-svc failed after host-a-second's refusal: $reply"

	suite_log "the refused service starts once the owner is deleted"
	kubectl -n host-a delete isvc/host-a-svc >/dev/null
	# The agent re-checks a refused service with a backoff that grows to 60 s
	# (refusalRecheckMax); 180 s covers that, the owner's teardown and the
	# second model's load.
	wait_for "InferenceService host-a/host-a-second Ready" 180 \
		jsonpath_is host-a isvc/host-a-second '{.status.phase}' Ready
	reply=$(chat_service host-a host-a-second "$(hailo_tag host-b)" \
		"*\"model\":\"$(hailo_tag host-b)\"*hailo-sim: hello from host-a*") ||
		fail "chat with host-a-second failed after host-a-svc was deleted: $reply"

	suite_log "hailo:// on another accelerator is refused"
	kubectl apply -f - >/dev/null <<EOF
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata: {name: hailo-on-cpu, namespace: host-a}
spec:
  source: hailo://qwen2.5-instruct:1.5b
  hardware: {accelerator: cpu}
EOF
	wait_for "Model host-a/hailo-on-cpu Failed" 120 jsonpath_is host-a model/hailo-on-cpu '{.status.phase}' Failed
	reasons=$(kubectl -n host-a get model/hailo-on-cpu -o 'jsonpath={.status.conditions[*].reason}')
	case " $reasons " in
	*" InvalidSource "*) ;;
	*) fail "hailo-on-cpu conditions are '$reasons', want InvalidSource" ;;
	esac
}
