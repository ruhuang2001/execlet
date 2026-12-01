# Execlet v0.1.0

Execlet is the new name for `tiny-sandbox`. This release adds same-host
recovery for running commands and local persistent volumes. **If you run
v0.0.3, retire its sandboxes before replacing the daemon.**

## Upgrade from v0.0.3

1. Stop accepting new work, save any sandbox files you need, finish MCP
   sessions, and retire the sandboxes using the old CLI and daemon. Stop the
   old daemon and take a consistent backup of its state directory, if used.
2. On the same Docker engine, set `OWNER` to the old daemon's `-owner` (its
   listen address by default). Run `docker ps -aq --filter "label=tiny-sandbox.owner=${OWNER:?set the old owner}"`.
   The command must succeed and print no IDs, including stopped containers.
   Execlet refuses to start while containers with that legacy owner remain.
   Reconcile them with the old deployment; do not relabel them or clear the
   journal. Keep the same owner and state directory when restarting.
3. Update service definitions and scripts from `sandboxd` / `sandboxctl` to
   `execletd` / `execletctl`. Update Go imports from
   `github.com/ruhuang2001/tiny-sandbox` to `github.com/ruhuang2001/execlet`;
   the Python distribution is now `execlet` (`import execlet`), and the npm
   package is `@execlet/sdk`. Change Prometheus queries and alerts from
   `tiny_sandbox_*` to `execlet_*`. Regenerate the MCP client configuration
   with `execletctl doctor mcp`; old MCP ownership receipts are not reused.

## What's new

- **Recover a command without rerunning it.** With `-state-dir`, retained
  stdout, stderr and SSE event IDs survive a daemon crash. Add
  `-recover-running` on both the original and replacement daemon to reattach
  eligible jobs in the surviving guest, including jobs that finished during
  the outage. Reconnect with `Last-Event-ID`. An unverified job is not
  restarted or reported as successful. This requires the same Docker engine;
  it does not restore process memory or fail over to another host.
- **Keep files across sandboxes.** The Go, Python and TypeScript SDKs can
  create a bounded local volume and attach it when creating a sandbox. Once
  the old container's removal is confirmed, a new sandbox can attach the
  same volume. Each volume has at most one attachment. This requires a
  supported local Linux Docker host, a private state directory, and an
  explicit volume policy; it is not a Docker Desktop volume feature.
- **Run workspace tests offline over MCP.** The binary archives include an
  offline pytest example. `execletctl doctor mcp` checks the setup and
  generates client configuration; workspace sync batches changed files for
  upload. The quick-start installer installs just the two binaries; unpack
  the archive to get the example.
- **Runtime and cleanup.** The daemon verifies cgroup limits and uses
  cumulative OOM evidence where attribution is possible. On shutdown it
  drains pending prewarm creates and retries standby removal; unconfirmed
  cleanup is logged for reconciliation on the next startup.

## Downloads and verification

The binary release targets Linux and macOS, each on amd64 and arm64. Verify
`execlet_0.1.0_OS_ARCH.tar.gz` against `checksums.txt`. Publishing the Python
and npm packages is separate from publishing these binaries.

- [Quick start](https://github.com/ruhuang2001/execlet/blob/v0.1.0/docs/quickstart.md)
- [Deployment requirements, volumes and recovery](https://github.com/ruhuang2001/execlet/blob/v0.1.0/docs/operations.md)
- [Reproduce the two-crash recovery test](https://github.com/ruhuang2001/execlet/blob/v0.1.0/docs/testing/README.md#reproduce-single-host-recovery)
- [MCP setup and packaged pytest example](https://github.com/ruhuang2001/execlet/blob/v0.1.0/examples/mcp/README.md)
