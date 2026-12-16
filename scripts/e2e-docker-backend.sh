#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
out=${1:-$root/artifacts}
mkdir -p "$out"
out=$(cd "$out" && pwd)
cd "$root"
make agent
if [ -z "${SANDBOX_E2B_IMAGE:-}" ]; then
  SANDBOX_E2B_IMAGE=$(printf 'FROM alpine:3.20\nUSER 1000:1000\n' | docker build -q -)
  export SANDBOX_E2B_IMAGE
fi

go test -race -tags docker ./internal/dockerbackend -run '^TestReal' -count=1 -v 2>&1 | tee "$out/docker-backend.log"
awk '$1 == "---" && $2 == "SKIP:" && $3 != "TestRealLocalOOMCounter" {
  print "skipped Docker test: " $3
  failed = 1
} END { exit failed }' "$out/docker-backend.log"
for test in TestRealNonRootPrivateStdin TestRealCounterAdvancesAcrossPause TestRealExternalKillIsEvicted \
  TestRealOOMIsOOM TestRealGuestCancelWhileOutputPending TestRealWorkingDirectoryIsPhysical \
  TestRealEnvironmentSurvivesTheShell TestRealEnvironmentOverrideAppliesWithoutEnvOnPath \
  TestRealCommandPathWithEqualsIsNotAnAssignment TestRealWrapperDoesNotShadowImageVariables \
  TestRealLowMemoryGuestFallbackAndPausedExec TestRealPausedBindMountPolicyVerification TestRealCreateNameConflict; do
  grep -qF -- "--- PASS: $test " "$out/docker-backend.log" || {
    echo "missing Docker test result: $test" >&2
    exit 1
  }
done
