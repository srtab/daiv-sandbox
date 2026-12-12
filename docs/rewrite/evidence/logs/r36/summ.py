import json, sys

for line in open(sys.argv[1]):
    try:
        d = json.loads(line)
    except Exception:
        print("RAW", line[:200].rstrip())
        continue
    if "burst_start_utc" in d or "error" in d or "cpuset" in d:
        print("  ", d)
        continue
    if "agent_log" in d:
        if d["agent_log"]:
            print("  round", d["round"], "container", d["container"][:12], "debug lines", len(d["agent_log"]))
            for l in d["agent_log"][:25]:
                print("     ", l[:330])
    else:
        print(
            "round",
            d["round"],
            "s",
            d["session"],
            d["status"],
            "own",
            d["own"],
            "other",
            d["other"],
            "wall",
            d["wall_s"],
            "peak",
            d["peak_3128"]["n"],
            "fail",
            len(d["failures"]),
        )
        for f in d["failures"][:12]:
            print("     F", f)
