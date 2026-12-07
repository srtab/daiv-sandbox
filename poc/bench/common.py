"""Shared plumbing for the P1-P8 benchmarks: targets, results files, environment capture and a tracked client.

Every session a Client creates is appended to <results>/sessions.jsonl before anything else happens to it, so
baseline.stop can force-delete exactly the sessions the benchmarks made on today's service. A today egress
session's token follows in a second line, read from its sandbox's labels, and always before the session is deleted.
"""

import argparse
import contextlib
import json
import os
import platform
import re
import subprocess
import sys
import threading
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import TYPE_CHECKING

import httpx
from stats import pooled_percentiles

if TYPE_CHECKING:
    from collections.abc import Callable

REPO_ROOT = Path(__file__).resolve().parents[2]
POC_DIR = REPO_ROOT / "poc"
BENCH_DIR = POC_DIR / "bench"
SECRETS = POC_DIR / ".secrets"
RESULTS_ROOT = BENCH_DIR / "results"
CORPUS_CACHE = REPO_ROOT / "benchmarks" / ".cache"

TODAY_PORT = int(os.environ.get("POC_TODAY_PORT") or 8888)
TODAY_URL = f"http://localhost:{TODAY_PORT}"
ROUTER_URL = "http://localhost:9001"
NODE_A_URL = "http://localhost:9101"
NODE_A_CONTAINER = "poc-node-a-1"
BASELINE_CONTAINER = "poc-baseline-service"

DEFAULT_IMAGE = "python:3.14-slim-trixie"
BUSYBOX_IMAGE = "alpine:latest"
BENCH_IMAGE = "poc-bench-sandbox"
UPSTREAM = "upstream.poc.test"
TARGETS = ("today", "poc")
TIMEOUT = 900.0
EGRESS_LABEL = "daiv.sandbox.egress"
CONTAINER_ID = re.compile(r"[0-9a-f]{64}")
EGRESS_TOKEN = re.compile(r"[0-9a-f]{12}")


class BenchError(Exception):
    pass


def secret(name: str) -> str:
    return (SECRETS / name).read_text().strip()


def target_url(target: str) -> str:
    return {"today": TODAY_URL, "poc": NODE_A_URL}[target]


def target_key(target: str) -> str:
    return secret("node-api-key" if target == "poc" else "api-key")


def round_targets(round_index: int) -> tuple[str, str]:
    """A, B on even rounds and B, A on odd ones, so drift cancels across rounds."""
    return TARGETS if round_index % 2 == 0 else TARGETS[::-1]


def results_dir(path: Path | None = None) -> Path:
    path = path or RESULTS_ROOT / datetime.now(UTC).strftime("%Y%m%dT%H%M%SZ")
    path.mkdir(parents=True, exist_ok=True)
    return path


def write_json(path: Path, obj: object) -> Path:
    path.write_text(json.dumps(obj, indent=1) + "\n")
    return path


def read_json(path: Path) -> dict:
    return json.loads(path.read_text())


def now() -> str:
    return datetime.now(UTC).isoformat(timespec="seconds")


def record_round(
    results: Path, pid: str, target: str, round_no: int, data: dict, summarize: Callable[[list[dict]], dict]
) -> Path:
    """Stores one invocation's samples as a round of <pid>-<target>.json and re-pools the summary over all rounds."""
    path = results / f"{pid}-{target}.json"
    rounds = [r for r in read_json(path)["rounds"] if r["round"] != round_no] if path.exists() else []
    rounds.append({"round": round_no, "finished_at": now(), "data": data})
    rounds.sort(key=lambda r: r["round"])
    return write_json(
        path,
        {
            "id": pid,
            "target": target,
            "url": target_url(target),
            "summary": summarize([r["data"] for r in rounds]),
            "rounds": rounds,
        },
    )


def summary_ms(samples: list[float]) -> dict:
    return {"n": len(samples), **pooled_percentiles(samples)} if samples else {"n": 0}


def run(*cmd: str, check: bool = True) -> str:
    proc = subprocess.run(cmd, check=False, capture_output=True, text=True)
    if check and proc.returncode != 0:
        raise BenchError(f"{' '.join(cmd)} exited {proc.returncode}: {proc.stderr.strip()[-2000:]}")
    return proc.stdout


def docker(*args: str, check: bool = True) -> str:
    return run("docker", *args, check=check)


def container_id(value: object) -> str:
    """value if it is a full container id; anything else raises, so no docker filter or rm is handed a pattern."""
    if not isinstance(value, str) or not CONTAINER_ID.fullmatch(value):
        raise BenchError(f"not a full container id: {value!r}")
    return value


def egress_token(value: object) -> str | None:
    """value if it is an egress token as today's service mints them, else None."""
    return value if isinstance(value, str) and EGRESS_TOKEN.fullmatch(value) else None


def egress_token_of(sid: str) -> str | None:
    """The egress token on a today sandbox's labels, looked up by exact container id."""
    inspect = ("inspect", "--type", "container", "--format", "{{json .Config.Labels}}", container_id(sid))
    labels = json.loads(docker(*inspect, check=False).strip() or "null") or {}
    return egress_token(labels.get(EGRESS_LABEL))


