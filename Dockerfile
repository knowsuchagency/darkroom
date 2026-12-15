# darkroom with its two image engines: the Antigravity CLI and the Codex package.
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
RUN apt-get update && apt-get install -y --no-install-recommends \
      bash ca-certificates curl git tini && rm -rf /var/lib/apt/lists/*

ARG AGY_RELEASE=1.5.30-6546581994995712
ARG AGY_SHA512=de52a594377781005cf96e28736e15f9e198abec6c473a366ada3c96072798d37a6327c8af4e6297e9bada5f3a1419c686588d85d09ac59a38335525d99dc868
RUN set -eu; \
    curl -fsSL -o agy.tgz "https://storage.googleapis.com/antigravity-public/antigravity-cli/${AGY_RELEASE}/linux-x64/cli_linux_x64.tar.gz"; \
    echo "${AGY_SHA512}  agy.tgz" | sha512sum -c -; \
    tar -xzf agy.tgz antigravity; \
    install -m 755 antigravity /usr/local/bin/agy; \
    rm agy.tgz antigravity; agy --version

ARG CODEX_VERSION=0.172.0
ARG CODEX_SHA256=63e3b00065ed7f62166d0522e17f663cb866a31d80d03e63365482ed34a1d991
# Codex is the whole package, not the one binary: it starts its helpers from
# beside itself, and without them no tool runs.
RUN set -eu; \
    curl -fsSL -o codex.tgz "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-package-x86_64-unknown-linux-musl.tar.gz"; \
    echo "${CODEX_SHA256}  codex.tgz" | sha256sum -c -; \
    mkdir -p /opt/codex; tar -xzf codex.tgz -C /opt/codex; \
    test -x /opt/codex/bin/codex; rm codex.tgz
ENV PATH=/opt/codex/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

RUN useradd --create-home --uid 1000 --shell /bin/bash dev
COPY --from=build /out/darkroom /usr/local/bin/darkroom
COPY deploy/entrypoint.sh /usr/local/bin/darkroom-entrypoint
RUN chmod 755 /usr/local/bin/darkroom-entrypoint

USER 1000:1000
ENV HOME=/home/dev SHELL=/bin/bash TERM=xterm-256color LANG=C.UTF-8
WORKDIR /home/dev
ENTRYPOINT ["/usr/bin/tini", "-s", "--", "/usr/local/bin/darkroom-entrypoint"]
