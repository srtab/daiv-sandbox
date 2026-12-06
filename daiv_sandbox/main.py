import asyncio
import base64
import contextlib
import glob
import json
import logging
import re
import uuid
from contextlib import asynccontextmanager
from pathlib import Path
from typing import TYPE_CHECKING, Annotated, Any, Literal

import sentry_sdk
from docker.errors import APIError, NotFound
from fastapi import Depends, FastAPI, Form, HTTPException, Request, Response, Security, UploadFile, WebSocket, status
from fastapi import Path as FastAPIPath
from fastapi.responses import JSONResponse
from fastapi.security.api_key import APIKeyHeader
from pydantic import ValidationError
from redis.asyncio import Redis

from daiv_sandbox import __version__
from daiv_sandbox.activity import NoopSessionActivityTracker, RedisSessionActivityTracker
from daiv_sandbox.browser import (
    BROWSER_USER,
    DEVTOOLS_PORT,
    MAX_EXTENSION_BYTES,
    BrowserError,
    BrowserManager,
    probe_browser_image,
)
from daiv_sandbox.config import settings
from daiv_sandbox.egress.manager import EgressProxyManager, exec_proxy_env
from daiv_sandbox.locks import NoopSessionLockManager, RedisSessionLockManager, SessionBusyError
from daiv_sandbox.logs import LOGGING_CONFIG
from daiv_sandbox.reaper import start_reaper
from daiv_sandbox.relay import forward, open_exec_stream
from daiv_sandbox.schemas import (
    BrowserStartRequest,
    BrowserStartResponse,
    BrowserStopResponse,
    EgressConfigRequest,
    ErrorMessage,
    FsDeleteRequest,
    FsDeleteResponse,
    FsEditRequest,
    FsEditResponse,
    FsEntry,
    FsError,
    FsErrorCode,
    FsGlobRequest,
    FsGlobResponse,
    FsGrepMatch,
    FsGrepRequest,
    FsGrepResponse,
    FsLsRequest,
    FsLsResponse,
    FsReadRequest,
    FsReadResponse,
    FsWriteRequest,
    FsWriteResponse,
    RunRequest,
    RunResponse,
    RunResult,
    SandboxCapabilities,
    SeedKind,
    SeedSessionResponse,
    StartSessionRequest,
    StartSessionResponse,
)
from daiv_sandbox.sessions import (
    DAIV_SANDBOX_TYPE_LABEL,
    EGRESS_SESSION_LABEL,
    EXTRA_REPOS_ROOT,
    SANDBOX_HOME,
    SANDBOX_ROOT,
    SKILLS_ROOT,
    TYPE_CMD_EXECUTOR,
    WORKSPACE_ROOT,
    GrepPatternError,
    SandboxDockerSession,
    SessionUnavailableError,
    _validate_sandbox_path,
    egress_token,
)

if TYPE_CHECKING:
    from collections.abc import AsyncGenerator

    from sentry_sdk._types import DataCollectionUserOptions

logger = logging.getLogger(__name__)

HEADER_API_KEY_NAME = "X-API-Key"

# One-shot seed guard marker. Lives in the sandbox home (outside /workspace) so it is container-local
# and not reachable through the fs/* endpoints; written/read via exec as root.
SEED_MARKER = f"{SANDBOX_HOME}/.daiv-seeded"

# Cap on the bytes a single fs/read returns. Mirrors deepagents BaseSandbox MAX_OUTPUT_BYTES /
# MAX_BINARY_BYTES. The full file is still read into the process (get_archive); this only bounds
# the response payload so a page of pathologically long lines can't produce an unbounded reply.
READ_MAX_OUTPUT_BYTES = 512_000

READ_TRUNCATION_MARKER = (
    f"\n\n[Output truncated: exceeded the {READ_MAX_OUTPUT_BYTES}-byte read limit. "
    "Continue with a larger offset or smaller limit to read the rest.]"
)

# sentry-sdk 3.0 dropped `send_default_pii`; this `data_collection` block reproduces its False
# behavior (no user identity, request bodies, cookies, ...), and drops frame locals too.
SENTRY_DATA_COLLECTION_OFF: DataCollectionUserOptions = {
    "user_info": False,
    "http_bodies": [],
    "graphql": {"document": False, "variables": False},
    "gen_ai": {"inputs": False, "outputs": False},
    "mcp": {"inputs": False, "outputs": False},
    "database_query_data": False,
    "queues": False,
    "stack_frame_variables": False,
    "http_headers": {"request": {"mode": "denylist", "terms": ["forwarded", "-ip", "remote-", "via", "-user"]}},
    "cookies": {"mode": "denylist", "terms": ["forwarded", "-ip", "remote-", "via", "-user"]},
    "url_query_params": {"mode": "denylist", "terms": ["forwarded", "-ip", "remote-", "via", "-user"]},
}


def sentry_data_collection(send_default_pii: bool) -> DataCollectionUserOptions:
    # Frame locals are filtered by name only, and egress secrets sit in locals matching no deny term.
    return {"stack_frame_variables": False} if send_default_pii else SENTRY_DATA_COLLECTION_OFF


# Configure Sentry

if settings.SENTRY_DSN and settings.ENVIRONMENT != "local":
    sentry_sdk.init(
        dsn=str(settings.SENTRY_DSN),
        environment=settings.ENVIRONMENT,
        traces_sample_rate=settings.SENTRY_TRACES_SAMPLE_RATE,
        release=__version__,
        data_collection=sentry_data_collection(settings.SENTRY_SEND_DEFAULT_PII),
    )

