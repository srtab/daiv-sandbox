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
LDFLAGS = -s -w -X github.com/srtab/daiv-sandbox/poc/internal/obs.Version=poc-$(GIT_SHA) \
	-X github.com/srtab/daiv-sandbox/poc/internal/node.defaultBrowserImage=poc-browser

DOCKER_FREE_PKGS = ./internal/node ./internal/sessionid ./internal/router ./cmd/router

# Go module downloads in docker build need the host network (bridge DNS gives Go only IPv6 here).
BUILD = docker build --network host
DOCKER_GID ?= $(shell stat -c %g $(DOCKER_SOCK))
COMPOSE = POC_SECRETS_GID=$(shell id -g) docker compose -f compose.yml
CTX = testinfra/context
DJANGO_TARBALL = bench/.cache/django-django-a2f8a4a6f9ac094edde937e56a3ecbd112ee448c.tar.gz
K ?=
SIDECAR_BASE = $(shell sed -n 's/^SIDECAR_IMAGE = "\(.*\)"/\1/p' bench/baseline.py)
export DOCKER_GID POC_URL E2E_TARGET POC_RUNTIME POC_AGENT_DELIVERY POC_FRAME_TAP_FILE POC_NODE_A_DOCKER_HOST POC_LINK_KEEPALIVE_SECONDS POC_LINK_WRITE_TIMEOUT_SECONDS POC_DEFAULT_CPUS \
	POC_BROWSER_IMAGE POC_BROWSER_PIDS_LIMIT POC_LOG_LEVEL POC_REAPER_ENABLED POC_REAPER_INTERVAL_SECONDS \
	POC_SESSION_GRACE_SECONDS POC_MAX_STOPPED_SESSIONS POC_RUNNING_SESSION_MAX_IDLE_SECONDS

.PHONY: get build test unit lint check-deploy check-docs fuzz test-docker docker-free images bench-images check-images up down recreate-node-a fault-up fault-rm e2e smoke contract ca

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

check-deploy:
	docker stack config -c deploy/stack.yml > /dev/null

check-docs:
	@test -f deploy/CUTOVER.md || { echo "missing deploy/CUTOVER.md" >&2; exit 1; }
	@code=$$(grep -rhoE --include='*.go' --exclude='*_test.go' '"POC_[A-Z0-9_]+' cmd internal | tr -d '"' | sort -u); \
	secrets=$$(grep -rhoE --include='*.go' --exclude='*_test.go' 'Secret(FromEnv)?\("POC_[A-Z0-9_]+' cmd internal \
		| sed 's/.*"//' | sort -u); \
	norm() { while read -r n; do case $$n in *_FILE) printf '%s\n' "$$code" | grep -qx "$$n" \
		|| ! printf '%s\n' "$$secrets" | grep -qx "$${n%_FILE}" || n=$${n%_FILE};; esac; echo $$n; done | sort -u; }; \
	docs=$$(grep -hoE 'POC_[A-Z0-9_]+' deploy/*.md deploy/stack.yml deploy/env.example | norm); \
	example=$$(grep -hoE 'POC_[A-Z0-9_]+' deploy/env.example | norm); \
	bad=$$( \
		for n in $$docs; do \
			printf '%s\n' "$$example" | grep -qx "$$n" || echo "$$n: in the docs or stack.yml, missing from env.example"; \
			printf '%s\n' "$$code" | grep -qx "$$n" || echo "$$n: in the docs, not read by the code"; done; \
		for n in $$code; do \
			printf '%s\n' "$$example" | grep -qx "$$n" || echo "$$n: read by the code, missing from env.example"; done); \
	if test -n "$$bad"; then printf '%s\n' "$$bad" | sort -u >&2; exit 1; fi; echo "check-docs: ok"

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
		$(BUILD) --build-arg VERSION=poc-$(GIT_SHA) --build-arg DOCKER_GID=$(DOCKER_GID) --target $$t -t poc-$$t .; done
	set -e; for t in upstream bench-sandbox; do \
		$(BUILD) -f testinfra/Dockerfile --target $$t -t poc-$$t .; done
	$(BUILD) -f testinfra/Dockerfile --target scratch-image -t poc-scratch .
	$(BUILD) -f browser/Dockerfile -t poc-browser .

bench-images: images
	$(BUILD) -f testinfra/Dockerfile --build-arg SIDECAR_BASE=$(SIDECAR_BASE) --target sidecar-baseline -t poc-sidecar-baseline .

check-images:
	set -e; out=$$(docker run --rm --entrypoint id poc-sandboxd); echo "$$out"; \
		echo "$$out" | grep -q "[^0-9]$(DOCKER_GID)(" \
		|| { echo "poc-sandboxd: user poc is not in a group with GID $(DOCKER_GID)" >&2; exit 1; }
	set -e; for i in sandboxd router dialer; do \
		hc=$$(docker inspect -f '{{json .Config.Healthcheck}}' poc-$$i); echo "poc-$$i healthcheck: $$hc"; \
		case "$$hc" in ""|null) echo "poc-$$i has no HEALTHCHECK" >&2; exit 1;; esac; \
		docker run --rm --entrypoint test poc-$$i -s /etc/ssl/certs/ca-certificates.crt; done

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

smoke:
	@SMOKE_URL=$(or $(POC_URL),http://localhost:9001) SMOKE_API_KEY="$${POC_API_KEY:-$$(cat .secrets/api-key)}" python3 -I deploy/smoke.py

# Runs in the user's DAIV checkout, which must stay unchanged: no venv sync, bytecode, pytest cache or coverage file.
contract:
	@test -n "$(DAIV_DIR)" || { echo "DAIV_DIR is required: make -C poc contract DAIV_DIR=<a DAIV checkout>" >&2; exit 2; }
	cd $(DAIV_DIR) && POC_URL=$(or $(POC_URL),http://localhost:9001) PYTHONDONTWRITEBYTECODE=1 \
		uv run --no-sync pytest -c pyproject.toml --rootdir . $(CURDIR)/tests/contract -p no:cacheprovider --no-cov -v -k "$(K)"

ca:
	./scripts/gen-ca.sh
