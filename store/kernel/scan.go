package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// idScan walks the ids [next, end) of one id-addressed record file (nodes.bin
// or rels.bin) in ascending order, page by page (§5.3 places id/slotsPerPage
// on page 2 + id/slotsPerPage). At every new page it checks the scan's
// context and, once the page cache has had to evict pages, hints the
// prefetcher half a ring ahead (tasks 3403, 3404): while the store fits in the
// cache there is nothing to read ahead.
// The cursor reads each record through the scan's BulkRead ring
// (record.NodeStore.ReadVia, record.RelStore.ReadVia): the first read of a
// page faults it into a frame the ring recycles, and the slot reads that
// follow raise the frame's usage to 1 at most, so a scan neither claims
// frames of the shared CLOCK pool nor makes its pages look hot.
//
// The high-water never falls, so after a large delete, or the rollback of a large
// create, most pages below it hold no record: a graph of 5 nodes read about 7800 pages
// per scan after one failed statement that created 1 000 000 (rmp #3912). A scan of more
// than one page therefore passes over the pages whose ids are all free
// (record.FreeIDs.Words). It reads that tree after its snapshot was taken, so no record
// the snapshot sees is passed over; a page freed since is only read in vain.
//
// An idScan is owned by its cursor's goroutine; it is not safe for concurrent
// use. The zero value is an ended scan.
type idScan struct {
	ring       *pagecache.Ring
	next, end  uint64
	page       uint64
	lastPage   uint64
	prefetchAt uint64
	kind       pagefile.FileKind
	havePage   bool

	// free, when non-nil, is consulted at every new page. nextLive is the first
	// id after the current page that lies on a page not wholly free. words[wi:wn]
	// are the entries read ahead and not yet passed; noMore says that the tree
	// holds none after them.
	free     *record.FreeIDs
	nextLive uint64
	wi, wn   int
	noMore   bool
	words    [freeWordBatch]record.FreeWord
}

// freeWordBatch is the number of free-id entries, of 64 ids each, a scan reads at once.
// Between batches it holds nothing of the tree.
const freeWordBatch = 32

// idsPerPage returns the number of ids of one record page of kind.
func idsPerPage(kind pagefile.FileKind) uint64 {
	if kind == pagefile.FileKindNodes {
		return record.NodeSlotsPerPage
	}
	return record.RelSlotsPerPage
}

// recordPage returns the record page of id in data file kind, or false for an
// id outside the file's id space.
func recordPage(kind pagefile.FileKind, id uint64) (uint64, bool) {
	if kind == pagefile.FileKindNodes {
		p, _, ok := record.NodeLocation(id)
		return p, ok
	}
	p, _, ok := record.RelLocation(id)
	return p, ok
}

// start begins a scan of the ids [from, to) of data file kind that lie below
// the allocator high-water hw; to = 0 means no upper bound. Ids at or above
// hw were never handed out, so no snapshot can see a record there. When k has
// a pager it opens the scan's ring; a ring that cannot be created is an
// error.
func (s *idScan) start(k *Kernel, kind pagefile.FileKind, from, to, hw uint64) error {
	s.stop()
	end := hw
	if to != 0 && to < end {
		end = to
	}
	s.kind, s.next, s.end = kind, from, end
	s.page, s.lastPage, s.prefetchAt, s.havePage = 0, 0, 0, false
	s.free, s.nextLive, s.wi, s.wn, s.noMore = nil, 0, 0, 0, false
	if from >= end {
		return nil
	}
	last, ok := recordPage(kind, end-1)
	if !ok {
		// The high-water never exceeds the id space; a caller's to may.
		last, _ = recordPage(kind, from)
	}
	s.lastPage = last
	if first, ok := recordPage(kind, from); ok && first < last {
		s.free = k.freeIDs
	}
	if k.pager == nil {
		return nil
	}
	cfg := pagecache.RingConfig{Pager: k.pager, Evictor: k.ev, Strategy: pagecache.BulkRead}
	if k.ahead.Crowded() {
		cfg.Prefetcher = k.pf
	}
	r, err := pagecache.NewRing(&cfg)
	if err != nil {
		s.next = s.end
		return err
	}
	s.ring = r
	return nil
}