description = """\
FastAPI application designed to securely execute arbitrary commands within a controlled environment. Each execution is isolated in a Docker container with a secure execution space.

To enhance security, `daiv-sandbox` leverages [`gVisor`](https://github.com/google/gvisor) as its container runtime. This provides an additional layer of protection by restricting the running code's ability to interact with the host system, thereby minimizing the risk of sandbox escape.

While `gVisor` significantly improves security, it may introduce some performance overhead due to its additional isolation mechanisms. This trade-off is generally acceptable for applications prioritizing security over raw execution speed.
"""  # noqa: E501


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator[None]:
    redis_client: Redis | None = None

    if settings.REDIS_URL:
        redis_client = Redis.from_url(settings.REDIS_URL)
        app.state.redis = redis_client
        app.state.session_lock_manager = RedisSessionLockManager(
            redis_client,
            ttl_seconds=settings.SESSION_LOCK_TTL_SECONDS,
            wait_seconds=settings.SESSION_LOCK_WAIT_SECONDS,
            refresh_interval_seconds=settings.SESSION_LOCK_REFRESH_SECONDS,
        )
        # The TTL margin over the window IS the band in which reaping can happen: at ttl == window a record
        # expires exactly as it becomes reapable. The floor keeps ttl > 0 when the window is 0 (disabled).
        app.state.session_activity = RedisSessionActivityTracker(
            redis_client, ttl_seconds=max(settings.RUNNING_SESSION_MAX_IDLE_SECONDS * 2, 3600)
        )
    else:
        if settings.ENVIRONMENT == "production":
            logger.warning(
                "REDIS_URL is not configured; per-session locking and idle-session reaping are disabled, "
                "concurrent requests may race and running sessions whose DELETE never arrives will leak"
            )
        app.state.redis = None
        app.state.session_lock_manager = NoopSessionLockManager()
        app.state.session_activity = NoopSessionActivityTracker()

    browser_image_task = await probe_browser_image(app)
    reaper_task = start_reaper(app)
    try:
        yield
    finally:
        if reaper_task is not None:
            reaper_task.cancel()
        if browser_image_task is not None:
            browser_image_task.cancel()
        if redis_client is not None:
            await redis_client.aclose()


app = FastAPI(
    debug=settings.ENVIRONMENT == "local",
    title="DAIV Runtime Sandbox",
    description=description,
    summary="Run commands in a secure environment.",
    version=__version__,
    license_info={"name": "Apache License 2.0", "url": "https://www.apache.org/licenses/LICENSE-2.0"},
    contact={"name": "DAIV", "url": "https://github.com/srtab/daiv-sandbox"},
    root_path=settings.API_V1_STR,
    lifespan=lifespan,
)
app.state.redis = None
app.state.session_lock_manager = NoopSessionLockManager()
app.state.session_activity = NoopSessionActivityTracker()
app.state.browser_manager = BrowserManager()
app.state.browser_available = False


@app.exception_handler(SessionBusyError)
async def _handle_session_busy(request: Request, exc: SessionBusyError) -> Response:
    return JSONResponse(status_code=status.HTTP_409_CONFLICT, content={"detail": "Session is busy"})


@app.exception_handler(SessionUnavailableError)
async def _handle_session_unavailable(request: Request, exc: SessionUnavailableError) -> Response:
    # The container exists but a Docker fault prevented restarting/stopping it. This is an
    # infrastructure problem, not a missing session, so report 503 (retryable) rather than masking
    # it as a 404 or surfacing a bare 500.
    return JSONResponse(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, content={"detail": str(exc)})


api_key_header = APIKeyHeader(
    name=HEADER_API_KEY_NAME,
    auto_error=False,
    description=(
        "The API key must match the one declared in the DAIV Sandbox environment variables: `DAIV_SANDBOX_API_KEY`."
    ),
)


async def get_api_key(api_key_header: str | None = Security(api_key_header)) -> str:
    if api_key_header is None:
        raise HTTPException(status_code=status.HTTP_403_FORBIDDEN, detail="API Key header is missing")
    if api_key_header != settings.API_KEY.get_secret_value():
        raise HTTPException(status_code=status.HTTP_403_FORBIDDEN, detail="Invalid API Key")
    return api_key_header


common_responses: dict[int | str, dict[str, Any]] = {
    status.HTTP_403_FORBIDDEN: {
        "content": {"application/json": {"example": {"detail": "Invalid API Key"}}},
        "model": ErrorMessage,
    },
    status.HTTP_400_BAD_REQUEST: {
        "content": {"application/json": {"example": {"detail": "Error message"}}},
        "model": ErrorMessage,
    },
    status.HTTP_409_CONFLICT: {
        "content": {"application/json": {"example": {"detail": "Session is busy"}}},
        "model": ErrorMessage,
    },
    status.HTTP_503_SERVICE_UNAVAILABLE: {
        "content": {"application/json": {"example": {"detail": "Session could not be restarted"}}},
        "model": ErrorMessage,
    },
}

# fs/* endpoints surface all path/operation problems in the 200 body via the structured FsError,
# so they never return 400 — expose a 400-free variant rather than advertising an unreachable status.
_fs_responses = {code: resp for code, resp in common_responses.items() if code != status.HTTP_400_BAD_REQUEST}


