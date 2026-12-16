"""Private real execletd plus fault proxies. Only run-owned resources are touched."""
from __future__ import annotations

import importlib.util
import http.client
import json
import os
from pathlib import Path
import secrets
import select
import socket
import socketserver
import subprocess
import sys
import threading
import time

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent


def _load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


class DockerFault:
    """Unix-socket proxy; can fail one container removal without touching others."""

    def __init__(self, path, *, upstream=None):
        self.path = str(path)
        self.lock = threading.Lock()
        self.fail_remove = False
        self.trace_lost_create_removal = False
        self.remove_responses = []
        self.hold_image_inspect = False
        self.image_inspect_waiting = threading.Event()
        self.release_image_inspect = threading.Event()
        self.hold_pause = False
        self.pause_waiting = threading.Event()
        self.release_pause = threading.Event()
        self.pause_then_fail = False
        self.reject_pause_id = None
        self.reject_create = False
        self.drop_create = False
        self.delay_create = False
        self.disconnect_create_first = False
        self.create_waiting = threading.Event()
        self.release_create = threading.Event()
        self.create_finished = threading.Event()
        self.lost_create_id = None
        self.delayed_create_id = None
        self.fail_exec = False
        self.fail_identity = False
        self.failed_identities = []
        self.failed_execs = []
        self.requests = []
        self.start_fault = None
        self.start_targets = {}
        self.start_faults = []
        self.release_start = threading.Event()
        upstream_path = upstream or os.environ.get('DOCKER_HOST') or subprocess.run(
            ['docker', 'context', 'inspect', '--format', '{{.Endpoints.docker.Host}}'],
            capture_output=True, text=True, check=True).stdout.strip()
        if not upstream_path.startswith('unix://'):
            raise RuntimeError('local guards require a unix Docker endpoint')
        self.upstream = upstream_path.removeprefix('unix://')
        outer = self

        class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
            daemon_threads = True

        class Handler(socketserver.BaseRequestHandler):
            def handle(self):
                data = b''
                self.request.settimeout(15)
                while b'\r\n\r\n' not in data:
                    part = self.request.recv(65536)
                    if not part:
                        return
                    data += part
                line = data.split(b'\r\n', 1)[0].decode('latin-1')
                path = line.split(' ')[1].partition('?')[0] if ' ' in line else ''
                head, body = data.split(b'\r\n\r\n', 1)
                if line.startswith('POST ') and path.endswith(('/exec', '/containers/create')):
                    length = next((int(h.split(b':', 1)[1]) for h in head.split(b'\r\n')
                                   if h.lower().startswith(b'content-length:')), 0)
                    while len(body) < length:
                        chunk = self.request.recv(min(65536, length - len(body)))
                        if not chunk:
                            return
                        body += chunk
                    data = head + b'\r\n\r\n' + body
                with outer.lock:
                    outer.requests.append(line)
                    hold_inspect = (outer.hold_image_inspect and line.startswith('GET ')
                                    and '/images/' in path and path.endswith('/json'))
                    hold_pause = (outer.hold_pause and line.startswith('POST ')
                                  and path.endswith('/pause'))
                    if hold_pause:
                        outer.hold_pause = False
                    pause_then_fail = (outer.pause_then_fail and line.startswith('POST ')
                                       and path.endswith('/pause'))
                    if pause_then_fail:
                        outer.pause_then_fail = False
                    trace_remove = (outer.trace_lost_create_removal and line.startswith('DELETE ')
                                    and path.split('/')[-1] == outer.lost_create_id)
                    create = line.startswith('POST ') and path.endswith('/containers/create')
                    drop_create = create and outer.drop_create
                    delay_create = create and outer.delay_create
                    reject_create = create and outer.reject_create
                    if delay_create:
                        outer.drop_create = outer.delay_create = False
                    if reject_create:
                        outer.reject_create = False
                    disconnect_first = delay_create and outer.disconnect_create_first
                    capture_start = False
                    if outer.start_fault and line.startswith('POST ') and path.endswith('/exec'):
                        command = json.loads(body).get('Cmd', [])
                        capture_start = any('RELIABILITY_READY' in arg for arg in command) or (
                            command[:3] == ['python3', '-I', '-c'] and command[4:5] == ['start'])
                    start_mode = outer.start_targets.get(path.split('/')[-2]) if '/exec/' in path and path.endswith('/start') else None
                    fail = outer.fail_remove and line.startswith('DELETE ') and '/containers/' in path
                    if outer.reject_pause_id and line.startswith('POST ') and path.endswith(f'/containers/{outer.reject_pause_id}/pause'):
                        outer.reject_pause_id = None
                        fail = True
                    if outer.fail_identity and line.startswith('POST ') and path.endswith('/exec'):
                        command = json.loads(body).get('Cmd', [])
                        if (len(command) == 2 and command[0] == 'cat'
                                and command[1].startswith('/run/execlet/')
                                and not command[1].endswith('.result')):
                            outer.failed_identities.append(line)
                            fail = True
                    if outer.fail_exec and line.startswith('POST ') and '/containers/' in path and path.endswith('/exec'):
                        outer.failed_execs.append(line)
                        fail = True
                if hold_inspect:
                    outer.image_inspect_waiting.set()
                    outer.release_image_inspect.wait(30)
                    return
                if hold_pause:
                    outer.pause_waiting.set()
                    if not outer.release_pause.wait(20):
                        return
                if delay_create:
                    if disconnect_first:
                        self.request.shutdown(socket.SHUT_RDWR)
                    outer.create_waiting.set()
                    if not outer.release_create.wait(45):
                        outer.create_finished.set()
                        return
                if fail or reject_create:
                    body = b'{"message":"injected Docker operation failure"}'
                    self.request.sendall(
                        b'HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nContent-Length: '
                        + str(len(body)).encode() + b'\r\nConnection: close\r\n\r\n' + body)
                    return
                with socket.socket(socket.AF_UNIX) as upstream:
                    upstream.connect(outer.upstream)
                    head, body = data.split(b'\r\n\r\n', 1)
                    length = None
                    for line in head.split(b'\r\n'):
                        name, _, value = line.partition(b':')
                        if name.strip().lower() == b'content-length':
                            length = int(value.strip())
                    upgrade = any(h.lower().startswith(b'upgrade:') for h in head.split(b'\r\n'))
                    if not upgrade:
                        head = b'\r\n'.join(x for x in head.split(b'\r\n') if not x.lower().startswith(b'connection:'))
                        head += b'\r\nConnection: close'
                    upstream.sendall(head + b'\r\n\r\n' + body)
                    if capture_start or drop_create or delay_create or trace_remove or pause_then_fail:
                        response = http.client.HTTPResponse(upstream)
                        response.begin()
                        payload = response.read()
                        if pause_then_fail:
                            body = b'{"message":"injected lost pause response"}'
                            status = response.status if response.status >= 400 else 500
                            reason = response.reason if response.status >= 400 else 'Injected Pause Error'
                            lines = ['HTTP/1.1 %d %s' % (status, reason),
                                     'Content-Type: application/json', 'Content-Length: %d' % len(body),
                                     'Connection: close', '', '']
                            self.request.sendall(bytes([13, 10]).join(x.encode() for x in lines) + body)
                            return
                        if trace_remove:
                            with outer.lock:
                                outer.remove_responses.append(response.status)
                            if response.status == 204:
                                return
                        if delay_create or drop_create:
                            if response.status == 201:
                                with outer.lock:
                                    cid = json.loads(payload)['Id']
                                    if delay_create:
                                        outer.delayed_create_id = cid
                                    if drop_create:
                                        outer.lost_create_id = cid
                                        outer.drop_create = False
                            outer.create_finished.set()
                            if drop_create and (response.status == 201 or delay_create):
                                return
                        if capture_start and response.status == 201:
                            with outer.lock:
                                outer.start_targets[json.loads(payload)['Id']] = outer.start_fault
                        lines = ['HTTP/1.1 %d %s' % (response.status, response.reason),
                                 'Content-Type: application/json', 'Content-Length: %d' % len(payload),
                                 'Connection: close', '', '']
                        self.request.sendall(bytes([13, 10]).join(x.encode() for x in lines) + payload)
                        return
                    if start_mode:
                        upstream.settimeout(10)
                        observed = b''
                        while b'RELIABILITY_READY' not in observed:
                            chunk = upstream.recv(65536)
                            if not chunk:
                                raise RuntimeError('start fault did not observe user command output')
                            observed += chunk
                            if len(observed) > 65536:
                                raise RuntimeError('start fault exceeded observation limit')
                        with outer.lock:
                            outer.start_faults.append(dict(mode=start_mode, exec_id=path.split('/')[-2], marker_seen=True))
                        if start_mode == 'stall':
                            outer.release_start.wait(12)
                        return
                    while True:
                        reads = [upstream, self.request] if upgrade or (length is not None and len(body) < length) else [upstream]
                        ready, _, _ = select.select(reads, [], [], 1)
                        if not ready:
                            continue
                        for peer in ready:
                            try:
                                chunk = peer.recv(65536)
                                if not chunk:
                                    return
                                if peer is self.request:
                                    if upgrade and outer.fail_exec and chunk.startswith(b'K'):
                                        with outer.lock:
                                            outer.failed_execs.append('guest signal denied on ' + path)
                                        return
                                    if not upgrade:
                                        body += chunk
                                (upstream if peer is self.request else self.request).sendall(chunk)
                            except (BrokenPipeError, ConnectionResetError):
                                return

        self.server = Server(self.path, Handler)
        threading.Thread(target=self.server.serve_forever, kwargs={'poll_interval': .05}, daemon=True).start()

    def arm(self, fail):
        with self.lock:
            self.fail_remove = fail

    def deny_exec(self, fail):
        with self.lock:
            self.fail_exec = fail

    def removals(self):
        with self.lock:
            return [r for r in self.requests if r.startswith('DELETE ') and '/containers/' in r]

    def close(self):
        self.release_start.set()
        self.release_create.set()
        self.release_image_inspect.set()
        self.release_pause.set()
        self.server.shutdown()
        self.server.server_close()
        Path(self.path).unlink(missing_ok=True)


