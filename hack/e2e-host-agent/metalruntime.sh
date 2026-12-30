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
# MetalRuntime suite of hack/e2e-host-agent.sh, which sources it; see the
# suite contract there. Each host's namespace holds a MetalRuntime, and its
# InferenceService names it in spec.runtime. The engine is test/hostenginesim,
# a static binary on the agent container's $PATH (/usr/local/bin, outside the
# system directories): it answers only to the {servedModel} it was given,
# only after the {modelPath} it was given exists, and its /health and /ready
# answer 503 while it "loads" for 5 seconds. HOST-engine runs the same binary
# as a model file server on 127.0.0.1:8001, the Model's http:// source, so
# the agent downloads the model the way it downloads a GGUF for llama.cpp.
# host-a's MetalRuntime is charged a fraction of the model file and probed
# with httpGet startup and readiness probes; host-b's is charged a fixed size
# and probed with a tcpSocket startup probe and an exec readiness probe.
# host-a also runs hostenginesim as a daemon (HOST-daemon, under
# /inference/v1) that a daemon MetalRuntime loads two models into. Its own
# checks:
#   - the engine's log, and the agent's, show it ran from its MetalRuntime,
#   - a request for another model than {servedModel} is refused by the engine,
#   - host-a's engine failing its readiness probe withdraws its endpoint
#     without a restart, and passing it again restores it,
#   - editing a MetalRuntime restarts the service that runs it,
#   - MetalNode status lists the MetalRuntimes the host can serve,
#   - a MetalRuntime whose binary resolves into /usr/bin is refused,
#   - a MetalRuntime that does not exist is refused,
#   - extraArgs on a MetalRuntime service are refused with ExtraArgsRejected,
#   - a MetalRuntime named like a built-in runtime is refused by the API server,
#   - a route outside the common set reaches host-a's engine, whose
#     MetalRuntime declares it in spec.routes, and is refused for host-b's,
#     whose MetalRuntime does not,
#   - the daemon serves both models through /v1, one model unloaded out of
#     band withdraws only its service's endpoint and is not loaded again,
#     and deleting a service unloads its model and leaves the other serving.

# The suite's engine runs in the harness's agent base image (distroless
# static), so the binary must be static.
METALRUNTIME_ENGINE_BIN=${METALRUNTIME_ENGINE_BIN:-}

# metalruntime_name HOST is the MetalRuntime HOST-svc runs.
metalruntime_name() {
	case $1 in
	host-a) echo "fake-streaming" ;;
	host-b) echo "fake" ;;
	esac
}

suite_images() {
	METALRUNTIME_ENGINE_BIN="$WORK/hostenginesim"
	CGO_ENABLED=0 GOOS=linux go build -o "$METALRUNTIME_ENGINE_BIN" ./test/hostenginesim
}

suite_engine() {
	local h=$1
	docker run -d --name "$h-engine" "${E2E_LABELS[@]}" --hostname "$h" --network kind \
		-v "$METALRUNTIME_ENGINE_BIN:/usr/local/bin/hostenginesim:ro" \
		"$AGENT_BASE_IMG" hostenginesim model-file --listen 127.0.0.1:8001 --size 4194304 >/dev/null
	if [ "$h" = host-a ]; then
		require_free_name host-a-daemon
		docker run -d --name host-a-daemon "${E2E_LABELS[@]}" --network container:host-a-engine \
			-v "$METALRUNTIME_ENGINE_BIN:/usr/local/bin/hostenginesim:ro" \
			"$AGENT_BASE_IMG" hostenginesim daemon --listen 127.0.0.1:10100 --api-prefix /inference/v1 >/dev/null
	fi
}

# The engine is on the agent's $PATH outside the system directories; the
# same binary under /usr/bin stands in for a program the agent must refuse.
suite_agent_volumes() {
	printf '%s\n' "$METALRUNTIME_ENGINE_BIN:/usr/local/bin/hostenginesim:ro" \
		"$METALRUNTIME_ENGINE_BIN:/usr/bin/fake-system-engine:ro"
}

