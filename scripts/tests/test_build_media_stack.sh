#!/usr/bin/env bash

set -euo pipefail

TEST_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
readonly TEST_DIR
REPOSITORY_ROOT="$(CDPATH='' cd -- "${TEST_DIR}/../.." && pwd)"
readonly REPOSITORY_ROOT
readonly BUILD_SCRIPT="${REPOSITORY_ROOT}/scripts/build-media-stack.sh"
readonly MEDIA_WORKER_UNIT="${REPOSITORY_ROOT}/deploy/systemd/carlina-gallery-media-worker.service"
readonly PRIVATE_VIPS_BIN="/opt/carlina-media-stack/prefix/vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-deepzoom-raw-exif-v1-header-v1-render-v1/bin"

CARLINA_MEDIA_STACK_ROOT=/srv/nc-gallery/derivatives/never-consume \
  CARLINA_MEDIA_STACK_SELF_TEST=1 "${BUILD_SCRIPT}"
SCRIPT_LINK_DIR="$(mktemp -d "${TEST_DIR}/.build-media-stack-script-link.XXXXXXXX")"
trap 'rm -rf --one-file-system -- "${SCRIPT_LINK_DIR}"' EXIT
ln -s -- "${BUILD_SCRIPT}" "${SCRIPT_LINK_DIR}/builder"
CARLINA_MEDIA_STACK_SELF_TEST=1 "${SCRIPT_LINK_DIR}/builder"
rm -rf --one-file-system -- "${SCRIPT_LINK_DIR}"
trap - EXIT
(
  umask 077
  CARLINA_MEDIA_STACK_SELF_TEST=1 "${BUILD_SCRIPT}"
)

if CARLINA_MEDIA_STACK_EXEC_ROOT=/tmp/not-carlina-media-stack \
  CARLINA_MEDIA_STACK_SELF_TEST=1 "${BUILD_SCRIPT}" >/dev/null 2>&1; then
  printf '%s\n' 'build script must reject an arbitrary execution root' >&2
  exit 1
fi
if CARLINA_MEDIA_STACK_JOBS=3 CARLINA_MEDIA_STACK_SELF_TEST=1 "${BUILD_SCRIPT}" >/dev/null 2>&1; then
  printf '%s\n' 'build script must reject an arbitrary worker count' >&2
  exit 1
fi
if CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST=1 CARLINA_MEDIA_STACK_SELF_TEST=1 "${BUILD_SCRIPT}" >/dev/null 2>&1; then
  printf '%s\n' 'build script must reserve layout self-test controls for its internal fixture' >&2
  exit 1
fi

