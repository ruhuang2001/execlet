#!/usr/bin/env bash
set -euo pipefail
out=$1
duration=$2
mkdir -p "$out"
failed=0
run_target() {
  local package=$1 name=$2
  if ! go test "./$package" -run '^$' -fuzz "^$name\$" -fuzztime "$duration" -parallel 4 2>&1 | tee "$out/$name.log"; then
    failed=1
    if [ -d "$package/testdata/fuzz/$name" ]; then
      cp -R "$package/testdata/fuzz/$name" "$out/"
    fi
  fi
}
run_target sandbox-go FuzzSSEReader
run_target internal/dockerapi FuzzDemux
run_target internal/filearchive FuzzParse
exit "$failed"
