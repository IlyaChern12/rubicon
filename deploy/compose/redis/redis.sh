#!/bin/sh
# Starts a Redis data node (master or replica). The ACL file is rendered from
# the environment on every start; redis.conf only on the first one, because
# Sentinel rewrites replicaof in it on failover and that must survive a
# container restart.
set -eu

: "${REDIS_GATEWAY_PASSWORD:?}" "${REDIS_APP_PASSWORD:?}" "${REDIS_REPLICA_PASSWORD:?}"
: "${REDIS_SENTINEL_PASSWORD:?}" "${REDIS_PROBE_PASSWORD:?}" "${REDIS_ANNOUNCE_HOST:?}"

hash() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }

umask 077
cat > /data/users.acl <<ACL
user default off
user rubicon_gateway on #$(hash "$REDIS_GATEWAY_PASSWORD") ~* &* +@all
user app on #$(hash "$REDIS_APP_PASSWORD") ~* &* +@all -@admin -@dangerous +info
user replica on #$(hash "$REDIS_REPLICA_PASSWORD") +psync +replconf +ping
user sentinel on #$(hash "$REDIS_SENTINEL_PASSWORD") allchannels +multi +slaveof +ping +exec +subscribe +config|rewrite +role +publish +info +client|setname +client|kill +script|kill
user probe on #$(hash "$REDIS_PROBE_PASSWORD") +ping +info
ACL

if [ ! -f /data/redis.conf ]; then
  cat > /data/redis.conf <<CONF
port 6379
bind * -::*
protected-mode no
dir /data
appendonly yes
appendfsync everysec
maxmemory ${REDIS_MAXMEMORY:-256mb}
maxmemory-policy noeviction
aclfile /data/users.acl
masteruser replica
masterauth ${REDIS_REPLICA_PASSWORD}
replica-announce-ip ${REDIS_ANNOUNCE_HOST}
CONF
  if [ -n "${REDIS_REPLICA_OF:-}" ]; then
    echo "replicaof ${REDIS_REPLICA_OF} 6379" >> /data/redis.conf
  fi
fi

exec redis-server /data/redis.conf
