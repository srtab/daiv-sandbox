"""R7 soak: mixed fs, run, exec and egress load on both nodes through both routers, then a leak check.

python bench/soak.py --duration 1800 [--warmup 120] [--workers 8] [--output soak.json]; DAIV_SANDBOX_API_KEY overrides
the client key read from .secrets/api-key.

A warm-up round pages in every code path; the baseline is taken after it, once the routers' idle connections
to the nodes have expired. After the soak every session is force-deleted and the nodes get --settle seconds
to come back within the bars. The nodes' cold status, sampled before the warm-up, is reported against the
after-settle status but never checked. The JSON report holds per-op counts and latencies, every error, node
status samples, the pass/fail checks and the reported cold-start deltas; the exit status is 0 whenever the run
itself completed.
"""

import argparse
import base64
import contextlib
import hashlib
import io
import json
import os
import random
import statistics
import subprocess
import tarfile
import threading
import time
import uuid
from collections import defaultdict
from pathlib import Path

import httpx

SECRETS = Path(__file__).resolve().parents[1] / ".secrets"
ROUTERS = ["http://localhost:9001", "http://localhost:9002"]
NODES = {"node-a": "http://localhost:9101", "node-b": "http://localhost:9102"}
IMAGE = "daiv-sandbox-test-bench-sandbox"
UPSTREAM = "upstream.sandbox.test"
GOROUTINE_SLACK = 1.10
RSS_SLACK = 1.20
ROUTER_IDLE = 95
RECYCLE_EVERY = 40
MAX_ERRORS_KEPT = 200

OPS = {
    "fs_write_read": 4,
    "fs_ls": 3,
    "fs_grep": 2,
    "fs_glob": 2,
    "fs_edit": 2,
    "run_echo": 4,
    "run_output_1m": 1,
    "run_timeout": 1,
    "exec": 2,
    "egress_echo": 4,
    "egress_update": 1,
    "egress_blob": 0.2,
    "stop_warm": 0.5,
}


class SoakError(Exception):
    pass


def expect(ok: bool, detail: str) -> None:
    if not ok:
        raise SoakError(detail)


def seed_archive() -> bytes:
    files = {
        "README.md": b"# soak\nneedle in the readme\n",
        "src/app.py": b"def main():\n    return 'needle'\n",
        "src/util.py": b"VALUE = 1\n",
    }
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tar:
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def egress_config(token: str) -> dict:
    return {
        "policy": {"default": "deny", "intercept": "credentialed", "rules": [{"host": UPSTREAM, "inject": "tok"}]},
        "secrets": {"tok": {"header": "Authorization", "value": token}},
    }


class Stats:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.latencies: dict[str, list[float]] = defaultdict(list)
        self.failures: dict[str, int] = defaultdict(int)
        self.errors: list[dict] = []
        self.error_count = 0
        self.sessions: list[str] = []

    def record(self, op: str, seconds: float, error: str | None, session: str) -> None:
        with self.lock:
            self.latencies[op].append(seconds)
            if error is None:
                return
            self.failures[op] += 1
            self.error_count += 1
            if len(self.errors) < MAX_ERRORS_KEPT:
                self.errors.append({"op": op, "session": session, "at": time.time(), "detail": error[:500]})

    def created(self, session: str) -> None:
        with self.lock:
            self.sessions.append(session)

    def summary(self) -> dict:
        ops = {}
        for op, samples in sorted(self.latencies.items()):
            ordered = sorted(samples)
            ops[op] = {
                "count": len(samples),
                "errors": self.failures[op],
                "p50_ms": round(statistics.median(ordered) * 1e3, 1),
                "p95_ms": round(ordered[int(0.95 * (len(ordered) - 1))] * 1e3, 1),
            }
        return ops


