import random

from stats import bootstrap_ci, cell_verdict, pooled_percentiles


def test_pooled_percentiles_nearest_rank():
    assert pooled_percentiles([float(i) for i in range(100, 0, -1)]) == {"p50": 50.0, "p95": 95.0, "max": 100.0}


def test_cell_verdict_within_margin():
    today = [100.0] * 18 + [120.0] * 2
    poc = [104.0] * 18 + [125.0] * 2
    assert pooled_percentiles(today) == {"p50": 100.0, "p95": 120.0, "max": 120.0}
    assert pooled_percentiles(poc) == {"p50": 104.0, "p95": 125.0, "max": 125.0}
    assert cell_verdict(today, poc) == "not_slower"


def test_cell_verdict_slower():
    rng = random.Random(0)
    today = [rng.gauss(100, 2) for _ in range(30)]
    poc = [rng.gauss(130, 2) for _ in range(30)]
    assert cell_verdict(today, poc) == "slower"


def test_cell_verdict_slower_on_p95_alone():
    today = [100.0] * 90
    poc = [100.0] * 80 + [200.0] * 10
    assert cell_verdict(today, poc) == "slower"


def test_cell_verdict_noise():
    rng = random.Random(4)
    today = [rng.gauss(100, 30) for _ in range(90)]
    poc = [rng.gauss(100, 30) for _ in range(90)]
    assert pooled_percentiles(poc)["p95"] > 1.05 * pooled_percentiles(today)["p95"], "the CI must decide this cell"
    assert cell_verdict(today, poc) == "not_slower"


def test_bootstrap_ci_deterministic():
    rng = random.Random(1)
    a = [rng.gauss(100, 10) for _ in range(40)]
    b = [rng.gauss(110, 10) for _ in range(40)]
    first = bootstrap_ci(a, b, 50, n=2000, seed=3)
    assert first == bootstrap_ci(a, b, 50, n=2000, seed=3)
    assert first != bootstrap_ci(a, b, 50, n=2000, seed=4)
    assert first[0] < 10 < first[1]
