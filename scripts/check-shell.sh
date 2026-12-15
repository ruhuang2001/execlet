#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
base=$(git rev-parse --verify --end-of-options "${BASE:-HEAD}^{commit}")
paths=$(mktemp)
trap 'rm -f "$paths"' EXIT
git diff --name-only --diff-filter=ACMRT -z "$base" -- '*.sh' >"$paths"
git ls-files -z --others --exclude-standard -- '*.sh' >>"$paths"
while IFS= read -r -d '' file; do
  shellcheck -- "$file"
  shfmt -d -i 2 -ci -- "$file"
done <"$paths"
