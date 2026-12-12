"""Fixtures for the end-to-end checks against the compose stack (`make up`).

The tests skip unless the stack answers at SANDBOX_URL or E2E=1 is set (`make e2e` sets it, so a missing
stack fails there). E2E_TARGET=today runs only the tests marked `both`, against today's service at SANDBOX_URL;
DAIV_SANDBOX_API_KEY overrides the client key read from .secrets/api-key.
"""

import contextlib
import functools
import io
import os
import subprocess
import tarfile
import time
from pathlib import Path
from typing import TYPE_CHECKING

import httpx
import pytest

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

E2E_DIR = Path(__file__).resolve().parent
REPO_ROOT = E2E_DIR.parents[1]
SECRETS = REPO_ROOT / ".secrets"

SANDBOX_URL = os.environ.get("SANDBOX_URL") or "http://localhost:9001"
ROUTER_2_URL = "http://localhost:9002"
NODE_A_URL = "http://localhost:9101"
TARGET = os.environ.get("E2E_TARGET") or "poc"

DEFAULT_IMAGE = "python:3.14-slim-trixie"
BENCH_IMAGE = "daiv-sandbox-test-bench-sandbox"
SCRATCH_IMAGE = "daiv-sandbox-test-scratch"
TIMEOUT = 120.0


def secret(name: str) -> str:
    return (SECRETS / name).read_text().strip()


def api_key() -> str:
    return os.environ.get("DAIV_SANDBOX_API_KEY") or secret("api-key")


def node_key() -> str:
    return secret("node-api-key")


@functools.cache
def _reachable(url: str) -> bool:
    try:
        httpx.get(f"{url}/-/health/", timeout=2)
    except httpx.TransportError:
        return False
    return True


def pytest_configure(config: pytest.Config) -> None:
    config.addinivalue_line("markers", "both: also runs against today's service (E2E_TARGET=today)")


def pytest_collection_modifyitems(config: pytest.Config, items: list[pytest.Item]) -> None:
    mine = [item for item in items if item.path.is_relative_to(E2E_DIR)]
    if not mine:
        return
    if TARGET == "today":
        poc_only = pytest.mark.skip(reason="Go-service-only check (E2E_TARGET=today)")
        for item in mine:
            if item.get_closest_marker("both") is None:
                item.add_marker(poc_only)
    if os.environ.get("E2E") != "1" and not _reachable(SANDBOX_URL):
        no_stack = pytest.mark.skip(reason=f"no stack at {SANDBOX_URL} (make up, or E2E=1 to fail instead)")
        for item in mine:
            item.add_marker(no_stack)


def _client(base_url: str, key: str) -> httpx.Client:
    return httpx.Client(base_url=base_url, headers={"X-API-Key": key}, timeout=TIMEOUT)


@pytest.fixture(scope="session")
def api() -> Iterator[httpx.Client]:
    with _client(SANDBOX_URL, api_key()) as client:
        yield client


@pytest.fixture(scope="session")
def api2() -> Iterator[httpx.Client]:
    with _client(ROUTER_2_URL, api_key()) as client:
        yield client


@pytest.fixture(scope="session")
def node_a() -> Iterator[httpx.Client]:
    with _client(NODE_A_URL, node_key()) as client:
        yield client


def wait_nodes(*routers: httpx.Client, timeout: float = 30, **states: set[str]) -> None:
    """Polls GET /-/nodes/ on each router until every named node is in its state, e.g. live={"node-a", "node-b"}.

    A node named under several states may be in any of them.
    """
    want: dict[str, set[str]] = {}
    for state, names in states.items():
        for name in names:
            want.setdefault(name, set()).add(state)
    deadline = time.monotonic() + timeout
    for router in routers:
        while True:
            try:
                resp = router.get("/-/nodes/", timeout=5)
                last = resp.text
                got = {n["name"]: n["state"] for n in resp.json()} if resp.status_code == 200 else {}
            except (httpx.TransportError, ValueError) as exc:
                last, got = repr(exc), {}
            if all(got.get(name) in accepted for name, accepted in want.items()):
                break
            if time.monotonic() >= deadline:
                pytest.fail(f"{router.base_url} did not list {want} within {timeout} s; last listing: {last}")
            time.sleep(0.2)


@pytest.fixture(scope="session", autouse=True)
def routers_know_nodes(api: httpx.Client, api2: httpx.Client) -> None:
    """`up --wait` only waits for health, which no longer needs the nodes: wait for their announcements too."""
    if TARGET == "poc":
        wait_nodes(api, api2, live={"node-a", "node-b"})


@pytest.fixture
def new_session(api: httpx.Client) -> Iterator[Callable[..., str]]:
    """Factory: new_session(image=..., egress=None, client=None, cpus=None) -> session id, force-deleted on teardown."""
    created: list[tuple[httpx.Client, str]] = []

    def create(
        image: str = DEFAULT_IMAGE,
        egress: dict | None = None,
        client: httpx.Client | None = None,
        cpus: float | None = None,
    ) -> str:
        client = client or api
        body: dict = {"base_image": image}
        if egress is not None:
            body["egress"] = egress
        if cpus is not None:
            body["cpus"] = cpus
        resp = client.post("/session/", json=body)
        assert resp.status_code == 200, resp.text
        session_id = resp.json()["session_id"]
        created.append((client, session_id))
        return session_id

    yield create
    for client, session_id in created:
        with contextlib.suppress(httpx.HTTPError):
            client.delete(f"/session/{session_id}/", params={"force": "true"})


def _make_tar(files: dict[str, bytes], symlinks: dict[str, str] | None = None) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tar:
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            info.mode = 0o644
            tar.addfile(info, io.BytesIO(data))
        for name, target in (symlinks or {}).items():
            info = tarfile.TarInfo(name)
            info.type = tarfile.SYMTYPE
            info.linkname = target
            tar.addfile(info)
    return buf.getvalue()


@pytest.fixture
def make_tar() -> Callable[..., bytes]:
    """make_tar(files: {name: bytes}, symlinks={name: target}) -> a gzipped tar archive."""
    return _make_tar


def _docker(*args: str) -> str:
    return subprocess.run(["docker", *args], check=True, capture_output=True, text=True).stdout


@pytest.fixture
def docker() -> Callable[..., str]:
    """docker(*args) runs the docker CLI and returns its stdout; raises on a non-zero exit."""
    return _docker


@pytest.fixture
def sandbox_container() -> Callable[[str], str]:
    """sandbox_container(session_id) -> the sandbox's container id (today's ids are the container id)."""
    return lambda session_id: session_id.rpartition(".")[2]
