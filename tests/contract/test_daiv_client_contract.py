"""DAIV's own sandbox client (core.sandbox.client.DAIVSandboxClient), unchanged, against the routers.

Runs under DAIV's interpreter and pytest config: `make up contract`. See README.md.
"""

import asyncio
import base64
import contextlib
import hashlib
import io
import json
import logging
import os
import re
import subprocess
import tarfile
import time
import uuid
import zipfile
from pathlib import Path
from types import SimpleNamespace
from typing import TYPE_CHECKING

import httpx
import pytest
from core.sandbox import client as sandbox_client
from core.sandbox.client import DAIVSandboxClient, is_transient_sandbox_error
from core.sandbox.schemas import (
    BrowserStartRequest,
    BrowserStopResponse,
    EgressConfigRequest,
    EgressPolicy,
    EgressRule,
    EgressSecret,
    FsEditRequest,
    FsErrorCode,
    FsGlobRequest,
    FsGrepRequest,
    FsLsRequest,
    FsReadRequest,
    FsWriteRequest,
    RunCommandResult,
    RunCommandsRequest,
    SandboxCapabilities,
    StartSessionRequest,
)
from core.sandbox.tunnel import BrowserTunnel
from pydantic import SecretStr
from websockets.asyncio.client import connect

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Awaitable, Callable, Iterator

REPO_ROOT = Path(__file__).resolve().parents[2]
SECRETS = REPO_ROOT / ".secrets"
SANDBOX_URL = os.environ.get("SANDBOX_URL") or "http://localhost:9001"
NODE_A_URL = "http://localhost:9101"

IMAGE = "python:3.14-slim-trixie"
CURL_IMAGE = "daiv-sandbox-test-bench-sandbox"
UPSTREAM = "upstream.sandbox.test"
LOCK_WAIT = 30
PROBE_WAIT = 120
DEVTOOLS_WAIT = 30
SESSION_ID = re.compile(r"node-[ab]\.[0-9a-f]{64}")
FAULT_CONTAINER = "daiv-sandbox-dev-docker-fault-1"
FAULT_DOCKER_HOST = "unix:///run/daiv-sandbox-docker/docker.sock"
NODE_A_PRESERVED = ("DAIV_SANDBOX_RUNTIME", "DAIV_SANDBOX_AGENT_DELIVERY")

REPO = "/workspace/repo"
REPO_FILES = {
    "README.md": b"# Contract\nhello world\nlast line\n",
    "src/app.py": b"def greet():\n    return 'hello'\n",
    "src/util.py": b"VALUE = 1\nhello = VALUE\n",
    "data.bin": bytes(range(256)),
}


def secret(name: str) -> str:
    return (SECRETS / name).read_text().strip()


def docker(*args: str) -> str:
    return subprocess.run(["docker", *args], check=True, capture_output=True, text=True).stdout


def make(*args: str) -> None:
    proc = subprocess.run(["make", "-C", str(REPO_ROOT), *args], capture_output=True, text=True, timeout=300)
    assert proc.returncode == 0, proc.stdout + proc.stderr


def container(session_id: str) -> str:
    return session_id.partition(".")[2]


def sha256(value: str) -> str:
    return hashlib.sha256(value.encode()).hexdigest()


def tar_gz(files: dict[str, bytes], dirs: tuple[str, ...] = ()) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tar:
        for name in dirs:
            info = tarfile.TarInfo(name)
            info.type, info.mode = tarfile.DIRTYPE, 0o755
            tar.addfile(info)
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.size, info.mode = len(data), 0o644
            tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def extension() -> tuple[bytes, str]:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as zf:
        zf.writestr("manifest.json", json.dumps({"manifest_version": 3, "name": "daiv-contract", "version": "1.0"}))
    archive = buf.getvalue()
    return archive, hashlib.sha256(archive).hexdigest()


def browser_request(digest: str) -> BrowserStartRequest:
    return BrowserStartRequest(memory_bytes=512 << 20, cpus=1.0, extension_sha256=digest)


