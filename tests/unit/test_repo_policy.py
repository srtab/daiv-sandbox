"""Rules the deploy files, Dockerfiles, workflows and Makefile must keep."""

import ast
import re
from pathlib import Path

import pytest
import yaml

ROOT = Path(__file__).resolve().parents[2]
COMPOSE_FILES = ("compose.yml", "deploy/compose.yml", "deploy/stack.yml")
DEPLOY_FILES = ("deploy/compose.yml", "deploy/stack.yml")
BINARIES = {"daiv-sandbox": "sandboxd", "daiv-sandbox-router": "router"}
# sandboxd also closes its links and its egress proxy after the HTTP shutdown.
STOP_MARGIN_SECONDS = 5


def load(name: str) -> dict:
    return yaml.safe_load((ROOT / name).read_text())


def services(*files: str) -> list:
    return [pytest.param(file, name, id=f"{file}:{name}") for file in files for name in load(file)["services"]]


def binary(service: dict) -> str | None:
    image = service["image"].rsplit("/", 1)[-1].split(":", 1)[0]
    return BINARIES.get(image)


def names(value: list | dict | None) -> set[str]:
    return set(value or ())


@pytest.mark.parametrize(("file", "name"), services(*DEPLOY_FILES))
def test_a_service_has_time_to_shut_down(file: str, name: str) -> None:
    service = load(file)["services"][name]
    program = binary(service)
    assert program, f"unknown image {service['image']}: add it to BINARIES"
    source = (ROOT / "cmd" / program / "main.go").read_text()
    shutdown = re.search(r"\bshutdownTimeout\s*=\s*(\d+) \* time\.Second", source)
    assert shutdown, f"cmd/{program}/main.go has no shutdownTimeout in seconds"
    grace = re.fullmatch(r"(\d+)s", service.get("stop_grace_period", "10s"))
    assert grace, "write stop_grace_period in seconds"
    assert int(grace[1]) >= int(shutdown[1]) + STOP_MARGIN_SECONDS


@pytest.mark.parametrize(("file", "name"), services(*COMPOSE_FILES))
def test_a_service_mounts_its_secrets_one_by_one(file: str, name: str) -> None:
    service = load(file)["services"][name]
    sources = [v if isinstance(v, str) else v.get("source", "") for v in service.get("volumes", [])]
    assert not [s for s in sources if "secret" in s], "list each secret under secrets: instead"


@pytest.mark.parametrize(("file", "name"), services(*COMPOSE_FILES))
def test_sandboxd_is_not_on_the_dialers_network(file: str, name: str) -> None:
    compose = load(file)
    service = compose["services"][name]
    if binary(service) != "sandboxd":
        pytest.skip("not sandboxd")
    dialers = service.get("environment", {}).get("DAIV_SANDBOX_EGRESS_PROXY_NETWORK", "bridge")
    joined = {(compose["networks"][n] or {}).get("name", n) for n in names(service.get("networks"))}
    assert dialers not in joined
    assert service.get("network_mode") is None


@pytest.mark.parametrize("name", load("deploy/stack.yml")["services"])
def test_a_stack_update_rolls_back(name: str) -> None:
    deploy = load("deploy/stack.yml")["services"][name]["deploy"]
    assert deploy["update_config"]["failure_action"] == "rollback"
    if binary(load("deploy/stack.yml")["services"][name]) == "sandboxd":
        assert deploy["update_config"]["order"] == "stop-first", "one sandboxd per Docker daemon"


def test_the_containers_the_harness_names_exist() -> None:
    compose = load("compose.yml")
    known = {f"{compose['name']}-{service}-1" for service in compose["services"]}
    files = [ROOT / "Makefile", *(ROOT / "tests").rglob("*.py"), *(ROOT / "bench").rglob("*.py")]
    used = {n for f in files for n in re.findall(rf"\b{compose['name']}-[a-z0-9-]+-\d+\b", f.read_text())}
    assert used, "the harness names no container: this check reads the wrong files"
    assert used <= known


@pytest.mark.parametrize("path", sorted(ROOT.glob(".github/workflows/*.yml")), ids=lambda p: p.name)
def test_a_workflow_limits_its_token(path: Path) -> None:
    permissions = yaml.safe_load(path.read_text()).get("permissions")
    assert isinstance(permissions, dict)
    assert permissions.get("contents") in {"read", "none"}


def test_a_released_image_drops_root_and_reports_its_health() -> None:
    stages = re.split(r"^FROM ", (ROOT / "Dockerfile").read_text(), flags=re.MULTILINE)[1:]
    released = {m[1]: s for s in stages if (m := re.match(r"\S+ AS (\S+)", s)) and re.search(r"^CMD ", s, re.MULTILINE)}
    assert set(released) == set(BINARIES.values())
    for name, stage in released.items():
        user = re.search(r"^USER (\S+)", stage, re.MULTILINE)
        assert user, f"{name} runs as root"
        assert user[1].split(":")[0] not in {"0", "root"}, f"{name} runs as root"
        assert re.search(r"^HEALTHCHECK ", stage, re.MULTILINE), f"{name} has no HEALTHCHECK"


@pytest.mark.parametrize("path", sorted(ROOT.glob("browser/*.py")), ids=lambda p: p.name)
def test_a_browser_script_prints_no_url(path: Path) -> None:
    prints = [
        n for n in ast.walk(ast.parse(path.read_text())) if isinstance(n, ast.Call) and ast.unparse(n.func) == "print"
    ]
    assert prints
    parts = [v for call in prints for a in call.args for v in (a.values if isinstance(a, ast.JoinedStr) else [a])]
    shown = [v.value if isinstance(v, ast.FormattedValue) else v for v in parts]
    urls = [n.id for n in shown if isinstance(n, ast.Name) and "url" in n.id]
    assert not urls, "a saved URL can carry a token: print its host"


def test_the_build_context_leaves_the_secrets_out() -> None:
    assert ".secrets/" in (ROOT / ".dockerignore").read_text().splitlines()


def test_gitlab_lints_with_the_makefiles_golangci_lint() -> None:
    pinned = re.search(r"^GOLANGCI_IMAGE = (\S+)", (ROOT / "Makefile").read_text(), flags=re.MULTILINE)
    assert pinned
    assert load(".gitlab-ci.yml")["go-golangci"]["image"] == pinned[1]


def test_every_makefile_variable_is_used() -> None:
    text = (ROOT / "Makefile").read_text()
    # GNU make reads these itself.
    built_in = {"SHELL", "MAKEFLAGS", ".DEFAULT_GOAL"}
    defined = set(re.findall(r"^(?:export )?([A-Za-z_.]+)\s*(?:[:?+]?=)", text, flags=re.MULTILINE)) - built_in
    exported = {n for line in re.findall(r"^export ((?:.*\\\n)*.*)", text, flags=re.MULTILINE) for n in line.split()}
    unused = {n for n in defined - exported if not re.search(rf"\$[({{]{re.escape(n)}\b", text)}
    assert not unused


def test_every_phony_target_exists() -> None:
    text = (ROOT / "Makefile").read_text()
    phony = {t for line in re.findall(r"^\.PHONY: (.*)", text, flags=re.MULTILINE) for t in line.split()}
    targets = set(re.findall(r"^([a-z][a-z0-9-]*):", text, flags=re.MULTILINE))
    assert phony == targets
