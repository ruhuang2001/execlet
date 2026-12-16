# Paused container policy verification

Status: accepted

## Context

The Docker policy backend verifies resource limits and mounts before the daemon
commits a sandbox as running. That check reads the container's effective cgroup
limits from inside the guest. Docker cannot start an exec process in a paused
container, while recovery must validate paused containers before adopting them.

## Decision

For any paused container, verify the requested runtime, memory, swap, CPU, PID,
and network mode from Docker's inspected host configuration, and verify its
mounts from the inspected mount list. Do not attempt a guest exec while the
container is paused. For `runsc`, continue to verify kernel resource limits from
host cgroup files, but skip guest network-interface checks until the container
resumes. After recovery, the daemon does not automatically repeat that
guest-side network check on resume; it relies on Docker's inspected network mode
for an adopted container.

Creation still performs the guest-side cgroup check before the daemon commits
the sandbox as running. A pending journal record may exist while creation is in
flight so recovery can reconcile an uncertain Docker create.

## Consequences

Recovery can adopt a paused container without briefly unpausing it. The paused
path cannot recheck guest-side volume size bounds, mount permissions, or network
interfaces. It relies on creation-time guest verification, Docker's inspected
network mode, and the inspected mount list for the adopted container's lifetime.
`runsc` resource limits remain verifiable from host cgroup files while paused.
