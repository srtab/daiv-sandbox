"""P9: the session browser, today against the Go service: start, CDP round trip and page loads. Not gated.

BASELINE_PORT=8889 uv run --all-extras --with websockets python bench/p9_browser.py --runtime runsc|runc \
    --rounds 5 --results-dir DIR

Needs today's service (`baseline.py start --runtime R --results-dir DIR`) and the Go stack (`make up`) up on
the same runtime; the Go side is node-a, direct. Each round visits both targets, in the order `round_targets` gives.
Per target it creates an egress session, starts a dev server on the sandbox's loopback, then times, at DAIV's default
limits (1 GiB, 1 CPU): the first browser start (with the extension archive), a plain stop, the warm start that follows
it (archive left out, as DAIV does once it is cached), opening the CDP tunnel, `Runtime.evaluate` of `1+1`, and
`Page.navigate` until `Page.loadEventFired` for the sandbox's `localhost:8000` page and for the egress echo, each with
a fresh query string. A page load that overlapped a crash of Chromium's network service (a new line in its
chromium.log) is flagged, and the summary reports the samples without them too. A target's round that ends in an
error is repeated, up to 5 attempts; each failed attempt is kept with its error and whether the browser process left a
fatal crash dump (runsc on this host, see test_browser.py). Writes <results>/p9.json after every round.
"""

import argparse
import contextlib
import hashlib
import json
import sys
import time
import uuid
from pathlib import Path

import httpx
from common import (
    BASELINE_CONTAINER,
    DEFAULT_IMAGE,
    NODE_A_CONTAINER,
    REPO_ROOT,
    UPSTREAM,
    BenchError,
    Client,
    docker,
    environment,
    local_egress,
    now,
    results_dir,
    round_targets,
    summary_ms,
    target_key,
    write_json,
)
from stats import compare
from websockets.exceptions import WebSocketException

sys.path.insert(0, str(REPO_ROOT))
from tests.e2e.cdp import Cdp, CdpError, extension_zip, start_browser, stop_browser  # noqa: E402
from tests.e2e.test_browser import browser_crashed, network_crashes  # noqa: E402

MEMORY = 1 << 30
CPUS = 1.0
SITE = "/workspace/tmp/site"
TITLE = "daiv p9 page"
PAGES = {"localhost": "http://localhost:8000/", "egress": f"https://{UPSTREAM}/echo"}
EXPRESSION = {"expression": "1+1", "returnByValue": True}
RTT_WARMUP = 10
LOAD_TIMEOUT = 30.0
ATTEMPTS = 5
BROWSER_LABELS = {
    "today": ("label=daiv.sandbox.type=browser", "label=daiv.sandbox.session={sid}"),
    "poc": ("label=daiv.sandbox.kind=browser", "label=daiv.sandbox.owner={sid}"),
}
RUNTIME_ENV = {"today": (BASELINE_CONTAINER, "DAIV_SANDBOX_RUNTIME"), "poc": (NODE_A_CONTAINER, "DAIV_SANDBOX_RUNTIME")}
TIMED = ("first_start_ms", "stop_ms", "warm_start_ms", "cdp_connect_ms")
FAILURE_KEYS = ("phase", "error", "browser_process_crashed", "network_crashes")


class LoadError(Exception):
    pass


def container_env(container: str) -> dict[str, str]:
    env = json.loads(docker("inspect", "--format", "{{json .Config.Env}}", container))
    return dict(item.partition("=")[::2] for item in env)


def check_runtime(runtime: str) -> dict[str, str]:
    found = {target: container_env(c).get(name, "") or "runsc" for target, (c, name) in RUNTIME_ENV.items()}
    if any(value != runtime for value in found.values()):
        raise BenchError(f"--runtime {runtime}, but the targets run {found}")
    return found


def serve(client: Client, sid: str) -> None:
    """`python3 -m http.server 8000` on the sandbox's loopback, started through `run` on both targets."""
    html = f"<html><head><title>{TITLE}</title></head><body>ok</body></html>"
    server = "nohup python3 -m http.server 8000 --bind 127.0.0.1 </dev/null >/dev/null 2>&1 &"
    client.check(sid, f"mkdir -p {SITE} && printf '%s' '{html}' > {SITE}/index.html && cd {SITE} && ({server})")
    probe = "import socket; socket.create_connection(('127.0.0.1', 8000), timeout=1)"
    client.check(sid, f'for i in $(seq 100); do python3 -c "{probe}" 2>/dev/null && exit 0; sleep 0.1; done; exit 1')


def browser_containers(target: str, sid: str) -> list[str]:
    filters = [a for f in BROWSER_LABELS[target] for a in ("--filter", f.format(sid=sid))]
    return docker("ps", "-aq", "--no-trunc", *filters).split()


def timed_start(client: Client, sid: str, archive: bytes | None, digest: str) -> tuple[float, dict]:
    started = time.perf_counter()
    resp = start_browser(client.http, sid, archive=archive, digest=digest, memory=MEMORY, cpus=CPUS)
    ms = (time.perf_counter() - started) * 1e3
    if resp.status_code != 200:
        raise BenchError(f"browser start answered {resp.status_code}: {resp.text[:300]}")
    return ms, resp.json()


