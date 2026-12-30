# PostgreSQL with the extensions for maps and for search by meaning.
FROM postgres:18-trixie
RUN apt-get update \
    && apt-get install --no-install-recommends --yes \
      postgresql-18-pgvector postgresql-18-postgis-3 \
    && rm -rf /var/lib/apt/lists/*
COPY docker/init-database.sql /docker-entrypoint-initdb.d/10-gallery.sql

# The gallery connects through the socket only, which other containers share as
# a volume. The base image wants a password for connections over a network, and
# there are none.
ENV POSTGRES_HOST_AUTH_METHOD=trust
LABEL org.opencontainers.image.source=https://github.com/lukaszliniewicz/carlina-gallery \
    org.opencontainers.image.description="The database of Carlina Gallery"
CMD ["postgres", "-c", "listen_addresses="]

# While the database is being created, a temporary server already answers. The
# real one is the container's first process.
HEALTHCHECK --interval=30s --timeout=5s --start-period=5m --start-interval=1s \
  CMD grep --quiet postgres /proc/1/comm && psql --quiet --username=gallery --command="SELECT 1" > /dev/null
