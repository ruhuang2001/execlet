"""Real Docker recovery acceptance.

Failure scenarios:
* A daemon SIGKILL loses previously delivered output or reassigns its SSE IDs.
* Output generated during two outages disappears, repeats, or changes streams.
* Retrying a start executes the command twice or resumes a different process.
* A process that exits while the host daemon is down loses its real exit status.
* Restart resets an execution deadline, or a recovered job ignores cancellation.
* SIGKILL between TERM and KILL strands a job that catches TERM.
* Loss of the exact container produces a successful result or replays a command.
* Recovery leaks containers after the recovered sandbox is removed.
"""

import argparse
import base64
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import re
import tempfile
import time
from http.client import HTTPConnection
from pathlib import Path

from host_harness import Daemon, checksum, report


WORKLOAD = """
import os, secrets, sys, time
from pathlib import Path

with open('/tmp/recovery-invocations', 'a') as counter:
    print(os.getpid(), file=counter)
assert sys.stdin.read() == "native stdin with EOF"
witness = secrets.token_hex(16)
for phase in ('before', 'offline-1', 'online', 'offline-2'):
    if phase != 'before':
        while not Path('/tmp/go-' + phase).exists():
            time.sleep(.025)
    for output in (sys.stdout, sys.stderr):
        print(phase, witness, output.name, file=output, flush=True)
    Path('/tmp/done-' + phase).touch()
sys.exit(17)
"""


def request(daemon, method, path, body=None, *, expected=None):
    conn = HTTPConnection("127.0.0.1", daemon.port, timeout=12)
    try:
        conn.request(method, path, None if body is None else json.dumps(body), {
            "Authorization": "Bearer " + daemon.api_key, "Content-Type": "application/json"})
        response = conn.getresponse()
        data = response.read()
        ok = 200 <= response.status < 300 if expected is None else response.status == expected
        assert ok, (method, path, response.status, data)
        return json.loads(data) if data else None
    finally:
        conn.close()


def events(daemon, path, *, after=0, until=None):
    headers = {"Authorization": "Bearer " + daemon.api_key, "Last-Event-ID": str(after)}
    conn = HTTPConnection("127.0.0.1", daemon.port, timeout=15)
    result = []
    try:
        conn.request("GET", path + "/events", headers=headers)
        response = conn.getresponse()
        assert response.status == 200, (path, response.status, response.read())
        fields = {}
        while line := response.readline():
            line = line.decode().rstrip("\r\n")
            if line:
                name, _, value = line.partition(": ")
                fields[name] = value
            elif "id" in fields:
                result.append({"id": int(fields["id"]), "type": fields["event"],
                               "data": json.loads(fields["data"])})
                fields = {}
                if until and until(result):
                    break
        if until:
            assert until(result), result
        return result
    finally:
        conn.close()


def snapshot(daemon, path, predicate):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        value = request(daemon, "GET", path)
        if predicate(value):
            return value
        time.sleep(.05)
    raise AssertionError((path, value))


def sandbox(daemon, image, **options):
    result = request(daemon, "POST", "/v1/sandboxes", {"image": image, "network": "none", **options})
    container, = daemon.owned(result["id"])
    return "/v1/sandboxes/" + result["id"], container


