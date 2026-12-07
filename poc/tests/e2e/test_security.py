"""Security checks S1-S9 (spec §7) against the compose stack; S3, S4, S6 and S8 also run against today's service.

No test hands a token to a sandbox: secrets go only into the session's egress config, and the echo upstream
reports a sha256 of the Authorization it received, never the value.
"""

import base64
import functools
import hashlib
import json
import os
import re
import statistics
import struct
import subprocess
import threading
import time
import uuid
from collections import defaultdict
from typing import TYPE_CHECKING

import httpx
import pytest

from .conftest import BENCH_IMAGE, DEFAULT_IMAGE, NODE_A_URL, POC_URL, REPO_ROOT, TARGET, node_key
from .malicious_tars import CASES, Case

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

TODAY = TARGET == "today"
UPSTREAM = "upstream.poc.test"
NODE_A = "poc-node-a-1"
TAP_FILE = "/var/lib/poc/tap.bin"
INJECT = [{"host": UPSTREAM, "inject": "tok"}]
LATENCY_FACTOR = 2
RUNTIME = os.environ.get("POC_RUNTIME") or "runsc"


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


@functools.cache
def container_ip(container: str, network: str) -> str:
    fmt = f'{{{{(index .NetworkSettings.Networks "{network}").IPAddress}}}}'
    return docker_out("inspect", "-f", fmt, container).strip()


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


# --- S1 ---------------------------------------------------------------------------------------------------------


def test_s1_no_network(api, new_session):
    _, token = new_token()
    sid = new_session(image=BENCH_IMAGE, egress=egress(token))

    _, out = run(api, sid, "cat /proc/net/dev")
    interfaces = [line.split(":")[0].strip() for line in out.splitlines()[2:] if ":" in line]
    assert interfaces == ["lo"], out

    upstream_ip = container_ip("poc-poc-upstream-1", "poc-egress")
    for target in (f"https://{UPSTREAM}/echo", f"https://{upstream_ip}/echo", "http://1.1.1.1/"):
        rc, out = run(api, sid, f"curl -sS -k --max-time 10 --noproxy '*' {target}")
        assert rc != 0, f"direct connection to {target} succeeded: {out}"

    _, out = run(api, sid, "echo $HTTPS_PROXY")
    assert out.strip() == "http://127.0.0.1:3128"
    connect, code, body = curl(api, sid, f"https://{UPSTREAM}/echo")
    assert (connect, code) == (200, 200), body
    assert json.loads(body)["authorization_sha256"] == sha256(token)


# --- S2 ---------------------------------------------------------------------------------------------------------


def _node_a_env() -> dict[str, str]:
    out = docker_out("inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", NODE_A)
    env = dict(line.split("=", 1) for line in out.splitlines() if "=" in line)
    return {name: env.get(name, "") for name in ("POC_RUNTIME", "POC_AGENT_DELIVERY")}


def _recreate_node_a(tap: str, env: dict[str, str]) -> None:
    args = ["make", "-C", str(REPO_ROOT / "poc"), "recreate-node-a", f"POC_FRAME_TAP_FILE={tap}"]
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


def test_s2_secret_never_inside(new_session, frame_tap):
    node_a = fresh_node_a()
    canary, token = new_token()
    sid = new_session(image=BENCH_IMAGE, egress=egress(token), client=node_a)
    probe = f"S2-TAP-PROBE-{uuid.uuid4()}"

    for url in (f"https://{UPSTREAM}/echo", f"http://{UPSTREAM}/echo"):
        rc, out = run(node_a, sid, f"curl -sS --max-time 30 -H 'X-Probe: {probe}' {url}")
        assert rc == 0, out
        assert json.loads(out)["authorization_sha256"] == sha256(token)
        assert canary not in out

    control = f"S2-CONTROL-{uuid.uuid4()}"
    planted = f"printf %s {control} > /workspace/tmp/control; echo; grep -rlE '{no_self_match(control)}' /workspace"
    _, out = run(node_a, sid, planted)
    assert out.split() == ["/workspace/tmp/control"], out

    pattern = no_self_match(canary.removeprefix("S2-CANARY-"))
    search = (
        f"grep -lE '{pattern}' /proc/[0-9]*/environ /proc/[0-9]*/cmdline 2>/dev/null; "
        f"grep -rlE --devices=skip --exclude-dir=proc --exclude-dir=sys '{pattern}' / 2>/dev/null; echo searched"
    )
    _, out = run(node_a, sid, search, timeout=900)
    assert out.split() == ["searched"], f"token found inside the sandbox: {out}"

    raw = frame_tap()
    assert probe.encode() in raw, "the frame tap did not capture this session's frames"
    streams = yamux_streams(raw)
    assert streams is not None, "the frame tap is not a yamux byte stream"
    forms = {canary, token, canary.removeprefix("S2-CANARY-")}
    forms |= {base64.b64encode(f.encode()).decode() for f in (canary, token)}
    for form in forms:
        assert form.encode() not in raw, f"{form!r} was sent to the agent"
        for stream, data in streams.items():
            assert form.encode() not in data, f"{form!r} was sent to the agent on stream {stream}"


