"""Browser checks B1-B13 (round 2 spec) against the compose stack, on the runtime the nodes run.

Chromium is driven as DAIV drives it, over the CDP tunnel through the router (cdp.py), against a dev server in the
sandbox and the echo upstream, which reports a sha256 of the Authorization it received, never the value.
"""

import functools
import io
import json
import re
import struct
import subprocess
import tarfile
import threading
import time
import warnings
from typing import TYPE_CHECKING

import pytest
from websockets.exceptions import ConnectionClosed, InvalidStatus
from websockets.sync.client import connect

from .cdp import Cdp, CdpError, cdp_url, extension_zip, start_browser, stop_browser
from .conftest import NODE_A_URL, POC_URL, REPO_ROOT, api_key
from .test_security import NODE_A, UPSTREAM, container_ip, docker_out, egress, healthy, new_token, run, sha256

if TYPE_CHECKING:
    from collections.abc import Callable

    import httpx

EXTENSION, DIGEST = extension_zip()
OTHER_EXTENSION, OTHER_DIGEST = extension_zip("daiv-poc-other")
_, UNCACHED_DIGEST = extension_zip("daiv-poc-uncached")
NOT_A_ZIP = b"not a zip archive"
EXTENSION_ROOT = "/opt/daiv/extension"
DEVTOOLS_PORT = 39222

SITE = "/workspace/tmp/site"
TITLE = "daiv local page"
LOCAL = "http://localhost:8000/"
ECHO = f"https://{UPSTREAM}/echo"
SOCKS_FAILED = "net::ERR_SOCKS_CONNECTION_FAILED"

CHROMIUM_LOG = "/home/browser/chromium.log"
NETWORK_CRASH = "Network service crashed"
MULTIPLE_TARGETS = "Multiple targets are not supported in headless mode."
NETWORK_ATTEMPTS = 5
CRASH_REPORTS = "/home/browser/.config/chromium/Crash Reports"
EXCEPTION_STREAM = 6
DUMP_WITHOUT_CRASHING = 0xFFFFFFFF
BROWSER_PROCESS = re.compile(rb"\x05\x00\x00\x00ptype\x00+\x07\x00\x00\x00browser\x00")
BROWSER_ATTEMPTS = 3
NODE_A_COMPOSE_ENV = (
    "POC_RUNTIME",
    "POC_AGENT_DELIVERY",
    "POC_FRAME_TAP_FILE",
    "POC_LINK_KEEPALIVE_SECONDS",
    "POC_LINK_WRITE_TIMEOUT_SECONDS",
    "POC_DEFAULT_CPUS",
    "POC_BROWSER_IMAGE",
    "POC_BROWSER_PIDS_LIMIT",
)

HOG = (
    "window.hog = []; setInterval(() => { for (let i = 0; i < 20; i++)"
    " window.hog.push(new Array(1 << 20).fill(Math.random())); }, 10); 'started'"
)
WS_ECHO = """new Promise((resolve, reject) => {
  const ws = new WebSocket('wss://%s/ws');
  const timer = setTimeout(() => reject(new Error('no echo within 20 s')), 20000);
  ws.onopen = () => ws.send('%s');
  ws.onmessage = (e) => { clearTimeout(timer); resolve(JSON.parse(e.data)); ws.close(); };
  ws.onerror = () => { clearTimeout(timer); reject(new Error('the WebSocket failed')); };
})"""


def started(client: httpx.Client, sid: str, **kwargs) -> dict:
    resp = start_browser(client, sid, **{"archive": EXTENSION, "digest": DIGEST, **kwargs})
    assert resp.status_code == 200, resp.text
    return resp.json()


def stopped(client: httpx.Client, sid: str, *, force: bool = False) -> dict:
    resp = stop_browser(client, sid, force=force)
    assert resp.status_code == 200, resp.text
    return resp.json()


