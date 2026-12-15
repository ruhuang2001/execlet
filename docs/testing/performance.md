# Performance checks

Compare two builds on a single quiet machine with the same toolchain,
filesystem, CPU limit and persistence settings. Run the commands from the
checkout under test. `bench-reference` exports the selected revision into a
temporary directory and copies the current benchmark files into it. It
leaves your checkout and Git index untouched.

~~~sh
export ARTIFACTS=artifacts/performance
export GOMAXPROCS=8 BENCH_COUNT=10 BENCHTIME=1s
make bench-reference BENCH_REF=7448b9c BENCH_LABEL=before
make bench BENCH_LABEL=after
make bench-compare BEFORE=before AFTER=after
~~~

`BENCH_PATTERN` selects a subset on both sides. Each run writes raw Go
output and a `.meta.txt` file under `$ARTIFACTS/bench`. For uncommitted work,
compare the source digests as well as the commit. The comparison checks the
benchmark names and repetition counts, harness digest, Go settings, CPU,
host and temporary filesystem before running the pinned `benchstat`.
A missing or partial run fails comparison. Use a normal Go build. The nightly
workflow compares the default branch with its parent and publishes the
measurements without enforcing latency thresholds. Run `make guest-idle-bench`
to measure Docker inspections and PTY echo latency locally. For a dedicated
host, `python3 scripts/e2e-guest-idle.py --server bin/execletd --out idle.json --verify`
requires fewer than six inspections per second and median echo below 40 ms.

| Measurement | Interpretation |
| --- | --- |
| RetainedSnapshot | Read a populated execution, with the assembled stdout cache warm or cleared. |
| RollingTail | Start with 4096 events totaling 1 MiB. Append 256 bytes, with no reads, one read per append or one per 100 appends. Check offsets, retained length, event IDs and immutability of previously returned strings. |
| OutputReaders and SSEReplay | Parallel cached reads and rendering a complete replay from zero or a mid-window cursor. This excludes network writes. |
| ExecutionAdmission and HistoricalRetention | Reject an execution at a full concurrency limit, or add a killed record and evict the oldest record from an already full history. |
| MCPWorkspaceScan | Initial and unchanged scans of 256 and 2048 files plus workspace metadata. |
| JournalAppendLatency | Each iteration dispatches one independent write per execution sharing a single journal. The checkpoint variant forces the normal compaction branch on a full window. |

For journal measurements, `ns/op` and `B/op` apply to a whole batch.
`writes/s` counts individual writes. Writer p50, p95 and p99 are in
nanoseconds from append through durability and publication. On versions
that expose [journal metrics](../operations.md), the lock wait and sync
columns are nanoseconds per write, summed over the file operations for
that write. A compaction includes the checkpoint file, directory and
append sync. Failed writes fail the benchmark.

## Docker workload

Run `make journal-e2e` with a local `python:3.12-alpine` image. For each
of 1, 8 and 32 independent sandboxes the producer writes 256-byte or
32 KiB blocks. Short commands produce one block. Long commands produce
4 MiB each, forcing live-log compaction. The transport can split or
coalesce blocks. The suite checks the actual compaction count, append
and sync counts, the retained suffix and byte offsets, and an empty
output gauge after purge.

The report at `$ARTIFACTS/journal-e2e/acceptance.json` includes unaggregated
end-to-end samples, client latency percentiles in milliseconds, completed
executions per second and per-workload deltas for lock wait and sync time.
It also includes the daemon checksum, local image ID and cleanup evidence.
These timings include container execution and HTTP observation. Use a
fresh output directory for every run. Race-instrumented runs are useful
for correctness only.

## Local profiles

~~~sh
make bench-profile BENCH_LABEL=tail PROFILE=heap BENCH_PATTERN=RollingTail
make bench-profile BENCH_LABEL=replay PROFILE=cpu BENCH_PATTERN=SSEReplay
make bench-profile BENCH_LABEL=journal PROFILE=mutex BENCH_PATTERN=Journal
make bench-profile BENCH_LABEL=journal PROFILE=block BENCH_PATTERN=Journal
make bench-profile BENCH_LABEL=scan PROFILE=cpu BENCH_PACKAGE=./cmd/execletctl BENCH_PATTERN=MCPWorkspaceScan
~~~

Each command profiles one test binary and writes a `.pprof` file plus a
`.top.txt` summary next to it. Inspect profiles with `go tool pprof`.
The daemon exposes no additional profiling listener.
