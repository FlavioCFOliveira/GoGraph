package storecheck

import (
	"encoding/binary"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// loadRechecks fills crossref.rechecks with the index entries that purge has still to
// check again: those named by a no-flip record (§13.3) in the live undo of a
// transaction that did not commit (§15.6). Until purge reaches the transaction such an
// entry may be one that no version justifies.
//
// The files do not always show how far purge came. When it finished a transaction but
// could not move the head of the stream (D646) and freed no page past it, the records
// still count as pending: the next open hands them to purge again.
func (c *checker) loadRechecks() error {
	x := c.s3
	x.rechecks = map[recheck]struct{}{}
	for _, st := range c.s2.streams {
		var p page
		loaded := uint64(0)
		for _, r := range st.unpurged() {
			if _, committed := x.txCommit[r.txid]; committed || r.kind != undo.KindIndexInsert && r.kind != undo.KindIndexBit {
				continue
			}
			if pg := r.ptr.Page(); pg != loaded {
				if err := c.readPage(pagefile.FileKindUndo, pg, &p); err != nil {
					return err
				}
				loaded = pg
			}
			b := p[r.ptr.Offset():][:r.bytes]
			le := binary.LittleEndian
			tree := le.Uint32(b[16:])
			if r.kind == undo.KindIndexInsert {
				key := b[24:][:min(int(le.Uint16(b[20:])), r.bytes-32)]
				if len(key) > 1+8 && key[0] == 0 {
					x.rechecks[recheck{tree, string(key[1:])}] = struct{}{}
				}
			} else if w0, w1 := le.Uint64(b[24:]), le.Uint64(b[32:]); uint32(w0) == 1 { //nolint:gosec // G115: the low half marks a no-flip record
				x.rechecks[recheck{tree, tokenRecheck(uint32(w0>>32), w1<<6|uint64(b[20]&63))}] = struct{}{}
			}
		}
	}
	return nil
}

// unpurged returns the records of the stream that purge has still to visit: it never
// visits again the rest of a transaction whose head page it has freed.
func (st *streamInfo) unpurged() []undoRec {
	if !st.purged {
		return st.recs
	}
	i := slices.IndexFunc(st.recs, func(r undoRec) bool { return r.kind == undo.KindTxHdr })
	if i < 0 {
		return nil
	}
	return st.recs[i:]
}

// recheck names an index entry: its tree, and its key or, in a token index, the token
// and the id of its bit.
type recheck struct {
	tree uint32
	key  string
}

func tokenRecheck(token uint32, id uint64) string {
	var kb [16]byte
	return string(binary.LittleEndian.AppendUint64(index.TokenKey(&kb, token, id), id))
}

// recheckPending reports whether purge has still to check the entry key of tree.
func (c *checker) recheckPending(tree uint32, key string) bool {
	_, ok := c.s3.rechecks[recheck{tree, key}]
	return ok
}
