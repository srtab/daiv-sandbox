import json

import common
import httpx
import pytest
from common import BenchError, Client

SID = "e" * 64
TOKEN = "0123456789ab"  # noqa: S105
EGRESS = {"policy": {"default": "deny"}}


def make_client(monkeypatch, tmp_path, events, target="today", session_id=SID) -> Client:
    def handler(request: httpx.Request) -> httpx.Response:
        events.append(("http", request.method, request.url.path))
        if request.method == "POST":
            return httpx.Response(200, json={"session_id": session_id})
        return httpx.Response(204)

    def fake_docker(*args: str, check: bool = True) -> str:
        events.append(("docker", *args))
        return json.dumps({common.EGRESS_LABEL: TOKEN})

    monkeypatch.setattr(common, "target_key", lambda _: "k")
    monkeypatch.setattr(common, "docker", fake_docker)
    client = Client(target, tmp_path)
    client.http.close()
    client.http = httpx.Client(base_url=client.url, transport=httpx.MockTransport(handler))
    return client


def ledger(tmp_path) -> list[dict]:
    return [json.loads(line) for line in (tmp_path / "sessions.jsonl").read_text().splitlines()]


def test_deferred_create_is_only_the_post(monkeypatch, tmp_path):
    events: list[tuple] = []
    client = make_client(monkeypatch, tmp_path, events)
    sid = client.create(egress=EGRESS, defer_token=True)
    assert events == [("http", "POST", "/session/")]
    assert ledger(tmp_path) == [{"target": "today", "url": client.url, "session_id": sid, "egress_token": None}]


def test_track_egress_ledgers_the_token_once(monkeypatch, tmp_path):
    events: list[tuple] = []
    client = make_client(monkeypatch, tmp_path, events)
    sid = client.create(egress=EGRESS, defer_token=True)
    client.track_egress(sid)
    client.track_egress(sid)
    assert [e for e in events if e[0] == "docker"] == [
        ("docker", "inspect", "--type", "container", "--format", "{{json .Config.Labels}}", SID)
    ]
    assert ledger(tmp_path)[-1]["egress_token"] == TOKEN


def test_delete_ledgers_an_untracked_token_before_deleting(monkeypatch, tmp_path):
    events: list[tuple] = []
    client = make_client(monkeypatch, tmp_path, events)
    sid = client.create(egress=EGRESS, defer_token=True)
    client.delete(sid)
    assert [e[0] if e[0] == "docker" else e[1] for e in events] == ["POST", "docker", "DELETE"]
    assert ledger(tmp_path)[-1]["egress_token"] == TOKEN


def test_create_tracks_the_token_unless_deferred(monkeypatch, tmp_path):
    events: list[tuple] = []
    client = make_client(monkeypatch, tmp_path, events)
    client.create(egress=EGRESS)
    assert [e[0] for e in events] == ["http", "docker"]
    assert ledger(tmp_path)[-1]["egress_token"] == TOKEN


def test_poc_sessions_never_touch_docker(monkeypatch, tmp_path):
    events: list[tuple] = []
    client = make_client(monkeypatch, tmp_path, events, target="poc", session_id="node-a." + SID)
    client.delete(client.create(egress=EGRESS))
    assert [e[0] for e in events] == ["http", "http"]


@pytest.mark.parametrize("session_id", ["", "daiv-db", "a" * 63])
def test_today_create_refuses_a_malformed_session_id(monkeypatch, tmp_path, session_id):
    events: list[tuple] = []
    client = make_client(monkeypatch, tmp_path, events, session_id=session_id)
    with pytest.raises(BenchError):
        client.create(egress=EGRESS)
    client.close()
    assert events == [("http", "POST", "/session/")]
    assert client.sessions == []
