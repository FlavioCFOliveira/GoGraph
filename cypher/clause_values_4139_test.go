package cypher_test

// clause_values_4139_test.go — a value of an updating clause that holds a subquery or a
// pattern reads the graph as the clause before left it (rmp #4139).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const graph4139 = "CREATE (a:A {i: 1})-[:R]->(b:A {i: 2})-[:R]->(c:A {i: 3})-[:R]->(d:A {i: 4}), (:B {i: 5})"

// values4139 are Integers, each with a read of every kind that a write of clauses4139 can
// change. n is a node of :A.
var values4139 = []string{
	"COUNT { (m:A) WHERE m.c IS NULL }",
	"COUNT { MATCH (m) WHERE m:D OR m:A }",
	"CASE WHEN EXISTS { (m:A) WHERE m.c > 0 } THEN 1 ELSE 2 END",
	"CASE WHEN EXISTS { (n)-[:R]->(:D) } THEN 1 ELSE 2 END",
	"CASE WHEN n.i > 2 THEN n.i ELSE COUNT { ()-[:R]->() } END",
	"reduce(s = 0, y IN COLLECT { MATCH (m:A) RETURN coalesce(m.c, m.i) } | s + y)",
	"size([(n)-[:R]-(m) WHERE m.c IS NULL | m])",
	"size([(n)-[*0..2]-(m:A) WHERE m.i > 0 | m])",
	"n.i + COUNT { (m:A) WHERE m.i > 0 }",
	"size([k IN range(1, 4) WHERE EXISTS { (m:A {i: k}) WHERE m.c IS NULL }])",
	"size([k IN [1, 2] WHERE (n)-[:R]->(:D) OR k = 1])",
}

// clauses4139 are updating clauses with the value $.
var clauses4139 = []string{
	"SET n.c = $",
	"SET n += {c: $}",
	"SET n = {i: n.i, c: $}",
	"SET n += [{c: $}][0]",
	"SET n['c'] = $",
	"SET n:D, n.c = $",
	"SET n.x = 1, n.c = $, n.i = 0 - $",
	"SET (CASE WHEN $ > 1 THEN n END).c = 7",
	"SET n[CASE WHEN $ % 2 = 0 THEN 'c' ELSE 'i' END] = 9",
	"CREATE (:A {c: $})",
	"CREATE (:A)-[:R]->(:D {c: $})",
	"CREATE (n)-[:R {c: $}]->(:D:A {c: $, i: 9})",
	"CREATE (:D {c: x.i + $}), (x:A {i: 9})",
	"REMOVE n[CASE WHEN $ % 2 = 0 THEN 'c' ELSE 'i' END]",
	"REMOVE (CASE WHEN $ > 2 THEN n END).i, n:A",
	"DETACH DELETE (CASE WHEN $ > 3 THEN n END)",
	"DETACH DELETE [n, null][$ % 2]",
	"FOREACH (k IN range(1, $) | CREATE (:A {k: k}))",
	"FOREACH (k IN [$] | SET n.c = k SET n:D)",
}

// engine4139 is an engine and one way to run a writing statement on it.
type engine4139 struct {
	eng *cypher.Engine
	run func(q string) error
}

func finish4139(res *cypher.Result, err error) error {
	if err != nil {
		return err
	}
	for res.Next() { // the statement ends with its last row
	}
	return errors.Join(res.Err(), res.Close())
}

// engines4139 returns an engine in memory, one that scans in parallel, one over a persistent
// store, and one that runs each statement in an explicit transaction.
func engines4139(t *testing.T) map[string]engine4139 {
	t.Helper()
	ctx := t.Context()
	auto := func(eng *cypher.Engine) engine4139 {
		return engine4139{eng, func(q string) error { return finish4139(eng.RunInTx(ctx, q, nil)) }}
	}
	o, err := store.Open(t.TempDir(), openedOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Error(err)
		}
	})
	explicit := cypher.NewEngine(lpgtest.StringFloat64(t))
	return map[string]engine4139{
		"memory":     auto(cypher.NewEngine(lpgtest.StringFloat64(t))),
		"parallel":   auto(cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{ParallelScanThreshold: 1})),
		"persistent": auto(cypher.NewEngineWithOpened(o)),
		"explicit": {explicit, func(q string) error {
			tx, err := explicit.BeginTx(ctx)
			if err != nil {
				return err
			}
			if err := finish4139(tx.Exec(q, nil)); err != nil {
				return errors.Join(err, tx.Rollback())
			}
			return tx.Commit()
		}},
	}
}