@app.post("/session/", responses=common_responses, name="Obtain a session ID")
async def start_session(
    http_request: Request, request: StartSessionRequest, api_key: str = Depends(get_api_key)
) -> StartSessionResponse:
    """
    Start a session and return the session ID.

    A Docker container is created with the base image provided.
    The session ID is used to identify the created container in subsequent requests.

    This session ID ensures a consistent execution environment for the commands, including files and directories.
    """
    cmd_executor_labels = {DAIV_SANDBOX_TYPE_LABEL: TYPE_CMD_EXECUTOR}
    cmd_executor_kwargs: dict = {}

    if request.memory_bytes:
        cmd_executor_kwargs["mem_limit"] = request.memory_bytes
    if request.cpus:
        cmd_executor_kwargs["cpus"] = request.cpus

    # Caller-supplied environment is ALWAYS applied to the sandbox, egress or not. When egress is
    # enabled the proxy/CA vars are layered on top (below) and win on collision — so a caller can't
    # redirect the proxy — but the caller's own variables are never dropped: egress augments the
    # environment, it does not replace it.
    if request.environment:
        cmd_executor_kwargs["environment"] = dict(request.environment)

    use_egress = request.egress is not None

    if request.egress is None:
        cmd_executor_kwargs["network_mode"] = "none"
    else:
        # Network access exists only through the per-session egress proxy (internal network + sidecar).
        # Egress is mandatory — there is no direct-network attach. Reject up front if the proxy isn't
        # configured (no shared CA) rather than silently attaching a policy-less network.
        if not settings.egress_enabled:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail="egress requires the egress proxy, which is not configured on this deployment",
            )
        token = uuid.uuid4().hex[:12]
        try:
            ca_cert = Path(settings.EGRESS_CA_CERT_FILE).read_bytes()
            ca_combined = Path(settings.EGRESS_CA_KEY_FILE).read_bytes() + b"\n" + ca_cert
        except OSError as exc:
            logger.error("Egress proxy: cannot read EGRESS CA files: %s", exc)
            raise HTTPException(
                status_code=500, detail="Egress proxy configured but EGRESS CA files could not be read"
            ) from exc
        manager = EgressProxyManager(SandboxDockerSession._get_shared_client())
        try:
            network_name = await asyncio.to_thread(manager.create_network, token)
            await asyncio.to_thread(manager.start_proxy, token, network_name, ca_combined)
            proxy_ip = await asyncio.to_thread(manager.proxy_internal_ip, token)
            cmd_executor_labels[EGRESS_SESSION_LABEL] = token
            cmd_executor_kwargs["network"] = network_name
            cmd_executor_kwargs["environment"] = {
                **cmd_executor_kwargs.get("environment", {}),
                **exec_proxy_env(proxy_ip, settings.EGRESS_PROXY_PORT),
            }
        except Exception as exc:
            logger.exception("Egress proxy: triad failed to start for token %s", token)
            await asyncio.to_thread(manager.teardown, token)
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail="Egress proxy failed to start"
            ) from exc

    if not use_egress:
        cmd_executor = await asyncio.to_thread(
            SandboxDockerSession.start, image=request.base_image, labels=cmd_executor_labels, **cmd_executor_kwargs
        )
        if cmd_executor.session_id is None:
            raise RuntimeError("Started session is missing a session ID")
        await http_request.app.state.session_activity.touch(cmd_executor.session_id)
        return StartSessionResponse(session_id=cmd_executor.session_id)

    # The triad already exists. Every step from here — start the sandbox, install the CA, provision the
    # policy — must tear the triad down on failure: nothing else reclaims it (the reaper only removes a
    # triad via its surviving cmd-executor container).
    cmd_executor = None
    try:
        cmd_executor = await asyncio.to_thread(
            SandboxDockerSession.start, image=request.base_image, labels=cmd_executor_labels, **cmd_executor_kwargs
        )
        if cmd_executor.session_id is None:
            raise RuntimeError("Started session is missing a session ID")
        try:
            await asyncio.to_thread(cmd_executor.install_ca_cert, ca_cert)
        except Exception as exc:
            logger.exception("Egress proxy: failed to install CA into sandbox %s", cmd_executor.session_id)
            raise HTTPException(status_code=500, detail="Egress proxy: failed to install CA into the sandbox") from exc
        # Write the policy to the sidecar at create time (the former standalone egress-provisioning
        # endpoint was removed). The same manager.provision is reused by PUT /session/{id}/egress/ to
        # refresh a live session's policy, so provisioning is no longer create-time only.
        try:
            config_bytes = json.dumps(request.egress.to_sidecar_config()).encode("utf-8")
            await asyncio.to_thread(manager.provision, token, config_bytes)
        except Exception as exc:
            logger.exception("Egress proxy: failed to provision policy into sidecar for %s", cmd_executor.session_id)
            raise HTTPException(
                status_code=500, detail="Egress proxy: failed to provision policy into the sidecar"
            ) from exc
    except Exception:
        if cmd_executor is not None and cmd_executor.session_id is not None:
            try:
                await asyncio.to_thread(cmd_executor.remove_container)
            except Exception:
                logger.exception("Egress proxy: failed to remove sandbox %s during cleanup", cmd_executor.session_id)
        await asyncio.to_thread(manager.teardown, token)
        raise

    # Stamp the activity record at creation so the reaper's seed-on-unknown branch stays a backstop for
    # pre-this-feature sessions and lost records, instead of firing for every new session.
    await http_request.app.state.session_activity.touch(cmd_executor.session_id)
    return StartSessionResponse(session_id=cmd_executor.session_id)


