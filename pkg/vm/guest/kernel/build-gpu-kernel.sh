#!/bin/bash
# Build an arm64 kernel for container VMs that carry the Metal virtio-gpu device:
# apple/containerization's kernel/config-arm64 (at the tag container 1.7.1 pins), built against the
# source its kernel/Makefile uses, plus the options listed in each fragment file. No patches.
# Modules are off in cz's config, so every option is built in (=y).
# Runs on any arm64 Linux with a native toolchain (the spike VM works).
# Usage: build-gpu-kernel.sh <config-arm64> <outdir> <name> <fragment>...
#   gpu.fragment -> GPU containers (hack/build-llmkube-vm-guest.sh kernel runs it)
set -euo pipefail
KVER=${KVER:-6.18.5}
CONFIG=$(realpath "$1"); OUT=$(realpath -m "$2"); NAME=$3; shift 3
WORK=${WORK:-$HOME/kbuild-gpu}
mkdir -p "$WORK" "$OUT"
FRAGS=(); for f in "$@"; do FRAGS+=("$(realpath "$f")"); done
cd "$WORK"
if [ ! -f "linux-$KVER.tar.xz" ]; then
  # Checked against kernel.org's sha256sums.asc (the list, not its signature).
  curl -fsSLo "linux-$KVER.tar.xz.part" "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-$KVER.tar.xz"
  want=$(curl -fsSL https://cdn.kernel.org/pub/linux/kernel/v6.x/sha256sums.asc | awk -v f="linux-$KVER.tar.xz" '$2 == f {print $1}')
  got=$(sha256sum "linux-$KVER.tar.xz.part" | awk '{print $1}')
  if [ -z "$want" ] || [ "$want" != "$got" ]; then echo "linux-$KVER.tar.xz does not match sha256sums.asc" >&2; exit 1; fi
  mv "linux-$KVER.tar.xz.part" "linux-$KVER.tar.xz"
fi
[ -d "linux-$KVER" ] || tar -xf "linux-$KVER.tar.xz"
cd "linux-$KVER"
cp "$CONFIG" .config
OPTS=$(grep -h -v -E '^\s*(#|$)' "${FRAGS[@]}")
for o in $OPTS; do ./scripts/config --enable "$o"; done
make ARCH=arm64 olddefconfig >/dev/null
missing=0
for o in $OPTS; do grep -q "^CONFIG_$o=y" .config || { echo "CONFIG_$o did not stick" >&2; missing=1; }; done
[ $missing -eq 0 ] || exit 1
make ARCH=arm64 -j"$(nproc)" Image
cp arch/arm64/boot/Image "$OUT/vmlinux-arm64-$NAME"
cp .config "$OUT/config-arm64-$NAME"
echo "built $OUT/vmlinux-arm64-$NAME ($KVER)"
