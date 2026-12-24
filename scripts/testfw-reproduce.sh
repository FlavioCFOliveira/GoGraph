#!/usr/bin/env bash
# testfw-reproduce.sh — run every distinct REPRODUCE line of a log again (rmp
# #3693), as Lucene's reproduceJenkinsFailures.py does.
#
# Usage: testfw-reproduce.sh LOG        (make testfw-reproduce LOG=<file>)
#
# A log is input, not a script: each line is split into words without a shell and
# must be exactly the command internal/testfw prints — assignments of framework
# variables, then go test with its fixed flags on a package of this module. Any
# other line is refused and nothing in it runs.
#
# With TESTFW_RAM set, graph data goes to that RAM volume directory.
#
# Exit status: 0 when every line was run and passed (the failure is not
# reproduced), 1 when one failed, 2 when the log is unreadable, holds no line, or
# holds a line that is refused or selects no test.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/testfw-common.sh
source "$root/scripts/testfw-common.sh"

log="${1:-}"
if [[ $# -ne 1 || -z "$log" || ! -r "$log" ]]; then
	echo "usage: testfw-reproduce.sh LOG (a readable file)" >&2
	exit 2
fi
module=github.com/FlavioCFOliveira/GoGraph
export ZONEINFO="${ZONEINFO:-$root/cypher/tck/testdata/zoneinfo-slim.zip}"
exec_flag=()
if [[ -n "${TESTFW_RAM:-}" ]]; then
	ram="$(testfw_ram_dir)" || exit 2
	exec_flag=(-exec "$(testfw_exec "$ram")")
fi
out="$(mktemp "${TMPDIR:-/tmp}/testfw-reproduce.XXXXXX")"
trap 'rm -f "$out"' EXIT

# run_line runs one command, given as its words. It returns 2 when a word is not
# one the framework prints.
run_line() {
	local vars=() flags=()
	while (($# > 0)) && [[ "$1" =~ ^(GOGRAPH_TEST_[A-Z_]+|GOGRAPH_NIGHTLY|SOAK_FULL)=[^[:cntrl:]]*$ ]]; do
		vars+=("$1")
		shift
	done
	((${#vars[@]} > 0)) && [[ "${1:-} ${2:-} ${3:-}" == "go test -count=1" ]] || return 2
	shift 3
	if [[ "${1:-}" == "-race" ]]; then
		flags+=("$1")
		shift
	fi
	if [[ "${1:-}" =~ ^-tags=[a-z0-9_,]+$ ]]; then
		flags+=("$1")
		shift
	fi
	[[ $# -eq 3 && "$1" == "-run" && "$2" == ^* ]] || return 2
	[[ "$3" =~ ^$module(/[A-Za-z0-9_-]+)*$ ]] || return 2
	(cd "$root" && env "${vars[@]}" "${GO:-go}" test -count=1 ${flags[@]+"${flags[@]}"} \
		${exec_flag[@]+"${exec_flag[@]}"} -run "$2" "$3") >"$out" 2>&1
}

total=0 failed=0 refused=0
while IFS= read -r line; do
	total=$((total + 1))
	echo "[$total] $line"
	words=()
	# xargs splits quoted words as a POSIX shell does and expands nothing.
	while IFS= read -r word; do words+=("$word"); done \
		< <(printf '%s\n' "$line" | xargs -n 1 printf '%s\n' 2>/dev/null)
	status=0
	run_line ${words[@]+"${words[@]}"} || status=$?
	if ((status == 2)) && [[ ! -s "$out" ]]; then
		refused=$((refused + 1))
		echo "[$total] REFUSED: not a command internal/testfw prints"
	elif ((status != 0)); then
		failed=$((failed + 1))
		echo "[$total] FAIL (exit $status): reproduced"
		sed 's/^/    /' "$out" | tail -n 40
	elif grep -q 'no tests to run' "$out"; then
		refused=$((refused + 1))
		echo "[$total] NOT RUN: the line selects no test of this tree"
	else
		echo "[$total] PASS: not reproduced"
	fi
	: >"$out"
done < <(sed -n 's/\r$//; s/^.*REPRODUCE: //p' "$log" | awk '!seen[$0]++')

echo "testfw-reproduce: $total lines, $failed failed, $refused not run"
if ((total == 0 || refused > 0)); then
	exit 2
fi
((failed == 0))
