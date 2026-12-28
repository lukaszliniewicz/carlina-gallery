#!/bin/bash
# Reads and renders photos inside an image of the gallery, with the programs and libraries
# that people get, among them those that read RAW and HEIF, and asks the program for
# search by meaning.
#
#   scripts/test-image.sh IMAGE [MODELS]
#
# MODELS is the folder with the files that scripts/make_search_model.py makes. Without
# it, the tests use two tiny models of their own.
set -euo pipefail
cd "$(dirname "$0")/.."

folder=$(mktemp --directory)
trap 'rm -r "$folder"' EXIT
chmod 0755 "$folder"
for package in media searchmodel; do
  CGO_ENABLED=0 go test -c -tags integration -o "$folder/$package.test" "./internal/$package"
done
models=()
[ $# -lt 2 ] || models=(--volume "$(realpath "$2"):/models:ro" --env CARLINA_SEARCH_MODEL=/models)

# The image has no HEIF encoder to make a test file.
docker run --rm --user 0:0 --workdir /tmp --volume "$folder:/test:ro" \
  --volume "$PWD/internal/media:/media:ro" \
  --env CARLINA_PREVIEW_TEST_ENABLED=1 \
  --env CARLINA_DEEP_ZOOM_TEST_ENABLED=1 \
  --env CARLINA_DEEP_ZOOM_TEST_VIPS=/usr/local/bin/vips \
  --env CARLINA_TEST_VIPS_COMMAND=/usr/local/bin/vips \
  --env CARLINA_TEST_VIPSHEADER_COMMAND=/usr/local/bin/carlina-vipsheader-fields \
  "${models[@]}" --entrypoint sh "$1" -c 'apt-get update -qq &&
    apt-get install -qq --no-install-recommends libheif-plugin-x265 &&
    runuser -u gallery -- /test/media.test -test.v &&
    runuser -u gallery -- /test/searchmodel.test -test.v'