# The agent's --runtime names the host's MetalRuntime, so it starts without
# llama-server.
suite_agent_args() {
	printf '%s\n' --runtime "$(metalruntime_name "$1")" \
		--allowed-download-hosts 127.0.0.1 --download-free-space-headroom 0
}

# metalruntime_objects NAMESPACE prints the namespace's MetalRuntimes: fake
# and fake-streaming, the binary engines; system-engine, whose binary is in
# /usr/bin; and, in host-a, fake-daemon.
metalruntime_objects() {
	cat <<EOF
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: fake, namespace: $1}
spec:
  binary: hostenginesim
  args: [serve, --model, "{modelPath}", --host, "{bindHost}", --port, "{port}",
    --served-model, "{servedModel}", --loading, 5s]
  startupProbe:
    tcpSocket: {}
    periodSeconds: 1
    failureThreshold: 120
  readinessProbe:
    exec:
      command: [hostenginesim, get, "http://127.0.0.1:{port}/ready"]
    periodSeconds: 2
    failureThreshold: 2
  memory: {residentBytes: 256Mi}
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: fake-streaming, namespace: $1}
spec:
  binary: hostenginesim
  args: [serve, --model, "{modelPath}", --host, "{bindHost}", --port, "{port}",
    --served-model, "{servedModel}", --loading, 5s]
  routes:
    - {method: POST, path: /v1/systemone}
  startupProbe:
    httpGet: {path: /health}
    periodSeconds: 1
    failureThreshold: 120
  readinessProbe:
    httpGet: {path: /ready}
    periodSeconds: 2
    failureThreshold: 2
  memory: {modelFileFraction: "0.5"}
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: system-engine, namespace: $1}
spec:
  binary: fake-system-engine
  args: [serve, --model, "{modelPath}", --port, "{port}", --served-model, "{servedModel}"]
  memory: {residentBytes: 256Mi}
EOF
	[ "$1" = host-a ] || return 0
	cat <<EOF
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: fake-daemon, namespace: $1}
spec:
  daemon: {port: 10100, apiPrefix: /inference/v1}
  lifecycle:
    postStart: {exec: {command: [hostenginesim, load, --port, "{port}", "{servedModel}"]}}
    preStop: {exec: {command: [hostenginesim, unload, --port, "{port}", "{servedModel}"]}}
  startupProbe:
    exec: {command: [llmkube-metal-agent, probe, chat, --port, "{port}", --path-prefix, /inference/v1,
      --model, "{servedModel}"]}
    periodSeconds: 1
    failureThreshold: 30
  readinessProbe:
    exec: {command: [llmkube-metal-agent, probe, chat, --port, "{port}", --path-prefix, /inference/v1,
      --model, "{servedModel}"]}
    periodSeconds: 2
    failureThreshold: 2
  memory: {residentBytes: 128Mi}
EOF
}

# metalruntime_service NAMESPACE SERVICE MODEL RUNTIME prints the Model MODEL
# and the InferenceService SERVICE serving it with RUNTIME.
metalruntime_service() {
	cat <<EOF
apiVersion: inference.llmkube.dev/v1alpha1
kind: Model
metadata: {name: $3, namespace: $1}
spec:
  source: http://127.0.0.1:8001/model.gguf
  format: gguf
  hardware: {accelerator: metal}
---
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata: {name: $2, namespace: $1}
spec: {modelRef: $3, runtime: $4, replicas: 1}
EOF
}

suite_model() {
	metalruntime_objects "$1"
	echo "---"
	metalruntime_service "$1" "$1-svc" "$1-model" "$(metalruntime_name "$1")"
}

# The agent tells the engine to serve the modelRef as {servedModel}.
suite_request_model() {
	echo "$1-model"
}

suite_expect_reply() {
	printf '*"model":"%s-model"*metalruntime-engine: hello from %s*' "$1" "$1"
}

# endpoint_ready NAMESPACE SERVICE prints the ready condition of SERVICE's
# agent endpoint.
endpoint_ready() {
	kubectl -n "$1" get endpointslices -l "kubernetes.io/service-name=$2-agent" \
		-o 'jsonpath={.items[*].endpoints[*].conditions.ready}'
}

endpoint_ready_is() { # NAMESPACE SERVICE WANT
	[ "$(endpoint_ready "$1" "$2")" = "$3" ]
}

