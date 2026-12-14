ARG BASE_IMAGE=ghcr.io/nsgo-dev/ci-base:main
FROM ${BASE_IMAGE:-ghcr.io/nsgo-dev/ci-base:main}

ARG TEMURIN21_VERSION=21.0.13.1_2
ARG TEMURIN21_TAG=
ARG CMDLINETOOLS_VERSION=17093898

ENV DEBIAN_FRONTEND=noninteractive
ENV JAVA_HOME=/opt/java/temurin-21
ENV ANDROID_HOME=/usr/local/lib/android/sdk
ENV ANDROID_SDK_ROOT=/usr/local/lib/android/sdk
ENV PATH="${JAVA_HOME}/bin:${ANDROID_HOME}/cmdline-tools/latest/bin:${PATH}"

# Install Temurin JDK 21 (pinned to match committed Android runtime classes),
# verified against Adoptium's published .sha256.txt asset.
RUN set -eu; \
    temurin_version="${TEMURIN21_VERSION:-21.0.13.1_2}"; \
    temurin_tag="${TEMURIN21_TAG:-jdk-$(printf '%s' "$temurin_version" | sed 's/_/%2B/')}"; \
    tarball="OpenJDK21U-jdk_x64_linux_hotspot_${temurin_version}.tar.gz"; \
    base_url="https://github.com/adoptium/temurin21-binaries/releases/download/${temurin_tag}"; \
    sha256=$(curl -fsSL --retry 3 "${base_url}/${tarball}.sha256.txt" \
      | awk -v f="$tarball" '($2 == f || $2 == "*" f || NF == 1) { print $1; exit }'); \
    test -n "$sha256"; \
    curl -fsSL --retry 3 "${base_url}/${tarball}" -o "/tmp/${tarball}"; \
    printf '%s  /tmp/%s\n' "$sha256" "$tarball" | sha256sum -c -; \
    mkdir -p /opt/java/temurin-21; \
    tar -C /opt/java/temurin-21 --strip-components=1 -xzf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"

# Install pinned Android SDK command-line tools, platform 36, and build-tools 36.0.0,
# verifying commandlinetools against repository2-3.xml's published checksum.
RUN set -eu; \
    cmdlinetools_version="${CMDLINETOOLS_VERSION:-17093898}"; \
    zip="commandlinetools-linux-${cmdlinetools_version}_latest.zip"; \
    checksum=$(curl -fsSL --retry 3 'https://dl.google.com/android/repository/repository2-3.xml' \
      | awk -v url="$zip" '
          /<archive[ >]/ { in_arch=1; sum=""; matched=0 }
          in_arch && /<complete[ >]/ { sum=""; matched=0 }
          in_arch && /<patch[ >]/ { sum=""; matched=0 }
          in_arch && /<checksum[ >]/ {
            line=$0
            sub(/.*<checksum[^>]*>/, "", line)
            sub(/<\/checksum>.*/, "", line)
            gsub(/^[[:space:]]+|[[:space:]]+$/, "", line)
            sum=line
          }
          in_arch && (index($0, ">" url "<") || index($0, "/" url "<")) { matched=1 }
          in_arch && matched && sum != "" { print sum; exit }
          /<\/archive>/ { in_arch=0; sum=""; matched=0 }
        '); \
    test -n "$checksum"; \
    mkdir -p "${ANDROID_HOME}/cmdline-tools"; \
    curl -fsSL --retry 3 "https://dl.google.com/android/repository/${zip}" -o /tmp/cmdline-tools.zip; \
    if [ "${#checksum}" -eq 64 ]; then \
      printf '%s  /tmp/cmdline-tools.zip\n' "$checksum" | sha256sum -c -; \
    elif [ "${#checksum}" -eq 40 ]; then \
      printf '%s  /tmp/cmdline-tools.zip\n' "$checksum" | sha1sum -c -; \
    else \
      echo "Unexpected checksum length for ${zip}: ${#checksum}" >&2; \
      exit 1; \
    fi; \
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
