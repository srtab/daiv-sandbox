"""P5: memory of an idle session and of the node as sessions accumulate.

An idle egress session (one `true`, then --idle-seconds) is its sandbox, which holds the agent on the Go service, plus
today's sidecar. The node (node-a's sandboxd, or today's service container) is measured at each level of plain
sessions, created direct on it. Memory is what `docker stats` reports; the Go service adds the agent's RSS from inside
the sandbox and sandboxd's own rss_bytes. Appends a round to p5-<target>.json.
"""

import time
import uuid
from concurrent.futures import ThreadPoolExecutor

import common
from common import (
    BASELINE_CONTAINER,
    BENCH_IMAGE,
    DEFAULT_IMAGE,
    NODE_A_CONTAINER,
    BenchError,
    Client,
    container_id,
    container_memory,
    docker,
    egress_token_of,
    local_egress,
)
from stats import percentile

SIDECAR_FILTERS = ("label=daiv.sandbox.type=egress_proxy", "label=daiv.sandbox.egress={token}")


def container_of(sid: str) -> str:
    return container_id(sid.rpartition(".")[2])


def sidecar_of(sid: str) -> str:
    token = egress_token_of(sid)
    if token is None:
        raise BenchError(f"{sid}: no egress token on its sandbox")
    filters = [a for f in SIDECAR_FILTERS for a in ("--filter", f.format(token=token))]
    [sidecar] = docker("ps", "-q", "--no-trunc", *filters).split()
    return sidecar


def idle_session(client: Client, idle_seconds: float) -> dict:
    sid = client.create(BENCH_IMAGE, local_egress(f"Bearer P5-{uuid.uuid4()}"))
    client.check(sid, "true")
    time.sleep(idle_seconds)
    members = {"sandbox": container_of(sid)}
    if client.target == "today":
        members["sidecar"] = sidecar_of(sid)
    usage = container_memory(list(members.values()))
    row = {name: usage[cid] for name, cid in members.items()}
    row["total"] = sum(row.values())
    if client.target == "poc":
        row["agent_rss"] = int(client.check(sid, "ps -o rss= -C daiv-agent").split()[0]) * 1024
    client.delete(sid)
    return row


def node_memory(client: Client) -> dict:
    name = NODE_A_CONTAINER if client.target == "poc" else BASELINE_CONTAINER
    row = {"container": container_memory([name])[name]}
    if client.target == "poc":
        row["rss_bytes"] = client.call("GET", "/-/node/").json()["rss_bytes"]
    return row


def levels(client: Client, counts: list[int], idle_seconds: float) -> dict:
    sessions: list[str] = []
    rows = {}
    with ThreadPoolExecutor(8) as pool:
        try:
            for level in sorted(counts):
                sessions += pool.map(lambda _: client.create(DEFAULT_IMAGE), range(level - len(sessions)))
                time.sleep(idle_seconds)
                row = node_memory(client)
                row["sandboxes"] = sum(container_memory([container_of(s) for s in sessions]).values())
                rows[str(level)] = row
        finally:
            list(pool.map(client.delete, sessions))
    return rows


def measure(client: Client, args) -> dict:
    idle = [idle_session(client, args.idle_seconds) for _ in range(args.idle_sessions)]
    return {"idle": idle, "levels": levels(client, args.levels, args.idle_seconds)}


def summarize(rounds: list[dict]) -> dict:
    idle = [row for r in rounds for row in r["idle"]]
    level_rows: dict[str, list[dict]] = {}
    for r in rounds:
        for level, row in r["levels"].items():
            level_rows.setdefault(level, []).append(row)
    return {
        "idle_p50_bytes": {key: percentile([row[key] for row in idle], 50) for key in idle[0]} if idle else {},
        "node_p50_bytes": {
            level: {key: percentile([row[key] for row in rows], 50) for key in rows[0]}
            for level, rows in level_rows.items()
        },
    }


if __name__ == "__main__":
    p = common.parser(__doc__)
    p.add_argument("--idle-sessions", type=int, default=5)
    p.add_argument("--idle-seconds", type=float, default=10)
    p.add_argument("--levels", type=int, nargs="+", default=[0, 10, 50])
    args = p.parse_args()
    if args.quick:
        args.idle_sessions, args.idle_seconds, args.levels = 1, 2, [0, 2]
    common.main("p5", args, measure, summarize)
