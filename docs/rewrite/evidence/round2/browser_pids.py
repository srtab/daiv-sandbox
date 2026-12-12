"""Peak PIDs of a session browser on a heavy page, for the default of POC_BROWSER_PIDS_LIMIT (task B9).

Run from the repository root, once per runtime, against a stack whose nodes run with POC_BROWSER_PIDS_LIMIT=100000:
    uv run --all-extras --with websockets python poc/evidence/round2/browser_pids.py
The page holds 20 iframes, each with a dedicated worker and a canvas animation. For 30 s, a `docker stats --no-stream`
starts every 0.5 s (each takes longer than that, so they overlap). The run is merged into browser-pids.json under its
runtime, with the host cgroup's pids.peak and the threads counted in the container's own /proc (every 0.5 s too)
beside it; once both runtimes are in, `default` is twice the higher docker stats peak, rounded up to a multiple of 64.
"""

import argparse
import functools
import json
import math
import subprocess
import sys
import threading
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import TYPE_CHECKING

import httpx

sys.path.insert(0, str(Path.cwd()))

from poc.tests.e2e.cdp import Cdp, extension_zip, start_browser  # noqa: E402

if TYPE_CHECKING:
    from collections.abc import Callable

POC_URL = "http://localhost:9001"
API_KEY = Path("poc/.secrets/api-key")
OUT = Path(__file__).with_name("browser-pids.json")
IMAGE = "python:3.14-slim-trixie"
SITE = "/workspace/tmp/heavy"
PAGE = "http://localhost:8000/index.html"
FRAMES = 20

INDEX = "<!doctype html><title>heavy</title>" + "".join(
    f'<iframe src="frame.html?{i}" width="200" height="150"></iframe>' for i in range(FRAMES)
)
FRAME = """<!doctype html><canvas width="200" height="150"></canvas><script>
const worker = new Worker('worker.js');
let n = 0;
worker.onmessage = (e) => { n = e.data; };
const ctx = document.querySelector('canvas').getContext('2d');
function draw(t) {
  ctx.fillStyle = `hsl(${(t / 10) % 360}, 80%, 50%)`;
  ctx.fillRect(0, 0, 200, 150);
  ctx.fillStyle = '#000';
  ctx.beginPath();
  ctx.arc(100 + 80 * Math.sin(t / 300), 75, 20, 0, 2 * Math.PI);
  ctx.fill();
  ctx.fillText(String(n), 10, 20);
  requestAnimationFrame(draw);
}
requestAnimationFrame(draw);
</script>"""
WORKER = """let x = 0;
setInterval(() => { for (let i = 0; i < 200000; i++) x += Math.sqrt(i); postMessage(x); }, 16);
"""


def docker(*args: str) -> str:
    return subprocess.run(["docker", *args], check=True, capture_output=True, text=True).stdout.strip()


def run(client: httpx.Client, sid: str, command: str) -> str:
    resp = client.post(f"/session/{sid}/", json={"commands": [command], "timeout": 120}, timeout=180)
    resp.raise_for_status()
    [result] = resp.json()["results"]
    if result["exit_code"] != 0:
        raise RuntimeError(f"{command!r} failed: {result['output']}")
    return result["output"]


def serve(client: httpx.Client, sid: str) -> None:
    files = {"index.html": INDEX, "frame.html": FRAME, "worker.js": WORKER}
    for name, body in files.items():
        run(client, sid, f"mkdir -p {SITE} && cat > {SITE}/{name} <<'EOF'\n{body}\nEOF")
    command = f"cd {SITE} && exec python3 -m http.server 8000 --bind 127.0.0.1"
    client.post(f"/session/{sid}/exec/", json={"command": command, "timeout": 0}).raise_for_status()
    probe = "import socket; socket.create_connection(('127.0.0.1', 8000), timeout=1)"
    run(client, sid, f'for i in $(seq 100); do python3 -c "{probe}" 2>/dev/null && exit 0; sleep 0.1; done; exit 1')


def stats_pids(container: str) -> int | None:
    out = subprocess.run(
        ["docker", "stats", "--no-stream", "--format", "{{.PIDs}}", container], capture_output=True, text=True
    ).stdout.strip()
    return int(out) if out.isdigit() else None


