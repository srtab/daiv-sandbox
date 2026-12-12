# Build context: the repository root (make images copies the corpus and upstream CA into testinfra/context/ first).
# Targets: upstream, bench-sandbox, sidecar-baseline, scratch-image.
ARG SIDECAR_BASE=ghcr.io/srtab/daiv-sandbox-egress:0.6.1
FROM golang:1.25-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY testinfra/echo-upstream ./testinfra/echo-upstream
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/echo-upstream ./testinfra/echo-upstream

FROM debian:trixie-slim AS git
RUN apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/*

FROM git AS django-repo
COPY testinfra/context/django.tar.gz /tmp/django.tar.gz
ENV GIT_AUTHOR_DATE=2026-01-01T00:00:00Z GIT_COMMITTER_DATE=2026-01-01T00:00:00Z
RUN mkdir /tmp/django \
    && tar -xzf /tmp/django.tar.gz -C /tmp/django --strip-components=1 \
    && git -C /tmp/django init -q -b main \
    && git -C /tmp/django add -A \
    && git -C /tmp/django -c user.name=bench -c user.email=bench@upstream.sandbox.test commit -q -m "django a2f8a4a6f9ac" \
    && git clone -q --bare /tmp/django /srv/git/django.git

FROM git AS upstream
COPY --from=django-repo /srv/git /srv/git
COPY --from=build /out/echo-upstream /usr/local/bin/echo-upstream
EXPOSE 80 443
CMD ["echo-upstream"]

FROM python:3.14-slim-trixie AS bench-sandbox
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git procps \
    && rm -rf /var/lib/apt/lists/*

# The base image's CMD plus the test upstream's CA. ssl_verify_upstream_trusted_ca replaces mitmproxy's
# default (certifi) bundle, so the file holds certifi's roots and the upstream CA together.
FROM ${SIDECAR_BASE} AS sidecar-baseline
RUN --mount=type=bind,source=testinfra/context/upstream-ca.crt,target=/tmp/upstream-ca.crt \
    cat "$(python3 -c 'import certifi; print(certifi.where())')" /tmp/upstream-ca.crt >/addon/upstream-trust.pem \
    && chmod 0644 /addon/upstream-trust.pem
CMD ["mitmdump", "--mode", "regular", "--listen-host", "0.0.0.0", "--listen-port", "8080", \
     "--set", "confdir=/run/egress", "--set", "connection_strategy=lazy", \
     "--set", "stream_large_bodies=256k", "--set", "rawtcp=false", \
     "--set", "ssl_verify_upstream_trusted_ca=/addon/upstream-trust.pem", "-s", "/addon/addon.py"]

FROM scratch AS scratch-image
COPY <<EOF /daiv-sandbox-scratch
An image with no shell and no users, for the scratch-image check.
EOF