class Local:
    """One private server per case, addressed by a run-unique owner label."""

    def __init__(self, out, owner, server, image):
        if not owner.startswith('e2b-contract-'):
            raise ValueError('refusing an owner label this runner did not mint')
        self.out, self.owner, self.server_path, self.image = Path(out), owner, server, image
        self.port = None
        self.api_key = secrets.token_hex(24)
        self.process = None
        self.faults = None
        self.docker = None

    @staticmethod
    def _free_port():
        with socket.socket() as s:
            s.bind(('127.0.0.1', 0))
            return s.getsockname()[1]

    @property
    def domain(self):
        return self.faults.domain if self.faults else f'http://127.0.0.1:{self.port}'

    def start(self):
        if self.docker is None:
            self.docker = DockerFault(self.out / 'docker.sock')
        logfile = self.out / 'execletd.log'
        for attempt in range(3):
            self.port = self._free_port()
            with logfile.open('w') as log:
                self.process = subprocess.Popen(
                    [self.server_path, '-addr', f'127.0.0.1:{self.port}', '-docker', self.docker.path,
                     '-owner', self.owner], env={**os.environ, 'SANDBOX_API_KEY': self.api_key},
                    stdout=log, stderr=log)
            for _ in range(150):
                if self.process.poll() is not None:
                    if attempt < 2 and 'address already in use' in logfile.read_text():
                        break
                    raise RuntimeError('execletd exited during startup; see execletd.log')
                conn = http.client.HTTPConnection('127.0.0.1', self.port, timeout=2)
                try:
                    conn.request('GET', '/v1/sandboxes', headers={'Authorization': 'Bearer ' + self.api_key})
                    if conn.getresponse().status == 200:
                        if self.faults is None:
                            self.faults = PROXY.FaultProxy(self.port, self.out / 'proxy.jsonl')
                        else:
                            self.faults.upstream_port = self.port
                        return
                except (OSError, http.client.HTTPException):
                    pass
                finally:
                    conn.close()
                time.sleep(.1)
            else:
                raise RuntimeError('execletd never became healthy')

    def environment(self, language):
        """Adapter connection configuration. Native names, no E2B cloud fallback."""
        key = 'apiKey' if language == 'typescript' else 'api_key'
        return {'SANDBOX_DOMAIN': self.domain, 'SANDBOX_API_KEY': self.api_key,
                'CONTRACT_OPTIONS': json.dumps({'endpoint': self.domain, key: self.api_key,
                                                'image': self.image})}

    def restart(self):
        self.process.terminate()
        self.process.wait(timeout=20)
        self.start()

    def close(self):
        if self.process and self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=20)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        if self.docker:
            self.docker.close()
        if self.faults:
            self.faults.close()


PROXY = _load('e2b_fault_proxy', ROOT / 'sandbox-python/e2e/proxy.py')
Fault = PROXY.Fault
