package cypher_test

// write_conformance_3207_3214_test.go — regression tests for the write and
// projection defects of the #3040 differential run:
//
//   - rmp #3207: a UNION with a writing branch overflowed the goroutine stack;
//     it now runs its branches left to right, atomically.
//   - rmp #3208: SET / REMOVE on a non-variable target looked the target's
//     source text up as a variable, and DELETE of a non-variable target leaked
//     that text into `RETURN *` as a column.
//   - rmp #3209: MERGE refused a cyclic pattern.
//   - rmp #3212: `RETURN *` exposed synthetic variables and dropped a named path.
//   - rmp #3214: SET on an integer bound through CALL { } (or UNWIND) wrote to
//     the node whose NodeID equals the integer.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestWritingUnion_3207 pins the semantics the user decided for an updating
// clause in a UNION branch (the openCypher grammar admits it; the
// specification and the TCK leave the interleaving open): the branches run
// left to right, a later branch reads every earlier branch's writes, and the
// statement is atomic.
func TestWritingUnion_3207(t *testing.T) {
	t.Parallel()
	nodes := func(t *testing.T, eng *cypher.Engine) expr.Value {
		return singleValue3040(t, eng, "MATCH (n) RETURN count(n) AS c", "c")
	}
	for _, kw := range []string{"UNION ALL", "UNION"} {
		t.Run(kw, func(t *testing.T) {
			t.Parallel()
			cases := []struct {
				q        string
				rows     int
				nodesNow int64
			}{
				// The #3040 reproduction, and writes in the first, the second and both branches.
				{"RETURN 1 AS a " + kw + " CREATE (n) RETURN 1 AS a", 2, 1},
				{"CREATE (n) RETURN 1 AS a " + kw + " RETURN 2 AS a", 2, 1},
				{"CREATE (n) RETURN 1 AS a " + kw + " CREATE (m) RETURN 2 AS a", 2, 2},
				// A later read branch sees the earlier branch's write.
				{"CREATE (:W {v: 7}) RETURN 0 AS a " + kw + " MATCH (w:W) RETURN w.v AS a", 2, 1},
				{"CREATE (:W) RETURN 0 AS a " + kw + " MATCH (w:W) RETURN count(w) AS a", 2, 1},
			}
			for _, tc := range cases {
				eng := newEngine3040(t)
				_, rows := mustRun3040(t, eng, tc.q)
				want := tc.rows
				if kw == "UNION" && rows != nil && tc.q == "RETURN 1 AS a UNION CREATE (n) RETURN 1 AS a" {
					want = 1 // both branches yield the row 1; UNION de-duplicates
				}
				if len(rows) != want {
					t.Errorf("%s: %d rows %v, want %d", tc.q, len(rows), rows, want)
				}
				if got := nodes(t, eng); !sameValue3040(got, expr.IntegerValue(tc.nodesNow)) {
					t.Errorf("%s: %v nodes, want %d", tc.q, got, tc.nodesNow)
				}
			}
			// The later read branch reads the value the first branch wrote.
			eng := newEngine3040(t)
			_, rows := mustRun3040(t, eng, "CREATE (:W {v: 7}) RETURN 0 AS a "+kw+" MATCH (w:W) RETURN w.v AS a")
			seen := false
			for _, r := range rows {
				if sameValue3040(r["a"], expr.IntegerValue(7)) {
					seen = true
				}
			}
			if !seen {
				t.Errorf("%s: the read branch did not see the write: %v", kw, rows)
			}
			// An error in a later branch rolls the earlier branch's write back.
			for _, q := range []string{
				"CREATE (:R) RETURN 1 AS a " + kw + " UNWIND [1, 0] AS d RETURN 1 / d AS a",
				"RETURN 1 AS a " + kw + " CREATE (:R) WITH 1 AS one RETURN 1 / 0 AS a",
			} {
				eng := newEngine3040(t)
				if _, _, err := run3040(t, eng, q); err == nil {
					t.Errorf("%s: no error, want division by zero", q)
				}
				if got := nodes(t, eng); !sameValue3040(got, expr.IntegerValue(0)) {
					t.Errorf("%s: %v nodes after the failed statement, want 0", q, got)
				}
			}
			// The read-only entry point still refuses a writing statement.
			eng = newEngine3040(t)
			q := "RETURN 1 AS a " + kw + " CREATE (n) RETURN 1 AS a"
			if res, err := eng.Run(context.Background(), q, nil); err == nil {
				for res.Next() {
				}
				err = res.Err()
				_ = res.Close() // the error under test is err
				if err == nil {
					t.Errorf("Run(%q) accepted a writing UNION", q)
				}
			}
			if got := nodes(t, eng); !sameValue3040(got, expr.IntegerValue(0)) {
				t.Errorf("Run(%q) wrote %v nodes, want 0", q, got)
			}
		})
	}
}

