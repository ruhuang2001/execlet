"""Record actual Docker control frames and inject one selected transport failure."""

import argparse
import http.client
import http.server
import json
import os
import socket
import socketserver
import struct
import subprocess
import tempfile
import threading
import time
import uuid
from pathlib import Path


class DockerConnection(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("docker", timeout=20)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.path)


class Engine(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True

    def __init__(self, path, upstream):
        super().__init__(path, Handler)
        self.upstream = upstream
        self.fault = ""
        self.calls = []
        self.frames = []
        self.forgotten = set()


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def handle_one(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        path = self.path.partition("?")[0]
        self.server.calls.append((self.command, path))
        if self.headers.get("Upgrade", "").lower() == "tcp":
            self.upgrade(body)
            return
        c = DockerConnection(self.server.upstream)
        try:
            c.request(
                self.command,
                self.path,
                body,
                {
                    "Content-Type": self.headers.get(
                        "Content-Type", "application/json"
                    ),
                    "Connection": "close",
                },
            )
            reply = c.getresponse()
            data = reply.read()
            if (
                "/images/" in path
                and path.endswith("/json")
                and self.server.fault == "missing_arch"
                and reply.status == 200
            ):
                image = json.loads(data)
                image.pop("Architecture", None)
                data = json.dumps(image).encode()
            self.send_response(reply.status)
            self.send_header("Content-Length", str(len(data)))
            self.send_header(
                "Content-Type", reply.getheader("Content-Type", "application/json")
            )
            self.end_headers()
            self.wfile.write(data)
        finally:
            c.close()

    def upgrade(self, body):
        with socket.socket(socket.AF_UNIX) as upstream:
            upstream.connect(self.server.upstream)
            request = (
                f"{self.command} {self.path} HTTP/1.1\r\n"
                + "".join(f"{k}: {v}\r\n" for k, v in self.headers.items())
                + "\r\n"
            )
            upstream.sendall(request.encode() + body)
            with upstream.makefile("rb") as inbound:
                while True:
                    line = inbound.readline()
                    if not line:
                        return
                    self.wfile.write(line)
                    if line == b"\r\n":
                        break
                while True:
                    head = self.rfile.read(5)
                    if len(head) != 5:
                        return
                    n = int.from_bytes(head[1:], "big")
                    raw = self.rfile.read(n)
                    if len(raw) != n:
                        return
                    kind = chr(head[0])
                    req = json.loads(raw)
                    op = req.get("Op", "")
                    self.server.frames.append(
                        {
                            "kind": kind,
                            "op": op,
                            "id": req.get("ID", ""),
                            "request_bytes": n,
                        }
                    )
                    if kind == "D" and op == "cleanup" and self.server.fault == "drop_cleanup":
                        self.server.fault = ""
                        return
                    if kind == "C" and op == "forget" and self.server.fault == "drop_forget":
                        self.server.fault = ""
                        return
                    upstream.sendall(head + raw)
                    data = bytearray()
                    while len(data) < 5 or len(data) < 5 + int.from_bytes(
                        data[1:5], "big"
                    ):
                        frame = inbound.read(8)
                        if len(frame) != 8:
                            return
                        chunk = inbound.read(int.from_bytes(frame[4:], "big"))
                        if frame[0] == 1:
                            data.extend(chunk)
                    if (
                        kind == "C"
                        and op in ("start", "start-native")
                        and self.server.fault == "lost_start"
                    ):
                        self.server.fault = ""
                        return
                    if kind == "H" and self.server.fault == "lost_hello":
                        self.server.fault = ""
                        return
                    if kind == "H" and self.server.fault == "version":
                        data = data.replace(b'"Version":1', b'"Version":9')
                    if kind == "H" and self.server.fault == "old_guest":
                        hello = json.loads(data[5:])
                        del hello["NativeExec"]
                        payload = json.dumps(hello).encode()
                        data = data[:1] + struct.pack(">I", len(payload)) + payload
                    if kind == "C" and op == "forget" and json.loads(data[5:]).get("Done"):
                        self.server.forgotten.add(req["ID"])
                    if kind == "S" and self.server.fault == "oversize":
                        self.server.fault = ""
                        data = b"s" + struct.pack(">I", (1 << 20) + 1)
                    self.wfile.write(
                        b"\x01\x00\x00\x00" + struct.pack(">I", len(data)) + data
                    )

    do_GET = do_POST = do_PUT = do_DELETE = handle_one


def probe(binary, out, *, recoverable):
    out.mkdir(parents=True, exist_ok=True)
    owner = "guest-wire-" + uuid.uuid4().hex

    def docker(*args):
        return subprocess.check_output(["docker", *args], text=True).strip()

    upstream = os.environ.get("DOCKER_HOST") or docker(
        "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"
    )
    with tempfile.TemporaryDirectory(dir="/tmp") as d, socket.socket() as port_alloc:
        port_alloc.bind(("127.0.0.1", 0))
        port = port_alloc.getsockname()[1]
        port_alloc.close()
        socket_path = str(Path(d) / "docker.sock")
        with (
            Engine(socket_path, upstream.removeprefix("unix://")) as proxy,
            (out / "daemon.log").open("w") as log,
        ):
            threading.Thread(target=proxy.serve_forever, daemon=True).start()
            server = subprocess.Popen(
                [
                    str(binary.resolve()),
                    "-docker",
                    socket_path,
                    "-owner",
                    owner,
                    "-state-dir",
                    str(Path(d) / "state"),
                    *(["-recover-running"] if recoverable else []),
                    "-addr",
                    f"127.0.0.1:{port}",
                ],
                stdout=log,
                stderr=log,
            )

            def call(method, path, payload=None, expect=200):
                c = http.client.HTTPConnection("127.0.0.1", port, timeout=15)
                try:
                    c.request(
                        method,
                        path,
                        json.dumps(payload) if payload is not None else None,
                        {"Content-Type": "application/json"},
                    )
                    r = c.getresponse()
                    value = json.loads(r.read())
                    assert r.status == expect, (method, path, r.status, value)
                    return value
                finally:
                    c.close()

            report = {}

            def record(name, value):
                report[name] = value
                (out / "report.json").write_text(
                    json.dumps(report, indent=2) + "\n"
                )

            try:
                for _ in range(150):
                    try:
                        call("GET", "/readyz")
                        break
                    except OSError:
                        time.sleep(0.04)

                def create(**limits):
                    sb = call(
                        "POST",
                        "/v1/sandboxes",
                        {
                            "image": "python:3.12-alpine",
                            "network": "none",
                            "max_concurrent_executions": 2,
                            **limits,
                        },
                        201,
                    )
                    return sb, "/v1/sandboxes/" + sb["id"]

                for fault in ["missing_arch", "version"]:
                    proxy.fault = fault
                    sb, base = create()
                    assert sb["agent_mode"] == "unavailable" and not sb["protected"], sb
                    assert (
                        call("GET", base + "/files/stat?path=/bin/sh")["type"]
                        == "symlink"
                    )
                    if fault == "missing_arch":
                        cid = "execlet-" + sb["id"]
                        actual = docker(
                            "exec", cid, "sha256sum", "/.execlet/guest"
                        ).split()[0]
                        import platform
                        from hashlib import sha256

                        arch = {
                            "x86_64": "amd64",
                            "arm64": "arm64",
                            "aarch64": "arm64",
                        }[platform.machine()]
                        local = (
                            Path(__file__).resolve().parents[1]
                            / "internal/dockerbackend/guestbin"
                            / ("guest-linux-" + arch)
                        )
                        assert sha256(local.read_bytes()).hexdigest() == actual
                    record(fault, {"agent_mode": sb["agent_mode"], "legacy_stat": True})
                    call("DELETE", base)
                proxy.fault = ""
                if not recoverable:
                    sb, base = create()
                    assert sb["agent_mode"] == "guest"
                    cid = "execlet-" + sb["id"]
                    proxy.fault = "drop_cleanup"
                    ex = call("POST", base + "/executions", {"command": ["echo", "cleanup"]}, 201)
                    for _ in range(100):
                        ex = call("GET", base + "/executions/" + ex["id"])
                        if ex["state"] == "completed":
                            break
                        time.sleep(0.03)
                    assert not proxy.fault and ex["exit_code"] == 0 and ex["stdout"] == "cleanup\n", ex
                    pid_file, = [f["id"] for f in proxy.frames if f["op"] == "cleanup"]
                    assert pid_file and pid_file not in docker("exec", cid, "ls", "-A", "/run/execlet").splitlines()
                    assert call("GET", base + "/files/stat?path=/tmp")["type"] == "dir"
                    record("dropped_cleanup", {"removed": pid_file, "reconnected": True})
                    for fault in ("drop_forget", "old_guest", "low_memory"):
                        proxy.fault = "" if fault == "low_memory" else fault
                        if fault != "drop_forget":
                            call("DELETE", base)
                            sb, base = create(memory_mb=64) if fault == "low_memory" else create()
                            assert sb["agent_mode"] == "guest"
                        ex = call("POST", base + "/executions", {"command": ["echo", fault]}, 201)
                        eid = ex["id"]
                        for _ in range(100):
                            ex = call("GET", base + "/executions/" + eid)
                            if ex["state"] == "completed":
                                break
                            time.sleep(0.03)
                        assert ex["exit_code"] == 0 and ex["stdout"] == fault + "\n", ex
                        if fault == "drop_forget":
                            for _ in range(100):
                                if eid in proxy.forgotten:
                                    break
                                time.sleep(0.03)
                            assert not proxy.fault and eid in proxy.forgotten, eid
                        ops = [f["op"] for f in proxy.frames if f["id"] == eid]
                        if fault == "drop_forget":
                            assert ops.count("forget") == 2, ops
                        else:
                            assert "start-native" not in ops, ops
                        record(fault, {"result": ex, "ops": ops})
                    proxy.fault = ""
                    call("DELETE", base)
                sb, base = create()
                assert sb["agent_mode"] == "guest"
                sibling = call("POST", base + "/executions", {"timeout_ms": 120000, "command": ["sh", "-c",
                    "echo alive >/tmp/sibling; until test -f /tmp/finish; do sleep .05; done; exit 29"]}, 201)
                cid = "execlet-" + sb["id"]
                docker("exec", cid, "sh", "-ec", "until test -s /tmp/sibling; do sleep .05; done")
                if not recoverable:
                    rejected = call(
                        "POST",
                        base + "/executions",
                        {"command": ["python3", "-c", "x" * (160 << 10)]},
                        502,
                    )
                    assert rejected["code"] == "backend_error", rejected
                    current = call("GET", base)
                    sibling_after = call("GET", base + "/executions/" + sibling["id"])
                    container_running = bool(docker("ps", "-q", "--filter", "name=^" + cid + "$"))
                    assert current["state"] == "running", current
                    assert sibling_after["state"] == "running", sibling_after
                    assert container_running
                    assert "execution_id" not in rejected, rejected
                    record(
                        "native_start_rejected",
                        {
                            "argument_bytes": 160 << 10,
                            "response": rejected,
                            "sandbox_state": current["state"],
                            "surviving_execution": sibling_after["id"],
                            "container_running": container_running,
                        },
                    )
                request = {
                    "command": [
                        "sh",
                        "-c",
                        "echo once >>/tmp/run-once; cat /tmp/run-once",
                    ],
                    "timeout_ms": 3000,
                    "idempotency_key": "lost-start",
                }
                proxy.fault = "lost_hello"
                before = len(proxy.frames)
                rejected = call("POST", base + "/executions", request, 502)
                assert rejected["code"] == "backend_error" and "execution_id" not in rejected, rejected
                assert not any(e["op"] == "start" for e in proxy.frames[before:])
                assert call("GET", base)["state"] == "running"
                jobs = call("GET", base + "/executions")["executions"]
                assert [(v["id"], v["state"]) for v in jobs] == [(sibling["id"], "running")], jobs
                assert docker("exec", cid, "sh", "-ec", "test ! -e /tmp/run-once; cat /tmp/sibling") == "alive"
                record("failed_hello", {"response": rejected, "start_frames": 0, "surviving_execution": sibling["id"]})

                def lost_reply(op, payload, marker):
                    proxy.fault = "lost_start"
                    eid = call("POST", base + "/executions", payload, 201)["id"]
                    for _ in range(100):
                        ex = call("GET", base + "/executions/" + eid)
                        if ex["state"] == "completed":
                            break
                        time.sleep(0.03)
                    assert not proxy.fault and ex["exit_code"] == 0 and ex["stdout"] == "once\n", ex
                    assert call("POST", base + "/executions", payload)["id"] == eid
                    assert docker("exec", cid, "cat", marker) == "once"
                    events = [e for e in proxy.frames if e["id"] == eid]
                    assert [e["op"] for e in events if e["op"].startswith("start")] == [op], events
                    assert any(e["op"] == ("reattach" if recoverable else "read") for e in events), events
                    record(f"lost_{op}_reply", {"id": eid, "result": ex, "frames": events})

                lost_reply("start", request, "/tmp/run-once")
                if not recoverable:
                    lost_reply("start-native", {
                        "command": ["sh", "-c", "echo once >>/tmp/native; cat /tmp/native"],
                        "idempotency_key": "lost-native-start",
                    }, "/tmp/native")
                docker("exec", cid, "touch", "/tmp/finish")
                for _ in range(100):
                    other = call("GET", base + "/executions/" + sibling["id"])
                    if other["state"] == "completed":
                        break
                    time.sleep(.03)
                assert other["exit_code"] == 29 and other["termination_reason"] == "exited", other
                proxy.fault = "oversize"
                error = call("GET", base + "/files/stat?path=/tmp", expect=502)
                assert error["code"] == "backend_error"
                count = len([e for e in proxy.frames if e["kind"] == "H"])
                if not recoverable:
                    docker("pause", cid)
                    try:
                        rejected = call("POST", base + "/executions", {"command": ["true"]}, 409)
                        assert rejected["code"] == "invalid_state", rejected
                    finally:
                        docker("unpause", cid)
                assert call("GET", base + "/files/stat?path=/tmp")["type"] == "dir"
                assert sum(e["kind"] == "H" for e in proxy.frames) == count + 1
                record(
                    "oversize_frame",
                    {
                        "declared_bytes": (1 << 20) + 1,
                        "error": error,
                        "reconnect_verified_version": True,
                    },
                )
                creation = next(
                    i
                    for i, (_, p) in enumerate(proxy.calls)
                    if p.endswith("/containers/create")
                )
                assert any(
                    "/images/" in p and p.endswith("/json")
                    for _, p in proxy.calls[:creation]
                )
                call("DELETE", base)
                record("image_inspected_before_create", True)
            finally:
                server.terminate()
                server.wait(timeout=30)
                proxy.shutdown()
                assert not docker(
                    "ps", "-aq", "--filter", "label=execlet.owner=" + owner
                )
            record("cleanup", True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server", type=Path, default=Path("bin/execletd"))
    parser.add_argument("--out", type=Path, default=Path("artifacts/guest-transport"))
    args = parser.parse_args()
    probe(args.server, args.out, recoverable=False)
    probe(args.server, args.out / "recovery", recoverable=True)
