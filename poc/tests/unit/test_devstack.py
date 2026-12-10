import sys

import baseline
import devstack
import pytest
import run_all

UP = {"exists": True, "status": "running", "running": True, "paused": False, "health": "healthy"}
PAUSED = {**UP, "status": "paused", "paused": True}
DOWN = {"exists": True, "status": "exited", "running": False, "paused": False, "health": None}
ABSENT = {"exists": False}


class Stack:
    def __init__(self) -> None:
        self.states = dict.fromkeys(devstack.NAMES, DOWN)
        self.calls: list[tuple[str, ...]] = []

    def docker(self, *args: str) -> object:
        self.calls.append(args)
        return type("Proc", (), {"returncode": 0, "stdout": "", "stderr": ""})()

    def touched(self) -> list[tuple[str, ...]]:
        return [c for c in self.calls if c[0] in {"stop", "start"}]


@pytest.fixture
def stack(monkeypatch: pytest.MonkeyPatch) -> Stack:
    s = Stack()
    monkeypatch.setattr(devstack, "state", lambda name: s.states[name])
    monkeypatch.setattr(devstack, "_docker", s.docker)
    monkeypatch.setattr(devstack, "wait_ready", lambda names: {n: s.states[n] for n in names})
    return s


@pytest.mark.parametrize("others", [DOWN, ABSENT, PAUSED])
def test_refusal_allows_a_stack_with_nothing_to_stop(others):
    assert devstack.refusal(dict.fromkeys(devstack.NAMES, others), allow_stop=False) is None


def test_refusal_names_the_running_containers_and_the_flag():
    states = {**dict.fromkeys(devstack.NAMES, DOWN), "daiv-sandbox": UP, "daiv-db": UP}
    reason = devstack.refusal(states, allow_stop=False)
    assert "daiv-db, daiv-sandbox" in reason
    assert "--stop-devstack" in reason
    assert "daiv.sandbox.type=cmd_executor" in reason


def test_refusal_allows_a_running_stack_with_the_flag():
    assert devstack.refusal(dict.fromkeys(devstack.NAMES, UP), allow_stop=True) is None


def test_stopped_never_stops_a_running_stack_without_the_flag(stack, tmp_path):
    stack.states["daiv-gitlab"] = UP
    with pytest.raises(devstack.DevStackRunningError, match="--stop-devstack"), devstack.stopped(tmp_path):
        pytest.fail("measured with the dev stack up")
    assert stack.touched() == []


def test_stopped_with_the_flag_stops_and_restarts_what_was_running(stack, tmp_path):
    stack.states["daiv-redis"] = UP
    with devstack.stopped(tmp_path, allow_stop=True) as report:
        assert report["running"] == ["daiv-redis"]
    assert stack.touched() == [("stop", "daiv-redis"), ("start", "daiv-redis")]


def test_run_all_aborts_before_building_when_the_stack_is_up(stack, monkeypatch, tmp_path, capsys):
    stack.states["daiv-sandbox"] = UP
    monkeypatch.setattr(sys, "argv", ["run_all.py", "--runtime", "runc", "--results-dir", str(tmp_path / "out")])
    monkeypatch.setattr(baseline, "start", lambda *_: pytest.fail("started with the dev stack up"))
    assert run_all.main() == 2
    assert "--stop-devstack" in capsys.readouterr().err
    assert not (tmp_path / "out").exists()
    assert stack.touched() == []
