package undo

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// space.go — the live undo space bound (sprint 382 task 3429; undo design §7;
// format §2.1 UndoSpaceLimit, §13.4).
//
// # What is counted
//
// Live undo space is counted exactly, in pages: an undo page is live from the
// UNDO_PAGE_INIT that links it into a stream ([Tx] growth) until the PURGE
// ADVANCE that frees it (purge.go). The store adds one page per link; purge
// subtracts the pages it frees and, at open, adds the pages that survived the
// restart ([Purger.Start] walks every stream's directory entry before any
// writer runs). Live bytes are live pages × PageSize — the space undo.bin
// cannot give back — not an estimate from record counts (the current engine's
// graph/lpg/mvcc_retention.go weights record counts by measured Go sizes).
//
// # The ladder when live space reaches the limit (undo design §7)
//
//  1. purge runs: a new writer wakes it;
//  2. the oldest revocable reader is revoked ([Retention], run by purge after
//     every pass), so the history it alone held becomes purgeable;
//  3. a new first write ([Store.Begin]) waits a bounded time — the backoff of
//     the current engine's vacuum, 256 yields then 64 sleeps of 100 µs — and
//     then fails with [ErrUndoSpace]; an in-flight writer that needs a new
//     undo page fails with ErrUndoSpace at once and rolls back, which needs no
//     undo space.
//
// The limit is soft by at most one page per stream: a writer admitted below
// the limit may still link pages until its own MaxTxUndoBytes, but each new
// page is refused once the limit is reached.

// Admission backoff of [Store.Begin] under space pressure: the bounded wait of
// the current engine's vacuum (graph/lpg/mvcc_vacuum.go vacuumWaitYields,
// vacuumWaitSleeps, vacuumWaitSleep).
const (
	admitYields = 256
	admitSleeps = 64
	admitSleep  = 100 * time.Microsecond
)

// LiveUndoBytes returns the live undo space: the undo pages linked into streams
// and not yet freed by purge, × PageSize. It is exact for every page linked or
// freed since [New]; pages that survived a restart are included once
// [Purger.Start] has walked the streams. One atomic load.
func (s *Store) LiveUndoBytes() int64 { return s.livePages.Load() * pagefile.PageSize }

// UndoSpaceLimit returns the live undo space bound in force, in bytes.
func (s *Store) UndoSpaceLimit() int64 { return s.spaceLimit }

// overSpace reports whether live undo space has reached the limit.
func (s *Store) overSpace() bool { return s.LiveUndoBytes() >= s.spaceLimit }

// addLivePages adjusts the live page count by n (negative when purge frees).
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
func (s *Store) admit(ctx context.Context) error {
	if !s.overSpace() {
		return nil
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
	for i := range admitSleeps {
		if i > 0 {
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
	}
	s.admitFail.Add(1)
	return fmt.Errorf("%w: %d live undo bytes, limit %d", ErrUndoSpace, s.LiveUndoBytes(), s.spaceLimit)
}

// SpaceStats is a point-in-time view of the live undo space. It is a plain
// value.
type SpaceStats struct {
	// LiveBytes is [Store.LiveUndoBytes]; Limit is [Store.UndoSpaceLimit].
	LiveBytes, Limit int64
	// AdmitWaits counts new writers that found the space at its limit and
	// waited; AdmitFailures those that gave up with [ErrUndoSpace].
	AdmitWaits, AdmitFailures uint64
}

// SpaceStats returns the live undo space and the admission counters. It takes
// no lock.
func (s *Store) SpaceStats() SpaceStats {
	return SpaceStats{
		LiveBytes:     s.LiveUndoBytes(),
		Limit:         s.spaceLimit,
		AdmitWaits:    s.admitWait.Load(),
		AdmitFailures: s.admitFail.Load(),
	}
}
