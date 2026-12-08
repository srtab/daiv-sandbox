# Build context: poc/. Targets: sandboxd, router, dialer (make -C poc images).
FROM golang:1.25-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=poc-dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/srtab/daiv-sandbox/poc/internal/obs.Version=${VERSION}" -o /out/ ./cmd/...

# sandboxd and its dialer share uid 10001 and the /run/poc-dialer volume (the socket is 0660);
# a named volume takes the owner of the image directory it is first mounted over.
FROM debian:trixie-slim AS base
RUN groupadd -g 10001 poc && useradd -u 10001 -g poc -M -d /nonexistent -s /usr/sbin/nologin poc \
    && install -d -o poc -g poc -m 0750 /run/poc-dialer /var/lib/poc \
    && apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*

FROM base AS sandboxd
COPY --from=build /out/sandboxd /usr/local/bin/sandboxd
COPY --from=build /out/daiv-agent /usr/local/lib/poc/daiv-agent
USER 10001:10001
CMD ["sandboxd"]

FROM base AS router
COPY --from=build /out/router /usr/local/bin/router
USER 10001:10001
CMD ["router"]

FROM base AS dialer
COPY --from=build /out/egress-dialer /usr/local/bin/egress-dialer
USER 10001:10001
CMD ["egress-dialer"]
