#!/usr/bin/env python3
"""Signal a private daemon while its standby CREATE is held at the Engine socket."""
import argparse
import json
import socket
import sys
import tempfile
import time
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlsplit
from urllib.request import Request, urlopen

from host_harness import Daemon, checksum, report

sys.path.insert(0, str(Path(__file__).resolve().parent / "e2b-compatibility"))
from local import DockerFault


def until(check, timeout=5):
    end = time.monotonic() + timeout
    while not check():
        if time.monotonic() >= end:
            raise TimeoutError(check)
        time.sleep(.025)


def trial(work, binary, image, mode, row):
    stateless = mode == "stateless_scan"
    d = Daemon(binary, work, state_dir=None if stateless else work / "state")
    digest = d.image_id(image)
    spec = dict(image=digest, memory_mb=64, nano_cpus=500_000_000, pids_limit=128, network="none", runtime="runc")
    rules = dict(allowed_images=[digest], allowed_networks=["none"], allowed_runtimes=["runc"],
                 max_sandboxes=2, total_memory_mb=128, total_pids=256, total_nano_cpus=1_000_000_000)
    if mode == "early_disconnect":
        rules.update(max_sandboxes=3, total_memory_mb=192, total_pids=384, total_nano_cpus=1_500_000_000)
    if mode == "lost_replies":
        rules.update(max_sandboxes=1, total_memory_mb=64, total_pids=128, total_nano_cpus=500_000_000)
    count = 2 if mode == "batch_cleanup" else 1
    pool_rules = {**rules, "prewarm": [{**spec, "count": count}]}
    d.set_policy(pool_rules if stateless or mode in ("lost_replies", "after_restart", "batch_cleanup") else rules)
    proxy = DockerFault(work / "docker.sock", upstream=d.host)
    d.args += ["-docker", proxy.path]
    foreign = d.docker("create", "--label", "execlet.owner=" + d.owner + "-control", digest, "true")
    controls = [foreign]
    row.update(owner=d.owner, image=digest, foreign=foreign)
    try:
        policy = work / "policy.json"
        if mode == "lost_replies" or stateless:
            with proxy.lock:
                proxy.delay_create = proxy.drop_create = proxy.disconnect_create_first = True
                proxy.trace_lost_create_removal = not stateless
        d.start()

        def sandbox(path, method, payload=None):
            headers = {"Authorization": "Bearer " + d.api_key, "Content-Type": "application/json"}
            req = Request(d.domain + "/v1/sandboxes" + path, method=method, headers=headers,
                          data=None if payload is None else json.dumps(payload).encode())
            with urlopen(req, timeout=20) as response:
                return json.load(response)

        def expect_full():
            try:
                sandbox("", "POST", spec)
            except HTTPError as err:
                assert err.code == 429 and json.load(err)["code"] == "rate_limited"
            else:
                raise AssertionError("unconfirmed standby lost its reservation")

        def pool_ready():
            return f"execlet_prewarm_ready {count}" in d.request("/metrics")[1].splitlines()

        if mode == "batch_cleanup":
            until(pool_ready)
            original = d.owned()
            assert len(original) == count
            d.stop(crash=True)
            assert set(d.owned()) == set(original)
            d.start()
            until(pool_ready)
            lost, confirmed = d.owned()
            assert not set(original).intersection((lost, confirmed))
            with proxy.lock:
                proxy.lost_create_id = lost
                proxy.trace_lost_create_removal = True
            d.stop()
            attempts = proxy.removals()
            assert proxy.remove_responses == [204, 404], attempts
            assert sum(f"/containers/{confirmed}?" in r for r in attempts) == 1, attempts
            d.require_empty()
            assert d.docker("inspect", "-f", "{{.Id}}", foreign) == foreign
            row.update(reclaimed=original, confirmed=confirmed, retried=lost,
                       exact_id_delete_statuses=proxy.remove_responses, owner_empty_after_test=True)
            return

        if stateless:
            assert proxy.create_waiting.wait(5)
            d.stop(crash=True)
            policy.write_text(json.dumps(rules))
            d.start()
            sid = sandbox("", "POST", spec)["id"]
            live, = d.owned(sid)
            proxy.release_create.set()
            assert proxy.create_finished.wait(10) and proxy.lost_create_id
            late = proxy.lost_create_id
            with proxy.lock:
                offset = len(proxy.requests)

            def two_liveness_sweeps():
                with proxy.lock:
                    return sum(r.startswith("GET ") and "/containers/json?" in r and d.owner in r
                               for r in proxy.requests[offset:]) >= 2

            until(two_liveness_sweeps)
            assert set(d.owned()) == {live, late}
            assert d.docker("inspect", "-f", "{{.State.Status}}", late) == "created"
            assert sandbox("/" + sid, "GET")["state"] == "running"
            sandbox("/" + sid, "DELETE")
            d.stop()
            assert d.owned() == [late]
            d.start()
            d.require_empty()
            assert d.docker("inspect", "-f", "{{.ID}}", foreign) == foreign
            row.update(late_after_replacement_ready=late, delivered_control=live,
                       reclaimed_by_same_owner_restart=True, owner_empty_after_test=True)
            return

        if mode == "lost_replies":
            assert proxy.create_waiting.wait(5)
            until(lambda: d.gauges()["cleanup_pending"] == 1)
            expect_full()
            assert not d.owned()
            proxy.release_create.set()
            assert proxy.create_finished.wait(10) and proxy.lost_create_id
            until(pool_ready, timeout=15)
            with proxy.lock:
                row["exact_id_delete_statuses"] = list(proxy.remove_responses)
            assert row["exact_id_delete_statuses"] == [204, 404], row
            assert d.gauges()["cleanup_pending"] == 0
            replacement, = d.owned()
            sid = sandbox("", "POST", spec)["id"]
            assert d.owned(sid) == [replacement] and replacement != proxy.lost_create_id
            row.update(lost_create=proxy.lost_create_id, claimed_replacement=replacement)
            sandbox("/" + sid, "DELETE")
            d.stop()
            d.require_empty()
            row["owner_empty_after_test"] = True
            return

        if mode == "delayed_reply":
            with proxy.lock:
                proxy.reject_create = True
            try:
                sandbox("", "POST", spec)
            except HTTPError as err:
                assert err.code == 502, err.read()
            else:
                raise AssertionError("injected Docker create rejection was ignored")
            assert d.gauges()["cleanup_pending"] == 0
            assert not d.owned()
            admitted = [sandbox("", "POST", spec)["id"] for _ in range(2)]
            for sandbox_id in admitted:
                sandbox("/" + sandbox_id, "DELETE")
            row["ordinary_slots_after_rejection"] = len(admitted)
        if mode == "after_restart":
            until(pool_ready)
            original, = d.owned()
        sid = sandbox("", "POST", {**spec, "timeout_seconds": 0})["id"]
        live, = d.owned(sid)
        if mode == "after_restart":
            assert live == original
        row["live"] = live
        d.stop()
        policy.write_text(json.dumps(pool_rules))
        with proxy.lock:
            proxy.delay_create = True
            proxy.drop_create = mode != "delayed_reply"
            proxy.disconnect_create_first = mode == "early_disconnect"
            offset = len(proxy.requests)
        d.start()
        assert proxy.create_waiting.wait(5), "standby CREATE never reached the proxy"

        def inspect_seen():
            with proxy.lock:
                return any(r.startswith("GET ") and "/containers/execlet-sbx_" in r for r in proxy.requests[offset:])

        if mode == "early_disconnect":
            until(inspect_seen)
            time.sleep(3.25)
            with proxy.lock:
                creates = sum(r.startswith("POST ") and "/containers/create?" in r for r in proxy.requests[offset:])
            assert creates == 1 and d.owned() == [live], (creates, d.owned())
            spare = sandbox("", "POST", spec)["id"]
            sandbox("/" + spare, "DELETE")
            row.update(standby_create_requests=creates, spare_slot_admitted=spare)

        start = time.monotonic()
        d.process.terminate()

        def listener_closed():
            with socket.socket() as sock:
                return sock.connect_ex(("127.0.0.1", d.port)) != 0

        until(listener_closed)
        if mode in ("unavailable", "after_restart"):
            d.stop()
            assert (work / "daemon-1.log").read_text().count("prewarm cleanup deferred to recovery") == 1
            row["exit_seconds"] = round(time.monotonic() - start, 3)
            if mode == "after_restart":
                row["after_exit"] = d.owned()
                assert row["after_exit"] == [live]
                with proxy.lock:
                    create, = [r.split()[1] for r in proxy.requests[offset:] if "/containers/create?" in r]
                name, = parse_qs(urlsplit(create).query)["name"]
                impostor = d.docker("create", "--name", name, "--label", "execlet.id=" + name.removeprefix("execlet-"),
                                    "--label", "execlet.owner=" + d.owner + "-control", digest, "true")
                controls.append(impostor)
                policy.write_text(json.dumps(rules))
                d.start()
                expect_full()
                assert d.gauges()["cleanup_pending"] == 1 and d.owned() == [live]
                d.docker("rename", impostor, name + "-control")
                row.update(replacement_ready_before_create=True, conflicting_foreign=impostor)
        else:
            proxy.arm(True)
        proxy.release_create.set()
        assert proxy.create_finished.wait(10) and proxy.delayed_create_id
        standby = row["late_create"] = proxy.delayed_create_id

        def attempts():
            return [r for r in proxy.removals() if "/containers/" + standby + "?" in r]

        if mode == "after_restart":
            until(attempts, timeout=10)
            until(lambda: d.gauges()["cleanup_pending"] == 0 and not list((work / "state").glob("standby-*.json")))
        elif mode != "unavailable":
            until(attempts)
            proxy.arm(False)
            d.stop()
            assert len(attempts()) >= 2, attempts()
            if mode == "delayed_reply":
                with proxy.lock:
                    started = any(r.startswith("POST ") and f"/containers/{standby}/start" in r for r in proxy.requests)
                assert started, "execletd did not consume the real delayed 201"
                row["started_after_signal"] = True
        row.setdefault("exit_seconds", round(time.monotonic() - start, 3))
        row.setdefault("after_exit", d.owned())
        row["removals"] = attempts()
        assert row["exit_seconds"] < 20, row
        expected = [live, standby] if mode == "unavailable" else [live]
        assert set(row["after_exit"]) == set(expected), row
        for cid in controls:
            assert d.docker("inspect", "-f", "{{.ID}}", cid) == cid
        if mode != "after_restart":
            policy.write_text(json.dumps(rules))
            d.start()
        assert d.owned() == [live] and sandbox("/" + sid, "GET")["state"] == "running"
        sandbox("/" + sid, "DELETE")
        d.stop()
        d.require_empty()
        row["owner_empty_after_test"] = True
    finally:
        proxy.release_create.set()
        proxy.arm(False)
        if proxy.create_waiting.is_set():
            proxy.create_finished.wait(10)
        try:
            d.stop()
        finally:
            proxy.close()
            for cid in [*d.owned(), *controls]:
                d.docker("rm", "-f", cid)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server", type=Path, default=Path("bin/execletd"))
    parser.add_argument("--image", default="alpine:3.21")
    parser.add_argument("--out", type=Path, default=Path("artifacts/prewarm-shutdown"))
    args = parser.parse_args()
    if not __debug__:
        parser.error("this suite requires Python assertions")
    with report(args.out / "acceptance.json") as result, tempfile.TemporaryDirectory(prefix="standby-") as tmp:
        result.update(server_sha256=checksum(args.server), trials={})
        for mode in ("delayed_reply", "early_disconnect", "unavailable", "lost_replies", "after_restart", "stateless_scan", "batch_cleanup"):
            work = Path(tmp) / mode
            work.mkdir()
            result["trials"][mode] = row = {}
            trial(work, args.server, args.image, mode, row)


if __name__ == "__main__":
    main()
