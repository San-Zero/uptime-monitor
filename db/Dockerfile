# PostgreSQL 18 with TimescaleDB and PGMQ (ADR 0001 and ADR 0002).
#
# Both versions are pinned by digest, because a tag can be moved to other
# content. When upgrading, change the tag and the digest together, and test the
# two extensions together again.
FROM ghcr.io/pgmq/pg18-pgmq:v1.13.2@sha256:b13bdbe173273d10001549ac711e8fff81e503b5987c96066e055471f21b2440 AS pgmq

FROM timescale/timescaledb:2.32.3-pg18@sha256:4deb92527e98e7d694a5726f8a667d9ab40f04f8e38c3dc7f8c778f5cad430e9

# PGMQ is SQL only, so its files work here although this image is Alpine and the
# other one is Debian. The migrations run CREATE EXTENSION pgmq.
COPY --from=pgmq /usr/share/postgresql/18/extension/pgmq* /usr/local/share/postgresql/extension/
