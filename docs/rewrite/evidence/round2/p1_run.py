"""run_all.py unchanged except that the DAIV dev stack is left running: this run may not stop it.

Run from the repository root: POC_TODAY_PORT=8889 uv run --all-extras python <this> --runtime runsc --only P1 ...
devstack.json records the dev stack's `docker ps` rows before and after, and "left_running": true.
"""

import contextlib
import sys
from pathlib import Path

sys.path.insert(0, str(Path.cwd() / "poc" / "bench"))

import devstack  # noqa: E402
import run_all  # noqa: E402
from common import now, write_json  # noqa: E402


@contextlib.contextmanager
def left_running(results, names=devstack.NAMES, allow_stop=False):
    report = {"names": list(names), "ps_before": devstack.ps(names), "running": [], "left_running": True, "ok": True}
    path = results / "devstack.json"
    write_json(path, report)
    try:
        yield report
    finally:
        report["ps_after"] = devstack.ps(names)
        report["finished_at"] = now()
        write_json(path, report)


devstack.refusal = lambda states, allow_stop: None
devstack.stopped = left_running
sys.exit(run_all.main())
