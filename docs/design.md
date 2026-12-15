# Architecture

The [daemon](../internal/daemon/) owns sandbox lifecycle and execution history. It calls a [backend interface](../internal/daemon/backend.go); the [Docker implementation](../internal/dockerbackend/) controls one container per sandbox. Clients observe executions through the [HTTP contract](api.md). Losing a client connection is not evidence that the command stopped.

**Completion is a promise about the next request.** The sandbox owns admission; an execution owns its result; its event log owns the replay cursor. Acquire locks in that order so completion and observation cannot wait on each other in reverse order. Release the execution slot before publishing completion: a caller that observes the last event can immediately start another command.

**Retry the operation, not the transport error.** A lost reply can hide a successful mutation. Replaying a start with its original key identifies the same retained invocation. Repeating a relative TTL update can extend it twice; an archive upload can already have extracted some files; a second kill cannot tell who stopped the process. These operations need different retry policies even when the network error is identical.

**The host owns the workspace.** MCP sync sends host edits to a disposable guest for testing. It does not merge guest edits back: doing so would give a test run authority to overwrite the developer's files and require a conflict policy. The [MCP workflow](../examples/mcp/README.md) keeps editing and execution separate.

**The guest is not a host administrator.** The control relay uses the existing Docker exec transport instead of mounting the host's Docker socket into the sandbox. A private guest socket separates a non-root workload from its supervisor; it does not protect against root in the guest or an untrusted caller with daemon access.

**Test across the boundary where a mistake would show up.** Check Docker's literal wire fields: a fake server decoded with the client's own struct would accept the same misspelling. Check PID recovery in the container that experienced pressure: a fresh container only proves it can start. Likewise, a synthetic passing report tests the comparison tool, not the runtime; passing the [pinned local E2B checks](../scripts/e2b-compatibility/README.md) is not evidence of what E2B Cloud runs today.

For lock contention, admission and retention behavior see the [concurrency checks](../scripts/e2e-concurrency/). For trust boundaries, shutdown and same-host crash recovery see [operations](operations.md). [Process checkpoints and cross-host failover](checkpoint-and-failover.md) are proposals, not recovery guarantees.

See [concurrency and resource ownership](concurrency.md) for lock order, I/O during transitions and shutdown. [Admission](../internal/daemon/admission.go) and [lifetime calculations](../internal/daemon/lifetime.go) belong to the sandbox. [Start](../internal/daemon/execution_start.go) and [cancellation](../internal/daemon/execution_cancel.go) coordinate the execution with its sandbox. [Recovery](../internal/daemon/recovery.go) checks [stored records](../internal/daemon/recovery_records.go) before reconciling Docker with the [journal](../internal/daemon/journal.go).
