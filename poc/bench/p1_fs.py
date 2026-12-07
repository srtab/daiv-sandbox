"""P1: fs op latency, today vs POC-direct, through `python -m benchmarks` unchanged.

Each round runs both targets, alternating which goes first. Samples pool per (image, suite, op, size, corpus)
cell and every cell gets the spec §8 verdict. Failing cells are re-run once over the same number of rounds,
restricted with --ops/--corpora, and judged on the re-run alone. Writes p1.json with every cell, its raw
samples and the re-run outcome; each benchmarks report is kept under p1/.
"""

import argparse
from collections import defaultdict
from pathlib import Path

from common import (
    DEFAULT_IMAGE,
    NODE_A_URL,
    TODAY_URL,
    now,
    results_dir,
    round_targets,
    run_benchmarks,
    secret,
    summary_ms,
    write_json,
)
from stats import compare

CORPORA = ["small", "medium", "large"]
SUITES = ["seed", "fs"]
ENDPOINTS = {"today": (TODAY_URL, "api-key"), "poc": (NODE_A_URL, "node-api-key")}

type Key = tuple[str, str, str, str, str]
type Pools = dict[Key, dict[str, list[float]]]


def cell_key(image: str, suite: str, label: str) -> Key:
    """(image, suite, op, size, corpus) from a benchmarks label: a corpus name for seed, `corpus/op[:size]` for fs."""
    if suite == "seed":
        return image, suite, "seed", "", label
    corpus, _, op = label.partition("/")
    op, _, size = op.partition(":")
    return image, suite, op, size, corpus


def measure(
    out: Path, tag: str, args: argparse.Namespace, images: list[str], suites: list[str], corpora: list[str]
) -> Pools:
    pools: Pools = defaultdict(lambda: {"today": [], "poc": []})
    for r in range(args.rounds):
        for image in images:
            for target in round_targets(r):
                url, key = ENDPOINTS[target]
                slug = image.replace(":", "_").replace("/", "_")
                groups = run_benchmarks(
                    url,
                    secret(key),
                    out / "p1" / f"{tag}-r{r + 1}-{target}-{slug}",
                    ops=suites,
                    corpora=corpora,
                    image=image,
                    iterations=args.iterations,
                    warmup=args.warmup,
                )
                for suite, rows in groups.items():
                    for label, samples in rows.items():
                        pools[cell_key(image, suite, label)][target].extend(samples)
    return pools


def judged(pools: dict[str, list[float]]) -> dict:
    return {
        "today": summary_ms(pools["today"]),
        "poc": summary_ms(pools["poc"]),
        "compare": compare(pools["today"], pools["poc"]),
        "samples_ms": pools,
    }


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--results-dir", type=Path)
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--iterations", type=int, default=30)
    parser.add_argument("--warmup", type=int, default=3)
    parser.add_argument("--corpora", nargs="+", default=CORPORA)
    parser.add_argument("--images", nargs="+", default=[DEFAULT_IMAGE])
    parser.add_argument("--quick", action="store_true", help="1 round, small corpus, 2 iterations, 1 warm-up")
    args = parser.parse_args()
    if args.quick:
        args.rounds, args.iterations, args.warmup, args.corpora = 1, 2, 1, ["small"]
    out = results_dir(args.results_dir)
    started = now()

    pools = measure(out, "run", args, args.images, SUITES, args.corpora)
    cells = {key: judged(pool) for key, pool in pools.items()}
    failing = [key for key, cell in cells.items() if cell["compare"]["verdict"] == "slower"]
    reruns: dict[tuple[str, str], set[str]] = defaultdict(set)
    for image, suite, _op, _size, corpus in failing:
        reruns[image, suite].add(corpus)
    for (image, suite), corpora in reruns.items():
        again = measure(out, f"rerun-{suite}", args, [image], [suite], sorted(corpora))
        for key in failing:
            if key[:2] == (image, suite) and key[4] in corpora:
                cells[key]["rerun"] = judged(again[key])

    rows = []
    for (image, suite, op, size, corpus), cell in sorted(cells.items()):
        final = cell.get("rerun", cell)["compare"]
        row = {"image": image, "suite": suite, "op": op, "size": size, "corpus": corpus, **cell}
        row.setdefault("rerun", None)
        row["verdict"] = final["verdict"]
        if final["verdict"] == "slower":
            row["gap"] = {q: final[q]["ratio"] for q in ("p50", "p95")}
        rows.append(row)
    slower = [
        f"{r['image']} {r['suite']}/{r['corpus']}/{r['op']}{':' + r['size'] if r['size'] else ''}"
        for r in rows
        if r["verdict"] == "slower"
    ]
    write_json(
        out / "p1.json",
        {
            "id": "p1",
            "started_at": started,
            "finished_at": now(),
            "config": {k: v for k, v in vars(args).items() if k != "results_dir"},
            "overall": {
                "cells": len(rows),
                "rerun": len(failing),
                "slower": slower,
                "verdict": "not_slower" if not slower else f"slower in {len(slower)} of {len(rows)} cells",
            },
            "cells": rows,
        },
    )
    print(f"P1: {len(rows)} cells, {len(failing)} re-run, {len(slower)} slower -> {out / 'p1.json'}")


if __name__ == "__main__":
    main()
