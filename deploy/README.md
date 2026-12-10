# Production stack

`stack.yml` replaces the `sandbox` service of `daiv-stack/stack.yml`. Two services:

- `sandbox`: the router, 2 replicas, on `internal`. DAIV keeps calling `http://sandbox:8000`.
- `sandboxd`: one per host (`mode: global`), reaches the host's Docker socket and starts the sandboxes.

sandboxd launches and supervises its own egress dialer, container `daiv-sandbox-dialer-<node>`, on the host's default
bridge (or `DAIV_SANDBOX_EGRESS_PROXY_NETWORK`). It is on none of the stack's networks, so egress dials cannot
resolve stack services such as `db` or `redis`. `docker stack rm` leaves it: remove it with
`docker rm -f $(docker ps -aq --filter label=daiv.sandbox.kind=dialer)`.

Settings and the retired names are in `env.example`. The one-time switch from today's service is in
[CUTOVER.md](CUTOVER.md). `make check-docs` keeps the `DAIV_SANDBOX_*` names in these files in step with the code.

## Secrets

All are external, and come from the vault like every other secret of the stack: daiv-stack's deploy creates the ones
listed in `docker_secrets` (`group_vars/all/vars.yml`), with values from `group_vars/all/vault.yml`. The new one is
added there before the cutover (CUTOVER.md step 1).

- `daiv_sandbox_api_key`: the key DAIV sends. Only the router mounts it.
- `daiv_sandbox_node_api_key`: the node key. The router reads it as `DAIV_SANDBOX_NODE_API_KEY`, sandboxd as `DAIV_SANDBOX_API_KEY`;
  it authenticates router-to-node calls, announcements and drain.
- `sentry_dsn`, `daiv_sandbox_egress_ca_cert`, `daiv_sandbox_egress_ca_key`: as today.

## Add a host

If this will be the second host, turn on encryption first (see [Encryption](#encryption)).

Prerequisites on the host:

- `runsc` is installed and registered as a Docker runtime.
- The Docker socket's group id is 991 (`stat -c %g /var/run/docker.sock`), because the image bakes `DOCKER_GID=991`.
  Otherwise rebuild the sandboxd image with `--build-arg DOCKER_GID=<gid>`, and pass the published build's
  `VERSION` and `BROWSER_IMAGE` too, or the binary defaults to the local `daiv-sandbox-browser:dev` image:

  ```bash
  docker build --build-arg DOCKER_GID=<gid> --build-arg VERSION=sha-<sha> \
    --build-arg BROWSER_IMAGE=ghcr.io/srtab/daiv-sandbox-next-browser:sha-<sha> --target sandboxd -t <tag> .
  ```

- `$HOME/.docker/config.json` exists and is readable by uid 1001, for example
  `setfacl -m u:1001:r $HOME/.docker/config.json`. `{}` is fine when there are no registry logins; a bind mount of
  a missing file fails the task. `$HOME` is expanded on the machine running `docker stack deploy`, so that path
  must exist on every host.
- `/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem` exists.

Then join the host to the Swarm. The global `sandboxd` service starts there and announces itself to the routers
within a few seconds. It starts on every Swarm node; to keep sandboxes off some nodes, label the ones that should
run them and add a placement constraint to it:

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
   (`DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS`, 4 h by default).
3. `docker node update --availability drain <node>`.
4. Remove the host from the Swarm.

## Rotate keys

Swarm secrets are immutable, and a deploy rolls each service on its own schedule, so for about a minute some
services hold the new key and others the old one, and calls between them answer `403`. Rotate with DAIV drained.
The node key is `daiv_sandbox_node_api_key`; the client key, the one DAIV sends, is `daiv_sandbox_api_key`. Below,
`<key>` is the one being rotated.

1. Add the new secret under a new name, `<key>_2`, through the vault. A daiv-stack MR adds it, and is deployed by
   the pipeline before DAIV is drained; nothing mounts it yet. In a daiv-stack checkout:

   ```bash
   openssl rand -hex 32 | ansible-vault encrypt_string --ask-vault-pass --stdin-name vault_<key>_2
   ```

   The output goes into `group_vars/all/vault.yml`, and `docker_secrets` in `group_vars/all/vars.yml` gains:

   ```yaml
   - name: <key>_2
     data: "{{ vault_<key>_2 }}"
   ```

   **Check:** `docker secret ls --filter name=<key>_2 -q` prints one id.

   From here to step 6, hold daiv-stack's merges and deploys as in CUTOVER.md step 2: a stack deploy in between
   scales `worker` and `scheduler` back and returns the services to the old key.

2. Drain DAIV: `docker service scale <stack>_worker=0 <stack>_scheduler=0`.
3. Prepare this edit of the stack files; step 6 merges it. Point every entry of the key at the new secret with
   `source:`, and keep the old name as `target:` so the file inside the containers keeps its path. Declare the new
   secret. For the node key, in `stack.yml`:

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
           uid: "1001"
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
     --secret-add source=daiv_sandbox_node_api_key_2,target=daiv_sandbox_node_api_key,uid=1001,mode=0400 \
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
6. Remove the old key. A daiv-stack MR carries the edit of step 3, removes the old secret's declarations from the
   stack files, and removes its entry from `docker_secrets` and its `vault_<key>` variable from the vault. Deploy it,
   then end the hold. The deploy never removes a secret, so remove the old one by hand:

   ```bash
   docker secret rm <key>
   ```

   **Check:** `docker secret ls --filter name=<key> -q` prints one id, the `_2` one.

## Encryption

Traffic between hosts has no TLS in the binaries. Set `driver_opts: {encrypted: "true"}` on the `internal`
network before a second host joins; an existing overlay network must be removed and recreated to change it.
