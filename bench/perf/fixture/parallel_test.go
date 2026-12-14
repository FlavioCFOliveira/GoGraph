package fixture

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// parallelPair builds a two-node paged store through publish (the fixture
// builder) with one KNOWS relationship a→b per value of since, in that
// order, and opens it; the store is closed at the end of the test.
func parallelPair(t *testing.T, since ...int64) *lpg.Graph[string, float64] {
	t.Helper()
	ctx := context.Background()
	nodes := []Node{{Key: "a", Labels: []string{"P"}}, {Key: "b", Labels: []string{"P"}}}
	edges := make([]Edge, 0, len(since))
	for _, s := range since {
		edges = append(edges, Edge{Src: "a", Dst: "b", Type: "KNOWS",
			Properties: map[string]lpg.PropertyValue{"since": lpg.Int64Value(s)}})
	}
	dir := filepath.Join(t.TempDir(), "store")
	if err := publish(ctx, dir, nodes, edges); err != nil {
		t.Fatal(err)
	}
	o, err := store.OpenPagedCtx(ctx, dir, StoreOptions(nil), &paged.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	})
	want, err := logicalOfRecords(nodes, edges)
	if err != nil {
		t.Fatal(err)
	}
	if got := logical(t, o.Graph()); got != want {
		t.Fatalf("store logical %016x, records %016x", got, want)
	}
	return o.Graph()
}

func logical(t *testing.T, g *lpg.Graph[string, float64]) uint64 {
	t.Helper()
	v, err := Logical(g)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestLogicalDistinguishesParallelEdges (rmp #3280): fixtures that differ
// only in the multiplicity or the properties of parallel relationships have
// different logical fingerprints, and the fingerprint does not depend on the
// order the parallel relationships were inserted in. parallelPair also
// proves the store's fingerprint equals the records' (logicalOfRecords).
func TestLogicalDistinguishesParallelEdges(t *testing.T) {
	t.Parallel()
	one, two := logical(t, parallelPair(t, 2001)), logical(t, parallelPair(t, 2001, 2001))
	if one == two {
		t.Errorf("one and two parallel KNOWS{since: 2001}: same fingerprint %d", one)
	}
	ab, cb := logical(t, parallelPair(t, 2001, 2005)), logical(t, parallelPair(t, 2003, 2005))
	if ab == cb {
		t.Errorf("parallel edges {2001, 2005} and {2003, 2005}: same fingerprint %d", ab)
	}
	if ba := logical(t, parallelPair(t, 2005, 2001)); ba != ab {
		t.Errorf("parallel edges {2001, 2005} inserted in the other order: fingerprint %d, want %d", ba, ab)
	}
}

// TestLogicalRefusesALegacyGraph: Logical reads the paged store only.
func TestLogicalRefusesALegacyGraph(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() }) // in-memory legacy graph; nothing to persist
	if _, err := Logical(g); !errors.Is(err, ErrNotPaged) {
		t.Fatalf("Logical(legacy) = %v, want ErrNotPaged", err)
	}
}
