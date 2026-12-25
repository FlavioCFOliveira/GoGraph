package undo

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// space.go — the live undo space bound (sprint 382 task 3429; undo design §7;
// format §2.1 UndoSpaceLimit, §13.4).
//
// # What is counted
//
// Held undo space is counted exactly, in pages: an undo page is held from the
// UNDO_PAGE_INIT that links it into a stream ([Tx] growth) until the PURGE
// ADVANCE that frees it (purge.go). The store adds one page per link; purge
// subtracts the pages it frees and, at open, adds the pages that survived the
// restart ([Purger.Start] walks every stream's directory entry before any
// writer runs). Held bytes ([Store.HeldUndoBytes]) are held pages × PageSize —
// the space undo.bin cannot give back — not an estimate from record counts.
//
// Live bytes ([Store.LiveUndoBytes]), which admission and the retention budget
// bound, are the held bytes minus one page per idle stream (D652). A stream
// whose transactions are all purged, as purge last saw it, keeps the page its
// next transaction appends to — its tail page, or the full page a deferred head
// advance waits on (purge.go) — and purge never frees that page: it holds no
// history, so no revocation and no wait for purge can reclaim it. Counting it
// made the floor of live space one page per stream ever used (up to Streams ×
// PageSize), which writers spread over more streams whenever purge lagged, so
// a budget or limit below that floor revoked readers needlessly and refused
// every writer for ever (task 3532 FINDING 5822). Purge sees a stream's state
// change at the stream's next COMMIT or END, so a writer that begins on an
// idle stream has its first page uncounted until then: the live count is low
// by at most one page per stream, the same bound as the soft limit below.
//
// # The ladder when live space reaches the limit (undo design §7)
//
//  1. purge runs: a new writer wakes it;
//  2. the oldest revocable reader is revoked ([Retention], run by purge after
//     every pass), so the history it alone held becomes purgeable;
//  3. a new first write ([Store.Begin]) waits a bounded time — the backoff of
//     the current engine's vacuum, 256 yields then 64 sleeps of 100 µs, or a
//     second while purge makes room — and
//     then fails with [ErrUndoSpace]; an in-flight writer that needs a new
//     undo page fails with ErrUndoSpace at once and rolls back, which no
//     undo limit stops ([RollbackPool]).
//
// # Below the limit: writers wait for purge above the retention budget
//
// Purge is one goroutine. With more writers than processors it gets too little time
// to keep up, and the history grows to the limit although no reader needs it (rmp
// #3906: 8 writers on one processor were 12 000 transactions ahead after 4 s). So a
// new first write waits, within the same bound, while the live bytes exceed the
// retention budget ([Retention]) and purge has not reached its horizon
// ([Purger.behind]). It never fails for this, and it does not wait for history that a
// reader holds: no wait frees that. It waits in the same way while the commit-status
// rings are half full, because one sequential writer of small transactions is already
// faster than purge, whose passes end at each page latch the writer holds: the rings
// then filled although no reader was open, and the writer was refused (rmp #3959).
//
// While half of the undo space is used, or all of it, and purge works on history that no reader
// needs, the wait lasts until purge has made room, for at most a second: a transaction that begins
// just below the limit is refused in the middle, so writers that are faster than purge are slowed
// down to its pace and not refused (rmp #4064).
//
// A transaction that takes back what a failed one left ([Store.BeginPastLimit]) is not
// refused, as a rollback is not: refused, it would leave the definition of a failed
// CREATE in force (rmp #4038).
//
// The limit is soft by at most one page per stream: a writer admitted below
// the limit may still link pages until its own MaxTxUndoBytes, but each new
// page is refused once the limit is reached.
//
// # A disk that is full
//
// A rollback may have to log records that purge needs to find the index entries of what it
// undoes ([CLRLogger.Tx]), and so may need a page when undo.bin cannot grow. The last pages
// of the file are kept for that, one for each stream and at most maxReservePages: a writer
// that would get one of them makes the file grow first, and fails when it cannot (rmp
// #4091). The pages come back with purge. They can still run out, when a snapshot holds
// purge back while write after write fails.

// maxReservePages bounds the pages kept for rollbacks: half of a growth step of the file.
const maxReservePages = pagefile.FileGrowthBytes / pagefile.PageSize / 2

// Admission backoff of [Store.Begin] under space pressure: the bounded wait of
// the previous in-memory engine's vacuum.
const (
	admitYields = 256
	admitSleeps = 64
	admitSleep  = 100 * time.Microsecond
	// roomSleeps is the number of sleeps while the space runs out and purge makes room.
	roomSleeps = int(time.Second / admitSleep)
)

// LiveUndoBytes returns the live undo space, the space admission and the
// retention budget bound: the undo pages that hold history not yet purged, ×
// PageSize — [Store.HeldUndoBytes] minus the one page each idle stream keeps
// (see space.go, D652). It is not the space undo.bin holds. Two atomic loads;
// never negative.
func (s *Store) LiveUndoBytes() int64 {
	return max(s.livePages.Load()-s.floorPages.Load(), 0) * pagefile.PageSize
}

// HeldUndoBytes returns the undo space undo.bin holds: the undo pages linked
// into streams and not yet freed by purge, × PageSize, idle streams' pages
// included. It is exact for every page linked or freed since [New]; pages that
// survived a restart are included once [Purger.Start] has walked the streams.
// One atomic load.
func (s *Store) HeldUndoBytes() int64 { return s.livePages.Load() * pagefile.PageSize }

