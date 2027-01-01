package recovery

import (
	"encoding/binary"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestChainAllocOfImage: the image of an undo page names the undo record only when
// its last record is a CHAINALLOC of the transaction of the WAL record (rmp #3970).
func TestChainAllocOfImage(t *testing.T) {
	testfw.Begin(t)
	const txid, page, lower = 1<<63 | 7, 9, 400
	const off = lower - undo.ChainAllocBytes
	image := func(edit func(img []byte)) wal.BlockView {
		img := make([]byte, pagefile.PageSize)
		img[off] = byte(undo.KindChainAlloc)
		binary.LittleEndian.PutUint64(img[off+8:], txid)
		binary.LittleEndian.PutUint64(img[lower-8:], undo.ChainAllocBytes)
		edit(img)
		return wal.BlockView{PageNo: page, Image: img}
	}
	intact := image(func([]byte) {})
	hole := intact
	hole.HoleOffset, hole.HoleBytes = off, 8
	for _, tc := range []struct {
		name  string
		b     wal.BlockView
		lower uint16
		ok    bool
	}{
		{"its own", intact, lower, true},
		{"of another transaction", image(func(img []byte) { img[off+8]++ }), lower, false},
		{"of another kind", image(func(img []byte) { img[off]++ }), lower, false},
		{"of another size", image(func(img []byte) { img[lower-8]++ }), lower, false},
		{"a later record", intact, lower + undo.ChainAllocBytes, false},
		{"no record", intact, undo.PageHeaderBytes, false},
		{"inside the hole", hole, lower, false},
		{"beyond the page", intact, pagefile.PageSize + 8, false},
	} {
		ptr, ok := chainAllocOfImage(tc.b, tc.lower, txid)
		if ok != tc.ok || ok && ptr != uint64(undo.MakePtr(page, off)) {
			t.Errorf("%s: pointer %#x, %v; want ok %v", tc.name, ptr, ok, tc.ok)
		}
	}
}