def legacy_lost_slot(daemon, image, state, *, recoverable):
    base, container = sandbox(daemon, image)
    assert request(daemon, "GET", base)["max_concurrent_executions"] == 1
    payload = {"command": ["sh", "-c", "echo $$ > /tmp/slot-pid; exec sleep 120"], "idempotency_key": "old-key"}
    if not recoverable:
        payload["timeout_ms"] = 120000
    path = start(daemon, base, payload)
    daemon.stop(crash=True)
    pid = daemon.docker("exec", container, "sh", "-ec",
                        'until test -s /tmp/slot-pid; do sleep .02; done; '
                        'read pid < /tmp/slot-pid; test -d "/proc/$pid"; echo "$pid"')
    record = state / (base.rsplit("/", 1)[-1] + "-" + path.rsplit("/", 1)[-1] + ".json")
    saved = json.loads(record.read_bytes())
    terminal = saved["execution"]
    assert bool(saved.get("recovery_token")) == recoverable and terminal["state"] == "running" and pid.isdigit()
    terminal.update(state="completed", termination_reason="unknown", finished_at=terminal["started_at"],
                    output_truncated=True, exit_code=None)
    saved["events"] = [{"ID": 1, "Type": "truncated", "LimitBytes": 1 << 20},
                       {"ID": 2, "Type": "complete", "Execution": terminal}]
    record.write_text(json.dumps(saved))
    record.with_suffix(".events").unlink()
    daemon.start()
    reply = request(daemon, "POST", base + "/executions", {"command": ["true"], "idempotency_key": "new-key"},
                    expected=409)
    assert reply["code"] == "invalid_state", reply
    assert request(daemon, "GET", base)["state"] == "killed" and not daemon.owned(terminal["sandbox_id"])
    after = request(daemon, "GET", path)
    assert after["id"] == terminal["id"] and after["termination_reason"] == "unknown" and after["exit_code"] is None
    return {"execution_id": after["id"], "live_guest_pid_before_restart": int(pid), "new_key_status": 409}


def start(daemon, base, payload):
    result = request(daemon, "POST", base + "/executions", payload)
    return base + "/executions/" + result["id"]


def lifetime_recovery(daemon, image, state, mode):
    policy = "kill" if mode == "expired-kill" else "pause"
    base, container = sandbox(daemon, image, timeout_seconds=60, timeout_action=policy)
    source = """
import time
from pathlib import Path
print("recovery-started", flush=True)
while not Path("/tmp/recovery-finish").exists():
    time.sleep(.025)
print("recovery-finished", flush=True)
"""
    path = start(daemon, base, {"command": ["python3", "-u", "-c", source], "output_tail": True})
    before = snapshot(daemon, path, lambda value: value["stdout"] == "recovery-started\n")
    sandbox_id = before["sandbox_id"]
    manifest_path = state / (sandbox_id + ".json")
    if mode == "missing-deadline":
        request(daemon, "POST", base + "/pause")
        manifest = json.loads(manifest_path.read_bytes())
        manifest["sandbox"]["created_at"] = "2000-01-01T00:00:00Z"
        manifest["sandbox"]["expires_at"] = None
        manifest_path.write_text(json.dumps(manifest))
        request(daemon, "POST", base + "/resume")
    manifest = json.loads(manifest_path.read_bytes())
    if mode == "missing-deadline":
        manifest["sandbox"]["created_at"] = "2000-01-01T00:00:00Z"
        manifest["sandbox"]["expires_at"] = None
    else:
        manifest["sandbox"]["expires_at"] = "2000-01-01T00:00:00Z"
    manifest_path.write_text(json.dumps(manifest))
    daemon.stop(crash=True)
    daemon.start()

    recovered = request(daemon, "GET", base)
    execution = request(daemon, "GET", path)
    if mode == "expired-kill":
        assert recovered["state"] == "killed" and recovered["kill_reason"] == "timeout", recovered
        assert execution["state"] == "completed" and execution["termination_reason"] == "timeout", execution
        assert not daemon.owned(sandbox_id)
        return {"sandbox_state": recovered["state"], "kill_reason": recovered["kill_reason"],
                "execution_reason": execution["termination_reason"], "container_removed": True}

    expected_state = "paused" if mode == "expired-pause" else "running"
    assert recovered["state"] == expected_state and execution["state"] == "running", (recovered, execution)
    assert daemon.owned(sandbox_id) == [container]
    if expected_state == "paused":
        request(daemon, "POST", base + "/resume")
    daemon.docker("exec", container, "touch", "/tmp/recovery-finish")
    done = snapshot(daemon, path, lambda value: value["state"] == "completed")
    assert (done["stdout"], done["exit_code"], done["termination_reason"]) == (
        "recovery-started\nrecovery-finished\n", 0, "exited"), done
    request(daemon, "DELETE", base)
    return {"sandbox_state_after_recovery": recovered["state"], "execution_id": done["id"],
            "execution_reason": done["termination_reason"], "container_preserved": True}


