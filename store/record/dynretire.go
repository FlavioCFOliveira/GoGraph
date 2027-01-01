package record

import (
	"encoding/binary"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Retiring empty dynamic pages (storage format amendment, sprint 382 DECISION
// 542, task 3436 FINDING 4596; the W7 rule of dynstore.go).
//
// When purge frees the last run of a dynamic page, the same PURGE REMOVE
// record — under the page's exclusive latch and its space-map page's — applies
// DYN_RETIRE to the page (bitmap bit 255 set; the page keeps its DYNAMIC
// header, which the generic page validation of §4.4 requires of a written
// page) and sets its space-map field to FREE. A writer that latches the page
// afterwards with a stale home or reservation decodes a retired head and
// retries elsewhere (errSpaceLost); the allocator re-initialises the page
// (INIT) when it hands it out again. Purge is the only path that retires:
// rollback frees runs but never allocates or frees pages (§15.5), and an
// empty OPEN page it leaves is adopted again by writers.

// retireFrame retires the empty dynamic page held exclusively in frame f
// (purge has freed its last run; the caller called BeginChange on f): it sets
// bitmap bit 255 with an atomic store and appends DYN_RETIRE to ops. A page
// that is not empty fails with an error wrapping [ErrCorrupt] and changes
// nothing.
func (s *DynStore) retireFrame(f uint32, page uint64, ops *wal.OpBuffer) error {
	var head [dynHeadWords]uint64
	s.io.arena.CopyWords(f, 0, head[:])
	dh, err := decodeDynHead(&head, page, false)
	if err != nil {
		return err
	}
	if dh.hdr.ItemCount != 0 || dh.bm.freeUnits() != DynUnitsPerPage {
		return dynCorrupt(page, "retired dynamic page is not empty")
	}
	w := s.io.arena.Words(f)
	atomic.StoreUint64(&w[dynBitmapWord+3], dynRetiredBit)
	ops.DynRetire()
	return nil
}

// dropHome forgets page as a home page: the claim on it is dropped and the
// stream that held it as its home looks for another. Called after a retired
// page's record is logged.
func (s *DynStore) dropHome(page uint64) {
	sh := &s.claims[page%claimShards]
	sh.mu.Lock()
	owner, ok := sh.pages[page]
	if ok {
		delete(sh.pages, page)
	}
	sh.mu.Unlock()
	if ok && int(owner) < len(s.homes) {
		s.homes[owner].CompareAndSwap(page, 0)
	}
}

// ApplyDynamicOp applies op to page, the image of props.bin dynamic page
// pageNo, with the semantics the live write paths apply (§10.1, §14.4): INIT
// (DYNAMIC only), PUT, ZERO, HDR, UNITS_SET and DYN_RETIRE. It is the redo of
// every op logged on a dynamic page (recovery, task 3447); the page LSN is the
// caller's. Every operand is checked before anything is written; a failed
// check leaves the page unchanged and returns a *pagefile.CorruptError.
//
// ApplyDynamicOp is a pure function of its arguments: safe for concurrent use
// on distinct pages.
func ApplyDynamicOp(pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	le := binary.LittleEndian
	switch op.Code {
	case wal.OpInit:
		if pagefile.PageType(op.PageType) != pagefile.PageTypeDynamic || op.Owner != 0 || len(op.Data) != 0 {
			return dynCorrupt(pageNo, "INIT of a dynamic page with another type, an owner or header bytes")
		}
		clear(page[:])
		h := dynHeaderWords()
		for i, w := range h {
			le.PutUint64(page[8*i:], w)
		}
		return nil
	case wal.OpPut:
		if int(op.Offset) < pagefile.PageHeaderBytes || len(op.Data) > pagefile.PageSize-int(op.Offset) {
			return dynCorrupt(pageNo, "PUT outside the dynamic page body")
		}
		copy(page[op.Offset:], op.Data)
		return nil
	case wal.OpZero:
		if int(op.Offset) < pagefile.PageHeaderBytes || int(op.Length) > pagefile.PageSize-int(op.Offset) {
			return dynCorrupt(pageNo, "ZERO outside the dynamic page body")
		}
		clear(page[op.Offset : int(op.Offset)+int(op.Length)])
		return nil
	case wal.OpHdr:
		if op.Lower != 0 || op.Upper != 0 || op.ItemCount > DynUnitsPerPage {
			return dynCorrupt(pageNo, "HDR of a dynamic page out of range")
		}
		w3 := le.Uint64(page[24:])
		le.PutUint64(page[24:], withItemCount(w3, int(op.ItemCount)))
		return nil
	case wal.OpUnitsSet:
		if op.Count == 0 || int(op.FirstUnit) > DynUnitsPerPage-int(op.Count) || op.UnitValue > 1 {
			return dynCorrupt(pageNo, "UNITS_SET out of range")
		}
		var bm dynBitmap
		for i := range bm {
			bm[i] = le.Uint64(page[pagefile.PageHeaderBytes+8*i:])
		}
		bm.set(int(op.FirstUnit), int(op.Count), op.UnitValue == 1)
		for i, w := range bm {
			le.PutUint64(page[pagefile.PageHeaderBytes+8*i:], w)
		}
		return nil
	case wal.OpDynRetire:
		var head [dynHeadWords]uint64
		for i := range head {
			head[i] = le.Uint64(page[8*i:])
		}
		dh, err := decodeDynHead(&head, pageNo, false)
		if err != nil {
			return err
		}
		if dh.hdr.ItemCount != 0 || dh.bm.freeUnits() != DynUnitsPerPage {
			return dynCorrupt(pageNo, "DYN_RETIRE of a dynamic page that is not empty")
		}
		le.PutUint64(page[pagefile.PageHeaderBytes+24:], dynRetiredBit)
		return nil
	}
	return dynCorrupt(pageNo, fmt.Sprintf("op 0x%02x on a dynamic page", uint8(op.Code)))
}