// step returns the next id of the scan and true, or false at its end. It
// returns ctx's error, checked once per page.
func (s *idScan) step(ctx context.Context) (uint64, bool, error) {
	if s.next >= s.end {
		s.stop()
		return 0, false, nil
	}
	id := s.next
	page, ok := recordPage(s.kind, id)
	if !ok {
		s.stop()
		return 0, false, nil
	}
	if s.havePage && page == s.page {
		s.next++
		return id, true, nil
	}
	if err := ctx.Err(); err != nil {
		s.stop()
		return 0, false, err
	}
	if s.free != nil {
		var err error
		if id, err = s.passFree(ctx, id); err != nil {
			s.stop()
			return 0, false, err
		}
		if id >= s.end {
			s.stop()
			return 0, false, nil
		}
		page, _ = recordPage(s.kind, id) // below end: in the id space
	}
	s.next, s.page, s.havePage = id+1, page, true
	if s.ring == nil {
		return id, true, nil
	}
	if page >= s.prefetchAt && page < s.lastPage && (s.free == nil || s.nextLive == (id/idsPerPage(s.kind)+1)*idsPerPage(s.kind)) {
		ahead := min(uint64(max(1, s.ring.Len()/2)), s.lastPage-page)
		// A dropped hint only costs the read-ahead; the record read through
		// the ring still makes the page resident.
		s.ring.Prefetch(s.kind, page+1, ahead)
		s.prefetchAt = page + max(1, ahead/2)
	}
	return id, true, nil
}

// passFree returns the first id at or after id, the first one of a page the scan
// comes to, that lies on a page not wholly free, or end. It then looks one page further
// ([idScan.nextLive]), so that the read-ahead does not fetch a page the scan passes over.
func (s *idScan) passFree(ctx context.Context, id uint64) (uint64, error) {
	live := s.nextLive
	if !s.havePage {
		var err error
		if live, err = s.liveFrom(ctx, id); err != nil {
			return 0, err
		}
	}
	if live >= s.end {
		return s.end, nil
	}
	per := idsPerPage(s.kind)
	next, err := s.liveFrom(ctx, (live/per+1)*per)
	s.nextLive = next
	return live, err
}

// liveFrom returns the first id at or after id that lies on a page of which some id of
// the scan's range is not free, or end. Its calls must not go back.
func (s *idScan) liveFrom(ctx context.Context, id uint64) (uint64, error) {
	per := idsPerPage(s.kind)
	for id < s.end {
		hi := min((id/per+1)*per, s.end)
		free, err := s.allFree(ctx, max(id, pagefile.FirstID), hi)
		if err != nil {
			return 0, err
		}
		if !free {
			return id, nil
		}
		id = hi
	}
	return s.end, nil
}

// allFree reports whether every id of [lo, hi) is free. Id 0 is never in the tree.
func (s *idScan) allFree(ctx context.Context, lo, hi uint64) (bool, error) {
	for lo < hi {
		entry := lo / pagefile.FreeIDBits
		upTo := min((entry+1)*pagefile.FreeIDBits, hi)
		bits, err := s.freeWord(ctx, entry)
		if err != nil {
			return false, err
		}
		n := upTo - lo // 1 to 64
		if want := ^uint64(0) >> (pagefile.FreeIDBits - n) << (lo % pagefile.FreeIDBits); bits&want != want {
			return false, nil
		}
		lo = upTo
	}
	return true, nil
}

// freeWord returns the bits of entry, 0 when the tree holds none.
func (s *idScan) freeWord(ctx context.Context, entry uint64) (uint64, error) {
	for {
		for s.wi < s.wn && s.words[s.wi].Entry < entry {
			s.wi++
		}
		if s.wi < s.wn {
			if w := s.words[s.wi]; w.Entry == entry {
				return w.Bits, nil
			}
			return 0, nil
		}
		if s.noMore {
			return 0, nil
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		kind := pagefile.IDNode
		if s.kind == pagefile.FileKindRels {
			kind = pagefile.IDRel
		}
		n, err := s.free.Words(ctx, kind, entry, s.words[:])
		if err != nil {
			return 0, err
		}
		s.wi, s.wn, s.noMore = 0, n, n < len(s.words)
	}
}

// stop ends the scan and closes its ring; the ring's frames stay in the
// shared pool. stop is idempotent.
func (s *idScan) stop() {
	if s.ring != nil {
		s.ring.Close()
		s.ring = nil
	}
	s.next = s.end
}
