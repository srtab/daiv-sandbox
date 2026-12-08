import base64
import hashlib
import importlib.util
import io
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

SPEC = importlib.util.spec_from_file_location("smoke", Path(__file__).resolve().parents[2] / "deploy" / "smoke.py")
smoke = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(smoke)

CHECKS = [
    "health",
    "nodes",
    "legacy_id",
    "create",
    "seed",
    "run",
    "read",
    "egress",
    "browser_start",
    "cdp",
    "browser_stop",
    "close",
]
SID = "node-a." + "c" * 64
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"


class Fake:
    def __init__(self) -> None:
        self.overrides: dict[tuple[str, str], int] = {}
        self.calls: list[tuple[str, str]] = []
        self.keys: set[str] = set()
        self.close_frames: list[bytes] = []
        self.cdp_headers: dict[str, str] = {}
        self.exec_outputs = [(0, "daiv-smoke"), (0, "200\n")]


@pytest.fixture
def fake_router():
    fake = Fake()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args) -> None:
            pass

        def reply(self, status: int, payload=None) -> None:
            body = b"" if payload is None else json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def handle_any(self) -> None:
            length = int(self.headers.get("Content-Length") or 0)
            self.rfile.read(length)
            key = self.headers.get("X-API-Key")
            fake.keys.add(key)
            path = self.path
            fake.calls.append((self.command, path))
            if path.endswith("/browser/cdp"):
                return self.cdp()
            forced = fake.overrides.get((self.command, path.split("?")[0]))
            if forced is not None:
                return self.reply(forced, {"detail": "secret-echo"})
            if self.command == "GET" and path == "/-/health/":
                return self.reply(200, {})
            if self.command == "GET" and path == "/-/nodes/":
                return self.reply(200, [{"name": "node-a", "state": "live", "version": "v1", "sessions": 0}])
            if self.command == "GET" and path.startswith("/session/") and "." not in path:
                return self.reply(404, {"detail": "no"})
            if self.command == "POST" and path == "/session/":
                return self.reply(200, {"session_id": SID})
            if self.command == "POST" and path.endswith("/seed/"):
                return self.reply(200, {"seeded": ["repo"]})
            if self.command == "POST" and path.endswith("/fs/read"):
                return self.reply(200, {"content": "daiv-smoke", "error": None})
            if self.command == "POST" and path == f"/session/{SID}/":
                code, output = fake.exec_outputs.pop(0)
                return self.reply(200, {"results": [{"command": "x", "output": output, "exit_code": code}]})
            if self.command == "POST" and path.endswith("/browser/"):
                return self.reply(200, {"started": True})
            if self.command == "DELETE" and path.endswith("/browser/"):
                return self.reply(200, {})
            if self.command == "DELETE":
                return self.reply(204)
            self.reply(500)

        def cdp(self) -> None:
            fake.cdp_headers = {k.lower(): v for k, v in self.headers.items()}
            accept = base64.b64encode(
                hashlib.sha1((self.headers["Sec-WebSocket-Key"] + WS_GUID).encode()).digest()  # noqa: S324
            ).decode()
            self.wfile.write(
                b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
                b"Sec-WebSocket-Accept: " + accept.encode() + b"\r\n\r\n"
            )
            self.wfile.flush()
            fake.close_frames.append(self.rfile.read(8))
            self.close_connection = True

        do_GET = do_POST = do_DELETE = handle_any  # noqa: N815

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    fake.url = f"http://127.0.0.1:{server.server_address[1]}"
    yield fake
    server.shutdown()
    server.server_close()


def run_smoke(fake, **extra):
    env = {"SMOKE_URL": fake.url, "SMOKE_API_KEY": "key-1", "SMOKE_TIMEOUT_SECONDS": "5", **extra}
    out = io.StringIO()
    secret_path = env.pop("secret_path", "/nonexistent/secret")
    return smoke.main(env, out, secret_path=secret_path), out.getvalue().splitlines()


def test_all_checks_pass_against_fake(fake_router):
    code, lines = run_smoke(fake_router)

    assert code == 0, lines
    assert [line.split()[1] for line in lines] == CHECKS
    assert all(line.startswith("ok ") for line in lines)
    assert "node-a=live(v1)" in lines[1]
    assert fake_router.cdp_headers["x-api-key"] == "key-1"
    assert "origin" not in fake_router.cdp_headers
    assert fake_router.close_frames[0][0] == 0x88
    assert ("DELETE", f"/session/{SID}/?force=true") in fake_router.calls


def test_failure_after_create_still_closes(fake_router):
    fake_router.overrides[("POST", f"/session/{SID}/")] = 500

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert any(line.startswith("FAIL run:") for line in lines)
    names = [line.split()[1].rstrip(":") for line in lines]
    assert not {"read", "egress", "browser_start", "cdp", "browser_stop"} & set(names)
    assert ("DELETE", f"/session/{SID}/?force=true") in fake_router.calls
    assert "secret-echo" not in "\n".join(lines)


def test_legacy_id_must_be_404(fake_router):
    fake_router.overrides[("GET", "/session/" + "0" * 64 + "/")] = 503

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert "FAIL legacy_id: expected 404, got 503" in lines
    assert ("POST", "/session/") not in fake_router.calls
    assert not any(call[0] == "DELETE" for call in fake_router.calls)


def test_api_key_from_secret_file(tmp_path, fake_router):
    secret = tmp_path / "key"
    secret.write_text("k\n")

    code, _ = run_smoke(fake_router, SMOKE_API_KEY="", secret_path=str(secret))

    assert code == 0
    assert fake_router.keys == {"k"}


def test_bad_key_reports_nodes_403(fake_router):
    fake_router.overrides[("GET", "/-/nodes/")] = 403

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert "FAIL nodes: 403" in lines
    assert not any(call[0] == "DELETE" for call in fake_router.calls)