# refusal_is NAMESPACE SERVICE STATUS PATTERN waits for SERVICE's refusal
# STATUS and fails unless its message matches PATTERN.
refusal_is() {
	local message
	wait_for "InferenceService $1/$2 $3" 120 jsonpath_is "$1" "isvc/$2" '{.status.schedulingStatus}' "$3"
	message=$(kubectl -n "$1" get "isvc/$2" -o 'jsonpath={.status.schedulingMessage}')
	# shellcheck disable=SC2254 # the pattern is the caller's
	case "$message" in $4) ;; *) fail "$2's refusal is '$message', want it to match '$4'" ;; esac
}

# post_service HOST SERVICE PATH prints the reply to one POST of a JSON
# body to PATH on SERVICE in namespace HOST, through the relay, with the
# HTTP status on its last line.
post_service() {
	local h=$1 svc=$2 path=$3 pod phase _
	pod="post-$h-$RANDOM"
	kubectl -n "$h" run "$pod" --restart=Never --image="$CURL_IMG" -- \
		curl -sS -m 60 -w '\n%{http_code}' "http://$svc.$h.svc.cluster.local:8080$path" \
		-H 'Content-Type: application/json' -d '{"state":{},"questions":{}}' >/dev/null
	for _ in $(seq 1 60); do
		phase=$(kubectl -n "$h" get "pod/$pod" -o 'jsonpath={.status.phase}' 2>/dev/null || true)
		case "$phase" in Succeeded | Failed) break ;; esac
		sleep 2
	done
	kubectl -n "$h" logs "pod/$pod" 2>&1 || true
	kubectl -n "$h" delete pod "$pod" --wait=false >/dev/null 2>&1 || true
}

# daemon_events EVENT MODEL prints how many times the daemon logged EVENT
# (loaded or unloaded) for MODEL.
daemon_events() {
	docker logs host-a-daemon 2>&1 | grep -cx "$1 $2" || true
}

daemon_events_are() { # EVENT MODEL WANT
	[ "$(daemon_events "$1" "$2")" = "$3" ]
}

# engine_starts HOST prints how many MetalRuntime engines HOST's agent started.
engine_starts() {
	docker logs "$1-agent" 2>&1 | grep -c '"starting MetalRuntime engine"' || true
}

engine_starts_exceed() { # HOST COUNT
	[ "$(engine_starts "$1")" -gt "$2" ]
}

servable_metalruntimes() {
	kubectl -n "$1" get "metalnode/$1" -o 'jsonpath={.status.servableMetalRuntimes}'
}

servable_lists() { # HOST WANT (a JSON list)
	[ "$(servable_metalruntimes "$1")" = "$2" ]
}

