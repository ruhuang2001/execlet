# Paused container policy verification

Status: accepted

## Context

The Docker policy backend verifies resource limits and mounts before the daemon
commits a sandbox as running. That check reads the container's effective cgroup
limits from inside the guest. Docker cannot start an exec process in a paused
container, while recovery must validate paused containers before adopting them.

## Decision

For a paused container using a runtime other than `runsc`, verify the requested
runtime, memory, swap, CPU, PID and network settings from Docker's inspected
host configuration and verify its mounts from the inspected mount list. Do not
attempt a guest exec while the container is paused. Keep the `runsc` verification
path unchanged.

Creation still performs the guest-side cgroup check before the daemon commits
the sandbox as running. A pending journal record may exist while creation is in
flight so recovery can reconcile an uncertain Docker create.

## Consequences

Recovery can adopt a paused container without briefly unpausing it. This check
relies on Docker's inspected configuration for paused containers because their
guest-side cgroup values cannot be read until execution resumes.
The paused path also cannot recheck guest-side volume size bounds or mount
permissions. It relies on creation-time guest verification and Docker's
inspected mount list until the container resumes.
