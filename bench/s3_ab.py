"""S3 A/B: per round, two egress sessions on node-a pinned to a cpuset send the S3 burst at once.

python bench/s3_ab.py --rounds 10 --cpuset 0-3 --label control|fixed --out FILE.jsonl

Each round creates two egress sessions on node-a, pins both sandboxes with `docker update --cpuset-cpus`, runs
the LOAD program of docs/rewrite/evidence/logs/s3diag/s3diag2.py (1,000 HTTPS requests, 100 concurrent) in both at once,
and force-deletes them. FILE gets one JSON line per session, then a final line with the requests lost per round.
A request is lost when it gets no 200; a session whose run broke counts all its requests as lost. A session that
lost requests also carries the tail of its agent's log.
"""

import argparse
import hashlib
import json
import subprocess
import threading
import uuid
from pathlib import Path
from typing import TextIO

import httpx
from common import (
    BENCH_IMAGE,
    NODE_A_CONTAINER,
    NODE_A_URL,
    BenchError,
    container_id,
    docker,
    local_egress,
    now,
    secret,
)

REQUESTS = 1000
CONCURRENCY = 100
RUN_TIMEOUT = 900
AGENT_LOG_LINES = 50
NODE_ENV = (
    "DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS",
    "DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS",
    "DAIV_SANDBOX_DEFAULT_CPUS",
    "DAIV_SANDBOX_RUNTIME",
)

LOAD = r"""
import collections, concurrent.futures, json, sys, time, urllib.request
total, concurrency = int(sys.argv[1]), int(sys.argv[2])
t0 = time.monotonic()
def one(i):
    started = time.monotonic()
    req = urllib.request.Request(f"https://upstream.sandbox.test/echo?i={i}", headers={"Connection": "close"})
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            body = json.load(resp)
        return str(resp.status), body["authorization_sha256"], None
    except Exception as exc:
        reason = getattr(exc, "reason", None)
        return type(exc).__name__, "none", {"i": i, "repr": repr(exc)[:300], "reason": repr(reason)[:300],
            "at_s": round(started - t0, 2), "took_s": round(time.monotonic() - started, 2)}
import threading
peak = {"n": 0, "states": {}}
stop = threading.Event()
def sample():
    while not stop.is_set():
        n, states = 0, collections.Counter()
        for f in ("/proc/net/tcp", "/proc/net/tcp6"):
            try:
                rows = open(f).read().splitlines()[1:]
            except OSError:
                continue
            for row in rows:
                cols = row.split()
                if cols[1].endswith(":0C38"):
                    n += 1; states[cols[3]] += 1
        if n > peak["n"]:
            peak["n"], peak["states"] = n, dict(states)
        time.sleep(0.02)
th = threading.Thread(target=sample, daemon=True); th.start()
with concurrent.futures.ThreadPoolExecutor(concurrency) as pool:
    results = list(pool.map(one, range(total)))
stop.set()
print(json.dumps({"status": collections.Counter(r[0] for r in results),
                  "sha256": collections.Counter(r[1] for r in results),
                  "failures": [r[2] for r in results if r[2]], "wall_s": round(time.monotonic() - t0, 2), "peak_3128": peak}))
"""  # noqa: E501


def sha256(value: str) -> str:
    return hashlib.sha256(value.encode()).hexdigest()


def sandbox(session_id: str) -> str:
    return container_id(session_id.rpartition(".")[2])


def burst(client: httpx.Client, session_id: str) -> dict:
    """The LOAD summary from one session, or {"error": ...} when its run did not return one."""
    command = f"python3 - '{REQUESTS}' '{CONCURRENCY}' <<'PY'\n{LOAD}\nPY"
    try:
        resp = client.post(f"/session/{session_id}/", json={"commands": [command], "timeout": RUN_TIMEOUT})
    except httpx.HTTPError as exc:
        return {"error": f"{type(exc).__name__}: {exc}"}
    if resp.status_code != 200:
        return {"error": f"run answered {resp.status_code}: {resp.text[:500]}"}
    [result] = resp.json()["results"]
    try:
        return {"rc": result["exit_code"], **json.loads(result["output"].strip().splitlines()[-1])}
    except ValueError, IndexError:
        return {"error": f"exit {result['exit_code']}: {result['output'][-500:]}"}


