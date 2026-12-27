GO_RUN = docker run --rm --init -u $(shell id -u):$(shell id -g) -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
	-v $(CURDIR):/src -w /src -v daiv-sandbox-go:/go
GO_IMAGE = golang:1.27-trixie
GO = $(GO_RUN) $(GO_IMAGE)
GOLANGCI_IMAGE = golangci/golangci-lint:v2.16.0
# golangci-lint's cache does not notice a change to the rules, so each version of them gets its own.
LINT_RULES = $(shell cat .golangci.yml scripts/lint/rules.go | cksum | cut -d' ' -f1)
# A local gofmt when there is one (DAIV's sandbox has no Docker), else the Go image's.
GOFMT = $(if $(shell command -v gofmt 2>/dev/null),gofmt,$(GO) gofmt)
DOCKER_SOCK = /var/run/docker.sock
GO_DOCKER = $(GO_RUN) -v $(DOCKER_SOCK):$(DOCKER_SOCK) --group-add $(shell stat -c %g $(DOCKER_SOCK)) \
	-e TEST_RUNTIME -e ENGINE_RUNTIME $(GO_IMAGE)

FUZZ ?= FuzzReadMsg
FUZZTIME ?= 10m
GIT_SHA := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS = -s -w -X github.com/srtab/daiv-sandbox/internal/obs.Version=dev-$(GIT_SHA) \
	-X github.com/srtab/daiv-sandbox/internal/node.defaultBrowserImage=daiv-sandbox-browser:dev

DOCKER_FREE_PKGS = ./internal/node ./internal/sessionid ./internal/router ./cmd/router

# Go module downloads in docker build need the host network (bridge DNS gives Go only IPv6 here).
BUILD = docker build --network host
DOCKER_GID ?= $(shell stat -c %g $(DOCKER_SOCK) 2>/dev/null)
COMPOSE = SECRETS_GID=$(shell id -g) docker compose -f compose.yml
CTX = testinfra/context
DJANGO_TARBALL = bench/.cache/django-django-a2f8a4a6f9ac094edde937e56a3ecbd112ee448c.tar.gz
K ?=
SIDECAR_BASE = $(shell sed -n 's/^SIDECAR_IMAGE = "\(.*\)"/\1/p' bench/baseline.py)
export DOCKER_GID SANDBOX_URL E2E_TARGET DAIV_SANDBOX_RUNTIME DAIV_SANDBOX_AGENT_DELIVERY DAIV_SANDBOX_DEBUG_FRAME_TAP_FILE E2E_NODE_A_DOCKER_HOST DAIV_SANDBOX_LINK_KEEPALIVE_SECONDS DAIV_SANDBOX_LINK_WRITE_TIMEOUT_SECONDS DAIV_SANDBOX_DEFAULT_CPUS \
	DAIV_SANDBOX_BROWSER_IMAGE DAIV_SANDBOX_BROWSER_PIDS_LIMIT DAIV_SANDBOX_LOG_LEVEL DAIV_SANDBOX_REAPER_ENABLED DAIV_SANDBOX_REAPER_INTERVAL_SECONDS \
	DAIV_SANDBOX_SESSION_GRACE_SECONDS DAIV_SANDBOX_MAX_STOPPED_SESSIONS DAIV_SANDBOX_RUNNING_SESSION_MAX_IDLE_SECONDS

.PHONY: get build test unit lint golangci check-dockerfiles fmt vet lint-fix check-names check-deploy check-docs fuzz test-docker docker-free images bench-images check-images up down recreate-node-a fault-up fault-rm e2e smoke contract ca

get:
	@test -n "$(PKG)" || { echo "PKG is required: make get PKG=<module>@<version>" >&2; exit 2; }
	$(GO_RUN) --network host $(GO_IMAGE) sh -c 'go get $(PKG) && go mod tidy'

build:
	$(GO_RUN) -e CGO_ENABLED=0 $(GO_IMAGE) go build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

test:
	$(GO) go test -race ./...

unit:
	uv run --all-extras pytest tests/unit -q

lint: check-names golangci check-dockerfiles
	$(GO) sh -c 'test -z "$$(gofmt -l .)" && go vet ./...'
	$(GO) sh -c 'if go list -deps ./cmd/daiv-agent | grep -E "getsentry|/internal/obs"; then \
		echo "cmd/daiv-agent must not depend on sentry or internal/obs" >&2; exit 1; fi'
	uv run --python 3.13 --no-project -- python -m py_compile browser/launch.py browser/save_tabs.py
	uv run --python 3.9 --no-project -- python -I -c "import runpy; runpy.run_path('deploy/smoke.py')"

golangci:
	$(GO_RUN) -e GOCACHE=/go/build-cache -e GOLANGCI_LINT_CACHE=/go/golangci-lint/$(LINT_RULES) $(GOLANGCI_IMAGE) golangci-lint run ./...

check-dockerfiles:
	set -e; for f in Dockerfile browser/Dockerfile testinfra/Dockerfile; do docker build --quiet --check -f $$f .; done

fmt:
	$(GOFMT) -w .

vet:
	$(GO) go vet ./...

lint-fix: fmt
	uv run --only-group=dev ruff check . --fix
	uv run --only-group=dev ruff format .

check-names:
	./scripts/check-names.sh

check-deploy:
	docker compose -f deploy/compose.yml config -q
	docker stack config -c deploy/stack.yml > /dev/null

