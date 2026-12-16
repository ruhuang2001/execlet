# Deployment policy, recovery and metrics

This guide describes the current source. For released binaries, use the guide at the matching tag.
These controls do not turn Docker into a hardened multi-tenant isolation boundary.
Use a dedicated runtime host, protect its Docker socket, and keep the listener
private or behind an authenticated TLS endpoint. An API key authorizes the
whole daemon, not one tenant.

## Administrator policy

`execletd -policy /absolute/path/policy.json` enables strict aggregate admission.
The aggregate budgets and image and network allowlists are required. Unknown fields, nonpositive budgets and unsupported
network modes prevent startup. For example, replace the image placeholder
with an installed, approved image digest:

```json
{
  "max_sandboxes": 4,
  "total_memory_mb": 2048,
  "total_nano_cpus": 4000000000,
  "total_pids": 4096,
  "allowed_images": ["sha256:REPLACE_WITH_APPROVED_IMAGE_ID"],
  "allowed_networks": ["none"]
}
```

Reservations are the sum of configured limits, not measured usage. A paused
sandbox still reserves capacity. Concurrent creates reserve atomically before
Docker mutation; an exhausted budget returns `429 rate_limited`. A forbidden
image/network or explicit unlimited CPU returns `400 invalid_request`. Omitted
network selects the first allowed mode; omitted CPU reserves the smaller of
one CPU and the total CPU budget. Memory/PID defaults remain 512 MiB/1024, so
set smaller values explicitly when the total budget requires them. Native
sandbox admission limits also apply.

The allowlist compares exact image strings. Prefer immutable digests: allowing
a mutable tag does not pin its content. Before admitting a container, the
backend checks Docker HostConfig and reads actual cgroup-v2 memory, swap, CPU
and PID limits. The source is inside the guest with `runc` and on the local
host with `runsc`. Missing or mismatched limits fail closed and trigger
removal. Images must supply `sh`, `cat`, `ls` and, for `runc`, readable
cgroup-v2 files.

The default 64-slot admission limit includes every creation in progress, live
sandbox and container awaiting confirmed cleanup. This limit applies with or
without a deployment policy. A failed create that left a container, or a failed
delete, holds its slot until the runtime confirms removal. A record may already say `killed` while its container still exists;
the reaper retries removal and `/metrics` exposes the backlog. Changing the
budgets or runtime policy requires a restart. Recovery rechecks adopted containers.

### Persistent volumes

Set both `max_volumes` (1–256) and `max_volume_bytes` (16 MiB–1 TiB, whole
MiB) in the policy. A volume-enabled daemon must run on the local Linux
Docker host in Docker's mount namespace, with loop devices visible in both
`/dev` and `/sys/dev/block`, mount privileges,
`mount`, `mkfs.ext4`, a private `-state-dir`, and the embedded guest agent.
The daemon allocates a fixed-size ext4 image for each volume. Count and
per-volume size limit new allocations; filesystem metadata uses some of the
requested space. Do not use a remote socket, rootless Docker, or the macOS
daemon for these mounts.

