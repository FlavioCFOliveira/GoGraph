package index_test

// Regression tests of rmp #3739 (FINDING 6881 on rmp #3737): a transaction
// that re-adds a label, or re-sets an indexed value, whose bit or entry is
// still present writes no leaf change; purge of the earlier removal, run
// while the re-adding version was the uncommitted head, kept the bit or entry
// for that version; the re-adder then rolled back, and before the fix
// nothing ever removed the bit or entry (storage format §12.5 "cleared by
// purge"; unbounded growth). The fix logs a no-flip undo record for such an
// add, which rollback ignores and purge of the rolled-back transaction
// re-checks.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// rolledBackAfterPurge runs the shape of the defect on g: first (a committed
// removal) in its own transaction; second (the re-add) as the uncommitted
// write of an open transaction, while a read view keeps purge below first's
// commit; purge past first once the view closes, which finds the re-adding
// version at the head; the open transaction's rollback; then a committed
// write and purge past it, so the rolled-back transaction is purged too.
func rolledBackAfterPurge(ctx context.Context, t *testing.T, g *graphT, first, second func(tx *paged.Tx[int, float64]) error) {
	t.Helper()
	hold := view(ctx, t, g)
	update(ctx, t, g, first)
	firstTS := g.Components().Clock.ReadTS()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // ends a transaction a failure left open; an error after the rollback below is expected
	if err := second(tx); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	hold.Close()
	awaitPurged(t, g, firstTS)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	})
	awaitPurged(t, g, g.Components().Clock.ReadTS())
}

// TestRolledBackReAddClearsStaleTokenBit: label L removed and committed, then
// re-added by a transaction that rolls back after purge passed the removal:
// purge of the rolled-back transaction clears L's bit for the node.
func TestRolledBackReAddClearsStaleTokenBit(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	})
	tok := labelToken(ctx, t, g, "L")
	rolledBackAfterPurge(ctx, t, g,
		func(tx *paged.Tx[int, float64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err },
		func(tx *paged.Tx[int, float64]) error { _, err := tx.AddLabel(ctx, id, "L"); return err })
	if bitOf(ctx, t, g, tok, id) {
		t.Fatalf("LABEL_INDEX bit of (L, %d) still set: no version carries L", id)
	}
}

// TestRolledBackReAddKeepsBitForOlderSnapshot: while a snapshot that sees L
// on the node is open, the rollback of a re-add over the set bit leaves the
// bit (the snapshot's scan still finds the node); once the snapshot closes,
// purge clears it.
func TestRolledBackReAddKeepsBitForOlderSnapshot(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	})
	tok := labelToken(ctx, t, g, "L")
	old := view(ctx, t, g)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err })
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	labels := g.Components().Indexes.Labels()
	if got := scan(ctx, t, labels, tok, 0, 0, old.PagedSnapshot()); len(got) != 1 || got[0] != id {
		t.Fatalf("scan of L at the older snapshot = %v, want [%d]", got, id)
	}
	old.Close()
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	})
	awaitPurged(t, g, g.Components().Clock.ReadTS())
	if bitOf(ctx, t, g, tok, id) {
		t.Fatalf("LABEL_INDEX bit of (L, %d) still set after the older snapshot closed", id)
	}
}

// TestRolledBackReSetClearsStaleEntry: indexed value 1 replaced by 2 and
// committed, then set back to 1 by a transaction that rolls back after purge
// passed the replacement: purge of the rolled-back transaction removes the
// entry (1, id), for a property index and for the backing index of a UNIQUE
// constraint.
func TestRolledBackReSetClearsStaleEntry(t *testing.T) {
	for _, unique := range []bool{false, true} {
		name := "index"
		if unique {
			name = "unique"
		}
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g := openGraph(t)
			var p *index.PropIndex
			if unique {
				cid := createConstraint(ctx, t, g, "u", "L", "p", index.ConstraintUnique, "")
				ix, ok := g.Components().Indexes.Property(schemaTree(ctx, t, g, cid))
				if !ok {
					t.Fatal("UNIQUE backing index not registered")
				}
				p = ix
			} else {
				_, p = createIndex(ctx, t, g, "ix", "L", "p", record.SchemaNodes, kindBTree)
			}
			var id uint64
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				var err error
				id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(1)}})
				return err
			})
			rolledBackAfterPurge(ctx, t, g,
				func(tx *paged.Tx[int, float64]) error { return tx.SetNodeProperty(ctx, id, "p", iv(2)) },
				func(tx *paged.Tx[int, float64]) error { return tx.SetNodeProperty(ctx, id, "p", iv(1)) })
			if rawEntry(ctx, t, g, p, iv(1), id) {
				t.Fatalf("entry (1, %d) still present: no version holds p = 1", id)
			}
			if !rawEntry(ctx, t, g, p, iv(2), id) {
				t.Fatalf("entry (2, %d) of the live version missing", id)
			}
		})
	}
}

