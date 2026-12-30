# syntax=docker/dockerfile:1

# The whole application in one image: the server with its workers, the web
# interface, and the programs that read photos and render previews.

ARG DEBIAN=trixie

# Debian's own versions of these three libraries are older and read fewer
# camera formats, so they are built here.
FROM debian:${DEBIAN}-slim AS image-library-tools
RUN apt-get update && apt-get install --no-install-recommends --yes \
      build-essential ca-certificates cmake meson ninja-build pkg-config xz-utils \
      libarchive-dev libbrotli-dev libexif-dev libexpat1-dev libglib2.0-dev \
      libheif-dev libhwy-dev libjpeg62-turbo-dev liblcms2-dev libpng-dev \
      libtiff-dev libwebp-dev zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src

FROM image-library-tools AS libjxl
ARG LIBJXL=0.13.0
ADD --checksum=sha256:24d18c9af2d1f5a17730b3f8d3f70a5c16e5ac303f5d9d5fe9dc00cf7ca82af2 \
  https://github.com/libjxl/libjxl/archive/refs/tags/v${LIBJXL}.tar.gz libjxl.tar.gz
RUN tar --extract --no-same-owner --strip-components=1 --file libjxl.tar.gz \
    && cmake -S . -B build -G Ninja \
      -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX=/usr/local -DCMAKE_INSTALL_LIBDIR=lib \
      -DBUILD_TESTING=OFF \
      -DJPEGXL_ENABLE_BENCHMARK=OFF -DJPEGXL_ENABLE_DOXYGEN=OFF -DJPEGXL_ENABLE_EXAMPLES=OFF \
      -DJPEGXL_ENABLE_JNI=OFF -DJPEGXL_ENABLE_MANPAGES=OFF \
      -DJPEGXL_ENABLE_OPENEXR=OFF -DJPEGXL_ENABLE_SJPEG=OFF -DJPEGXL_ENABLE_SKCMS=OFF \
      -DJPEGXL_ENABLE_TOOLS=OFF \
      -DJPEGXL_FORCE_SYSTEM_BROTLI=ON -DJPEGXL_FORCE_SYSTEM_HWY=ON -DJPEGXL_FORCE_SYSTEM_LCMS2=ON \
    && ninja -C build \
    && DESTDIR=/out ninja -C build install \
    && install -D --mode=0644 --target-directory=/out/usr/local/share/licences/libjxl LICENSE PATENTS

# Writes the previews that are JPEG. It has no releases. Its sources expect a copy of
# libjpeg-turbo, of which this library needs only the headers: those of Debian.
FROM image-library-tools AS jpegli
ARG JPEGLI=c7d342c25d3587ac0110c915989ad94f414b6c8d
ADD --checksum=sha256:ba9ffab3d55b75c853c385b01ec1b1537845263267ca3094f3ecc8e86c5d0c32 \
  https://github.com/google/jpegli/archive/${JPEGLI}.tar.gz jpegli.tar.gz
