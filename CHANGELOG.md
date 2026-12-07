# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Security

- Sentry error events no longer carry stack-frame local variables. They were sent filtered only by variable name, so the egress CA private key and the plaintext secret header values injected by the egress proxy (git tokens, for example) reached Sentry under names like `ca_combined` and `config_bytes`. Frame variables are now off whether `DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII` is `False` or `True`. **Rotate the egress CA and any egress secrets** if your Sentry project may hold events from an earlier release.

### Changed

- The service image is now built on Debian trixie (`python:3.14.7-slim-trixie`) instead of bookworm. Its OpenSSL goes from 3.0 to 3.5, so the service's outbound TLS connections (Sentry, Redis over `rediss://`, a Docker daemon reached over TLS) now offer hybrid post-quantum key exchange (`X25519MLKEM768`), and fall back to `X25519` for servers that don't support it. See `QUANTUM_SAFE.md`.
- Bumped `fastapi[standard]` to 0.165.2 (no behavioral impact; basic route usage only), `ipython` to 9.19.1 (not imported at runtime; interactive-shell convenience), `pydantic` to 2.14.4, `pydantic-settings` to 2.16.4 (hardens `secrets_dir` reading; `/run/secrets` entries are plain files), `redis` to 8.2.0 (its client-side caching, cluster-routing and OCSP breaking changes are unused; only basic key/value and locks), `ruff` to 0.17.6, `pyproject-fmt` to 2.31.4, `pytest-env` to 1.9.0, `prek` to 0.6.1, and `pyopenssl` to 26.5.1.
- Migrated `sentry-sdk` to 3.0.2. 3.0 removed the `enable_logs`, `profiles_sample_rate` and `send_default_pii` `init()` options (passing them now raises `TypeError`); the call now uses `data_collection` instead. The `DAIV_SANDBOX_SENTRY_ENABLE_LOGS` and `DAIV_SANDBOX_SENTRY_PROFILES_SAMPLE_RATE` settings are removed (no 3.0 equivalent; the logs API works without a flag and profiling stays off unless `profile_session_sample_rate` is configured). `DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII` is kept; `False` (the default) reproduces the former `send_default_pii=False` via the `data_collection` block. **Breaking change** — remove the two dropped env vars from your deployment.

### Fixed