func TestWriteTargetsNullAndExpressions_3208(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	// The two reproductions of the report.
	cols, rows := mustRun3040(t, eng, "SET null.p = 1 RETURN 1 AS a")
	if !equalCols3040(cols, []string{"a"}) || len(rows) != 1 || !sameValue3040(rows[0]["a"], expr.IntegerValue(1)) {
		t.Errorf("SET null.p = 1 RETURN 1 AS a: %q %v, want [a] [1]", cols, rows)
	}
	for _, q := range []string{
		"WITH 1 AS x DETACH DELETE null RETURN *",
		"WITH 1 AS x DELETE null RETURN *",
	} {
		cols, rows = mustRun3040(t, eng, q)
		if !equalCols3040(cols, []string{"x"}) || len(rows) != 1 {
			t.Errorf("%s: columns %q rows %v, want [x] and one row", q, cols, rows)
		}
	}
	// Null targets are no-ops for SET and REMOVE of a property.
	for _, q := range []string{
		"REMOVE null.p RETURN 1 AS a",
		"WITH null AS x SET x.p = 1 RETURN 1 AS a",
		"WITH null AS x SET x:L RETURN 1 AS a",
		"WITH null AS x REMOVE x.p RETURN 1 AS a",
		"WITH null AS x REMOVE x:L RETURN 1 AS a",
		"WITH {k: null} AS m SET m.k.p = 1 RETURN 1 AS a",
		"DETACH DELETE null RETURN 1 AS a",
		"DELETE null RETURN 1 AS a",
	} {
		if got := singleValue3040(t, eng, q, "a"); !sameValue3040(got, expr.IntegerValue(1)) {
			t.Errorf("%s = %v, want 1", q, got)
		}
	}
	// `null` before a label is a variable name (openCypher 677cbafa reserves no
	// word, and <set labels item> takes a binding variable), so it is undefined.
	for _, q := range []string{"SET null:L RETURN 1 AS a", "REMOVE null:L RETURN 1 AS a"} {
		if _, _, err := run3040(t, eng, q); err == nil || !strings.Contains(err.Error(), "undefined variable") {
			t.Errorf("%s: error %v, want an undefined variable", q, err)
		}
	}
	// Non-variable targets write to the entity they evaluate to.
	mustRun3040(t, eng, "CREATE (:T {id: 1}), (:T {id: 2}), (:T {id: 3})")
	for _, q := range []string{
		"MATCH (n:T {id: 1}) SET (CASE WHEN true THEN n END).p = 5",
		"MATCH (n:T {id: 2}) WITH {k: n} AS m SET m.k.p = 5",
		"MATCH (n:T {id: 3}) SET head([n]).p = 5",
	} {
		mustRun3040(t, eng, q)
	}
	if got := singleValue3040(t, eng, "MATCH (n:T) WHERE n.p = 5 RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(3)) {
		t.Errorf("non-variable SET targets: %v nodes written, want 3", got)
	}
	for _, q := range []string{
		"MATCH (n:T {id: 1}) REMOVE (CASE WHEN true THEN n END).p",
		"MATCH (n:T {id: 2}) WITH {k: n} AS m REMOVE m.k.p",
		"MATCH (n:T {id: 3}) REMOVE head([n]).p",
	} {
		mustRun3040(t, eng, q)
	}
	if got := singleValue3040(t, eng, "MATCH (n:T) WHERE n.p IS NOT NULL RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(0)) {
		t.Errorf("non-variable REMOVE targets: %v nodes still carry p, want 0", got)
	}
	// A non-entity, non-null target is a runtime InvalidArgumentType.
	if _, _, err := run3040(t, eng, "WITH {k: 1} AS m SET m.k.p = 1"); err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
		t.Errorf("SET on an integer receiver: error %v, want InvalidArgumentType", err)
	}
	// No synthetic or expression name reaches RETURN *.
	cols, _ = mustRun3040(t, eng, "MATCH (n:T {id: 1}) SET (CASE WHEN true THEN n END).q = 1 RETURN *")
	if !equalCols3040(cols, []string{"n"}) {
		t.Errorf("RETURN * after an expression SET target: columns %q, want [n]", cols)
	}
}