class Worker:
    """Drives one session at a time, so its requests never contend for the session lock."""

    def __init__(self, router: str, key: str, stats: Stats, rng: random.Random) -> None:
        self.client = httpx.Client(base_url=router, headers={"X-API-Key": key}, timeout=180)
        self.stats, self.rng = stats, rng
        self.sid = ""
        self.token = ""
        self.ops_on_session = 0

    def close(self) -> None:
        self.client.close()

    def call(self, method: str, path: str, expected: int = 200, **kwargs) -> httpx.Response:
        resp = self.client.request(method, f"/session/{self.sid}/{path}", **kwargs)
        expect(resp.status_code == expected, f"{method} {path or '/'}: {resp.status_code} {resp.text[:300]}")
        return resp

    def create(self) -> None:
        self.token = f"Bearer SOAK-{uuid.uuid4()}"
        resp = self.client.post("/session/", json={"base_image": IMAGE, "egress": egress_config(self.token)})
        expect(resp.status_code == 200, f"create: {resp.status_code} {resp.text[:300]}")
        self.sid = resp.json()["session_id"]
        self.stats.created(self.sid)
        self.ops_on_session = 0
        files = {"repo_archive": ("repo.tar.gz", seed_archive(), "application/gzip")}
        expect(self.call("POST", "seed/", files=files).json() == {"seeded": ["repo"]}, "seed")

    def remove(self) -> None:
        if self.sid:
            self.call("DELETE", "", expected=204, params={"force": "true"})
            self.sid = ""

    def run(self, command: str, timeout: int = 60) -> dict:
        [result] = self.call("POST", "", json={"commands": [command], "timeout": timeout}).json()["results"]
        return result

    def fs(self, op: str, **body) -> dict:
        data = self.call("POST", f"fs/{op}", json=body).json()
        expect(data.get("error") is None, f"fs/{op}: {data}")
        return data

    def egress_echo(self) -> None:
        result = self.run(f"curl -sS --max-time 30 https://{UPSTREAM}/echo")
        expect(result["exit_code"] == 0, f"curl: {result}")
        digest = json.loads(result["output"])["authorization_sha256"]
        expect(digest == hashlib.sha256(self.token.encode()).hexdigest(), f"wrong token injected: {result}")

    def do(self, op: str) -> None:
        n = self.rng.randrange(1 << 30)
        if op == "fs_write_read":
            content = f"line {n}\n" * self.rng.randrange(1, 2000)
            path = f"/workspace/repo/soak/{n}.txt"
            self.fs("write", path=path, content=base64.b64encode(content.encode()).decode())
            read = self.fs("read", path=path, limit=5000)
            expect(read["content"] == content.rstrip("\n"), f"fs/read returned other content for {path}")
            self.fs("delete", path=path)
        elif op == "fs_ls":
            paths = {e["path"] for e in self.fs("ls", path="/workspace/repo")["entries"]}
            expect({"/workspace/repo/README.md", "/workspace/repo/src"} <= paths, f"fs/ls: {paths}")
        elif op == "fs_grep":
            matches = self.fs("grep", pattern="needle", path="/workspace/repo/src")["matches"]
            expect(len(matches) == 1, f"fs/grep: {matches}")
        elif op == "fs_glob":
            expect(len(self.fs("glob", pattern="**/*.py", path="/workspace/repo")["matches"]) >= 2, "fs/glob")
        elif op == "fs_edit":
            path = f"/workspace/repo/edit-{n}.txt"
            self.fs("write", path=path, content=base64.b64encode(b"before\n").decode())
            self.fs("edit", path=path, old="before", new=f"after {n}")
            expect(self.fs("read", path=path)["content"] == f"after {n}", "fs/edit")
            self.fs("delete", path=path)
        elif op == "run_echo":
            result = self.run(f"echo $(({n} * 3))")
            expect((result["exit_code"], result["output"].strip()) == (0, str(n * 3)), f"run: {result}")
        elif op == "run_output_1m":
            result = self.run("head -c 1048576 /dev/zero | tr '\\0' a")
            expect(result["exit_code"] == 0 and result["output"] == "a" * (1 << 20), "run 1 MiB output")
        elif op == "run_timeout":
            result = self.run("sleep 30", timeout=1)
            expect((result["exit_code"], result["timed_out"]) == (124, True), f"run timeout: {result}")
        elif op == "exec":
            exec_id = self.call("POST", "exec/", json={"command": f"echo {n}; sleep 0.2"}).json()["exec_id"]
            status = self.call("GET", f"exec/{exec_id}", params={"wait": 30}).json()
            expect((status["state"], status["exit_code"], status["output"].strip()) == ("exited", 0, str(n)), status)
        elif op == "egress_echo":
            self.egress_echo()
        elif op == "egress_update":
            self.token = f"Bearer SOAK-{uuid.uuid4()}"
            self.call("PUT", "egress/", expected=204, json=egress_config(self.token))
            self.egress_echo()
        elif op == "egress_blob":
            result = self.run(
                f"curl -sS --max-time 120 -o /dev/null -w '%{{size_download}}' https://{UPSTREAM}/blob/200m"
            )
            expect((result["exit_code"], result["output"]) == (0, str(200 << 20)), f"blob: {result}")
        elif op == "stop_warm":
            self.call("DELETE", "", expected=204)
            self.call("GET", "", expected=204)
            self.fs("ls", path="/workspace/repo")

    def step(self, op: str) -> None:
        started = time.monotonic()
        error = None
        try:
            if not self.sid or self.ops_on_session >= RECYCLE_EVERY:
                with contextlib.suppress(SoakError, httpx.HTTPError):
                    self.remove()
                self.create()
            self.ops_on_session += 1
            self.do(op)
        except (SoakError, httpx.HTTPError, KeyError, ValueError) as exc:
            error = f"{type(exc).__name__}: {exc}"
            if isinstance(exc, httpx.HTTPError) or "404" in str(exc):
                self.sid = ""
        self.stats.record(op, time.monotonic() - started, error, self.sid)


