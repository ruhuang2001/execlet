"""Check SSE write deadlines with real Docker, HTTP clients and PTYs.

Failure scenarios:
* A client that stops reading holds an event or terminal stream slot forever.
* A failed stream write cancels the remote execution or terminal process.
* A write timeout remains armed while a healthy stream waits for its next event.
* Reconnecting a terminal stream repeats or skips bytes after a client disconnect.
* Server shutdown leaves an idle terminal stream and its goroutines running.
"""

import argparse
import base64
import json
import socket
import time
from http.client import HTTPConnection
from pathlib import Path

from host_harness import Daemon, report, request, wait_for


def open_sse(daemon, path, *, offset=None, receive_window=None, expected=200):
    conn = HTTPConnection("127.0.0.1", daemon.port, timeout=15)
    if receive_window is not None:
        conn.sock = socket.socket()
        conn.sock.settimeout(15)
        conn.sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, receive_window)
        conn.sock.connect((conn.host, conn.port))
    headers = {"Authorization": "Bearer " + daemon.api_key}
    if offset is not None:
        headers["Last-Event-ID"] = str(offset)
    conn.request("GET", path, headers=headers)
    response = conn.getresponse()
    if response.status != expected:
        payload = response.read()
        conn.close()
        assert response.status == expected, (path, response.status, payload)
    return conn, response


def next_terminal_event(conn, response, deadline):
    fields = {}
    while (remaining := deadline - time.monotonic()) > 0:
        conn.sock.settimeout(remaining)
        line = response.readline()
        if not line:
            break
        line = line.decode().rstrip("\r\n")
        if line:
            name, separator, value = line.partition(": ")
            fields[name] = value if separator else ""
            if name == "data" and fields.get("event") == "stdout":
                payload = json.loads(value)
                return int(fields["id"]), base64.b64decode(payload["data"]), payload["truncated"]
            if name == "event" and value == "closed":
                return None, b"", False
        else:
            fields = {}
    return None, b"", False


def read_marker(conn, response, marker, timeout=15):
    deadline = time.monotonic() + timeout
    received = b""
    while marker not in received:
        offset, chunk, truncated = next_terminal_event(conn, response, deadline)
        assert offset is not None, (marker, received)
        assert not truncated, "terminal stream encountered a gap"
        received += chunk
    return offset, received


def wait_execution(daemon, path, timeout=10):
    return wait_for(daemon, path, lambda value: value["state"] == "completed", timeout=timeout)


def wait_for_streams(daemon, count):
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        status, text = daemon.request("/metrics")
        if status == 200 and f"execlet_active_streams {count}" in text.splitlines():
            return
        time.sleep(0.05)
    raise AssertionError(f"stream count did not settle at {count}")


def request_log(work, request_id):
    log_path = work / "daemon-0.log"
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if log_path.exists():
            for line in log_path.read_text().splitlines():
                entry = json.loads(line)
                if entry.get("request_id") == request_id and entry.get("msg") == "http request":
                    return entry
        time.sleep(0.05)
    raise AssertionError("timed-out SSE request did not finish")


