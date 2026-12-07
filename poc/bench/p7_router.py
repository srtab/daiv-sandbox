"""P7: router overhead: P1's fs suite on the small corpus through router-1 and direct to node-a.

Rounds alternate which path goes first and samples pool per label; the summary gives both paths' percentiles
and what the router adds at p50 and p95. POC only; writes p7-poc.json.
"""

from collections import defaultdict

import common
from common import DEFAULT_IMAGE, NODE_A_URL, ROUTER_URL, Client, run_benchmarks, secret, summary_ms
from stats import percentile

PATHS = {"router": (ROUTER_URL, "api-key"), "direct": (NODE_A_URL, "node-api-key")}


def measure(client: Client, args) -> dict:
    out = client.ledger.parent / "p7"
    pools: dict[str, dict[str, list[float]]] = defaultdict(lambda: {path: [] for path in PATHS})
    for r in range(args.rounds):
        for path in list(PATHS) if r % 2 == 0 else list(PATHS)[::-1]:
            url, key = PATHS[path]
            groups = run_benchmarks(
                url,
                secret(key),
                out / f"r{r + 1}-{path}",
                ops=["fs"],
                corpora=[args.corpus],
                image=args.image,
                iterations=args.iterations,
                warmup=args.warmup,
            )
            for label, samples in groups["fs"].items():
                pools[label][path].extend(samples)
    return dict(pools)


def summarize(rounds: list[dict]) -> dict:
    summary = {}
    for label in rounds[0]:
        pooled = {path: [s for r in rounds for s in r[label][path]] for path in PATHS}
        row = {path: summary_ms(samples) for path, samples in pooled.items()}
        for q in (50, 95):
            row[f"added_p{q}_ms"] = percentile(pooled["router"], q) - percentile(pooled["direct"], q)
        summary[label] = row
    return summary


if __name__ == "__main__":
    p = common.parser(__doc__, targets=("poc",))
    p.add_argument("--rounds", type=int, default=3)
    p.add_argument("--iterations", type=int, default=30)
    p.add_argument("--warmup", type=int, default=3)
    p.add_argument("--corpus", default="small")
    p.add_argument("--image", default=DEFAULT_IMAGE)
    args = p.parse_args()
    if args.quick:
        args.rounds, args.iterations, args.warmup = 1, 2, 1
    common.main("p7", args, measure, summarize)
