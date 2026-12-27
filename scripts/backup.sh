#!/usr/bin/env bash
# Copy the gallery into a folder: its database, the photos uploaded to it, the
# previews and the key that protects saved passwords. The gallery keeps running.
# Another run with the same folder brings the copy up to date and transfers only
# what is new.
#
#   scripts/backup.sh /mnt/backup/gallery
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "Usage: scripts/backup.sh FOLDER" >&2
  exit 2
fi
mkdir -p -m 0700 "$1"
folder=$(cd "$1" && pwd)
if [[ ! -e "$folder/database.dump" && -n $(ls -A "$folder") ]]; then
  echo "$folder holds something else. Choose an empty folder." >&2
  exit 1
fi
cd "$(dirname "$0")/.."

# Every gallery has its own key. Without this check, a gallery that was lost and
# set up again would replace the good copy with its own empty state.
key="$folder/data/credential.key"
if [[ -e "$key" ]] && ! docker compose exec -T gallery cat /data/credential.key | cmp --silent - "$key"; then
  echo "$folder holds the backup of another gallery. Choose another folder." >&2
  exit 1
fi

# Status 24 only says that a file was deleted while rsync was reading.
copy() {
  docker compose run --rm -T --no-deps --user 0:0 --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
    --volume "$folder:/backup:z" --entrypoint rsync gallery \
    --archive --exclude=/uploads --chown="$(id -u):$(id -g)" "$@" /data/ /backup/data/ || [[ $? == 24 ]]
}

umask 077
trap 'rm -f "$folder/database.dump.new"' EXIT

# Somebody can add photos or delete some for good while this runs. The files are
# therefore copied before and after the database, so that every photo it names is
# in the copy. Files that the gallery no longer had before all this are not needed
# by the new database, but by the old one, so they go at the very end.
echo "Copying photos and previews..."
gone=$(copy --dry-run --delete --out-format='%i|%n' | sed -n 's/^\*deleting *|//p' | grep -v '/$' || true)
copy
echo "Copying the database..."
docker compose exec -T database pg_dump --username=gallery --format=custom gallery > "$folder/database.dump.new"
copy
mv "$folder/database.dump.new" "$folder/database.dump"
if [[ -n $gone ]]; then
  copy --files-from=- --delete-missing-args <<< "$gone"
fi
echo "The backup is in $folder. It contains saved passwords and their key, so keep it private."
