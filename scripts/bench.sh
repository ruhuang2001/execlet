#!/usr/bin/env bash
set -euo pipefail

if (($# < 5 || $# > 6)); then
  echo "usage: bench.sh ROOT LABEL COUNT PATTERN DURATION [REFERENCE]" >&2
  exit 2
fi

repo=$(cd "$(dirname "$0")/.." && pwd)
root=$1
if [[ -z "$root" ]]; then
  echo "ROOT must be non-empty" >&2
  exit 2
fi
label=$2
count=$3
pattern=$4
duration=$5
reference=${6:-}
if [[ ! "$label" =~ ^[a-zA-Z0-9._-]+$ || ! "$count" =~ ^[1-9][0-9]*$ ]]; then
  echo "expected a simple label and a positive repetition count" >&2
  exit 2
fi
if [[ " $(go env GOFLAGS) " == *" -race "* ]]; then
  echo "benchmarks require a non-race Go build" >&2
  exit 2
fi
mkdir -p "$root/bench"
out=$(cd "$root/bench" && pwd)
source_dir=$repo
revision=$(git -C "$repo" rev-parse HEAD)
harness=(internal/daemon/output_bench_test.go internal/daemon/event_journal_bench_test.go cmd/execletctl/mcp_sync_bench_test.go)
working_tree_dirty=false
dirty_paths=(':(glob)cmd/**/*.go' ':(glob)internal/**/*.go' go.mod go.sum)
if [[ -n "$reference" ]]; then
  dirty_paths=("${harness[@]}")
fi
if [ -n "$(git --no-optional-locks -C "$repo" status --porcelain=v1 --untracked-files=normal -- "${dirty_paths[@]}")" ]; then
  working_tree_dirty=true
fi
if [ -n "$reference" ]; then
  revision=$(git -C "$repo" rev-parse --verify --end-of-options "$reference^{commit}")
  source_dir=$(mktemp -d)
  trap 'rm -rf "$source_dir"' EXIT
  git -C "$repo" archive "$revision" | tar -x -C "$source_dir"
  for path in "${harness[@]}"; do
    cp "$repo/$path" "$source_dir/$path"
  done
fi
cd "$source_dir"
temp_root=${GOTMPDIR:-${TMPDIR:-/tmp}}
if command -v sha256sum >/dev/null 2>&1; then
  sha256=(sha256sum)
elif command -v shasum >/dev/null 2>&1; then
  sha256=(shasum -a 256)
else
  echo "required checksum tool not found: sha256sum or shasum" >&2
  exit 1
fi
harness_hash=$(cat "${harness[@]}" | "${sha256[@]}" | awk '{print $1}')
source_hash=$(find cmd internal -type f -name '*.go' -print | LC_ALL=C sort | xargs "${sha256[@]}" | "${sha256[@]}" | awk '{print $1}')
{
  printf 'label=%s\ncommit=%s\ndate_utc=%s\n' "$label" "$revision" "$(date -u +%FT%TZ)"
  printf 'harness_sha256=%s\n' "$harness_hash"
  printf 'go_sources_sha256=%s\n' "$source_hash"
  printf 'working_tree_dirty=%s\n' "$working_tree_dirty"
  printf 'go_version=%s\ngomaxprocs=%s\n' "$(go version)" "${GOMAXPROCS:-auto}"
  printf 'go_flags=%s\n' "$(go env GOFLAGS)"
  printf 'benchmark_pattern=%s\ncount=%s\nbenchtime=%s\n' "$pattern" "$count" "$duration"
  printf 'persistence_mode=Journal: fsync per change, atomic replacement and directory sync; other benchmarks: no Journal\n'
  printf 'host=%s\n' "$(uname -srm)"
  if [ "$(uname -s)" = Darwin ]; then
    printf 'cpu=%s\n' "$(sysctl -n machdep.cpu.brand_string)"
    device=$(df -P "$temp_root" | awk 'NR == 2 {print $1}')
    mount | awk -v device="$device" '$1 == device {split($0, fields, "[(,]"); fs=fields[2]} END {if (!fs) exit 1; print "temporary_filesystem=" fs}'
  else
    printf 'cpu=%s\n' "$(grep -m 1 -E 'model name|Hardware' /proc/cpuinfo || uname -m)"
    stat -f -c 'temporary_filesystem=%T' "$temp_root"
  fi
  df -h "$temp_root"
} >"$out/$label.meta.txt"

TMPDIR="$temp_root" go test -p 1 -timeout 1h ./internal/daemon ./cmd/execletctl -run '^$' \
  -bench "$pattern" -benchmem -benchtime="$duration" -count="$count" |
  tee "$out/$label.txt"
grep -q '^Benchmark' "$out/$label.txt" || {
  echo "no benchmarks selected" >&2; exit 1
}
awk '/^Benchmark/ {
  procs = match($1, /-[0-9]+$/) ? substr($1, RSTART + 1) : 1
  print "effective_gomaxprocs=" procs
  exit
}' "$out/$label.txt" >>"$out/$label.meta.txt"
