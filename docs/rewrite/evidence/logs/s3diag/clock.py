"""Creates a plain runsc session on node-a, checks CLOCK_MONOTONIC for backward steps across 100 threads, deletes it."""

import json
import sys
from pathlib import Path

import httpx

SCRIPT = r"""
import threading, time, json
lock = threading.Lock(); last = [time.monotonic()]; worst = [0.0]; count = [0]; reads = [0]
stop = time.monotonic() + 8
def spin():
    while True:
        with lock:
            now = time.monotonic(); reads[0] += 1
            if now < last[0]:
                count[0] += 1; worst[0] = max(worst[0], last[0] - now)
            last[0] = max(last[0], now)
            if now > stop: return
        time.sleep(0)
ts = [threading.Thread(target=spin) for _ in range(100)]
[t.start() for t in ts]; [t.join() for t in ts]
print(json.dumps({"reads": reads[0], "backward_steps": count[0], "worst_backward_s": round(worst[0], 6)}))
"""

key = Path("poc/.secrets/node-api-key").read_text().strip()
c = httpx.Client(base_url="http://localhost:9101", headers={"X-API-Key": key}, timeout=300)
for image in sys.argv[1:]:
    sid = c.post("/session/", json={"base_image": image}).raise_for_status().json()["session_id"]
    try:
        cmd = f"python3 - <<'PY'\n{SCRIPT}\nPY"
        [res] = c.post(f"/session/{sid}/", json={"commands": [cmd], "timeout": 60}).raise_for_status().json()["results"]
        print(image, res["exit_code"], res["output"].strip())
    finally:
        c.delete(f"/session/{sid}/", params={"force": "true"})
