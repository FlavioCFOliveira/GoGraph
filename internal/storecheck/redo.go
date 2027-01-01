package storecheck

import (
	"github.com/FlavioCFOliveira/GoGraph/internal/pageredo"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Redo of the WAL tail (§14.3, §14.4, §15.7 step 4). A closed store's data
// files hold the state at the last checkpoint's redo position P0 plus every
// page flushed after it; the records at or after P0 that no flush covered —
// the count fold of the final checkpoint at least (§15.3 step 3) — live only
// in the log, and recovery redoes them at the next open. The checker builds
// the same view: an in-memory overlay of every page a tail record changes,
// served by readPage before the file. Recovery and the checker share the code that
// applies a block (internal/pageredo).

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
			held := len(r.pages)
			reason := c.redoBlock(r, b, tr.lsn)
			if err := c.charge(int64(len(r.pages)-held) * pageSize); err != nil {
				return err
			}
			if reason != "" {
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
	if pageredo.Rebuilds(b) {
		if err := pageredo.Rebuild(&p, b, lsn); err != nil {
			return err.Error()
		}
		if first {
			r.reinit[key] = true
		}
		r.pages[key] = &p
		return ""
	}
	if cur, ok := r.pages[key]; ok {
		p = *cur
	} else if err := c.readDisk(k, b.PageNo, &p); err != nil {
		return err.Error()
	}
	applied, err := pageredo.Apply(&p, b, lsn)
	if err != nil {
		return err.Error()
	}
	if applied {
		r.pages[key] = &p
	}
	return ""
}