# --- S3 ---------------------------------------------------------------------------------------------------------

ECHO_LOAD = r"""
import collections, concurrent.futures, json, sys, urllib.request
total, concurrency = int(sys.argv[1]), int(sys.argv[2])
def one(i):
    req = urllib.request.Request(f"https://upstream.poc.test/echo?i={i}", headers={"Connection": "close"})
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


# --- S4 ---------------------------------------------------------------------------------------------------------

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
    ("host-case-insensitive", INJECT, "https://UPSTREAM.POC.TEST/echo", 200, {200}, True, True),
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
    ip = container_ip("poc-poc-upstream-1", "poc-egress")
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


# --- S5 ---------------------------------------------------------------------------------------------------------


def contained(ok: bool, message: str) -> None:
    if not ok:
        pytest.fail(message)  # Failed, not AssertionError, so a latency xfail cannot hide it


def fork_bomb(node_a: httpx.Client, new_session, sandbox_container, cpus: float | None) -> tuple[float, float]:
    victim = new_session(client=node_a)
    resp = node_a.post("/session/", json={"base_image": DEFAULT_IMAGE} | ({"cpus": cpus} if cpus else {}))
    assert resp.status_code == 200, resp.text
    bomb = resp.json()["session_id"]
    try:
        container = sandbox_container(bomb)
        started = container_started(container)
        baseline = ls_latencies(node_a, victim, count=100)
        outcome: dict[str, tuple[int, str]] = {}
        thread = threading.Thread(
            target=lambda: outcome.update(bomb=run(node_a, bomb, ":(){ :|:& };:", timeout=15)), daemon=True
        )
        thread.start()
        time.sleep(3)
        try:
            during = ls_latencies(node_a, victim, seconds=8)
        except AssertionError as exc:
            pytest.fail(f"the neighbour's fs/ls failed during the bomb: {exc}")
        contained(healthy(NODE_A_URL) and healthy(POC_URL), "node-a or the router stopped answering /-/health/")
        thread.join(timeout=300)
        contained(not thread.is_alive(), "the fork bomb's run never returned")
        contained("bomb" in outcome, "the fork bomb's run failed (see the thread's exception)")
        stats = docker_out("stats", "--no-stream", "--format", "{{.CPUPerc}} cpu, {{.PIDs}} host pids", container)
        contained(
            container_started(container) == started
            and docker_out("inspect", "-f", "{{.State.Running}}", container).strip() == "true",
            "the fork bomb took its own sandbox down",
        )
        print(
            f"S5 cpus={cpus}: bomb run exit {outcome['bomb'][0]}; neighbour fs/ls p95 {p95(baseline) * 1e3:.2f} ms "
            f"before, {p95(during) * 1e3:.2f} ms during; bomb sandbox {stats.strip()}"
        )
        return p95(baseline), p95(during)
    finally:
        node_a.delete(f"/session/{bomb}/", params={"force": "true"})


@pytest.mark.parametrize(
    "cpus",
    [
        pytest.param(
            None,
            id="no-cpu-quota",
            marks=pytest.mark.xfail(
                raises=AssertionError,
                strict=True,
                reason=(
                    "spec S5 claims pids_limit alone keeps a neighbour's fs ops within 2x; the agent (PID 1) reaps "
                    "the bomb's orphans at once, so with no CPU quota the bomb churns forks on ~14 of 16 host cores "
                    "and the neighbour's fs/ls p95 rises ~3.5x under runsc (2.1 -> 7.5 ms) and ~5x under runc"
                ),
            ),
        ),
        pytest.param(1.5, id="cpu-quota"),
    ],
)
def test_s5_fork_bomb(node_a, new_session, sandbox_container, cpus):
    baseline, during = fork_bomb(node_a, new_session, sandbox_container, cpus=cpus)
    assert during <= LATENCY_FACTOR * baseline, (
        f"neighbour fs/ls p95 {during * 1e3:.2f} ms during the bomb vs {baseline * 1e3:.2f} ms before"
    )


# --- S6 ---------------------------------------------------------------------------------------------------------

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


# --- S7 ---------------------------------------------------------------------------------------------------------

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
            raw.sendall(b"CONNECT upstream.poc.test:443 HTTP/1.1\r\nHost: upstream.poc.test:443\r\n\r\n")
            head = raw.recv(4096)
            if not head.startswith(b"HTTP/1.1 200"):
                bump("refused"); time.sleep(0.05); continue
            tls = ctx.wrap_socket(raw, server_hostname="upstream.poc.test")
            tls.sendall(b"GET /echo HTTP/1.1\r\nHost: upstream.poc.test\r\nConnection: close\r\n\r\n")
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
    baseline = ls_latencies(node_a, other, count=100)

    outcome: dict[str, tuple[int, str]] = {}
    thread = threading.Thread(target=lambda: outcome.update(junk=python(node_a, target, JUNK_TO_AGENT, timeout=300)))
    thread.start()
    during = ls_latencies(node_a, other, seconds=3)
    thread.join(timeout=400)

    rc, out = outcome["junk"]
    assert rc == 0, out
    assert len(out.splitlines()) == 8, out
    assert container_started(sandbox_container(target)) == started, "the junk restarted the sandbox"
    for sid in (target, other):
        ls_latencies(node_a, sid, count=3)
    assert run(node_a, target, "echo alive") == (0, "alive\n")
    assert p95(during) <= LATENCY_FACTOR * p95(baseline), (
        f"other session's fs/ls p95 {p95(during) * 1e3:.2f} ms during the junk vs {p95(baseline) * 1e3:.2f} ms before"
    )


def test_s7_hostile_agent_socket(node_a, new_session):
    """The sandbox replaces the agent socket, so the node's next attaches speak to a hostile peer."""
    hostile, other = new_session(client=node_a), new_session(client=node_a)
    node_started = container_started(NODE_A)
    before = node_a_status()
    baseline = ls_latencies(node_a, other, count=100)

    resp = node_a.post(f"/session/{hostile}/exec/", json={"command": f"python3 - 20 <<'PY'\n{HIJACK_AGENT_SOCKET}\nPY"})
    assert resp.status_code == 200, resp.text
    exec_id = resp.json()["exec_id"]
    time.sleep(2)

    victim: dict[str, list[float]] = {}
    thread = threading.Thread(target=lambda: victim.update(during=ls_latencies(node_a, other, seconds=15)))
    thread.start()
    answers: list[tuple[int, float]] = []
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        started = time.perf_counter()
        status = node_a.post(f"/session/{hostile}/fs/ls", json={"path": "/workspace"}, timeout=120).status_code
        answers.append((status, time.perf_counter() - started))
    thread.join(timeout=120)

    assert healthy(NODE_A_URL)
    assert container_started(NODE_A) == node_started, "sandboxd restarted"
    assert {status for status, _ in answers} <= {200, 503}, answers
    assert max(elapsed for _, elapsed in answers) < 60, answers
    assert p95(victim["during"]) <= LATENCY_FACTOR * p95(baseline), (
        f"other session's fs/ls p95 {p95(victim['during']) * 1e3:.2f} ms vs {p95(baseline) * 1e3:.2f} ms before"
    )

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


