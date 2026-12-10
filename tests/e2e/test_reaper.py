"""Reaper checks R8 (spec §7): node-a runs with short reaper timers, and gets its defaults back afterwards."""

import subprocess
import time
from typing import TYPE_CHECKING

import pytest

from .cdp import start_browser
from .conftest import NODE_A_URL
from .test_browser import (
    DIGEST,
    EXTENSION,
    NODE_A_COMPOSE_ENV,
    browser_container,
    cdp,
    despite_browser_crashes,
    removed,
)
from .test_reliability import healthy, make, until
from .test_security import NODE_A, docker_out

if TYPE_CHECKING:
    from collections.abc import Iterator

    import httpx

REAPER_TIMERS = {
    "DAIV_SANDBOX_REAPER_INTERVAL_SECONDS": "2",
    "DAIV_SANDBOX_SESSION_GRACE_SECONDS": "4",
    "DAIV_SANDBOX_MAX_STOPPED_SESSIONS": "1",
    "DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS": "6",
}
REMOVAL_DEADLINE = 15


def recreate_node_a(timers: dict[str, str]) -> None:
    lines = docker_out("inspect", "-f", "{{range .Config.Env}}{{println .}}{{end}}", NODE_A).splitlines()
    env = dict(line.split("=", 1) for line in lines if "=" in line)
    args = [f"{name}={env.get(name, '')}" for name in NODE_A_COMPOSE_ENV]
    args.append(f"E2E_NODE_A_DOCKER_HOST={env.get('DOCKER_HOST', '')}")
    make("recreate-node-a", *args, *(f"{name}={value}" for name, value in timers.items()))
    until(lambda: healthy(NODE_A_URL), 120, "node-a to answer again")


@pytest.fixture(scope="module", autouse=True)
def short_reaper_timers() -> Iterator[None]:
    try:
        recreate_node_a(REAPER_TIMERS)
        yield
    finally:
        recreate_node_a({})


def volume_gone(name: str) -> bool:
    proc = subprocess.run(["docker", "volume", "inspect", name], capture_output=True, text=True, check=False)
    return proc.returncode != 0


def is_running(container: str) -> bool:
    return docker_out("inspect", "-f", "{{.State.Running}}", container).strip() == "true"


def close(api: httpx.Client, sid: str) -> None:
    resp = api.delete(f"/session/{sid}/")
    assert resp.status_code == 204, resp.text


def test_r8_stopped_session_removed_after_grace(api, node_a, new_session, docker, sandbox_container):
    sid = new_session(client=node_a)
    ctr = sandbox_container(sid)
    volume = docker("inspect", "-f", '{{index .Config.Labels "daiv.sandbox.workspace"}}', ctr).strip()
    assert volume
    close(api, sid)
    assert not is_running(ctr)

    until(lambda: removed(ctr), REMOVAL_DEADLINE, "the reaper to remove the stopped sandbox")
    until(lambda: volume_gone(volume), REMOVAL_DEADLINE, "the reaper to remove its workspace volume")
    assert api.get(f"/session/{sid}/").status_code == 404


def test_r8_cap_keeps_newest_stopped(api, node_a, new_session, sandbox_container):
    older, newer = new_session(client=node_a), new_session(client=node_a)
    older_ctr, newer_ctr = sandbox_container(older), sandbox_container(newer)
    close(api, older)
    time.sleep(1)
    close(api, newer)

    until(lambda: removed(older_ctr), 6, "the reaper to remove the older stopped sandbox over the cap")
    assert not removed(newer_ctr), "the newer stopped sandbox went with the older one"
    assert not is_running(newer_ctr)


def test_r8_idle_running_session_removed(api, node_a, new_session, sandbox_container):
    sid = new_session(client=node_a)
    ctr = sandbox_container(sid)
    assert is_running(ctr)

    until(lambda: removed(ctr), REMOVAL_DEADLINE, "the reaper to remove the idle running sandbox")
    assert api.get(f"/session/{sid}/").status_code == 404


@despite_browser_crashes
def test_r8_tunnel_keeps_session(api, node_a, new_session, sandbox_container):
    sid = new_session(client=node_a)
    resp = start_browser(api, sid, archive=EXTENSION, digest=DIGEST)
    assert resp.status_code == 200, resp.text
    ctr = sandbox_container(sid)
    browser_container(sid)

    with cdp(sid):
        deadline = time.monotonic() + REMOVAL_DEADLINE
        while time.monotonic() < deadline:
            assert not removed(ctr), "the reaper removed a session with an open CDP tunnel"
            time.sleep(1)
        assert api.get(f"/session/{sid}/").status_code == 204


@despite_browser_crashes
def test_r8_orphan_browser_removed(api, node_a, new_session, docker, sandbox_container):
    sid = new_session(client=node_a)
    resp = start_browser(api, sid, archive=EXTENSION, digest=DIGEST)
    assert resp.status_code == 200, resp.text
    browser = browser_container(sid)

    docker("rm", "-f", sandbox_container(sid))
    until(lambda: removed(browser), REMOVAL_DEADLINE, "the reaper to remove the orphan browser")
