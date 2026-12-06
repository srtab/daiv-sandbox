GO_RUN = docker run --rm --init -u $(shell id -u):$(shell id -g) -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
	-v $(CURDIR):/src -w /src -v poc-go:/go
GO_IMAGE = golang:1.25-trixie
GO = $(GO_RUN) $(GO_IMAGE)
DOCKER_SOCK = /var/run/docker.sock
GO_DOCKER = $(GO_RUN) -v $(DOCKER_SOCK):$(DOCKER_SOCK) --group-add $(shell stat -c %g $(DOCKER_SOCK)) \
	-e POC_TEST_RUNTIME $(GO_IMAGE)

FUZZTIME ?= 10m

DOCKER_FREE_PKGS = ./internal/node ./internal/sessionid

.PHONY: test lint fuzz test-docker docker-free images up down e2e ca

test:
	$(GO) go test ./...

lint:
	$(GO) sh -c 'test -z "$$(gofmt -l .)" && go vet ./...'

fuzz:
	$(GO) go test ./internal/wire -run=^$$ -fuzz=FuzzReadMsg -fuzztime=$(FUZZTIME)

test-docker:
	$(GO_DOCKER) go test -count=1 -tags docker ./internal/driver/...

docker-free:
	$(GO) sh -c 'n=$$(go list -deps $(DOCKER_FREE_PKGS) | grep -c github.com/docker/docker); echo "docker client deps: $$n"; test "$$n" = 0'

images:
	@echo "filled in a later task"

up:
	@echo "filled in a later task"

down:
	@echo "filled in a later task"

e2e:
	@echo "filled in a later task"

ca:
	@echo "filled in a later task"
