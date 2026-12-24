package paged_test

// purge_index_history_4018_test.go — the cost of purging the index entries of one node
// whose indexed property every transaction changes (rmp #4018). Purge compared each old
// value with every newer version: n*n/2 undo records read for n versions.
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func TestPurgeOfAnIndexedValueIsLinear(t *testing.T) {
	testfw.Begin(t)
	onPurpose := errors.New("rolled back on purpose")
	set := func(ctx context.Context, g *paged.Graph[int, int64], id uint64, vs ...int) error {
		return g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for _, v := range vs {
				if v < 0 {
					return onPurpose
				}
				if err := tx.SetNodeProperty(ctx, id, "n", value.Int64Value(int64(v))); err != nil {
					return err
				}
			}
			return nil
		})
	}
	for name, c := range map[string]struct {
		// write makes version i of n.
		write func(ctx context.Context, g *paged.Graph[int, int64], id uint64, i, n int) error
		// stale is the number of entries n versions leave to remove.
		stale func(n int) uint64
	}{
		"new values": {
			func(ctx context.Context, g *paged.Graph[int, int64], id uint64, i, _ int) error {
				return set(ctx, g, id, i+1)
			},
			func(n int) uint64 { return uint64(n) },
		},
		// Each value comes back once, half the chain later.
		"returning values": {
			func(ctx context.Context, g *paged.Graph[int, int64], id uint64, i, n int) error {
				return set(ctx, g, id, i%(n/2)+1)
			},
			func(n int) uint64 { return uint64(n / 2) },
		},
		// Beside each version, a transaction that sets the first value again and rolls
		// back: purge checks that entry again, too.
		"rollbacks": {
			func(ctx context.Context, g *paged.Graph[int, int64], id uint64, i, _ int) error {
				if err := set(ctx, g, id, 0, -1); !errors.Is(err, onPurpose) {
					return err
				}
				return set(ctx, g, id, i+1)
			},
			func(n int) uint64 { return uint64(n) },
		},
		"one transaction": {
			func(ctx context.Context, g *paged.Graph[int, int64], id uint64, i, n int) error {
				if i > 0 {
					return nil
				}
				vs := make([]int, n)
				for k := range vs {
					vs[k] = k + 1
				}
				return set(ctx, g, id, vs...)
			},
			func(n int) uint64 { return uint64(n) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			opts := smallPaged()
			opts.NoSync, opts.Streams = true, 64
			o, err := store.OpenPagedCtx(ctx, filepath.Join(t.TempDir(), "db"), intStoreOptions(), opts)
			if err != nil {
				t.Fatal(err)
			}
			g := o.Paged()
			defer func() {
				cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := o.CloseCtx(cctx); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "Counter", PropKey: "n", Entity: record.SchemaNodes, Kind: 2}); err != nil {
				t.Fatal(err)
			}
			comp := g.Components()
			sizes := []int{1000, 8000}
			if name == "one transaction" {
				sizes = []int{500, 2000} // the write itself takes seconds for more
			}
			for _, n := range sizes {
				var id uint64
				if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
					id, err = tx.CreateNode(ctx, []string{"Counter"}, []paged.Property{{Key: "n", Value: value.Int64Value(0)}})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				before := comp.IndexPurgeStats()
				hold := g.BeginRead()
				for i := range n {
					if err := c.write(ctx, g, id, i, n); err != nil {
						t.Fatal(err)
					}
				}
				held := comp.IndexPurgeStats()
				ts := comp.Clock.ReadTS()
				g.EndRead(hold)
				for deadline := time.Now().Add(120 * time.Second); comp.Purger.PurgedThrough() < ts; time.Sleep(time.Millisecond) {
					comp.Purger.Notify()
					if time.Now().After(deadline) {
						t.Fatalf("purge of %d versions did not end: %+v", n, comp.Purger.Stats())
					}
				}
				after := comp.IndexPurgeStats()
				walked, removed := after.Walked-before.Walked, after.Entries-before.Entries
				t.Logf("%d versions: %d undo records read (%d before the reader ended), %d entries removed", n, walked, held.Walked-before.Walked, removed)
				if removed != c.stale(n) {
					t.Errorf("%d entries removed, want %d", removed, c.stale(n))
				}
				// Two to find the version, and one to learn its entries.
				if walked > uint64(8*n) {
					t.Errorf("%d undo records read to purge %d versions: the cost of an entry grows with the chain", walked, n)
				}
			}
		})
	}
}

// TestRecheckBesideAReaderIsLinear pins the same for the entries purge checks again after
// a rollback: with a reader open, each check walked every version written since.
func TestRecheckBesideAReaderIsLinear(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	opts := smallPaged()
	opts.NoSync, opts.Streams = true, 64
	o, err := store.OpenPagedCtx(ctx, filepath.Join(t.TempDir(), "db"), intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	defer func() {
		if err := o.CloseCtx(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "Counter", PropKey: "n", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"Counter"}, []paged.Property{{Key: "n", Value: value.Int64Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	set := func(v int64) error {
		return g.Update(ctx, func(tx *paged.Tx[int, int64]) error { return tx.SetNodeProperty(ctx, id, "n", value.Int64Value(v)) })
	}
	await := func(ts uint64) {
		p := g.Components().Purger
		for deadline := time.Now().Add(60 * time.Second); p.PurgedThrough() < ts; time.Sleep(time.Millisecond) {
			p.Notify()
			if time.Now().After(deadline) {
				t.Fatalf("purge did not reach %d: %+v", ts, p.Stats())
			}
		}
	}
	const n = 1000
	first := g.BeginRead()
	// The entry of value 1 stays: the second reader sees that value.
	if err := errors.Join(set(1), set(0)); err != nil {
		t.Fatal(err)
	}
	onPurpose := errors.New("rolled back on purpose")
	for range n {
		// A commit that purge must do first keeps the rollback after it in the history.
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err }); err != nil {
			t.Fatal(err)
		}
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			if err := tx.SetNodeProperty(ctx, id, "n", value.Int64Value(1)); err != nil {
				return err
			}
			return onPurpose
		}); !errors.Is(err, onPurpose) {
			t.Fatal(err)
		}
	}
	if err := set(1); err != nil {
		t.Fatal(err)
	}
	ts := g.Components().Clock.ReadTS()
	second := g.BeginRead()
	for i := range int64(n) {
		if err := set(i + 2); err != nil {
			t.Fatal(err)
		}
	}
	before := g.Components().IndexPurgeStats()
	g.EndRead(first)
	await(ts)
	after := g.Components().IndexPurgeStats()
	g.EndRead(second)
	visited, walked := after.Visited-before.Visited, after.Walked-before.Walked
	t.Logf("%d records examined, %d undo records read", visited, walked)
	if visited < n || walked > 8*n {
		t.Errorf("%d undo records read to examine %d records beside %d newer versions", walked, visited, n)
	}
}
