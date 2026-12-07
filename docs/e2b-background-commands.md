# E2B background commands

Start with the [Python and TypeScript examples](../examples/e2b/README.md). A background handle identifies one managed execution. Save its sandbox ID and guest PID to reconnect; a reused PID can refer to a newer command. An existing handle still identifies its original execution.

## 1. Reference and a correction to the previous profile

Since v0.0.3, `commands.run` sets a remote deadline for both foreground and background commands. In [v0.0.2](history/e2b-foreground-baseline.md) its timeout only bounded local observation. The adapters require `e2b.background.v1` rather than silently accepting the old semantics. The [SDK reference](../scripts/e2b-compatibility/reference.json) and [runtime reference](../scripts/e2b-compatibility/background-reference.json) pin the compatibility target, not the version running in E2B Cloud.

## Deadlines and reconnects

Python takes seconds; TypeScript takes milliseconds. A zero command timeout disables the command deadline, not sandbox expiry. A local timeout, callback failure or disconnect does not confirm that the program stopped. `commands.connect` sets a new observation budget without extending the command deadline or sandbox lifetime.

A new observer receives output following its attach boundary. Attaching after completion gives the exit outcome with an empty output suffix. A transport reconnect on the *same* handle resumes from its last delivered event. Use the native execution API for earlier retained output.

Handle kill targets the original execution. A lost acknowledgement is an uncertain outcome, not permission to start the command again. See the [HTTP contract](api.md), [same-host recovery limits](operations.md#single-host-restart-recovery), and [installed compatibility checks](../scripts/e2b-compatibility/README.md#background-command-profile).
