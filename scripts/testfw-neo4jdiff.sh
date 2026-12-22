#!/usr/bin/env bash
# testfw-neo4jdiff.sh — run the tools/neo4jdiff differential campaign (GoGraph
# against a reference Neo4j over Bolt) seeded from the test framework's
# GOGRAPH_TEST_SEED, and fail when the report lists any divergence (rmp #3673).
#
# Environment:
#   NEO4J_BOLT_PORT      Bolt port of the reference server on 127.0.0.1 (default 7687)
#   NEO4J_PASSWORD_FILE  file holding the Neo4j password; else NEO4J_PASSWORD is read
#   GOGRAPH_TEST_SEED    hexadecimal MASTER or MASTER:SUB, as internal/testfw reads
#                        it; MASTER (masked to 63 bits) becomes the decimal -seed.
#                        Unset: a random MASTER is drawn and printed.
#   SEQUENCES            statement sequences to run (default 300)
#   SCOPE                statements of the scope profile (internal/testfw/cyphergen,
#                        rmp #3856) to run instead: GoGraph, Neo4j and the reference
#                        evaluator are compared, and only nodes of the run's own
#                        label are created and deleted. The default campaign empties
#                        the database.
#
# Exit status: 0 when no server answers (environment precondition, SKIP line) or
# the campaign found no divergence; 1 when it found divergences; 2 on invalid
# input; otherwise the failing command's status.
set -euo pipefail

port="${NEO4J_BOLT_PORT:-7687}"
if ! [[ "$port" =~ ^[0-9]{1,5}$ ]] || ((10#$port < 1 || 10#$port > 65535)); then
	echo "testfw-neo4jdiff: NEO4J_BOLT_PORT=$port is not a TCP port (1-65535)" >&2
	exit 2
fi
port=$((10#$port))

# Environment precondition: a reference server must accept connections on the
# loopback Bolt port. A refused connection on 127.0.0.1 returns at once.
if ! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
	echo "SKIP: no Neo4j server answering on 127.0.0.1:$port (NEO4J_BOLT_PORT);" \
		"start one first, e.g. 'colima start' then a neo4j Docker container publishing $port"
	exit 0
fi

seqs="${SEQUENCES:-300}"
if ! [[ "$seqs" =~ ^[1-9][0-9]{0,8}$ ]]; then
	echo "testfw-neo4jdiff: SEQUENCES=$seqs is not a positive integer" >&2
	exit 2
fi

pwargs=()
if [[ -n "${NEO4J_PASSWORD_FILE:-}" ]]; then
	if [[ ! -r "$NEO4J_PASSWORD_FILE" ]]; then
		echo "testfw-neo4jdiff: NEO4J_PASSWORD_FILE=$NEO4J_PASSWORD_FILE is not a readable file" >&2
		exit 2
	fi
	pwargs=(-password-file "$NEO4J_PASSWORD_FILE")
elif [[ -z "${NEO4J_PASSWORD:-}" ]]; then
	echo "testfw-neo4jdiff: a Neo4j server answers on 127.0.0.1:$port but neither" \
		"NEO4J_PASSWORD_FILE nor NEO4J_PASSWORD is set" >&2
	exit 2
fi

seedvar="${GOGRAPH_TEST_SEED:-}"
if [[ -z "$seedvar" ]]; then
	seedvar="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n' | tr '[:lower:]' '[:upper:]')"
fi
if ! [[ "$seedvar" =~ ^[0-9A-Fa-f]{1,16}(:[0-9A-Fa-f]{1,16})?$ ]]; then
	echo "testfw-neo4jdiff: GOGRAPH_TEST_SEED=$seedvar is not hexadecimal MASTER or MASTER:SUB" >&2
	exit 2
fi
master="${seedvar%%:*}"
# neo4jdiff takes a signed 64-bit seed and uses seed+i for sequence i: the mask
# keeps the decimal value non-negative.
seed=$((16#$master & 0x7FFFFFFFFFFFFFFF))

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
outdir=/Volumes/DataAUX/cache/gograph-campaign
bin="$outdir/neo4jdiff"
report="$outdir/neo4jdiff-$seed.json"
mkdir -p "$outdir"
rev="$(git -C "$root" rev-parse HEAD)"

go build -C "$root/tools/neo4jdiff" -o "$bin" .

if [[ -n "${SCOPE:-}" ]]; then
	if ! [[ "$SCOPE" =~ ^[1-9][0-9]{0,8}$ ]]; then
		echo "testfw-neo4jdiff: SCOPE=$SCOPE is not a positive integer" >&2
		exit 2
	fi
	echo "testfw-neo4jdiff: GOGRAPH_TEST_SEED=$seedvar seed=$seed scope=$SCOPE"
	exec "$bin" "${pwargs[@]+"${pwargs[@]}"}" -uri "bolt://127.0.0.1:$port" -seed "$seed" -scope "$SCOPE" -budget 10m
fi

echo "testfw-neo4jdiff: GOGRAPH_TEST_SEED=$seedvar seed=$seed sequences=$seqs report=$report"
summary="$("$bin" "${pwargs[@]+"${pwargs[@]}"}" -uri "bolt://127.0.0.1:$port" -seed "$seed" \
	-sequences "$seqs" -statements 8 -budget 10m -out "$report" -gograph-rev "$rev")"
echo "$summary"

if ! [[ "$summary" =~ divergences=([0-9]+) ]]; then
	echo "testfw-neo4jdiff: no divergences= count in the neo4jdiff summary" >&2
	exit 1
fi
divergences="${BASH_REMATCH[1]}"
if ((divergences > 0)); then
	echo "FAIL: $divergences divergence(s); triage each from $report" >&2
	exit 1
fi
echo "PASS: no divergence"
