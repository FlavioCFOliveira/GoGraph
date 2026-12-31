package cypher

// rel_stats_4247_test.go — the statistics of relationships by the label of an end, from which the
// planner takes D(label, type, direction) (rmp #4247).
//
// Layer: short.

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// resolver4247 returns the resolver of a statement of e at the newest snapshot.
func resolver4247(t *testing.T, e *Engine) *lpgLabelResolver {
	t.Helper()
	snap := e.g.BeginRead()
	t.Cleanup(func() { e.g.EndRead(snap) })
	return &lpgLabelResolver{g: e.g.ReadAt(snap), eng: e}
}

// degree4247 counts D(label, relType, dir) with a statement that reads the relationships.
func degree4247(t *testing.T, e *Engine, label, relType string, dir count.Direction) float64 {
	t.Helper()
	end := "startNode(r)"
	if dir == count.In {
		end = "endNode(r)"
	}
	rows := drainRows(t, e, fmt.Sprintf("MATCH ()-[r:%s]->() WHERE '%s' IN labels(%s) RETURN count(r) AS n", relType, label, end))
	var n float64
	if len(rows) != 1 {
		t.Fatalf("%v, want one row", rows)
	}
	if _, err := fmt.Sscanf(rows[0], "n=%f", &n); err != nil {
		t.Fatalf("%q: %v", rows[0], err)
	}
	return n
}

// TestRelStatistics_Degrees: without a refresh only a zero is known; after one every degree of a
// store that the sample covers is that of a scan; what is created later stays inside the error;
// and a store that changed much has no estimate.
func TestRelStatistics_Degrees(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := NewEngine(randomPathGraph(t, r.IntN))
	runWrite(t, e, `UNWIND range(1, 60) AS i CREATE (:L {i: 100 + i})-[:A]->(:M {i: 200 + i})`)
	runWrite(t, e, `CREATE (:Alone), (:L)-[:B]->(:M)`)
	labels, types := []string{"L", "M", "Alone", "None"}, []string{"A", "B", "NONE"}
	each := func(fn func(label, relType string, dir count.Direction, got relEstimate, want float64)) {
		t.Helper()
		src := resolver4247(t, e)
		for _, l := range labels {
			for _, x := range types {
				for _, dir := range []count.Direction{count.Out, count.In} {
					fn(l, x, dir, degreeCardinalityEstimate(src, l, x, dir), degree4247(t, e, l, x, dir))
				}
			}
		}
	}
	absent := func(l, x string) bool { return l == "None" || x == "NONE" }
	each(func(l, x string, dir count.Direction, got relEstimate, _ float64) {
		if want := map[bool]estSource{true: estExact, false: estFallback}[absent(l, x)]; got.source != want || got.rows != 0 {
			t.Errorf("without statistics D(%s, %s, %v) = %+v, want %v", l, x, dir, got, want)
		}
	})
	if err := e.RefreshStatistics(t.Context()); err != nil {
		t.Fatal(err)
	}
	each(func(l, x string, dir count.Direction, got relEstimate, want float64) {
		source := estStats
		if absent(l, x) {
			source = estExact
		}
		if got.source != source || math.Abs(got.rows-want) > 1e-6 || got.absErr != 0 {
			t.Errorf("D(%s, %s, %v) = %+v, want %v and %v", l, x, dir, got, source, want)
		}
	})
	runWrite(t, e, `UNWIND range(1, 2) AS i CREATE (:L {i: 300 + i})-[:A]->(:L {i: 400 + i})`)
	each(func(l, x string, dir count.Direction, got relEstimate, want float64) {
		if x != "A" || absent(l, x) {
			return
		}
		if got.source != estStats || want < got.low()-1e-6 || want > got.high()+1e-6 {
			t.Errorf("after 2 more relationships D(%s, %s, %v) = %+v, want %v inside its error", l, x, dir, got, want)
		}
	})
	runWrite(t, e, `UNWIND range(1, 60) AS i CREATE (:L {i: 500 + i})-[:A]->(:L {i: 600 + i})`)
	each(func(l, x string, dir count.Direction, got relEstimate, _ float64) {
		if x == "A" && l == "L" && got.source != estFallback {
			t.Errorf("of a store that grew by half D(%s, %s, %v) = %+v, want estFallback", l, x, dir, got)
		}
	})
	runWrite(t, e, `MATCH ()-[r:B]->() DELETE r`)
	if got := degreeCardinalityEstimate(resolver4247(t, e), "L", "B", count.Out); got.source != estExact || got.rows != 0 {
		t.Errorf("of a type without relationships %+v, want an exact 0", got)
	}
}