def guest_threads(container: str) -> int | None:
    """Threads inside the container, from its own /proc: under runsc the host cgroup counts the sentry, not these."""
    proc = subprocess.run(
        ["docker", "exec", container, "sh", "-c", "cat /proc/[0-9]*/status 2>/dev/null"], capture_output=True, text=True
    )
    counts = [int(line.split()[1]) for line in proc.stdout.splitlines() if line.startswith("Threads:")]
    return sum(counts) if counts else None


def cgroup(container: str, name: str) -> int | None:
    for root in (f"system.slice/docker-{container}.scope", f"docker/{container}"):
        path = Path("/sys/fs/cgroup") / root / name
        if path.exists():
            return int(path.read_text().split()[0])
    return None


def sample(probe: Callable[[], int | None], seconds: float, interval: float) -> list[list[float]]:
    samples: list[list[float]] = []
    lock = threading.Lock()

    def one(at: float) -> None:
        pids = probe()
        if pids is not None:
            with lock:
                samples.append([round(at, 2), pids])

    threads = []
    begin = time.monotonic()
    for tick in range(int(seconds / interval)):
        time.sleep(max(begin + tick * interval - time.monotonic(), 0))
        thread = threading.Thread(target=one, args=(time.monotonic() - begin,))
        thread.start()
        threads.append(thread)
    for thread in threads:
        thread.join()
    return sorted(samples)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--seconds", type=float, default=30)
    parser.add_argument("--interval", type=float, default=0.5)
    args = parser.parse_args()

    key = API_KEY.read_text().strip()
    archive, digest = extension_zip()
    with httpx.Client(base_url=POC_URL, headers={"X-API-Key": key}, timeout=120) as client:
        resp = client.post("/session/", json={"base_image": IMAGE})
        resp.raise_for_status()
        sid = resp.json()["session_id"]
        try:
            serve(client, sid)
            resp = start_browser(client, sid, archive=archive, digest=digest)
            resp.raise_for_status()
            labels = ("--filter", "label=daiv.poc.kind=browser", "--filter", f"label=daiv.poc.session={sid}")
            container = docker("ps", "-q", "--no-trunc", *labels)
            fmt = "{{.HostConfig.Runtime}} {{.HostConfig.PidsLimit}}"
            runtime, limit = docker("inspect", "-f", fmt, container).split()
            idle = stats_pids(container)
            with Cdp(POC_URL, key, sid) as c:
                target = c.new_page(PAGE)
                frames = c.evaluate(target, "document.querySelectorAll('iframe').length")
                guest: list[list[float]] = []
                inside = threading.Thread(
                    target=lambda: guest.extend(
                        sample(functools.partial(guest_threads, container), args.seconds, args.interval)
                    )
                )
                inside.start()
                samples = sample(functools.partial(stats_pids, container), args.seconds, args.interval)
                inside.join()
            run_report = {
                "recorded_at": datetime.now(UTC).isoformat(timespec="seconds"),
                "browser_image": docker("inspect", "-f", "{{.Config.Image}}", container),
                "pids_limit": int(limit),
                "frames": frames,
                "idle_pids": idle,
                "seconds": args.seconds,
                "interval": args.interval,
                "samples": samples,
                "peak": max(pids for _, pids in samples),
                "cgroup_pids_peak": cgroup(container, "pids.peak"),
                "guest_thread_samples": guest,
                "guest_thread_peak": max(threads for _, threads in guest),
            }
        finally:
            client.delete(f"/session/{sid}/", params={"force": "true"})

    report = json.loads(OUT.read_text()) if OUT.exists() else {}
    report["page"] = f"{FRAMES} same-origin iframes, each with a dedicated worker and a canvas animation"
    report.setdefault("runs", {})[runtime] = run_report
    peaks = [r["peak"] for r in report["runs"].values()]
    if {"runc", "runsc"} <= report["runs"].keys():
        report["default"] = math.ceil(2 * max(peaks) / 64) * 64
    OUT.write_text(json.dumps(report, indent=2) + "\n")
    print(runtime, {key: value for key, value in run_report.items() if not key.endswith("samples")})
    return 0


if __name__ == "__main__":
    sys.exit(main())
