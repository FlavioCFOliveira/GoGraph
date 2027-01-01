package undo_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestPurgeOfARunCostsByStreams_4221: the purge of transactions that leave no work reads no undo record
// and logs one record for each stream at most, however many they are. Then the same store purges some that do
// leave work, among others, and rollbacks: it reads and logs again, and misses none.
func TestPurgeOfARunCostsByStreams_4221(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	const streams = 2
	for _, txs := range []int{40, 400} { // fewer than two rings hold
		t.Run(fmt.Sprint(txs), func(t *testing.T) {
			g, err := paged.OpenInMemory[string, float64](ctx, ffConfig(), &paged.Options{
				PageCacheBytes: 8 << 20, Streams: streams, PurgeMaxTxs: 4096,
				CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ffCloseClean(t, g) })
			c := g.Components()
			var ids [4]uint64
			if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
				for i := range ids {
					if ids[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ffAwaitPurged(t, g)
			var copies atomic.Int64
			undo.SetPurgeCopied(c.Purger, func(uint64, int) { copies.Add(1) })
			defer undo.SetPurgeCopied(c.Purger, nil)

			run := func(work bool) (d undo.PurgeStats) {
				t.Helper()
				snap := g.BeginRead() // one purge for all of them
				for i := range txs {
					if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
						id := ids[i%len(ids)]
						if err := tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(int64(i+1))); err != nil {
							return err
						}
						if work && i%5 == 0 {
							return addAndRemoveLabel(ctx, tx, id)
						}
						if work && i%7 == 0 {
							return errAbort
						}
						return nil
					}); err != nil && (!work || i%7 != 0) {
						t.Fatal(err)
					}
				}
				before := c.Purger.Stats()
				copies.Store(0)
				g.EndRead(snap)
				dfAwait(t, g, "the purge of the run", func() bool {
					return c.Purger.Stats().Transactions >= before.Transactions+uint64(txs) && c.Purger.Stats().History == 0
				})
				after := c.Purger.Stats()
				if n := after.Transactions - before.Transactions; n != uint64(txs) {
					t.Errorf("%d transactions purged, want %d", n, txs)
				}
				return undo.PurgeStats{Advances: after.Advances - before.Advances, Actions: after.Actions - before.Actions}
			}
			d := run(false)
			if copies.Load() != 0 || d.Advances > streams || d.Advances == 0 || d.Actions != 0 {
				t.Errorf("%d transactions without work: %d copies of undo records, %d ADVANCE records, %d actions; want 0, 1 to %d and 0", txs, copies.Load(), d.Advances, d.Actions, streams)
			}
			ffCheckBaseline(t, g, false)
			d = run(true)
			if copies.Load() == 0 || d.Actions < uint64(txs/5) || d.Advances < uint64(txs/5) {
				t.Errorf("transactions with work: %d copies, %d actions and %d ADVANCE records for at least %d of them", copies.Load(), d.Actions, d.Advances, txs/5)
			}
			ffCheckBaseline(t, g, false)
		})
	}
}

// TestPurgeCrashWithHeadsNotLogged_4221: a crash comes while purge has passed a run of transactions and has
// not logged where the head of their stream is. The open finds the head behind, purges the run again without
// an action, and frees each page once.
func TestPurgeCrashWithHeadsNotLogged_4221(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	const txs, passed = 80, 50 // more than one undo page of 500 bytes each
	for _, host := range []bool{false, true} {
		t.Run(fmt.Sprint("host ", host), func(t *testing.T) {
			s := paNew(t, env.Rand().Uint64())
			ids := make([]uint64, 0, 4)
			for range 4 {
				ids = append(ids, s.create(paNode{p: paText('i', 500)}))
			}
			ffAwaitPurged(t, s.g)
			c := s.g.Components()
			snap := s.g.BeginRead()
			for i := range txs {
				id := ids[i%len(ids)]
				v := s.model[id]
				v.p = paText(byte('a'+i%26), 500) // written where the old one is: no work for purge
				s.update(func(tx *paged.Tx[string, float64]) error {
					return tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(v.p))
				})
				s.model[id] = v
			}
			before, _, _, _ := s.tail(0)
			start := c.Purger.Stats().Transactions
			reached, crashed := make(chan struct{}), make(chan struct{})
			var once sync.Once
			undo.SetPurgeLoadFault(c.Purger, func(uint64) error {
				if c.Purger.Stats().Transactions >= start+passed {
					once.Do(func() { close(reached) })
					<-crashed
				}
				return nil
			})
			s.g.EndRead(snap)
			c.Purger.Notify()
			wait(t, reached, "the purge of a part of the run")
			if now, _, _, _ := s.tail(0); now != before {
				t.Fatalf("the directory entry has moved from %+v to %+v in the middle of a pass", before, now)
			}
			if err := c.WAL.Sync(); err != nil {
				t.Fatal(err)
			}
			if host {
				s.d.CrashHost()
			} else {
				s.d.CrashProcess()
			}
			close(crashed)
			ffCloseCrashed(t, s.g)

			s.open(nil)
			s.check("opened")
			ffAwaitPurged(t, s.g)
			st := s.g.Components().Purger.Stats()
			if st.Transactions < txs || st.Actions != 0 {
				t.Errorf("after the crash: %d transactions purged with %d actions, want at least the %d of the run and 0", st.Transactions, st.Actions, txs)
			}
			if now, _, _, _ := s.tail(0); now.Head == before.Head || now.FreeFrom == before.FreeFrom {
				t.Errorf("the head of the stream is still %+v", now)
			}
			ffCheckBaseline(t, s.g, false)
			s.create(paNode{p: "after"})
			s.check("written")
			s.close("close")
		})
	}
}

// TestPurgeWithoutNotes_4221: a stream for whose notes the memory budget has no room is purged from its
// pages.
func TestPurgeWithoutNotes_4221(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := pi4182Open(t, 1)
	undo.RefuseNotes(g.Components().Undo)
	var id uint64
	for i := range 300 { // more than a ring holds
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
			if i == 0 {
				id, err = tx.CreateNode(ctx, nil, nil)
				return err
			}
			return tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(int64(i)))
		}); err != nil {
			t.Fatal(err)
		}
	}
	ffAwaitPurged(t, g)
	if st := g.Components().Purger.Stats(); st.Transactions != 300 {
		t.Errorf("%d transactions purged, want 300", st.Transactions)
	}
	ffCheckBaseline(t, g, false)
}
