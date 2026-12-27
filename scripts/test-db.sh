#!/usr/bin/env bash
# Runs the Go tests, including those that need PostgreSQL, against a throwaway
# server in Docker. Arguments are passed on to "go test":
#
#   scripts/test-db.sh ./...
#   scripts/test-db.sh -run Album ./internal/catalog
#
# Set CARLINA_TEST_POSTGRES_URL to use a test server that is already running.
# Its role must be a superuser. The tests create and drop databases on it, so
# never point this at a server with real data.
set -euo pipefail
cd "$(dirname "$0")/.."

if [[ -z "${CARLINA_TEST_POSTGRES_URL:-}" ]]; then
  image="$(docker build --quiet --file dev/postgres.Dockerfile .)"
  # Nothing here has to survive a crash, so the data lives in memory.
  container="$(docker run --detach --rm --publish 127.0.0.1::5432 \
    --tmpfs /var/lib/postgresql/data:rw,size=3g --shm-size 512m \
    --env POSTGRES_HOST_AUTH_METHOD=trust "$image" \
    postgres -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
    -c max_connections=400 -c max_locks_per_transaction=256 -c shared_buffers=256MB)"
  trap 'docker rm --force "$container" >/dev/null' EXIT
  # The image prepares itself without a network port, so an answer on the port
  # means that it is done.
  for _ in {1..60}; do
    docker exec "$container" pg_isready --quiet --host 127.0.0.1 --username postgres && break
    sleep 1
  done
  address="$(docker port "$container" 5432/tcp | head -n 1)"
  export CARLINA_TEST_POSTGRES_URL="postgres://postgres@${address}/postgres?sslmode=disable"
fi

go test -count=1 -tags=integration "$@"
