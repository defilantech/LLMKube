#!/usr/bin/env bash
#
# Builds what spec.executor vz runs inside the VM, from pkg/vm/guest:
#
#   hack/build-llmkube-vm-guest.sh kernel <output file>
#       The guest kernel: apple/containerization's arm64 config at
#       containerization_version below, plus gpu.fragment
#       (CONFIG_DRM_VIRTIO_GPU). It builds in a linux/arm64 Debian container,
#       natively on Apple silicon or an arm64 Linux runner.
#   hack/build-llmkube-vm-guest.sh image <OCI layout dir> [<image reference>]
#       The default llamacpp image (enginecontainer.LlamaCppVMImage unless a
#       reference is given): llama.cpp at LLAMA_CPP_BASE_COMMIT with
#       llama.cpp-mtlv.patch and the mtlv library, as a linux/arm64 OCI layout
#       llmkube-metal-agent vm --oci-layout loads.
#
# Needs docker with buildx (image) and network access to GitHub, kernel.org
# and Docker Hub.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
guest="$repo_root/pkg/vm/guest"
containerization_version=0.54.0

usage() {
  echo "usage: $0 kernel <output file> | image <OCI layout dir> [<image reference>]" >&2
  exit 2
}

build_kernel() {
  local output="$1"
  local out_dir
  mkdir -p "$(dirname "$output")"
  out_dir="$(cd "$(dirname "$output")" && pwd)"
  docker run --rm --platform linux/arm64 \
    -v "$guest/kernel:/kernel:ro" -v "$out_dir:/out" \
    docker.io/library/debian:trixie bash -euo pipefail -c "
      apt-get update >/dev/null
      apt-get install -y --no-install-recommends build-essential bc bison flex libssl-dev libelf-dev \
        curl ca-certificates xz-utils python3 cpio >/dev/null
      curl -fsSLo /tmp/config-arm64 \
        https://raw.githubusercontent.com/apple/containerization/$containerization_version/kernel/config-arm64
      WORK=/tmp/kbuild /kernel/build-gpu-kernel.sh /tmp/config-arm64 /tmp/kernel-out gpu /kernel/gpu.fragment
      cp /tmp/kernel-out/vmlinux-arm64-gpu '/out/$(basename "$output")'
    "
  echo "built $output"
}

build_image() {
  local layout="$1" reference="${2:-}"
  if [[ -z "$reference" ]]; then
    reference="$(sed -n 's/^const LlamaCppVMImage = "\(.*\)"$/\1/p' "$repo_root/pkg/enginecontainer/container.go")"
  fi
  [[ -n "$reference" ]] || { echo "could not read LlamaCppVMImage from pkg/enginecontainer/container.go" >&2; exit 1; }
  local context
  context="$(mktemp -d "${TMPDIR:-/tmp}/llmkube-vm-image.XXXXXX")"
  trap 'rm -rf "$context"' RETURN
  git init -q "$context/llama.cpp"
  git -C "$context/llama.cpp" remote add origin https://github.com/ggml-org/llama.cpp
  git -C "$context/llama.cpp" fetch -q --depth 1 origin "$(cat "$guest/LLAMA_CPP_BASE_COMMIT")"
  git -C "$context/llama.cpp" checkout -q FETCH_HEAD
  git -C "$context/llama.cpp" apply "$guest/llama.cpp-mtlv.patch"
  rm -rf "$context/llama.cpp/.git"
  cp -R "$guest/mtlv" "$context/mtlv"
  cp "$guest/image/Dockerfile" "$context/Dockerfile"
  rm -rf "$layout"
  mkdir -p "$layout"
  docker buildx build --platform linux/arm64 --tag "$reference" \
    --output "type=oci,tar=false,dest=$layout" "$context"
  echo "built $reference into $layout"
}

case "${1:-}" in
  kernel) [[ $# -eq 2 ]] || usage; build_kernel "$2" ;;
  image) [[ $# -eq 2 || $# -eq 3 ]] || usage; build_image "$2" "${3:-}" ;;
  *) usage ;;
esac