def page_load(c: Cdp, page: str, url: str) -> float:
    """Milliseconds from sending Page.navigate to the page's Page.loadEventFired."""
    session = c.sessions[page]
    c.events.clear()
    started = time.perf_counter()
    result = c.call("Page.navigate", {"url": url}, target=page, timeout=LOAD_TIMEOUT)
    if "errorText" in result:
        raise LoadError(result["errorText"])
    deadline = time.monotonic() + LOAD_TIMEOUT
    seen = 0
    while True:
        for event in c.events[seen:]:
            if event.get("method") == "Page.loadEventFired" and event.get("sessionId") == session:
                return (time.perf_counter() - started) * 1e3
        seen = len(c.events)
        c.receive(deadline)


def loaded_right(c: Cdp, page: str, kind: str, url: str, token: str) -> bool:
    """Whether the page shows `url`, and is the dev server's page or an echo that carried the session's token."""
    if c.evaluate(page, "location.href") != url:
        return False
    if kind == "localhost":
        return c.evaluate(page, "document.title") == TITLE
    echo = json.loads(c.evaluate(page, "document.querySelector('pre').textContent"))
    return echo["authorization_sha256"] == hashlib.sha256(token.encode()).hexdigest()


def page_loads(c: Cdp, page: str, container: str, loads: int, token: str) -> dict[str, list[dict]]:
    kinds = list(PAGES)
    samples: dict[str, list[dict]] = {kind: [] for kind in kinds}
    crashes = network_crashes(container)
    for i in range(loads):
        for kind in kinds if i % 2 == 0 else kinds[::-1]:
            url = f"{PAGES[kind]}?p9={uuid.uuid4().hex[:12]}"
            sample: dict = {}
            try:
                sample["ms"] = page_load(c, page, url)
                sample["ok"] = loaded_right(c, page, kind, url, token)
            except (LoadError, CdpError, TimeoutError, json.JSONDecodeError) as exc:
                sample["error"] = f"{type(exc).__name__}: {exc}"[:300]
            after = network_crashes(container)
            sample["network_crash"] = after > crashes
            crashes = after
            samples[kind].append(sample)
    return samples


def attempt(client: Client, archive: bytes, digest: str, args: argparse.Namespace) -> dict:
    token = f"Bearer P9-{uuid.uuid4()}"
    data: dict = {"started_at": now(), "phase": "create"}
    sid = client.create(DEFAULT_IMAGE, local_egress(token))
    try:
        data["phase"] = "serve"
        serve(client, sid)
        data["phase"] = "first start"
        data["first_start_ms"], first = timed_start(client, sid, archive, digest)
        data["first"] = {k: first[k] for k in ("started", "profile", "restored_urls")}
        [container] = browser_containers(client.target, sid)
        data["phase"] = "stop"
        started = time.perf_counter()
        resp = stop_browser(client.http, sid)
        data["stop_ms"] = (time.perf_counter() - started) * 1e3
        if resp.status_code != 200:
            raise BenchError(f"browser stop answered {resp.status_code}: {resp.text[:300]}")
        data["stopped"] = resp.json()
        data["phase"] = "warm start"
        data["warm_start_ms"], warm = timed_start(client, sid, None, digest)
        data["warm"] = {k: warm[k] for k in ("started", "profile", "restored_urls")}
        data["phase"] = "cdp connect"
        started = time.perf_counter()
        with Cdp(client.url, target_key(client.target), sid, timeout=LOAD_TIMEOUT) as c:
            data["cdp_connect_ms"] = (time.perf_counter() - started) * 1e3
            data["phase"] = "round trips"
            page = c.new_page()
            c.call("Page.enable", target=page)
            for _ in range(RTT_WARMUP):
                c.call("Runtime.evaluate", EXPRESSION, target=page)
            rtt = []
            for _ in range(args.rtt_samples):
                started = time.perf_counter()
                result = c.call("Runtime.evaluate", EXPRESSION, target=page)
                rtt.append((time.perf_counter() - started) * 1e3)
                if result["result"].get("value") != 2:
                    raise BenchError(f"Runtime.evaluate of 1+1 gave {result}")
            data["cdp_rtt_ms"] = rtt
            data["phase"] = "page loads"
            data["loads"] = page_loads(c, page, container, args.loads, token)
        data["network_crashes"] = network_crashes(container)
        del data["phase"]
    except (BenchError, CdpError, TimeoutError, httpx.HTTPError, WebSocketException, OSError, ValueError) as exc:
        data["error"] = f"{type(exc).__name__}: {exc}"[:500]
        for container in browser_containers(client.target, sid):
            data["network_crashes"] = network_crashes(container)
            data["browser_process_crashed"] = browser_crashed(container)
    finally:
        with contextlib.suppress(BenchError, httpx.HTTPError):
            client.delete(sid)
    return data


