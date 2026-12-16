"""Exercise both output retention policies and permanent deletion across daemon restarts."""

import argparse
import json
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
OUT = ROOT / "artifacts/output-retention"
LIMIT = 1 << 20


def main():
    global OUT
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, default=OUT)
    parser.add_argument("--server", type=Path, default=ROOT / "bin/execletd")
    args = parser.parse_args()
    OUT = args.out
    OUT.mkdir(parents=True, exist_ok=True)
    owner = "output-e2e-" + uuid.uuid4().hex
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        addr = f"127.0.0.1:{sock.getsockname()[1]}"
    with tempfile.TemporaryDirectory() as tmp, (OUT / "daemon.log").open("w") as log:

        def request(method, path, value=None, raw=False, headers=None):
            body = json.dumps(value).encode() if value is not None else None
            req = urllib.request.Request(
                "http://" + addr + path,
                data=body,
                method=method,
                headers=headers or {"Content-Type": "application/json"},
            )
            with urllib.request.urlopen(req, timeout=20) as resp:
                return resp.read().decode() if raw else json.load(resp)

        def start():
            daemon = subprocess.Popen(
                [
                    args.server.resolve(),
                    "-addr",
                    addr,
                    "-owner",
                    owner,
                    "-state-dir",
                    tmp,
                ],
                stdout=log,
                stderr=log,
            )
            for _ in range(100):
                if daemon.poll() is not None:
                    raise RuntimeError("daemon stopped, see daemon.log")
                try:
                    request("GET", "/readyz")
                    return daemon
                except OSError:
                    time.sleep(0.05)
            daemon.terminate()
            daemon.wait()
            raise TimeoutError("execletd startup")

        def stop(daemon):
            daemon.terminate()
            daemon.wait(timeout=30)

        daemon = start()
        try:
            sb = request(
                "POST",
                "/v1/sandboxes",
                {"image": "python:3.12-alpine", "network": "none"},
            )
            base = "/v1/sandboxes/" + sb["id"]

            def complete(req):
                first = request("POST", base + "/executions", req)
                path = base + "/executions/" + first["id"]
                for _ in range(200):
                    result = request("GET", path)
                    if result["state"] == "completed":
                        return path, result
                    time.sleep(0.05)
                raise TimeoutError(path)

            def diagnostic_command(bulk, final, message):
                return ["python3", "-c",
                        f"import sys; sys.{bulk}.write('BEGIN'+'x'*(2**20+200_000)+'END'); "
                        f"sys.{bulk}.flush(); sys.{final}.write({message!r})"]

            cmd = diagnostic_command("stdout", "stderr", "FINAL ERROR")
            _, prefix = complete({"command": cmd})
            assert (
                prefix["output_truncated"]
                and prefix["stdout"].startswith("BEGIN")
                and not prefix["stdout"].endswith("END")
            )
            payload = {
                "command": cmd,
                "output_tail": True,
                "idempotency_key": "keep-tail",
            }
            managed_path, managed = complete(
                {"command": cmd, "output_tail": True, "timeout_ms": 60000}
            )
            assert (
                managed["stdout"].endswith("END")
                and managed["stderr"] == "FINAL ERROR"
                and managed["output_truncated"]
            )
            assert managed["stdout_offset"] + len(managed["stdout"]) == LIMIT + 200_008
            assert len(managed["stdout"] + managed["stderr"]) <= LIMIT
            _, burst = complete({"command": ["python3", "-c",
                "import os; os.write(1,b'x'*(5<<20)); os.write(2,b'y'*(3<<20))"],
                "output_tail": True, "timeout_ms": 60000})
            for stream, size in (("stdout", 5 << 20), ("stderr", 3 << 20)):
                assert burst.get(stream + "_offset", 0) + len(burst[stream]) == size, stream
            assert not burst["stdout"] and 0 < len(burst["stderr"]) <= LIMIT
            path, tail = complete(payload)
            _, reverse = complete({"command": diagnostic_command("stderr", "stdout", "FINAL OUTPUT"),
                                   "output_tail": True})
            source = "BEGIN" + "x" * (LIMIT + 200_000) + "END"
            for result, bulk, final, message in ((tail, "stdout", "stderr", "FINAL ERROR"),
                                                  (reverse, "stderr", "stdout", "FINAL OUTPUT")):
                assert result["exit_code"] == 0 and result["output_truncated"]
                offset = result[bulk + "_offset"]
                assert 0 < offset <= len(source) - 3 and result[bulk] == source[offset:], bulk
                assert result[final] == message and result.get(final + "_offset", 0) == 0, f"true {final} tail lost"
                assert len((result[bulk] + result[final]).encode()) <= LIMIT

            def replay(execution_path, snapshot):
                events = request("GET", execution_path + "/events", raw=True)
                parsed = [
                    block.splitlines()
                    for block in events.split("\n\n")
                    if block.startswith("id: ")
                ]
                ids = [int(block[0][4:]) for block in parsed]
                assert (
                    ids == sorted(set(ids))
                    and parsed[-1][1] == "event: complete"
                    and parsed[0][1] == "event: truncated"
                ), ids[:4]
                assert json.loads(parsed[-1][2][6:]) == snapshot, "complete and GET disagree"
                assert ids == list(range(ids[0], ids[-1] + 1))
                for stream in ("stdout", "stderr"):
                    output = "".join(
                        json.loads(b[2][6:])["data"]
                        for b in parsed
                        if b[1] == "event: " + stream
                    )
                    assert output == snapshot[stream]
                mid = len(ids) // 2
                resumed = request("GET", execution_path + "/events", raw=True,
                                  headers={"Last-Event-ID": str(ids[mid])})
                assert [int(line[4:]) for line in resumed.splitlines()
                        if line.startswith("id: ")] == ids[mid + 1:]
                return ids

            utf_path, unicode_tail = complete({
                "command": ["python3", "-c",
                            "import sys; sys.stdout.write('界🌍' * 200000); sys.stdout.flush(); "
                            "sys.stderr.write('末尾✓')"],
                "output_tail": True,
            })
            suffix = unicode_tail["stdout"].encode()
            assert unicode_tail["stderr"] == "末尾✓"
            assert suffix == ("界🌍" * 200000).encode()[unicode_tail["stdout_offset"]:]
            assert 0 < len(suffix) <= LIMIT - len("末尾✓".encode())
            unicode_ids = replay(utf_path, unicode_tail)
            ids = replay(path, tail)
            managed_ids = replay(managed_path, managed)
            stop(daemon)
            daemon = start()
            assert (
                request("GET", path) == tail
                and request("GET", managed_path) == managed
                and request("GET", utf_path) == unicode_tail
                and replay(utf_path, unicode_tail) == unicode_ids
                and replay(path, tail) == ids
                and replay(managed_path, managed) == managed_ids
            )
            assert request("POST", base + "/executions", payload)["id"] == tail["id"]
            try:
                request("POST", base + "/executions", {**payload, "output_tail": False})
                raise AssertionError("retention mode ignored in idempotency")
            except urllib.error.HTTPError as err:
                assert (
                    err.code == 409 and json.load(err)["code"] == "idempotency_conflict"
                )
            request("POST", base + "/executions", {"command": ["sleep", "30"]})
            assert request("DELETE", base + "?purge=true")["state"] == "killed"
            assert "execlet_retained_output_bytes 0" in request("GET", "/metrics", raw=True).splitlines()
            stop(daemon)
            daemon = start()
            assert all(
                x["id"] != sb["id"]
                for x in request("GET", "/v1/sandboxes")["sandboxes"]
            )
            assert not list(Path(tmp).glob(sb["id"] + "*.json"))
            assert "execlet_retained_output_bytes 0" in request("GET", "/metrics", raw=True).splitlines()
            report = dict(
                utf8_tail_offset=unicode_tail["stdout_offset"],
                complete_matches_get=True,
                prefix_bytes=len(prefix["stdout"]),
                tail_bytes=len(tail["stdout"] + tail["stderr"]),
                stderr=tail["stderr"],
                reverse_stdout=reverse["stdout"],
                suffix=tail["stdout"][-3:],
                first_event_id=ids[0],
                last_event_id=ids[-1],
                managed_tail_after_restart=True,
                identical_replay_after_restart=True,
                purged_after_restart=True,
            )
            (OUT / "acceptance.json").write_text(json.dumps(report, indent=2) + "\n")
        finally:
            if daemon.poll() is None:
                stop(daemon)
            ids = subprocess.check_output(
                [
                    "docker",
                    "ps",
                    "-aq",
                    "--filter",
                    "label=execlet.owner=" + owner,
                ],
                text=True,
            ).split()
            if ids:
                subprocess.run(
                    ["docker", "rm", "-f", *ids], check=True, stdout=subprocess.DEVNULL
                )


if __name__ == "__main__":
    main()
