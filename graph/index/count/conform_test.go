package count_test

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestConformance runs the indexconf count-store suites over the durable
// count.Counts (on the COUNTS tree of an in-memory paged store, with its own
// clock and horizon) and over the in-memory count.Store.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	t.Run("counts", func(t *testing.T) {
		testfw.Begin(t)
		indexconf.RunCounts(t, func(t *testing.T, _ *testfw.Env) indexconf.CountsStore { return conformCounts(t) })
	})
	t.Run("store", func(t *testing.T) {
		testfw.Begin(t)
		indexconf.RunCountStore(t, func() indexconf.CountStore { return count.New(0) })
	})
}

// conformCounts returns a count.Counts over the COUNTS tree of a fresh
// in-memory paged store closed when t ends.
func conformCounts(t *testing.T) *count.Counts {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatalf("memtrack.NewBudget: %v", err)
	}
	acct, err := b.Account("counts-conformance")
	if err != nil {
		t.Fatalf("Budget.Account: %v", err)
	}
	comp := g.Components()
	tree, err := comp.Directory.Open(ctx, btree.TreeCounts)
	if err != nil {
		t.Fatalf("open COUNTS tree: %v", err)
	}
	c, err := count.NewCounts(count.CountsConfig{Tree: tree, Logger: comp.Logger, WAL: comp.WAL, Clock: &mvcc.Clock{}, Horizon: &mvcc.Horizon{}, Account: acct})
	if err != nil {
		t.Fatalf("count.NewCounts: %v", err)
	}
	return c
}
