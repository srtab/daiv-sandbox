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

- Pin today's version, so you choose the moment. `:main` moves at release, and `:latest` at the `v1.0.0` tag. Set the
  service image to `ghcr.io/srtab/daiv-sandbox:0.6.1`. If you set `DAIV_SANDBOX_BROWSER_IMAGE` (for example to `:main`
  or `:latest`), pin it to `ghcr.io/srtab/daiv-sandbox-browser:0.6.1`; 0.6.1's default already is. Deploy it.

  **Check:** `docker service inspect <stack>_sandbox -f '{{.Spec.TaskTemplate.ContainerSpec.Image}}'` prints the
  `0.6.1` image (on compose: `docker compose images sandbox` shows tag `0.6.1`).

- Know the defaults that change. They apply to sessions created after the switch:

  | Setting                                         | 0.6.1                  | 1.0                                             |
  | ----------------------------------------------- | ---------------------- | ----------------------------------------------- |
  | `DAIV_SANDBOX_RUNTIME`                          | `runc`                 | `auto`: `runsc` when registered, else `runc`    |
  | `DAIV_SANDBOX_DEFAULT_CPUS`                     | no limit               | 2 (`0` for none); a request's `cpus` still wins |
  | `DAIV_SANDBOX_PIDS_LIMIT`                       | no limit               | 512                                             |
  | Capabilities                                    | Docker's default set   | all dropped, with `no-new-privileges`           |
  | `DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS` | 14400, only with Redis | 14400, also without Redis                       |

  Builds and tests that use more than 2 cores get slower under the CPU default. Set `DAIV_SANDBOX_DEFAULT_CPUS=0`
  to keep the old behaviour. Without Redis, 0.6.1 never removed a running session; 1.0 removes one no request has
  touched for 4 hours. Set `DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS=0` to keep the old behaviour.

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

First, on either path, move your settings across:

- Remove any `DAIV_SANDBOX_BROWSER_IMAGE` pin: 1.0 starts the browser image of its own version.
- Remove the retired settings, or leave them and read the warning at start (step 4). They are
  `DAIV_SANDBOX_API_V1_STR`, `DAIV_SANDBOX_EGRESS_PROXY_IMAGE`, `DAIV_SANDBOX_EGRESS_PROXY_PORT`,
  `DAIV_SANDBOX_EGRESS_PROXY_START_TIMEOUT_SECONDS`, `DAIV_SANDBOX_EGRESS_PROXY_RUNTIME`,
  `DAIV_SANDBOX_EGRESS_PROXY_MEMORY_BYTES`, `DAIV_SANDBOX_EGRESS_PROXY_CPUS`, `DAIV_SANDBOX_REDIS_URL`,
  `DAIV_SANDBOX_SESSION_LOCK_TTL_SECONDS` and `DAIV_SANDBOX_SESSION_LOCK_REFRESH_SECONDS`. There is no Redis: session
  locks are in memory. The egress proxy is now a dialer `sandboxd` starts itself.
- The routes are served at the root, so set an `/api/v1` prefix, if you had one, at your proxy.
- Registry logins for pulling session images are read from `DAIV_SANDBOX_DOCKER_CONFIG`, else from the first that
  exists of `$DOCKER_CONFIG/config.json` and `$HOME/.docker/config.json`. The image user's home is `/home/app`, as in
  0.6.1, so a file mounted at `/home/app/.docker/config.json` still works. Only its `auths` entries are used:
  credential helpers (`credsStore`, `credHelpers`) are not run, and 0.6.1's image had none to run either. A
  `DAIV_SANDBOX_DOCKER_CONFIG` that names a missing file stops the start.
- Egress needs a CA certificate and key (PEM) in `DAIV_SANDBOX_EGRESS_CA_CERT_FILE` and
  `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`. Without them, an egress request answers `400`. Reuse the pair the old service
  used.
- If sessions reach internal hosts through `default: allow` or a wildcard rule, name each host exactly in a rule, or
  list their ranges in `DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS`; otherwise those requests answer `502`.

