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
// context and, half a ring ahead, hints the prefetcher (tasks 3403, 3404).
// The cursor reads each record through the scan's BulkRead ring
// (record.NodeStore.ReadVia, record.RelStore.ReadVia): the first read of a
// page faults it into a frame the ring recycles, and the slot reads that
// follow raise the frame's usage to 1 at most, so a scan neither claims
// frames of the shared CLOCK pool nor makes its pages look hot.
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
	*s = idScan{kind: kind, next: from, end: end}
	if from >= end {
		return nil
	}
	last, ok := recordPage(kind, end-1)
	if !ok {
		// The high-water never exceeds the id space; a caller's to may.
		last, _ = recordPage(kind, from)
	}
	s.lastPage = last
	if k.pager == nil {
		return nil
	}
	r, err := pagecache.NewRing(&pagecache.RingConfig{
		Pager:      k.pager,
		Evictor:    k.ev,
		Strategy:   pagecache.BulkRead,
		Prefetcher: k.pf,
	})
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
	s.next++
	if s.havePage && page == s.page {
		return id, true, nil
	}
	s.page, s.havePage = page, true
	if err := ctx.Err(); err != nil {
		s.stop()
		return 0, false, err
	}
	if s.ring == nil {
		return id, true, nil
	}
	if page >= s.prefetchAt && page < s.lastPage {
		ahead := min(uint64(max(1, s.ring.Len()/2)), s.lastPage-page)
		// A dropped hint only costs the read-ahead; the record read through
		// the ring still makes the page resident.
		s.ring.Prefetch(s.kind, page+1, ahead)
		s.prefetchAt = page + max(1, ahead/2)
	}
	return id, true, nil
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
