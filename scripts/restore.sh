#!/usr/bin/env bash
# Bring back a gallery that scripts/backup.sh copied. This works only while the
# gallery has no account yet, so that it can never overwrite one in use.
#
#   scripts/restore.sh /mnt/backup/gallery
set -euo pipefail

if [[ $# -ne 1 || ! -f "$1/database.dump" || ! -f "$1/data/credential.key" ]]; then
  echo "Usage: scripts/restore.sh FOLDER, where FOLDER was written by scripts/backup.sh" >&2
  exit 2
fi
folder=$(cd "$1" && pwd)
cd "$(dirname "$0")/.."

query() {
  docker compose exec -T database psql --username=postgres --dbname=gallery --quiet --no-align --tuples-only \
    --set=ON_ERROR_STOP=1 --command="$1"
}

docker compose stop gallery
docker compose up --detach --wait database
# Nothing is replaced unless the database has said that there is no account.
people=unknown
if started=$(query "SELECT to_regclass('carlina.users') IS NOT NULL"); then
  if [[ $started == f ]]; then
    people=0
  elif [[ $started == t ]]; then
    people=$(query "SELECT count(*) FROM carlina.users") || people=unknown
  fi
fi
if [[ ! $people =~ ^[0-9]+$ ]]; then
  docker compose up --detach gallery
  echo "The database did not say whether this gallery has an account, so nothing was restored. Try again." >&2
  exit 1
fi
if [[ $people != 0 ]]; then
  docker compose up --detach --wait gallery
  echo "This gallery is already in use, so nothing was restored." >&2
  echo "Restore into a new one: set another COMPOSE_PROJECT_NAME and GALLERY_PORT in .env." >&2
  exit 1
fi

echo "Restoring photos and previews..."
owner=$(docker compose run --rm -T --no-deps --entrypoint sh gallery -c 'echo "$(id -u):$(id -g)"')
docker compose run --rm -T --no-deps --user 0:0 --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
  --volume "$folder:/backup:ro,z" --entrypoint rsync gallery \
  --archive --chown="$owner" /backup/data/ /data/

# The database comes last and either completely or not at all. If anything goes
# wrong before, the gallery still has no account and this can be repeated.
echo "Restoring the database..."
query "DROP SCHEMA IF EXISTS carlina CASCADE"
docker compose exec -T database pg_restore --username=postgres --dbname=gallery --exit-on-error --single-transaction \
  < "$folder/database.dump"

docker compose up --detach --wait
echo "The gallery is back."
