#!/usr/bin/env bash
set -euo pipefail

if (($# != 6)); then
  echo "usage: bench-profile.sh ROOT LABEL PROFILE PATTERN DURATION PACKAGE" >&2
  exit 2
fi

root=$1
label=$2
profile=$3
pattern=$4
duration=$5
package=$6
if [[ -z "$root" ]]; then
  echo "ROOT must be non-empty" >&2
  exit 2
fi
if [[ ! "$label" =~ ^[a-zA-Z0-9._-]+$ ]]; then
  echo "expected a simple label" >&2
  exit 2
fi
if [[ " $(go env GOFLAGS) " == *" -race "* ]]; then
  echo "profiles require a non-race Go build" >&2
  exit 2
fi
case "$package" in
  ./internal/daemon | ./cmd/execletctl) ;;
  *)
    echo 'BENCH_PACKAGE must be ./internal/daemon or ./cmd/execletctl' >&2; exit 2
    ;;
esac
mkdir -p "$root/bench"
out=$(cd "$root/bench" && pwd)
file="$out/$label.$profile.pprof"
case "$profile" in
  cpu) flags=(-cpuprofile="$file") ;;
  heap) flags=(-memprofile="$file") ;;
  mutex) flags=(-mutexprofile="$file" -mutexprofilefraction=1) ;;
  block) flags=(-blockprofile="$file" -blockprofilerate=1) ;;
  *)
    echo "PROFILE must be cpu, heap, mutex or block" >&2; exit 2
    ;;
esac
go test "$package" -run '^$' -o "$out/$label.$profile.test" \
  -bench "$pattern" -benchmem -benchtime="$duration" "${flags[@]}" |
  tee "$out/$label.$profile.txt"
grep -q '^Benchmark' "$out/$label.$profile.txt" || {
  echo "no benchmarks selected" >&2; exit 1
}
go tool pprof -top "$out/$label.$profile.test" "$file" >"$out/$label.$profile.top.txt"
