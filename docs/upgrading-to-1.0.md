# Upgrading to 1.0

daiv-sandbox 1.0 is a Go service. It replaces the Python service (last release `0.6.1`) as a drop-in: the same image,
`ghcr.io/srtab/daiv-sandbox`, the same port 8000, the same API and the same `DAIV_SANDBOX_*` names where the meaning
is the same. This guide is for any compose or Swarm deployment.

Every step ends with a **Check:** line, the command and the output that means it worked. Do not go on when a check
fails.

The files to start from are [`deploy/compose.yml`](../deploy/compose.yml) (one host),
[`deploy/stack.yml`](../deploy/stack.yml) (Swarm, several hosts) and [`deploy/env.example`](../deploy/env.example)
(every setting, with its default).

Sessions are lost at the switch. A client that asks for a session the new service does not know gets `404` and starts
a new one.

## 1. Before

- Pin today's version, so you choose the moment. `:main` moves at release. Set the service image to
  `ghcr.io/srtab/daiv-sandbox:0.6.1`. If you set `DAIV_SANDBOX_BROWSER_IMAGE` (for example to `:main`), pin it to
  `ghcr.io/srtab/daiv-sandbox-browser:0.6.1`; 0.6.1's default already is. Deploy it.

  **Check:** `docker service inspect <stack>_sandbox -f '{{.Spec.TaskTemplate.ContainerSpec.Image}}'` prints the
  `0.6.1` image (on compose: `docker compose images sandbox` shows tag `0.6.1`).

- Know the defaults that change. They apply to sessions created after the switch:

  | Setting                     | 0.6.1                | 1.0                                             |
  | --------------------------- | -------------------- | ----------------------------------------------- |
  | `DAIV_SANDBOX_RUNTIME`      | `runc`               | `auto`: `runsc` when registered, else `runc`    |
  | `DAIV_SANDBOX_DEFAULT_CPUS` | no limit             | 2 (`0` for none); a request's `cpus` still wins |
  | `DAIV_SANDBOX_PIDS_LIMIT`   | no limit             | 512                                             |
  | Capabilities                | Docker's default set | all dropped, with `no-new-privileges`           |

  Builds and tests that use more than 2 cores get slower under the CPU default. Set `DAIV_SANDBOX_DEFAULT_CPUS=0`
  to keep the old behaviour.

