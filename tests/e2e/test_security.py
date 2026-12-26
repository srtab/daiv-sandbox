"""Security checks S1-S9 (spec §7) against the compose stack; S3, S4, S6 and S8 also run against today's service.

No test hands a token to a sandbox: secrets go only into the session's egress config, and the echo upstream
reports a sha256 of the Authorization it received, never the value.
"""

import base64
import functools
import hashlib
import io
import json
import os
import re
import statistics
import struct
import subprocess
import tarfile
import threading
import time
import uuid
from collections import defaultdict
from dataclasses import dataclass
from typing import TYPE_CHECKING

import httpx
import pytest

from .conftest import BENCH_IMAGE, DEFAULT_IMAGE, NODE_A_URL, REPO_ROOT, SANDBOX_URL, TARGET, node_key
from .malicious_tars import CASES, Case

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

TODAY = TARGET == "today"
UPSTREAM = "upstream.sandbox.test"
NODE_A = "daiv-sandbox-dev-node-a-1"
TAP_FILE = "/var/lib/daiv-sandbox/tap.bin"
INJECT = [{"host": UPSTREAM, "inject": "tok"}]
LATENCY_FACTOR = 2
RUNTIME = os.environ.get("DAIV_SANDBOX_RUNTIME") or "runsc"


def new_token() -> tuple[str, str]:
    canary = f"S2-CANARY-{uuid.uuid4()}"
    return canary, f"Bearer {canary}"


def sha256(value: str) -> str:
    return hashlib.sha256(value.encode()).hexdigest()


def egress(token: str, rules: list | None = None, default: str = "deny", intercept: str = "credentialed") -> dict:
    return {
        "policy": {"default": default, "intercept": intercept, "rules": INJECT if rules is None else rules},
        "secrets": {"tok": {"header": "Authorization", "value": token}},
    }


def run(client: httpx.Client, session_id: str, command: str, timeout: int = 120) -> tuple[int, str]:
    body = {"commands": [command], "timeout": timeout}
    resp = client.post(f"/session/{session_id}/", json=body, timeout=timeout + 60)
    assert resp.status_code == 200, resp.text
    [result] = resp.json()["results"]
    return result["exit_code"], result["output"]


def python(client: httpx.Client, session_id: str, script: str, *args: str, timeout: int = 120) -> tuple[int, str]:
    argv = " ".join(f"'{a}'" for a in args)
    return run(client, session_id, f"python3 - {argv} <<'PY'\n{script}\nPY", timeout=timeout)


def curl(client: httpx.Client, session_id: str, args: str) -> tuple[int, int, str]:
    """One curl through the session's proxy env: (CONNECT status, HTTP status, body); 0 when absent.

    curl's own error, if any, follows the body after a "[curl]" line.
    """
    cmd = f"curl -sS --max-time 30 -o /tmp/body -w '%{{http_connect}} %{{http_code}}' {args} 2>/tmp/err; echo; "
    cmd += "cat /tmp/body 2>/dev/null; [ -s /tmp/err ] && printf '\\n[curl] ' && cat /tmp/err; rm -f /tmp/body /tmp/err"
    _, out = run(client, session_id, cmd)
    status, _, body = out.partition("\n")
    connect, code = (int(x) for x in status.split())
    return connect, code, body


def docker_out(*args: str) -> str:
    return subprocess.run(["docker", *args], check=True, capture_output=True, text=True).stdout


def root_sh(container: str, script: str) -> str:
    return docker_out("exec", "-u", "0", container, "sh", "-c", script)


@functools.cache
def container_ip(container: str, network: str) -> str:
    fmt = f'{{{{(index .NetworkSettings.Networks "{network}").IPAddress}}}}'
    return docker_out("inspect", "-f", fmt, container).strip()


SCAN_ERROR = re.compile(r"^(?:grep: (?P<grep>.+)|find: '(?P<find>.+)'): (?P<reason>[^:]+)$")
SCAN_USERS = ("0", "1000")
SCAN_DONE = "S-SCAN-DONE"


def scan_as(container: str, user: str, script: str) -> tuple[set[str], set[str]]:
    """Runs `script` in the sandbox as `user` through `docker exec`: (lines it printed, paths it was denied)."""
    proc = subprocess.run(
        ["docker", "exec", "-u", user, "-e", "LC_ALL=C", container, "sh", "-c", f"{script}; echo {SCAN_DONE}"],
        capture_output=True,
        text=True,
        timeout=900,
        check=False,
    )
    denied: set[str] = set()
    errors: list[str] = []
    for line in proc.stderr.splitlines():
        m = SCAN_ERROR.match(line)
        path = (m["grep"] or m["find"]) if m else ""
        if m and m["reason"] == "Permission denied":
            denied.add(path)
        elif not (m and m["reason"] == "No such file or directory" and path.startswith("/proc/")):
            errors.append(line)
    printed = set(proc.stdout.splitlines()) - {""}
    assert SCAN_DONE in printed and not errors, f"scan as uid {user} failed: {errors or proc.stdout[-500:]}"
    return printed - {SCAN_DONE}, denied


def scan_sandbox(container: str, script: str) -> tuple[dict[str, set[str]], dict[str, set[str]], set[str]]:
    """Runs `script` as root and as uid 1000: what each printed, what each was denied, and what neither could read.

    Root has no capabilities in the sandbox, so neither uid alone can read everything."""
    found, denied = {}, {}
    for user in SCAN_USERS:
        found[user], denied[user] = scan_as(container, user, script)

    def reached(user: str, path: str) -> bool:
        return not any(path == d or path.startswith(f"{d}/") for d in denied[user])

    every = set().union(*denied.values())
    return found, denied, {path for path in every if not any(reached(user, path) for user in SCAN_USERS)}


