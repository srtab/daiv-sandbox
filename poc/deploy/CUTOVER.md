# Cutover runbook

The one production switch from today's `sandbox` service to the POC stack in [`stack.yml`](stack.yml). Every step
ends with a **Check:** line, the command and the output that means it worked. Do not go on when a check fails.

`<stack>` is the Swarm stack name. `daiv-stack/stack.yml` is the production stack file, and `worker` and `scheduler`
in it run 4 and 1 replicas today. Settings are in [`env.example`](env.example); host and key operations are in the
[README](README.md).

Sessions from either side are lost on each switch. DAIV starts new ones, because an unknown session id answers 404
on both sides.

## 1. Before the day

- The branch is merged to `main`, so CI has published the `:main` tags of the four new images, and the four ghcr
  packages (`daiv-sandbox-sandboxd`, `daiv-sandbox-router`, `daiv-sandbox-dialer`, `daiv-sandbox-next-browser`)
  are pullable from a production host. New ghcr packages usually start private: make them public, or make sure
  each host's `config.json` carries ghcr credentials (step 3 deploys with `--with-registry-auth`).

  **Check:** on a production host, for each of the four images,
  `docker manifest inspect ghcr.io/srtab/<image>:main > /dev/null && echo ok` prints `ok`.

- Every setting in `env_files/all/sandbox.env` is mapped, using the `DAIV_SANDBOX_*` to `POC_*` table in
  `env.example`.

  **Check:** each variable of that file is either set in `stack.yml` or listed there as "not needed".

- The node key secret exists:

  ```bash
  openssl rand -hex 32 | docker secret create daiv_sandbox_node_api_key -
  ```

  **Check:** `docker secret ls --filter name=daiv_sandbox_node_api_key -q` prints one id.

- `runsc` is installed and registered on every host.

  **Check:** `docker run --rm --runtime runsc alpine true` exits 0 on each host.

- Round 3 passed on the production host type: S3, B1-B13 and P9 under runsc, the cross-site multi-tab page under the
  browser's pids limit, and Chromium held by its memory limit under runsc. **A failure stops the cutover.**

  **Check:** the round 3 results are written down, all passing.

- The browser image is pulled on every host.

  **Check:** `docker image inspect ghcr.io/srtab/daiv-sandbox-next-browser:main -f '{{.Id}}'` prints an id on each host.

- Each host's clocksource is recorded: `cat /sys/devices/system/clocksource/clocksource0/current_clocksource` before
  the services run, or `GET /-/node/` of the host's sandboxd after.

  **Check:** one clocksource noted per host.

