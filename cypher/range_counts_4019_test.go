package cypher

// The planner merges the bounds of one property before it counts, counts index entries and not
// nodes, and joins a key of any kind through the index (rmp #4019). None of it changes an answer.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// rows4019 returns the rows of q in their order.
func rows4019(t *testing.T, eng *Engine, q string, params map[string]any) []string {
	t.Helper()
	res, err := eng.RunAny(t.Context(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	var out []string
	for res.Next() {
		var row strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&row, "%v|", res.ValueAt(i))
		}
		out = append(out, row.String())
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// mixed4019 draws a value of a property as a literal: most are integers.
func mixed4019(r *rand.Rand) string {
	n := r.IntN(400)
	switch r.IntN(12) {
	case 0:
		return "null"
	case 1:
		return fmt.Sprintf("%d.5", n)
	case 2:
		return fmt.Sprintf("'%03d'", n)
	case 3:
		return fmt.Sprintf("%d.0", n)
	case 4:
		return fmt.Sprintf("[%d, %d]", n%3, n%2)
	case 5:
		return fmt.Sprintf("%d", 1<<53+n%4)
	}
	return fmt.Sprintf("%d", n)
}

func engines4019(t *testing.T, r *rand.Rand) (indexed, scans *Engine) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	indexed = NewEngine(g)
	scans = NewEngineWithOptions(g, EngineOptions{DisableRangeIndexSeek: true, DisableBitmapIntersection: true,
		DisableHashJoin: true})
	t.Cleanup(func() { _ = indexed.Close(); _ = scans.Close() })
	for _, p := range []string{"a", "b", "s"} {
		rows4019(t, indexed, "CREATE INDEX FOR (n:D) ON (n."+p+") OPTIONS {indexType: 'btree'}", nil)
	}
	for i := 0; i < 1200; i += 100 {
		var q strings.Builder
		q.WriteString("CREATE ")
		for j := i; j < i+100; j++ {
			fmt.Fprintf(&q, "(:D {i: %d, a: %s, b: %s, s: '%03d'}),", j, mixed4019(r), mixed4019(r), r.IntN(400))
		}
		q.WriteString("(:Other)")
		rows4019(t, indexed, q.String(), nil)
	}
	return indexed, scans
}

func TestRangesOfOneProperty_4019(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	if !InOwnProcess(t) { // it reads a counter of the process
		return
	}
	r := env.Rand()
	indexed, scans := engines4019(t, r)
	term := func() string {
		n := r.IntN(400)
		p := []string{"a", "b", "s"}[r.IntN(3)]
		v := fmt.Sprint(n)
		if p == "s" || r.IntN(8) == 0 {
			v = fmt.Sprintf("'%03d'", n)
		}
		op := []string{"<", "<=", ">", ">=", ">=", "<", "="}[r.IntN(7)]
		if r.IntN(3) == 0 {
			return v + " " + op + " n." + p
		}
		return "n." + p + " " + op + " " + v
	}
	near := func(p string) string { // a narrow range written as two comparisons
		n := r.IntN(380)
		if p == "s" {
			return fmt.Sprintf("n.s >= '%03d' AND n.s < '%03d'", n, n+20)
		}
		return fmt.Sprintf("n.%s > %d AND n.%s <= %d", p, n, p, n+20)
	}
	composed := indexIntersectBuildCount.Load()
	rows := 0
	for round := range 3 {
		for range 150 {
			var ts []string
			for range 1 + r.IntN(3) {
				ts = append(ts, term())
			}
			if r.IntN(2) == 0 {
				ts = append(ts, near("a"), near([]string{"b", "s"}[r.IntN(2)]))
			}
			r.Shuffle(len(ts), func(i, j int) { ts[i], ts[j] = ts[j], ts[i] })
			q := "MATCH (n:D) WHERE " + strings.Join(ts, " AND ") + " RETURN n.i ORDER BY n.i"
			got, want := rows4019(t, indexed, q, nil), rows4019(t, scans, q, nil)
			if rows += len(got); !slices.Equal(got, want) {
				t.Fatalf("round %d: %s\n got %v\nwant %v", round, q, got, want)
			}
		}
		// New versions of the indexed values, the old ones partly not purged yet.
		for range 40 {
			rows4019(t, indexed, fmt.Sprintf("MATCH (n:D {i: %d}) SET n.a = %s, n.b = %s", r.IntN(1200), mixed4019(r), mixed4019(r)), nil)
		}
	}
	if n := indexIntersectBuildCount.Load() - composed; n < 20 || rows < 100 {
		t.Errorf("%d intersections, %d rows: the test shows little", n, rows)
	}
}

// TestJoinKeysOfEveryKind_4019: the join by an index over a property of mixed kinds gives the
// rows of the nested loop, in its order, and an old version does not appear.
func TestJoinKeysOfEveryKind_4019(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	indexed, scans := engines4019(t, r)
	// Numbers for all but a few nodes: a batch whose sample of the index is smaller than the
	// label takes the join by the index.
	rows4019(t, indexed, "MATCH (n:D) WHERE n.i % 50 <> 0 SET n.a = n.i % 90", nil)
	rows4019(t, indexed, "MATCH (n:D) WHERE n.i % 50 = 0 SET n.a = [1, 'x', 1.5, [1, 2], true, date('2020-01-01'), duration('P1D'), 9007199254740993][n.i / 50 % 8]", nil)
	const q = "UNWIND [%s] AS k MATCH (n:D) WHERE n.a = k RETURN k, n.i"
	keys := []string{"1", "7", "7.0", "'x'", "1.5", "[1, 2]", "[1, 2.0]", "true", "date('2020-01-01')", "duration('P1D')", "9007199254740993",
		"9007199254740992", "null", "0.0/0.0", "[1, null]", "{x: 1}"}
	built, rows := indexNestedLoopBuildCount.Load(), 0
	for range 40 {
		ks := make([]string, 1+r.IntN(3))
		for i := range ks {
			ks[i] = keys[r.IntN(len(keys))]
		}
		s := fmt.Sprintf(q, strings.Join(ks, ", "))
		got, want := rows4019(t, indexed, s, nil), rows4019(t, scans, s, nil)
		if rows += len(got); !slices.Equal(got, want) {
			t.Fatalf("%s\n got %v\nwant %v", s, got, want)
		}
	}
	if n := indexNestedLoopBuildCount.Load() - built; n < 10 || rows < 100 {
		t.Errorf("%d joins by the index, %d rows: the test shows little", n, rows)
	}
}

// TestPlanCountsReadFewPages_4019: a narrow range written as two comparisons, and a batch of
// keys, read a number of pages that does not follow the size of the label. The planner used to read the node of each
// entry it counted, up to a tenth of the label and the whole index.
func TestPlanCountsReadFewPages_4019(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	rows4019(t, eng, "CREATE INDEX FOR (n:D) ON (n.a) OPTIONS {indexType: 'btree'}", nil)
	rows4019(t, eng, "UNWIND range(1, 6000) AS i CREATE (:D {a: i})", nil)
	pager := g.Backend().(*paged.Graph[string, float64]).Components().Pager
	ks := map[string]any{"ks": []any{int64(5), int64(50), int64(500), int64(5000)}}
	for _, c := range []struct {
		q    string
		rows int
		most uint64
	}{
		{"MATCH (n:D) WHERE n.a >= 3000 AND n.a < 3010 RETURN n.a", 10, 200},
		{"EXPLAIN MATCH (n:D) WHERE n.a > 3000 RETURN n.a", 0, 200}, // the plan is a scan, after the count
		{"UNWIND $ks AS k MATCH (n:D) WHERE n.a = k SET n.b = k RETURN n.a", 4, 200},
	} {
		fewest := ^uint64(0) // purge and the checkpointer read pages too
		for range 5 {
			before := pager.Stats()
			if got := rows4019(t, eng, c.q, ks); len(got) != c.rows {
				t.Fatalf("%s: %d rows", c.q, len(got))
			}
			after := pager.Stats()
			fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
		}
		t.Logf("%s: %d pages", c.q, fewest)
		if fewest > c.most {
			t.Errorf("%s: %d pages, want at most %d", c.q, fewest, c.most)
		}
	}
}
