#!/usr/bin/env bash
set -euo pipefail
exec bash "$(dirname "$0")/bench.sh" "$1" "$2" "$4" "$5" "$6" "${3:?set BENCH_REF to a Git revision}"
