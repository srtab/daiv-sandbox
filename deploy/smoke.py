"""Smoke check of the whole session path against a router or a lone sandboxd; stdlib only.

python -I smoke.py     (SMOKE_URL, SMOKE_API_KEY, SMOKE_BASE_IMAGE, SMOKE_EGRESS_HOST, SMOKE_TIMEOUT_SECONDS)

SMOKE_API_KEY, or the file /run/secrets/daiv_sandbox_api_key, is the key of the service at SMOKE_URL.
Without a router (GET /-/nodes/ is 404 and GET /-/node/ is 200) the nodes check is skipped.
"""

from __future__ import annotations

import base64
import contextlib
import hashlib
import http.client
import io
import json
import os
import shlex
import socket
import ssl
import sys
import tarfile
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
import zipfile
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from collections.abc import Callable, Mapping
    from typing import TextIO

SECRET_PATH = "/run/secrets/daiv_sandbox_api_key"  # noqa: S105
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
LEGACY_ID = "0" * 64
SMOKE_TEXT = "daiv-smoke"
# The router's own warm-up wait: one announce interval (5 s) plus 1 s.
NODES_WAIT_SECONDS = 6.0
NODES_POLL_SECONDS = 0.2
CDP_PROBE = b"GET /json/version HTTP/1.1\r\nHost: localhost\r\n\r\n"
MAX_FRAME_BYTES = 1 << 20
DEFAULTS = {
    "SMOKE_URL": "http://sandbox:8000",
    "SMOKE_BASE_IMAGE": "python:3.14-slim-trixie",
    "SMOKE_EGRESS_HOST": "pypi.org",
    "SMOKE_TIMEOUT_SECONDS": "120",
}


class CheckFailedError(Exception):
    pass