func TestCyclicMerge_3209(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	const q = "MERGE (a:X)-[:R]->(b:Y)-[:R]->(a) RETURN count(*) AS c"
	for run := 1; run <= 2; run++ {
		if got := singleValue3040(t, eng, q, "c"); !sameValue3040(got, expr.IntegerValue(1)) {
			t.Fatalf("run %d: %s = %v, want 1", run, q, got)
		}
		if got := graphSignature3209(t, eng); got != "nodes=2 X=1 Y=1 R=2 cycles=1" {
			t.Fatalf("run %d: graph %s, want nodes=2 X=1 Y=1 R=2 cycles=1", run, got)
		}
	}
	// A self-loop: the repeated position is the same node.
	eng = newEngine3040(t)
	for run := 1; run <= 2; run++ {
		if got := singleValue3040(t, eng, "MERGE (a:S)-[:L]->(a) RETURN count(*) AS c", "c"); !sameValue3040(got, expr.IntegerValue(1)) {
			t.Fatalf("self-loop run %d: count %v, want 1", run, got)
		}
	}
	if got := singleValue3040(t, eng, "MATCH (a:S)-[:L]->(a) RETURN count(*) AS c", "c"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("self-loop: %v loops, want 1", got)
	}
	if got := singleValue3040(t, eng, "MATCH (n) RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("self-loop: %v nodes, want 1", got)
	}
}

// TestCyclicMergeDifferential_3209 checks, over randomised graphs, that the
// cyclic MERGE leaves the same graph and returns the same row count as its
// MATCH-or-CREATE formulation.
func TestCyclicMergeDifferential_3209(t *testing.T) {
	t.Parallel()
	const pattern = "(a:X)-[:R]->(b:Y)-[:R]->(a)"
	for seed := uint64(1); seed <= 24; seed++ {
		r := rand.New(rand.NewPCG(seed, 3209)) //nolint:gosec // G404: a seeded, reproducible test-graph generator, not a security use
		setup := randomGraph3209(r)
		part := cypher.NewScope(t)
		merged, alt := newEngine3040(part), newEngine3040(part)
		for _, e := range []*cypher.Engine{merged, alt} {
			if setup != "" {
				mustRun3040(t, e, setup)
			}
		}
		_, mRows := mustRun3040(t, merged, "MERGE "+pattern+" RETURN a, b")
		matchQ := "MATCH " + pattern + " RETURN a, b"
		_, aRows := mustRun3040(t, alt, matchQ)
		if len(aRows) == 0 {
			mustRun3040(t, alt, "CREATE "+pattern)
			_, aRows = mustRun3040(t, alt, matchQ)
		}
		if len(mRows) != len(aRows) {
			t.Errorf("seed %d: MERGE returned %d rows, MATCH-or-CREATE %d (setup %q)", seed, len(mRows), len(aRows), setup)
		}
		if g1, g2 := graphSignature3209(t, merged), graphSignature3209(t, alt); g1 != g2 {
			t.Errorf("seed %d: MERGE graph %s, MATCH-or-CREATE graph %s (setup %q)", seed, g1, g2, setup)
		}
		part.End()
	}
}

// randomGraph3209 returns a CREATE statement for up to five nodes labelled X,
// Y or both, joined by random R and S relationships, or "" for an empty graph.
func randomGraph3209(r *rand.Rand) string {
	n := r.IntN(6)
	if n == 0 {
		return ""
	}
	labels := []string{":X", ":Y", ":X:Y", ""}
	parts := make([]string, 0, n*3)
	for i := 0; i < n; i++ {
		parts = append(parts, fmt.Sprintf("(n%d%s)", i, labels[r.IntN(len(labels))]))
	}
	for e := r.IntN(2 * n); e > 0; e-- {
		typ := "R"
		if r.IntN(4) == 0 {
			typ = "S"
		}
		parts = append(parts, fmt.Sprintf("(n%d)-[:%s]->(n%d)", r.IntN(n), typ, r.IntN(n)))
	}
	return "CREATE " + strings.Join(parts, ", ")
}

// graphSignature3209 summarises a graph by node count, X and Y label counts,
// R relationship count and the number of X–Y R-cycles.
func graphSignature3209(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	count := func(q string) string {
		return singleValue3040(t, eng, q, "c").String()
	}
	return fmt.Sprintf("nodes=%s X=%s Y=%s R=%s cycles=%s",
		count("MATCH (n) RETURN count(n) AS c"),
		count("MATCH (n:X) RETURN count(n) AS c"),
		count("MATCH (n:Y) RETURN count(n) AS c"),
		count("MATCH ()-[r:R]->() RETURN count(r) AS c"),
		count("MATCH (a:X)-[:R]->(b:Y)-[:R]->(a) RETURN count(*) AS c"))
}

