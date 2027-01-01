#!/usr/bin/env bash
# Render Formula/llmkube.rb and Formula/llmkube-metal-agent.rb from the release
# checksums and publish them to the Homebrew tap.
#
# Why a hand-maintained formula: GoReleaser removed the `brews` option in v2.16
# (formulae are meant to build from source, so it steers binary distribution to
# `homebrew_casks`). But casks are macOS-only, which drops Linux Homebrew for a
# cross-platform CLI. A binary-download formula selects the right prebuilt
# archive per OS/arch and works on macOS AND Linux from one artifact and one
# `brew install defilantech/tap/llmkube`. See defilantech/LLMKube#1039 / #1040.
#
# The metal-agent formula installs the binary the cask installs, from the
# metal-agent archive, signed as GoReleaser left it: Homebrew changes no Mach-O
# file of a formula that links nothing in its Cellar. It has the service block
# `brew services` needs (#2753), and Homebrew does not quarantine a formula's
# files (#2755).
#
# Usage: publish-homebrew-formula.sh <version> [checksums-file]
#   DRY_RUN=1 prints the rendered formula and exits (no clone, no push);
#   DRY_RUN_FORMULA=llmkube-metal-agent prints the agent's (default: llmkube).
set -euo pipefail

VERSION="${1:?usage: publish-homebrew-formula.sh <version> [checksums-file]}"
CHECKSUMS="${2:-dist/checksums.txt}"
TAP_SLUG="defilantech/homebrew-tap"

# sha_for prints the sha256 of the release archive named $1, reading
# GoReleaser's "<sha256>  <filename>" checksums file.
sha_for() {
  local archive="$1" line
  line=$(grep -E "[[:space:]]${archive//./\\.}\$" "$CHECKSUMS" || true)
  [ -n "$line" ] || { echo "no checksum for ${archive} in $CHECKSUMS" >&2; exit 1; }
  echo "${line%% *}"
}

DARWIN_ARM=$(sha_for "LLMKube_${VERSION}_darwin_arm64.tar.gz")
DARWIN_AMD=$(sha_for "LLMKube_${VERSION}_darwin_amd64.tar.gz")
LINUX_ARM=$(sha_for "LLMKube_${VERSION}_linux_arm64.tar.gz")
LINUX_AMD=$(sha_for "LLMKube_${VERSION}_linux_amd64.tar.gz")
# The metal_agent_archive_name in .goreleaser.yaml.
AGENT_ARCHIVE="LLMKube-metal-agent_${VERSION}"
AGENT_DARWIN_ARM=$(sha_for "${AGENT_ARCHIVE}_darwin_arm64.tar.gz")
AGENT_DARWIN_AMD=$(sha_for "${AGENT_ARCHIVE}_darwin_amd64.tar.gz")

render() {
  cat <<EOF
class Llmkube < Formula
  desc "GPU-accelerated Kubernetes operator for local LLM inference"
  homepage "https://github.com/defilantech/LLMKube"
  version "${VERSION}"
  license "Apache-2.0"

  on_macos do
    on_arm do
      url "https://github.com/defilantech/LLMKube/releases/download/v${VERSION}/LLMKube_${VERSION}_darwin_arm64.tar.gz"
      sha256 "${DARWIN_ARM}"
    end
    on_intel do
      url "https://github.com/defilantech/LLMKube/releases/download/v${VERSION}/LLMKube_${VERSION}_darwin_amd64.tar.gz"
      sha256 "${DARWIN_AMD}"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/defilantech/LLMKube/releases/download/v${VERSION}/LLMKube_${VERSION}_linux_arm64.tar.gz"
      sha256 "${LINUX_ARM}"
    end
    on_intel do
      url "https://github.com/defilantech/LLMKube/releases/download/v${VERSION}/LLMKube_${VERSION}_linux_amd64.tar.gz"
      sha256 "${LINUX_AMD}"
    end
  end

  def install
    bin.install "llmkube"
  end

  test do
    assert_match "llmkube", shell_output("#{bin}/llmkube version 2>&1")
  end
end
EOF
}

