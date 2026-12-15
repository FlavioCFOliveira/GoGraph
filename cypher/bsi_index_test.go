package cypher

// bsi_index_test.go — the bit-sliced index (rmp #3200): DDL and SHOW, the range
// seek and the NodeIndexAggregation leaf against the btree path and the scan on
// random data (negatives, absent values, mixed types, the int64 and 2^53
// edges), the result-identity fallbacks for SUM and AVG, the snapshot proof, and
// durability (rebuild on open, design D7) across WAL replay and checkpoint.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// bsiRun runs a read query and returns its rows as strings in result order, or
// the error it failed with.
func bsiRun(t *testing.T, eng *Engine, q string, params map[string]expr.Value) ([]string, error) {
	t.Helper()
	r, err := eng.Run(context.Background(), q, params)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	var out []string
	n := len(r.Columns())
	for r.Next() {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "%v|", r.ValueAt(i))
		}
		out = append(out, b.String())
	}
	return out, r.Err()
}

// bsiQuery is a read query of the differential and the access path it must
// take on the BSI engine: "agg" (NodeIndexAggregation), "range" (a BSI range
// seek), or "" (no requirement).
type bsiQuery struct {
	q      string
	params map[string]expr.Value
	path   string
}

func bsiQueries(rng *rand.Rand) []bsiQuery {
	a := rng.Int64N(4000) - 2000
	b := a + rng.Int64N(60)
	return []bsiQuery{
		{q: "MATCH (n:L) RETURN sum(n.p), avg(n.p), min(n.p), max(n.p), count(n.p)", path: "agg"},
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p >= %d AND n.p < %d RETURN sum(n.p) AS s, min(n.p), max(n.p), count(n.p), avg(n.p)", a, b), path: "agg"},
		{q: "MATCH (n:L) WHERE $lo < n.p AND n.p <= $hi RETURN count(n.p), sum(n.p)", params: map[string]expr.Value{"lo": expr.IntegerValue(a), "hi": expr.IntegerValue(b)}, path: "agg"},
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p = %d RETURN count(n.p), max(n.p)", a), path: "agg"},
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p > %d AND n.p < %d RETURN min(n.p)", b, a), path: "agg"}, // empty interval
		{q: "MATCH (n:L) RETURN count(n.p)", path: "agg"},
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p >= %d AND n.p <= %d RETURN n.k ORDER BY n.k", a, b), path: "range"},
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p > %d.5 AND n.p < %d.25 RETURN n.k ORDER BY n.k", a, b), path: "range"},
		{q: "MATCH (n:L) WHERE n.p >= $lo AND n.p <= $hi RETURN n.k ORDER BY n.k", params: map[string]expr.Value{"lo": expr.FloatValue(float64(a) - 0.5), "hi": expr.IntegerValue(b)}},
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p = %d RETURN n.k ORDER BY n.k", a)},
		// Shapes the aggregation must not take, answered by the ordinary pipeline.
		{q: fmt.Sprintf("MATCH (n:L) WHERE n.p > %d AND n.k > 3 RETURN sum(n.p)", a)},
		{q: "MATCH (n:L) RETURN n.k % 3 AS g, sum(n.p) ORDER BY g"},
		{q: "MATCH (n:L) RETURN count(DISTINCT n.p), sum(n.p)"},
	}
}

// bsiValue draws a property value: mostly integers (negatives and extremes
// included), sometimes a float, a string, or no value.
func bsiValue(rng *rand.Rand, extremes bool) string {
	switch r := rng.IntN(20); {
	case r == 0:
		return ""
	case r == 1:
		return fmt.Sprintf("%d.5", rng.IntN(100))
	case r == 2:
		return "'s'"
	case r == 3 && extremes:
		return fmt.Sprint([]int64{math.MaxInt64, math.MinInt64, 1 << 53, -(1 << 53), 1<<53 + 1}[rng.IntN(5)])
	default:
		return fmt.Sprint(rng.Int64N(4000) - 2000)
	}
}

// bsiApply runs a write on every engine.
func bsiApply(t *testing.T, q string, engs ...*Engine) {
	t.Helper()
	for _, e := range engs {
		riMust(t, e, q)
	}
}