// TestRolledBackReSetClearsStaleRelEntry is TestRolledBackReSetClearsStaleEntry
// for a relationship property index: the re-check walks relationship
// versions (EntityRel).
func TestRolledBackReSetClearsStaleRelEntry(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "rix", "R", "p", record.SchemaRelationships, 4) // kind 4: relationship btree (§12.3 subKind)
	var rel uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		a, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		b, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, a, b, "R", 0, []paged.Property{{Key: "p", Value: iv(1)}})
		return err
	})
	rolledBackAfterPurge(ctx, t, g,
		func(tx *paged.Tx[int, float64]) error { return tx.SetRelProperty(ctx, rel, "p", iv(2)) },
		func(tx *paged.Tx[int, float64]) error { return tx.SetRelProperty(ctx, rel, "p", iv(1)) })
	if rawEntry(ctx, t, g, p, iv(1), rel) {
		t.Fatalf("entry (1, %d) still present: no relationship version holds p = 1", rel)
	}
	if !rawEntry(ctx, t, g, p, iv(2), rel) {
		t.Fatalf("entry (2, %d) of the live version missing", rel)
	}
}

// TestRecheckBoundIgnoresUnpublishedReaderSlot (audit FINDING 6934 R1):
// while purge re-checks a rolled-back no-flip record, a reader slot is
// claimed and not yet published, so mvcc.Horizon.Oldest reads 0. The head
// is the version of a committed writer W that purge has not forgotten and
// that every reader sees; the walk must end there without reading W's undo
// record, bounded by purge's horizon high-water (undo.PurgeTx.Horizon).
// Before the fix the walk took Oldest alone and read below W.
func TestRecheckBoundIgnoresUnpublishedReaderSlot(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	c := g.Components()
	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	})
	tok := labelToken(ctx, t, g, "L")
	hold := view(ctx, t, g)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err })
	removedTS := c.Clock.ReadTS()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // ends a transaction a failure left open
	if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	hold.Close()
	awaitPurged(t, g, removedTS)
	// Keep the rolled-back transaction unpurged until W has committed.
	hold = view(ctx, t, g)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { // W
		return tx.SetNodeProperty(ctx, id, "q", iv(1))
	})
	// Let a pass that began after W committed start, so the pass that purges
	// the rolled-back transaction once the view closes read its frontier
	// after W's commit.
	deadline := time.Now().Add(20 * time.Second)
	for passes := c.Purger.Stats().Passes; c.Purger.Stats().Passes < passes+2; {
		if time.Now().After(deadline) {
			t.Fatal("purge ran no pass for 20 s")
		}
		c.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
	index.SetRecheckHookForTest(c.Indexes, func() func() {
		slot := c.Horizon.EnterHolding()
		return func() { c.Horizon.Leave(slot) }
	})
	t.Cleanup(func() { index.SetRecheckHookForTest(c.Indexes, nil) })
	rechecks0, reads0 := index.RecheckStatsForTest(c.Indexes)
	busy0 := c.Purger.Stats().Busy
	hold.Close()
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	})
	awaitPurged(t, g, c.Clock.ReadTS())
	rechecks, reads := index.RecheckStatsForTest(c.Indexes)
	// One re-check for the record of the re-add and one for that of its rollback
	// (rmp #3972). A busy page latch ends the pass, and the next one repeats it.
	if n, busy := rechecks-rechecks0, c.Purger.Stats().Busy-busy0; n < 1 || n > 2+busy {
		t.Fatalf("re-checks run = %d with %d busy passes, want 1 or 2 and at most one more for each", n, busy)
	}
	if reads-reads0 != 0 {
		t.Fatalf("re-check read %d undo records below a version every reader sees", reads-reads0)
	}
	if bitOf(ctx, t, g, tok, id) {
		t.Fatalf("LABEL_INDEX bit of (L, %d) still set", id)
	}
}

