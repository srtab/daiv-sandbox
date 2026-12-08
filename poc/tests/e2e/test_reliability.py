"""Reliability checks R1-R7 (spec §7) against the compose stack.

A check that kills, stops or reconfigures a stack container brings it back before it returns, pass or fail.
"""

import base64
import contextlib
import hashlib
import json
import os
import re
import subprocess
import sys
import threading
import time
import uuid
from typing import TYPE_CHECKING

import httpx
import pytest

from .conftest import BENCH_IMAGE, NODE_A_URL, POC_URL, REPO_ROOT, ROUTER_2_URL, api_key

if TYPE_CHECKING:
    from collections.abc import Callable, Generator, Iterator

NODE_URLS = {"node-a": NODE_A_URL, "node-b": "http://localhost:9102"}
UPSTREAM = "upstream.poc.test"
BLOB = f"https://{UPSTREAM}/blob/200m"
MIB = 1 << 20
OUTPUT_CAP = 16 * MIB
HANG_LIMIT = 30
ATTACH = "^/opt/daiv/daiv-agent attach$"
FAULT_CONTAINER = "poc-docker-fault-1"
FAULT_DOCKER_HOST = "unix:///run/poc-docker/docker.sock"
NODE_A_PRESERVED = ("POC_RUNTIME", "POC_AGENT_DELIVERY")


def container(node: str) -> str:
    return f"poc-{node}-1"


def sha256(value: str) -> str:
    return hashlib.sha256(value.encode()).hexdigest()


def egress(token: str) -> dict:
    return {
        "policy": {"default": "deny", "intercept": "credentialed", "rules": [{"host": UPSTREAM, "inject": "tok"}]},
        "secrets": {"tok": {"header": "Authorization", "value": token}},
    }


def run(client: httpx.Client, session_id: str, command: str, timeout: int = 120) -> dict:
    body = {"commands": [command], "timeout": timeout}
    resp = client.post(f"/session/{session_id}/", json=body, timeout=timeout + 60)
    assert resp.status_code == 200, resp.text
    [result] = resp.json()["results"]
    return result


def until(condition: Callable[[], bool], timeout: float, what: str, interval: float = 0.2) -> None:
    deadline = time.monotonic() + timeout
    while not condition():
        assert time.monotonic() < deadline, f"timed out after {timeout} s waiting for {what}"
        time.sleep(interval)


def healthy(url: str) -> bool:
    try:
        return httpx.get(f"{url}/-/health/", timeout=5).status_code == 200
    except httpx.TransportError:
        return False


def running(name: str) -> bool:
    out = subprocess.run(["docker", "inspect", "-f", "{{.State.Running}}", name], capture_output=True, text=True)
    return out.stdout.strip() == "true"


def started_at(name: str) -> str:
    return subprocess.run(
        ["docker", "inspect", "-f", "{{.State.StartedAt}}", name], check=True, capture_output=True, text=True
    ).stdout.strip()


@contextlib.contextmanager
def node_down(docker: Callable[..., str], node: str, *stop: str) -> Generator[None]:
    """Takes the node's container down with `docker *stop` and starts it again on exit, waiting for its health."""
    docker(*stop, container(node))
    try:
        until(lambda: not running(container(node)), 60, f"{node} to go down")
        yield
    finally:
        docker("start", container(node))
        until(lambda: healthy(NODE_URLS[node]), 120, f"{node} to answer again")


def restart_node(docker: Callable[..., str], node: str) -> None:
    with node_down(docker, node, "kill", "-s", "KILL"):
        pass


def node_status(node: str) -> dict:
    return httpx.get(f"{NODE_URLS[node]}/-/node/", timeout=10).json()


R1_PIDS = "/workspace/tmp/r1-pids"
R1_COMMAND = f"""child='echo $$ >>{R1_PIDS}; exec sleep 300'
sh -c "$child" &
setsid sh -c "$child" &
sh -c 'sh -c "$1" & exit 0' sh "$child"
until [ "$(wc -l <{R1_PIDS})" -ge 3 ]; do sleep 0.1; done 2>/dev/null
echo started
sleep 60"""


