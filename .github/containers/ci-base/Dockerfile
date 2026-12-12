FROM ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

ARG GO_VERSION=1.27.5
ARG NODE_VERSION=22.24.0
ARG NODE_SHA256=d97f6cf3dcda8aac8401ffc168b0e6b6debb387a10816752e40e4bc88de33fa2
ARG ACTIONLINT_VERSION=v1.7.12
ARG GOVULNCHECK_VERSION=v1.10.0

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get -o APT::Update::Error-Mode=any -o Acquire::Retries=3 -o Acquire::http::Timeout=15 update && \
    apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=15 install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      jq \
      shellcheck \
      sudo \
      tar \
      unzip \
      xz-utils && \
    rm -rf /var/lib/apt/lists/*

# Install Go matching go.mod, verified against go.dev's published SHA-256.
RUN set -eu; \
    tarball="go${GO_VERSION}.linux-amd64.tar.gz"; \
    sha256=$(curl -fsSL --retry 3 'https://go.dev/dl/?mode=json&include=all' \
      | jq -r --arg ver "go${GO_VERSION}" '.[] | select(.version == $ver) | .files[] | select(.os == "linux" and .arch == "amd64") | .sha256' \
      | head -n 1); \
    test -n "$sha256"; \
    curl -fsSL --retry 3 "https://go.dev/dl/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "$sha256" "$tarball" | sha256sum -c -; \
    rm -rf /usr/local/go; \
    tar -C /usr/local -xzf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

# Install Node.js LTS (used by js/wasm tests via nsgo __wasmexec and service worker tests).
RUN set -eu; \
    tarball="node-v${NODE_VERSION}-linux-x64.tar.xz"; \
    curl -fsSL --retry 3 "https://nodejs.org/dist/v${NODE_VERSION}/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "${NODE_SHA256}" "$tarball" | sha256sum -c -; \
    mkdir -p /opt/node; \
    tar -C /opt/node --strip-components=1 -xJf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

ENV PATH="/usr/local/go/bin:/opt/node/bin:/usr/local/bin:${PATH}"

# Pre-install CI quality tools into /usr/local/bin and drop build/module caches.
RUN set -eu; \
    GOBIN=/usr/local/bin go install "github.com/rhysd/actionlint/cmd/actionlint@${ACTIONLINT_VERSION}"; \
    GOBIN=/usr/local/bin go install "golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION}"; \
    go clean -cache -modcache; \
    go version; \
    node --version; \
    actionlint -version; \
    govulncheck -version; \
    shellcheck --version
