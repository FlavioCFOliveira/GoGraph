package undo

import (
	"context"
	"math"
	"math/bits"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// wake.go — when the purge worker runs, and which streams a pass looks at.
//
// # One pass serves many transactions
//
// A pass costs about the same for one transaction as for sixty-four, so the end of a
// transaction does not start one. The worker runs
//
//   - at once, when purgeWakeTxs transactions have ended since the last pass began, or the
//     undo pages held have grown by a part of the space limit ([Purger.grown]);
//   - at once, when a writer waits for space or for the pace of purge (space.go), when a
//     budget is set that is exceeded, and when a reader ends that held back much;
//   - purgeQuiet after the last end of a transaction, or of a reader that held something
//     back, so a store that comes to rest is purged to the end;
//   - after a wait when the last pass left work that nobody announces ([Purger.waitAfter]).
//
// Otherwise it sleeps without a timer: a store at rest costs nothing.
//
// # The end of a writer
//
// A transaction is counted when it releases its undo stream ([Purger.txEnded]). Its
// commit-status entry and its snapshot go a moment later, and a pass that came between
// would have to come again. So the count only raises Purger.wakeBelow, and the end of the
// snapshot, which every transaction of the engine reports ([Purger.ReaderEnded]), wakes the
// worker.

const (
	// purgeWakeTxs is the number of ended transactions that starts a pass.
	purgeWakeTxs = 64
	// purgeWakeLag is the number of commits after a reader began from which its end starts a
	// pass at once.
	purgeWakeLag = DefaultPurgeMaxTxs
	// purgeQuiet is the time without the end of a transaction after which a pass takes what
	// has ended. It is longer than a commit with a sync, or the commits of one writer would
	// each get a pass.
	purgeQuiet = 20 * time.Millisecond
	// purgeBusyWait is the least wait after a busy latch while fewer than purgeFarBehind
	// transactions wait: the next ends start a pass sooner than a repeated one is of use.
	purgeBusyWait  = 10 * time.Millisecond
	purgeFarBehind = 4 * purgeWakeTxs
	// maxWakePages bounds the growth of the undo pages between two passes (16 MiB).
	maxWakePages = 1024
)

// streamSet is a set of undo streams. It is a plain value of one goroutine.
type streamSet [MaxStreams / 64]uint64

func (s *streamSet) set(i int)      { s[i/64] |= 1 << (i % 64) }
func (s *streamSet) clear(i int)    { s[i/64] &^= 1 << (i % 64) }
func (s *streamSet) has(i int) bool { return s[i/64]&(1<<(i%64)) != 0 }
func (s *streamSet) empty() bool    { return *s == streamSet{} }

// all yields the streams of s in ascending order. The set may change meanwhile: a stream
// added in the word that is being read is left for the next walk.
func (s *streamSet) all(yield func(int) bool) {
	for w := range s {
		for b := s[w]; b != 0; b &= b - 1 {
			if !yield(w*64 + bits.TrailingZeros64(b)) {
				return
			}
		}
	}
}

// streamMarks is a streamSet that any number of goroutines add to while one takes from it.
type streamMarks [MaxStreams / 64]atomic.Uint64

// set marks stream i. A mark that is there already serves the caller too: whoever takes it
// later reads what the caller wrote before the call.
func (m *streamMarks) set(i int) {
	if w, b := &m[i/64], uint64(1)<<(i%64); w.Load()&b == 0 {
		w.Or(b)
	}
}

// moveTo takes every mark and adds it to s.
func (m *streamMarks) moveTo(s *streamSet) {
	for w := range m {
		if m[w].Load() != 0 {
			s[w] |= m[w].Swap(0)
		}
	}
}

// txEnded tells the store's purge, if any, that a transaction has ended. It never blocks.
func (s *Store) txEnded() {
	if p := s.purger.Load(); p != nil {
		p.txEnded()
	}
}

// txEnded counts a transaction that has ended. The caller has released its undo stream; the
// commit-status entry and the snapshot of the transaction may still be there.
func (p *Purger) txEnded() {
	n := p.unseen.Add(1)
	p.stir()
	if n == 2*purgeWakeTxs {
		p.Notify() // no snapshot has ended since: a caller below graph/lpg/paged
		return
	}
	if n == purgeWakeTxs || p.grown() {
		p.wakeBelow.Store(math.MaxUint64) // the next snapshot that ends wakes the worker
	}
}

// stir asks for a pass once purgeQuiet has gone by without the end of a transaction. It never
// blocks, and costs one atomic load while such a request stands.
func (p *Purger) stir() {
	if p.stirred.Load() || !p.stirred.CompareAndSwap(false, true) {
		return
	}
	select {
	case p.stirs <- struct{}{}:
	default: // one that a pass has overtaken is still there, and does as well
	}
}

// takeEnds begins a pass: it answers the calls of [Purger.Notify] and [Purger.stir] and takes
// the count of the ended transactions. The pass sees whatever ended before: it reads the marks,
// the frontier and the horizon afterwards. The channels are emptied first: a call made after its
// flag is false again is for the next pass, and must stay.
func (p *Purger) takeEnds() {
	select {
	case <-p.wake:
	default:
	}
	p.wakePending.Store(false)
	select {
	case <-p.stirs:
	default:
	}
	p.stirred.Store(false)
	if p.unseen.Load() > 0 {
		p.history.Store(max(p.history.Load(), 1)) // before the count goes ([Purger.Stats])
		p.unseen.Store(0)
	}
}

// grown reports whether the undo pages held have grown since the last pass by a sixteenth of
// the space limit, or of the retention budget when that is less, at most maxWakePages.
func (p *Purger) grown() bool {
	limit := p.s.spaceLimit
	if p.ret != nil {
		if b := p.ret.Bytes(); b > 0 {
			limit = min(limit, b)
		}
	}
	step := min(max(limit/pagefile.PageSize/16, 1), maxWakePages)
	return p.s.livePages.Load()-p.seenPages.Load() >= step
}

// pageLinked wakes purge when the undo pages have grown enough for a pass. An open
// transaction calls it: a reader may have to be revoked before that transaction ends.
func (s *Store) pageLinked() {
	if p := s.purger.Load(); p != nil && p.grown() {
		p.Notify()
	}
}

// waitAfter returns how long the worker waits for a wake after a pass, 0 for as long as it
// takes. busy reports that a busy page latch ended the pass; backoff is the wait then.
func (p *Purger) waitAfter(busy bool, backoff time.Duration) time.Duration {
	if d := p.idle.Load(); d > 0 && !busy {
		return time.Duration(d) // test seam
	}
	switch {
	case p.waiting.Load() > 0:
		return pacedBackoff
	case p.overPace() && p.behind():
		return purgeMinBackoff // new writers will wait for this worker, and the end of none wakes it
	case busy && p.status.Entries() < purgeFarBehind:
		return max(backoff, purgeBusyWait)
	case busy:
		return backoff
	case p.again:
		return purgeMaxBackoff
	}
	return 0
}

// await waits until the next pass is due: a wake, the end of wait (0: none), or purgeQuiet
// after the last end of a transaction once something asked for a pass ([Purger.stir]). It
// reports false when ctx has ended.
func (p *Purger) await(ctx context.Context, timer *time.Timer, wait time.Duration) bool {
	if wait > 0 {
		timer.Reset(wait)
	} else {
		timer.Stop()
	}
	quiet, seen := false, int64(0)
	for {
		select {
		case <-ctx.Done():
			return false
		case <-p.wake:
			p.wakePending.Store(false)
			return true
		case <-p.stirs:
			if wait == 0 || wait > purgeQuiet {
				quiet, seen = true, p.unseen.Load()
				timer.Reset(purgeQuiet)
			}
		case <-timer.C:
			if n := p.unseen.Load(); quiet && n != seen {
				seen = n // more have ended; purgeWakeTxs of them end this
				timer.Reset(purgeQuiet)
				continue
			}
			return true
		}
	}
}
