//go:build !race

package pagecache

import "unsafe"

// wordsOf views b as 64-bit words. It is the package's single unsafe helper
// (3392 R4) for the mapped arena: b is the whole anonymous mapping, whose base is
// page-aligned and therefore 8-byte aligned, and whose length is a whole number
// of pages and therefore of words. The view aliases b and never outlives the
// mapping, which outlives both ([Arena.Close]).
func wordsOf(b []byte) []uint64 {
	return unsafe.Slice((*uint64)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/8) //nolint:gosec // G103: aligned view of the arena mapping, 3392 R4.
}
