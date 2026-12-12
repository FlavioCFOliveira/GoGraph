package invariants_test

// view_shape_test.go — invariants re-targeted to the paged engine (sprint 382
// task 3474): the in-memory graph is the oracle of a paged snapshot.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/invariants"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func openPaged(t *testing.T) *paged.Graph[string, int64] {
	t.Helper()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// apply adds nodes keyed n0… and random edges (parallel edges and self-loops
// included) to both graphs.
func apply(t *testing.T, r *rand.Rand, oracle *lpg.Graph[string, int64], g *paged.Graph[string, int64], nodes, edges int) {
	t.Helper()
	for i := range nodes {
		k := fmt.Sprintf("n%d", i)
		if err := oracle.AddNode(k); err != nil {
			t.Fatal(err)
		}
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	keys := []string{}
	oracle.AdjList().Mapper().Walk(func(_ graph.NodeID, n string) bool { keys = append(keys, n); return true })
	for range edges {
		s, d := keys[r.IntN(len(keys))], keys[r.IntN(len(keys))]
		if err := oracle.AddEdge(s, d, 1); err != nil {
			t.Fatal(err)
		}
		if err := g.AddEdge(s, d, 1); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAssertViewShapeEqual_PinnedPagedSnapshot: a view of the paged graph
// equals the in-memory oracle built by the same writes, and stays equal to
// the oracle of its instant while the paged graph keeps changing; a view
// taken afterwards does not equal the old oracle (the helper can fail).
func TestAssertViewShapeEqual_PinnedPagedSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := rand.New(rand.NewPCG(3474, 1)) //nolint:gosec // G404: a seeded, reproducible workload, not a secret
	oracle := lpg.New[string, int64](adjlist.Config{})
	g := openPaged(t)
	apply(t, r, oracle, g, 12, 40)
	pinned, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	invariants.AssertViewShapeEqual(ctx, t, oracle, pinned)

	for _, k := range []string{"x", "y"} {
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.AddEdge("x", "y", 1); err != nil {
		t.Fatal(err)
	}
	invariants.AssertViewShapeEqual(ctx, t, oracle, pinned)

	fresh, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	m := &mockTB{TB: t}
	invariants.AssertViewShapeEqual(ctx, m, oracle, fresh)
	if !failed(m) {
		t.Fatal("a view with two more nodes and one more edge matched the old oracle")
	}
}