// TestRelStatistics_Sample: of a store with more pages than the bound, the estimates are of a sample.
// One node with a third of all relationships is
// estimated like any other label.
func TestRelStatistics_Sample(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	const rels = 24 * record.RelSlotsPerPage
	runWrite(t, e, `CREATE (:Hub)`)
	runWrite(t, e, `UNWIND range(1, 500) AS i CREATE (:P)`)
	// Which relationships are those of the hub has nothing to do with their ids.
	ends := make([]string, 0, rels)
	hub := 0
	for range rels {
		if r.IntN(3) == 0 {
			hub++
			ends = append(ends, "true")
		} else {
			ends = append(ends, "false")
		}
	}
	runWrite(t, e, fmt.Sprintf(`MATCH (h:Hub) WITH h UNWIND [%s] AS atHub
		FOREACH (x IN CASE WHEN atHub THEN [1] ELSE [] END | CREATE (h)-[:R]->(:Q))
		FOREACH (x IN CASE WHEN atHub THEN [] ELSE [1] END | CREATE (:Q)-[:R]->(:Q))`, strings.Join(ends, ",")))
	snap := g.BeginRead()
	defer g.EndRead(snap)
	const pages = 6
	st, err := buildRelStatistics(t.Context(), pagedGraphOf(g), mvcc.Snapshot{StartTS: snap.StartTS()}, pages)
	if err != nil {
		t.Fatal(err)
	}
	if st.complete {
		t.Fatal("a bound of 6 pages covers the store: the test shows nothing")
	}
	e.relStats.Store(st)
	src := resolver4247(t, e)
	for _, c := range []struct {
		label string
		dir   count.Direction
		want  int
	}{{"Hub", count.Out, hub}, {"Hub", count.In, 0}, {"Q", count.Out, rels - hub}, {"Q", count.In, rels}, {"P", count.Out, 0}} {
		got := degreeCardinalityEstimate(src, c.label, "R", c.dir)
		// The error is two standard errors or more; twice that is met by chance once in 15 000 runs.
		if got.source != estStats || got.absErr <= 0 || math.Abs(got.rows-float64(c.want)) > 2*got.absErr {
			t.Errorf("D(%s, R, %v) = %+v, want about %d", c.label, c.dir, got, c.want)
		}
	}
	for _, x := range st.types {
		if x.sampled > pages*record.RelSlotsPerPage || x.total != rels {
			t.Errorf("%+v, want a sample of at most %d of %d", x, pages*record.RelSlotsPerPage, rels)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := buildRelStatistics(ctx, pagedGraphOf(g), mvcc.Snapshot{StartTS: snap.StartTS()}, pages); err == nil {
		t.Error("a refresh with an ended context went on")
	}
}

// TestRelStatistics_Bounds: what the statistics do not know has no estimate.
func TestRelStatistics_Bounds(t *testing.T) {
	testfw.Begin(t)
	k := relEndKey{label: 1, relType: 2, dir: count.Out}
	mk := func(change func(st *relStatistics)) *relStatistics {
		st := &relStatistics{
			cells: map[relEndKey]int64{k: 50}, types: map[uint32]relTypeSample{2: {sampled: 200, total: 2000}}, labels: map[uint32]int64{1: 10, 3: 10},
		}
		change(st)
		return st
	}
	for _, c := range []struct {
		name        string
		st          *relStatistics
		k           relEndKey
		nodes, rels int64
		rows, err   float64
		ok          bool
	}{
		{"sample", mk(func(*relStatistics) {}), k, 10, 2000, 500, 2000 / math.Sqrt(200), true},
		{"complete", mk(func(st *relStatistics) { st.complete = true }), k, 10, 2000, 500, 0, true},
		{"grown a little", mk(func(st *relStatistics) { st.complete = true }), k, 10, 2100, 525, 100, true},
		{"no relationship met", mk(func(*relStatistics) {}), relEndKey{label: 3, relType: 2}, 10, 2000, 0, 2000 / math.Sqrt(200), true},
		{"not counted", mk(func(st *relStatistics) { st.capped = true }), relEndKey{label: 3, relType: 2}, 10, 2000, 0, 0, false},
		{"grown much", mk(func(*relStatistics) {}), k, 10, 2300, 0, 0, false},
		{"shrunk much", mk(func(*relStatistics) {}), k, 10, 1700, 0, 0, false},
		{"other nodes", mk(func(*relStatistics) {}), k, 12, 2000, 0, 0, false},
		{"few in the sample", mk(func(st *relStatistics) { st.types[2] = relTypeSample{sampled: 99, total: 2000} }), k, 10, 2000, 0, 0, false},
		{"new label", mk(func(*relStatistics) {}), relEndKey{label: 9, relType: 2}, 10, 2000, 0, 0, false},
		{"new type", mk(func(*relStatistics) {}), relEndKey{label: 1, relType: 9}, 10, 2000, 0, 0, false},
	} {
		rows, absErr, ok := c.st.ends(c.k, c.nodes, c.rels)
		if ok != c.ok || math.Abs(rows-c.rows) > 1e-9 || math.Abs(absErr-c.err) > 1e-9 {
			t.Errorf("%s: %v ± %v, %v, want %v ± %v, %v", c.name, rows, absErr, ok, c.rows, c.err, c.ok)
		}
	}
}

// TestAnchorSwap_NeedsStatistics: the written order stays until the engine refreshed, and the swap
// comes with the refresh, with the same rows.
func TestAnchorSwap_NeedsStatistics(t *testing.T) {
	testfw.Begin(t)
	g := seedHubGraph(t)
	const q = "MATCH (a:Hub)<-[:R]-(b:Leaf) RETURN a.tag AS at, b.i AS bi"
	e := NewEngine(g)
	run := func() (rows []string, swapped bool) {
		before := anchorSwapBuildCount.Load()
		rows = drainRows(t, e, q)
		return rows, anchorSwapBuildCount.Load() > before
	}
	written, swapped := run()
	if swapped {
		t.Error("the pattern was turned round without statistics")
	}
	if err := e.RefreshStatistics(t.Context()); err != nil {
		t.Fatal(err)
	}
	turned, swapped := run()
	if !swapped {
		t.Error("the pattern was not turned round after the refresh")
	}
	if len(written) != 1 || fmt.Sprint(written) != fmt.Sprint(turned) {
		t.Errorf("%v as written, %v turned round", written, turned)
	}
}
