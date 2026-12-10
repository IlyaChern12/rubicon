#!/usr/bin/env bash
# Manages Toxiproxy toxics on the proxies of the stand (redis, postgres).
#
#   bench/faults/toxic.sh latency   redis 500 [JITTER_MS]   add latency to replies
#   bench/faults/toxic.sh timeout   postgres 0               stall: no data, no close
#   bench/faults/toxic.sh reset     redis [TIMEOUT_MS]       reset connections (RST)
#   bench/faults/toxic.sh down      redis                    disable the proxy
#   bench/faults/toxic.sh up        redis                    enable it again
#   bench/faults/toxic.sh clear     [PROXY]                  remove all toxics
#   bench/faults/toxic.sh list
#
# timeout with 0 holds data until the toxic is removed; a positive value
# closes the connection after that many milliseconds.
source "$(dirname "$0")/lib.sh"

cli() {
  compose exec -T toxiproxy /toxiproxy-cli "$@"
}

check_proxy() {
  case "${1:-}" in
    redis | postgres) ;;
    *) die "proxy must be redis or postgres, got '${1:-}'" ;;
  esac
}

cmd="${1:-}"
shift || true
case "$cmd" in
  latency)
    check_proxy "${1:-}"
    cli toxic add -n latency_downstream -t latency -a "latency=${2:-500}" -a "jitter=${3:-0}" "$1"
    ;;
  timeout)
    check_proxy "${1:-}"
    cli toxic add -n timeout_downstream -t timeout -a "timeout=${2:-0}" "$1"
    ;;
  reset)
    check_proxy "${1:-}"
    cli toxic add -n reset_peer_downstream -t reset_peer -a "timeout=${2:-0}" "$1"
    ;;
  down | up)
    check_proxy "${1:-}"
    want=$([[ "$cmd" == up ]] && echo enabled || echo disabled)
    # toxiproxy-cli only toggles; read the state first so down and up are
    # idempotent.
    state="$(cli list | awk -v p="$1" '$1 == p {print $4}')"
    if [[ "$state" == "$want" ]]; then
      log "$1 already $want"
    else
      cli toggle "$1"
    fi
    ;;
  clear)
    for p in ${1:-redis postgres}; do
      check_proxy "$p"
      for t in latency_downstream timeout_downstream reset_peer_downstream; do
        cli toxic remove -n "$t" "$p" >/dev/null 2>&1 || true
      done
      log "cleared toxics on $p"
    done
    ;;
  list)
    cli list
    ;;
  *)
    sed -n '2,13p' "$0" >&2
    exit 2
    ;;
esac
