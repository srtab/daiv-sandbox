# Build context: the repository root. Targets: sandboxd, router, dialer (make images).
FROM golang:1.25-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=poc-dev
ARG BROWSER_IMAGE=poc-browser
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/srtab/daiv-sandbox/internal/obs.Version=${VERSION} \
    -X github.com/srtab/daiv-sandbox/internal/node.defaultBrowserImage=${BROWSER_IMAGE}" -o /out/ ./cmd/...
# sandboxd and its dialer share uid 10001 and the /run/poc-dialer volume (the socket is 0660);
# a named volume takes the owner of the image directory it is first mounted over.
FROM debian:trixie-slim AS base
RUN groupadd -g 10001 poc && useradd -u 10001 -g poc -M -d /nonexistent -s /usr/sbin/nologin poc \
    && install -d -o poc -g poc -m 0750 /run/poc-dialer /var/lib/poc \
    && apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*

FROM base AS sandboxd
# Swarm services cannot group_add, so the host's docker GID is baked in; an existing group with that GID is reused.
ARG DOCKER_GID=991
RUN g=$(getent group "${DOCKER_GID}" | cut -d: -f1) || true; \
    if [ -z "$g" ]; then groupadd -g "${DOCKER_GID}" docker; g=docker; fi; \
    usermod -aG "$g" poc
COPY --from=build /out/sandboxd /usr/local/bin/sandboxd
COPY --from=build /out/daiv-agent /usr/local/lib/poc/daiv-agent
# A user name, not 10001:10001, so Docker loads the supplementary docker group.
USER poc
HEALTHCHECK --interval=10s --timeout=5s --start-period=20s CMD ["sandboxd", "healthcheck"]
CMD ["sandboxd"]

FROM base AS router
COPY --from=build /out/router /usr/local/bin/router
USER 10001:10001
HEALTHCHECK --interval=10s --timeout=5s --start-period=20s CMD ["router", "healthcheck"]
CMD ["router"]

FROM base AS dialer
COPY --from=build /out/egress-dialer /usr/local/bin/egress-dialer
USER 10001:10001
HEALTHCHECK --interval=10s --timeout=5s --start-period=20s CMD ["egress-dialer", "healthcheck"]
CMD ["egress-dialer"]
