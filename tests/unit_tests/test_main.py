import asyncio
import base64
import io
import json
import uuid
from contextlib import AbstractAsyncContextManager, contextmanager
from unittest.mock import AsyncMock, Mock, patch

import pytest
import sentry_sdk
from docker.errors import APIError, NotFound
from fastapi.testclient import TestClient
from starlette.websockets import WebSocketDisconnect

from daiv_sandbox import __version__
from daiv_sandbox.browser import (
    BrowserImageUnavailableError,
    BrowserNotReadyError,
    ExtensionInvalidError,
    ExtensionMissingError,
)
from daiv_sandbox.config import settings
from daiv_sandbox.locks import SessionBusyError
from daiv_sandbox.main import app, browser_cdp, sentry_data_collection
from daiv_sandbox.schemas import BrowserStartRequest, BrowserStartResponse, BrowserStopResponse, RunResult
from daiv_sandbox.sessions import EXTRA_REPOS_ROOT, SANDBOX_ROOT, SKILLS_ROOT, SessionUnavailableError

# Minimal egress payload used across egress-enabled start_session tests.
_EGRESS_PAYLOAD = {"policy": {"default": "deny", "rules": [{"host": "github.com", "methods": ["*"]}]}}


@pytest.fixture
def mock_session():
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session:
        mock_session = mock_session(session_id=str(uuid.uuid4()))
        mock_session._get_container.return_value = Mock(status="running")
        yield mock_session


@pytest.fixture
def client():
    # Keep the suite hermetic: lifespan starts the background reaper, which would otherwise spin up a
    # real Docker client. Tests that exercise the reaper patch start_reaper themselves.
    with (
        patch("daiv_sandbox.main.start_reaper", return_value=None),
        TestClient(
            app, headers={"X-API-Key": settings.API_KEY.get_secret_value()}, root_path=settings.API_V1_STR
        ) as client,
    ):
        yield client


class _BusyLockContext(AbstractAsyncContextManager[None]):
    def __init__(self, session_id: str):
        self.session_id = session_id

    async def __aenter__(self) -> None:
        raise SessionBusyError(self.session_id)

    async def __aexit__(self, exc_type, exc, tb) -> bool:
        return False


class BusySessionLockManager:
    def acquire(self, session_id: str) -> _BusyLockContext:
        return _BusyLockContext(session_id)


@pytest.mark.parametrize("endpoint", ["/session/", "/session/id/"])
def test_missing_api_key(client, endpoint):
    # Send a request without the API key
    client.headers = {}
    response = client.post(endpoint, json={})
    assert response.status_code == 403
    assert response.json() == {"detail": "API Key header is missing"}


@pytest.mark.parametrize("endpoint", ["/session/", "/session/id/"])
def test_invalid_api_key(client, endpoint):
    # Send a request with an invalid API key
    client.headers["X-API-Key"] = "invalid_key"
    response = client.post(endpoint, json={})
    assert response.status_code == 403
    assert response.json() == {"detail": "Invalid API Key"}


def test_close_session_missing_api_key(mock_session, client):
    client.headers = {}
    response = client.delete(f"/session/{mock_session.session_id}/")
    assert response.status_code == 403
    assert response.json() == {"detail": "API Key header is missing"}


def test_close_session_invalid_api_key(mock_session, client):
    client.headers["X-API-Key"] = "invalid_key"
    response = client.delete(f"/session/{mock_session.session_id}/")
    assert response.status_code == 403
    assert response.json() == {"detail": "Invalid API Key"}


