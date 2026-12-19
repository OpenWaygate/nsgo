FROM ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391

ARG GO_VERSION=1.27.5
ARG NODE_VERSION=22.24.0
ARG ACTIONLINT_VERSION=v1.7.12
ARG GOVULNCHECK_VERSION=v1.10.0

ENV DEBIAN_FRONTEND=noninteractive
ENV LANG=C.UTF-8 LC_ALL=C.UTF-8
# No gcc in CI images; keeps go/build.Default from assuming cgo.
ENV CGO_ENABLED=0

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
      xz-utils \
      zstd && \
    rm -rf /var/lib/apt/lists/*

# zstd makes actions/cache compress with zstd, and a cache's version includes its compression, so a zstd job and a gzip one miss each other's caches: bump every pin of this image and its children (cache.yml's included) in one change.
# CI containers run as root against host-owned bind mounts, so trust any workspace system-wide.
RUN git config --system --add safe.directory '*'

# Install Go matching go.mod (via GO_VERSION), verified against go.dev's published SHA-256.
RUN set -eu; \
    go_version="${GO_VERSION:-1.27.5}"; \
    tarball="go${go_version}.linux-amd64.tar.gz"; \
    sha256=$(curl -fsSL --retry 3 'https://go.dev/dl/?mode=json&include=all' \
      | jq -r --arg ver "go${go_version}" '.[] | select(.version == $ver) | .files[] | select(.os == "linux" and .arch == "amd64") | .sha256' \
      | head -n 1); \
    test -n "$sha256"; \
    curl -fsSL --retry 3 "https://go.dev/dl/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "$sha256" "$tarball" | sha256sum -c -; \
    rm -rf /usr/local/go; \
    tar -C /usr/local -xzf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

# Install Node.js LTS (used by js/wasm tests via nsgo __wasmexec and service worker tests),
# verified against nodejs.org's published SHASUMS256.txt.
RUN set -eu; \
    node_version="${NODE_VERSION:-22.24.0}"; \
    tarball="node-v${node_version}-linux-x64.tar.xz"; \
    sha256=$(curl -fsSL --retry 3 "https://nodejs.org/dist/v${node_version}/SHASUMS256.txt" \
      | awk -v f="$tarball" '$2 == f { print $1; exit }'); \
    test -n "$sha256"; \
    curl -fsSL --retry 3 "https://nodejs.org/dist/v${node_version}/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "$sha256" "$tarball" | sha256sum -c -; \
    mkdir -p /opt/node; \
    tar -C /opt/node --strip-components=1 -xJf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

ENV PATH="/usr/local/go/bin:/opt/node/bin:/usr/local/bin:${PATH}"

# Pre-install CI quality tools into /usr/local/bin and drop build/module caches.
RUN set -eu; \
    actionlint_version="${ACTIONLINT_VERSION:-v1.7.12}"; \
    govulncheck_version="${GOVULNCHECK_VERSION:-v1.10.0}"; \
    GOBIN=/usr/local/bin go install "github.com/rhysd/actionlint/cmd/actionlint@${actionlint_version}"; \
    GOBIN=/usr/local/bin go install "golang.org/x/vuln/cmd/govulncheck@${govulncheck_version}"; \
    go clean -cache -modcache; \
    go version; \
    node --version; \
    actionlint -version; \
    govulncheck -version; \
    shellcheck --version
