# Contributing

## Prerequisites

- macOS or Linux, Go 1.27+, and Make. Windows and WSL2 are not supported.
- For runtime checks: Docker CLI, a reachable Docker Unix socket, and curl.
- For SDK and full coverage checks: Node 22+ and Python 3.10+. CI uses Python
  3.10 and 3.15; select a suitable local interpreter with `PYTHON`. Scripts
  that call `python3` directly also require that executable on `PATH`.
- Install [uv](https://docs.astral.sh/uv/getting-started/installation/) for Python builds, installs, and virtual environments. Without it the scripts use stdlib `venv` and pip; `make python-build` then also needs `build` installed in the selected interpreter.
- `make lint` needs golangci-lint. The first run installs the comment parsers. Install GoReleaser for release verification.

Build the daemon and CLI with `make build`. See the [quick start](docs/quickstart.md)
for Docker socket selection and running the service.

## Checks

Run commands from the repository root. Use fresh artifact directories for
runtime checks. `make check` runs the fast CI checks, including the existing
comment and Go lint rules. `make verify` adds vet, race detection, Linux
guest tests, a Docker leak check, CLI and HTTP acceptance, restart recovery,
the full feature suite and both installed SDK suites. It writes individual
logs and a `verify.json` report under `artifacts/verify-<timestamp>/`.
Pass `ARTIFACTS=artifacts/my-run` to select an unused directory.

Use Go 1.27, golangci-lint 2.15.0, Python 3.11+ and Node 22.19+ for the
combined checks. Python 3.10 is still supported by the installed SDK.
Prepare `alpine:3.20`, `alpine:3.21` and `python:3.12-alpine` in the local
engine. Allow registry access for the pinned CLI Python image, image
fixtures and platform checks. The core suite builds a non-root stdin fixture
from `alpine:3.20` unless `SANDBOX_E2B_IMAGE` selects an existing one.
Missing Docker prevents the required suites from running. The optional
privileged Linux checks report `not_run` and a reason where the prerequisites
below are absent. Inspect the report before claiming runtime coverage.

### Quality tools

| Command | Scope | Example failure |
| --- | --- | --- |
| `make shell-check actionlint` | ShellCheck 0.11.0 and shfmt 3.15.0 for changed and new shell scripts, actionlint 1.7.12 for workflows | Unquoted expansion, formatting drift or an invalid Actions expression |
| `make python-quality` | Pinned Ruff and Pyright in `scripts/quality-tools/requirements.txt` | An inconsistent overload or unsorted SDK import |
| `make typescript` | Locked ESLint and TypeScript, strict source and consumer checks, API Extractor reports for both entry points | Invalid declarations or an incompatible consumer call |
| `make api-compatibility` | Pinned oasdiff, apidiff, API Extractor and Python public signatures and example imports | A removed field or a narrowed request parameter |
| `make goleak-e2e` | Docker, Go SDK, stream closure, cancellation, durable restart and both reapers | A worker survives daemon shutdown or the control goroutine goes undetected |
| `make fuzz FUZZTIME=5m` | Go SSE reader, Docker frame decoder and archive parser | Parser failure, with failing inputs preserved in `artifacts/fuzz` |
| `make soak-extended` | Five minutes, eight workers and a restart using the MCP image | Incomplete round or unconfirmed container cleanup |

The [tool installer](scripts/install-quality-tools.sh) pins Go tools and
checks downloaded ShellCheck archives. Set `CHECK_BASE` for a custom shell
diff and `COMMENT_BASE` for the comment ratchet. With a full checkout,
the compatibility check selects the latest reachable release before HEAD.
Override with `API_BASELINE=<revision>`. A first local repository without
tags or remotes records an initial baseline. Shallow history, a missing
expected tag or a failed export fails the comparison. Each language has a
negative control in the compatibility report directory. See
[versioning](docs/versioning.md#compatibility-notes-for-010) for reviewed
differences and [performance checks](docs/testing/performance.md) for
benchmark, profile and Docker measurement commands.

~~~sh
make race
make vet
make lint
make typescript
~~~

| Area | Command | Evidence |
|---|---|---|
| Lifecycle, execution, env, concurrency, CLI | `bash scripts/e2e.sh artifacts/e2e` | Responses, logs, replay/cancellation outcomes and cleanup |
| Files, archives, three SDKs and CLI | `PYTHON=python3.15 bash scripts/e2e-files.sh artifacts/files-e2e` | Metadata, archive validation, SDK outputs, source and cleanup |
| One-shot stdin | `bash scripts/e2e-stdin.sh artifacts/stdin-e2e` | Go/raw HTTP/CLI limits, exact bytes, privacy and cleanup |
| Request IDs and readiness | `bash scripts/e2e-observability.sh artifacts/observability-e2e` | Real Docker fault-proxy responses, logs and SSE |
| Lifetime deadlines | `make lifetime-e2e` | Real Docker pause and resume, a held reaper, PATCH at expiry and persisted state across restart |
| History pruning | `make retention-e2e` | Busy sandbox, later timeouts, retry reservations and oldest-first cleanup |
| Shared journal | `make journal-e2e` | Append and checkpoint workloads, lock and sync timings, output validation and cleanup |
| SSE write deadlines and replay | `make sse-e2e` | Slow readers, slot release, live PTY output after idle, cursor replay, shutdown and `artifacts/sse-write-deadline/acceptance.json` |
| Python SDK | `PYTHON=python3.15 bash scripts/e2e-python.sh artifacts/python-e2e` | Installed wheel and real Docker fault scenarios |
| TypeScript SDK | `bash scripts/e2e-typescript.sh artifacts/typescript-e2e` | Types, browser bundle, installed tarball and Docker scenarios |
| E2B adapter subset | `PYTHON=python3.15 bash scripts/e2b-compatibility/installed.sh artifacts/e2b-installed "$SANDBOX_E2B_IMAGE" --profile background` | Installed wheel/tarball without E2B runtime, 40 cases per language, reference comparison and cleanup |
| Deployment operations | `python3 scripts/e2e-operations.py --server bin/execletd --image "$SANDBOX_E2B_IMAGE" --out artifacts/operations` | Atomic budgets, network controls, restart/storage/runtime faults, metrics and latency samples |

`PYTHON=python3.15` is an example; use an installed Python 3.10+ interpreter.
The Python runner builds and installs a wheel in an isolated virtual environment.
Set `SDK_INSTALLED=1` only when testing a wheel already installed in that
interpreter. To build distributions separately:

~~~sh
make python-build
~~~

The primary E2E server uses port 18081 by default; set `E2E_PORT` if needed.
Other runners choose their own ports and owner labels. Their cleanup targets
only their own containers. Do not use global Docker cleanup while other work runs.
The file runner prepares its pinned image before scenarios, retaining pull and
inspect diagnostics; setup retries do not retry scenario requests.

`make runtime-e2e` and `make volumes-e2e` require root on a local Linux
Docker host with cgroup v2, `runc` and `runsc` registered, and loop-backed
ext4 support. To build as a regular user and elevate only the probes, follow
the [runtime verification commands](docs/operations.md#runtime-verification).
`make browser-e2e` needs Docker and download access for the initial image
build; the screenshot run itself is offline.

The E2B subset has its own [setup and acceptance requirements](scripts/e2b-compatibility/README.md),
including a compatible image digest, Python 3.11+ and Node 22.19+. Its source-derived
reference does not require an E2B Cloud account or key.

### MCP acceptance and measurements

- **Protocol and workspace regression:** `make build`, then `python3 scripts/e2e-mcp.py`. This checks stdio tools, sync/recovery and cleanup with the official MCP client.
- **Release archives and latency:** Set `ARCHIVE` to the full package for your OS and architecture. These checks exercise the binaries in the archive, not those in `bin/`.

  ```sh
  go build -o bin/mcp-client ./cmd/execletctl/testdata/mcp-client
  python3 scripts/e2e-mcp-workflow.py "$ARCHIVE" bin/mcp-client --out artifacts/mcp-python.json
  python3 scripts/e2e-mcp-workflow.py "$ARCHIVE" bin/mcp-client --go --out artifacts/mcp-go.json
  ```

  Each run creates a fresh sandbox and measures initial, unchanged and single-file syncs. `timing_us` separates host selection/hash/staging (`scan`), guest updates and manifest commit (`apply`), archive HTTP writes within `apply` (`archive_upload`), and time inside the sync handler (`total`). Image build time is excluded. The first Go run starts with an empty build cache. CI runs one sample per workload and does not gate on latency.
- **Real Agent (optional):** With an active local Amp login, run `make build`, `docker build -t execlet-mcp:local examples/mcp`, and `python3 scripts/e2e-amp.py --out artifacts/amp`. This uses a private Amp run and records the repair conversation, network mode and cleanup evidence.

### Code comments

Run `make comment-lint` locally; use `COMMENT_BASE=<revision>` to select another base.

### Coverage and CI

~~~sh
PYTHON=python3.15 E2E_COVERAGE=1 bash scripts/e2e.sh artifacts/e2e
mkdir -p artifacts/cov-unit artifacts/operations-coverage artifacts/combined-e2e-coverage
go test -race -covermode=atomic -coverpkg=./... ./... -args -test.gocoverdir="$PWD/artifacts/cov-unit"
go build -cover -covermode=atomic -coverpkg=./... -o bin/execletd-coverage ./cmd/execletd
GOCOVERDIR="$PWD/artifacts/operations-coverage" python3 scripts/e2e-operations.py \
  --server bin/execletd-coverage --image "$SANDBOX_E2B_IMAGE" --out artifacts/operations
go tool covdata merge -i=artifacts/e2e/coverage,artifacts/operations-coverage -o=artifacts/combined-e2e-coverage
bash scripts/coverage.sh artifacts/cov-unit artifacts/combined-e2e-coverage 70
~~~

With coverage enabled, the primary E2E script also runs instrumented file,
archive and memory-HTTP probes into the same covdata directory. Operations
acceptance adds the policy/recovery paths through an instrumented daemon. Set
`SANDBOX_E2B_IMAGE` to the local image digest prepared by the E2B harness. The current
70% gate counts covered profile blocks; it is not the statement-weighted
percentage shown by `go tool cover -func`. Do not compare those metrics as if
they were interchangeable.

The `coverage` job merges profiles from `test`, `e2e`, the operations suite in
`e2b-compatibility`, `feature-e2e` and `runtime-e2e`. The
[CI workflow](.github/workflows/ci.yml) defines the complete job matrix.
The build job checks release snapshots, including offline MCP acceptance.
[Versioning](docs/versioning.md) covers tagged releases.

`scripts/e2e.sh` also runs the real Docker backend tests
(`go test -tags docker ./internal/dockerbackend -run '^TestReal'`).
When invoking Go directly, set `SANDBOX_E2B_IMAGE` for `TestRealNonRootPrivateStdin`.
The core suite runs all Go `TestLive` cases except `TestLiveStdin`, which
runs with the raw HTTP and CLI checks in `scripts/e2e-stdin.sh`.

## Contracts and review

Use the [design](docs/design.md) for architecture and the [HTTP API](docs/api.md),
[OpenAPI](api/openapi.yaml), [CLI](docs/cli.md), [Go](docs/sdk.md),
[Python](docs/sdk-python.md), and [TypeScript](docs/sdk-typescript.md) references
for public behavior. [Future directions](docs/future.md) covers proposals.

## Commits

Run `make install-hooks` once to enable the tracked commit-message hook.
`make check-commit` validates the latest commit.