def saturate_stream_slots(daemon, path):
    connections = []
    try:
        for index in range(32):
            conn, response = open_sse(daemon, path)
            assert response.status == 200, index
            connections.append((conn, response))
        wait_for_streams(daemon, 32)
        status_conn, status_response = open_sse(daemon, path, expected=429)
        status_response.close()
        status_conn.close()
    finally:
        for conn, response in connections:
            response.close()
            conn.close()
    wait_for_streams(daemon, 0)
    return len(connections)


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
        daemon.args.extend(["-sse-write-timeout", "300ms"])
        with daemon.running():
            sandbox = request(
                daemon,
                "POST",
                "/v1/sandboxes",
                {
                    "image": args.image,
                    "network": "none",
                    "memory_mb": 64,
                    "pids_limit": 64,
                    "timeout_seconds": 120,
                    "max_concurrent_executions": 8,
                },
                expected=201,
            )
            sid = sandbox["id"]
            base = "/v1/sandboxes/" + sid

            execution = request(
                daemon,
                "POST",
                base + "/executions",
                {
                    "command": [
                        "sh",
                        "-ec",
                        "sleep 0.3; head -c 16777216 /dev/zero | tr '\\000' x; sleep 8; touch /tmp/event-finished",
                    ],
                    "output_tail": True,
                },
                expected=201,
            )
            event_path = base + "/executions/" + execution["id"] + "/events"
            slow_conn, slow_response = open_sse(daemon, event_path, receive_window=4096)
            request_id = slow_response.getheader("X-Request-ID")
            stream_log = request_log(work, request_id)
            wait_for_streams(daemon, 0)
            running = request(daemon, "GET", base + "/executions/" + execution["id"])
            assert running["state"] == "running", running

            idle_execution = request(
                daemon,
                "POST",
                base + "/executions",
                {
                    "command": ["sleep", "120"],
                },
                expected=201,
            )
            idle_path = base + "/executions/" + idle_execution["id"] + "/events"
            accepted = saturate_stream_slots(daemon, idle_path)
            assert stream_log["duration_ms"] < 5000, stream_log
            slow_response.close()
            slow_conn.close()
            finished = wait_execution(daemon, base + "/executions/" + execution["id"])
            assert finished["exit_code"] == 0, finished
            probe = request(
                daemon,
                "POST",
                base + "/executions",
                {
                    "command": ["test", "-f", "/tmp/event-finished"],
                },
                expected=201,
            )
            assert wait_execution(daemon, base + "/executions/" + probe["id"])["exit_code"] == 0

            assert accepted == 32
            result["execution_write_timeout_released_stream_slot"] = {
                "accepted_idle_streams_after_blocked_writer": accepted,
                "remote_execution_exit_code": finished["exit_code"],
                "write_duration_ms": stream_log["duration_ms"],
            }

            noisy_terminal = request(
                daemon,
                "POST",
                base + "/terminals",
                {
                    "command": [
                        "sh",
                        "-ec",
                        "sleep 0.3; head -c 16777216 /dev/zero | tr '\\000' x; sleep 1; touch /tmp/terminal-finished; sleep 15",
                    ],
                },
                expected=201,
            )["terminal_id"]
            noisy_path = base + "/terminals/" + noisy_terminal + "/events"
            slow_conn, slow_response = open_sse(daemon, noisy_path, receive_window=4096)
            terminal_request_id = slow_response.getheader("X-Request-ID")
            terminal_log = request_log(work, terminal_request_id)
            wait_for_streams(daemon, 0)
            terminal_accepted = saturate_stream_slots(daemon, idle_path)
            assert terminal_log["duration_ms"] < 5000, terminal_log
            slow_response.close()
            slow_conn.close()
            result["terminal_write_timeout_released_stream_slot"] = {
                "accepted_idle_streams": terminal_accepted,
                "write_duration_ms": terminal_log["duration_ms"],
            }
            (container,) = daemon.owned(sid)
            daemon.docker(
                "exec",
                container,
                "sh",
                "-ec",
                "until test -e /tmp/terminal-finished; do sleep 0.1; done",
                timeout=8,
            )

            idle_shell = request(
                daemon,
                "POST",
                base + "/terminals",
                {
                    "command": ["/bin/sh"],
                },
                expected=201,
            )["terminal_id"]
            shell_path = base + "/terminals/" + idle_shell + "/events"
            idle_conn, idle_response = open_sse(daemon, shell_path)
            idle_conn.sock.settimeout(20)
            idle_started = time.monotonic()
            while True:
                line = idle_response.readline()
                assert line, "idle stream closed before its first heartbeat"
                if line.strip() == b": ping":
                    break
            idle_seconds = time.monotonic() - idle_started
            request(
                daemon,
                "POST",
                base + "/terminals/" + idle_shell + "/input",
                b"printf 'LONG_%s\\n' IDLE_OK\n",
                expected=204,
            )
            read_marker(idle_conn, idle_response, b"LONG_IDLE_OK", timeout=12)
            idle_response.close()
            idle_conn.close()
            result["idle_stream_remained_open"] = {
                "wait_seconds": round(idle_seconds, 3),
                "heartbeat_observed": True,
                "observed_marker": "LONG_IDLE_OK",
            }

            replay_terminal = request(
                daemon,
                "POST",
                base + "/terminals",
                {
                    "command": [
                        "sh",
                        "-ec",
                        "stty -echo; printf FIRST_CURSOR; read -r gate; printf SECOND_CURSOR; sleep 10",
                    ],
                },
                expected=201,
            )["terminal_id"]
            replay_path = base + "/terminals/" + replay_terminal + "/events"
            first_conn, first_response = open_sse(daemon, replay_path)
            offset, first = read_marker(first_conn, first_response, b"FIRST_CURSOR")
            assert first == b"FIRST_CURSOR" and offset == len(first), (offset, first)
            first_response.close()
            first_conn.close()
            request(daemon, "POST", base + "/terminals/" + replay_terminal + "/input", b"go\n", expected=204)
            replay_conn, replay_response = open_sse(daemon, replay_path, offset=offset)
            end, replayed = read_marker(replay_conn, replay_response, b"SECOND_CURSOR")
            assert replayed == b"SECOND_CURSOR" and end == offset + len(replayed), (end, replayed)
            replay_response.close()
            replay_conn.close()
            result["terminal_cursor_reconnected"] = {
                "resume_offset": offset,
                "replayed": "SECOND_CURSOR",
                "duplicated_first_marker": False,
            }

            wait_for_streams(daemon, 0)
            _, metrics_body = daemon.request("/metrics")
            metric_lines = metrics_body.splitlines()
            assert "execlet_active_streams 0" in metric_lines, metric_lines
            assert any(
                line.startswith("execlet_retained_output_bytes ")
                and int(line.rsplit(" ", 1)[1]) > 0
                for line in metric_lines
            ), metric_lines
            result["stream_and_retention_gauges"] = {
                "active_streams_after_disconnect": 0,
                "retained_output_bytes_reported": True,
            }

            idle_sandbox = request(
                daemon,
                "POST",
                "/v1/sandboxes",
                {
                    "image": args.image,
                    "network": "none",
                    "idle_timeout_seconds": 2,
                },
                expected=201,
            )
            other = "/v1/sandboxes/" + idle_sandbox["id"]
            shell = request(
                daemon,
                "POST",
                other + "/terminals",
                {"command": ["sh", "-ec", "sleep 0.3; head -c 16777216 /dev/zero; sleep 20"]},
                expected=201,
            )
            stalled, response = open_sse(
                daemon,
                other + "/terminals/" + shell["terminal_id"] + "/events",
                receive_window=4096,
            )
            request_log(work, response.getheader("X-Request-ID"))
            wait_for_streams(daemon, 0)
            deadline = time.monotonic() + 8
            while daemon.owned(idle_sandbox["id"]) and time.monotonic() < deadline:
                time.sleep(0.1)
            assert request(daemon, "GET", other)["kill_reason"] == "idle_timeout"
            result["idle_timeout_after_stalled_stream"] = True
            response.close()
            stalled.close()

            request(daemon, "DELETE", other + "?purge=true")
            request(daemon, "DELETE", base + "?purge=true")
            result["scenarios_cleaned_before_shutdown"] = 2

            shutdown_sandbox = request(
                daemon,
                "POST",
                "/v1/sandboxes",
                {
                    "image": args.image,
                    "network": "none",
                    "memory_mb": 64,
                    "pids_limit": 64,
                    "timeout_seconds": 120,
                },
                expected=201,
            )
            shutdown_base = "/v1/sandboxes/" + shutdown_sandbox["id"]
            shutdown_terminal = request(
                daemon,
                "POST",
                shutdown_base + "/terminals",
                {
                    "command": ["/bin/sh"],
                },
                expected=201,
            )["terminal_id"]
            shutdown_conn, shutdown_response = open_sse(
                daemon, shutdown_base + "/terminals/" + shutdown_terminal + "/events"
            )
            daemon.stop()
            shutdown_conn.sock.settimeout(5)
            shutdown_bytes = shutdown_response.read()
            assert shutdown_response.isclosed(), "idle stream survived server shutdown"
            shutdown_response.close()
            shutdown_conn.close()
            result["shutdown_closed_idle_stream"] = {"bytes_before_close": len(shutdown_bytes)}
            remaining = daemon.owned()
            assert not remaining, f"daemon left owned containers after shutdown: {remaining}"
            result["remaining_owned_containers"] = remaining


if __name__ == "__main__":
    main()
