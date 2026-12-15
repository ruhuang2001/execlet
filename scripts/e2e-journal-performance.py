"""Measure one shared durable daemon with real independent Docker writers.

The run rejects missing or corrupt output, unobserved compaction, missing sync
samples, duplicate or partial histogram series, and unconfirmed cleanup.
"""

import argparse
import math
import statistics
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from host_harness import Daemon, checksum, report, request, wait_for

LIMIT = 1 << 20


def summarize(samples):
    ordered = sorted(samples)
    return {
        "sample_count": len(ordered),
        "p50_ms": round(statistics.median(ordered), 3),
        "p95_ms": round(ordered[math.ceil(0.95 * len(ordered)) - 1], 3),
        "p99_ms": round(ordered[math.ceil(0.99 * len(ordered)) - 1], 3),
        "raw_ms": [round(value, 3) for value in ordered],
    }


def metrics(daemon):
    status, text = daemon.request("/metrics")
    assert status == 200 and "{," not in text
    result = {}
    for line in text.splitlines():
        if not line.startswith(
            (
                "execlet_journal_",
                "execlet_reaper_",
                "execlet_reap_",
                "execlet_retained_output_bytes",
                "execlet_active_streams",
            )
        ):
            continue
        name, value = line.rsplit(" ", 1)
        assert name not in result and "sbx_" not in name and "exe_" not in name, name
        result[name] = float(value)
    for family in ("execlet_journal_sync_seconds", "execlet_journal_lock_wait_seconds"):
        for name, count in result.items():
            if name.startswith(family + "_count{"):
                inf = name.replace("_count{", "_bucket{").removesuffix("}") + ',le="+Inf"}'
                assert result[inf] == count, (name, count, result.get(inf))
    return result


def measurements(before, after):
    result = {}
    for family in ("lock_wait", "sync"):
        prefix = "execlet_journal_" + family + "_seconds"
        for key, value in after.items():
            if not key.startswith(prefix + "_count{"):
                continue
            count = int(value - before.get(key, 0))
            if count == 0:
                continue
            total = key.replace("_count{", "_sum{")
            seconds = after[total] - before.get(total, 0)
            operation = key.split('"')[1]
            result[family + "/" + operation] = {
                "count": count,
                "sum_seconds": seconds,
                "mean_ms": round(seconds * 1000 / count, 6),
            }
    return result


def workload(daemon, paths, block, checkpoint, repeats, row):
    size = 4 * LIMIT if checkpoint else block
    code = (
        f"import sys; b=b'x'*{block}\nfor _ in range({size // block}): sys.stdout.buffer.write(b)"
    )
    command = ["python3", "-u", "-c", code]

    def execute(path):
        samples = []
        for _ in range(repeats):
            started = time.monotonic()
            ex = request(
                daemon,
                "POST",
                path + "/executions",
                {"command": command, "output_tail": True},
                expected=201,
            )
            endpoint = path + "/executions/" + ex["id"]
            if checkpoint:
                wait_for(
                    daemon,
                    path + "/executions",
                    lambda r: any(
                        item["id"] == ex["id"] and item["state"] == "completed"
                        for item in r["executions"]
                    ),
                    timeout=120,
                    interval=0.1,
                )
            done = wait_for(
                daemon, endpoint, lambda e: e["state"] == "completed", timeout=60, interval=0.02
            )
            samples.append(1000 * (time.monotonic() - started))
            stdout = done["stdout"]
            assert done["exit_code"] == 0 and not done["stderr"], done["id"]
            assert done["output_truncated"] == checkpoint
            assert 0 < len(stdout) <= LIMIT and stdout.count("x") == len(stdout)
            assert len(stdout) + done.get("stdout_offset", 0) == size
        return samples

    before = metrics(daemon)
    started = time.monotonic()
    with ThreadPoolExecutor(max_workers=len(paths)) as pool:
        groups = list(pool.map(execute, paths))
    elapsed = time.monotonic() - started
    after = metrics(daemon)
    samples = [duration for group in groups for duration in group]
    measurements_by_operation = measurements(before, after)
    appends = measurements_by_operation["lock_wait/append"]["count"]
    assert appends == measurements_by_operation["sync/append"]["count"] >= len(samples)
    checkpoints = int(
        after["execlet_journal_checkpoints_total"] - before["execlet_journal_checkpoints_total"]
    )
    assert checkpoints >= len(samples) if checkpoint else checkpoints == 0
    row.update(
        **summarize(samples),
        errors=0,
        compactions=checkpoints,
        journal=measurements_by_operation,
        producer_block_bytes=block,
        output_bytes_per_execution=size,
        concurrency=len(paths),
        throughput_per_second=round(len(samples) / elapsed, 3),
    )
    print(
        f"{len(paths)} writers x {block} B, {checkpoints} compactions, {len(samples)} results",
        flush=True,
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server", required=True)
    parser.add_argument("--image", default="python:3.12-alpine")
    parser.add_argument("--samples", type=int, default=10)
    parser.add_argument("--checkpoint-samples", type=int, default=1)
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    if args.samples < 3 or args.checkpoint_samples < 1 or not __debug__:
        parser.error("enable assertions, at least 3 append samples and one checkpoint sample")
    work = args.out.resolve() / "daemon-work"
    with report(args.out / "acceptance.json") as result:
        work.mkdir(mode=0o700, parents=True, exist_ok=False)
        daemon = Daemon(args.server, work, state_dir=work / "state")
        with daemon.running():
            image_id = daemon.image_id(args.image)
            result["environment"] = {
                "go_daemon_sha256": checksum(daemon.server),
                "docker_image_id": image_id,
                "samples_per_writer": args.samples,
                "checkpoint_samples_per_writer": args.checkpoint_samples,
                "durability": "file and directory sync",
            }
            result["workloads"] = {}
            for concurrency in (1, 8, 32):
                paths = []
                for _ in range(concurrency):
                    sandbox = request(
                        daemon,
                        "POST",
                        "/v1/sandboxes",
                        {
                            "image": image_id,
                            "memory_mb": 64,
                            "pids_limit": 128,
                            "network": "none",
                            "timeout_seconds": 0,
                        },
                        expected=201,
                    )
                    paths.append("/v1/sandboxes/" + sandbox["id"])
                for mode, repeats in (
                    ("append", args.samples),
                    ("checkpoint", args.checkpoint_samples),
                ):
                    for block in (256, 32 << 10):
                        row = {"errors": 1}
                        result["workloads"][f"executions_{concurrency}/block_{block}/{mode}"] = row
                        workload(daemon, paths, block, mode == "checkpoint", repeats, row)
                for path in paths:
                    request(daemon, "DELETE", path + "?purge=true")
                daemon.require_empty()
                assert metrics(daemon)["execlet_retained_output_bytes"] == 0
            result["remaining_owned_containers"] = daemon.owned()
            result["metrics"] = metrics(daemon)


if __name__ == "__main__":
    main()