// bsiWorkload writes the same random batch to every engine: creates, value
// changes, removals, label changes and deletes.
func bsiWorkload(t *testing.T, rng *rand.Rand, n int, extremes bool, engs ...*Engine) {
	t.Helper()
	for i := 0; i < n; i++ {
		k := rng.IntN(400)
		switch op := rng.IntN(10); {
		case op < 5:
			v := bsiValue(rng, extremes)
			if v == "" {
				bsiApply(t, fmt.Sprintf("MERGE (n:L {k: %d}) REMOVE n.p", k), engs...)
			} else {
				bsiApply(t, fmt.Sprintf("MERGE (n:L {k: %d}) SET n.p = %s", k, v), engs...)
			}
		case op == 5:
			bsiApply(t, fmt.Sprintf("MATCH (n {k: %d}) REMOVE n:L", k), engs...)
		case op == 6:
			bsiApply(t, fmt.Sprintf("MATCH (n {k: %d}) SET n:L", k), engs...)
		case op == 7:
			bsiApply(t, fmt.Sprintf("MATCH (n {k: %d}) DETACH DELETE n", k), engs...)
		default:
			bsiApply(t, fmt.Sprintf("CREATE (:M {k: %d, p: %d})", k, rng.Int64N(100)), engs...)
		}
	}
}

// bsiPlanHas reports whether the physical plan of q names op.
func bsiPlanHas(t *testing.T, eng *Engine, q string, params map[string]expr.Value, op string) bool {
	t.Helper()
	plan, err := eng.Explain(q, params)
	if err != nil {
		t.Fatalf("Explain(%q): %v", q, err)
	}
	return strings.Contains(plan, op)
}

// bsiSameOutcome runs q on every engine and requires identical rows, or
// identical error text.
func bsiSameOutcome(t *testing.T, tag string, q bsiQuery, ref *Engine, others ...*Engine) {
	t.Helper()
	want, werr := bsiRun(t, ref, q.q, q.params)
	for i, e := range others {
		got, gerr := bsiRun(t, e, q.q, q.params)
		if (werr == nil) != (gerr == nil) || (werr != nil && werr.Error() != gerr.Error()) {
			t.Fatalf("%s engine %d %s: error %v, want %v", tag, i, q.q, gerr, werr)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s engine %d %s:\ngot  %v\nwant %v", tag, i, q.q, got, want)
		}
	}
}

// TestBSIIndex_DifferentialAgainstBTreeAndScan runs every routed query on three
// engines holding the same data — one with a BSI index, one with a btree index,
// one with none — across rounds of random writes, one of which crosses a delta
// fold.
func TestBSIIndex_DifferentialAgainstBTreeAndScan(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			extremes := seed == 3
			rng := rand.New(rand.NewPCG(seed, 3200)) //nolint:gosec // G404: a seeded, reproducible test workload
			idxEng := NewEngine(lpgtest.StringFloat64(t))
			btEng := NewEngine(lpgtest.StringFloat64(t))
			scanEng := NewEngine(lpgtest.StringFloat64(t))
			all := []*Engine{idxEng, btEng, scanEng}
			bsiApply(t, "UNWIND range(0, 399) AS i CREATE (:L {k: i, p: (i * 37) % 4001 - 2000})", all...)
			bsiWorkload(t, rng, 60, extremes, all...) // pre-existing data: the backfill
			riMust(t, idxEng, "CREATE INDEX lp FOR (n:L) ON (n.p) OPTIONS {indexType: 'bsi'}")
			riMust(t, btEng, "CREATE INDEX lp FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}")
			for round := 0; round < 4; round++ {
				switch round {
				case 1:
					bsiWorkload(t, rng, 80, extremes, all...)
				case 2:
					// One statement touching more nodes than the delta holds.
					bsiApply(t, fmt.Sprintf("UNWIND range(1000, %d) AS i CREATE (:L {k: i, p: i %% 97 - 48})", 1000+bsi.MaxDelta), all...)
				case 3:
					bsiWorkload(t, rng, 80, extremes, all...)
					bsiApply(t, "MATCH (n:L) WHERE n.k >= 1000 AND n.k % 2 = 0 SET n.p = n.p * 3", all...)
				}
				for _, q := range bsiQueries(rng) {
					bsiSameOutcome(t, fmt.Sprintf("round %d", round), q, scanEng, idxEng, btEng)
					switch q.path {
					case "agg":
						if !bsiPlanHas(t, idxEng, q.q, q.params, "NodeIndexAggregation") {
							t.Fatalf("%s: NodeIndexAggregation was not planned", q.q)
						}
					case "range":
						// The seek fires only on a selective range; when it does on the
						// btree engine it must fire on this one too (on the paged engine
						// both definitions are served by the one paged property index).
						if bsiPlanHas(t, btEng, q.q, q.params, "NodeByIndexRangeScan") &&
							!bsiPlanHas(t, idxEng, q.q, q.params, "NodeByIndexRangeScan") {
							t.Fatalf("%s: the range was not served by an index range seek", q.q)
						}
					}
				}
				if bsiPlanHas(t, idxEng, "MATCH (n:L) RETURN n.k % 3 AS g, sum(n.p)", nil, "NodeIndexAggregation") {
					t.Fatal("a grouped aggregation was served by the index")
				}
			}
		})
	}
}