Attach a volume at sandbox creation. A paused sandbox keeps the attachment;
deleting the sandbox leaves the volume available after confirmed container
removal. Each volume has at most one attachment, with no UID/GID mapping.
Templates exclude mounted contents. File API errors distinguish a full
volume from a read-only one. For requests and failure handling, see the
[volume API](api.md#post-v1volumes) and [operator guide](../mintlify/operations/volumes.md).

If the daemon crashes during image inspection, before it records that Docker
create may have been sent, recovery releases the attachment and reservation.
Once create may have been sent, execletd keeps both through restart. Older
pending records lack this distinction and are treated as possibly sent. An initial Docker `404`
does not rule out a late completion. The daemon waits for the matching
container, records its exact ID, and releases the volume after confirmed
removal. If the request never produces a container, there is no automatic
timeout or force-unlock API. Escalate to the host operator; do not delete
journal records or detach the storage to clear the conflict.

If Docker created a mounted sandbox but its state could not be journaled,
repair the state storage and restart execletd with the same owner. The daemon
leaves the container available for reconciliation instead of deleting the
only evidence of the create. Recovery validates active volume links before
removing containers; history for an already removed sandbox needs no volume.

### Named images and filesystem templates

The optional `templates` object maps names to local Docker image IDs
(`sha256:<64 lowercase hex digits>`) or digest-pinned repository references.
Each registered digest is an approved image. Requests can use the digest or
`{"image":"template:python-test"}`. The sandbox records the resolved digest.
Each creation receives its own writable filesystem. New admissions read the
template mapping from the policy file, so additions and deletions take effect
while the server runs. A missing or invalid catalog prevents alias resolution.
Use an atomic rename when editing the policy.

An administrator with local Docker access can save a configured sandbox and
publish its digest to the same policy. Run the tool against the Docker context
used by execletd and pass the daemon's ownership label.

```sh
python3 scripts/template-admin.py save --policy /etc/execlet/policy.json \
  --owner execletd-prod --sandbox "$SANDBOX_ID" --name python-test

execletctl run --image template:python-test --rm -- python3 -m pytest

python3 scripts/template-admin.py delete --policy /etc/execlet/policy.json \
  --name python-test
```

Save requires a new name. For runc, Docker briefly freezes the source during its commit. The administrator tool exports a stopped copy, filters its tar, and imports a local image.

For runsc, execute the same command on the Linux Docker host with the installed
`runsc` binary. Docker pauses writers while the tool captures the lower filesystem
and gVisor's upper layer using `runsc tar rootfs-upper`. The merge applies file
deletions, directory replacements, permissions and hard links, excludes the
runtime's backing file and imports the flattened filesystem. A running source
resumes after capture. A paused source stays paused. The default runtime state
directory is `/var/run/docker/runtime-runc/moby`. Supply `--runsc-root DIR` for
another installation path. An unsupported overlay format or failed capture
aborts publication.
[Upstream runsc tar command](https://github.com/google/gvisor/blob/release-20261116.0/runsc/cmd/tar.go)
 Finish dependency installation before saving to
capture an application-consistent project. Contents under `/tmp`, `/var/tmp`,
`/run`, `/dev`, `/proc`, `/sys`, and each mounted volume are excluded.
The tool also omits `/.execlet`, `/.dockerenv` and Docker-managed
`/etc/hosts`, `/etc/hostname` and `/etc/resolv.conf`. Other files, including
project-local settings and credentials written to disk, are part of the
snapshot. A retained hard link to an excluded path fails publication.
The template preserves the base image's architecture, user, working
directory, environment, entrypoint, command and volume declarations. Processes
and execution records start fresh. The tool needs temporary host disk space
for the flattened filesystem and uses a lock and atomic rename to publish the
catalog after the image import succeeds.

Delete revokes the name for future creates. If no other name or explicit
image allowlist entry references the digest, it also removes this tool's
Docker tag. Docker retains layers needed by existing containers. Registry
images and independently managed tags stay under administrator control.

Run `python3 scripts/e2e-templates.py --server bin/execletd` to exercise
the save, restart, isolation and delete flow and write the acceptance report
to `artifacts/templates/report.json`.

### Network guarantees

- `none` requires only the guest loopback interface. No external interface
  means no outbound internet, host/private-network or metadata route.
- `bridge` is deliberately unrestricted; it can reach private/host services
  according to Docker routing. Including it in the allowlist opts out of the
  no-egress guarantee for those sandboxes.
- `filtered` uses a Docker `none` network and a guest loopback HTTPS proxy at
  `127.0.0.1:8888`. The host opens each upstream connection through Docker exec,
  resolves the requested hostname, checks the returned addresses and dials the
  selected address directly. The proxy accepts CONNECT on port 443 for exact
  configured domain names. Each new tunnel undergoes the same checks, including
  new connections after redirects. TLS payloads are opaque to the proxy.
  HTTPS clients use `HTTPS_PROXY` or `https_proxy`. Tools ignoring these
  variables only have the guest loopback interface. Filtered sandboxes require
  a running guest agent and are retired during daemon restart.

The relay accepts up to 64 active tunnels per sandbox and starts a relay for each incoming connection. Set `egress.tunnel_idle_seconds` to control the inactivity timeout (default 120 seconds). A transfer with continuing traffic can exceed that duration. Inspect execletd's `egress request denied` logs for the requested host and reason. DNS proxies using fake-IP mode can return addresses in `198.18.0.0/15`, which the policy rejects. Configure real-address DNS resolution for approved domains on the execletd host.

For a deployment that uses the package index, add these policy fields to the
resource budgets and image allowlist above.

```json
{
  "allowed_networks": ["none", "filtered"],
  "egress": {"domains": ["pypi.org", "files.pythonhosted.org"]}
}
```

The optional `egress.credential` object binds one GET request to a fixed
HTTPS URL and a list of authorized image identities. Set `url`, `images`
and `token_env` in that object. Supply the bearer token in the named
environment variable of execletd. A workload in an authorized filtered
sandbox can call `GET http://127.0.0.1:8888/credential`. The host identifies
the sandbox from its Docker exec channel, sends a newly constructed request,
and returns up to 1 MiB from a successful response. The broker exposes
no guest-selectable upstream path, headers, redirect handling or method.

Run `python3 scripts/egress-e2e/run.py` after `make agent` to verify an
authenticated request with temporary credentials, allowlist enforcement
and connectivity after proxy shutdown. The suite uses an internal Docker
network and writes its report to `artifacts/egress/acceptance.json`.

The acceptance suite includes a reachable private-peer control under bridge
and denied private/metadata attempts under none, plus interface evidence. It
does not exercise every host-service configuration or prove resistance to a
Docker/kernel escape.

## Single-host restart recovery

Use a stable, unique `-owner` and an absolute `-state-dir` on private local
storage. Do not share an owner between daemons, even with different state
directories. The directory must have private permissions (0700); records and
lock are private regular files (0600). A kernel file lock prevents a second
writer; wrong owner, unsupported format or corrupt/missing linked records
reject startup before Docker reconciliation.

The journal stores sandbox metadata, execution intents, idempotency keys and
bounded output on private local storage. It syncs each output change before
making it observable. Periodic compaction bounds the per-execution event file.
Completion replaces the live log with the validated terminal record. Keep this
directory outside the guest because it contains plaintext arguments, sandbox
environment, output and the credentials used to identify surviving jobs.

On restart, before accepting traffic:

1. Validate the complete record graph and terminal outcome/event agreement.
2. Reconcile exact owned container IDs. Eligible idle containers retain files
   and completed execution records. Policy mode revalidates limits and budget.
3. With `-recover-running`, reattach each eligible execution by proving its
   identity with the guest agent in the original running container. The guest
   can also return the result of a job that finished during the outage.
   Otherwise retire the affected sandbox and record interrupted executions as
   `unknown` with a null exit code and incomplete output.
4. Remove owned orphans and unsafe containers. Failure to establish a safe
   state refuses admission rather than silently ignoring resources.

To enable job reattachment, start the original and replacement daemon with
the same options and Docker engine.

```sh
./bin/execletd -owner local-worker -state-dir "$HOME/.local/state/execlet" -recover-running
```

With just `-state-dir`, acknowledged output and its SSE IDs also survive a
crash. Reconnect to the same execution with `Last-Event-ID`. The 1 MiB and
event-count limits still apply. Tail-mode readers behind the retained window
receive a truncation marker. If the guest dropped unread bytes during an
outage, the daemon commits a new `truncated` ID and both stream offsets
together before publishing the suffix. An upgrade does not renumber gaps
already recorded by an older daemon. Interrupted records without a live
event log still return `409 invalid_state` for nonzero cursors.

`-recover-running` requires `-guest-agent auto`. Native CLI/SDK executions
and managed background commands started in an eligible guest keep their
execution ID, idempotency key, original deadline and retained output. The
guest holds the exit status until the daemon durably records it. Recovery
does not issue another start. A transient Docker transport failure can
prevent startup until connectivity returns. An unverified job, an expired
kill-policy sandbox, a filtered network, a paused container with an active
execution or an active terminal in a running container causes conservative
retirement of the affected sandbox. A paused container retains its frozen
terminal sessions; they remain unavailable while paused and resume when the
sandbox is explicitly resumed.
Recovery verifies deployment limits before pausing an eligible idle sandbox
whose pause deadline passed during downtime. If the container disappears
before the pause, recovery retires that sandbox and continues. If Docker
cannot confirm the pause, recovery retries once. If the retry also fails,
startup continues with that sandbox running and the reaper retries its expired
pause deadline.
For older records, recovery caps oversized lifetime and idle intervals at
9,223,372,036 seconds and honors any stored absolute deadline. New requests
above that limit return `400 invalid_request`.

Graceful shutdown still terminates active work. Process checkpoints and transfer to a
second host have a separate [design](checkpoint-and-failover.md).

For an eligible native execution the guest tracks the whole Linux session:
its slot and deadline remain active until the last live member exits, even
when the leader has exited and the descendants closed their standard streams.
Managed commands already track their session. If reattachment first proves a
managed PID, the daemon journals it before serving traffic, so a second crash
can lose the outcome without losing that PID.

After reattachment an unexplained exit 137 is classified as `unknown` because
the daemon lacks continuous OOM attribution across the outage. If the guest
cannot acknowledge cleanup and its execution history is full, new starts
return 503. A retry with an existing idempotency key still reads that execution.

Losing contact with a job does not free an execution slot: the daemon records
the sandbox as killed before it records the lost job as completed. When an
older journal says a job completed but the guest says it is still running,
recovery retires the sandbox. It also retires a sandbox if a managed guest
job has neither an exit code nor a token to confirm it stopped. A lost
cleanup reply alone does not retire a sandbox whose job has a recorded exit code.

A journal write failure closes `/readyz` and new sandbox/execution admission
and never acknowledges an unpersisted completion, even under history or
output retention pressure. Repair storage, then restart with the same owner
and directory; do not clear the journal to force readiness.
Inspect unknown outcomes before deciding whether business work can
be retried. Keep consistent backups while the daemon is stopped; rolling back
binaries is not a state-format rollback.

The reaper checkpoints sandbox activity rather than fsyncing every read, so
post-crash idle expiry can use the last checkpoint. Checkpoint fsync cost and
the existing bounded history limit throughput; this is not an HA database.
Without `-state-dir`, history remains in-memory and startup removes owned
containers; incomplete removal now prevents startup.

## Metrics and repeatable evidence

`GET /metrics` uses the same bearer authentication as `/v1`. Prometheus text
includes HTTP route/status latency, create outcomes (including resource
refusals), execution-start and first-output latency, cleanup failures/pending
removals, live records, active event streams, retained output bytes, and reserved
resources. Counters reset on restart. All histograms use seconds. Their
labels are fixed operations, route templates or status codes. Individual
sandbox IDs, execution IDs and paths stay out of the labels.

| Metric | Observation |
| --- | --- |
| `execlet_journal_lock_wait_seconds` | Each metadata write, event append, explicit checkpoint or removal waits for its file lock and checks shared journal health. |
| `execlet_journal_sync_seconds` | Each file or directory `Sync` call, including failed calls. The operation distinguishes append, replacement write and directory sync. |
| `execlet_journal_checkpoints_total` | Successful live-log compactions during append, excluding initial checkpoints. |
| `execlet_reap_seconds` | Each timeout scan, including any backend calls it triggers synchronously. |
| `execlet_reaper_pass_seconds` | One full background pass, including eviction, dispatch of retry work and history pruning. |
| `execlet_reaper_schedule_delay_seconds` | The delay from the delivered tick's scheduled time to the start of that pass. A ticker can coalesce missed ticks. |
| `execlet_active_streams` | Reserved execution and terminal SSE slots, incremented on admission and decremented once on close. |
| `execlet_retained_output_bytes` | Current retained stdout and stderr payload bytes, including recovered records. Append, truncation, history eviction and purge update this gauge. |

Journal timings start when the daemon attaches its state directory. Each
operation is counted. Concurrent files can sync in parallel, so the sum of
observations can exceed the elapsed time. A scrape copies bounded counters
without acquiring execution or event-log locks. For a repeatable workload
and guidance on interpreting the results, see [performance checks](testing/performance.md).

Run the reproducible Docker/HTTP policy, failure and recovery suite with a
compatible image already installed, using a fresh short output path:

```sh
make build
IMAGE=$(docker image inspect execlet-e2b:local --format '{{.Id}}')
python3 scripts/e2e-operations.py --server bin/execletd --image "$IMAGE" \
  --out artifacts/operations --samples 5
```

Evidence includes `report.json`, Docker/proxy/server logs, `cleanup.json`,
Prometheus samples and `baseline.json`. Faults cover resource races, removal
failures, uncertain PID handshake, crash/graceful restart, corrupt journals
and storage outages. Startup faults first observe real user code, then drop or
stall its Docker response, with durable state and managed commands on and off.
They verify single execution, bounded return, unknown/truncated results, sibling
loss and visible cleanup failure; a normal stream exceeds the handshake budget
without losing output. See the [reliability failure model](testing/reliability-failures.md).
Cleanup is scoped to the run's owner, not all Docker.

The baseline reports sample counts, medians, empirical p95 and raw samples for fresh containers
using an already-local image, commands on reused containers and time to first
stdout. It does not measure image pulls, cross-host capacity, sustained load,
p99 SLOs or a speedup over the previous release. Compare repeated runs on the
same hardware/image before making performance claims.

`baseline.json` includes a Python command with an intentional 50 ms sleep and
uses a Docker fault proxy. For short-command measurements use the separate
`short-latency.json` workload, which runs in normal CI or on its own:

```sh
python3 scripts/e2e-operations.py --server bin/execletd --image "$IMAGE" \
  --benchmark-only --samples 60 --out artifacts/latency-60
```

The Python SDK connects directly to a fresh local daemon with policy enabled,
no journal and the real Docker socket. Each serial round creates a sandbox,
runs `/bin/true` and `/bin/echo ok` (alternating order), then deletes it. It
discards one warmup round. Each retained row records milliseconds for create
to ready, each command to terminal result, `echo` to first stdout callback,
delete, and the whole round through delete. Per-column summaries use the median
and nearest-rank P95; aggregate the paired whole-round samples rather than
adding percentiles. These are client-observed times, not pure Docker exec time.

Keep `environment.json` (image ID, source HEAD, server checksum, Docker and
Python versions), `policy.json`, the raw rounds and `cleanup.json` together.
Use the same build flags and an idle host for comparisons. CI uses a small
sample to check behavior and cleanup without enforcing a latency threshold.
Neither workload measures cold pulls or pool hits.

### Single-host soak

The baseline is serial and short. To exercise concurrent clients on one host:

```sh
make build mcp-image
make soak
```

`make soak` runs four clients for 60 seconds of steady load against a private,
journaled daemon. Each round creates an offline sandbox, streams a unique
output marker, verifies the terminal result, and deletes the sandbox. Every
worker must finish rounds; a connection error fails the run. `artifacts/soak.json`
reports confirmed rounds per minute and client-observed p50/p95/max for create,
first output, command completion, delete and the whole round. Use the same host,
binary, image and resource limits when comparing runs.

Two separate probes check recovery. A new client sees the command still running
after its observer disconnects, then explicitly cancels it. Halfway through the
load test, workers drain. The harness kills the daemon with one known command
running and restarts it with the same journal and owner, using conservative
recovery without `-recover-running`. The interrupted result
must be `unknown`, with no exit code and truncated output; its sandbox must be
`killed` and its container gone. The report separates restart-to-ready time from
steady-state throughput. It does **not** measure requests arriving during an
outage. Each load phase must finish with zero owned containers, live sandboxes,
pending cleanups and cleanup failures.

For a longer run:

```sh
python3 scripts/soak.py --image execlet-mcp:local --duration 1800 --concurrency 4 --restart --progress
```

Omit `--restart` to measure uninterrupted load; add `--journal` to keep journaling
enabled without a crash. The CI run is a correctness check, not a capacity SLA.

## Prewarmed templates

A deployment policy can reserve fresh running containers for repeated requests. Set `templates` to an immutable image reference and add a `prewarm` target to the same policy. For example, the following fields belong alongside the existing aggregate budgets and allowlists.

```json
{
  "templates": {
    "python-test": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
  },
  "prewarm": [
    {
      "image": "template:python-test",
      "count": 1,
      "memory_mb": 256,
      "pids_limit": 128,
      "nano_cpus": 500000000,
      "network": "none",
      "runtime": "runc"
    }
  ]
}
```

Replace the example digest with the installed image ID or repository digest. Include `runc` in `allowed_runtimes` when setting the runtime explicitly. Omitting resource, network or runtime fields applies the same defaults as sandbox creation. Restart the daemon to load a new pool configuration. With no `prewarm` entries the daemon creates containers on demand.

The daemon counts each standby container against every deployment budget from the beginning of provisioning. It validates resource limits before making an instance available. An incoming request claims a matching image digest, memory size, CPU limit, PID limit, network and runtime under one lock. If the matching pool is empty but a matching instance is starting, the request waits up to 100 ms for a verified instance. Other misses take the usual creation path subject to available quota.

The pool assigns the sandbox ID, Docker name and ownership labels at provisioning. Admission claims that identity atomically. The sandbox lifetime starts at handoff. Each instance goes to one user and is discarded on deletion. The background worker starts replenishing the pool at handoff if quota allows, with at most two creates in flight. It checks capacity again after confirmed removal. Failed provisioning records a warning and backs off per profile from 2 to 60 seconds. The `execlet_prewarm_ready` metric counts instances available for handoff.

On graceful shutdown the daemon gives pending standby creates time to settle and retries removal within a bounded interval. If Docker still cannot confirm cleanup, it logs the count and owner. With `-state-dir`, the replacement daemon restores delivered sandboxes from their records and keeps unresolved standby reservations, even if the container appears only after readiness. It checks the owner and sandbox labels, records the exact container ID, and retries deletion by that ID. A `404` for that ID confirms removal and frees the slot; a `404` by name before the ID is known does not. Without a state directory, startup can reclaim only owner-labelled orphans already visible in its Docker scan.

Changing a named template switches new requests to its current digest. On its next reconciliation, the pool removes excess standby containers for the old digest and fills the new target. Deleting an alias leaves its pool target dormant, including across restarts. Registering that name again reactivates it.

Run `python3 scripts/e2e-prewarm.py --samples 10` with Docker available to compare cold pulls, a local image, template resolution and confirmed pool hits on one engine. A private loopback registry serves a unique single-layer image for cold pulls. In `artifacts/prewarm-e2e/acceptance.json`, `latency` measures creation through the first completed command. `full_lifecycle` sums the API times for creation, command execution including polling, and synchronous deletion. It excludes the Docker checks that verify pool identity and confirm the container is gone after each deletion. The report includes all samples, P50, P95, saturation and recovery results.

## Runtime verification

Clients specifying a runtime first require the `sandbox.runtime.v1` capability so older servers that ignore unknown fields cannot silently select their default.

Set `allowed_runtimes` in the deployment policy to the Docker runtime names the administrator permits, for example `["runc", "runsc"]`. The first entry supplies the default. Set `runtime` on the create request to choose one of the allowed runtimes.

Docker inspection selects the filesystem transfer path at creation and journal recovery, including when the Docker Engine chooses its default runtime.

Runsc exposes a virtualized cgroup hierarchy to the guest. Policy verification therefore requires execletd to run on the Linux Docker host with access to its process table and cgroup tree. Admission fails if the matching scope or a limit cannot be checked. Runsc's private overlay and `/tmp` can diverge from Docker's archive view of the container. The backend uses a guest transfer helper for live filesystem operations.

- **Pause:** Verify that workload progress stops and continues after unpause.
  Docker's `Paused` flag does not prove what the host cgroup freezer did.
- **Archives:** Verify bytes and link metadata on the filesystem your command
  actually sees. Downloaded archive ownership is normalized rather than a
  portable representation of guest user IDs.
- **Task limits:** `pids.max` limits Linux host tasks, not virtual guest PIDs.
  With `runsc`, reaching the host limit can terminate the whole sandbox.
  Guest orphan adoption and reaping should be tested separately from saturation.
- **Memory:** Execlet reads `memory.events` in the matching host scope.
  Either runtime can lose the whole sandbox before a command reports an
  exit code. The probe distinguishes a surviving sandbox that runs a new
  command from an evicted sandbox whose container is no longer running.
  A scoped OOM kill does not identify the guest victim; exit 137 alone is
  not evidence of an OOM kill. The final OOM counter read has its own
  five-second budget. If it fails, liveness checks have a separate five-second
  budget; a missing counter is not evidence of OOM.

On a dedicated Linux host with cgroup v2 and both Docker runtimes registered,
run `make build runtime-image`, then:

```sh
sudo env "PATH=$PATH" python3 scripts/e2e-runtime.py
sudo env "PATH=$PATH" TMPDIR=/var/tmp python3 scripts/e2e-volumes.py
sudo env "PATH=$PATH" python3 scripts/e2e-templates.py --runtime runsc --out artifacts/runsc-template
```

Review the runtime, volume, and template reports under `artifacts/`. These
checks exercise an actual workload and storage, not resistance to sandbox
escape or a guarantee of identical behavior on every host.