def serve(client: httpx.Client, sid: str) -> None:
    """Starts `python3 -m http.server 8000` on the sandbox's loopback through the exec API, serving an index.html."""
    html = f"<html><head><title>{TITLE}</title></head><body>ok</body></html>"
    rc, out = run(client, sid, f"mkdir -p {SITE} && printf '%s' '{html}' > {SITE}/index.html")
    assert rc == 0, out
    command = f"cd {SITE} && exec python3 -m http.server 8000 --bind 127.0.0.1"
    resp = client.post(f"/session/{sid}/exec/", json={"command": command, "timeout": 0})
    assert resp.status_code == 200, resp.text
    probe = "import socket; socket.create_connection(('127.0.0.1', 8000), timeout=1)"
    wait = f'for i in $(seq 100); do python3 -c "{probe}" 2>/dev/null && exit 0; sleep 0.1; done; exit 1'
    rc, out = run(client, sid, wait)
    assert rc == 0, out


_attempt_browsers: list[str] = []


def browser_container(sid: str) -> str:
    labels = ("--filter", "label=daiv.poc.kind=browser", "--filter", f"label=daiv.poc.session={sid}")
    [container] = docker_out("ps", "-aq", *labels).split()
    _attempt_browsers.append(container)
    return container


def inspect(container: str, fmt: str) -> str:
    return docker_out("inspect", "-f", fmt, container).strip()


def removed(container: str) -> bool:
    proc = subprocess.run(["docker", "inspect", container], capture_output=True, text=True, check=False)
    return proc.returncode != 0 and "No such object" in proc.stderr


def limits(container: str) -> tuple[int, int, int]:
    fmt = "{{.HostConfig.Memory}} {{.HostConfig.MemorySwap}} {{.HostConfig.NanoCpus}}"
    memory, swap, nano = inspect(container, fmt).split()
    return int(memory), int(swap), int(nano)


def running_extension(container: str) -> str | None:
    probe = docker_out("exec", "-u", "1000:1000", container, "python3", "-I", "/opt/daiv/launch.py", "--probe")
    return json.loads(probe)["extension"]


def cdp(sid: str) -> Cdp:
    return Cdp(POC_URL, api_key(), sid)


def network_crashes(container: str) -> int:
    proc = subprocess.run(
        ["docker", "exec", container, "grep", "-c", NETWORK_CRASH, CHROMIUM_LOG], capture_output=True, text=True
    )
    return int(proc.stdout.strip() or 0)


def despite_network_crashes[T](container: str, action: Callable[[], T]) -> T:
    """The outcome of `action` from an attempt during which Chromium's network service did not crash.

    Under runsc on this host the network service crashes every few seconds under load, today's browser setup
    included, failing whatever is in flight; the suspected cause, unverified, is a TSC that differs between CPUs
    (hpet clocksource). An attempt a crash overlapped proves nothing either way, so it is repeated; any other
    outcome stands.
    """
    for attempt in range(1, NETWORK_ATTEMPTS + 1):
        before = network_crashes(container)
        try:
            outcome = action()
        except AssertionError, CdpError, TimeoutError:
            if network_crashes(container) == before:
                raise
        else:
            if network_crashes(container) == before:
                return outcome
        warnings.warn(f"attempt {attempt} overlapped a crash of Chromium's network service; repeated", stacklevel=2)
    pytest.fail(f"Chromium's network service crashed during each of {NETWORK_ATTEMPTS} attempts")


def fatal_browser_dump(dump: bytes) -> bool:
    """Whether a crashpad minidump records a crash of Chromium's browser process, not a dump taken to report one."""
    signature, _, streams, directory = struct.unpack_from("<4sIII", dump)
    if signature != b"MDMP" or not BROWSER_PROCESS.search(dump):
        return False
    for index in range(streams):
        kind, _, offset = struct.unpack_from("<III", dump, directory + 12 * index)
        if kind == EXCEPTION_STREAM:
            return struct.unpack_from("<I", dump, offset + 8)[0] != DUMP_WITHOUT_CRASHING
    return False


def browser_crashed(container: str) -> bool:
    proc = subprocess.run(["docker", "cp", f"{container}:{CRASH_REPORTS}", "-"], capture_output=True, check=False)
    if proc.returncode != 0:
        return False
    with tarfile.open(fileobj=io.BytesIO(proc.stdout)) as tar:
        dumps = (tar.extractfile(member) for member in tar if member.isfile() and member.name.endswith(".dmp"))
        return any(dump is not None and fatal_browser_dump(dump.read()) for dump in dumps)


