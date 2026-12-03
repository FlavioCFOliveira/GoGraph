package cypher

// hints_diff_test.go — a hint never changes a result multiset (rmp #2165, design
// §4.2): every hinted query is run against its unhinted text over randomised
// graphs, with every kind of index the hints can force, relationships that
// repeat and loop (relationship uniqueness across a NodeHashJoin), missing,
// float and string values under an integer key, and parameters drawn per run.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// hintDiffQuery is a hinted query; its unhinted twin is the same text with the
// USING clause removed. fulfil marks the ones every graph can honour.
type hintDiffQuery struct {
	q      string
	params map[string]expr.Value
	fulfil bool
}

// stripHints removes every USING clause from q.
func stripHints(q string) string {
	for {
		i := strings.Index(q, " USING ")
		if i < 0 {
			return q
		}
		j := i + len(" USING ")
		// The hint ends at the next WHERE, RETURN or USING.
		end := len(q)
		for _, kw := range []string{" WHERE ", " RETURN ", " USING ", " WITH "} {
			if k := strings.Index(q[j:], kw); k >= 0 && j+k < end {
				end = j + k
			}
		}
		q = q[:i] + q[end:]
	}
}

func hintDiffQueries(rng *rand.Rand) []hintDiffQuery {
	i := func(n int) expr.Value { return expr.IntegerValue(int64(rng.IntN(n))) }
	s := func() expr.Value { return expr.StringValue(fmt.Sprintf("s%d", rng.IntN(12))) }
	return []hintDiffQuery{
		{q: "MATCH (a:A) USING INDEX a:A(p) WHERE a.p >= $lo AND a.p < $hi RETURN a.k",
			params: map[string]expr.Value{"lo": i(20), "hi": i(40)}, fulfil: true},
		{q: "MATCH (a:A) USING INDEX SEEK a:A(s) WHERE a.s = $s RETURN a.k, a.p", params: map[string]expr.Value{"s": s()}, fulfil: true},
		{q: "MATCH (a:A) USING INDEX a:A(s) WHERE a.s = $x OR a.s = $y RETURN a.k", params: map[string]expr.Value{"x": s(), "y": s()}, fulfil: true},
		{q: "MATCH (a:A)-[r:R]->(b:B) USING INDEX b:B(p) WHERE b.p = $v AND a.p > $x RETURN a.k, b.k, r.w",
			params: map[string]expr.Value{"v": i(10), "x": i(20)}, fulfil: true},
		{q: "MATCH (a:A)-[r:R]->(b:B) USING INDEX a:A(p) WHERE a.p < $x AND b.p > $y RETURN a.k, b.k",
			params: map[string]expr.Value{"x": i(30), "y": i(5)}, fulfil: true},
		{q: "MATCH (a:A {s: $s})-[:R]->(b) USING SCAN a:A RETURN a.k, b.k", params: map[string]expr.Value{"s": s()}, fulfil: true},
		{q: "MATCH (a)-[r:R]->(b) USING INDEX r:R(w) WHERE r.w >= $lo AND r.w < $hi RETURN a.k, b.k, r.w",
			params: map[string]expr.Value{"lo": i(5), "hi": i(10)}, fulfil: true},
		{q: "MATCH (a)-[r:R]->(b:B) USING SCAN r:R WHERE b.p > $x RETURN a.k, b.k", params: map[string]expr.Value{"x": i(5)}, fulfil: true},
		{q: "MATCH (a:A)-[r:R]->(v:B)-[s:S]->(c:C) USING JOIN ON v WHERE c.q < $x RETURN a.k, v.k, c.k",
			params: map[string]expr.Value{"x": i(40)}, fulfil: true},
		// Relationship uniqueness across the join: R repeats and loops on A.
		{q: "MATCH (a:A)-[r1:R]->(v:A)-[r2:R]->(c) USING JOIN ON v RETURN a.k, v.k, c.k, r1.w, r2.w", fulfil: true},
		{q: "MATCH (a)-[r1]->(v)-[r2]->(c)-[r3]->(d) USING JOIN ON v RETURN a.k, d.k, r1.w, r3.w", fulfil: true},
		{q: "MATCH (a:A) USING INDEX a:A(q) WHERE a.q > $x RETURN sum(a.q), min(a.q), count(a.q)",
			params: map[string]expr.Value{"x": i(40)}, fulfil: true},
		{q: "MATCH (a:A) USING SCAN a:A RETURN sum(a.q), max(a.q)", fulfil: true},
		{q: "MATCH (a:A) USING INDEX a:A(q) WHERE a.q >= $lo AND a.q <= $hi RETURN a.k",
			params: map[string]expr.Value{"lo": i(50), "hi": i(80)}, fulfil: true},
		// Hints that may stay unfulfilled must still not change a row.
		{q: "MATCH (a:A) USING INDEX a:A(p) WHERE a.p IS NOT NULL RETURN a.k"},
		{q: "MATCH (a:A)-[:R]->(b:B)-[:S]->(c) USING JOIN ON b USING INDEX a:A(p) WHERE a.p > $x RETURN a.k, c.k",
			params: map[string]expr.Value{"x": i(30)}},
		{q: "MATCH (a:A) OPTIONAL MATCH (a)-[:R]->(b:B) USING INDEX b:B(p) WHERE b.p = $v RETURN a.k, b.k",
			params: map[string]expr.Value{"v": i(10)}},
	}
}

