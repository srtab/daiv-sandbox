"""Drive a session's browser through the service, for the browser end-to-end checks (B1-B13).

`Cdp` forwards a local port over `WS /session/{id}/browser/cdp` as DAIV's `BrowserTunnel` does (one WebSocket per
accepted TCP connection, binary frames both ways), then speaks CDP to the browser target in flat sessions. It sends
no `Origin`: Chromium accepts a DevTools client without one, and from no page.
"""

import contextlib
import hashlib
import io
import json
import socket
import threading
import time
import zipfile

import httpx
from websockets.exceptions import ConnectionClosed, WebSocketException
from websockets.sync.client import ClientConnection, connect

READ_CHUNK = 64 << 10
ERROR_PAGE = "chrome-error://chromewebdata/"


class CdpError(RuntimeError):
    pass


def extension_zip(name: str = "daiv-poc-test") -> tuple[bytes, str]:
    """A minimal MV3 extension and its sha256; the checks drive Chromium over raw CDP, not through the extension."""
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as zf:
        zf.writestr("manifest.json", json.dumps({"manifest_version": 3, "name": name, "version": "1.0"}))
    archive = buf.getvalue()
    return archive, hashlib.sha256(archive).hexdigest()


def start_browser(
    client: httpx.Client,
    sid: str,
    *,
    archive: bytes | None = None,
    digest: str,
    memory: int = 512 << 20,
    cpus: float = 1.0,
) -> httpx.Response:
    """POST /browser/ as DAIV's client sends it: multipart, the request as a JSON part, the archive when given."""
    request = json.dumps({"memory_bytes": memory, "cpus": cpus, "extension_sha256": digest})
    files: dict = {"request": (None, request.encode(), "application/json")}
    if archive is not None:
        files["extension_archive"] = ("extension.zip", archive, "application/zip")
    return client.post(f"/session/{sid}/browser/", files=files)


def stop_browser(client: httpx.Client, sid: str, *, force: bool = False) -> httpx.Response:
    return client.delete(f"/session/{sid}/browser/", params={"force": str(force).lower()})


def cdp_url(base_url: str, sid: str) -> str:
    return base_url.replace("http", "ws", 1).rstrip("/") + f"/session/{sid}/browser/cdp"