def orphaned_execution_record(daemon, image, state):
    base, container = sandbox(daemon, image)
    path = start(daemon, base, {"command": ["sh", "-c", "printf 'finished\\n'"]})
    done = snapshot(daemon, path, lambda value: value["state"] == "completed")
    sandbox_id, execution_id = done["sandbox_id"], done["id"]
    daemon.stop(crash=True)
    manifest_path = state / (sandbox_id + ".json")
    manifest = json.loads(manifest_path.read_bytes())
    assert execution_id in manifest["executions"]
    manifest["executions"] = []
    manifest_path.write_text(json.dumps(manifest))
    daemon.start()
    request(daemon, "GET", path, expected=404)
    assert request(daemon, "GET", base)["state"] == "running"
    assert daemon.owned(sandbox_id) == [container]
    assert not (state / (sandbox_id + "-" + execution_id + ".json")).exists()
    assert not (state / (sandbox_id + "-" + execution_id + ".events")).exists()
    request(daemon, "DELETE", base)
    return {"execution_id": execution_id, "unreferenced_record_pruned": True,
            "sandbox_preserved": True}


def paused_terminal_recovery(daemon, image):
    base, container = sandbox(daemon, image)
    terminal_id = request(daemon, "POST", base + "/terminals", {"command": [
        "sh", "-ec", "stty -echo; printf TERMINAL_READY; IFS= read -r line; printf 'TERMINAL_ACK:%s\\n' \"$line\"; exec sleep 120",
    ]})["terminal_id"]
    terminal = base + "/terminals/" + terminal_id
    before = events(daemon, terminal, until=lambda rows: any(
        b"TERMINAL_READY" in base64.b64decode(row["data"]["data"]) for row in rows))
    ready = b"".join(base64.b64decode(row["data"]["data"]) for row in before)
    assert b"TERMINAL_READY" in ready, ready
    cursor = before[-1]["id"]

    assert request(daemon, "POST", base + "/pause")["state"] == "paused"
    daemon.stop(crash=True)
    daemon.start()
    recovered = request(daemon, "GET", base)
    assert recovered["state"] == "paused", recovered
    assert daemon.owned(recovered["id"]) == [container]
    assert request(daemon, "POST", base + "/resume")["state"] == "running"

    conn = HTTPConnection("127.0.0.1", daemon.port, timeout=10)
    try:
        conn.request("POST", terminal + "/input", b"restored\n", {
            "Authorization": "Bearer " + daemon.api_key, "Content-Type": "application/octet-stream"})
        response = conn.getresponse()
        body = response.read()
        assert response.status == 204, (response.status, body)
    finally:
        conn.close()
    after = events(daemon, terminal, after=cursor, until=lambda rows: any(
        b"TERMINAL_ACK:restored" in base64.b64decode(row["data"]["data"]) for row in rows))
    output_bytes = b"".join(base64.b64decode(row["data"]["data"]) for row in after)
    assert b"TERMINAL_ACK:restored\r\n" in output_bytes, output_bytes
    request(daemon, "DELETE", terminal)
    request(daemon, "DELETE", base)
    return {"terminal_id": terminal_id, "paused_state_recovered": True,
            "container_preserved": True, "terminal_input_after_resume": "restored",
            "terminal_output_after_resume": True}