def make_poc(target: str, env: dict | None = None) -> None:
    """Runs a poc/Makefile target, streaming its output, with POC_* overrides in env."""
    subprocess.run(["make", "-C", str(POC_DIR), target], check=True, env={**os.environ, **(env or {})})


_UNITS = {"B": 1, "KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "TIB": 1 << 40, "KB": 1e3, "MB": 1e6, "GB": 1e9}


def _bytes(text: str) -> int:
    match = re.fullmatch(r"([\d.]+)\s*([A-Za-z]+)", text.strip())
    if not match:
        raise BenchError(f"unparsable memory value {text!r}")
    return int(float(match[1]) * _UNITS[match[2].upper()])


def container_memory(containers: list[str]) -> dict[str, int]:
    """Memory in use per container as `docker stats` reports it (cgroup usage less inactive file cache)."""
    if not containers:
        return {}
    out = docker("stats", "--no-stream", "--format", "{{.Container}}\t{{.MemUsage}}", *containers)
    usage = {}
    for line in out.splitlines():
        name, mem = line.split("\t")
        usage[name] = _bytes(mem.split("/")[0])
    return usage


def resources() -> dict[str, list[str]]:
    def ids(*cmd: str) -> list[str]:
        return sorted(docker(*cmd).split())

    return {
        "containers": ids("ps", "-aq", "--no-trunc"),
        "volumes": ids("volume", "ls", "-q"),
        "networks": ids("network", "ls", "-q", "--no-trunc"),
    }


def resource_diff(before: dict[str, list[str]], after: dict[str, list[str]]) -> dict:
    return {
        kind: {"new": sorted(set(after[kind]) - set(ids)), "gone": sorted(set(ids) - set(after[kind]))}
        for kind, ids in before.items()
    }


def _first_line(*cmd: str) -> str | None:
    with contextlib.suppress(OSError, BenchError):
        return run(*cmd).strip().splitlines()[0]
    return None


def environment(runtime: str, quick: bool) -> dict:
    meminfo = Path("/proc/meminfo").read_text()
    cpuinfo = Path("/proc/cpuinfo").read_text()
    images = [
        "poc-sandboxd",
        "poc-router",
        "poc-dialer",
        "poc-upstream",
        BENCH_IMAGE,
        "poc-sidecar-baseline",
        BASELINE_CONTAINER,
        DEFAULT_IMAGE,
        BUSYBOX_IMAGE,
    ]
    return {
        "started_at": now(),
        "runtime": runtime,
        "quick": quick,
        "kernel": platform.release(),
        "os": _first_line("sh", "-c", ". /etc/os-release && echo $PRETTY_NAME"),
        "cpu": next((line.split(":", 1)[1].strip() for line in cpuinfo.splitlines() if "model name" in line), None),
        "cpus": os.cpu_count(),
        "mem_total_kib": int(re.search(r"MemTotal:\s+(\d+)", meminfo)[1]),
        "docker": docker("version", "--format", "{{.Server.Version}}").strip(),
        "runsc_args": json.loads(docker("info", "--format", "{{json .Runtimes}}")).get("runsc", {}).get("runtimeArgs"),
        "runsc": _first_line("runsc", "--version"),
        "python": sys.version.split()[0],
        "git_head": run("git", "-C", str(REPO_ROOT), "rev-parse", "HEAD").strip(),
        "git_dirty": bool(run("git", "-C", str(REPO_ROOT), "status", "--porcelain", "--untracked-files=no").strip()),
        "images": {
            image: docker("image", "inspect", "--format", "{{.Id}}", image, check=False).strip() or None
            for image in images
        },
    }


def corpus(name: str) -> bytes:
    """A pinned corpus tarball (benchmarks/repos.py) from the cache python -m benchmarks fills."""
    if str(REPO_ROOT) not in sys.path:
        sys.path.insert(0, str(REPO_ROOT))
    from benchmarks.repos import REPOS

    [repo] = [r for r in REPOS if r.name == name]
    return (CORPUS_CACHE / f"{repo.owner}-{repo.repo}-{repo.sha}.tar.gz").read_bytes()


def run_benchmarks(
    url: str, key: str, out_dir: Path, *, ops: list[str], corpora: list[str], image: str, iterations: int, warmup: int
) -> dict[str, dict[str, list[float]]]:
    """Runs `python -m benchmarks` unchanged and returns its {group: {label: samples_ms}}."""
    out_dir.mkdir(parents=True, exist_ok=True)
    argv = ["--base-url", url, "--base-image", image, "--iterations", str(iterations), "--warmup", str(warmup)]
    argv += ["--ops", *ops, "--corpora", *corpora, "--output-dir", str(out_dir)]
    env = {**os.environ, "DAIV_SANDBOX_API_KEY": key}
    subprocess.run([sys.executable, "-m", "benchmarks", *argv], check=True, cwd=REPO_ROOT, env=env)
    [report] = sorted(out_dir.glob("*.json"))
    return {
        group: {label: row["samples_ms"] for label, row in rows.items()}
        for group, rows in read_json(report)["groups"].items()
    }


def local_egress(token: str) -> dict:
    """The gated P4 policy and the one every egress session here uses: deny-default, intercept, inject a token."""
    return {
        "policy": {"default": "deny", "intercept": "credentialed", "rules": [{"host": UPSTREAM, "inject": "tok"}]},
        "secrets": {"tok": {"header": "Authorization", "value": token}},
    }


class Client:
    """One target's API with every created session tracked and force-deleted on close."""

    def __init__(self, target: str, results: Path) -> None:
        self.target = target
        self.url = target_url(target)
        self.ledger = results / "sessions.jsonl"
        self.http = httpx.Client(base_url=self.url, headers={"X-API-Key": target_key(target)}, timeout=TIMEOUT)
        self.sessions: list[str] = []
        self.untokened: set[str] = set()
        self.lock = threading.Lock()

    def __enter__(self) -> Client:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def close(self) -> None:
        for sid in list(self.sessions):
            with contextlib.suppress(httpx.HTTPError, BenchError):
                self.delete(sid)
        self.http.close()

    def call(self, method: str, path: str, expected: int = 200, **kwargs) -> httpx.Response:
        resp = self.http.request(method, path, **kwargs)
        if resp.status_code != expected:
            raise BenchError(f"{method} {path}: {resp.status_code} {resp.text[:500]}")
        return resp

    def create(self, image: str = DEFAULT_IMAGE, egress: dict | None = None, *, defer_token: bool = False) -> str:
        """POSTs a session and ledgers it; defer_token leaves a today egress token to track_egress, out of a timing."""
        body: dict = {"base_image": image}
        if egress is not None:
            body["egress"] = egress
        sid = self.call("POST", "/session/", json=body).json()["session_id"]
        if self.target == "today":
            container_id(sid)
        self.sessions.append(sid)
        self._ledger(sid, None)
        if self.target == "today" and egress is not None:
            self.untokened.add(sid)
            if not defer_token:
                self.track_egress(sid)
        return sid

    def track_egress(self, sid: str) -> None:
        if sid in self.untokened:
            self._ledger(sid, egress_token_of(sid))
            self.untokened.discard(sid)

    def _ledger(self, sid: str, token: str | None) -> None:
        entry = {"target": self.target, "url": self.url, "session_id": sid, "egress_token": token}
        with self.lock, self.ledger.open("a") as ledger:
            ledger.write(json.dumps(entry) + "\n")

    def delete(self, sid: str) -> None:
        self.track_egress(sid)
        self.call("DELETE", f"/session/{sid}/", expected=204, params={"force": "true"})
        self.sessions.remove(sid)

    def seed(self, sid: str, archive: bytes) -> None:
        files = {"repo_archive": ("repo.tar.gz", archive, "application/gzip")}
        self.call("POST", f"/session/{sid}/seed/", files=files)

    def run(self, sid: str, command: str, timeout: int = 600) -> dict:
        [result] = self.call("POST", f"/session/{sid}/", json={"commands": [command], "timeout": timeout}).json()[
            "results"
        ]
        return result

    def check(self, sid: str, command: str, timeout: int = 600) -> str:
        result = self.run(sid, command, timeout)
        if result["exit_code"] != 0:
            raise BenchError(f"{command[:200]!r} exited {result['exit_code']}: {result['output'][-1000:]}")
        return result["output"]

    def fs(self, sid: str, op: str, **body: object) -> dict:
        data = self.call("POST", f"/session/{sid}/fs/{op}", json=body).json()
        if data.get("error"):
            raise BenchError(f"fs/{op}: {data['error']}")
        return data


def timed(call: Callable[[], object]) -> tuple[float, object]:
    started = time.perf_counter()
    result = call()
    return (time.perf_counter() - started) * 1e3, result


def wait_http(url: str, seconds: float) -> None:
    deadline = time.monotonic() + seconds
    while True:
        with contextlib.suppress(httpx.HTTPError):
            if httpx.get(f"{url}/-/health/", timeout=2).status_code == 200:
                return
        if time.monotonic() >= deadline:
            raise BenchError(f"{url} not healthy after {seconds:.0f}s")
        time.sleep(1)


def parser(doc: str, targets: tuple[str, ...] = TARGETS) -> argparse.ArgumentParser:
    """The options every P2-P8 script takes: --target, --round (re-running a round replaces it), --results-dir."""
    p = argparse.ArgumentParser(description=doc.splitlines()[0])
    p.add_argument("--target", choices=targets, required=True)
    p.add_argument("--round", type=int, default=1)
    p.add_argument("--results-dir", type=Path)
    p.add_argument("--quick", action="store_true", help="a few samples, to prove the script end to end")
    return p


def main(pid: str, args: argparse.Namespace, measure: Callable, summarize: Callable[[list[dict]], dict]) -> None:
    """Measures one round against args.target with a tracked client and records it in <pid>-<target>.json."""
    out = results_dir(args.results_dir)
    with Client(args.target, out) as client:
        data = measure(client, args)
    path = record_round(out, pid, args.target, args.round, data, summarize)
    print(f"{pid.upper()} {args.target} round {args.round} -> {path}")
