ARG BASE_IMAGE=ghcr.io/nsgo-dev/ci-base:main
FROM ${BASE_IMAGE:-ghcr.io/nsgo-dev/ci-base:main}

ARG TEMURIN17_VERSION=17.0.21.1_2
ARG TEMURIN17_TAG=

ENV DEBIAN_FRONTEND=noninteractive

# Single source of truth for native Linux GUI, WebKit, GStreamer, Wayland, and D-Bus dependencies.
COPY --from=apt packages.txt /tmp/packages.txt

RUN set -eu; \
    apt-get -o APT::Update::Error-Mode=any -o Acquire::Retries=3 -o Acquire::http::Timeout=15 update; \
    apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=15 install -y --no-install-recommends \
      $(grep -v -E '^[[:space:]]*(#|$)' /tmp/packages.txt) \
      bsdutils \
      bubblewrap \
      libgl1 \
      libgl1-mesa-dri \
      lsof \
      openssl \
      pulseaudio-utils \
      python3-dbus \
      python3-gi \
      x11-utils; \
    rm -f /tmp/packages.txt; \
    rm -rf /var/lib/apt/lists/*; \
    mkdir -p /run/dbus

# Install Temurin JDK 17 (required by NSGO_REQUIRE_JDK=1 tests in test.yml:test),
# verified against Adoptium's published .sha256.txt asset.
RUN set -eu; \
    temurin_version="${TEMURIN17_VERSION:-17.0.21.1_2}"; \
    temurin_tag="${TEMURIN17_TAG:-jdk-$(printf '%s' "$temurin_version" | sed 's/_/%2B/')}"; \
    tarball="OpenJDK17U-jdk_x64_linux_hotspot_${temurin_version}.tar.gz"; \
    base_url="https://github.com/adoptium/temurin17-binaries/releases/download/${temurin_tag}"; \
    sha256=$(curl -fsSL --retry 3 "${base_url}/${tarball}.sha256.txt" \
      | awk -v f="$tarball" '($2 == f || $2 == "*" f || NF == 1) { print $1; exit }'); \
    test -n "$sha256"; \
    curl -fsSL --retry 3 "${base_url}/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "$sha256" "$tarball" | sha256sum -c -; \
    mkdir -p /opt/java/temurin-17; \
    tar -C /opt/java/temurin-17 --strip-components=1 -xzf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

ENV JAVA_HOME=/opt/java/temurin-17
ENV PATH="${JAVA_HOME}/bin:${PATH}"

RUN java -version && javac -version
