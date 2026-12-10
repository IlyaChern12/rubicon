#!/bin/sh
# Roles of the stand. Passwords come from the environment and are passed to
# psql as variables, so quoting is done by psql (:'name'), not by the shell.
set -eu

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  -v replication_password="$REPLICATION_PASSWORD" \
  -v owner_password="$RUBICON_OWNER_PASSWORD" \
  -v gateway_password="$RUBICON_GATEWAY_PASSWORD" \
  -v control_password="$RUBICON_CONTROL_PASSWORD" \
  -v exporter_password="$RUBICON_EXPORTER_PASSWORD" \
  -v auditor_password="$RUBICON_AUDITOR_PASSWORD" \
  -v app_inventory_password="$APP_INVENTORY_PASSWORD" \
  -v app_billing_password="$APP_BILLING_PASSWORD" \
  -v app_manual_password="$APP_MANUAL_PASSWORD" \
  -v demo_admin_password="$DEMO_ADMIN_PASSWORD" \
  -v pgbouncer_auth_password="$PGBOUNCER_AUTH_PASSWORD" <<'SQL'
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD :'replication_password';

-- Roles from docs/contracts.md, section 8. The fence schema itself comes
-- from sql/migrations, applied by the fence-migrate service as rubicon_owner.
CREATE ROLE rubicon_owner    LOGIN PASSWORD :'owner_password';
CREATE ROLE rubicon_gateway  LOGIN PASSWORD :'gateway_password';
CREATE ROLE rubicon_control  LOGIN PASSWORD :'control_password';
CREATE ROLE rubicon_exporter LOGIN PASSWORD :'exporter_password';
CREATE ROLE rubicon_auditor  LOGIN PASSWORD :'auditor_password';

-- Application roles: no rights on fence, only on their own tables.
CREATE ROLE app_inventory LOGIN PASSWORD :'app_inventory_password';
CREATE ROLE app_billing   LOGIN PASSWORD :'app_billing_password';
-- The manual fencing reference is a baseline outside Rubicon and gets its
-- own role, so protection rules for app_inventory never apply to it.
CREATE ROLE app_manual    LOGIN PASSWORD :'app_manual_password';

-- Owner of the demo tables; the checker resets and reads them as this role.
CREATE ROLE demo_admin LOGIN PASSWORD :'demo_admin_password';

-- PgBouncer looks passwords up through pgbouncer.get_auth (auth_query).
CREATE ROLE pgbouncer_auth LOGIN PASSWORD :'pgbouncer_auth_password';

REVOKE ALL ON DATABASE demo FROM PUBLIC;
GRANT CONNECT ON DATABASE demo TO
  rubicon_owner, rubicon_gateway, rubicon_control, rubicon_exporter, rubicon_auditor,
  app_inventory, app_billing, app_manual, demo_admin, pgbouncer_auth;
GRANT CREATE ON DATABASE demo TO rubicon_owner;

CREATE SCHEMA pgbouncer;
CREATE FUNCTION pgbouncer.get_auth(p_usename text)
RETURNS TABLE (username text, password text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog
AS $$
  SELECT usename::text, passwd::text
  FROM pg_shadow
  WHERE usename = p_usename
    AND NOT usesuper
    AND NOT userepl
$$;
REVOKE ALL ON SCHEMA pgbouncer FROM PUBLIC;
REVOKE ALL ON FUNCTION pgbouncer.get_auth(text) FROM PUBLIC;
GRANT USAGE ON SCHEMA pgbouncer TO pgbouncer_auth;
GRANT EXECUTE ON FUNCTION pgbouncer.get_auth(text) TO pgbouncer_auth;
SQL

echo "host replication replicator all scram-sha-256" >> "$PGDATA/pg_hba.conf"