Then take the path that matches your setup. Keep `failure_action: rollback` on Swarm: with the default, `pause`, a
failed start-first update stops halfway and leaves replicas on different versions. A rolled-back update still
leaves 1.0's dialer and agent volume behind: the removal commands in step 7 clean them up.

`docker service update` exits 0 and prints `converged` even when Swarm rolled the update back. Confirm that it landed:
the IMAGE column of `docker service ps` shows 1.0, or `docker service inspect --format '{{.UpdateStatus.State}}'`
does not print `rollback_completed`.

### One host (compose, or Swarm on one node)

Keep your own compose or stack file, and change it:

1. Set the image to `ghcr.io/srtab/daiv-sandbox:1.0`.
2. Run one replica: `replicas: 1`. Compose's recreate is already stop-first; on Swarm also set
   `update_config: order: stop-first` and `failure_action: rollback`. Of two `sandboxd` on one Docker daemon, the one
   that started later exits.
3. Mount a named volume at `/var/lib/daiv-sandbox`, as [`compose.yml`](../deploy/compose.yml) does. It holds the live
   sessions' egress policies and secrets and the drain flag. On Swarm the image's anonymous volume is a new one for
   every task, so without a named volume an update or a restart loses them.
4. Give `sandboxd` the Docker socket and the host's docker group (the image assumes 991):

   ```bash
   export DOCKER_GID=$(getent group docker | cut -d: -f3)
   ```

   Compose passes it as `group_add: ["${DOCKER_GID:-991}"]`. Swarm passes it as `user: "1001:${DOCKER_GID:-991}"`,
   so export it in the shell that runs **every** `docker stack deploy`, or the next deploy puts the default back.

5. Compose: the `file:` secrets must be readable by uid 1001, which `sandboxd` runs as, and compose ignores a secret's
   `uid` and `mode`:

   ```bash
   sudo chown 1001:1001 secrets/api_key secrets/egress_ca.key
   sudo chmod 0400 secrets/api_key secrets/egress_ca.key
   ```

   Swarm: set the secrets' `uid: "1001"`, `gid: "1001"` and `mode: 0400`, as [`stack.yml`](../deploy/stack.yml) does.

6. Deploy: `docker compose up -d`, or `docker stack deploy -c <your file> <stack>`.

**Check:** the service is healthy: `docker compose ps` shows it as `healthy`, or
`docker service ls --filter name=<stack>_` shows it at `1/1`.

### Several hosts (Swarm, with the router)

Use [`deploy/stack.yml`](../deploy/stack.yml), with your settings carried into it: a replicated router in front of
one `sandboxd` per host (`mode: global`).

1. Create the secrets its header lists, with `docker secret create <name> -`. The router takes the clients' key
   (`daiv_sandbox_api_key`) and swaps it for the nodes' key (`daiv_sandbox_node_api_key`).
2. Create the network the egress dialers join, before the first deploy:

   ```bash
   docker network create --driver overlay --attachable daiv-sandbox-egress
   ```

   `sandboxd` must not join it, and warns at start when it is on the dialer's network. The dialer refuses private
   addresses and those of its own host under `default: allow`, but not the public addresses of the other hosts: list
   those in `DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS`.

3. Export the hosts' docker group in the shell that runs **every** `docker stack deploy`, or the next deploy puts the
   default (991) back. With `mode: global`, all hosts must share that group id:

   ```bash
   export DOCKER_GID=$(getent group docker | cut -d: -f3)
   ```

4. Deploy, removing the old `sandbox` service with it: `docker stack deploy --prune -c deploy/stack.yml <stack>`.
   `--prune` also removes the old stack's other services that `stack.yml` does not have, Redis included. Without
   `--prune`, run `docker service rm <stack>_sandbox` first.
5. Point the clients at the `router` service, which publishes port 8000. The nodes' ports are not published.

**Check:** `docker service ls --filter name=<stack>_` shows `router` at `2/2`, `sandboxd` at one task per host, and
no `<stack>_sandbox`; `docker network inspect daiv-sandbox-egress -f '{{.Attachable}}'` prints `true`.

## 4. Verify

Wait for the browser image first. `sandboxd` pulls it in the background at start, and a browser start answers `503`
until it is there.