def test_r1_timeout_kills_tree(api, new_session):
    sid = new_session(image=BENCH_IMAGE)

    result = run(api, sid, R1_COMMAND, timeout=2)
    assert (result["exit_code"], result["timed_out"]) == (124, True), result
    assert result["output"] == "started\nCommand timed out after 2s and was killed.", result

    time.sleep(5)
    out = run(api, sid, f"cat {R1_PIDS}; echo ---; ps -eo pid=")["output"]
    recorded, _, listed = out.partition("---")
    pids = {int(p) for p in recorded.split()}
    assert len(pids) == 3, out
    assert not pids & {int(p) for p in listed.split()}, f"left running: {out}"


R2_MARKER = "/workspace/tmp/r2-marker"
R2_COMMAND = f"for i in $(seq 30); do echo $i; echo $i >>{R2_MARKER}; sleep 1; done"
R2_KILL_AT = 10
COUNT = [str(i) for i in range(1, 31)]


def test_r2_node_restart_mid_command(node_a, new_session, docker):
    sid = new_session(client=node_a)
    resp = node_a.post(f"/session/{sid}/exec/", json={"command": R2_COMMAND, "timeout": 120})
    assert resp.status_code == 200, resp.text
    exec_id = resp.json()["exec_id"]
    started = time.monotonic()

    time.sleep(R2_KILL_AT)
    restart_node(docker, "node-a")
    assert time.monotonic() - started < 25, "node-a came back too late to find the command still running"
    status = node_a.get(f"/session/{sid}/exec/{exec_id}").json()
    assert status["state"] == "running", status

    resp = node_a.get(f"/session/{sid}/exec/{exec_id}", params={"wait": 40})
    assert resp.status_code == 200, resp.text
    status = resp.json()
    assert (status["state"], status["exit_code"], status["timed_out"]) == ("exited", 0, False), status
    assert status["output"].split() == COUNT, status["output"]
    assert run(node_a, sid, f"cat {R2_MARKER}")["output"].split() == COUNT


def test_egress_survives_node_restart(api, new_session, docker):
    token = f"Bearer R-{uuid.uuid4()}"
    sid = new_session(image=BENCH_IMAGE, egress=egress(token))

    def echoed_authorization() -> str:
        result = run(api, sid, f"curl -sS --max-time 30 https://{UPSTREAM}/echo")
        assert result["exit_code"] == 0, result
        return json.loads(result["output"])["authorization_sha256"]

    assert echoed_authorization() == sha256(token)
    restart_node(docker, sid.partition(".")[0])
    assert echoed_authorization() == sha256(token)


def test_r3_agent_death(api, new_session, make_tar, docker, sandbox_container):
    sid = new_session()
    files = {"repo_archive": ("repo.tar.gz", make_tar({"keep.txt": b"survives"}), "application/gzip")}
    assert api.post(f"/session/{sid}/seed/", files=files).status_code == 200
    ctr = sandbox_container(sid)
    statuses: dict[str, list[int]] = {}

    def kept(first: str) -> bool:
        resp = api.post(f"/session/{sid}/fs/read", json={"path": "/workspace/repo/keep.txt"})
        statuses[first].append(resp.status_code)
        return resp.status_code == 200 and resp.json()["content"] == "survives"

    for first in ("GET", "fs/read", "racing"):
        statuses[first] = []
        before = started_at(ctr)
        docker("kill", ctr)
        if first == "racing":
            until(lambda: kept("racing"), 60, "the sandbox to come back")
        else:
            until(lambda: not running(ctr), 30, "the sandbox to stop")
            if first == "GET":
                statuses[first].append(api.get(f"/session/{sid}/").status_code)
            assert kept(first), statuses
        assert running(ctr) and started_at(ctr) != before, f"{first}: the sandbox was not restarted"
    assert statuses["GET"] == [204, 200] and statuses["fs/read"] == [200], statuses
    assert set(statuses["racing"]) <= {200, 503}, statuses


def attach_pids(ctr: str) -> list[str]:
    out = subprocess.run(["docker", "exec", "-u", "1000", ctr, "pgrep", "-f", ATTACH], capture_output=True, text=True)
    return out.stdout.split()


