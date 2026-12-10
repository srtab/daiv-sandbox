# 1.0 verification

The release's final verification ran on 2026-12-10, on the Go code at `edbeb09`, with images built there. Only `deb78d8` (docs and the compose example) came after it. The host was the development laptop:

- Linux 6.8, 16 CPUs and 38 GiB;
- Docker 27.2.0;
- runsc `release-20261207.2`;
- clocksource `hpet`.

The DAIV dev stack ran throughout and was left untouched.

| Run                                                                             | Result                                                                                                                                                                                                                                                                                                                                                                                                       |
| ------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `make test test-docker lint unit check-docs check-names check-deploy`           | All pass. The harness's unit tests: 100 passed.                                                                                                                                                                                                                                                                                                                                                              |
| `make images up e2e`, runc                                                      | 96 passed and 1 skipped: the 30-minute soak, which runs only on request. One informational warning: Chromium sent no `Sec-Fetch-Site` on a same-origin WebSocket.                                                                                                                                                                                                                                                     |
| `make images up e2e`, runsc                                                     | 95 passed, 1 failed, 1 skipped (the soak). The failure is `test_s8_malicious_archives[hardlinks]`: its own `find -newer` self-check missed the control files it creates. This is the `hpet` clock case the report names. In four runsc runs on this branch it failed once each time, in a different case each time (`escaping-symlinks`, `absolute-path`, `parent-traversal`, `hardlinks`), and always in that self-check. B14 passed. |
| `make contract DAIV_DIR=…`                                                      | 28 passed, against DAIV at `b75badb4b`.                                                                                                                                                                                                                                                                                                                                                                      |
| `deploy/compose.yml` with `daiv-sandbox:dev` and throwaway secrets, then `deploy/smoke.py` | 12 of 12 ok. `nodes` was skipped, as expected for a lone sandboxd. The runtime resolved to runsc. The log showed no warning or error besides the `hpet` clock warning, and the API key appeared in no log line.                                                                                                                                                                                                     |
| Upgrade rehearsal, compose (below)                                              | Every expectation met.                                                                                                                                                                                                                                                                                                                                                                                       |

## Upgrade rehearsal

The rehearsal ran inside a dedicated `docker:dind` daemon (Docker 29.10.1, Compose v5.8.1, runc only), because the guide's cleanup would have removed the host's own 0.6.1 resources. The 0.6.1 images were built from `release/0.6.1` (`fa78095`) under local tags, since they are not yet published.

1. **0.6.1:**
   - Setup: two replicas, the egress CA, `DAIV_SANDBOX_REDIS_URL` with a Redis container, and the API key as `/run/secrets/daiv_sandbox_api_key`.
   - Result: a session with egress ran a command, reached an allowed host, and was refused at a denied one.
2. **The image switched to 1.0 and nothing else changed:**
   - The replica that started later exited with the one-per-daemon message.
   - The survivor logged `settings ignored` with `retired=[DAIV_SANDBOX_REDIS_URL]`.
   - `deploy/smoke.py` passed 12 of 12, with egress through `daiv-sandbox-dialer-<node>`.
   - Under `restart: unless-stopped`, the losing replica kept restarting and exiting, logging the message each time, until `replicas: 1` removed it.
3. **The guide's one-host path:**
   - Every **Check:** printed what it promises, except two: the gVisor check (dind has none) and `docker pull ghcr.io/srtab/daiv-sandbox:1.0` (not yet published).
   - No `daiv.sandbox.type` resource remained.
   - Three wording points the rehearsal raised were fixed in `deb78d8`:
     - Compose warns that `update_config` applies only to Swarm.
     - The rollback's drain check now looks for 1.0's sessions.
     - The note on dangling volumes now covers 1.0's anonymous state volumes.
4. **Restart during exec:** `docker compose restart` ran during `sleep 20; echo done`. Afterwards, `GET /session/{id}/exec/{exec_id}?wait=40` returned `done` with exit 0.
5. **Roll back to 0.6.1:** passed.

## Not run here

These steps need the maintainer's approval, and their results will be added here when they run:

- the Swarm deploy smoke of `deploy/stack.yml`;
- the Swarm upgrade rehearsal on a droplet, including a start-first update that fails and rolls back to 0.6.1;
- the P4 A/B against the pre-1.0 build, and P4 against 0.6.1 on runc;
- a real DAIV run against the compose service.
