import base64
import hashlib
import importlib.util
import io
import json
import threading
import time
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
LIVE = [{"name": "node-a", "state": "live", "version": "v1", "sessions": 0}]
CDP_REPLIES = {
    "ok": b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{}",
    "not_found": b"HTTP/1.1 404 Not Found\r\n\r\n",
    "junk": b"SSH-2.0-OpenSSH_10.0\r\n",
}
CLOSE_FRAME = (0x88, (1000).to_bytes(2, "big"))


class Fake:
    def __init__(self) -> None:
        self.overrides: dict[tuple[str, str], int] = {}
        self.truncated: set[tuple[str, str]] = set()
        self.fail_at = 0
        self.fault = ""
        self.calls: list[tuple[str, str]] = []
        self.keys: set[str] = set()
        self.listings: list[list[dict]] = []
        self.listing = LIVE
        self.cdp_mode = "ok"
        self.cdp_frames: list[tuple[int, bytes]] = []
        self.cdp_headers: dict[str, str] = {}
        self.exec_outputs = [(0, "daiv-smoke"), (0, "status 200\nfirst <!doctype html>\n")]

    def count(self, method: str, path: str) -> int:
        return self.calls.count((method, path))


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

        def truncate(self) -> None:
            self.send_response(200)
            self.send_header("Content-Length", "100")
            self.end_headers()
            self.wfile.write(b'{"secret-echo')
            self.close_connection = True

        def handle_any(self) -> None:
            length = int(self.headers.get("Content-Length") or 0)
            self.rfile.read(length)
            key = self.headers.get("X-API-Key")
            fake.keys.add(key)
            path = self.path
            fake.calls.append((self.command, path))
            if len(fake.calls) == fake.fail_at:
                if fake.fault == "error":
                    return self.reply(500, {"detail": "secret-echo"})
                if fake.fault == "truncated":
                    return self.truncate()
                self.close_connection = True
                return None
            if path.endswith("/browser/cdp"):
                return self.cdp()
            forced = fake.overrides.get((self.command, path.split("?")[0]))
            if forced is not None:
                return self.reply(forced, {"detail": "secret-echo"})
            if (self.command, path) in fake.truncated:
                return self.truncate()
            if self.command == "GET" and path == "/-/health/":
                return self.reply(200, {})
            if self.command == "GET" and path == "/-/node/":
                return self.reply(200, {"name": "node-a"})
            if self.command == "GET" and path == "/-/nodes/":
                return self.reply(200, fake.listings.pop(0) if fake.listings else fake.listing)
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

        def frame(self) -> tuple[int, bytes]:
            first, second = self.rfile.read(2)
            length = second & 0x7F
            if length == 126:
                length = int.from_bytes(self.rfile.read(2), "big")
            mask = self.rfile.read(4)
            payload = bytes(b ^ mask[i % 4] for i, b in enumerate(self.rfile.read(length)))
            fake.cdp_frames.append((first, payload))
            return first, payload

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
            self.close_connection = True
            self.frame()
            if fake.cdp_mode == "close":
                self.wfile.write(b"\x88\x02" + (4404).to_bytes(2, "big"))
            elif fake.cdp_mode != "silent":
                reply = CDP_REPLIES[fake.cdp_mode]
                self.wfile.write(b"\x89\x00")
                self.wfile.write(bytes([0x02, 10]) + reply[:10])
                self.wfile.write(bytes([0x80, len(reply) - 10]) + reply[10:])
            self.wfile.flush()
            while self.frame()[0] != 0x88:
                pass

        do_GET = do_POST = do_DELETE = handle_any  # noqa: N815

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    fake.url = f"http://127.0.0.1:{server.server_address[1]}"
    yield fake
    server.shutdown()
    server.server_close()


def run_smoke(fake, nodes_wait=1.0, **extra):
    env = {"SMOKE_URL": fake.url, "SMOKE_API_KEY": "key-1", "SMOKE_TIMEOUT_SECONDS": "5", **extra}
    out = io.StringIO()
    secret_path = env.pop("secret_path", "/nonexistent/secret")
    return smoke.main(env, out, secret_path=secret_path, nodes_wait=nodes_wait), out.getvalue().splitlines()


def closed_after_failure(fake, lines):
    return (
        not any(line.startswith("ok browser_stop") for line in lines)
        and ("DELETE", f"/session/{SID}/?force=true") in fake.calls
    )


def test_all_checks_pass_against_fake(fake_router):
    code, lines = run_smoke(fake_router)

    assert code == 0, lines
    assert [line.split()[1] for line in lines] == CHECKS
    assert all(line.startswith("ok ") for line in lines)
    assert lines[1].endswith("ms node-a=live(v1)")
    assert fake_router.cdp_headers["x-api-key"] == "key-1"
    assert "origin" not in fake_router.cdp_headers
    assert fake_router.cdp_frames == [(0x82, smoke.CDP_PROBE), (0x8A, b""), (0x88, (1000).to_bytes(2, "big"))]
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


@pytest.mark.parametrize("fault", ["error", "truncated", "dropped"])
def test_whichever_request_fails_the_session_is_deleted(fake_router, fault):
    run_smoke(fake_router)
    requests, outputs = fake_router.calls, [(0, "daiv-smoke"), (0, "status 200\nfirst <!doctype html>\n")]
    created = requests.index(("POST", "/session/")) + 1

    for at, request in enumerate(requests, 1):
        fake_router.calls, fake_router.exec_outputs = [], list(outputs)
        fake_router.fail_at, fake_router.fault = at, fault
        code, lines = run_smoke(fake_router, nodes_wait=0)

        assert code == 1, (request, lines)
        assert "secret-echo" not in "\n".join(lines)
        if at > created:
            assert fake_router.calls[-1] == ("DELETE", f"/session/{SID}/?force=true"), (request, lines)


