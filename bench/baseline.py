"""Today's service as DAIV deploys it: the released 0.6.1 image as a container on 127.0.0.1:$BASELINE_PORT (8888).

python bench/baseline.py start --runtime runsc|runc --results-dir DIR | stop --results-dir DIR

The reaper is off, so the dev stack's own sessions are never reaped. stop force-deletes, through the API, only
the sessions in <results>/sessions.jsonl, checks that their sandboxes and egress triads are gone, removes any
that are not by exact id, and only reports sandboxes it did not create. A ledger line whose id is not a full
container id or whose token is malformed reaches neither docker nor the API: it is reported instead.
"""

import argparse
import json
import subprocess
from pathlib import Path

import httpx
from common import (
    BASELINE_CONTAINER,
    EGRESS_LABEL,
    SECRETS,
    TODAY_PORT,
    TODAY_URL,
    BenchError,
    container_id,
    docker,
    egress_token,
    egress_token_of,
    now,
    read_json,
    results_dir,
    secret,
    wait_http,
    write_json,
)

IMAGE = "ghcr.io/srtab/daiv-sandbox:0.6.1"
SIDECAR_IMAGE = "ghcr.io/srtab/daiv-sandbox-egress:0.6.1"
BASELINE_SIDECAR = "daiv-sandbox-test-sidecar-baseline:latest"
ACTIONS = ("start", "stop")
LABEL = "daiv.sandbox.baseline"
EGRESS_NETWORK = "daiv-sandbox-dev-egress"
DOCKER_SOCK = "/var/run/docker.sock"
CA_DIR = "/run/secrets/daiv-sandbox-egress"


def _pull_missing(*images: str) -> None:
    for image in images:
        if subprocess.run(["docker", "image", "inspect", image], capture_output=True).returncode != 0:
            subprocess.run(["docker", "pull", image], check=True)


def _ours() -> bool:
    out = docker("ps", "-aq", "--filter", f"name=^/{BASELINE_CONTAINER}$", "--filter", f"label={LABEL}")
    return bool(out.strip())


def _report(results: Path) -> dict:
    path = results / "baseline.json"
    return read_json(path) if path.exists() else {}


def start(runtime: str, results: Path) -> dict:
    if docker("ps", "-aq", "--filter", f"name=^/{BASELINE_CONTAINER}$").strip():
        raise BenchError(f"{BASELINE_CONTAINER} already exists: run `baseline.py stop` for its results dir first")
    _pull_missing(IMAGE, SIDECAR_IMAGE)
    env = {
        "DAIV_SANDBOX_RUNTIME": runtime,
        "DAIV_SANDBOX_REAPER_ENABLED": "false",
        "DAIV_SANDBOX_EGRESS_CA_CERT_FILE": f"{CA_DIR}/egress-ca.crt",
        "DAIV_SANDBOX_EGRESS_CA_KEY_FILE": f"{CA_DIR}/egress-ca.key",
        "DAIV_SANDBOX_EGRESS_PROXY_NETWORK": EGRESS_NETWORK,
        "DAIV_SANDBOX_EGRESS_PROXY_IMAGE": BASELINE_SIDECAR,
    }
    mounts = {
        DOCKER_SOCK: DOCKER_SOCK,
        str(SECRETS / "api-key"): "/run/secrets/DAIV_SANDBOX_API_KEY",
        str(SECRETS / "egress-ca.crt"): f"{CA_DIR}/egress-ca.crt",
        str(SECRETS / "egress-ca.key"): f"{CA_DIR}/egress-ca.key",
    }
    args = ["run", "-d", "--name", BASELINE_CONTAINER, "--label", f"{LABEL}=service"]
    args += ["-p", f"127.0.0.1:{TODAY_PORT}:8000"]
    for path in (Path(DOCKER_SOCK), SECRETS / "api-key"):
        args += ["--group-add", str(path.stat().st_gid)]
    for src, dst in mounts.items():
        args += ["-v", f"{src}:{dst}" + ("" if src == DOCKER_SOCK else ":ro")]
    for name, value in env.items():
        args += ["-e", f"{name}={value}"]
    cid = docker(*args, IMAGE).strip()
    wait_http(TODAY_URL, 120)
    version = httpx.get(f"{TODAY_URL}/-/version/", timeout=10).json()["version"]
    report = {
        "started_at": now(),
        "container": cid,
        "image": docker("image", "inspect", "--format", "{{.Id}}", IMAGE).strip(),
        "version": version,
        "env": env,
    }
    write_json(results / "baseline.json", report)
    return report