def despite_browser_crashes[**P](test: Callable[P, None]) -> Callable[P, None]:
    """Repeats a test that failed in an attempt during which Chromium's browser process crashed.

    The browser process crashes too, now and then, under the same conditions as in `despite_network_crashes` (the
    suspected TSC skew). That ends every CDP connection and loses the browser's state, so a failure it caused proves
    nothing either way.
    """

    @functools.wraps(test)
    def attempts(*args: P.args, **kwargs: P.kwargs) -> None:
        for attempt in range(1, BROWSER_ATTEMPTS + 1):
            _attempt_browsers.clear()
            try:
                return test(*args, **kwargs)
            except Exception:
                crashed = [container for container in _attempt_browsers if browser_crashed(container)]
                if not crashed or attempt == BROWSER_ATTEMPTS:
                    raise
            message = f"attempt {attempt} failed after Chromium's browser process crashed in {crashed}; repeated"
            warnings.warn(message, stacklevel=2)

    return attempts


def load(c: Cdp, target: str, url: str) -> None:
    result = c.navigate(target, url)
    assert "errorText" not in result, result


def refused(c: Cdp, target: str, url: str) -> None:
    result = c.navigate(target, url)
    assert result.get("errorText") == SOCKS_FAILED, result


def page_json(c: Cdp, target: str, url: str) -> dict:
    load(c, target, url)
    return json.loads(c.evaluate(target, "document.querySelector('pre').textContent"))


def fetch_json(c: Cdp, target: str, url: str) -> dict:
    return c.evaluate(target, f"fetch('{url}').then(r => r.json())")


def ws_echo(c: Cdp, target: str, message: str) -> dict:
    return c.evaluate(target, WS_ECHO % (UPSTREAM, message))


def closes_with(sid: str) -> int:
    ws = connect(cdp_url(POC_URL, sid), additional_headers={"X-API-Key": api_key()}, proxy=None)
    with ws, pytest.raises(ConnectionClosed) as closed:
        ws.recv(timeout=30)
    assert closed.value.rcvd is not None, closed.value
    return closed.value.rcvd.code


def until(condition: Callable[[], bool], timeout: float, what: str) -> None:
    deadline = time.monotonic() + timeout
    while not condition():
        assert time.monotonic() < deadline, f"timed out after {timeout} s waiting for {what}"
        time.sleep(0.5)


def restart_node_a() -> None:
    """Kills node-a, then brings it back with `make -C poc up` under the settings it ran with."""
    lines = docker_out("inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", NODE_A).splitlines()
    env = dict(line.split("=", 1) for line in lines if "=" in line)
    args = [f"{name}={env.get(name, '')}" for name in NODE_A_COMPOSE_ENV]
    args.append(f"POC_NODE_A_DOCKER_HOST={env.get('DOCKER_HOST', '')}")
    docker_out("kill", NODE_A)
    try:
        until(lambda: inspect(NODE_A, "{{.State.Running}}") == "false", 60, "node-a to go down")
    finally:
        proc = subprocess.run(
            ["make", "-C", str(REPO_ROOT / "poc"), "up", *args], capture_output=True, text=True, timeout=300
        )
        assert proc.returncode == 0, proc.stdout + proc.stderr
        until(lambda: healthy(NODE_A_URL), 120, "node-a to answer again")


@despite_browser_crashes
def test_b1_start(api, new_session):
    sid = new_session()

    first = started(api, sid)
    assert first["started"] is True
    assert first["profile"] == "empty"
    assert first["restored_urls"] == []
    assert first["devtools_port"] == DEVTOOLS_PORT
    assert first["browser_ws_path"].startswith("/devtools/browser/")
    container = browser_container(sid)
    assert limits(container) == (512 << 20, 512 << 20, 1_000_000_000)
    since = inspect(container, "{{.State.StartedAt}}")

    again = started(api, sid, archive=None, memory=768 << 20, cpus=1.5)
    assert again == {**first, "started": False}
    assert limits(container) == (768 << 20, 768 << 20, 1_500_000_000)
    assert browser_container(sid) == container
    assert inspect(container, "{{.State.StartedAt}}") == since