@app.post(
    "/session/{session_id}/seed/",
    responses=common_responses,
    name="Seed initial session state",
    response_model=SeedSessionResponse,
)
async def seed_session(
    http_request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session to seed.")],
    repo_archive: UploadFile | None = None,
    skills_archive: UploadFile | None = None,
    repos_archive: UploadFile | None = None,
    api_key: str = Depends(get_api_key),
) -> SeedSessionResponse:
    """
    Establish the initial state of a freshly-started session.

    Multipart fields (at least one is required):
      * ``repo_archive``    — tar (auto-detected compression: gzip, bzip2, xz, zstd, or plain)
                              extracted into ``/workspace/repo``.
      * ``skills_archive``  — tar (same compression options) extracted into ``/workspace/skills``.
      * ``repos_archive``   — tar (same compression options) extracted into ``/workspace/repos``;
                              members are ``<repository slug>/<path>``.

    Responds 200 with the archives extracted, in order: ``repo``, ``skills``, ``repos``.

    One-shot per session: subsequent calls return 409.
    """
    if repo_archive is None and skills_archive is None and repos_archive is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail="At least one of repo_archive, skills_archive or repos_archive must be provided",
        )

    async with _workspace_executor(http_request, session_id) as cmd_executor:
        check = await asyncio.to_thread(
            cmd_executor.container.exec_run, ["/bin/sh", "-c", f"test -f {SEED_MARKER}"], user="root"
        )
        if check.exit_code == 0:
            raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail="Session already seeded")

        seeded: list[SeedKind] = []
        for kind, archive, dest in (
            ("repo", repo_archive, SANDBOX_ROOT),
            ("skills", skills_archive, SKILLS_ROOT),
            ("repos", repos_archive, EXTRA_REPOS_ROOT),
        ):
            if archive is None:
                continue
            try:
                # A failed archive leaves the session unmarked, so a retry must not extract over the earlier attempt.
                await asyncio.to_thread(cmd_executor.copy_to_container, archive.file, dest=dest, clear_before_copy=True)
            except ValueError as exc:
                logger.warning("seed_session: invalid %s_archive for session %s: %s", kind, session_id, exc)
                raise HTTPException(
                    status_code=status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"{kind}_archive is invalid: {exc}"
                ) from exc
            seeded.append(kind)

        marker_result = await asyncio.to_thread(
            cmd_executor.container.exec_run, ["/bin/sh", "-c", f"touch {SEED_MARKER}"], user="root"
        )
        if marker_result.exit_code != 0:
            logger.error("Failed to mark session as seeded: [%s] %s", marker_result.exit_code, marker_result.output)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail="Failed to mark session as seeded. Check logs.",
            )

        return SeedSessionResponse(seeded=seeded)


@app.post("/session/{session_id}/", responses=common_responses, name="Run commands on a session")
async def run_on_session(
    http_request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session to run commands in.")],
    request: RunRequest,
    api_key: str = Depends(get_api_key),
) -> RunResponse:
    """
    Run a set of commands on a session and return each command's result.
    """
    async with _workspace_executor(http_request, session_id) as cmd_executor:
        raw_timeout = request.timeout if request.timeout is not None else settings.COMMAND_TIMEOUT
        effective_timeout = float(raw_timeout) if raw_timeout > 0 else None

        results: list[RunResult] = []
        for command in request.commands:
            result = await asyncio.to_thread(cmd_executor.execute_command, command, timeout=effective_timeout)
            results.append(result)

            if result.timed_out or (request.fail_fast and result.exit_code != 0):
                break

        return RunResponse(results=results)


@app.delete("/session/{session_id}/", responses=common_responses, name="Close a session")
async def close_session(
    request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session to close")],
    force: bool = False,
    api_key: str = Depends(get_api_key),
) -> Response:
    """
    Close a session. By default the container is *stopped* (preserved for warm reuse and reclaimed
    later by the reaper), and its egress triad (if any) is *suspended* — the sidecar is stopped and the
    per-session internal network dropped, freeing the idle sidecar's memory and returning the network's
    subnet to Docker's host-wide address pool, which is the resource that actually runs out. Both
    containers survive, and ``resume`` rebuilds the network on the next turn. Pass ``?force=true`` to
    remove the container and tear the egress triad down immediately.
    """
    async with request.app.state.session_lock_manager.acquire(session_id):
        cmd_executor = SandboxDockerSession()
        cmd_executor.session_id = session_id
        # Read the egress token from the container labels WITHOUT warming a stopped container.
        # _get_container restarts a stopped container on access, but DELETE only stops/removes it — a
        # raw lookup avoids the pointless restart (and a spurious 503 on force-remove) and tolerates a
        # missing container (nothing to tear down). stop_container/remove_container do their own lookup.
        try:
            container = await asyncio.to_thread(cmd_executor.client.containers.get, session_id)
        except NotFound:
            container = None
        token = egress_token(container)

        # Before the sandbox and the egress triad: the browser saves its tabs while it still runs, and it is
        # a member of the session's egress network, which suspend and teardown take down.
        browser_manager: BrowserManager = request.app.state.browser_manager
        try:
            await browser_manager.stop(session_id, force=force)
        except Exception:
            logger.exception("Browser: failed to close the browser of session %s", session_id)

        if force:
            await asyncio.to_thread(cmd_executor.remove_container)
        else:
            await asyncio.to_thread(cmd_executor.stop_container)

        # After the container op, so a failed sandbox stop leaves a still-running sandbox's proxy alone.
        if token:
            manager = EgressProxyManager(SandboxDockerSession._get_shared_client())
            await asyncio.to_thread(manager.teardown if force else manager.suspend, token)

        await request.app.state.session_activity.forget(session_id)

        return Response(status_code=status.HTTP_204_NO_CONTENT)


@app.get("/session/{session_id}/", responses=common_responses, name="Get session status")
async def get_session(
    request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session to check")],
    api_key: str = Depends(get_api_key),
) -> Response:
    """
    Return 204 if the session's container exists (restarting it if stopped, i.e. warming it for
    reuse), or 404 if it does not. Lock-guarded so it can't race the reaper.
    """
    async with _workspace_executor(request, session_id):
        return Response(status_code=status.HTTP_204_NO_CONTENT)