def agent_log(cid: str) -> list[str]:
    """The last lines the sandbox's agent wrote, with Docker's host-clock timestamps."""
    proc = subprocess.run(
        ["docker", "logs", "--timestamps", "--tail", str(AGENT_LOG_LINES), cid], capture_output=True, text=True
    )
    return (proc.stdout + proc.stderr).splitlines()


def node_a() -> dict:
    env = docker("inspect", "--format", "{{json .Config.Env}}", NODE_A_CONTAINER)
    pairs = dict(item.partition("=")[::2] for item in json.loads(env))
    return {
        "version": httpx.get(f"{NODE_A_URL}/-/version/", timeout=10).json()["version"],
        "env": {name: pairs.get(name) for name in NODE_ENV},
    }


def run_round(client: httpx.Client, args: argparse.Namespace, round_no: int, out: TextIO) -> tuple[int, int]:
    """Writes the round's two session lines and returns its (lost, answered with the other token) counts."""
    tokens = [f"Bearer s3ab-{uuid.uuid4()}" for _ in range(2)]
    sids: list[str] = []
    try:
        for token in tokens:
            resp = client.post("/session/", json={"base_image": BENCH_IMAGE, "egress": local_egress(token)})
            if resp.status_code != 200:
                raise BenchError(f"create answered {resp.status_code}: {resp.text[:500]}")
            sids.append(resp.json()["session_id"])
        cids = [sandbox(sid) for sid in sids]
        docker("update", "--cpuset-cpus", args.cpuset, *cids)
        pinned = [
            docker("inspect", "--format", "{{.HostConfig.CpusetCpus}} {{.HostConfig.NanoCpus}}", c).split()
            for c in cids
        ]
        started = now()
        results: dict[int, dict] = {}
        threads = [threading.Thread(target=lambda i=i: results.update({i: burst(client, sids[i])})) for i in range(2)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        lost = other = 0
        for i, token in enumerate(tokens):
            summary = results[i]
            status, hashes = summary.get("status", {}), summary.get("sha256", {})
            session_lost = REQUESTS - status.get("200", 0)
            theirs = hashes.get(sha256(tokens[1 - i]), 0)
            lost += session_lost
            other += theirs
            line = {
                "round": round_no,
                "session": i,
                "label": args.label,
                "cpuset": args.cpuset,
                "sandbox_cpuset": pinned[i][0],
                "sandbox_cpus": int(pinned[i][1]) / 1e9,
                "started_utc": started,
                "status": status,
                "own": hashes.get(sha256(token), 0),
                "other": theirs,
                "lost": session_lost,
                "failures": summary.get("failures", []),
                "wall_s": summary.get("wall_s"),
                "peak_3128": summary.get("peak_3128"),
                "rc": summary.get("rc"),
                "error": summary.get("error"),
                "agent_log": agent_log(cids[i]) if session_lost else [],
            }
            out.write(json.dumps(line) + "\n")
            out.flush()
        return lost, other
    finally:
        for sid in sids:
            client.delete(f"/session/{sid}/", params={"force": "true"})


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--rounds", type=int, default=10)
    parser.add_argument("--cpuset", default="0-3")
    parser.add_argument("--label", choices=["control", "fixed"], required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    node = node_a()
    lost: list[int] = []
    other = 0
    headers = {"X-API-Key": secret("node-api-key")}
    with (
        httpx.Client(base_url=NODE_A_URL, headers=headers, timeout=RUN_TIMEOUT + 100) as client,
        args.out.open("w") as out,
    ):
        started = now()
        for r in range(1, args.rounds + 1):
            round_lost, round_other = run_round(client, args, r, out)
            lost.append(round_lost)
            other += round_other
            print(f"S3 A/B {args.label} round {r}: {lost[-1]} lost", flush=True)
        final = {
            "label": args.label,
            "cpuset": args.cpuset,
            "rounds": args.rounds,
            "requests_per_round": 2 * REQUESTS,
            "lost_per_round": lost,
            "lost_total": sum(lost),
            "rounds_with_loss": sum(n > 0 for n in lost),
            "other_total": other,
            "node_a": node,
            "started_utc": started,
            "finished_utc": now(),
        }
        out.write(json.dumps(final) + "\n")
    print(json.dumps(final))


if __name__ == "__main__":
    main()
