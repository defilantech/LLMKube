#!/usr/bin/env bash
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

# End-to-end test of the metal-agent on Linux hosts. A kind cluster runs the
# operator; two hosts ("host-a" and "host-b") each run the agent in a
# container on the kind network, next to an engine, and each joins as a
# MetalNode in a namespace of its own. An engine suite, SUITE (a file in
# hack/e2e-host-agent/), supplies the engine, the model each host serves and
# checks of its own. For every suite the harness checks that:
#   - every MetalNode passes the dial-back,
#   - each host serves its own InferenceService through the relay,
#   - each host serves only its own namespace (Endpoints point at that host,
#     its agent's log never names the other host's service).
#
# A suite is a bash file the harness sources. It defines these functions;
# the harness fails at once when one is missing:
#   suite_images              build the suite's engine images.
#   suite_engine HOST DIR     start the container HOST-engine on the kind
#                             network with hostname HOST and the labels in
#                             E2E_LABELS (docker run "${E2E_LABELS[@]}"). HOST's
#                             agent runs in its network namespace, so an engine
#                             there is the agent's localhost. DIR is mounted in
#                             the agent's container at /host.
#   suite_agent_args HOST     print the agent flags the suite adds, one per
#                             line.
#   suite_model HOST          print the Model HOST-model and the
#                             InferenceService HOST-svc, in namespace HOST.
#   suite_request_model HOST  print the model a chat request to HOST-svc names.
#   suite_expect_reply HOST   print a shell pattern a chat reply from HOST-svc
#                             to "hello from HOST" matches.
#   suite_checks              run the suite's own checks, after the
#                             harness's.
# and may define:
#   suite_agent_volumes HOST  print the extra volumes HOST's agent container
#                             mounts, one SOURCE:TARGET[:ro] per line.
#   suite_cleanup             remove what the suite made beyond its labeled
#                             containers, which the harness removes. Every
#                             cleanup calls it.
# A suite logs with suite_log and uses the harness's fail, wait_for,
# jsonpath_is, chat and chat_service, and HOSTS, WORK and E2E_LABELS. The harness removes
# only containers with those labels, never one by name alone.
#
# Needs docker, kind, kubectl and go. KEEP=true leaves the cluster, the
# containers and the host namespaces up for inspection; the next run removes
# the containers and namespaces before it starts.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
SUITE=${SUITE:-hailo}
SUITE_FILE=$ROOT/hack/e2e-host-agent/$SUITE.sh
CLUSTER=${KIND_CLUSTER:-llmkube-host-agent-e2e}
IMG=${IMG:-example.com/llmkube:host-agent-e2e}
ROUTER_PROXY_IMG=${ROUTER_PROXY_IMG:-ghcr.io/defilantech/llmkube-router-proxy:dev}
KUSTOMIZE=${KUSTOMIZE:-$ROOT/bin/kustomize}
CURL_IMG=curlimages/curl:8.11.1
# The multi-arch index digest of distroless static-debian12, so linux/amd64
# and linux/arm64 hosts both pull a fixed image.
AGENT_BASE_IMG=gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
KEEP=${KEEP:-false}
HOSTS=(host-a host-b)
# E2E_LABELS mark every container this harness and its suite start, and
# scope every container removal to them and to this cluster.
E2E_LABELS=(--label llmkube-e2e=host-agent --label "llmkube-e2e-cluster=$CLUSTER")

WORK=$(mktemp -d)
CREATED_CLUSTER=false

log() { printf '==> harness: %s\n' "$*"; }
suite_log() { printf '==> %s: %s\n' "$SUITE" "$*"; }

dump() {
	for h in "${HOSTS[@]}"; do
		echo "--- $h agent (last 40 lines)"
		docker logs --tail 40 "$h-agent" 2>&1 || true
	done
	kubectl get metalnode,model,isvc -A 2>&1 || true
}

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	dump >&2
	exit 1
}

# remove_containers removes the containers this harness and its suite
# started for this cluster, found by their labels, then runs the suite's
# cleanup.
remove_containers() {
	local ids
	ids=$(docker ps -aq --filter label=llmkube-e2e=host-agent --filter "label=llmkube-e2e-cluster=$CLUSTER")
	if [ -n "$ids" ]; then
		# shellcheck disable=SC2086 # one container id per word
		docker rm -f $ids >/dev/null
	fi
	if declare -F suite_cleanup >/dev/null; then
		suite_cleanup
	fi
}