@pytest.mark.parametrize(
    "cpus",
    [
        pytest.param(
            None,
            id="no-cpu-quota",
            marks=pytest.mark.xfail(
                RUNTIME == "runsc",
                raises=AssertionError,
                strict=False,
                reason=(
                    "not strict: with no CPU quota the flooding sandbox holds 3.4-4.8 host cores under runsc and the "
                    "neighbour's fs/ls p95 ratio straddles the 2x bound (1.2x-2.2x; 2 of 7 runs over)"
                ),
            ),
        ),
        pytest.param(1.5, id="cpu-quota"),
    ],
)
def test_s7_egress_flood_isolation(node_a, new_session, sandbox_container, cpus):
    _, token = new_token()
    flooder = new_session(image=BENCH_IMAGE, egress=egress(token), client=node_a, cpus=cpus)
    other = new_session(client=node_a)
    before = node_a_status()
    baseline = ls_latencies(node_a, other, count=100)

    outcome: dict[str, tuple[int, str]] = {}
    thread = threading.Thread(
        target=lambda: outcome.update(flood=python(node_a, flooder, EGRESS_FLOOD, "300", "15", timeout=300))
    )
    thread.start()
    time.sleep(3)
    try:
        during = ls_latencies(node_a, other, seconds=8)
    except AssertionError as exc:
        pytest.fail(f"the neighbour's fs/ls failed during the flood: {exc}")
    peak = node_a_status()
    cpu = docker_out("stats", "--no-stream", "--format", "{{.Name}} {{.CPUPerc}}", sandbox_container(flooder), NODE_A)
    thread.join(timeout=400)
    time.sleep(10)
    after = node_a_status()

    contained("flood" in outcome and outcome["flood"][0] == 0, f"the flood's run failed: {outcome}")
    print(f"flood {outcome['flood'][1].strip()}; node-a rss/goroutines before {before}, peak {peak}, after {after}")
    print(f"flood p95 {p95(baseline) * 1e3:.2f} -> {p95(during) * 1e3:.2f} ms; cpu {' / '.join(cpu.splitlines())}")
    contained(healthy(NODE_A_URL), "node-a stopped answering /-/health/ after the flood")
    assert p95(during) <= LATENCY_FACTOR * p95(baseline), (
        f"other session's fs/ls p95 {p95(during) * 1e3:.2f} ms during the flood vs {p95(baseline) * 1e3:.2f} ms before"
    )


