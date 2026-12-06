"""Dump one populated instance of every wire model to poc/internal/api/testdata/<Model>.json.

Run from the repository root: PYTHONPATH=. uv run --all-extras python poc/scripts/dump_api_fixtures.py
"""

import json
from pathlib import Path

from daiv_sandbox import schemas as s

OUT = Path(__file__).resolve().parent.parent / "internal" / "api" / "testdata"

EGRESS = s.EgressConfigRequest(
    policy=s.EgressPolicy(
        default="deny",
        intercept="credentialed",
        rules=[
            s.EgressRule(host="github.com", methods=["GET", "POST"], inject="gh"),
            s.EgressRule(host="*.githubusercontent.com"),
            s.EgressRule(host="git.example.com", path_prefix="/group/app.git", inject="gh"),
        ],
    ),
    secrets={"gh": s.EgressSecret(header="Authorization", value="Bearer s3cret-token")},
)
FS_ERROR = s.FsError(code=s.FsErrorCode.NOT_FOUND, message="no such file: /workspace/repo/x")


def dump(model) -> dict:
    data = model.model_dump(mode="json")
    egress = model if isinstance(model, s.EgressConfigRequest) else getattr(model, "egress", None)
    if egress is not None:
        target = data if isinstance(model, s.EgressConfigRequest) else data["egress"]
        for name, secret in egress.secrets.items():
            target["secrets"][name]["value"] = secret.value.get_secret_value()
    return data


FIXTURES = {
    "StartSessionRequest": s.StartSessionRequest(
        base_image="python:3.13", egress=EGRESS, environment={"A": "1", "B": "two"}, memory_bytes=536870912, cpus=1.5
    ),
    "StartSessionResponse": s.StartSessionResponse(session_id="abc123"),
    "SeedSessionResponse": s.SeedSessionResponse(seeded=["repo", "skills", "repos"]),
    "RunRequest": s.RunRequest(commands=["ls", "echo hi"], fail_fast=True, timeout=30),
    "RunResponse": s.RunResponse(
        results=[
            s.RunResult(command="ls", output="a\nb\n", exit_code=0, workdir="/workspace/repo"),
            s.RunResult(command="sleep 9", output="", exit_code=124, timed_out=True, workdir="/workspace/repo"),
        ]
    ),
    "ErrorMessage": s.ErrorMessage(detail="Session not found"),
    "FsError": FS_ERROR,
    "FsLsRequest": s.FsLsRequest(path="/workspace/repo"),
    "FsLsResponse": s.FsLsResponse(
        entries=[s.FsEntry(path="/workspace/repo/a", is_dir=True), s.FsEntry(path="/workspace/repo/b", is_dir=False)],
        error=FS_ERROR,
    ),
    "FsReadRequest": s.FsReadRequest(path="/workspace/repo/a.txt", offset=3, limit=10),
    "FsReadResponse": s.FsReadResponse(
        content="line\n", encoding="utf-8", total_lines=5, end_line=4, truncated=True, error=FS_ERROR
    ),
    "FsGrepRequest": s.FsGrepRequest(pattern="foo.*", path="/workspace/repo", glob="*.py", exclude=["node_modules"]),
    "FsGrepResponse": s.FsGrepResponse(
        matches=[s.FsGrepMatch(path="/workspace/repo/a.py", line=7, text="foo bar")], truncated=True, error=FS_ERROR
    ),
    "FsGlobRequest": s.FsGlobRequest(pattern="**/*.py", path="/workspace/repo", exclude=[".git"]),
    "FsGlobResponse": s.FsGlobResponse(matches=[s.FsEntry(path="/workspace/repo/a.py", is_dir=False)], error=FS_ERROR),
    "FsWriteRequest": s.FsWriteRequest(path="/workspace/repo/new.txt", content=b"aGVsbG8gd29ybGQK", mode=0o755),
    "FsWriteResponse": s.FsWriteResponse(),
    "FsWriteResponse_error": s.FsWriteResponse(error=FS_ERROR),
    "FsEditRequest": s.FsEditRequest(path="/workspace/repo/a.txt", old="a", new="b", replace_all=True),
    "FsEditResponse": s.FsEditResponse(occurrences=2, error=FS_ERROR),
    "FsDeleteRequest": s.FsDeleteRequest(path="/workspace/repo/a.txt"),
    "FsDeleteResponse": s.FsDeleteResponse(removed=True),
    "FsDeleteResponse_error": s.FsDeleteResponse(error=FS_ERROR),
    "SandboxCapabilities": s.SandboxCapabilities(browser=True),
    "EgressConfigRequest": EGRESS,
}


def main() -> None:
    OUT.mkdir(parents=True, exist_ok=True)
    for name, model in FIXTURES.items():
        (OUT / f"{name}.json").write_text(json.dumps(dump(model), indent=2, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
