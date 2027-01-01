//go:build !race && (linux || darwin || freebsd || netbsd || openbsd)

package pagecache

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// allocation is the platform handle of the arena memory: the slice returned by
// unix.Mmap, which unix.Munmap requires unchanged.
type allocation struct {
	mem []byte
}

// allocFrames maps n bytes of anonymous, private, zero-filled memory
// (MAP_ANON|MAP_PRIVATE): one region of exactly the cache size (3384 DECISION
// 4206; Kùzu vm_region.cpp allocation pattern, MIT, without its virtual
// over-reservation).
func allocFrames(n int) ([]byte, []uint64, allocation, error) {
	mem, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return nil, nil, allocation{}, err
	}
	return mem, wordsOf(mem), allocation{mem: mem}, nil
}

// freeFrames unmaps the whole arena.
func freeFrames(o allocation) error {
	if o.mem == nil {
		return nil
	}
	return unix.Munmap(o.mem)
}

// dropRange is releaseRange: the kernel replaces the mapping under its lock, so a
// concurrent access reads the old page or a zero page and never faults.
func dropRange(b []byte) error { return releaseRange(b) }

// releaseRange replaces b, a VM-page-aligned extent of the arena, with a fresh
// anonymous mapping at the same address (MAP_FIXED). Measured on Darwin arm64:
// RSS and footprint drop at once, the extent refaults zero-filled, and a fork in
// the host process does not defeat it (3384 FINDING 4203). The new mapping lies
// inside the original one, so freeFrames' munmap of the original range still
// removes it.
func releaseRange(b []byte) error {
	_, err := unix.MmapPtr(-1, 0, unsafe.Pointer(unsafe.SliceData(b)), uintptr(len(b)), //nolint:gosec // G103: address of an aligned extent of the arena mapping, passed to mmap(MAP_FIXED).
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE|unix.MAP_FIXED)
	return err
}
