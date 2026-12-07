"""Nearest-rank percentiles, percentile bootstrap intervals and the spec §8 per-cell verdict."""

import math
import random
from typing import Literal

MARGIN = 1.05
QUANTILES = (50, 95)


def percentile(samples: list[float], q: float) -> float:
    ordered = sorted(samples)
    rank = math.ceil(q / 100 * len(ordered))
    return ordered[min(max(rank, 1), len(ordered)) - 1]


def pooled_percentiles(samples: list[float]) -> dict[str, float]:
    return {"p50": percentile(samples, 50), "p95": percentile(samples, 95), "max": max(samples)}


def bootstrap_ci(a: list[float], b: list[float], q: float, n: int = 10_000, seed: int = 0) -> tuple[float, float]:
    """95% interval of percentile(q, b) - percentile(q, a), resampling both sides independently."""
    rng = random.Random(seed)
    diffs = [percentile(rng.choices(b, k=len(b)), q) - percentile(rng.choices(a, k=len(a)), q) for _ in range(n)]
    return percentile(diffs, 2.5), percentile(diffs, 97.5)


def compare(today: list[float], poc: list[float]) -> dict:
    """Per quantile: both values, the POC/today ratio, the bootstrap interval and whether it passes."""
    result: dict = {}
    for q in QUANTILES:
        t, p = percentile(today, q), percentile(poc, q)
        lo, hi = bootstrap_ci(today, poc, q)
        result[f"p{q}"] = {
            "today": t,
            "poc": p,
            "ratio": p / t if t else None,
            "ci95": [lo, hi],
            "ok": p <= MARGIN * t or lo <= 0 <= hi,
        }
    result["verdict"] = "not_slower" if all(result[f"p{q}"]["ok"] for q in QUANTILES) else "slower"
    return result


def cell_verdict(today: list[float], poc: list[float]) -> Literal["not_slower", "slower"]:
    return compare(today, poc)["verdict"]