- Every browser start failed with `503 browser image unavailable` once the browser image was removed from the host (for example by `docker system prune --all`), while `GET /-/capabilities/` kept reporting `{"browser": true}`. A start that finds the image missing now pulls it, and a failed pull is logged.
- A resumed session's first command could fail with `Couldn't connect to server`: a warm-stopped egress sidecar was restarted and its address handed out before the proxy was listening. The restart now waits until the proxy accepts connections, for up to `DAIV_SANDBOX_EGRESS_PROXY_START_TIMEOUT_SECONDS` (new, default `20`).

## [0.6.0] - 2026-11-17

### Added

- A headless browser per session, for DAIV's browser tools: `POST /session/{id}/browser/` starts it, `DELETE /session/{id}/browser/` saves its open tabs and stops it, and `WS /session/{id}/browser/cdp` tunnels to its DevTools port. It reaches the sandbox's loopback through `daiv-relay` and everything else through the session's egress proxy. `GET /-/capabilities/` reports `{"browser": true}` once the browser image is present. New settings: `DAIV_SANDBOX_BROWSER_IMAGE` (default `ghcr.io/srtab/daiv-sandbox-browser:0.6.0`) and `DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS` (default `20`). Each running browser takes about 300 MB.
- `path_prefix` on egress rules, to scope a rule (and its injected secret) to request paths under a prefix, so one host can carry a different credential per repository. **Upgrade note:** if you override `DAIV_SANDBOX_EGRESS_PROXY_IMAGE`, update it together with the service; an older sidecar ignores `path_prefix` and applies the rule to every path.
- `repos_archive` on `POST /session/{id}/seed/`, extracted into `/workspace/repos`, for sessions spanning several repositories.
- `timed_out` field on run-command results.
- Egress config installs and sidecar policy reloads are logged with a digest of the config, so a refresh can be traced end to end.

### Changed

- `POST /session/{id}/seed/` returns `200` with the list of extracted archives (`{"seeded": [...]}`) instead of `204`. **Breaking change**
- A timed-out command's `output` keeps what it printed before it was killed, followed by `Command timed out after {N}s and was killed.`. Detect timeouts with `timed_out` rather than the message.
- Sandboxes run with Docker's init as PID 1, so orphaned processes are reaped.
- `DAIV_SANDBOX_SESSION_GRACE_SECONDS` defaults to 6h (was 12h) and `DAIV_SANDBOX_MAX_STOPPED_SESSIONS` to `30` (was `50`).
- `DAIV_SANDBOX_EGRESS_PROXY_IMAGE` defaults to `ghcr.io/srtab/daiv-sandbox-egress:0.6.0` (was `:latest`). The sidecar image is pulled only when missing, so a cached `:latest` kept an upgraded service on the old sidecar. `make build-egress-proxy` now tags its build `:dev`.
- Bumped `fastapi[standard]` to 0.163.1 (no behavioral impact; basic route usage only), `pydantic-settings` to 2.16.3 (extends `secrets_dir` symlink hardening to plain `SecretsSettingsSource`; safe — `/run/secrets` entries are plain files), `sentry-sdk` to 2.75.0 (no changes to `init`/`dsn`/`enable_logs`/sample rates/`send_default_pii`), `ruff` to 0.17.5, `pytest-asyncio` to 1.5.0, and `prek` to 0.5.11.

### Fixed

- Files written by `fs/write` and `fs/edit` are dated with the current time, and seeded files keep the mtime their archive carries. They were all dated 1970-01-01, so a same-size edit left Python running stale `.pyc` bytecode and `make` missed changes.
- A command that exceeds its `timeout` is killed with every process it started; it used to keep running after the response, alongside the session's next request.
- With `intercept="credentialed"`, a host is intercepted when any of its rules injects a secret or restricts methods, not only the first matching one.
- Requests to `localhost`, `127.0.0.1` and `::1` from an egress sandbox no longer go through the proxy and fail with `502`.
- The README's CA generation command adds the `keyUsage` extension that Python 3.13+ requires. **Upgrade note:** regenerate a CA created with the old command.
- `PUT /session/{id}/egress/` takes effect on the running sidecar; refreshed credentials were ignored.
- The egress proxy recovers once a valid config arrives after one that failed to parse, instead of denying all traffic until the container is recreated.
- Closing a session without `force` releases its internal Docker network, so warm-stopped sessions no longer exhaust Docker's address pools and fail new egress sessions with `503`.
- Retrying `POST /session/{id}/seed/` after a `422` no longer keeps files from the failed attempt.

### Security

- The egress proxy evaluates its policy against the connection's real destination rather than the `Host` header, which let a request to another host receive a credential.
- Requests with a body over 256 KiB no longer bypass the egress policy.
- The egress proxy no longer injects a secret into a request another origin's page sent (`Sec-Fetch-Site` `cross-site` or `same-site`, or a foreign `Origin`), and the session's browser gets secrets only over `https`. **Upgrade note:** the browser rule needs the egress sidecar and browser images from this release.

## [0.5.0] - 2026-09-01

### Added

- `PUT /session/{id}/egress/` refreshes a live session's egress policy and secrets (e.g. a rotated git token) without recreating the container. The sidecar hot-reloads its config; the CA is unaffected.
- `POST /session/{id}/seed/` — one-shot per session (409 if re-seeded), accepts archives as `multipart/form-data` fields (`repo_archive`, `skills_archive`). At least one field must be provided; `repo_archive` extracts into `/workspace/repo` and `skills_archive` into `/workspace/skills`. Replaces the former `RunRequest.archive` flow for establishing initial session state. **Breaking change**
- `POST /session/{id}/fs/{op}` — Python-free workspace file operations (`ls`, `read`, `grep`, `glob`, `write`, `edit`, `delete`) that act anywhere under `/workspace`. `read` paginates text with `offset`/`limit` and returns binary as base64, reporting the page's line window (`total_lines`, the last _complete_ line as `end_line`, and `truncated` when the 512000-byte cap cut the body) so a paging client resumes from server-side truth instead of counting the returned text; `grep` searches with a regular expression (POSIX extended / ERE), reports an invalid pattern via the `invalid_pattern` error code, and caps results at 200 matches (setting `truncated` when more were found); `glob` supports `*`, `**`, `?`, and `[abc]`.
- `GET /session/{id}/` — returns `204` if the session's container exists (restarting it if stopped, warming it for reuse) or `404` if it does not.
- `?force=true` query parameter on `DELETE /session/{id}/` to remove the container immediately instead of stopping it.
- Background session reaper that removes stopped containers `DAIV_SANDBOX_SESSION_GRACE_SECONDS` after they stopped (default 12h), with an LRU cap of `DAIV_SANDBOX_MAX_STOPPED_SESSIONS` retained stopped containers (default 50). It also removes _running_ sessions that no request has touched for `DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS` (default 4h; `0` disables), which reclaims a session whose `DELETE /session/{id}/` never arrived — a killed worker, a redeploy mid-run or a crashed job would otherwise leave the container and its egress proxy running indefinitely, since every other sweep considers only stopped containers. Idle reaping requires `DAIV_SANDBOX_REDIS_URL`: it relies on per-session activity records, and on the per-session lock to never remove a session with a request in flight. Each operation refreshes the record when it finishes as well as when it starts, so a command that outlasts the idle window is not reaped the moment it succeeds. A running session whose activity is unknown — no record yet (e.g. one predating this feature), or a record that could not be read — is given a full idle window instead of being removed. Configurable via `DAIV_SANDBOX_REAPER_ENABLED`, `DAIV_SANDBOX_REAPER_INTERVAL_SECONDS`, and `DAIV_SANDBOX_STOP_TIMEOUT_SECONDS`.
- `timeout` parameter on the run-commands request to set a per-command execution timeout in seconds, overriding the `DAIV_SANDBOX_COMMAND_TIMEOUT` server default. Commands that exceed the timeout are terminated with exit code `124` and remaining commands are skipped.
- `DAIV_SANDBOX_COMMAND_TIMEOUT` setting to configure a server-wide default per-command timeout (default `0`, no timeout).
- Optional Redis-backed per-session locking (`DAIV_SANDBOX_REDIS_URL`) to prevent concurrent requests from racing on the same session across replicas; a busy session returns `409 Conflict`. Tunable via `DAIV_SANDBOX_SESSION_LOCK_TTL_SECONDS`, `DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS`, and `DAIV_SANDBOX_SESSION_LOCK_REFRESH_SECONDS`.
- `scripts/dump_schemas.py` to export request/response JSON schemas for downstream `daiv` consumers.
- `DAIV_SANDBOX_NETWORK` setting: the egress sidecar's upstream NIC joins this Docker network for outbound connectivity (falling back to Docker's default bridge when unset). The sidecar is the only container attached to it — sessions reach the internet solely through the egress proxy when a `POST /session/` request carries an `egress` block. Sessions without an `egress` block stay isolated (`network_mode=none`).
- Per-session **egress proxy**, provisioned at session create time via the `egress` block on `POST /session/`. A session with an `egress` block is built as a triad — an `internal` Docker network (no gateway), a `mitmproxy` sidecar dual-homed on that internal network and an egress-side network, and the sandbox attached only to the internal network — so the sandbox reaches the internet solely through the sidecar. Egress is enabled by configuring the shared CA (`DAIV_SANDBOX_EGRESS_CA_CERT_FILE` + `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`); a `POST /session/` carrying an `egress` block on a deployment without the CA is rejected with `400` (and a transient failure bringing the proxy up returns `503`), and there is no direct-network attach that bypasses the proxy. A `POST /session/` with an `egress` block whose policy has no rules (deny-default, no rules) is rejected with `422`. Triads orphaned by a crash mid-start are reclaimed by the background reaper. A non-force `DELETE /session/{id}/` stops the sidecar alongside the sandbox (freeing the idle proxy's memory) but preserves the proxy container and network for warm reuse; the sidecar is warm-restarted on the next command or on `PUT /session/{id}/egress/`, and force close or the reaper tears the whole triad down. The sidecar enforces an allow/deny policy (default-deny allowlist or accept-all), configurable `intercept` mode (`all` to MITM every connection, `credentialed` to MITM only hosts that inject credentials and tunnel the rest untouched), optional per-host HTTP-method limits, and **credential injection**, so GitHub/GitLab/custom tokens live in the proxy and never enter the container. Per-host method limits (`methods` set to anything other than `["*"]`) cause that host to be intercepted (MITM'd) regardless of the `intercept` mode, so the method can be enforced after TLS termination; these hosts require the shared CA (installed automatically). New settings: `DAIV_SANDBOX_EGRESS_PROXY_IMAGE`, `DAIV_SANDBOX_EGRESS_PROXY_PORT`, `DAIV_SANDBOX_EGRESS_PROXY_RUNTIME`, `DAIV_SANDBOX_EGRESS_PROXY_NETWORK`, `DAIV_SANDBOX_EGRESS_PROXY_MEMORY_BYTES`, `DAIV_SANDBOX_EGRESS_PROXY_CPUS`, `DAIV_SANDBOX_EGRESS_CA_CERT_FILE`, `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`. The proxy intercepts TLS, so a shared CA cert is installed into every egress sandbox; cert-pinned clients won't work through it, and SSH-based git and other non-HTTP egress are out of scope.

### Changed

- Bumped `ipython` to 9.17.0 (no backwards-incompatible changes; not imported by the app), `pydantic` to 2.13.5, `sentry-sdk` to 2.68.1 (2.68.0 makes `enable_logs`/`enable_metrics` no-op; non-impacting here since `SENTRY_ENABLE_LOGS` defaults to `False` and no `sentry_sdk.logger` API is used), `ruff` to 0.16.5, `pyproject-fmt` to 2.29.0 (formatting refinement; no reformatting of `pyproject.toml`), `prek` to 0.5.0 (breaking changes checked — no `@`-prefixed group names, `PREK_MAX_CONCURRENCY`, `init-template-dir`, or `auto-update` in use), `docker` to 7.2.0, `mypy` to 2.3.1, `pyopenssl` to 26.4.0 (pulls `cryptography` 50.0.0), `pytest-env` to 1.7.0, `fastapi[standard]` to 0.141.1 (pulls `starlette` 1.6.0, `uvicorn` 0.52.1), `pydantic-settings` to 2.15.0 (hardens `secrets_dir` symlink handling), and `redis` to 8.1.0.
- The egress sidecar now streams message bodies larger than 256KB (`stream_large_bodies`) instead of buffering them whole in memory. Large transfers through the proxy (git packfiles, concurrent wheel downloads) previously accumulated as full-body buffers and parked the sidecar's RSS at the peak (400MB+ observed); the egress addon never inspects bodies, so streaming is behavior-neutral.
- Network access is now requested by supplying an `egress` policy block on `POST /session/`; omitting it isolates the sandbox (`network_mode=none`). There is no longer a separate `POST /session/{id}/egress/` endpoint, and `network_enabled` has been removed from the start-session request. **Breaking change**
- `DELETE /session/{id}/` now _stops_ the container instead of removing it, preserving it for warm reuse; it is reclaimed later by the reaper, or immediately when `?force=true` is passed. **Breaking change** — the container is no longer removed on close by default.
- Unified the container filesystem under `/workspace` (`repo/`, `skills/`, `tmp/`). Repo archives now extract into `/workspace/repo`, skills into `/workspace/skills`, and commands run in `/workspace/repo`. **Breaking change** — paths moved from `/repo` and `/skills`.
- Blocking Docker operations now run off the async event loop, so multiple sessions can be served in parallel.
- Archive sanitization and the container copy now stream end-to-end through a `SpooledTemporaryFile`; archives larger than 8 MiB no longer require a full in-memory copy on the server.
- Archive sanitization now synthesizes a sandbox-owned entry for every missing ancestor directory, so an uploaded tarball that omits directory entries no longer leaves intermediate directories owned by `root` (and unwritable by the sandbox user) after extraction.
- Archive sanitization now preserves in-tree relative symlinks instead of dropping every symlink, so repos that track symlinks no longer seed with a dirty git tree. Symlinks with absolute targets, targets resolving above the archive root (including chained-symlink escapes), members written through a symlinked directory, and same-name symlink/file collisions are still skipped. Skipped members are reported with a single high-severity summary log per archive.

### Removed

- Patch extraction. Removed the patch-extractor side-car container, the `extract_patch` parameter from the start-session request, the `patch` field from the run-commands response, and the `DAIV_SANDBOX_GIT_IMAGE` setting. Recover changes by running git (e.g. `git diff`, `git status`) inside `/workspace/repo` through the run-commands endpoint. **Breaking change**
- `RunRequest.archive`; initial session state is now established via `POST /session/{id}/seed/`. **Breaking change**
- `StartSessionRequest.ephemeral` and the `DAIV_SANDBOX_EPHEMERAL_SESSION_LABEL` mechanism. **Breaking change**
- `POST /session/{id}/egress/` endpoint removed. Egress policy is now provisioned at session create time via the `egress` block on `POST /session/`. **Breaking change**
- `StartSessionRequest.network_enabled` removed; pass an `egress` block instead for network access, or omit `egress` for an isolated sandbox. **Breaking change**
- `EgressConfigResponse` schema removed (was `{"ok": true}` — no longer needed). **Breaking change**

### Fixed

- Pipeline exit codes were masked by the last command; commands now run with `pipefail` enabled so a failing stage in a pipeline (e.g. `cmd1 | cmd2`) correctly propagates a non-zero exit code.
- Invalid bytes in a command's output raised `UnicodeDecodeError`; such bytes are now replaced with U+FFFD instead of failing the request.
- Egress proxy now self-heals: the sidecar carries a bounded `on-failure` restart policy and is warm-restarted when its internal IP is resolved, so a session no longer loses egress permanently after the proxy is OOM-killed or lost to a daemon restart while the sandbox stays warm.
- `POST /session/` carrying an `egress` block returned `503 Egress proxy failed to start` for every new session whenever the egress sidecar image was absent from the host — a fresh deployment, or the image reclaimed by an aggressive cleanup (`docker image prune -a`, `docker system prune -a`, `docker rmi`). The sidecar image is now pulled on demand and the container creation retried. A registry fault during that pull (unreachable registry, rate limit, no disk space) is reported as a pull failure naming the image, instead of resurfacing as the misleading `ImageNotFound` that docker-py's `images.pull` produces when it discards the daemon's error stream.

## [0.4.0] - 2026-02-22

### Added

- Added `memory_bytes` parameter to start session request to allow specifying the memory limit for the session.
- Added `cpus` parameter to start session request to allow specifying the CPU limit for the session.
- Added `network_enabled` parameter to start session request to allow specifying whether to enable network for the session.
- Added `environment` parameter to start session request to allow passing environment variables to the container at startup.
- Added `RUN_UID` and `RUN_GID` settings to control which user the sandbox runs commands as.
- Added integration tests to the project.

### Changed

- Upgraded Python from 3.14.0 to 3.14.2.
- Improved patch extraction performance by using shared Docker volumes instead of copying full workspace trees between containers.
- Changed run container command `sleep` time to 1 hour to avoid containers being removed too early for long running agents.
- Sandbox commands now run as a non-root user by default.
- Hardened archive extraction to reject unsafe archive contents and prevent extraction outside sandbox directories.
- Changed `persist_workdir` parameter to `ephemeral` in start session request. **Breaking change**
- Migrated pre-commit hook runner to `prek`.
- Updated documentation to reflect the new changes.
- Sandbox filesystem root changed from `/archives` to `/repo`.

### Fixed

- Fixed home directory permissions to allow tools like `uv` to write to user cache and config directories.

### Removed

- Removed support for starting sessions from Dockerfile content; sessions must use `base_image`. **Breaking change**
- Removed `workdir` parameter from start session request. **Breaking change**

## [0.3.1] - 2025-12-13

### Changed

- Standardized sandbox filesystem root to `/archives` for all containers, removing dependency on base image WORKDIR.
- Removed image inspection logic (`_inspect_image` method and `ImageAttrs` usage in sessions).
- Updated permission normalization to use `chmod` instead of `chown`, improving compatibility with non-root users.
- Fixed patch extraction logic to correctly handle `None` workdir by treating it as "." relative to archive root.

## [0.3.0] - 2025-12-12

### Added

- Added `AGENTS.md` file to the project.
- Added `SENTRY_ENABLE_LOGS`, `SENTRY_TRACES_SAMPLE_RATE`, `SENTRY_PROFILES_SAMPLE_RATE`, and `SENTRY_SEND_DEFAULT_PII` settings to configure Sentry.

### Changed

- Moved `extract_patch` to start session request to avoid starting a patch extractor side-car container if not needed. **Breaking change**
- `extract_patch` parameter now forces the archive to be a git repository. **Breaking change**
- Migrated project from Python 3.12 to Python 3.14. **Breaking change**
- Updated dependencies.
- Replaced `SENTRY_ENABLE_TRACING` setting with `SENTRY_TRACES_SAMPLE_RATE` and `SENTRY_PROFILES_SAMPLE_RATE`. **Breaking change**

### Fixed

- Fixed `.daiv.yml` schema to the newer version of `daiv`.

## [0.2.0] - 2025-08-31

### Added

- Added `extract_patch` parameter to allow extracting a patch with the changes made by the executed commands.
- Added `fail_fast` parameter to allow stopping execution immediately if any command fails.
- Added build and push the Docker image to GitHub Container Registry on push to main branch.

### Changed

- Changed run commands endpoint to use session like endpoints. Now it's possible to run multiple commands through multiple requests using the same session. **Breaking change.**
- The response of the run commands endpoint now contains the patch of the changes made by the executed commands, instead of the full archive with the changed files. **Breaking change.**
- Updated documentation in `README.md` to reflect the new changes.
- Ignored `directory "/run/secrets" does not exist` warning.
- Updated dependencies.

### Fixed

- Fixed logging configuration to avoid logging health check requests to the console.

### Removed

- Removed support to run arbitrary code. **Breaking change.**

## [0.1.1] - 2025-05-13

### Changed

- Migrated `pyproject.toml` to use standard dev dependencies group declaration.
- Updated urls declared in `pyproject.toml` to use standard labels.
- Updated sensible `pydantic` settings to use `SecretStr` to avoid exposing sensitive information.

## [0.1.0] - 2025-04-29

### Added

- Added `CONTRIBUTING.md` file to provide guidelines for contributing to the project.

### Changed

- Changed Python base image from `python:3.12-slim` to `ghcr.io/astral-sh/uv:python3.12-bookworm-slim`.
- Migrated from pip to uv for Python package management.
- Removed separate dependency installation step and integrated it directly into the code execution process.
- Updated `run_code` method in `PythonLanguageManager` to accept dependencies as a parameter and incorporate them directly into the code file using uv's script dependencies format.

### Fixed

- Sometimes the container was not running even when open was called, causing issues when trying to do operations on it. Now the container is ensured to be running before any operation is done.

## [0.1.0-rc.10] - 2024-12-30

### Changed

- Moved `LANGUAGE_BASE_IMAGES` from `daiv_sandbox/main.py` to `daiv_sandbox/languages.py`.

### Fixed

- Changed strategy to determine where the run will execute inside the container. Now the default user and working directory are considered to avoid privileges issues.

## [0.1.0-rc.9] - 2024-12-27

### Fixed

- Fixed issue when images have limited privileges.

### Chore:

- Updated dependencies:
  - `ipython` from 8.30 to 8.31
  - `pydantic` from 2.10.3 to 2.10.4
  - `pydantic-settings` from 2.6.1 to 2.7.0
  - `ruff` from 0.8.2 to 0.8.4
  - `mypy` from 1.13.0 to 1.14.0

## [0.1.0-rc.8] - 2024-12-27

### Added

- Added `HOST` and `PORT` settings to allow overriding the host and port of the service.
- Added `LOG_LEVEL` setting to allow overriding the log level of the service.

### Fixed

- Fixed logging configuration for `daiv_sandbox` logger, no logs where being written to the console.
- Fixed `SENTRY_ENABLE_TRACING` setting to be a boolean or an integer.

## [0.1.0-rc.7] - 2024-12-16

### Added

- Added `ping` method to `SandboxDockerSession` to check if the Docker client is responding.

### Changed

- Changed `health` endpoint to check if the Docker client is responding and avoid starting the service if it is not responding.
- Changed default `DOCKER_GID` to `991`.

## [0.1.0-rc.6] - 2024-12-12

### Added

- Added `SENTRY_ENABLE_TRACING` configuration to enable Sentry tracing.
- Added `EXPOSE 8000` to the `Dockerfile` to explicitly expose the port.

### Changed

- Updated dependencies:
  - `ipython` from 8.29 to 8.30
  - `pyopenssl` from 24.2.1 to 24.3.0
  - `ruff` from 0.8.0 to 0.8.2

## [0.1.0-rc.5] - 2024-12-11

### Added

- Added `Dockerfile` args to allow overriding the application UID and GID, and docker GID.

### Fixed

- Fixed the `Dockerfile` to create the `app` user with the correct group and user IDs to avoid permission issues.
- Fixed the `Dockerfile` to create the `docker` group with the correct GID to allow the `app` user to access the docker socket.

## [0.1.0-rc.4] - 2024-12-07

### Added

- Added `HEALTHCHECK` to the `Dockerfile`.

### Fixed

- Fixed `Dockerfile` to create the `app` user with the correct home directory defined.

### Changed

- Changed `/health/` endpoint to `/-/health/`.
- Changed `/version/` endpoint to `/-/version/`.

## [0.1.0-rc.3] - 2024-12-07

### Changed

- Improved `Dockerfile` for production use.
- Updated dependencies:
  - `fastapi`;
  - `pydantic`;
  - `sentry-sdk`.

### Fixed

- Fixed issue on `run_id` being passed as an `UUID` to the `SandboxDockerSession` class instead of a `str`.
- Fixed missing `curl` dependency on `Dockerfile` for healthcheck.

## [0.1.0-rc.2] - 2024-11-26

### Added

- Added endpoint to run python code.

### Changed

- Improved `README.md` to include required security configuration options to use `gVisor` as the container runtime.
- Changed folder where runs are stored to `/runs` instead of `/tmp`.
- Changed `execute_command` to extract changed files even if the command fails.
- Changed `execute_command` to allow conditionally extracting changed files.
- Renamed `ForbiddenError` to `ErrorMessage` to be more generic.
- Updated dependencies:
  - `ruff` from 0.7.4 to 0.8.0
  - `pydantic` from 2.10.0 to 2.10.2
  - `sentry-sdk` from 2.18.0 to 2.19.0

### Removed

- Removed `mounts` parameter from `SandboxDockerSession` because it was not being used.

## [0.1.0-rc.1] - 2024-11-20

### Added

- Added logging to the application.
- Added `__version__` to the project.
- Added `health` endpoint to check if the service is healthy.
- Added `version` endpoint to get the version of the service.
- Added API Key authentication to command run endpoint.
- Added more metadata to the OpenAPI schema.
- Added support to pass a `workdir` to the command run endpoint.
- Added to settings `KEEP_TEMPLATE` to allow keeping image templates after command execution.
- Added to settings `RUNTIME` to allow choosing the container runtime.

### Changed

- Changed `Pydantic` models to specific `schemas.py` file.
- Changed way to declare `root_path` of endpoints to be more maintainable.
- Changed the way to extract changed files from the container, now it returns changed files by the executed command.
- Changed `README.md` to include usage examples, security information and configuration options.
- Changed `settings` to support loading secrets from `/run/secrets` directory.
- Changed `settings` to prefix all environment variables with `DAIV_SANDBOX_`.
- Moved `ipython` dependency to `dev-dependencies`.

### Removed

- Removed `--workers` from the `CMD` in the `Dockerfile` to allow scaling using docker replicas.
- Removed `PROJECT_NAME` from the configuration.
- Removed `get-docker-secret` dependency.
- Removed `python-decouple` dependency.
- Removed `python-multipart` dependency.

### Fixed

- Fixed issue on command quoting using `shlex.quote`, which was causing double quoting of the command.
- Fixed issue on extracting changed files from the container, it was returning a `tar` inside another `tar`.
- Fixed Docker image with `latest` tag not being pushed to the repository.

## [0.1.0-alpha.2] - 2024-11-18

### Changed

- Changed `execute_command` method to use `/bin/sh -c` to properly handle shell quoting.

### Fixed

- Fixed issue extracting changed files from the container when command exited with non-zero code.
- Fixed `containers.run` method to use `tty=True` to properly handle interactive sessions.

## [0.1.0-alpha] - 2024-11-16

### Added

- Initial release of the daiv-sandbox project.
- Implemented core functionalities for sandbox sessions using Docker.
- Added API endpoint to run commands in a sandboxed container.

[Unreleased]: https://github.com/srtab/daiv-sandbox/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/srtab/daiv-sandbox/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/srtab/daiv-sandbox/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/srtab/daiv-sandbox/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/srtab/daiv-sandbox/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/srtab/daiv-sandbox/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/srtab/daiv-sandbox/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.10...v0.1.0
[0.1.0-rc.10]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.9...v0.1.0-rc.10
[0.1.0-rc.9]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.8...v0.1.0-rc.9
[0.1.0-rc.8]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.7...v0.1.0-rc.8
[0.1.0-rc.7]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.6...v0.1.0-rc.7
[0.1.0-rc.6]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.5...v0.1.0-rc.6
[0.1.0-rc.5]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.4...v0.1.0-rc.5
[0.1.0-rc.4]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.3...v0.1.0-rc.4
[0.1.0-rc.3]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.2...v0.1.0-rc.3
[0.1.0-rc.2]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-rc.1...v0.1.0-rc.2
[0.1.0-rc.1]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-alpha.2...v0.1.0-rc.1
[0.1.0-alpha.2]: https://github.com/srtab/daiv-sandbox/compare/v0.1.0-alpha...v0.1.0-alpha.2
[0.1.0-alpha]: https://github.com/srtab/daiv-sandbox/releases/tag/v0.1.0-alpha
