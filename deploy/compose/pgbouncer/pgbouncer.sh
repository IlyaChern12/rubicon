#!/bin/sh
# Renders pgbouncer.ini and the auth file into /etc/pgbouncer, which is
# writable in the image: bench/faults/pg-promote.sh edits the database host in
# place and sends SIGHUP.
set -eu

: "${PGBOUNCER_AUTH_PASSWORD:?}"

cat > /etc/pgbouncer/pgbouncer.ini <<INI
[databases]
demo = host=${PGBOUNCER_DB_HOST:-postgres-primary} port=5432 dbname=demo

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
unix_socket_dir =
auth_type = scram-sha-256
auth_file = /etc/pgbouncer/userlist.txt
auth_user = pgbouncer_auth
auth_dbname = demo
auth_query = SELECT username, password FROM pgbouncer.get_auth(\$1)
pool_mode = transaction
max_prepared_statements = 200
max_client_conn = 500
default_pool_size = 20
server_reset_query =
ignore_startup_parameters = extra_float_digits,options
admin_users = pgbouncer_auth
log_connections = 0
log_disconnections = 0
INI

umask 077
printf '"pgbouncer_auth" "%s"\n' "$PGBOUNCER_AUTH_PASSWORD" > /etc/pgbouncer/userlist.txt

exec pgbouncer /etc/pgbouncer/pgbouncer.ini
