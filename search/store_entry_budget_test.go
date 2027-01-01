package search

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// storeEntrySource opens an in-memory paged store holding two weakly
// connected components and a self-loop, pins a snapshot and returns its
// source; both are released with t.
func storeEntrySource(t *testing.T) storecsr.Source[int64] {
	t.Helper()
	ctx := context.Background()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		ids := make([]uint64, 9)
		for k := range ids {
			id, _, err := tx.CreateKeyedNode(ctx, k, nil, nil)
			if err != nil {
				return err
			}
			ids[k] = id
		}
		// {0,1,2,3} with a triangle, {4,5,6,7} a path, 8 isolated with a loop.
		for i, e := range [][2]int{{0, 1}, {1, 2}, {2, 0}, {2, 3}, {4, 5}, {5, 6}, {6, 7}, {8, 8}} {
			if _, err := tx.CreateRel(ctx, ids[e[0]], ids[e[1]], "R", int64(i+1), nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	dec := txn.NewInt64WeightCodec()
	return storecsr.Source[int64]{
		Kernel:   g.Kernel(),
		Snapshot: v.PagedSnapshot(),
		Decode:   func(b []byte) (int64, error) { w, _, err := dec.Decode(b); return w, err },
	}
}

// entryAccount returns a memory account bounded by limit bytes (0: unbounded).
func entryAccount(t *testing.T, limit int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(limit, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account("search-store-test")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestStoreEntryPointsBudget proves, for store entry points of each
// projection (WCCStore: outgoing; KCoreStore: undirected; DijkstraAPSPStore:
// outgoing, weighted), that the result equals the CSR algorithm over the
// store projection, that the account is back to zero after return, that a
// budget below the need returns an error wrapping memtrack.ErrPoolExhausted
// with nothing charged, and that a nil budget returns ErrNoBudget.
func TestStoreEntryPointsBudget(t *testing.T) {
	ctx := context.Background()
	src := storeEntrySource(t)
	ref, err := storecsr.Build(ctx, src, storecsr.Filter{}, entryAccount(t, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Release()

	type entry struct {
		name string
		run  func(*memtrack.Account) (any, error)
		want func() (any, error)
	}
	for _, e := range []entry{
		{
			name: "WCCStore",
			run: func(a *memtrack.Account) (any, error) {
				comp, k, err := WCCStore(ctx, src, storecsr.Filter{}, a)
				return [2]any{comp, k}, err
			},
			want: func() (any, error) {
				comp, k, err := WCCCtx(ctx, ref)
				return [2]any{comp, k}, err
			},
		},
		{
			name: "KCoreStore",
			run:  func(a *memtrack.Account) (any, error) { return KCoreStore(ctx, src, storecsr.Filter{}, a) },
			want: func() (any, error) { return KCoreCtx(ctx, ref.BuildSymmetric()) },
		},
		{
			name: "DijkstraAPSPStore",
			run: func(a *memtrack.Account) (any, error) {
				return DijkstraAPSPStore(ctx, src, storecsr.Filter{}, a)
			},
			want: func() (any, error) { return DijkstraAPSPCtx(ctx, ref) },
		},
	} {
		t.Run(e.name, func(t *testing.T) {
			want, err := e.want()
			if err != nil {
				t.Fatal(err)
			}
			acct := entryAccount(t, 0)
			got, err := e.run(acct)
			if err != nil {
				t.Fatal(err)
			}
			if !equalResult(got, want) {
				t.Fatalf("store entry point = %v, CSR algorithm = %v", got, want)
			}
			if acct.Used() != 0 {
				t.Fatalf("Used after return = %d", acct.Used())
			}
			for _, lim := range []int64{1, 64} {
				a := entryAccount(t, lim)
				if _, err := e.run(a); !errors.Is(err, memtrack.ErrPoolExhausted) || a.Used() != 0 {
					t.Fatalf("limit %d: err %v, Used %d", lim, err, a.Used())
				}
			}
			if _, err := e.run(nil); !errors.Is(err, ErrNoBudget) {
				t.Fatalf("nil budget: %v", err)
			}
		})
	}
}

// equalResult compares the results of the entry points under test.
func equalResult(a, b any) bool {
	switch x := a.(type) {
	case [2]any:
		y := b.([2]any)
		return slices.Equal(x[0].([]int), y[0].([]int)) && x[1] == y[1]
	case []int:
		return slices.Equal(x, b.([]int))
	case *APSP[int64]:
		y := b.(*APSP[int64])
		if x.N() != y.N() {
			return false
		}
		for i := range graph.NodeID(apspIDs) {
			for j := range graph.NodeID(apspIDs) {
				dx, okx := x.At(i, j)
				dy, oky := y.At(i, j)
				if dx != dy || okx != oky {
					return false
				}
			}
		}
		return true
	}
	return false
}

// apspIDs bounds the node ids the APSP comparison queries: every id of the
// fixture store (9 nodes) and a few beyond it.
const apspIDs = 12
