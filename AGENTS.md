# AGENTS.md

This file provides guidance to agents when working with code in this repository.

## Overview

`daiv-sandbox` is the code/commands executor for [DAIV](https://github.com/srtab/daiv) agents: a Go service that runs
untrusted commands and file operations inside per-session Docker containers, under gVisor (`runsc`) when the daemon
has it. Module `github.com/srtab/daiv-sandbox`, Go 1.27. The Python in `tests/`, `bench/` and `testinfra/` is the test
and benchmark harness (Python 3.14, `uv`). `docs/rewrite/` is the rewrite's record: leave it as it is.

## Commands (verified in `Makefile`)

**Go is not installed on the host.** Go targets run in `golang:1.27-trixie` through Docker; don't call `go` directly.

```bash
make test                     # go test -race ./...
make test-docker              # the Docker driver's tests against the host daemon (-tags docker); CI runs them on runc and runsc
make lint                     # check-names, golangci, check-dockerfiles, gofmt -l, go vet, daiv-agent deps, scripts under their Python (CI gate)
make golangci                 # golangci-lint alone, with the project's own rules (scripts/lint/rules.go)
make lint-fix                 # gofmt -w, ruff check --fix, ruff format
make unit                     # the harness's unit tests (no Docker)
make check-docs               # DAIV_SANDBOX_* names: code, deploy/env.example, README and docs agree
make check-deploy             # deploy/compose.yml and deploy/stack.yml parse
make docker-free              # node, router and sessionid stay free of the Docker client
make images up e2e            # build the :dev images, start the two-node dev stack (compose.yml), run tests/e2e
make e2e K=smoke              # one slice (-k); make down tears the stack down
make contract DAIV_DIR=<path> # DAIV's own client against the dev stack; leaves the DAIV checkout unchanged
make get PKG=<module>@<ver>   # add or bump a Go dependency
```

- `make test` takes no filter: for one test, run the `GO_RUN` line from the `Makefile` with
  `go test -run <Name> ./internal/<pkg>`. Harness: `uv run --all-extras pytest tests/unit -k <name>`.
- e2e, contract and benchmarks are slow: run them once at the end of a change. `make images` needs the Django
  tarball in `bench/.cache` (the benchmarks fetch it) and writes the dev secrets to `.secrets/`.

## Architecture (high-leverage only)

- **Two Docker contexts, do not conflate them.** `sandboxd` (`cmd/sandboxd`, image target `sandboxd`, user `app` 1001
  in the docker group) owns the host's Docker socket. The **sandbox** containers it creates run the client's image;
  `RUN_UID/RUN_GID`, the runtime and the CPU and pids limits apply to them, not to `sandboxd`.
- **One session = one long-lived sandbox container**, id `<node>.<64-hex container id>` (`internal/sessionid`). A
  request restarts a stopped sandbox (warm reuse); `DELETE` stops it unless `?force=true`; the reaper
  (`internal/node/reaper.go`) removes stopped and idle ones. `/workspace/{repo,repos,skills,tmp}` lives on a named
  volume; there is no server-side diff: run git in `/workspace/repo`.
- **`daiv-agent`** (`cmd/daiv-agent`, `internal/agent`) runs in every sandbox, mounted read-only at `/opt/daiv` from
  the agent volume. `sandboxd` opens `docker exec daiv-agent attach` and runs one yamux session over it
  (`internal/wire`): commands, fs ops, seeding and egress streams all ride that link. The agent does fs ops in Go
  (grep is RE2) as the sandbox user.
- **Egress is never direct.** Sandboxes run with `network_mode=none`. With an `egress` block, the agent's proxy on
  `127.0.0.1:3128` sends each connection over the link to the egress proxy in `sandboxd` (`internal/egress`, policy in
  `internal/policy`), which intercepts TLS with the egress CA, injects secrets and dials out through the **egress
  dialer** (`cmd/egress-dialer`, `internal/dialer`): one container per node, `daiv-sandbox-dialer-<node>`, from
  `sandboxd`'s own image, supervised by `internal/node/dialer.go` over a second yamux link
  (`docker exec egress-dialer link`). It checks every resolved address (`internal/dialer/address.go`): private and host
  addresses need a rule that names the host exactly, a mark only `sandboxd` sets. Policies and secrets persist in
  `$STATE_DIR/egress.json`.
- **The browser** (`browser/`) is a container per session with `network_mode=none` and its own `daiv-agent` at
  `/opt/daiv-agent` as Chromium's proxy: `localhost` goes to the sandbox's agent, the rest to the egress proxy.
  `browser/*.py` run under the image's Python 3.13.
- **The Docker engine** (`internal/node/engine.go`, `internal/driver/docker/engine.go`, `internal/agent/{docker,engine}.go`)
  is a container per session created with `docker: true`: `dockerd` under `daiv-agent init --engine-socket`, with
  `network_mode=none`. The sandbox's agent serves `docker.sock` and the published ports; each stream goes sandbox
  agent → `sandboxd` → engine agent, inside a `wire.Duplex`, because yamux resets a stream a minute after its
  half-close. Its containers reach the egress proxy at `172.17.0.1:3128`.
- **The engine's `runc` is `daiv-agent`** (`internal/agent/runc.go`) when the session has egress: a link first on
  `dockerd`'s `PATH`. It adds the egress CA to each container (`create`), build step (`run`) and `exec`, then runs the
  real `runc`. `sandboxd` prepares the CA files (`containerCAFiles` in `internal/node/engine.go`). It must never stop a
  container from starting, and must take the CA out of the root filesystem after `run`, because BuildKit commits it.
- **The router** (`cmd/router`, `internal/router`) is stateless: nodes announce themselves (`DAIV_SANDBOX_ROUTERS`); it
  places a session on the live node with the fewest sessions, routes by the id's node, and swaps the client key for
  the node key.
- **Wire schemas are frozen** in `internal/api/schemas.dump.json` (the Python service's, plus the optional
  `docker` fields), and a Go test fails on drift.
  `/openapi.json`, `/docs` and `/redoc` are built from it.

## Guardrails

Each one stands for a class of past bugs. Extend it rather than work around it.

- **Lint rules** (`.golangci.yml`, `scripts/lint/rules.go`): an exception is `//nolint:<linter> // reason` on the line. For a
  bug a pattern can catch, add a rule to `rules.go`.
- **Tests that find new code by themselves** and fail until it is listed: a new route's body (`bodySchemas`, `oversized` in
  `internal/node/hostile_test.go`), a driver method (`faultyDriver`, `driverCalls`), a wire op (`repeatable`), a setting
  that takes any text (`anyText`).