// state4139 returns the nodes and the relationships of e, without their ids.
func state4139(t *testing.T, e engine4139) string {
	t.Helper()
	out := make([]string, 0, 2)
	for _, q := range []string{
		"MATCH (n) RETURN labels(n), n.i, n.c, n.x, n.k, size(keys(n))",
		"MATCH (n)-[r]->(m) RETURN n.i, r.c, m.i, m.c",
	} {
		read := func(res *cypher.Result, err error) string {
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			var rows []string
			for res.Next() {
				var row strings.Builder
				for i := range res.Columns() {
					fmt.Fprintf(&row, "%v ", res.ValueAt(i))
				}
				rows = append(rows, row.String())
			}
			if err := res.Err(); err != nil {
				t.Fatal(err)
			}
			slices.Sort(rows)
			return strings.Join(rows, "; ")
		}
		rows := read(e.eng.Run(t.Context(), q, nil))
		if streamed := read(e.eng.RunStreamed(t.Context(), q, nil)); streamed != rows {
			t.Fatalf("%s: Run %s, RunStreamed %s", q, rows, streamed)
		}
		out = append(out, rows)
	}
	return strings.Join(out, "\n")
}

func after4139(t *testing.T, e engine4139, statements ...string) string {
	t.Helper()
	for _, q := range append([]string{"MATCH (n) DETACH DELETE n", graph4139}, statements...) {
		if err := e.run(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return state4139(t, e)
}

// TestClauseValuesReadBeforeTheClause_4139 compares each clause with the same clause over
// values that an earlier part of the statement computed for all rows, with the rows in one
// order and in the other.
func TestClauseValuesReadBeforeTheClause_4139(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	engines := engines4139(t)
	others := []string{"parallel", "persistent", "explicit"}
	for _, clause := range clauses4139 {
		for _, value := range values4139 {
			direct := strings.ReplaceAll(clause, "$", "("+value+")")
			before := "MATCH (n:A) WITH n, " + value + " AS v WITH collect([n, v]) AS rows UNWIND rows AS row WITH row[0] AS n, row[1] AS v " +
				strings.ReplaceAll(clause, "$", "v")
			want := after4139(t, engines["memory"], before)
			for on, rows := range map[string]string{
				"memory":               "MATCH (n:A) WITH n ORDER BY n.i DESC ",
				testfw.Pick(r, others): "MATCH (n:A) ",
			} {
				if got := after4139(t, engines[on], rows+direct); got != want {
					t.Errorf("%s, %s\n got %s\nwant %s", on, rows+direct, got, want)
				}
			}
		}
	}
}

// TestClauseValues_4139 fixes the results by hand, those of the clauses that run row by row
// among them.
func TestClauseValues_4139(t *testing.T) {
	testfw.Begin(t)
	const three = "UNWIND [1, 2, 3] AS i CREATE (:A {i: i, a: 5})"
	const list = "MATCH (n:A) WITH n ORDER BY n.i RETURN collect(n.c)"
	for _, c := range []struct{ setup, stmt, read, want string }{
		{three, "MATCH (n:A) SET n.c = COUNT { (m:A) WHERE m.c IS NULL }", list, "[3, 3, 3]"},
		{"", "CREATE (a:A)-[:R]->(b:A {c: COUNT { (:A) }})", list, "[0]"},
		{"", "CREATE (b:A {c: a.i + COUNT { (:A) }}), (a:A {i: 7})", list, "[7]"},
		{"", "UNWIND [1, 2, 3] AS i CREATE (:A {i: i, c: COUNT { (:A) }})", list, "[0, 0, 0]"},
		// The clause before is another clause, and is seen whole.
		{"", "UNWIND [1, 2, 3] AS i CREATE (:A {a: 1}) CREATE (:A {i: i, c: COUNT { (:A) }})", list, "[3, 3, 3]"},
		{three, "MATCH (n:A) SET n.a = 1 SET n.c = COUNT { (m:A) WHERE m.a = 1 }", list, "[3, 3, 3]"},
		// The items of one clause. A read of a property alone follows the item before it.
		{three, "MATCH (n:A) SET n.a = 1, n.c = COUNT { (m:A) WHERE m.a = 1 }", list, "[0, 0, 0]"},
		{three, "MATCH (n:A) SET n.a = 1, n.c = n.a", list, "[1, 1, 1]"},
		{three, "MATCH (n:A) SET n.a = 1, n.c = n.a + COUNT { (m:A) WHERE m.a = 1 }", list, "[5, 5, 5]"},
		// MERGE, the body of a FOREACH and that of a CALL go row by row.
		{"", "MERGE (a:A)-[:R]->(b:A {c: COUNT { (:A) }})", list, "[0]"},
		{"", "UNWIND [1, 2, 3] AS i MERGE (m:A {i: i}) ON CREATE SET m.c = COUNT { (:A) }", list, "[1, 2, 3]"},
		{three, "MATCH (n:A) WITH n ORDER BY n.i MERGE (m:A {i: n.i}) ON MATCH SET m.c = COUNT { (x:A) WHERE x.c IS NULL }", list, "[3, 2, 1]"},
		{"", "FOREACH (i IN [1, 2, 3] | CREATE (:A {i: i, c: COUNT { (:A) }}))", list, "[0, 1, 2]"},
		{"", "FOREACH (i IN [1, 2] | CREATE (x:A {i: i, a: 1}) SET x.a = 2, x.c = COUNT { (y:A) WHERE y.a = 1 })", list, "[1, 1]"},
		{"", "UNWIND [1, 2] AS j FOREACH (i IN [1, 2] | CREATE (:A {i: 2 * j + i, c: COUNT { (:A) }}))", list, "[0, 1, 2, 3]"},
		{"", "UNWIND [1, 2] AS j FOREACH (i IN [1] + COLLECT { MATCH (x:A) RETURN x.i } | CREATE (:A {i: i, c: j}))", list, "[1, 2]"},
		{three, "MATCH (n:A) WITH n ORDER BY n.i CALL { WITH n SET n.c = COUNT { (m:A) WHERE m.c IS NULL } }", list, "[3, 2, 1]"},
		{three, "MATCH (n:A) WITH n ORDER BY n.i CALL { WITH n UNWIND [1, 2] AS j CREATE (:B) SET n.c = COUNT { (:B) } }", list, "[2, 4, 6]"},
	} {
		eng := newEngine3040(t)
		if c.setup != "" {
			mustRun3040(t, eng, c.setup)
		}
		if _, _, err := run3040(t, eng, c.stmt); err != nil {
			t.Errorf("%s: %v", c.stmt, err)
			continue
		}
		cols, rows := mustRun3040(t, eng, c.read)
		if got := rows[0][cols[0]].String(); got != c.want {
			t.Errorf("%s: %s, want %s", c.stmt, got, c.want)
		}
	}
}

// TestClauseValuesOfEntities_4139: what the list of a FOREACH and the target of a DELETE give
// as entities is used as such.
func TestClauseValuesOfEntities_4139(t *testing.T) {
	testfw.Begin(t)
	for _, c := range [][2]string{
		{"MATCH (b:B) DETACH DELETE COLLECT { MATCH (a:A) RETURN a ORDER BY a.i }[0]", "[4, 2]"},
		{"MATCH (b:B) DELETE COLLECT { MATCH (a:A)-[r:R]->() RETURN r ORDER BY a.i }[1]", "[5, 2]"},
		{"MATCH (b:B) DELETE COLLECT { MATCH p = (:A)-[*3]->() RETURN p }[0]", "[1, 0]"},
		{"MATCH (b:B) FOREACH (x IN COLLECT { MATCH (a:A) RETURN a } | DETACH DELETE x)", "[1, 0]"},
		{"MATCH (b:B) SET b = COLLECT { MATCH (a:A) RETURN a ORDER BY a.i }[3], b:A", "[5, 3]"},
	} {
		eng := newEngine3040(t)
		mustRun3040(t, eng, graph4139)
		if _, _, err := run3040(t, eng, c[0]); err != nil {
			t.Errorf("%s: %v", c[0], err)
			continue
		}
		got := singleValue3040(t, eng, "MATCH (n) OPTIONAL MATCH (n)-[r]->() RETURN [count(n), count(r)] AS x", "x")
		if got.String() != c[1] {
			t.Errorf("%s: %s, want %s", c[0], got, c[1])
		}
	}
	// A copy of a whole entity is the one before the clause.
	eng := newEngine3040(t)
	mustRun3040(t, eng, graph4139)
	mustRun3040(t, eng, "MATCH (n:A) SET n = COLLECT { MATCH (m:A) WHERE m.i = n.i % 4 + 1 RETURN m }[0]")
	if got := singleValue3040(t, eng, "MATCH (n:A) WITH n.i AS i ORDER BY i RETURN collect(i) AS x", "x").String(); got != "[1, 2, 3, 4]" {
		t.Errorf("rotated copies: %s, want [1, 2, 3, 4]", got)
	}
	if _, _, err := run3040(t, eng, "MATCH (n:A) SET n = COUNT { (:A) }"); err == nil || !strings.Contains(err.Error(), "properties()") {
		t.Errorf("a number as the properties of a node: %v, want a type error", err)
	}
}

// TestClauseValuesPlacement_4139: a clause pays only for a value it can change.
func TestClauseValuesPlacement_4139(t *testing.T) {
	testfw.Begin(t)
	eng := newEngine3040(t)
	for _, c := range []struct {
		stmt          string
		eager, unwind int
	}{
		{"MATCH (n:A) SET n.a = n.b + 1", 0, 0},
		{"MATCH (n:A) SET n.a = 1, n.b = n.a", 0, 0},
		{"MATCH (n:A) SET n.degree = COUNT { (n)--() }", 0, 0},
		{"MATCH (n:A) CREATE (:L {d: COUNT { (n)--(:A) }})", 0, 0},
		{"MATCH (n:A) CREATE (:A {d: n.a})", 0, 0},
		{"MATCH (n:A) SET n.a = COUNT { (m:A) WHERE m.a = 1 }", 1, 1},
		{"MATCH (n:A) CREATE (:A {d: COUNT { (:A) }})", 1, 1},
		{"MATCH (n:A) SET n.a = COUNT { (m:A) WHERE m.b = 1 }", 0, 0},
		{"UNWIND [1] AS i FOREACH (k IN [1, 2] | CREATE (:A {d: COUNT { (:A) }}))", 0, 2},
	} {
		plan, err := eng.ExplainLogical(c.stmt, nil)
		if err != nil {
			t.Fatal(err)
		}
		eager, unwind := len(eagerLine.FindAllString(plan, -1)), strings.Count(plan, "Unwind")
		if strings.Contains(c.stmt, "UNWIND") {
			unwind-- // that of the statement itself
		}
		if eager != c.eager || unwind != c.unwind {
			t.Errorf("%s: %d Eager and %d Unwind, want %d and %d\n%s", c.stmt, eager, unwind, c.eager, c.unwind, plan)
		}
	}
}

// TestDeleteAfterDelete_4139: a DELETE that follows another directly may remove the
// relationships that keep the node.
func TestDeleteAfterDelete_4139(t *testing.T) {
	testfw.Begin(t)
	for stmt, want := range map[string]string{
		"MATCH (n:A) DELETE n DETACH DELETE n":                                             "[1, 0]",
		"MATCH (n:A)-[r]->(m) DELETE n, m DELETE r":                                        "[1, 0]",
		"MATCH (m:A)-[r]->(n:A {i: 4}) WHERE m.i > 0 DELETE r, n DETACH DELETE m DELETE n": "[3, 1]",
		"MATCH (n:A {i: 1})-[r]->() DELETE n DELETE r":                                     "[4, 2]",
	} {
		eng := newEngine3040(t)
		mustRun3040(t, eng, graph4139)
		mustRun3040(t, eng, stmt)
		got := singleValue3040(t, eng, "MATCH (n) OPTIONAL MATCH (n)-[r]->() RETURN [count(n), count(r)] AS x", "x")
		if got.String() != want {
			t.Errorf("%s: %s, want %s", stmt, got, want)
		}
	}
	eng := newEngine3040(t)
	mustRun3040(t, eng, graph4139)
	if err := finish4139(eng.RunInTx(context.Background(), "MATCH (n:A) DELETE n", nil)); err == nil {
		t.Error("DELETE of a node with a relationship succeeded")
	}
}
