# Execution reliability failures

These regressions cover the execution failures listed below. They do not claim
stronger isolation. See the [failure model index](README.md) for other suites.

## Container name conflicts

Verify that a matching name with a different owner, a different sandbox ID or a missing legacy ID label preserves the original container. A live matching container also keeps its identity. Policy compensation must preserve the same protected fixtures and release its reservation. An exited fixture with both expected labels can be replaced. A lost create acknowledgement requires verified cleanup even when the caller received no Docker ID. Record the fixture and replacement IDs from the Docker Engine and check cleanup by ID.

## Single-host crash recovery

- Read stdout and stderr through the public event stream, kill the daemon, and reconnect with the last observed event ID. Replaying an acknowledged byte twice, dropping it, or reusing its ID for another event fails the run.
- In tail mode, write 4 KiB during an outage; the last pre-crash cursor must resume without a marker or duplicate bytes. Then overflow the guest window during two more outages, first on stdout and then on stderr. From each pre-crash cursor expect a new `truncated` ID before the surviving suffix. Check the bytes, both absolute offsets, and replay from both the live journal and the terminal record. A journal containing older `resume_offset` entries must preserve the IDs already assigned to its output.
- Keep a process alive across two daemon crashes. Verify its execution ID, one externally visible start, and the stdout and stderr it writes during the outages. A command that completes while disconnected must produce its original exit status.
- Overflow the guest tail with UTF-8 text on both streams. Each retained suffix must match the original bytes, with no replacement characters or offsets counted in characters.
- Keep the guest's deadline running during an outage. After reattachment, cancellation must target the original job. Loss of the container or job identity must preserve the journaled output and produce an unknown exit status.
- After the leader exits and all output closes, an ordinary Docker command must return its exit code. An eligible recoverable command with a surviving session member must still hold its slot and enforce its deadline.
- A native start must persist its intent before asking the backend to run it. A managed start must also persist the verified guest PID before returning it. A fresh client reconnecting after a crash must observe the same execution under that PID.
- Remove the initial managed PID from a crash fixture and reattach by the original execution identity. Kill the daemon a second time and remove the container: the PID must survive even though the exit status is unknown.
- Reopen an older journal and exercise conservative recovery. A cursor into an unrecorded stream must fail explicitly. A partial final journal write must leave earlier acknowledged events readable, and a corrupt committed record must prevent adoption.
- If the guest rejects a completion acknowledgement, retain the terminal outcome and its retry token. A full history of pending acknowledgements must still serve existing idempotency keys and pause new starts until an acknowledgement succeeds.
- In daemon tests, take the journal directory offline after two jobs have produced output. Complete them and prune under a combined output budget. Restore the directory and reopen it: the original keys must still return both real exit codes without another start.
- At the commit of each affected job outcome, the on-disk sandbox must already be killed. In Docker, reopen a fixture from the old write order with its original process still alive: a different key must get `409 invalid_state`, not another slot. The daemon control case drops a cleanup reply for a known exit and must still admit a different key.
- Verify cleanup against Docker's owner label and save the results as a JSON report.

## Guest cancellation

`TestRealGuestCancelWhileOutputPending` holds host output past both signal waits while a sibling runs. A cancel after guest exit must preserve `exited/17`; one after the guest's deadline sent TERM must preserve `timeout/137`. A live TERM handler must report `canceled/23`; a managed job without guest-owned escalation that ignores TERM must report `canceled/137`. In each case the final output must arrive and the sibling must still be able to exit on its own. With signal calls unavailable, a separate guest status confirming exit must spare the sandbox, while a still-live target must trigger actual container removal.

## Runtime: real Docker behind a private fault proxy

- Normal keyed start and replay execute one side effect and return one identity.
- A lost guest hello before the start frame must leave the key free, preserve a sibling and its file, and record no execution. Losing the reply after a real start must reconcile the original ID without another start, both with and without a durable job token (`scripts/guest-transport-probe.py`).
- Forward a user command to Docker, observe its marker, then lose the start
  response. Retrying the same key must never execute the command again. Retain
  the uncertain execution as `unknown`, with no exit code and incomplete output.
  If no process handle can be recovered, remove the sandbox conservatively;
  report collateral loss, not successful command cancellation.
- Hold the start response after Docker has acted. The handshake must return
  within its five-second budget plus bounded cleanup; queries and lifecycle
  cleanup must recover without waiting for the proxy to release the response.
  Another sandbox must remain usable. Never retry the Docker start itself.
