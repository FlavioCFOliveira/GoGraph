//go:build race

package pagecache

import "unsafe"

// allocation is the race build's handle of the arena memory: nothing, because the
// arena's own slices keep the Go heap words alive exactly as long as the arena.
type allocation struct{}

// allocFrames allocates the frames from the Go heap as make([]uint64, n/8)
// (docs/storage-format-v1.md §16, task 3392 R9), so every page-byte access is
// visible to the race detector. With the optimistic read rule of §1.3 in force,
// any race report on page memory is a real defect. n is a whole number of pages
// and therefore of words.
func allocFrames(n int) ([]byte, []uint64, allocation, error) {
	w := make([]uint64, n/8)
	return bytesOf(w), w, allocation{}, nil
}

// bytesOf views w as bytes. It is the race build's single unsafe helper
// (3392 R4): a []uint64 is 8-byte aligned and a byte view of it has no
// alignment requirement. The view aliases w and keeps its allocation alive.
func bytesOf(w []uint64) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(w))), len(w)*8) //nolint:gosec // G103: byte view of the race build's heap frames, 3392 R4/R9.
}

// freeFrames does nothing: the heap words are collected with the arena.
func freeFrames(allocation) error { return nil }

// releaseRange zeroes b: the heap allocation cannot return part of itself to
// the OS, so only the zero-fill semantics of a release hold under the race build.
func releaseRange(b []byte) error {
	clear(b)
	return nil
}

// dropRange does nothing: b may still be read, and the whole allocation goes with
// the arena.
func dropRange([]byte) error { return nil }