@despite_browser_crashes
def test_b2_extension(api, new_session):
    sid = new_session()
    first = started(api, sid)
    container = browser_container(sid)

    other = started(api, sid, archive=OTHER_EXTENSION, digest=OTHER_DIGEST)
    assert other["started"] is True
    assert other["profile"] == "restored"
    assert other["browser_ws_path"] != first["browser_ws_path"]
    assert running_extension(container) == f"{EXTENSION_ROOT}/{OTHER_DIGEST}"

    missing = start_browser(api, sid, digest=UNCACHED_DIGEST)
    assert (missing.status_code, missing.json()) == (412, {"detail": "extension missing"})
    still = started(api, sid, archive=None, digest=OTHER_DIGEST)
    assert (still["started"], still["browser_ws_path"]) == (False, other["browser_ws_path"])

    cases = [
        (EXTENSION, UNCACHED_DIGEST, "extension archive does not match extension_sha256"),
        (NOT_A_ZIP, sha256(NOT_A_ZIP.decode()), "extension archive is not a zip file"),
        (EXTENSION, "not-a-digest", "request is invalid"),
    ]
    for archive, digest, detail in cases:
        resp = start_browser(api, sid, archive=archive, digest=digest)
        assert (resp.status_code, resp.json()) == (422, {"detail": detail}), digest
    assert running_extension(container) == f"{EXTENSION_ROOT}/{OTHER_DIGEST}"


class ImageDefectError(Exception):
    pass


def restart_or_image_defect(client: httpx.Client, sid: str, container: str) -> dict:
    """`started` for a restart, except that the browser image's multi-URL launch failure raises ImageDefectError."""
    resp = start_browser(client, sid, digest=DIGEST)
    if resp.status_code == 503 and resp.json() == {"detail": "browser not ready in time"}:
        log = subprocess.run(["docker", "exec", container, "cat", CHROMIUM_LOG], capture_output=True, text=True)
        if MULTIPLE_TARGETS in log.stdout:
            raise ImageDefectError(MULTIPLE_TARGETS)
    assert resp.status_code == 200, resp.text
    return resp.json()


@pytest.mark.xfail(
    strict=True,
    raises=ImageDefectError,
    reason="browser image 0.6.0: launch.py passes every saved URL with --headless=new, and Chromium exits 13",
)
@despite_browser_crashes
def test_b3_profile_restore_two_tabs(api, new_session):
    sid = new_session()
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    urls = [LOCAL, f"{LOCAL}?second"]
    with cdp(sid) as c:
        for url in urls:
            target = c.new_page()
            despite_network_crashes(container, functools.partial(load, c, target, url))

    assert sorted(stopped(api, sid)["saved_urls"]) == urls
    restored = restart_or_image_defect(api, sid, container)
    assert restored["started"] is True
    assert restored["profile"] == "restored"
    assert sorted(restored["restored_urls"]) == urls
    with cdp(sid) as c:
        assert sorted(page["url"] for page in c.pages() if page["url"] != "about:blank") == urls


@despite_browser_crashes
def test_b3_profile_reset(api, new_session):
    sid = new_session()
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        despite_network_crashes(container, functools.partial(load, c, c.new_page(), LOCAL))

    assert stopped(api, sid)["saved_urls"] == [LOCAL]
    restored = started(api, sid, archive=None)
    assert (restored["started"], restored["profile"], restored["restored_urls"]) == (True, "restored", [LOCAL])

    docker_out("rm", "-f", container)
    reset = started(api, sid)
    assert (reset["started"], reset["profile"]) == (True, "reset"), reset


@pytest.mark.parametrize("with_egress", [False, True], ids=["no-egress", "egress"])
@despite_browser_crashes
def test_b4_localhost(api, new_session, with_egress):
    sid = new_session(egress=egress(new_token()[1]) if with_egress else None)
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        target = c.new_page()
        for url in (LOCAL, "http://127.0.0.1:8000/"):
            despite_network_crashes(container, functools.partial(load, c, target, url))
            assert c.evaluate(target, "document.title") == TITLE