RUN tar --extract --no-same-owner --strip-components=1 --file jpegli.tar.gz \
    && cp /usr/include/jpeglib.h /usr/include/jmorecfg.h third_party/libjpeg-turbo/ \
    && cp /usr/include/*/jconfig.h third_party/libjpeg-turbo/jconfig.h.in \
    && cmake -S . -B build -G Ninja \
      -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DBUILD_TESTING=OFF \
      -DJPEGLI_ENABLE_BENCHMARK=OFF -DJPEGLI_ENABLE_DOXYGEN=OFF -DJPEGLI_ENABLE_JNI=OFF \
      -DJPEGLI_ENABLE_JPEGLI_LIBJPEG=OFF -DJPEGLI_ENABLE_MANPAGES=OFF -DJPEGLI_ENABLE_OPENEXR=OFF \
      -DJPEGLI_ENABLE_SJPEG=OFF -DJPEGLI_ENABLE_SKCMS=OFF -DJPEGLI_ENABLE_TOOLS=OFF \
      -DJPEGLI_FORCE_SYSTEM_HWY=ON -DJPEGLI_FORCE_SYSTEM_LCMS2=ON \
    && ninja -C build jpegli-static \
    && install -D --mode=0644 --target-directory=/out/usr/local/lib build/lib/libjpegli-static.a \
    && install -D --mode=0644 --target-directory=/out/usr/local/include/lib/jpegli lib/jpegli/common.h lib/jpegli/encode.h lib/jpegli/types.h \
    && install -D --mode=0644 --target-directory=/out/usr/local/include/lib/base lib/base/include_jpeglib.h \
    && install -D --mode=0644 --target-directory=/out/usr/local/share/licences/jpegli LICENSE PATENTS

FROM image-library-tools AS libraw
ARG LIBRAW=0.22.3
ADD --checksum=sha256:789f3c33466210a1a0907f747a97c715d21bbf4af712f257fcbbd90111b227e4 \
  https://www.libraw.org/data/LibRaw-${LIBRAW}.tar.gz libraw.tar.gz
RUN tar --extract --no-same-owner --strip-components=1 --file libraw.tar.gz \
    && ./configure --prefix=/usr/local --disable-examples --disable-static \
    && make -j "$(nproc)" \
    && make DESTDIR=/out install \
    && install -D --mode=0644 --target-directory=/out/usr/local/share/licences/libraw COPYRIGHT LICENSE.CDDL LICENSE.LGPL

FROM image-library-tools AS libvips
ARG LIBVIPS=8.18.8
COPY --from=libjxl /out/usr/local/ /usr/local/
COPY --from=libraw /out/usr/local/ /usr/local/
ADD --checksum=sha256:7871fc98498d90879d866b7de46cb52209dc859de7662dd6f596e7b0ff95014b \
  https://github.com/libvips/libvips/releases/download/v${LIBVIPS}/vips-${LIBVIPS}.tar.xz libvips.tar.xz
COPY scripts/libvips-raw-light.patch ./
# Only the formats and features that the gallery uses.
RUN tar --extract --no-same-owner --strip-components=1 --file libvips.tar.xz \
    && patch --strip=1 --fuzz=0 --input libvips-raw-light.patch \
    && ldconfig \
    && meson setup build --prefix /usr/local --libdir lib --buildtype release \
      -Dauto_features=disabled -Dcplusplus=false -Ddeprecated=false -Dexamples=false \
      -Danalyze=false -Dnsgif=false -Dppm=false -Dradiance=false \
      -Darchive=enabled -Dexif=enabled -Dheif=enabled -Dhighway=enabled -Djpeg=enabled \
      -Djpeg-xl=enabled -Dlcms=enabled -Dpng=enabled -Draw=enabled -Dtiff=enabled \
      -Dwebp=enabled -Dzlib=enabled \
    && ninja -C build \
    && meson install -C build --no-rebuild \
    && ldconfig
COPY --from=jpegli /out/usr/local/ /usr/local/
COPY scripts/confine.c scripts/vipsheader-fields.c scripts/pictures.c scripts/jpegli.cpp scripts/libraw-capabilities.cpp ./helpers/
COPY scripts/tests/libraw_capture_test.cpp ./helpers/tests/
# A function of jpegli with a name of libjpeg would take the place of the one that
# libvips reads photos with.
RUN gcc -std=gnu11 -O2 -static -Wall -Wextra -Werror helpers/confine.c -o /usr/local/bin/carlina-confine \
    && gcc -std=c11 -O2 -Wall -Wextra -Werror -pedantic helpers/vipsheader-fields.c \
      -o /usr/local/bin/carlina-vipsheader-fields $(pkg-config --cflags --libs vips) \
    && gcc -std=c11 -O2 -Wall -Wextra -Werror -pedantic -c helpers/pictures.c -o pictures.o $(pkg-config --cflags vips) \
    && g++ -std=c++17 -O2 -Wall -Wextra -Werror -pedantic helpers/jpegli.cpp pictures.o \
      -o /usr/local/bin/carlina-pictures $(pkg-config --cflags vips) -ljpegli-static $(pkg-config --libs vips libhwy) \
    && ! nm --defined-only /usr/local/bin/carlina-pictures | grep ' jpeg_' \
    && g++ -std=c++17 -O2 -Wall -Wextra -Werror -pedantic helpers/libraw-capabilities.cpp \
      -o /usr/local/bin/carlina-libraw-capabilities $(pkg-config --cflags --libs libraw_r lcms2) \
    && g++ -std=c++17 -O2 -Wall -Wextra -Werror helpers/tests/libraw_capture_test.cpp \
      -o libraw-capture-test $(pkg-config --cflags --libs libraw_r lcms2) \
    && ./libraw-capture-test \
    && mkdir -p /out/lib /out/bin /out/share \
    && install -D --mode=0644 --target-directory=/usr/local/share/licences/libvips LICENSE \
    && cp --recursive /usr/local/share/licences /out/share/ \
    && cp --no-dereference /usr/local/lib/lib*.so.* /out/lib/ \
    && cp /usr/local/bin/vips /usr/local/bin/vipsheader /usr/local/bin/carlina-* /out/bin/ \
    && strip --strip-unneeded /out/lib/*.so.* /out/bin/*

# Finds the faces in photos with YuNet and tells them apart with SFace, two models
# from the collection of OpenCV. The model for search by meaning is so large that the
# gallery fetches it when somebody wants it.
# Microsoft's current builds of ONNX Runtime send reports to Microsoft unless they
# are told not to. That of Debian has no code for a network.
FROM debian:${DEBIAN}-slim AS models
RUN apt-get update && apt-get install --no-install-recommends --yes gcc libc6-dev libonnxruntime-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
ARG OPENCV_ZOO=26cc381e4d2594bb9f47a26eb8fd96c94a13660d
ADD --checksum=sha256:ebafce4e3c118d6554634be5c27ab333b4c047a9a8c3faf1d7cf93101c22f0f0 \
  https://media.githubusercontent.com/media/opencv/opencv_zoo/${OPENCV_ZOO}/models/face_detection_yunet/face_detection_yunet_2026may.onnx yunet.onnx
ADD --checksum=sha256:c83b8120c50ccbd4c4f96edf53141bdd566ebb8f8e9227e415326aa1b1aba958 \
  https://raw.githubusercontent.com/opencv/opencv_zoo/${OPENCV_ZOO}/models/face_detection_yunet/LICENSE yunet-licence
ADD --checksum=sha256:0ba9fbfa01b5270c96627c4ef784da859931e02f04419c829e83484087c34e79 \
  https://media.githubusercontent.com/media/opencv/opencv_zoo/${OPENCV_ZOO}/models/face_recognition_sface/face_recognition_sface_2021dec.onnx sface.onnx
ADD --checksum=sha256:cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 \
  https://raw.githubusercontent.com/opencv/opencv_zoo/${OPENCV_ZOO}/models/face_recognition_sface/LICENSE sface-licence
COPY scripts/onnx.h scripts/faces.c scripts/search.c ./
RUN for name in faces search; do \
      gcc -std=c11 -O2 -Wall -Wextra -Werror -pedantic "${name}.c" -o "carlina-${name}" \
        -I/usr/include/onnxruntime -lonnxruntime -lm || exit 1; \
    done \
    && install -D --strip --target-directory=/out/bin carlina-faces carlina-search \
    && install -D --mode=0644 --target-directory=/out/share/carlina-gallery yunet.onnx sface.onnx \
    && install -D --mode=0644 yunet-licence /out/share/licences/yunet/LICENSE \
    && install -D --mode=0644 sface-licence /out/share/licences/sface/LICENSE \
    && install -D --mode=0644 /usr/share/doc/libonnxruntime1.21/copyright /out/share/licences/onnxruntime/LICENSE

FROM --platform=$BUILDPLATFORM node:24.24.0-${DEBIAN}-slim AS web
ARG REVISION=development
WORKDIR /src/web
COPY web/package.json web/package-lock.json web/.npmrc ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web/ ./
RUN CARLINA_RELEASE_REVISION="${REVISION}" npm run build

FROM --platform=$BUILDPLATFORM golang:1.26.12-${DEBIAN} AS server
ARG TARGETOS TARGETARCH
ARG VERSION=dev REVISION=none BUILD_TIME=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY db/ db/
COPY internal/ internal/
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${REVISION} -X main.buildTime=${BUILD_TIME}" \
      -o /out/galleryd ./cmd/galleryd
# The licences of the modules ask for their text to come along with the program.
# The packages of Debian bring their own, and those of the web interface are in
# its licences.md.
RUN install -D --mode=0644 "$(go env GOROOT)/LICENSE" /out/licences/go/LICENSE \
    && install -D --mode=0644 internal/placenames/NOTICE /out/licences/geonames/NOTICE \
    && install -D --mode=0644 internal/searchmodel/NOTICE /out/licences/siglip2/NOTICE \
    && install -D --mode=0644 /usr/share/common-licenses/Apache-2.0 /out/licences/siglip2/LICENSE \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} go list -deps \
      -f '{{with .Module}}{{if .Version}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/galleryd > /tmp/modules \
    && sort --unique /tmp/modules | while read -r module folder; do \
        mkdir -p "/out/licences/${module}"; \
        find "${folder}" -maxdepth 1 -type f -regextype posix-extended -iregex '.*/(licen[cs]e|copying|notice)[^/]*' \
          -exec cp --target-directory="/out/licences/${module}" {} +; \
        [ -n "$(ls "/out/licences/${module}")" ] || { echo "no licence found for ${module}"; exit 1; }; \
      done

