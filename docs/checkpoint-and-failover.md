# Process checkpoints and cross-host failover

This is a design proposal. Today's daemon can reconnect to a surviving guest
job on the same Docker engine. The two designs here cover loss of the process
or the host itself.

## Process memory checkpoints

The first target is an offline Linux sandbox using runc on hosts with a
verified CRIU, kernel, CPU and Docker combination. Advertise checkpoint
support only after a real dump and restore probe on that combination. Give
runsc its own runtime-specific implementation and compatibility tests.

1. A host administrator requests a checkpoint of a sandbox by ID. The daemon
   acquires its ownership lock, stops accepting mutations for this sandbox,
   drains background output into the journal and freezes the workload during
   capture. Seal the event cursors at the same cut as the guest output offsets.
   Checkpoints with open interactive sessions, external sockets or unresolved
   volume writes should fail admission in the first version.
2. Capture the process tree and guest agent, writable filesystem and every
   mounted volume as one generation. Include image digest, mount layout,
   runtime/kernel requirements, logical sandbox and execution IDs, deadlines,
   retained guest offsets and the last committed event ID per execution in
   a manifest. Encrypt checkpoint contents because memory can contain live
   credentials. Upload immutable blobs, verify length and checksum, then
   atomically publish the manifest. A failed upload leaves the previous
   checkpoint usable.
3. Restore to a compatible, stopped destination with isolated networking.
   Rebuild the mounts from the same generation and validate the guest job
   identities and stream offsets before enabling any client operations.
   Apply elapsed wall-clock deadlines before letting user code resume.
   Make restore requests idempotent by checkpoint and destination generation.
   With only local storage, restoration requires the host's checkpoint media
   to survive.

The first E2E should keep a random value only in process memory, mirror a
counter to a mounted volume, destroy the original container, and observe the
same value and counter after restore. Repeat with a corrupted blob, an
incompatible destination and a crash immediately before manifest publication.
Record both event cursors, all artifact digests, freeze time and restore time.

## Cross-host failover

The deployment needs two independent Linux engines, checkpoint and volume
storage reachable after source loss, a strongly consistent ownership store,
and a way to fence the old worker. A local journal lock only covers one host.

1. Store the logical sandbox ID, owner, monotonically increasing ownership
   generation, lease and latest committed checkpoint in a transactional
   store. Persist client-visible events and idempotency keys to replicated
   storage before acknowledgement. Each state, output and volume write must
   carry the ownership generation, and each receiving service must reject a
   stale generation.
2. On lease expiry, suspend admission and fence the source worker. Make the
   fence independently observable, for example through the VM control plane.
   A network partition can leave a worker executing and writing to external
   systems. Keep the sandbox unavailable while the coordinator cannot confirm
   the fence. After confirmation, use a compare-and-swap to assign the next
   generation to exactly one destination.
3. Restore the last committed checkpoint, validate the mounts, identify the
   original jobs, then publish routing for the new owner. Persist each step so
   a replacement coordinator can resume it. If the checkpoint predates already
   observed output or external side effects, automatic resume requires a
   workload-specific reconciliation contract. Otherwise expose the retained
   transcript and an uncertain outcome. Never issue a second command start to
   fill the gap.

Acceptance requires two independent engines. Partition the source while its
job is still running, race two destination claims, then bring the old source
back. Verify that at most one worker can write, the old generation is refused,
an idempotent client retry preserves the execution identity and the next SSE
event follows the last acknowledged cursor. Interrupt migration after each
durable step and repeat. Report the checkpoint age (potential recovery-point
loss), time to confirmed fencing and time to the first successful client
read on the destination.
