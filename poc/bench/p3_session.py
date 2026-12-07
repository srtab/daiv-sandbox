"""P3: session start, create then the first fs/ls, without network and with an egress block.

create_ms times POST /session/; ready_ms runs from that POST until the first fs/ls answers. Ledgering today's
egress token and the force-delete happen after the timers stop, and the variants alternate. Seed timings come
from P1's seed suite: the round copies this target's seed cells from p1.json when the results dir holds one.
Appends a round to p3-<target>.json.
"""

import time
import uuid

import common
from common import DEFAULT_IMAGE, Client, local_egress, read_json, summary_ms

VARIANTS = ("plain", "egress")


def start(client: Client, variant: str) -> tuple[float, float]:
    egress = local_egress(f"Bearer P3-{uuid.uuid4()}") if variant == "egress" else None
    started = time.perf_counter()
    sid = client.create(DEFAULT_IMAGE, egress, defer_token=True)
    created = time.perf_counter()
    client.fs(sid, "ls", path="/workspace")
    ready = time.perf_counter()
    client.track_egress(sid)
    client.delete(sid)
    return (created - started) * 1e3, (ready - started) * 1e3


def p1_seed(client: Client) -> list[dict] | None:
    path = client.ledger.parent / "p1.json"
    if not path.exists():
        return None
    cells = [c for c in read_json(path)["cells"] if c["suite"] == "seed"]
    return [{"image": c["image"], "corpus": c["corpus"], **c[client.target]} for c in cells]


def measure(client: Client, args) -> dict:
    for _ in range(args.warmup):
        for variant in VARIANTS:
            start(client, variant)
    data: dict = {v: {"create_ms": [], "ready_ms": []} for v in VARIANTS}
    for i in range(args.iterations):
        for variant in VARIANTS if i % 2 == 0 else VARIANTS[::-1]:
            create_ms, ready_ms = start(client, variant)
            data[variant]["create_ms"].append(create_ms)
            data[variant]["ready_ms"].append(ready_ms)
    data["seed_from_p1"] = p1_seed(client)
    return data


def summarize(rounds: list[dict]) -> dict:
    summary: dict = {
        v: {m: summary_ms([s for r in rounds for s in r[v][m]]) for m in ("create_ms", "ready_ms")} for v in VARIANTS
    }
    summary["seed_from_p1"] = rounds[-1]["seed_from_p1"]
    return summary


if __name__ == "__main__":
    p = common.parser(__doc__)
    p.add_argument("--iterations", type=int, default=20)
    p.add_argument("--warmup", type=int, default=1)
    args = p.parse_args()
    if args.quick:
        args.iterations = 2
    common.main("p3", args, measure, summarize)