@app.put("/session/{session_id}/egress/", responses=common_responses, name="Refresh session egress policy")
async def update_egress(
    request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session whose egress policy to refresh")],
    egress: EgressConfigRequest,
    api_key: str = Depends(get_api_key),
) -> Response:
    """
    Refresh a live session's egress policy + secrets (e.g. a fresh git token) without recreating the
    container. Warm-restarts the sidecar if it was stopped (a warm-stopped session's proxy is stopped
    to free memory — see close_session), then rewrites its config.json; the proxy hot-reloads on the
    next request. Returns 204; 404 if the session is gone; 409 if the session has no egress proxy; 503
    if the proxy sidecar cannot be readied (retryable). Lock-guarded so it can't race the reaper.
    """
    async with request.app.state.session_lock_manager.acquire(session_id):
        cmd_executor = SandboxDockerSession()
        cmd_executor.session_id = session_id
        # Raw lookup (like DELETE): read the egress label WITHOUT warming a stopped SANDBOX container —
        # provisioning execs into the proxy sidecar, not the sandbox, so the sandbox's run state is
        # irrelevant here. (The proxy itself is warm-restarted below if stopped.)
        try:
            container = await asyncio.to_thread(cmd_executor.client.containers.get, session_id)
        except NotFound as exc:
            raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="Session not found") from exc

        token = egress_token(container)
        if not token:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT, detail="Session has no egress proxy; nothing to refresh"
            )

        manager = EgressProxyManager(SandboxDockerSession._get_shared_client())
        config_bytes = json.dumps(egress.to_sidecar_config()).encode("utf-8")
        try:
            await asyncio.to_thread(manager.provision, token, config_bytes)
        except SessionUnavailableError:
            # provision could not ready the proxy (restart fault), or it stopped/vanished mid-write: a
            # retryable infra fault, not a bug. Let the SessionUnavailableError handler map it to 503.
            raise
        except Exception as exc:
            logger.exception(
                "Egress proxy: failed to refresh policy for session %s (egress token %s)", session_id, token
            )
            raise HTTPException(
                status_code=500, detail="Egress proxy: failed to refresh policy into the sidecar"
            ) from exc

        # A credential refresh means the caller is still driving this session, and this endpoint does
        # not go through _workspace_executor, so record activity here too.
        await request.app.state.session_activity.touch(session_id)

        return Response(status_code=status.HTTP_204_NO_CONTENT)


@app.get(
    "/-/health/", responses={200: {"content": {"application/json": {"example": {"status": "ok"}}}}}, name="Healthcheck"
)
async def health() -> dict[Literal["status"], Literal["ok"]]:
    """
    Check if the Docker client is responding.
    """
    if not await asyncio.to_thread(SandboxDockerSession.ping):
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail="Docker client is not responding")
    return {"status": "ok"}


@app.get("/-/version/", responses={200: {"content": {"application/json": {"example": {"version": __version__}}}}})
async def version() -> dict[Literal["version"], str]:
    """
    Get the version of the application.
    """
    return {"version": __version__}


@app.get(
    "/-/capabilities/",
    responses={200: {"content": {"application/json": {"example": {"browser": True}}}}},
    name="Service capabilities",
)
async def capabilities(request: Request) -> SandboxCapabilities:
    """
    Report what this service can do beyond running commands. ``browser`` is true once the browser image is present.
    """
    return SandboxCapabilities(browser=request.app.state.browser_available)


# --- browser endpoints ----------------------------------------------------------------------------


@app.post("/session/{session_id}/browser/", responses=common_responses, name="Start the session's browser")
async def start_browser(
    http_request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session whose browser to start.")],
    request: Annotated[str, Form(description="JSON BrowserStartRequest.")],
    extension_archive: UploadFile | None = None,
    api_key: str = Depends(get_api_key),
) -> BrowserStartResponse:
    """
    Start the session's browser container, or create it on the session's first call, and launch Chromium on the
    session's browser profile. Idempotent while the browser runs (``started: false``).

    Multipart fields: ``request`` (JSON ``BrowserStartRequest``) and ``extension_archive`` (the Stagehand extension
    zip, which may be omitted once a start has installed the same ``extension_sha256``).

    Responds 404 for an unknown session, 409 when the session is busy, 412 when the archive was left out but the
    container holds no extension with that digest, 422 for an invalid request or extension archive, 503 when the
    browser image is unavailable, Chromium is not ready in time or Docker fails, and 500 otherwise.
    """
    try:
        start_request = BrowserStartRequest.model_validate_json(request)
    except ValidationError as exc:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail="request is invalid") from exc
    if not http_request.app.state.browser_available:
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail="browser image unavailable")
    if extension_archive is not None and (extension_archive.size or 0) > MAX_EXTENSION_BYTES:
        raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail="extension archive is too large")
    archive = await extension_archive.read() if extension_archive is not None else None

    browser_manager: BrowserManager = http_request.app.state.browser_manager
    async with _workspace_executor(http_request, session_id) as cmd_executor:
        try:
            return await browser_manager.start(cmd_executor.container, start_request, archive)
        except BrowserError as exc:
            raise HTTPException(status_code=exc.status_code, detail=exc.detail or str(exc)) from exc
        except SessionUnavailableError:
            raise
        except APIError as exc:
            logger.exception("Browser: Docker failed to start the browser of session %s", session_id)
            raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail="browser unavailable") from exc
        except Exception as exc:
            logger.exception("Browser: failed to start the browser of session %s", session_id)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR, detail="browser failed to start"
            ) from exc


@app.delete("/session/{session_id}/browser/", responses=common_responses, name="Stop the session's browser")
async def stop_browser(
    http_request: Request,
    session_id: Annotated[str, FastAPIPath(title="The ID of the session whose browser to stop.")],
    force: bool = False,
    api_key: str = Depends(get_api_key),
) -> BrowserStopResponse:
    """
    Save the open tabs' URLs to the browser profile, close Chromium and stop the browser container, keeping the
    profile. ``?force=true`` removes the container and its profile instead. A session or browser that is already
    gone answers 200 with empty values; a Docker fault answers 503.
    """
    browser_manager: BrowserManager = http_request.app.state.browser_manager
    async with http_request.app.state.session_lock_manager.acquire(session_id):
        try:
            return await browser_manager.stop(session_id, force=force)
        except APIError as exc:
            logger.exception("Browser: Docker failed to stop the browser of session %s", session_id)
            raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail="browser unavailable") from exc
        except Exception as exc:
            logger.exception("Browser: failed to stop the browser of session %s", session_id)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR, detail="browser failed to stop"
            ) from exc


