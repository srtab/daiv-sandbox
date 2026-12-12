import pytest
from p1_fs import failing, gated, judged, verdicts

IMAGE = "python:3.14-slim-trixie"
SLOWER = {"today": [100.0] * 10, "poc": [200.0] * 10}
SAME = {"today": [100.0] * 10, "poc": [100.0] * 10}


@pytest.mark.parametrize(
    ("suite", "op", "expected"),
    [
        ("fs", "ls", True),
        ("fs", "read", True),
        ("fs", "grep", True),
        ("fs", "glob", True),
        ("fs", "write", True),
        ("fs", "edit", True),
        ("fs", "delete", False),
        ("seed", "seed", False),
    ],
)
def test_gated_is_spec_section_6_ops(suite, op, expected):
    assert gated((IMAGE, suite, op, "", "small")) is expected


def test_ungated_cells_are_kept_but_never_fail_or_rerun():
    cells = {
        (IMAGE, "seed", "seed", "", "small"): judged(SLOWER),
        (IMAGE, "fs", "delete", "", "small"): judged(SLOWER),
        (IMAGE, "fs", "ls", "", "small"): judged(SLOWER),
        (IMAGE, "fs", "read", "1KB", "small"): judged(SAME),
    }
    assert failing(cells) == [(IMAGE, "fs", "ls", "", "small")]

    rows, overall = verdicts(cells)
    by_op = {r["op"]: r for r in rows}
    assert len(rows) == 4
    for op in ("seed", "delete"):
        assert by_op[op]["gated"] is False
        assert by_op[op]["verdict"] is None
        assert by_op[op]["compare"]["verdict"] == "slower"
        assert "gap" not in by_op[op]
    assert by_op["ls"]["gated"] is True
    assert by_op["ls"]["verdict"] == "slower"
    assert by_op["read"]["verdict"] == "not_slower"
    assert overall["cells"] == 2
    assert overall["slower"] == [f"{IMAGE} fs/small/ls"]
    assert overall["verdict"] == "slower in 1 of 2 cells"


def test_a_rerun_decides_its_cell():
    key = (IMAGE, "fs", "ls", "", "small")
    cell = judged(SLOWER)
    cell["rerun"] = judged(SAME)
    rows, overall = verdicts({key: cell})
    assert rows[0]["verdict"] == "not_slower"
    assert overall == {"cells": 1, "rerun": 1, "slower": [], "verdict": "not_slower"}
