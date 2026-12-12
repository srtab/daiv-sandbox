"""Runs P1-P8 on one runtime with the DAIV dev stack down, then tears everything down.

python bench/run_all.py --runtime runsc|runc [--stop-devstack] [--quick] [--only P1 P4 ...] [--no-build]
    [--p1-images IMAGE ...]

The DAIV dev stack shares the Docker daemon. If any of its containers is running, the run aborts before measuring
unless --stop-devstack is given, which stops the stack for the run and restarts the same containers afterwards.
Builds both stacks' images, snapshots Docker's containers, volumes and networks, starts today's service and the Go one
on the runtime, and runs the P scripts; P2-P6 alternate today and the Go service per round. However that ends, today's
service is stopped (its sessions force-deleted), the Go one taken down and a stopped dev stack restarted. A failing P
script is recorded and the rest still run. summary.json in the results dir holds every step, the P1 and P4 verdicts,
the dev stack's `docker ps` before and after, and any Docker resource new or gone.
"""

import argparse
import signal
import subprocess
import sys
import time
from pathlib import Path

import baseline
import devstack
import p4_egress
from common import (
    BENCH_DIR,
    DEFAULT_IMAGE,
    environment,
    make_poc,
    now,
    read_json,
    resource_diff,
    resources,
    results_dir,
    round_targets,
    write_json,
)

IDS = ("P1", "P2", "P3", "P4", "P5", "P6", "P7", "P8")


def plan(args: argparse.Namespace) -> list[tuple[str, str, list[str]]]:
    quick = ["--quick"] if args.quick else []
    steps = [("P1", "p1_fs.py", ["--images", *args.p1_images, *quick])]

    def interleaved(pid: str, script: str, per_round: list[list[str]]) -> None:
        for r, extra in enumerate(per_round):
            for target in round_targets(r):
                steps.append((pid, script, ["--target", target, "--round", str(r + 1), *extra]))

    if args.quick:
        for pid, script in (
            ("P2", "p2_command.py"),
            ("P3", "p3_session.py"),
            ("P4", "p4_egress.py"),
            ("P5", "p5_memory.py"),
            ("P6", "p6_concurrency.py"),
        ):
            interleaved(pid, script, [quick])
    else:
        interleaved("P2", "p2_command.py", [["--true", "25", "--git", "15"]] * 2)
        interleaved("P3", "p3_session.py", [["--iterations", "10"]] * 2)
        interleaved("P4", "p4_egress.py", [["--iterations", "1", "--internet-iterations", "1"]] * 5)
        interleaved("P5", "p5_memory.py", [[]])
        interleaved("P6", "p6_concurrency.py", [["--levels", str(n)] for n in (10, 25, 50)])
    steps.append(("P7", "p7_router.py", ["--target", "poc", *quick]))
    steps.append(("P8", "p8_delivery.py", ["--target", "poc", "--runtime", args.runtime, *quick]))
    return [step for step in steps if step[0] in args.only]


def run_steps(steps: list[tuple[str, str, list[str]]], out: Path, log: list[dict]) -> None:
    for pid, script, argv in steps:
        print(f"== {pid} {script} {' '.join(argv)}", flush=True)
        started = time.monotonic()
        rc = subprocess.run([sys.executable, str(BENCH_DIR / script), *argv, "--results-dir", str(out)]).returncode
        log.append({"id": pid, "script": script, "argv": argv, "rc": rc, "seconds": round(time.monotonic() - started)})
        write_json(out / "steps.json", log)


def attempt(errors: list[str], what: str, call) -> object:
    try:
        return call()
    except Exception as exc:
        errors.append(f"{what}: {type(exc).__name__}: {exc}")
        return None


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--runtime", choices=["runsc", "runc"], required=True)
    parser.add_argument("--quick", action="store_true", help="1 round, small corpus, 2 iterations: a dry run")
    parser.add_argument("--only", nargs="+", choices=IDS, default=list(IDS))
    parser.add_argument("--no-build", action="store_true", help="use the images already built")
    parser.add_argument("--p1-images", nargs="+", default=[DEFAULT_IMAGE])
    parser.add_argument("--results-dir", type=Path)
    parser.add_argument(
        "--stop-devstack", action="store_true", help="stop the DAIV dev stack for the run and restart it afterwards"
    )
    args = parser.parse_args()
    if reason := devstack.refusal({name: devstack.state(name) for name in devstack.NAMES}, args.stop_devstack):
        print(f"run_all: {reason}", file=sys.stderr)
        return 2
    out = results_dir(args.results_dir)
    print(f"results: {out}", flush=True)
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))

    if not args.no_build:
        make_poc("bench-images")
    env = environment(args.runtime, args.quick)
    write_json(out / "environment.json", env)
    before = resources()
    steps: list[dict] = []
    errors: list[str] = []
    cleanup = None
    try:
        with devstack.stopped(out, allow_stop=args.stop_devstack):
            try:
                baseline.start(args.runtime, out)
                make_poc("up", {"DAIV_SANDBOX_RUNTIME": args.runtime, "DAIV_SANDBOX_AGENT_DELIVERY": "volume"})
                run_steps(plan(args), out, steps)
            finally:
                with devstack.shielded():
                    cleanup = attempt(errors, "baseline stop", lambda: baseline.stop(out))
                    attempt(errors, "poc down", lambda: make_poc("down"))
    finally:
        after = resources()
        diff = resource_diff(before, after)
        ds = read_json(out / "devstack.json") if (out / "devstack.json").exists() else {}
        p4 = None
        if (out / "p4-today.json").exists() and (out / "p4-poc.json").exists():
            p4 = attempt(errors, "p4 gate", lambda: p4_egress.gate(out))
        summary = {
            "runtime": args.runtime,
            "quick": args.quick,
            "started_at": env["started_at"],
            "finished_at": now(),
            "steps": steps,
            "failed_steps": [s for s in steps if s["rc"] != 0],
            "p1": read_json(out / "p1.json")["overall"] if (out / "p1.json").exists() else None,
            "p4": p4 and {"verdict": p4["verdict"], "gated": [r for r in p4["rows"] if r["gated"]]},
            "devstack": {k: ds.get(k) for k in ("ok", "running", "ps_before", "ps_after")},
            "baseline_cleanup": cleanup,
            "resources": diff,
            "errors": errors,
        }
        clean = not any(d["new"] or d["gone"] for d in diff.values())
        tidy = bool(cleanup) and cleanup["container_removed"]
        findings = ("untracked_sandboxes", "leftovers_removed", "delete_status", "invalid_ledger_entries")
        tidy = tidy and not any(cleanup[k] for k in findings)
        summary["ok"] = bool(ds.get("ok")) and clean and tidy and not errors and not summary["failed_steps"]
        write_json(out / "summary.json", summary)
        print(f"summary: {out / 'summary.json'} ok={summary['ok']}", flush=True)
    return 0 if summary["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