- Encryption decision. The `internal` overlay carries the whole DAIV stack, so turning on `encrypted: "true"`
  later means removing every service on it. The cutover window, with DAIV already drained, is the cheapest
  moment. It is required before a second host joins and optional with one host. See the README's
  [Encryption](README.md#encryption) section.

  **Check:** the decision is recorded; if encrypted, `stack.yml` carries `driver_opts: {encrypted: "true"}` on
  `internal` before step 3.

- Sentry: expect a burst of "new issue" alerts after the switch, because the fingerprints are new.

## 2. Drain

Scale DAIV's job runners to zero and make that durable: a `docker stack deploy` reapplies every service's replicas
from the file, so a `docker service scale` alone is undone by step 3.

1. `docker service scale <stack>_worker=0 <stack>_scheduler=0`.
2. In `daiv-stack/stack.yml`, set `replicas: 0` for `worker` and `scheduler` (they are 4 and 1 today). This edited
   file is the one deployed in step 3.

**Check:** `docker service ps <stack>_worker <stack>_scheduler --filter desired-state=running -q` prints nothing,
and `grep -A40 -E '^  (worker|scheduler):' daiv-stack/stack.yml | grep 'replicas:'` shows `replicas: 0` for both.

## 3. Switch

- In `daiv-stack/stack.yml`, replace the `sandbox` service with the services, volumes and secrets of
  `poc/deploy/stack.yml`. Keep `worker` and `scheduler` at `replicas: 0`.
- `docker stack deploy -c stack.yml --with-registry-auth <stack>`
- DAIV's `SANDBOX_URL` stays `http://sandbox:8000`.

**Check:** `docker service ls` shows `<stack>_sandbox` at 2/2, `<stack>_sandboxd` and `<stack>_dialer` at one per
host, and `<stack>_worker` and `<stack>_scheduler` at 0/0.

## 4. Smoke check

From DAIV's `app` container, before scaling back:

```bash
docker exec -i $(docker ps -q -f name=<stack>_app. | head -1) python - < poc/deploy/smoke.py
```

**Check:** twelve `ok` lines (`health`, `nodes`, `legacy_id`, `create`, `seed`, `run`, `read`, `egress`,
`browser_start`, `cdp`, `browser_stop`, `close`) and exit 0. On any `FAIL`, go to step 7.

Optional router-restart smoke: with a session open, run `docker service update --force <stack>_sandbox` and keep
calling that session.

**Check:** requests for that session never answer 404. They may wait or answer 503 during the router warm-up.

## 5. Resume

Restore `worker` and `scheduler` to their replica values in `daiv-stack/stack.yml` (4 and 1) and redeploy, so the
file and the Swarm agree: `docker stack deploy -c stack.yml --with-registry-auth <stack>`.

**Check:** `docker service ls` shows `<stack>_worker` at 4/4 and `<stack>_scheduler` at 1/1; a DAIV job that uses a
sandbox completes; Sentry shows no new error from `sandboxd` or `router`.

## 6. Clean up today's resources

On every host where today's service ran. Today's resources carry the label `daiv.sandbox.type`; the POC's carry
`daiv.poc.kind`, which these filters never match.

1. List first, and note `docker ps -aq --filter label=daiv.poc.kind | wc -l`:

   ```bash
   docker ps -a --filter label=daiv.sandbox.type --format '{{.ID}} {{.Label "daiv.sandbox.type"}} {{.Status}}'
   ```

2. For each of `cmd_executor`, `browser` and `egress_proxy`:

   ```bash
   docker ps -aq --filter label=daiv.sandbox.type=<t> | xargs -r docker rm -fv
   ```

3. Then the egress networks:

   ```bash
   docker network ls -q --filter label=daiv.sandbox.type=egress_network | xargs -r docker network rm
   ```

4. Finally, `docker volume ls -f dangling=true` is reported, not pruned: other stacks may own anonymous volumes.

**Check:** the listing of step 1 now prints nothing, and `docker ps -aq --filter label=daiv.poc.kind | wc -l` is
unchanged.

## 7. Roll back

Use this on any failed check of steps 3 to 5.

1. Drain as in step 2, if `worker` and `scheduler` are running.
2. Revert the `sandbox` service in `daiv-stack/stack.yml` to today's definition, keeping `worker` and `scheduler`
   at `replicas: 0`, and run `docker stack deploy -c stack.yml --prune --with-registry-auth <stack>` with it.
   **Check:** `docker service ls` shows today's `<stack>_sandbox` image and no `sandboxd` or `dialer`; `worker`
   and `scheduler` are 0/0.
3. Remove the POC's resources by label, on every host:

   ```bash
   docker ps -aq --filter label=daiv.poc.kind | xargs -r docker rm -fv
   docker volume ls -q --filter label=daiv.poc.kind=workspace | xargs -r docker volume rm
   ```

   **Check:** `docker ps -aq --filter label=daiv.poc.kind` and the volume listing print nothing.

4. Restore the replicas of `worker` and `scheduler` (4 and 1) in the file and redeploy it.
   **Check:** `docker service ls` shows `<stack>_worker` at 4/4 and `<stack>_scheduler` at 1/1.

## 8. DAIV follow-ups, after the cutover holds

- `schemas.py`: the `reset` description gains "or after a forced stop".
- DAIV's drift test reads `poc/internal/api/schemas.dump.json`, copied into `daiv/core/sandbox/schemas.dump.json`
  (the two are JSON-equal; the test parses JSON, so the formatting may differ).
- DAIV's `AGENTS.md` names the new dump path.

**Check:** DAIV's `tests/unit_tests/core/sandbox/test_schema_consistency.py` passes.
