GO_RUN = docker run --rm --init -u $(shell id -u):$(shell id -g) -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
	-v $(CURDIR):/src -w /src -v poc-go:/go
GO_IMAGE = golang:1.25-trixie
GO = $(GO_RUN) $(GO_IMAGE)
DOCKER_SOCK = /var/run/docker.sock
GO_DOCKER = $(GO_RUN) -v $(DOCKER_SOCK):$(DOCKER_SOCK) --group-add $(shell stat -c %g $(DOCKER_SOCK)) \
	-e POC_TEST_RUNTIME $(GO_IMAGE)

FUZZ ?= FuzzReadMsg
FUZZTIME ?= 10m
GIT_SHA := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS = -s -w -X github.com/srtab/daiv-sandbox/poc/internal/obs.Version=poc-$(GIT_SHA)

DOCKER_FREE_PKGS = ./internal/node ./internal/sessionid ./internal/router ./cmd/router

# Go module downloads in docker build need the host network (bridge DNS gives Go only IPv6 here).
BUILD = docker build --network host
COMPOSE = DOCKER_GID=$(shell stat -c %g $(DOCKER_SOCK)) POC_SECRETS_GID=$(shell id -g) docker compose -f compose.yml
CTX = testinfra/context
DJANGO_TARBALL = ../benchmarks/.cache/django-django-a2f8a4a6f9ac094edde937e56a3ecbd112ee448c.tar.gz
K ?=
export POC_URL E2E_TARGET POC_RUNTIME POC_AGENT_DELIVERY POC_FRAME_TAP_FILE POC_NODE_A_DOCKER_HOST POC_LINK_KEEPALIVE_SECONDS POC_LINK_WRITE_TIMEOUT_SECONDS POC_DEFAULT_CPUS \
	POC_BROWSER_IMAGE POC_BROWSER_PIDS_LIMIT POC_LOG_LEVEL POC_REAPER_ENABLED POC_REAPER_INTERVAL_SECONDS \
	POC_SESSION_GRACE_SECONDS POC_MAX_STOPPED_SESSIONS POC_RUNNING_SESSION_MAX_IDLE_SECONDS

.PHONY: get build test unit lint fuzz test-docker docker-free images up down recreate-node-a fault-up fault-rm e2e contract ca

get:
	@test -n "$(PKG)" || { echo "PKG is required: make -C poc get PKG=<module>@<version>" >&2; exit 2; }
	$(GO_RUN) --network host $(GO_IMAGE) sh -c 'go get $(PKG) && go mod tidy'

build:
	$(GO_RUN) -e CGO_ENABLED=0 $(GO_IMAGE) go build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

test:
	$(GO) go test -race ./...

unit:
	cd .. && uv run --all-extras pytest poc/tests/unit --no-cov -q

lint:
	$(GO) sh -c 'test -z "$$(gofmt -l .)" && go vet ./...'
	$(GO) sh -c 'if go list -deps ./cmd/daiv-agent | grep -E "getsentry|/internal/obs"; then \
		echo "cmd/daiv-agent must not depend on sentry or internal/obs" >&2; exit 1; fi'
	uv run --python 3.13 --no-project -- python -m py_compile browser/launch.py browser/save_tabs.py

fuzz:
	$(GO) go test ./internal/wire -run=^$$ -fuzz='^$(FUZZ)$$' -fuzztime=$(FUZZTIME)

test-docker:
	$(GO_DOCKER) go test -count=1 -tags docker ./internal/driver/...

docker-free:
	$(GO) sh -c 'set -e; deps=$$(go list -deps $(DOCKER_FREE_PKGS)); \
		n=$$(printf "%s\n" "$$deps" | grep -c github.com/docker/docker || true); \
		echo "docker client deps: $$n"; test "$$n" = 0'

images: ca
	@test -f $(DJANGO_TARBALL) || { echo "missing $(DJANGO_TARBALL): run the benchmarks once to fetch it" >&2; exit 1; }
	install -D -m 0644 $(DJANGO_TARBALL) $(CTX)/django.tar.gz
	install -D -m 0644 .secrets/upstream-ca.crt $(CTX)/upstream-ca.crt
	set -e; for t in sandboxd router dialer; do \
		$(BUILD) --build-arg VERSION=poc-$(GIT_SHA) --target $$t -t poc-$$t .; done
	set -e; for t in upstream bench-sandbox sidecar-baseline; do \
		$(BUILD) -f testinfra/Dockerfile --target $$t -t poc-$$t .; done
	$(BUILD) -f testinfra/Dockerfile --target scratch-image -t poc-scratch .
	$(BUILD) -f browser/Dockerfile -t poc-browser .

up:
	$(COMPOSE) up -d --wait

# Applies the exported POC_* variables to node-a alone (S2 turns the frame tap on and off with it).
recreate-node-a:
	$(COMPOSE) up -d --wait --no-deps node-a

# The Docker-socket forwarder R5 stops and starts; recreate-node-a with POC_NODE_A_DOCKER_HOST points node-a at it.
fault-up:
	$(COMPOSE) --profile fault up -d --wait docker-fault

fault-rm:
	$(COMPOSE) --profile fault rm -fsv docker-fault

down:
	$(COMPOSE) --profile fault down -v --remove-orphans
	ids=$$(docker ps -aq --filter label=daiv.poc.kind); [ -z "$$ids" ] || docker rm -f -v $$ids
	vols=$$(docker volume ls -q --filter label=daiv.poc.kind); [ -z "$$vols" ] || docker volume rm $$vols

e2e:
	cd .. && E2E=1 uv run --all-extras --with websockets pytest poc/tests/e2e --no-cov -v -k "$(K)"

# Runs in the user's DAIV checkout, which must stay unchanged: no venv sync, bytecode, pytest cache or coverage file.
contract:
	@test -n "$(DAIV_DIR)" || { echo "DAIV_DIR is required: make -C poc contract DAIV_DIR=<a DAIV checkout>" >&2; exit 2; }
	cd $(DAIV_DIR) && POC_URL=$(or $(POC_URL),http://localhost:9001) PYTHONDONTWRITEBYTECODE=1 \
		uv run --no-sync pytest -c pyproject.toml --rootdir . $(CURDIR)/tests/contract -p no:cacheprovider --no-cov -v -k "$(K)"

ca:
	./scripts/gen-ca.sh
