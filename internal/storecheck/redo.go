package storecheck

import (
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Redo of the WAL tail (§14.3, §14.4, §15.7 step 4). A closed store's data
// files hold the state at the last checkpoint's redo position P0 plus every
// page flushed after it; the records at or after P0 that no flush covered —
// the count fold of the final checkpoint at least (§15.3 step 3) — live only
// in the log, and recovery redoes them at the next open. The checker builds
// the same view: an in-memory overlay of every page a tail record changes,
// served by readPage before the file.

// tailRecord is one retained WAL record at or after P0.
type tailRecord struct {
	payload []byte
	pos     int64
	lsn     uint64
}

// pageKey names one page of one data file.
type pageKey struct {
	k  pagefile.FileKind
	pg uint64
}

// redoState is the overlay the redo pass built.
type redoState struct {
	pages map[pageKey]*page
	// reinit marks pages whose first block after P0 is an image or an init:
	// their on-disk copy may be torn (§15.7) and is not verified.
	reinit map[pageKey]bool
	// touched marks every page a tail block named.
	touched map[pageKey]bool
}

// redoTail applies the tail records to the overlay.
func (c *checker) redoTail(recs []tailRecord) error {
	r := &redoState{pages: map[pageKey]*page{}, reinit: map[pageKey]bool{}, touched: map[pageKey]bool{}}
	c.redo = r
	for i := range recs {
		if err := c.tick(); err != nil {
			return err
		}
		tr := &recs[i]
		rv, err := wal.DecodeRecord(tr.payload)
		if err != nil {
			continue // checkLog reported it
		}
		bc := rv.Blocks()
		for {
			b, ok := bc.Next()
			if !ok {
				break
			}
			if reason := c.redoBlock(r, b, tr.lsn); reason != "" {
				c.add(KindWALRecord, walFile, NoPage, tr.pos, "redo of %s page %d: %s", pagefile.FileKind(b.FileKind), b.PageNo, reason)
			}
		}
	}
	seed := c.seed()
	for key, p := range r.pages {
		k := key.k
		// The write-back seals a page; the log holds the changes only.
		pagefile.SetCRC(p, key.pg, k, seed)
		if key.pg < c.pages[k] {
			continue
		}
		n := key.pg + 1
		c.types[k] = append(c.types[k], make([]pagefile.PageType, n-c.pages[k])...)
		c.bad[k] = append(c.bad[k], make([]bool, n-c.pages[k])...)
		c.lsn[k] = append(c.lsn[k], make([]uint64, n-c.pages[k])...)
		c.pages[k] = n
	}
	return nil
}

// redoBlock redoes one block whose record ends at lsn.
func (c *checker) redoBlock(r *redoState, b wal.BlockView, lsn uint64) string {
	k := pagefile.FileKind(b.FileKind)
	if !k.Valid() || c.files[k] == nil {
		return "block of an absent data file"
	}
	key := pageKey{k, b.PageNo}
	first := !r.touched[key]
	r.touched[key] = true
	var p page
	switch {
	case b.Flags&wal.BlockImage != 0:
		if err := b.RestoreImage(p[:]); err != nil {
			return err.Error()
		}
		if first {
			r.reinit[key] = true
		}
	case b.Flags&wal.BlockWillInit != 0:
		if err := applyOps(k, b.PageNo, &p, b.Ops, 0); err != nil {
			return err.Error()
		}
		if first {
			r.reinit[key] = true
		}
	case b.Flags&wal.BlockOps != 0:
		if cur, ok := r.pages[key]; ok {
			p = *cur
		} else if err := c.readDisk(k, b.PageNo, &p); err != nil {
			return err.Error()
		}
		if binary.LittleEndian.Uint64(p[:8]) >= lsn {
			return "" // the page already holds the change
		}
		if err := applyOps(k, b.PageNo, &p, b.Ops, fixedWidth(&p)); err != nil {
			return err.Error()
		}
	default:
		return ""
	}
	binary.LittleEndian.PutUint64(p[:8], lsn)
	h, err := pagefile.DecodeHeader(p[:])
	if err == nil {
		err = h.Validate(k, b.PageNo)
	}
	if err != nil {
		return fmt.Sprintf("page invalid after redo: %v", err)
	}
	r.pages[key] = &p
	return ""
}

// opAllowed reports whether a page of type typ (other than B+tree,
// root-directory and dynamic pages) is written with op code (§14.4).
func opAllowed(typ pagefile.PageType, code wal.OpCode) bool {
	switch typ {
	case pagefile.PageTypeSpaceMap:
		return code == wal.OpInit || code == wal.OpMapSet
	case pagefile.PageTypeMeta:
		return code == wal.OpMetaSet
	case pagefile.PageTypeNodeRecords, pagefile.PageTypeRelRecords:
		return code == wal.OpPut || code == wal.OpZero
	case pagefile.PageTypeOverflow:
		return code == wal.OpInit || code == wal.OpHdr || code == wal.OpPut || code == wal.OpZero
	case pagefile.PageTypeUndo:
		return code == wal.OpInit || code == wal.OpHdr || code == wal.OpAppend || code == wal.OpPut || code == wal.OpZero
	case pagefile.PageTypeUndoDirectory:
		return code == wal.OpInit || code == wal.OpPut || code == wal.OpZero
	}
	return false
}

// fixedWidth returns the FIXED entry width of a B+tree page (§11.1), else 0.
func fixedWidth(p *page) uint16 {
	switch pagefile.PageType(p[12]) {
	case pagefile.PageTypeBTreeLeaf, pagefile.PageTypeBTreeInternal:
		if btree.Layout(p[btOffLayout]) == btree.LayoutFixed {
			return binary.LittleEndian.Uint16(p[btOffEntryWidth:])
		}
	}
	return 0
}

// applyOps applies one block's op stream to p (§14.4).
func applyOps(k pagefile.FileKind, pg uint64, p *page, ops []byte, width uint16) error {
	if err := wal.ValidateOps(ops, width); err != nil {
		return err
	}
	typ := pagefile.PageType(p[12])
	cur := wal.NewOpCursor(ops, width)
	for {
		op, ok, err := cur.Next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if op.Code == wal.OpInit {
			typ = pagefile.PageType(op.PageType)
		} else if typ == pagefile.PageTypeNone {
			return fmt.Errorf("op %#x on a page that was never initialised", op.Code)
		}
		if err := applyOp(k, pg, typ, p, op); err != nil {
			return err
		}
	}
}

// applyOp applies one op to a page of type typ: B+tree and root-directory
// pages through btree.ApplyOp, dynamic pages through record.ApplyDynamicOp,
// the other types by the generic ops of §14.4 they are written with.
func applyOp(k pagefile.FileKind, pg uint64, typ pagefile.PageType, p *page, op wal.Op) error {
	switch typ {
	case pagefile.PageTypeBTreeLeaf, pagefile.PageTypeBTreeInternal, pagefile.PageTypeRootDirectory:
		return btree.ApplyOp(k, pg, p, op)
	case pagefile.PageTypeDynamic:
		return record.ApplyDynamicOp(pg, p, op)
	}
	if !opAllowed(typ, op.Code) {
		return fmt.Errorf("op %#x not applicable to page type %d", op.Code, typ)
	}
	le := binary.LittleEndian
	switch op.Code {
	case wal.OpInit:
		if len(op.Data) > pageSize-pagefile.PageHeaderBytes {
			return fmt.Errorf("INIT header bytes overrun the page")
		}
		clear(p[:])
		p[12], p[13] = op.PageType, pagefile.PageFormatVersion
		le.PutUint64(p[16:], op.Owner)
		copy(p[pagefile.PageHeaderBytes:], op.Data)
	case wal.OpPut:
		off := int(op.Offset)
		if off < pagefile.PageHeaderBytes || len(op.Data) > pageSize-off {
			return fmt.Errorf("PUT outside the page body")
		}
		copy(p[off:], op.Data)
	case wal.OpZero:
		off, n := int(op.Offset), int(op.Length)
		if off < pagefile.PageHeaderBytes || n > pageSize-off {
			return fmt.Errorf("ZERO outside the page body")
		}
		clear(p[off : off+n])
	case wal.OpHdr:
		if op.Lower > op.Upper || int(op.Upper) > pageSize {
			return fmt.Errorf("HDR bounds out of range")
		}
		le.PutUint16(p[24:], op.Lower)
		le.PutUint16(p[26:], op.Upper)
		le.PutUint16(p[28:], op.ItemCount)
	case wal.OpAppend:
		lower, upper, items := int(le.Uint16(p[24:])), int(le.Uint16(p[26:])), le.Uint16(p[28:])
		n := len(op.Data)
		if upper != pageSize || lower < undo.PageHeaderBytes || lower%8 != 0 || n > upper-lower || items == ^uint16(0) {
			return fmt.Errorf("APPEND does not fit the undo page")
		}
		copy(p[lower:], op.Data)
		le.PutUint16(p[24:], uint16(lower+n)) //nolint:gosec // G115: lower+n <= PageSize, checked above
		le.PutUint16(p[28:], items+1)
	case wal.OpMapSet:
		w, shift, ok := pagefile.SpaceMapField(op.PageInGroup)
		if !ok || op.MapCode > uint8(pagefile.SpaceRetired) {
			return fmt.Errorf("MAP_SET field or code out of range")
		}
		le.PutUint64(p[8*w:], pagefile.WithSpaceCode(le.Uint64(p[8*w:]), shift, pagefile.SpaceCode(op.MapCode)))
	case wal.OpMetaSet:
		w, ok := pagefile.MetaSlotWord(int(op.Slot))
		if !ok {
			return fmt.Errorf("META_SET slot out of range")
		}
		le.PutUint64(p[8*w:], op.Value)
	}
	return nil
}
