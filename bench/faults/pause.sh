#!/usr/bin/env bash
# Freezes every process of a service with docker pause (cgroup freezer) for
# SECONDS, then resumes it. From the outside this looks like a long GC pause:
# connections stay open, nothing answers.
#
#   bench/faults/pause.sh inventory-a 40
source "$(dirname "$0")/lib.sh"

[[ $# -eq 2 ]] || die "usage: $0 SERVICE SECONDS"
service="$1" seconds="$2"
require_seconds "$seconds"

id="$(container_id "$service")"
trap 'docker unpause "$id" >/dev/null 2>&1 || true' EXIT
log "pause $service for ${seconds}s"
docker pause "$id" >/dev/null
sleep "$seconds"
docker unpause "$id" >/dev/null
trap - EXIT
log "unpaused $service"
