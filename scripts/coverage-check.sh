#!/usr/bin/env bash
# Checks per-package statement coverage from `go test -cover` output.
# Core packages need 80 %, the rest 60 %. Packages without statements or
# without tests are skipped: they are skeletons and are counted once code
# appears.
set -euo pipefail

input=${1:?usage: coverage-check.sh go-test-output.txt}
module=github.com/IlyaChern12/rubicon
core_re="^${module}/internal/(resp|lockproto|pgproxy|epoch|fenceschema)(/|$)"

fail=0
while read -r status pkg rest; do
  [[ $status == ok ]] || continue
  [[ $rest =~ coverage:\ ([0-9.]+)%\ of\ statements ]] || continue
  pct=${BASH_REMATCH[1]}
  min=60
  [[ $pkg =~ $core_re ]] && min=80
  if awk -v p="$pct" -v m="$min" 'BEGIN { exit !(p < m) }'; then
    echo "FAIL $pkg: ${pct}% < ${min}%"
    fail=1
  fi
done <"$input"

if ((fail)); then
  exit 1
fi
echo "coverage thresholds met"
