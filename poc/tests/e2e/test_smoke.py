import subprocess
import sys
import time

from .conftest import NODE_A_URL, REPO_ROOT, SCRATCH_IMAGE, node_key


def test_create_seed_fs_run_delete(api, new_session, make_tar):
    session_id = new_session()
    assert session_id.startswith("node-")

    files = {"repo_archive": ("repo.tar.gz", make_tar({"a.txt": b"hi"}), "application/gzip")}
    resp = api.post(f"/session/{session_id}/seed/", files=files)
    assert resp.status_code == 200, resp.text
    assert resp.json() == {"seeded": ["repo"]}

    resp = api.post(f"/session/{session_id}/fs/read", json={"path": "/workspace/repo/a.txt"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"] is None
    assert resp.json()["content"] == "hi"

    resp = api.post(f"/session/{session_id}/", json={"commands": ["cat a.txt"]})
    assert resp.status_code == 200, resp.text
    [result] = resp.json()["results"]
    assert (result["output"], result["exit_code"]) == ("hi", 0)

    resp = api.delete(f"/session/{session_id}/", params={"force": "true"})
    assert resp.status_code == 204, resp.text
    assert api.get(f"/session/{session_id}/").status_code == 404


def test_placement_spreads(api, new_session):
    nodes = {new_session().partition(".")[0] for _ in range(4)}
    assert nodes == {"node-a", "node-b"}


def test_scratch_image(api, new_session):
    session_id = new_session(image=SCRATCH_IMAGE)

    resp = api.post(f"/session/{session_id}/fs/ls", json={"path": "/workspace/repo"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["error"] is None

    started = time.monotonic()
    resp = api.post(f"/session/{session_id}/", json={"commands": ["true"]}, timeout=10)
    assert time.monotonic() - started < 10
    assert resp.status_code == 200, resp.text
    [result] = resp.json()["results"]
    assert result["exit_code"] != 0


def test_today_compatible_harness(tmp_path):
    cmd = [
        sys.executable, "-m", "poc.bench.workload",
        "--base-url", NODE_A_URL, "--api-key", node_key(),
        "--ops", "fs", "--corpora", "small", "--warmup", "1", "--iterations", "2",
        "--output-dir", str(tmp_path),
    ]  # fmt: skip
    proc = subprocess.run(cmd, cwd=REPO_ROOT, capture_output=True, text=True, timeout=600)
    assert proc.returncode == 0, proc.stdout + proc.stderr
