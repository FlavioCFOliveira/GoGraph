#!/usr/bin/env bash
# testfw-beast.sh — repeat tests in separate processes (rmp #3693), as Lucene's
# beast task does. Each process gets a fresh master seed, which `go test -count=N`
# does not give: that repeats one seed. With GOGRAPH_TEST_SEED set, every process
# gets that seed, which finds tests that are not determined by it.
#
# Usage: make testfw-beast PKG=<package> RUN=<regexp> N=<processes>
#
# Environment:
#   PKG, RUN, N          REQUIRED. One package, a go test -run pattern, a count
#   TESTFW_TAGS          comma-separated build tags (default none)
#   TESTFW_RAM           directory on a RAM volume for graph data (default TMPDIR)
#   TESTFW_BEAST_TIMEOUT time limit of one process (default 30m)
#   TESTFW_LOG_DIR       directory of the log
#
# It stops at the first failure and prints its REPRODUCE lines. Exit status: 0
# when every process passed, 1 on a failure, 2 on an invalid argument or when RUN
# selects no test.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/testfw-common.sh
source "$root/scripts/testfw-common.sh"

if [[ -z "${PKG:-}" || -z "${RUN:-}" ]] || ! [[ "${N:-}" =~ ^[1-9][0-9]{0,6}$ ]]; then
	echo "usage: make testfw-beast PKG=<package> RUN=<regexp> N=<processes>" >&2
	exit 2
fi
go="${GO:-go}"
tags=()
if [[ -n "${TESTFW_TAGS:-}" ]]; then
	tags=("-tags=$TESTFW_TAGS")
fi
cd "$root"
dir="$("$go" list ${tags[@]+"${tags[@]}"} -f '{{.Dir}}' "$PKG")"
if [[ -z "$dir" || "$dir" == *$'\n'* ]]; then
	echo "testfw-beast: PKG=$PKG does not name one package" >&2
	exit 2
fi

fixed="${GOGRAPH_TEST_SEED:-}"
if [[ -n "$fixed" ]]; then
	testfw_seed || exit 2
fi
data=""
if [[ -n "${TESTFW_RAM:-}" ]]; then
	data="$(testfw_ram_dir)/beast-$$" || exit 2
	mkdir "$data"
fi
logdir="${TESTFW_LOG_DIR:-/Volumes/DataAUX/cache/gograph-campaign}"
mkdir -p "$logdir"
log="$logdir/testfw-beast-$$.log"

work="$(mktemp -d "$("$go" env GOTMPDIR | sed 's|^$|/tmp|')/testfw-beast.XXXXXX")"
trap 'rm -rf "$work"' EXIT
"$go" test -race ${tags[@]+"${tags[@]}"} -c -o "$work/beast.test" "$PKG"

export ZONEINFO="${ZONEINFO:-$root/cypher/tck/testdata/zoneinfo-slim.zip}"
# A passing -race process otherwise sleeps one second at exit.
export GORACE="${GORACE:-} atexit_sleep_ms=0"
if [[ -n "$data" ]]; then
	export TMPDIR="$data" GOTMPDIR="$data"
fi
echo "testfw-beast: $N processes of $PKG -run '$RUN', log=$log"
for ((i = 1; i <= N; i++)); do
	GOGRAPH_TEST_SEED="$fixed"
	testfw_seed
	echo "run $i/$N seed=$GOGRAPH_TEST_SEED"
	status=0
	(cd "$dir" && "$work/beast.test" "-test.run=$RUN" -test.count=1 "-test.timeout=${TESTFW_BEAST_TIMEOUT:-30m}") >"$work/out" 2>&1 || status=$?
	{
		echo "== run $i/$N seed=$GOGRAPH_TEST_SEED"
		cat "$work/out"
		echo "exit=$status"
	} >>"$log"
	if ((status != 0)); then
		echo "FAIL: run $i/$N (exit $status), log=$log"
		grep '^REPRODUCE: ' "$work/out" || tail -n 20 "$work/out"
		exit 1
	fi
	if grep -q 'no tests to run' "$work/out"; then
		echo "testfw-beast: RUN='$RUN' selects no test of $PKG" >&2
		exit 2
	fi
done
if [[ -n "$data" ]]; then
	rm -rf "$data"
fi
echo "PASS: $N of $N"