def native_session(daemon, image, *, recoverable, deadline=0):
    base, container = sandbox(daemon, image)
    program = """
import os, subprocess, sys
from pathlib import Path
child = subprocess.Popen(['sh', '-c', 'until test -f /tmp/release; do sleep .05; done'],
                         stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
Path('/tmp/session').write_text(f'{os.getpid()} {child.pid}')
sys.exit(17)
"""
    path = start(daemon, base, {"command": ["python3", "-c", program], "timeout_seconds": deadline})
    daemon.docker("exec", container, "sh", "-ec",
                  'until test -s /tmp/session; do sleep .02; done; read leader child </tmp/session || :; '
                  'while test -r /proc/$leader/stat && ! grep -q ") Z " /proc/$leader/stat; do sleep .02; done; '
                  'test -d /proc/$child')
    if recoverable:
        assert request(daemon, "GET", path)["state"] == "running"
        blocked = request(daemon, "POST", base + "/executions", {"command": ["true"]}, expected=409)
        assert blocked["code"] == "busy", blocked
        if not deadline:
            daemon.docker("exec", container, "touch", "/tmp/release")
    done = snapshot(daemon, path, lambda v: v["state"] == "completed")
    assert (done["termination_reason"], done["exit_code"]) == ("timeout" if deadline else "exited", 17), done
    request(daemon, "DELETE", base)
    return {"held_slot_until_session_end": recoverable, "reason": done["termination_reason"], "exit_code": 17}


def rediscovered_pid(daemon, image, state):
    base, container = sandbox(daemon, image)
    path = start(daemon, base, {"command": ["sleep", "120"], "timeout_ms": 120000})
    before = request(daemon, "GET", path)
    pid = before["pid"]
    daemon.stop(crash=True)
    record = state / (before["sandbox_id"] + "-" + before["id"] + ".json")
    pending = json.loads(record.read_bytes())
    assert pending["execution"].pop("pid") == pid > 0
    record.write_text(json.dumps(pending))
    daemon.start()
    confirmed = request(daemon, "GET", base + "/commands/" + str(pid))["execution"]
    assert confirmed["id"] == before["id"] and confirmed["state"] == "running"
    daemon.stop(crash=True)
    daemon.docker("rm", "-f", container)
    daemon.start()
    lost = request(daemon, "GET", path)
    assert lost.get("pid") == pid and lost["termination_reason"] == "unknown" and lost["exit_code"] is None, lost
    return {"execution_id": lost["id"], "recovered_pid": pid, "after_second_crash": lost["termination_reason"]}


def output(records, stream):
    return "".join(r["data"]["data"] for r in records if r["type"] == stream)


def verify_replay(daemon, path, records):
    ids = [r["id"] for r in records]
    assert ids == list(range(1, len(records) + 1)), ids
    assert [r["type"] for r in records].count("complete") == 1 and records[-1]["type"] == "complete"
    for i, cursor in enumerate(ids):
        assert events(daemon, path, after=cursor) == records[i + 1:], cursor