// TestBSIIndex_IdentityFallbacks pins the result-identity conditions of design
// §5.2: when SUM could overflow or AVG round, the leaf falls back and the
// answer, value or error, is the row path's.
func TestBSIIndex_IdentityFallbacks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, data string
		q          string
		served     bool
	}{
		{"sum overflow", "[9223372036854775807, 1, -5]", "MATCH (n:L) RETURN sum(n.p)", false},
		{"sum at the edge", "[9223372036854775807, -1]", "MATCH (n:L) RETURN sum(n.p)", true},
		{"sum negative edge", "[-9223372036854775808, 3]", "MATCH (n:L) RETURN sum(n.p)", true},
		{"partial overflow cancelled", "[9223372036854775807, 9223372036854775807, -9223372036854775808, -9223372036854775808]", "MATCH (n:L) RETURN sum(n.p)", false},
		{"avg beyond 2^53", "[9007199254740993, 1, 3]", "MATCH (n:L) RETURN avg(n.p)", false},
		{"avg at 2^53", "[9007199254740992, -9007199254740992]", "MATCH (n:L) RETURN avg(n.p)", true},
		{"avg past 2^53 in some order", "[9007199254740992, -9007199254740992, 7]", "MATCH (n:L) RETURN avg(n.p)", false},
		{"float under the key", "[1, 2.5, 3]", "MATCH (n:L) RETURN sum(n.p), min(n.p)", false},
		{"count with a float", "[1, 2.5, 3]", "MATCH (n:L) RETURN count(n.p)", true},
		{"range with a float", "[1, 2.5, 3]", "MATCH (n:L) WHERE n.p > 1 RETURN count(n.p)", false},
		{"empty", "[]", "MATCH (n:L) RETURN sum(n.p), avg(n.p), min(n.p), max(n.p), count(n.p)", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			idxEng := NewEngine(lpgtest.StringFloat64(t))
			scanEng := NewEngine(lpgtest.StringFloat64(t))
			load := "UNWIND " + tc.data + " AS v CREATE (:L {p: v})"
			bsiApply(t, load, idxEng, scanEng)
			riMust(t, idxEng, "CREATE INDEX FOR (n:L) ON (n.p) OPTIONS {indexType: 'bsi'}")
			bsiSameOutcome(t, tc.name, bsiQuery{q: tc.q}, scanEng, idxEng)
			if !bsiPlanHas(t, idxEng, tc.q, nil, "NodeIndexAggregation") {
				t.Fatalf("NodeIndexAggregation was not planned for %s", tc.q)
			}
			if served := bsiServed(t, idxEng, tc.q); served != tc.served {
				t.Fatalf("served from the index = %v, want %v", served, tc.served)
			}
		})
	}
}