suite_checks() {
	local h name agent_log engine_log reply err port starts

	suite_log "each engine ran from its MetalRuntime"
	for h in "${HOSTS[@]}"; do
		name=$(metalruntime_name "$h")
		agent_log=$(docker logs "$h-agent" 2>&1)
		grep '"MetalRuntime engine ready"' <<<"$agent_log" | grep -Eq "\"metalRuntime\": ?\"$name\"" ||
			fail "$h agent log has no 'MetalRuntime engine ready' line for MetalRuntime $name"
		engine_log=$(docker cp "$h-agent:/root/.local/share/llmkube/models/metalruntime-$name-$h-$h-svc.log" - 2>/dev/null |
			tar -xO 2>/dev/null || true)
		case "$engine_log" in
		*"as \"$h-model\" on 127.0.0.1:"*) ;;
		*) fail "$h engine log is '$engine_log', want it serving $h-model on loopback" ;;
		esac
	done

	suite_log "the engine answers only to its {servedModel}"
	reply=$(chat_service host-a host-a-svc not-this-model '*is not served*') ||
		fail "a request for another model was not refused by the engine: $reply"

	suite_log "failing the readiness probe withdraws the endpoint, passing it restores it"
	agent_log=$(docker logs host-a-agent 2>&1)
	port=$(grep '"MetalRuntime engine ready"' <<<"$agent_log" | tail -1 | grep -Eo '"port": ?[0-9]+' | grep -Eo '[0-9]+$')
	[ -n "$port" ] || fail "host-a agent log names no port for its MetalRuntime engine"
	starts=$(grep -c '"starting MetalRuntime engine"' <<<"$agent_log")
	endpoint_ready_is host-a host-a-svc true || fail "host-a-svc's endpoint is not ready before the readiness check"
	docker exec host-a-engine hostenginesim post "http://127.0.0.1:$port/fail-ready" ||
		fail "could not turn host-a's engine readiness off"
	# failureThreshold 2 x periodSeconds 2, plus the API write.
	wait_for "host-a-svc endpoint withdrawn" 30 endpoint_ready_is host-a host-a-svc false
	[ "$(docker logs host-a-agent 2>&1 | grep -c '"starting MetalRuntime engine"')" = "$starts" ] ||
		fail "a failing readiness probe restarted host-a's engine"
	# The heartbeat re-registers every 30 s; a not-ready engine must stay out.
	sleep 35
	endpoint_ready_is host-a host-a-svc false || fail "the heartbeat restored a not-ready engine's endpoint"
	docker exec host-a-engine hostenginesim post "http://127.0.0.1:$port/pass-ready" ||
		fail "could not turn host-a's engine readiness back on"
	wait_for "host-a-svc endpoint restored" 30 endpoint_ready_is host-a host-a-svc true
	reply=$(chat host-a) || fail "chat with host-a-svc failed after its endpoint was restored: $reply"

	suite_log "a declared route reaches the engine, an undeclared one is refused"
	reply=$(post_service host-a host-a-svc /v1/systemone)
	case "$reply" in
	*"metalruntime-engine systemone"*200) ;;
	*) fail "POST /v1/systemone to host-a-svc, whose MetalRuntime declares it, got '$reply', want the engine's 200" ;;
	esac
	reply=$(post_service host-b host-b-svc /v1/systemone)
	case "$reply" in
	*"path is not allowed"*403) ;;
	*) fail "POST /v1/systemone to host-b-svc, whose MetalRuntime does not declare it, got '$reply', want 403" ;;
	esac

	suite_log "editing a MetalRuntime restarts the service that runs it"
	starts=$(engine_starts host-b)
	kubectl -n host-b patch metalruntime/fake --type merge -p '{"spec":{"env":{"E2E_EDIT":"1"}}}' >/dev/null
	wait_for "host-b-svc restarted" 120 engine_starts_exceed host-b "$starts"
	wait_for "InferenceService host-b/host-b-svc Ready" 120 jsonpath_is host-b isvc/host-b-svc '{.status.phase}' Ready
	reply=$(chat host-b) || fail "chat with host-b-svc failed after its MetalRuntime was edited: $reply"

	suite_log "MetalNode status lists the MetalRuntimes each host can serve"
	wait_for "MetalNode host-a servableMetalRuntimes" 60 servable_lists host-a '["fake","fake-daemon","fake-streaming"]'
	wait_for "MetalNode host-b servableMetalRuntimes" 60 servable_lists host-b '["fake","fake-streaming"]'

	suite_log "a MetalRuntime whose binary resolves into /usr/bin is refused"
	metalruntime_service host-a host-a-system host-a-model system-engine | kubectl apply -f - >/dev/null
	refusal_is host-a host-a-system RuntimeNotAvailable \
		'*binary "fake-system-engine" resolves to /usr/bin/fake-system-engine, inside the system directory /usr/bin*'
	kubectl -n host-a delete isvc/host-a-system >/dev/null

	suite_log "a MetalRuntime that does not exist is refused"
	metalruntime_service host-a host-a-unknown host-a-model no-such-runtime | kubectl apply -f - >/dev/null
	refusal_is host-a host-a-unknown RuntimeNotAvailable \
		'*no built-in runtime or MetalRuntime named "no-such-runtime" exists in namespace "host-a"*'
	kubectl -n host-a delete isvc/host-a-unknown >/dev/null

	suite_log "extraArgs on a MetalRuntime service are refused"
	kubectl apply -f - >/dev/null <<EOF
