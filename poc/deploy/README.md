# Production stack

`stack.yml` replaces the `sandbox` service of `daiv-stack/stack.yml`. Three services:

- `sandbox`: the router, 2 replicas, on `internal`. DAIV keeps calling `http://sandbox:8000`.
- `sandboxd`: one per host (`mode: global`), reaches the host's Docker socket and starts the sandboxes.
- `dialer`: one per host, on the dedicated `egress` network. It shares only the `poc-dialer` volume with
  sandboxd, so egress dials cannot resolve stack services such as `db` or `redis`.

Settings and the `DAIV_SANDBOX_*` mapping are in `env.example`. The one-time switch from today's service is in
[CUTOVER.md](CUTOVER.md). `make -C poc check-docs` keeps the `POC_*` names in these files in step with the code.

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

If this will be the second host, turn on encryption first (see [Encryption](#encryption)).

Prerequisites on the host:

- `runsc` is installed and registered as a Docker runtime.
- The Docker socket's group id is 991 (`stat -c %g /var/run/docker.sock`), because the image bakes `DOCKER_GID=991`.
  Otherwise rebuild the sandboxd image with `--build-arg DOCKER_GID=<gid>`, and pass the published build's
  `VERSION` and `BROWSER_IMAGE` too, or the binary defaults to the local `poc-browser` image:

  ```bash
  docker build --build-arg DOCKER_GID=<gid> --build-arg VERSION=sha-<sha> \
    --build-arg BROWSER_IMAGE=ghcr.io/srtab/daiv-sandbox-next-browser:sha-<sha> --target sandboxd -t <tag> poc
  ```

- `$HOME/.docker/config.json` exists and is readable by uid 10001, for example
  `setfacl -m u:10001:r $HOME/.docker/config.json`. `{}` is fine when there are no registry logins; a bind mount of
  a missing file fails the task. `$HOME` is expanded on the machine running `docker stack deploy`, so that path
  must exist on every host.
- `/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem` exists.

Then join the host to the Swarm. The global services (`sandboxd`, `dialer`) start there and sandboxd announces
itself to the routers within a few seconds. They start on every Swarm node; to keep sandboxes off some nodes,
label the ones that should run them and add a placement constraint to both services, which share a host-local
volume:

```bash
docker node update --label-add daiv.sandbox=true <node>
```

```yaml
deploy:
  placement:
    constraints: [node.labels.daiv.sandbox == true]
```

## Remove a host

Run steps 1 and 2 on the host being removed; `docker ps -q -f name=<stack>_sandboxd.` finds its sandboxd task
container.

1. Stop new sessions on it: `docker exec $(docker ps -q -f name=<stack>_sandboxd.) sandboxd drain on`
   (`drain off` undoes it).
2. Repeat `docker exec $(docker ps -q -f name=<stack>_sandboxd.) sandboxd status` until it prints `sessions=0`.
   Idle running sessions only reach 0 once DAIV closes them or the idle reaper removes them
   (`POC_RUNNING_SESSION_MAX_IDLE_SECONDS`, 4 h by default).
3. `docker node update --availability drain <node>`.
4. Remove the host from the Swarm.

## Rotate keys

Swarm secrets are immutable, and a deploy rolls each service on its own schedule, so for about a minute some
services hold the new key and others the old one, and calls between them answer `403`. Rotate with DAIV drained.

1. Drain DAIV, as in the cutover: `docker service scale <stack>_worker=0 <stack>_scheduler=0`.
2. Create the new secret under a new name:

   ```bash
   openssl rand -hex 32 | docker secret create daiv_sandbox_node_api_key_2 -
   ```

3. In the stack files, point every entry of the key at the new secret with `source:`, and keep the old name as
   `target:` so the file inside the containers keeps its path. Declare the new secret. For the node key, in
   `stack.yml`:

   ```yaml
   services:
     sandbox:
       secrets:
         - daiv_sandbox_api_key
         - source: daiv_sandbox_node_api_key_2
           target: daiv_sandbox_node_api_key
         - source: sentry_dsn
           target: daiv_sandbox_sentry_dsn
     sandboxd:
       secrets:
         - source: daiv_sandbox_node_api_key_2
           target: daiv_sandbox_node_api_key
           uid: "10001"
           mode: 0400
         # the other sandboxd secrets stay as they are

   secrets:
     daiv_sandbox_node_api_key_2:
       external: true
   ```

   For the client key, the `daiv_sandbox_api_key` entry of `sandbox` in `stack.yml`, and of `app`, `worker` and
   `scheduler` in `daiv-stack/stack.yml`, becomes:

   ```yaml
   - source: daiv_sandbox_api_key_2
     target: daiv_sandbox_api_key
   ```

4. Redeploy every service that mounts the key: `sandbox` (the router) and `sandboxd` for the node key; `sandbox`,
   `app`, `worker` and `scheduler` for the client key. Use `docker service update`, which keeps `worker` and
   `scheduler` at 0; `docker stack deploy` would scale them back before the routers have the new key:

   ```bash
   docker service update --detach=false --secret-rm daiv_sandbox_node_api_key \
     --secret-add source=daiv_sandbox_node_api_key_2,target=daiv_sandbox_node_api_key <stack>_sandbox
   docker service update --detach=false --secret-rm daiv_sandbox_node_api_key \
     --secret-add source=daiv_sandbox_node_api_key_2,target=daiv_sandbox_node_api_key,uid=10001,mode=0400 \
     <stack>_sandboxd
   ```

   For the client key:

   ```bash
   for s in sandbox app worker scheduler; do
     docker service update --detach=false --secret-rm daiv_sandbox_api_key \
       --secret-add source=daiv_sandbox_api_key_2,target=daiv_sandbox_api_key "<stack>_$s"
   done
   ```

5. Scale DAIV back to the counts in `daiv-stack/stack.yml`:
   `docker service scale <stack>_worker=4 <stack>_scheduler=1`.
6. Remove the old secret (`docker secret rm daiv_sandbox_node_api_key`) and its declarations in the stack files.

## Encryption

Traffic between hosts has no TLS in the binaries. Set `driver_opts: {encrypted: "true"}` on the `internal`
network before a second host joins; an existing overlay network must be removed and recreated to change it.
