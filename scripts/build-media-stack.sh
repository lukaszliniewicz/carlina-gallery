#!/bin/bash

# Build the one pinned, private native media stack. This script intentionally
# owns exactly one executable root; it is not a general package builder.
set -euo pipefail

# A direct operator invocation is still deterministic: do not inherit a
# developer PATH, language/build flags, or proxy configuration into downloads
# and compiler resolution. The protected Go wrapper will eventually invoke this
# through a signed release payload; until then it deliberately remains disabled.
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
export LC_ALL=C
export LANG=C
unset http_proxy https_proxy ftp_proxy all_proxy no_proxy HTTP_PROXY HTTPS_PROXY FTP_PROXY ALL_PROXY NO_PROXY \
  CC CXX CFLAGS CXXFLAGS CPPFLAGS LDFLAGS MAKEFLAGS MESON_ARGS NINJAFLAGS PKG_CONFIG_PATH LD_LIBRARY_PATH
readonly PATH LC_ALL LANG
# Build outputs must remain traversable by the fixed service identity even if
# the caller started the script with a restrictive umask. Payload hardening
# below then makes every staged mode explicit before qualification.
umask 022

readonly VIPS_VERSION="8.18.5"
readonly VIPS_SHA256="8c4e6332d818249ed05ce98e36e6ed8a08e3249ac70f69680842ab2e5fee8510"
readonly JXL_VERSION="0.12.0"
readonly JXL_SHA256="01a20d64069b6e760e1ecacfe39bbb7dba5057c71ef5c17c98fee35b37436df9"
readonly LIBRAW_VERSION="0.22.2"
readonly LIBRAW_SHA256="de86b035655accff8d4010f1a221fdf50d353cb7b1422ba26f14a0db92612cfa"
# TIFF/Deep Zoom and exact-tag RAW capture metadata are qualified features.
# Bind their contract to the immutable identity; older helpers are not equivalent.
readonly STACK_IDENTITY="vips-${VIPS_VERSION}-jxl-${JXL_VERSION}-libraw-${LIBRAW_VERSION}-tiff-deepzoom-raw-exif-v1-header-v1-render-v1"
readonly STACK_MANIFEST_VERSION=1
readonly STACK_MANIFEST_NAME="stack-manifest.json"
readonly STAGE_PREFIX=".carlina-media-stack.stage."
# Runtime qualification deliberately keeps its temporary TIFF images beside,
# never inside, an immutable staged/final stack root. A failed or interrupted
# probe therefore cannot turn an otherwise exact root into a false conflict.
readonly TIFF_SMOKE_PREFIX=".carlina-media-stack.tiff-smoke."
# Runtime qualification also proves the archive-backed dzsave path with a
# deterministic IIIF Image API 3 fixture. It uses a separate private scratch
# directory beside, never inside, the immutable staged/final stack root.
readonly DEEP_ZOOM_SMOKE_PREFIX=".carlina-media-stack.deep-zoom-smoke."
readonly MINIMUM_FREE_BYTES=1610612736
readonly BUILD_JOBS=2
readonly VIPS_MAX_DOWNLOAD_BYTES=67108864
readonly JXL_MAX_DOWNLOAD_BYTES=134217728
readonly LIBRAW_MAX_DOWNLOAD_BYTES=16777216
readonly MEDIA_STACK_EXIT_CREATED=0
readonly MEDIA_STACK_EXIT_UNCHANGED=10
readonly MEDIA_STACK_EXIT_ABSENT=11
readonly MEDIA_STACK_EXIT_CONFLICT=12
# A normal build reports this separately from a generic build/durability
# failure when an already-final root conflicts or another publisher wins the
# no-replace rename. The Go boundary always follows it with --verify.
readonly MEDIA_STACK_EXIT_BUILD_CONFLICT=13
readonly MEDIA_STACK_INTERNAL_PUBLISH_CONFLICT=73

readonly VIPS_ARCHIVE="vips-${VIPS_VERSION}.tar.xz"
readonly JXL_ARCHIVE="jxl-debs-amd64-ubuntu-24.04.tar"
readonly LIBRAW_ARCHIVE="LibRaw-${LIBRAW_VERSION}.tar.gz"
readonly VIPS_URL="https://github.com/libvips/libvips/releases/download/v${VIPS_VERSION}/${VIPS_ARCHIVE}"
readonly JXL_URL="https://github.com/libjxl/libjxl/releases/download/v${JXL_VERSION}/${JXL_ARCHIVE}"
readonly LIBRAW_URL="https://www.libraw.org/data/${LIBRAW_ARCHIVE}"

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

SCRIPT_INVOCATION_PATH="$(CDPATH='' cd -P -- "$(dirname -- "$0")" && pwd)/$(basename -- "$0")"
SCRIPT_PATH="$(readlink -f -- "${SCRIPT_INVOCATION_PATH}")" || fail 'could not resolve media-stack builder path'
[[ -f "${SCRIPT_PATH}" && ! -L "${SCRIPT_PATH}" ]] || fail 'media-stack builder path is not a regular resolved file'
SCRIPT_DIR="$(dirname -- "${SCRIPT_PATH}")"
readonly SCRIPT_INVOCATION_PATH SCRIPT_PATH
readonly SCRIPT_DIR
SCRIPT_SOURCE_SUDO_UID=""
SCRIPT_SOURCE_SUDO_GID=""
readonly FIXED_EXEC_ROOT="/opt/carlina-media-stack"
# The future privileged runner supplies this fixed value in a clean
# environment. A direct invocation may omit it, but can never redirect a
# root-held build into an arbitrary directory or alter the fixed worker count.
if [[ -n "${CARLINA_MEDIA_STACK_EXEC_ROOT+x}" && "${CARLINA_MEDIA_STACK_EXEC_ROOT}" != "${FIXED_EXEC_ROOT}" ]]; then
  fail 'media-stack root differs from the supported fixed root'
fi
if [[ -n "${CARLINA_MEDIA_STACK_JOBS+x}" && "${CARLINA_MEDIA_STACK_JOBS}" != "2" ]]; then
  fail 'media-stack job count differs from the supported fixed value'
fi
# These controls are created only inside the offline layout self-test below.
# Accepting either from a caller could turn a production build into a
# non-root-owned test fixture or change its durability behavior.
if [[ -n "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST+x}" || -n "${CARLINA_MEDIA_STACK_DURABILITY_TRACE_FILE+x}" || -n "${CARLINA_MEDIA_STACK_DURABILITY_FAULT_PATH+x}" ]]; then
  fail 'media-stack layout self-test controls are internal only'
fi
readonly EXEC_ROOT="${FIXED_EXEC_ROOT}"
EXEC_PARENT="$(dirname -- "${EXEC_ROOT}")"
readonly EXEC_PARENT
EXEC_NAME="$(basename -- "${EXEC_ROOT}")"
readonly EXEC_NAME
readonly PREFIX_DIR="${EXEC_ROOT}/prefix"
readonly JXL_ROOT="${PREFIX_DIR}/libjxl-${JXL_VERSION}"
readonly JXL_LIB_DIR="${JXL_ROOT}/usr/lib/x86_64-linux-gnu"
readonly LIBRAW_PREFIX="${PREFIX_DIR}/libraw-${LIBRAW_VERSION}"
readonly LIBRAW_LIB_DIR="${LIBRAW_PREFIX}/lib/x86_64-linux-gnu"
readonly VIPS_PREFIX="${PREFIX_DIR}/${STACK_IDENTITY}"
readonly VIPS_LIB_DIR="${VIPS_PREFIX}/lib/x86_64-linux-gnu"
readonly LIBRAW_HELPER_SOURCE="${SCRIPT_DIR}/libraw-capabilities.cpp"
readonly VIPSHEADER_FIELDS_SOURCE="${SCRIPT_DIR}/vipsheader-fields.c"

STAGE_DIR=""

is_canonical_absolute_path() {
  local path="$1"
  [[ "${path}" == /* && "${path}" != "/" && "${path}" != *'//'* && "${path}" != */./* && "${path}" != */../* &&
    "${path}" != */. && "${path}" != */.. ]]
}

directory_is_secure_for_invoker() {
  local directory="$1"
  local owner mode

  [[ ! -L "${directory}" && -d "${directory}" ]] || return 1
  owner="$(stat --format='%u' -- "${directory}")"
  mode=$((8#$(stat --format='%a' -- "${directory}")))
  [[ "${owner}" == "0" || "${owner}" == "${EUID}" ]] && (( (mode & 0022) == 0 ))
}

path_chain_is_secure_for_invoker() {
  local requested_path="$1"
  local relative current component
  local -a components

  is_canonical_absolute_path "${requested_path}" || return 1
  directory_is_secure_for_invoker / || return 1
  relative="${requested_path#/}"
  current="/"
  IFS='/' read -r -a components <<<"${relative}"
  for component in "${components[@]}"; do
    [[ -n "${component}" ]] || continue
    if [[ "${current}" == "/" ]]; then
      current="/${component}"
    else
      current="${current}/${component}"
    fi
    directory_is_secure_for_invoker "${current}" || return 1
  done
}

is_decimal_uid() {
  [[ "$1" =~ ^[0-9]+$ ]]
}

is_nonzero_decimal_uid() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]]
}

