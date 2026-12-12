"""A/B of the egress download throughput: this build against the pre-1.0 build, per runtime.

python bench/p4_ab.py --out p4-ab.tsv --run RUNTIME NEW_DIR OLD_DIR [--run ...]

Each DIR holds the p4-poc.json that p4_egress.py wrote against one stack. Writes one TSV row per runtime and exits
non-zero when a ratio is below GATE or a run left no throughput; the TSV is written either way.
"""

import argparse
import json
import sys
from pathlib import Path

GATE = 0.9
ROW = "local_blob_200m"
COLUMNS = ("runtime", "new_p50_mbps", "old_p50_mbps", "ratio")


def download_p50(results: Path) -> float | None:
    try:
        value = json.loads((results / "p4-poc.json").read_text())["summary"][ROW]["mbps_p50"]
    except OSError, ValueError, KeyError, TypeError:
        return None
    return float(value) if value else None


def compare(runtime: str, new: float | None, old: float | None) -> dict:
    ratio = new / old if new and old else None
    return {
        "runtime": runtime,
        "new_p50_mbps": new,
        "old_p50_mbps": old,
        "ratio": ratio,
        "ok": ratio is not None and ratio >= GATE,
    }


def cell(row: dict, column: str) -> str:
    value = row[column]
    return "" if value is None else value if isinstance(value, str) else f"{value:.3f}"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--run", nargs=3, action="append", metavar=("RUNTIME", "NEW_DIR", "OLD_DIR"), required=True)
    args = parser.parse_args(argv)
    rows = [compare(rt, download_p50(Path(new)), download_p50(Path(old))) for rt, new, old in args.run]
    lines = ["\t".join(COLUMNS), *("\t".join(cell(row, c) for c in COLUMNS) for row in rows)]
    args.out.write_text("\n".join(lines) + "\n")
    print("\n".join(lines))
    for row in rows:
        if not row["ok"]:
            print(f"p4-ab: {row['runtime']} is below {GATE} or has no throughput", file=sys.stderr)
    return 0 if all(row["ok"] for row in rows) else 1


if __name__ == "__main__":
    sys.exit(main())