// bsiServed reports whether the paged engine's BSI source
// ([pagedBSIAggSource], the one the planner builds) answers q's aggregation
// itself (true) or declines to the fallback (false), read at the present.
func bsiServed(t *testing.T, eng *Engine, q string) bool {
	t.Helper()
	entry, autoParams, err := eng.parseAndAnalyse(q)
	mustNoErr(t, err)
	params := mergeAutoParams(nil, autoParams)
	var agg *ir.EagerAggregation
	var find func(p ir.LogicalPlan)
	find = func(p ir.LogicalPlan) {
		if a, ok := p.(*ir.EagerAggregation); ok && agg == nil {
			agg = a
		}
		for _, c := range p.Children() {
			find(c)
		}
	}
	find(entry.plan)
	if agg == nil {
		t.Fatalf("%s: no aggregation in the plan", q)
	}
	shape, ok := matchBSIAggregation(agg, eng.idxMgr, params, nil)
	if !ok {
		t.Fatalf("%s: the shape is not admitted", q)
	}
	cols := make([]int, len(shape.outs))
	for i := range cols {
		cols[i] = i
	}
	ps := pagedOf(portAView(t, eng.g))
	if ps == nil {
		t.Fatal("the engine's view carries no paged read view")
	}
	src := &pagedBSIAggSource{shape: shape, idx: exec.NewPagedNodeIndex(ps, shape.label, shape.prop, nil), cols: cols, width: len(cols)}
	_, served, err := src.Aggregate(context.Background())
	mustNoErr(t, err)
	return served
}

// TestBSIIndex_SumOverflowErrorIsTheRowPaths checks the overflow case returns
// the row path's ArithmeticOverflow error, not a wrapped or silent value.
func TestBSIIndex_SumOverflowErrorIsTheRowPaths(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "UNWIND [9223372036854775807, 1] AS v CREATE (:L {p: v})")
	riMust(t, eng, "CREATE INDEX FOR (n:L) ON (n.p) OPTIONS {indexType: 'bsi'}")
	_, err := bsiRun(t, eng, "MATCH (n:L) RETURN sum(n.p)", nil)
	var ee *expr.EvalError
	if !errors.As(err, &ee) || !strings.Contains(ee.Msg, "ArithmeticOverflow") {
		t.Fatalf("err = %v, want the row path's ArithmeticOverflow", err)
	}
}

// TestBSIIndex_DDLAndShow covers CREATE, the auto-name, SHOW, the node-only
// rule, IF NOT EXISTS and DROP.
func TestBSIIndex_DDLAndShow(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "CREATE INDEX FOR (n:Person) ON (n.age) OPTIONS {indexType: 'bsi'}")
	riMust(t, eng, "CREATE INDEX IF NOT EXISTS FOR (n:Person) ON (n.age) OPTIONS {indexType: 'bsi'}")
	rows := riRows(t, eng, "SHOW INDEXES YIELD name, type, entityType, labelsOrTypes, properties")
	if !slices.Equal(rows, []string{`"person_age_bsi"|"bsi"|"NODE"|["Person"]|["age"]|`}) {
		t.Fatalf("SHOW: %v", rows)
	}
	if err := riRun(t, eng, "CREATE INDEX FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'bsi'}"); err == nil {
		t.Fatal("a relationship BSI index was accepted")
	}
	if err := riRun(t, eng, "CREATE INDEX FOR (n:P) ON (n.a) OPTIONS {indexType: 'bitmap'}"); err == nil {
		t.Fatal("an unknown indexType was accepted")
	}
	riMust(t, eng, "DROP INDEX person_age_bsi")
	if rows := riRows(t, eng, "SHOW INDEXES YIELD name"); len(rows) != 0 {
		t.Fatalf("after DROP: %v", rows)
	}
}

