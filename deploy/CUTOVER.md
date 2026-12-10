# Cutover runbook

The one production switch from today's `sandbox` service to the Go stack in [`stack.yml`](stack.yml). Every step
ends with a **Check:** line, the command and the output that means it worked. Do not go on when a check fails.
**Operator check** marks a fact this repository cannot show: confirm it before the day.

Production is the Swarm stack `daiv`, deployed as user `daiv` from `/home/daiv`. Today it runs on one host, `dip-daiv`
(daiv-stack's `inventory.ini`). `worker` and `scheduler` run 4 and 1 replicas. Settings are in
[`env.example`](env.example); host and key operations are in the [README](README.md). `docker` commands need a user
with Docker access on the host; only deploys, and pulls that need `daiv`'s registry logins, must run as `daiv`.

Sessions from either side are lost on each switch. DAIV starts new ones, because an unknown session id answers 404
on both sides.

## How production deploys

daiv-stack's `docker-deploy` Ansible role (v6.0.0, `requirements.yml`) deploys `stack.yml`. In order, it:

1. logs `daiv` in to `git-registry.eurotux.com`, and copies `env_files/` and `configs/` into `/home/daiv`;
2. creates the Swarm secrets listed in `docker_secrets` (`group_vars/all/vars.yml`), with values from the vault
   (`group_vars/all/vault.yml`);
3. renders `/home/daiv/bin/deploy.sh`, copies `stack.yml` into `/home/daiv`, and runs the script as `daiv`. The
   script exports `ENVIRONMENT=production`, changes to `/home/daiv` and runs
   `docker stack deploy -c stack.yml daiv --with-registry-auth --prune`.

So each state change below (drain, switch, resume, and each rollback step) is one merge request (MR) merged into
daiv-stack's `master`; its pre-commit hook `no-commit-to-branch` blocks direct commits. Each is deployed in one of
two ways:

- **The pipeline.** In GitLab, CI/CD → Pipelines → Run pipeline on `master`, with the variable
  `ENVIRONMENT=production`, as daiv-stack's README describes.
  - `.gitlab-ci.yml` passes `auto_build_deploy: "true"` to the shared template in `dipops/gitlab-ci-templates`,
    which is not in daiv-stack.
  - **Operator check:** whether a merge into `master` also deploys production by itself. If it does, merging an
    MR is its deploy.
- **By hand**, only when the pipeline is not available, and only for an MR whose one deployed change is in
  `stack.yml`. This path creates no secret and copies no `env_files` or `configs`. On the host:

  ```bash
  sudo install -o daiv -g daiv -m 0644 <the merged stack.yml> /home/daiv/stack.yml
  sudo -iu daiv sh /home/daiv/bin/deploy.sh
  ```

**Check, after every deploy:** the pipeline's deploy job, or `deploy.sh`, succeeded, and on the host
`sudo sha256sum /home/daiv/stack.yml` prints the same hash as `git show <the MR's merge commit>:stack.yml |
sha256sum` in a daiv-stack checkout.

Never run `docker stack deploy` by hand as another user or from another directory:

- `stack.yml` reads `${ENVIRONMENT:?err}`. Without `ENVIRONMENT=production` the deploy stops; with another value,
  DAIV runs with `DJANGO_SETTINGS_MODULE=daiv.settings.<value>`.
- The deploying shell expands `$HOME/.docker/config.json`, which today's `sandbox` and the new `sandboxd` mount.
  - Only `/home/daiv/.docker/config.json` holds the `git-registry.eurotux.com` login the role makes.
  - As another user, `sandboxd` mounts another file, or fails to start if there is none.
  - If that file exists without the login, nothing fails until the first DAIV job on a private session image.
- The relative paths (`./skills`, `env_files/...`, `configs/...`) resolve from the current directory, and only
  `/home/daiv` holds the copies the role made.
- A deploy of a `stack.yml` that is not merged into `master` is undone by the next pipeline run. Its `--prune`
  removes `sandboxd` and `dialer`, a silent rollback, or it restarts `worker` and `scheduler` mid-cutover.

## 1. Before the day

- The branch is merged to `main`, so CI has published the `:main` tags of the four new images. The four ghcr packages
  (`daiv-sandbox-sandboxd`, `daiv-sandbox-router`, `daiv-sandbox-dialer`, `daiv-sandbox-next-browser`) are pullable
  with `daiv`'s registry logins, which `--with-registry-auth` sends. New ghcr packages usually start private: make
  them public, or log `daiv` in to ghcr.

  **Check:** on the host, for each of the four images,
  `sudo -iu daiv docker manifest inspect ghcr.io/srtab/<image>:main > /dev/null && echo ok` prints `ok`.

- Every setting in daiv-stack's `env_files/all/sandbox.env` is mapped, using the retired-names list
  in `env.example`.

  **Check:** each variable of that file is either set in `stack.yml` or listed there as "not needed".

- The node key comes from the vault, like every other secret. A daiv-stack MR adds it, and is deployed by the
  pipeline (the hand path creates no secret). Nothing mounts it yet. In a daiv-stack checkout:

  ```bash
  openssl rand -hex 32 | ansible-vault encrypt_string --ask-vault-pass --stdin-name vault_daiv_sandbox_node_api_key
  ```

  The output goes into `group_vars/all/vault.yml`, and `docker_secrets` in `group_vars/all/vars.yml` gains:

  ```yaml
  - name: daiv_sandbox_node_api_key
    data: "{{ vault_daiv_sandbox_node_api_key }}"
  ```

  **Check:** `docker secret ls --filter name=daiv_sandbox_node_api_key -q` prints one id.

- sandboxd's prerequisites hold on each host. sandboxd runs as uid 1001 and stops at start when one is missing.
  - `runsc` is installed and registered as a Docker runtime.

    **Check:** `docker run --rm --runtime runsc alpine true` exits 0.

  - The Docker socket's group id is 991, which the image bakes in. Otherwise, rebuild sandboxd as the README's
    [Add a host](README.md#add-a-host) says.

    **Check:** `stat -c %g /var/run/docker.sock` prints `991`.

  - `/home/daiv/.docker/config.json` is readable by uid 1001. The role's login task writes this file when the
    login changes, which can drop the ACL, so step 3 repeats the check.

    ```bash
    sudo setfacl -m u:1001:r /home/daiv/.docker/config.json
    ```

    **Check:** this prints `ok`, reading the file as sandboxd does:

    ```bash
    docker run --rm --network none -u 1001 -v /home/daiv/.docker/config.json:/c:ro python:3.14-slim-trixie \
      test -r /c && echo ok
    ```

  - The CA bundle exists.

    **Check:** `test -s /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem && echo ok` prints `ok`.

- Round 3 passed on the production host type: S3, B1-B13 and P9 under runsc, the cross-site multi-tab page under the
  browser's pids limit, and Chromium held by its memory limit under runsc. **A failure stops the cutover.**

  **Check:** the round 3 results are written down, all passing.

- Each host's clocksource is recorded:
  `cat /sys/devices/system/clocksource/clocksource0/current_clocksource`. After the switch, the smoke's `nodes` line
  also prints any node's `clock_warning`. A warning alone is not a stop.

  **Check:** one clocksource noted per host.

- Encryption decision. The `internal` overlay carries the whole DAIV stack. It is required before a second host
  joins, and optional with one host. See the README's [Encryption](README.md#encryption) section.
  - `docker stack deploy` creates only missing networks and never changes an existing one. Adding
    `driver_opts: {encrypted: "true"}` to the file therefore changes nothing on the live network.
  - Encrypting means recreating `internal`, which takes a full DAIV outage, the database included (see step 3).
    The cutover window, with DAIV already drained, is the cheapest moment.

  **Check:** the decision is recorded, and `docker network inspect daiv_internal -f '{{index .Options "encrypted"}}'`
  shows the state today: `true` when encrypted, an empty line when not.

- Announce a window for DAIV's chat. The drain stops job runners only. Chat turns run in `app` and keep calling the
  sandbox through the switch, so turns fail while `sandbox` changes over.

- Sentry: expect failed chat turns during the window, and a burst of "new issue" alerts after the switch, because the
  fingerprints are new.

## 2. Hold and drain

1. Hold daiv-stack for the window. Until step 5 ends (or step 7, on a rollback), only the cutover's MRs are
   merged into `master`, and nothing else deploys.
   - Renovate's merge requests are merged into `master` by the `DipOps` account. In GitLab, cancel auto-merge on every
     open Renovate merge request of daiv-stack, or close it.
   - The drain MR also sets `"enabled": false` in `renovate.json`, Renovate's switch for one repository.
     **Operator check:** Renovate's settings come from the shared preset `local>dipops/tools/renovate-bot`, which is
     not in daiv-stack. Confirm with its owner that this pauses Renovate for daiv-stack.
   - No scheduled pipeline of daiv-stack runs in the window. **Operator check:** schedules live in the GitLab
     project's pipeline schedules, not in the repository. Deactivate any active one for the window; the hold's end
     reactivates it.
   - Nothing is merged into daiv-sandbox's `main` either. Each deploy resolves `:main` again, so a merge there would
     move the router, sandboxd and dialer onto a build the smoke never saw.
   - Everyone else who merges into daiv-stack or daiv-sandbox knows about the hold.

   **Check:** GitLab lists no open daiv-stack MR with auto-merge set, and no active pipeline schedule.

2. Pin DAIV's image for the window. Each `docker stack deploy` resolves every image tag again (its default,
   `--resolve-image always`). If `ghcr.io/srtab/daiv:main` moved, `app`, `worker` and `scheduler` would roll to a new
   DAIV mid-cutover. Read the digest that runs now:

   ```bash
   docker service inspect daiv_app daiv_worker daiv_scheduler -f '{{.Spec.TaskTemplate.ContainerSpec.Image}}'
   ```

   **Check:** it prints the same `ghcr.io/srtab/daiv:main@sha256:<digest>` three times.

3. The drain MR, merged into daiv-stack's `master`:
   - `worker` and `scheduler` at `replicas: 0` (from 4 and 1);
   - `image:` of `app`, `worker` and `scheduler` set to the pinned value from 2.2;
   - `"enabled": false` in `renovate.json`.

   Deploy it.

**Check:**

- `docker service inspect daiv_worker daiv_scheduler -f '{{.Spec.Mode.Replicated.Replicas}}'` prints `0` twice.
- On each host, `docker ps -q -f name=daiv_worker. -f name=daiv_scheduler.` prints nothing. Repeat until it does:
  tasks take a few seconds to stop.
- `docker service inspect daiv_app daiv_worker daiv_scheduler -f '{{.Spec.TaskTemplate.ContainerSpec.Image}}'` prints
  the pinned value three times.
- Step 2.1's check still holds: Renovate could have set auto-merge on an MR since.

## 3. Switch

1. On each host, pull the images on the day, after the last merge to `main`:

   ```bash
   sudo -iu daiv docker pull ghcr.io/srtab/daiv-sandbox-next-browser:main
   sudo -iu daiv docker pull python:3.14-slim-trixie
   ```

   - sandboxd starts the browser by the `:sha-<short>` tag of its own build. That image's layers match `:main` only if
     the pull follows the last publish.
   - `daiv`'s weekly `docker system prune --all --volumes` cron, which the role's bootstrap sets up, removes images
     that no container uses.
   - The smoke's `create` uses `python:3.14-slim-trixie`. On a cold host, its pull could outlast the smoke's 120 s
     timeout.

   **Check:** step 1's `config.json` check still prints `ok`, and this prints two ids:

   ```bash
   docker image inspect ghcr.io/srtab/daiv-sandbox-next-browser:main python:3.14-slim-trixie -f '{{.Id}}'
   ```

2. The switch MR, merged into daiv-stack's `master`. Starting from the drain MR, it makes exactly these additions:
   - in `services:`, the three services of `deploy/stack.yml` (`sandbox`, the router, then `sandboxd` and
     `dialer`) in place of today's `sandbox`;
   - in `networks:`, `egress` (`driver: overlay`), beside `internal` and `daiv`;
   - in `volumes:`, `daiv-sandbox-state` and `daiv-sandbox-dialer` (`driver: local`);
   - in `secrets:`, the one new secret: `daiv_sandbox_node_api_key` (`external: true`).

   Nothing else is copied:
   - `daiv_sandbox_api_key`, `sentry_dsn`, `daiv_sandbox_egress_ca_cert` and `daiv_sandbox_egress_ca_key` are already
     declared;
   - the `x-deploy-defaults` anchor already exists, with the same content;
   - copying any of them again gives duplicate YAML keys.

   `worker` and `scheduler` stay at `replicas: 0`, and the pin stays. DAIV's `SANDBOX_URL` stays
   `http://sandbox:8000`. `env_files/all/sandbox.env` is no longer used; keep it for a rollback. If `internal` is
   encrypted now, the MR also sets `driver_opts: {encrypted: "true"}` on it.

   **Check, before merging:** in the MR's branch, both commands exit 0 and print nothing. Neither notices an
   undeclared network or volume, so compare the file with the list above.

   ```bash
   ENVIRONMENT=production docker stack config -c stack.yml > /dev/null
   uv run yamllint -d '{rules: {key-duplicates: enable}}' stack.yml
   ```

3. Merge it and deploy it. To encrypt `internal` now, use these steps instead:
   1. `sudo -iu daiv docker stack rm daiv`.
   2. Repeat `docker network ls -q -f name=daiv_internal` until it prints nothing.
   3. Merge the switch MR and deploy it.

   The cost is a full DAIV outage, from the `stack rm` until the deploy converges. It takes `app`, `db`, `redis` and
   the MCP bridges down, keeping the named volumes (`db-volume`, `redis-volume` and the others).

**Check:**

- `docker service inspect daiv_sandbox -f '{{if .UpdateStatus}}{{.UpdateStatus.State}}{{else}}created{{end}}'` prints
  `completed`, or `created` on the encrypt-now path only, where the service is new and was never updated. Repeat
  until it does: `start-first` with `delay: 60s` keeps today's tasks beside the new routers for a minute or more.
  `rollback_started`, `rollback_completed`, `rollback_paused` or `paused` means the update failed: go to step 7.
- `docker service ps daiv_sandbox -f desired-state=running --format '{{.Image}} {{.CurrentState}}'` lists only
  `ghcr.io/srtab/daiv-sandbox-router:main` lines, each `Running`.
- `docker service ls -f name=daiv_` shows `daiv_sandbox` at 2/2, `daiv_sandboxd` and `daiv_dialer` at one per host,
  and `daiv_worker` and `daiv_scheduler` at 0/0.
- If `internal` was encrypted now, `docker network inspect daiv_internal -f '{{index .Options "encrypted"}}'` prints
  `true`.
- `docker service inspect daiv_sandbox daiv_sandboxd daiv_dialer -f '{{.Spec.TaskTemplate.ContainerSpec.Image}}'`
  prints three `ghcr.io/srtab/daiv-sandbox-<router|sandboxd|dialer>:main@sha256:<digest>` values. Record them.

## 4. Smoke check

From a daiv-sandbox checkout, against a host that runs an `app` task. The ssh login must be able to run `docker`
there. `-I` keeps DAIV's `PYTHONPATH` out of the script.

```bash
ssh <host> 'docker ps -q -f name=daiv_app. | head -1'
ssh <host> 'docker exec -i $(docker ps -q -f name=daiv_app. | head -1) python -I -' < deploy/smoke.py
```

**Check:**

- The first command prints a container id. An empty line means no `app` task runs on that host: use another.
- The second prints twelve `ok` lines (`health`, `nodes`, `legacy_id`, `create`, `seed`, `run`, `read`, `egress`,
  `browser_start`, `cdp`, `browser_stop`, `close`) and exits 0. On any `FAIL`, go to step 7.
- The `nodes` line shows each node as `<name>=live(<version>)`. Record any `clock_warning=...` after it; a warning
  alone is not a stop.

Optional router-restart smoke: hold a session open from DAIV's `app` container, restart the routers and keep calling
it. In a first terminal, open a shell in the container:

```bash
ssh -t <host> 'docker exec -it $(docker ps -q -f name=daiv_app. | head -1) sh'
```

Then, in that shell:

```sh
k=$(cat /run/secrets/daiv_sandbox_api_key)
sid=$(curl -sf -X POST -H "X-API-Key: $k" -H 'Content-Type: application/json' \
  -d '{"base_image": "python:3.14-slim-trixie"}' http://sandbox:8000/session/ \
  | python -c 'import json, sys; print(json.load(sys.stdin)["session_id"])')
while :; do
  echo "$(date +%T) $(curl -s -o /dev/null -w '%{http_code}' -H "X-API-Key: $k" "http://sandbox:8000/session/$sid/")"
  sleep 1
done
```

In a second terminal, on the host, restart the routers. A forced update changes no setting, so it needs no MR:

```bash
docker service update --detach=false --force daiv_sandbox
```

Then stop the loop with Ctrl-C and close the session:

```sh
curl -s -o /dev/null -w '%{http_code}\n' -X DELETE -H "X-API-Key: $k" "http://sandbox:8000/session/$sid/?force=true"
```

**Check:** the loop never prints `404`. Besides `204`, it may wait, or print `503` during the routers' warm-up, or
`000` (connection refused or reset) while an old router task stops. The close prints `204`.

## 5. Resume

The resume MR, merged into daiv-stack's `master`, sets `worker` and `scheduler` back to `replicas: 4` and `1`. The pin
and the Renovate hold stay. Deploy it.

**Check:**

- `docker service inspect daiv_worker daiv_scheduler -f '{{.Spec.Mode.Replicated.Replicas}}'` prints `4` and `1`.
- `docker service ls -f name=daiv_` shows `daiv_worker` at 4/4 and `daiv_scheduler` at 1/1.
- A DAIV job that uses a sandbox completes, and so does a chat turn.
- Sentry shows no new error from `sandboxd` or `router`.
- The router, sandboxd and dialer images print the digests recorded in step 3 (same command).

The chat window ends here. Then end the hold. An MR puts `ghcr.io/srtab/daiv:main` back as the image of `app`,
`worker` and `scheduler`, and removes `"enabled": false` from `renovate.json`. Deploy it; DAIV moves to the current
`:main` if it moved. Reactivate any pipeline schedule deactivated in step 2.

**Check:** `docker service ls -f name=daiv_` shows every service at its full replica count, and the router,
sandboxd and dialer images still print the digests recorded in step 3. Then daiv-sandbox's `main` may move again.

## 6. Clean up today's resources

On every host where today's service ran. Today's resources carry the label `daiv.sandbox.type`; the new service's carry
`daiv.sandbox.kind`.

1. Prove that the two label sets are disjoint. Label filters combine with AND, so these list anything that carries
   both:

   ```bash
   docker ps -aq --filter label=daiv.sandbox.type --filter label=daiv.sandbox.kind
   docker network ls -q --filter label=daiv.sandbox.type --filter label=daiv.sandbox.kind
   ```

   **Check:** both print nothing. Otherwise stop: a new resource carries today's label (for example, a session whose
   image was committed from one of today's containers), and the removals below would take it.

2. List what will be removed:

   ```bash
   docker ps -a --filter label=daiv.sandbox.type --format '{{.ID}} {{.Label "daiv.sandbox.type"}} {{.Status}}'
   ```

3. For each of `cmd_executor`, `browser` and `egress_proxy`:

   ```bash
   docker ps -aq --filter label=daiv.sandbox.type=<t> | xargs -r docker rm -fv
   ```

4. Then the egress networks:

   ```bash
   docker network ls -q --filter label=daiv.sandbox.type=egress_network | xargs -r docker network rm
   ```

5. Finally, `docker volume ls -f dangling=true` is reported, not pruned: other stacks may own anonymous volumes.

**Check:** the listing of 6.2 and `docker network ls -q --filter label=daiv.sandbox.type` print nothing.

## 7. Roll back

Use this on any failed check of steps 3 to 5. A rollback reverts the cutover's MRs on daiv-stack's `master`, one
deploy at a time, and keeps the drain until the new service's resources are gone. Revert an MR with GitLab's Revert on the
merged MR, or with `git revert -m 1 <merge>` on a branch and an MR of its own; merge the revert and deploy it.

1. If the resume MR was deployed, revert it and deploy, so that `worker` and `scheduler` are at 0 again.

   **Check:** step 2's first two checks: the replicas print `0` twice, and no `worker` or `scheduler` container runs
   on any host.

2. Revert the switch MR and deploy. The deploy's `--prune` removes `sandboxd` and `dialer`, and `sandbox` returns to
   today's image. If `internal` was encrypted in step 3, it stays encrypted; that is harmless.

   **Check:**
   - `docker service inspect daiv_sandbox -f '{{.UpdateStatus.State}}'` prints `completed`. Repeat until it does.
   - `docker service ps daiv_sandbox -f desired-state=running --format '{{.Image}} {{.CurrentState}}'` lists only
     `ghcr.io/srtab/daiv-sandbox:main` lines, each `Running`.
   - `docker service ls -f name=daiv_` shows no `daiv_sandboxd` or `daiv_dialer`, and `daiv_worker` and
     `daiv_scheduler` at 0/0.

3. Remove the new service's resources by label, on every host. These filters match the label with any value, as
   `make down` does:

   ```bash
   docker ps -aq --filter label=daiv.sandbox.kind | xargs -r docker rm -fv
   docker volume ls -q --filter label=daiv.sandbox.kind | xargs -r docker volume rm
   ```

   **Check:** `docker ps -aq --filter label=daiv.sandbox.kind` and `docker volume ls -q --filter label=daiv.sandbox.kind`
   print nothing.

4. Revert the drain MR and deploy. This brings `worker` and `scheduler` back, and ends the pin and the Renovate
   hold. Reactivate any pipeline schedule deactivated in step 2; daiv-sandbox's `main` may move again.

   **Check:**
   - `docker service inspect daiv_worker daiv_scheduler -f '{{.Spec.Mode.Replicated.Replicas}}'` prints `4` and `1`.
   - `docker service ls -f name=daiv_` shows `daiv_worker` at 4/4 and `daiv_scheduler` at 1/1.
   - A DAIV job that uses a sandbox completes.

## 8. DAIV follow-ups, after the cutover holds

- `schemas.py`: the `reset` description gains "or after a forced stop".
- DAIV's drift test reads `internal/api/schemas.dump.json`, copied into `daiv/core/sandbox/schemas.dump.json`
  (the two are JSON-equal; the test parses JSON, so the formatting may differ).
- DAIV's `AGENTS.md` names the new dump path.

**Check:** DAIV's `tests/unit_tests/core/sandbox/test_schema_consistency.py` passes.
