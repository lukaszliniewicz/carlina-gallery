#!/usr/bin/env bash
# Pack what somebody needs on their server into an archive: the Compose file and
# the scripts for backups. The programs themselves are in the images.
#
#   scripts/release-archive.sh carlina-gallery.tar.gz
set -euo pipefail

archive=$(realpath "$1")
cd "$(dirname "$0")/.."
tar --create --gzip --file "$archive" --owner=0 --group=0 --numeric-owner --transform='s,^,carlina-gallery/,' \
  compose.yaml scripts/backup.sh scripts/restore.sh LICENSE
