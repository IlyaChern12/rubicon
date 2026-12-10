#!/usr/bin/env bash
# Stops the main process of a service with SIGSTOP for SECONDS and resumes it
# with SIGCONT. Unlike docker pause only PID 1 stops; for the Java service that
# includes the Redisson watchdog thread, so even watchdog-protected locks
# expire.
#
#   bench/faults/sigstop.sh billing-a 40
source "$(dirname "$0")/lib.sh"

[[ $# -eq 2 ]] || die "usage: $0 SERVICE SECONDS"
service="$1" seconds="$2"
require_seconds "$seconds"

id="$(container_id "$service")"
trap 'docker kill --signal SIGCONT "$id" >/dev/null 2>&1 || true' EXIT
log "SIGSTOP $service for ${seconds}s"
docker kill --signal SIGSTOP "$id" >/dev/null
sleep "$seconds"
docker kill --signal SIGCONT "$id" >/dev/null
trap - EXIT
log "SIGCONT $service"
