import json

import p4_ab
import pytest


def results(tmp_path, name, mbps):
    path = tmp_path / name
    path.mkdir()
    summary = {"local_blob_200m": {"mbps_p50": mbps}, "local_git_clone": {"mbps_p50": 1.0}}
    (path / "p4-poc.json").write_text(json.dumps({"summary": summary}))
    return path


def test_download_p50_reads_the_blob_row(tmp_path):
    assert p4_ab.download_p50(results(tmp_path, "a", 123.5)) == 123.5


def test_download_p50_is_none_when_the_run_left_nothing(tmp_path):
    assert p4_ab.download_p50(tmp_path / "missing") is None


def test_download_p50_is_none_when_the_row_has_no_throughput(tmp_path):
    assert p4_ab.download_p50(results(tmp_path, "a", None)) is None


def test_download_p50_is_none_for_unreadable_json(tmp_path):
    (tmp_path / "p4-poc.json").write_text("{")
    assert p4_ab.download_p50(tmp_path) is None


def test_ratio_is_new_over_old():
    assert p4_ab.compare("runsc", 90.0, 100.0)["ratio"] == pytest.approx(0.9)


@pytest.mark.parametrize(("new", "old", "ok"), [(90.0, 100.0, True), (89.9, 100.0, False), (150.0, 100.0, True)])
def test_gate_is_inclusive_at_0_9(new, old, ok):
    assert p4_ab.compare("runc", new, old)["ok"] is ok


@pytest.mark.parametrize(("new", "old"), [(None, 100.0), (100.0, None), (None, None), (100.0, 0.0)])
def test_a_missing_or_failed_run_fails_without_a_ratio(new, old):
    row = p4_ab.compare("runsc", new, old)
    assert row["ratio"] is None
    assert row["ok"] is False


def run_main(tmp_path, runs):
    argv = ["--out", str(tmp_path / "p4-ab.tsv")]
    for runtime, new, old in runs:
        argv += ["--run", runtime, str(new), str(old)]
    return p4_ab.main(argv), (tmp_path / "p4-ab.tsv").read_text().splitlines()


def test_main_writes_one_row_per_runtime_and_passes(tmp_path):
    runs = [
        ("runsc", results(tmp_path, "sn", 95.0), results(tmp_path, "so", 100.0)),
        ("runc", results(tmp_path, "cn", 200.0), results(tmp_path, "co", 100.0)),
    ]
    rc, lines = run_main(tmp_path, runs)
    assert rc == 0
    assert lines[0].split("\t") == ["runtime", "new_p50_mbps", "old_p50_mbps", "ratio"]
    assert lines[1].split("\t") == ["runsc", "95.000", "100.000", "0.950"]
    assert lines[2].split("\t") == ["runc", "200.000", "100.000", "2.000"]


def test_main_fails_below_the_gate_but_still_writes_the_tsv(tmp_path):
    runs = [("runsc", results(tmp_path, "sn", 80.0), results(tmp_path, "so", 100.0))]
    rc, lines = run_main(tmp_path, runs)
    assert rc == 1
    assert lines[1].split("\t") == ["runsc", "80.000", "100.000", "0.800"]


def test_main_fails_on_a_missing_run_and_leaves_its_cells_empty(tmp_path):
    runs = [("runsc", tmp_path / "gone", results(tmp_path, "so", 100.0))]
    rc, lines = run_main(tmp_path, runs)
    assert rc == 1
    assert lines[1].split("\t") == ["runsc", "", "100.000", ""]
