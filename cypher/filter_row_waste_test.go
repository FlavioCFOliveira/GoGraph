package cypher

// filter_row_waste_test.go — rmp #3330 and #3331 through the engine.
//
//   - A date filter bounded by `firstSeen + duration({months: 12})` (portal-base
//     Q076) selects exactly the rows the same filter selects when written so
//     that none of the #3330 paths applies, over Dates, missing values and
//     stored values of other kinds, for every ordering operator.
//   - A typed incoming existence predicate (portal-base Q077) allocates nothing
//     per evaluation whatever the anchor's in-degree, stops at the first
//     qualifying source, and reads each source once however many parallel
//     relationships it holds.
//
// Layer: short.

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestFilterTemporalBound_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	mustRun(t, eng, "UNWIND range(0, 5) AS i CREATE (:Entity {key: i})")
	// Per entity: Dates spread over three years, one contract without a date, one
	// with a string, one with a LocalDateTime and one with an integer.
	mustRun(t, eng, "MATCH (e:Entity) UNWIND range(0, 23) AS j "+
		"CREATE (:Contract {id: e.key * 100 + j, kind: 'date', "+
		"signingDate: date('2012-01-31') + duration({days: (e.key * 41 + j * 47) % 1100})})-[:AWARDED_TO]->(e)")
	mustRun(t, eng, "MATCH (e:Entity) CREATE (:Contract {id: e.key * 100 + 90})-[:AWARDED_TO]->(e), "+
		"(:Contract {id: e.key * 100 + 91, signingDate: '2012-06-01'})-[:AWARDED_TO]->(e), "+
		"(:Contract {id: e.key * 100 + 92, signingDate: localdatetime('2012-06-01T00:00')})-[:AWARDED_TO]->(e), "+
		"(:Contract {id: e.key * 100 + 93, signingDate: 15500})-[:AWARDED_TO]->(e)")
	const head = "MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract) WHERE c.kind = 'date' " +
		"WITH s, min(c.signingDate) AS firstSeen MATCH (s)<-[:AWARDED_TO]-(c:Contract) "
	for _, op := range []string{"<", "<=", ">", ">="} {
		for _, bound := range []string{"firstSeen + duration({months: 12})", "firstSeen - duration({months: 1, days: 3})", "firstSeen"} {
			t.Run(op+" "+bound, func(t *testing.T) {
				t.Parallel()
				fast := runRows(t, eng, head+"WHERE c.signingDate "+op+" "+bound+" RETURN c.id AS id ORDER BY id")
				// The reference reads the property into a variable, so the
				// unboxed compare does not apply, and takes the duration from a
				// variable, so neither the fold nor the offset memo does.
				ref := runRows(t, eng, head+"WITH c, firstSeen, c.signingDate AS d, duration({months: 12}) AS y, "+
					"duration({months: 1, days: 3}) AS m WITH c, d, firstSeen, firstSeen + y AS fwd, firstSeen - m AS back "+
					"WHERE d "+op+" "+referenceBound(bound)+" RETURN c.id AS id ORDER BY id")
				if !slices.Equal(fast, ref) {
					t.Fatalf("WHERE c.signingDate %s %s selects %v, the reference selects %v", op, bound, fast, ref)
				}
				if bound == "firstSeen + duration({months: 12})" && (len(fast) == 0 || len(fast) == 6*24) {
					t.Fatalf("WHERE c.signingDate %s %s selects %d rows: the fixture does not discriminate", op, bound, len(fast))
				}
			})
		}
	}
}

// referenceBound maps a bound of TestFilterTemporalBound_MatchesReference to the
// variable its reference query computes it into.
func referenceBound(bound string) string {
	switch bound {
	case "firstSeen + duration({months: 12})":
		return "fwd"
	case "firstSeen - duration({months: 1, days: 3})":
		return "back"
	}
	return bound
}

// inDegreeGraph returns a graph whose node "t" has n incoming :R relationships,
// from n distinct :Src nodes, and whose node "u" has the same sources with
// parallel :A, :A and :B relationships into it.
func inDegreeGraph(t *testing.T, n int) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for _, k := range []string{"t", "u"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode %s: %v", k, err)
		}
	}
	for i := range n {
		k := fmt.Sprintf("s%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode %s: %v", k, err)
		}
		if err := g.SetNodeLabel(k, "Src"); err != nil {
			t.Fatalf("SetNodeLabel %s: %v", k, err)
		}
		for _, e := range []struct{ dst, typ string }{{"t", "R"}, {"u", "A"}, {"u", "A"}, {"u", "B"}} {
			if err := g.AddEdgeLabeled(k, e.dst, 1, e.typ); err != nil {
				t.Fatalf("AddEdgeLabeled %s->%s: %v", k, e.dst, err)
			}
		}
	}
	return g
}

