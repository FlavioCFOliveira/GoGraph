package kernel_test

// scan_free_3912_test.go — scans pass over the record pages whose ids are all free
// (rmp #3912), and miss no record for it.

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

var errUndo = errors.New("roll back")

// createMany creates n nodes in one transaction, a relationship from each to itself, and
// rolls back when undo is set. It returns the ids of the nodes and the relationships.
func createMany(t *testing.T, g *pGraph, n int, undo bool) (nodes, rels []uint64) {
	t.Helper()
	ctx := t.Context()
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for range n {
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			r, err := tx.CreateRel(ctx, id, id, "R", 1, nil)
			if err != nil {
				return err
			}
			nodes, rels = append(nodes, id), append(rels, r)
		}
		if undo {
			return errUndo
		}
		return nil
	})
	if err != nil && (!undo || !errors.Is(err, errUndo)) {
		t.Fatal(err)
	}
	return nodes, rels
}

// awaitPurge waits until every ended transaction is purged.
func awaitPurge(t *testing.T, g *pGraph) {
	t.Helper()
	p := g.Components().Purger
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		p.Notify()
		if st := p.Stats(); st.History == 0 && g.Components().Undo.LiveUndoBytes() == 0 {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("purge did not finish: %+v", st)
		}
	}
}

// snapOf returns the snapshot of the reader s.
func snapOf(t *testing.T, g *pGraph, s *paged.Snapshot) mvcc.Snapshot {
	t.Helper()
	v, ok := g.PagedView(s).(*paged.ReadView[string, int64])
	if !ok {
		t.Fatal("PagedView is not a *paged.ReadView")
	}
	return v.PagedSnapshot()
}

// scanIDs returns the ids of a node and of a relationship scan over [from, to) at s.
func scanIDs(t *testing.T, g *pGraph, s mvcc.Snapshot, from, to uint64) (nodes, rels []uint64) {
	t.Helper()
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	for nc.Scan(t.Context(), s, from, to); nc.Next(); {
		nodes = append(nodes, nc.ID())
	}
	rc := g.Kernel().RelCursor()
	defer rc.Close()
	for rc.Scan(t.Context(), s, from, to); rc.Next(); {
		rels = append(rels, rc.ID())
	}
	if err := errors.Join(nc.Err(), rc.Err()); err != nil {
		t.Fatal(err)
	}
	return nodes, rels
}

// probeIDs is the reference of scanIDs: every id of the range, read by itself.
func probeIDs(t *testing.T, g *pGraph, s mvcc.Snapshot, from, to uint64) (nodes, rels []uint64) {
	t.Helper()
	c := g.Components()
	nc, rc := g.Kernel().NodeCursor(), g.Kernel().RelCursor()
	defer nc.Close()
	defer rc.Close()
	top := func(hw uint64) uint64 {
		if to != 0 {
			return min(to, hw)
		}
		return hw
	}
	for id := from; id < top(c.NodeIDs.HighWater()); id++ {
		if ok, err := nc.Single(t.Context(), s, id); err != nil {
			t.Fatal(err)
		} else if ok {
			nodes = append(nodes, id)
		}
	}
	for id := from; id < top(c.RelIDs.HighWater()); id++ {
		if ok, err := rc.Single(t.Context(), s, id); err != nil {
			t.Fatal(err)
		} else if ok {
			rels = append(rels, id)
		}
	}
	return nodes, rels
}

// TestScanPassesOverFreePages: after the rollback of a create of 60 node pages, and
// after a delete as large, a scan accesses about as many pages as before them.
func TestScanPassesOverFreePages(t *testing.T) {
	testfw.Begin(t)
	const many = 60 * record.NodeSlotsPerPage
	g := openGraph(t)
	pager := g.Components().Pager
	keptNodes, keptRels := createMany(t, g, 5, false)
	cost := func() uint64 {
		t.Helper()
		awaitPurge(t, g)
		waitPagerQuiet(t, pager)
		s := g.BeginRead()
		defer g.EndRead(s)
		before := pageAccesses(pager)
		nodes, rels := scanIDs(t, g, snapOf(t, g, s), 0, 0)
		if !slices.Equal(nodes, keptNodes) || !slices.Equal(rels, keptRels) {
			t.Fatalf("the scans returned %v and %v, want %v and %v", nodes, rels, keptNodes, keptRels)
		}
		return pageAccesses(pager) - before
	}
	// Two pages of records hold live ones, at one access per id, and each scan reads
	// the free-id tree in batches.
	limit := cost() + 4*record.RelSlotsPerPage
	createMany(t, g, many, true)
	if n := cost(); n > limit {
		t.Errorf("%d page accesses after a rolled-back create, want at most %d", n, limit)
	}
	nodes, _ := createMany(t, g, many, false)
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for _, id := range nodes {
			if err := tx.DetachDeleteNode(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := cost(); n > limit {
		t.Errorf("%d page accesses after a delete, want at most %d", n, limit)
	}
}

// TestScanMissesNoRecord compares scans over random ranges with a read of every id,
// while creates, rollbacks and deletes free pages and take their ids again. Snapshots
// opened on the way stay open, so that some see records deleted since.
func TestScanMissesNoRecord(t *testing.T) {
	env := testfw.Begin(t)
	rnd := env.Rand()
	g := openGraph(t)
	ctx := t.Context()
	var live []uint64
	var open []*paged.Snapshot
	defer func() {
		for _, s := range open {
			g.EndRead(s)
		}
	}()
	passed := 0
	for round := range 14 {
		op := rnd.IntN(4)
		if round == 0 {
			op = 1 // nodes to find: without a committed create the rounds compare nothing
		}
		switch n := 1 + rnd.IntN(5*record.NodeSlotsPerPage); op {
		case 0:
			createMany(t, g, n, true)
		case 1:
			nodes, _ := createMany(t, g, n, false)
			live = append(live, nodes...)
		default: // a run of neighbours, so that whole pages become free
			slices.Sort(live)
			lo := rnd.IntN(len(live) + 1)
			hi := min(len(live), lo+n)
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				for _, id := range live[lo:hi] {
					if err := tx.DetachDeleteNode(ctx, id); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			live = slices.Delete(live, lo, hi)
		}
		if len(open) == 0 || rnd.IntN(3) > 0 { // otherwise an older reader holds the history
			for _, s := range open {
				g.EndRead(s)
			}
			open = open[:0]
			awaitPurge(t, g)
		}
		s := g.BeginRead()
		open = append(open, s)
		hw := g.Components().RelIDs.HighWater()
		for _, s := range open {
			snap := snapOf(t, g, s)
			for i := range 3 {
				from, to := rnd.Uint64N(hw+1), rnd.Uint64N(hw+1)
				if i == 0 || rnd.IntN(3) == 0 {
					from, to = 0, 0
				}
				gotN, gotR := scanIDs(t, g, snap, from, to)
				wantN, wantR := probeIDs(t, g, snap, from, to)
				if !slices.Equal(gotN, wantN) || !slices.Equal(gotR, wantR) {
					t.Fatalf("round %d, ids [%d, %d): %d nodes and %d relationships scanned, %d and %d exist",
						round, from, to, len(gotN), len(gotR), len(wantN), len(wantR))
				}
				passed += len(wantN)
			}
		}
	}
	if passed == 0 {
		t.Fatal("no scan found a node: the comparison proves nothing")
	}
}
