import base64

import httpx
from workload import runner
from workload.client import BenchClient
from workload.corpus import make_probe_content


class FakeClient:
    def __init__(self) -> None:
        self.calls: list[tuple[str, dict]] = []

    def fs(self, session_id: str, op: str, request: dict) -> dict:
        self.calls.append((op, request))
        return {}


def test_write_payload_is_the_exact_request_body():
    client = FakeClient()
    content = runner._b64(make_probe_content(4))
    client.fs("s", "write", runner.write_request("/workspace/tmp/f.bin", content))

    assert client.calls == [("write", {"path": "/workspace/tmp/f.bin", "content": "eHh4eA==", "mode": 0o644})]
    assert base64.b64decode(content) == b"xxxx"


def test_edit_and_grep_payloads_carry_the_server_defaults():
    assert runner.edit_request("/p", "a", "b") == {"path": "/p", "old": "a", "new": "b", "replace_all": False}
    assert runner.grep_request("import", "/r") == {"pattern": "import", "path": "/r", "glob": None, "exclude": []}


def test_fs_posts_the_dict_as_json():
    seen = {}

    def handler(request):
        seen["path"], seen["body"] = request.url.path, request.read()
        return httpx.Response(200, json={})

    with BenchClient("http://x", "k", transport=httpx.MockTransport(handler)) as client:
        client.fs("sid", "ls", runner.ls_request("/workspace/repo"))
    assert seen == {"path": "/session/sid/fs/ls", "body": b'{"path":"/workspace/repo"}'}
