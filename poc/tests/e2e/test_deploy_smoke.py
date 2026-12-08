import os
import subprocess
import sys

from .conftest import REPO_ROOT, api_key

SMOKE = REPO_ROOT / "poc" / "deploy" / "smoke.py"
CHECKS = [
    "health",
    "nodes",
    "legacy_id",
    "create",
    "seed",
    "run",
    "read",
    "egress",
    "browser_start",
    "cdp",
    "browser_stop",
    "close",
]


def session_total(api) -> int:
    resp = api.get("/-/nodes/")
    assert resp.status_code == 200, resp.status_code
    return sum(node["sessions"] for node in resp.json())


def test_smoke_script_passes_against_stack(api):
    before = session_total(api)
    env = {
        "PATH": os.environ["PATH"],
        "SMOKE_URL": str(api.base_url),
        "SMOKE_API_KEY": api_key(),
        "SMOKE_EGRESS_HOST": "upstream.poc.test",
    }

    proc = subprocess.run(  # noqa: S603
        [sys.executable, "-I", str(SMOKE)], env=env, capture_output=True, text=True, timeout=300, check=False
    )

    lines = proc.stdout.splitlines()
    assert proc.returncode == 0, proc.stdout
    assert [line.split()[1] for line in lines] == CHECKS
    assert all(line.startswith("ok ") for line in lines), proc.stdout
    assert session_total(api) == before
