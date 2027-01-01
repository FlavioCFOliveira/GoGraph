//go:build race

package pagecache

// raceBuild reports the race-visible build (docs/storage-format-v1.md §16):
// page reads land in a private buffer and reach the frame through atomic
// stores, so a stale optimistic reader never races a syscall write.
const raceBuild = true