def kill_attach(ctr: str) -> list[str]:
    """Kills the agent's attach process as its own uid: root in the sandbox has no CAP_KILL."""
    before = attach_pids(ctr)
    assert len(before) == 1, f"expected the node's one attach process: {before}"
    proc = subprocess.run(
        ["docker", "exec", "-u", "1000", ctr, "pkill", "-e", "-f", ATTACH], capture_output=True, text=True
    )
    killed = re.findall(r"^daiv-agent killed \(pid (\d+)\)$", proc.stdout, re.MULTILINE)
    assert proc.returncode == 0 and killed == before, proc.stdout + proc.stderr
    return killed


def reattached(api: httpx.Client, sid: str, ctr: str, killed: list[str]) -> None:
    resp = api.post(f"/session/{sid}/fs/ls", json={"path": "/workspace/repo"})
    assert resp.status_code == 200, resp.text
    now = attach_pids(ctr)
    assert len(now) == 1 and now != killed, f"no fresh attach after the kill: {killed} -> {now}"


def test_r4_stream_drop_egress_download(api, new_session, sandbox_container):
    sid = new_session(image=BENCH_IMAGE, egress=egress(f"Bearer R-{uuid.uuid4()}"))
    ctr = sandbox_container(sid)
    reference = run(api, sid, f"curl -sS --max-time 60 {BLOB} | sha256sum")
    assert reference["exit_code"] == 0, reference
    digest = reference["output"].split()[0]

    outcome: dict = {}

    def download() -> None:
        try:
            outcome["result"] = run(api, sid, f"curl -sS --max-time 90 --limit-rate 20M {BLOB} | sha256sum")
        except BaseException as exc:
            outcome["error"] = exc
        outcome["at"] = time.monotonic()

    worker = threading.Thread(target=download, daemon=True)
    worker.start()
    downloading = ["docker", "exec", ctr, "pgrep", "-x", "curl"]
    until(lambda: subprocess.run(downloading, capture_output=True).returncode == 0, 30, "curl to start")
    time.sleep(1)
    killed = kill_attach(ctr)
    killed_at = time.monotonic()
    worker.join(HANG_LIMIT + 30)

    assert not worker.is_alive(), "the download hung after its attach was killed"
    assert outcome["at"] - killed_at < HANG_LIMIT, outcome
    assert "error" not in outcome, outcome
    result = outcome["result"]
    if result["exit_code"] == 0:
        assert result["output"].split()[0] == digest, f"corrupt download: {result}"
    else:
        assert re.search(r"^curl: \(\d+\) ", result["output"], re.MULTILINE), result
    print(f"R4 download after the attach was killed: exit {result['exit_code']}: {result['output'].strip()}")
    reattached(api, sid, ctr, killed)


def test_r4_stream_drop_fs_read(api, new_session, sandbox_container):
    sid = new_session(image=BENCH_IMAGE)
    ctr = sandbox_container(sid)
    path = "/workspace/repo/big.txt"
    content = "".join(f"{i:05d} {'x' * 200}\n" for i in range(2000)).encode()
    resp = api.post(f"/session/{sid}/fs/write", json={"path": path, "content": base64.b64encode(content).decode()})
    assert resp.status_code == 200 and resp.json()["error"] is None, resp.text
    reference = api.post(f"/session/{sid}/fs/read", json={"path": path}).json()
    assert reference["error"] is None and reference["total_lines"] == 2000 and not reference["truncated"], reference

    reads: list[tuple[float, int | str, float]] = []
    stop = threading.Event()

    def loop() -> None:
        with httpx.Client(base_url=api.base_url, headers=api.headers, timeout=HANG_LIMIT) as client:
            while not stop.is_set():
                started = time.monotonic()
                try:
                    resp = client.post(f"/session/{sid}/fs/read", json={"path": path})
                    outcome: int | str = resp.status_code
                    if outcome == 200 and resp.json() != reference:
                        outcome = "corrupt"
                except httpx.HTTPError as exc:
                    outcome = repr(exc)
                reads.append((started, outcome, time.monotonic()))

    worker = threading.Thread(target=loop, daemon=True)
    worker.start()
    until(lambda: len(reads) >= 5, 60, "reads before the kill")
    in_flight: list = []
    for _ in range(5):
        killed = kill_attach(ctr)
        killed_at = time.monotonic()
        until(lambda at=killed_at: sum(r[0] > at for r in reads) >= 3, HANG_LIMIT + 30, "reads after the kill")
        in_flight = [r for r in reads if r[0] <= killed_at <= r[2]]
        if in_flight:
            break
    stop.set()
    worker.join(HANG_LIMIT + 5)

    assert not worker.is_alive()
    assert in_flight, "no read was in flight at any of the kills"
    assert {outcome for _, outcome, _ in reads} <= {200, 503}, reads
    print(f"R4 fs/read: {len(reads)} reads, in flight at the kill: {in_flight}")
    reattached(api, sid, ctr, killed)