_CDP_ACTIVITY_SECONDS = 30
WS_CLOSE_FORBIDDEN = 4403
WS_CLOSE_NOT_FOUND = 4404


@app.websocket("/session/{session_id}/browser/cdp")
async def browser_cdp(websocket: WebSocket, session_id: str) -> None:
    """
    One raw TCP stream to the browser's DevTools port, as binary frames both ways. The key is checked before the
    handshake is accepted; an unknown session or a browser that is not running closes with 4404.
    """
    if websocket.headers.get(HEADER_API_KEY_NAME) != settings.API_KEY.get_secret_value():
        await websocket.close(code=WS_CLOSE_FORBIDDEN)
        return
    browser_manager: BrowserManager = websocket.app.state.browser_manager
    browser = await asyncio.to_thread(browser_manager.find, session_id)
    await websocket.accept()
    if browser is None or browser.status != "running":
        await websocket.close(code=WS_CLOSE_NOT_FOUND)
        return
    try:
        stream = await open_exec_stream(
            browser_manager.client, browser.id, ["daiv-relay", "connect", str(DEVTOOLS_PORT)], user=BROWSER_USER
        )
    except Exception:
        logger.exception("Browser: cannot open a CDP tunnel to the browser of session %s", session_id)
        await websocket.close(code=1011)
        return

    tunnel = asyncio.create_task(_pump_cdp(websocket, stream, session_id))
    browser_manager.track_tunnel(session_id, tunnel)
    try:
        # wait, not await: close_tunnels cancelling the tunnel ends this handler normally, and cancelling the
        # handler itself still propagates.
        await asyncio.wait([tunnel])
    finally:
        tunnel.cancel()
        try:
            await asyncio.gather(tunnel, return_exceptions=True)
        finally:
            # An anyio cancel scope re-cancels every await here, the gather included.
            await stream.close()
            with contextlib.suppress(Exception):
                await websocket.close(code=1000)


async def _pump_cdp(websocket: WebSocket, stream, session_id: str) -> None:
    activity = websocket.app.state.session_activity

    async def client_to_browser() -> None:
        while True:
            message = await websocket.receive()
            if message["type"] == "websocket.disconnect":
                return
            if message.get("text") is not None:
                await websocket.close(code=1003)
                return
            if message.get("bytes"):
                await stream.write(message["bytes"])

    async def keep_session_alive() -> None:
        while True:
            await activity.touch(session_id)
            await asyncio.sleep(_CDP_ACTIVITY_SECONDS)

    tasks = [
        asyncio.create_task(client_to_browser(), name="client_to_browser"),
        asyncio.create_task(forward(stream, websocket.send_bytes), name="browser_to_client"),
        asyncio.create_task(keep_session_alive(), name="keep_session_alive"),
    ]
    try:
        done, _pending = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
        for task in done:
            error = None if task.cancelled() else task.exception()
            logger.debug("Browser: CDP tunnel of session %s closed by %s (%r)", session_id, task.get_name(), error)
    finally:
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)


# --- /workspace file-op endpoints -------------------------------------------
#
# These read/write/search files anywhere under WORKSPACE_ROOT (repo/, skills/, tmp/).
# They are Python-free (content via the Docker archive API, search/listing via POSIX
# grep/find/ls/rm), so they work on images without a Python interpreter (e.g. alpine).
# Edits land directly on the container's workspace, which is the single source of truth.

_WORKSPACE_ROOTS = (WORKSPACE_ROOT,)

# Hard cap on grep matches returned over the wire. Bounds the LLM-facing payload (and tool-result
# eviction pressure) regardless of how broad the pattern is; the response's ``truncated`` flag tells
# the caller results were dropped so it can narrow the search.
_GREP_MATCH_CAP = 200


def _validate_workspace_dir(path: str) -> None:
    """Validate a directory path for ls/grep/glob: the workspace root itself or anything under it.

    Raises ``ValueError`` (which the endpoints surface as a 200 body with ``error.code=invalid_path``,
    consistent with the file ops) on ``..`` traversal, NUL, newline, or a path that escapes
    WORKSPACE_ROOT. ``allow_root=True`` because ls/grep/glob legitimately target ``/workspace`` itself.
    """
    _validate_sandbox_path(path, allowed_roots=_WORKSPACE_ROOTS, allow_root=True)


def _merge_excludes(request_exclude: list[str]) -> tuple[str, ...]:
    """Combine the server default prune dirs with a request's per-call excludes (defaults first).

    The defaults (``settings.FS_PRUNE_DIRS``) always apply; ``request_exclude`` extends them. Order is
    irrelevant to ``find``'s ``-name`` alternation, but defaults-first keeps the resulting command stable.
    """
    return (*settings.FS_PRUNE_DIRS, *request_exclude)


def _glob_to_regex(pattern: str) -> re.Pattern[str]:
    """Compile a path-aware glob (``**``, ``*``, ``?``, ``[..]``) to a regex for a base-relative path.

    Delegates to stdlib ``glob.translate`` (added in Python 3.13): ``recursive=True`` makes ``**/`` span
    directory boundaries while ``*`` stays within a single segment, and ``include_hidden=True`` lets
    ``*`` match dotfiles. This is intentionally NOT the same as the optional ``glob`` filter on
    ``fs_grep``, which uses ``fnmatch`` for a basename-only match — the two have deliberately
    different semantics, so don't try to merge them.
    """
    return re.compile(glob.translate(pattern, recursive=True, include_hidden=True))


