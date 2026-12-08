# Production stack

`stack.yml` replaces the `sandbox` service of `daiv-stack/stack.yml`. Three services:

- `sandbox`: the router, 2 replicas, on `internal`. DAIV keeps calling `http://sandbox:8000`.
- `sandboxd`: one per host (`mode: global`), reaches the host's Docker socket and starts the sandboxes.
- `dialer`: one per host, on the dedicated `egress` network. It shares only the `poc-dialer` volume with
  sandboxd, so egress dials cannot resolve stack services such as `db` or `redis`.

Settings and the `DAIV_SANDBOX_*` mapping are in `env.example`.

## Secrets

All are external. Create the new one before deploying:

```bash
openssl rand -hex 32 | docker secret create daiv_sandbox_node_api_key -
```

- `daiv_sandbox_api_key`: the key DAIV sends. Only the router mounts it.
- `daiv_sandbox_node_api_key`: the node key. The router reads it as `POC_NODE_API_KEY`, sandboxd as `POC_API_KEY`;
  it authenticates router-to-node calls, announcements and drain.
- `sentry_dsn`, `daiv_sandbox_egress_ca_cert`, `daiv_sandbox_egress_ca_key`: as today.

## Add a host

Prerequisites on the host:

- `runsc` is installed and registered as a Docker runtime.
- The Docker socket's group id is 991 (`stat -c %g /var/run/docker.sock`), because the image bakes `DOCKER_GID=991`.
  Otherwise rebuild the sandboxd image with `--build-arg DOCKER_GID=<gid>`.
- `$HOME/.docker/config.json` exists and is readable by uid 10001, for example
  `setfacl -m u:10001:r $HOME/.docker/config.json`. Without registry logins private pulls fail; a missing file
  means anonymous pulls.
- `/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem` exists.

Then join the host to the Swarm. The global services (`sandboxd`, `dialer`) start there and sandboxd announces
itself to the routers within a few seconds.

## Remove a host

1. Stop new sessions on it: `docker exec <sandboxd container> sandboxd drain on` (`drain off` undoes it).
2. Wait until `GET /-/nodes/` on a router shows the node's sessions at 0.
3. `docker node update --availability drain <node>`.
4. Remove the host from the Swarm.

## Rotate keys

Swarm secrets are immutable. Create the new secret under a new name, point the file's `secrets:` entry at it
(keeping `target:`), then run `docker stack deploy -c stack.yml <stack>`. To rotate the node key, do it for
the router and sandboxd in the same deploy so they never disagree.

## Encryption

Traffic between hosts has no TLS in the binaries. Set `driver_opts: {encrypted: "true"}` on the `internal`
network before a second host joins; an existing overlay network must be removed and recreated to change it.
