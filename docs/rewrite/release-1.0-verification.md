# 1.0 verification

The release's final verification ran on 2026-12-10 and 2026-12-11. Three hosts were used.

**The development laptop.** The local runs used:

- Linux 6.8, 16 CPUs and 38 GiB;
- Docker 27.2.0;
- runsc `release-20261207.2`;
- clocksource `hpet`.

The DAIV dev stack ran throughout and was left untouched.

**A droplet** (DigitalOcean `g-4vcpu-16gb`, lon1) for Swarm and the benchmarks:

- 4 dedicated vCPUs, Xeon Platinum 8280;
- Rocky Linux 9.8;
- Docker 29.10.2;
- runsc `release-20261130.0`;
- clocksource `tsc`.

**A `docker:dind` daemon** for the compose upgrade rehearsal.

The code went through three verification points:

- `edbeb09`: the first full run.
- `974b195`: three changes to the egress link, made after the droplet benchmark below missed its bar. The local suites and the contract ran again on this build.
- `434afda`: adds tests only. The second droplet benchmark ran here.

| Run                                                                             | Result                                                                                                                                                                                                                                                                                                                                                                                                       |
| ------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `make test test-docker lint unit check-docs check-names check-deploy`           | All pass, at `edbeb09` and again after the link changes. The harness's unit tests: 100 passed.                                                                                                                                                                                                                                                                                                               |
| `make images up e2e`, runc                                                      | At `edbeb09`: 96 passed and 1 skipped (the 30-minute soak, which runs only on request). At `974b195`: 95 passed, 1 failed, 1 skipped. The failure was `test_s5_fork_bomb[cpu-quota]`: a neighbour's p95 latency rose 2.81x during the fork bomb, against a limit of 2x. The test then ran 6 times on each of `4efd168` and `974b195`, alternating builds, and passed all 12 times. With the 1.5-CPU quota, the median rise was 1.33x on both builds; with the default quota, 1.57x on the new build and 1.64x on the old one. One informational warning in every run: Chromium sent no `Sec-Fetch-Site` on a same-origin WebSocket. |
| `make images up e2e`, runsc                                                     | At `edbeb09`: 95 passed, 1 failed, 1 skipped. At `974b195`: 93 passed, 3 failed, 1 skipped. Every failure is in `test_s8_malicious_archives`, and always in its own `find -newer` self-check, which missed the control files the test creates. This is the `hpet` clock case the report names. Across the runsc runs on this branch, it failed in a different case each time (`escaping-symlinks`, `absolute-path`, `parent-traversal`, `hardlinks`, `nested-traversal`, `members-under-symlinked-dirs`, `file-colliding-with-earlier-symlink`). B14 passed. |
| `make contract DAIV_DIR=…`                                                      | 28 passed, at `edbeb09` and at `974b195`, against DAIV at `b75badb4b`.                                                                                                                                                                                                                                                                                                                                        |
| `deploy/compose.yml` with `daiv-sandbox:dev` and throwaway secrets, then `deploy/smoke.py` | 12 of 12 ok. `nodes` was skipped, as expected for a lone sandboxd. The runtime resolved to runsc. The log showed no warning or error besides the `hpet` clock warning, and the API key appeared in no log line.                                                                                                                                                                                                     |
| Upgrade rehearsal, compose (below)                                              | Every expectation met.                                                                                                                                                                                                                                                                                                                                                                                       |
| `deploy/stack.yml` on a one-node Swarm, then `deploy/smoke.py` (droplet)        | 12 of 12 ok, `nodes` live through the router. Runtime runsc, and the dialer was on `daiv-sandbox-egress`. The API key and the node key appeared in no log line.                                                                                                                                                                                                                                               |
| Upgrade rehearsal, Swarm (below)                                                | Every expectation met.                                                                                                                                                                                                                                                                                                                                                                                       |
| Egress download benchmark (below)                                               | Against 0.6.1 on runc: download 0.959x and clone 0.989x, above the 0.8 bar. Against the pre-1.0 build (`843cb27`): runsc 0.925 and runc 0.890, against a 0.9 bar.                                                                                                                                                                                                                                             |
| A real DAIV run (below)                                                         | Four jobs succeeded: an issue job that opened a merge request with passing CI, a grep-heavy question, a browser task, and a follow-up commit on a reused session.                                                                                                                                                                                                                                                |

The droplet evidence is in `evidence/round3/20261210T231101Z/` (`6f8d256`, Swarm included) and
`evidence/round3/20261211T011951Z/` (`434afda`).

## Upgrade rehearsal, compose

The rehearsal ran inside a dedicated `docker:dind` daemon (Docker 29.10.1, Compose v5.8.1, runc only), because the guide's cleanup would have removed the host's own 0.6.1 resources. The 0.6.1 images were built from `release/0.6.1` (`fa78095`) under local tags, since they were not yet published.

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

## Upgrade rehearsal, Swarm

This ran on the droplet, on a one-node Swarm, at `6f8d256`. The 0.6.1 images were built there from `fa78095`.

