"""Exercise sandbox lifetime transitions through HTTP and real Docker.

Failure scenarios:
* An idle pause clears a kill-policy deadline or postpones its termination.
* Extending a kill deadline is undone by pause, resume or daemon recovery.
* A shorter replacement deadline is recalculated from creation after resume.
* A pause-policy deadline runs while paused or fails to restart on resume.
* An update revives a kill-policy sandbox after its deadline.
* The reaper treats pause deadlines as irrevocable or a rejected PATCH changes the journal.
* A paused update resumes the sandbox or changes an existing execution deadline.
* Restart grants time to an expired sandbox, loses the paused deadline or starts a paused clock.
* A seconds value overflows the daemon duration and backdates an otherwise valid sandbox.
* Docker pause and resume calls do not match the reported lifecycle state.
"""

import argparse
import json
import secrets
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from datetime import datetime
from pathlib import Path
from threading import Barrier

from host_harness import Daemon, report, request, wait_for

sys.path.insert(0, str(Path(__file__).resolve().parent / "e2b-compatibility"))
from local import DockerFault


def wait_for_docker_pause(daemon, container, timeout=10):
    deadline = time.monotonic() + timeout
    latest = "unknown"
    while time.monotonic() < deadline:
        latest = daemon.docker("inspect", "--format", "{{.State.Paused}}", container)
        if latest == "true":
            return
        time.sleep(0.05)
    raise AssertionError((container, latest))


