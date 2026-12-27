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

# The database comes first. A photo that arrives after this is in the copy
# without being used, while the other order could lack a photo that is needed.
echo "Copying the database..."
umask 077
trap 'rm -f "$folder/database.dump.new"' EXIT
docker compose exec -T database pg_dump --username=gallery --format=custom gallery > "$folder/database.dump.new"

echo "Copying photos and previews..."
docker compose run --rm -T --no-deps --user 0:0 --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
  --volume "$folder:/backup:z" --entrypoint rsync gallery \
  --archive --delete --delete-excluded --exclude=/uploads --chown="$(id -u):$(id -g)" /data/ /backup/data/

mv "$folder/database.dump.new" "$folder/database.dump"
echo "The backup is in $folder. It contains saved passwords and their key, so keep it private."
