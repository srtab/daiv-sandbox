"""P6: concurrency: N sessions, each looping fs ops for --duration seconds; latency, errors and throughput.

The sessions are created direct on node-a (or today's service) and seeded with the small corpus before the clock
starts. One worker per session runs ls, read, write, grep and glob in turn on its own connection; a non-200 answer,
an error body or a transport error counts as an error. Appends a round to p6-<target>.json with each level run.
"""

import base64
import itertools
import threading
import time
from concurrent.futures import ThreadPoolExecutor

import common
import httpx
from common import DEFAULT_IMAGE, TIMEOUT, Client, corpus, summary_ms, target_key

OPS = ("ls", "read", "write", "grep", "glob")
MAX_ERRORS_KEPT = 50


def start(client: Client, n: int) -> list[str]:
    archive = corpus("small")

    def one(_: int) -> str:
        sid = client.create(DEFAULT_IMAGE)
        client.seed(sid, archive)
        return sid

    with ThreadPoolExecutor(8) as pool:
        return list(pool.map(one, range(n)))


def bodies(root: str, worker: int) -> dict:
    content = base64.b64encode(b"x" * 1024).decode()
    count = itertools.count()
    return {
        "ls": lambda: {"path": root},
        "read": lambda: {"path": f"{root}/README.md"},
        "write": lambda: {"path": f"/workspace/tmp/p6-{worker}-{next(count)}.txt", "content": content},
        "grep": lambda: {"pattern": "import", "path": "/workspace/repo"},
        "glob": lambda: {"pattern": "**/*.py", "path": "/workspace/repo"},
    }


def level(client: Client, n: int, duration: float) -> dict:
    sessions = start(client, n)
    root = next(e["path"] for e in client.fs(sessions[0], "ls", path="/workspace/repo")["entries"] if e["is_dir"])
    samples: dict[str, list[float]] = {op: [] for op in OPS}
    errors: list[str] = []
    lock = threading.Lock()
    deadline = time.monotonic() + duration

    def work(i: int) -> None:
        make = bodies(root, i)
        headers = {"X-API-Key": target_key(client.target)}
        with httpx.Client(base_url=client.url, headers=headers, timeout=TIMEOUT) as http:
            k = i
            while time.monotonic() < deadline:
                op = OPS[k % len(OPS)]
                k += 1
                error = None
                started = time.perf_counter()
                try:
                    resp = http.post(f"/session/{sessions[i]}/fs/{op}", json=make[op]())
                    if resp.status_code != 200 or resp.json().get("error"):
                        error = f"{op}: {resp.status_code} {resp.text[:200]}"
                except (httpx.HTTPError, ValueError) as exc:
                    error = f"{op}: {type(exc).__name__}: {exc}"
                ms = (time.perf_counter() - started) * 1e3
                with lock:
                    samples[op].append(round(ms, 2))
                    if error:
                        errors.append(error)

    started = time.monotonic()
    threads = [threading.Thread(target=work, args=(i,)) for i in range(n)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    elapsed = time.monotonic() - started
    with ThreadPoolExecutor(8) as pool:
        list(pool.map(client.delete, sessions))
    kept = errors[:MAX_ERRORS_KEPT]
    return {"sessions": n, "elapsed_s": elapsed, "samples_ms": samples, "errors": kept, "error_count": len(errors)}


def measure(client: Client, args) -> dict:
    return {"levels": {str(n): level(client, n, args.duration) for n in args.levels}}


def summarize(rounds: list[dict]) -> dict:
    summary = {}
    for r in rounds:
        for n, run in r["levels"].items():
            ops = {op: summary_ms(s) for op, s in run["samples_ms"].items()}
            every = [s for samples in run["samples_ms"].values() for s in samples]
            summary[n] = {
                "sessions": run["sessions"],
                "ops": ops,
                "all": summary_ms(every),
                "error_count": run["error_count"],
                "ops_per_s": len(every) / run["elapsed_s"],
            }
    return summary


if __name__ == "__main__":
    p = common.parser(__doc__)
    p.add_argument("--levels", type=int, nargs="+", default=[10, 25, 50])
    p.add_argument("--duration", type=float, default=120)
    args = p.parse_args()
    if args.quick:
        args.levels, args.duration = [2], 5
    common.main("p6", args, measure, summarize)