// TestNoFlipStressScansSeeEveryCarrier: 4 writers, each on its own 4 nodes,
// repeat the defect's shape — a committed removal of label L held unpurged
// by a read view, a re-add over the still-set bit, purge of the removal
// awaited (every fourth round and the last) while the re-add is open, then a
// rollback (half the rounds and the last) or a commit — while 2 readers scan
// L: no scan misses a node its snapshot sees carrying L, and once purge has
// drained, the LABEL_INDEX bits equal the carriers. Before the fix the last
// round of every writer left a bit no version justifies.
func TestNoFlipStressScansSeeEveryCarrier(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	const writers, perWriter, readers, rounds = 4, 4, 2, 24
	ids := make([]uint64, writers*perWriter)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		for i := range ids {
			var err error
			if ids[i], err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
				return err
			}
		}
		return nil
	})
	tok := labelToken(ctx, t, g, "L")
	c := g.Components()
	labels := c.Indexes.Labels()

	var (
		wg       sync.WaitGroup
		done     atomic.Bool
		errOnce  sync.Once
		firstErr error
	)
	fail := func(err error) { errOnce.Do(func() { firstErr = err }) }
	purgedPast := func(ts uint64) error {
		deadline := time.Now().Add(20 * time.Second)
		for c.Purger.PurgedThrough() < ts {
			if time.Now().After(deadline) {
				return fmt.Errorf("purge stuck at %d below %d (err %w)", c.Purger.PurgedThrough(), ts, c.Purger.Err())
			}
			c.Purger.Notify()
			time.Sleep(time.Millisecond)
		}
		return nil
	}
	for w := range writers {
		r := env.Fork()
		mine := ids[w*perWriter : (w+1)*perWriter]
		wg.Go(func() {
			has := map[uint64]bool{}
			for _, id := range mine {
				has[id] = true
			}
			for round := range rounds {
				last := round == rounds-1
				id := mine[r.IntN(len(mine))]
				if last {
					id = mine[0]
				}
				if !has[id] {
					if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { _, err := tx.AddLabel(ctx, id, "L"); return err }); err != nil {
						fail(err)
						return
					}
				}
				hold, err := g.View(ctx)
				if err != nil {
					fail(err)
					return
				}
				err = g.Update(ctx, func(tx *paged.Tx[int, float64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err })
				removed := c.Clock.ReadTS()
				var tx *paged.Tx[int, float64]
				if err == nil {
					tx, err = g.Begin(ctx)
				}
				if err == nil {
					_, err = tx.AddLabel(ctx, id, "L")
				}
				hold.Close()
				if err == nil && (last || r.IntN(4) == 0) {
					err = purgedPast(removed)
				}
				if err != nil {
					if tx != nil {
						_ = tx.Rollback(ctx) // the round failed: the transaction ends here either way
					}
					fail(err)
					return
				}
				if last || r.IntN(2) == 0 {
					err = tx.Rollback(ctx)
					has[id] = false
				} else {
					err = tx.Commit(ctx)
					has[id] = true
				}
				if err != nil {
					fail(err)
					return
				}
			}
		})
	}
	var rwg sync.WaitGroup
	for range readers {
		rr := env.Fork()
		rwg.Go(func() {
			var vb record.VisBuffer
			for !done.Load() {
				v, err := g.View(ctx)
				if err != nil {
					fail(err)
					return
				}
				rv := v.(*paged.ReadView[int, float64])
				s := rv.PagedSnapshot()
				got := map[uint64]bool{}
				cur := labels.Scan(ctx, tok, 0, 0, s)
				for cur.Next() {
					got[cur.ID()] = true
				}
				err = cur.Err()
				cur.Close()
				for _, id := range ids {
					if err != nil {
						break
					}
					var nl record.NodeLabels
					var ok bool
					if nl, ok, err = c.Vis.NodeLabels(ctx, id, s, &vb); err == nil && ok {
						if has, _ := nl.Has(tok); has && !got[id] {
							err = fmt.Errorf("scan of L at %+v misses node %d, which carries L", s, id)
						}
					}
				}
				// Hold the snapshot a moment: removals committed meanwhile
				// stay unpurged, so writers re-add over set bits, and purge
				// of a removal may run while such a re-add is open.
				time.Sleep(time.Duration(rr.IntN(500)) * time.Microsecond)
				rv.Close()
				if err != nil {
					fail(err)
					return
				}
			}
		})
	}
	wg.Wait()
	done.Store(true)
	rwg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	})
	awaitPurged(t, g, c.Clock.ReadTS())
	rv := view(ctx, t, g)
	defer rv.Close()
	var vb record.VisBuffer
	for _, id := range ids {
		nl, ok, err := c.Vis.NodeLabels(ctx, id, rv.PagedSnapshot(), &vb)
		if err != nil || !ok {
			t.Fatalf("labels of node %d: %v, %v", id, ok, err)
		}
		has, _ := nl.Has(tok)
		if bit := bitOf(ctx, t, g, tok, id); bit != has {
			t.Fatalf("node %d: LABEL_INDEX bit %v, carries L %v", id, bit, has)
		}
	}
}
