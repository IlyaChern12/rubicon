#!/bin/sh
# Applies the Up sections of the goose migrations in /migrations (sql/migrations
# of the repository) in version order, each in its own transaction, and
# records applied versions so that a restart of the stand does not re-run them.
# Until sql/migrations has files this does nothing. Migrations marked
# "-- +goose NO TRANSACTION" are not supported here.
set -eu

export PGHOST="${PGHOST:-postgres-primary}" PGDATABASE="${PGDATABASE:-demo}"
psql_() { psql -X -v ON_ERROR_STOP=1 -q "$@"; }

until pg_isready -q; do sleep 1; done

psql_ -c "CREATE SCHEMA IF NOT EXISTS stand" -c "CREATE TABLE IF NOT EXISTS stand.migrations (
  version bigint PRIMARY KEY,
  name text NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now())"

found=0
for f in $(find /migrations -maxdepth 1 -name '[0-9]*.sql' | sort); do
  found=1
  name=$(basename "$f")
  version=$(echo "$name" | sed -E 's/^0*([0-9]+).*/\1/')
  applied=$(psql_ -tA -c "SELECT 1 FROM stand.migrations WHERE version = $version")
  if [ "$applied" = "1" ]; then
    continue
  fi
  echo "applying $name"
  # Keep the text between "-- +goose Up" and "-- +goose Down"; statement
  # markers are comments to psql, which splits on semicolons outside $$ itself.
  awk '/^-- \+goose Up/{up=1; next} /^-- \+goose Down/{up=0} up' "$f" \
    | { cat; echo "INSERT INTO stand.migrations (version, name) VALUES ($version, '$name');"; } \
    | psql_ --single-transaction -f -
done
[ "$found" = 1 ] || echo "no migrations in /migrations"