def outage(daemon, image, evidence, state):
    base, container = sandbox(daemon, image)
    payload = {"command": ["python3", "-u", "-c", WORKLOAD], "idempotency_key": "witness",
               "stdin": "native stdin with EOF"}
    path = start(daemon, base, payload)
    prefix = events(daemon, path, until=lambda rows: all(
        "\n" in output(rows, stream) for stream in ("stdout", "stderr")))
    first = re.fullmatch(r"before ([0-9a-f]{32}) <stdout>\n", output(prefix, "stdout"))
    assert first, prefix
    witness = first[1]
    for phase in ("offline-1", "online", "offline-2"):
        offline = phase.startswith("offline")
        if offline:
            daemon.stop(crash=True)
        daemon.docker("exec", container, "touch", "/tmp/go-" + phase)
        daemon.docker("exec", container, "sh", "-ec",
                      'until test -f "/tmp/done-$1"; do sleep .05; done', "sh", phase)
        if phase == "offline-1":
            intent = state / (base.split("/")[-1] + "-" + path.split("/")[-1] + ".json")
            saved = json.loads(intent.read_bytes())
            saved["execution"].pop("pid", None)
            intent.write_text(json.dumps(saved))
        if phase == "offline-2":
            daemon.docker("exec", container, "sh", "-ec",
                          'read pid < /tmp/recovery-invocations; '
                          'while test -d "/proc/$pid"; do sleep .05; done')
        if offline:
            daemon.start()
        assert start(daemon, base, payload) == path
        if phase != "offline-2":
            observed = events(daemon, path, until=lambda rows: all(
                phase in output(rows, stream) for stream in ("stdout", "stderr")))
            assert observed[:len(prefix)] == prefix
            prefix = observed
    done = snapshot(daemon, path, lambda value: value["state"] == "completed")
    assert done["exit_code"] == 17 and done["termination_reason"] == "exited", done
    records = events(daemon, path)
    assert records[:len(prefix)] == prefix
    assert records[-1]["data"]["id"] == done["id"]
    for stream in ("stdout", "stderr"):
        expected = "".join(f"{phase} {witness} <{stream}>\n"
                           for phase in ("before", "offline-1", "online", "offline-2"))
        assert done[stream] == output(records, stream) == expected, (stream, done, records)
    pids = daemon.docker("exec", container, "cat", "/tmp/recovery-invocations").splitlines()
    assert len(pids) == 1 and pids[0].isdigit(), pids
    verify_replay(daemon, path, records)
    daemon.stop(crash=True)
    daemon.start()
    assert events(daemon, path) == records
    evidence["witness"] = {"execution_id": done["id"], "events": records, "exit_code": 17,
                           "invocations": len(pids), "guest_pid": int(pids[0]), "recovered_without_saved_pid": True}
    request(daemon, "DELETE", base)


def interrupted(daemon, image, case, state):
    base, container = sandbox(daemon, image)
    code = "import time; print('started'); time.sleep(90)"
    deadline = {"timeout_seconds": 120}
    if case in ("timeout", "managed-timeout"):
        code = """
import os, signal, sys, time
from pathlib import Path
def cleanup(*_):
    print("cleanup", flush=True)
    sys.exit(0)
signal.signal(signal.SIGTERM, cleanup)
Path("/tmp/deadline-pid").write_text(str(os.getpid()))
print("started", flush=True)
time.sleep(90)
"""
        deadline = {"timeout_seconds": 3} if case == "timeout" else {"timeout_ms": 3000}
    path = start(daemon, base, {"command": ["python3", "-u", "-c", code], **deadline})
    before = snapshot(daemon, path, lambda value: value["stdout"] == "started\n")
    daemon.stop(crash=True)
    if case == "managed-timeout":
        record = state / (before["sandbox_id"] + "-" + before["id"] + ".json")
        saved_pid = json.loads(record.read_bytes())["execution"]["pid"]
        assert saved_pid == before["pid"] > 0
    if case == "missing-container":
        daemon.docker("rm", "-f", container)
    elif case == "missing-guest":
        daemon.docker("exec", "-u", "0", container, "rm", "/run/execlet/agent.sock")
    elif case in ("timeout", "managed-timeout"):
        daemon.docker("exec", container, "sh", "-ec",
                      'pid=$(cat /tmp/deadline-pid); while test -d "/proc/$pid"; do sleep .05; done',
                      timeout=12)
    daemon.start()
    if case == "managed-timeout":
        attached = request(daemon, "GET", base + "/commands/" + str(saved_pid))["execution"]
        assert (attached["id"], attached["pid"]) == (before["id"], saved_pid)
    if case == "cancel":
        request(daemon, "POST", path + "/cancel")
    done = snapshot(daemon, path, lambda value: value["state"] == "completed")
    reason = {"timeout": "timeout", "managed-timeout": "timeout", "cancel": "canceled"}.get(case, "unknown")
    expected_output = "started\ncleanup\n" if case == "timeout" else "started\n"
    assert done["termination_reason"] == reason and done["stdout"] == expected_output, done
    if reason == "timeout":
        assert done["exit_code"] == (0 if case == "timeout" else 137), done
    if reason == "unknown":
        assert done["exit_code"] is None and done["output_truncated"], done
        assert request(daemon, "GET", base)["state"] == "killed"
    else:
        request(daemon, "DELETE", base)
    daemon.require_empty()
    return {"execution_id": done["id"], "termination_reason": reason, "exit_code": done["exit_code"],
            "stdout": done["stdout"]}


