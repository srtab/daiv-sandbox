GO = docker run --rm --init -u $(shell id -u):$(shell id -g) -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
	-v $(CURDIR):/src -w /src -v poc-go:/go golang:1.25-trixie

FUZZTIME ?= 10m

.PHONY: test lint fuzz test-docker images up down e2e ca

test:
	$(GO) go test ./...

lint:
	$(GO) sh -c 'test -z "$$(gofmt -l .)" && go vet ./...'

fuzz:
	$(GO) go test ./internal/wire -run=^$$ -fuzz=FuzzReadMsg -fuzztime=$(FUZZTIME)

test-docker:
	@echo "filled in a later task"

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
