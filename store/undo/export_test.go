package undo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// SetPurgeLoadFault installs f as the purge worker's page-load fault: every
// undo page purge copies afterwards, and every look for the next transaction in the notes
// of a stream (note.go), first calls f and fails with its error.
// A nil f removes it. Test-only seam (task 3498).
func SetPurgeLoadFault(p *Purger, f func(page uint64) error) {
	if f == nil {
		p.loadFault.Store(nil)
		return
	}
	p.loadFault.Store(&f)
}

// SetPurgeCopied installs f, which the purge worker calls with the size in bytes of each copy
// of undo records into its image. A nil f removes it. Test-only seam (rmp #4182).
func SetPurgeCopied(p *Purger, f func(page uint64, bytes int)) {
	if f == nil {
		p.copied.Store(nil)
		return
	}
	p.copied.Store(&f)
}

// SetPurgeLooked installs f, which is called whenever the horizon is computed to learn whether purge is
// behind ([Purger.behind]). A nil f removes it. Test-only seam (rmp #4222).
func SetPurgeLooked(p *Purger, f func()) {
	if f == nil {
		p.looked.Store(nil)
		return
	}
	p.looked.Store(&f)
}

// PacedWriters returns the number of writers that wait for the pace of purge.
func PacedWriters(p *Purger) int { return int(p.waiting.Load()) }

// SetPurgeReadyFault installs f as the purge worker's readiness fault: a head
// transaction whose txid f reports true is treated as not yet having released
// its stream (the window between a commit's publication and its release). A
// nil f removes it. Test-only seam (task 3474).
func SetPurgeReadyFault(p *Purger, f func(txid uint64) bool) {
	if f == nil {
		p.readyFault.Store(nil)
		return
	}
	p.readyFault.Store(&f)
}

// SetPurgeHoldFrees installs f as the purge worker's leftover-free hold: a
// pass skips the leftover frees, and the frees under a deferred head advance
// (D646), of every stream f reports true for, as a purge that lags behind its
// head advances. A nil f removes it. Test-only seam (tasks 3523, 3532).
func SetPurgeHoldFrees(p *Purger, f func(stream int) bool) {
	if f == nil {
		p.holdFrees.Store(nil)
		return
	}
	p.holdFrees.Store(&f)
}

// SetPurgeDeferStep installs f, which the purge worker calls when the advance of a purged
// transaction is deferred, before and after the record that makes it durable that the
// transaction is purged. When f(false) returns false the record is not logged, as before
// rmp #4111. A nil f removes it. Test-only seam.
func SetPurgeDeferStep(p *Purger, f func(marked bool) bool) {
	if f == nil {
		p.deferStep.Store(nil)
		return
	}
	p.deferStep.Store(&f)
}

// SetTxHdrLogFault installs f as the store's TXHDR logging fault: every COMMIT
// or END record first calls f with its type while the TXHDR page latch and the
// active-transaction shard lock are held, before the record is logged. A nil f
// removes it. Test-only seam (sprint 382 D653).
func SetTxHdrLogFault(s *Store, f func(typ wal.RecordType)) {
	if f == nil {
		s.logFault.Store(nil)
		return
	}
	s.logFault.Store(&f)
}

// HeldTx is a Tx as a transaction holds it: what a second release of it would end.
type HeldTx struct {
	tx *Tx
	s  *Store
	st stream
}

// TakeTx takes a Tx from the pool of s for another transaction.
func TakeTx(s *Store) *HeldTx {
	h := &HeldTx{s: s}
	h.tx, _ = s.txPool.Get().(*Tx)
	h.tx.s, h.tx.st, h.tx.txid = s, &h.st, 1
	h.st.owner.Store(1)
	return h
}

// Held reports whether the transaction still holds its Tx.
func (h *HeldTx) Held() bool { return h.tx.s == h.s && h.st.owner.Load() == 1 }

// GiveBack returns the Tx to the pool.
func (h *HeldTx) GiveBack() {
	h.tx.s, h.tx.st, h.tx.txid = nil, nil, 0
	h.s.txPool.Put(h.tx)
}

// FillQueue leaves p a queue that takes no job.
func FillQueue(p *RollbackPool) { p.queue = make(chan rollbackJob) }

// ClearFailure makes a store that has failed serve again.
func ClearFailure(s *Store) { s.failed.Store(nil) }

// SetPurgePassEnd installs f as the end of every purge pass: it runs when the work of the pass is
// done, before the pass says which readers it waits for. A nil f removes it. Test-only seam (rmp #4019).
func SetPurgePassEnd(p *Purger, f func()) {
	if f == nil {
		p.passEnd.Store(nil)
		return
	}
	p.passEnd.Store(&f)
}

// SetPurgeIdle makes the worker wait d after a pass that ran to its end, so that only a wake
// begins the next one. Test-only seam (rmp #4019).
func SetPurgeIdle(p *Purger, d time.Duration) { p.idle.Store(int64(d)) }

// SetLoadStep installs f to run before the load of a stream reads the page before
// another. A nil f removes it. Test-only seam (task 4127).
func SetLoadStep(s *Store, f func(stream int)) {
	if f == nil {
		s.loadStep.Store(nil)
		return
	}
	s.loadStep.Store(&f)
}

// ComparePurgeImage compares the image that the purge worker holds with its undo page and returns the
// number of words compared. The state of a TXHDR may differ (purge.go, "The image of a page").
// Call it on the purge goroutine ([SetPurgePassEnd]).
func ComparePurgeImage(p *Purger) (words int, err error) {
	if p.imgPage == 0 {
		return 0, nil
	}
	var now [pagefile.PageSize / 8]uint64
	if err := p.s.pager.ReadPage(context.Background(), pagefile.FileKindUndo, p.imgPage, &now); err != nil {
		return 0, err
	}
	for off := p.imgFrom; off < p.imgTo; {
		w := p.img[off/8]
		n := int(w >> 32)
		if n < FrameBytes {
			return words, fmt.Errorf("undo page %d, offset %d: no record frame in the image", p.imgPage, off)
		}
		for k := 0; k < n/8 && off+8*k < p.imgTo; k++ {
			if Kind(w) == KindTxHdr && (k == 2 || k == 4) {
				continue
			}
			if at := off/8 + k; p.img[at] != now[at] {
				return words, fmt.Errorf("undo page %d, record at %d, word %d: %#x in the image, %#x in the page", p.imgPage, off, k, p.img[at], now[at])
			}
			words++
		}
		off += n
	}
	return words, nil
}

// FailStore makes s fail.
func FailStore(s *Store) { _ = s.fail(errors.New("a failure for a test")) }

// RefuseNotes makes every stream of s one without notes, as a refused memory reservation does.
// Call it before the first transaction.
func RefuseNotes(s *Store) {
	for i := range s.streams {
		s.streams[i].unnoted.Store(true)
	}
}