- Keep a normal command's output stream open longer than the handshake budget.
  It must finish with all output after its initiating HTTP request has ended.
- Repeat uncertain starts with durable state enabled and with managed commands;
  preserve existing PID-handshake behavior when an observable process exists.
- A stalled final OOM read must not prevent slot reuse or override an otherwise confirmed normal exit (`TestStalledCompletionCounterDoesNotHoldExecutionSlot`).
- Failed removal must stay visible and retryable, including resource reservations.
  All verification containers are owned by this run and independently removed.
- Directory listing under the non-root compatibility image must use the bounded
  Docker archive for an unreadable directory or an incompatible `stat`. A
  readable directory with normal tools must not request an archive. Check both
  the authenticated result and the Docker request, since an empty result alone
  cannot distinguish fallback from a shell glob that silently skipped entries.

## Go SDK: public HTTP contract

- Callback errors (ordinary, typed SDK, and wrapped SDK errors) stop observation
  at once, preserve `errors.Is`, never reconnect, and never cancel remote work.
  A callback that also ends the local context still returns its callback error.
- Automatic cancellation through StreamExecution, ExecStream and canceled-start
  recovery must verify the execution identity, terminal state and reason. A 200
  response with running/missing/mismatched outcome is `cancel_unconfirmed`,
  retaining the requested identity and start key when available.
- Confirmed terminal cancellation still reports `ErrCanceled`; transport failure
  remains unconfirmed. ExecStream must not relabel uncertainty as cancellation.
- Cancellation before dispatch must not send a start or cancel. Cancellation during backoff after dispatch must reconcile the original key. A later refusal must not erase evidence of a retained execution. Partial SSE frames must not advance the resume cursor; a new observer must accept an attach cursor.
- A truncated terminal frame must report the first retained byte before delivering any of it. A 303 or 307 must not forward an archive upload or terminal input to the redirect target.

Run the public SDK regressions with `go test -race ./sandbox-go`. Runtime cases
belong to `scripts/e2e-operations.py`, which is exercised in installed E2B CI.
Full acceptance also includes native Docker/CLI, files, stdin, observability,
installed Python/TypeScript SDKs and the 40-case-per-language background profile.

## Concurrency acceptance transport and diagnostics

`scripts/e2e-concurrency/run.py` connects directly to the supplied daemon URL,
ignoring environment and system HTTP proxies. It sends an `X-Request-ID` for
each request and never retries a failed request. This isolates local acceptance
from ambient proxy failures; it does not establish the cause of a historical
connection reset. SDK proxy behavior is unchanged.

`concurrency.json` retains successful and failed checks, every known owned
sandbox ID, the original exception type/message, and each cleanup outcome.
Transport and response-decoding failures include the method, path and request
ID in `request_errors`, for correlation with `execletd.log`. Unexpected HTTP
statuses include the same identity in the assertion error. Request bodies and
headers are not added to the transport diagnostics.

Cleanup attempts each known sandbox once even if an earlier DELETE fails. A
failure does not replace the original exception; cleanup-only failures also
set `passed: false` and exit nonzero. The outer E2E runner still owns the final
daemon shutdown and owner-scoped container sweep.

Run `python3 -B scripts/e2e-concurrency/test_runner.py -v` to exercise the runner
against a rejecting proxy and a private HTTP fixture. The fixture resets the
primary request and rejects the first cleanup, while later cleanups succeed.
`scripts/e2e.sh` runs this regression before the unchanged real-Docker
concurrency scenarios. The socket fixture verifies the runner's diagnostics,
not Docker execution or the cause of the original intermittent reset.

## Cleanup and default admission

A runtime can reject every container removal while still accepting new creates.
If a delete frees its slot at the API transition to killed, the surviving
containers and their retry IDs can exceed the daemon's 64-slot bound. The
same risk applies when creation returns a container ID with an error, or when
a pending sandbox is deleted before Docker reports its container ID. Concurrent
retries and repeated deletes must release each reservation at most once.

The operations suite runs without a deployment policy, fills the store, and
uses the Docker proxy to refuse all removals. It checks rejected concurrent
creates, the cleanup backlog and the actual owned container set. After the proxy
recovers it checks that each container disappears, the backlog clears and
admission succeeds. Run this case alone with `--cleanup-only`.
