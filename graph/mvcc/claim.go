package mvcc

// claim.go — the write claim of the paged engine (sprint 382, rmp #3426,
// catalogue need N43; gap analysis §13.1; decisions D1a, D8b, D19).
//
// # Responsibility and boundaries
//
// In the paged engine the newest version of a record is written in place and
// stamped with the writer's txid (D1a): the stamp IS the claim, held until the
// commit is published or the rollback ends, exactly as the uncommitted head
// version is the claim in the current engine (graph/lpg/txwait.go). This file
// owns the per-transaction ruling on a write over a stamped record — the
// first-updater-wins test and the doom — and the policy of which refusals a
// writer may wait out. It does not own the record latch that makes the ruling
// hold (store/record re-checks the slot under the exclusive page latch), the
// wait itself ([WaitTable]), or the attempt loop that aborts, waits and runs
// again (the engine).
//
// # The ruling (gap analysis §13.1, mapping from the previous in-memory engine)
//
//	previous engine (removed)                  paged engine (this file)
//	writeCtx.conflicts(headTS)                 [Claimant.Check](store, stamp)
//	  mvcc.Conflicts(head, startTS, txID)        Conflicts(StampTS(stamp), startTS, txID)
//	writeCtx.conflictErr (first CAS wins)      [Claimant.Doom] (first CAS wins)
//	writeCtx.err / doomed                      [Claimant.Err] / [Claimant.Doomed]
//	implicitBlocker(c.HeadTS)                  [CommitStatus.MayWait](c.HeadTS)
//
// The predicate is that engine's, unchanged: the stamp is first mapped into
// the timestamp space of [Visible] by the commit-status table, so a committed
// txid becomes its commit timestamp, an in-flight one (ACTIVE or ABORTING)
// stays a txid, a rolled-back one becomes [AbortedTS], and a forgotten one
// becomes [FrozenTS]. The error is the current one too: a [*Conflict] wrapping
// [ErrSerializationConflict], whose HeadTS is that mapped value — a txid with
// its flag bits for an in-flight writer, so [Conflict.ConcurrentWriter],
// [IsImplicitTx] and [IsBoundedTx] answer as they do today.
//
// A node record carries labels, properties, existence and the sparse inline
// adjacency of both directions in one version (D8b), so the unit of conflict
// is the node (D19, user-confirmed): an edge A→B claims both endpoint records
// when both adjacencies are inline.
//
// # Prior art (insight only, never code)
//
// Memgraph's PrepareForWrite refuses at once and marks the transaction with a
// serialization error that every later write sees (memgraph/memgraph,
// src/storage/v2/mvcc.hpp); the doom is that flag. Neo4j's Forseti lock
// manager was read and not adopted: its shared lock tables degrade beyond
// about 16 cores (docs/research/sprint-382/phase1-neo4j.md §5.4), while a
// stamp claim costs no shared write at all.

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Claimant is the write-claim state of one transaction of the paged engine:
// its snapshot, its txid once it has one, and the conflict that doomed it.
//
// Reset and Bind are called by the transaction's owner, never concurrently
// with Check; Check, Doom, Doomed and Err are safe for concurrent use by the
// goroutines of that one transaction. A Claimant must not be copied after
// first use. The zero value is unusable until Reset.
type Claimant struct {
	status  *CommitStatus
	startTS uint64
	txID    atomic.Uint64
	doom    atomic.Pointer[Conflict]
}

// Reset prepares c for a new transaction that reads at startTS
// ([Clock.ReadTS], or the top of the commit space for a transaction that reads
// the latest committed state) and resolves stamps through status. The
// transaction has no txid until [Claimant.Bind]; it is not doomed.
func (c *Claimant) Reset(status *CommitStatus, startTS uint64) {
	c.status = status
	c.startTS = startTS
	c.txID.Store(0)
	c.doom.Store(nil)
}

// Advance moves the snapshot c rules against to startTS when startTS is
// later: a transaction whose next statement reads at a later instant (sprint
// decision D574, paged.Tx.AdvanceSnapshot). Writes already granted keep their
// claims; later checks refuse only versions committed after startTS or still
// in flight. It must not run concurrently with [Claimant.Check].
func (c *Claimant) Advance(startTS uint64) {
	if startTS > c.startTS {
		c.startTS = startTS
	}
}

// Bind records the txid [CommitStatus.Begin] minted for the transaction at
// its first write; from then on its own stamps never conflict.
func (c *Claimant) Bind(txID uint64) { c.txID.Store(txID) }

// TxID returns the bound txid, or 0 before [Claimant.Bind].
func (c *Claimant) TxID() uint64 { return c.txID.Load() }

// StartTS returns the snapshot the transaction reads at.
func (c *Claimant) StartTS() uint64 { return c.startTS }

// Check rules on a write, attributed to store (one of the [StoreNodeLabels]
// family), over a record whose newest version is stamped stamp. It returns nil
// when the transaction may overwrite the version — its own, or committed at or
// before its snapshot — and otherwise dooms the transaction and returns the
// conflict that doomed it (the FIRST one, as [Claimant.Doom] states). A doomed
// transaction is refused every further write with that same conflict. A stamp
// naming a txid that was never minted returns an error wrapping
// [ErrInvalidStamp] and does not doom: it is corruption, and the caller fails
// stop.
//
// Check is lock-free and allocates only when it dooms.
func (c *Claimant) Check(store string, stamp uint64) error {
	if d := c.doom.Load(); d != nil {
		return d
	}
	txID := c.txID.Load()
	ts, err := c.status.StampTS(stamp, txID)
	if err != nil {
		return err
	}
	if !Conflicts(ts, c.startTS, txID) {
		return nil
	}
	return c.Doom(NewConflict(store, ts, c.startTS, txID))
}

