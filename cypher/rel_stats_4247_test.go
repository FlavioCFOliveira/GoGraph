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

// TestRelStatistics_Degrees: every degree of a small store is that of a scan, from a sample of the
// planner and, after a refresh, from the statistics; what is created later stays inside the interval; and
// once a store changed much the planner samples again.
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
	each(func(l, x string, dir count.Direction, got relEstimate, want float64) {
		source := estSample
		if absent(l, x) {
			source = estExact
		}
		if got.source != source || math.Abs(got.rows-want) > 1e-6 || got.low != got.rows || got.high != got.rows {
			t.Errorf("without a refresh D(%s, %s, %v) = %+v, want %v and %v", l, x, dir, got, source, want)
		}
	})
	if n := e.relSamples.drawn.Load(); n != 2 {
		t.Errorf("%d samples for two types, want one of each", n)
	}
	if err := e.RefreshStatistics(t.Context()); err != nil {
		t.Fatal(err)
	}
	each(func(l, x string, dir count.Direction, got relEstimate, want float64) {
		source := estStats
		if absent(l, x) {
			source = estExact
		}
		if got.source != source || math.Abs(got.rows-want) > 1e-6 || got.low != got.rows || got.high != got.rows {
			t.Errorf("D(%s, %s, %v) = %+v, want %v and %v", l, x, dir, got, source, want)
		}
	})
	runWrite(t, e, `UNWIND range(1, 2) AS i CREATE (:L {i: 300 + i})-[:A]->(:L {i: 400 + i})`)
	each(func(l, x string, dir count.Direction, got relEstimate, want float64) {
		if x != "A" || absent(l, x) {
			return
		}
		if got.source != estStats || want < got.low-1e-6 || want > got.high+1e-6 {
			t.Errorf("after 2 more relationships D(%s, %s, %v) = %+v, want %v inside its interval", l, x, dir, got, want)
		}
	})
	runWrite(t, e, `UNWIND range(1, 60) AS i CREATE (:L {i: 500 + i})-[:A]->(:L {i: 600 + i})`)
	each(func(l, x string, dir count.Direction, got relEstimate, want float64) {
		if x == "A" && l == "L" && (got.source != estSample || !near4247(got, int(want))) {
			t.Errorf("of a store that grew by half D(%s, %s, %v) = %+v, want about %v of a sample", l, x, dir, got, want)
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
	const pages = 20 // of 25; a page counts as one relationship drawn
	st, err := buildRelStatistics(t.Context(), pagedGraphOf(g), mvcc.Snapshot{StartTS: snap.StartTS()}, pages)
	if err != nil {
		t.Fatal(err)
	}
	if st.types[relType4247(t, e, "R")].complete {
		t.Fatal("a bound of 20 pages covers the store: the test shows nothing")
	}
	e.relStats.Store(st)
	src := resolver4247(t, e)
	for _, c := range []struct {
		label string
		dir   count.Direction
		want  int
	}{{"Hub", count.Out, hub}, {"Hub", count.In, 0}, {"Q", count.Out, rels - hub}, {"Q", count.In, rels}, {"P", count.Out, 0}} {
		got := degreeCardinalityEstimate(src, c.label, "R", c.dir)
		if got.source != estStats || !near4247(got, c.want) {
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

// near4247 reports whether want lies in the interval of got made twice as wide. It is four standard
// errors to each side, which a right estimate misses once in some 15 000 draws.
func near4247(got relEstimate, want int) bool {
	w := float64(want)
	if got.low == got.high {
		return w == got.rows
	}
	return w >= got.rows-2*(got.rows-got.low) && w <= got.rows+2*(got.high-got.rows)
}

func relType4247(t *testing.T, e *Engine, name string) uint32 {
	t.Helper()
	id, ok, err := pagedGraphOf(e.g).Tokens().Lookup(t.Context(), record.TokenRelType, name)
	if err != nil || !ok {
		t.Fatalf("type %s: %v, %v", name, ok, err)
	}
	return id
}

// TestRelStatistics_Bounds: what the statistics do not know has no estimate.
func TestRelStatistics_Bounds(t *testing.T) {
	testfw.Begin(t)
	k := relEndKey{label: 1, relType: 2, dir: count.Out}
	mk := func(h relShare, capped bool) *relStatistics {
		return &relStatistics{cells: map[relEndKey]int64{k: 50}, types: map[uint32]relShare{2: h}, labels: map[uint32]int64{1: 10, 3: 10}, capped: capped}
	}
	sample := relShare{sampled: 200, total: 2000, effective: 200}
	whole := relShare{sampled: 200, total: 200, complete: true}
	// The intervals are those of the published formula: share 1/4 and 0 of 200, and 1/4 of 16.
	low, high := 2000*0.19407023, 2000*0.31573369
	for _, c := range []struct {
		name            string
		st              *relStatistics
		k               relEndKey
		nodes, rels     int64
		rows, low, high float64
		ok              bool
	}{
		{"sample", mk(sample, false), k, 10, 2000, 500, low, high, true},
		{"grown a little", mk(sample, false), k, 10, 2100, 525, 1.05*low - 100, 1.05*high + 100, true},
		{"no relationship met", mk(sample, false), relEndKey{label: 3, relType: 2}, 10, 2000, 0, 0, 2000 * 4.0 / 204, true},
		{"complete", mk(whole, false), k, 10, 200, 50, 50, 50, true},
		{"complete, grown a little", mk(whole, false), k, 10, 210, 52.5, 42.5, 62.5, true},
		{"not counted", mk(sample, true), relEndKey{label: 3, relType: 2}, 10, 2000, 0, 0, 0, false},
		{"grown much", mk(sample, false), k, 10, 2300, 0, 0, 0, false},
		{"shrunk much", mk(sample, false), k, 10, 1700, 0, 0, 0, false},
		{"other nodes", mk(sample, false), k, 12, 2000, 0, 0, 0, false},
		{"worth little", mk(relShare{sampled: 200, total: 2000, effective: 15.9}, false), k, 10, 2000, 0, 0, 0, false},
		{"new label", mk(sample, false), relEndKey{label: 9, relType: 2}, 10, 2000, 0, 0, 0, false},
		{"new type", mk(sample, false), relEndKey{label: 1, relType: 9}, 10, 2000, 0, 0, 0, false},
	} {
		got, ok := c.st.ends(c.k, c.nodes, c.rels)
		if ok != c.ok || math.Abs(got.rows-c.rows) > 1e-6 || math.Abs(got.low-c.low) > 0.01 || math.Abs(got.high-c.high) > 0.01 {
			t.Errorf("%s: %+v, %v, want %v in [%v, %v], %v", c.name, got, ok, c.rows, c.low, c.high, c.ok)
		}
	}
	if got := effectiveSize(10, 3*3+3*3+4*4); math.Abs(got-100.0/34) > 1e-9 {
		t.Errorf("three blocks of 3, 3 and 4 are worth %v", got)
	}
}
