#!/usr/bin/env bash
# Manual PostgreSQL failover: stop the primary, promote the streaming replica
# and point PgBouncer at it. There is no Patroni on the stand, so this is the
# whole procedure. To get the original topology back, recreate the stand
# (make compose-down, then up).
#
#   bench/faults/pg-promote.sh
source "$(dirname "$0")/lib.sh"

log "stopping postgres-primary"
compose stop postgres-primary >/dev/null

log "promoting postgres-replica"
promoted="$(compose exec -T postgres-replica gosu postgres psql -X -q -tA -c "SELECT pg_promote(wait => true, wait_seconds => 30)")"
[[ "$promoted" == "t" ]] || die "pg_promote did not finish"

recovery="$(compose exec -T postgres-replica gosu postgres psql -X -tA -c 'SELECT pg_is_in_recovery()')"
[[ "$recovery" == "f" ]] || die "postgres-replica is still in recovery"

# pgbouncer.sh renders the config into a writable path; SIGHUP rereads it.
# Open server connections to the old primary are already dead, new ones go
# to the replica.
log "switching pgbouncer to postgres-replica"
compose exec -T pgbouncer sed -i 's/host=postgres-primary /host=postgres-replica /' /etc/pgbouncer/pgbouncer.ini
compose kill -s SIGHUP pgbouncer >/dev/null

log "done: postgres-replica is the primary behind pgbouncer"