def load(key: str, routers: list[str], workers: int, seconds: float, stats: Stats, seed: int) -> None:
    deadline = time.monotonic() + seconds
    names, weights = list(OPS), list(OPS.values())

    def drive(i: int) -> None:
        rng = random.Random(seed * 1000 + i)
        worker = Worker(routers[i % len(routers)], key, stats, rng)
        try:
            while time.monotonic() < deadline:
                worker.step(rng.choices(names, weights)[0])
            with contextlib.suppress(SoakError, httpx.HTTPError):
                worker.remove()
        finally:
            worker.close()

    threads = [threading.Thread(target=drive, args=(i,), daemon=True) for i in range(workers)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()


def force_delete(key: str, router: str, sessions: list[str]) -> list[str]:
    failed = []
    with httpx.Client(base_url=router, headers={"X-API-Key": key}, timeout=120) as client:
        for sid in sessions:
            resp = client.delete(f"/session/{sid}/", params={"force": "true"})
            if resp.status_code != 204:
                failed.append(f"{sid}: {resp.status_code} {resp.text[:200]}")
    return failed


def node_status() -> dict[str, dict]:
    return {node: httpx.get(f"{url}/-/node/", timeout=10).json() for node, url in NODES.items()}


def quiet_status(samples: int = 5) -> dict[str, dict]:
    """Per node, the lowest goroutine count and RSS over a few samples: drops healthcheck connections in flight."""
    seen = []
    for _ in range(samples):
        seen.append(node_status())
        time.sleep(1)
    return {
        node: {key: min(s[node][key] for s in seen) for key in ("goroutines", "rss_bytes", "sessions")}
        for node in NODES
    }


def resources() -> dict[str, list[str]]:
    def ids(*cmd: str) -> list[str]:
        return sorted(subprocess.run(["docker", *cmd], check=True, capture_output=True, text=True).stdout.split())

    label = "label=daiv.sandbox.kind"
    return {
        "containers": ids("ps", "-aq", "--no-trunc", "--filter", label),
        "volumes": ids("volume", "ls", "-q", "--filter", label),
        "networks": ids("network", "ls", "-q", "--no-trunc", "--filter", label),
    }


def within(baseline: dict[str, dict], now: dict[str, dict]) -> list[dict]:
    checks = []
    for node in NODES:
        base, cur = baseline[node], now[node]
        checks.append({
            "name": f"{node} goroutines",
            "ok": cur["goroutines"] <= base["goroutines"] * GOROUTINE_SLACK,
            "detail": f"{base['goroutines']} -> {cur['goroutines']} (bar +{GOROUTINE_SLACK - 1:.0%})",
        })
        checks.append({
            "name": f"{node} RSS",
            "ok": cur["rss_bytes"] <= base["rss_bytes"] * RSS_SLACK,
            "detail": f"{base['rss_bytes'] >> 20} -> {cur['rss_bytes'] >> 20} MiB (bar +{RSS_SLACK - 1:.0%})",
        })
        checks.append({
            "name": f"{node} sessions",
            "ok": cur["sessions"] == base["sessions"],
            "detail": f"{base['sessions']} -> {cur['sessions']}",
        })
    return checks


def since_cold(cold: dict[str, dict], now: dict[str, dict]) -> list[dict]:
    return [
        {
            "name": f"{node} {label} since cold start",
            "detail": f"{cold[node][key] // unit} -> {now[node][key] // unit}{suffix}"
            f" ({now[node][key] / cold[node][key] - 1:+.0%})",
        }
        for node in NODES
        for key, label, unit, suffix in (("goroutines", "goroutines", 1, ""), ("rss_bytes", "RSS", 1 << 20, " MiB"))
    ]


def settle(baseline: dict[str, dict], seconds: float) -> tuple[dict[str, dict], list[dict]]:
    """Waits out the routers' idle connections, then polls until the nodes are within the bars or time runs out."""
    time.sleep(ROUTER_IDLE)
    deadline = time.monotonic() + seconds
    while True:
        now = quiet_status()
        checks = within(baseline, now)
        if all(c["ok"] for c in checks) or time.monotonic() >= deadline:
            return now, checks
        time.sleep(10)


class Sampler(threading.Thread):
    def __init__(self) -> None:
        super().__init__(daemon=True)
        self.stop = threading.Event()
        self.peak: dict[str, dict] = {node: {"goroutines": 0, "rss_bytes": 0} for node in NODES}

    def run(self) -> None:
        while not self.stop.wait(5):
            with contextlib.suppress(httpx.HTTPError):
                for node, status in node_status().items():
                    for key in self.peak[node]:
                        self.peak[node][key] = max(self.peak[node][key], status[key])


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--url", action="append", help="router base URL (repeatable; default both routers)")
    parser.add_argument("--duration", type=float, default=1800)
    parser.add_argument("--warmup", type=float, default=120)
    parser.add_argument("--settle", type=float, default=300, help="seconds after ROUTER_IDLE to reach the bars")
    parser.add_argument("--workers", type=int, default=8)
    parser.add_argument("--seed", type=int, default=0)
    parser.add_argument("--output", type=Path, default=None)
    args = parser.parse_args()
    routers = args.url or ROUTERS
    key = os.environ.get("DAIV_SANDBOX_API_KEY") or (SECRETS / "api-key").read_text().strip()

    cold = quiet_status()
    warm = Stats()
    load(key, routers, args.workers, args.warmup, warm, args.seed + 1)
    leftover = force_delete(key, routers[0], warm.sessions)
    time.sleep(ROUTER_IDLE)
    baseline, resources_before = quiet_status(), resources()

    stats = Stats()
    sampler = Sampler()
    sampler.start()
    started = time.monotonic()
    load(key, routers, args.workers, args.duration, stats, args.seed)
    elapsed = time.monotonic() - started
    sampler.stop.set()
    undeleted = force_delete(key, routers[0], stats.sessions)
    after, checks = settle(baseline, args.settle)
    resources_after = resources()
    for kind, before in resources_before.items():
        now = resources_after[kind]
        checks.append({"name": f"docker {kind}", "ok": now == before, "detail": f"{len(before)} -> {len(now)}"})
    checks.append({"name": "force delete", "ok": not undeleted and not leftover, "detail": undeleted + leftover})

    report = {
        "duration_s": round(elapsed),
        "workers": args.workers,
        "warmup": {"ops": warm.summary(), "error_count": warm.error_count, "errors": warm.errors},
        "ops": stats.summary(),
        "error_count": stats.error_count,
        "errors": stats.errors,
        "sessions": stats.sessions,
        "nodes": {
            node: {"cold": cold[node], "baseline": baseline[node], "peak": sampler.peak[node], "after": after[node]}
            for node in NODES
        },
        "resources": {"before": resources_before, "after": resources_after},
        "checks": checks,
        "reported": since_cold(cold, after),
    }
    text = json.dumps(report, indent=1)
    if args.output:
        args.output.write_text(text)
    print(text)


if __name__ == "__main__":
    main()
