ARG BASE_IMAGE=ghcr.io/nsgo-dev/ci-base:main
FROM ${BASE_IMAGE}

ARG TEMURIN21_VERSION=21.0.13.1_2
ARG TEMURIN21_TAG=jdk-21.0.13.1%2B2
ARG TEMURIN21_SHA256=bb8a93f9ae6e7a693b2b721e85dbeff26ae1a77447985a8d7afcdd9c7cf6222e

ENV DEBIAN_FRONTEND=noninteractive
ENV JAVA_HOME=/opt/java/temurin-21
ENV ANDROID_HOME=/usr/local/lib/android/sdk
ENV ANDROID_SDK_ROOT=/usr/local/lib/android/sdk
ENV PATH="${JAVA_HOME}/bin:${ANDROID_HOME}/cmdline-tools/latest/bin:${PATH}"

# Install Temurin JDK 21 (pinned to match committed Android runtime classes).
RUN set -eu; \
    tarball="OpenJDK21U-jdk_x64_linux_hotspot_${TEMURIN21_VERSION}.tar.gz"; \
    curl -fsSL --retry 3 "https://github.com/adoptium/temurin21-binaries/releases/download/${TEMURIN21_TAG}/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "${TEMURIN21_SHA256}" "$tarball" | sha256sum -c -; \
    mkdir -p /opt/java/temurin-21; \
    tar -C /opt/java/temurin-21 --strip-components=1 -xzf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

# Install Android SDK command-line tools, platform 36, and build-tools 36.0.0.
RUN set -eu; \
    mkdir -p "${ANDROID_HOME}/cmdline-tools"; \
    curl -fsSL --retry 3 "https://dl.google.com/android/repository/commandlinetools-linux_latest.zip" -o /tmp/cmdline-tools.zip; \
    unzip -q /tmp/cmdline-tools.zip -d /tmp/cmdline-unpack; \
    mv /tmp/cmdline-unpack/cmdline-tools "${ANDROID_HOME}/cmdline-tools/latest"; \
    rm -rf /tmp/cmdline-tools.zip /tmp/cmdline-unpack; \
    (yes || true) | "${ANDROID_HOME}/cmdline-tools/latest/bin/sdkmanager" --sdk_root="${ANDROID_HOME}" --licenses >/dev/null; \
    (yes || true) | "${ANDROID_HOME}/cmdline-tools/latest/bin/sdkmanager" --sdk_root="${ANDROID_HOME}" --install "platforms;android-36" "build-tools;36.0.0"; \
    test -f "${ANDROID_HOME}/platforms/android-36/android.jar"; \
    test -x "${ANDROID_HOME}/build-tools/36.0.0/d8"; \
    test -x "${ANDROID_HOME}/build-tools/36.0.0/dexdump"; \
    java -version; \
    javac -version