def test_run_commands_success(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.return_value = RunResult(
        command="echo 'Hello, World!'", output=b"success", exit_code=0, changed_files=[], workdir="/"
    )

    # Create a request payload with a valid UUID4
    request_payload = {"commands": ["echo 'Hello, World!'"], "archive": base64.b64encode(b"test").decode()}

    # Send a POST request to the endpoint
    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    # Assert the response
    assert response.status_code == 200, response.text
    response_data = response.json()
    assert "results" in response_data
    assert response_data["results"][0]["output"] == "success"
    assert response_data["results"][0]["exit_code"] == 0


def test_run_commands_failure(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.return_value = RunResult(
        command="exit 1", output=b"error", exit_code=1, changed_files=[], workdir="/"
    )
    # Use a valid Base64-encoded string
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    # Create a request payload with a valid UUID4
    request_payload = {
        "commands": ["exit 1"],
        "archive": base64.b64encode(b"test").decode(),  # Base64 for "test"
    }

    # Send a POST request to the endpoint
    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    # Assert the response
    assert response.status_code == 200, response.text
    response_data = response.json()
    assert "results" in response_data
    assert response_data["results"][0]["output"] == "error"
    assert response_data["results"][0]["exit_code"] == 1


def test_run_commands_with_workdir(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.return_value = RunResult(
        command="echo 'Hello, World!'", output=b"success", exit_code=0, changed_files=[], workdir="/"
    )
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    # Create a request payload with a valid UUID4 and workdir
    request_payload = {
        "commands": ["echo 'Hello, World!'"],
        "archive": base64.b64encode(b"test").decode(),
        "workdir": "/app",
    }

    # Send a POST request to the endpoint
    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    # Assert the response
    assert response.status_code == 200, response.text
    response_data = response.json()
    assert "results" in response_data
    assert response_data["results"][0]["output"] == "success"
    assert response_data["results"][0]["exit_code"] == 0


def test_run_commands_multiple_success_fail_fast_false(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.side_effect = [
        RunResult(command="echo 'first'", output=b"first", exit_code=0, changed_files=[], workdir="/"),
        RunResult(command="echo 'second'", output=b"second", exit_code=0, changed_files=[], workdir="/"),
    ]
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    request_payload = {
        "commands": ["echo 'first'", "echo 'second'"],
        "archive": base64.b64encode(b"test").decode(),
        "fail_fast": False,
    }

    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    assert response.status_code == 200
    response_data = response.json()
    assert len(response_data["results"]) == 2
    assert mock_session.execute_command.call_count == 2


def test_run_commands_multiple_success_fail_fast_true(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.side_effect = [
        RunResult(command="echo 'first'", output=b"first", exit_code=0, changed_files=[], workdir="/"),
        RunResult(command="echo 'second'", output=b"second", exit_code=0, changed_files=[], workdir="/"),
    ]
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    request_payload = {
        "commands": ["echo 'first'", "echo 'second'"],
        "archive": base64.b64encode(b"test").decode(),
        "fail_fast": True,
    }

    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    assert response.status_code == 200
    response_data = response.json()
    assert len(response_data["results"]) == 2
    assert mock_session.execute_command.call_count == 2


def test_run_commands_fail_fast_stops_on_failure(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.side_effect = [
        RunResult(command="echo 'first'", output=b"first", exit_code=0, changed_files=[], workdir="/"),
        RunResult(command="exit 1", output=b"error", exit_code=1, changed_files=[], workdir="/"),
    ]
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    request_payload = {
        "commands": ["echo 'first'", "exit 1", "echo 'third'"],
        "archive": base64.b64encode(b"test").decode(),
        "fail_fast": True,
    }

    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    assert response.status_code == 200
    response_data = response.json()
    assert len(response_data["results"]) == 2  # Only first two commands executed
    assert response_data["results"][0]["exit_code"] == 0
    assert response_data["results"][1]["exit_code"] == 1
    assert mock_session.execute_command.call_count == 2  # Third command not executed


def test_run_commands_fail_fast_false_continues_on_failure(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.side_effect = [
        RunResult(command="echo 'first'", output=b"first", exit_code=0, changed_files=[], workdir="/"),
        RunResult(command="exit 1", output=b"error", exit_code=1, changed_files=[], workdir="/"),
        RunResult(command="echo 'third'", output=b"third", exit_code=0, changed_files=[], workdir="/"),
    ]
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    request_payload = {
        "commands": ["echo 'first'", "exit 1", "echo 'third'"],
        "archive": base64.b64encode(b"test").decode(),
        "fail_fast": False,
    }

    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    assert response.status_code == 200
    response_data = response.json()
    assert len(response_data["results"]) == 3  # All commands executed
    assert response_data["results"][0]["exit_code"] == 0
    assert response_data["results"][1]["exit_code"] == 1
    assert response_data["results"][2]["exit_code"] == 0
    assert mock_session.execute_command.call_count == 3  # All commands executed


def test_run_commands_single_command_fail_fast_true(mock_session, client):  # noqa: N803
    # Mock the session and its methods
    mock_session.execute_command.return_value = RunResult(
        command="echo 'single'", output=b"single", exit_code=0, changed_files=[], workdir="/"
    )
    mock_session.create_tar_gz_archive.return_value = io.BytesIO(b"mocked_archive")

    request_payload = {"commands": ["echo 'single'"], "archive": base64.b64encode(b"test").decode(), "fail_fast": True}

    response = client.post(f"/session/{mock_session.session_id}/", json=request_payload)

    assert response.status_code == 200
    response_data = response.json()
    assert len(response_data["results"]) == 1
    assert response_data["results"][0]["exit_code"] == 0
    assert mock_session.execute_command.call_count == 1


def _timed_out(command: str, output: str) -> RunResult:
    return RunResult(command=command, output=output, exit_code=124, timed_out=True, workdir="/workspace/repo")


def test_run_commands_timeout_returns_124(mock_session, client):
    """A timed-out command comes back with exit 124, `timed_out`, and the output it printed before the kill."""
    output = "before\nCommand timed out after 5s and was killed."
    mock_session.execute_command.return_value = _timed_out("echo before; sleep 99", output)
    resp = client.post(
        f"/session/{mock_session.session_id}/", json={"commands": ["echo before; sleep 99"], "timeout": 5}
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["results"] == [
        {"command": "echo before; sleep 99", "output": output, "exit_code": 124, "timed_out": True}
    ]
    mock_session.execute_command.assert_called_once_with("echo before; sleep 99", timeout=5.0)


def test_run_commands_exit_124_alone_does_not_stop_the_sequence(mock_session, client):
    """Only `timed_out` marks a timeout: a command that itself exits 124 is an ordinary result."""
    mock_session.execute_command.return_value = RunResult(
        command="echo", output="ok", exit_code=124, workdir="/workspace/repo"
    )
    resp = client.post(f"/session/{mock_session.session_id}/", json={"commands": ["echo", "next"], "timeout": 5})
    assert resp.status_code == 200, resp.text
    results = resp.json()["results"]
    assert [r["timed_out"] for r in results] == [False, False]
    assert mock_session.execute_command.call_count == 2


def test_run_commands_timeout_stops_remaining_commands(mock_session, client):
    """A timeout terminates the sequence: later commands in the same request are not executed."""
    mock_session.execute_command.side_effect = [
        _timed_out("cmd1", "Command timed out after 3s and was killed."),
        RunResult(command="cmd2", output="should not run", exit_code=0, workdir="/workspace/repo"),
    ]
    resp = client.post(f"/session/{mock_session.session_id}/", json={"commands": ["cmd1", "cmd2"], "timeout": 3})
    assert resp.status_code == 200, resp.text
    results = resp.json()["results"]
    assert len(results) == 1
    assert results[0]["exit_code"] == 124
    assert mock_session.execute_command.call_count == 1


def test_run_commands_request_timeout_overrides_server_default(mock_session, client, monkeypatch):
    """The request `timeout` wins over the server default (DAIV_SANDBOX_COMMAND_TIMEOUT)."""
    monkeypatch.setattr(settings, "COMMAND_TIMEOUT", 99)
    mock_session.execute_command.return_value = _timed_out("x", "")
    resp = client.post(f"/session/{mock_session.session_id}/", json={"commands": ["x"], "timeout": 5})
    assert resp.status_code == 200, resp.text
    mock_session.execute_command.assert_called_once_with("x", timeout=5.0)


def test_run_commands_uses_server_default_timeout_when_unset(mock_session, client, monkeypatch):
    """Omitting `timeout` falls back to the server default."""
    monkeypatch.setattr(settings, "COMMAND_TIMEOUT", 7)
    mock_session.execute_command.return_value = _timed_out("x", "")
    resp = client.post(f"/session/{mock_session.session_id}/", json={"commands": ["x"]})
    assert resp.status_code == 200, resp.text
    mock_session.execute_command.assert_called_once_with("x", timeout=7.0)


def test_run_commands_zero_timeout_disables_timeout(mock_session, client, monkeypatch):
    """timeout=0 (and a 0 server default) means no timeout is enforced: a normal command succeeds
    rather than every command being killed."""
    monkeypatch.setattr(settings, "COMMAND_TIMEOUT", 0)
    mock_session.execute_command.return_value = RunResult(
        command="echo", output="ok", exit_code=0, workdir="/workspace/repo"
    )
    resp = client.post(f"/session/{mock_session.session_id}/", json={"commands": ["echo"], "timeout": 0})
    assert resp.status_code == 200, resp.text
    results = resp.json()["results"]
    assert len(results) == 1
    assert results[0]["exit_code"] == 0
    assert results[0]["output"] == "ok"
    mock_session.execute_command.assert_called_once_with("echo", timeout=None)


def test_run_commands_returns_conflict_when_session_is_locked(mock_session, client, monkeypatch):
    monkeypatch.setattr(app.state, "session_lock_manager", BusySessionLockManager())

    response = client.post(f"/session/{mock_session.session_id}/", json={"commands": ["echo hello"]})

    assert response.status_code == 409
    assert response.json() == {"detail": "Session is busy"}


def test_health(client):
    with patch("daiv_sandbox.main.SandboxDockerSession.ping", return_value=True):
        response = client.get("/-/health/")
    assert response.status_code == 200
    assert response.json() == {"status": "ok"}


def test_health_unhealthy(client):
    with patch("daiv_sandbox.main.SandboxDockerSession.ping", return_value=False):
        response = client.get("/-/health/")
    assert response.status_code == 503
    assert response.json() == {"detail": "Docker client is not responding"}


def test_version(client):
    response = client.get("/-/version/")
    assert response.status_code == 200
    assert response.json() == {"version": __version__}


def test_start_session_starts_single_container(client):
    """A session start creates exactly one cmd-executor container — no sidecar, no volume."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "cmd-executor-id"
        mock_session_class.start.return_value = mock_cmd_executor

        response = client.post("/session/", json={"base_image": "python:3.11"})

        assert response.status_code == 200
        assert response.json() == {"session_id": "cmd-executor-id"}

        # Exactly one container started, with no volume mount and no sidecar.
        mock_session_class.start.assert_called_once()
        assert "volumes" not in mock_session_class.start.call_args.kwargs
        # No shared volume is created (the sidecar/volume path is gone).
        mock_session_class.create_named_volume.assert_not_called()


def test_start_session_isolates_network_by_default(client):
    """Without egress, the container is started with network_mode='none' (a security
    control): a regression that silently enabled the network would be caught here."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "id"
        mock_session_class.start.return_value = mock_cmd_executor

        response = client.post("/session/", json={"base_image": "python:3.12"})

        assert response.status_code == 200, response.text
        assert mock_session_class.start.call_args.kwargs["network_mode"] == "none"


def test_start_session_passes_resource_limits(client):
    """memory_bytes/cpus/environment map onto the container start kwargs."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "id"
        mock_session_class.start.return_value = mock_cmd_executor

        response = client.post(
            "/session/",
            json={"base_image": "python:3.12", "memory_bytes": 1024, "cpus": 1.5, "environment": {"FOO": "bar"}},
        )

        assert response.status_code == 200, response.text
        kwargs = mock_session_class.start.call_args.kwargs
        assert kwargs["mem_limit"] == 1024
        assert kwargs["cpus"] == 1.5
        assert kwargs["environment"] == {"FOO": "bar"}
        assert kwargs["network_mode"] == "none"  # egress omitted -> isolated


def test_start_session_400_when_egress_present_but_no_ca(client, monkeypatch):
    """Even with DAIV_SANDBOX_NETWORK set, an egress session is rejected when the proxy isn't
    configured: the direct-network attach that bypassed the proxy has been removed (fail closed)."""
    monkeypatch.setattr(settings, "NETWORK", "daiv-net")
    monkeypatch.setattr(settings, "EGRESS_CA_CERT_FILE", None)
    monkeypatch.setattr(settings, "EGRESS_CA_KEY_FILE", None)
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        response = client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})
        assert response.status_code == 400, response.text
        assert "egress" in response.json()["detail"].lower()
        mock_session_class.start.assert_not_called()


def test_start_session_400_when_egress_not_configured(client, monkeypatch):
    """Egress requested but no egress CA configured -> 400 (fail closed); no container created."""
    monkeypatch.setattr(settings, "NETWORK", None)
    monkeypatch.setattr(settings, "EGRESS_CA_CERT_FILE", None)
    monkeypatch.setattr(settings, "EGRESS_CA_KEY_FILE", None)
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        response = client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})
        assert response.status_code == 400, response.text
        assert "egress" in response.json()["detail"].lower()
        mock_session_class.start.assert_not_called()


def test_start_session_disabled_network_ignores_configured_network(client, monkeypatch):
    """Security corner: a session that omits egress stays isolated with
    network_mode='none' even when DAIV_SANDBOX_NETWORK is configured — isolation takes precedence and
    the named network is not attached."""
    monkeypatch.setattr(settings, "NETWORK", "daiv-net")
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "id"
        mock_session_class.start.return_value = mock_cmd_executor

        response = client.post("/session/", json={"base_image": "python:3.12"})

        assert response.status_code == 200, response.text
        kwargs = mock_session_class.start.call_args.kwargs
        assert kwargs["network_mode"] == "none"
        assert "network" not in kwargs


def test_close_session_stops_container_by_default(client):
    """Closing a session stops (not removes) the container, preserving it for warm reuse."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "cmd-executor-id"
        mock_cmd_executor.client.containers.get.return_value = Mock(labels={})
        mock_session_class.return_value = mock_cmd_executor

        response = client.delete("/session/cmd-executor-id/")

        assert response.status_code == 204
        mock_cmd_executor.stop_container.assert_called_once()
        mock_cmd_executor.remove_container.assert_not_called()


def test_close_session_force_removes_container(client):
    """DELETE ?force=true removes the container immediately."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "cmd-executor-id"
        mock_cmd_executor.client.containers.get.return_value = Mock(labels={})
        mock_session_class.return_value = mock_cmd_executor

        response = client.delete("/session/cmd-executor-id/?force=true")

        assert response.status_code == 204
        mock_cmd_executor.remove_container.assert_called_once()
        mock_cmd_executor.stop_container.assert_not_called()


def test_close_session_does_not_warm_stopped_container(client):
    """DELETE reads the egress label via a raw container lookup and must NOT call _get_container,
    which restarts a stopped container on access — wasteful (it's about to be stopped) and a source
    of spurious 503s on a force-remove."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "cmd-executor-id"
        mock_cmd_executor.client.containers.get.return_value = Mock(labels={})
        mock_session_class.return_value = mock_cmd_executor

        response = client.delete("/session/cmd-executor-id/")

        assert response.status_code == 204
        mock_cmd_executor._get_container.assert_not_called()
        mock_cmd_executor.stop_container.assert_called_once()


def test_force_close_tears_down_triad(client):
    """Force-closing an egress session tears down the proxy triad after removing the container."""
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cmd = cls.return_value
        cmd.session_id = "sbx"
        cls.return_value.client.containers.get.return_value = Mock(labels={"daiv.sandbox.egress": "tok123"})
        resp = client.delete("/session/sbx/?force=true")
        assert resp.status_code == 204
        cls.return_value.remove_container.assert_called_once()
        mock_mgr_class.return_value.teardown.assert_called_once_with("tok123")


def test_non_force_close_suspends_the_triad_instead_of_tearing_it_down(client):
    """A non-force DELETE of an egress session stops the sandbox and SUSPENDS its egress triad — the
    sidecar stops and the internal network is dropped so its scarce subnet returns to Docker's pool —
    but must NOT tear the triad down: both containers survive so the session resumes on its next turn.
    suspend, not teardown, is the warm-reuse-preserving close."""
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cmd = cls.return_value
        cmd.session_id = "sbx"
        cls.return_value.client.containers.get.return_value = Mock(labels={"daiv.sandbox.egress": "tok123"})
        resp = client.delete("/session/sbx/")
        assert resp.status_code == 204
        cls.return_value.stop_container.assert_called_once()
        cls.return_value.remove_container.assert_not_called()
        mock_mgr_class.return_value.suspend.assert_called_once_with("tok123")
        mock_mgr_class.return_value.teardown.assert_not_called()


def test_non_force_close_of_non_egress_session_does_not_touch_egress_manager(client):
    """A non-force DELETE of a session with no egress token stops the sandbox and never instantiates
    the egress manager (nothing to stop)."""
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cmd = cls.return_value
        cmd.session_id = "sbx"
        cls.return_value.client.containers.get.return_value = Mock(labels={})
        resp = client.delete("/session/sbx/")
        assert resp.status_code == 204
        cls.return_value.stop_container.assert_called_once()
        mock_mgr_class.assert_not_called()


def test_get_session_returns_204_when_present(client):
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        instance = mock_session_class.return_value
        instance.container = Mock()
        response = client.get("/session/some-id/")
        assert response.status_code == 204


def test_get_session_returns_404_when_missing(client):
    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        instance = mock_session_class.return_value
        instance.container = None
        response = client.get("/session/missing-id/")
        assert response.status_code == 404


def test_lifespan_starts_and_cancels_reaper():
    """The app lifespan schedules the reaper on startup and cancels it on shutdown."""
    started = {}

    def fake_start_reaper(app):
        task = Mock()
        started["task"] = task
        return task

    with (
        patch("daiv_sandbox.main.start_reaper", side_effect=fake_start_reaper) as start_mock,
        TestClient(app, headers={"X-API-Key": settings.API_KEY.get_secret_value()}, root_path=settings.API_V1_STR),
    ):
        pass  # enter+exit runs startup then shutdown

    start_mock.assert_called_once()
    started["task"].cancel.assert_called_once()


@pytest.mark.parametrize(
    ("idle_seconds", "expected_ttl"),
    [
        # The TTL margin over the window IS the band in which reaping can happen: at ttl == window a
        # record expires exactly as it becomes reapable, so nothing would ever be reaped.
        (14400, 28800),
        (60, 3600),
        # 0 disables idle reaping, and the tracker rejects ttl <= 0 — without the floor, startup dies.
        (0, 3600),
    ],
)
def test_lifespan_derives_activity_ttl_above_the_idle_window(monkeypatch, idle_seconds, expected_ttl):
    monkeypatch.setattr(settings, "REDIS_URL", "redis://localhost:6379/0")
    monkeypatch.setattr(settings, "RUNNING_SESSION_MAX_IDLE_SECONDS", idle_seconds)

    with (
        patch("daiv_sandbox.main.start_reaper", return_value=None),
        patch("daiv_sandbox.main.Redis.from_url", return_value=AsyncMock()),
        TestClient(app, headers={"X-API-Key": settings.API_KEY.get_secret_value()}, root_path=settings.API_V1_STR),
    ):
        tracker = app.state.session_activity
        assert tracker.enabled is True
        assert tracker.ttl_seconds == expected_ttl
        assert tracker.ttl_seconds > idle_seconds


def test_lifespan_without_redis_disables_idle_reaping(monkeypatch):
    """The Noop tracker is what stops the sweep running alongside NoopSessionLockManager, where a
    running container could be removed from under a live request."""
    monkeypatch.setattr(settings, "REDIS_URL", None)

    with (
        patch("daiv_sandbox.main.start_reaper", return_value=None),
        TestClient(app, headers={"X-API-Key": settings.API_KEY.get_secret_value()}, root_path=settings.API_V1_STR),
    ):
        assert app.state.session_activity.enabled is False
        assert app.state.redis is None


def test_close_session_returns_conflict_when_session_is_locked(mock_session, client, monkeypatch):
    monkeypatch.setattr(app.state, "session_lock_manager", BusySessionLockManager())

    response = client.delete(f"/session/{mock_session.session_id}/")

    assert response.status_code == 409
    assert response.json() == {"detail": "Session is busy"}


def _minimal_archive_bytes(member_name: str = "README.md", member_content: bytes = b"hello") -> bytes:
    """Build a minimal uncompressed tar archive with a single member."""
    import tarfile

    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tf:
        info = tarfile.TarInfo(name=member_name)
        info.size = len(member_content)
        tf.addfile(info, io.BytesIO(member_content))
    return buf.getvalue()


@pytest.mark.parametrize(
    ("kind", "dest"), [("repo", SANDBOX_ROOT), ("skills", SKILLS_ROOT), ("repos", EXTRA_REPOS_ROOT)]
)
def test_seed_session_extracts_single_archive(mock_session, client, kind, dest):
    """One archive: cleared and extracted into its root; seed runs no in-container commands."""
    from docker.models.containers import ExecResult

    mock_session.container.exec_run.side_effect = [
        ExecResult(exit_code=1, output=b""),
        ExecResult(exit_code=0, output=b""),
    ]

    resp = client.post(
        f"/session/{mock_session.session_id}/seed/",
        files={f"{kind}_archive": (f"{kind}.tar", _minimal_archive_bytes(), "application/x-tar")},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json() == {"seeded": [kind]}
    mock_session.copy_to_container.assert_called_once()
    assert mock_session.copy_to_container.call_args.kwargs == {"dest": dest, "clear_before_copy": True}
    mock_session.execute_command.assert_not_called()


def test_seed_session_rejects_unknown_session(client):
    """When the session has no container, return 404."""
    with patch("daiv_sandbox.main.SandboxDockerSession") as cls:
        instance = cls.return_value
        instance.container = None
        resp = client.post(
            "/session/does-not-exist/seed/",
            files={"repo_archive": ("repo.tar", _minimal_archive_bytes(), "application/x-tar")},
        )
        assert resp.status_code == 404


def test_seed_session_rejects_double_seed(mock_session, client):
    """A second seed attempt on an already-seeded session returns 409."""
    from docker.models.containers import ExecResult

    mock_session.container.exec_run.return_value = ExecResult(exit_code=0, output=b"")
    resp = client.post(
        f"/session/{mock_session.session_id}/seed/",
        files={"repo_archive": ("repo.tar", _minimal_archive_bytes(), "application/x-tar")},
    )
    assert resp.status_code == 409
    assert resp.json() == {"detail": "Session already seeded"}


def test_seed_session_requires_at_least_one_archive(mock_session, client):
    """Posting neither archive returns 422."""
    resp = client.post(f"/session/{mock_session.session_id}/seed/")
    assert resp.status_code == 422
    assert "at least one" in resp.json()["detail"].lower()
    assert "repos_archive" in resp.json()["detail"]


@pytest.mark.parametrize("kind", ["repo", "skills", "repos"])
def test_seed_session_invalid_archive_returns_422(mock_session, client, kind):
    """copy_to_container raising ValueError returns 422 naming the archive."""
    from docker.models.containers import ExecResult

    mock_session.container.exec_run.return_value = ExecResult(exit_code=1, output=b"")
    mock_session.copy_to_container.side_effect = ValueError("Invalid or truncated archive: ...")

    resp = client.post(
        f"/session/{mock_session.session_id}/seed/",
        files={f"{kind}_archive": (f"{kind}.tar", b"not a tar", "application/x-tar")},
    )
    assert resp.status_code == 422
    assert resp.json()["detail"].startswith(f"{kind}_archive is invalid:")
    assert mock_session.container.exec_run.call_count == 1, "the seeded marker must not be written"


def test_seed_session_marker_write_failure_returns_500(mock_session, client):
    """If the seeded-marker touch fails, seed returns 500."""
    from docker.models.containers import ExecResult

    mock_session.container.exec_run.side_effect = [
        ExecResult(exit_code=1, output=b""),  # seeded check → not seeded
        ExecResult(exit_code=1, output=b"read-only filesystem"),  # marker write fails
    ]

    resp = client.post(
        f"/session/{mock_session.session_id}/seed/",
        files={"repo_archive": ("repo.tar", _minimal_archive_bytes(), "application/x-tar")},
    )
    assert resp.status_code == 500
    assert "seeded" in resp.json()["detail"].lower()


def test_seed_reports_every_archive_it_extracted(mock_session, client):
    from docker.models.containers import ExecResult

    mock_session.container.exec_run.side_effect = [
        ExecResult(exit_code=1, output=b""),
        ExecResult(exit_code=0, output=b""),
    ]

    resp = client.post(
        f"/session/{mock_session.session_id}/seed/",
        files=[
            ("repos_archive", ("repos.tar", _minimal_archive_bytes("lib/README.md"), "application/x-tar")),
            ("skills_archive", ("skills.tar", _minimal_archive_bytes("intro.md"), "application/x-tar")),
            ("repo_archive", ("repo.tar", _minimal_archive_bytes(), "application/x-tar")),
        ],
    )
    assert resp.status_code == 200, resp.text
    assert resp.json() == {"seeded": ["repo", "skills", "repos"]}
    dests = [call.kwargs.get("dest") for call in mock_session.copy_to_container.call_args_list]
    assert dests == [SANDBOX_ROOT, SKILLS_ROOT, EXTRA_REPOS_ROOT]


def test_fs_write_then_read_roundtrip(mock_session, client):
    mock_session.write_file.return_value = None
    mock_session.read_file_bytes.return_value = b"hello\n"
    sid = mock_session.session_id

    w = client.post(
        f"/session/{sid}/fs/write",
        json={"path": "/workspace/tmp/a.txt", "content": base64.b64encode(b"hello\n").decode(), "mode": 0o644},
    )
    assert w.status_code == 200, w.text
    assert w.json() == {"ok": True, "error": None}

    r = client.post(f"/session/{sid}/fs/read", json={"path": "/workspace/tmp/a.txt", "offset": 0, "limit": 2000})
    assert r.status_code == 200, r.text
    body = r.json()
    assert body["encoding"] == "utf-8"
    assert "hello" in body["content"]


def test_fs_write_accepts_repo_subdir(mock_session, client):
    """A write to /workspace/repo is now accepted (fs/* spans the whole workspace)."""
    mock_session.write_file.return_value = None
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/write",
        json={"path": "/workspace/repo/x.txt", "content": base64.b64encode(b"hi").decode(), "mode": 0o644},
    )
    assert resp.status_code == 200 and resp.json()["ok"] is True, resp.text


def test_fs_write_rejects_outside_workspace(mock_session, client):
    """A path outside /workspace is rejected (returned as ok=False, not an HTTP error)."""
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/write",
        json={"path": "/etc/evil", "content": base64.b64encode(b"x").decode(), "mode": 0o644},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["ok"] is False
    mock_session.write_file.assert_not_called()


def test_fs_write_rejects_bare_workspace_root(mock_session, client):
    """File ops forbid the bare /workspace root (allow_root=False); only ls/grep/glob may target it."""
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/write",
        json={"path": "/workspace", "content": base64.b64encode(b"x").decode(), "mode": 0o644},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["ok"] is False
    mock_session.write_file.assert_not_called()


def test_fs_write_rejects_path_outside_workspace_repo_sibling(mock_session, client):
    """A pre-reparent path like /repo (now outside /workspace) is rejected."""
    sid = mock_session.session_id
    resp = client.post(
        f"/session/{sid}/fs/write",
        json={"path": "/repo/evil.py", "content": base64.b64encode(b"x").decode(), "mode": 0o644},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["ok"] is False
    assert resp.json()["error"]["code"] == "invalid_path"
    assert "under" in resp.json()["error"]["message"]
    mock_session.write_file.assert_not_called()


def test_fs_write_conflict_returns_quiet_error(mock_session, client):
    """A create-only conflict (write_file raises FileExistsError) is surfaced as ok=False with the
    deepagents message — not an HTTP error."""
    mock_session.write_file.side_effect = FileExistsError(
        "Cannot write to /workspace/tmp/a.txt because it already exists. "
        "Read and then make an edit, or write to a new path."
    )
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/write",
        json={"path": "/workspace/tmp/a.txt", "content": base64.b64encode(b"x").decode(), "mode": 0o644},
    )
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["ok"] is False
    assert body["error"]["code"] == "already_exists"
    assert "already exists" in body["error"]["message"]


def test_fs_write_passes_create_only(mock_session, client):
    """fs/write requests create-only semantics from the session layer."""
    mock_session.write_file.return_value = None
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/write",
        json={"path": "/workspace/tmp/a.txt", "content": base64.b64encode(b"x").decode(), "mode": 0o644},
    )
    assert resp.status_code == 200, resp.text
    assert mock_session.write_file.call_args.kwargs.get("create_only") is True


def test_fs_ls_returns_entries(mock_session, client):
    mock_session.list_dir.return_value = [("/workspace/tmp/sub", True), ("/workspace/tmp/f.py", False)]
    resp = client.post(f"/session/{mock_session.session_id}/fs/ls", json={"path": "/workspace/tmp"})
    assert resp.status_code == 200, resp.text
    assert {"path": "/workspace/tmp/sub", "is_dir": True} in resp.json()["entries"]


@pytest.mark.parametrize("op", ["ls", "grep", "glob"])
def test_fs_dir_endpoints_reject_traversal(mock_session, client, op):
    """ls/grep/glob reject `..` traversal as a 200 body with error.code=invalid_path (unified with
    the file ops, which already returned 200)."""
    payload = {"path": "/workspace/tmp/../repo"}
    if op in ("grep", "glob"):
        payload["pattern"] = "x"
    resp = client.post(f"/session/{mock_session.session_id}/fs/{op}", json=payload)
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "invalid_path"


def test_fs_ls_surfaces_command_error(mock_session, client):
    mock_session.list_dir.side_effect = RuntimeError("ls failed (exit 2) for '/workspace/tmp/x'")
    resp = client.post(f"/session/{mock_session.session_id}/fs/ls", json={"path": "/workspace/tmp/x"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["entries"] == []
    assert body["error"]["code"] == "exec_failed"


def test_fs_ls_missing_returns_not_found(mock_session, client):
    mock_session.list_dir.side_effect = FileNotFoundError("/workspace/repo/nope")
    resp = client.post(f"/session/{mock_session.session_id}/fs/ls", json={"path": "/workspace/repo/nope"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["entries"] == []
    assert body["error"]["code"] == "not_found"


def test_fs_ls_on_file_returns_not_a_directory(mock_session, client):
    mock_session.list_dir.side_effect = NotADirectoryError("/workspace/repo/f.txt")
    resp = client.post(f"/session/{mock_session.session_id}/fs/ls", json={"path": "/workspace/repo/f.txt"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "not_a_directory"


def test_fs_ls_invalid_path_returns_200_invalid_path(mock_session, client):
    resp = client.post(f"/session/{mock_session.session_id}/fs/ls", json={"path": "/workspace/tmp/../repo"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "invalid_path"
    mock_session.list_dir.assert_not_called()


def test_fs_read_directory_returns_is_a_directory(mock_session, client):
    mock_session.read_file_bytes.side_effect = IsADirectoryError("/workspace/repo/src")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/repo/src", "offset": 0, "limit": 2000}
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "is_a_directory"


def test_fs_delete_reports_removed_flag(mock_session, client):
    mock_session.delete_file.return_value = False
    resp = client.post(f"/session/{mock_session.session_id}/fs/delete", json={"path": "/workspace/tmp/gone.txt"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["ok"] is True
    assert body["removed"] is False


def test_fs_delete_directory_returns_is_a_directory(mock_session, client):
    mock_session.delete_file.side_effect = IsADirectoryError("/workspace/tmp/adir")
    resp = client.post(f"/session/{mock_session.session_id}/fs/delete", json={"path": "/workspace/tmp/adir"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["ok"] is False
    assert body["error"]["code"] == "is_a_directory"


def test_fs_grep_surfaces_command_error(mock_session, client):
    mock_session.grep.side_effect = RuntimeError("grep failed (exit 2)")
    resp = client.post(f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/tmp", "pattern": "x"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["matches"] == []
    assert body["error"]["code"] == "exec_failed"


def test_fs_grep_missing_directory_returns_empty(mock_session, client):
    """A missing search path is now surfaced as not_found."""
    mock_session.grep.side_effect = FileNotFoundError("/workspace/repo/.claude/skills")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/repo/.claude/skills", "pattern": "x"}
    )
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["matches"] == []
    assert body["error"]["code"] == "not_found"


def test_fs_grep_invalid_pattern_returns_invalid_pattern_code(mock_session, client):
    from daiv_sandbox.sessions import GrepPatternError

    mock_session.grep.side_effect = GrepPatternError("invalid regular expression: 'foo('")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/tmp", "pattern": "foo("}
    )
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["matches"] == []
    assert body["error"]["code"] == "invalid_pattern"


def test_fs_grep_unexpected_value_error_maps_to_exec_failed(mock_session, client):
    """A non-pattern ValueError must NOT be relabelled invalid_pattern — it maps to exec_failed."""
    mock_session.grep.side_effect = ValueError("some unrelated failure")
    resp = client.post(f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/tmp", "pattern": "x"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["matches"] == []
    assert body["error"]["code"] == "exec_failed"


def test_fs_grep_exactly_at_cap_is_not_truncated(mock_session, client):
    from daiv_sandbox.main import _GREP_MATCH_CAP

    mock_session.grep.return_value = [(f"/workspace/tmp/f{i}.py", 1, "x") for i in range(_GREP_MATCH_CAP)]
    resp = client.post(f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/tmp", "pattern": "x"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert len(body["matches"]) == _GREP_MATCH_CAP
    assert body["truncated"] is False


def test_fs_grep_caps_matches_and_sets_truncated(mock_session, client):
    from daiv_sandbox.main import _GREP_MATCH_CAP

    mock_session.grep.return_value = [(f"/workspace/tmp/f{i}.py", 1, "x") for i in range(_GREP_MATCH_CAP + 5)]
    resp = client.post(f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/tmp", "pattern": "x"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert len(body["matches"]) == _GREP_MATCH_CAP
    assert body["truncated"] is True


def test_fs_grep_under_cap_is_not_truncated(mock_session, client):
    mock_session.grep.return_value = [("/workspace/tmp/a.py", 1, "x")]
    resp = client.post(f"/session/{mock_session.session_id}/fs/grep", json={"path": "/workspace/tmp", "pattern": "x"})
    body = resp.json()
    assert body["truncated"] is False
    assert len(body["matches"]) == 1


def test_fs_glob_unbalanced_bracket_is_literal(mock_session, client):
    """An unbalanced '[' is treated as a literal (shell-like), not rejected as a 400.

    glob.translate never raises on malformed bracket classes, so the pattern compiles and matches a
    file literally named '[' rather than producing an error.
    """
    from daiv_sandbox.sessions import DirEntry

    mock_session.find_paths.return_value = [DirEntry("/workspace/tmp/[", False), DirEntry("/workspace/tmp/a.py", False)]
    resp = client.post(f"/session/{mock_session.session_id}/fs/glob", json={"path": "/workspace/tmp", "pattern": "["})
    assert resp.status_code == 200, resp.text
    assert [e["path"] for e in resp.json()["matches"]] == ["/workspace/tmp/["]


def test_fs_glob_filters_by_pattern(mock_session, client):
    from daiv_sandbox.sessions import DirEntry

    mock_session.find_paths.return_value = [
        DirEntry("/workspace/tmp/a.py", False),
        DirEntry("/workspace/tmp/b.txt", False),
        DirEntry("/workspace/tmp/sub", True),
    ]
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/glob", json={"path": "/workspace/tmp", "pattern": "*.py"}
    )
    assert resp.status_code == 200, resp.text
    assert [e["path"] for e in resp.json()["matches"]] == ["/workspace/tmp/a.py"]


@pytest.mark.parametrize(
    ("pattern", "expected"),
    [
        ("[ab].py", ["/workspace/tmp/a.py", "/workspace/tmp/b.py"]),  # class membership
        ("[!a]*.py", ["/workspace/tmp/b.py", "/workspace/tmp/c.py"]),  # negated class
    ],
)
def test_fs_glob_char_classes(mock_session, client, pattern, expected):
    """Bracket classes work end-to-end through glob.translate: `[abc]` membership and `[!x]` negation.

    Guards the semantics that changed when `_glob_to_regex` moved off the hand-rolled engine, so a
    future swap back to e.g. fnmatch can't silently alter char-class matching.
    """
    from daiv_sandbox.sessions import DirEntry

    mock_session.find_paths.return_value = [
        DirEntry("/workspace/tmp/a.py", False),
        DirEntry("/workspace/tmp/b.py", False),
        DirEntry("/workspace/tmp/c.py", False),
    ]
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/glob", json={"path": "/workspace/tmp", "pattern": pattern}
    )
    assert resp.status_code == 200, resp.text
    assert sorted(e["path"] for e in resp.json()["matches"]) == sorted(expected)


def test_fs_glob_surfaces_find_error(mock_session, client):
    mock_session.find_paths.side_effect = RuntimeError("find failed")
    resp = client.post(f"/session/{mock_session.session_id}/fs/glob", json={"path": "/workspace/tmp/x", "pattern": "*"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "exec_failed"


def test_fs_glob_missing_directory_returns_empty(mock_session, client):
    """A missing base directory is now surfaced as not_found."""
    mock_session.find_paths.side_effect = FileNotFoundError("/workspace/repo/.cursor/skills")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/glob",
        json={"path": "/workspace/repo/.cursor/skills", "pattern": "**/*"},
    )
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["matches"] == []
    assert body["error"]["code"] == "not_found"


def test_fs_glob_results_are_sorted(mock_session, client):
    """Glob matches are returned sorted by path (deterministic, matching deepagents' sorted glob),
    regardless of the order find_paths enumerated them."""
    from daiv_sandbox.sessions import DirEntry

    mock_session.find_paths.return_value = [
        DirEntry("/workspace/tmp/c.py", False),
        DirEntry("/workspace/tmp/a.py", False),
        DirEntry("/workspace/tmp/b.py", False),
    ]
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/glob", json={"path": "/workspace/tmp", "pattern": "*.py"}
    )
    assert resp.status_code == 200, resp.text
    assert [e["path"] for e in resp.json()["matches"]] == [
        "/workspace/tmp/a.py",
        "/workspace/tmp/b.py",
        "/workspace/tmp/c.py",
    ]


def test_fs_read_missing_file(mock_session, client):
    mock_session.read_file_bytes.side_effect = FileNotFoundError("/workspace/tmp/x")
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/x"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "not_found"


def test_fs_read_empty_file(mock_session, client):
    mock_session.read_file_bytes.return_value = b""
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/e.txt"})
    body = resp.json()
    assert body["encoding"] == "utf-8"
    assert "empty" in body["content"].lower()
    # The sentinel is not file content, so it carries no window.
    assert (body["total_lines"], body["end_line"], body["truncated"]) == (None, None, False)


def test_fs_read_binary_falls_back_to_base64(mock_session, client):
    mock_session.read_file_bytes.return_value = b"\xff\xfe\x00"
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/b.bin"})
    body = resp.json()
    assert body["encoding"] == "base64"
    assert base64.b64decode(body["content"]) == b"\xff\xfe\x00"
    # Base64 reads return the whole file and have no line semantics.
    assert (body["total_lines"], body["end_line"], body["truncated"]) == (None, None, False)


def test_fs_read_offset_beyond_eof(mock_session, client):
    mock_session.read_file_bytes.return_value = b"one\ntwo\n"
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/a.txt", "offset": 50, "limit": 10}
    )
    body = resp.json()
    assert body["error"]["code"] == "invalid_offset"
    assert "offset" in body["error"]["message"].lower()
    assert (body["total_lines"], body["end_line"], body["truncated"]) == (None, None, False)


def test_fs_read_text_truncated_at_cap(mock_session, client):
    """A text page larger than the byte-cap is truncated to the cap and ends with the marker."""
    from daiv_sandbox.main import READ_MAX_OUTPUT_BYTES

    mock_session.read_file_bytes.return_value = b"a" * (READ_MAX_OUTPUT_BYTES + 100_000)
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/big.txt"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["encoding"] == "utf-8"
    assert "[Output truncated" in body["content"]
    assert len(body["content"].encode("utf-8")) <= READ_MAX_OUTPUT_BYTES


def test_fs_read_text_under_cap_has_no_marker(mock_session, client):
    """A small text page is returned verbatim with no truncation marker."""
    mock_session.read_file_bytes.return_value = b"hello\nworld\n"
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/a.txt"})
    body = resp.json()
    assert body["encoding"] == "utf-8"
    assert body["content"] == "hello\nworld"
    assert "Output truncated" not in body["content"]


def test_fs_read_binary_over_cap_is_error(mock_session, client):
    """A binary file larger than the cap returns an error rather than an unbounded base64 blob."""
    from daiv_sandbox.main import READ_MAX_OUTPUT_BYTES

    mock_session.read_file_bytes.return_value = b"\xff" * (READ_MAX_OUTPUT_BYTES + 1)
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/big.bin"})
    body = resp.json()
    assert body["content"] is None
    assert body["error"]["code"] == "too_large"
    assert "exceeds maximum preview size" in body["error"]["message"]


def test_fs_read_text_truncated_on_multibyte_boundary(mock_session, client):
    """A page of multi-byte chars forces the cap slice to land mid-character; decode(errors='ignore')
    must drop the partial char rather than raise, and the result stays within the cap with the marker.
    Guards the errors='ignore' branch that an all-ASCII payload never exercises."""
    from daiv_sandbox.main import READ_MAX_OUTPUT_BYTES

    # "€" is 3 bytes in UTF-8, so the byte slice almost never aligns to a character boundary.
    mock_session.read_file_bytes.return_value = ("€" * READ_MAX_OUTPUT_BYTES).encode("utf-8")
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/big.txt"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["encoding"] == "utf-8"
    assert "[Output truncated" in body["content"]
    assert len(body["content"].encode("utf-8")) <= READ_MAX_OUTPUT_BYTES


def test_fs_read_text_exactly_at_cap_not_truncated(mock_session, client):
    """A text page whose byte length equals the cap is returned verbatim — the boundary is strictly
    greater-than, so an off-by-one flip to >= would be caught here."""
    from daiv_sandbox.main import READ_MAX_OUTPUT_BYTES

    mock_session.read_file_bytes.return_value = b"a" * READ_MAX_OUTPUT_BYTES
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/exact.txt"})
    body = resp.json()
    assert body["encoding"] == "utf-8"
    assert "Output truncated" not in body["content"]
    assert len(body["content"].encode("utf-8")) == READ_MAX_OUTPUT_BYTES


def test_fs_read_binary_exactly_at_cap_is_base64(mock_session, client):
    """A binary file of exactly the cap size is still returned as base64 — only strictly larger errors."""
    from daiv_sandbox.main import READ_MAX_OUTPUT_BYTES

    raw = b"\xff" * READ_MAX_OUTPUT_BYTES
    mock_session.read_file_bytes.return_value = raw
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/exact.bin"})
    body = resp.json()
    assert body["encoding"] == "base64"
    assert base64.b64decode(body["content"]) == raw
    assert body["error"] is None


@pytest.mark.parametrize(
    ("offset", "limit", "expected_content", "expected_end_line"),
    [
        (2, 3, "line 3\nline 4\nline 5", 5),  # a window in the middle of the file
        (7, 5, "line 8\nline 9\nline 10", 10),  # a window running into EOF: end_line == total_lines
    ],
)
def test_fs_read_reports_line_window(mock_session, client, offset, limit, expected_content, expected_end_line):
    """A text page reports the file's total line count and the last line it returned; at EOF
    end_line == total_lines, so the client can tell there is nothing left instead of inferring it."""
    mock_session.read_file_bytes.return_value = "\n".join(f"line {i}" for i in range(1, 11)).encode("utf-8")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/read",
        json={"path": "/workspace/tmp/a.txt", "offset": offset, "limit": limit},
    )
    body = resp.json()
    assert body["content"] == expected_content
    assert body["total_lines"] == 10
    assert body["end_line"] == expected_end_line
    assert body["truncated"] is False


def test_fs_read_byte_capped_page_reports_last_complete_line(mock_session, client):
    """A byte-capped page reports only the lines it returned *complete*: the cut lands mid-line, so the
    trailing fragment is excluded from end_line and a resume from there cannot skip source lines."""
    from daiv_sandbox.main import READ_TRUNCATION_MARKER

    lines = [f"{i:04d}" + "x" * 5996 for i in range(400)]
    mock_session.read_file_bytes.return_value = "\n".join(lines).encode("utf-8")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/read",
        json={"path": "/workspace/tmp/big.txt", "offset": 0, "limit": 100},
    )
    body = resp.json()
    assert body["truncated"] is True
    assert body["total_lines"] == 400
    end_line = body["end_line"]
    assert 0 < end_line < 100, "the cap must cut the 100-line page short of its last line"

    cut = body["content"].removesuffix(READ_TRUNCATION_MARKER)
    assert cut != body["content"], "the truncation marker must still be appended"
    assert cut.startswith("\n".join(lines[:end_line])), "every line up to end_line must be returned whole"
    assert len(cut) > len("\n".join(lines[:end_line])), "the partial line past end_line must not be counted"


def test_fs_read_byte_capped_single_line_reports_zero_complete_lines(mock_session, client):
    """A single line longer than the cap yields no complete line, so end_line equals the request offset —
    an empty window the client is expected to drop, falling back to the truncation marker."""
    from daiv_sandbox.main import READ_MAX_OUTPUT_BYTES

    mock_session.read_file_bytes.return_value = b"a" * (READ_MAX_OUTPUT_BYTES + 100_000)
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/huge.txt"})
    body = resp.json()
    assert body["truncated"] is True
    assert body["total_lines"] == 1
    assert body["end_line"] == 0


def test_fs_edit_string_not_found(mock_session, client):
    """edit_file raises ValueError('string_not_found') when `old` isn't present; it must map to the
    STRING_NOT_FOUND code (not MULTIPLE_OCCURRENCES, whose message starts with 'String appears')."""
    mock_session.edit_file.side_effect = ValueError("string_not_found")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/edit",
        json={"path": "/workspace/tmp/a.txt", "old": "x", "new": "y", "replace_all": False},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "string_not_found"


def test_fs_edit_directory_returns_is_a_directory(mock_session, client):
    """Editing a directory path surfaces is_a_directory (inherited from read_file_bytes)."""
    mock_session.edit_file.side_effect = IsADirectoryError("/workspace/repo/src")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/edit",
        json={"path": "/workspace/repo/src", "old": "x", "new": "y", "replace_all": False},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "is_a_directory"


def test_fs_edit_missing_file_returns_not_found(mock_session, client):
    """Editing a missing file surfaces not_found (normalized from the old 'file_not_found' string)."""
    mock_session.edit_file.side_effect = FileNotFoundError("/workspace/tmp/nope")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/edit",
        json={"path": "/workspace/tmp/nope", "old": "x", "new": "y", "replace_all": False},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "not_found"


def test_fs_edit_multiple_occurrences(mock_session, client):
    mock_session.edit_file.side_effect = ValueError("String appears multiple times")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/edit",
        json={"path": "/workspace/tmp/a.txt", "old": "x", "new": "y", "replace_all": False},
    )
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"]["code"] == "multiple_occurrences"


def test_fs_edit_not_a_text_file(mock_session, client):
    mock_session.edit_file.side_effect = UnicodeDecodeError("utf-8", b"\xff", 0, 1, "invalid start byte")
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/edit", json={"path": "/workspace/tmp/a.txt", "old": "x", "new": "y"}
    )
    assert resp.json()["error"]["code"] == "not_a_text_file"


def test_fs_edit_success_returns_count(mock_session, client):
    mock_session.edit_file.return_value = 2
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/edit",
        json={"path": "/workspace/tmp/a.txt", "old": "x", "new": "y", "replace_all": True},
    )
    assert resp.json()["occurrences"] == 2


def test_fs_delete_success(mock_session, client):
    mock_session.delete_file.return_value = True
    resp = client.post(f"/session/{mock_session.session_id}/fs/delete", json={"path": "/workspace/tmp/a.txt"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["ok"] is True
    assert body["error"] is None
    assert body["removed"] is True
    mock_session.delete_file.assert_called_once()


def test_fs_delete_rejects_outside_workspace(mock_session, client):
    """A path outside /workspace is rejected (ok=False) and never reaches the destructive rm."""
    resp = client.post(f"/session/{mock_session.session_id}/fs/delete", json={"path": "/etc/evil"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["ok"] is False
    mock_session.delete_file.assert_not_called()


def test_fs_delete_rejects_bare_workspace_root(mock_session, client):
    """The bare /workspace root cannot be deleted (file ops forbid the bare root)."""
    resp = client.post(f"/session/{mock_session.session_id}/fs/delete", json={"path": "/workspace"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["ok"] is False
    mock_session.delete_file.assert_not_called()


def test_fs_delete_surfaces_runtime_error(mock_session, client):
    """A genuine rm failure (e.g. target is a directory) is surfaced as ok=False with an error."""
    mock_session.delete_file.side_effect = RuntimeError("rm failed: is a directory")
    resp = client.post(f"/session/{mock_session.session_id}/fs/delete", json={"path": "/workspace/tmp/d"})
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["ok"] is False
    assert body["error"]["code"] == "exec_failed"


def test_fs_endpoints_404_when_container_missing(mock_session, client):
    mock_session.container = None
    resp = client.post(f"/session/{mock_session.session_id}/fs/read", json={"path": "/workspace/tmp/a.txt"})
    assert resp.status_code == 404, resp.text


def test_glob_to_regex_table():
    from daiv_sandbox.main import _glob_to_regex

    cases = [
        ("*.py", "a.py", True),
        ("*.py", "a.txt", False),
        ("*.py", "sub/a.py", False),  # * does not cross '/'
        ("**/*.py", "x/y/a.py", True),
        ("**/*.py", "a.py", True),
        ("a?c", "abc", True),
        ("a?c", "ac", False),
        ("[!x]file", "yfile", True),
        ("[!x]file", "xfile", False),
    ]
    for pat, s, expected in cases:
        assert bool(_glob_to_regex(pat).match(s)) is expected, (pat, s)


def test_start_session_builds_triad_when_egress_enabled(client, monkeypatch, tmp_path):
    from daiv_sandbox.config import settings

    cert = tmp_path / "ca.crt"
    cert.write_text("CERT")
    key = tmp_path / "ca.key"
    key.write_text("KEY")
    monkeypatch.setattr(settings, "EGRESS_CA_CERT_FILE", str(cert))
    monkeypatch.setattr(settings, "EGRESS_CA_KEY_FILE", str(key))

    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cmd = Mock(session_id="sbx-id")
        mock_session_class.start.return_value = cmd
        mgr = mock_mgr_class.return_value
        mgr.proxy_internal_ip.return_value = "10.7.0.2"

        resp = client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 200, resp.text
        mgr.create_network.assert_called_once()
        mgr.start_proxy.assert_called_once()
        # sandbox started on the internal network with the egress token label + proxy env
        start_kwargs = mock_session_class.start.call_args.kwargs
        assert start_kwargs["network"] == mgr.create_network.return_value
        assert "daiv.sandbox.egress" in start_kwargs["labels"]
        assert start_kwargs["environment"]["HTTPS_PROXY"] == "http://10.7.0.2:8080"
        cmd.install_ca_cert.assert_called_once()
        mgr.provision.assert_called_once()


def test_start_session_egress_keeps_caller_environment(client, monkeypatch, tmp_path):
    """Caller-supplied environment must survive an egress-enabled start: the proxy/CA vars are layered
    on top (and win on collision), but the caller's own variables are never dropped. Egress augments the
    environment, it does not replace it."""
    cert = tmp_path / "ca.crt"
    cert.write_text("CERT")
    key = tmp_path / "ca.key"
    key.write_text("KEY")
    monkeypatch.setattr(settings, "EGRESS_CA_CERT_FILE", str(cert))
    monkeypatch.setattr(settings, "EGRESS_CA_KEY_FILE", str(key))

    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        mock_session_class.start.return_value = Mock(session_id="sbx-id")
        mock_mgr_class.return_value.proxy_internal_ip.return_value = "10.7.0.2"

        resp = client.post(
            "/session/",
            json={
                "base_image": "python:3.12",
                "egress": _EGRESS_PAYLOAD,
                # Includes a benign var (kept) and a proxy var (must be overridden by the real proxy).
                "environment": {"FOO": "bar", "HTTPS_PROXY": "http://caller-would-bypass"},
            },
        )

        assert resp.status_code == 200, resp.text
        env = mock_session_class.start.call_args.kwargs["environment"]
        assert env["FOO"] == "bar"  # caller var preserved alongside egress
        assert env["HTTPS_PROXY"] == "http://10.7.0.2:8080"  # proxy wins on collision


def test_start_session_egress_500_when_ca_file_unreadable(client, monkeypatch, tmp_path):
    """If the configured CA files exist as settings but cannot be read (e.g. missing on disk), the
    endpoint returns 500 with a distinct 'could not be read' message (NOT 'not configured', which would
    misdirect an operator who set both env vars) and no Docker resources are created."""
    monkeypatch.setattr(settings, "EGRESS_CA_CERT_FILE", str(tmp_path / "missing.crt"))
    monkeypatch.setattr(settings, "EGRESS_CA_KEY_FILE", str(tmp_path / "missing.key"))

    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        mock_session_class.start.return_value = Mock(session_id="id")

        resp = client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 500, resp.text
        assert "could not be read" in resp.json()["detail"]
        # No Docker resources must have been created.
        mock_mgr_class.return_value.create_network.assert_not_called()
        mock_session_class.start.assert_not_called()


def _egress_ca_settings(monkeypatch, tmp_path):
    cert = tmp_path / "ca.crt"
    cert.write_text("CERT")
    key = tmp_path / "ca.key"
    key.write_text("KEY")
    monkeypatch.setattr(settings, "EGRESS_CA_CERT_FILE", str(cert))
    monkeypatch.setattr(settings, "EGRESS_CA_KEY_FILE", str(key))


@contextmanager
def _egress_start_harness(monkeypatch, tmp_path):
    """Shared harness for egress-enabled start_session error-path tests: CA configured, server errors
    surfaced as responses (not raised), SandboxDockerSession + EgressProxyManager patched, and the proxy
    IP resolvable by default. Yields ``(test_client, mock_session_class, mgr)``."""
    _egress_ca_settings(monkeypatch, tmp_path)
    with (
        patch("daiv_sandbox.main.start_reaper", return_value=None),
        TestClient(
            app,
            headers={"X-API-Key": settings.API_KEY.get_secret_value()},
            root_path=settings.API_V1_STR,
            raise_server_exceptions=False,
        ) as test_client,
        patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        mgr = mock_mgr_class.return_value
        mgr.proxy_internal_ip.return_value = "10.7.0.2"
        yield test_client, mock_session_class, mgr


def test_start_session_egress_tears_down_on_triad_failure(monkeypatch, tmp_path):
    """If any triad step (create_network, start_proxy, proxy_internal_ip) raises, teardown is called and
    the request fails with 503 — a triad that failed to come up is a retryable infra fault, not a 500."""
    with _egress_start_harness(monkeypatch, tmp_path) as (test_client, mock_session_class, mgr):
        mock_session_class.start.return_value = Mock(session_id="id")
        # Simulate a failure in start_proxy (after create_network succeeds).
        mgr.start_proxy.side_effect = RuntimeError("proxy container failed to start")

        resp = test_client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 503, resp.text
        mgr.teardown.assert_called_once()  # clean up whatever was partially created


def test_start_session_egress_tears_down_when_sandbox_start_fails(monkeypatch, tmp_path):
    """If the sandbox container start fails AFTER the triad is built (e.g. a bad base_image -> image
    pull error), the triad (network + sidecar) must still be torn down. Nothing else reclaims it: the
    reaper only removes a triad via its surviving cmd-executor container, which never came up here."""
    with _egress_start_harness(monkeypatch, tmp_path) as (test_client, mock_session_class, mgr):
        # The triad builds successfully; the sandbox start then fails (e.g. image pull error).
        mock_session_class.start.side_effect = RuntimeError("image pull failed")

        resp = test_client.post("/session/", json={"base_image": "nope:latest", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 500, resp.text
        mgr.teardown.assert_called_once()


def test_start_session_egress_tears_down_when_session_id_missing(monkeypatch, tmp_path):
    """A started sandbox with no session id is a failure too; the triad must not leak."""
    with _egress_start_harness(monkeypatch, tmp_path) as (test_client, mock_session_class, mgr):
        started = Mock(session_id=None)
        mock_session_class.start.return_value = started

        resp = test_client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 500, resp.text
        mgr.teardown.assert_called_once()
        started.remove_container.assert_not_called()  # no session id -> nothing to remove


def test_start_session_egress_tears_down_and_removes_sandbox_when_ca_install_fails(monkeypatch, tmp_path):
    """A sandbox that booted but failed CA install is network-attached yet does NOT trust the MITM proxy.
    Start must remove that sandbox AND tear the triad down, returning 500 — never leave it running."""
    with _egress_start_harness(monkeypatch, tmp_path) as (test_client, mock_session_class, mgr):
        cmd = Mock(session_id="sbx-id")
        cmd.install_ca_cert.side_effect = RuntimeError("update-ca-certificates failed")
        mock_session_class.start.return_value = cmd

        resp = test_client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 500, resp.text
        assert "CA" in resp.json()["detail"]
        cmd.remove_container.assert_called_once()
        mgr.teardown.assert_called_once()


def test_start_session_egress_tears_down_even_if_remove_container_faults(monkeypatch, tmp_path):
    """If cleanup's remove_container itself faults (it only swallows NotFound), the triad teardown must
    still run — otherwise the network + sidecar leak with nothing to reclaim them promptly."""
    with _egress_start_harness(monkeypatch, tmp_path) as (test_client, mock_session_class, mgr):
        cmd = Mock(session_id="sbx-id")
        cmd.install_ca_cert.side_effect = RuntimeError("update-ca-certificates failed")
        cmd.remove_container.side_effect = APIError("daemon busy")  # cleanup itself faults
        mock_session_class.start.return_value = cmd

        resp = test_client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 500, resp.text
        mgr.teardown.assert_called_once()  # teardown ran despite remove_container raising


def test_start_session_provisions_policy_at_create(client, monkeypatch, tmp_path):
    """An egress block on /session/ writes the policy to the sidecar during create (no separate call)."""
    _egress_ca_settings(monkeypatch, tmp_path)
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        mgr = mock_mgr_class.return_value
        mgr.create_network.return_value = "daiv-egress-tok"
        mgr.proxy_internal_ip.return_value = "172.20.0.2"
        cls.start.return_value = Mock(session_id="sess123")
        resp = client.post(
            "/session/",
            json={
                "base_image": "python:3.12",
                "egress": {"policy": {"default": "deny", "rules": [{"host": "github.com"}]}},
            },
        )
        assert resp.status_code == 200, resp.text
        mgr.provision.assert_called_once()
        token_arg, config_arg = mgr.provision.call_args.args
        assert b'"github.com"' in config_arg  # the policy JSON reached the sidecar


def test_start_session_provisions_policy_with_secret_at_create(client, monkeypatch, tmp_path):
    """Secrets in the egress block must be unwrapped to their PLAINTEXT values in the bytes sent to the
    sidecar — the redaction mask must NOT appear. This is the canonical test for to_sidecar_config()
    secret serialisation at create time."""
    _egress_ca_settings(monkeypatch, tmp_path)
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        mgr = mock_mgr_class.return_value
        mgr.proxy_internal_ip.return_value = "172.20.0.2"
        cls.start.return_value = Mock(session_id="sess123")
        resp = client.post(
            "/session/",
            json={
                "base_image": "python:3.12",
                "egress": {
                    "policy": {"default": "deny", "rules": [{"host": "github.com", "inject": "gh"}]},
                    "secrets": {"gh": {"header": "Authorization", "value": "Bearer t"}},
                },
            },
        )
        assert resp.status_code == 200, resp.text
        mgr.provision.assert_called_once()
        _token_arg, config_arg = mgr.provision.call_args.args
        assert b"Bearer t" in config_arg  # the resolved secret value reaches the sidecar config
        assert b"**********" not in config_arg  # the redaction mask must NOT be present


def test_start_session_egress_tears_down_when_provision_fails(monkeypatch, tmp_path):
    """If mgr.provision raises after the sandbox is up and CA is installed, the sandbox must be removed
    and the triad torn down — returning 500. A half-provisioned sidecar must never be left running."""
    with _egress_start_harness(monkeypatch, tmp_path) as (test_client, mock_session_class, mgr):
        cmd = Mock(session_id="sbx-id")
        mock_session_class.start.return_value = cmd
        mgr.provision.side_effect = RuntimeError("sidecar rejected policy")

        resp = test_client.post("/session/", json={"base_image": "python:3.12", "egress": _EGRESS_PAYLOAD})

        assert resp.status_code == 500, resp.text
        cmd.remove_container.assert_called_once()
        mgr.teardown.assert_called_once()


def test_start_session_422_when_egress_permits_nothing(client, monkeypatch, tmp_path):
    """A deny-default egress block with no rules is rejected at the boundary (422); no container, and
    crucially no triad resources either. Patching EgressProxyManager and asserting create_network was
    never called pins that the rejection stays at the request boundary (Pydantic), so a future refactor
    that moved the check into the handler body — after triad bring-up — would leak a network + sidecar
    and fail this test rather than pass silently."""
    _egress_ca_settings(monkeypatch, tmp_path)
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        resp = client.post(
            "/session/", json={"base_image": "python:3.12", "egress": {"policy": {"default": "deny", "rules": []}}}
        )
        assert resp.status_code == 422, resp.text
        cls.start.assert_not_called()
        mock_mgr_class.return_value.create_network.assert_not_called()


def test_configure_egress_endpoint_post_is_gone(client):
    """POST to the egress path is not a registered method — only PUT is allowed.
    Adding PUT /session/{id}/egress/ causes FastAPI to return 405 (not 404) on POST."""
    resp = client.post("/session/anything/egress/", json={"policy": {"default": "allow"}})
    assert resp.status_code == 405, resp.text


def test_fs_glob_forwards_default_plus_request_excludes(mock_session, client, monkeypatch):
    from daiv_sandbox import main
    from daiv_sandbox.sessions import DirEntry

    monkeypatch.setattr(main.settings, "FS_PRUNE_DIRS", [".git", "__pycache__"])
    mock_session.find_paths.return_value = [DirEntry("/workspace/tmp/a.py", False)]
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/glob",
        json={"path": "/workspace/tmp", "pattern": "*.py", "exclude": ["node_modules"]},
    )
    assert resp.status_code == 200, resp.text
    # excludes is index 1 of find_paths(path, excludes); accept a kwarg form too for refactor safety.
    call = mock_session.find_paths.call_args
    passed = call.args[1] if len(call.args) > 1 else call.kwargs["excludes"]
    assert tuple(passed) == (".git", "__pycache__", "node_modules")


def test_fs_grep_forwards_default_plus_request_excludes(mock_session, client, monkeypatch):
    from daiv_sandbox import main

    monkeypatch.setattr(main.settings, "FS_PRUNE_DIRS", [".git"])
    mock_session.grep.return_value = []
    resp = client.post(
        f"/session/{mock_session.session_id}/fs/grep",
        json={"path": "/workspace/tmp", "pattern": "x", "exclude": ["vendor"]},
    )
    assert resp.status_code == 200, resp.text
    # excludes is index 3 of grep(pattern, path, glob, excludes); accept a kwarg form too for refactor safety.
    call = mock_session.grep.call_args
    passed = call.args[3] if len(call.args) > 3 else call.kwargs["excludes"]
    assert tuple(passed) == (".git", "vendor")


def test_update_egress_refreshes_running_session(client):
    """PUT rewrites the sidecar policy via the manager, keyed on the session's egress token."""
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cmd = cls.return_value
        cmd.session_id = "sbx"
        cmd.client.containers.get.return_value = Mock(labels={"daiv.sandbox.egress": "tok123"})

        resp = client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD)

        assert resp.status_code == 204
        mock_mgr_class.return_value.provision.assert_called_once()
        assert mock_mgr_class.return_value.provision.call_args.args[0] == "tok123"
        assert b"github.com" in mock_mgr_class.return_value.provision.call_args.args[1]


def test_update_egress_records_session_activity(client, monkeypatch):
    """A credential refresh means the caller is still driving the session, and this endpoint bypasses
    _workspace_executor — so without its own touch the session drifts toward the idle sweep."""
    activity = _RecordingActivity()
    monkeypatch.setattr(app.state, "session_activity", activity)

    with patch("daiv_sandbox.main.SandboxDockerSession") as cls, patch("daiv_sandbox.main.EgressProxyManager"):
        cls.return_value.client.containers.get.return_value = Mock(labels={"daiv.sandbox.egress": "tok123"})
        assert client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD).status_code == 204

    assert activity.touched == ["sbx"]


def test_update_egress_404_when_session_missing(client):
    with patch("daiv_sandbox.main.SandboxDockerSession") as cls:
        cls.return_value.client.containers.get.side_effect = NotFound("gone")
        resp = client.put("/session/missing/egress/", json=_EGRESS_PAYLOAD)
        assert resp.status_code == 404


def test_update_egress_409_when_session_has_no_egress(client):
    with patch("daiv_sandbox.main.SandboxDockerSession") as cls:
        cls.return_value.client.containers.get.return_value = Mock(labels={})  # no egress label
        resp = client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD)
        assert resp.status_code == 409


def test_update_egress_422_on_invalid_policy(client):
    # deny-default with no rules "permits nothing" → rejected by EgressConfigRequest validation.
    resp = client.put("/session/sbx/egress/", json={"policy": {"default": "deny", "rules": []}})
    assert resp.status_code == 422


def test_update_egress_missing_api_key(client):
    client.headers = {}
    resp = client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD)
    assert resp.status_code == 403


def test_update_egress_503_when_proxy_cannot_be_readied(client):
    """provision warm-restarts a stopped sidecar; if it cannot ready the proxy (restart fault) or the
    proxy stops mid-write, it raises SessionUnavailableError, which surfaces as a retryable 503 rather
    than an opaque 500."""
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cls.return_value.client.containers.get.return_value = Mock(labels={"daiv.sandbox.egress": "tok123"})
        mock_mgr_class.return_value.provision.side_effect = SessionUnavailableError("tok123", "refreshed")

        resp = client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD)

        assert resp.status_code == 503


def test_update_egress_500_on_unexpected_provision_error(client):
    """A genuine provision fault (e.g. a non-zero mv) is an internal error, not a retryable 503."""
    with (
        patch("daiv_sandbox.main.SandboxDockerSession") as cls,
        patch("daiv_sandbox.main.EgressProxyManager") as mock_mgr_class,
    ):
        cls.return_value.client.containers.get.return_value = Mock(labels={"daiv.sandbox.egress": "tok123"})
        mock_mgr_class.return_value.provision.side_effect = RuntimeError("egress: failed to install config")

        resp = client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD)

        assert resp.status_code == 500


def test_update_egress_returns_conflict_when_session_is_locked(client, monkeypatch):
    monkeypatch.setattr(app.state, "session_lock_manager", BusySessionLockManager())

    resp = client.put("/session/sbx/egress/", json=_EGRESS_PAYLOAD)

    assert resp.status_code == 409
    assert resp.json() == {"detail": "Session is busy"}


class _RecordingActivity:
    """Records activity calls so the reaper-facing wiring can be asserted from the endpoints."""

    enabled = True

    def __init__(self):
        self.touched: list[str] = []
        self.forgotten: list[str] = []

    async def touch(self, session_id):
        self.touched.append(session_id)

    async def last_seen(self, session_id):
        return None

    async def forget(self, session_id):
        self.forgotten.append(session_id)


def test_workspace_op_records_session_activity(client, monkeypatch):
    """Every workspace op must refresh the activity record on entry AND on exit, otherwise the reaper's
    idle sweep would eventually remove a session that is actively in use.

    The exit touch is what makes an operation longer than the idle window safe: an entry-only stamp is
    already older than the window the moment the lock is released (COMMAND_TIMEOUT is unbounded by
    default), so the next sweep would reap a session whose command had just succeeded."""
    activity = _RecordingActivity()
    monkeypatch.setattr(app.state, "session_activity", activity)

    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_session_class.return_value.container = Mock()
        assert client.get("/session/live-id/").status_code == 204

    assert activity.touched == ["live-id", "live-id"]


def test_failed_workspace_op_still_records_activity(client, monkeypatch):
    """The exit touch lives in a finally: a session whose command raised is still in use, and must not
    be left with a stale record for the reaper to act on."""
    activity = _RecordingActivity()
    monkeypatch.setattr(app.state, "session_activity", activity)

    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd = Mock()
        mock_cmd.container = Mock()
        mock_cmd.write_file.side_effect = OSError("docker transport fault")
        mock_session_class.return_value = mock_cmd

        with pytest.raises(OSError, match="docker transport fault"):
            client.post(
                "/session/live-id/fs/write",
                json={"path": "/workspace/tmp/a.txt", "content": base64.b64encode(b"x").decode(), "mode": 0o644},
            )

    assert activity.touched == ["live-id", "live-id"]


def test_missing_session_does_not_record_activity(client, monkeypatch):
    """A 404 must not create a record for a session that does not exist."""
    activity = _RecordingActivity()
    monkeypatch.setattr(app.state, "session_activity", activity)

    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_session_class.return_value.container = None
        assert client.get("/session/missing-id/").status_code == 404

    assert activity.touched == []


def test_close_session_clears_activity_record(client, monkeypatch):
    activity = _RecordingActivity()
    monkeypatch.setattr(app.state, "session_activity", activity)

    with patch("daiv_sandbox.main.SandboxDockerSession") as mock_session_class:
        mock_cmd_executor = Mock()
        mock_cmd_executor.session_id = "cmd-executor-id"
        mock_cmd_executor.client.containers.get.return_value = Mock(labels={})
        mock_session_class.return_value = mock_cmd_executor

        assert client.delete("/session/cmd-executor-id/").status_code == 204

    assert activity.forgotten == ["cmd-executor-id"]


# --- browser ------------------------------------------------------------------------------------------

_BROWSER_REQUEST = json.dumps({"memory_bytes": 1 << 30, "cpus": 1.0, "extension_sha256": "a" * 64})
_BROWSER_STARTED = BrowserStartResponse(
    started=True, profile="empty", restored_urls=[], devtools_port=39222, browser_ws_path="/devtools/browser/x"
)


@pytest.fixture
def browser_available():
    app.state.browser_available = True
    yield
    app.state.browser_available = False


@pytest.mark.parametrize("available", [False, True])
def test_capabilities_report_the_browser_without_a_key(client, available):
    app.state.browser_available = available
    client.headers = {}
    try:
        response = client.get("/-/capabilities/")
    finally:
        app.state.browser_available = False
    assert response.status_code == 200
    assert response.json() == {"browser": available}


def test_start_browser_passes_the_request_and_extension_to_the_manager(
    mock_session, client, browser_manager, browser_available
):
    browser_manager.start.return_value = _BROWSER_STARTED

    response = client.post(
        f"/session/{mock_session.session_id}/browser/",
        data={"request": _BROWSER_REQUEST},
        files={"extension_archive": ("extension.zip", b"PK-zip", "application/zip")},
    )

    assert response.status_code == 200, response.text
    assert response.json() == _BROWSER_STARTED.model_dump()
    container, request, archive = browser_manager.start.await_args.args
    assert container is mock_session.container
    assert request == BrowserStartRequest.model_validate_json(_BROWSER_REQUEST)
    assert archive == b"PK-zip"


def test_start_browser_refuses_an_oversized_archive_before_reading_it(
    mock_session, client, browser_manager, browser_available, monkeypatch
):
    monkeypatch.setattr("daiv_sandbox.main.MAX_EXTENSION_BYTES", 4)

    response = client.post(
        f"/session/{mock_session.session_id}/browser/",
        data={"request": _BROWSER_REQUEST},
        files={"extension_archive": ("extension.zip", b"PK-zip", "application/zip")},
    )

    assert response.status_code == 422
    assert response.json()["detail"] == "extension archive is too large"
    browser_manager.start.assert_not_awaited()


def test_start_browser_without_an_archive_passes_none(mock_session, client, browser_manager, browser_available):
    browser_manager.start.return_value = _BROWSER_STARTED
    response = client.post(f"/session/{mock_session.session_id}/browser/", data={"request": _BROWSER_REQUEST})
    assert response.status_code == 200, response.text
    assert browser_manager.start.await_args.args[2] is None


def test_start_browser_rejects_an_invalid_request(mock_session, client, browser_manager, browser_available):
    response = client.post(f"/session/{mock_session.session_id}/browser/", data={"request": '{"cpus": 1}'})
    assert response.status_code == 422
    browser_manager.start.assert_not_called()


def test_start_browser_is_unavailable_without_the_browser_image(mock_session, client, browser_manager):
    response = client.post(f"/session/{mock_session.session_id}/browser/", data={"request": _BROWSER_REQUEST})
    assert response.status_code == 503
    assert response.json() == {"detail": "browser image unavailable"}
    browser_manager.start.assert_not_called()


def test_start_browser_of_an_unknown_session_is_404(client, browser_manager, browser_available):
    with patch("daiv_sandbox.main.SandboxDockerSession") as session_cls:
        session_cls.return_value.container = None
        response = client.post("/session/missing/browser/", data={"request": _BROWSER_REQUEST})
    assert response.status_code == 404
    browser_manager.start.assert_not_called()


@pytest.mark.parametrize(
    ("error", "status_code", "detail"),
    [
        (ExtensionMissingError("extension missing"), 412, "extension missing"),
        (BrowserNotReadyError("slow"), 503, "browser not ready in time"),
        (BrowserImageUnavailableError("gone"), 503, "browser image unavailable"),
        (APIError("docker said: /var/run/docker.sock refused"), 503, "browser unavailable"),
        (RuntimeError("launch exited 1"), 500, "browser failed to start"),
    ],
)
def test_start_browser_maps_failures_to_short_reasons(
    mock_session, client, browser_manager, browser_available, error, status_code, detail
):
    browser_manager.start.side_effect = error
    response = client.post(f"/session/{mock_session.session_id}/browser/", data={"request": _BROWSER_REQUEST})
    assert response.status_code == status_code
    assert response.json() == {"detail": detail}


def test_start_browser_rejects_an_invalid_extension_archive(mock_session, client, browser_manager, browser_available):
    browser_manager.start.side_effect = ExtensionInvalidError("extension archive is not a zip file")
    response = client.post(f"/session/{mock_session.session_id}/browser/", data={"request": _BROWSER_REQUEST})
    assert response.status_code == 422
    assert response.json() == {"detail": "extension archive is not a zip file"}


def test_start_browser_returns_conflict_when_session_is_locked(mock_session, client, monkeypatch, browser_available):
    monkeypatch.setattr(app.state, "session_lock_manager", BusySessionLockManager())
    response = client.post(f"/session/{mock_session.session_id}/browser/", data={"request": _BROWSER_REQUEST})
    assert response.status_code == 409
    assert response.json() == {"detail": "Session is busy"}


@pytest.mark.parametrize("force", [False, True])
def test_stop_browser_returns_what_the_manager_saved(client, browser_manager, force):
    browser_manager.stop.return_value = BrowserStopResponse(saved_urls=["http://localhost:5173/"], oom_killed=True)
    response = client.delete(f"/session/sbx/browser/?force={str(force).lower()}")
    assert response.status_code == 200
    assert response.json() == {"saved_urls": ["http://localhost:5173/"], "oom_killed": True}
    browser_manager.stop.assert_awaited_once_with("sbx", force=force)


@pytest.mark.parametrize(
    ("error", "status_code", "detail"),
    [(APIError("daemon fault"), 503, "browser unavailable"), (RuntimeError("boom"), 500, "browser failed to stop")],
    ids=["docker-fault", "other"],
)
def test_stop_browser_maps_failures_to_short_reasons(client, browser_manager, error, status_code, detail):
    browser_manager.stop.side_effect = error
    response = client.delete("/session/sbx/browser/")
    assert response.status_code == status_code
    assert response.json() == {"detail": detail}


def test_stop_browser_returns_conflict_when_session_is_locked(client, monkeypatch):
    monkeypatch.setattr(app.state, "session_lock_manager", BusySessionLockManager())
    assert client.delete("/session/sbx/browser/").status_code == 409


def test_close_session_stops_the_browser_before_the_sandbox(client, browser_manager):
    calls = []
    browser_manager.stop.side_effect = lambda session_id, force: calls.append(("browser", session_id, force))
    with patch("daiv_sandbox.main.SandboxDockerSession") as cls:
        cls.return_value.client.containers.get.return_value = Mock(labels={})
        cls.return_value.stop_container.side_effect = lambda: calls.append(("sandbox", None))
        assert client.delete("/session/sbx/").status_code == 204
    assert calls == [("browser", "sbx", False), ("sandbox", None)]


def test_force_close_removes_the_browser(client, browser_manager):
    with patch("daiv_sandbox.main.SandboxDockerSession") as cls:
        cls.return_value.client.containers.get.return_value = Mock(labels={})
        assert client.delete("/session/sbx/?force=true").status_code == 204
    browser_manager.stop.assert_awaited_once_with("sbx", force=True)


def test_a_failed_browser_close_still_closes_the_sandbox(client, browser_manager):
    browser_manager.stop.side_effect = APIError("browser stuck")
    with patch("daiv_sandbox.main.SandboxDockerSession") as cls:
        cls.return_value.client.containers.get.return_value = Mock(labels={})
        assert client.delete("/session/sbx/").status_code == 204
        cls.return_value.stop_container.assert_called_once()


class _EchoStream:
    """A CDP exec stream whose browser echoes every byte back."""

    def __init__(self):
        self.written: list[bytes] = []
        self.closed = False
        self._queue: asyncio.Queue | None = None

    def _q(self) -> asyncio.Queue:
        if self._queue is None:
            self._queue = asyncio.Queue()
        return self._queue

    async def write(self, data: bytes) -> None:
        self.written.append(data)
        await self._q().put(data)

    async def stdout_chunks(self):
        while True:
            yield await self._q().get()

    async def close(self) -> None:
        self.closed = True


@pytest.fixture
def running_browser(browser_manager):
    browser_manager.find.return_value = Mock(id="browser-id", status="running")
    stream = _EchoStream()
    with patch("daiv_sandbox.main.open_exec_stream", new=AsyncMock(return_value=stream)) as opener:
        yield stream, opener


def test_cdp_tunnel_carries_binary_frames_both_ways(client, running_browser, browser_manager):
    stream, opener = running_browser
    with client.websocket_connect("/session/sbx/browser/cdp") as ws:
        ws.send_bytes(b"GET /json/version HTTP/1.1\r\n\r\n")
        assert ws.receive_bytes() == b"GET /json/version HTTP/1.1\r\n\r\n"
    assert opener.await_args.args[1:] == ("browser-id", ["daiv-relay", "connect", "39222"])
    assert opener.await_args.kwargs == {"user": "1000:1000"}
    browser_manager.track_tunnel.assert_called_once()
    assert stream.closed


def test_cdp_tunnel_closes_on_a_text_frame(client, running_browser):
    with client.websocket_connect("/session/sbx/browser/cdp") as ws:
        ws.send_text("hello")
        with pytest.raises(WebSocketDisconnect) as exc:
            ws.receive_bytes()
    assert exc.value.code == 1003


@pytest.mark.parametrize("headers", [{"X-API-Key": "wrong"}, {}])
def test_cdp_tunnel_refuses_a_bad_key_before_accepting(client, running_browser, headers):
    client.headers = headers
    with pytest.raises(WebSocketDisconnect) as exc, client.websocket_connect("/session/sbx/browser/cdp"):
        pass
    assert exc.value.code == 4403
    running_browser[1].assert_not_called()


async def test_a_cancelled_cdp_handler_stays_cancelled_and_stops_its_tunnel(browser_manager):
    stream = _EchoStream()
    websocket = Mock(headers={"X-API-Key": settings.API_KEY.get_secret_value()}, app=app)
    websocket.accept = AsyncMock()
    websocket.close = AsyncMock()
    websocket.receive = AsyncMock(side_effect=lambda: asyncio.Event().wait())
    browser_manager.find.return_value = Mock(id="browser-id", status="running")
    tunnels = []
    browser_manager.track_tunnel.side_effect = lambda _session_id, task: tunnels.append(task)

    with patch("daiv_sandbox.main.open_exec_stream", new=AsyncMock(return_value=stream)):
        handler = asyncio.create_task(browser_cdp(websocket, "sbx"))
        while not tunnels:
            await asyncio.sleep(0)
        handler.cancel()
        with pytest.raises(asyncio.CancelledError):
            await handler

    assert tunnels[0].cancelled()
    assert stream.closed


@pytest.mark.parametrize("browser", [None, Mock(id="b", status="exited")])
def test_cdp_tunnel_closes_4404_without_a_running_browser(client, browser_manager, browser):
    browser_manager.find.return_value = browser
    with client.websocket_connect("/session/sbx/browser/cdp") as ws, pytest.raises(WebSocketDisconnect) as exc:
        ws.receive_bytes()
    assert exc.value.code == 4404


@pytest.mark.parametrize("send_default_pii", [False, True])
def test_sentry_events_carry_no_stack_frame_variables(send_default_pii):
    events = []
    client = sentry_sdk.Client(
        dsn="https://public@sentry.invalid/1",
        default_integrations=False,
        data_collection=sentry_data_collection(send_default_pii),
        before_send=lambda event, _hint: events.append(event),
    )
    try:
        raise RuntimeError("boom")
    except RuntimeError:
        with sentry_sdk.new_scope() as scope:
            scope.set_client(client)
            scope.capture_exception()
    client.close()

    frames = events[0]["exception"]["values"][0]["stacktrace"]["frames"]
    assert [frame for frame in frames if "vars" in frame] == []