def egress(token: str) -> EgressConfigRequest:
    return EgressConfigRequest(
        policy=EgressPolicy(default="deny", intercept="credentialed", rules=[EgressRule(host=UPSTREAM, inject="tok")]),
        secrets={"tok": EgressSecret(header="Authorization", value=SecretStr(token))},
    )


def settings(api_key: str | None) -> SimpleNamespace:
    return SimpleNamespace(sandbox_timeout=600, sandbox_api_key=None if api_key is None else SecretStr(api_key))


def new_client() -> DAIVSandboxClient:
    client = DAIVSandboxClient()
    client.url = SANDBOX_URL
    return client


async def until(condition: Callable[[], Awaitable[bool]], timeout: float, what: str) -> None:
    deadline = time.monotonic() + timeout
    while not await condition():
        assert time.monotonic() < deadline, f"timed out after {timeout} s waiting for {what}"
        await asyncio.sleep(0.2)


async def raises_status(call: Awaitable[object]) -> httpx.HTTPStatusError:
    with pytest.raises(httpx.HTTPStatusError) as exc:
        await call
    return exc.value


async def run(client: DAIVSandboxClient, session_id: str, command: str, timeout: int = 120) -> RunCommandResult:
    response = await client.run_commands(session_id, RunCommandsRequest(commands=[command], timeout=timeout))
    [result] = response.results
    return result


async def echoed_authorization(client: DAIVSandboxClient, session_id: str) -> str:
    result = await run(client, session_id, f"curl -sS --max-time 30 https://{UPSTREAM}/echo")
    assert result.exit_code == 0, result.output
    return json.loads(result.output)["authorization_sha256"]


class Sessions:
    def __init__(self, client: DAIVSandboxClient) -> None:
        self.client = client
        self.ids: list[str] = []

    async def start(self, **fields: object) -> str:
        fields.setdefault("base_image", IMAGE)
        return self.track(await self.client.start_session(StartSessionRequest(**fields)))

    async def seeded(self) -> str:
        session_id = await self.start()
        await self.client.seed_session(session_id, repo_archive=tar_gz(REPO_FILES))
        return session_id

    def track(self, session_id: str) -> str:
        self.ids.append(session_id)
        return session_id