1. **0.6.1 as a stack.** Setup:
   - two replicas;
   - Redis;
   - the egress CA and the API key as Swarm secrets;
   - `update_config` with `order: start-first` and `failure_action: rollback`.

   Result: a session with egress ran a command, reached `pypi.org`, and was refused at `example.com`.
2. **The image switched to 1.0 and nothing else changed:**
   - The first 1.0 task became healthy.
   - The second exited with the one-per-daemon message.
   - Swarm rolled back to 0.6.1: `UpdateStatus.State` was `rollback_completed`, and 0.6.1 served sessions again.
   - `docker service update` still exited 0. The guide now says to check the IMAGE column or `UpdateStatus.State`, and that a rolled-back update leaves the dialer and the agent volume behind (`d90cfc9`).
3. **The guide's one-host Swarm path:** every **Check:** printed what it promises, except `docker pull ghcr.io/srtab/daiv-sandbox:1.0` (not yet published).
4. **The guide's log command** now names `<stack>_sandbox` on the one-host path and `<stack>_sandboxd` with `stack.yml`, also in `d90cfc9`.
5. **The warning the stack logs** while the router's name does not resolve yet now says exactly that (`4efd168`).

## Egress download benchmark

The benchmark downloads a 200 MiB blob through egress, with p50 throughput in MB/s, 5 rounds per build.

**The first droplet run** (`6f8d256`) compared 1.0 with the pre-1.0 build `843cb27`: runsc 0.884, runc 0.913. Against 0.6.1 on runc, the download was 0.896x.

**The cause.** The investigation traced the gap to the egress dialer's link. Since `27a24c1`, that link is yamux over `docker exec`. Before that, it was a Unix socket.

Every downloaded byte now crosses a second Docker exec relay: the dialer's shim, then `dockerd`, then `sandboxd`. Each 32 KiB yamux frame was also sent in two writes.

Locally that cost 5.5 CPU-s per GiB, 28% of the path. It cost 8% of throughput: a paired median of 0.918 over 170 interleaved runc rounds. Carrying the same yamux session over a Unix socket brought it back to 0.985x.

**The fix.** Three changes, without moving the link off `docker exec`:

- `482db6b`: `sandboxd` reads the attach stream without a pipe.
- `2ffc24a`: each yamux data frame goes out in one write.
- `974b195`: the dialer copies downloads in 256 KiB chunks.

Locally they measured 1.093x the previous build over 30 paired rounds on runc, faster in 28 of them. The path's CPU fell from 25.79 to 22.57 CPU-s per GiB.

**The second droplet run** (`434afda`):

| Comparison                           | runsc | runc  | Bar |
| ------------------------------------ | ----- | ----- | --- |
| 1.0 against `843cb27`, before the fix | 0.884 | 0.913 | 0.9 |
| 1.0 against `843cb27`, after the fix  | 0.925 | 0.890 | 0.9 |
| 1.0 against 0.6.1, download          |       | 0.959 | 0.8 |
| 1.0 against 0.6.1, clone             |       | 0.989 | 0.8 |

The runc comparison against `843cb27` runs the new build's 5 rounds before the old build's 5, without interleaving them. On one droplet, the old build's runc rounds alone spread from 92.0 to 102.5 MB/s. Two runs of the same comparison differ by 2 to 4 points, more than runc's distance from the bar. The comparison against 0.6.1 interleaves its rounds, and it improved from 0.896x to 0.959x.

The maintainer accepted these results for 1.0. Moving the dialer link to a Unix socket remains the way to full parity with the pre-1.0 build.

## A real DAIV run

DAIV's local stack was pointed at a 1.0 `sandboxd` (`edbeb09`, runsc). Its workers had reloaded onto DAIV `b940659a5` before the jobs started. The jobs were started through DAIV's Jobs API on a FastAPI project in a local GitLab.

| Job               | Outcome                                                                                                                                                                                           |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Issue job         | Added an endpoint and three tests, and ran the suite in the sandbox: 24 passed. It pushed a branch through egress, with DAIV's git credential injected, and opened a merge request. CI passed. |
| Grep-heavy request | Three `fs/grep` calls plus reads, and a complete answer. Nothing committed.                                                                                                                     |
| Browser task      | The agent served the app in the sandbox. `POST /browser/` returned 200 and the CDP WebSockets returned 101. Swagger UI's assets loaded through egress, and the agent read back the 7 endpoints. |
| Follow-up         | The warm session was reused (`GET /session/{id}/` 204, then `PUT /session/{id}/egress/` 204). A second commit went to the same merge request, and its CI passed.                                     |

`sandboxd` logged no ERROR and three WARN lines:

- the `hpet` clock warning;
- twice, `egress TLS handshake failed` from Chromium's own background connection to `accounts.google.com`.

Eight secret values were each grepped across `sandboxd`'s log and DAIV's worker and app logs: the API keys, the GitLab token, the LLM keys and the injected git credential. None appeared. DAIV was then restored to its Python sandbox.
