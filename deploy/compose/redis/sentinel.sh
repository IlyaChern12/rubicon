#!/bin/sh
# Starts a Sentinel. Its config is written once: Sentinel stores the current
# master and known peers in it.
set -eu

: "${REDIS_SENTINEL_PASSWORD:?}" "${SENTINEL_ANNOUNCE_HOST:?}"

if [ ! -f /data/sentinel.conf ]; then
  umask 077
  # resolve-hostnames must precede monitor, which names the master by host.
  cat > /data/sentinel.conf <<CONF
port 26379
dir /data
sentinel resolve-hostnames yes
sentinel announce-hostnames yes
sentinel announce-ip ${SENTINEL_ANNOUNCE_HOST}
sentinel monitor ${SENTINEL_MASTER_NAME:-mymaster} redis-master 6379 2
sentinel auth-user ${SENTINEL_MASTER_NAME:-mymaster} sentinel
sentinel auth-pass ${SENTINEL_MASTER_NAME:-mymaster} ${REDIS_SENTINEL_PASSWORD}
sentinel down-after-milliseconds ${SENTINEL_MASTER_NAME:-mymaster} ${SENTINEL_DOWN_AFTER_MS:-5000}
sentinel failover-timeout ${SENTINEL_MASTER_NAME:-mymaster} 20000
sentinel parallel-syncs ${SENTINEL_MASTER_NAME:-mymaster} 1
CONF
fi

exec redis-server /data/sentinel.conf --sentinel