# require_free_name fails when a container named NAME exists: it is not one
# this harness started for this cluster, which remove_containers removed.
require_free_name() {
	if [ -n "$(docker ps -aq --filter "name=^$1\$")" ]; then
		fail "a container named $1 exists and was not started by this harness for cluster $CLUSTER; remove it"
	fi
}

# remove_hosts removes the host containers and namespaces; WAIT=true waits
# for the namespaces to go.
remove_hosts() {
	local wait=$1
	remove_containers
	if kubectl config current-context 2>/dev/null | grep -qx "kind-$CLUSTER"; then
		kubectl delete namespace "${HOSTS[@]}" --ignore-not-found --wait="$wait" --timeout=300s >/dev/null
	fi
}

cleanup() {
	if [ "$KEEP" = true ]; then
		log "KEEP=true: leaving cluster $CLUSTER, containers, host namespaces and $WORK"
		return
	fi
	if [ "$CREATED_CLUSTER" = true ]; then
		remove_containers || true
		kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
	else
		remove_hosts false || true
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT

# wait_for DESCRIPTION TIMEOUT_SECONDS COMMAND...
wait_for() {
	local what=$1 timeout=$2
	shift 2
	local end=$((SECONDS + timeout))
	until "$@" >/dev/null 2>&1; do
		[ "$SECONDS" -lt "$end" ] || fail "timed out after ${timeout}s waiting for $what"
		sleep 3
	done
}

jsonpath_is() { # NAMESPACE RESOURCE JSONPATH WANT
	[ "$(kubectl -n "$1" get "$2" -o "jsonpath=$3" 2>/dev/null)" = "$4" ]
}

# chat HOST prints the reply of HOST-svc to "hello from HOST", which must
# match the suite's pattern.
chat() {
	chat_service "$1" "$1-svc" "$(suite_request_model "$1")" "$(suite_expect_reply "$1")"
}

# chat_service HOST SERVICE MODEL PATTERN prints the reply to one chat
# completion through the relay, asking SERVICE in namespace HOST for MODEL to
# answer "hello from HOST", and fails unless a reply matches PATTERN. Each try
# runs curl in a pod and reads its log once the pod has finished, since
# kubectl run --attach can miss the output of a pod that exits quickly.
chat_service() {
	local h=$1 svc=$2 model=$3 want=$4 pod reply="" phase try _
	for try in 1 2 3; do
		pod="chat-$h-$try-$RANDOM"
		kubectl -n "$h" run "$pod" --restart=Never --image="$CURL_IMG" -- \
			curl -sS -m 60 "http://$svc.$h.svc.cluster.local:8080/v1/chat/completions" \
			-H 'Content-Type: application/json' \
			-d "{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"hello from $h\"}]}" \
			>/dev/null
		for _ in $(seq 1 60); do
			phase=$(kubectl -n "$h" get "pod/$pod" -o 'jsonpath={.status.phase}' 2>/dev/null || true)
			case "$phase" in Succeeded | Failed) break ;; esac
			sleep 2
		done
		reply=$(kubectl -n "$h" logs "pod/$pod" 2>&1 || true)
		kubectl -n "$h" delete pod "$pod" --wait=false >/dev/null 2>&1 || true
		# shellcheck disable=SC2254 # want is a pattern
		case "$reply" in $want)
			printf '%s' "$reply"
			return 0
			;;
		esac
		sleep 5
	done
	printf '%s' "$reply"
	return 1
}

[ -f "$SUITE_FILE" ] || fail "no suite $SUITE: $SUITE_FILE does not exist"
# shellcheck source=/dev/null
. "$SUITE_FILE"
for fn in suite_images suite_engine suite_agent_args suite_model suite_request_model suite_expect_reply \
	suite_checks; do
	declare -F "$fn" >/dev/null || fail "suite $SUITE ($SUITE_FILE) does not define $fn"
done

cd "$ROOT"

log "cluster $CLUSTER, suite $SUITE"
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
	kind create cluster --name "$CLUSTER"
	CREATED_CLUSTER=true
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null

log "remove what an earlier run left"
remove_hosts true

log "images"
make docker-build IMG="$IMG"
make docker-build-router-proxy ROUTER_PROXY_IMG="$ROUTER_PROXY_IMG"
kind load docker-image "$IMG" "$ROUTER_PROXY_IMG" --name "$CLUSTER"
suite_log "images"
suite_images

