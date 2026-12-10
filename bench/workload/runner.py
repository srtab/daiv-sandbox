from __future__ import annotations

import base64
import time
from typing import TYPE_CHECKING

from .corpus import Corpus, make_probe_content

if TYPE_CHECKING:
    from collections.abc import Callable

SANDBOX_REPO = "/workspace/repo"
SCRATCH = "/workspace/tmp"

_EDIT_MARKER = "OLD_MARKER"


def _b64(raw: bytes) -> str:
    return base64.b64encode(raw).decode()


def ls_request(path: str) -> dict:
    return {"path": path}


def read_request(path: str) -> dict:
    return {"path": path, "offset": 0, "limit": 2000}


def grep_request(pattern: str, path: str) -> dict:
    return {"pattern": pattern, "path": path, "glob": None, "exclude": []}


def glob_request(pattern: str, path: str) -> dict:
    return {"pattern": pattern, "path": path, "exclude": []}


def write_request(path: str, content: str) -> dict:
    return {"path": path, "content": content, "mode": 0o644}


def edit_request(path: str, old: str, new: str) -> dict:
    return {"path": path, "old": old, "new": new, "replace_all": False}


def delete_request(path: str) -> dict:
    return {"path": path}


def measure(call: Callable[[], object], *, warmup: int, iterations: int) -> list[float]:
    """Invoke *call* warmup+iterations times; return ms timings for the post-warmup runs only."""
    samples: list[float] = []
    for i in range(warmup + iterations):
        start = time.perf_counter()
        call()
        elapsed_ms = (time.perf_counter() - start) * 1000
        if i >= warmup:
            samples.append(elapsed_ms)
    return samples


def measure_seed(client, base_image: str, archive_bytes: bytes, *, warmup: int, iterations: int) -> list[float]:
    """Seed is one-shot per session: each sample times the seed POST on a fresh session."""
    samples: list[float] = []
    for i in range(warmup + iterations):
        session_id = client.create_session(base_image)
        try:
            start = time.perf_counter()
            client.seed(session_id, archive_bytes)
            elapsed_ms = (time.perf_counter() - start) * 1000
        finally:
            client.delete_session(session_id, force=True)
        if i >= warmup:
            samples.append(elapsed_ms)
    return samples


def run_seed_suite(client, base_image: str, corpora, *, warmup: int, iterations: int) -> dict[str, list[float]]:
    return {
        c.name: measure_seed(client, base_image, c.archive_bytes, warmup=warmup, iterations=iterations) for c in corpora
    }


def run_fs_suite(
    client, base_image: str, corpus: Corpus, *, sizes: dict[str, int], warmup: int, iterations: int
) -> dict[str, list[float]]:
    """Probe files live under /workspace/tmp so the seeded /workspace/repo tree stays stable."""
    results: dict[str, list[float]] = {}
    session_id = client.create_session(base_image)
    try:
        client.seed(session_id, corpus.archive_bytes)

        ls_root = client.fs(session_id, "ls", ls_request(SANDBOX_REPO))
        entries = ls_root.get("entries", [])
        ls_target = next((e["path"] for e in entries if e.get("is_dir")), SANDBOX_REPO)

        results["ls"] = measure(
            lambda: client.fs(session_id, "ls", ls_request(ls_target)), warmup=warmup, iterations=iterations
        )
        results["grep"] = measure(
            lambda: client.fs(session_id, "grep", grep_request("import", SANDBOX_REPO)),
            warmup=warmup,
            iterations=iterations,
        )
        results["glob"] = measure(
            lambda: client.fs(session_id, "glob", glob_request("**/*.py", SANDBOX_REPO)),
            warmup=warmup,
            iterations=iterations,
        )

        for label, size in sizes.items():
            results[f"read:{label}"] = _measure_read(
                client, session_id, label, size, warmup=warmup, iterations=iterations
            )
            results[f"write:{label}"] = _measure_write(
                client, session_id, label, size, warmup=warmup, iterations=iterations
            )
            results[f"edit:{label}"] = _measure_edit(
                client, session_id, label, size, warmup=warmup, iterations=iterations
            )

        results["delete"] = _measure_delete(client, session_id, warmup=warmup, iterations=iterations)
        return results
    finally:
        client.delete_session(session_id, force=True)


def _measure_read(client, session_id, label, size, *, warmup, iterations) -> list[float]:
    path = f"{SCRATCH}/read_{label}.bin"
    client.fs(session_id, "write", write_request(path, _b64(make_probe_content(size))))
    return measure(lambda: client.fs(session_id, "read", read_request(path)), warmup=warmup, iterations=iterations)


def _measure_write(client, session_id, label, size, *, warmup, iterations) -> list[float]:
    content = _b64(make_probe_content(size))
    write_count = 0

    def call():
        nonlocal write_count
        write_count += 1
        path = f"{SCRATCH}/write_{label}_{write_count}.bin"
        client.fs(session_id, "write", write_request(path, content))

    return measure(call, warmup=warmup, iterations=iterations)


def _measure_edit(client, session_id, label, size, *, warmup, iterations) -> list[float]:
    content = _b64(make_probe_content(size, marker=_EDIT_MARKER))
    samples: list[float] = []
    for i in range(warmup + iterations):
        path = f"{SCRATCH}/edit_{label}_{i}.txt"
        client.fs(session_id, "write", write_request(path, content))
        start = time.perf_counter()
        client.fs(session_id, "edit", edit_request(path, _EDIT_MARKER, "NEW_MARKER"))
        elapsed_ms = (time.perf_counter() - start) * 1000
        if i >= warmup:
            samples.append(elapsed_ms)
    return samples


def _measure_delete(client, session_id, *, warmup, iterations) -> list[float]:
    content = _b64(make_probe_content(1024))
    samples: list[float] = []
    for i in range(warmup + iterations):
        path = f"{SCRATCH}/del_{i}.bin"
        client.fs(session_id, "write", write_request(path, content))
        start = time.perf_counter()
        client.fs(session_id, "delete", delete_request(path))
        elapsed_ms = (time.perf_counter() - start) * 1000
        if i >= warmup:
            samples.append(elapsed_ms)
    return samples
