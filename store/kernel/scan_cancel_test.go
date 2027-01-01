package kernel_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// pageAccesses is the number of Pager.Fault and Ring.Fault calls so far:
// hits plus reads.
func pageAccesses(p *pagecache.Pager) uint64 {
	st := p.Stats()
	return st.Hits + st.Faults
}

// waitPagerQuiet waits until no background component (purge, reclamation)
// accesses pages any more, so that the accesses a test counts are its own.
func waitPagerQuiet(t *testing.T, p *pagecache.Pager) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	last, still := pageAccesses(p), 0
	for still < 5 {
		if time.Now().After(deadline) {
			t.Fatal("background page accesses did not stop")
		}
		time.Sleep(10 * time.Millisecond)
		if n := pageAccesses(p); n == last {
			still++
		} else {
			last, still = n, 0
		}
	}
}

// TestScanCancellationOnResidentPages: a node scan and a label scan whose
// pages are all resident stop within a bounded number of page accesses of
// their context being cancelled, although the page cache no longer checks
// the context on a hit (task 3607). The live nodes are 1 in 500, so each
// Next skips ~500 deleted nodes: a scan that observed cancellation only in
// the page cache would skip them all and return the next live node.
func TestScanCancellationOnResidentPages(t *testing.T) {
	const nodes, every = 3000, 500
	// boundAccesses is the most page accesses one Next makes before it
	// observes a cancelled context: the node scan checks once per node page
	// and NodeStore.ReadVia once per id; the label scan once per candidate.
	const boundAccesses = 4
	g := openGraph(t)
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]uint64, 0, nodes)
	for range nodes {
		id, err := tx.CreateNode(ctx, []string{"A"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	del, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if i%every != 0 {
			if err := del.DeleteNode(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := del.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := labelToken(t, g, "A")
	r, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Rollback(context.Background()) }() // read-only
	s := r.Snapshot()
	k := g.Kernel()
	pager := g.Components().Pager
	hi := ids[len(ids)-1] + 1
	live := nodes / every

	scans := []struct {
		name string
		run  func(ctx context.Context, s mvcc.Snapshot) (next func() bool, err func() error, done func())
	}{
		{"node scan", func(ctx context.Context, s mvcc.Snapshot) (func() bool, func() error, func()) {
			c := k.NodeCursor()
			c.Scan(ctx, s, ids[0], hi)
			return c.Next, c.Err, c.Close
		}},
		{"label scan", func(ctx context.Context, s mvcc.Snapshot) (func() bool, func() error, func()) {
			c := k.LabelScanCursor()
			c.InitLabel(ctx, s, a, ids[0], hi)
			return c.Next, c.Err, c.Close
		}},
	}
	for _, sc := range scans {
		t.Run(sc.name, func(t *testing.T) {
			// Warm-up: every page the scan reads becomes resident.
			next, errf, done := sc.run(ctx, s)
			n := 0
			for next() {
				n++
			}
			err := errf()
			done()
			if err != nil || n != live {
				t.Fatalf("full scan: %d rows, %v; want %d, nil", n, err, live)
			}
			waitPagerQuiet(t, pager)

			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			next, errf, done = sc.run(cctx, s)
			defer done()
			for range 2 {
				if !next() {
					t.Fatalf("scan ended early: %v", errf())
				}
			}
			cancel()
			before := pager.Stats()
			extra := 0
			for next() {
				extra++
			}
			after := pager.Stats()
			if err := errf(); !errors.Is(err, context.Canceled) || extra != 0 {
				t.Fatalf("after cancel: %d more rows, err %v; want 0, context.Canceled", extra, err)
			}
			if after.Faults != before.Faults {
				t.Fatalf("faults %d -> %d: the scan's pages were not resident", before.Faults, after.Faults)
			}
			if got := after.Hits - before.Hits; got > boundAccesses {
				t.Fatalf("%d page accesses after cancel, bound %d", got, boundAccesses)
			}
		})
	}
}