log "operator"
make manifests >/dev/null
"$KUSTOMIZE" build config/default |
	sed -E "s#image: ghcr.io/defilantech/llmkube-controller:[^[:space:]]+#image: $IMG#" |
	kubectl apply --server-side --force-conflicts -f - >/dev/null
kubectl -n llmkube-system rollout status deploy/llmkube-controller-manager --timeout=300s

log "binaries"
CGO_ENABLED=0 GOOS=linux go build -o "$WORK/llmkube-metal-agent" ./cmd/metal-agent
go build -o "$WORK/llmkube" ./cmd/cli

CP_IP=$(docker inspect "$CLUSTER-control-plane" -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}')
CA=$(kubectl config view --raw --minify -o 'jsonpath={.clusters[0].cluster.certificate-authority-data}')

join_host() {
	local h=$1 dir="$WORK/$1" arg args=()
	mkdir -p "$dir"
	kubectl create namespace "$h" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
	"$WORK/llmkube" metal token create "$h" -n "$h" --server "https://$CP_IP:6443" --assume-same-server >/dev/null
	kubectl -n "$h" delete secret "llmkube-metal-$h-join" >/dev/null
	kubectl -n "$h" create token "llmkube-metal-$h" --duration=2h >"$dir/token"
	cat >"$dir/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters:
- name: e2e
  cluster:
    server: https://$CP_IP:6443
    certificate-authority-data: $CA
users:
- name: $h
  user:
    tokenFile: /host/token
contexts:
- name: $h
  context: {cluster: e2e, user: $h, namespace: $h}
current-context: $h
EOF
	chmod 600 "$dir/token" "$dir/kubeconfig"
	require_free_name "$h-engine"
	require_free_name "$h-agent"
	suite_log "engine for $h"
	suite_engine "$h" "$dir"
	[ "$(docker inspect -f '{{index .Config.Labels "llmkube-e2e-cluster"}}' "$h-engine")" = "$CLUSTER" ] ||
		fail "suite $SUITE started $h-engine without the labels in E2E_LABELS"
	while IFS= read -r arg; do args+=("$arg"); done < <(suite_agent_args "$h")
	local volume volumes=()
	if declare -F suite_agent_volumes >/dev/null; then
		while IFS= read -r volume; do volumes+=(-v "$volume"); done < <(suite_agent_volumes "$h")
	fi
	docker run -d --name "$h-agent" "${E2E_LABELS[@]}" --network "container:$h-engine" \
		-v "$dir:/host" -v "$WORK/llmkube-metal-agent:/usr/local/bin/llmkube-metal-agent:ro" \
		${volumes[@]+"${volumes[@]}"} \
		"$AGENT_BASE_IMG" llmkube-metal-agent \
		--kubeconfig /host/kubeconfig --namespace "$h" --metal-node "$h" \
		--renew-service-account-token ${args[@]+"${args[@]}"} >/dev/null
}

log "hosts"
for h in "${HOSTS[@]}"; do join_host "$h"; done
for h in "${HOSTS[@]}"; do
	wait_for "MetalNode $h Reachable" 300 \
		jsonpath_is "$h" "metalnode/$h" '{.status.conditions[?(@.type=="Reachable")].status}' True
done

log "services"
for h in "${HOSTS[@]}"; do suite_model "$h" | kubectl apply -f - >/dev/null; done
for h in "${HOSTS[@]}"; do
	wait_for "InferenceService $h/$h-svc Ready" 300 jsonpath_is "$h" "isvc/$h-svc" '{.status.phase}' Ready
done

log "chat through the relay"
for h in "${HOSTS[@]}"; do
	reply=$(chat "$h") || fail "chat with $h-svc failed, or its reply does not match the suite's: $reply"
done

log "each host serves only its own namespace"
for h in "${HOSTS[@]}"; do
	host_ip=$(kubectl -n "$h" get "metalnode/$h" -o 'jsonpath={.status.hostIP}')
	eps=$(kubectl -n "$h" get endpointslices -l "kubernetes.io/service-name=$h-svc-agent" \
		-o 'jsonpath={.items[*].endpoints[*].addresses[*]}')
	[ -n "$host_ip" ] && [ "$eps" = "$host_ip" ] ||
		fail "$h-svc-agent endpoints are '$eps', want only MetalNode $h at '$host_ip'"
	for other in "${HOSTS[@]}"; do
		[ "$other" = "$h" ] && continue
		if docker logs "$h-agent" 2>&1 | grep -q "$other-svc"; then
			fail "$h agent log names $other-svc, a service outside its namespace"
		fi
	done
done

suite_checks

log "PASS"
