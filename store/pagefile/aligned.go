package pagefile

import "unsafe"

// alignedPage returns a PageSize-byte page buffer whose address is a multiple
// of PageSize, so a ReadAt into it satisfies the memory alignment of a file
// opened with [DirectIO] (Linux O_DIRECT accepts a memory alignment of at most
// min(OS page size, PageSize), see applyIOMode). It over-allocates one page
// from the Go heap, whose objects never move, and slices it at the first
// aligned address.
//
// It is the package's single unsafe use: the address is only read to compute
// an offset; no pointer is built from an integer.
func alignedPage() *[PageSize]byte {
	b := make([]byte, 2*PageSize)
	off := int(uintptr(unsafe.Pointer(unsafe.SliceData(b))) & (PageSize - 1)) //nolint:gosec // G103: address read to align a DirectIO buffer; no pointer arithmetic.
	if off != 0 {
		off = PageSize - off
	}
	return (*[PageSize]byte)(b[off : off+PageSize])
}
