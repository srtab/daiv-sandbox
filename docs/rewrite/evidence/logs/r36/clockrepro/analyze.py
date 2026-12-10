import re, sys
from datetime import datetime

d = float(sys.argv[2]) if len(sys.argv) > 2 else 10.0
arm, rows = {}, []
for line in open(sys.argv[1]):
    m = re.match(r"(\S+) (arm|fire) g=(\d+) seq=(\d+)(?: inner=([\d.]+))?", line)
    if not m:
        continue
    ts = m.group(1)
    t = (
        datetime.fromisoformat(ts[:26] + "+00:00").timestamp()
        if len(ts) > 26
        else datetime.fromisoformat(ts.replace("Z", "+00:00")).timestamp()
    )
    key = (int(m.group(3)), int(m.group(4)))
    if m.group(2) == "arm":
        arm[key] = (t, ts)
    elif key in arm:
        rows.append((t - arm[key][0], float(m.group(5)), arm[key][1], key))
rows.sort()
early = [r for r in rows if r[0] < d - 0.5]
late = [r for r in rows if r[0] > d + 0.5]
print(
    f"timers={len(rows)} host_elapsed min={rows[0][0]:.3f} max={rows[-1][0]:.3f} early(<{d - 0.5:.1f}s)={len(early)} late(>{d + 0.5:.1f}s)={len(late)}"
)
for r in early[:15]:
    print(f"  early: host {r[0]:.3f}s, sandbox clock says {r[1]:.3f}s, armed {r[2]} g/seq={r[3]}")
for r in late[-5:]:
    print(f"  late: host {r[0]:.3f}s, sandbox clock says {r[1]:.3f}s, armed {r[2]} g/seq={r[3]}")
