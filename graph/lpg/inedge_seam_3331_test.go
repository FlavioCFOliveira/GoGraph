package lpg

// inedge_seam_3331_test.go — the in-edge source walk of rmp #3331, reached
// through internal/inedgeseam: it visits exactly the sources
// [Graph.InNeighbourIDsAsOf] returns at a view's instant — the stored arcs for
// a nil snapshot, the snapshot's own view (ghosts of removed arcs included)
// otherwise — each once, and stops when the visitor says so.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/inedgeseam"
)

// collectVisitor records every source it is shown and stops after stopAfter of
// them (never when stopAfter is 0).
type collectVisitor struct {
	got       []graph.NodeID
	stopAfter int
}

func (c *collectVisitor) VisitInSource(src graph.NodeID) bool {
	c.got = append(c.got, src)
	return c.stopAfter > 0 && len(c.got) >= c.stopAfter
}

func TestInEdgeSeam_VisitsInNeighbourIDsAsOf(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	key := func(i int) string { return fmt.Sprintf("n%02d", i) }
	for i := range 24 {
		if err := g.AddNode(key(i)); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
	}
	edge := func(src, dst int) {
		if err := g.AddEdgeLabeled(key(src), key(dst), 1, "R"); err != nil {
			t.Fatalf("AddEdgeLabeled %d->%d: %v", src, dst, err)
		}
	}
	for i := 1; i < 12; i++ {
		edge(i, 0) // a hub
		edge(i, 0) // with a parallel arc from every source
	}
	edge(0, 0) // and a self-loop, which is not a source
	edge(13, 14)
	edge(15, 15)

	old := g.BeginRead()
	if old == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so the ghosts are not exercised")
	}
	defer g.EndRead(old)
	if err := g.RemoveEdge(key(3), key(0)); err != nil { // a ghost the old snapshot still sees
		t.Fatalf("RemoveEdge: %v", err)
	}
	if err := g.RemoveEdge(key(13), key(14)); err != nil {
		t.Fatalf("RemoveEdge: %v", err)
	}
	edge(16, 0) // an arc the old snapshot must not see
	edge(17, 14)

	var sc inedgeseam.Scratch // shared across calls, as the evaluator shares it
	for _, view := range []struct {
		name string
		snap *Snapshot
	}{{"stored", nil}, {"snapshot", old}} {
		v := g.ReadAt(view.snap)
		for i := range 24 {
			id, ok := g.AdjList().Mapper().Lookup(key(i))
			if !ok {
				t.Fatalf("%s not interned", key(i))
			}
			want := g.InNeighbourIDsAsOf(id, view.snap)
			c := &collectVisitor{}
			if inedgeseam.AnyInSource(v, id, &sc, c) {
				t.Fatalf("%s/%s: the walk reported a stop its visitor never requested", view.name, key(i))
			}
			slices.Sort(c.got)
			slices.Sort(want)
			if !slices.Equal(c.got, want) {
				t.Errorf("%s/%s: visited %v, InNeighbourIDsAsOf returns %v", view.name, key(i), c.got, want)
			}
			if len(want) > 1 {
				stop := &collectVisitor{stopAfter: 1}
				if !inedgeseam.AnyInSource(v, id, &sc, stop) || len(stop.got) != 1 {
					t.Errorf("%s/%s: the walk visited %d sources after a stop at the first", view.name, key(i), len(stop.got))
				}
			}
		}
	}
}

func TestInEdgeSeam_ScratchAdmitsEachSourceOnce(t *testing.T) {
	t.Parallel()
	var sc inedgeseam.Scratch
	for _, n := range []int{0, 1, 7, 300} {
		cands := sc.Reset()
		for i := range n {
			cands = append(cands, inedgeseam.Candidate{Src: graph.NodeID(i * 64)}, inedgeseam.Candidate{Src: graph.NodeID(i * 64)})
		}
		sc.Keep(cands)
		admitted := 0
		for _, c := range cands {
			if sc.Admit(c.Src) {
				admitted++
			}
		}
		if admitted != n {
			t.Errorf("%d distinct sources listed twice: %d admitted, want %d", n, admitted, n)
		}
	}
}