def policy_restart(server, image, work):
    state = work / "state"
    state.mkdir(mode=0o700, parents=True)
    daemon = Daemon(server, work, state_dir=state)
    image = daemon.image_id(image)
    daemon.set_policy({
        "max_sandboxes": 2, "total_memory_mb": 512, "total_pids": 256,
        "total_nano_cpus": 2000000000, "allowed_images": [image], "allowed_networks": ["none"],
    })
    spec = {"image": image, "network": "none", "memory_mb": 128, "pids_limit": 64,
            "nano_cpus": 1000000000, "timeout_seconds": 60, "timeout_action": "pause"}
    with daemon.running():
        base = "/v1/sandboxes"
        sandbox = request(daemon, "POST", base, spec, expected=201)
        path = base + "/" + sandbox["id"]
        container, = daemon.owned(sandbox["id"])
        request(daemon, "PATCH", path, {"timeout_seconds": 1})
        daemon.stop(crash=True)
        time.sleep(1.1)
        daemon.start()
        paused = request(daemon, "GET", path)
        assert paused["state"] == "paused" and paused["expires_at"] is None, paused
        wait_for_docker_pause(daemon, container)
        daemon.stop(crash=True)
        daemon.start()
        restored = request(daemon, "GET", path)
        assert restored["state"] == "paused" and restored["expires_at"] is None, restored
        wait_for_docker_pause(daemon, container)
        assert daemon.owned(sandbox["id"]) == [container]
        assert request(daemon, "POST", path + "/resume")["state"] == "running"
        assert daemon.owned(sandbox["id"]) == [container]
        request(daemon, "DELETE", path)
        other = request(daemon, "POST", base, spec, expected=201)
        daemon.stop(crash=True)
        record = state / (sandbox["id"] + ".json")
        legacy = json.loads(record.read_text())
        legacy["sandbox"].update(timeout_seconds=9223372037, idle_timeout_seconds=9223372038)
        record.write_text(json.dumps(legacy))
        daemon.start()
        migrated = request(daemon, "GET", path)
        assert migrated["state"] == "killed"
        assert migrated["timeout_seconds"] == migrated["idle_timeout_seconds"] == 9223372036
        other_path = base + "/" + other["id"]
        assert request(daemon, "GET", other_path)["state"] == "running"
        request(daemon, "DELETE", other_path)
        daemon.require_empty()
        return {"resumed_container": container, "legacy_timeout_seconds": migrated["timeout_seconds"]}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--server", required=True)
    parser.add_argument("--image", default="python:3.12-alpine")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    if not __debug__:
        parser.error("enable Python assertions for acceptance")
    args.out = args.out.resolve()
    args.out.mkdir(parents=True, exist_ok=True)

    work = args.out / "daemon-work"
    with report(args.out / "acceptance.json") as result:
        result["policy_restart"] = policy_restart(args.server, args.image, args.out / "policy")
        work.mkdir(mode=0o700, exist_ok=False)
        state = Path(work) / "state"
        state.mkdir(mode=0o700)
        daemon = Daemon(args.server, work, state_dir=state)
        proxy = DockerFault(
            Path("/tmp") / ("execlet-lifetime-" + secrets.token_hex(8) + ".sock"),
            upstream=daemon.host,
        )
        daemon.args.extend(["-docker", proxy.path])
        created = []

        def create(**options):
            value = request(
                daemon,
                "POST",
                "/v1/sandboxes",
                {
                    "image": args.image,
                    "network": "none",
                    "memory_mb": 64,
                    "pids_limit": 64,
                    "timeout_seconds": 60,
                    **options,
                },
                expected=201,
            )
            created.append(value["id"])
            return "/v1/sandboxes/" + value["id"], value

        with closing(proxy), daemon.running():
            for field in ("timeout_seconds", "idle_timeout_seconds"):
                status, rejected = request(
                    daemon,
                    "POST",
                    "/v1/sandboxes",
                    {"image": args.image, field: 9223372037},
                    expected=400,
                    with_status=True,
                )
                assert status == 400 and rejected["code"] == "invalid_request", rejected
            result["create_timeout_overflow_rejected"] = True

            proxy.hold_pause = True
            barrier_path, _ = create(timeout_seconds=1, timeout_action="pause")
            try:
                assert proxy.pause_waiting.wait(5), "reaper did not reach the Docker pause barrier"
                kill_path, kill = create(timeout_seconds=1)
                pause_path, pause = create(timeout_seconds=1, timeout_action="pause")
                manifest = state / (kill["id"] + ".json")
                before = manifest.read_bytes()
                until = datetime.fromisoformat(
                    pause["expires_at"].replace("Z", "+00:00")
                ).timestamp()
                time.sleep(max(0, until - time.time()) + 0.03)
                for update in ({"extend_seconds": 30}, {"timeout_seconds": 0}):
                    refused = request(daemon, "PATCH", kill_path, update, expected=409)
                    assert refused["code"] == "invalid_state", refused
                unchanged = request(daemon, "GET", kill_path)
                assert (
                    unchanged["state"] == "running"
                    and unchanged["expires_at"] == kill["expires_at"]
                )
                assert manifest.read_bytes() == before, "rejected update changed durable state"
                updated = request(daemon, "PATCH", pause_path, {"extend_seconds": 30})
                assert updated["state"] == "running" and updated["expires_at"] > pause["expires_at"]
            finally:
                proxy.release_pause.set()
            killed = wait_for(daemon, kill_path, lambda sb: sb["state"] == "killed")
            assert killed["kill_reason"] == "timeout", killed
            paused = request(daemon, "PATCH", barrier_path, {"timeout_seconds": 10})
            assert paused["state"] == "paused" and paused["expires_at"] is None
            extended = request(daemon, "PATCH", barrier_path, {"extend_seconds": 20})
            assert extended["timeout_seconds"] == 20 and extended["expires_at"] is None
            started = request(
                daemon,
                "POST",
                barrier_path + "/executions",
                {"command": ["sleep", "20"], "timeout_seconds": 1},
                expected=201,
            )
            resumed = request(daemon, "GET", barrier_path)
            assert resumed["state"] == "running" and resumed["expires_at"] is not None
            noop = request(daemon, "PATCH", barrier_path, {"extend_seconds": 0})
            assert noop["expires_at"] == resumed["expires_at"]
            cleared = request(daemon, "PATCH", barrier_path, {"timeout_seconds": 0})
            assert cleared["expires_at"] is None
            completed = wait_for(
                daemon,
                barrier_path + "/executions/" + started["id"],
                lambda ex: ex["state"] == "completed",
            )
            assert completed["termination_reason"] == "timeout", completed
            assert request(daemon, "GET", barrier_path)["state"] == "running"
            result["deadline_boundary"] = {
                "kill_patch_status": 409,
                "unchanged_on_disk": True,
                "reaped_reason": killed["kill_reason"],
                "pause_patch_before_reap": updated["state"],
                "pause_patch_after_reap": extended["state"],
                "auto_resume": resumed["expires_at"],
                "execution_timeout_survived_removing_lifetime": completed["termination_reason"],
            }
            for path in (barrier_path, pause_path):
                request(daemon, "DELETE", path)

            proxy.delay_create = True
            proxy.create_waiting.clear()
            proxy.release_create.clear()
            with ThreadPoolExecutor(max_workers=1) as pool:
                slow_create = pool.submit(create, timeout_seconds=3)
                assert proxy.create_waiting.wait(5), (
                    "Docker create did not reach the delayed-response barrier"
                )
                time.sleep(1.0)
                proxy.release_create.set()
                path, delayed = slow_create.result(timeout=10)
            created_at = datetime.fromisoformat(delayed["created_at"].replace("Z", "+00:00"))
            deadline_at = datetime.fromisoformat(delayed["expires_at"].replace("Z", "+00:00"))
            create_interval = (deadline_at - created_at).total_seconds()
            assert abs(create_interval - 3) < 0.001, (created_at, deadline_at)
            request(daemon, "DELETE", path)
            result["kill_deadline_is_relative_to_creation"] = {
                "configured_seconds": 3,
                "deadline_minus_created_at_seconds": create_interval,
                "docker_response_delay_seconds": 1.0,
            }

            path, initial = create(
                timeout_seconds=15, idle_timeout_seconds=2, idle_timeout_action="pause"
            )
            initial_deadline = initial["expires_at"]
            (container,) = daemon.owned(initial["id"])
            wait_for_docker_pause(daemon, container)
            paused = request(daemon, "GET", path)
            assert paused["state"] == "paused", paused
            assert paused["expires_at"] == initial_deadline, paused
            assert daemon.docker("inspect", "--format", "{{.State.Paused}}", container) == "true"
            killed = wait_for(daemon, path, lambda value: value["state"] == "killed", timeout=20)
            assert killed["kill_reason"] == "timeout" and killed["expires_at"] is None, killed
            assert not daemon.owned(initial["id"])
            result["idle_pause_preserved_kill_deadline"] = {
                "deadline": initial_deadline,
                "paused_deadline": paused["expires_at"],
                "kill_reason": killed["kill_reason"],
                "docker_paused": True,
            }

            path, uncertain_pause = create(timeout_seconds=45)
            proxy.pause_then_fail = True
            status, pause_result = request(daemon, "POST", path + "/pause", with_status=True)
            assert status == 200 and pause_result["state"] == "paused", pause_result
            confirmed_pause = request(daemon, "GET", path)
            assert confirmed_pause["state"] == "paused", confirmed_pause
            assert confirmed_pause["expires_at"] == uncertain_pause["expires_at"], confirmed_pause
            (container,) = daemon.owned(uncertain_pause["id"])
            assert daemon.docker("inspect", "--format", "{{.State.Paused}}", container) == "true"
            request(daemon, "POST", path + "/resume")
            result["pause_error_confirmed_by_liveness"] = {
                "api_status": status,
                "confirmed_state": confirmed_pause["state"],
                "deadline_preserved": confirmed_pause["expires_at"],
                "docker_paused_before_resume": True,
            }

            path, extended = create(timeout_seconds=45)
            value = request(daemon, "PATCH", path, {"extend_seconds": 75})
            expected_deadline = value["expires_at"]
            request(daemon, "POST", path + "/pause")
            paused = request(daemon, "GET", path)
            assert paused["state"] == "paused" and paused["expires_at"] == expected_deadline, paused
            (container,) = daemon.owned(extended["id"])
            assert daemon.docker("inspect", "--format", "{{.State.Paused}}", container) == "true"
            request(daemon, "POST", path + "/resume")
            resumed = request(daemon, "GET", path)
            assert resumed["state"] == "running" and resumed["expires_at"] == expected_deadline, (
                resumed
            )
            assert daemon.docker("inspect", "--format", "{{.State.Paused}}", container) == "false"

            paused_path, _ = create(timeout_seconds=60)
            saved = request(daemon, "PATCH", paused_path, {"timeout_seconds": 30})
            request(daemon, "POST", paused_path + "/pause")
            stopped_path, _ = create(timeout_seconds=30, timeout_action="pause")
            request(daemon, "POST", stopped_path + "/pause")
            request(daemon, "PATCH", stopped_path, {"extend_seconds": 40})
            rejected_path, rejected = create(timeout_action="pause")
            rejected_container, = daemon.owned(rejected["id"])
            due_pause_path, _ = create(timeout_action="pause")
            expired_path, expired = create(timeout_seconds=60)
            request(daemon, "PATCH", rejected_path, {"timeout_seconds": 1})
            due_pause_initial = request(daemon, "PATCH", due_pause_path, {"timeout_seconds": 1})
            overdue = request(daemon, "PATCH", expired_path, {"timeout_seconds": 1})
            daemon.stop(crash=True)
            pause_deadline = datetime.fromisoformat(
                due_pause_initial["expires_at"].replace("Z", "+00:00")
            ).timestamp()
            expire_at = datetime.fromisoformat(
                overdue["expires_at"].replace("Z", "+00:00")
            ).timestamp()
            time.sleep(max(0, max(expire_at, pause_deadline) - time.time()) + 0.05)
            proxy.reject_pause_id = rejected_container
            daemon.start()
            assert proxy.reject_pause_id is None, "recovery did not try to pause the expired sandbox"
            rejected_record = request(daemon, "GET", rejected_path)
            assert rejected_record["state"] == "paused" and rejected_record["expires_at"] is None
            assert daemon.owned(rejected["id"]) == [rejected_container]
            assert daemon.docker("inspect", "-f", "{{.State.Status}}", rejected_container) == "paused"
            expired_record = request(daemon, "GET", expired_path)
            assert (
                expired_record["state"] == "killed" and expired_record["kill_reason"] == "timeout"
            )
            assert daemon.owned(expired["id"]) == []
            due_pause = request(daemon, "GET", due_pause_path)
            assert due_pause["state"] == "paused" and due_pause["expires_at"] is None
            restored = request(daemon, "GET", paused_path)
            assert restored["state"] == "paused" and restored["expires_at"] == saved["expires_at"]
            stopped = request(daemon, "GET", stopped_path)
            assert stopped["state"] == "paused" and stopped["expires_at"] is None
            assert stopped["timeout_seconds"] == 40
            resumed = request(daemon, "POST", paused_path + "/resume")
            assert resumed["expires_at"] == saved["expires_at"]
            result["restart_lifetimes"] = {
                "expired_reason": expired_record["kill_reason"],
                "retried_pause_state": rejected_record["state"],
                "expired_pause_action": due_pause["state"],
                "paused_kill_deadline": restored["expires_at"],
                "paused_interval_seconds": stopped["timeout_seconds"],
            }
            recovered = request(daemon, "GET", path)
            assert (
                recovered["state"] == "running" and recovered["expires_at"] == expected_deadline
            ), recovered
            result["extended_deadline_survived_pause_resume_restart"] = {
                "deadline": expected_deadline,
                "recovered_deadline": recovered["expires_at"],
                "docker_resumed": True,
            }

            for field in ("timeout_seconds", "extend_seconds"):
                err = request(daemon, "PATCH", path, {field: 9223372037}, expected=400)
                assert err["code"] == "invalid_request"
            assert request(daemon, "GET", path)["expires_at"] == expected_deadline
            result["overflows_rejected"] = True
            command_overflow = request(
                daemon,
                "POST",
                path + "/executions",
                {"command": ["true"], "timeout_seconds": 9223372037},
                expected=400,
            )
            assert command_overflow["code"] == "invalid_request", command_overflow
            maximum_path, _ = create(timeout_seconds=0)
            maximum_update = request(
                daemon,
                "PATCH",
                maximum_path,
                {"timeout_seconds": 9223372036},
            )
            assert maximum_update["timeout_seconds"] == 9223372036
            maximum_extended = request(
                daemon,
                "PATCH",
                maximum_path,
                {"extend_seconds": 9223372036},
            )
            assert maximum_extended["timeout_seconds"] == 9223372036
            assert datetime.fromisoformat(
                maximum_extended["expires_at"].replace("Z", "+00:00")
            ) >= (datetime.fromisoformat(maximum_update["expires_at"].replace("Z", "+00:00")))
            request(daemon, "PATCH", maximum_path, {"timeout_seconds": 0})
            result["maximum_timeout_is_bounded_and_accepted"] = True
            cases = []
            for index in range(8):
                path, value = create(timeout_seconds=3)
                cases.append((index, path, value["expires_at"]))
            barrier = Barrier(len(cases))

            def update_near_deadline(case):
                index, sandbox_path, deadline = case
                expires = datetime.fromisoformat(deadline.replace("Z", "+00:00")).timestamp()
                boundary_offset = -0.05 if index % 2 == 0 else 0.05
                barrier.wait(timeout=5)
                time.sleep(max(0, expires + boundary_offset - time.time()))
                status, value = request(
                    daemon,
                    "PATCH",
                    sandbox_path,
                    {"extend_seconds": 30},
                    expected=(200, 409),
                    with_status=True,
                )
                return index, sandbox_path, deadline, status, value

            with ThreadPoolExecutor(max_workers=len(cases)) as pool:
                outcomes = list(pool.map(update_near_deadline, cases))
            accepted = rejected = 0
            for _, sandbox_path, deadline, status, value in outcomes:
                current = request(daemon, "GET", sandbox_path)
                if status == 200:
                    accepted += 1
                    assert current["state"] == "running", current
                    assert current["expires_at"] == value["expires_at"] != deadline
                    continue
                rejected += 1
                assert value["code"] == "invalid_state", value
                if current["state"] == "running":
                    assert current["expires_at"] == deadline, current
                killed = wait_for(
                    daemon, sandbox_path, lambda snapshot: snapshot["state"] == "killed", timeout=6
                )
                assert killed["kill_reason"] == "timeout", killed
            assert accepted + rejected == len(cases) and rejected >= len(cases) // 2
            result["concurrent_patch_and_reap"] = {
                "contending_sandboxes": len(cases),
                "patches_accepted_before_expiry": accepted,
                "patches_rejected_at_or_after_expiry": rejected,
                "linearizable_outcomes": True,
            }

            path, _ = create(timeout_seconds=60)
            request(daemon, "POST", path + "/pause")
            shortened = request(daemon, "PATCH", path, {"timeout_seconds": 12})
            expected_deadline = shortened["expires_at"]
            request(daemon, "POST", path + "/resume")
            resumed = request(daemon, "GET", path)
            assert resumed["expires_at"] == expected_deadline, resumed
            result["shortened_deadline_survived_resume"] = expected_deadline

            path, _ = create(timeout_seconds=3, timeout_action="pause")
            request(daemon, "POST", path + "/pause")
            time.sleep(1.2)
            paused = request(daemon, "GET", path)
            assert paused["state"] == "paused" and paused["expires_at"] is None, paused
            request(daemon, "PATCH", path, {"timeout_seconds": 5})
            resumed = request(daemon, "POST", path + "/resume")
            assert resumed["expires_at"] is not None, resumed
            pause_deadline = resumed["expires_at"]
            time.sleep(1.2)
            assert request(daemon, "GET", path)["state"] == "running"
            result["pause_policy_restarted_after_resume"] = {
                "resumed_deadline": pause_deadline,
                "running_after_seconds": 1.2,
            }

            for sandbox_id in created:
                status, _ = daemon.request("/v1/sandboxes/" + sandbox_id, timeout=5)
                if status == 200:
                    request(daemon, "DELETE", "/v1/sandboxes/" + sandbox_id)
            daemon.require_empty()
            result["remaining_owned_containers"] = daemon.owned()
            _, metrics_body = daemon.request("/metrics")
            metric_lines = metrics_body.splitlines()
            for name in (
                "execlet_journal_lock_wait_seconds",
                "execlet_journal_sync_seconds",
                "execlet_reap_seconds",
                "execlet_reaper_pass_seconds",
                "execlet_reaper_schedule_delay_seconds",
            ):
                counts = [
                    int(line.rsplit(" ", 1)[1])
                    for line in metric_lines
                    if line.split("{", 1)[0].split(" ", 1)[0] == name + "_count"
                ]
                assert sum(counts) > 0, name
            assert not any("{," in line for line in metric_lines)
            assert "execlet_active_streams 0" in metric_lines, metric_lines
            result["bounded_operational_metrics"] = [
                "execlet_journal_lock_wait_seconds",
                "execlet_journal_sync_seconds",
                "execlet_reap_seconds",
                "execlet_reaper_pass_seconds",
                "execlet_reaper_schedule_delay_seconds",
                "execlet_active_streams",
            ]


if __name__ == "__main__":
    main()