@asynccontextmanager
async def _workspace_executor(http_request: Request, session_id: str) -> AsyncGenerator[SandboxDockerSession]:
    """Acquire the session lock and yield a live cmd_executor, or 404.

    Activity is stamped on entry AND exit: COMMAND_TIMEOUT is unbounded, so an entry-only stamp would
    already be past the idle window by the time a long, healthy command released the lock.
    """
    async with http_request.app.state.session_lock_manager.acquire(session_id):
        cmd = await asyncio.to_thread(SandboxDockerSession, session_id=session_id)
        if not cmd.container:
            raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="Session not found or already closed")
        await http_request.app.state.session_activity.touch(session_id)
        try:
            yield cmd
        finally:
            await http_request.app.state.session_activity.touch(session_id)


@app.post("/session/{session_id}/fs/write", responses=_fs_responses, name="Write a workspace file")
async def fs_write(
    http_request: Request, session_id: str, request: FsWriteRequest, api_key: str = Depends(get_api_key)
) -> FsWriteResponse:
    try:
        _validate_sandbox_path(request.path, allowed_roots=_WORKSPACE_ROOTS)
    except ValueError as exc:
        return FsWriteResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            await asyncio.to_thread(
                cmd.write_file,
                request.path,
                request.content,
                mode=request.mode,
                allowed_roots=_WORKSPACE_ROOTS,
                create_only=True,
            )
        except FileExistsError as exc:
            return FsWriteResponse(error=FsError(code=FsErrorCode.ALREADY_EXISTS, message=str(exc)))
        except RuntimeError as exc:
            # Expected operational failure (copy/probe). Any *other* exception (programming error,
            # Docker transport fault) is NOT caught here so it propagates to a real 500 — surfacing in
            # metrics/Sentry rather than hiding behind a 200 with an error body.
            logger.exception("fs_write failed for %s", request.path)
            return FsWriteResponse(error=FsError(code=FsErrorCode.EXEC_FAILED, message=str(exc)))
        return FsWriteResponse()


@app.post("/session/{session_id}/fs/read", responses=_fs_responses, name="Read a workspace file")
async def fs_read(
    http_request: Request, session_id: str, request: FsReadRequest, api_key: str = Depends(get_api_key)
) -> FsReadResponse:
    try:
        _validate_sandbox_path(request.path, allowed_roots=_WORKSPACE_ROOTS)
    except ValueError as exc:
        return FsReadResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            raw = await asyncio.to_thread(cmd.read_file_bytes, request.path)
        except IsADirectoryError:
            return FsReadResponse(
                error=FsError(
                    code=FsErrorCode.IS_A_DIRECTORY, message=f"Is a directory: {request.path} (use fs/ls to list it)"
                )
            )
        except FileNotFoundError:
            return FsReadResponse(error=FsError(code=FsErrorCode.NOT_FOUND, message=f"No such file: {request.path}"))
        try:
            text = raw.decode("utf-8")
        except UnicodeDecodeError:
            if len(raw) > READ_MAX_OUTPUT_BYTES:
                return FsReadResponse(
                    error=FsError(
                        code=FsErrorCode.TOO_LARGE,
                        message=f"Binary file exceeds maximum preview size of {READ_MAX_OUTPUT_BYTES} bytes",
                    )
                )
            return FsReadResponse(content=base64.b64encode(raw).decode("ascii"), encoding="base64")
        if not text:
            return FsReadResponse(content="System reminder: File exists but has empty contents", encoding="utf-8")
        lines = text.splitlines()
        page = lines[request.offset : request.offset + request.limit]
        if request.offset and not page:
            return FsReadResponse(
                error=FsError(
                    code=FsErrorCode.INVALID_OFFSET,
                    message=f"Line offset {request.offset} exceeds file length ({len(lines)} lines)",
                )
            )
        content = "\n".join(page)
        encoded = content.encode("utf-8")
        end_line = request.offset + len(page)
        truncated = len(encoded) > READ_MAX_OUTPUT_BYTES
        if truncated:
            marker_bytes = len(READ_TRUNCATION_MARKER.encode("utf-8"))
            cut = encoded[: READ_MAX_OUTPUT_BYTES - marker_bytes].decode("utf-8", errors="ignore")
            content = cut + READ_TRUNCATION_MARKER
            # Newlines are separators, so the fragment after the last one is a partial line and is
            # excluded — understating the window never makes a resuming client skip source lines.
            end_line = request.offset + cut.count("\n")
        return FsReadResponse(
            content=content, encoding="utf-8", total_lines=len(lines), end_line=end_line, truncated=truncated
        )


@app.post("/session/{session_id}/fs/ls", responses=_fs_responses, name="List a workspace directory")
async def fs_ls(
    http_request: Request, session_id: str, request: FsLsRequest, api_key: str = Depends(get_api_key)
) -> FsLsResponse:
    try:
        _validate_workspace_dir(request.path)
    except ValueError as exc:
        return FsLsResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            entries = await asyncio.to_thread(cmd.list_dir, request.path)
        except FileNotFoundError:
            return FsLsResponse(error=FsError(code=FsErrorCode.NOT_FOUND, message=f"No such directory: {request.path}"))
        except NotADirectoryError:
            return FsLsResponse(
                error=FsError(code=FsErrorCode.NOT_A_DIRECTORY, message=f"Not a directory: {request.path}")
            )
        except PermissionError:
            return FsLsResponse(
                error=FsError(code=FsErrorCode.PERMISSION_DENIED, message=f"Permission denied: {request.path}")
            )
        except RuntimeError as exc:
            logger.exception("fs_ls failed for %s", request.path)
            return FsLsResponse(error=FsError(code=FsErrorCode.EXEC_FAILED, message=str(exc)))
        return FsLsResponse(entries=[FsEntry(path=p, is_dir=d) for p, d in entries])