# Keep the archive limits visibly fixed and bounded without a live download.
grep --fixed-strings --quiet 'readonly VIPS_MAX_DOWNLOAD_BYTES=67108864' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly JXL_MAX_DOWNLOAD_BYTES=134217728' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly LIBRAW_MAX_DOWNLOAD_BYTES=16777216' "${BUILD_SCRIPT}"
# A protected production runner bounds combined child output. Successful
# downloads and build progress therefore stay quiet, while each tool retains
# its own failure diagnostics (curl --show-error; stdout-only redirection).
grep --fixed-strings --quiet 'curl --silent --show-error --disable --fail --location' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "bash \"\${libraw_source}/configure\" --prefix=\"\${LIBRAW_PREFIX}\" --libdir=\"\${LIBRAW_LIB_DIR}\" --disable-examples --enable-shared --disable-static >/dev/null" "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # Match literal builder source.
grep --fixed-strings --quiet 'cd -- "${libraw_build}" || exit 1' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # Match literal builder source.
grep --fixed-strings --quiet 'bash "${libraw_source}/configure" --prefix="${LIBRAW_PREFIX}" --libdir="${LIBRAW_LIB_DIR}" --disable-examples --enable-shared --disable-static >/dev/null || exit 1' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "make --silent -C \"\${libraw_build}\" -j \"\${BUILD_JOBS}\" >/dev/null" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "make --silent -C \"\${libraw_build}\" DESTDIR=\"\${destdir}\" install >/dev/null" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw configure failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet ") || fail 'libraw configure failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw build failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw install failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw stage move failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw staging incomplete'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw pkg-config rewrite failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw pkg-config selection failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw pkg-config cflags failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw pkg-config libs failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw capability helper build failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw capability helper install failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "|| fail 'libraw capability helper probe failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "meson setup \"\${vips_build}\" \"\${source_dir}\" \"\${meson_options[@]}\" >/dev/null || fail 'vips configure failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "ninja --quiet -C \"\${vips_build}\" -j \"\${BUILD_JOBS}\" || fail 'vips build failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "meson install --no-rebuild -C \"\${vips_build}\" --destdir \"\${destdir}\" >/dev/null || fail 'vips install failed'" "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # Match literal builder source.
grep --fixed-strings --quiet '    --pkg-config-path "${pkgconfig_dir}"' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'for tool in bash curl head sha256sum tar gzip xz dpkg-deb make meson ninja pkg-config gcc g++ chmod chown install mktemp mv rm stat sed find sort awk grep df python3 readelf readlink cp; do' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet -- '-Dtiff=enabled' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet -- '-Dppm=false' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet -- '-Darchive=enabled' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "grep -Eiq 'TIFF load/save'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "grep -Eiq 'tiffload|VipsForeignLoadTiff'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF=1 verify_stage_layout' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'CARLINA_MEDIA_STACK_LAYOUT_BAD_CAPTURE_METADATA=1 verify_stage_layout' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet 'verify_tiff_smoke_probe "${root}" || return 1' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF_SMOKE=1 verify_stage_layout' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'CARLINA_MEDIA_STACK_LAYOUT_BAD_BIGTIFF_SMOKE=1 verify_stage_layout' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly TIFF_SMOKE_PREFIX=".carlina-media-stack.tiff-smoke."' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet 'verify_one_tiff_smoke_fixture "${prefix}" "${probe_directory}" classic' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet 'verify_one_tiff_smoke_fixture "${prefix}" "${probe_directory}" bigtiff' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'unexpected classic TIFF smoke fixture size' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'unexpected BigTIFF smoke fixture size' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists glib-2.0 || fail 'missing required build dependency: glib-2.0'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists gio-2.0 || fail 'missing required build dependency: gio-2.0'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists gobject-2.0 || fail 'missing required build dependency: gobject-2.0'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists expat || fail 'missing required build dependency: expat'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libbrotlienc || fail 'missing required build dependency: libbrotlienc'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libbrotlidec || fail 'missing required build dependency: libbrotlidec'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libhwy || fail 'missing required build dependency: libhwy'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libexif || fail 'missing required build dependency: libexif'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libheif || fail 'missing required build dependency: libheif'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libjpeg || fail 'missing required build dependency: libjpeg'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists lcms2 || fail 'missing required build dependency: lcms2'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libpng || fail 'missing required build dependency: libpng'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libwebp || fail 'missing required build dependency: libwebp'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libwebpmux || fail 'missing required build dependency: libwebpmux'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libwebpdemux || fail 'missing required build dependency: libwebpdemux'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists zlib || fail 'missing required build dependency: zlib'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libtiff-4 || fail 'missing required build dependency: libtiff-4'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --exists libarchive || fail 'missing required build dependency: libarchive'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "pkg-config --cflags libjxl >/dev/null || fail 'libjxl pkg-config cflags failed'" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly DEEP_ZOOM_SMOKE_PREFIX=".carlina-media-stack.deep-zoom-smoke."' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet '"${prefix}/bin/carlina-vips" -l dzsave >/dev/null' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet 'verify_deep_zoom_smoke_probe "${root}" || return 1' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM=1 verify_stage_layout' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM_INFO_DIMENSIONS=1 verify_stage_layout' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet 'write_tiff_smoke_fixture "${source_path}" deepzoom' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'unexpected deep zoom TIFF smoke fixture size' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'tile.get("scaleFactors") != [1, 2]' "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet '((${#tiles[@]} == 5)) || return 1' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "python3 - \"\${info}\" <<'PY' || return 1" "${BUILD_SCRIPT}"
if grep --fixed-strings --quiet -- 'source.pgm' "${BUILD_SCRIPT}" ||
  grep --fixed-strings --quiet -- 'write_deep_zoom_smoke_fixture' "${BUILD_SCRIPT}"; then
  printf '%s\n' 'deep zoom smoke must not depend on the disabled PPM loader' >&2
  exit 1
fi
grep --fixed-strings --quiet -- '--layout iiif3 --tile-size 256 --overlap 0 --suffix '\''.jpg[Q=90]'\''' "${BUILD_SCRIPT}"
if grep --fixed-strings --quiet 'meson setup --quiet' "${BUILD_SCRIPT}"; then
  printf '%s\n' 'build script must not use Meson setup --quiet (unsupported on Ubuntu 24.04)' >&2
  exit 1
fi
# The release-bound Go runner relies only on this closed status protocol. The
# builder accepts no caller-supplied path, environment, or verification suite.
grep --fixed-strings --quiet 'readonly MEDIA_STACK_EXIT_UNCHANGED=10' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly MEDIA_STACK_EXIT_ABSENT=11' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly MEDIA_STACK_EXIT_CONFLICT=12' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly MEDIA_STACK_EXIT_BUILD_CONFLICT=13' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet 'readonly MEDIA_STACK_INTERNAL_PUBLISH_CONFLICT=73' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "exit \"\${MEDIA_STACK_EXIT_BUILD_CONFLICT}\"" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "cleanup_abandoned_stages_in_parent \"\${EXEC_PARENT}\"" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "assert_exact_directory \"\${stage}\" 700" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "rm -rf --one-file-system -- \"\${stage}\"" "${BUILD_SCRIPT}"
grep --fixed-strings --quiet "fsync_path \"\${parent}\"" "${BUILD_SCRIPT}"
# shellcheck disable=SC2016 # The test intentionally matches literal shell source.
grep --fixed-strings --quiet 'if [[ "$#" == 1 && "$1" == "--verify" ]]; then' "${BUILD_SCRIPT}"
grep --fixed-strings --quiet '[[ "$#" == 0 ]] || fail '\''media-stack convergence accepts no arguments'\''' "${BUILD_SCRIPT}"

if grep --extended-regexp --quiet 'CARLINA_MEDIA_STACK_ROOT|STACK_ROOT|/srv/nc-gallery/derivatives' "${BUILD_SCRIPT}"; then
  printf '%s\n' 'build script must not consume derivative/cache paths' >&2
  exit 1
fi

grep --fixed-strings --quiet -- "--vips-command ${PRIVATE_VIPS_BIN}/carlina-vips" "${MEDIA_WORKER_UNIT}"
grep --fixed-strings --quiet -- "--vipsheader-command ${PRIVATE_VIPS_BIN}/carlina-vipsheader" "${MEDIA_WORKER_UNIT}"
printf 'build-media-stack invariants passed\n'
