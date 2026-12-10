#!/bin/sh
# Creates grafana_reader, a read-only login for the Grafana "fence" data
# source. The fence schema comes from fence-migrate (profile gateway), so
# without it there is nothing to grant yet: the script says so and exits 0.
# Safe to run again: make -C deploy/observability db-reader.
set -eu

for _ in $(seq 30); do
  if [ "$(psql -tAc "SELECT count(*) FROM pg_namespace WHERE nspname = 'fence'")" = "1" ]; then
    break
  fi
  sleep 2
done
if [ "$(psql -tAc "SELECT count(*) FROM pg_namespace WHERE nspname = 'fence'")" != "1" ]; then
  echo "schema fence does not exist yet; start the gateway profile and run make -C deploy/observability db-reader"
  exit 0
fi

psql -v ON_ERROR_STOP=1 -v pwd="$GRAFANA_DB_PASSWORD" <<'SQL'
SELECT format('CREATE ROLE grafana_reader LOGIN PASSWORD %L', :'pwd')
 WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'grafana_reader') \gexec
ALTER ROLE grafana_reader LOGIN PASSWORD :'pwd';
ALTER ROLE grafana_reader SET default_transaction_read_only = on;
ALTER ROLE grafana_reader SET statement_timeout = '10s';
SELECT format('GRANT CONNECT ON DATABASE %I TO grafana_reader', current_database()) \gexec
GRANT USAGE ON SCHEMA fence TO grafana_reader;
GRANT SELECT ON fence.ttl_recommendation, fence.hold_histogram, fence.fence_violation,
                fence.outbox_event, fence.config_version, fence.meta TO grafana_reader;
SQL
echo "grafana_reader is ready"
