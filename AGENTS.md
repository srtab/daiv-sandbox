# AGENTS.md

This file provides guidance to agents when working with code in this repository.

## Overview

`daiv-sandbox` is the code/commands executor for [DAIV](https://github.com/srtab/daiv) agents — a
FastAPI service that runs untrusted commands and file operations inside per-session Docker containers,
optionally hardened with gVisor (`runsc`). Stack: Python 3.14, FastAPI, Docker SDK, Pydantic, `uv`.

## Commands (verified in `Makefile`)

```bash
make test                # uv run --all-extras pytest -s tests  (unit + integration)
make lint                # ruff check + format + sidecar 3.13 parse check  (CI gate)
make lint-typing         # mypy on daiv_sandbox/  (not a CI gate)
make run                 # fastapi dev on :8888 --reload
make build-egress-proxy  # builds the mitmproxy sidecar image
```

- Single test: `uv run --all-extras pytest -s tests/unit_tests/test_main.py -k "test_name"`
- Unit only (no Docker): `uv run --all-extras pytest -s tests/unit_tests`
- `tests/integration_tests/` needs a Docker daemon. `pytest-env` sets `DAIV_SANDBOX_API_KEY=notsosecret`.
- See `README.md` for the full settings table; `DAIV_SANDBOX_API_KEY` is required.

## Architecture (high-leverage only)

- **Two Docker contexts, do not conflate them.** The FastAPI service container (`Dockerfile`, runs as
  `app`, owns the host Docker socket) is separate from the **sandbox** container it manages per
  session. `settings.RUN_UID/RUN_GID` and the gVisor runtime apply to the sandbox, not the service.
- **One session = one long-lived sandbox container.** The `session_id` returned to clients **is the
  container id**. `_get_container()` restarts a stopped container on access (warm reuse); `DELETE`
  stops it (preserves the writable layer) unless `?force=true`; the **reaper** (`reaper.py`) later
  removes stopped containers. See `daiv_sandbox/sessions.py` and `daiv_sandbox/reaper.py`.
- **`/workspace/{repo,repos,skills,tmp}` is the single source of truth in the sandbox** (constants
  `SANDBOX_ROOT`, `EXTRA_REPOS_ROOT`, `SKILLS_ROOT`, `SCRATCH_ROOT` in `sessions.py`; `repos/<slug>/`
  holds the extra repositories of a multi-repo session; `SANDBOX_HOME` lives outside
  `/workspace` and holds the one-shot seed-guard marker). There is no server-side patch/diff — recover
  changes by running git inside `/workspace/repo`.
- **Egress is mandatory for network access, never direct.** Sessions without an `egress` block run
  with `network_mode=none`; sessions with one route through a per-session mitmproxy sidecar triad
  (network + sidecar + CA), managed by `daiv_sandbox/egress/manager.py`. Missing CA on the server →
  `400`; deny-default empty policy → `422`.

## Invariants / footguns

- **`egress/{addon,policy,constants}.py` run under Python 3.13 in the sidecar image, not 3.14.**
  They are copied verbatim by `egress_proxy/Dockerfile`. They must stay stdlib-only and free of
  3.14-only syntax (e.g. unparenthesized `except` tuples — PEP 758 is 3.14+). A 3.14-only construct
  is a `SyntaxError` under 3.13 that crashes the addon at import — and mitmproxy fails OPEN on a
  broken addon. `make lint-egress-sidecar` (part of `make lint`) byte-compiles them under 3.13 to
  catch this. This is the highest-leverage rule in the repo.
- **Sandbox containers always run non-root** (`RUN_UID:RUN_GID`); passing `user` to `_start_container`
  is rejected on purpose. `fs/*` defends a container trust boundary (gVisor / non-root), not a path
  prefix — `_validate_sandbox_path` is lexical and does not resolve symlinks.
- **Error-status contract is deliberate.** Missing session → `404`, except `DELETE /session/{id}/browser/`,
  which answers `200` with empty values so a teardown can call it unconditionally; Docker fault on
  restart/stop → `503` (`SessionUnavailableError`, or a browser `APIError`; retryable, **not** masked as 404); lock contention
  → `409`, and nothing else is `409` on an endpoint that takes the lock (a browser start whose
  extension archive is missing is `412`); auth → `403`; `egress` block without server-side CA →
  `400`; empty deny-default policy → `422`. Per-op `fs/*` outcomes (e.g. `not_found`, `is_a_directory`) live in the 200 body, not
  the HTTP status.
- **Run commands pipe through a portable `pipefail` wrapper** so pipeline exits aren't masked; per-
  command timeout is enforced via `asyncio.wait_for` (timed-out → exit `124`, remaining skipped).
- **Uploaded archives are sanitised** (`_sanitize_archive_stream` in `sessions.py`): symlinks,
  hardlinks, devices, FIFOs, absolute paths, and `..` are rejected; ownership is normalised to
  `RUN_UID/RUN_GID`; the stream spools through a `SpooledTemporaryFile`.
- **Ruff:** line length 120, target Python 3.14, `preview = true`. Update `CHANGELOG.md` (Keep a
  Changelog) for any user-facing/functional change. `make lint-fix` before committing.

## Cryptography (quantum-safe)

Status and open items: `QUANTUM_SAFE.md`. The repo has no app-level crypto today: TLS comes from the
service image's OpenSSL, the mitmproxy sidecar and Chromium.

- Never implement cryptographic primitives. If app-level crypto is ever needed, put it in one module that
  wraps a vetted library (pyca/cryptography>=48 on OpenSSL 3.5+) and import crypto libraries nowhere else.
- Key exchange must stay hybrid ML-KEM (`X25519MLKEM768`). Don't move any image (service `Dockerfile`,
  `egress_proxy/Dockerfile`, `browser/Dockerfile`) to an OpenSSL older than 3.5, don't pin a
  classical-only group list (`set_ecdh_curve`, mitmproxy `tls_ecdh_curve_client/server`, `GODEBUG=tlsmlkem=0`),
  and keep the classical fallback.
- Signatures: ML-DSA-65 (SLH-DSA for long-lived roots) where supported; otherwise classical behind an
  algorithm ID with `TODO(pqc)`.
- Symmetric: AES-256-GCM or ChaCha20-Poly1305. Hashes: SHA-384+ for new security uses (SHA-256 only where a
  protocol requires it). Passwords: argon2id. Randomness: `secrets` / OS CSPRNG only.
- Never use MD5, SHA-1, DES/3DES, RC4, ECB mode, TLS < 1.2, or RSA/ECDH/ECDSA/EdDSA in new code without a
  recorded reason.
- Every ciphertext, signature, wrapped key and stored public key carries a format version, algorithm ID and
  key ID. Readers accept an allow-list; unknown IDs fail closed. Never remove an algorithm from a reader in
  the change that stops writing it.
- Never read, print, commit, rotate or delete real keys or secrets (e.g. the egress CA). Write rotation steps
  in `QUANTUM_SAFE.md` instead.
- If something can't be post-quantum yet, leave `TODO(pqc): <what> — blocked on <library/version>` and add it
  to `QUANTUM_SAFE.md`.
