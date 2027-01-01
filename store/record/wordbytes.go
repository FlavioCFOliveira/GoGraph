package record

import (
	"encoding/binary"
	"math/bits"
	"unsafe"
)

// hostLittleEndian reports whether the memory of a word holds its bytes in the
// order of the format.
var hostLittleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

// toLittleEndian turns words copied from a page into the bytes of the page, in
// place. It does nothing on a little-endian host, whose words are those bytes
// already. The words are no values any more on a big-endian host.
func toLittleEndian(w []uint64) {
	if hostLittleEndian {
		return
	}
	for i, v := range w {
		w[i] = bits.ReverseBytes64(v)
	}
}

// bytesOfWords views the first n bytes of w, words that [toLittleEndian] was
// applied to. It is the package's single unsafe helper: w is private memory of
// the caller, bytes need no alignment, and the view aliases w and keeps its
// allocation alive. It panics, like any slice expression, when w is shorter.
func bytesOfWords(w []uint64, n int) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(w))), len(w)*8)[:n:n] //nolint:gosec // G103: byte view of a private word buffer, rmp #4173.
}
