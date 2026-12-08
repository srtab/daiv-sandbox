# DAIV client contract suite

`test_daiv_client_contract.py` drives DAIV's own sandbox client (`core.sandbox.client.DAIVSandboxClient`), unchanged,
against the POC routers. It runs under DAIV's interpreter and pytest config, not this repository's.

## Run

```bash
make -C poc images up   # the stack; runsc is the default runtime
make -C poc contract DAIV_DIR=<a DAIV checkout>   # K=<expr> selects tests, as pytest -k
make -C poc down
```

Variables:

- `DAIV_DIR` — the DAIV checkout, required: the target stops with an error without it. Its `.venv` must already be
  synced; the target never syncs it.
- `POC_URL` — the router (default `http://localhost:9001`).

The target leaves the DAIV checkout as it found it: `uv run --no-sync`, `PYTHONDONTWRITEBYTECODE=1`,
`-p no:cacheprovider` and `--no-cov` (DAIV's `addopts` turn coverage on).

## What it needs

- The stack up, and the router key in `poc/.secrets/api-key` (the node key for the one direct create on node-a).
- The `docker` CLI and `make` on the host: the 503 case starts the docker-fault forwarder (`make fault-up`), recreates
  node-a with `POC_NODE_A_DOCKER_HOST` pointing at it, stops the forwarder, then restores node-a and removes the
  forwarder. The 409 case holds a session's lock with a run that outlasts the 30 s lock wait, so the suite takes about a
  minute.

## What it checks

One test per client method the POC serves: `get_capabilities`, `start_session` (with and without egress),
`seed_session` (including the already-seeded 409 the client swallows), `fs_ls`, `fs_read`, `fs_grep`, `fs_glob`,
`fs_write`, `fs_edit`, `run_commands` (with `timeout`), `session_exists`, `close_session` (`force` false and true) and
`update_egress`, `get_capabilities` with `browser=True` (waiting up to 120 s for the node's browser-image probe),
`start_browser` and `stop_browser` (first start `empty`, a repeat start without the archive, plain and forced stop, stop
again empty) and `browser_cdp_url` through `BrowserTunnel` (`/json/version` and `Browser.getVersion` over its WebSocket).
Error paths: stop on an unknown session answers empty, start on one 404, bad API key 403, unknown session 404, deny-default egress without rules 422, all
permanent to `is_transient_sandbox_error`; a held lock 409 and a Docker fault 503, both transient.