@app.post("/session/{session_id}/fs/grep", responses=_fs_responses, name="Grep workspace files")
async def fs_grep(
    http_request: Request, session_id: str, request: FsGrepRequest, api_key: str = Depends(get_api_key)
) -> FsGrepResponse:
    try:
        _validate_workspace_dir(request.path)
    except ValueError as exc:
        return FsGrepResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            excludes = _merge_excludes(request.exclude)
            matches = await asyncio.to_thread(cmd.grep, request.pattern, request.path, request.glob, excludes)
        except FileNotFoundError:
            return FsGrepResponse(error=FsError(code=FsErrorCode.NOT_FOUND, message=f"No such path: {request.path}"))
        except PermissionError:
            return FsGrepResponse(
                error=FsError(code=FsErrorCode.PERMISSION_DENIED, message=f"Permission denied: {request.path}")
            )
        except GrepPatternError as exc:
            return FsGrepResponse(error=FsError(code=FsErrorCode.INVALID_PATTERN, message=str(exc)))
        except (RuntimeError, ValueError) as exc:
            # ValueError here is unexpected (a bad pattern is the GrepPatternError above) — log it
            # rather than silently relabel it ``invalid_pattern`` and mislead the model.
            logger.exception("fs_grep failed for %s", request.path)
            return FsGrepResponse(error=FsError(code=FsErrorCode.EXEC_FAILED, message=str(exc)))
        truncated = len(matches) > _GREP_MATCH_CAP
        capped = matches[:_GREP_MATCH_CAP]
        return FsGrepResponse(matches=[FsGrepMatch(path=p, line=n, text=t) for p, n, t in capped], truncated=truncated)


@app.post("/session/{session_id}/fs/glob", responses=_fs_responses, name="Glob workspace files")
async def fs_glob(
    http_request: Request, session_id: str, request: FsGlobRequest, api_key: str = Depends(get_api_key)
) -> FsGlobResponse:
    try:
        _validate_workspace_dir(request.path)
    except ValueError as exc:
        return FsGlobResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    # glob.translate treats malformed bracket classes as literals (shell-like), so this never raises.
    regex = _glob_to_regex(request.pattern)
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            excludes = _merge_excludes(request.exclude)
            all_entries = await asyncio.to_thread(cmd.find_paths, request.path, excludes)
        except FileNotFoundError:
            return FsGlobResponse(
                error=FsError(code=FsErrorCode.NOT_FOUND, message=f"No such directory: {request.path}")
            )
        except NotADirectoryError:
            return FsGlobResponse(
                error=FsError(code=FsErrorCode.NOT_A_DIRECTORY, message=f"Not a directory: {request.path}")
            )
        except PermissionError:
            return FsGlobResponse(
                error=FsError(code=FsErrorCode.PERMISSION_DENIED, message=f"Permission denied: {request.path}")
            )
        except RuntimeError as exc:
            logger.exception("fs_glob failed for %s", request.path)
            return FsGlobResponse(error=FsError(code=FsErrorCode.EXEC_FAILED, message=str(exc)))
        prefix = f"{request.path.rstrip('/')}/"
        matched = [
            FsEntry(path=p, is_dir=d)
            for (p, d) in all_entries
            if p.startswith(prefix) and regex.match(p.removeprefix(prefix))
        ]
        matched.sort(key=lambda e: e.path)
        return FsGlobResponse(matches=matched)


@app.post("/session/{session_id}/fs/edit", responses=_fs_responses, name="Edit a workspace file")
async def fs_edit(
    http_request: Request, session_id: str, request: FsEditRequest, api_key: str = Depends(get_api_key)
) -> FsEditResponse:
    try:
        _validate_sandbox_path(request.path, allowed_roots=_WORKSPACE_ROOTS)
    except ValueError as exc:
        return FsEditResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            count = await asyncio.to_thread(
                cmd.edit_file,
                request.path,
                request.old,
                request.new,
                request.replace_all,
                allowed_roots=_WORKSPACE_ROOTS,
            )
        except IsADirectoryError:
            return FsEditResponse(
                error=FsError(code=FsErrorCode.IS_A_DIRECTORY, message=f"Is a directory: {request.path}")
            )
        except FileNotFoundError:
            return FsEditResponse(error=FsError(code=FsErrorCode.NOT_FOUND, message=f"No such file: {request.path}"))
        except UnicodeDecodeError:
            return FsEditResponse(
                error=FsError(code=FsErrorCode.NOT_A_TEXT_FILE, message=f"Not a text file: {request.path}")
            )
        except ValueError as exc:
            msg = str(exc)
            code = (
                FsErrorCode.MULTIPLE_OCCURRENCES if msg.startswith("String appears") else FsErrorCode.STRING_NOT_FOUND
            )
            return FsEditResponse(error=FsError(code=code, message=msg))
        return FsEditResponse(occurrences=count)


@app.post("/session/{session_id}/fs/delete", responses=_fs_responses, name="Delete a workspace file")
async def fs_delete(
    http_request: Request, session_id: str, request: FsDeleteRequest, api_key: str = Depends(get_api_key)
) -> FsDeleteResponse:
    try:
        _validate_sandbox_path(request.path, allowed_roots=_WORKSPACE_ROOTS)
    except ValueError as exc:
        return FsDeleteResponse(error=FsError(code=FsErrorCode.INVALID_PATH, message=str(exc)))
    async with _workspace_executor(http_request, session_id) as cmd:
        try:
            removed = await asyncio.to_thread(cmd.delete_file, request.path)
        except IsADirectoryError:
            return FsDeleteResponse(
                error=FsError(code=FsErrorCode.IS_A_DIRECTORY, message=f"Is a directory: {request.path}")
            )
        except RuntimeError as exc:
            logger.exception("fs_delete failed for %s", request.path)
            return FsDeleteResponse(error=FsError(code=FsErrorCode.EXEC_FAILED, message=str(exc)))
        return FsDeleteResponse(removed=removed)


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(
        "daiv_sandbox.main:app",
        host=settings.HOST,
        port=settings.PORT,
        log_config=LOGGING_CONFIG,
        reload=settings.ENVIRONMENT == "local",
        reload_dirs=["daiv_sandbox"],
    )
