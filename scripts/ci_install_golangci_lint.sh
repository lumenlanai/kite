#!/usr/bin/env bash
# Each job owns its binary: never extract over another runner's live executable.
set -euo pipefail

version=v2.12.2 # Keep full and light CI on the same pinned release.
[[ $(uname -s) == Linux ]] || { echo 'This CI installer requires Linux' >&2; exit 1; }
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo 'Unsupported runner architecture' >&2; exit 1 ;;
esac

install_dir=$(mktemp -d "${RUNNER_TEMP:?}/golangci-lint.XXXXXXXX")
# Failed downloads/extractions must never publish a partially installed tool.
trap 'rm -rf -- "$install_dir"' EXIT
asset="golangci-lint-${version#v}-linux-$arch"
base="https://github.com/golangci/golangci-lint/releases/download/$version"
curl --fail --silent --show-error --location --retry 3 \
  "$base/$asset.tar.gz" -o "$install_dir/$asset.tar.gz"
curl --fail --silent --show-error --location --retry 3 \
  "$base/golangci-lint-${version#v}-checksums.txt" -o "$install_dir/checksums.txt"
(
  cd "$install_dir"
  awk -v name="$asset.tar.gz" '$2 == name { print }' checksums.txt > selected.sha256
  [[ $(wc -l < selected.sha256) -eq 1 ]]
  sha256sum --check selected.sha256
  tar -xzf "$asset.tar.gz"
)
"$install_dir/$asset/golangci-lint" version
printf '%s\n' "$install_dir/$asset" >> "${GITHUB_PATH:?}"
# RUNNER_TEMP is cleaned by the runner after the job, once lint has finished.
trap - EXIT
