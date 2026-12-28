#!/bin/bash
# Reads and renders photos inside an image of the gallery, with the programs and libraries
# that people get, among them those that read RAW and HEIF.
#
#   scripts/test-image.sh IMAGE
set -euo pipefail
cd "$(dirname "$0")/.."

folder=$(mktemp --directory)
trap 'rm -r "$folder"' EXIT
chmod 0755 "$folder"
CGO_ENABLED=0 go test -c -tags integration -o "$folder/media.test" ./internal/media

# The image has no HEIF encoder to make a test file.
docker run --rm --user 0:0 --workdir /tmp --volume "$folder:/test:ro" \
  --env CARLINA_PREVIEW_TEST_ENABLED=1 \
  --env CARLINA_DEEP_ZOOM_TEST_ENABLED=1 \
  --env CARLINA_DEEP_ZOOM_TEST_VIPS=/usr/local/bin/vips \
  --env CARLINA_TEST_VIPS_COMMAND=/usr/local/bin/vips \
  --env CARLINA_TEST_VIPSHEADER_COMMAND=/usr/local/bin/carlina-vipsheader-fields \
  --entrypoint sh "$1" -c 'apt-get update -qq &&
    apt-get install -qq --no-install-recommends libheif-plugin-x265 &&
    runuser -u gallery -- /test/media.test -test.v'
