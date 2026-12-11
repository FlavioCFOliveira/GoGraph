//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package pagefile

// noFollow is zero on platforms without an O_NOFOLLOW open flag (notably
// Windows), where symlink traversal is governed by separate OS controls.
// OR-ing a zero flag is a no-op. It mirrors store/wal's walNoFollow.
const noFollow = 0