def cancel_during_outage(daemon, image):
    code = """
import os, signal, time
from pathlib import Path
signal.signal(signal.SIGTERM, lambda *_: Path('/tmp/term-received').touch())
print(os.getpid(), flush=True)
while True:
    time.sleep(1)
"""
    base, container = sandbox(daemon, image)
    path = start(daemon, base, {"command": ["python3", "-u", "-c", code], "timeout_seconds": 90})
    before = snapshot(daemon, path, lambda value: re.fullmatch(r"[0-9]+\n", value["stdout"]))
    pid = before["stdout"].strip()
    with ThreadPoolExecutor(max_workers=1) as pool:
        cancel = pool.submit(request, daemon, "POST", path + "/cancel")
        daemon.docker("exec", container, "sh", "-ec",
                      "until test -f /tmp/term-received; do sleep .02; done", timeout=10)
        daemon.stop(crash=True)
        try:
            cancel.result()
        except ConnectionError:
            pass
    daemon.docker("exec", container, "sh", "-ec",
                  'test -d "/proc/$1"; while test -d "/proc/$1"; do sleep .05; done',
                  "sh", pid, timeout=10)
    daemon.start()
    done = snapshot(daemon, path, lambda v: v["state"] == "completed")
    assert done["id"] == before["id"] and done["termination_reason"] == "canceled", done
    assert done["stdout"] == before["stdout"] and done["exit_code"] == 137, {
        "before": before,
        "done": done,
    }
    request(daemon, "DELETE", base)
    return {"execution_id": done["id"], "guest_pid": int(pid), "term_observed": True,
            "guest_pid_exited_while_daemon_down": True, "termination_reason": done["termination_reason"],
            "exit_code": done["exit_code"]}


def journal_tail(daemon, image, state):
    limit = 1 << 20
    source = """
import sys, time
from pathlib import Path
for index in range(384):
    sys.stdout.write(chr(65 + index % 26) * 16384)
    sys.stdout.flush()
    time.sleep(.01)
print('ready', flush=True)
while not Path('/tmp/finish-tail').exists():
    time.sleep(.02)
print('after-restart', file=sys.stderr, flush=True)
"""
    base, container = sandbox(daemon, image)
    path = start(daemon, base, {"command": ["python3", "-u", "-c", source],
                                "timeout_ms": 120000, "output_tail": True})
    before = snapshot(daemon, path, lambda v: v["stdout"].endswith("ready\n"))
    expected = "".join(chr(65 + i % 26) * 16384 for i in range(384)) + "ready\n"
    assert before["stdout"] == expected[before["stdout_offset"]:]
    assert 0 < len(before["stdout"]) <= limit and before["output_truncated"]
    ready = lambda rows: output(rows, "stdout").endswith("ready\n")
    prefix = events(daemon, path, until=ready)
    assert prefix[0]["type"] == "truncated" and prefix[0]["id"] > 1
    assert output(prefix, "stdout") == before["stdout"]
    cursor = prefix[-1]["id"]
    daemon.stop(crash=True)
    journal = state / (before["sandbox_id"] + "-" + before["id"] + ".events")
    committed = journal.read_bytes()
    checkpoint = json.loads(committed.split(b"\n", 1)[0])
    assert checkpoint["stdout_offset"] > 0 and len(committed) <= 4 * limit
    bad = b'{"after":0,"stream":"stderr","data":"WA=="}'
    with journal.open("ab") as f:
        f.write(bad + b"\n")
    try:
        daemon.start()
    except RuntimeError as err:
        assert "invalid live event cursor" in str(err), str(err)
    else:
        raise AssertionError("daemon accepted an out-of-order committed journal record")
    assert daemon.owned(before["sandbox_id"]) == [container]
    with journal.open("r+b") as f:
        f.truncate(len(committed))
        f.seek(0, 2)
        f.write(bad[:12])
    daemon.start()
    assert journal.read_bytes() == committed
    assert events(daemon, path, until=ready) == prefix
    daemon.docker("exec", container, "touch", "/tmp/finish-tail")
    suffix = events(daemon, path, after=cursor)
    assert [r["type"] for r in suffix] == ["stderr", "complete"]
    assert [r["id"] for r in suffix] == [cursor + 1, cursor + 2]
    assert output(suffix, "stderr") == "after-restart\n" and suffix[-1]["data"]["exit_code"] == 0
    done = request(daemon, "GET", path)
    assert done["stdout"] == expected[done["stdout_offset"]:]
    assert len(done["stdout"]) + len(done["stderr"]) <= limit and not journal.exists()
    request(daemon, "DELETE", base)
    return {"execution_id": done["id"], "producer_bytes": len(expected), "journal_bytes": len(committed),
            "checkpoint_stdout_offset": checkpoint["stdout_offset"], "before_cursor": cursor,
            "terminal_cursor": suffix[-1]["id"], "retained_stdout_sha256":
            hashlib.sha256(done["stdout"].encode()).hexdigest(), "torn_bytes_removed": 12,
            "committed_cursor_corruption_rejected": True}


