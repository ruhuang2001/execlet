# Concurrency and resource ownership

Use this reference to check lock nesting, external I/O and goroutine lifetimes before changing the daemon.

## State owners

| Owner | State protected |
| --- | --- |
| `Sandboxes.mu` | The `byID` index and creation order slice |
| `sandbox.mu` | Lifecycle fields, container identity, executions, running work, terminal IDs and stream count |
| `execution.mu` | Execution result, cancellation intent, process reference and deadline |
| `eventLog.mu` | Output events, cursors, retained bytes, snapshot builders, completion and journal attachment |
| `Journal.mu` | The shared storage failure state and admission check for durable operations |
| `Journal.fileLocks` | A bounded set of striped file locks that protect create, replace, append, sync and removal of each journal file |
| `Sandboxes.retryMu` | Admission reservations, removal retries and the single active removal pass |
| `volumes.mu` | Volume records and attachment holders |
| `PolicyBackend.mu` | Container allocations and aggregate resource usage |
| `metrics.mu` | Histogram snapshots and cleanup failure count. Active streams, retained bytes and checkpoint counts use atomics |

## Nested acquisitions seen in the source

The following paths are present in the current code.

- `sandbox.mu` then `execution.mu` appears during execution admission, timeout inspection, cancellation and terminal overlap checks.
- `execution.mu` then `eventLog.mu` appears when taking snapshots and publishing a terminal execution result.
- `eventLog.mu` then a `Journal.fileLocks` stripe appears when durable output is appended or checkpointed. The event journal checks and records shared Journal health without holding `Journal.mu` during file sync.
- `sandbox.mu` then a `Journal.fileLocks` stripe then `Journal.mu` appears while saving manifests and outcomes. The shared lock only guards the storage failure state; each sandbox and execution owns its record path.
- `sandbox.mu` then `retryMu` appears when retirement updates reservations and when history pruning checks for any unconfirmed reservation.
- `sandbox.mu` then `volumes.mu` appears when confirmed container removal releases volume holders.
- `sandbox.mu` then `Sandboxes.mu` appears in `forgetLocked` while removing the sandbox from both indexes.
- A backend call made under `sandbox.mu` can acquire `PolicyBackend.mu` for reservation bookkeeping. The policy backend releases that lock before Docker mutations.
- `eventLog.mu` then `metrics.mu` appears on the first output event. Metric collection releases `metrics.mu` before reading retry gauges.

The store index lock is released before `lookup` returns a sandbox. Listing copies the order slice, releases `Sandboxes.mu`, then locks each sandbox. No path should carry `Sandboxes.mu` while acquiring `sandbox.mu`.

Volume record locks are released before disk operations and journal writes.
A writer acquires one of 256 mutexes keyed by filename, checks health under
`Journal.mu` and releases that mutex before I/O. Files that hash to the same
mutex wait for one another. Append and any required compaction share a
single acquisition. Replacing a file syncs the temporary file before rename
and syncs the directory afterwards. Deletion takes the same file lock.

An error records the first failure before the file lock is released. Other
writes that already passed admission can finish their own sync. No later
admission can reset that failure. The event log publishes a change only
after its append succeeds. Shutdown acquires every file lock in index order
before closing the state directory lock, which prevents a new owner racing
with an old writer. Never acquire a file lock while holding `Journal.mu`.
Metric updates may briefly take `metrics.mu` with a file lock held. Scraping
releases `metrics.mu` before reading any other owner.

Locks without a listed nested relationship remain independent. Do not infer a broader order from the table. When adding a nested acquisition, trace every path that can hold the second lock before waiting for the first.

## Calls made while state locks are held

| Held lock | Work that can run before it is released |
| --- | --- |
| `sandbox.mu` | Pause, resume, execution start and termination calls to the backend; sandbox journal writes; execution-list updates |
| `sandbox.mu` during retention | Journal sync and history file removal after a nonblocking `TryLock` succeeds |
| `execution.mu` | Event-log snapshot or completion publication |
| `eventLog.mu` | Durable append or checkpoint, output copying and SSE event snapshot creation |
| `Journal.mu` | Health checks and recording the first storage failure |
| `Journal.fileLocks` | Individual file I/O and sync, striped across journal filenames |
| `volumes.mu` | In-memory record and holder updates only |
| `PolicyBackend.mu` | In-memory reservation and budget checks only |

Docker calls use bounded backend contexts. Journal sync and filesystem operations depend on storage latency. The reaper uses `TryLock` when visiting sandboxes, and retention skips a busy sandbox while confirming which old record it can remove.

## Goroutine ownership

- `Sandboxes.Run` owns the cleanup ticker. It starts a bounded removal worker for retries and joins that worker before returning. Volume rollback and prewarm loops are started by `Run` when enabled and are also joined on shutdown.
- `StartExecution` launches the execution runner. The runner owns the stdout and stderr pumps, waits for the process and both pumps, classifies the result and publishes one terminal event.
- The reaper can launch `timeoutExecution` for an overdue execution. That routine signals the process, waits through the configured grace periods and retires the sandbox if the process does not finish.
- Each event or terminal SSE handler owns its stream reservation, shutdown watcher and heartbeat. A write failure cancels that handler's stream context and releases the reservation when the handler returns. The remote execution or terminal remains under its own owner.
- Recovery validates the records and reconciles ownership before starting runners for reattached commands. Those runners outlive `Recover`. Their `done` channels are closed by terminal publication. Persistent shutdown drains active executions with a bounded wait, and the stateless path joins its removal workers.
- The process signal cancels the reaper and starts HTTP shutdown. The daemon waits for `Run` before draining persistent work or removing stateless containers. The journal closes last.

## Shutdown and changes

Use request contexts for HTTP work and the daemon shutdown signal for streams and background loops. Every goroutine started by a request or worker needs an exit path for completion, cancellation, failed writes or shutdown, and an owner that waits for it when its lifetime ends.

Keep disk sync and container calls out of the store index lock. If a slow backend operation must run while `sandbox.mu` is held to preserve a lifecycle transition, confirm that unrelated sandbox work can still progress and retain a timeout or nonblocking scan at the caller.