FROM debian:${DEBIAN}-slim AS runtime
RUN apt-get update && apt-get install --no-install-recommends --yes \
      ca-certificates icc-profiles-free \
      libarchive13t64 libbrotli1 libexif12 libexpat1 libglib2.0-0t64 libgomp1 \
      libheif1 libheif-plugin-aomenc libheif-plugin-dav1d libheif-plugin-libde265 \
      libhwy1t64 libjpeg62-turbo liblcms2-2 libonnxruntime1.21 libpng16-16t64 libtiff6 \
      libwebp7 libwebpdemux2 libwebpmux3 rsync zlib1g \
    && rm -rf /var/lib/apt/lists/*
COPY --from=libvips /out/ /usr/local/
COPY --from=models /out/ /usr/local/
RUN ldconfig \
    && vips --vips-version \
    && carlina-libraw-capabilities > /dev/null \
    && carlina-vipsheader-fields --inspection-contract > /dev/null \
    && carlina-faces find /usr/local/share/carlina-gallery/yunet.onnx 0.6 < /dev/null 2> /dev/null \
    && carlina-faces describe sface /usr/local/share/carlina-gallery/sface.onnx < /dev/null 2> /dev/null \
    && carlina-search 2>&1 | grep --quiet usage \
    && useradd --uid 1000 --user-group --no-create-home --home-dir /data gallery \
    && install --directory --owner=gallery --group=gallery --mode=0750 /data

FROM runtime
COPY --from=web /src/web/build /usr/local/share/carlina-gallery/web
COPY --from=server /out/galleryd /usr/local/bin/galleryd
COPY --from=server /out/licences/ /usr/local/share/licences/
COPY LICENSE /usr/local/share/licences/carlina-gallery/LICENSE
USER gallery
VOLUME /data
EXPOSE 8088
ENV CARLINA_ENVIRONMENT=production \
    CARLINA_HTTP_ADDRESS=0.0.0.0:8088 \
    CARLINA_WEB_DIRECTORY=/usr/local/share/carlina-gallery/web \
    CARLINA_DATABASE_URL="postgresql:///gallery?host=/run/postgresql&user=gallery" \
    CARLINA_CREDENTIAL_KEY_FILE=/data/credential.key \
    CARLINA_PREVIEW_DIRECTORY=/data/previews \
    CARLINA_MODEL_DIRECTORY=/data/models \
    CARLINA_MANAGED_ORIGINAL_DIRECTORY=/data/originals \
    CARLINA_BROWSER_UPLOAD_SPOOL_DIRECTORY=/data/uploads \
    CARLINA_PHOTO_DIRECTORY=/photos
HEALTHCHECK --interval=30s --timeout=5s --start-period=5m --start-interval=2s CMD ["galleryd", "health"]
LABEL org.opencontainers.image.source=https://github.com/lukaszliniewicz/carlina-gallery \
    org.opencontainers.image.description="A photo manager for your own server" \
    org.opencontainers.image.licenses=MIT
ENTRYPOINT ["galleryd"]
CMD ["start"]