def _ledger(results: Path) -> tuple[dict[str, str | None], list[dict]]:
    """Today's ledgered sessions as {container id: egress token}, and the lines with a malformed id or token."""
    path = results / "sessions.jsonl"
    sessions: dict[str, str | None] = {}
    invalid = []
    for entry in map(json.loads, path.read_text().splitlines() if path.exists() else []):
        if entry.get("target") != "today":
            continue
        sid, token = entry.get("session_id"), entry.get("egress_token")
        try:
            container_id(sid)
        except BenchError:
            invalid.append(entry)
            continue
        if token is not None and egress_token(token) is None:
            invalid.append(entry)
            token = None
        sessions[sid] = token or sessions.get(sid)
    return sessions, invalid


def _exists(kind: str, *filters: str) -> list[str]:
    args = [kind, "ls", "-q", "--no-trunc"] if kind == "network" else ["ps", "-aq", "--no-trunc"]
    for f in filters:
        args += ["--filter", f]
    return docker(*args).split()


def stop(results: Path) -> dict:
    report = _report(results)
    sessions, invalid = _ledger(results)
    report["untracked_sandboxes"] = []
    if _ours():
        created_since = _exists("container", f"since={BASELINE_CONTAINER}", "label=daiv.sandbox.type")
        report["untracked_sandboxes"] = sorted(set(created_since) - set(sessions))
    for sid, token in sessions.items():
        sessions[sid] = token or egress_token_of(sid)
    deletes = {}
    with httpx.Client(base_url=TODAY_URL, headers={"X-API-Key": secret("api-key")}, timeout=300) as client:
        for sid in sorted(sessions):
            try:
                deletes[sid] = client.delete(f"/session/{container_id(sid)}/", params={"force": "true"}).status_code
            except httpx.HTTPError as exc:
                deletes[sid] = f"{type(exc).__name__}: {exc}"
    leftovers = []
    for sid, token in sessions.items():
        leftovers += [("container", c) for c in _exists("container", f"id={container_id(sid)}")]
        if egress_token(token):
            label = f"label={EGRESS_LABEL}={token}"
            leftovers += [("container", c) for c in _exists("container", label)]
            leftovers += [("network", n) for n in _exists("network", label)]
    for kind, rid in leftovers:
        if kind == "container":
            docker("rm", "-f", "-v", container_id(rid), check=False)
        else:
            docker("network", "rm", rid, check=False)
    report.update({
        "stopped_at": now(),
        "tracked_sessions": len(sessions),
        "invalid_ledger_entries": invalid,
        "delete_status": {sid: code for sid, code in deletes.items() if code != 204},
        "leftovers_removed": [f"{kind} {rid}" for kind, rid in leftovers],
    })
    if _ours():
        docker("rm", "-f", "-v", BASELINE_CONTAINER)
    report["container_removed"] = not docker("ps", "-aq", "--filter", f"name=^/{BASELINE_CONTAINER}$").strip()
    write_json(results / "baseline.json", report)
    return report


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("action", choices=ACTIONS)
    parser.add_argument("--runtime", choices=["runsc", "runc"], default="runsc")
    parser.add_argument("--results-dir", type=lambda p: results_dir(Path(p)))
    args = parser.parse_args()
    if args.action == "start":
        print(json.dumps(start(args.runtime, args.results_dir or results_dir()), indent=1))
    else:
        if args.results_dir is None:
            parser.error("stop needs --results-dir")
        print(json.dumps(stop(args.results_dir), indent=1))


if __name__ == "__main__":
    main()
