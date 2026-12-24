//go:build !race && !(linux || darwin || freebsd || netbsd || openbsd)

package pagecache

import (
	"github.com/edsrzf/mmap-go"
)

// allocation is the platform handle of the arena memory: the region returned by
// mmap-go, which Unmap requires unchanged.
type allocation struct {
	m mmap.MMap
}

// allocFrames maps n bytes of anonymous, zero-filled memory through mmap-go
// v1.2.0 MapRegion with ANON (Windows maps a pagefile-backed section with
// INVALID_HANDLE_VALUE, mmap_windows.go:59).
func allocFrames(n int) ([]byte, []uint64, allocation, error) {
	m, err := mmap.MapRegion(nil, n, mmap.RDWR, mmap.ANON, 0)
	if err != nil {
		return nil, nil, allocation{}, err
	}
	return m, wordsOf(m), allocation{m: m}, nil
}

// freeFrames unmaps the whole arena.
func freeFrames(o allocation) error {
	if o.m == nil {
		return nil
	}
	return o.m.Unmap()
}

// releaseRange zeroes b. These platforms have no measured primitive that
// returns part of an anonymous mapping to the OS (the arena's release contract
// is the MAP_FIXED re-mapping of the unix build), so only the zero-fill
// semantics of a release hold here; RSS is not returned until Close.
func releaseRange(b []byte) error {
	clear(b)
	return nil
}

// dropRange does nothing: b may still be read, and the whole allocation goes with
// the arena.
func dropRange([]byte) error { return nil }