@despite_browser_crashes
def test_b5_egress_credential(api, new_session):
    _, token = new_token()
    sid = new_session(egress=egress(token))
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        target = c.new_page()
        typed = despite_network_crashes(container, functools.partial(page_json, c, target, ECHO))
        assert typed["headers"]["Sec-Fetch-Site"] == "none", typed
        assert typed["authorization_sha256"] == sha256(token)
        same = despite_network_crashes(container, functools.partial(fetch_json, c, target, "/echo"))
        assert same["headers"]["Sec-Fetch-Site"] == "same-origin", same
        assert same["authorization_sha256"] == sha256(token)

        _, refreshed = new_token()
        resp = api.put(f"/session/{sid}/egress/", json=egress(refreshed))
        assert resp.status_code == 204, resp.text
        after = despite_network_crashes(container, functools.partial(page_json, c, target, f"{ECHO}?refreshed"))
        assert after["authorization_sha256"] == sha256(refreshed)


@despite_browser_crashes
def test_b6_other_origin(api, new_session):
    _, token = new_token()
    sid = new_session(egress=egress(token))
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        target = c.new_page()
        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))
        for url in (ECHO, f"http://{UPSTREAM}/echo"):
            echo = despite_network_crashes(container, functools.partial(fetch_json, c, target, url))
            assert echo["headers"]["Origin"] == "http://localhost:8000", echo
            assert echo["authorization_sha256"] is None, url

        plain = despite_network_crashes(container, functools.partial(page_json, c, target, f"http://{UPSTREAM}/echo"))
        assert {"Origin", "Sec-Fetch-Site"}.isdisjoint(plain["headers"]), plain
        assert plain["authorization_sha256"] is None


@despite_browser_crashes
def test_b7_no_egress(api, new_session):
    sid = new_session()
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        target = c.new_page()
        for url in (ECHO, f"http://{UPSTREAM}/echo", "https://example.com/"):
            despite_network_crashes(container, functools.partial(refused, c, target, url))

        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))
        assert c.evaluate(target, "document.title") == TITLE
        attempt = f"fetch('{ECHO}').then(r => 'loaded ' + r.status, e => e.name)"
        assert despite_network_crashes(container, functools.partial(c.evaluate, target, attempt)) == "TypeError"


def test_b8_no_network(api, new_session):
    sid = new_session(egress=egress(new_token()[1]))
    started(api, sid)
    container = browser_container(sid)
    assert inspect(container, "{{.HostConfig.NetworkMode}}") == "none"

    out = docker_out("exec", container, "cat", "/proc/net/dev")
    assert [line.split(":")[0].strip() for line in out.splitlines()[2:] if ":" in line] == ["lo"], out

    upstream_ip = container_ip("poc-poc-upstream-1", "poc-egress")
    for host, port in (("1.1.1.1", 80), (upstream_ip, 443)):
        script = f"import socket; socket.create_connection(({host!r}, {port}), timeout=3)"
        proc = subprocess.run(["docker", "exec", container, "python3", "-c", script], capture_output=True, text=True)
        assert proc.returncode == 1 and "Error" in proc.stderr, f"{host}:{port} {proc.stdout}{proc.stderr}"


@despite_browser_crashes
def test_b9_cdp(api, new_session):
    sid = new_session()
    url = cdp_url(POC_URL, sid)
    for headers in ({"X-API-Key": "wrong"}, {}):
        with pytest.raises(InvalidStatus) as denied:
            connect(url, additional_headers=headers, proxy=None)
        assert denied.value.response.status_code == 403
    assert closes_with(sid) == 4404
    assert closes_with(f"node-z.{'0' * 64}") == 4404

    started(api, sid)
    with connect(url, additional_headers={"X-API-Key": api_key()}, proxy=None) as ws:
        ws.send("a text frame")
        with pytest.raises(ConnectionClosed) as closed:
            ws.recv(timeout=30)
    assert closed.value.rcvd is not None and closed.value.rcvd.code == 1003, closed.value

    with cdp(sid) as c:
        assert c.version["Browser"].startswith("Chrome/")
        assert c.evaluate(c.new_page(), "1 + 1") == 2

    stopped(api, sid)
    assert closes_with(sid) == 4404


