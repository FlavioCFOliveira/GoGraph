#!/bin/sh
# testfw-scope-campaign.sh - runs the scope duel (rmp #3856) from a compiled test
# binary for a given time. It needs no Go, no source tree, no network and no Neo4j.
#
#   testfw-scope-campaign.sh <binary> <seed> <time> [log]
#
# Build the binary for a Linux arm64 host with:
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go test -c -o scope.test ./internal/testfw/battery/cypherdiff
#
# On a host with 4 GB set GOMEMLIMIT=1200MiB: 4 workers keep less than 300 MB alive.
#
# <seed> has 1 to 16 hexadecimal digits; <time> is a Go duration such as 30m. The last
# line of the output holds the counts. The exit status is 0 without a failure, 1 with
# one, and 2 when the arguments are wrong or the binary did not finish.
set -u

if [ $# -lt 3 ] || [ $# -gt 4 ]; then
	echo "usage: $0 <binary> <seed> <time> [log]" >&2
	exit 2
fi
case "$1" in
*/*) bin="$1" ;;
*) bin="./$1" ;;
esac
seed="$2"
log="${4:-scope-campaign-$seed.log}"
case "$seed" in
'' | *[!0-9A-Fa-f]* | ?????????????????*)
	echo "$0: the seed '$seed' is not 1 to 16 hexadecimal digits" >&2
	exit 2
	;;
esac
if [ ! -x "$bin" ]; then
	echo "$0: $bin is not an executable file" >&2
	exit 2
fi

GOGRAPH_SCOPE_CAMPAIGN="$3" GOGRAPH_TEST_SEED="$seed" SOAK_FULL=1 \
	"$bin" -test.run '^TestScopeDuel_Campaign$' -test.v -test.timeout 0 >"$log" 2>&1
status=$?
line="$(grep '^SCOPE-CAMPAIGN ' "$log")"
if [ -z "$line" ]; then
	tail -20 "$log" >&2
	echo "SCOPE-CAMPAIGN seed=$seed incomplete exit=$status log=$log"
	exit 2
fi
grep -A 5 'DEFECT ' "$log"
echo "$line seed=$seed exit=$status log=$log"
exit "$status"