class Cdp:
    """A CDP client on the browser target of a session, reached through a local port forwarded over the tunnel.

    Pages are addressed by target id; events that arrive while waiting for a reply are kept in `events`.
    """

    def __init__(self, base_url: str, api_key: str, sid: str, *, timeout: float = 30) -> None:
        self.url = cdp_url(base_url, sid)
        self.headers = {"X-API-Key": api_key}
        self.timeout = timeout
        self.events: list[dict] = []
        self.sessions: dict[str, str] = {}
        self.version: dict = {}
        self._next_id = 0
        self._listener: socket.socket | None = None
        self._conns: set[socket.socket] = set()
        self._lock = threading.Lock()
        self._browser: ClientConnection | None = None
        self._stack = contextlib.ExitStack()

    def __enter__(self) -> Cdp:
        self._listener = socket.create_server(("127.0.0.1", 0))
        port = self._listener.getsockname()[1]
        threading.Thread(target=self._accept, args=(self._listener,), daemon=True).start()
        try:
            self.version = httpx.get(f"http://127.0.0.1:{port}/json/version", timeout=self.timeout).json()
            self._browser = self._stack.enter_context(
                connect(
                    self.version["webSocketDebuggerUrl"],
                    max_size=None,
                    proxy=None,
                    compression=None,
                    open_timeout=self.timeout,
                    ping_interval=None,
                )
            )
        except BaseException:
            self.close()
            raise
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def close(self) -> None:
        self._stack.close()
        if self._listener is not None:
            self._listener.close()
        with self._lock:
            conns = list(self._conns)
        for conn in conns:
            with contextlib.suppress(OSError):
                conn.shutdown(socket.SHUT_RDWR)

    def _accept(self, listener: socket.socket) -> None:
        while True:
            try:
                conn, _ = listener.accept()
            except OSError:
                return
            threading.Thread(target=self._bridge, args=(conn,), daemon=True).start()

    def _bridge(self, conn: socket.socket) -> None:
        with self._lock:
            self._conns.add(conn)
        try:
            with connect(self.url, additional_headers=self.headers, max_size=None, proxy=None, compression=None) as ws:
                threading.Thread(target=self._upstream, args=(conn, ws), daemon=True).start()
                for message in ws:
                    if isinstance(message, str):
                        break
                    conn.sendall(message)
        except OSError, WebSocketException:
            pass
        finally:
            with self._lock:
                self._conns.discard(conn)
            with contextlib.suppress(OSError):
                conn.shutdown(socket.SHUT_RDWR)
            conn.close()

    @staticmethod
    def _upstream(conn: socket.socket, ws: ClientConnection) -> None:
        with contextlib.suppress(OSError, WebSocketException):
            while data := conn.recv(READ_CHUNK):
                ws.send(data)
        ws.close()

    @property
    def browser(self) -> ClientConnection:
        assert self._browser is not None, "use Cdp as a context manager"
        return self._browser

    def send(self, method: str, params: dict | None = None, *, target: str | None = None) -> int:
        self._next_id += 1
        message: dict = {"id": self._next_id, "method": method, "params": params or {}}
        if target is not None:
            message["sessionId"] = self.sessions[target]
        self.browser.send(json.dumps(message))
        return self._next_id

    def receive(self, deadline: float) -> dict:
        """The next message before the monotonic `deadline`, kept in `events` unless it is a reply."""
        message = json.loads(self.browser.recv(timeout=max(deadline - time.monotonic(), 0)))
        if "id" not in message:
            self.events.append(message)
        return message

    def call(self, method: str, params: dict | None = None, *, target: str | None = None, timeout: float = 0) -> dict:
        call_id = self.send(method, params, target=target)
        deadline = time.monotonic() + (timeout or self.timeout)
        while True:
            message = self.receive(deadline)
            if message.get("id") == call_id:
                if "error" in message:
                    raise CdpError(f"{method}: {message['error']}")
                return message.get("result", {})

    def attach(self, target: str) -> str:
        self.sessions[target] = self.call("Target.attachToTarget", {"targetId": target, "flatten": True})["sessionId"]
        return target

    def pages(self) -> list[dict]:
        return [info for info in self.call("Target.getTargets")["targetInfos"] if info["type"] == "page"]

    def new_page(self, url: str = "about:blank") -> str:
        target = self.attach(self.call("Target.createTarget", {"url": "about:blank"})["targetId"])
        self.wait_for_document(target, "about:blank")
        if url != "about:blank":
            self.navigate(target, url)
        return target

    def navigate(self, target: str, url: str) -> dict:
        """Navigate and wait for the new document; returns Page.navigate's result (`errorText` on failure)."""
        result = self.call("Page.navigate", {"url": url}, target=target)
        for _ in range(3):
            if result.get("errorText") != "net::ERR_ABORTED":
                break
            time.sleep(0.5)
            result = self.call("Page.navigate", {"url": url}, target=target)
        self.wait_for_document(target, ERROR_PAGE if result.get("errorText") else url)
        return result

    def wait_for_document(self, target: str, url: str, timeout: float = 30) -> None:
        deadline = time.monotonic() + timeout
        shown = ""
        while time.monotonic() < deadline:
            with contextlib.suppress(CdpError):
                shown = self.evaluate(target, "location.href + ' ' + document.readyState", await_promise=False)
                if shown == f"{url} complete":
                    return
            time.sleep(0.2)
        raise TimeoutError(f"the page never finished loading {url}; it shows {shown!r}")

    def evaluate(self, target: str, expression: str, await_promise: bool = True):
        params = {"expression": expression, "awaitPromise": await_promise, "returnByValue": True}
        result = self.call("Runtime.evaluate", params, target=target)
        if "exceptionDetails" in result:
            details = result["exceptionDetails"]
            raise CdpError(details.get("exception", {}).get("description") or details.get("text"))
        return result["result"].get("value")

    def wait_crash(self, target: str, timeout: float) -> bool:
        """Whether the page's renderer died within `timeout`: a crash event, or the browser's socket dropping."""
        session = self.sessions[target]
        deadline = time.monotonic() + timeout

        def crashed(event: dict) -> bool:
            return (event.get("method") == "Inspector.targetCrashed" and event.get("sessionId") == session) or (
                event.get("method") == "Target.targetCrashed" and event.get("params", {}).get("targetId") == target
            )

        while not any(crashed(event) for event in self.events):
            try:
                self.receive(deadline)
            except TimeoutError:
                return False
            except ConnectionClosed:
                return True
        return True
