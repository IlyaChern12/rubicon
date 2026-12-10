#!/bin/sh
# Streaming replica without Patroni: clone the primary once, then run as a
# hot standby. Promotion is manual (bench/faults/pg-promote.sh).
set -eu

if [ ! -s "$PGDATA/PG_VERSION" ]; then
  until pg_isready -q -h "$PRIMARY_HOST" -p 5432; do
    echo "waiting for $PRIMARY_HOST"
    sleep 1
  done
  mkdir -p "$PGDATA"
  chown postgres:postgres "$PGDATA"
  chmod 700 "$PGDATA"
  # -R writes primary_conninfo and standby.signal.
  PGPASSWORD="$REPLICATION_PASSWORD" gosu postgres \
    pg_basebackup -h "$PRIMARY_HOST" -U replicator -D "$PGDATA" -R -X stream --checkpoint=fast
fi

exec gosu postgres postgres -c hot_standby=on "$@"
