#!/usr/bin/env bash
# Shared helpers of the fault scripts. Source it, do not run it.
#
# COMPOSE_FILE and COMPOSE_PROJECT_NAME select the stand; the defaults match
# the root Makefile.

set -euo pipefail

FAULTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$FAULTS_DIR/../.." && pwd)"
COMPOSE_FILE="${COMPOSE_FILE:-$REPO_ROOT/deploy/compose/compose.yaml}"
SENTINEL_MASTER_NAME="${SENTINEL_MASTER_NAME:-mymaster}"

compose() {
  docker compose -f "$COMPOSE_FILE" "$@"
}

log() {
  printf '%s %s\n' "$(date -u +%H:%M:%S)" "$*" >&2
}

die() {
  log "error: $*"
  exit 1
}

# container_id SERVICE prints the id of the first running container of SERVICE.
container_id() {
  local id
  id="$(compose ps -q "$1" | head -n1)"
  [[ -n "$id" ]] || die "service $1 is not running"
  printf '%s' "$id"
}

# sentinel_master prints "host port" of the current master as seen by sentinel-1.
sentinel_master() {
  compose exec -T sentinel-1 redis-cli -p 26379 sentinel get-master-addr-by-name "$SENTINEL_MASTER_NAME" | paste -sd' ' -
}

require_seconds() {
  [[ "$1" =~ ^[0-9]+$ ]] || die "duration must be whole seconds, got '$1'"
}
