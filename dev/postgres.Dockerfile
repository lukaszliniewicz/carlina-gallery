FROM postgres:18-trixie

USER root

RUN apt-get update \
    && apt-get install --no-install-recommends --yes \
        postgresql-18-pgvector \
        postgresql-18-postgis-3 \
    && rm -rf /var/lib/apt/lists/*

COPY --chown=root:root dev/init-db.sql /docker-entrypoint-initdb.d/10-carlina-init.sql