- **Models and random inputs**: the reaper (`reaper_model_test.go`), seed archives, grep patterns and searches
  (`internal/agent/random*_test.go`). A failure prints its seed. When the documented rules change, change the model too.
- **`goleak`** in each `main_test.go`: a test that leaves a goroutine behind fails its package.
- **`tests/unit/test_repo_policy.py`**: what the deploy files, Dockerfiles, workflows and `Makefile` must keep.

## Invariants / footguns

- **One `sandboxd` per Docker daemon** (`internal/node/single.go`): session locks, egress state and the drain flag
  live in that process and its state dir, so of two with the same node name the later-started one exits at start.
  No Redis.
- **Sandboxes and browsers run non-root with no capabilities**: `cap_drop=ALL`, `no-new-privileges`, a pids limit, a
  CPU quota, `network_mode=none` (`internal/driver/docker`). Docker's init is off: PID 1 is `daiv-agent init`, which
  reaps (`internal/agent/reaper_linux.go`). Don't add root execs or a network. The fs code defends a container trust
  boundary, not a path prefix.
- **The Docker engine is the one root container, and only on gVisor.** `CheckEngineRuntime` refuses any other runtime;
  never relax it: with these capabilities on `runc` it is root on the host. Remove it before its sandbox, because it
  holds the workspace volume. Its tests skip DNS unless `ENGINE_RUNTIME` names a runtime with `--net-raw`.
  Its runtime should have `--file-access-mounts=exclusive`, so `/workspace` carries `workspaceMount`'s annotations in
  both the engine and the sandbox; without them they read stale files.
- **`cmd/daiv-agent` must not import `internal/obs` or Sentry**: it runs inside untrusted sandboxes. `make lint`
  checks `go list -deps`.
- **Labels and names are 1.0's own; never reuse 0.6.1's.** Container labels `daiv.sandbox.{node,kind,workspace,owner,network}`,
  image label `daiv.sandbox.component=sandboxd`, volume prefixes `daiv-sandbox-agent-`, `daiv-sandbox-ws-`,
  `daiv-sandbox-agent-fill-`. Never set or select `daiv.sandbox.type`, `.session` or `.egress`: the upgrade guide
  removes the old service's resources by them.