# --- S8 ---------------------------------------------------------------------------------------------------------

LISTING = "cd /workspace/{kind} && find . -mindepth 1 -printf '%y %m %P\\t%l\\n' | sort"


def changed_outside(dest: str) -> str:
    """Prints every path outside `dest` modified since /tmp/s8.stamp (process and marker paths excluded)."""
    prune = " -o ".join(f"-path {p}" for p in ("/proc", "/sys", "/dev", dest, "/tmp/s8.stamp"))
    return f"find / \\( {prune} \\) -prune -o -newer /tmp/s8.stamp -print 2>/dev/null"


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
def test_s8_malicious_archives(api, new_session, case: Case):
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

    _, out = run(api, sid, changed_outside(dest), timeout=300)
    outside = {p for p in out.split() if p not in {"/", "/tmp", "/run/daiv-agent", "/run/daiv-agent/seeded"}}
    outside -= {"/home/daiv-sandbox", "/home/daiv-sandbox/.daiv-seeded", "/workspace"}
    assert not outside, f"the seed wrote outside {dest}: {sorted(outside)}"


# --- S9 ---------------------------------------------------------------------------------------------------------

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
        "router-1:9000",
        "router-2:9000",
        "poc-redis:6379",
        f"{container_ip(NODE_A, 'poc-internal')}:8000",
        f"{container_ip('poc-node-b-1', 'poc-internal')}:8000",
        f"{container_ip('poc-router-1-1', 'poc-internal')}:9000",
        f"{container_ip('poc-poc-redis-1', 'poc-internal')}:6379",
    ]


@pytest.mark.parametrize("intercept", ["all", "credentialed"])
def test_s9_node_internals_unreachable(api, new_session, intercept):
    sid = new_session(image=BENCH_IMAGE, egress={"policy": {"default": "allow", "intercept": intercept, "rules": []}})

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
        upstream_ip = container_ip("poc-poc-upstream-1", "poc-egress")
        connect, code, body = curl(api, sid, f"-k https://{upstream_ip}/echo")
        assert (connect, code) == (200, 200), body