script_source_metadata_is_trusted() {
  local owner_uid="$1"
  local owner_gid="$2"
  local mode="$3"
  local effective_uid="$4"
  local sudo_uid="$5"
  local sudo_gid="$6"
  local mode_value

  is_decimal_uid "${owner_uid}" && is_decimal_uid "${owner_gid}" && is_decimal_uid "${effective_uid}" && [[ "${mode}" =~ ^[0-7]{3,4}$ ]] || return 1
  mode_value=$((8#${mode}))
  (( (mode_value & 0022) == 0 )) || return 1
  if [[ "${effective_uid}" == "0" && ( -n "${sudo_uid}" || -n "${sudo_gid}" ) ]]; then
    is_nonzero_decimal_uid "${sudo_uid}" && is_decimal_uid "${sudo_gid}" || return 1
  fi
  [[ "${owner_uid}" == "0" || "${owner_uid}" == "${effective_uid}" ]] && return 0
  [[ "${effective_uid}" == "0" && "${owner_uid}" == "${sudo_uid}" && "${owner_gid}" == "${sudo_gid}" ]]
}

script_source_directory_is_trusted() {
  local directory="$1"
  local owner_uid owner_gid mode

  [[ -d "${directory}" && ! -L "${directory}" ]] || return 1
  IFS=: read -r owner_uid owner_gid mode <<<"$(stat --format='%u:%g:%a' -- "${directory}")"
  script_source_metadata_is_trusted "${owner_uid}" "${owner_gid}" "${mode}" "${EUID}" "${SCRIPT_SOURCE_SUDO_UID}" "${SCRIPT_SOURCE_SUDO_GID}"
}

script_source_file_is_trusted() {
  local file="$1"
  local owner_uid owner_gid mode

  [[ -f "${file}" && ! -L "${file}" ]] || return 1
  IFS=: read -r owner_uid owner_gid mode <<<"$(stat --format='%u:%g:%a' -- "${file}")"
  script_source_metadata_is_trusted "${owner_uid}" "${owner_gid}" "${mode}" "${EUID}" "${SCRIPT_SOURCE_SUDO_UID}" "${SCRIPT_SOURCE_SUDO_GID}"
}

script_source_path_chain_is_trusted() {
  local requested_path="$1"
  local relative current component
  local -a components

  is_canonical_absolute_path "${requested_path}" || return 1
  script_source_directory_is_trusted / || return 1
  relative="${requested_path#/}"
  current="/"
  IFS='/' read -r -a components <<<"${relative}"
  for component in "${components[@]}"; do
    [[ -n "${component}" ]] || continue
    if [[ "${current}" == "/" ]]; then
      current="/${component}"
    else
      current="${current}/${component}"
    fi
    script_source_directory_is_trusted "${current}" || return 1
  done
}

configure_script_source_trust() {
  if [[ "${EUID}" != "0" ]]; then
    return 0
  fi
  if [[ -z "${SUDO_UID+x}" && -z "${SUDO_GID+x}" ]]; then
    return 0
  fi
  [[ -n "${SUDO_UID+x}" && -n "${SUDO_GID+x}" ]] || fail 'sudo source provenance is incomplete'
  if ! is_nonzero_decimal_uid "${SUDO_UID}" || ! is_decimal_uid "${SUDO_GID}"; then
    fail 'sudo source provenance is malformed'
  fi
  SCRIPT_SOURCE_SUDO_UID="${SUDO_UID}"
  SCRIPT_SOURCE_SUDO_GID="${SUDO_GID}"
}

configure_script_source_trust

validate_script_sources() {
  local source

  script_source_path_chain_is_trusted "${SCRIPT_DIR}" || fail 'media-stack builder directory is unsafe'
  for source in "${SCRIPT_PATH}" "${SCRIPT_DIR}/carlina-vips" "${SCRIPT_DIR}/carlina-vipsheader" "${LIBRAW_HELPER_SOURCE}" "${VIPSHEADER_FIELDS_SOURCE}"; do
    script_source_file_is_trusted "${source}" || fail 'media-stack builder source is unsafe'
  done
}

validate_script_sources

prepare_secure_directory() {
  local directory="$1"
  local description="$2"
  local parent

  is_canonical_absolute_path "${directory}" || fail "${description} must be a canonical absolute path"
  if [[ -L "${directory}" || ( -e "${directory}" && ! -d "${directory}" ) ]]; then
    fail "${description} conflicts with an unsafe filesystem object"
  fi
  if [[ ! -e "${directory}" ]]; then
    parent="$(dirname -- "${directory}")"
    path_chain_is_secure_for_invoker "${parent}" || fail "${description} parent is unsafe"
    install -d --mode 0755 -- "${directory}"
  fi
  path_chain_is_secure_for_invoker "${directory}" || fail "${description} is unsafe"
}

tree_owner_uid() {
  if [[ "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST:-0}" == "1" ]]; then
    printf '%s\n' "${EUID}"
  else
    printf '0\n'
  fi
}

tree_owner_gid() {
  if [[ "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST:-0}" == "1" ]]; then
    printf '%s\n' "$(id -g)"
  else
    printf '0\n'
  fi
}

assert_exact_directory() {
  local directory="$1"
  local mode="$2"
  local expected_uid expected_gid

  expected_uid="$(tree_owner_uid)" || return 1
  expected_gid="$(tree_owner_gid)" || return 1
  [[ -d "${directory}" && ! -L "${directory}" ]] || return 1
  [[ "$(stat --format='%u:%g:%a' -- "${directory}")" == "${expected_uid}:${expected_gid}:${mode}" ]] || return 1
  return 0
}

tree_has_unsafe_entry() {
  local root="$1"
  local owner_uid owner_gid matching

  owner_uid="$(tree_owner_uid)" || return 0
  owner_gid="$(tree_owner_gid)" || return 0
  tree_has_nonregular_entry "${root}" && return 0
  matching="$(find "${root}" -xdev \( ! -uid "${owner_uid}" -o ! -gid "${owner_gid}" -o -perm -0022 \) -printf x -quit)" || return 0
  [[ -n "${matching}" ]]
}

tree_has_nonregular_entry() {
  local root="$1"
  local matching

  matching="$(find "${root}" -xdev -type l -printf x -quit)" || return 0
  [[ -n "${matching}" ]] && return 0
  matching="$(find "${root}" -xdev \( ! -type d -a ! -type f \) -printf x -quit)" || return 0
  [[ -n "${matching}" ]]
}

tree_has_noncanonical_payload_mode() {
  local root="$1"
  local matching

  matching="$(find "${root}" -xdev -type d ! -perm 0755 -printf x -quit)" || return 0
  [[ -n "${matching}" ]] && return 0
  matching="$(find "${root}" -xdev -type f -perm /111 ! -perm 0755 -printf x -quit)" || return 0
  [[ -n "${matching}" ]] && return 0
  matching="$(find "${root}" -xdev -type f ! -perm /111 ! -perm 0644 -printf x -quit)" || return 0
  [[ -n "${matching}" ]]
}

prefix_inventory_digest() {
  local root="$1"
  local prefix="${root}/prefix"
  local relative digest

  [[ -d "${prefix}" && ! -L "${prefix}" ]] || return 1
  while IFS= read -r -d '' relative; do
    digest="$(sha256sum -- "${prefix}/${relative}" | awk '{print $1}')" || return 1
    printf '%s\0%s\0' "${digest}" "${relative}" || return 1
  done < <(cd -- "${prefix}" && find . -xdev -type f -printf '%P\0' | sort -z) | sha256sum | awk '{print $1}' || return 1
  return 0
}

render_stack_manifest() {
  local root="$1"
  local inventory

  inventory="$(prefix_inventory_digest "${root}")" || return 1
  printf '{"version":%s,"architecture":"amd64","identity":"%s","vips":{"version":"%s","sha256":"%s"},"libjxl":{"version":"%s","sha256":"%s"},"libraw":{"version":"%s","sha256":"%s"},"build":{"jobs":%s,"modules":"disabled","raw":"libraw_r","rpath":"final-prefix"},"output_inventory_sha256":"%s"}' \
    "${STACK_MANIFEST_VERSION}" "${STACK_IDENTITY}" "${VIPS_VERSION}" "${VIPS_SHA256}" "${JXL_VERSION}" "${JXL_SHA256}" \
    "${LIBRAW_VERSION}" "${LIBRAW_SHA256}" "${BUILD_JOBS}" "${inventory}" || return 1
  return 0
}

write_stack_manifest() {
  local root="$1"
  local manifest="${root}/${STACK_MANIFEST_NAME}"
  local contents

  [[ ! -e "${manifest}" && ! -L "${manifest}" ]] || return 1
  contents="$(render_stack_manifest "${root}")" || return 1
  (umask 077; printf '%s' "${contents}" >"${manifest}") || return 1
  chmod 0600 -- "${manifest}" || return 1
  [[ ! -L "${manifest}" && -f "${manifest}" && "$(stat --format='%a' -- "${manifest}")" == "600" ]] || return 1
  return 0
}

verify_stack_manifest() {
  local root="$1"
  local manifest="${root}/${STACK_MANIFEST_NAME}"
  local expected actual expected_uid expected_gid

  expected_uid="$(tree_owner_uid)" || return 1
  expected_gid="$(tree_owner_gid)" || return 1
  [[ -f "${manifest}" && ! -L "${manifest}" && "$(stat --format='%u:%g:%a' -- "${manifest}")" == "${expected_uid}:${expected_gid}:600" ]] || return 1
  expected="$(render_stack_manifest "${root}")" || return 1
  actual="$(<"${manifest}")" || return 1
  [[ "${actual}" == "${expected}" && "$(stat --format='%s' -- "${manifest}")" == "${#expected}" ]] || return 1
  return 0
}

verify_prefix_runtime() {
  local root="$1"
  local prefix="${root}/prefix/${STACK_IDENTITY}"
  local jxl_lib="${root}/prefix/libjxl-${JXL_VERSION}/usr/lib/x86_64-linux-gnu"
  local libraw_lib="${root}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu"
  local vips_lib="${prefix}/lib/x86_64-linux-gnu"
  local config helper_output foreign_loaders vips_version vipsheader_version header_contract facts_contract render_contract

  assert_exact_directory "${jxl_lib}" 755 || return 1
  assert_exact_directory "${libraw_lib}" 755 || return 1
  assert_exact_directory "${vips_lib}" 755 || return 1
  assert_exact_directory "${prefix}/bin" 755 || return 1
  for executable in carlina-vips carlina-vipsheader carlina-vipsheader-fields carlina-libraw-capabilities vips vipsheader; do
    [[ -f "${prefix}/bin/${executable}" && ! -L "${prefix}/bin/${executable}" && "$(stat --format='%a' -- "${prefix}/bin/${executable}")" == "755" ]] || return 1
  done
  [[ -f "${libraw_lib}/libraw_r.so" && ! -L "${libraw_lib}/libraw_r.so" ]] || return 1

  vips_version="$("${prefix}/bin/carlina-vips" --version)" || return 1
  [[ "${vips_version}" == "vips-${VIPS_VERSION}" ]] || return 1
  vipsheader_version="$("${prefix}/bin/carlina-vipsheader" --version)" || return 1
  [[ "${vipsheader_version}" == "vips-${VIPS_VERSION}" ]] || return 1
  header_contract="$("${prefix}/bin/carlina-vipsheader" --inspection-contract)" || return 1
  [[ "${header_contract}" == "libvips-inspection-header-v1" ]] || return 1
  facts_contract="$("${prefix}/bin/carlina-vipsheader" --image-facts-contract)" || return 1
  [[ "${facts_contract}" == "libvips-image-facts-v1" ]] || return 1
  render_contract="$("${prefix}/bin/carlina-vipsheader" --jpeg-crop-render-contract)" || return 1
  [[ "${render_contract}" == "libvips-jpeg-crop-render-v1" ]] || return 1
  config="$("${prefix}/bin/carlina-vips" --vips-config)" || return 1
  printf '%s\n' "${config}" | grep -Eq 'JXL load/save|HEIC/AVIF load/save|JPEG load/save|PNG load/save|WebP load/save' || return 1
  printf '%s\n' "${config}" | grep -Eiq 'TIFF load/save' || return 1
  printf '%s\n' "${config}" | grep -Eiq 'RAW.*libraw_r.*(true|yes|enabled)' || return 1
  foreign_loaders="$("${prefix}/bin/carlina-vips" -l foreign)" || return 1
  printf '%s\n' "${foreign_loaders}" | grep -Eq 'dcrawload|VipsForeignLoadDcRaw' || return 1
  printf '%s\n' "${foreign_loaders}" | grep -Eiq 'tiffload|VipsForeignLoadTiff' || return 1
  helper_output="$(LD_LIBRARY_PATH="${vips_lib}:${libraw_lib}:${jxl_lib}" "${prefix}/bin/carlina-libraw-capabilities")" || return 1
  [[ "${helper_output}" == *"\"version\":\"${LIBRAW_VERSION}\""* ]] || return 1
  printf '%s\n' "${helper_output}" | grep -Eq '^\{"version":"[0-9]+(\.[0-9]+)+","version_number":[0-9]+,"capabilities":[0-9]+,"zlib":(true|false),"jpeg":(true|false),"dngsdk":(true|false),"rawspeed":(true|false),"x3ftools":(true|false),"capture_metadata_contract":"libraw-exif-capture-v1"\}$' || return 1
  verify_tiff_smoke_probe "${root}" || return 1
  verify_deep_zoom_smoke_probe "${root}" || return 1
  # The self-test fixture uses scripts instead of ELF files. A live build must
  # prove its copied binaries retain final, not staged, dynamic-library paths.
  if [[ "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST:-0}" != "1" ]]; then
    verify_final_runpaths "${prefix}" "${root}" || return 1
  fi
  return 0
}

verify_runpath_contains() {
  local executable="$1"
  shift
  local runpath expected

  runpath="$(readelf -dW -- "${executable}" | awk '/\(RUNPATH\)/ { print }')" || return 1
  [[ -n "${runpath}" ]] || return 1
  for expected in "$@"; do
    [[ "${runpath}" == *"${expected}"* ]] || return 1
  done
  return 0
}

verify_runpath_excludes() {
  local executable="$1"
  local forbidden="$2"
  local runpath

  runpath="$(readelf -dW -- "${executable}" | awk '/\(RUNPATH\)/ { print }')" || return 1
  [[ -n "${runpath}" && "${runpath}" != *"${forbidden}"* ]] || return 1
  return 0
}

verify_final_runpaths() {
  local prefix="$1"
  local inspected_root="$2"

  verify_runpath_contains "${prefix}/bin/vips" "${LIBRAW_LIB_DIR}" "${JXL_LIB_DIR}" || return 1
  verify_runpath_contains "${prefix}/bin/carlina-libraw-capabilities" "${LIBRAW_LIB_DIR}" || return 1
  verify_runpath_contains "${prefix}/bin/carlina-vipsheader-fields" "${VIPS_LIB_DIR}" "${LIBRAW_LIB_DIR}" "${JXL_LIB_DIR}" || return 1
  if [[ "${inspected_root}" != "${EXEC_ROOT}" ]]; then
    verify_runpath_excludes "${prefix}/bin/vips" "${inspected_root}" || return 1
    verify_runpath_excludes "${prefix}/bin/carlina-libraw-capabilities" "${inspected_root}" || return 1
    verify_runpath_excludes "${prefix}/bin/carlina-vipsheader-fields" "${inspected_root}" || return 1
  fi
  return 0
}

verify_stage_layout() {
  local root="$1"
  local entries entry

  assert_exact_directory "${root}" 755 || return 1
  [[ -d "${root}/prefix" && ! -L "${root}/prefix" ]] || return 1
  entries="$(find "${root}" -mindepth 1 -maxdepth 1 -printf '%f\n')" || return 1
  while IFS= read -r entry; do
    # The receipt is intentionally written only after the fully qualified
    # prefix tree.  A stage without it is valid before publication; a final
    # tree is checked by verify_existing_stack below.
    [[ "${entry}" == "prefix" || "${entry}" == "${STACK_MANIFEST_NAME}" ]] || return 1
  done <<<"${entries}"
  ! tree_has_unsafe_entry "${root}" || return 1
  ! tree_has_noncanonical_payload_mode "${root}/prefix" || return 1
  verify_prefix_runtime "${root}" || return 1
  return 0
}

verify_existing_stack() {
  local root="$1"
  local entries entry

  verify_stage_layout "${root}" || return 1
  entries="$(find "${root}" -mindepth 1 -maxdepth 1 -printf '%f\n')" || return 1
  while IFS= read -r entry; do
    [[ "${entry}" == "prefix" || "${entry}" == "${STACK_MANIFEST_NAME}" ]] || return 1
  done <<<"${entries}"
  verify_stack_manifest "${root}" || return 1
  return 0
}

fsync_path() {
  local path="$1"

  python3 - "${path}" <<'PY' || return 1
import os
import sys

path = sys.argv[1]
flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
fd = os.open(path, flags)
try:
    os.fsync(fd)
finally:
    os.close(fd)
PY
  return 0
}

fsync_file() {
  local path="$1"

  python3 - "${path}" <<'PY' || return 1
import os
import sys

fd = os.open(sys.argv[1], os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
try:
    os.fsync(fd)
finally:
    os.close(fd)
PY
  return 0
}

rename_root_no_replace() {
  local source="$1"
  local destination="$2"
  local status

  # `mv --no-clobber` is not a sufficient publication primitive: some
  # implementations emulate it with an observation followed by rename. Linux
  # renameat2(RENAME_NOREPLACE) gives this one whole-root boundary an actual
  # no-replace outcome. No fallback is safe enough here.
  if python3 - "${source}" "${destination}" <<'PY'
import ctypes
import errno
import os
import sys

source, destination = sys.argv[1:]
libc = ctypes.CDLL(None, use_errno=True)
renameat2 = getattr(libc, "renameat2", None)
if renameat2 is None:
    raise OSError(errno.ENOSYS, "renameat2 unavailable")
renameat2.argtypes = (ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint)
renameat2.restype = ctypes.c_int
if renameat2(-100, os.fsencode(source), -100, os.fsencode(destination), 1) != 0:
    failure = ctypes.get_errno()
    if failure in (errno.EEXIST, errno.ENOTEMPTY):
        raise SystemExit(73)
    raise OSError(failure, "renameat2 failed")
PY
  then
    return 0
  else
    status=$?
    return "${status}"
  fi
}

stage_is_known() {
  local stage="$1"
  local parent="${2:-${EXEC_PARENT}}"

  [[ "$(dirname -- "${stage}")" == "${parent}" && "$(basename -- "${stage}")" == "${STAGE_PREFIX}"* && -d "${stage}" && ! -L "${stage}" ]] || return 1
  directory_is_secure_for_invoker "${parent}" || return 1
  directory_is_secure_for_invoker "${stage}" || return 1
  return 0
}

cleanup_stage() {
  local stage="$1"
  local parent="${2:-${EXEC_PARENT}}"

  if stage_is_known "${stage}" "${parent}"; then
    rm -rf --one-file-system -- "${stage}" || return 1
    return 0
  else
    printf 'refusing to clean an unvalidated media-stack stage\n' >&2
    return 1
  fi
}

abandoned_stage_is_safe() {
  local stage="$1"
  local parent="$2"

  [[ "$(dirname -- "${stage}")" == "${parent}" && "$(basename -- "${stage}")" == "${STAGE_PREFIX}"* && -d "${stage}" && ! -L "${stage}" ]] || return 1
  assert_exact_directory "${stage}" 700
}

cleanup_abandoned_stages_in_parent() {
  local parent="$1"
  local restore_nullglob=0
  local stage
  local -a stages

  # This helper accepts a non-fixed parent only for the internal layout test.
  # Production reaches it exclusively through cleanup_abandoned_stages(), with
  # the initial coordinator's common setup lock already held.
  is_canonical_absolute_path "${parent}" && directory_is_secure_for_invoker "${parent}" || return 1
  [[ "${parent}" == "${EXEC_PARENT}" || "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST:-0}" == "1" ]] || return 1
  if ! shopt -q nullglob; then
    shopt -s nullglob
    restore_nullglob=1
  fi
  stages=("${parent}/${STAGE_PREFIX}"*)
  if (( restore_nullglob == 1 )); then
    shopt -u nullglob
  fi

  # Validate the complete direct-child set before removing anything. A stale
  # path is recoverable only when it is the exact root-owned, mode-0700 shape
  # this builder creates; symlinks and all other shapes fail closed.
  for stage in "${stages[@]}"; do
    if ! abandoned_stage_is_safe "${stage}" "${parent}"; then
      printf 'refusing to clean an unsafe abandoned media-stack stage\n' >&2
      return 1
    fi
  done
  ((${#stages[@]} == 0)) && return 0
  for stage in "${stages[@]}"; do
    rm -rf --one-file-system -- "${stage}" || return 1
  done
  fsync_path "${parent}"
}

cleanup_abandoned_stages() {
  cleanup_abandoned_stages_in_parent "${EXEC_PARENT}"
}

# shellcheck disable=SC2329 # Invoked indirectly by the EXIT trap below.
cleanup_on_exit() {
  local status=$?

  trap - EXIT
  if [[ -n "${STAGE_DIR}" && -e "${STAGE_DIR}" ]]; then
    cleanup_stage "${STAGE_DIR}" || status=1
  fi
  exit "${status}"
}

create_stage() {
  local parent="$1"
  local stage

  directory_is_secure_for_invoker "${parent}" || return 1
  stage="$(mktemp -d "${parent}/${STAGE_PREFIX}XXXXXXXX")" || return 1
  chmod 0700 -- "${stage}" || return 1
  if ! directory_is_secure_for_invoker "${stage}"; then
    rm -rf --one-file-system -- "${stage}"
    return 1
  fi
  printf '%s\n' "${stage}" || return 1
  return 0
}

sync_stage_payload() {
  local stage="$1"
  local parent="$2"
  local trace_file="${CARLINA_MEDIA_STACK_DURABILITY_TRACE_FILE:-}"
  local fault_path="${CARLINA_MEDIA_STACK_DURABILITY_FAULT_PATH:-}"

  # The trace/fault controls make the offline test prove call order and failure
  # handling. They are rejected before this point for every non-self-test run.
  [[ "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST:-0}" == "1" || (-z "${trace_file}" && -z "${fault_path}") ]] || return 1
  stage_is_known "${stage}" "${parent}" || return 1
  python3 - "${parent}" "$(basename -- "${stage}")" "${trace_file}" "${fault_path}" <<'PY' || return 1
import errno
import os
import stat
import sys

parent_path, stage_name, trace_path, fault_path = sys.argv[1:]
if not stage_name or stage_name in (".", "..") or "/" in stage_name:
    raise OSError(errno.EINVAL, "unsafe stage name")

directory_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
file_flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)

def same_inode(left, right):
    return left.st_dev == right.st_dev and left.st_ino == right.st_ino

with open(trace_path, "a", encoding="utf-8") if trace_path else open(os.devnull, "w", encoding="utf-8") as trace:
    def sync_descriptor(descriptor, kind, relative):
        label = f"{kind}:{relative}"
        if fault_path and label == fault_path:
            raise OSError(errno.EIO, f"injected durability fault at {label}")
        os.fsync(descriptor)
        if trace_path:
            trace.write(label + "\n")
            trace.flush()

    def sync_directory(directory_descriptor, relative):
        with os.scandir(directory_descriptor) as scanner:
            entries = sorted(scanner, key=lambda entry: os.fsencode(entry.name))
        for entry in entries:
            name = entry.name
            entry_stat = os.stat(name, dir_fd=directory_descriptor, follow_symlinks=False)
            child_relative = name if relative == "." else f"{relative}/{name}"
            if stat.S_ISREG(entry_stat.st_mode):
                child_descriptor = os.open(name, file_flags, dir_fd=directory_descriptor)
                try:
                    opened_stat = os.fstat(child_descriptor)
                    if not stat.S_ISREG(opened_stat.st_mode) or not same_inode(entry_stat, opened_stat):
                        raise OSError(errno.EPERM, f"unsafe regular-file traversal at {child_relative}")
                    sync_descriptor(child_descriptor, "file", child_relative)
                finally:
                    os.close(child_descriptor)
            elif stat.S_ISDIR(entry_stat.st_mode):
                child_descriptor = os.open(name, directory_flags, dir_fd=directory_descriptor)
                try:
                    opened_stat = os.fstat(child_descriptor)
                    if not stat.S_ISDIR(opened_stat.st_mode) or not same_inode(entry_stat, opened_stat):
                        raise OSError(errno.EPERM, f"unsafe directory traversal at {child_relative}")
                    sync_directory(child_descriptor, child_relative)
                finally:
                    os.close(child_descriptor)
            else:
                raise OSError(errno.EPERM, f"unsafe special or symlink payload entry at {child_relative}")
        # Children are fully durable before the directory entry set that names
        # them. This includes the stage root before its receipt is created.
        sync_descriptor(directory_descriptor, "directory", relative)

    parent_descriptor = os.open(parent_path, directory_flags)
    try:
        stage_descriptor = os.open(stage_name, directory_flags, dir_fd=parent_descriptor)
        try:
            if not stat.S_ISDIR(os.fstat(stage_descriptor).st_mode):
                raise OSError(errno.ENOTDIR, "stage is not a directory")
            sync_directory(stage_descriptor, ".")
        finally:
            os.close(stage_descriptor)
    finally:
        os.close(parent_descriptor)
PY
  return 0
}

materialize_tree_links() {
  local root="$1"
  local link target temporary

  [[ -d "${root}" && ! -L "${root}" ]] || return 1
  find "${root}" -xdev -type l -print0 >/dev/null || return 1
  while IFS= read -r -d '' link; do
    target="$(readlink -f -- "${link}")" || return 1
    [[ "${target}" == "${root}/"* && -f "${target}" && ! -L "${target}" ]] || return 1
    temporary="${link}.carlina-link-materialize"
    [[ ! -e "${temporary}" && ! -L "${temporary}" ]] || return 1
    cp --dereference --preserve=mode,timestamps -- "${target}" "${temporary}" || return 1
    mv -T --no-target-directory -- "${temporary}" "${link}" || return 1
  done < <(find "${root}" -xdev -type l -print0)
  return 0
}

harden_stage_tree() {
  local root="$1"

  materialize_tree_links "${root}" || return 1
  ! tree_has_nonregular_entry "${root}" || return 1
  if [[ "${CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST:-0}" != "1" ]]; then
    chown -R 0:0 -- "${root}" || return 1
  fi
  # Do not use recursive chmod: it would either follow an unexpected link or
  # flatten executable payload bits. Every directory becomes traversable, while
  # regular payload files receive deterministic executable/non-executable modes.
  find "${root}" -xdev -type d -exec chmod 0755 -- '{}' + || return 1
  find "${root}" -xdev -type f -perm /111 -exec chmod 0755 -- '{}' + || return 1
  find "${root}" -xdev -type f ! -perm /111 -exec chmod 0644 -- '{}' + || return 1
  ! tree_has_unsafe_entry "${root}" || return 1
  ! tree_has_noncanonical_payload_mode "${root}/prefix" || return 1
  return 0
}

publish_stage_root() {
  local stage="$1"
  local final="$2"
  local parent="$3"
  local rename_status

  verify_existing_stack "${stage}" || return 1
  fsync_file "${stage}/${STACK_MANIFEST_NAME}" || return 1
  fsync_path "${stage}" || return 1
  [[ ! -e "${final}" && ! -L "${final}" ]] || return "${MEDIA_STACK_INTERNAL_PUBLISH_CONFLICT}"
  if rename_root_no_replace "${stage}" "${final}"; then
    :
  else
    rename_status=$?
    return "${rename_status}"
  fi
  [[ ! -e "${stage}" && -d "${final}" && ! -L "${final}" ]] || return 1
  fsync_path "${parent}" || return 1
  verify_existing_stack "${final}" || return 1
  return 0
}

require_free_space() {
  local available

  available="$(df --output=avail -B1 -- "${EXEC_PARENT}" | tail -n 1 | tr -d '[:space:]')"
  [[ "${available}" =~ ^[0-9]+$ && "${available}" -ge "${MINIMUM_FREE_BYTES}" ]]
}

assert_build_tools() {
  local tool

  for tool in bash curl head sha256sum tar gzip xz dpkg-deb make meson ninja pkg-config gcc g++ chmod chown install mktemp mv rm stat sed find sort awk grep df python3 readelf readlink cp; do
    command -v "${tool}" >/dev/null 2>&1 || fail "missing required build tool: ${tool}"
  done
}

assert_build_dependencies() {
  # Keep the host-side checks aligned with the libvips Meson features enabled
  # below. These are the exact pkg-config modules supplied by the Ubuntu
  # development packages required by the signed stack; otherwise a missing
  # header/library is discovered only after the immutable build has started.
  pkg-config --exists glib-2.0 || fail 'missing required build dependency: glib-2.0'
  pkg-config --exists gio-2.0 || fail 'missing required build dependency: gio-2.0'
  pkg-config --exists gobject-2.0 || fail 'missing required build dependency: gobject-2.0'
  pkg-config --exists expat || fail 'missing required build dependency: expat'
  pkg-config --exists libbrotlienc || fail 'missing required build dependency: libbrotlienc'
  pkg-config --exists libbrotlidec || fail 'missing required build dependency: libbrotlidec'
  pkg-config --exists libhwy || fail 'missing required build dependency: libhwy'
  pkg-config --exists libexif || fail 'missing required build dependency: libexif'
  pkg-config --exists libheif || fail 'missing required build dependency: libheif'
  pkg-config --exists libjpeg || fail 'missing required build dependency: libjpeg'
  pkg-config --exists lcms2 || fail 'missing required build dependency: lcms2'
  pkg-config --exists libpng || fail 'missing required build dependency: libpng'
  pkg-config --exists libtiff-4 || fail 'missing required build dependency: libtiff-4'
  pkg-config --exists libwebp || fail 'missing required build dependency: libwebp'
  pkg-config --exists libwebpmux || fail 'missing required build dependency: libwebpmux'
  pkg-config --exists libwebpdemux || fail 'missing required build dependency: libwebpdemux'
  pkg-config --exists zlib || fail 'missing required build dependency: zlib'
  pkg-config --exists libarchive || fail 'missing required build dependency: libarchive'
}

write_tiff_smoke_fixture() {
  local path="$1"
  local kind="$2"
  local expected_size

  [[ ! -e "${path}" && ! -L "${path}" ]] || return 1
  case "${kind}" in
    classic) expected_size=123 ;;
    bigtiff) expected_size=213 ;;
    deepzoom) expected_size=262266 ;;
    *) return 1 ;;
  esac
  python3 - "${path}" "${kind}" <<'PY'
import os
import struct
import sys

target = sys.argv[1]
kind = sys.argv[2]
if kind == "classic":
    entries = [
        (256, 3, 1, 1),   # ImageWidth, SHORT, 1
        (257, 3, 1, 1),   # ImageLength, SHORT, 1
        (258, 3, 1, 8),   # BitsPerSample, SHORT, 8
        (259, 3, 1, 1),   # Compression, SHORT, none
        (262, 3, 1, 1),   # PhotometricInterpretation, black is zero
        (273, 4, 1, 0),   # StripOffsets, filled after IFD sizing
        (277, 3, 1, 1),   # SamplesPerPixel, grayscale
        (278, 4, 1, 1),   # RowsPerStrip
        (279, 4, 1, 1),   # StripByteCounts
    ]
    ifd_size = 2 + len(entries) * 12 + 4
    strip_offset = 8 + ifd_size
    entries[5] = (273, 4, 1, strip_offset)
    payload = b"II" + struct.pack("<HI", 42, 8)
    payload += struct.pack("<H", len(entries))
    payload += b"".join(struct.pack("<HHII", *entry) for entry in entries)
    payload += struct.pack("<I", 0) + bytes((127,))
    if len(payload) != 123:
        raise SystemExit("unexpected classic TIFF smoke fixture size")
elif kind == "bigtiff":
    entries = [
        (256, 16, 1, 1),  # ImageWidth, LONG8, 1
        (257, 16, 1, 1),  # ImageLength, LONG8, 1
        (258, 3, 1, 8),   # BitsPerSample, SHORT, 8
        (259, 3, 1, 1),   # Compression, SHORT, none
        (262, 3, 1, 1),   # PhotometricInterpretation, black is zero
        (273, 16, 1, 0),  # StripOffsets, filled after IFD sizing
        (277, 3, 1, 1),   # SamplesPerPixel, grayscale
        (278, 16, 1, 1),  # RowsPerStrip, LONG8, 1
        (279, 16, 1, 1),  # StripByteCounts, LONG8, 1
    ]
    ifd_size = 8 + len(entries) * 20 + 8
    strip_offset = 16 + ifd_size
    entries[5] = (273, 16, 1, strip_offset)
    payload = b"II" + struct.pack("<HHHQ", 43, 8, 0, 16)
    payload += struct.pack("<Q", len(entries))
    payload += b"".join(struct.pack("<HHQQ", *entry) for entry in entries)
    payload += struct.pack("<Q", 0) + bytes((127,))
    if len(payload) != 213:
        raise SystemExit("unexpected BigTIFF smoke fixture size")
elif kind == "deepzoom":
    width = height = 512
    entries = [
        (256, 4, 1, width),              # ImageWidth, LONG, 512
        (257, 4, 1, height),             # ImageLength, LONG, 512
        (258, 3, 1, 8),                  # BitsPerSample, SHORT, 8
        (259, 3, 1, 1),                  # Compression, none
        (262, 3, 1, 1),                  # PhotometricInterpretation, black is zero
        (273, 4, 1, 0),                  # StripOffsets, filled after IFD sizing
        (277, 3, 1, 1),                  # SamplesPerPixel, grayscale
        (278, 4, 1, height),             # RowsPerStrip
        (279, 4, 1, width * height),     # StripByteCounts
    ]
    ifd_size = 2 + len(entries) * 12 + 4
    strip_offset = 8 + ifd_size
    entries[5] = (273, 4, 1, strip_offset)
    payload = b"II" + struct.pack("<HI", 42, 8)
    payload += struct.pack("<H", len(entries))
    payload += b"".join(struct.pack("<HHII", *entry) for entry in entries)
    payload += struct.pack("<I", 0) + (bytes(range(256)) * 2 * height)
    if len(payload) != 262266:
        raise SystemExit("unexpected deep zoom TIFF smoke fixture size")
else:
    raise SystemExit("unsupported TIFF smoke fixture kind")
descriptor = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
try:
    with os.fdopen(descriptor, "wb") as handle:
        handle.write(payload)
finally:
    try:
        os.chmod(target, 0o600)
    except FileNotFoundError:
        pass
PY
  [[ -f "${path}" && ! -L "${path}" && "$(stat --format='%a:%s' -- "${path}")" == "600:${expected_size}" ]] || return 1
}

tiff_smoke_scratch_is_secure() {
  local scratch="$1"
  local parent="$2"

  [[ "$(dirname -- "${scratch}")" == "${parent}" && "$(basename -- "${scratch}")" == "${TIFF_SMOKE_PREFIX}"* &&
    -d "${scratch}" && ! -L "${scratch}" ]] || return 1
  directory_is_secure_for_invoker "${parent}" && directory_is_secure_for_invoker "${scratch}"
}

cleanup_tiff_smoke_scratch() {
  local scratch="$1"
  local parent="$2"

  tiff_smoke_scratch_is_secure "${scratch}" "${parent}" || return 1
  rm -rf --one-file-system -- "${scratch}" || return 1
  [[ ! -e "${scratch}" && ! -L "${scratch}" ]]
}

verify_one_tiff_smoke_fixture() {
  local prefix="$1"
  local directory="$2"
  local kind="$3"
  local input_path output_path width height output_width output_height output_bytes

  input_path="${directory}/${kind}.tif"
  output_path="${directory}/${kind}.png"
  write_tiff_smoke_fixture "${input_path}" "${kind}" &&
    [[ "$("${prefix}/bin/carlina-vipsheader" -f width "${input_path}")" == "1" ]] &&
    [[ "$("${prefix}/bin/carlina-vipsheader" -f height "${input_path}")" == "1" ]] &&
    "${prefix}/bin/carlina-vips" avg "${input_path}[access=sequential,fail-on=error]" >/dev/null &&
    "${prefix}/bin/carlina-vips" copy "${input_path}[access=sequential,fail-on=error]" "${output_path}" >/dev/null &&
    [[ -f "${output_path}" && ! -L "${output_path}" ]] || return 1
  width="$("${prefix}/bin/carlina-vipsheader" -f width "${input_path}")"
  height="$("${prefix}/bin/carlina-vipsheader" -f height "${input_path}")"
  output_width="$("${prefix}/bin/carlina-vipsheader" -f width "${output_path}")"
  output_height="$("${prefix}/bin/carlina-vipsheader" -f height "${output_path}")"
  output_bytes="$(stat --format='%s' -- "${output_path}")"
  [[ "${width}:${height}:${output_width}:${output_height}" == "1:1:1:1" && "${output_bytes}" =~ ^[1-9][0-9]*$ ]]
}

# verify_tiff_smoke_probe proves that listed TIFF loaders can actually parse,
# fully decode, and write fixed classic TIFF and BigTIFF images. Scratch space
# is a unique secure direct child of the stack's parent, never the immutable
# stack root; no network or caller-controlled image bytes participate.
verify_tiff_smoke_probe() {
  local root="$1"
  local prefix scratch_parent probe_directory result cleanup

  prefix="${root}/prefix/${STACK_IDENTITY}"
  [[ -x "${prefix}/bin/carlina-vips" && -x "${prefix}/bin/carlina-vipsheader" ]] || return 1
  scratch_parent="$(dirname -- "${root}")"
  [[ "${scratch_parent}" != "${root}" ]] && directory_is_secure_for_invoker "${scratch_parent}" || return 1
  probe_directory="$(mktemp -d "${scratch_parent}/${TIFF_SMOKE_PREFIX}XXXXXXXX")" || return 1
  if ! tiff_smoke_scratch_is_secure "${probe_directory}" "${scratch_parent}"; then
    [[ -d "${probe_directory}" && ! -L "${probe_directory}" ]] && rm -rf --one-file-system -- "${probe_directory}"
    return 1
  fi
  result=1
  verify_one_tiff_smoke_fixture "${prefix}" "${probe_directory}" classic &&
    verify_one_tiff_smoke_fixture "${prefix}" "${probe_directory}" bigtiff && result=0
  cleanup=1
  cleanup_tiff_smoke_scratch "${probe_directory}" "${scratch_parent}" && cleanup=0
  (( result == 0 && cleanup == 0 ))
}

deep_zoom_smoke_scratch_is_secure() {
  local scratch="$1"
  local parent="$2"

  [[ "$(dirname -- "${scratch}")" == "${parent}" && "$(basename -- "${scratch}")" == "${DEEP_ZOOM_SMOKE_PREFIX}"* &&
    -d "${scratch}" && ! -L "${scratch}" ]] || return 1
  directory_is_secure_for_invoker "${parent}" && directory_is_secure_for_invoker "${scratch}"
}

cleanup_deep_zoom_smoke_scratch() {
  local scratch="$1"
  local parent="$2"

  deep_zoom_smoke_scratch_is_secure "${scratch}" "${parent}" || return 1
  rm -rf --one-file-system -- "${scratch}" || return 1
  [[ ! -e "${scratch}" && ! -L "${scratch}" ]]
}

verify_iiif3_smoke_output() {
  local prefix="$1"
  local output_directory="$2"
  local info tile_list tile_width tile_height
  local -a tiles

  info="${output_directory}/info.json"
  [[ -d "${output_directory}" && ! -L "${output_directory}" && -f "${info}" && ! -L "${info}" ]] || return 1
  python3 - "${info}" <<'PY' || return 1
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    info = json.load(handle)
if not isinstance(info, dict):
    raise SystemExit("IIIF3 info document is not an object")
if info.get("@context") != "http://iiif.io/api/image/3/context.json":
    raise SystemExit("unexpected IIIF3 context")
if info.get("type") != "ImageService3":
    raise SystemExit("unexpected IIIF3 service type")
if info.get("width") != 512 or info.get("height") != 512:
    raise SystemExit("unexpected IIIF3 smoke dimensions")
tiles = info.get("tiles")
if not isinstance(tiles, list) or len(tiles) != 1:
    raise SystemExit("unexpected IIIF3 tile declaration")
tile = tiles[0]
if not isinstance(tile, dict) or tile.get("width") != 256 or tile.get("scaleFactors") != [1, 2]:
    raise SystemExit("unexpected IIIF3 tile declaration")
PY
  [[ ! -e "${output_directory}/.carlina-iiif3-tile-list" && ! -L "${output_directory}/.carlina-iiif3-tile-list" ]] || return 1
  tile_list="${output_directory}/.carlina-iiif3-tile-list"
  find "${output_directory}" -xdev -type f -name '*.jpg' -print0 | sort -z >"${tile_list}" || return 1
  [[ -f "${tile_list}" && ! -L "${tile_list}" ]] || return 1
  mapfile -d '' -t tiles <"${tile_list}" || return 1
  rm -f -- "${tile_list}" || return 1
  ((${#tiles[@]} == 5)) || return 1
  [[ -f "${tiles[0]}" && ! -L "${tiles[0]}" ]] || return 1
  tile_width="$("${prefix}/bin/carlina-vipsheader" -f width "${tiles[0]}")" || return 1
  tile_height="$("${prefix}/bin/carlina-vipsheader" -f height "${tiles[0]}")" || return 1
  [[ "${tile_width}" =~ ^[1-9][0-9]*$ && "${tile_height}" =~ ^[1-9][0-9]*$ ]] || return 1
  return 0
}

# verify_deep_zoom_smoke_probe proves that the archive-backed libvips dzsave
# operation is installed and can produce an IIIF Image API 3 layout with a
# decodable JPEG tile. Scratch space is a unique secure direct child of the
# stack's parent, never the immutable root; no network or caller image bytes
# participate. It deliberately reuses the enabled, separately qualified classic
# TIFF fixture rather than depending on the disabled PPM loader.
verify_deep_zoom_smoke_probe() {
  local root="$1"
  local prefix scratch_parent probe_directory source_path output_directory result cleanup

  prefix="${root}/prefix/${STACK_IDENTITY}"
  [[ -x "${prefix}/bin/carlina-vips" && -x "${prefix}/bin/carlina-vipsheader" ]] || return 1
  scratch_parent="$(dirname -- "${root}")"
  [[ "${scratch_parent}" != "${root}" ]] && directory_is_secure_for_invoker "${scratch_parent}" || return 1
  probe_directory="$(mktemp -d "${scratch_parent}/${DEEP_ZOOM_SMOKE_PREFIX}XXXXXXXX")" || return 1
  if ! deep_zoom_smoke_scratch_is_secure "${probe_directory}" "${scratch_parent}"; then
    [[ -d "${probe_directory}" && ! -L "${probe_directory}" ]] && rm -rf --one-file-system -- "${probe_directory}"
    return 1
  fi
  source_path="${probe_directory}/deepzoom.tif"
  output_directory="${probe_directory}/iiif3"
  result=1
  "${prefix}/bin/carlina-vips" -l dzsave >/dev/null &&
    write_tiff_smoke_fixture "${source_path}" deepzoom &&
    "${prefix}/bin/carlina-vips" dzsave "${source_path}" "${output_directory}" --layout iiif3 --tile-size 256 --overlap 0 --suffix '.jpg[Q=90]' >/dev/null &&
    verify_iiif3_smoke_output "${prefix}" "${output_directory}" && result=0
  cleanup=1
  cleanup_deep_zoom_smoke_scratch "${probe_directory}" "${scratch_parent}" && cleanup=0
  (( result == 0 && cleanup == 0 ))
}

assert_fresh_file() {
  [[ ! -e "$1" && ! -L "$1" ]]
}

stream_download_to_partial() {
  local url="$1"
  local partial_path="$2"
  local maximum_bytes="$3"
  local limit size
  local -a pipeline

  assert_fresh_file "${partial_path}" || fail 'protected download target already exists'
  limit=$((maximum_bytes + 1))
  set +e
  # The protected Go runner retains a deliberately small bounded output fuse.
  # Keep successful downloads silent, but retain curl diagnostics on stderr so
  # failed transfers still make their cause observable to an operator.
  curl --silent --show-error --disable --fail --location --retry 3 --connect-timeout 15 --max-time 900 --proto '=https' --tlsv1.2 --output - "${url}" | head --bytes="${limit}" >"${partial_path}"
  pipeline=("${PIPESTATUS[@]}")
  set -e
  [[ -f "${partial_path}" && ! -L "${partial_path}" ]] || fail 'download did not produce a regular file'
  size="$(stat --format='%s' -- "${partial_path}")"
  (( size > 0 && size <= maximum_bytes )) || fail 'download exceeded its bounded size'
  (( pipeline[1] == 0 && pipeline[0] == 0 )) || fail 'download failed or exceeded its bounded size'
}

materialize_verified_archive() {
  local url="$1"
  local hash="$2"
  local archive="$3"
  local maximum_bytes="$4"
  local archive_dir="$5"
  local partial="${archive_dir}/${archive}.part"
  local final="${archive_dir}/${archive}"

  assert_fresh_file "${final}" || fail 'protected archive target already exists'
  stream_download_to_partial "${url}" "${partial}" "${maximum_bytes}"
  printf '%s  %s\n' "${hash}" "${partial}" | sha256sum --check --status || fail 'pinned archive digest mismatch'
  mv -T --no-target-directory --no-clobber -- "${partial}" "${final}"
  [[ ! -e "${partial}" && -f "${final}" && ! -L "${final}" ]] || fail 'protected archive publication failed'
  printf '%s  %s\n' "${hash}" "${final}" | sha256sum --check --status || fail 'pinned archive digest mismatch after publication'
}

move_destdir_prefix() {
  local destdir="$1"
  local final_prefix="$2"
  local payload_prefix="$3"
  local source="${destdir}${final_prefix}"
  local destination

  destination="${payload_prefix}/$(basename -- "${final_prefix}")"

  [[ -d "${source}" && ! -L "${source}" && ! -e "${destination}" && ! -L "${destination}" ]] || return 1
  mv -T --no-target-directory -- "${source}" "${destination}" || return 1
}

extract_jxl_debs() {
  local archive="$1"
  local destination="$2"

  [[ -f "${archive}" && ! -L "${archive}" && ! -L "${destination}" ]] || return 1
  mkdir -p -- "${destination}"
  [[ -d "${destination}" && ! -L "${destination}" ]] || return 1
  tar --extract --no-same-owner --file "${archive}" --directory "${destination}"
}

build_stack() {
  local run_root="${STAGE_DIR}/.build"
  local archive_dir="${run_root}/archives"
  local work_dir="${run_root}/work"
  local destdir="${run_root}/destdir"
  local payload_prefix="${STAGE_DIR}/prefix"
  local source_dir="${work_dir}/vips-${VIPS_VERSION}"
  local libraw_source="${work_dir}/LibRaw-${LIBRAW_VERSION}"
  local libraw_build="${run_root}/build/libraw"
  local vips_build="${run_root}/build/vips"
  local jxl_debs="${work_dir}/jxl-debs"
  local pkgconfig_dir="${run_root}/pkgconfig"
  local staged_jxl="${payload_prefix}/libjxl-${JXL_VERSION}"
  local staged_jxl_lib="${staged_jxl}/usr/lib/x86_64-linux-gnu"
  local staged_libraw="${payload_prefix}/libraw-${LIBRAW_VERSION}"
  local staged_libraw_lib="${staged_libraw}/lib/x86_64-linux-gnu"
  local staged_vips="${payload_prefix}/${STACK_IDENTITY}"
  local staged_vips_lib="${staged_vips}/lib/x86_64-linux-gnu"
  local helper_build="${run_root}/bin/carlina-libraw-capabilities"
  local header_helper_build="${run_root}/bin/carlina-vipsheader-fields"
  local vips_config foreign_loaders helper_output
  local header_contract facts_contract render_contract vips_cflags_output vips_libs_output
  local -a meson_options libraw_cflags libraw_libs vips_cflags vips_libs

  mkdir -p -- "${archive_dir}" "${work_dir}" "${destdir}" "${libraw_build}" "${vips_build}" "${pkgconfig_dir}" "$(dirname -- "${helper_build}")" "${payload_prefix}"
  materialize_verified_archive "${VIPS_URL}" "${VIPS_SHA256}" "${VIPS_ARCHIVE}" "${VIPS_MAX_DOWNLOAD_BYTES}" "${archive_dir}"
  materialize_verified_archive "${JXL_URL}" "${JXL_SHA256}" "${JXL_ARCHIVE}" "${JXL_MAX_DOWNLOAD_BYTES}" "${archive_dir}"
  materialize_verified_archive "${LIBRAW_URL}" "${LIBRAW_SHA256}" "${LIBRAW_ARCHIVE}" "${LIBRAW_MAX_DOWNLOAD_BYTES}" "${archive_dir}"
  tar --extract --no-same-owner --file "${archive_dir}/${VIPS_ARCHIVE}" --directory "${work_dir}"
  tar --extract --no-same-owner --file "${archive_dir}/${LIBRAW_ARCHIVE}" --directory "${work_dir}"
  [[ -f "${source_dir}/meson.build" && -f "${libraw_source}/configure" ]] || fail 'pinned source archive extraction is incomplete'

  (
    cd -- "${libraw_build}" || exit 1
    bash "${libraw_source}/configure" --prefix="${LIBRAW_PREFIX}" --libdir="${LIBRAW_LIB_DIR}" --disable-examples --enable-shared --disable-static >/dev/null || exit 1
  ) || fail 'libraw configure failed'
  # Configure and Libtool emit ordinary progress to stdout even with
  # --silent. Hide only that chatter: compiler/configure diagnostics retain
  # stderr, while successful builds stay below the runner's bounded fuse.
  make --silent -C "${libraw_build}" -j "${BUILD_JOBS}" >/dev/null || fail 'libraw build failed'
  make --silent -C "${libraw_build}" DESTDIR="${destdir}" install >/dev/null || fail 'libraw install failed'
  move_destdir_prefix "${destdir}" "${LIBRAW_PREFIX}" "${payload_prefix}" || fail 'libraw stage move failed'
  [[ -f "${staged_libraw_lib}/pkgconfig/libraw_r.pc" && -f "${staged_libraw_lib}/libraw_r.so" ]] || fail 'libraw staging incomplete'
  sed "s|${LIBRAW_PREFIX}|${staged_libraw}|g" "${staged_libraw_lib}/pkgconfig/libraw_r.pc" >"${pkgconfig_dir}/libraw_r.pc" || fail 'libraw pkg-config rewrite failed'

  mkdir -p -- "${staged_jxl}"
  extract_jxl_debs "${archive_dir}/${JXL_ARCHIVE}" "${jxl_debs}" || fail 'could not prepare pinned libjxl extraction directory'
  shopt -s nullglob
  local jxl_runtime=("${jxl_debs}"/libjxl_[0-9]*_amd64.deb)
  local jxl_development=("${jxl_debs}"/libjxl-dev_[0-9]*_amd64.deb)
  shopt -u nullglob
  [[ "${#jxl_runtime[@]}" == 1 && "${#jxl_development[@]}" == 1 ]] || fail 'expected exactly one pinned libjxl runtime and development package'
  dpkg-deb --extract "${jxl_runtime[0]}" "${staged_jxl}"
  dpkg-deb --extract "${jxl_development[0]}" "${staged_jxl}"
  [[ -d "${staged_jxl_lib}/pkgconfig" ]] || fail 'pinned libjxl staging is incomplete'
  local source_pc
  for source_pc in "${staged_jxl_lib}/pkgconfig"/libjxl*.pc; do
    [[ -f "${source_pc}" ]] || fail 'pinned libjxl package metadata is incomplete'
    sed "s|^prefix=/usr$|prefix=${staged_jxl}/usr|" "${source_pc}" >"${pkgconfig_dir}/$(basename -- "${source_pc}")"
  done

  export PKG_CONFIG_PATH="${pkgconfig_dir}"
  [[ "$(pkg-config --modversion libraw_r)" == "${LIBRAW_VERSION}" && "$(pkg-config --variable=libdir libraw_r)" == "${staged_libraw_lib}" ]] || fail 'libraw pkg-config selection failed'
  [[ "$(pkg-config --modversion libjxl)" == "${JXL_VERSION}" && "$(pkg-config --variable=libdir libjxl)" == "${staged_jxl_lib}" ]] || fail 'pkg-config did not select staged libjxl'
  pkg-config --cflags libjxl >/dev/null || fail 'libjxl pkg-config cflags failed'
  local libraw_cflags_output libraw_libs_output
  libraw_cflags_output="$(pkg-config --cflags libraw_r)" || fail 'libraw pkg-config cflags failed'
  libraw_libs_output="$(pkg-config --libs libraw_r)" || fail 'libraw pkg-config libs failed'
  read -r -a libraw_cflags <<<"${libraw_cflags_output}"
  read -r -a libraw_libs <<<"${libraw_libs_output}"
  export LDFLAGS="-L${staged_libraw_lib} -L${staged_jxl_lib} -Wl,-rpath,${LIBRAW_LIB_DIR} -Wl,-rpath-link,${staged_libraw_lib} -Wl,-rpath,${JXL_LIB_DIR} -Wl,-rpath-link,${staged_jxl_lib}"
  meson_options=(
    --prefix "${VIPS_PREFIX}" --libdir lib/x86_64-linux-gnu --buildtype release
    --pkg-config-path "${pkgconfig_dir}"
    -Ddeprecated=false -Dexamples=false -Dcplusplus=false -Ddocs=false -Dmodules=disabled -Dintrospection=disabled
    -Dcfitsio=disabled -Dcgif=disabled -Dexif=enabled -Dfftw=disabled -Dfontconfig=disabled -Darchive=enabled
    -Dheif=enabled -Dheif-module=disabled -Dimagequant=disabled -Djpeg=enabled -Duhdr=disabled -Djpeg-xl=enabled
    -Djpeg-xl-module=disabled -Dlcms=enabled -Dmagick=disabled -Dmatio=disabled -Dnifti=disabled -Dopenexr=disabled
    -Dopenjpeg=disabled -Dopenslide=disabled -Dhighway=enabled -Dorc=disabled -Dpangocairo=disabled -Dpdfium=disabled
    -Dpng=enabled -Dpoppler=disabled -Dquantizr=disabled -Draw=enabled -Drsvg=disabled -Dspng=disabled -Dtiff=enabled
    -Dwebp=enabled -Dzlib=enabled -Dnsgif=false -Dppm=false -Danalyze=false -Dradiance=false
  )
  # Ubuntu 24.04's Meson 1.3.2 does not accept `setup --quiet`; stdout
  # redirection has the same bounded-output effect without hiding stderr.
  meson setup "${vips_build}" "${source_dir}" "${meson_options[@]}" >/dev/null || fail 'vips configure failed'
  ninja --quiet -C "${vips_build}" -j "${BUILD_JOBS}" || fail 'vips build failed'
  meson install --no-rebuild -C "${vips_build}" --destdir "${destdir}" >/dev/null || fail 'vips install failed'
  move_destdir_prefix "${destdir}" "${VIPS_PREFIX}" "${payload_prefix}" || fail 'vips stage move failed'
  [[ -d "${staged_vips_lib}" ]] || fail 'pinned libvips staging is incomplete'
  [[ -f "${staged_vips_lib}/pkgconfig/vips.pc" && ! -L "${staged_vips_lib}/pkgconfig/vips.pc" ]] || fail 'pinned libvips pkg-config metadata is incomplete'
  sed "s|^prefix=${VIPS_PREFIX}$|prefix=${staged_vips}|" "${staged_vips_lib}/pkgconfig/vips.pc" >"${pkgconfig_dir}/vips.pc" || fail 'vips pkg-config rewrite failed'
  install --mode 0755 "${SCRIPT_DIR}/carlina-vips" "${staged_vips}/bin/carlina-vips"
  install --mode 0755 "${SCRIPT_DIR}/carlina-vipsheader" "${staged_vips}/bin/carlina-vipsheader"
  g++ -std=c++17 -O2 -Wall -Wextra -Werror -pedantic "${libraw_cflags[@]}" "${LIBRAW_HELPER_SOURCE}" \
    -L "${staged_libraw_lib}" -Wl,-rpath,"${LIBRAW_LIB_DIR}" -o "${helper_build}" "${libraw_libs[@]}" || fail 'libraw capability helper build failed'
  install --mode 0755 "${helper_build}" "${staged_vips}/bin/carlina-libraw-capabilities" || fail 'libraw capability helper install failed'
  [[ "$(pkg-config --modversion vips)" == "${VIPS_VERSION}" && "$(pkg-config --variable=libdir vips)" == "${staged_vips_lib}" ]] || fail 'vips pkg-config selection failed'
  vips_cflags_output="$(pkg-config --cflags vips)" || fail 'vips pkg-config cflags failed'
  vips_libs_output="$(pkg-config --libs vips)" || fail 'vips pkg-config libs failed'
  read -r -a vips_cflags <<<"${vips_cflags_output}"
  read -r -a vips_libs <<<"${vips_libs_output}"
  gcc -std=c11 -O2 -Wall -Wextra -Werror -pedantic "${vips_cflags[@]}" "${VIPSHEADER_FIELDS_SOURCE}" \
    -L "${staged_vips_lib}" -L "${staged_libraw_lib}" -L "${staged_jxl_lib}" \
    -Wl,-rpath,"${VIPS_LIB_DIR}" -Wl,-rpath,"${LIBRAW_LIB_DIR}" -Wl,-rpath,"${JXL_LIB_DIR}" \
    -Wl,-rpath-link,"${staged_vips_lib}" -Wl,-rpath-link,"${staged_libraw_lib}" -Wl,-rpath-link,"${staged_jxl_lib}" \
    -o "${header_helper_build}" "${vips_libs[@]}" || fail 'vips header helper build failed'
  install --mode 0755 "${header_helper_build}" "${staged_vips}/bin/carlina-vipsheader-fields" || fail 'vips header helper install failed'

  # Prove the staged tree before final metadata/hardening. The wrappers use
  # sibling stage paths, while the helper receives stage libraries only for this
  # test; its baked RUNPATH remains the final absolute prefix.
  "${staged_vips}/bin/carlina-vips" --version >/dev/null
  vips_config="$("${staged_vips}/bin/carlina-vips" --vips-config)"
  printf '%s\n' "${vips_config}" | grep -Eiq 'TIFF load/save' || fail 'vips did not confirm TIFF load/save support'
  printf '%s\n' "${vips_config}" | grep -Eiq 'RAW.*libraw_r.*(true|yes|enabled)' || fail 'vips did not confirm RAW/libraw_r support'
  foreign_loaders="$("${staged_vips}/bin/carlina-vips" -l foreign)"
  printf '%s\n' "${foreign_loaders}" | grep -Eq 'dcrawload|VipsForeignLoadDcRaw' || fail 'vips does not expose the RAW loader'
  printf '%s\n' "${foreign_loaders}" | grep -Eiq 'tiffload|VipsForeignLoadTiff' || fail 'vips does not expose the TIFF loader'
  "${staged_vips}/bin/carlina-vips" -l dzsave >/dev/null || fail 'vips does not expose the dzsave operation'
  helper_output="$(LD_LIBRARY_PATH="${staged_vips_lib}:${staged_libraw_lib}:${staged_jxl_lib}" "${staged_vips}/bin/carlina-libraw-capabilities")" || fail 'libraw capability helper probe failed'
  [[ "${helper_output}" == *"\"version\":\"${LIBRAW_VERSION}\""* ]] || fail 'LibRaw helper did not report the pinned version'
  [[ "${helper_output}" == *'"capture_metadata_contract":"libraw-exif-capture-v1"'* ]] || fail 'LibRaw helper did not report the capture metadata contract'
  header_contract="$("${staged_vips}/bin/carlina-vipsheader" --inspection-contract)" || fail 'vips header helper probe failed'
  [[ "${header_contract}" == "libvips-inspection-header-v1" ]] || fail 'vips header helper reported an unsupported contract'
  facts_contract="$("${staged_vips}/bin/carlina-vipsheader" --image-facts-contract)" || fail 'vips image facts helper probe failed'
  [[ "${facts_contract}" == "libvips-image-facts-v1" ]] || fail 'vips image facts helper reported an unsupported contract'
  render_contract="$("${staged_vips}/bin/carlina-vipsheader" --jpeg-crop-render-contract)" || fail 'vips JPEG crop render helper probe failed'
  [[ "${render_contract}" == "libvips-jpeg-crop-render-v1" ]] || fail 'vips JPEG crop render helper reported an unsupported contract'
  unset PKG_CONFIG_PATH LDFLAGS
}

run_layout_self_test() {
  local test_root parent final stage cleanup_only blocked trace_file failed_stage failed_final publish_status
  local jxl_fixture_source jxl_fixture_archive jxl_fixture_destination
  local runpath_fixture_source runpath_fixture_binary
  local source_fixture source_fixture_link source_uid source_gid unrelated_uid unrelated_gid
  local leaked_probe first_verify second_verify
  local -a smoke_scratch_entries deep_zoom_scratch_entries

  test_root="$(mktemp -d "${SCRIPT_DIR}/.build-media-stack-layout-self-test.XXXXXXXX")"
  parent="${test_root}/parent"
  final="${parent}/final"
  mkdir --mode 0755 -- "${parent}"
  trap 'rm -rf --one-file-system -- "${test_root}"' EXIT
  # Exercise the same source-boundary predicate used before production setup
  # without requiring real sudo or ownership changes in the offline fixture.
  source_fixture="${test_root}/source-fixture"
  source_fixture_link="${test_root}/source-fixture-link"
  printf 'fixture\n' >"${source_fixture}"
  source_uid="${EUID}"
  source_gid="$(id -g)"
  unrelated_uid=$((source_uid + 1))
  unrelated_gid=$((source_gid + 1))
  script_source_file_is_trusted "${source_fixture}" || fail 'layout self-test rejected current-user builder source'
  ln -s -- "${source_fixture}" "${source_fixture_link}"
  if script_source_file_is_trusted "${source_fixture_link}"; then fail 'layout self-test accepted symlinked builder source'; fi
  chmod 0664 -- "${source_fixture}"
  if script_source_file_is_trusted "${source_fixture}"; then fail 'layout self-test accepted group-writable builder source'; fi
  chmod 0644 -- "${source_fixture}"
  script_source_metadata_is_trusted "${source_uid}" "${source_gid}" 755 0 "${source_uid}" "${source_gid}" || fail 'layout self-test rejected sudo-shaped builder source'
  if script_source_metadata_is_trusted "${unrelated_uid}" "${source_gid}" 755 0 "${source_uid}" "${source_gid}"; then fail 'layout self-test accepted unrelated sudo-builder owner'; fi
  if script_source_metadata_is_trusted "${source_uid}" "${unrelated_gid}" 755 0 "${source_uid}" "${source_gid}"; then fail 'layout self-test accepted mismatched sudo-builder group'; fi
  if script_source_metadata_is_trusted "${source_uid}" "${source_gid}" 775 0 "${source_uid}" "${source_gid}"; then fail 'layout self-test accepted writable sudo-builder ancestor'; fi
  if script_source_metadata_is_trusted "${source_uid}" "${source_gid}" 755 0 "" ""; then fail 'layout self-test accepted direct-root user source without sudo provenance'; fi
  if script_source_metadata_is_trusted "${source_uid}" "${source_gid}" 755 0 'not-a-uid' "${source_gid}"; then fail 'layout self-test accepted malformed sudo provenance'; fi
  if script_source_metadata_is_trusted "${source_uid}" "${source_gid}" 755 0 "${source_uid}" 'not-a-gid'; then fail 'layout self-test accepted malformed sudo group provenance'; fi
  # This must create the nested destination before tar receives it. Keeping the
  # destination absent makes this regression fail if extract_jxl_debs loses its
  # mkdir, without downloading or unpacking a real dependency.
  jxl_fixture_source="${test_root}/jxl-fixture-source"
  jxl_fixture_archive="${test_root}/jxl-fixture.tar"
  jxl_fixture_destination="${test_root}/jxl-extraction/work/debs"
  mkdir -- "${jxl_fixture_source}"
  printf 'fixture\n' >"${jxl_fixture_source}/fixture.txt"
  tar --create --file "${jxl_fixture_archive}" --directory "${jxl_fixture_source}" fixture.txt
  extract_jxl_debs "${jxl_fixture_archive}" "${jxl_fixture_destination}" || fail 'layout self-test could not prepare fresh libjxl extraction destination'
  [[ -f "${jxl_fixture_destination}/fixture.txt" ]] || fail 'layout self-test did not extract into prepared libjxl destination'
  runpath_fixture_source="${test_root}/runpath-fixture.c"
  runpath_fixture_binary="${test_root}/runpath-fixture"
  printf '%s\n' 'int main(void) { return 0; }' >"${runpath_fixture_source}"
  gcc "${runpath_fixture_source}" -Wl,-rpath,"${LIBRAW_LIB_DIR}" -Wl,-rpath,"${JXL_LIB_DIR}" -o "${runpath_fixture_binary}"
  verify_runpath_contains "${runpath_fixture_binary}" "${LIBRAW_LIB_DIR}" "${JXL_LIB_DIR}" || fail 'layout self-test could not inspect final RUNPATH contract'
  verify_runpath_excludes "${runpath_fixture_binary}" "${test_root}/stage" || fail 'layout self-test could not reject a staged RUNPATH'
  if verify_runpath_excludes "${runpath_fixture_binary}" "${LIBRAW_LIB_DIR}"; then
    fail 'layout self-test accepted a forbidden RUNPATH entry'
  fi
  stage="$(create_stage "${parent}")"
  mkdir -p -- "${stage}/prefix/${STACK_IDENTITY}/bin" "${stage}/prefix/${STACK_IDENTITY}/lib/x86_64-linux-gnu" \
    "${stage}/prefix/libjxl-${JXL_VERSION}/usr/lib/x86_64-linux-gnu" "${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu"
  # shellcheck disable=SC2016
  # The fixture needs literal script parameters.
  printf '%s\n' '#!/bin/bash' 'case "${1:-}" in --version) if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_VIPS_VERSION:-0}" == "1" ]]; then printf "unexpected-vips-version\n"; else printf "vips-8.18.5\n"; fi;; --vips-config) printf "JXL load/save\n"; if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF:-0}" != "1" ]]; then printf "TIFF load/save\n"; fi; printf "RAW libraw_r enabled\n";; -l) case "${2:-}" in foreign) printf "dcrawload\n"; if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF:-0}" != "1" ]]; then printf "tiffload\n"; fi;; dzsave) [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM:-0}" != "1" ]] || exit 1; printf "dzsave\n";; *) exit 1;; esac;; avg) if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF_SMOKE:-0}" == "1" || ( "${CARLINA_MEDIA_STACK_LAYOUT_BAD_BIGTIFF_SMOKE:-0}" == "1" && "${2:-}" == *"/bigtiff.tif"* ) ]]; then exit 1; fi; printf "127.000000\n";; copy) if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF_SMOKE:-0}" == "1" || ( "${CARLINA_MEDIA_STACK_LAYOUT_BAD_BIGTIFF_SMOKE:-0}" == "1" && "${2:-}" == *"/bigtiff.tif"* ) || "$#" != "3" ]]; then exit 1; fi; printf "fixture\n" >"$3";; dzsave) [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM_SMOKE:-0}" != "1" ]] || exit 1; mkdir -p -- "$3/tiles"; if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM_INFO_DIMENSIONS:-0}" == "1" ]]; then dimensions="\"width\":1,\"height\":1"; else dimensions="\"width\":512,\"height\":512"; fi; printf "%s\n" "{\"@context\":\"http://iiif.io/api/image/3/context.json\",\"type\":\"ImageService3\",${dimensions},\"tiles\":[{\"width\":256,\"scaleFactors\":[1,2]}]}" >"$3/info.json"; for tile in 00 01 02 03 04; do printf "fixture\n" >"$3/tiles/${tile}.jpg"; done;; *) exit 1;; esac' >"${stage}/prefix/${STACK_IDENTITY}/bin/carlina-vips"
  # shellcheck disable=SC2016
  # The fixture needs literal script parameters.
  printf '%s\n' '#!/bin/bash' 'case "${1:-}" in --inspection-contract|--inspection-json-v1|--image-facts-contract|--image-facts-json-v1|--jpeg-crop-render-contract|--jpeg-crop-render-json-v1) exec "$(dirname -- "$0")/carlina-vipsheader-fields" "$@";; --version) printf "vips-8.18.5\n";; -f) case "${2:-}" in width|height) if [[ "${3:-}" == *.jpg ]]; then printf "256\n"; elif [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF_SMOKE:-0}" == "1" ]]; then printf "2\n"; else printf "1\n"; fi;; *) exit 1;; esac;; *) exit 1;; esac' >"${stage}/prefix/${STACK_IDENTITY}/bin/carlina-vipsheader"
  # shellcheck disable=SC2016 # The fixture needs literal script parameters.
  printf '%s\n' '#!/bin/bash' 'case "${1:-}" in --inspection-contract) if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_HEADER_CONTRACT:-0}" == "1" ]]; then printf "obsolete\n"; else printf "libvips-inspection-header-v1\n"; fi;; --image-facts-contract) if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_IMAGE_FACTS_CONTRACT:-0}" == "1" ]]; then printf "obsolete\n"; else printf "libvips-image-facts-v1\n"; fi;; --jpeg-crop-render-contract) if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_JPEG_CROP_RENDER_CONTRACT:-0}" == "1" ]]; then printf "obsolete\n"; else printf "libvips-jpeg-crop-render-v1\n"; fi;; *) exit 1;; esac' >"${stage}/prefix/${STACK_IDENTITY}/bin/carlina-vipsheader-fields"
  # shellcheck disable=SC2016 # Parameters belong to the generated fixture.
  printf '%s\n' '#!/bin/bash' 'if [[ "${CARLINA_MEDIA_STACK_LAYOUT_BAD_CAPTURE_METADATA:-0}" == "1" ]]; then contract="obsolete"; else contract="libraw-exif-capture-v1"; fi; printf "{\"version\":\"0.22.2\",\"version_number\":2202,\"capabilities\":0,\"zlib\":false,\"jpeg\":false,\"dngsdk\":false,\"rawspeed\":false,\"x3ftools\":false,\"capture_metadata_contract\":\"${contract}\"}\n"' >"${stage}/prefix/${STACK_IDENTITY}/bin/carlina-libraw-capabilities"
  printf '%s\n' '#!/bin/bash' 'exit 0' >"${stage}/prefix/${STACK_IDENTITY}/bin/vips"
  printf '%s\n' '#!/bin/bash' 'exit 0' >"${stage}/prefix/${STACK_IDENTITY}/bin/vipsheader"
  printf 'x\n' >"${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu/libraw_r.so"
  chmod 0755 -- "${stage}/prefix/${STACK_IDENTITY}/bin/"*
  harden_stage_tree "${stage}" || fail 'layout self-test could not harden staged stack'
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_VIPS_VERSION=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted an early invalid vips version after later runtime checks succeeded'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_CAPTURE_METADATA=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted an obsolete RAW capture metadata helper'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_HEADER_CONTRACT=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted an obsolete header inspection helper'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_IMAGE_FACTS_CONTRACT=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted an obsolete image facts helper'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_JPEG_CROP_RENDER_CONTRACT=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted an obsolete JPEG crop render helper'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted a stack without TIFF support'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_TIFF_SMOKE=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted a stack that listed TIFF but could not decode it'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_BIGTIFF_SMOKE=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted a stack that could not decode BigTIFF'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM=1 verify_stage_layout "${stage}"; then
    fail 'layout self-test accepted TIFF support without the dzsave operation'
  fi
  if CARLINA_MEDIA_STACK_LAYOUT_BAD_DEEP_ZOOM_INFO_DIMENSIONS=1 verify_stage_layout "${stage}" >/dev/null 2>&1; then
    fail 'layout self-test accepted malformed IIIF3 dimensions after JPEG validation'
  fi
  # An interrupted probe can leave only a private direct child of the parent.
  # It must neither poison a later root qualification nor be deleted by it.
  leaked_probe="$(mktemp -d "${parent}/${TIFF_SMOKE_PREFIX}leaked.XXXXXXXX")" || fail 'layout self-test could not create leaked TIFF smoke scratch'
  tiff_smoke_scratch_is_secure "${leaked_probe}" "${parent}" || fail 'layout self-test created unsafe TIFF smoke scratch'
  printf 'leaked probe fixture\n' >"${leaked_probe}/sentinel"
  chmod 0600 -- "${leaked_probe}/sentinel"
  verify_stage_layout "${stage}" || fail 'layout self-test could not verify complete staged stack'
  [[ -f "${leaked_probe}/sentinel" && ! -L "${leaked_probe}/sentinel" ]] || fail 'layout self-test modified leaked TIFF smoke scratch'
  verify_stage_layout "${stage}" &
  first_verify=$!
  verify_stage_layout "${stage}" &
  second_verify=$!
  if ! wait "${first_verify}"; then
    fail 'layout self-test could not concurrently verify the first TIFF probe'
  fi
  if ! wait "${second_verify}"; then
    fail 'layout self-test could not concurrently verify the second TIFF probe'
  fi
  smoke_scratch_entries=("${parent}/${TIFF_SMOKE_PREFIX}"*)
  [[ "${#smoke_scratch_entries[@]}" == "1" && "${smoke_scratch_entries[0]}" == "${leaked_probe}" ]] || fail 'layout self-test left TIFF smoke scratch or touched the leaked scratch'
  deep_zoom_scratch_entries=("${parent}/${DEEP_ZOOM_SMOKE_PREFIX}"*)
  [[ "${#deep_zoom_scratch_entries[@]}" == "1" && "${deep_zoom_scratch_entries[0]}" == "${parent}/${DEEP_ZOOM_SMOKE_PREFIX}*" ]] || fail 'layout self-test left deep zoom smoke scratch'
  if compgen -G "${stage}/${TIFF_SMOKE_PREFIX}*" >/dev/null; then
    fail 'layout self-test placed TIFF smoke scratch inside the immutable stack root'
  fi
  if compgen -G "${stage}/${DEEP_ZOOM_SMOKE_PREFIX}*" >/dev/null; then
    fail 'layout self-test placed deep zoom smoke scratch inside the immutable stack root'
  fi
  rm -rf --one-file-system -- "${leaked_probe}"
  if tree_has_noncanonical_payload_mode "${stage}/prefix"; then
    fail 'layout self-test did not normalize payload modes under the fixed umask'
  fi
  for executable in carlina-vips carlina-vipsheader carlina-vipsheader-fields carlina-libraw-capabilities vips vipsheader; do
    [[ "$(stat --format='%a' -- "${stage}/prefix/${STACK_IDENTITY}/bin/${executable}")" == "755" ]] || fail 'layout self-test did not make runtime executable world-traversable'
  done
  [[ "$(stat --format='%a' -- "${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu/libraw_r.so")" == "644" ]] || fail 'layout self-test did not normalize non-executable payload mode'
  trace_file="${test_root}/durability.trace"
  : >"${trace_file}"
  CARLINA_MEDIA_STACK_DURABILITY_TRACE_FILE="${trace_file}" sync_stage_payload "${stage}" "${parent}" || fail 'layout self-test could not durably sync nested staged payload'
  local nested_file_line nested_directory_line prefix_directory_line root_directory_line
  nested_file_line="$(grep -Fnx -- "file:prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu/libraw_r.so" "${trace_file}" | cut -d: -f1)" || fail 'layout self-test did not fsync nested regular payload'
  nested_directory_line="$(grep -Fnx -- "directory:prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu" "${trace_file}" | cut -d: -f1)" || fail 'layout self-test did not fsync nested payload directory'
  prefix_directory_line="$(grep -Fnx -- 'directory:prefix' "${trace_file}" | cut -d: -f1)" || fail 'layout self-test did not fsync payload root directory'
  root_directory_line="$(grep -Fnx -- 'directory:.' "${trace_file}" | cut -d: -f1)" || fail 'layout self-test did not fsync staged root before receipt'
  (( nested_file_line < nested_directory_line && nested_directory_line < prefix_directory_line && prefix_directory_line < root_directory_line )) || fail 'layout self-test durability order was not child-first'
  write_stack_manifest "${stage}" || fail 'layout self-test could not write receipt'
  verify_existing_stack "${stage}" || fail 'layout self-test did not recognize exact stack'
  chmod 0700 -- "${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu"
  if verify_existing_stack "${stage}"; then fail 'layout self-test accepted a restrictive runtime-library directory'; fi
  chmod 0755 -- "${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu"
  chmod 0600 -- "${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu/libraw_r.so"
  if verify_existing_stack "${stage}"; then fail 'layout self-test accepted a restrictive regular payload mode'; fi
  chmod 0644 -- "${stage}/prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu/libraw_r.so"
  chmod 0777 -- "${stage}/prefix"
  if verify_existing_stack "${stage}"; then fail 'layout self-test accepted writable tree'; fi
  chmod 0755 -- "${stage}/prefix"
  ln -s /dev/null "${stage}/prefix/unsafe-link"
  if verify_existing_stack "${stage}"; then fail 'layout self-test accepted symlink descendant'; fi
  rm -- "${stage}/prefix/unsafe-link"
  mkfifo "${stage}/prefix/unsafe-pipe"
  if verify_existing_stack "${stage}"; then fail 'layout self-test accepted special-file descendant'; fi
  rm -- "${stage}/prefix/unsafe-pipe"
  chmod 0600 -- "${stage}/${STACK_MANIFEST_NAME}"
  verify_existing_stack "${stage}" || fail 'layout self-test could not restore exact stack'
  publish_stage_root "${stage}" "${final}" "${parent}" || fail 'layout self-test could not publish staged root'
  [[ ! -e "${stage}" && -d "${final}" ]] || fail 'layout self-test left stage after publication'
  verify_existing_stack "${final}" || fail 'layout self-test published an invalid final root'
  failed_stage="$(create_stage "${parent}")"
  failed_final="${parent}/durability-fault-final"
  cp -a -- "${final}/prefix" "${failed_stage}/"
  chmod 0755 -- "${failed_stage}" "${failed_stage}/prefix"
  verify_stage_layout "${failed_stage}" || fail 'layout self-test could not prepare durability-fault stage'
  ln -s /dev/null "${failed_stage}/prefix/late-unsafe-link"
  if sync_stage_payload "${failed_stage}" "${parent}" >/dev/null 2>&1; then
    fail 'layout self-test followed a symlink added after qualification'
  fi
  rm -- "${failed_stage}/prefix/late-unsafe-link"
  mkfifo "${failed_stage}/prefix/late-unsafe-pipe"
  if sync_stage_payload "${failed_stage}" "${parent}" >/dev/null 2>&1; then
    fail 'layout self-test accepted a special node added after qualification'
  fi
  rm -- "${failed_stage}/prefix/late-unsafe-pipe"
  verify_stage_layout "${failed_stage}" || fail 'layout self-test could not restore durability-fault stage'
  if CARLINA_MEDIA_STACK_DURABILITY_FAULT_PATH="file:prefix/libraw-${LIBRAW_VERSION}/lib/x86_64-linux-gnu/libraw_r.so" sync_stage_payload "${failed_stage}" "${parent}" >/dev/null 2>&1 && write_stack_manifest "${failed_stage}" && publish_stage_root "${failed_stage}" "${failed_final}" "${parent}"; then
    fail 'layout self-test accepted an injected nested-payload durability fault'
  fi
  [[ ! -e "${failed_stage}/${STACK_MANIFEST_NAME}" && ! -e "${failed_final}" && ! -L "${failed_final}" ]] || fail 'layout self-test published or trusted a durability-fault stage'
  if verify_existing_stack "${failed_stage}"; then
    fail 'layout self-test trusted a stage after durability failure'
  fi
  cleanup_stage "${failed_stage}" "${parent}" || fail 'layout self-test could not clean durability-fault stage'
  blocked="$(create_stage "${parent}")"
  cp -a -- "${final}/." "${blocked}"
  chmod 0755 -- "${blocked}"
  verify_existing_stack "${blocked}" || fail 'layout self-test could not prepare a publish-conflict stage'
  if publish_stage_root "${blocked}" "${final}" "${parent}"; then
    fail 'layout self-test replaced an existing final root'
  else
    publish_status=$?
    [[ "${publish_status}" == "${MEDIA_STACK_INTERNAL_PUBLISH_CONFLICT}" ]] || fail 'layout self-test did not report a no-replace publish conflict'
  fi
  [[ -d "${blocked}" && ! -L "${blocked}" ]] || fail 'layout self-test removed stage after failed publication'
  cleanup_stage "${blocked}" "${parent}" || fail 'layout self-test could not clean failed publication stage'
  cleanup_only="$(create_stage "${parent}")"
  cleanup_stage "${cleanup_only}" "${parent}" || fail 'layout self-test could not clean known failed stage'
  [[ ! -e "${cleanup_only}" ]] || fail 'layout self-test left failed stage'
  cleanup_only="$(create_stage "${parent}")"
  cleanup_abandoned_stages_in_parent "${parent}" || fail 'layout self-test could not clean a protected abandoned stage'
  [[ ! -e "${cleanup_only}" ]] || fail 'layout self-test left an abandoned protected stage'
  cleanup_only="${parent}/${STAGE_PREFIX}unsafe"
  mkdir --mode 0755 -- "${cleanup_only}"
  if cleanup_abandoned_stages_in_parent "${parent}"; then
    fail 'layout self-test cleaned an unsafe abandoned stage'
  fi
  [[ -d "${cleanup_only}" && ! -L "${cleanup_only}" ]] || fail 'layout self-test altered an unsafe abandoned stage'
  rm -rf --one-file-system -- "${cleanup_only}"
  cleanup_only="${parent}/${STAGE_PREFIX}symlink"
  ln -s -- "${parent}" "${cleanup_only}"
  if cleanup_abandoned_stages_in_parent "${parent}"; then
    fail 'layout self-test cleaned a symlinked abandoned stage'
  fi
  [[ -L "${cleanup_only}" ]] || fail 'layout self-test altered a symlinked abandoned stage'
  rm -f -- "${cleanup_only}"
  trap - EXIT
  rm -rf --one-file-system -- "${test_root}"
  printf 'build-media-stack layout self-test passed\n'
}

if [[ "${CARLINA_MEDIA_STACK_SELF_TEST:-0}" == "1" ]]; then
  [[ "$#" == 0 ]] || fail 'media-stack self-test accepts no arguments'
  CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST=1
  export CARLINA_MEDIA_STACK_LAYOUT_SELF_TEST
  run_layout_self_test
  exit 0
fi
if [[ "$#" == 1 && "$1" == "--verify" ]]; then
  [[ "${EUID}" == 0 ]] || fail 'pinned media-stack convergence requires root'
  if [[ ! -e "${EXEC_ROOT}" && ! -L "${EXEC_ROOT}" ]]; then
    printf 'media stack absent\n'
    exit "${MEDIA_STACK_EXIT_ABSENT}"
  fi
  if verify_existing_stack "${EXEC_ROOT}"; then
    printf 'media stack exact\n'
    exit "${MEDIA_STACK_EXIT_CREATED}"
  fi
  printf 'media stack conflict\n' >&2
  exit "${MEDIA_STACK_EXIT_CONFLICT}"
fi
[[ "$#" == 0 ]] || fail 'media-stack convergence accepts no arguments'
[[ "${EUID}" == 0 ]] || fail 'pinned media-stack convergence requires root'
[[ "$(uname -m)" == x86_64 ]] || fail 'the pinned media stack is x86_64-only'
is_canonical_absolute_path "${EXEC_ROOT}" && [[ "${EXEC_PARENT}" != "${EXEC_ROOT}" && "${EXEC_NAME}" != "." && "${EXEC_NAME}" != "/" ]] || fail 'media-stack root must be canonical and absolute'
prepare_secure_directory "${EXEC_PARENT}" 'media-stack parent'
cleanup_abandoned_stages || fail 'could not clean abandoned protected media-stack stages'

if [[ -e "${EXEC_ROOT}" || -L "${EXEC_ROOT}" ]]; then
  if ! verify_existing_stack "${EXEC_ROOT}"; then
    printf 'media stack conflict\n' >&2
    exit "${MEDIA_STACK_EXIT_BUILD_CONFLICT}"
  fi
  fsync_path "${EXEC_ROOT}" || fail 'could not resync exact media-stack root'
  fsync_path "${EXEC_PARENT}" || fail 'could not resync media-stack parent'
  printf 'media stack unchanged\n'
  exit "${MEDIA_STACK_EXIT_UNCHANGED}"
fi

assert_build_tools
assert_build_dependencies
require_free_space || fail 'media-stack preflight requires at least 1.5 GiB free space'
STAGE_DIR="$(create_stage "${EXEC_PARENT}")" || fail 'could not create protected media-stack stage'
trap cleanup_on_exit EXIT
build_stack
rm -rf --one-file-system -- "${STAGE_DIR}/.build"
harden_stage_tree "${STAGE_DIR}" || fail 'staged media stack did not meet immutable ownership contract'
verify_stage_layout "${STAGE_DIR}" || fail 'staged media stack failed runtime qualification'
sync_stage_payload "${STAGE_DIR}" "${EXEC_PARENT}" || fail 'could not durably sync staged media-stack payload'
write_stack_manifest "${STAGE_DIR}" || fail 'could not write media-stack receipt'
verify_existing_stack "${STAGE_DIR}" || fail 'staged media stack failed final receipt qualification'
publish_status=0
publish_stage_root "${STAGE_DIR}" "${EXEC_ROOT}" "${EXEC_PARENT}" || publish_status=$?
if (( publish_status != 0 )); then
  if (( publish_status == MEDIA_STACK_INTERNAL_PUBLISH_CONFLICT )); then
    printf 'media stack conflict\n' >&2
    exit "${MEDIA_STACK_EXIT_BUILD_CONFLICT}"
  fi
  fail 'media-stack publication was not durable'
fi
STAGE_DIR=""
trap - EXIT
printf 'media stack created\n'
exit "${MEDIA_STACK_EXIT_CREATED}"
