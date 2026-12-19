FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd

ARG GO_VERSION=1.27.5

ENV DEBIAN_FRONTEND=noninteractive
ENV LANG=C.UTF-8 LC_ALL=C.UTF-8
# No gcc in CI images; keeps go/build.Default from assuming cgo.
ENV CGO_ENABLED=0

RUN apt-get -o APT::Update::Error-Mode=any -o Acquire::Retries=3 -o Acquire::http::Timeout=15 update && \
    apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=15 install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      gstreamer1.0-libav \
      gstreamer1.0-plugins-bad \
      gstreamer1.0-plugins-base \
      gstreamer1.0-plugins-good \
      gstreamer1.0-pulseaudio \
      gstreamer1.0-tools \
      glycin-loaders \
      jq \
      libglycin-2-0 \
      libgtk-4-dev \
      libgtk-4-media-gstreamer \
      pulseaudio \
      pulseaudio-utils \
      xvfb \
      zstd && \
    rm -rf /var/lib/apt/lists/*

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

ENV PATH="/usr/local/go/bin:/usr/local/bin:${PATH}"

RUN gst-inspect-1.0 --version && pactl --version && dpkg-query -W -f '${Package} ${Version}\n' libglycin-2-0 glycin-loaders && go version
