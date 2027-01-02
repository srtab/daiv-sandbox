# DAIV Sandbox

[![GitHub License](https://img.shields.io/github/license/srtab/daiv-sandbox)](https://github.com/srtab/daiv-sandbox/blob/main/LICENSE)
[![Actions Status](https://github.com/srtab/daiv-sandbox/actions/workflows/ci.yml/badge.svg)](https://github.com/srtab/daiv-sandbox/actions)

> [!IMPORTANT]
> From 1.0, daiv-sandbox is a Go service, and `ghcr.io/srtab/daiv-sandbox:main` is that service; `:latest` moves to it
> at the `v1.0.0` tag. `:0.6.1` is the last release of the Python service: pin it to stay there for now.
> [Upgrading to 1.0](docs/upgrading-to-1.0.md) takes a compose or Swarm deployment through the switch.

`daiv-sandbox` runs commands and file operations for [DAIV](https://github.com/srtab/daiv) agents inside per-session
Docker containers. A session is one long-lived sandbox container, from the image the client names, with its
workspace on a volume at `/workspace`. Sandboxes have no network. A session that asks for egress reaches the internet
only through a proxy that enforces its policy and injects its credentials, so secrets never enter the sandbox. A
session can also have a headless browser beside it.

## How it fits together

- **`sandboxd`** runs once per Docker host and owns its Docker socket. It serves the HTTP API, creates and supervises
  the sandboxes, keeps the session locks in memory, removes stopped and idle sessions, and runs the egress proxy.
- **`daiv-agent`** runs inside every sandbox. `sandboxd` mounts it read-only at `/opt/daiv` and talks to it over one
  stream, opened with `docker exec` and multiplexed with yamux. The agent runs the commands, file operations and
  seeding, as the sandbox user.
- **The egress dialer** is a small container per host, `daiv-sandbox-dialer-<node>`, that `sandboxd` launches from
  its own image when egress is configured. It is the only part on a network: the egress proxy dials upstream hosts
  through it. See [Egress](#egress).
- **The router** is optional, for more than one host. See [More than one host](#more-than-one-host).

| Image                                | Holds                                                                                |
| ------------------------------------ | ------------------------------------------------------------------------------------ |
| `ghcr.io/srtab/daiv-sandbox`         | `sandboxd`, the `daiv-agent` it puts in each sandbox, and the `egress-dialer`        |
| `ghcr.io/srtab/daiv-sandbox-router`  | the router                                                                           |
| `ghcr.io/srtab/daiv-sandbox-browser` | Chromium for the session browser; `sandboxd` uses the browser image of its own build |

Tags: `main` follows the main branch, each release is `1.0.0`, `1.0` and `latest`, and every build is also
`sha-<commit>`.

## Quick start

You need a Linux host with Docker. On any host that runs code you do not trust, install
[gVisor](https://gvisor.dev/docs/user_guide/install/) and register it with Docker (`sudo runsc install`, then restart
Docker). With the default runtime, `auto`, sandboxes use `runsc` when Docker has it and `runc` otherwise, and `runc`
shares the host kernel with the sandboxed code.

[`deploy/compose.yml`](deploy/compose.yml) runs one `sandboxd`. Create its secrets next to it: the API key clients
send, and the egress CA.

```bash
cd deploy
mkdir -p secrets
openssl rand -hex 32 > secrets/api_key
openssl req -x509 -newkey rsa:4096 -nodes -keyout secrets/egress_ca.key -out secrets/egress_ca.crt -days 3650 \
  -subj "/CN=daiv-sandbox-egress" -addext "keyUsage=critical,keyCertSign,cRLSign"
```

Keep the `keyUsage` extension: Python 3.13+ rejects a CA without it, so Python's HTTPS calls from the sandbox would
fail while `curl` and `git` work.

Then prepare the host:

- `sandboxd` runs as uid 1001, and compose ignores a secret's `uid` and `mode`, so give it the keys:

  ```bash
  sudo chown 1001:1001 secrets/api_key secrets/egress_ca.key
  sudo chmod 0400 secrets/api_key secrets/egress_ca.key
  ```

- `sandboxd` reaches the Docker socket through the host's docker group. The image assumes GID 991; export the real
  one in the shell that runs compose:

  ```bash
  export DOCKER_GID=$(getent group docker | cut -d: -f3)
  ```

Start it and check it:

```bash
docker compose -f compose.yml up -d
docker compose -f compose.yml logs sandbox | grep runtime   # runtime=runsc, or runc
until curl -s localhost:8000/-/capabilities/ | grep -q true; do sleep 5; done   # the browser image is pulled
SMOKE_URL=http://localhost:8000 SMOKE_API_KEY=$(sudo cat secrets/api_key) python3 -I smoke.py
```

The smoke check creates a session, seeds it, runs a command, reads a file, goes through egress, starts and stops the
browser, and closes the session. It needs Python 3 and no packages; every line starts with `ok`.

## Settings

Every setting is an environment variable. Each one is read from the variable, else from the file named by
`<NAME>_FILE`, else from `/run/secrets/<lower-case name>` (so a Docker secret named `daiv_sandbox_api_key` works as
is), else the default. Setting both the variable and its `_FILE` is an error. At start, `sandboxd` and the router log
one `settings ignored` warning that lists the retired and unknown `DAIV_SANDBOX_*` variables and secrets they were
given. [`deploy/env.example`](deploy/env.example) lists the same settings.

### sandboxd

| Setting                                         | Default                 | Meaning                                                                                                                                                                       |
| ----------------------------------------------- | ----------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `DAIV_SANDBOX_NODE`                             |                         | Node name, 1-63 letters, digits, `-` or `_`. Default: the Docker daemon's name, other characters turned into `-`. `deploy/stack.yml` sets the Swarm node ID.                  |
| `DAIV_SANDBOX_HOST`                             | `0.0.0.0`               | Listen address.                                                                                                                                                               |
| `DAIV_SANDBOX_PORT`                             | `8000`                  | Listen port.                                                                                                                                                                  |
| `DAIV_SANDBOX_API_KEY`                          |                         | Required secret: the key clients send in `X-API-Key`. Behind a router, the node key shared with it.                                                                           |
| `DAIV_SANDBOX_RUNTIME`                          | `auto`                  | `auto` (`runsc` when registered with Docker, else `runc`), `runsc` (refuse to start without it) or `runc`.                                                                    |
| `DAIV_SANDBOX_STATE_DIR`                        | `/var/lib/daiv-sandbox` | State: the live sessions' egress policies and secrets (unencrypted), and the drain flag.                                                                                      |
| `DAIV_SANDBOX_EGRESS_CA_CERT_FILE`              |                         | Egress CA certificate (PEM). Set it with the key, or neither; without them a session with `egress` answers `400`.                                                             |
| `DAIV_SANDBOX_EGRESS_CA_KEY_FILE`               |                         | Egress CA private key (PEM). It stays in `sandboxd`.                                                                                                                          |
| `DAIV_SANDBOX_EGRESS_PROXY_NETWORK`             |                         | Network the egress dialer joins. Default: `DAIV_SANDBOX_NETWORK`.                                                                                                             |
| `DAIV_SANDBOX_NETWORK`                          |                         | Network the egress dialer joins when the above is unset. Default: `bridge`.                                                                                                   |
| `DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS`       |                         | Comma-separated private, host or reserved ranges that any egress policy may reach. Default: none. See [Egress](#egress).                                                      |
| `DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS`            |                         | Comma-separated ranges to treat as private besides the private ranges and the host's own addresses. Default: none.                                                            |
| `DAIV_SANDBOX_DIALER_IMAGE`                     |                         | Egress dialer image. Default: `sandboxd`'s own image, so set it only when `sandboxd` runs outside a container.                                                                |
| `DAIV_SANDBOX_EGRESS_UPSTREAM_CA_FILE`          |                         | Extra CA the egress proxy trusts for upstream connections. In `sandboxd`, `SSL_CERT_FILE` also sets that trust.                                                               |
| `DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE`             |                         | Debugging: a file that receives a copy of the agent link's frames.                                                                                                            |
| `DAIV_SANDBOX_AGENT_DELIVERY`                   | `volume`                | How `daiv-agent` reaches a sandbox: `volume` or `copy`.                                                                                                                       |
| `DAIV_SANDBOX_RUN_UID`                          | `1000`                  | uid of the sandbox's commands.                                                                                                                                                |
| `DAIV_SANDBOX_RUN_GID`                          | `1000`                  | gid of the sandbox's commands.                                                                                                                                                |
| `DAIV_SANDBOX_PIDS_LIMIT`                       | `512`                   | pids limit of a sandbox.                                                                                                                                                      |
| `DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS`        | `30`                    | How long a request waits for a busy session before answering `409`.                                                                                                           |
| `DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS`           | `15`                    | Keepalive interval of the agent link.                                                                                                                                         |
| `DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS`       | `10`                    | Write timeout of the agent link.                                                                                                                                              |
| `DAIV_SANDBOX_DEFAULT_CPUS`                     | `2`                     | CPU quota of a sandbox, `0` for none. A request's `cpus` wins.                                                                                                                |
| `DAIV_SANDBOX_COMMAND_TIMEOUT`                  | `0`                     | Default per-command timeout in seconds, `0` for none. A request's `timeout` wins.                                                                                             |
| `DAIV_SANDBOX_BROWSER_IMAGE`                    |                         | Browser image. Default: the browser image of the same build.                                                                                                                  |
| `DAIV_SANDBOX_BROWSER_START_TIMEOUT_SECONDS`    | `20`                    | How long a browser start waits for Chromium's DevTools port.                                                                                                                  |
| `DAIV_SANDBOX_BROWSER_PIDS_LIMIT`               | `576`                   | Floor of a browser's pids limit, which is 1 per MiB of its memory.                                                                                                            |
| `DAIV_SANDBOX_ENGINE_RUNTIME`                   |                         | gVisor runtime of the Docker engines, registered with `--net-raw`. Empty: sessions cannot ask for `docker`. See [Docker in a session](#docker-in-a-session).                  |
| `DAIV_SANDBOX_ENGINE_IMAGE`                     | `docker:29-dind`        | Docker engine image.                                                                                                                                                          |
| `DAIV_SANDBOX_ENGINE_MEMORY_BYTES`              | `4294967296`            | Memory limit of an engine with all its containers, at least 512 MiB.                                                                                                          |
| `DAIV_SANDBOX_ENGINE_CPUS`                      | `2`                     | CPU quota of an engine with all its containers, `0` for none.                                                                                                                 |
| `DAIV_SANDBOX_ENGINE_PIDS_LIMIT`                | `2048`                  | pids limit of an engine with all its containers.                                                                                                                              |
| `DAIV_SANDBOX_DOCKER_TIMEOUT_SECONDS`           | `60`                    | Timeout of a Docker API call.                                                                                                                                                 |
| `DAIV_SANDBOX_IMAGE_PULL_TIMEOUT_SECONDS`       | `900`                   | Timeout of an image pull.                                                                                                                                                     |
| `DAIV_SANDBOX_STOP_TIMEOUT_SECONDS`             | `2`                     | Grace before `SIGKILL` when stopping a session.                                                                                                                               |
| `DAIV_SANDBOX_DOCKER_CONFIG`                    |                         | Registry logins, `auths` only (credential helpers are not run); must exist if set. Default: the first found of `$DOCKER_CONFIG/config.json` and `$HOME/.docker/config.json`.  |
| `DAIV_SANDBOX_REAPER_ENABLED`                   | `true`                  | Remove stopped and idle sessions.                                                                                                                                             |
| `DAIV_SANDBOX_REAPER_INTERVAL_SECONDS`          | `600`                   | Reaper sweep interval.                                                                                                                                                        |
| `DAIV_SANDBOX_SESSION_GRACE_SECONDS`            | `21600`                 | Age after which a stopped session is removed.                                                                                                                                 |
| `DAIV_SANDBOX_MAX_STOPPED_SESSIONS`             | `30`                    | Cap on stopped sessions; the least recently used go first.                                                                                                                    |
| `DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS` | `14400`                 | Idle age after which a running session is removed, `0` to disable. A background command idle longer may lose its session.                                                     |
| `DAIV_SANDBOX_FS_PRUNE_DIRS`                    |                         | Directory names `fs/glob` and `fs/grep` skip, comma-separated. Empty: the built-in list (`.git`, `__pycache__`, `.cache`, `target`, …). A value replaces it for new sessions. |
| `DAIV_SANDBOX_ROUTERS`                          |                         | Comma-separated routers to announce to: `host:port` for plain http, or a URL such as `https://router.example.com`. Empty: no announcing.                                      |
| `DAIV_SANDBOX_ADVERTISE_URL`                    |                         | URL the routers use to reach this node. Default: plain http, derived from the route to the first router. Required with an `https` router.                                     |
| `DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS`        | `5`                     | Announcement interval.                                                                                                                                                        |
| `DAIV_SANDBOX_SENTRY_DSN`                       |                         | Optional secret: send errors to Sentry.                                                                                                                                       |
| `DAIV_SANDBOX_ENVIRONMENT`                      | `production`            | `production` or `local`.                                                                                                                                                      |
| `DAIV_SANDBOX_SENTRY_TRACES_SAMPLE_RATE`        | `0`                     | Accepted, does nothing: the service sends no traces.                                                                                                                          |
| `DAIV_SANDBOX_SENTRY_SEND_DEFAULT_PII`          | `false`                 | Let Sentry collect request data.                                                                                                                                              |
| `DAIV_SANDBOX_LOG_LEVEL`                        | `info`                  | `debug`, `info`, `warning` or `error`, in any case; `critical` is read as `error`.                                                                                            |

### Router

| Setting                                  | Default   | Meaning                                                             |
| ---------------------------------------- | --------- | ------------------------------------------------------------------- |
| `DAIV_SANDBOX_HOST`                      | `0.0.0.0` | Listen address.                                                     |
| `DAIV_SANDBOX_PORT`                      | `8000`    | Listen port.                                                        |
| `DAIV_SANDBOX_API_KEY`                   |           | Required secret: the key clients send.                              |
| `DAIV_SANDBOX_NODE_API_KEY`              |           | Required secret: must equal the nodes' `DAIV_SANDBOX_API_KEY`.      |
| `DAIV_SANDBOX_ANNOUNCE_INTERVAL_SECONDS` | `5`       | Must equal the nodes' value.                                        |
| `DAIV_SANDBOX_NODE_FORGET_SECONDS`       | `86400`   | Drop a node not seen for this long; more than 3 announce intervals. |

The Sentry settings and `DAIV_SANDBOX_LOG_LEVEL` work as in `sandboxd`.

### Retired

These 0.6.1 settings are ignored, with the warning above: `DAIV_SANDBOX_API_V1_STR` (routes are served at the root;
set a prefix at your proxy), `DAIV_SANDBOX_EGRESS_PROXY_IMAGE`, `DAIV_SANDBOX_EGRESS_PROXY_PORT`,
`DAIV_SANDBOX_EGRESS_PROXY_START_TIMEOUT_SECONDS`, `DAIV_SANDBOX_EGRESS_PROXY_RUNTIME`,
`DAIV_SANDBOX_EGRESS_PROXY_MEMORY_BYTES` and `DAIV_SANDBOX_EGRESS_PROXY_CPUS` (the egress dialer is not
configurable), `DAIV_SANDBOX_REDIS_URL`, `DAIV_SANDBOX_SESSION_LOCK_TTL_SECONDS` and
`DAIV_SANDBOX_SESSION_LOCK_REFRESH_SECONDS` (there is no Redis; session locks are in memory).

## More than one host

Run one `sandboxd` per host and put the router in front. [`deploy/stack.yml`](deploy/stack.yml) is a Swarm stack with
two router replicas and `sandboxd` in `mode: global`. Create the dialers' network before the first deploy, with
`docker network create --driver overlay --attachable daiv-sandbox-egress`. One host needs no router.

- `sandboxd` keeps its session locks and egress state to itself, so there is exactly one per Docker daemon: of two
  with the same node name, the one that started later exits at start. Update it with `order: stop-first`.
- Each `sandboxd` announces itself to the routers in `DAIV_SANDBOX_ROUTERS`, so a router needs no list of nodes.
- Nodes and routers send each other the nodes' API key. The stack's overlay network encrypts it. On a network that
  does not, put TLS in front of every node and router and set `https` URLs in `DAIV_SANDBOX_ROUTERS` and
  `DAIV_SANDBOX_ADVERTISE_URL`; `sandboxd` warns at start about each plain `http` one that leaves the host. A node
  announces to every address a router's name resolves to, and checks the certificate against that name and the system
  roots (`SSL_CERT_FILE` sets them). Announcements ignore `HTTP_PROXY` and `HTTPS_PROXY`.
- A new session goes to the live, undrained node with the fewest sessions. Its id is `<node>.<container id>`, and the
  router sends each later request to the node the id names. When that node is down, its sessions answer `503` and
  the other nodes carry on.
- Clients send the router `DAIV_SANDBOX_API_KEY`, and the router swaps it for `DAIV_SANDBOX_NODE_API_KEY`, the nodes'
  key. `GET /-/nodes/` on the router lists the nodes it knows.
- To take a node out of rotation, run `sandboxd drain on` in its container (`sandboxd drain off` to undo,
  `sandboxd status` to see it). A draining node keeps its sessions and takes no new ones, and the flag survives a
  restart.

## Egress

Egress is on when `DAIV_SANDBOX_EGRESS_CA_CERT_FILE` and `DAIV_SANDBOX_EGRESS_CA_KEY_FILE` are set. A session created
with an `egress` block then gets the egress CA in its trust settings and `HTTP_PROXY`/`HTTPS_PROXY` pointing at its
agent on `127.0.0.1:3128`. The agent carries each connection to the egress proxy in `sandboxd`, which checks the
session's policy against the real destination, terminates TLS where it must with a certificate signed by the egress
CA, injects the rule's secret, and dials the upstream host through the egress dialer. A session without an `egress`
block has no way out.

The dialer is one container per node, `daiv-sandbox-dialer-<node>`. `sandboxd` launches it from its own image, as
uid 1001, on `runc`, read-only, with no capabilities, and reaches it over a yamux link through `docker exec`. It joins
`DAIV_SANDBOX_EGRESS_PROXY_NETWORK`, else `DAIV_SANDBOX_NETWORK`, else `bridge`. `sandboxd` recreates it when it is
gone or out of date, and keeps it running after the last egress session ends. Give it a network that reaches the
internet and none of your internal services. `sandboxd` warns at start when the dialer's network is one `sandboxd`
itself is on. On Swarm the network must be an attachable overlay that `sandboxd` does not join.

The dialer checks each address after name resolution, just before it connects, and the request answers `502` when it
refuses one:

- **Internal addresses** are reachable only when the rule that allows the request names the host exactly, with no
  wildcard; `default: allow` and wildcard rules do not reach them. They are the private ranges (RFC 1918,
  `100.64.0.0/10`, `198.18.0.0/15`, `240.0.0.0/4`, `fc00::/7`), the host's own addresses (an IPv6 one with its `/64`),
  and `DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS`. `sandboxd` reads the host's addresses once, at start, from a short-lived
  container on the host's network, and does not start without them; restart it when the host's public address changes.
- **Loopback, link-local, cloud metadata and other reserved addresses** are refused even then, unless the rule's `host`
  is the address itself.
- **`DAIV_SANDBOX_EGRESS_ALLOW_PRIVATE_CIDRS`** lists ranges that any policy may reach.

The dialer cannot tell that another machine of yours is internal when its address is public: list such ranges, for
example the other hosts of a Swarm, in `DAIV_SANDBOX_EGRESS_INTERNAL_CIDRS`.

An `egress` block on `POST /session/`:

```json
{
  "base_image": "python:3.14",
  "egress": {
    "policy": {
      "default": "deny",
      "intercept": "credentialed",
      "rules": [
        {
          "host": "*.github.com",
          "methods": ["GET", "POST"],
          "inject": "github-token"
        },
        { "host": "pypi.org", "methods": ["*"] }
      ]
    },
    "secrets": {
      "github-token": { "header": "Authorization", "value": "Bearer ghp_…" }
    }
  }
}
```

- **`policy.default`**: `deny` (only hosts with a matching rule are reachable) or `allow` (every host is, except at
  internal addresses). A `deny` policy with no rules answers `422`.
- **`policy.intercept`**: `all` (terminate TLS on every connection) or `credentialed` (only for hosts that inject a
  secret, restrict methods or have a path-scoped rule; tunnel the rest untouched).
- **`policy.rules`**: per-host rules, first match wins. `host` is a glob, matched case-insensitively. `methods`
  restricts the HTTP methods (`["*"]` allows all). `inject` names a secret whose header is set on requests to the
  host. `path_prefix` (for example `/group/app.git`) limits the rule to request paths under that prefix, on whole
  segments with the query ignored; it cannot be combined with a `methods` restriction, and a path with a `.` or `..`
  segment never matches it. List path-scoped rules before a host-wide rule for the same host.
- **`secrets`**: named `{ "header", "value" }` pairs. They stay in `sandboxd`, are redacted from logs, and never reach
  the sandbox. The session's browser gets a secret only on `https` requests that its own page or the user sent.
  `TRACE` and `TRACK` requests go out without the secret, because their reply can echo it.

`PUT /session/{id}/egress/` takes the same body and replaces a live session's policy and secrets, for example to
rotate a short-lived token. Open tunnels, WebSockets and requests that the new policy does not allow are closed, as are
untouched tunnels to a host it now intercepts and connections to a host that its rules no longer name exactly; the rest
carry on. It answers `204`, `404` for an unknown session, or `409` for a session created without egress.

Clients that pin certificates fail on intercepted hosts. Only clients that honour `HTTP_PROXY`/`HTTPS_PROXY` (or speak
HTTP `CONNECT` to `127.0.0.1:3128`) get out; SSH-based git and other protocols that ignore them have no route.

## The browser

A session can have a headless Chromium, for DAIV's browser tools, in a container of its own from
`ghcr.io/srtab/daiv-sandbox-browser`. `GET /-/capabilities/` answers `"browser": true` once that image is present;
`sandboxd` pulls it in the background at start.

- It runs on the sandbox's runtime as a non-root user, with no network, no capabilities, `no-new-privileges`, and the
  memory and CPU limits given on each start. Its pids limit is 1 per MiB of its memory, at least
  `DAIV_SANDBOX_BROWSER_PIDS_LIMIT`. A page that runs out of memory kills the browser alone.
- Its own `daiv-agent` is Chromium's proxy: `localhost` goes to the sandbox's loopback, so the agent's dev servers are
  reachable, and everything else goes through the session's egress, or nowhere when the session has none.
- Chromium accepts DevTools connections only from its extension's origin. Clients reach DevTools through
  `WS /session/{id}/browser/cdp`.
- Cookies, storage and the open tabs live in the container's writable layer, so they come back on the next start.
  About 300 MB per running browser.

`POST /session/{id}/browser/` takes multipart fields `request`
(`{"memory_bytes": int, "cpus": float, "extension_sha256": str}`) and `extension_archive` (the extension zip, which
may be left out once the container has that digest; `412` when it hasn't). `DELETE /session/{id}/browser/` saves the
open tabs and stops the browser (`?force=true` removes it); a session or browser that is gone answers `200` with empty
values. `WS /session/{id}/browser/cdp` carries one raw stream to the DevTools port as binary frames; an unknown session,
or a browser that is not running, closes with `4404`.

## Docker in a session

A session created with `"docker": true` gets a Docker engine of its own, so `docker run`, `docker build`, Compose and
Testcontainers work from its commands. It is off by default, and needs gVisor registered a second time, with
`--net-raw`, in the host's `/etc/docker/daemon.json`:

```json
{
  "runtimes": {
    "runsc-docker": {
      "path": "/usr/bin/runsc",
      "runtimeArgs": [
        "--net-raw",
        "--overlay2=none",
        "--file-access-mounts=exclusive"
      ]
    }
  }
}
```

`--file-access-mounts=exclusive` makes the engine unpack images about 2.7 times faster, by not checking its own files
against the host. `/workspace`, which the sandbox changes too, stays checked.

Restart Docker and set `DAIV_SANDBOX_ENGINE_RUNTIME=runsc-docker`. `sandboxd` refuses to start when Docker is older
than 24, or when that runtime is not gVisor or lacks `--net-raw`. `GET /-/capabilities/` then answers `"docker": true`;
without it such a session answers `400`. The router places these sessions on nodes that have it.

- **The sandbox image brings the `docker` CLI**, with the Compose and Buildx plugins if you want them. `DOCKER_HOST`
  points it at the engine.
- **The engine is a container next to the sandbox** (`docker:29-dind`), also with `network_mode=none`. It starts with
  the session, and the first Docker command waits for it, about 10 seconds. It stops, restarts and is removed with the
  session. Images, containers and volumes last until the session is removed.
- **`/workspace` is the same directory in both**, so bind mounts below it work. Other paths of the sandbox do not
  exist in the engine.
- **Published TCP ports open on the sandbox's `localhost`**, so `-p 5432:5432` is reached at `localhost:5432`, from the
  session's browser too. A container whose port a process of the sandbox already uses does not start, as on any Docker
  host. UDP ports and those of `--network host` containers are not forwarded.
- **Pulls, builds and containers use the session's egress policy.** Without an `egress` block the engine cannot pull;
  with `default: deny`, allow the registry's hosts (for Docker Hub `registry-1.docker.io`, `auth.docker.io`,
  `production.cloudfront.docker.com` and `production.cloudflare.docker.com`). The CLI hands containers and builds the
  proxy through `HTTP_PROXY`, so HTTP between services by name needs their names in `NO_PROXY`. Java ignores those
  variables: give it `-Dhttps.proxyHost=172.17.0.1 -Dhttps.proxyPort=3128`, or a proxy in Maven's `settings.xml`.
- **Containers and build steps trust the egress CA**, with no change to the image, the Dockerfile or the command. Each
  one gets the CA files at `/dev/daiv-ca`, the variables that point clients at them (`SSL_CERT_FILE`, `CURL_CA_BUNDLE`,
  `REQUESTS_CA_BUNDLE`, `PIP_CERT`, `GIT_SSL_CAINFO`, `CARGO_HTTP_CAINFO`, `AWS_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`,
  `DENO_CERT`, `APT_CONFIG`, `WGETRC`, `JAVA_TOOL_OPTIONS`), and the CA in its system bundle. A variable that the image
  or the command sets is left alone, except that Java's options are put before yours.
  - A build leaves no CA in the image, unless a `RUN` step copies the system bundle elsewhere. `docker commit` and the
    legacy builder keep the certificate, which is public, in the image's system bundle. The build steps of an image
    with `apk` get the CA from the variables only, because `apk upgrade` does not replace a bundle that was changed.
  - The variables name a copy of the image's bundle from when the container started. A CA that the container adds
    later with `update-ca-certificates` works for clients that also read `/etc/ssl/certs`, such as OpenSSL's defaults
    and Go. For the others, set their variable to a bundle of your own with both CAs; the egress CA is
    `/dev/daiv-ca/egress.pem`.
  - Clients with built-in roots or pinned certificates still fail, and so do the steps of a builder from
    `docker buildx create`. Use `intercept: credentialed` for those: it does not intercept hosts without a secret.
  - Java prints `Picked up JAVA_TOOL_OPTIONS` on stderr, and no longer reads certificates added to the image's own
    `cacerts`; set `-Djavax.net.ssl.trustStore` in `JAVA_TOOL_OPTIONS` to use those.
- **Limits** apply to the engine and all its containers together: `DAIV_SANDBOX_ENGINE_MEMORY_BYTES`,
  `DAIV_SANDBOX_ENGINE_CPUS` and `DAIV_SANDBOX_ENGINE_PIDS_LIMIT`. Its disk use has no limit. A command that times out
  leaves the containers it started running.

## Security model

- **gVisor when available.** `DAIV_SANDBOX_RUNTIME=auto` uses `runsc` when Docker has it registered and warns at start
  when it does not. Set `runsc` to refuse to start without it. Install gVisor on every host that runs untrusted code.
- **Non-root, no capabilities.** Sandboxes run as `DAIV_SANDBOX_RUN_UID:DAIV_SANDBOX_RUN_GID` (`1000:1000`) with every
  capability dropped and `no-new-privileges`. PID 1 is `daiv-agent init`, which reaps orphaned processes. The agent is
  mounted read-only.
- **Limits.** Each sandbox has a pids limit (`DAIV_SANDBOX_PIDS_LIMIT`, 512) and a CPU quota
  (`DAIV_SANDBOX_DEFAULT_CPUS`, 2), and a request may set memory and CPUs. A timed-out command is killed with every
  process it started.
- **Egress only through the proxy.** Sandboxes and browsers run with `network_mode=none`. Secrets live in `sandboxd`
  and are injected on the way out. Only the dialer has a network. It refuses internal addresses that no rule names (see
  [Egress](#egress)); still keep it on a network that does not reach your internal services.
- **A session's Docker engine is root inside gVisor.** It has the capabilities Docker needs and no seccomp profile, so
  gVisor alone separates it from the host, and it never runs on another runtime. It has no network, does not see the
  host's Docker socket, and mounts only its own data and the session's workspace. Whoever drives it can read and
  change that workspace as root.
- **`sandboxd` is root-equivalent on its host**, because it holds the Docker socket, although it runs as uid 1001.
  Keep its port off the internet, keep `DAIV_SANDBOX_API_KEY` secret, and put TLS in front of it (or the router) when
  traffic leaves the host: requests carry egress secrets. The state directory holds those secrets unencrypted.
- Seed archives are checked in the agent: absolute paths and `..` are rejected, and links that leave the destination,
  hardlinks, devices and FIFOs are skipped.

[`QUANTUM_SAFE.md`](QUANTUM_SAFE.md) records which TLS is post-quantum and what stays classical.

## API

The API is 0.6.1's plus an optional `docker` on `POST /session/`, and DAIV's client uses it unchanged. Every route is served at the root; put a prefix,
such as `/api/v1`, at your proxy. A path without its trailing slash, or with an extra one, is redirected with `307`.

`sandboxd` and the router both serve the OpenAPI document and its pages:

- `GET /openapi.json`
- `GET /docs`: Swagger UI
- `GET /redoc`: ReDoc

The pages load Swagger UI and ReDoc from jsDelivr, and the spec from the relative URL `openapi.json`, so they work
behind a proxy prefix.

| Route                                                         | What it does                                                                                |
| ------------------------------------------------------------- | ------------------------------------------------------------------------------------------- |
| `POST /session/`                                              | Start a session from `base_image`, with optional `environment`, limits, `egress`, `docker`. |
| `POST /session/{id}/seed/`                                    | Fill `/workspace/repo`, `/workspace/skills` and `/workspace/repos` from tar archives, once. |
| `POST /session/{id}/fs/{ls,read,grep,glob,write,edit,delete}` | File operations under `/workspace`; each operation's outcome is in the `200` body.          |
| `POST /session/{id}/`                                         | Run commands and wait for them.                                                             |
| `POST /session/{id}/exec/`                                    | Start a command in the background.                                                          |
| `GET /session/{id}/exec/{exec_id}?wait=<seconds>`             | A background command's status and output.                                                   |
| `GET /session/{id}/`                                          | `204` when the session exists (a stopped one is restarted), else `404`.                     |
| `DELETE /session/{id}/`                                       | Close: stop the sandbox, or remove it with `?force=true`.                                   |
| `PUT /session/{id}/egress/`                                   | Replace the session's egress policy and secrets.                                            |
| `POST`, `DELETE /session/{id}/browser/`                       | Start and stop the browser.                                                                 |
| `WS /session/{id}/browser/cdp`                                | Tunnel to the browser's DevTools port.                                                      |
| `GET /-/health/`, `/-/version/`, `/-/capabilities/`           | Health, version and capabilities; no key needed.                                            |
| `GET /-/node/`, `POST` and `DELETE /-/node/drain`             | `sandboxd` only: node status, and draining.                                                 |
| `GET /-/nodes/`                                               | Router only: the nodes it knows.                                                            |

Every route under `/session/` and the drain routes need the `X-API-Key` header (`403` without it). An unknown session
answers `404`, a session busy for longer than `DAIV_SANDBOX_SESSION_LOCK_WAIT_SECONDS` answers `409`, and a Docker
fault answers `503`, which is worth a retry.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Go runs in a container through the `Makefile`, so a host needs Docker, `make`
and [`uv`](https://docs.astral.sh/uv/) for the Python test harness.

## License

This project is licensed under the [Apache 2.0 License](LICENSE).

## Support & Community

For questions or support, please open an issue in the GitHub repository. Contributions, suggestions, and feedback are
greatly appreciated!
