# shellcheck shell=bash
# testfw-common.sh — functions shared by the test-framework scripts and by the
# Makefile (rmp #3693). Source it; it runs nothing. Callers use set -euo pipefail.

# testfw_seed sets and exports GOGRAPH_TEST_SEED: the caller's value when set
# (hexadecimal MASTER or MASTER:SUB, as internal/testfw reads it), else 64 random
# bits. It returns 2 on a malformed value.
testfw_seed() {
	if [[ -z "${GOGRAPH_TEST_SEED:-}" ]]; then
		GOGRAPH_TEST_SEED="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n' | tr '[:lower:]' '[:upper:]')"
	fi
	if ! [[ "$GOGRAPH_TEST_SEED" =~ ^[0-9A-Fa-f]{1,16}(:[0-9A-Fa-f]{1,16})?$ ]]; then
		echo "GOGRAPH_TEST_SEED=$GOGRAPH_TEST_SEED is not hexadecimal MASTER or MASTER:SUB" >&2
		return 2
	fi
	export GOGRAPH_TEST_SEED
}

# testfw_shuffle prints the go test -shuffle value of GOGRAPH_TEST_SEED: its
# MASTER in decimal, masked to 63 bits because the flag is a signed integer.
testfw_shuffle() {
	echo $((16#${GOGRAPH_TEST_SEED%%:*} & 0x7FFFFFFFFFFFFFFF))
}

# testfw_on_ram succeeds when the existing path $1 lies on a RAM volume: a mounted
# ram:// disk image on macOS, a tmpfs or ramfs mount on Linux.
testfw_on_ram() {
	local mount
	case "$(uname -s)" in
	Darwin)
		mount="$(df -P "$1" | awk 'NR == 2 { sub(/^([^ ]+ +){5}/, ""); print }')"
		hdiutil info | awk -F '\t' -v mount="$mount" '
			/^image-path/ { ram = index($0, "ram://") > 0 }
			/^\/dev\// && ram && $NF == mount { found = 1 }
			END { exit !found }'
		;;
	*)
		case "$(stat -f -c %T "$1")" in tmpfs | ramfs) return 0 ;; *) return 1 ;; esac
		;;
	esac
}

# testfw_ram_dir requires TESTFW_RAM to name a directory on a mounted RAM volume,
# creates it when only its last elements are missing, and prints its path. It
# returns 2, with the mounting instructions, otherwise.
testfw_ram_dir() {
	local dir="${TESTFW_RAM:-}" existing
	if [[ "$dir" == /* && "$dir" != *[[:space:]\'\"]* ]]; then
		existing="$dir"
		while [[ ! -d "$existing" ]]; do existing="$(dirname "$existing")"; done
		if testfw_on_ram "$existing" && mkdir -p "$dir"; then
			echo "$dir"
			return 0
		fi
	fi
	cat >&2 <<MSG
TESTFW_RAM='$dir' is not an absolute path without spaces on a mounted RAM volume.
Graph data of a test run belongs on a RAM drive (docs/test-layers.md, "Test medium").
Reuse a mounted one, or create one of 8 GiB on macOS:
    dev=\$(hdiutil attach -nomount ram://16777216)
    diskutil erasevolume APFS GGRam \$dev
then pass a directory on it:
    make <target> TESTFW_RAM=/Volumes/GGRam/<dir>
MSG
	return 2
}

# testfw_exec prints the go test -exec program that puts the test process's
# temporary files, and only those, in directory $1 (the go command keeps its own
# GOTMPDIR).
testfw_exec() {
	echo "env TMPDIR=$1 GOTMPDIR=$1${ZONEINFO:+ ZONEINFO=$ZONEINFO}"
}