// hintDiffGraph builds a random graph through Cypher, so relationships carry
// the handles a relationship index needs, and every index the hints use.
func hintDiffGraph(t *testing.T, rng *rand.Rand) *Engine {
	t.Helper()
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
	const n = 90
	labels := []string{"A", "B", "C"}
	for k := 0; k < n; k++ {
		props := []string{fmt.Sprintf("k: %d", k)}
		if rng.IntN(8) != 0 {
			props = append(props, fmt.Sprintf("p: %d", rng.IntN(40)))
		}
		switch rng.IntN(10) {
		case 0:
			props = append(props, "s: 1.5")
		case 1:
		default:
			props = append(props, fmt.Sprintf("s: 's%d'", rng.IntN(12)))
		}
		switch rng.IntN(12) {
		case 0:
			props = append(props, "q: 2.5")
		case 1:
		default:
			props = append(props, fmt.Sprintf("q: %d", rng.IntN(100)-10))
		}
		props = append(props, fmt.Sprintf("q2: %d", rng.IntN(5)))
		riMust(t, eng, fmt.Sprintf("CREATE (:%s {%s})", labels[rng.IntN(3)], strings.Join(props, ", ")))
	}
	for e := 0; e < 3*n; e++ {
		a, b := rng.IntN(n), rng.IntN(n)
		if rng.IntN(15) == 0 {
			b = a // self loop
		}
		typ := "R"
		if rng.IntN(3) == 0 {
			typ = "S"
		}
		riMust(t, eng, fmt.Sprintf("MATCH (x {k: %d}), (y {k: %d}) CREATE (x)-[:%s {w: %d}]->(y)", a, b, typ, rng.IntN(12)))
	}
	for _, ddl := range []string{
		"CREATE INDEX FOR (n:A) ON (n.p) OPTIONS {indexType: 'btree'}",
		"CREATE INDEX FOR (n:B) ON (n.p) OPTIONS {indexType: 'btree'}",
		"CREATE INDEX FOR (n:A) ON (n.s)",
		"CREATE INDEX FOR (n:A) ON (n.q) OPTIONS {indexType: 'bsi'}",
		"CREATE INDEX FOR ()-[r:R]-() ON (r.w) OPTIONS {indexType: 'btree'}",
		"CREATE LOOKUP INDEX FOR ()-[r]-() ON EACH type(r)",
	} {
		riMust(t, eng, ddl)
	}
	return eng
}

func hintDiffRun(t *testing.T, eng *Engine, q string, params map[string]expr.Value) ([]string, []Notification) {
	t.Helper()
	r, err := eng.Run(context.Background(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = r.Close() }()
	var rows []string
	for r.Next() {
		var b strings.Builder
		for i := range r.Columns() {
			fmt.Fprintf(&b, "%v|", r.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	sort.Strings(rows)
	return rows, r.Notifications()
}

// TestHints_NeverChangeTheResult is the differential of AC "a hint can never
// change a result multiset".
func TestHints_NeverChangeTheResult(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 6; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 2165)) //nolint:gosec // G404: a seeded, reproducible test workload
			eng := hintDiffGraph(t, rng)
			before := nodeHashJoinBuildCount.Load()
			for round := 0; round < 3; round++ {
				for _, hq := range hintDiffQueries(rng) {
					got, notes := hintDiffRun(t, eng, hq.q, hq.params)
					want, _ := hintDiffRun(t, eng, stripHints(hq.q), hq.params)
					if !slices.Equal(got, want) {
						t.Fatalf("%s %v:\nhinted   %v\nunhinted %v", hq.q, hq.params, got, want)
					}
					if hq.fulfil && len(notes) != 0 {
						t.Fatalf("%s: a fulfillable hint was not honoured: %v", hq.q, notes)
					}
				}
			}
			if nodeHashJoinBuildCount.Load() == before {
				t.Fatal("no NodeHashJoin was built")
			}
		})
	}
}

// TestHints_StripHints pins the helper the differential relies on.
func TestHints_StripHints(t *testing.T) {
	t.Parallel()
	got := stripHints("MATCH (a)-->(b) USING JOIN ON b USING INDEX a:A(p) WHERE a.p > 1 RETURN a")
	if got != "MATCH (a)-->(b) WHERE a.p > 1 RETURN a" {
		t.Fatalf("stripHints = %q", got)
	}
}