func TestReturnStarProjectsUserScope_3212(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	cases := []struct {
		q    string
		want []string
	}{
		// The reproduction: a created named path, anonymous elements dropped.
		{"CREATE p = (a)-[:T]->() RETURN *", []string{"a", "p"}},
		{"MATCH p = (a)-->(b) RETURN *", []string{"a", "b", "p"}},
		{"MATCH (a)-[:T]->() RETURN *", []string{"a"}},
		{"MATCH (a)-[r]->(b) WITH * RETURN *", []string{"a", "b", "r"}},
		// Columns are sorted by name (TCK Unwind1 [13]).
		{"WITH [1, 2] AS xs, [3] AS ys UNWIND xs AS x UNWIND ys AS y RETURN *", []string{"x", "xs", "y", "ys"}},
		// A hidden WHERE passthrough is not in scope after its WITH.
		{"MATCH (a) WITH DISTINCT a.name AS name WHERE a.name = 'x' RETURN *", []string{"name"}},
		// An aggregate slot is not a variable.
		{"MATCH (a) WITH count(a) + 1 AS c RETURN *", []string{"c"}},
		// A variable dropped by an earlier WITH is not in scope.
		{"MATCH (a)-->(b) WITH a RETURN *", []string{"a"}},
	}
	mustRun3040(t, eng, "CREATE ({name: 'x'})-[:T]->()")
	for _, tc := range cases {
		cols, _ := mustRun3040(t, eng, tc.q)
		if !equalCols3040(cols, tc.want) {
			t.Errorf("%s: columns %q, want %q", tc.q, cols, tc.want)
		}
	}
	// The created named path is a real path, not null.
	_, rows := mustRun3040(t, eng, "CREATE p = (a)<-[:T]-(b)-[:U]->() RETURN p")
	path, ok := rows[0]["p"].(expr.PathValue)
	if !ok || len(path.Nodes) != 3 || len(path.Relationships) != 2 {
		t.Errorf("CREATE p = (a)<-[:T]-(b)-[:U]->() RETURN p = %v, want a two-hop path", rows[0]["p"])
	}
}

func TestSetOnScalarIsTypeError_3214(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	// Node ids 0..9 exist, so an integer target would otherwise resolve.
	mustRun3040(t, eng, "UNWIND range(1, 10) AS i CREATE (:Victim {i: i})")
	stmts := []string{
		"CALL { RETURN 1 AS x } WITH * SET x.v = 1",
		"CALL { RETURN 1 AS x } SET x.v = 1",
		"CALL { RETURN 'a' AS x } WITH * SET x.v = 1",
		"CALL { RETURN [1] AS x } WITH * SET x.v = 1",
		"CALL { RETURN 1 AS x } WITH * SET x:L",
		"CALL { RETURN 1 AS x } WITH * REMOVE x.v",
		"CALL { RETURN 1 AS x } WITH * REMOVE x:Victim",
		"CALL { RETURN 1 AS x } WITH * SET x = {v: 1}",
		"UNWIND [1, 2] AS x SET x.v = 1",
	}
	for _, q := range stmts {
		_, _, err := run3040(t, eng, q)
		if err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s: error %v, want InvalidArgumentType", q, err)
		}
	}
	if got := singleValue3040(t, eng, "MATCH (n:Victim) WHERE n.v IS NOT NULL OR n:L RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(0)) {
		t.Errorf("%v nodes were written through an integer target, want 0", got)
	}
	if got := singleValue3040(t, eng, "MATCH (n:Victim) RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(10)) {
		t.Errorf("%v Victim nodes left, want 10", got)
	}
	// A null target is a no-op, and a node returned by CALL is still writable.
	if got := singleValue3040(t, eng, "CALL { RETURN null AS x } WITH * SET x.v = 1 RETURN 1 AS a", "a"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("SET on a null CALL output = %v, want 1", got)
	}
	if got := singleValue3040(t, eng, "MATCH (n:Victim {i: 1}) CALL { WITH n RETURN n AS m } WITH * SET m.v = 7 RETURN m.v AS v", "v"); !sameValue3040(got, expr.IntegerValue(7)) {
		t.Errorf("SET on a node CALL output = %v, want 7", got)
	}
}
