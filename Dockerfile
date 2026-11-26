# darkroom with everything it drives: herdr (the terminal server) and Codex.
# Built by `isb build` and run as an isb stack (deploy/stack.yaml).
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go vet ./... && go test ./... && \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/darkroom .

FROM debian:bookworm-slim
# imagemagick: Codex crops and resizes what it generates. python3: the hook
# herdr installs for Codex is a Python script. tini reaps the
# terminals' children (-s: an OCI image's entrypoint is not PID 1 under incus).
RUN apt-get update && apt-get install -y --no-install-recommends \
      bash ca-certificates curl git imagemagick procps python3 tini && \
    rm -rf /var/lib/apt/lists/*

ARG HERDR_VERSION=0.9.5
ARG HERDR_SHA256=14d9e8bc8b4a9e0118d77c32266f76d461f09b40342eb23752960bd89f59929d
ARG CODEX_VERSION=0.172.0
ARG CODEX_SHA256=63e3b00065ed7f62166d0522e17f663cb866a31d80d03e63365482ed34a1d991
# Codex is the whole package, not the one binary: it starts codex-code-mode-host
# and codex-exec-server from beside itself, and without them no tool runs.
RUN set -eu; cd /tmp; \
    curl -fsSL -o herdr "https://github.com/herdrdev/herdr/releases/download/v${HERDR_VERSION}/herdr-linux-x86_64"; \
    echo "${HERDR_SHA256}  herdr" | sha256sum -c -; \
    install -m 755 herdr /usr/local/bin/herdr; \
    curl -fsSL -o codex.tgz "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-package-x86_64-unknown-linux-musl.tar.gz"; \
    echo "${CODEX_SHA256}  codex.tgz" | sha256sum -c -; \
    mkdir -p /opt/codex; tar -xzf codex.tgz -C /opt/codex; \
    test -x /opt/codex/bin/codex -a -x /opt/codex/bin/codex-code-mode-host; \
    rm -rf /tmp/*
ENV PATH=/opt/codex/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

RUN useradd --create-home --uid 1000 --shell /bin/bash dev
COPY --from=build /out/darkroom /usr/local/bin/darkroom
COPY deploy/entrypoint.sh /usr/local/bin/darkroom-entrypoint
RUN chmod 755 /usr/local/bin/darkroom-entrypoint

USER 1000:1000
ENV HOME=/home/dev SHELL=/bin/bash TERM=xterm-256color LANG=C.UTF-8
WORKDIR /home/dev
ENTRYPOINT ["/usr/bin/tini", "-s", "--", "/usr/local/bin/darkroom-entrypoint"]