// UndoSpaceLimit returns the live undo space bound in force, in bytes.
func (s *Store) UndoSpaceLimit() int64 { return s.spaceLimit }

// overSpace reports whether live undo space has reached the limit.
func (s *Store) overSpace() bool { return s.LiveUndoBytes() >= s.spaceLimit }

// halfFull reports whether half of the undo space is in use.
func (s *Store) halfFull() bool { return s.LiveUndoBytes() >= s.spaceLimit/2 }

// makesRoom reports whether it is worth waiting for purge: it is behind its horizon and does not
// fail.
func (p *Purger) makesRoom() bool { return p.behind() && p.Retrying() == nil && p.Err() == nil }

// addLivePages adjusts the held page count by n (negative when purge frees).
func (s *Store) addLivePages(n int64) { s.livePages.Add(n) }

// wakePurge signals the store's purge, if any. It never blocks.
func (s *Store) wakePurge() {
	if p := s.purger.Load(); p != nil {
		p.Notify()
	}
}

// admit is step 3 of the ladder for a new writer: it returns at once while live
// undo space is below the limit; otherwise it wakes purge and waits, bounded and
// honouring ctx, for the space to fall below the limit, then fails with
// [ErrUndoSpace].
//
// Below the limit it waits for a purge that is behind ([Store.pace]).
func (s *Store) admit(ctx context.Context) error {
	if !s.overSpace() {
		return s.pace(ctx)
	}
	s.admitWait.Add(1)
	s.wakePurge()
	for range admitYields {
		runtime.Gosched()
		if !s.overSpace() {
			return nil
		}
	}
	timer := time.NewTimer(admitSleep)
	defer timer.Stop()
	p := s.purger.Load()
	for i := range roomSleeps {
		if i > 0 {
			if i >= admitSleeps && (p == nil || !p.makesRoom()) {
				break
			}
			timer.Reset(admitSleep)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if !s.overSpace() {
			return nil
		}
		s.wakePurge()
	}
	s.admitFail.Add(1)
	return s.spaceErr()
}

// spaceErr is the refusal of a write at the undo space limit. While purge keeps failing
// it says so: waiting does not help then (rmp #3948).
//
// Otherwise it says for how long a snapshot has kept purge from the history.
func (s *Store) spaceErr() error {
	held := ""
	if p := s.purger.Load(); p != nil {
		held = p.heldText()
		if cause := p.Retrying(); cause != nil {
			return fmt.Errorf("%w: %d live undo bytes, limit %d; purge keeps failing: %v", ErrUndoSpace, s.LiveUndoBytes(), s.spaceLimit, cause) //nolint:errorlint // the class of this error is ErrUndoSpace alone
		}
	}
	return fmt.Errorf("%w: %d live undo bytes, limit %d%s", ErrUndoSpace, s.LiveUndoBytes(), s.spaceLimit, held)
}

// pace makes a new writer wait, no longer than admit does, while the live undo bytes
// exceed the retention budget, or the commit-status rings are half full, and purge has
// history it may free. It fails only with
// ctx's error. The caller holds no latch; its snapshot holds the horizon at most where
// it is, which purge can reach.
func (s *Store) pace(ctx context.Context) error {
	p := s.purger.Load()
	over := func() bool { return p.overPace() || s.halfFull() }
	if p == nil || !over() || !p.behind() {
		return nil
	}
	s.paceWait.Add(1)
	metrics.IncCounter("undo.space.pace_waits", 1)
	passes, txs := p.reached.Load(), p.txs.Load()
	// Two passes that ran to their end since the wait began and purged nothing:
	// what is left waits for something else, such as the next page of a stream.
	done := func() bool {
		return !over() || !p.behind() || p.reached.Load() >= passes+2 && p.txs.Load() == txs
	}
	p.Notify()
	for range admitYields {
		runtime.Gosched()
		if done() {
			return nil
		}
	}
	timer := time.NewTimer(admitSleep)
	defer timer.Stop()
	for i := range roomSleeps {
		if i >= admitSleeps && (!s.halfFull() || !p.makesRoom()) {
			break
		}
		// Every time: with the writers waiting no commit wakes purge, which backs
		// off after a busy latch.
		p.Notify()
		if i > 0 {
			timer.Reset(admitSleep)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if done() {
			return nil
		}
	}
	return nil
}

// SpaceStats is a point-in-time view of the live undo space. It is a plain
// value.
type SpaceStats struct {
	// LiveBytes is [Store.LiveUndoBytes]; HeldBytes is [Store.HeldUndoBytes];
	// Limit is [Store.UndoSpaceLimit].
	LiveBytes, HeldBytes, Limit int64
	// AdmitWaits counts new writers that found the space at its limit and
	// waited; AdmitFailures those that gave up with [ErrUndoSpace].
	AdmitWaits, AdmitFailures uint64
	// PaceWaits counts new writers below the limit that waited because the live
	// bytes exceeded the retention budget, or the commit-status rings were half
	// full, and purge was behind its horizon.
	PaceWaits uint64
}

// SpaceStats returns the live undo space and the admission counters. It takes
// no lock.
func (s *Store) SpaceStats() SpaceStats {
	return SpaceStats{
		LiveBytes:     s.LiveUndoBytes(),
		HeldBytes:     s.HeldUndoBytes(),
		Limit:         s.spaceLimit,
		AdmitWaits:    s.admitWait.Load(),
		AdmitFailures: s.admitFail.Load(),
		PaceWaits:     s.paceWait.Load(),
	}
}