@pytest.fixture(autouse=True)
def site_settings(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(sandbox_client, "site_settings", settings(secret("api-key")))


@pytest.fixture
async def client() -> AsyncIterator[DAIVSandboxClient]:
    async with new_client() as opened:
        yield opened


@pytest.fixture
async def sessions(client: DAIVSandboxClient) -> AsyncIterator[Sessions]:
    tracked = Sessions(client)
    yield tracked
    for session_id in tracked.ids:
        with contextlib.suppress(httpx.HTTPError):
            await client.close_session(session_id, force=True)


async def test_get_capabilities(client: DAIVSandboxClient) -> None:
    async def probed() -> bool:
        return (await client.get_capabilities()).browser

    await until(probed, PROBE_WAIT, "the browser image probe")
    assert await client.get_capabilities() == SandboxCapabilities(browser=True)


async def test_start_session_without_egress(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start(memory_bytes=512 << 20, cpus=1.5, environment={"DAIV_CONTRACT": "env-ok"})

    assert SESSION_ID.fullmatch(session_id), session_id
    host_config = json.loads(docker("inspect", "-f", "{{json .HostConfig}}", container(session_id)))
    assert (host_config["Memory"], host_config["NanoCpus"], host_config["NetworkMode"]) == (
        512 << 20,
        1_500_000_000,
        "none",
    )
    assert (await run(client, session_id, "printenv DAIV_CONTRACT")).output == "env-ok\n"
    no_proxy = await raises_status(client.update_egress(session_id, egress("Bearer unused")))
    assert no_proxy.response.status_code == 409


async def test_start_session_with_egress(client: DAIVSandboxClient, sessions: Sessions) -> None:
    token = f"Bearer C-{uuid.uuid4()}"
    session_id = await sessions.start(base_image=CURL_IMAGE, egress=egress(token))

    assert SESSION_ID.fullmatch(session_id), session_id
    assert await echoed_authorization(client, session_id) == sha256(token)


async def test_update_egress(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start(base_image=CURL_IMAGE, egress=egress("Bearer before"))
    assert await echoed_authorization(client, session_id) == sha256("Bearer before")

    token = f"Bearer C-{uuid.uuid4()}"
    assert await client.update_egress(session_id, egress(token)) is None
    assert await echoed_authorization(client, session_id) == sha256(token)


async def test_seed_session(client: DAIVSandboxClient, sessions: Sessions, caplog: pytest.LogCaptureFixture) -> None:
    caplog.set_level(logging.INFO, logger="daiv.sandbox")
    session_id = await sessions.start()

    await client.seed_session(
        session_id,
        repo_archive=tar_gz(REPO_FILES),
        skills_archive=tar_gz({"contract/SKILL.md": b"# Skill\n"}, dirs=("contract",)),
        repos_archive=tar_gz({"group/extra/README.md": b"extra repo\n"}, dirs=("group", "group/extra")),
    )
    repo = await client.fs_ls(session_id, FsLsRequest(path=REPO))
    assert repo.error is None
    assert {(e.path, e.is_dir) for e in repo.entries} == {
        (f"{REPO}/README.md", False),
        (f"{REPO}/src", True),
        (f"{REPO}/data.bin", False),
    }
    skill = await client.fs_read(session_id, FsReadRequest(path="/workspace/skills/contract/SKILL.md"))
    extra = await client.fs_read(session_id, FsReadRequest(path="/workspace/repos/group/extra/README.md"))
    assert (skill.content, extra.content) == ("# Skill", "extra repo")
    assert "already seeded" not in caplog.text

    await client.seed_session(session_id, repo_archive=tar_gz({"README.md": b"replaced\n"}))
    assert "already seeded" in caplog.text
    readme = await client.fs_read(session_id, FsReadRequest(path=f"{REPO}/README.md"))
    assert readme.content == "# Contract\nhello world\nlast line"


async def test_browser_start_stop(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start()
    archive, digest = extension()

    first = await client.start_browser(session_id, browser_request(digest), archive)
    assert (first.started, first.profile, first.restored_urls) == (True, "empty", [])
    assert first.devtools_port > 0
    assert first.browser_ws_path.startswith("/devtools/browser/")

    again = await client.start_browser(session_id, browser_request(digest), None)
    assert (again.started, again.profile) == (False, "empty")

    stopped = await client.stop_browser(session_id)
    assert isinstance(stopped, BrowserStopResponse)
    assert isinstance(stopped.saved_urls, list)
    forced = await client.stop_browser(session_id, force=True)
    assert isinstance(forced.saved_urls, list)
    assert await client.stop_browser(session_id) == BrowserStopResponse()


async def test_browser_tunnel_reaches_devtools(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start()
    archive, digest = extension()
    await client.start_browser(session_id, browser_request(digest), archive)

    tunnel = await BrowserTunnel(client, session_id).aopen()
    try:
        port = int(tunnel.http_url.rpartition(":")[2])
        async with httpx.AsyncClient(trust_env=False, timeout=DEVTOOLS_WAIT) as http:
            version = await http.get(f"{tunnel.http_url}/json/version")
        assert version.status_code == 200
        ws_url = httpx.URL(version.json()["webSocketDebuggerUrl"])
        assert ws_url.port == port

        async with connect(str(ws_url), proxy=None, open_timeout=DEVTOOLS_WAIT) as websocket:
            await websocket.send(json.dumps({"id": 1, "method": "Browser.getVersion"}))
            reply = json.loads(await asyncio.wait_for(websocket.recv(), DEVTOOLS_WAIT))
        assert reply["id"] == 1
        assert reply["result"]["product"]
    finally:
        await tunnel.aclose()


@pytest.mark.parametrize("session_id", [f"node-z.{'0' * 64}", f"node-a.{'0' * 64}"], ids=["no-node", "node-a"])
async def test_stop_browser_unknown_session_is_empty(client: DAIVSandboxClient, session_id: str) -> None:
    assert await client.stop_browser(session_id) == BrowserStopResponse()
    assert await client.stop_browser(session_id, force=True) == BrowserStopResponse()


@pytest.mark.parametrize("session_id", [f"node-z.{'0' * 64}", f"node-a.{'0' * 64}"], ids=["no-node", "node-a"])
async def test_start_browser_unknown_session_is_404(client: DAIVSandboxClient, session_id: str) -> None:
    archive, digest = extension()

    error = await raises_status(client.start_browser(session_id, browser_request(digest), archive))

    assert error.response.status_code == 404
    assert not is_transient_sandbox_error(error)


async def test_fs_ls(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.seeded()

    src = await client.fs_ls(session_id, FsLsRequest(path=f"{REPO}/src"))
    assert src.error is None
    assert sorted((e.path, e.is_dir) for e in src.entries) == [
        (f"{REPO}/src/app.py", False),
        (f"{REPO}/src/util.py", False),
    ]

    missing = await client.fs_ls(session_id, FsLsRequest(path=f"{REPO}/missing"))
    assert (missing.entries, missing.error.code) == ([], FsErrorCode.NOT_FOUND)


async def test_fs_read(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.seeded()

    whole = await client.fs_read(session_id, FsReadRequest(path=f"{REPO}/README.md"))
    assert (whole.content, whole.encoding, whole.total_lines, whole.end_line, whole.truncated, whole.error) == (
        "# Contract\nhello world\nlast line",
        "utf-8",
        3,
        3,
        False,
        None,
    )
    page = await client.fs_read(session_id, FsReadRequest(path=f"{REPO}/README.md", offset=1, limit=1))
    assert (page.content, page.total_lines, page.end_line) == ("hello world", 3, 2)

    binary = await client.fs_read(session_id, FsReadRequest(path=f"{REPO}/data.bin"))
    assert (binary.encoding, binary.total_lines, binary.error) == ("base64", None, None)
    assert base64.b64decode(binary.content) == REPO_FILES["data.bin"]

    directory = await client.fs_read(session_id, FsReadRequest(path=f"{REPO}/src"))
    assert (directory.content, directory.error.code) == (None, FsErrorCode.IS_A_DIRECTORY)


async def test_fs_grep(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.seeded()

    every = await client.fs_grep(session_id, FsGrepRequest(pattern="hel+o", path=REPO))
    assert (every.truncated, every.error) == (False, None)
    assert {(m.path, m.line, m.text) for m in every.matches} == {
        (f"{REPO}/README.md", 2, "hello world"),
        (f"{REPO}/src/app.py", 2, "    return 'hello'"),
        (f"{REPO}/src/util.py", 2, "hello = VALUE"),
    }
    python = await client.fs_grep(session_id, FsGrepRequest(pattern="hello", path=REPO, glob="*.py"))
    assert {m.path for m in python.matches} == {f"{REPO}/src/app.py", f"{REPO}/src/util.py"}
    pruned = await client.fs_grep(session_id, FsGrepRequest(pattern="hello", path=REPO, exclude=["src"]))
    assert [m.path for m in pruned.matches] == [f"{REPO}/README.md"]


async def test_fs_glob(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.seeded()

    python = await client.fs_glob(session_id, FsGlobRequest(pattern="**/*.py", path=REPO))
    assert python.error is None
    assert {(m.path, m.is_dir) for m in python.matches} == {
        (f"{REPO}/src/app.py", False),
        (f"{REPO}/src/util.py", False),
    }
    pruned = await client.fs_glob(session_id, FsGlobRequest(pattern="**/*.py", path=REPO, exclude=["src"]))
    assert (pruned.matches, pruned.error) == ([], None)


async def test_fs_write(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.seeded()
    text = "".join(f"line {i}: {'x' * 60}\n" for i in range(4))

    request = FsWriteRequest(path=f"{REPO}/new/dir/file.txt", content=base64.b64encode(text.encode()), mode=0o700)
    written = await client.fs_write(session_id, request)
    assert (written.error, written.ok) == (None, True)
    assert (await run(client, session_id, "cat new/dir/file.txt")).output == text
    # Today's write normalises the mode like `chmod a+rX,u+w`.
    assert (await run(client, session_id, "stat -c %a new/dir/file.txt")).output == "755\n"

    again = await client.fs_write(session_id, request)
    assert (again.ok, again.error.code) == (False, FsErrorCode.ALREADY_EXISTS)
    outside = await client.fs_write(session_id, FsWriteRequest(path="/etc/contract", content=base64.b64encode(b"x")))
    assert (outside.ok, outside.error.code) == (False, FsErrorCode.INVALID_PATH)


async def test_fs_edit(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.seeded()

    once = await client.fs_edit(
        session_id, FsEditRequest(path=f"{REPO}/README.md", old="hello world", new="hello DAIV")
    )
    assert (once.occurrences, once.error) == (1, None)
    every = await client.fs_edit(
        session_id, FsEditRequest(path=f"{REPO}/src/util.py", old="VALUE", new="TOTAL", replace_all=True)
    )
    assert (every.occurrences, every.error) == (2, None)
    assert (await run(client, session_id, "cat README.md src/util.py")).output == (
        "# Contract\nhello DAIV\nlast line\nTOTAL = 1\nhello = TOTAL\n"
    )

    ambiguous = await client.fs_edit(session_id, FsEditRequest(path=f"{REPO}/src/util.py", old="TOTAL", new="X"))
    assert (ambiguous.occurrences, ambiguous.error.code) == (None, FsErrorCode.MULTIPLE_OCCURRENCES)


async def test_run_commands(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start()

    started = time.monotonic()
    timed = await client.run_commands(
        session_id, RunCommandsRequest(commands=["pwd", "sleep 30", "echo unreachable"], timeout=2)
    )
    assert time.monotonic() - started < 20
    assert [(r.command, r.exit_code, r.timed_out) for r in timed.results] == [
        ("pwd", 0, False),
        ("sleep 30", 124, True),
    ]
    assert timed.results[0].output == f"{REPO}\n"
    assert timed.results[1].output.endswith("Command timed out after 2s and was killed.")

    fail_fast = await client.run_commands(session_id, RunCommandsRequest(commands=["false | true", "echo after"]))
    assert [r.exit_code for r in fail_fast.results] == [1]
    keep_going = await client.run_commands(
        session_id, RunCommandsRequest(commands=["exit 3", "echo after"], fail_fast=False)
    )
    assert [(r.exit_code, r.output) for r in keep_going.results] == [(3, ""), (0, "after\n")]


async def test_session_exists(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start()

    assert await client.session_exists(session_id) is True
    await client.close_session(session_id, force=True)
    assert await client.session_exists(session_id) is False


async def test_close_session(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start()

    def running() -> bool:
        return json.loads(docker("inspect", "-f", "{{json .State.Running}}", container(session_id)))

    assert await client.close_session(session_id) is None
    assert not running()
    assert await client.session_exists(session_id) is True
    assert running()

    assert await client.close_session(session_id, force=True) is None
    assert not docker("ps", "-aq", "--no-trunc", "--filter", f"id={container(session_id)}").strip()
    assert await client.close_session(session_id, force=True) is None


@pytest.mark.parametrize("api_key", ["not-the-key", None], ids=["wrong", "missing"])
async def test_bad_api_key_is_403(monkeypatch: pytest.MonkeyPatch, api_key: str | None) -> None:
    monkeypatch.setattr(sandbox_client, "site_settings", settings(api_key))

    async with new_client() as client:
        for call in (
            lambda: client.start_session(StartSessionRequest(base_image=IMAGE)),
            lambda: client.session_exists(f"node-a.{'0' * 64}"),
        ):
            error = await raises_status(call())
            assert error.response.status_code == 403
            assert not is_transient_sandbox_error(error)


@pytest.mark.parametrize("session_id", [f"node-a.{'0' * 64}", f"node-z.{'0' * 64}", "not-a-session"])
async def test_unknown_session_is_404(client: DAIVSandboxClient, session_id: str) -> None:
    calls = {
        "fs_ls": lambda: client.fs_ls(session_id, FsLsRequest(path=REPO)),
        "fs_read": lambda: client.fs_read(session_id, FsReadRequest(path=f"{REPO}/README.md")),
        "fs_grep": lambda: client.fs_grep(session_id, FsGrepRequest(pattern="x", path=REPO)),
        "fs_glob": lambda: client.fs_glob(session_id, FsGlobRequest(pattern="*", path=REPO)),
        "fs_write": lambda: client.fs_write(
            session_id, FsWriteRequest(path=f"{REPO}/x", content=base64.b64encode(b"x"))
        ),
        "fs_edit": lambda: client.fs_edit(session_id, FsEditRequest(path=f"{REPO}/x", old="a", new="b")),
        "run_commands": lambda: client.run_commands(session_id, RunCommandsRequest(commands=["true"])),
        "seed_session": lambda: client.seed_session(session_id, repo_archive=tar_gz({"a": b"a"})),
        "update_egress": lambda: client.update_egress(session_id, egress("Bearer x")),
    }
    for name, call in calls.items():
        error = await raises_status(call())
        assert error.response.status_code == 404, name
        assert not is_transient_sandbox_error(error), name

    assert await client.session_exists(session_id) is False
    assert await client.close_session(session_id) is None


async def test_deny_default_egress_without_rules_is_422(client: DAIVSandboxClient) -> None:
    error = await raises_status(
        client.start_session(StartSessionRequest(base_image=IMAGE, egress=EgressConfigRequest()))
    )

    assert error.response.status_code == 422
    assert not is_transient_sandbox_error(error)


async def test_held_lock_is_409_and_transient(client: DAIVSandboxClient, sessions: Sessions) -> None:
    session_id = await sessions.start()
    marker = f"/workspace/tmp/held-{uuid.uuid4()}"
    long_run = asyncio.create_task(
        run(client, session_id, f"touch {marker} && sleep {LOCK_WAIT + 15}", timeout=LOCK_WAIT + 60)
    )

    async def lock_held() -> bool:
        exists = await asyncio.to_thread(
            subprocess.run, ["docker", "exec", container(session_id), "test", "-e", marker], capture_output=True
        )
        return exists.returncode == 0

    await until(lock_held, 60, "the long run to start")
    started = time.monotonic()
    error = await raises_status(client.fs_ls(session_id, FsLsRequest(path=REPO)))
    assert error.response.status_code == 409
    assert is_transient_sandbox_error(error)
    assert time.monotonic() - started >= LOCK_WAIT - 1
    assert (await long_run).exit_code == 0


def recreate_node_a(docker_host: str) -> None:
    out = docker("inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", "daiv-sandbox-dev-node-a-1")
    env = dict(line.split("=", 1) for line in out.splitlines() if "=" in line)
    preserved = [f"{name}={env.get(name, '')}" for name in NODE_A_PRESERVED]
    make("recreate-node-a", f"E2E_NODE_A_DOCKER_HOST={docker_host}", *preserved)


@pytest.fixture
def docker_fault() -> Iterator[None]:
    """Routes node-a's Docker client through the docker-fault forwarder; restores node-a and removes it after."""
    make("fault-up")
    try:
        recreate_node_a(FAULT_DOCKER_HOST)
        yield
    finally:
        docker("start", FAULT_CONTAINER)
        recreate_node_a("")
        make("fault-rm")


async def test_docker_fault_is_503_and_transient(
    client: DAIVSandboxClient, sessions: Sessions, docker_fault: None
) -> None:
    created = httpx.post(
        f"{NODE_A_URL}/session/", json={"base_image": IMAGE}, headers={"X-API-Key": secret("node-api-key")}, timeout=120
    )
    assert created.status_code == 200, created.text
    session_id = sessions.track(created.json()["session_id"])

    async def listed() -> bool:
        try:
            return (await client.fs_ls(session_id, FsLsRequest(path=REPO))).error is None
        except httpx.HTTPStatusError:
            return False

    assert await listed()
    docker("stop", FAULT_CONTAINER)
    for call in (lambda: client.fs_ls(session_id, FsLsRequest(path=REPO)), lambda: client.session_exists(session_id)):
        error = await raises_status(call())
        assert error.response.status_code == 503
        assert is_transient_sandbox_error(error)

    docker("start", FAULT_CONTAINER)
    await until(listed, 60, "node-a to reach Docker again")
