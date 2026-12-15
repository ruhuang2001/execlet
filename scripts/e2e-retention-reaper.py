"""Verify background timeout and retention progress around a busy sandbox.

Failure scenarios:
* A long pause call on sandbox A blocks the daemon's Run cleanup loop.
* Sandbox B and C miss their timeout while A holds its lifecycle lock.
* Retention waits on A's lock and prevents other cleanup work from progressing.
* A scan skips the oldest lock but incorrectly removes a more recent record.
* Unconfirmed non-volume container removal loses its pending reservation or history.
* Releasing A loses the oldest records or removes recent and active records.
"""

import argparse
import secrets
import sys
import threading
import time
from pathlib import Path

from host_harness import Daemon, report, request, wait_for

sys.path.insert(0, str(Path(__file__).resolve().parent / "e2b-compatibility"))
from local import DockerFault


def wait_cleanup_confirmed(daemon):
    deadline = time.monotonic() + 8
    pending = None
    while time.monotonic() < deadline:
        try:
            pending = daemon.gauges(deadline=deadline)["cleanup_pending"]
        except TimeoutError:
            if time.monotonic() < deadline:
                raise
            break
        if pending == 0:
            return
        time.sleep(min(0.05, max(0, deadline - time.monotonic())))
    raise TimeoutError(f"cleanup_pending={pending} at deadline")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server", required=True)
    parser.add_argument("--image", default="python:3.12-alpine")
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    if not __debug__:
        parser.error("enable Python assertions for acceptance")
    args.out = args.out.resolve()
    args.out.mkdir(parents=True, exist_ok=True)
    work = args.out / "daemon-work"

    with report(args.out / "acceptance.json") as result:
        work.mkdir(mode=0o700, exist_ok=False)
        daemon = Daemon(args.server, work)
        proxy = DockerFault(
            Path("/tmp") / ("execlet-reaper-" + secrets.token_hex(8) + ".sock"),
            upstream=daemon.host,
        )
        daemon.args.extend(["-docker", proxy.path])
        retained = []
        active_id = None
        try:
            with daemon.running():

                def create(**options):
                    value = request(
                        daemon,
                        "POST",
                        "/v1/sandboxes",
                        {
                            "image": args.image,
                            "memory_mb": 64,
                            "pids_limit": 64,
                            "network": "none",
                            "timeout_seconds": 0,
                            **options,
                        },
                        expected=201,
                    )
                    return "/v1/sandboxes/" + value["id"], value

                path_a, sandbox_a = create()
                active_id = sandbox_a["id"]

                pending_path, pending = create()
                proxy.fail_remove = True
                try:
                    error = request(daemon, "DELETE", pending_path, expected=502)
                    assert error["code"] == "backend_error", error
                    assert daemon.gauges()["cleanup_pending"] == 1
                finally:
                    proxy.fail_remove = False
                wait_cleanup_confirmed(daemon)
                assert not daemon.owned(pending["id"])
                retained.append(pending["id"])
                for _ in range(63):
                    path, sandbox = create()
                    request(daemon, "DELETE", path)
                    retained.append(sandbox["id"])
                assert all(
                    request(daemon, "GET", "/v1/sandboxes/" + sid)["state"] == "killed"
                    for sid in retained
                )

                proxy.hold_pause = True
                pause_result = []

                def pause_a():
                    try:
                        pause_result.append((200, request(daemon, "POST", path_a + "/pause")))
                    except AssertionError as error:
                        pause_result.append((0, str(error)))

                pause_thread = threading.Thread(target=pause_a, daemon=True)
                pause_thread.start()
                assert proxy.pause_waiting.wait(5), "pause did not reach the Docker barrier"

                path_b, sandbox_b = create(timeout_seconds=1)
                wait_for(daemon, path_b, lambda value: value["state"] == "killed", timeout=6)

                path_c, sandbox_c = create(timeout_seconds=1)
                wait_for(daemon, path_c, lambda value: value["state"] == "killed", timeout=3)
                assert pause_thread.is_alive(), "the Docker pause barrier was released early"
                assert request(daemon, "GET", pending_path)["state"] == "killed"
                assert request(daemon, "GET", "/v1/sandboxes/" + retained[1])["state"] == "killed"
                proxy.release_pause.set()
                pause_thread.join(timeout=10)
                assert not pause_thread.is_alive(), "paused sandbox request did not finish"
                assert pause_result and pause_result[0][0] == 200, pause_result

                deadline = time.monotonic() + 8
                while time.monotonic() < deadline:
                    status, _ = daemon.request("/v1/sandboxes/" + retained[1], timeout=5)
                    if status == 404:
                        break
                    time.sleep(0.1)
                assert status == 404, "oldest retained record was not reclaimed"
                assert daemon.request(pending_path)[0] == 404
                for sid in retained[2:]:
                    assert request(daemon, "GET", "/v1/sandboxes/" + sid)["state"] == "killed"
                for sid in [sandbox_b["id"], sandbox_c["id"]]:
                    assert request(daemon, "GET", "/v1/sandboxes/" + sid)["state"] == "killed"
                assert request(daemon, "GET", path_a)["state"] == "paused"
                result["run_progress_while_a_locked"] = {
                    "sandbox_a": active_id,
                    "timed_out_sandboxes": [sandbox_b["id"], sandbox_c["id"]],
                    "docker_pause_held_until_after_both_timeouts": True,
                }
                result["retention_after_unlock"] = {
                    "oldest_removed": retained[:2],
                    "eviction_deferred_while_busy": True,
                    "cleanup_retry_confirmed": True,
                    "newest_preserved": retained[-1],
                    "timed_out_records_preserved": [sandbox_b["id"], sandbox_c["id"]],
                }

                proxy.fail_remove = True
                try:
                    request(daemon, "DELETE", path_a, expected=502)
                    deadline = time.monotonic() + 6
                    while time.monotonic() < deadline:
                        if daemon.request("/v1/sandboxes/" + retained[2])[0] == 404:
                            break
                        time.sleep(0.1)
                    assert request(daemon, "GET", path_a)["state"] == "killed"
                    assert daemon.owned(active_id) and daemon.gauges()["cleanup_pending"] == 1
                    assert daemon.request("/v1/sandboxes/" + retained[2])[0] == 404
                    result["unconfirmed_removal_protected"] = True
                finally:
                    proxy.fail_remove = False
                daemon.require_empty()
                wait_cleanup_confirmed(daemon)
                result["remaining_owned_containers"] = daemon.owned()
        finally:
            proxy.fail_remove = False
            proxy.release_pause.set()
            proxy.close()


if __name__ == "__main__":
    main()
