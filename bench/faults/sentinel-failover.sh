#!/usr/bin/env bash
# Forces a Redis failover with SENTINEL FAILOVER and waits until all three
# Sentinels report the new master. The old master rejoins as a replica, so the
# script can be run again to switch back.
#
#   bench/faults/sentinel-failover.sh [TIMEOUT_SECONDS]
#
# Note: in the base profile the demo services reach Redis through Toxiproxy,
# which keeps pointing at redis-master; only Sentinel-aware clients (the
# gateway) follow the switch.
source "$(dirname "$0")/lib.sh"

timeout="${1:-30}"
require_seconds "$timeout"

before="$(sentinel_master)"
log "master before: $before"
compose exec -T sentinel-1 redis-cli -p 26379 sentinel failover "$SENTINEL_MASTER_NAME" >/dev/null

deadline=$((SECONDS + timeout))
while ((SECONDS < deadline)); do
  agreed=1
  for s in sentinel-1 sentinel-2 sentinel-3; do
    now="$(compose exec -T "$s" redis-cli -p 26379 sentinel get-master-addr-by-name "$SENTINEL_MASTER_NAME" | paste -sd' ' -)"
    [[ "$now" != "$before" ]] || agreed=0
  done
  if ((agreed)); then
    log "master after: $(sentinel_master)"
    exit 0
  fi
  sleep 1
done
die "Sentinels did not agree on a new master within ${timeout}s"
