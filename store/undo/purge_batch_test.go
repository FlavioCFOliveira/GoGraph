package undo_test

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// pbStore is a store with one node; write commits a small change of it.
func pbStore(t *testing.T) (g *ffGraph, write func()) {
	t.Helper()
	g = pi4182Open(t, 0)
	ctx := t.Context()
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
		id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: lpg.Int64Value(-1)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	n := int64(0)
	return g, func() {
		n++
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(n))
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// pbPurged waits until purge has taken every ended transaction, without a wake of its own.
func pbPurged(t *testing.T, g *ffGraph, what string) {
	t.Helper()
	c := g.Components()
	dfAwait(t, g, what, func() bool {
		return c.Purger.Stats().History == 0 && c.Purger.PurgedThrough() >= c.Clock.ReadTS()
	})
}

// TestPurgePassServesManyCommits: one writer of small transactions causes at most one pass for each
// 32 commits, and what it leaves is purged after its last commit, without a call of anybody. Then
// the worker sleeps. A wake for each commit gives a pass for every two or three.
func TestPurgePassServesManyCommits(t *testing.T) {
	testfw.Begin(t)
	g, write := pbStore(t)
	p := g.Components().Purger
	pbPurged(t, g, "the purge of the first commit")
	before := p.Stats()
	const commits = 10_000
	for range commits {
		write()
	}
	during := p.Stats()
	if n := during.Passes - before.Passes; n > commits/32 {
		t.Errorf("%d passes for %d commits, want at most %d", n, commits, commits/32)
	}
	pbPurged(t, g, "the purge after the last commit")
	after := p.Stats()
	if n := after.Transactions - before.Transactions; n != commits {
		t.Errorf("%d transactions purged, want %d", n, commits)
	}
	if n := g.Components().Undo.LiveUndoBytes(); n != 0 {
		t.Errorf("%d bytes of undo space hold history at rest, want 0", n)
	}
	time.Sleep(5 * time.Millisecond) // the last pass may be ending
	rest := p.Stats().Passes
	time.Sleep(250 * time.Millisecond) // more than two of the longest waits of a worker that polls
	if n := p.Stats().Passes - rest; n > 1 {
		t.Errorf("%d passes in 250 ms of a store at rest, want none", n)
	}
}

// TestPurgeTakesTheLastTransactions: fewer transactions than start a pass are purged soon after the
// last one: commits, rollbacks, one whose rollback the background pool ends, and what a reader held.
func TestPurgeTakesTheLastTransactions(t *testing.T) {
	testfw.Begin(t)
	g, write := pbStore(t)
	ctx := t.Context()
	write()
	write()
	pbPurged(t, g, "two commits")

	abort := func(ctx context.Context) error {
		tx, err := g.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.CreateNode(t.Context(), nil, nil); err != nil {
			t.Fatal(err)
		}
		return tx.Rollback(ctx)
	}
	if err := abort(ctx); err != nil {
		t.Fatal(err)
	}
	pbPurged(t, g, "a rollback")

	ended, cancel := context.WithCancel(ctx)
	cancel()
	done := g.Components().Rollback.Stats().Completed
	if err := abort(ended); err == nil {
		t.Fatal("the rollback did not go to the background pool")
	}
	dfAwait(t, g, "the background rollback", func() bool { return g.Components().Rollback.Stats().Completed > done })
	pbPurged(t, g, "a rollback of the pool")

	s := g.BeginRead()
	write()
	dfAwait(t, g, "a pass that the reader holds", func() bool { return g.Components().Purger.Stats().HeldFor > 0 })
	g.EndRead(s)
	pbPurged(t, g, "the commit after the end of the reader")
}

// TestPurgeSeesAFailedStore: a purge at rest learns that the store has failed.
func TestPurgeSeesAFailedStore(t *testing.T) {
	testfw.Begin(t)
	g, err := paged.OpenInMemory[string, float64](t.Context(), ffConfig(), &paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close(context.Background()) }() // the store has failed
	pbPurged(t, g, "the open")
	time.Sleep(50 * time.Millisecond) // at rest
	undo.FailStore(g.Components().Undo)
	for end := time.Now().Add(10 * time.Second); g.Components().Purger.Err() == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("purge does not report the failure of the store")
		}
	}
}

// TestPurgeEndsWithItsBudgetSpent: a pass whose record budget ends with a finished transaction goes
// on with the next one. Only rolled-back transactions wait here, and nobody announces them again.
func TestPurgeEndsWithItsBudgetSpent(t *testing.T) {
	testfw.Begin(t)
	const txs = 10
	for _, budget := range []int{1, 2, 3, 4, 6} { // a transaction costs its records and one more
		g, err := paged.OpenInMemory[string, float64](t.Context(), ffConfig(), &paged.Options{
			PageCacheBytes: 4 << 20, PurgeMaxRecords: budget, CheckpointInterval: 1000 * time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ffCloseClean(t, g) })
		ctx, p := t.Context(), g.Components().Purger
		pbPurged(t, g, "the open")
		before := p.Stats().Transactions
		s := g.BeginRead() // all of them wait for one end
		for range txs {
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
		dfAwait(t, g, "a pass that the reader holds", func() bool { return p.Stats().HeldFor > 0 })
		g.EndRead(s)
		dfAwait(t, g, "the purge of every rollback", func() bool { return p.Stats().Transactions == before+txs })
		pbPurged(t, g, "the end of the purge")
	}
}