- Decide whether to install [gVisor](https://gvisor.dev/docs/user_guide/install/). With `runtime: auto`, 1.0 uses
  `runsc` when Docker has it registered and falls back to `runc` when it does not, and the start log says which.
  `runc` shares the host kernel with the sandboxed code: install gVisor on any host that runs code you do not trust.
  After installing, register it with `sudo runsc install` and restart Docker.

  **Check:** `docker run --rm --runtime runsc alpine true` exits 0.

- Pull the new image where you will run it.

  **Check:** `docker pull ghcr.io/srtab/daiv-sandbox:1.0` ends with a digest and no error.

## 2. Drain

Stop whatever creates sessions, so no one is working in a sandbox at the switch. For DAIV, that is its job workers
and its scheduler. Live sessions are lost. Clients start new ones, because an unknown session answers `404`.

**Check:** the running sessions are gone or idle: `docker ps -q --filter label=daiv.sandbox.type=cmd_executor` prints
nothing, or only containers you accept losing.

## 3. Switch

Start from the file that matches your setup and keep your own changes: [`compose.yml`](../deploy/compose.yml)
for one host, [`stack.yml`](../deploy/stack.yml) for Swarm.

1. Change the image tag to `ghcr.io/srtab/daiv-sandbox:1.0`.
2. Move your settings across. Remove any `DAIV_SANDBOX_BROWSER_IMAGE` pin: 1.0 starts the browser image of its own
   version. Remove the retired ones, or leave them and read the warning at start (step 4). They are
   `DAIV_SANDBOX_API_V1_STR`, `DAIV_SANDBOX_EGRESS_PROXY_IMAGE`, `DAIV_SANDBOX_EGRESS_PROXY_PORT`,
   `DAIV_SANDBOX_EGRESS_PROXY_START_TIMEOUT_SECONDS`, `DAIV_SANDBOX_EGRESS_PROXY_RUNTIME`,
   `DAIV_SANDBOX_EGRESS_PROXY_MEMORY_BYTES`, `DAIV_SANDBOX_EGRESS_PROXY_CPUS`, `DAIV_SANDBOX_REDIS_URL`,
   `DAIV_SANDBOX_SESSION_LOCK_TTL_SECONDS` and `DAIV_SANDBOX_SESSION_LOCK_REFRESH_SECONDS`. The routes are served at
   the root, so set an `/api/v1` prefix, if you had one, at your proxy. There is no Redis: session locks are in
   memory. The egress proxy is now a dialer sandboxd starts itself.
3. Run one `sandboxd` per host: `replicas: 1` on compose, `mode: global` on Swarm, both with
   `update_config: order: stop-first`. `sandboxd` keeps session locks and egress state, and a second one on the same
   Docker daemon exits.
4. Add the router (`deploy/stack.yml`) only for more than one host. One host needs no router.
5. Prepare the host.
   - Compose: the `file:` secrets must be readable by uid 1001, which `sandboxd` runs as, and compose ignores a
     secret's `uid` and `mode`:

     ```bash
     sudo chown 1001:1001 secrets/api_key secrets/egress_ca.key
     sudo chmod 0400 secrets/api_key secrets/egress_ca.key
     ```

   - `sandboxd` needs the Docker socket, so it needs the host's docker group (the image assumes 991):

     ```bash
     export DOCKER_GID=$(getent group docker | cut -d: -f3)
     ```

     Compose passes it as `group_add: ["${DOCKER_GID:-991}"]`. Swarm passes it as `user: "1001:${DOCKER_GID:-991}"`,
     so export it in the shell that runs **every** `docker stack deploy`, or the next deploy puts the default back.
     With `mode: global`, all hosts must share that group id.

   - Swarm: the network named by `DAIV_SANDBOX_EGRESS_PROXY_NETWORK` must be an attachable overlay. `stack.yml`
     creates `daiv-sandbox-egress` as one. If you name another, create it first with
     `docker network create --driver overlay --attachable <name>`.
   - Egress needs a CA certificate and key (PEM) in `DAIV_SANDBOX_EGRESS_CA_CERT_FILE` and
     `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`. Without them, an egress request answers `400`. Reuse the pair the old
     service used.
6. Deploy: `docker compose -f deploy/compose.yml up -d`, or
   `docker stack deploy -c deploy/stack.yml <stack>`.

**Check:** the service is healthy: `docker compose -f deploy/compose.yml ps` shows `sandbox` as `healthy`, or
`docker service ls --filter name=<stack>_` shows every service at `n/n`.

## 4. Verify

Run the smoke check from a checkout of this repository. It creates a session and runs a command, then checks
files, egress and the browser, and closes the session. It needs Python 3 and no packages:

`SMOKE_URL` is the host and published port of the service (compose), or of the router (Swarm).

```bash
SMOKE_URL=http://localhost:8000 SMOKE_API_KEY=<the API key> python3 -I deploy/smoke.py
```

**Check:** the exit code is 0 and every line starts with `ok` (`health`, `nodes`, `legacy_id`, `create`, `seed`,
`run`, `read`, `egress`, `browser_start`, `cdp`, `browser_stop`, `close`). Against a lone `sandboxd`, `nodes` is
`ok` with a note that it was skipped. A `FAIL <name>` line names the step that broke.

Then read the start log (`docker compose -f deploy/compose.yml logs sandbox`, or
`docker service logs <stack>_sandboxd`).

**Check:** it has a `runtime` line with `runsc` or `runc`, the one you decided on in step 1. A `settings ignored`
line lists the retired and unknown settings still set; remove them, or accept the warning.

## 5. Resume

Start what you drained in step 2.

**Check:** a new session works end to end: the smoke check passes again, and your client's first run creates a session
(`docker ps -q --filter label=daiv.sandbox.kind=sandbox` lists it).

## 6. Clean up the old service

The old service labelled its resources with `daiv.sandbox.type`: its session containers (`cmd_executor`), egress
sidecars (`egress_proxy`), per-session networks (`egress_network`) and browsers (`browser`). Its volumes were
anonymous and go with their containers (`-v`). Remove what is left:

```bash
docker ps -aq --filter label=daiv.sandbox.type | xargs -r docker rm -fv
docker network ls -q --filter label=daiv.sandbox.type=egress_network | xargs -r docker network rm
```

Remove Redis too, if nothing else uses it: 1.0 does not.

0.6.1 could leak anonymous volumes. List them with `docker volume ls -f dangling=true` and review them before you
remove anything; do not prune blindly.

**Check:** both filters print nothing: `docker ps -aq --filter label=daiv.sandbox.type`, and
`docker network ls -q --filter label=daiv.sandbox.type=egress_network`.

## 7. Roll back

Do this only if you must go back to 0.6.1.

1. Drain as in step 2.
2. Put the `:0.6.1` image, and the settings you removed, back, and deploy. Then remove what 1.0 created. It labels its
   resources with `daiv.sandbox.kind`: session and browser containers, the egress dialer
   (`daiv-sandbox-dialer-<node>`), and the volumes of the agent and of each workspace (`daiv-sandbox-agent-*`,
   `daiv-sandbox-ws-*`):

   ```bash
   docker ps -aq --filter label=daiv.sandbox.kind | xargs -r docker rm -fv
   docker volume ls -q --filter label=daiv.sandbox.kind | xargs -r docker volume rm
   ```

3. Resume.

**Check:** `docker ps -aq --filter label=daiv.sandbox.kind` and
`docker volume ls -q --filter label=daiv.sandbox.kind` print nothing, and your client starts a session on 0.6.1. Run
the removal after the new `sandboxd` is gone: while it runs, it restarts the dialer.

## Behaviour differences

The file operations moved from shell snippets (`find`, `grep -E`, `ls`) into Go code in the agent, so a few edge
cases answer differently. DAIV's own traffic does not reach them.

### Grep: RE2 instead of POSIX ERE

| Pattern or case                        | 0.6.1 (`grep -E`)                      | 1.0 (Go RE2)                                                                 |
| -------------------------------------- | -------------------------------------- | ---------------------------------------------------------------------------- |
| Backreferences `\1`                    | supported                              | `invalid_pattern`                                                            |
| GNU word boundaries `\<` `\>`          | supported                              | translated to `\b`, so they work as before; only the match extent can differ |
| Nested repetition `a**`                | accepted                               | `invalid_pattern`                                                            |
| Repeat count over 1000, e.g. `a{1001}` | accepted                               | `invalid_pattern` (RE2 limit)                                                |
| `a{,2}`                                | 0 to 2 repetitions (GNU)               | the literal text `a{,2}`                                                     |
| `[\d]`                                 | matches `\` or `d`                     | a digit class                                                                |
| Perl-isms `\d`, `(?i)`, lazy `*?`      | read differently, or literally         | accepted with Perl meaning                                                   |
| `*TODO*`                               | `exec_failed` (grep warning on stderr) | `invalid_pattern`                                                            |

### Other differences

- **Grep stops at 201 matches.** 0.6.1 scans everything and then slices to 200, so an unreadable file after the cap
  is no longer reported as `exec_failed`.
- **Binary files in grep.** Files with a NUL in the first 32 KiB are skipped. 0.6.1 with GNU grep 3.5+ turns a
  matching binary file into `exec_failed` for the whole grep.
- **Paths containing `:`** are returned by grep. 0.6.1 drops them.
- **Ordering.** Grep walks each directory in lexical order; `ls` is byte-sorted; glob is sorted by path, as before.
- **Canonical paths** in responses: `/workspace//tmp/x` comes back as `/workspace/tmp/x`.
- **Glob patterns that compile to invalid RE2** (`[z-a]`, `[a--]`) give `invalid_pattern`.
- **Write** uses `O_EXCL`, so any existing entry, including a dangling symlink, gives `already_exists`. Modes are
  normalised as before (`a+rX,u+w`).
- **Edit** rewrites the file in place as the sandbox user. A 0444 file that user owns gives `exec_failed` (0.6.1
  succeeds as root); the write is not atomic and changes every hardlink; a symlink is written through (0.6.1:
  `not_found`).
- **Read** runs as the sandbox user, so a file that user cannot read gives `permission_denied` (0.6.1 reads it as
  root). Reads follow symlinks.
- **Delete** keeps `[ -e ]` semantics: a dangling symlink reports `removed: false` and stays.
- **Invalid UTF-8** in names, lines and command output becomes one U+FFFD per bad byte; 0.6.1 replaces per maximal
  subpart, so a multi-byte bad sequence can yield more replacement characters.
- **The browser start body is read only as multipart.** Anything else gets `422`; 0.6.1 also accepts a urlencoded
  body.
- **The browser has no network of its own.** Its container runs with `network_mode=none` and reaches `localhost` and
  egress through its agent. 0.6.1's browser joins the session's egress network.
- **`DAIV_SANDBOX_FS_PRUNE_DIRS=""`** meant "prune nothing" in 0.6.1. In 1.0 an empty value means the default list;
  set a value to replace the list.
- **The egress dialer keeps running** after the last egress session ends, because `sandboxd` supervises it.
  Removing it by hand does nothing while `sandboxd` runs.

## Known limitations

- The egress state file is not encrypted.
- A hostile session has no per-session memory or stream cap beyond the sandbox's own limits.
- The router has no failover, and key rotation is a procedure, not a tested one.
- There are no metrics and no OpenTelemetry.
- Kubernetes, Firecracker and rootless Docker are not supported.
- The browser keeps these behaviours: `reset` is reported after a forced stop; browser WebSockets get no credential;
  under runsc the browser's pids limit does not bound Chromium, and an out-of-memory kill takes the whole browser.

## What DAIV needs

The upgrade needs no change to DAIV. Two follow-up changes merge after the switch: srtab/daiv#1937 and
srtab/daiv#1938.
