"""P4: egress throughput through today's sidecar or the Go service's in-node proxy, under the same policy.

Gated (spec §8, Go median throughput at least 80% of today's): the intercepted, token-injecting path to the
local HTTPS upstream, a smart-HTTP bare clone of django and a 200 MiB download. Reported only: a bare clone of
psf/requests from GitHub and a fixed `pip download`, under intercept=credentialed (tunnelled) and intercept=all.
Every sample is timed inside the sandbox; a failed internet sample is recorded, not fatal. Appends a round to
p4-<target>.json; run_all calls gate() for p4.json once both targets have rounds.
"""

import shlex
import uuid
from typing import TYPE_CHECKING

import common
from common import BENCH_IMAGE, UPSTREAM, BenchError, Client, local_egress, read_json, write_json
from stats import percentile

if TYPE_CHECKING:
    from pathlib import Path

GATE = 0.8
MODES = ("credentialed", "all")
GITHUB_REPO = "https://github.com/psf/requests.git"
PIP_SET = ["Django==5.1.4", "botocore==1.35.0", "requests==2.32.3"]
INTERNET_HOSTS = ["github.com", "pypi.org", "files.pythonhosted.org"]
TIMER = """import os, subprocess, sys, time
dest = sys.argv[1]
started = time.perf_counter()
subprocess.run(sys.argv[2:], check=True, stdout=subprocess.DEVNULL)
seconds = time.perf_counter() - started
print("BENCH", seconds, sum(os.path.getsize(os.path.join(d, f)) for d, _, fs in os.walk(dest) for f in fs))
"""


def into(name: str, *argv: str) -> str:
    """Times argv, which writes into DEST, and reports the bytes it left there."""
    dest = f"/workspace/tmp/p4-{name}"
    cmd = shlex.join(["python3", "-c", TIMER, dest, *[dest if a == "DEST" else a for a in argv]])
    return f"rm -rf {dest}; {cmd}; rc=$?; rm -rf {dest}; exit $rc"


LOCAL = {
    "local_git_clone": into("clone", "git", "clone", "--bare", "-q", f"https://{UPSTREAM}/git/django.git", "DEST"),
    "local_blob_200m": f"curl -sS --fail -o /dev/null -w 'BENCH %{{time_total}} %{{size_download}}\\n' "
    f"https://{UPSTREAM}/blob/200m",
}
INTERNET = {
    "internet_git_clone": into("clone", "git", "clone", "--bare", "-q", GITHUB_REPO, "DEST"),
    "internet_pip_download": into(
        "pip",
        "python3",
        "-m",
        "pip",
        "download",
        "--no-deps",
        "--no-cache-dir",
        "--only-binary=:all:",
        "--disable-pip-version-check",
        "-q",
        "-d",
        "DEST",
        *PIP_SET,
    ),
}


def internet_egress(mode: str) -> dict:
    return {"policy": {"default": "deny", "intercept": mode, "rules": [{"host": h} for h in INTERNET_HOSTS]}}


def sample(client: Client, sid: str, command: str) -> dict:
    output = client.check(sid, command, timeout=900)
    line = next((ln for ln in output.splitlines() if ln.startswith("BENCH ")), None)
    if line is None:
        raise BenchError(f"no BENCH line in {output[-500:]!r}")
    seconds, size = line.split()[1:3]
    return {"seconds": float(seconds), "bytes": int(float(size))}


def session_rows(client: Client, egress: dict, rows: dict[str, str], n: int, fatal: bool) -> dict:
    data: dict = {name: [] for name in rows}
    sid = client.create(BENCH_IMAGE, egress)
    try:
        for _ in range(n):
            for name, command in rows.items():
                try:
                    data[name].append(sample(client, sid, command))
                except BenchError as exc:
                    if fatal:
                        raise
                    data[name].append({"error": str(exc)[:500]})
    finally:
        client.delete(sid)
    return data


def measure(client: Client, args) -> dict:
    data = session_rows(client, local_egress(f"Bearer P4-{uuid.uuid4()}"), LOCAL, args.iterations, fatal=True)
    for mode in MODES if args.internet_iterations else ():
        rows = {f"{name}_{mode}": command for name, command in INTERNET.items()}
        data |= session_rows(client, internet_egress(mode), rows, args.internet_iterations, fatal=False)
    return data


def summarize(rounds: list[dict]) -> dict:
    summary = {}
    for name in dict.fromkeys(n for r in rounds for n in r):
        samples = [s for r in rounds for s in r.get(name, [])]
        ok = [s for s in samples if "error" not in s]
        mbps = [s["bytes"] / s["seconds"] / 1e6 for s in ok if s["seconds"] > 0]
        summary[name] = {
            "gated": name in LOCAL,
            "n": len(ok),
            "errors": len(samples) - len(ok),
            "seconds_p50": percentile([s["seconds"] for s in ok], 50) if ok else None,
            "bytes_p50": percentile([s["bytes"] for s in ok], 50) if ok else None,
            "mbps_p50": percentile(mbps, 50) if mbps else None,
            "mbps_min": min(mbps) if mbps else None,
        }
    return summary


def gate(out: Path) -> dict:
    """Median throughput of the Go service against today's per row; a gated row passes at GATE or better."""
    today, poc = (read_json(out / f"p4-{t}.json")["summary"] for t in common.TARGETS)
    rows = []
    for name, base in today.items():
        mine = poc.get(name, {})
        ratio = mine["mbps_p50"] / base["mbps_p50"] if mine.get("mbps_p50") and base["mbps_p50"] else None
        row = {"row": name, "gated": base["gated"], "today_mbps_p50": base["mbps_p50"]}
        row |= {"poc_mbps_p50": mine.get("mbps_p50"), "ratio": ratio}
        if base["gated"]:
            row["verdict"] = "pass" if ratio is not None and ratio >= GATE else "fail"
        rows.append(row)
    gated = [r for r in rows if r["gated"]]
    verdict = "pass" if gated and all(r["verdict"] == "pass" for r in gated) else "fail"
    result = {"gate": GATE, "verdict": verdict, "rows": rows}
    write_json(out / "p4.json", result)
    return result


if __name__ == "__main__":
    p = common.parser(__doc__)
    p.add_argument("--iterations", type=int, default=5)
    p.add_argument("--internet-iterations", type=int, default=3)
    args = p.parse_args()
    if args.quick:
        args.iterations, args.internet_iterations = 1, 1
    common.main("p4", args, measure, summarize)