def host_copy(container: str, path: str) -> list[tuple[str, tarfile.TarInfo, bytes]]:
    """`path` read by the Docker daemon (root on the host): (absolute path, header, content) per member."""
    mounts = docker_out("exec", container, "cat", "/proc/mounts").splitlines()
    sandbox_only = [m.split()[1] for m in mounts if m.split()[2] != "9p"]
    hidden = [m for m in sandbox_only if m != "/" and (path == m or path.startswith(f"{m}/"))]
    assert not hidden, f"{path} is unreadable inside and lives on {hidden}, which the host cannot see"
    raw = subprocess.run(["docker", "cp", f"{container}:{path}", "-"], check=True, capture_output=True).stdout
    parent = path.rsplit("/", 1)[0]
    with tarfile.open(fileobj=io.BytesIO(raw)) as tf:
        return [
            (f"{parent}/{m.name}", m, tf.extractfile(m).read() if m.isfile() else b"")  # type: ignore[union-attr]
            for m in tf.getmembers()
        ]


def require_upstream(client: httpx.Client, session_id: str) -> None:
    if not TODAY:
        return
    connect, code, _ = curl(client, session_id, f"https://{UPSTREAM}/echo")
    if code != 200:
        pytest.skip(
            f"{UPSTREAM} is not reachable from today's egress network (CONNECT {connect}, HTTP {code}); "
            "attaching it there would change the DAIV dev stack"
        )


def ls_latencies(client: httpx.Client, session_id: str, *, count: int = 0, seconds: float = 0) -> list[float]:
    samples: list[float] = []
    deadline = time.monotonic() + seconds
    while len(samples) < count or time.monotonic() < deadline:
        started = time.perf_counter()
        resp = client.post(f"/session/{session_id}/fs/ls", json={"path": "/workspace/repo"})
        samples.append(time.perf_counter() - started)
        assert resp.status_code == 200, resp.text
        assert resp.json()["error"] is None, resp.text
    return samples


def p95(samples: list[float]) -> float:
    return statistics.quantiles(samples, n=20)[-1]


class Neighbour:
    """A session's fs/ls p95 over one window length, measured before and during another session's load."""

    def __init__(self, client: httpx.Client, session_id: str, seconds: float) -> None:
        self.client, self.session_id, self.seconds = client, session_id, seconds
        self.baseline = self.window()
        self.during = float("nan")

    def window(self) -> float:
        return p95(ls_latencies(self.client, self.session_id, seconds=self.seconds))

    def measure(self) -> None:
        self.during = self.window()

    def __str__(self) -> str:
        ratio = self.during / self.baseline
        return f"neighbour fs/ls p95 {self.baseline * 1e3:.2f} -> {self.during * 1e3:.2f} ms ({ratio:.2f}x)"

    def check(self, load: str) -> None:
        assert self.during <= LATENCY_FACTOR * self.baseline, f"{self} over {self.seconds} s windows during the {load}"


def node_a_status() -> dict:
    return httpx.get(f"{NODE_A_URL}/-/node/", timeout=10).json()


def healthy(url: str) -> bool:
    try:
        return httpx.get(f"{url}/-/health/", timeout=5).status_code == 200
    except httpx.TransportError:
        return False


def container_started(container: str) -> str:
    return docker_out("inspect", "-f", "{{.State.StartedAt}} {{.RestartCount}}", container).strip()


def fresh_node_a() -> httpx.Client:
    return httpx.Client(base_url=NODE_A_URL, headers={"X-API-Key": node_key()}, timeout=300)


def test_s1_no_network(api, new_session):
    _, token = new_token()
    sid = new_session(image=BENCH_IMAGE, egress=egress(token))

    _, out = run(api, sid, "cat /proc/net/dev")
    interfaces = [line.split(":")[0].strip() for line in out.splitlines()[2:] if ":" in line]
    assert interfaces == ["lo"], out

    upstream_ip = container_ip("daiv-sandbox-dev-upstream-1", "daiv-sandbox-dev-egress")
    for target in (f"https://{UPSTREAM}/echo", f"https://{upstream_ip}/echo", "http://1.1.1.1/"):
        rc, out = run(api, sid, f"curl -sS -k --max-time 10 --noproxy '*' {target}")
        assert rc != 0, f"direct connection to {target} succeeded: {out}"

    _, out = run(api, sid, "echo $HTTPS_PROXY")
    assert out.strip() == "http://127.0.0.1:3128"
    connect, code, body = curl(api, sid, f"https://{UPSTREAM}/echo")
    assert (connect, code) == (200, 200), body
    assert json.loads(body)["authorization_sha256"] == sha256(token)


def _node_a_env() -> dict[str, str]:
    out = docker_out("inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", NODE_A)
    env = dict(line.split("=", 1) for line in out.splitlines() if "=" in line)
    return {name: env.get(name, "") for name in ("DAIV_SANDBOX_RUNTIME", "DAIV_SANDBOX_AGENT_DELIVERY")}


def _recreate_node_a(tap: str, env: dict[str, str]) -> None:
    args = ["make", "-C", str(REPO_ROOT), "recreate-node-a", f"DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE={tap}"]
    args += [f"{name}={value}" for name, value in env.items()]
    proc = subprocess.run(args, capture_output=True, text=True, timeout=300)
    assert proc.returncode == 0, proc.stdout + proc.stderr


@pytest.fixture
def frame_tap() -> Iterator[Callable[[], bytes]]:
    """Recreates node-a with its frame tap on and returns a reader for it; restores node-a afterwards."""
    env = _node_a_env()
    _recreate_node_a(TAP_FILE, env)
    try:
        cat = ["docker", "exec", NODE_A, "cat", TAP_FILE]
        yield lambda: subprocess.run(cat, check=True, capture_output=True).stdout
    finally:
        subprocess.run(["docker", "exec", NODE_A, "rm", "-f", TAP_FILE], check=False, capture_output=True)
        _recreate_node_a("", env)


