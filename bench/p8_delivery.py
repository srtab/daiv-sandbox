"""P8: agent delivery: create to first fs/ls with node-a on DAIV_SANDBOX_AGENT_DELIVERY=volume and on =copy.

node-a is recreated on the stack's runtime for each mode, rounds alternate which mode goes first, and node-a is
put back on the volume mode at the end. POC only; writes p8-poc.json.
"""

import common
from common import NODE_A_URL, Client, make_poc, summary_ms, wait_http
from p3_session import start
from stats import percentile

MODES = ("volume", "copy")


def recreate(mode: str, runtime: str) -> None:
    make_poc("recreate-node-a", {"DAIV_SANDBOX_AGENT_DELIVERY": mode, "DAIV_SANDBOX_RUNTIME": runtime})
    wait_http(NODE_A_URL, 120)


def measure(client: Client, args) -> dict:
    data = {mode: {"create_ms": [], "ready_ms": []} for mode in MODES}
    try:
        for r in range(args.rounds):
            for mode in MODES if r % 2 == 0 else MODES[::-1]:
                recreate(mode, args.runtime)
                with Client("poc", client.ledger.parent) as fresh:
                    for _ in range(args.warmup):
                        start(fresh, "plain")
                    for _ in range(args.iterations):
                        create_ms, ready_ms = start(fresh, "plain")
                        data[mode]["create_ms"].append(create_ms)
                        data[mode]["ready_ms"].append(ready_ms)
    finally:
        recreate("volume", args.runtime)
    return data


def summarize(rounds: list[dict]) -> dict:
    pooled = {m: {k: [s for r in rounds for s in r[m][k]] for k in ("create_ms", "ready_ms")} for m in MODES}
    summary: dict = {m: {k: summary_ms(v) for k, v in rows.items()} for m, rows in pooled.items()}
    for k in ("create_ms", "ready_ms"):
        summary[f"copy_minus_volume_p50_{k}"] = percentile(pooled["copy"][k], 50) - percentile(pooled["volume"][k], 50)
    return summary


if __name__ == "__main__":
    p = common.parser(__doc__, targets=("poc",))
    p.add_argument("--runtime", choices=["runsc", "runc"], required=True)
    p.add_argument("--rounds", type=int, default=2)
    p.add_argument("--iterations", type=int, default=10)
    p.add_argument("--warmup", type=int, default=1)
    args = p.parse_args()
    if args.quick:
        args.rounds, args.iterations = 1, 2
    common.main("p8", args, measure, summarize)