def make(*args: str) -> None:
    proc = subprocess.run(["make", "-C", str(REPO_ROOT / "poc"), *args], capture_output=True, text=True, timeout=300)
    assert proc.returncode == 0, proc.stdout + proc.stderr


def recreate_node_a(docker: Callable[..., str], docker_host: str) -> None:
    out = docker("inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", container("node-a"))
    env = dict(line.split("=", 1) for line in out.splitlines() if "=" in line)
    preserved = [f"{name}={env.get(name, '')}" for name in NODE_A_PRESERVED]
    make("recreate-node-a", f"POC_NODE_A_DOCKER_HOST={docker_host}", *preserved)


@pytest.fixture
def docker_fault(docker) -> Iterator[None]:
    """Routes node-a's Docker client through the docker-fault forwarder; restores node-a and removes it after."""
    make("fault-up")
    try:
        recreate_node_a(docker, FAULT_DOCKER_HOST)
        yield
    finally:
        with contextlib.suppress(subprocess.CalledProcessError):
            docker("unpause", FAULT_CONTAINER)
        docker("start", FAULT_CONTAINER)
        recreate_node_a(docker, "")
        make("fault-rm")


def test_r5_docker_fault_is_503(api, node_a, new_session, docker, docker_fault, sandbox_container):
    sid = new_session(client=node_a)

    def ls() -> httpx.Response:
        return api.post(f"/session/{sid}/fs/ls", json={"path": "/workspace/repo"}, timeout=60)

    assert ls().status_code == 200
    for fault in ("stop", "pause"):
        docker(fault, FAULT_CONTAINER)
        for _ in range(3):
            started = time.monotonic()
            resp = ls()
            assert resp.status_code == 503, f"Docker {fault}: {resp.status_code} {resp.text}"
        print(f"R5 Docker {fault}: fs/ls answered 503 in {time.monotonic() - started:.1f} s")
        assert api.get(f"/session/{sid}/").status_code == 503
        docker("start" if fault == "stop" else "unpause", FAULT_CONTAINER)
        until(lambda: ls().status_code == 200, 60, f"node-a to reach Docker again after the {fault}")

    ctr = sandbox_container(sid)
    docker("pause", ctr)
    statuses = [ls().status_code for _ in range(3)]
    assert 404 not in statuses and statuses[-1] == 200, statuses
    assert running(ctr) and not json.loads(docker("inspect", "-f", "{{json .State.Paused}}", ctr))


def test_r6_node_loss(api, api2, node_a, new_session, docker):
    on: dict[str, str] = {}
    for _ in range(6):
        sid = new_session()
        on.setdefault(sid.partition(".")[0], sid)
        if len(on) == 2:
            break
    assert set(on) == set(NODE_URLS), on
    for _ in range(2):
        new_session(client=node_a)
    assert node_status("node-a")["sessions"] > node_status("node-b")["sessions"]

    def status(client: httpx.Client, sid: str) -> int:
        return client.post(f"/session/{sid}/fs/ls", json={"path": "/workspace/repo"}).status_code

    with node_down(docker, "node-b", "stop"):
        # node-b holds fewer sessions, so a router still counting it sends /-/health/ there and gets no answer
        for router in (api, api2):
            until(lambda r=router: r.get("/-/health/").status_code == 200, 30, "the router to drop node-b")
        for router in (api, api2):
            resp = router.post(f"/session/{on['node-b']}/fs/ls", json={"path": "/workspace/repo"})
            assert resp.status_code == 503, resp.text
            assert router.get(f"/session/{on['node-b']}/").status_code == 503
            assert status(router, on["node-a"]) == 200
        placed = [new_session(client=router).partition(".")[0] for router in (api, api2, api)]
        assert placed == ["node-a"] * 3

    for router in (api, api2):
        assert status(router, on["node-b"]) == 200