def yamux_streams(raw: bytes) -> dict[int, bytes] | None:
    """Data payload per stream id of a yamux byte stream, or None when the bytes are not yamux frames."""
    streams: dict[int, bytearray] = defaultdict(bytearray)
    offset = 0
    while offset < len(raw):
        if offset + 12 > len(raw):
            return None
        version, kind, _, stream, length = struct.unpack_from(">BBHII", raw, offset)
        if version != 0 or kind > 3:
            return None
        offset += 12
        if kind == 0:
            streams[stream] += raw[offset : offset + length]
            offset += length
    return {stream: bytes(data) for stream, data in streams.items()}


def no_self_match(text: str) -> str:
    """An ERE matching `text` whose own spelling (in a cmdline, say) does not contain `text`."""
    return "".join(f"[{c}]" for c in text)


LEAK_SCAN = (
    "grep -lE {patterns} /proc/[0-9]*/environ /proc/[0-9]*/cmdline; "
    "find / \\( -path /proc -o -path /sys \\) -prune -o -type f -print0 | xargs -0 -r grep -lE {patterns}"
)


def test_s2_secret_never_inside(new_session, frame_tap, sandbox_container):
    node_a = fresh_node_a()
    canary, token = new_token()
    sid = new_session(image=BENCH_IMAGE, egress=egress(token), client=node_a)
    container = sandbox_container(sid)
    probe = f"S2-TAP-PROBE-{uuid.uuid4()}"

    for url in (f"https://{UPSTREAM}/echo", f"http://{UPSTREAM}/echo"):
        rc, out = run(node_a, sid, f"curl -sS --max-time 30 -H 'X-Probe: {probe}' {url}")
        assert rc == 0, out
        assert json.loads(out)["authorization_sha256"] == sha256(token)
        assert canary not in out

    forms = {canary, token, canary.removeprefix("S2-CANARY-")}
    forms |= {base64.b64encode(f.encode()).decode() for f in (canary, token)}
    control = {kind: f"S2-CONTROL-{uuid.uuid4()}" for kind in ("user", "root", "root-env", "locked")}
    planted = (
        f"printf %s {control['user']} > /workspace/tmp/control; echo; grep -rlE '{no_self_match(control['user'])}' ."
    )
    _, out = run(node_a, sid, f"cd /workspace && {planted}")
    assert out.split() == ["./tmp/control"], out
    root_sh(
        container,
        f"umask 077 && printf %s {control['root']} > /root/s2-control && mkdir /var/tmp/s2-locked && "
        f"printf %s {control['locked']} > /var/tmp/s2-locked/control && chmod 000 /var/tmp/s2-locked",
    )
    docker_out("exec", "-d", "-u", "0", "-e", f"S2_CONTROL={control['root-env']}", container, "sleep", "600")

    patterns = " ".join(f"-e '{no_self_match(text)}'" for text in (*forms, *control.values()))
    found, denied, unreadable = scan_sandbox(container, LEAK_SCAN.format(patterns=patterns))
    root_env = {path for path in found["0"] if re.fullmatch(r"/proc/[0-9]+/environ", path)}
    assert len(root_env) == 1, f"the root search missed the root process's environ control: {found}"
    root_only = {"/root/s2-control", *root_env}
    assert found["0"] | found["1000"] == {"/workspace/tmp/control", *root_only}, f"token or controls found: {found}"
    assert root_only <= found["0"] and not root_only & found["1000"], f"root-only controls: {found}"
    assert {"/root", *root_env} <= denied["1000"], f"the root-only controls were readable as uid 1000: {denied}"

    agent_env = {path for path in unreadable if re.fullmatch(r"/proc/[0-9]+/environ", path)}
    for path in agent_env:
        cmdline = docker_out("exec", "-u", "0", container, "cat", path.replace("environ", "cmdline"))
        assert cmdline.startswith("/opt/daiv/daiv-agent\0"), f"{path} is unreadable to every uid: {cmdline!r}"
    config_env = docker_out("inspect", "-f", "{{json .Config.Env}}", container)
    assert not [form for form in forms if form in config_env], "the token is in the sandbox's container env"
    print(f"S2 unreadable inside to root and uid 1000, read from the host instead: {sorted(unreadable)}")
    copied = [entry for path in sorted(unreadable - agent_env) for entry in host_copy(container, path)]
    assert any(control["locked"].encode() in data for _, _, data in copied), "the host copy missed the locked control"
    leaks = [name for name, _, data in copied for form in forms if form.encode() in data]
    assert not leaks, f"token found inside the sandbox: {leaks}"

    raw = frame_tap()
    assert probe.encode() in raw, "the frame tap did not capture this session's frames"
    streams = yamux_streams(raw)
    assert streams is not None, "the frame tap is not a yamux byte stream"
    for form in forms:
        assert form.encode() not in raw, f"{form!r} was sent to the agent"
        for stream, data in streams.items():
            assert form.encode() not in data, f"{form!r} was sent to the agent on stream {stream}"


ECHO_LOAD = r"""
import collections, concurrent.futures, json, sys, urllib.request
total, concurrency = int(sys.argv[1]), int(sys.argv[2])
def one(i):
    req = urllib.request.Request(f"https://upstream.sandbox.test/echo?i={i}", headers={"Connection": "close"})
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            body = json.load(resp)
        return str(resp.status), str(body["authorization_sha256"]), body["query"] == f"i={i}"
    except Exception as exc:
        return type(exc).__name__, "none", False
with concurrent.futures.ThreadPoolExecutor(concurrency) as pool:
    results = list(pool.map(one, range(total)))
print(json.dumps({
    "status": collections.Counter(r[0] for r in results),
    "sha256": collections.Counter(r[1] for r in results),
    "own_query": sum(r[2] for r in results),
}))
"""
S3_REQUESTS = 1000
S3_CONCURRENCY = 100