// Doom records conflict as the reason the transaction can no longer commit
// and returns the conflict that doomed it: conflict when it is the first,
// otherwise the earlier one — the conflict that explains the failure is the
// one that caused it, not the last one a doomed transaction tripped over.
// conflict must not be nil.
func (c *Claimant) Doom(conflict *Conflict) error {
	if c.doom.CompareAndSwap(nil, conflict) {
		return conflict
	}
	return c.doom.Load()
}

// Doomed returns the conflict that doomed the transaction, or nil. The engine
// counts a conflicting transaction once, from this value, when it aborts.
func (c *Claimant) Doomed() *Conflict { return c.doom.Load() }

// Err returns the conflict that doomed the transaction as an error, or nil.
func (c *Claimant) Err() error {
	if d := c.doom.Load(); d != nil {
		return d
	}
	return nil
}

// MayWait reports whether a writer refused by a version whose effective
// timestamp is head ([Conflict.HeadTS]) may wait that version out — end its
// own attempt, wait for the blocking transaction with [WaitTable.Wait], and
// run again — instead of returning the refusal. It is true exactly for a
// blocker that runs no caller code before it ends:
//
//   - an implicit transaction ([IsImplicitTx]) or a bounded one
//     ([IsBoundedTx]), in flight — the previous engine's rule;
//   - [AbortedTS], a version being withdrawn — that engine's rule as well;
//   - any transaction whose rollback is running (ABORTING), a recovery loser
//     included: rollback is bounded and never waits for a client (format
//     §15.7 step 8).
//
// An explicit transaction still in flight may be held open across client
// round-trips, so a writer it blocks is refused at once, never parked; a
// version committed after the writer's snapshot is a serialization failure no
// wait can cure.
func (t *CommitStatus) MayWait(head uint64) bool {
	if IsImplicitTx(head) || IsBoundedTx(head) || head == AbortedTS {
		return true
	}
	if head < TxIDBase {
		return false
	}
	st, _ := t.Resolve(head)
	return st == StatusAborting
}

// AwaitCommitting waits for the transaction head ([Conflict.HeadTS] of a
// refusal of c's UNIQUE insert) to end, when head is committing
// ([CommitStatus.Committing]): it runs no caller code and ends committed or
// rolled back (sprint 382 D651; PostgreSQL _bt_doinsert waits with
// XactLockTableWait and searches again). The caller re-resolves afterwards:
// head committed is a violation, head rolled back frees the value.
//
// It reports ended, true once head committed or rolled back — at once when
// it already had. A head whose rollback is running is waited for as well. It
// returns false at once, waiting for nothing, when c has no txid, when head
// is in flight and not committing, and when waiting would close a cycle of
// committing transactions each waiting for another (the caller then dooms
// with its conflict: the deadlock victim). It returns false after
// [DefaultWaitBudget], ctx's error when ctx ends first, and an error
// wrapping [ErrInvalidStamp] for a txid never minted.
//
// The caller must hold no latch, stripe or WAL credit: a committing
// transaction may need them to finish. While it waits the edge c → head is
// published on c's stream, so a committer that would wait for c sees the
// cycle. The wait re-reads head's state, yielding briefly and then sleeping
// with a doubling backoff from 1 µs to 256 µs.
func (c *Claimant) AwaitCommitting(ctx context.Context, head uint64) (bool, error) {
	t, waiter := c.status, c.TxID()
	if waiter == 0 {
		return false, nil
	}
	// head was in flight when the caller classified it; it may have ended
	// since (resolve again at once), or moved from committing to its
	// rollback (bounded, runs no caller code: wait for it as for a
	// committing transaction).
	switch st, _ := t.Resolve(head); st {
	case StatusActive:
		if !t.Committing(head) {
			return false, nil
		}
	case StatusAborting:
	case StatusInvalid:
		return false, fmt.Errorf("%w: %#x", ErrInvalidStamp, head)
	default:
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	t.setWaitsFor(waiter, head)
	defer t.setWaitsFor(waiter, 0)
	if t.waitCycle(waiter, head) {
		metrics.IncCounter("lpg.mvcc.unique_commit_wait_cycles", 1)
		return false, nil
	}
	metrics.IncCounter("lpg.mvcc.unique_commit_waits", 1)
	deadline := time.Now().Add(DefaultWaitBudget)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	sleep := pollMinSleep
	for i := 0; ; i++ {
		switch st, _ := t.Resolve(head); st {
		case StatusActive, StatusAborting:
		case StatusInvalid:
			return false, fmt.Errorf("%w: %#x", ErrInvalidStamp, head)
		default:
			return true, nil
		}
		now := time.Now()
		if !now.Before(deadline) {
			metrics.IncCounter("lpg.mvcc.unique_commit_wait_timeouts", 1)
			return false, nil
		}
		if i < pollSpins {
			runtime.Gosched()
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("lpg.mvcc.unique_commit_wait_cancels", 1)
				return false, err
			}
			continue
		}
		d := min(sleep, deadline.Sub(now))
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			timer.Reset(d)
		}
		select {
		case <-ctx.Done():
			metrics.IncCounter("lpg.mvcc.unique_commit_wait_cancels", 1)
			return false, ctx.Err()
		case <-timer.C:
		}
		sleep = min(2*sleep, pollMaxSleep)
	}
}