- **No proof-of-concept names.** `make check-names` (part of `make lint`) fails on a name from the rewrite's proof of
  concept left outside `docs/rewrite/` and `CHANGELOG.md`; `scripts/check-names.sh` holds the patterns. Keep them out
  of anything a user can see.
- **Settings are `DAIV_SANDBOX_*`**, read through `internal/envcfg` from the variable, then `<NAME>_FILE`, then
  `/run/secrets/<lower-case name>`, then the default; both the variable and its `_FILE` is an error. Names not read
  (unknown or retired) are warned about at start. A new setting goes in `deploy/env.example` and the README's table
  (`make check-docs`).
- **Error-status contract is deliberate** (DAIV retries on it). Missing session → `404`, except `DELETE /session/{id}/`
  (`204`) and `DELETE /session/{id}/browser/` (`200` with empty values), so a teardown can call them unconditionally;
  the CDP WebSocket closes with `4404`. The router answers the same for an id that names no known node. Docker or link
  fault on create, restart, stop or remove → `503` (retryable, **not** masked as 404; the router's is a node it cannot
  reach). Lock contention after `SESSION_LOCK_WAIT_SECONDS` → `409` `Session is busy`; the only other `409`s are
  `Session already seeded` and `PUT /egress/` on a session without egress; a browser start whose extension archive is
  missing is `412`. Auth → `403`. `egress` without a CA on the server → `400`; empty deny-default policy and other
  invalid bodies → `422`. Per-op `fs/*` outcomes (e.g. `not_found`, `is_a_directory`) live in the 200 body.
- **Commands run through a `pipefail` wrapper** (`/bin/bash` when present, else `/bin/sh`), so pipeline exits aren't
  masked. A timed-out command is killed with every process it started: exit `124`, `timed_out`, the rest skipped.
- **Seed archives are sanitised in the agent** (`internal/agent/seed.go`): absolute paths and `..` fail with `422`;
  links that leave the destination, hardlinks, devices and FIFOs are skipped; modes are normalised.
- **Ruff** (harness): line length 120, target 3.14, `browser/*.py` 3.13, `preview = true`. `prek` runs gofmt and go vet
  through `make` (Docker), ruff and prettier on commit. Update `CHANGELOG.md` (Keep a Changelog) for any
  user-facing or functional change. `make lint-fix` before committing.

## Cryptography (quantum-safe)

Status and open items: `QUANTUM_SAFE.md`. TLS comes from Go's `crypto/tls` (the egress proxy and Sentry), the browser
image's Chromium, and the images' CA certificates. The only certificates the code makes are the egress proxy's leaves
(`internal/egress/mitm.go`).

- Never implement cryptographic primitives. Use Go's standard `crypto/*` packages, and keep TLS and certificate code
  in `internal/egress`.
- Key exchange must stay hybrid ML-KEM (`X25519MLKEM768`, Go 1.24+'s default). Don't set `GODEBUG=tlsmlkem=0` or a
  classical-only `tls.Config.CurvePreferences`, don't move an image (`Dockerfile`, `browser/Dockerfile`) to an older
  Go or OpenSSL, and keep the classical fallback.
- Signatures: ML-DSA-65 (SLH-DSA for long-lived roots) where supported; otherwise classical behind an algorithm ID
  with `TODO(pqc)`.
- Symmetric: AES-256-GCM or ChaCha20-Poly1305. Hashes: SHA-384+ for new security uses (SHA-256 only where a protocol
  requires it). Passwords: argon2id. Randomness: `crypto/rand` (Go), `secrets` (Python) only.
- Never use MD5, SHA-1, DES/3DES, RC4, ECB mode, TLS < 1.2, or RSA/ECDH/ECDSA/EdDSA in new code without a recorded
  reason.
- Every ciphertext, signature, wrapped key and stored public key carries a format version, algorithm ID and key ID.
  Readers accept an allow-list; unknown IDs fail closed. Never remove an algorithm from a reader in the change that
  stops writing it.
- Never read, print, commit, rotate or delete real keys or secrets (e.g. the egress CA). Write rotation steps in
  `QUANTUM_SAFE.md` instead.
- If something can't be post-quantum yet, leave `TODO(pqc): <what> — blocked on <library/version>` and add it to
  `QUANTUM_SAFE.md`.