def router_nodes(client: httpx.Client) -> dict[str, dict]:
    return {n["name"]: n for n in client.get("/-/nodes/").json()}


def test_router_restart_routes_after_announce(api, new_session, docker):
    sid = new_session()
    docker("restart", container("router-1"))
    until(lambda: healthy(POC_URL), 60, "router-1 to answer")

    with httpx.Client(base_url=POC_URL, headers={"X-API-Key": api_key()}, timeout=30) as fresh:
        assert fresh.get(f"/session/{sid}/").status_code in (503, 204)
    until(lambda: api.get(f"/session/{sid}/").status_code == 204, 10, "the session to route after an announcement")


def test_draining_node_gets_no_new_sessions(api, node_a, new_session):
    existing = new_session(client=node_a)
    assert node_a.post("/-/node/drain").status_code == 204
    try:
        until(
            lambda: router_nodes(api).get("node-a", {}).get("state") == "draining",
            15,
            "the router to see node-a draining",
        )
        placed = [new_session().partition(".")[0] for _ in range(4)]
        assert placed == ["node-b"] * 4
        assert api.get(f"/session/{existing}/").status_code == 204
    finally:
        assert node_a.delete("/-/node/drain").status_code == 204


TRUNCATION = f"[output truncated: the command wrote 100000000 bytes, the cap is {OUTPUT_CAP}]"


def test_huge_output_bounded(api, node_a, new_session):
    sid = new_session(client=node_a)
    rss: list[int] = []
    done = threading.Event()

    def sample() -> None:
        while not done.wait(0.05):
            rss.append(node_status("node-a")["rss_bytes"])

    sampler = threading.Thread(target=sample, daemon=True)
    sampler.start()
    try:
        result = run(api, sid, "head -c 100000000 /dev/zero | tr '\\0' a", timeout=300)
    finally:
        done.set()
        sampler.join()
    rss.append(node_status("node-a")["rss_bytes"])

    output = result["output"]
    assert result["exit_code"] == 0, output[-500:]
    body, _, marker = output.rpartition("\n")
    assert marker == TRUNCATION, output[-500:]
    assert body == "a" * OUTPUT_CAP
    assert max(rss) < 300 * MIB, f"node-a RSS peaked at {max(rss) / MIB:.0f} MiB"
    print(f"huge output: node-a RSS peak {max(rss) / MIB:.0f} MiB over {len(rss)} samples")


@pytest.mark.skipif(not os.environ.get("POC_SOAK"), reason="30-minute soak")
def test_r7_soak(api, tmp_path):
    report = tmp_path / "soak.json"
    cmd = [
        sys.executable, str(REPO_ROOT / "poc" / "bench" / "soak.py"),
        "--url", str(api.base_url), "--url", ROUTER_2_URL, "--duration", "1800", "--output", str(report),
    ]  # fmt: skip
    env = {**os.environ, "POC_API_KEY": api_key()}
    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=3600, env=env)
    assert proc.returncode == 0, proc.stdout[-3000:] + proc.stderr[-3000:]
    summary = json.loads(report.read_text())
    print(json.dumps({k: summary[k] for k in ("ops", "nodes", "checks", "reported")}, indent=1))
    assert summary["error_count"] == 0, summary["errors"]
    assert {s.partition(".")[0] for s in summary["sessions"]} == set(NODE_URLS), "the soak did not reach both nodes"
    failed = [check for check in summary["checks"] if not check["ok"]]
    assert not failed, failed
