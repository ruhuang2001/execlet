---
title: "Restart recovery"
description: "What the journal restores, what it refuses to guess, and why it never replays a command."
---

Set `-state-dir` to recover retained execution output and eligible idle
containers after a daemon restart. Add `-recover-running` to reconnect to
surviving guest commands on the same host. Without a journal, startup removes
containers with the same owner label and starts with empty state.

From the [built checkout](/quickstart#build-the-binaries), with the Docker
socket configured, start the daemon with a private directory and a stable,
unique owner. Keep the same values when restarting this deployment:

```sh
./bin/execletd \
  -state-dir "$HOME/.local/state/execlet" \
  -owner prod-host-1 -recover-running
```

<Warning>
Do not share an owner between daemons on the same Docker engine, even with
separate state directories. Otherwise one daemon can remove the other's
containers. The owner label is for reconciliation, not access control.
</Warning>

The directory must be private (`0700`), and its records and lock are private
regular files (`0600`). A kernel file lock prevents a second writer. A wrong
owner, an unsupported format, or a corrupt record graph **rejects startup**
rather than reconciling against a state it cannot trust.

## What recovery does, in order

Before accepting traffic:

1. **Validate** the complete record graph, and that terminal outcomes agree with their events.
2. **Reconcile exact owned container IDs.** Eligible idle containers keep their files and completed execution records. In policy mode, limits and budgets are revalidated.
3. **Reconcile interrupted executions.** With `-recover-running`, verify the job in the guest and resume at its journaled byte offsets. A job that finished during the outage can supply its exit code. If a job cannot be identified, retire its sandbox and record `unknown`, a null exit code, and incomplete output.
4. **Remove owned orphans and unsafe containers.** If a safe state cannot be established, admission is refused.

If an older journal marked a still-running guest job as completed, recovery
retires its sandbox. The same applies to a managed guest job with no exit
code and no token to verify it stopped. A missing cleanup reply for a job
with a recorded exit code does not by itself prevent sandbox reuse.

<Note>
Supply both options before starting the job and again after the crash.
Reattachment requires the same live guest agent and container, with every
active job accounted for. A graceful shutdown ends active work.
</Note>

For an eligible native command, recovery tracks the whole Linux session, not
just its leader. A descendant with all its output redirected still occupies
the slot and remains subject to the command deadline. A confirmed managed
PID is written to the journal before the replacement daemon serves queries.

## What survives

| Artifact | Survives a restart |
| --- | --- |
| Sandbox records | Yes, subject to validation |
| Filesystem of an idle container | Yes, if the exact container survived and passed recovery checks |
| Completed execution records, outcomes, retained output | Yes, subject to retention |
| Idempotency keys | Yes, while their records live |
| Acknowledged stdout and stderr events | Yes, within the original byte and event limits |
| Ordinary and managed guest commands | With `-recover-running`, if the guest proves each execution identity |
| Active interactive terminals | The sandbox is retired |
| Sandboxes using filtered networking | Not adopted |
| Paused containers under policy mode | No — the enforcement probe cannot run without resuming them |

Reconnect to the original execution using the last SSE event ID the client
consumed. Tail retention can drop older events and signals that gap explicitly.
If the guest dropped unread bytes during the outage, even the last pre-crash
cursor receives `truncated` before the surviving output. Do not concatenate
chunks across this marker as if they were contiguous.
An interrupted execution from an older journal without live events returns
`409 invalid_state` for a nonzero cursor. Its execution snapshot remains available.

## The journal is not encrypted

It stores sandbox metadata, start intents, bounded live and terminal events,
idempotency keys, job recovery tokens and the invocation fingerprint key. Sandbox environments, argv, and
retained output **can contain secrets**.

Treat its ancestors and its host account as trusted, and never mount it into a
guest. Network filesystems, shared writers, tamper resistance, and
state-format migration are unsupported.

## When writes fail

A journal write failure makes `/readyz` return 503 and blocks new sandboxes
and executions. If a terminal result cannot be persisted, the result is
reported as `unknown`. History pruning cannot delete the guest's copy until
the daemon has committed that execution's completion event.

```text
1. Repair storage.
2. Restart with the SAME -owner and -state-dir.
3. Do not clear the journal to force readiness.
4. Inspect `unknown` outcomes before deciding whether business work can be retried.
```

## Backups and downgrades

Back up the state directory **while the daemon is stopped**. Roll back binaries
only with a compatible journal: rolling back a binary is not a state-format
rollback, and an older binary may not understand a newer journal.

## Host and storage requirements

Recovery connects to the original Docker engine on one host. Loss of that
host or its storage requires a separate recovery mechanism. Journal fsync
adds work to each visible output change. The last persisted activity
timestamp controls idle expiry after a crash.