class Smoke:
    def __init__(
        self,
        base_url: str,
        key: str,
        image: str,
        egress_host: str,
        timeout: float,
        nodes_wait: float = NODES_WAIT_SECONDS,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.key = key
        self.image = image
        self.egress_host = egress_host
        self.timeout = timeout
        self.nodes_wait = nodes_wait
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        self.session_id = ""

    def request(
        self, method: str, path: str, body: bytes | None = None, content_type: str | None = None
    ) -> tuple[int, bytes]:
        req = urllib.request.Request(self.base_url + path, data=body, method=method)  # noqa: S310
        req.add_header("X-API-Key", self.key)
        if content_type:
            req.add_header("Content-Type", content_type)
        try:
            with self.opener.open(req, timeout=self.timeout) as resp:
                return resp.status, resp.read()
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read()
        except (urllib.error.URLError, OSError) as exc:
            raise CheckFailedError(f"{method} {path.split('?')[0]}: {type(exc).__name__}") from exc

    def json_request(self, method: str, path: str, payload: dict | None = None) -> tuple[int, bytes]:
        body = json.dumps(payload).encode() if payload is not None else None
        return self.request(method, path, body, "application/json" if body is not None else None)

    def multipart(self, path: str, parts: list[tuple[str, str | None, str, bytes]]) -> tuple[int, bytes]:
        boundary = uuid.uuid4().hex
        out = io.BytesIO()
        for name, filename, ctype, data in parts:
            disposition = f'form-data; name="{name}"' + (f'; filename="{filename}"' if filename else "")
            out.write(f"--{boundary}\r\nContent-Disposition: {disposition}\r\nContent-Type: {ctype}\r\n\r\n".encode())
            out.write(data + b"\r\n")
        out.write(f"--{boundary}--\r\n".encode())
        return self.request("POST", path, out.getvalue(), f"multipart/form-data; boundary={boundary}")

    def expect(self, got: int, want: int) -> None:
        if got != want:
            raise CheckFailedError(f"expected {want}, got {got}")

    def parse(self, body: bytes) -> object:
        try:
            return json.loads(body)
        except ValueError as exc:
            raise CheckFailedError("response is not JSON") from exc

    def sid(self) -> str:
        return urllib.parse.quote(self.session_id, safe="")

    def health(self) -> str:
        self.expect(self.json_request("GET", "/-/health/")[0], 200)
        return ""

    def nodes(self) -> str:
        deadline = time.monotonic() + self.nodes_wait
        while True:
            status, body = self.json_request("GET", "/-/nodes/")
            if status == 404 and self.json_request("GET", "/-/node/")[0] == 200:
                return "skipped: no router, this is a lone sandboxd"
            try:
                return self.live_nodes(status, body)
            except CheckFailedError:
                if status in {401, 403} or time.monotonic() >= deadline:
                    raise
            time.sleep(NODES_POLL_SECONDS)

    def live_nodes(self, status: int, body: bytes) -> str:
        if status != 200:
            raise CheckFailedError(str(status))
        listing = self.parse(body)
        if not isinstance(listing, list) or not all(isinstance(n, dict) for n in listing):
            raise CheckFailedError("unexpected listing")
        if not any(n.get("state") == "live" for n in listing):
            raise CheckFailedError("no live node")
        return " ".join(
            f"{n.get('name')}={n.get('state')}({n.get('version')})"
            + (f" clock_warning={json.dumps(n['clock_warning'])}" if n.get("clock_warning") else "")
            for n in listing
        )

    def legacy_id(self) -> str:
        self.expect(self.json_request("GET", f"/session/{LEGACY_ID}/")[0], 404)
        return ""

    def create(self) -> str:
        rule = {"host": self.egress_host, "methods": ["GET"]}
        egress = {"policy": {"default": "deny", "intercept": "all", "rules": [rule]}}
        status, body = self.json_request("POST", "/session/", {"base_image": self.image, "egress": egress})
        self.expect(status, 200)
        session_id = self.parse(body)
        if not isinstance(session_id, dict) or not session_id.get("session_id"):
            raise CheckFailedError("no session_id")
        self.session_id = str(session_id["session_id"])
        return ""

    def seed(self) -> str:
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tar:
            info = tarfile.TarInfo("smoke.txt")
            info.size = len(SMOKE_TEXT)
            info.mode = 0o644
            tar.addfile(info, io.BytesIO(SMOKE_TEXT.encode()))
        status, body = self.multipart(
            f"/session/{self.sid()}/seed/", [("repo_archive", "repo.tar.gz", "application/gzip", buf.getvalue())]
        )
        self.expect(status, 200)
        if self.parse(body) != {"seeded": ["repo"]}:
            raise CheckFailedError("unexpected seeded list")
        return ""

    def run_command(self, command: str) -> tuple[int, str]:
        status, body = self.json_request("POST", f"/session/{self.sid()}/", {"commands": [command]})
        self.expect(status, 200)
        data = self.parse(body)
        results = data.get("results") if isinstance(data, dict) else None
        if not isinstance(results, list) or len(results) != 1 or not isinstance(results[0], dict):
            raise CheckFailedError("unexpected run response")
        return int(results[0].get("exit_code", -1)), str(results[0].get("output", ""))

    def run(self) -> str:
        code, output = self.run_command("cat /workspace/repo/smoke.txt")
        if code != 0:
            raise CheckFailedError(f"exit {code}")
        if output.strip() != SMOKE_TEXT:
            raise CheckFailedError("unexpected output")
        return ""

    def read(self) -> str:
        status, body = self.json_request(
            "POST", f"/session/{self.sid()}/fs/read", {"path": "/workspace/repo/smoke.txt"}
        )
        self.expect(status, 200)
        if SMOKE_TEXT.encode() not in body:
            raise CheckFailedError("file content missing")
        return ""

    def egress(self) -> str:
        program = (
            "import urllib.request, urllib.error\n"
            "try:\n"
            f"    r = urllib.request.urlopen({'https://' + self.egress_host + '/'!r}, timeout=20)\n"
            "    code = r.status\n"
            "except urllib.error.HTTPError as e:\n"
            "    r, code = e, e.code\n"
            "print('status', code)\n"
            "print('first', r.readline(200).decode(errors='replace').strip())\n"
        )
        code, output = self.run_command(f"python3 -c {shlex.quote(program)}")
        if code != 0:
            raise CheckFailedError(f"exit {code}")
        printed: dict[str, str] = {}
        for line in output.splitlines():
            key, _, value = line.partition(" ")
            printed.setdefault(key, value)
        try:
            status = int(printed["status"])
        except (KeyError, ValueError) as exc:
            raise CheckFailedError("no status printed") from exc
        if printed.get("first", "").startswith("egress:"):
            raise CheckFailedError(f"egress proxy answered {status}")
        if status >= 500:
            raise CheckFailedError(f"upstream status {status}")
        return ""

    def browser_start(self) -> str:
        buf = io.BytesIO()
        with zipfile.ZipFile(buf, "w") as zf:
            manifest = {"manifest_version": 3, "name": "daiv-smoke-" + uuid.uuid4().hex[:8], "version": "1.0"}
            zf.writestr("manifest.json", json.dumps(manifest))
        archive = buf.getvalue()
        request = {"memory_bytes": 512 << 20, "cpus": 1.0, "extension_sha256": hashlib.sha256(archive).hexdigest()}
        status, body = self.multipart(
            f"/session/{self.sid()}/browser/",
            [
                ("request", None, "application/json", json.dumps(request).encode()),
                ("extension_archive", "extension.zip", "application/zip", archive),
            ],
        )
        self.expect(status, 200)
        data = self.parse(body)
        if not isinstance(data, dict) or data.get("started") is not True:
            raise CheckFailedError("browser not started")
        return ""

    def cdp(self) -> str:
        parsed = urllib.parse.urlsplit(self.base_url)
        tls = parsed.scheme == "https"
        host = parsed.hostname or ""
        port = parsed.port or (443 if tls else 80)
        nonce = base64.b64encode(os.urandom(16)).decode()
        path = f"{parsed.path.rstrip('/')}/session/{self.sid()}/browser/cdp"
        head = (
            f"GET {path} HTTP/1.1\r\nHost: {parsed.netloc}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
            f"Sec-WebSocket-Key: {nonce}\r\nSec-WebSocket-Version: 13\r\nX-API-Key: {self.key}\r\n\r\n"
        )
        try:
            sock: socket.socket = socket.create_connection((host, port), timeout=self.timeout)
            if tls:
                ctx = ssl.create_default_context()
                ctx.minimum_version = ssl.TLSVersion.TLSv1_2
                sock = ctx.wrap_socket(sock, server_hostname=host)
            with sock:
                sock.sendall(head.encode())
                response = b""
                while b"\r\n\r\n" not in response:
                    chunk = sock.recv(4096)
                    if not chunk:
                        break
                    response += chunk
                head_bytes, _, rest = response.partition(b"\r\n\r\n")
                status_line = head_bytes.split(b"\r\n", 1)[0].split()
                status = int(status_line[1]) if len(status_line) > 1 and status_line[1].isdigit() else 0
                self.expect(status, 101)
                frames = Frames(sock, rest)
                try:
                    frames.send(0x2, CDP_PROBE)
                    devtools_status = frames.http_status()
                finally:
                    with contextlib.suppress(OSError):
                        frames.send(0x8, (1000).to_bytes(2, "big"))
                if devtools_status != 200:
                    raise CheckFailedError(f"devtools answered {devtools_status}")
        except TimeoutError as exc:
            raise CheckFailedError("timeout") from exc
        except OSError as exc:
            raise CheckFailedError(f"websocket: {type(exc).__name__}") from exc
        return ""

    def browser_stop(self) -> str:
        self.expect(self.json_request("DELETE", f"/session/{self.sid()}/browser/")[0], 200)
        return ""

    def close(self) -> str:
        self.expect(self.json_request("DELETE", f"/session/{self.sid()}/?force=true")[0], 204)
        return ""


class Frames:
    """Client side of a WebSocket after the handshake: masked frames out, server frames in."""

    def __init__(self, sock: socket.socket, pending: bytes) -> None:
        self.sock = sock
        self.buf = bytearray(pending)

    def send(self, opcode: int, payload: bytes) -> None:
        mask = os.urandom(4)
        if len(payload) < 126:
            head = bytes([0x80 | opcode, 0x80 | len(payload)])
        else:
            head = bytes([0x80 | opcode, 0x80 | 126]) + len(payload).to_bytes(2, "big")
        self.sock.sendall(head + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(payload)))

    def take(self, n: int) -> bytes:
        while len(self.buf) < n:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise CheckFailedError("websocket: connection closed")
            self.buf += chunk
        out = bytes(self.buf[:n])
        del self.buf[:n]
        return out

    def receive(self) -> tuple[int, bytes]:
        first, second = self.take(2)
        length = second & 0x7F
        if length == 126:
            length = int.from_bytes(self.take(2), "big")
        elif length == 127:
            length = int.from_bytes(self.take(8), "big")
        if length > MAX_FRAME_BYTES:
            raise CheckFailedError("websocket: frame too large")
        mask = self.take(4) if second & 0x80 else b""
        payload = self.take(length)
        if mask:
            payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        return first & 0x0F, payload

    def http_status(self) -> int:
        data = b""
        binary = False
        while b"\r\n" not in data:
            if len(data) > MAX_FRAME_BYTES:
                raise CheckFailedError("devtools reply has no status line")
            opcode, payload = self.receive()
            if opcode == 0x8:
                code = int.from_bytes(payload[:2], "big") if len(payload) >= 2 else 1005
                raise CheckFailedError(f"closed {code}")
            if opcode == 0x9:
                self.send(0xA, payload)
            elif opcode in {0x1, 0x2}:
                binary = opcode == 0x2
                data += payload if binary else b""
            elif opcode == 0x0 and binary:
                data += payload
        parts = data.split(b"\r\n", 1)[0].split()
        if len(parts) < 2 or parts[0] != b"HTTP/1.1" or not parts[1].isdigit():
            raise CheckFailedError("devtools reply is not HTTP/1.1")
        return int(parts[1])