// incomingHop is `(a)<-[:typ]-(:label)`, or `(a)<-[:typ]-()` for label "".
func incomingHop(typ, label string) *ast.PathPattern {
	pp := anchoredHop(typ, ast.RelDirectionIncoming, 0, 0)
	pp.Head.Next.Node = &ast.NodePattern{}
	if label != "" {
		pp.Head.Next.Node.Labels = []string{label}
	}
	return pp
}

// TestPatternPredicate_IncomingExistenceAllocationFree is the allocation gate of
// rmp #3331: what one evaluation of the predicate allocates does not grow with
// the anchor's in-degree. The pre-fix evaluator copied, sorted and returned the
// whole in-neighbour list on every evaluation — over 8 KiB per evaluation at
// in-degree 1024 — and, with a far-node label, built a label set per source.
func TestPatternPredicate_IncomingExistenceAllocationFree(t *testing.T) {
	// Not parallel: testing.AllocsPerRun and the process-wide byte counter.
	measure := func(n int, pinned bool, pp *ast.PathPattern, want bool) (allocs, bytes float64) {
		g := inDegreeGraph(t, n)
		view := g.ReadAt(nil)
		if pinned {
			snap := g.BeginRead()
			if snap == nil {
				t.Fatal("BeginRead returned nil: MVCC is disarmed")
			}
			t.Cleanup(func() { g.EndRead(snap) })
			view = g.ReadAt(snap)
		}
		pe := newPatternEvaluator(view, 0)
		row := bindRow(t, g, "a", "t")
		eval := func() {
			v, err := pe.EvalPattern(context.Background(), pp, row, nil)
			if err != nil || v != expr.BoolValue(want) {
				t.Fatalf("EvalPattern = %v, %v; want %v", v, err, want)
			}
		}
		eval() // the scratch grows to the in-degree once
		const runs = 20
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range runs {
			eval()
		}
		runtime.ReadMemStats(&after)
		return testing.AllocsPerRun(runs, eval), float64(after.TotalAlloc-before.TotalAlloc) / runs
	}
	for _, tc := range []struct {
		name string
		pp   *ast.PathPattern
		want bool
	}{
		{"hit", incomingHop("R", "Src"), true},
		{"miss on type", incomingHop("Q", ""), false},
		{"miss on label", incomingHop("R", "Other"), false},
	} {
		for _, pinned := range []bool{false, true} {
			smallAllocs, _ := measure(4, pinned, tc.pp, tc.want)
			largeAllocs, largeBytes := measure(1024, pinned, tc.pp, tc.want)
			if largeAllocs != smallAllocs || largeAllocs > 1 || largeBytes > 256 {
				t.Errorf("%s (snapshot %v): %v allocations and %v bytes per evaluation at in-degree 1024, "+
					"%v allocations at 4; want the same count, at most 1, and at most 256 bytes",
					tc.name, pinned, largeAllocs, largeBytes, smallAllocs)
			}
		}
	}
}

// TestPatternPredicate_IncomingExistenceReadsEachSourceOnce pins the walk's
// cost: it stops at the first qualifying source, and on a miss reads each
// distinct source once — not once per parallel relationship — plus the anchor
// itself for its self-loops.
func TestPatternPredicate_IncomingExistenceReadsEachSourceOnce(t *testing.T) {
	t.Parallel()
	const n = 64
	g := inDegreeGraph(t, n)
	for _, tc := range []struct {
		name  string
		pp    *ast.PathPattern
		key   string
		want  bool
		reads uint64
	}{
		{"hit stops at the first source", incomingHop("R", "Src"), "t", true, 1},
		{"parallel slot of another type qualifies", incomingHop("B", ""), "u", true, 1},
		{"miss reads each source once", incomingHop("C", ""), "u", false, n + 1},
		{"miss on label reads each source once", incomingHop("A", "Other"), "u", false, n + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found, reads := evalIncomingReads(t, g.ReadAt(nil), tc.pp, g, tc.key)
			if found != tc.want || reads != tc.reads {
				t.Errorf("verdict %v after %d entry reads, want %v after %d", found, reads, tc.want, tc.reads)
			}
		})
	}
}