@pytest.mark.parametrize("mode", [*CDP_REPLIES, "close", "silent"])
def test_however_the_tunnel_answers_it_is_closed(fake_router, mode):
    fake_router.cdp_mode = mode

    run_smoke(fake_router, SMOKE_TIMEOUT_SECONDS="1")

    deadline = time.monotonic() + 2
    while fake_router.cdp_frames[-1] != CLOSE_FRAME and time.monotonic() < deadline:
        time.sleep(0.01)
    assert fake_router.cdp_frames[-1] == CLOSE_FRAME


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


def test_bad_key_reports_nodes_403_without_waiting(fake_router):
    fake_router.overrides[("GET", "/-/nodes/")] = 403

    code, lines = run_smoke(fake_router, nodes_wait=30)

    assert code == 1
    assert "FAIL nodes: 403" in lines
    assert fake_router.count("GET", "/-/nodes/") == 1
    assert not any(call[0] == "DELETE" for call in fake_router.calls)


def test_nodes_is_skipped_against_a_lone_sandboxd(fake_router):
    fake_router.overrides[("GET", "/-/nodes/")] = 404

    code, lines = run_smoke(fake_router, nodes_wait=30)

    assert code == 0, lines
    assert [line.split()[1] for line in lines] == CHECKS
    assert "skipped" in lines[1]
    assert fake_router.count("GET", "/-/nodes/") == 1


def test_nodes_404_without_a_node_endpoint_fails(fake_router):
    fake_router.overrides[("GET", "/-/nodes/")] = 404
    fake_router.overrides[("GET", "/-/node/")] = 404

    code, lines = run_smoke(fake_router, nodes_wait=0.3)

    assert code == 1
    assert "FAIL nodes: 404" in lines


def test_nodes_waits_for_a_live_node(fake_router):
    fake_router.listings = [[], [{**LIVE[0], "state": "stale"}]]

    code, lines = run_smoke(fake_router, nodes_wait=5)

    assert code == 0, lines
    assert fake_router.count("GET", "/-/nodes/") == 3


def test_nodes_fails_after_one_interval_and_a_second(fake_router):
    fake_router.listing = []
    assert smoke.NODES_WAIT_SECONDS == 6.0

    started = time.monotonic()
    code, lines = run_smoke(fake_router, nodes_wait=0.5)
    elapsed = time.monotonic() - started

    assert code == 1
    assert "FAIL nodes: no live node" in lines
    assert fake_router.count("GET", "/-/nodes/") > 1
    assert 0.5 <= elapsed < 3


def test_nodes_line_prints_each_clock_warning(fake_router):
    warning = 'runsc reads the TSC, but the host clocksource is "hpet"'
    fake_router.listing = [{**LIVE[0], "clock_warning": warning}, {**LIVE[0], "name": "node-b"}]

    code, lines = run_smoke(fake_router)

    assert code == 0, lines
    assert lines[1].endswith(f"node-a=live(v1) clock_warning={json.dumps(warning)} node-b=live(v1)")


def test_cdp_close_frame_fails_with_its_code(fake_router):
    fake_router.cdp_mode = "close"

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert "FAIL cdp: closed 4404" in lines
    assert closed_after_failure(fake_router, lines)


def test_cdp_devtools_error_fails_with_its_status(fake_router):
    fake_router.cdp_mode = "not_found"

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert "FAIL cdp: devtools answered 404" in lines
    assert fake_router.cdp_frames[-1] == (0x88, (1000).to_bytes(2, "big"))
    assert closed_after_failure(fake_router, lines)


def test_cdp_silent_tunnel_times_out(fake_router):
    fake_router.cdp_mode = "silent"

    code, lines = run_smoke(fake_router, SMOKE_TIMEOUT_SECONDS="1")

    assert code == 1
    assert "FAIL cdp: timeout" in lines
    assert closed_after_failure(fake_router, lines)


@pytest.mark.parametrize(
    ("output", "line"),
    [
        ("status 404\nfirst 404 page not found\n", "ok egress"),
        ("status 403\nfirst egress: destination not allowed\n", "FAIL egress: egress proxy answered 403"),
        ("status 502\nfirst egress: upstream request failed\n", "FAIL egress: egress proxy answered 502"),
        ("status 503\nfirst <html>\n", "FAIL egress: upstream status 503"),
        ("Traceback\n", "FAIL egress: no status printed"),
    ],
)
def test_egress_judges_status_and_proxy_deny(fake_router, output, line):
    fake_router.exec_outputs[1] = (0, output)

    _, lines = run_smoke(fake_router)

    assert any(got.startswith(line) for got in lines), lines
    assert "destination not allowed" not in "\n".join(lines)


@pytest.mark.parametrize(("exit_code", "name"), [("abc", "ValueError"), (None, "TypeError")])
def test_bad_values_fail_without_a_traceback(fake_router, exit_code, name):
    fake_router.exec_outputs[0] = (exit_code, "daiv-smoke")

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert f"FAIL run: {name}" in lines
    assert ("DELETE", f"/session/{SID}/?force=true") in fake_router.calls


def test_truncated_body_fails_without_a_traceback(fake_router):
    fake_router.truncated.add(("POST", f"/session/{SID}/seed/"))

    code, lines = run_smoke(fake_router)

    assert code == 1
    assert "FAIL seed: IncompleteRead" in lines
    assert "secret-echo" not in "\n".join(lines)
    assert ("DELETE", f"/session/{SID}/?force=true") in fake_router.calls