def offline_tail(daemon, image):
    source = """
import sys, time
from pathlib import Path
print('before-outage', flush=True)
for phase, blocks in (('small', 0), ('stdout', 512), ('stderr', 384), ('finish', 0)):
    while not Path('/tmp/go-' + phase).exists():
        time.sleep(.025)
    if phase == 'small':
        sys.stderr.write('s' * 4096)
    elif blocks:
        data = ('界🐚' * (blocks * 585)) + '!'
        getattr(sys, phase).write(data)
    Path('/tmp/done-' + phase).touch()
sys.exit(17)
"""
    base, container = sandbox(daemon, image)
    path = start(daemon, base, {"command": ["python3", "-u", "-c", source], "output_tail": True})

    def offline(phase):
        daemon.stop(crash=True)
        daemon.docker("exec", container, "sh", "-ec",
                      'touch "/tmp/go-$1"; until test -f "/tmp/done-$1"; do sleep .025; done', "sh", phase)
        daemon.start()

    before = events(daemon, path, until=lambda rows: output(rows, "stdout").endswith("\n"))
    prefix = "before-outage\n"
    assert output(before, "stdout") == prefix
    offline("small")
    small = events(daemon, path, after=before[-1]["id"], until=lambda rows: len(output(rows, "stderr")) >= 4096)
    assert all(r["type"] == "stderr" for r in small) and output(small, "stderr") == "s" * 4096
    assert small[0]["id"] == before[-1]["id"] + 1 and not request(daemon, "GET", path)["output_truncated"]
    last_read = small[-1]["id"]
    totals = {"stdout": len(prefix), "stderr": 4096}
    windows = {}
    for stream, other, blocks in (("stdout", "stderr", 512), ("stderr", "stdout", 384)):
        cursor = last_read
        offline(stream)
        recovered = events(daemon, path, after=cursor, until=lambda rows:
                           rows[-1]["type"] == stream and rows[-1]["data"]["data"].endswith("!"))
        marker = recovered[0]
        assert (marker["type"], marker["id"]) == ("truncated", cursor + 1), (cursor, marker["type"], marker["id"])
        assert all(r["type"] == stream and r["id"] == cursor + i for i, r in enumerate(recovered[1:], 2))
        live = request(daemon, "GET", path)
        tail = output(recovered, stream)
        expected = ("界🐚" * (blocks * 585) + "!").encode()
        totals[stream] += len(expected)
        size = len(tail.encode())
        assert (1 << 20) - (32 << 10) <= size <= 1 << 20 and tail == live[stream] and expected.endswith(tail.encode())
        assert live[stream + "_offset"] == totals[stream] - size
        assert live["output_truncated"] and live[other] == "" and live[other + "_offset"] == totals[other]
        windows[stream] = {"before_cursor": cursor, "gap_id": marker["id"], "offline_bytes": len(expected),
                           "retained_bytes": size, "retained_sha256": hashlib.sha256(tail.encode()).hexdigest()}
        last_read = recovered[-1]["id"]

    offline("finish")
    done = snapshot(daemon, path, lambda value: value["state"] == "completed")
    full = events(daemon, path)
    assert full[:-1] == recovered and full[-1]["type"] == "complete" and full[-1]["data"] == done
    assert done["id"] == path.rsplit("/", 1)[-1] and done["exit_code"] == 17 and done["termination_reason"] == "exited"
    assert done["stderr"] == tail and done["stdout"] == "" and done["output_truncated"]
    daemon.stop(crash=True)
    daemon.start()
    assert events(daemon, path, after=cursor) == full and events(daemon, path, after=marker["id"]) == full[1:]
    request(daemon, "DELETE", base)
    return {"execution_id": done["id"], "no_gap_bytes": 4096, "windows": windows, "exit_code": done["exit_code"]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server", type=Path, default=Path("bin/execletd"))
    parser.add_argument("--image", default="python:3.12-alpine")
    parser.add_argument("--out", type=Path, default=Path("artifacts/recovery/acceptance.json"))
    args = parser.parse_args()
    if not __debug__:
        parser.error("assertions must be enabled")
    with report(args.out) as evidence, tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        daemon = Daemon(args.server, root, state_dir=root / "state")
        image = daemon.image_id(args.image)
        evidence.update({"image_id": image, "server_sha256": checksum(daemon.server),
                         "owner": daemon.owner})
        with daemon.running():
            evidence["legacy_managed_slot"] = legacy_lost_slot(daemon, image, root / "state", recoverable=False)
            evidence["ordinary_session"] = native_session(daemon, image, recoverable=False)
            daemon.stop()
            daemon.args.append("-recover-running")
            daemon.start()
            caps = request(daemon, "GET", "/v1/capabilities")["capabilities"]
            assert {"execution.durable-output.v1", "execution.guest-recovery.v1"} <= set(caps)
            evidence["capabilities"] = caps
            evidence["missing_pause_deadline"] = lifetime_recovery(daemon, image, root / "state", "missing-deadline")
            evidence["expired_pause_with_running_execution"] = lifetime_recovery(
                daemon, image, root / "state", "expired-pause")
            evidence["expired_kill_with_running_execution"] = lifetime_recovery(
                daemon, image, root / "state", "expired-kill")
            evidence["orphaned_execution_record"] = orphaned_execution_record(daemon, image, root / "state")
            evidence["paused_terminal_recovery"] = paused_terminal_recovery(daemon, image)
            evidence["recoverable_session"] = native_session(daemon, image, recoverable=True)
            evidence["session_deadline"] = native_session(daemon, image, recoverable=True, deadline=6)
            evidence["rediscovered_pid"] = rediscovered_pid(daemon, image, root / "state")
            evidence["legacy_lost_slot"] = legacy_lost_slot(daemon, image, root / "state", recoverable=True)
            outage(daemon, image, evidence, root / "state")
            evidence["journal_tail"] = journal_tail(daemon, image, root / "state")
            evidence["offline_tail"] = offline_tail(daemon, image)
            evidence["cancel_during_outage"] = cancel_during_outage(daemon, image)
            for case in ("timeout", "managed-timeout", "cancel", "missing-container", "missing-guest"):
                evidence[case] = interrupted(daemon, image, case, root / "state")
            daemon.require_empty()
        evidence["remaining_owned_containers"] = daemon.owned()
    print(args.out)


if __name__ == "__main__":
    main()