// TestBSIIndex_DurableRebuiltOnOpen: the definition survives a close and a
// reopen of the durable store, and the reopened index equals the graph and
// serves the aggregate. (The old engine's explicit-checkpoint arm was deleted
// with its checkpointer, D645.)
func TestBSIIndex_DurableRebuiltOnOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	o, err := store.Open(dir, straddleOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngineWithOpened(o)
	riMust(t, eng, "UNWIND range(-50, 149) AS i CREATE (:L {p: i * 7})")
	riMust(t, eng, "CREATE INDEX lp FOR (n:L) ON (n.p) OPTIONS {indexType: 'bsi'}")
	riMust(t, eng, "MATCH (n:L) WHERE n.p > 600 SET n.p = -n.p")
	const q = "MATCH (n:L) WHERE n.p >= -500 AND n.p <= 300 RETURN sum(n.p), min(n.p), max(n.p), count(n.p)"
	want := riRows(t, eng, q)
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o2, err := store.Open(dir, straddleOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := o2.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	eng2 := NewEngineWithOpened(o2)
	if got := riRows(t, eng2, q); !slices.Equal(got, want) {
		t.Fatalf("after reopen %v, want %v", got, want)
	}
	if !bsiPlanHas(t, eng2, q, nil, "NodeIndexAggregation") {
		t.Fatal("the recovered index is not used")
	}
	if rows := riRows(t, eng2, "SHOW INDEXES YIELD name, type"); !slices.Equal(rows, []string{`"lp"|"bsi"|`}) {
		t.Fatalf("SHOW after reopen: %v", rows)
	}
	// The recovered index is maintained.
	riMust(t, eng2, "CREATE (:L {p: 299})")
	scan := NewEngineWithOptions(eng2.g, EngineOptions{DisableRangeIndexSeek: true})
	if got, want := riRows(t, eng2, q), riRows(t, scan, q); !slices.Equal(got, want) {
		t.Fatalf("after a write: %v, want %v", got, want)
	}
	riMust(t, eng2, "DROP INDEX lp")
}

// TestBSIIndex_ReaderSnapshotFallsBack: a reader holding a snapshot while a
// peer commits a change to the indexed values gets its snapshot's aggregate:
// the proof fails and the leaf runs its fallback.
func TestBSIIndex_ReaderSnapshotFallsBack(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "UNWIND range(1, 100) AS i CREATE (:L {p: i})")
	riMust(t, eng, "CREATE INDEX FOR (n:L) ON (n.p) OPTIONS {indexType: 'bsi'}")
	ctx := context.Background()
	tx, err := eng.BeginReadTx(ctx)
	mustNoErr(t, err)
	defer func() { _ = tx.Rollback() }()
	riMust(t, eng, "MATCH (n:L) WHERE n.p <= 10 SET n.p = 1000")
	res, err := tx.ExecAny("MATCH (n:L) RETURN sum(n.p) AS c", nil)
	mustNoErr(t, err)
	got := snapReadCountOf(res)
	mustNoErr(t, res.Err())
	_ = res.Close()
	if got != 5050 {
		t.Fatalf("sum at the reader's snapshot = %d, want 5050", got)
	}
	if after := snapReadCount(t, eng, "MATCH (n:L) RETURN sum(n.p) AS c", nil); after != 5050-55+10000 {
		t.Fatalf("sum after the commit = %d", after)
	}
}

// TestBSIIndex_BTreeServesRangesWhenBothExist: with a BSI alone, and with a
// btree and a BSI on the same property, the range is served by an index range
// seek and the aggregate by the index aggregation. On the paged engine both
// definitions are served by the one paged property index on (label, property)
// (NOTE 4712), so the old "(bsi)" versus btree distinction of the seek no
// longer exists and is not asserted.
func TestBSIIndex_BTreeServesRangesWhenBothExist(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "UNWIND range(0, 999) AS i CREATE (:L {p: i})")
	const rq = "MATCH (n:L) WHERE n.p >= 10 AND n.p < 20 RETURN n.p"
	const aq = "MATCH (n:L) RETURN sum(n.p)"
	riMust(t, eng, "CREATE INDEX lp_bsi FOR (n:L) ON (n.p) OPTIONS {indexType: 'bsi'}")
	if !bsiPlanHas(t, eng, rq, nil, "NodeByIndexRangeScan") {
		t.Fatal("with only a BSI the range is not served by an index range seek")
	}
	riMust(t, eng, "CREATE INDEX lp_bt FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}")
	plan, err := eng.Explain(rq, nil)
	mustNoErr(t, err)
	if !strings.Contains(plan, "NodeByIndexRangeScan") {
		t.Fatalf("with both indexes the range is not served by an index range seek:\n%s", plan)
	}
	if !bsiPlanHas(t, eng, aq, nil, "NodeIndexAggregation") {
		t.Fatal("with both indexes the aggregate does not read the BSI")
	}
	if rows := riRows(t, eng, rq); len(rows) != 10 {
		t.Fatalf("range rows %v", rows)
	}
}
