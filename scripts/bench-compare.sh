#!/usr/bin/env bash
set -euo pipefail

root=$1/bench
before=$2
after=$3
version=$4
for label in "$before" "$after"; do
  if [[ ! "$label" =~ ^[a-zA-Z0-9._-]+$ ]]; then
    echo "expected a simple label" >&2
    exit 2
  fi
  if [ ! -s "$root/$label.meta.txt" ] || ! grep -q '^effective_gomaxprocs=' "$root/$label.meta.txt"; then
    echo "missing or incomplete run metadata: $label" >&2
    exit 1
  fi
  grep -q '^Benchmark' "$root/$label.txt" || {
    echo "no results for $label" >&2; exit 1
  }
  awk '/^pkg: / {pkg=$2} /^Benchmark/ {print pkg, $1}' "$root/$label.txt" | LC_ALL=C sort >"$root/$label.cases"
  grep -E '^(harness_sha256|go_version|effective_gomaxprocs|count|benchtime|temporary_filesystem|persistence_mode|go_flags|host|cpu)=' "$root/$label.meta.txt" >>"$root/$label.cases"
done
diff -u "$root/$before.cases" "$root/$after.cases" || {
  echo "incomparable benchmark runs" >&2; exit 1
}
go run "golang.org/x/perf/cmd/benchstat@$version" "$root/$before.txt" "$root/$after.txt" |
  tee "$root/benchstat-$before-$after.txt"
