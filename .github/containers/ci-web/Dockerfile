ARG BASE_IMAGE=ghcr.io/nsgo-dev/ci-base:main
FROM ${BASE_IMAGE:-ghcr.io/nsgo-dev/ci-base:main}

ARG CHROME_VERSION=159.0.8154.59

ENV DEBIAN_FRONTEND=noninteractive

# Install Chrome for Testing runtime libraries, SwiftShader/Mesa Vulkan/GL, and fonts.
RUN apt-get -o APT::Update::Error-Mode=any -o Acquire::Retries=3 -o Acquire::http::Timeout=15 update && \
    apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=15 install -y --no-install-recommends \
      fonts-liberation \
      fonts-noto-color-emoji \
      fonts-noto-core \
      libasound2t64 \
      libatk-bridge2.0-0t64 \
      libatk1.0-0t64 \
      libatspi2.0-0t64 \
      libcairo2 \
      libcups2t64 \
      libdbus-1-3 \
      libdrm2 \
      libegl1 \
      libexpat1 \
      libgbm1 \
      libgl1 \
      libgles2 \
      libglib2.0-0t64 \
      libgtk-3-0t64 \
      libnspr4 \
      libnss3 \
      libpango-1.0-0 \
      libvulkan1 \
      libx11-6 \
      libxcb1 \
      libxcomposite1 \
      libxdamage1 \
      libxext6 \
      libxfixes3 \
      libxkbcommon0 \
      libxrandr2 \
      libxshmfence1 \
      mesa-vulkan-drivers \
      xdg-utils && \
    rm -rf /var/lib/apt/lists/*

# Install pinned Chrome for Testing (linux64) and expose it as google-chrome.
# Chrome for Testing publishes no .sha256 file, so GCS object metadata md5Hash is verified instead.
# GitHub Actions container jobs run as root, where Chrome requires --no-sandbox.
RUN set -eu; \
    chrome_version="${CHROME_VERSION:-159.0.8154.59}"; \
    zip="chrome-linux64.zip"; \
    meta=$(curl -fsSL --retry 3 "https://storage.googleapis.com/storage/v1/b/chrome-for-testing-public/o/${chrome_version}%2Flinux64%2F${zip}"); \
    md5_b64=$(printf '%s' "$meta" | jq -r '.md5Hash // empty'); \
    test -n "$md5_b64"; \
    md5=$(printf '%s' "$md5_b64" | base64 -d | od -An -tx1 | tr -d ' \n'); \
    test ${#md5} -eq 32; \
    curl -fsSL --retry 3 "https://storage.googleapis.com/chrome-for-testing-public/${chrome_version}/linux64/${zip}" -o "/tmp/${zip}"; \
    printf '%s  /tmp/%s\n' "$md5" "$zip" | md5sum -c -; \
    unzip -q "/tmp/${zip}" -d /opt; \
    mv /opt/chrome-linux64 /opt/chrome-for-testing; \
    printf '%s\n' '#!/bin/sh' 'if [ "$(id -u)" -eq 0 ]; then exec /opt/chrome-for-testing/chrome --no-sandbox "$@"; fi' 'exec /opt/chrome-for-testing/chrome "$@"' > /usr/local/bin/google-chrome; \
    chmod 0755 /usr/local/bin/google-chrome; \
    rm -f "/tmp/${zip}"; \
    missing=$(ldd /opt/chrome-for-testing/chrome | grep 'not found' || true); \
    if [ -n "$missing" ]; then echo "Missing Chrome shared libraries:" >&2; echo "$missing" >&2; exit 1; fi; \
    google-chrome --version
