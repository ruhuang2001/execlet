#!/usr/bin/env bash
set -euo pipefail

if (($# != 4)); then
  echo "usage: bench-compare.sh ROOT BEFORE AFTER BENCHSTAT_VERSION" >&2
  exit 2
fi

if [[ -z "$1" ]]; then
  echo "ROOT must be non-empty" >&2
  exit 2
fi

root=$1/bench
before=$2
after=$3
version=$4
for label in "$before" "$after"; do
  if [[ ! "$label" =~ ^[a-zA-Z0-9._-]+$ ]]; then
    echo "expected a simple label" >&2
    exit 2
  fi
  grep -q '^Benchmark' "$root/$label.txt" || {
    echo "no results for $label" >&2; exit 1
  }
  awk '/^pkg: / {pkg=$2} /^Benchmark/ {print pkg, $1}' "$root/$label.txt" | LC_ALL=C sort >"$root/$label.cases"
  awk -F= '
    BEGIN {
      n = split("harness_sha256 working_tree_dirty go_version effective_gomaxprocs count benchtime temporary_filesystem persistence_mode go_flags host cpu", keys, " ")
    }
    NF >= 2 { seen[$1]++; lines[$1] = $0 }
    END {
      for (i = 1; i <= n; i++) {
        key = keys[i]
        if (seen[key] != 1 || (key != "go_flags" && lines[key] !~ /=[[:space:]]*[^[:space:]]/)) {
          print "missing or invalid metadata: " key " in " FILENAME > "/dev/stderr"
          exit 1
        }
      }
      for (i = 1; i <= n; i++) print lines[keys[i]]
    }
  ' "$root/$label.meta.txt" >>"$root/$label.cases"
done
diff -u "$root/$before.cases" "$root/$after.cases" || {
  echo "incomparable benchmark runs" >&2; exit 1
}
go run "golang.org/x/perf/cmd/benchstat@$version" "$root/$before.txt" "$root/$after.txt" |
  tee "$root/benchstat-$before-$after.txt"