**Check:** `curl -s <service or router>/-/capabilities/` prints `{"browser":true}`. With several hosts the router asks
one node, so also read the start log (`docker service logs` of your service: `<stack>_sandbox` on the one-host
path, `<stack>_sandboxd` with `stack.yml`): a node that logged
`browser image is not present; pulling it, and reporting no browser until then` is ready once it logs
`pulled the browser image`.

Run the smoke check from a checkout of this repository. It creates a session and runs a command, then checks
files, egress and the browser, and closes the session. `SMOKE_URL` is the host and published port of the service
(compose), or of the router (Swarm). It needs Python 3 and no packages:

```bash
SMOKE_URL=http://localhost:8000 SMOKE_API_KEY=<the API key> python3 -I deploy/smoke.py
```

**Check:** the exit code is 0 and every line starts with `ok` (`health`, `nodes`, `legacy_id`, `create`, `seed`,
`run`, `read`, `egress`, `browser_start`, `cdp`, `browser_stop`, `close`). Against a lone `sandboxd`, `nodes` is
`ok` with a note that it was skipped. A `FAIL <name>` line names the step that broke.

Then read the start log (`docker compose -f deploy/compose.yml logs sandbox`, or `docker service logs` of your
service, named as above).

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

Dangling volumes can be 0.6.1's leaked anonymous volumes, or 1.0's own anonymous `/var/lib/daiv-sandbox` volumes from
replicas that ran before the named volume. List them with `docker volume ls -f dangling=true` and inspect each before
you remove it; do not prune blindly.

**Check:** both filters print nothing: `docker ps -aq --filter label=daiv.sandbox.type`, and
`docker network ls -q --filter label=daiv.sandbox.type=egress_network`.

## 7. Roll back

Do this only if you must go back to 0.6.1.

1. Drain as in step 2, but check for 1.0's sessions: `docker ps -q --filter label=daiv.sandbox.kind=sandbox` prints
   nothing, or only containers you accept losing.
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

| Pattern or case                        | 0.6.1 (`grep -E`)                      | 1.0 (Go RE2)                                                                                 |
| -------------------------------------- | -------------------------------------- | -------------------------------------------------------------------------------------------- |
| Backreferences `\1`                    | supported                              | `invalid_pattern`                                                                            |
| GNU word boundaries `\<` `\>`          | supported                              | translated to `\b`, which matches at either edge of a word, so `\>foo` and `foo\<` can match |
| Nested repetition `a**`                | accepted                               | `invalid_pattern`                                                                            |
| Repeat count over 1000, e.g. `a{1001}` | accepted                               | `invalid_pattern` (RE2 limit)                                                                |
| `a{,2}`                                | 0 to 2 repetitions (GNU)               | the literal text `a{,2}`                                                                     |
| `[\d]`                                 | matches `\` or `d`                     | a digit class                                                                                |
| Perl-isms `\d`, `(?i)`, lazy `*?`      | read differently, or literally         | accepted with Perl meaning                                                                   |
| `*TODO*`                               | `exec_failed` (grep warning on stderr) | `invalid_pattern`                                                                            |

### Other differences

- **Grep stops at 201 matches.** 0.6.1 scans everything and then slices to 200, so an unreadable file after the cap
  is no longer reported as `exec_failed`.
- **Unreadable files in grep.** Searches run as the sandbox user, not root. A file it cannot read is skipped: the
  answer holds the other files' matches and an `exec_failed` error that counts the skipped files.
- **Long lines in grep.** A matching line over 2000 characters is cut to a window around the match.
- **Very large listings.** `ls` and `glob` answer `too_large` when their result exceeds 4 MiB, which takes tens of
  thousands of entries.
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
- **The egress dialer keeps running** after the last egress session ends, because `sandboxd` supervises it.
  Removing it by hand does nothing while `sandboxd` runs.
- **Egress does not reach internal addresses by default.** Private addresses and the host's own need a rule that names
  the host exactly, or `DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS`; cloud metadata and other link-local addresses need a
  rule whose `host` is the address, or the setting. 0.6.1 connects to whatever its proxy's network reaches.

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