apiVersion: inference.llmkube.dev/v1alpha1
kind: InferenceService
metadata: {name: host-a-extra, namespace: host-a}
spec: {modelRef: host-a-model, runtime: fake, replicas: 1, extraArgs: ["--threads", "4"]}
EOF
	refusal_is host-a host-a-extra ExtraArgsRejected "*the MetalRuntime's spec.args*"
	kubectl -n host-a delete isvc/host-a-extra >/dev/null
	jsonpath_is host-a isvc/host-a-svc '{.status.phase}' Ready ||
		fail "host-a-svc is not Ready after the refused services"

	suite_log "a MetalRuntime named like a built-in runtime is refused by the API server"
	if err=$(kubectl apply -f - 2>&1 <<EOF
apiVersion: inference.llmkube.dev/v1alpha1
kind: MetalRuntime
metadata: {name: llamacpp, namespace: host-a}
spec: {binary: hostenginesim, memory: {residentBytes: 1Gi}}
EOF
	); then
		fail "the API server admitted a MetalRuntime named llamacpp"
	fi
	case "$err" in
	*"metadata.name is a built-in runtime name"*) ;;
	*) fail "a MetalRuntime named llamacpp was refused with '$err', want the CEL message" ;;
	esac

	suite_log "a daemon MetalRuntime serves two models through /v1"
	for name in one two; do
		metalruntime_service host-a "host-a-daemon-$name" "host-a-daemon-m-$name" fake-daemon |
			kubectl apply -f - >/dev/null
	done
	for name in one two; do
		wait_for "InferenceService host-a/host-a-daemon-$name Ready" 180 \
			jsonpath_is host-a "isvc/host-a-daemon-$name" '{.status.phase}' Ready
		reply=$(chat_service host-a "host-a-daemon-$name" "host-a-daemon-m-$name" \
			'*metalruntime-daemon: hello from host-a*') ||
			fail "chat with host-a-daemon-$name through /v1 failed: $reply"
		daemon_events_are loaded "host-a-daemon-m-$name" 1 ||
			fail "the daemon loaded host-a-daemon-m-$name $(daemon_events loaded "host-a-daemon-m-$name") times, want 1"
	done

	suite_log "a model unloaded out of band withdraws only its service's endpoint"
	docker exec host-a-daemon hostenginesim unload --port 10100 host-a-daemon-m-one ||
		fail "could not unload host-a-daemon-m-one"
	wait_for "host-a-daemon-one endpoint withdrawn" 30 endpoint_ready_is host-a host-a-daemon-one false
	endpoint_ready_is host-a host-a-daemon-two true || fail "unloading one model withdrew the other's endpoint"
	reply=$(chat_service host-a host-a-daemon-two host-a-daemon-m-two '*metalruntime-daemon: hello from host-a*') ||
		fail "chat with host-a-daemon-two failed after the other model was unloaded: $reply"

	suite_log "a model stopped out of band is not loaded again"
	sleep 20
	daemon_events_are loaded host-a-daemon-m-one 1 ||
		fail "the agent loaded host-a-daemon-m-one again after it was stopped out of band"
	endpoint_ready_is host-a host-a-daemon-one false || fail "host-a-daemon-one's endpoint came back with no load"

	suite_log "deleting a service unloads its model and leaves the other serving"
	kubectl -n host-a delete isvc/host-a-daemon-two >/dev/null
	wait_for "the daemon unloaded host-a-daemon-m-two" 60 daemon_events_are unloaded host-a-daemon-m-two 1
	docker exec host-a-daemon hostenginesim load --port 10100 host-a-daemon-m-one ||
		fail "could not load host-a-daemon-m-one again"
	wait_for "host-a-daemon-one endpoint restored" 30 endpoint_ready_is host-a host-a-daemon-one true
	reply=$(chat_service host-a host-a-daemon-one host-a-daemon-m-one '*metalruntime-daemon: hello from host-a*') ||
		fail "chat with host-a-daemon-one failed after the other service was deleted: $reply"
	daemon_events_are unloaded host-a-daemon-m-one 1 ||
		fail "deleting host-a-daemon-two unloaded host-a-daemon-m-one too"
	kubectl -n host-a delete isvc/host-a-daemon-one >/dev/null
}