@despite_browser_crashes
def test_b10_stop(api, new_session):
    sid = new_session()
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        target = c.new_page()
        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))
        c.evaluate(target, "document.cookie = 'daiv=kept; max-age=3600; path=/'")

    assert stopped(api, sid) == {"saved_urls": [LOCAL], "oom_killed": False}
    assert inspect(container, "{{.State.Status}}") == "exited"
    again = started(api, sid, archive=None)
    assert (again["profile"], again["restored_urls"]) == ("restored", [LOCAL])
    with cdp(sid) as c:
        target = c.attach(next(page["targetId"] for page in c.pages() if page["url"] == LOCAL))
        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))
        assert "daiv=kept" in c.evaluate(target, "document.cookie")

    assert stopped(api, sid, force=True) == {"saved_urls": [], "oom_killed": False}
    assert removed(container)


@despite_browser_crashes
def test_b11_node_restart(api, node_a, new_session):
    _, token = new_token()
    sid = new_session(egress=egress(token), client=node_a)
    serve(api, sid)
    first = started(api, sid)
    container = browser_container(sid)
    since = inspect(container, "{{.State.StartedAt}}")
    with cdp(sid) as c:
        target = c.new_page()
        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))

    restart_node_a()

    with cdp(sid) as c:
        assert c.version["webSocketDebuggerUrl"].endswith(first["browser_ws_path"])
        target = c.attach(next(page["targetId"] for page in c.pages() if page["url"] == LOCAL))
        despite_network_crashes(container, functools.partial(load, c, target, f"{LOCAL}?after-restart"))
        assert c.evaluate(target, "document.title") == TITLE
        echo = despite_network_crashes(container, functools.partial(page_json, c, target, ECHO))
        assert echo["authorization_sha256"] == sha256(token)
    assert inspect(container, "{{.State.StartedAt}}") == since


@despite_browser_crashes
def test_b12_memory(api, new_session):
    sid = new_session()
    serve(api, sid)
    started(api, sid, memory=256 << 20)
    container = browser_container(sid)
    runtime = inspect(container, "{{.HostConfig.Runtime}}")
    sandbox: dict = {}

    def sleeper() -> None:
        sandbox["rc"], sandbox["out"] = run(api, sid, "sleep 20; echo ok")

    with cdp(sid) as c:
        target = c.new_page()
        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))
        c.call("Inspector.enable", target=target)
        thread = threading.Thread(target=sleeper)
        thread.start()
        try:
            assert c.evaluate(target, HOG, await_promise=False) == "started"
            assert c.wait_crash(target, timeout=90), "the page outgrew the browser's memory limit without dying"
        finally:
            thread.join(timeout=120)
    assert (sandbox.get("rc"), sandbox.get("out", "").strip()) == (0, "ok"), sandbox

    docker_says = inspect(container, "{{.State.OOMKilled}}") == "true"
    stop = stopped(api, sid)
    assert stop["oom_killed"] is docker_says, (runtime, stop)
    if runtime == "runc":
        assert stop["oom_killed"] is True, stop


@despite_browser_crashes
def test_b13_websockets(api, new_session):
    _, token = new_token()
    sid = new_session(egress=egress(token))
    serve(api, sid)
    started(api, sid)
    container = browser_container(sid)
    with cdp(sid) as c:
        target = c.new_page()
        despite_network_crashes(container, functools.partial(page_json, c, target, ECHO))
        same = despite_network_crashes(container, functools.partial(ws_echo, c, target, "B13-same-origin"))
        assert (same["echo"], same["origin"]) == ("B13-same-origin", f"https://{UPSTREAM}"), same
        if same["sec_fetch_site"]:
            assert same["sec_fetch_site"] == "same-origin", same
            assert same["authorization_sha256"] == sha256(token)
        else:
            warnings.warn("Chromium sent no Sec-Fetch-Site on the same-origin WebSocket handshake", stacklevel=1)
            assert same["authorization_sha256"] is None, same

        despite_network_crashes(container, functools.partial(load, c, target, LOCAL))
        other = despite_network_crashes(container, functools.partial(ws_echo, c, target, "B13-other-origin"))
        assert (other["echo"], other["origin"]) == ("B13-other-origin", "http://localhost:8000"), other
        assert other["authorization_sha256"] is None