def load_key(env: Mapping[str, str], secret_path: str) -> str:
    key = env.get("SMOKE_API_KEY", "")
    if key:
        return key
    try:
        with open(secret_path) as fh:  # noqa: PTH123
            return fh.read().strip()
    except OSError:
        return ""


def main(
    env: Mapping[str, str], out: TextIO, secret_path: str = SECRET_PATH, nodes_wait: float = NODES_WAIT_SECONDS
) -> int:
    def setting(name: str) -> str:
        return env.get(name) or DEFAULTS[name]

    key = load_key(env, secret_path)
    if not key:
        out.write("FAIL config: no SMOKE_API_KEY and no secret file\n")
        return 1
    try:
        timeout = float(setting("SMOKE_TIMEOUT_SECONDS"))
    except ValueError:
        out.write("FAIL config: SMOKE_TIMEOUT_SECONDS is not a number\n")
        return 1
    smoke = Smoke(
        setting("SMOKE_URL"), key, setting("SMOKE_BASE_IMAGE"), setting("SMOKE_EGRESS_HOST"), timeout, nodes_wait
    )

    def step(name: str, fn: Callable[[], str]) -> bool:
        started = time.monotonic()
        try:
            note = fn()
        except CheckFailedError as exc:
            out.write(f"FAIL {name}: {exc}\n")
            out.flush()
            return False
        except (http.client.HTTPException, ValueError, TypeError) as exc:
            out.write(f"FAIL {name}: {type(exc).__name__}\n")
            out.flush()
            return False
        elapsed = int((time.monotonic() - started) * 1000)
        out.write(f"ok {name} {elapsed}ms{' ' + note if note else ''}\n")
        out.flush()
        return True

    before_close = [
        ("health", smoke.health),
        ("nodes", smoke.nodes),
        ("legacy_id", smoke.legacy_id),
        ("create", smoke.create),
        ("seed", smoke.seed),
        ("run", smoke.run),
        ("read", smoke.read),
        ("egress", smoke.egress),
        ("browser_start", smoke.browser_start),
        ("cdp", smoke.cdp),
        ("browser_stop", smoke.browser_stop),
    ]
    ok = True
    try:
        for name, fn in before_close:
            if not step(name, fn):
                ok = False
                break
    finally:
        if smoke.session_id and not step("close", smoke.close):
            ok = False
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main(os.environ, sys.stdout))
