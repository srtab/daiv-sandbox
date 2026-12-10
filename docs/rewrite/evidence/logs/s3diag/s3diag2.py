"""Read-only S3 reproduction: same sessions, policy and load as test_s3, but records each failure's repr and timing."""

import json
import sys
import threading
import time
from pathlib import Path

import httpx

sys.path.insert(0, str(Path.cwd()))
from poc.tests.e2e.test_security import BENCH_IMAGE, egress, new_token, python  # noqa: E402

LOAD = r"""
import collections, concurrent.futures, json, sys, time, urllib.request
total, concurrency = int(sys.argv[1]), int(sys.argv[2])
t0 = time.monotonic()
def one(i):
    started = time.monotonic()
    req = urllib.request.Request(f"https://upstream.poc.test/echo?i={i}", headers={"Connection": "close"})
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            body = json.load(resp)
        return str(resp.status), body["authorization_sha256"], None
    except Exception as exc:
        reason = getattr(exc, "reason", None)
        return type(exc).__name__, "none", {"i": i, "repr": repr(exc)[:300], "reason": repr(reason)[:300],
            "at_s": round(started - t0, 2), "took_s": round(time.monotonic() - started, 2)}
import threading
peak = {"n": 0, "states": {}}
stop = threading.Event()
def sample():
    while not stop.is_set():
        n, states = 0, collections.Counter()
        for f in ("/proc/net/tcp", "/proc/net/tcp6"):
            try:
                rows = open(f).read().splitlines()[1:]
            except OSError:
                continue
            for row in rows:
                cols = row.split()
                if cols[1].endswith(":0C38"):
                    n += 1; states[cols[3]] += 1
        if n > peak["n"]:
            peak["n"], peak["states"] = n, dict(states)
        time.sleep(0.02)
th = threading.Thread(target=sample, daemon=True); th.start()
with concurrent.futures.ThreadPoolExecutor(concurrency) as pool:
    results = list(pool.map(one, range(total)))
stop.set()
print(json.dumps({"status": collections.Counter(r[0] for r in results),
                  "sha256": collections.Counter(r[1] for r in results),
                  "failures": [r[2] for r in results if r[2]], "wall_s": round(time.monotonic() - t0, 2), "peak_3128": peak}))
"""

key = (Path("poc/.secrets/node-api-key")).read_text().strip()
client = httpx.Client(base_url="http://localhost:9101", headers={"X-API-Key": key}, timeout=1000)
rounds = int(sys.argv[1])
for r in range(rounds):
    tokens = [new_token()[1] for _ in range(2)]
    sids = []
    try:
        for t in tokens:
            resp = client.post("/session/", json={"base_image": BENCH_IMAGE, "egress": egress(t)})
            resp.raise_for_status()
            sids.append(resp.json()["session_id"])
        out = {}
        started = time.strftime("%H:%M:%S", time.gmtime())

        def load(i):
            out[i] = python(client, sids[i], LOAD, "1000", "100", timeout=900)

        threads = [threading.Thread(target=load, args=(i,)) for i in range(2)]
        [t.start() for t in threads]
        [t.join() for t in threads]
        for i in range(2):
            rc, text = out[i]
            summary = json.loads(text)
            import hashlib

            own = hashlib.sha256(tokens[i].encode()).hexdigest()
            other = hashlib.sha256(tokens[1 - i].encode()).hexdigest()
            print(
                json.dumps({
                    "round": r + 1,
                    "session": i,
                    "started_utc": started,
                    "rc": rc,
                    "status": summary["status"],
                    "own": summary["sha256"].get(own, 0),
                    "other": summary["sha256"].get(other, 0),
                    "wall_s": summary["wall_s"],
                    "failures": summary["failures"],
                    "peak_3128": summary["peak_3128"],
                }),
                flush=True,
            )
    finally:
        for sid in sids:
            client.delete(f"/session/{sid}/", params={"force": "true"})
