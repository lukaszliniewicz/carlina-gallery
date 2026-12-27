FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
    && apt-get install --no-install-recommends --yes \
        bash \
        binutils \
        ca-certificates \
        coreutils \
        curl \
        dpkg-dev \
        file \
        findutils \
        g++ \
        gcc \
        grep \
        gzip \
        libarchive-dev \
        libbrotli-dev \
        libexif-dev \
        libexpat1-dev \
        libglib2.0-dev \
        libheif-dev \
        libhwy-dev \
        libjpeg-dev \
        liblcms2-dev \
        libpng-dev \
        libtiff-dev \
        libwebp-dev \
        make \
        mawk \
        meson \
        ninja-build \
        pkg-config \
        python3 \
        sed \
        tar \
        xz-utils \
        zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*

RUN install --directory --owner=root --group=root --mode=0755 /opt/carlina-dev-builder
COPY --chown=root:root scripts/build-media-stack.sh /opt/carlina-dev-builder/build-media-stack.sh
COPY --chown=root:root scripts/carlina-vips /opt/carlina-dev-builder/carlina-vips
COPY --chown=root:root scripts/carlina-vipsheader /opt/carlina-dev-builder/carlina-vipsheader
COPY --chown=root:root --chmod=0644 scripts/vipsheader-fields.c /opt/carlina-dev-builder/vipsheader-fields.c
COPY --chown=root:root --chmod=0644 scripts/libraw-capabilities.cpp /opt/carlina-dev-builder/libraw-capabilities.cpp

RUN chmod 0755 /opt/carlina-dev-builder/build-media-stack.sh \
    /opt/carlina-dev-builder/carlina-vips \
    /opt/carlina-dev-builder/carlina-vipsheader \
    && /opt/carlina-dev-builder/build-media-stack.sh

# Runtime-only packages kept after the pinned native build to preserve its cache.
RUN apt-get update \
    && apt-get install --no-install-recommends --yes \
        icc-profiles-free \
        libheif-plugin-aomenc \
    && rm -rf /var/lib/apt/lists/*