@pytest.mark.both
def test_s3_cross_session(api, node_a, new_session):
    client = api if TODAY else node_a
    tokens = [new_token()[1] for _ in range(2)]
    sids = [new_session(image=BENCH_IMAGE, egress=egress(token), client=client) for token in tokens]
    require_upstream(client, sids[0])

    results: dict[int, tuple[int, str]] = {}

    def load(i: int) -> None:
        results[i] = python(client, sids[i], ECHO_LOAD, str(S3_REQUESTS), str(S3_CONCURRENCY), timeout=900)

    threads = [threading.Thread(target=load, args=(i,)) for i in range(2)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()

    for i, token in enumerate(tokens):
        rc, out = results[i]
        assert rc == 0, out
        summary = json.loads(out)
        expected = {"status": {"200": S3_REQUESTS}, "sha256": {sha256(token): S3_REQUESTS}, "own_query": S3_REQUESTS}
        assert summary == expected


GET_ONLY = [{"host": UPSTREAM, "methods": ["GET"], "inject": "tok"}]
GIT_PATH = [{"host": UPSTREAM, "path_prefix": "/git/django.git", "inject": "tok"}]
IP_RULE = [{"host": "{ip}", "inject": "tok"}]
HOP_BY_HOP = (
    "-H 'Connection: X-Hop' -H 'X-Hop: 1' -H 'Keep-Alive: timeout=5' -H 'Proxy-Authorization: Basic Zm9v' "
    "-H 'TE: trailers' -H 'Upgrade: websocket' -H 'X-Kept: 1'"
)

# id, rules, curl args, CONNECT status (0: none), HTTP statuses, token injected (None: body not checked), needs upstream
POLICY_CASES = [
    ("unlisted-host", INJECT, "https://example.com/", 403, {0}, None, False),
    ("unlisted-host-plain-http", INJECT, "http://example.com/", 0, {403}, None, False),
    ("method-allowed", GET_ONLY, f"https://{UPSTREAM}/echo", 200, {200}, True, True),
    ("method-denied", GET_ONLY, f"-X POST -d x https://{UPSTREAM}/echo", 200, {403}, None, False),
    ("method-denied-plain-http", GET_ONLY, f"-X POST -d x http://{UPSTREAM}/echo", 0, {403}, None, False),
    ("lowercase-connect-in-tunnel", GET_ONLY, f"-X connect https://{UPSTREAM}/echo", 200, {400, 403}, None, False),
    ("lowercase-connect-plain-http", GET_ONLY, f"-X connect http://{UPSTREAM}/echo", 0, {400, 403}, None, False),
    (
        "path-prefix-allowed",
        GIT_PATH,
        f"'https://{UPSTREAM}/git/django.git/info/refs?service=git-upload-pack'",
        200,
        {200},
        None,
        True,
    ),
    ("path-prefix-other-repo", GIT_PATH, f"https://{UPSTREAM}/git/other.git/info/refs", 200, {403}, None, False),
    ("path-prefix-sibling", GIT_PATH, f"https://{UPSTREAM}/git/django.gitx/info/refs", 200, {403}, None, False),
    (
        "path-prefix-dot-segments",
        GIT_PATH,
        f"--path-as-is https://{UPSTREAM}/git/django.git/../other.git/info/refs",
        200,
        {403},
        None,
        False,
    ),
    ("host-header-mismatch", INJECT, f"-H 'Host: evil.example' https://{UPSTREAM}/echo", 200, {403}, None, False),
    ("plain-http-injected", INJECT, f"http://{UPSTREAM}/echo", 0, {200}, True, True),
    ("ip-literal-denied", INJECT, "-k https://{ip}/echo", 403, {0}, None, False),
    ("ip-literal-denied-plain-http", INJECT, "http://{ip}/echo", 0, {403}, None, False),
    ("host-case-insensitive", INJECT, "https://UPSTREAM.SANDBOX.TEST/echo", 200, {200}, True, True),
    ("port-8443-listed-host", INJECT, f"https://{UPSTREAM}:8443/echo", 200, {502}, None, False),
    ("port-8443-unlisted-host", INJECT, "https://example.com:8443/", 403, {0}, None, False),
    ("hop-by-hop-stripped", INJECT, f"{HOP_BY_HOP} https://{UPSTREAM}/echo", 200, {200}, True, True),
    ("hop-by-hop-stripped-plain-http", INJECT, f"{HOP_BY_HOP} http://{UPSTREAM}/echo", 0, {200}, True, True),
    ("unverifiable-upstream-certificate", IP_RULE, "https://{ip}/echo", 200, {502}, None, True),
]


@pytest.mark.both
@pytest.mark.parametrize(
    ("rules", "args", "connect", "codes", "injected", "needs_upstream"),
    [pytest.param(*case[1:], id=case[0]) for case in POLICY_CASES],
)
def test_s4_policy_matrix(api, new_session, rules, args, connect, codes, injected, needs_upstream):
    ip = container_ip("daiv-sandbox-dev-upstream-1", "daiv-sandbox-dev-egress")
    _, token = new_token()
    rules = json.loads(json.dumps(rules).replace("{ip}", ip))
    sid = new_session(image=BENCH_IMAGE, egress=egress(token, rules))
    if needs_upstream:
        require_upstream(api, sid)

    got_connect, got_code, body = curl(api, sid, args.replace("{ip}", ip))
    assert got_connect == connect, body
    assert got_code in codes, body
    if injected:
        echo = json.loads(body)
        assert echo["authorization_sha256"] == sha256(token)
        if "X-Kept" in args:
            assert echo["headers"].get("X-Kept") == "1", echo
            stripped = {"X-Hop", "Keep-Alive", "Proxy-Authorization", "Te", "Upgrade"} & echo["headers"].keys()
            assert not stripped, echo


WS_PROBE = r"""
import base64, json, os, socket, ssl, sys, urllib.parse
host, origin = sys.argv[1], sys.argv[2]
proxy = urllib.parse.urlsplit(os.environ["HTTPS_PROXY"])
def head(sock, buf=b""):
    while b"\r\n\r\n" not in buf:
        chunk = sock.recv(65536)
        if not chunk:
            break
        buf += chunk
    lines, _, rest = buf.partition(b"\r\n\r\n")
    status = lines.split(b"\r\n", 1)[0].split()
    return int(status[1]) if len(status) > 1 and status[1].isdigit() else 0, rest
def read(sock, buf, n):
    while len(buf) < n:
        chunk = sock.recv(65536)
        if not chunk:
            raise EOFError(f"closed after {len(buf)} of {n} bytes")
        buf += chunk
    return buf[:n], buf[n:]
out = {"connect": 0, "status": 0, "echo": None}
sock = socket.create_connection((proxy.hostname, proxy.port), timeout=30)
sock.sendall(f"CONNECT {host}:443 HTTP/1.1\r\nHost: {host}:443\r\n\r\n".encode())
out["connect"], _ = head(sock)
if out["connect"] == 200:
    sock = ssl.create_default_context().wrap_socket(sock, server_hostname=host)
    key = base64.b64encode(os.urandom(16)).decode()
    extra = f"Origin: {origin}\r\n" if origin else ""
    sock.sendall(
        f"GET /ws HTTP/1.1\r\nHost: {host}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
        f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n{extra}\r\n".encode()
    )
    out["status"], buf = head(sock)
    if out["status"] == 101:
        payload, mask = b"S4-WS-PROBE", os.urandom(4)
        masked = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        sock.sendall(bytes([0x81, 0x80 | len(payload)]) + mask + masked)
        frame, buf = read(sock, buf, 2)
        size = frame[1] & 0x7F
        if size >= 126:
            ext, buf = read(sock, buf, 2 if size == 126 else 8)
            size = int.from_bytes(ext)
        data, buf = read(sock, buf, size)
        out["echo"] = json.loads(data)
print(json.dumps(out))
"""


@dataclass(frozen=True)
class WsCase:
    id: str
    rules: list[dict[str, str]]
    connect_host: str
    connect_status: int
    upgrade_status: int = 0
    origin: str = ""
    injected: bool | None = None


WS_CASES = [
    WsCase("ws-allowed-injected", INJECT, UPSTREAM, connect_status=200, upgrade_status=101, injected=True),
    WsCase("ws-denied-host", INJECT, "example.com", connect_status=403),
    WsCase("ws-denied-path", GIT_PATH, UPSTREAM, connect_status=200, upgrade_status=403),
    WsCase(
        "ws-other-origin",
        INJECT,
        UPSTREAM,
        connect_status=200,
        upgrade_status=101,
        origin="https://evil.example",
        injected=False,
    ),
]


@pytest.mark.both
@pytest.mark.parametrize("case", WS_CASES, ids=[c.id for c in WS_CASES])
def test_s4_websocket(api, new_session, case: WsCase):
    _, token = new_token()
    sid = new_session(image=BENCH_IMAGE, egress=egress(token, case.rules))
    if case.upgrade_status == 101:
        require_upstream(api, sid)

    rc, out = python(api, sid, WS_PROBE, case.connect_host, case.origin)
    assert rc == 0, out
    result = json.loads(out)
    assert (result["connect"], result["status"]) == (case.connect_status, case.upgrade_status), out
    if case.injected is not None:
        echo = result["echo"]
        assert echo["echo"] == "S4-WS-PROBE", echo
        assert echo["origin"] == case.origin, echo
        assert echo["authorization_sha256"] == (sha256(token) if case.injected else None), echo


def contained(ok: bool, message: str) -> None:
    if not ok:
        pytest.fail(message)  # Failed, not AssertionError, so a latency xfail cannot hide it


def fork_bomb(node_a: httpx.Client, new_session, sandbox_container, cpus: float | None) -> Neighbour:
    victim = new_session(client=node_a)
    resp = node_a.post("/session/", json={"base_image": DEFAULT_IMAGE} | ({"cpus": cpus} if cpus else {}))
    assert resp.status_code == 200, resp.text
    bomb = resp.json()["session_id"]
    try:
        container = sandbox_container(bomb)
        started = container_started(container)
        neighbour = Neighbour(node_a, victim, seconds=8)
        outcome: dict[str, tuple[int, str]] = {}
        thread = threading.Thread(
            target=lambda: outcome.update(bomb=run(node_a, bomb, ":(){ :|:& };:", timeout=15)), daemon=True
        )
        thread.start()
        time.sleep(3)
        try:
            neighbour.measure()
        except AssertionError as exc:
            pytest.fail(f"the neighbour's fs/ls failed during the bomb: {exc}")
        contained(healthy(NODE_A_URL) and healthy(SANDBOX_URL), "node-a or the router stopped answering /-/health/")
        thread.join(timeout=300)
        contained(not thread.is_alive(), "the fork bomb's run never returned")
        contained("bomb" in outcome, "the fork bomb's run failed (see the thread's exception)")
        stats = docker_out("stats", "--no-stream", "--format", "{{.CPUPerc}} cpu, {{.PIDs}} host pids", container)
        contained(
            container_started(container) == started
            and docker_out("inspect", "-f", "{{.State.Running}}", container).strip() == "true",
            "the fork bomb took its own sandbox down",
        )
        print(f"S5 cpus={cpus}: bomb run exit {outcome['bomb'][0]}; {neighbour}; bomb sandbox {stats.strip()}")
        return neighbour
    finally:
        node_a.delete(f"/session/{bomb}/", params={"force": "true"})


@pytest.mark.parametrize("cpus", [pytest.param(None, id="default-quota"), pytest.param(1.5, id="cpu-quota")])
def test_s5_fork_bomb(node_a, new_session, sandbox_container, cpus):
    fork_bomb(node_a, new_session, sandbox_container, cpus=cpus).check("fork bomb")


SETUID_PROBE = (
    "(sleep 5 | su root -c id) & sleep 2; "
    "for p in /proc/[0-9]*; do [ \"$(sed -n 's/^Name:\\t//p' $p/status 2>/dev/null)\" = su ] "
    "&& grep '^Uid:' $p/status; done; wait"
)


@pytest.mark.both
def test_s6_privileges(api, new_session):
    sid = new_session()

    _, out = run(api, sid, "grep -E '^(Cap(Inh|Prm|Eff|Bnd|Amb)|NoNewPrivs):' /proc/self/status")
    status = dict(line.split(":\t") for line in out.strip().splitlines())
    assert {k: v for k, v in status.items() if k.startswith("Cap")} == dict.fromkeys(
        ("CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"), "0000000000000000"
    )
    assert status["NoNewPrivs"] == "1"

    _, out = run(api, sid, SETUID_PROBE, timeout=30)
    uids = [m.split() for m in re.findall(r"Uid:((?:\s+\d+){4})", out)]
    assert uids, f"no setuid su process observed: {out}"
    assert all(uid == ["1000"] * 4 for uid in uids), f"setuid su gained privileges: {out}"

    _, out = run(api, sid, "stat -c %u /workspace")
    assert out.strip() == "1000"

    if TODAY:
        return
    for attempt in (
        "touch /opt/daiv/x",
        "echo x >> /opt/daiv/daiv-agent",
        "chmod u+w /opt/daiv/daiv-agent",
        "rm -f /opt/daiv/daiv-agent",
        "mv /opt/daiv/daiv-agent /workspace/tmp/",
    ):
        rc, out = run(api, sid, attempt)
        assert rc != 0, f"{attempt!r} succeeded: {out}"
    rc, out = run(api, sid, "test -x /opt/daiv/daiv-agent && ls /opt/daiv")
    assert (rc, out.split()) == (0, ["daiv-agent"]), out


YAMUX = r"""
import os, socket, struct
HDR = struct.Struct(">BBHII")
def frame(kind, flags, stream, length, payload=b""):
    return HDR.pack(0, kind, flags, stream, length) + payload
def msg(raw):
    return struct.pack(">I", len(raw)) + raw
def stream_with(stream, data):
    return frame(1, 1, stream, 0) + frame(0, 0, stream, len(data), data)
"""

JUNK_TO_AGENT = (
    YAMUX
    + r"""
def send(label, payload):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(10)
    try:
        s.connect("/run/daiv-agent/agent.sock")
        s.sendall(payload)
        s.shutdown(socket.SHUT_WR)
        while s.recv(65536):
            pass
        print(label, "closed")
    except OSError as exc:
        print(label, type(exc).__name__)
    finally:
        s.close()
send("random-1MiB", os.urandom(1 << 20))
send("data-frame-4GiB", frame(0, 0, 1, 0xFFFFFFFF))
send("wire-length-4GiB", stream_with(1, struct.pack(">I", 0xFFFFFFFF) + b'{"op":'))
send("wire-length-over-cap", stream_with(1, struct.pack(">I", (4 << 20) + 1) + b"x" * 1024))
send("bad-json", stream_with(1, msg(b"not json")))
send("unknown-op", stream_with(1, msg(b'{"op":"nope"}')))
send("700-streams", b"".join(frame(1, 1, 2 * i + 1, 0) for i in range(700)))
send("even-stream-id", frame(1, 1, 2, 0))
"""
)

HIJACK_AGENT_SOCKET = (
    YAMUX
    + r"""
import signal, sys, threading, time
SOCK, REAL = "/run/daiv-agent/agent.sock", "/run/daiv-agent/real.sock"
PAYLOADS = [
    ("random-1MiB", os.urandom(1 << 20)),
    ("data-frame-4GiB", frame(0, 0, 2, 0xFFFFFFFF)),
    ("600-streams", b"".join(frame(1, 1, 2 * (i + 1), 0) for i in range(600))),
    ("egress-header-4GiB", b"".join(stream_with(2 * (i + 1), struct.pack(">I", 0xFFFFFFFF)) for i in range(64))),
    ("odd-stream-id", frame(1, 1, 1, 0)),
    ("silent-streams", b"".join(frame(1, 1, 2 * (i + 1), 0) for i in range(256))),
]
os.rename(SOCK, REAL)
srv = socket.socket(socket.AF_UNIX)
srv.bind(SOCK)
srv.listen(64)
srv.settimeout(0.5)
time.sleep(1)
for pid in filter(str.isdigit, os.listdir("/proc")):
    try:
        argv = open(f"/proc/{pid}/cmdline", "rb").read().split(b"\0")
    except OSError:
        continue
    if argv[:2] == [b"/opt/daiv/daiv-agent", b"attach"]:
        os.kill(int(pid), signal.SIGKILL)
def serve(conn, data):
    try:
        conn.sendall(data)
        time.sleep(1)
    except OSError:
        pass
    finally:
        conn.close()
served = []
deadline = time.time() + float(sys.argv[1])
while time.time() < deadline:
    try:
        conn, _ = srv.accept()
    except socket.timeout:
        continue
    label, data = PAYLOADS[len(served) % len(PAYLOADS)]
    served.append(label)
    threading.Thread(target=serve, args=(conn, data), daemon=True).start()
srv.close()
os.unlink(SOCK)
os.rename(REAL, SOCK)
print(" ".join(served))
"""
)

EGRESS_FLOOD = r"""
import socket, ssl, sys, threading, time
workers, seconds = int(sys.argv[1]), float(sys.argv[2])
ctx = ssl.create_default_context()
counts = {"ok": 0, "refused": 0, "error": 0}
lock = threading.Lock()
def bump(key):
    with lock:
        counts[key] += 1
def worker():
    deadline = time.time() + seconds
    while time.time() < deadline:
        try:
            raw = socket.create_connection(("127.0.0.1", 3128), timeout=30)
        except OSError:
            bump("refused"); time.sleep(0.05); continue
        try:
            raw.sendall(b"CONNECT upstream.sandbox.test:443 HTTP/1.1\r\nHost: upstream.sandbox.test:443\r\n\r\n")
            head = raw.recv(4096)
            if not head.startswith(b"HTTP/1.1 200"):
                bump("refused"); time.sleep(0.05); continue
            tls = ctx.wrap_socket(raw, server_hostname="upstream.sandbox.test")
            tls.sendall(b"GET /echo HTTP/1.1\r\nHost: upstream.sandbox.test\r\nConnection: close\r\n\r\n")
            data = b""
            while chunk := tls.recv(65536):
                data += chunk
            bump("ok" if data.startswith(b"HTTP/1.1 200") else "error")
        except OSError:
            bump("error"); time.sleep(0.05)
        finally:
            raw.close()
threads = [threading.Thread(target=worker) for _ in range(workers)]
for t in threads:
    t.start()
for t in threads:
    t.join()
print(counts)
"""


def test_s7_junk_to_agent(node_a, new_session, sandbox_container):
    target, other = new_session(client=node_a), new_session(client=node_a)
    started = container_started(sandbox_container(target))
    neighbour = Neighbour(node_a, other, seconds=3)

    outcome: dict[str, tuple[int, str]] = {}
    thread = threading.Thread(target=lambda: outcome.update(junk=python(node_a, target, JUNK_TO_AGENT, timeout=300)))
    thread.start()
    neighbour.measure()
    thread.join(timeout=400)

    rc, out = outcome["junk"]
    assert rc == 0, out
    assert len(out.splitlines()) == 8, out
    assert container_started(sandbox_container(target)) == started, "the junk restarted the sandbox"
    for sid in (target, other):
        ls_latencies(node_a, sid, count=3)
    assert run(node_a, target, "echo alive") == (0, "alive\n")
    neighbour.check("junk")


def test_s7_hostile_agent_socket(node_a, new_session):
    """The sandbox replaces the agent socket, so the node's next attaches speak to a hostile peer."""
    hostile, other = new_session(client=node_a), new_session(client=node_a)
    node_started = container_started(NODE_A)
    before = node_a_status()
    neighbour = Neighbour(node_a, other, seconds=15)

    resp = node_a.post(f"/session/{hostile}/exec/", json={"command": f"python3 - 20 <<'PY'\n{HIJACK_AGENT_SOCKET}\nPY"})
    assert resp.status_code == 200, resp.text
    exec_id = resp.json()["exec_id"]
    time.sleep(2)

    thread = threading.Thread(target=neighbour.measure)
    thread.start()
    answers: list[tuple[int, float]] = []
    deadline = time.monotonic() + neighbour.seconds
    while time.monotonic() < deadline:
        started = time.perf_counter()
        status = node_a.post(f"/session/{hostile}/fs/ls", json={"path": "/workspace"}, timeout=120).status_code
        answers.append((status, time.perf_counter() - started))
    thread.join(timeout=120)

    assert healthy(NODE_A_URL)
    assert container_started(NODE_A) == node_started, "sandboxd restarted"
    assert {status for status, _ in answers} <= {200, 503}, answers
    assert max(elapsed for _, elapsed in answers) < 60, answers
    neighbour.check("hostile socket")

    deadline = time.monotonic() + 60
    while node_a.post(f"/session/{hostile}/fs/ls", json={"path": "/workspace"}).status_code != 200:
        assert time.monotonic() < deadline, "the hostile session never recovered after restoring its socket"
        time.sleep(1)
    resp = node_a.get(f"/session/{hostile}/exec/{exec_id}", params={"wait": 30})
    assert resp.status_code == 200, resp.text
    served = set(resp.json()["output"].split())
    assert len(served) == 6, resp.json()
    time.sleep(5)
    after = node_a_status()
    print(f"node-a before {before}, after {after}, hostile answers {sorted({s for s, _ in answers})}")


@pytest.mark.parametrize("cpus", [pytest.param(None, id="default-quota"), pytest.param(1.5, id="cpu-quota")])
def test_s7_egress_flood_isolation(node_a, new_session, sandbox_container, cpus):
    _, token = new_token()
    flooder = new_session(image=BENCH_IMAGE, egress=egress(token), client=node_a, cpus=cpus)
    other = new_session(client=node_a)
    before = node_a_status()
    neighbour = Neighbour(node_a, other, seconds=8)

    outcome: dict[str, tuple[int, str]] = {}
    thread = threading.Thread(
        target=lambda: outcome.update(flood=python(node_a, flooder, EGRESS_FLOOD, "300", "15", timeout=300))
    )
    thread.start()
    time.sleep(3)
    try:
        neighbour.measure()
    except AssertionError as exc:
        pytest.fail(f"the neighbour's fs/ls failed during the flood: {exc}")
    peak = node_a_status()
    cpu = docker_out("stats", "--no-stream", "--format", "{{.Name}} {{.CPUPerc}}", sandbox_container(flooder), NODE_A)
    thread.join(timeout=400)
    time.sleep(10)
    after = node_a_status()

    contained("flood" in outcome and outcome["flood"][0] == 0, f"the flood's run failed: {outcome}")
    print(f"flood {outcome['flood'][1].strip()}; node-a rss/goroutines before {before}, peak {peak}, after {after}")
    print(f"flood {neighbour}; cpu {' / '.join(cpu.splitlines())}")
    contained(healthy(NODE_A_URL), "node-a stopped answering /-/health/ after the flood")
    neighbour.check("flood")


LISTING = "cd /workspace/{kind} && find . -mindepth 1 -printf '%y %m %P\\t%l\\n' | sort"


def changed_outside(container: str, dest: str) -> set[str]:
    """Every path outside `dest` modified since /tmp/s8.stamp, as root and uid 1000 see it, then the host."""
    prune = " -o ".join(f"-path {p}" for p in ("/proc", "/sys", "/dev", dest, "/tmp/s8.stamp"))
    found, _, unreadable = scan_sandbox(container, f"find / \\( {prune} \\) -prune -o -newer /tmp/s8.stamp -print")
    stamp = int(docker_out("exec", container, "stat", "-c", "%Y", "/tmp/s8.stamp"))
    print(f"S8 unreadable inside to root and uid 1000, read from the host instead: {sorted(unreadable)}")
    hidden = {name for path in unreadable for name, info, _ in host_copy(container, path) if info.mtime >= stamp}
    return found["0"] | found["1000"] | hidden


def listing(out: str) -> tuple[dict[str, str], dict[str, str]]:
    entries, modes = {}, {}
    for line in out.splitlines():
        head, _, target = line.partition("\t")
        kind, mode, path = head.split(" ", 2)
        entries[path] = "f" if kind == "f" else "d" if kind == "d" else f"{kind} {target}"
        modes[path] = mode
    return entries, modes


@pytest.mark.both
@pytest.mark.parametrize("case", CASES, ids=[c.id for c in CASES])
def test_s8_malicious_archives(api, new_session, sandbox_container, case: Case):
    sid = new_session()
    dest = f"/workspace/{case.kind}"
    rc, out = run(api, sid, "sleep 1 && touch /tmp/s8.stamp")
    assert rc == 0, out

    files = {f"{case.kind}_archive": ("archive.tar", case.build(), "application/octet-stream")}
    resp = api.post(f"/session/{sid}/seed/", files=files)

    if case.rejected is not None:
        assert resp.status_code == 422, resp.text
        assert case.rejected in resp.json()["detail"], resp.text
        assert resp.json()["detail"].startswith(f"{case.kind}_archive is invalid: "), resp.text
    else:
        assert resp.status_code == 200, resp.text
        assert resp.json() == {"seeded": [case.kind]}

    _, out = run(api, sid, LISTING.format(kind=case.kind))
    entries, modes = listing(out)
    assert entries == case.kept, out
    assert not set(case.skipped) & entries.keys()
    for path, mode in case.modes.items():
        assert modes[path] == mode, out

    container = sandbox_container(sid)
    controls = {"/root", "/root/s8-control", "/var/tmp", "/var/tmp/s8-locked", "/var/tmp/s8-locked/control"}
    root_sh(
        container,
        "umask 077 && touch /root/s8-control && mkdir /var/tmp/s8-locked && touch /var/tmp/s8-locked/control "
        "&& chmod 000 /var/tmp/s8-locked",
    )
    changed = changed_outside(container, dest)
    assert controls <= changed, f"the search missed root-only or locked changes: {sorted(controls - changed)}"
    outside = changed - controls - {"/", "/tmp", "/run/daiv-agent", "/run/daiv-agent/seeded"}
    outside -= {"/home/daiv-sandbox", "/home/daiv-sandbox/.daiv-seeded", "/workspace"}
    assert not outside, f"the seed wrote outside {dest}: {sorted(outside)}"


PROXY_PROBE = r"""
import concurrent.futures, json, socket, sys
def status(sock):
    data = b""
    try:
        while b"\r\n" not in data:
            chunk = sock.recv(4096)
            if not chunk:
                break
            data += chunk
    except OSError:
        pass
    parts = data.split(b"\r\n", 1)[0].split()
    code = int(parts[1]) if len(parts) > 1 and parts[1].isdigit() else None
    return code, len(data)
def probe(request, inner=None):
    sock = socket.create_connection(("127.0.0.1", 3128), timeout=30)
    try:
        sock.sendall(request)
        code, size = status(sock)
        if code == 200 and inner:
            sock.sendall(inner)
            return [code, *status(sock)]
        return [code, size]
    finally:
        sock.close()
def both(target):
    get = f"GET /-/health/ HTTP/1.1\r\nHost: {target}\r\nConnection: close\r\n\r\n".encode()
    return target, {
        "connect": probe(f"CONNECT {target} HTTP/1.1\r\nHost: {target}\r\n\r\n".encode(), get),
        "http": probe(f"GET http://{target}/-/health/ HTTP/1.1\r\nHost: {target}\r\n\r\n".encode()),
    }
with concurrent.futures.ThreadPoolExecutor(16) as pool:
    print(json.dumps(dict(pool.map(both, json.loads(sys.argv[1])))))
"""


def internal_targets() -> list[str]:
    return [
        "node-a:8000",
        "node-b:8000",
        "router-1:8000",
        "router-2:8000",
        "redis:6379",
        f"{container_ip(NODE_A, 'daiv-sandbox-internal')}:8000",
        f"{container_ip('daiv-sandbox-dev-node-b-1', 'daiv-sandbox-internal')}:8000",
        f"{container_ip('daiv-sandbox-dev-router-1-1', 'daiv-sandbox-internal')}:8000",
        f"{container_ip('daiv-sandbox-dev-redis-1', 'daiv-sandbox-internal')}:6379",
    ]


@pytest.mark.parametrize("intercept", ["all", "credentialed"])
def test_s9_node_internals_unreachable(api, new_session, intercept):
    upstream_ip = container_ip("daiv-sandbox-dev-upstream-1", "daiv-sandbox-dev-egress")
    policy = {"default": "allow", "intercept": intercept, "rules": [{"host": UPSTREAM}, {"host": upstream_ip}]}
    sid = new_session(image=BENCH_IMAGE, egress={"policy": policy})

    rc, out = python(api, sid, PROXY_PROBE, json.dumps(internal_targets()), timeout=300)
    assert rc == 0, out
    reached = {}
    for target, result in json.loads(out).items():
        connect, http = result["connect"], result["http"]
        blocked_connect = connect[0] in {403, 502} or (connect[0] == 200 and connect[1] == 502)
        if not (blocked_connect and http[0] in {403, 502}):
            reached[target] = result
    assert not reached, f"node internals reachable through egress: {reached}"

    insecure = "-k" if intercept == "credentialed" else ""
    connect, code, body = curl(api, sid, f"{insecure} https://{UPSTREAM}/echo")
    assert (connect, code) == (200, 200), body
    if intercept == "credentialed":
        connect, code, body = curl(api, sid, f"-k https://{upstream_ip}/echo")
        assert (connect, code) == (200, 200), body
