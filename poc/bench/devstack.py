"""Stops the DAIV dev stack for a measurement and restarts exactly the containers that were running.

Only `docker stop` and `docker start` by container name: no removal, no compose, no volume or network change.
The running set is written to <results>/devstack.json before anything is stopped, so after a hard kill
`docker start` on those names restores the stack by hand.
"""

import contextlib
import json
import signal
import subprocess
import time
from typing import TYPE_CHECKING

from common import now, write_json

if TYPE_CHECKING:
    from collections.abc import Generator
    from pathlib import Path

NAMES = ("daiv-db", "daiv-redis", "daiv-mailpit", "daiv-gitlab", "daiv-gitlab-runner", "daiv-sandbox")
READY_TIMEOUT = 900.0


def _docker(*args: str) -> subprocess.CompletedProcess:
    return subprocess.run(["docker", *args], check=False, capture_output=True, text=True)


def state(name: str) -> dict:
    proc = _docker("inspect", "--format", "{{json .State}}", name)
    if proc.returncode != 0:
        return {"exists": False}
    st = json.loads(proc.stdout)
    return {
        "exists": True,
        "status": st["Status"],
        "running": st["Running"],
        "paused": st["Paused"],
        "health": (st.get("Health") or {}).get("Status"),
    }


def ps(names: tuple[str, ...] = NAMES) -> list[str]:
    """`docker ps -a` rows for exactly these names."""
    rows = []
    for name in names:
        out = _docker("ps", "-a", "--filter", f"name=^/{name}$", "--format", "{{.Names}}\t{{.Status}}\t{{.ID}}")
        rows.append(out.stdout.strip() or f"{name}\t(absent)")
    return rows


def _ready(st: dict) -> bool:
    return st.get("running", False) and st.get("health") in {None, "healthy"}


def wait_ready(names: list[str], seconds: float = READY_TIMEOUT) -> dict[str, dict]:
    deadline = time.monotonic() + seconds
    while True:
        states = {name: state(name) for name in names}
        if all(_ready(st) for st in states.values()) or time.monotonic() >= deadline:
            return states
        time.sleep(5)


@contextlib.contextmanager
def shielded() -> Generator[None]:
    """Ignores SIGINT and SIGTERM so a second interrupt cannot cut a restore short."""
    previous = {sig: signal.signal(sig, signal.SIG_IGN) for sig in (signal.SIGINT, signal.SIGTERM)}
    try:
        yield
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)


@contextlib.contextmanager
def stopped(results: Path, names: tuple[str, ...] = NAMES) -> Generator[dict]:
    """Stops the running, unpaused containers among names; restarts exactly those on exit, however it exits."""
    report: dict = {"names": list(names), "ps_before": ps(names), "stopped_at": now()}
    states = {name: state(name) for name in names}
    report["running"] = [n for n in names if states[n].get("running") and not states[n].get("paused")]
    report["left_alone"] = {n: st for n, st in states.items() if n not in report["running"]}
    path = results / "devstack.json"
    write_json(path, report)
    try:
        report["stop"] = {n: _docker("stop", n).returncode for n in reversed(report["running"])}
        write_json(path, report)
        yield report
    finally:
        with shielded():
            report["start"] = {n: _docker("start", n).returncode for n in report["running"]}
            final = wait_ready(report["running"])
            report["ready"] = {n: _ready(st) for n, st in final.items()}
            report["final_states"] = final
            report["ps_after"] = ps(names)
            report["restored_at"] = now()
            report["ok"] = all(report["ready"].values()) and not any(report["start"].values())
            write_json(path, report)
