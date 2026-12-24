#!/usr/bin/env bash
# testfw-run.sh — run the test framework's packages in one layer, with a printed
# seed, graph data on a RAM volume and a log that ends in the exit status (rmp
# #3693). Use it through the Makefile targets test-fw, test-fw-soak,
# test-fw-nightly and test-fw-testpoint.
#
# Usage: testfw-run.sh NAME TIMEOUT PACKAGE...
#
# Environment:
#   TESTFW_RAM           REQUIRED. Directory on a mounted RAM volume; the run works
#                        in a fresh subdirectory, removed when it passes and kept
#                        when it fails, because failing tests keep their files there
#   TESTFW_TAGS          comma-separated build tags (default none)
#   TESTFW_CONFORM_PKGS  packages of which only the conformance tests run
#   TESTFW_P             test binaries run at once (default 4)
#   TESTFW_LOG_DIR       directory of the log
#   GOGRAPH_TEST_*       the knobs of internal/testfw, passed to the tests
#
# Exit status: that recorded in the log; 2 on an invalid argument.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/testfw-common.sh
source "$root/scripts/testfw-common.sh"

if (($# < 3)); then
	echo "usage: testfw-run.sh NAME TIMEOUT PACKAGE..." >&2
	exit 2
fi
name="$1" timeout="$2"
shift 2

testfw_seed || exit 2
echo "gograph test seed=$GOGRAPH_TEST_SEED"
ram="$(testfw_ram_dir)" || exit 2

logdir="${TESTFW_LOG_DIR:-/Volumes/DataAUX/cache/gograph-campaign}"
mkdir -p "$logdir"
log="$logdir/$name-${GOGRAPH_TEST_SEED%%:*}-$$.log"
data="$ram/$name-$$"
mkdir "$data"
echo "$name: log=$log data=$data"

flags=(-race -count=1 "-timeout=$timeout" "-p=${TESTFW_P:-4}" "-shuffle=$(testfw_shuffle)" -exec "$(testfw_exec "$data")")
if [[ -n "${TESTFW_TAGS:-}" ]]; then
	flags+=("-tags=$TESTFW_TAGS")
fi

cd "$root"
status=0
echo "gograph test seed=$GOGRAPH_TEST_SEED" >"$log"
"${GO:-go}" test "${flags[@]}" "$@" >>"$log" 2>&1 || status=$?
if [[ -n "${TESTFW_CONFORM_PKGS:-}" ]]; then
	# These packages run in full in test-short; here only their use of the
	# framework's suites counts.
	read -r -a conform <<<"$TESTFW_CONFORM_PKGS"
	"${GO:-go}" test "${flags[@]}" -run Conformance "${conform[@]}" >>"$log" 2>&1 || status=$?
fi
echo "exit=$status" >>"$log"

# The log is the record of the run: its last line decides.
sed 1d "$log"
last="$(tail -n 1 "$log")"
if [[ "$last" != "exit=0" ]]; then
	echo "$name: FAILED ($last), log=$log, kept data=$data" >&2
	code="${last#exit=}"
	[[ "$code" =~ ^[1-9][0-9]*$ ]] || code=1
	exit "$code"
fi
rm -rf "$data"
