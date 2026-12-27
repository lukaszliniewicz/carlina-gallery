FROM postgres:16-bookworm

USER root

RUN apt-get update \
    && apt-get install --no-install-recommends --yes \
        postgresql-16-pgvector \
        postgresql-16-postgis-3 \
    && rm -rf /var/lib/apt/lists/*

COPY --chown=root:root dev/init-db.sql /docker-entrypoint-initdb.d/10-carlina-init.sql
