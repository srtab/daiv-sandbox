import json

import baseline
import common
import pytest
from common import BenchError, container_id, egress_token_of

GOOD = ["a" * 64, "b" * 64, "c" * 64]
TOKEN = "0123456789ab"  # noqa: S105
BAD_IDS = ["", "daiv-db", ".*", "a" * 63, "a" * 65, "A" * 64, f" {'a' * 64}", None]
BAD_TOKENS = ["", ".*"]


class Recorder:
    def __init__(self) -> None:
        self.docker: list[tuple[str, ...]] = []
        self.deleted: list[str] = []

    def run_docker(self, *args: str, check: bool = True) -> str:
        self.docker.append(args)
        if args[0] == "inspect":
            return json.dumps({common.EGRESS_LABEL: TOKEN})
        return ""


@pytest.fixture
def recorder(monkeypatch: pytest.MonkeyPatch) -> Recorder:
    rec = Recorder()

    class FakeHttp:
        def __init__(self, **_: object) -> None:
            pass

        def __enter__(self) -> FakeHttp:
            return self

        def __exit__(self, *_: object) -> None:
            pass

        def delete(self, path: str, **_: object) -> object:
            rec.deleted.append(path)
            return type("Resp", (), {"status_code": 204})()

    monkeypatch.setattr(common, "docker", rec.run_docker)
    monkeypatch.setattr(baseline, "docker", rec.run_docker)
    monkeypatch.setattr(baseline, "secret", lambda _: "k")
    monkeypatch.setattr(baseline.httpx, "Client", FakeHttp)
    return rec


@pytest.mark.parametrize("value", BAD_IDS)
def test_container_id_rejects_anything_but_a_full_id(value):
    with pytest.raises(BenchError):
        container_id(value)


@pytest.mark.parametrize("value", BAD_IDS)
def test_egress_token_of_never_inspects_a_malformed_id(recorder, value):
    with pytest.raises(BenchError):
        egress_token_of(value)
    assert recorder.docker == []


def test_egress_token_of_drops_a_malformed_label(recorder, monkeypatch):
    monkeypatch.setattr(common, "docker", lambda *a, **k: json.dumps({common.EGRESS_LABEL: ".*"}))
    assert egress_token_of(GOOD[0]) is None


def test_stop_never_passes_a_malformed_ledger_value_to_docker_or_the_api(recorder, tmp_path):
    entries = [
        {"target": "today", "session_id": GOOD[0], "egress_token": None},
        {"target": "today", "session_id": GOOD[0], "egress_token": TOKEN},
        {"target": "poc", "session_id": "node-a." + "d" * 64, "egress_token": None},
        *({"target": "today", "session_id": sid, "egress_token": None} for sid in BAD_IDS),
        *(
            {"target": "today", "session_id": sid, "egress_token": token}
            for sid, token in zip(GOOD[1:], BAD_TOKENS, strict=True)
        ),
    ]
    (tmp_path / "sessions.jsonl").write_text("".join(json.dumps(e) + "\n" for e in entries))

    report = baseline.stop(tmp_path)

    assert recorder.deleted == [f"/session/{sid}/" for sid in GOOD]
    args = [a for call in recorder.docker for a in call]
    assert "" not in args
    for arg in args:
        assert "daiv-db" not in arg
        assert ".*" not in arg
        if arg.startswith("id="):
            assert arg.removeprefix("id=") in GOOD
        if f"{common.EGRESS_LABEL}=" in arg:
            assert arg.endswith(f"={TOKEN}")
    assert {call[-1] for call in recorder.docker if call[0] == "inspect"} <= set(GOOD)
    assert any(f"id={sid}" in args for sid in GOOD)
    assert len(report["invalid_ledger_entries"]) == len(BAD_IDS) + len(BAD_TOKENS)
    assert report["tracked_sessions"] == len(GOOD)


def test_baseline_uses_released_images():
    assert baseline.IMAGE == "ghcr.io/srtab/daiv-sandbox:0.6.1"
    assert baseline.SIDECAR_IMAGE == "ghcr.io/srtab/daiv-sandbox-egress:0.6.1"


def test_build_action_is_gone():
    assert "build" not in baseline.ACTIONS
