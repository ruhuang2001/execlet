#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
tool_bin="$repo_root/.tools/bin"
mkdir -p "$tool_bin"

install_go_tool() {
  local name=$1 package=$2 version=$3
  if [ -x "$tool_bin/$name" ] && go version -m "$tool_bin/$name" | awk -v version="$version" '$1=="mod" && $3==version {found=1} END {exit !found}'; then
    return
  fi
  GOBIN="$tool_bin" go install "$package@$version"
}

install_go_tool actionlint github.com/rhysd/actionlint/cmd/actionlint v1.7.12
install_go_tool shfmt mvdan.cc/sh/v3/cmd/shfmt v3.15.0
install_go_tool apidiff golang.org/x/exp/cmd/apidiff v0.0.0-20261211212107-2c960c75c82f
install_go_tool oasdiff github.com/oasdiff/oasdiff v1.44.0

version=v0.11.0
if ! [ -x "$tool_bin/shellcheck" ] || ! "$tool_bin/shellcheck" --version | grep -Fxq "version: ${version#v}"; then
  case "$(uname -s)-$(uname -m)" in
    Darwin-arm64)
      archive="shellcheck-$version.darwin.aarch64.tar.xz"
      checksum=56affdd8de5527894dca6dc3d7e0a99a873b0f004d7aabc30ae407d3f48b0a79
      ;;
    Darwin-x86_64)
      archive="shellcheck-$version.darwin.x86_64.tar.xz"
      checksum=3c89db4edcab7cf1c27bff178882e0f6f27f7afdf54e859fa041fca10febe4c6
      ;;
    Linux-x86_64)
      archive="shellcheck-$version.linux.x86_64.tar.xz"
      checksum=8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198
      ;;
    Linux-aarch64 | Linux-arm64)
      archive="shellcheck-$version.linux.aarch64.tar.xz"
      checksum=12b331c1d2db6b9eb13cfca64306b1b157a86eb69db83023e261eaa7e7c14588
      ;;
    *)
      echo "unsupported ShellCheck host $(uname -s)-$(uname -m)" >&2
      exit 1
      ;;
  esac
  download_dir=$(mktemp -d)
  trap 'rm -rf "$download_dir"' EXIT
  curl --fail --location --retry 5 --retry-all-errors --retry-delay 2 --silent --show-error \
    "https://github.com/koalaman/shellcheck/releases/download/$version/$archive" \
    --output "$download_dir/shellcheck.tar.xz"
  if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum <"$download_dir/shellcheck.tar.xz")
  elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 <"$download_dir/shellcheck.tar.xz")
  else
    echo "required checksum tool not found: sha256sum or shasum" >&2
    exit 1
  fi
  if [ "${actual%% *}" != "$checksum" ]; then
    echo "checksum mismatch for $archive" >&2
    exit 1
  fi
  tar -xJf "$download_dir/shellcheck.tar.xz" -C "$download_dir"
  install "$download_dir/shellcheck-$version/shellcheck" "$tool_bin/shellcheck"
fi

printf 'quality tools installed in %s\n' "$tool_bin"
