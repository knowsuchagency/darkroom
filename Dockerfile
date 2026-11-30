# darkroom with everything it drives: herdr-core (the terminal server) and Codex.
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
# imagemagick: Codex crops and resizes what it generates. tini reaps the
# terminals' children (-s: an OCI image's entrypoint is not PID 1 under incus).
RUN apt-get update && apt-get install -y --no-install-recommends \
      bash ca-certificates curl git imagemagick procps tini && \
    rm -rf /var/lib/apt/lists/*

ARG HC_VERSION=0.1.22
ARG HC_SHA256=3054ec3992ce80c5715d721caa9dcefa6056721d15dc113f4750afce763ba5df
ARG CODEX_VERSION=0.172.0
ARG CODEX_SHA256=63e3b00065ed7f62166d0522e17f663cb866a31d80d03e63365482ed34a1d991
# Codex is the whole package, not the one binary: it starts codex-code-mode-host
# and codex-exec-server from beside itself, and without them no tool runs.
RUN set -eu; cd /tmp; \
    curl -fsSL -o hc.tgz "https://releases.herdr.dev/core/${HC_VERSION}/herdr-core-linux-x86_64.tar.gz"; \
    echo "${HC_SHA256}  hc.tgz" | sha256sum -c -; \
    tar -xzf hc.tgz herdr-core; \
    install -m 755 herdr-core /usr/local/bin/herdr-core; \
    ln -s herdr-core /usr/local/bin/hc; \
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
