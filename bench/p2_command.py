"""P2: command latency through the run endpoint: `true`, and `git status` on a committed django checkout.

Each sample is one command in one request, timed at the client, in one session per round. The django corpus is
seeded and committed untimed first. Appends a round to p2-<target>.json.
"""

import common
from common import BENCH_IMAGE, BenchError, Client, corpus, summary_ms, timed

COMMANDS = {"true": "true", "git_status": "git status"}
GIT_SETUP = "git init -q && git add -A && git -c user.name=bench -c user.email=bench@sandbox.test commit -q -m corpus"


def measure(client: Client, args) -> dict:
    counts = {"true": args.true, "git_status": args.git}
    sid = client.create(BENCH_IMAGE)
    client.seed(sid, corpus(args.corpus))
    client.check(sid, GIT_SETUP, timeout=900)
    data = {}
    for name, command in COMMANDS.items():
        for _ in range(args.warmup):
            client.check(sid, command)
        samples = []
        for _ in range(counts[name]):
            ms, result = timed(lambda c=command: client.run(sid, c))
            if result["exit_code"] != 0:
                raise BenchError(f"{command}: {result}")
            samples.append(ms)
        data[name] = samples
    client.delete(sid)
    return data


def summarize(rounds: list[dict]) -> dict:
    return {name: summary_ms([s for r in rounds for s in r[name]]) for name in COMMANDS}


if __name__ == "__main__":
    p = common.parser(__doc__)
    p.add_argument("--true", type=int, default=50)
    p.add_argument("--git", type=int, default=30)
    p.add_argument("--warmup", type=int, default=3)
    p.add_argument("--corpus", default="large")
    args = p.parse_args()
    if args.quick:
        args.true, args.git, args.warmup, args.corpus = 2, 2, 1, "small"
    common.main("p2", args, measure, summarize)