check-docs:
	@code=$$(grep -rhoE --include='*.go' --exclude='*_test.go' '"DAIV_SANDBOX_[A-Z0-9_]+' cmd internal | tr -d '"' | sort -u); \
	norm() { while read -r n; do case $$n in *_FILE) printf '%s\n' "$$code" | grep -qx "$$n" \
		|| ! printf '%s\n' "$$code" | grep -qx "$${n%_FILE}" || n=$${n%_FILE};; esac; echo $$n; done | sort -u; }; \
	docs=$$(grep -hoE 'DAIV_SANDBOX_[A-Z0-9_]+' README.md docs/upgrading-to-1.0.md deploy/compose.yml deploy/stack.yml deploy/env.example | norm); \
	example=$$(grep -hoE 'DAIV_SANDBOX_[A-Z0-9_]+' deploy/env.example | norm); \
	readme=$$(grep -hoE 'DAIV_SANDBOX_[A-Z0-9_]+' README.md | norm); \
	bad=$$( \
		for n in $$docs; do \
			printf '%s\n' "$$example" | grep -qx "$$n" || echo "$$n: in the docs or stack.yml, missing from env.example"; \
			printf '%s\n' "$$code" | grep -qx "$$n" || echo "$$n: in the docs, not read by the code"; done; \
		for n in $$code; do \
			printf '%s\n' "$$example" | grep -qx "$$n" || echo "$$n: read by the code, missing from env.example"; done; \
		for n in $$example; do \
			printf '%s\n' "$$readme" | grep -qx "$$n" || echo "$$n: in env.example, missing from README.md"; done); \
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
	$(BUILD) --build-arg VERSION=dev-$(GIT_SHA) --build-arg DOCKER_GID=$(DOCKER_GID) --target router -t daiv-sandbox-router:dev .
	$(BUILD) --build-arg VERSION=dev-$(GIT_SHA) --build-arg DOCKER_GID=$(DOCKER_GID) --target sandboxd -t daiv-sandbox:dev .
	set -e; for t in upstream bench-sandbox; do \
		$(BUILD) -f testinfra/Dockerfile --target $$t -t daiv-sandbox-test-$$t .; done
	$(BUILD) -f testinfra/Dockerfile --target scratch-image -t daiv-sandbox-test-scratch .
	$(BUILD) -f browser/Dockerfile -t daiv-sandbox-browser:dev .

bench-images: images
	$(BUILD) -f testinfra/Dockerfile --build-arg SIDECAR_BASE=$(SIDECAR_BASE) --target sidecar-baseline -t daiv-sandbox-test-sidecar-baseline .

check-images:
	set -e; out=$$(docker run --rm --entrypoint id daiv-sandbox:dev); echo "$$out"; \
		echo "$$out" | grep -q "[^0-9]$(DOCKER_GID)(" \
		|| { echo "daiv-sandbox:dev: user app is not in a group with GID $(DOCKER_GID)" >&2; exit 1; }
	docker run --rm --user 1001:1001 --read-only --entrypoint /usr/local/bin/egress-dialer daiv-sandbox:dev healthcheck
	set -e; for i in daiv-sandbox:dev daiv-sandbox-router:dev; do \
		hc=$$(docker inspect -f '{{json .Config.Healthcheck}}' $$i); echo "$$i healthcheck: $$hc"; \
		case "$$hc" in ""|null) echo "$$i has no HEALTHCHECK" >&2; exit 1;; esac; \
		docker run --rm --entrypoint test $$i -s /etc/ssl/certs/ca-certificates.crt; done

up:
	$(COMPOSE) up -d --wait

# Applies the exported DAIV_SANDBOX_* variables to node-a alone (S2 turns the frame tap on and off with it).
recreate-node-a:
	$(COMPOSE) up -d --wait --no-deps node-a

# The Docker-socket forwarder R5 stops and starts; recreate-node-a with E2E_NODE_A_DOCKER_HOST points node-a at it.
fault-up:
	$(COMPOSE) --profile fault up -d --wait docker-fault

fault-rm:
	$(COMPOSE) --profile fault rm -fsv docker-fault

# The nodes stop first so none recreates its dialer, which keeps the egress network in use until it is removed.
down:
	$(COMPOSE) --profile fault stop
	ids=$$(docker ps -aq --filter label=daiv.sandbox.kind); [ -z "$$ids" ] || docker rm -f -v $$ids
	$(COMPOSE) --profile fault down -v --remove-orphans
	vols=$$(docker volume ls -q --filter label=daiv.sandbox.kind); [ -z "$$vols" ] || docker volume rm $$vols

e2e:
	E2E=1 uv run --all-extras --with websockets pytest tests/e2e -v -k "$(K)"

smoke:
	@SMOKE_URL=$(or $(SANDBOX_URL),http://localhost:9001) SMOKE_API_KEY="$${DAIV_SANDBOX_API_KEY:-$$(cat .secrets/api-key)}" python3 -I deploy/smoke.py

# Runs in the user's DAIV checkout, which must stay unchanged: no venv sync, bytecode, pytest cache or coverage file.
contract:
	@test -n "$(DAIV_DIR)" || { echo "DAIV_DIR is required: make contract DAIV_DIR=<a DAIV checkout>" >&2; exit 2; }
	cd $(DAIV_DIR) && SANDBOX_URL=$(or $(SANDBOX_URL),http://localhost:9001) PYTHONDONTWRITEBYTECODE=1 \
		uv run --no-sync pytest -c pyproject.toml --rootdir . $(CURDIR)/tests/contract -p no:cacheprovider --no-cov -v -k "$(K)"

ca:
	./scripts/gen-ca.sh