def measure(client: Client, archive: bytes, digest: str, args: argparse.Namespace) -> dict:
    """The first attempt that ends without an error, or the last of ATTEMPTS, with the failed ones before it."""
    failed = []
    for _ in range(ATTEMPTS):
        data = attempt(client, archive, digest, args)
        if "error" not in data:
            break
        failed.append(data)
        print(f"P9 {client.target}: attempt failed: {data['error']}", flush=True)
    else:
        failed.pop()
    data["failed_attempts"] = failed
    return data


def metric_samples(runs: list[dict]) -> dict[str, list[float]]:
    metrics = {name: [run[name] for run in runs if name in run] for name in TIMED}
    metrics["cdp_rtt_ms"] = [s for run in runs for s in run.get("cdp_rtt_ms", [])]
    for kind in PAGES:
        good = [s for run in runs for s in run.get("loads", {}).get(kind, []) if "ms" in s and s.get("ok")]
        metrics[f"load_{kind}_ms"] = [s["ms"] for s in good]
        metrics[f"load_{kind}_ms_no_crash"] = [s["ms"] for s in good if not s["network_crash"]]
    return metrics


def summarize(rounds: list[dict]) -> dict:
    """Per target: percentiles, load counts and failed attempts; then each metric compared by P1's rule, ungated.

    The `*_all_attempts` metrics add the phases a failed attempt completed before it failed to the final attempts'.
    """
    summary: dict = {}
    metrics: dict = {}
    for target in ("today", "poc"):
        runs = [r[target] for r in rounds]
        metrics[target] = metric_samples(runs)
        attempts = metric_samples([a for run in runs for a in (*run["failed_attempts"], run)])
        metrics[target] |= {f"{name}_all_attempts": attempts[name] for name in (*TIMED, "cdp_rtt_ms")}
        row: dict = {
            "rounds_with_error": [r["round"] for r in rounds if "error" in r[target]],
            "failed_attempts": [
                {"round": r["round"], **{k: f.get(k) for k in FAILURE_KEYS}}
                for r in rounds
                for f in r[target]["failed_attempts"]
            ],
        }
        row |= {name: summary_ms(samples) for name, samples in metrics[target].items()}
        for kind in PAGES:
            samples = [s for run in runs for s in run.get("loads", {}).get(kind, [])]
            row[f"load_{kind}_counts"] = {
                "samples": len(samples),
                "errors": sum("error" in s for s in samples),
                "wrong_page": sum("ms" in s and not s.get("ok") for s in samples),
                "overlapped_network_crash": sum(s["network_crash"] for s in samples),
            }
        row["network_crashes_per_round"] = [run.get("network_crashes") for run in runs]
        summary[target] = row
    today, poc = metrics["today"], metrics["poc"]
    summary["compare"] = {name: compare(today[name], poc[name]) for name in today if today[name] and poc[name]}
    return summary


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--runtime", choices=["runsc", "runc"], required=True)
    parser.add_argument("--rounds", type=int, default=5)
    parser.add_argument("--rtt-samples", type=int, default=200)
    parser.add_argument("--loads", type=int, default=10, help="page loads of each kind per round and target")
    parser.add_argument("--results-dir", type=lambda p: results_dir(Path(p)))
    parser.add_argument("--quick", action="store_true", help="1 round, 20 round trips, 2 loads: a dry run")
    args = parser.parse_args()
    if args.quick:
        args.rounds, args.rtt_samples, args.loads = 1, 20, 2
    out = args.results_dir or results_dir()
    runtimes = check_runtime(args.runtime)
    archive, digest = extension_zip("daiv-p9")
    report: dict = {
        "id": "p9",
        "environment": environment(args.runtime, args.quick),
        "runtimes": runtimes,
        "node_a_env": {
            k: v for k, v in container_env(NODE_A_CONTAINER).items() if k.startswith("DAIV_SANDBOX_") and "KEY" not in k
        },
        "settings": {
            "rounds": args.rounds,
            "rtt_samples": args.rtt_samples,
            "rtt_warmup": RTT_WARMUP,
            "loads_per_kind": args.loads,
            "memory_bytes": MEMORY,
            "cpus": CPUS,
            "image": DEFAULT_IMAGE,
            "pages": PAGES,
        },
        "rounds": [],
    }
    path = out / "p9.json"
    clients = {target: Client(target, out) for target in ("today", "poc")}
    try:
        for r in range(args.rounds):
            entry: dict = {"round": r + 1, "order": list(round_targets(r))}
            for target in entry["order"]:
                entry[target] = measure(clients[target], archive, digest, args)
                print(f"P9 round {r + 1} {target}: {entry[target].get('error') or 'ok'}", flush=True)
            report["rounds"].append(entry)
            report["summary"] = summarize(report["rounds"])
            report["finished_at"] = now()
            write_json(path, report)
    finally:
        for client in clients.values():
            client.close()
    print(json.dumps(report["summary"], indent=1))
    print(f"P9 -> {path}")


if __name__ == "__main__":
    main()