# The service block runs the agent with the file `llmkube metal join --service
# brew` writes. It cannot carry the Nice -5 of join's own plists: a negative
# nice needs require_root, and `brew services start` without sudo then warns.
render_metal_agent() {
  cat <<EOF
class LlmkubeMetalAgent < Formula
  desc "Runs LLM inference on Apple Silicon for a Kubernetes cluster"
  homepage "https://github.com/defilantech/LLMKube"
  license "Apache-2.0"

  depends_on "llama.cpp"
  depends_on :macos

  if Hardware::CPU.arm?
    url "https://github.com/defilantech/LLMKube/releases/download/v${VERSION}/${AGENT_ARCHIVE}_darwin_arm64.tar.gz"
    sha256 "${AGENT_DARWIN_ARM}"
  else
    url "https://github.com/defilantech/LLMKube/releases/download/v${VERSION}/${AGENT_ARCHIVE}_darwin_amd64.tar.gz"
    sha256 "${AGENT_DARWIN_AMD}"
  end

  def install
    bin.install "llmkube-metal-agent"
  end

  def caveats
    <<~EOS
      The llmkube CLI is a separate formula: brew install defilantech/tap/llmkube
      The agent does not start until you join a cluster with brew services:
        llmkube metal join <join-string> --service brew
      On a Mac nobody logs in to, run it at boot as its own account instead:
        sudo llmkube metal join <join-string> --service brew --system
      join writes #{etc}/llmkube/metal-agent.yaml, the agent's flags.
      To stop the agent and its engines: llmkube metal leave (sudo and --system for a system join)
    EOS
  end

  service do
    run [opt_bin/"llmkube-metal-agent", "--config", etc/"llmkube/metal-agent.yaml"]
    keep_alive successful_exit: false
    environment_variables PATH: std_service_path_env, GGML_METAL_ENABLE: "1"
    throttle_interval 30
    log_path var/"log/llmkube/metal-agent.log"
    error_log_path var/"log/llmkube/metal-agent.log"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/llmkube-metal-agent --version")
  end
end
EOF
}

if [ "${DRY_RUN:-}" = "1" ]; then
  case "${DRY_RUN_FORMULA:-llmkube}" in
    llmkube) render ;;
    llmkube-metal-agent) render_metal_agent ;;
    *)
      echo "DRY_RUN_FORMULA must be llmkube or llmkube-metal-agent, not ${DRY_RUN_FORMULA}" >&2
      exit 2
      ;;
  esac
  exit 0
fi

: "${HOMEBREW_TAP_TOKEN:?HOMEBREW_TAP_TOKEN is required to push the tap}"
workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT
git clone --depth 1 "https://x-access-token:${HOMEBREW_TAP_TOKEN}@github.com/${TAP_SLUG}.git" "$workdir/tap"

mkdir -p "$workdir/tap/Formula"
render >"$workdir/tap/Formula/llmkube.rb"
render_metal_agent >"$workdir/tap/Formula/llmkube-metal-agent.rb"
# Retire the macOS-only cask; the cross-platform formula supersedes it.
git -C "$workdir/tap" rm -f --ignore-unmatch Casks/llmkube.rb
git -C "$workdir/tap" add Formula/llmkube.rb Formula/llmkube-metal-agent.rb

if git -C "$workdir/tap" diff --cached --quiet; then
  echo "llmkube formulae already at v${VERSION}; nothing to publish"
  exit 0
fi

git -C "$workdir/tap" \
  -c user.name="github-actions[bot]" \
  -c user.email="41898282+github-actions[bot]@users.noreply.github.com" \
  commit -m "Update llmkube and llmkube-metal-agent to v${VERSION} (formulae)"
git -C "$workdir/tap" push
echo "published the llmkube and llmkube-metal-agent formulae v${VERSION} to ${TAP_SLUG}"
