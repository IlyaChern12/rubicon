#!/bin/sh
# Parses Fencing.tla with SANY and runs TLC on each configuration.
# The first line of a .cfg names the expected outcome: "\* expect: ok" for
# no error, "\* expect: <Invariant>" for a violation TLC must report.
# Exits 1 if any outcome differs.
#
# Environment: CONFIGS (names without .cfg, default all), OUT (output
# directory), TLA_CACHE (jar and TLC metadata), JAVA.
set -eu

cd "$(dirname "$0")"

TLA_VERSION=1.7.4
TLA_URL="https://github.com/tlaplus/tlaplus/releases/download/v${TLA_VERSION}/tla2tools.jar"
TLA_SHA256=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88

CACHE=${TLA_CACHE:-.cache}
OUT=${OUT:-$CACHE/out}
JAVA=${JAVA:-java}
JAR="$CACHE/tla2tools-$TLA_VERSION.jar"

die() {
	echo "check.sh: $*" >&2
	exit 1
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d ' ' -f 1
	else
		shasum -a 256 "$1" | cut -d ' ' -f 1
	fi
}

fetch_jar() {
	if [ -f "$JAR" ] && [ "$(sha256 "$JAR")" = "$TLA_SHA256" ]; then
		return
	fi
	command -v curl >/dev/null 2>&1 || die "curl not found"
	mkdir -p "$CACHE"
	echo "downloading tla2tools.jar $TLA_VERSION"
	curl -fsSL --retry 3 -o "$JAR.part" "$TLA_URL" || die "download failed: $TLA_URL"
	got=$(sha256 "$JAR.part")
	if [ "$got" != "$TLA_SHA256" ]; then
		rm -f "$JAR.part"
		die "tla2tools.jar sha256 is $got, want $TLA_SHA256"
	fi
	mv "$JAR.part" "$JAR"
}

# Saved output must not depend on the machine: drop the absolute paths of
# the model and of the standard modules TLC unpacks to a temp directory.
sanitize() {
	sed -e "s#$(pwd)/##g" -e 's#/[^ ]*/\([A-Za-z]*\.tla\)#\1#g'
}

run_sany() {
	log="$OUT/sany.txt"
	status=0
	"$JAVA" -cp "$JAR" tla2sany.SANY Fencing.tla >"$log.raw" 2>&1 || status=$?
	sanitize <"$log.raw" >"$log"
	rm -f "$log.raw"
	if [ "$status" -ne 0 ] || grep -qiE 'warning|error|^\*\*\* ' "$log" ||
		! grep -q 'Semantic processing of module Fencing' "$log"; then
		cat "$log" >&2
		die "SANY reported problems"
	fi
	echo "SANY: ok"
}

expected() {
	sed -n '1s/^\\\* expect: *\([A-Za-z0-9]*\).*/\1/p' "$1"
}

run_tlc() {
	name=$1
	[ -f "$name.cfg" ] || { echo "$name.cfg: not found" >&2; return 1; }
	want=$(expected "$name.cfg")
	[ -n "$want" ] || { echo "$name.cfg: first line is not \"\\* expect: ...\"" >&2; return 1; }
	log="$OUT/$name.txt"
	# One worker keeps the search strictly breadth-first, so a counterexample
	# is the shortest one and the same on every run.
	workers=auto
	[ "$want" = ok ] || workers=1
	start=$(date +%s)
	# TLC exits non-zero on a violation; the outcome is judged by its output.
	"$JAVA" -XX:+UseParallelGC -cp "$JAR" tlc2.TLC \
		-workers "$workers" -deadlock -cleanup \
		-metadir "$CACHE/states/$name" \
		-config "$name.cfg" Fencing.tla 2>&1 | sanitize >"$log" || true
	took=$(($(date +%s) - start))
	states=$(sed -n 's/.* \([0-9]*\) distinct states found.*/\1/p' "$log" | tail -n 1)

	got=
	if [ "$want" = ok ]; then
		grep -q '^Model checking completed. No error has been found.' "$log" && got=ok
	elif grep -q "^Error: Invariant $want is violated." "$log"; then
		got=$want
	fi
	if [ "$got" = "$want" ]; then
		echo "$name: $want as expected (${states:-?} distinct states, ${took}s)"
		return 0
	fi
	echo "$name: expected $want, see $log" >&2
	grep -E '^Error' "$log" >&2 || tail -n 5 "$log" >&2
	return 1
}

command -v "$JAVA" >/dev/null 2>&1 || die "java not found (set JAVA)"
fetch_jar
mkdir -p "$OUT"
run_sany

if [ -z "${CONFIGS:-}" ]; then
	CONFIGS=$(for f in *.cfg; do basename "$f" .cfg; done)
fi

failed=0
for name in $CONFIGS; do
	run_tlc "$name" || failed=1
done
exit "$failed"
