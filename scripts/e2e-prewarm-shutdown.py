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
    d = Daemon(binary, work, state_dir=work / "state")
    digest = d.image_id(image)
    spec = dict(image=digest, memory_mb=64, nano_cpus=500_000_000, pids_limit=128, network="none", runtime="runc")
    rules = dict(allowed_images=[digest], allowed_networks=["none"], allowed_runtimes=["runc"],
                 max_sandboxes=2, total_memory_mb=128, total_pids=256, total_nano_cpus=1_000_000_000)
    if mode == "early_disconnect":
        rules.update(max_sandboxes=3, total_memory_mb=192, total_pids=384, total_nano_cpus=1_500_000_000)
    d.set_policy(rules)
    proxy = DockerFault(work / "docker.sock", upstream=d.host)
    d.args += ["-docker", proxy.path]
    foreign = d.docker("create", "--label", "execlet.owner=" + d.owner + "-control", digest, "true")
    row.update(owner=d.owner, image=digest, foreign=foreign)
    try:
        d.start()

        def sandbox(path, method, payload=None):
            headers = {"Authorization": "Bearer " + d.api_key, "Content-Type": "application/json"}
            req = Request(d.domain + "/v1/sandboxes" + path, method=method, headers=headers,
                          data=None if payload is None else json.dumps(payload).encode())
            with urlopen(req, timeout=20) as response:
                return json.load(response)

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
        sid = sandbox("", "POST", {**spec, "timeout_seconds": 0})["id"]
        live, = d.owned(sid)
        row["live"] = live
        d.stop()
        policy = work / "policy.json"
        policy.write_text(json.dumps({**rules, "prewarm": [{**spec, "count": 1}]}))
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
            time.sleep(3.25)  # Allow the two-second retry backoff and the next pool tick.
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
        if mode == "unavailable":
            d.stop()
            assert (work / "daemon-1.log").read_text().count("prewarm cleanup deferred to recovery") == 1
        else:
            proxy.arm(True)
        proxy.release_create.set()
        assert proxy.create_finished.wait(10) and proxy.delayed_create_id
        standby = row["late_create"] = proxy.delayed_create_id

        def attempts():
            return [r for r in proxy.removals() if "/containers/" + standby + "?" in r]

        if mode != "unavailable":
            until(attempts)
            proxy.arm(False)
            d.stop()
            assert len(attempts()) >= 2, attempts()
            if mode == "delayed_reply":
                with proxy.lock:
                    started = any(r.startswith("POST ") and f"/containers/{standby}/start" in r for r in proxy.requests)
                assert started, "execletd did not consume the real delayed 201"
                row["started_after_signal"] = True
        row.update(exit_seconds=round(time.monotonic() - start, 3), after_exit=d.owned(), removals=attempts())
        assert row["exit_seconds"] < 20, row
        expected = [live, standby] if mode == "unavailable" else [live]
        assert set(row["after_exit"]) == set(expected), row
        assert d.docker("inspect", "-f", "{{.ID}}", foreign) == foreign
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
            for cid in [*d.owned(), foreign]:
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
        for mode in ("delayed_reply", "early_disconnect", "unavailable"):
            work = Path(tmp) / mode
            work.mkdir()
            result["trials"][mode] = row = {}
            trial(work, args.server, args.image, mode, row)


if __name__ == "__main__":
    main()
