package cypher_test

// yield_columns_4023_test.go — a CALL that yields some of the columns of a procedure
// binds those columns and no other, whatever clause follows (rmp #4023).
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// yieldEngine returns an engine over two nodes (:A {k: 1}) and (:A {k: 2}) joined by one
// relationship, with these procedures:
//
//   - t.three() yields a, b and c in the rows ("a1", "b1", 1) and ("a2", "b2", 2);
//   - t.odd() declares the same columns and returns a row of one cell and one of five;
//   - t.none() declares no column.
func yieldEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	out := []procs.NamedType{{Name: "a", Kind: expr.KindString}, {Name: "b", Kind: expr.KindString}, {Name: "c", Kind: expr.KindInteger}}
	for name, p := range map[string]struct {
		out  []procs.NamedType
		rows [][]expr.Value
	}{
		"three": {out, [][]expr.Value{
			{expr.StringValue("a1"), expr.StringValue("b1"), expr.IntegerValue(1)},
			{expr.StringValue("a2"), expr.StringValue("b2"), expr.IntegerValue(2)},
		}},
		"odd": {out, [][]expr.Value{
			{expr.StringValue("a1")},
			{expr.StringValue("a2"), expr.StringValue("b2"), expr.IntegerValue(2), expr.IntegerValue(3), expr.IntegerValue(4)},
		}},
		"none": {},
	} {
		sig := procs.Signature{Namespace: []string{"t"}, Name: name, Outputs: p.out}
		if err := e.Procs().Register(sig, func(context.Context, []expr.Value) ([][]expr.Value, error) { return p.rows, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := finishShape(e.RunInTx(t.Context(), "CREATE (:A {k: 1})-[:R]->(:A {k: 2})", nil)); err != nil {
		t.Fatal(err)
	}
	return e
}

// yieldRows drains res into sorted rows of "column=value" pairs.
func yieldRows(res *cypher.Result, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	var rows []string
	for res.Next() {
		rec := res.Record()
		cells := make([]string, 0, len(rec))
		for _, c := range res.Columns() {
			cells = append(cells, fmt.Sprintf("%v", rec[c]))
		}
		rows = append(rows, strings.ReplaceAll(strings.Join(cells, " "), `"`, ""))
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	slices.Sort(rows)
	return rows, err
}

func TestYieldBindsTheYieldedColumns(t *testing.T) {
	testfw.Begin(t).Parallel()
	const call = "CALL t.three() YIELD "
	cases := []struct {
		query  string
		want   string // the sorted rows, joined by ", "
		writes bool
	}{
		// The position of the column, renames, order and repetition.
		{query: call + "a UNWIND [7] AS x RETURN a, x", want: "a1 7, a2 7"},
		{query: call + "b UNWIND [7] AS x RETURN b, x", want: "b1 7, b2 7"},
		{query: call + "c UNWIND [7] AS x RETURN c, x", want: "1 7, 2 7"},
		{query: call + "a, b UNWIND [7] AS x RETURN a, b, x", want: "a1 b1 7, a2 b2 7"},
		{query: call + "a, c UNWIND [7] AS x RETURN a, c, x", want: "a1 1 7, a2 2 7"},
		{query: call + "b, a UNWIND [7] AS x RETURN a, b, x", want: "a1 b1 7, a2 b2 7"},
		{query: call + "c, a UNWIND [7] AS x RETURN a, c, x", want: "a1 1 7, a2 2 7"},
		{query: call + "c, b, a UNWIND [7] AS x RETURN a, b, c, x", want: "a1 b1 1 7, a2 b2 2 7"},
		{query: call + "a AS p UNWIND [7] AS x RETURN p, x", want: "a1 7, a2 7"},
		{query: call + "b AS a UNWIND [7] AS x RETURN a, x", want: "b1 7, b2 7"},
		{query: call + "a AS b, b AS a UNWIND [7] AS x RETURN a, b, x", want: "b1 a1 7, b2 a2 7"},
		{query: call + "a AS p, a AS q UNWIND [7] AS x RETURN p, q, x", want: "a1 a1 7, a2 a2 7"},
		// WHERE of the YIELD.
		{query: call + "a WHERE a = 'a2' UNWIND [7] AS x RETURN a, x", want: "a2 7"},
		{query: call + "b, c AS n WHERE n > 1 UNWIND [7] AS x RETURN b, n, x", want: "b2 2 7"},
		// The clause that follows.
		{query: call + "a RETURN a", want: "a1, a2"},
		{query: call + "a RETURN *", want: "a1, a2"},
		{query: call + "a WITH a, 7 AS x RETURN a, x", want: "a1 7, a2 7"},
		{query: call + "a WITH * UNWIND [7] AS x RETURN a, x", want: "a1 7, a2 7"},
		{query: call + "a MATCH (n:A) RETURN a, n.k", want: "a1 1, a1 2, a2 1, a2 2"},
		{query: call + "c MATCH (n:A {k: c}) RETURN c, n.k", want: "1 1, 2 2"},
		{query: call + "a MATCH (n:A)-[r:R]->(m) RETURN a, n.k, type(r), m.k", want: "a1 1 R 2, a2 1 R 2"},
		{query: call + "a MATCH p = (:A)-[*1..2]->() RETURN a, length(p)", want: "a1 1, a2 1"},
		{query: call + "a OPTIONAL MATCH (n:None) RETURN a, n", want: "a1 null, a2 null"},
		{query: call + "a WITH a WHERE EXISTS { MATCH (n:A) WHERE n.k = 1 } RETURN a", want: "a1, a2"},
		{query: call + "a RETURN a, COUNT { MATCH (n:A) WHERE n.k > 0 } AS n", want: "a1 2, a2 2"},
		{query: call + "a RETURN a, [(n:A)-->(m) | m.k] AS l", want: "a1 [2], a2 [2]"},
		{query: call + "a CALL { MATCH (n:A) RETURN n.k AS k } RETURN a, k", want: "a1 1, a1 2, a2 1, a2 2"},
		{query: call + "a, c CALL { WITH c RETURN c + 1 AS d } RETURN a, d", want: "a1 2, a2 3"},
		{query: call + "a CALL t.three() YIELD c RETURN a, c", want: "a1 1, a1 2, a2 1, a2 2"},
		{query: call + "a CALL t.three() YIELD c UNWIND [7] AS x RETURN a, c, x", want: "a1 1 7, a1 2 7, a2 1 7, a2 2 7"},
		{query: call + "a CALL t.none() UNWIND [7] AS x RETURN a, x", want: "a1 7, a2 7"},
		{query: call + "a UNWIND [2, 1] AS x RETURN a, x ORDER BY x, a LIMIT 1", want: "a1 1"},
		{query: call + "a UNWIND [1, 2] AS x RETURN a, sum(x) AS s", want: "a1 3, a2 3"},
		{query: call + "a UNWIND [7] AS x RETURN a, x UNION ALL CALL t.three() YIELD b UNWIND [8] AS x RETURN b AS a, x", want: "a1 7, a2 7, b1 8, b2 8"},
		// The clause before, and a subquery around.
		{query: "MATCH (n:A) CALL t.three() YIELD a UNWIND [7] AS x RETURN n.k, a, x", want: "1 a1 7, 1 a2 7, 2 a1 7, 2 a2 7"},
		{query: "UNWIND [5] AS z CALL t.three() YIELD b MATCH (n:A {k: 1}) RETURN z, b, n.k", want: "5 b1 1, 5 b2 1"},
		{query: "MATCH (n:A {k: 1}) CALL { CALL t.three() YIELD a UNWIND [7] AS x RETURN a, x } RETURN n.k, a, x", want: "1 a1 7, 1 a2 7"},
		{query: "MATCH (n:A {k: 1}) CALL { WITH n CALL t.three() YIELD b MATCH (n)-->(m) RETURN b, m.k AS k } RETURN n.k, b, k", want: "1 b1 2, 1 b2 2"},
		// A procedure that returns rows of another width than it declares.
		{query: "CALL t.odd() YIELD a, b UNWIND [7] AS x RETURN a, b, x", want: "a1 null 7, a2 b2 7"},
		{query: "CALL t.odd() YIELD a, b, c UNWIND [7] AS x RETURN a, b, c, x", want: "a1 null null 7, a2 b2 2 7"},
		// Writes.
		{query: call + "a CREATE (n:N {v: a}) RETURN a, n.v", want: "a1 a1, a2 a2", writes: true},
		{query: call + "a CREATE (n:N {v: a})-[r:S]->(m:M) RETURN a, n.v, type(r), labels(m)", want: "a1 a1 S [M], a2 a2 S [M]", writes: true},
		{query: call + "b MERGE (n:N {v: b}) RETURN b, n.v", want: "b1 b1, b2 b2", writes: true},
		{query: call + "a MATCH (n:A {k: 1}) SET n.v = a RETURN a, n.k", want: "a1 1, a2 1", writes: true},
		{query: call + "a FOREACH (i IN [1] | CREATE (:N {v: a})) WITH a MATCH (n:N {v: a}) RETURN a, count(n)", want: "a1 1, a2 1", writes: true},
	}
	shared := yieldEngine(t) // for the statements that write nothing
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			engine := func() *cypher.Engine {
				if tc.writes {
					return yieldEngine(t)
				}
				return shared
			}
			modes := map[string]func(e *cypher.Engine) (*cypher.Result, error){
				"autocommit": func(e *cypher.Engine) (*cypher.Result, error) { return e.RunInTx(t.Context(), tc.query, nil) },
			}
			if !tc.writes {
				modes["read"] = func(e *cypher.Engine) (*cypher.Result, error) { return e.Run(t.Context(), tc.query, nil) }
				modes["streamed"] = func(e *cypher.Engine) (*cypher.Result, error) { return e.RunStreamed(t.Context(), tc.query, nil) }
			}
			check := func(mode string, got []string, err error) {
				t.Helper()
				if rows := strings.Join(got, ", "); err != nil || rows != tc.want {
					t.Errorf("%s: %s, %v, want %s", mode, rows, err, tc.want)
				}
			}
			for mode, run := range modes {
				got, err := yieldRows(run(engine()))
				check(mode, got, err)
			}
			tx, err := engine().BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			got, err := yieldRows(tx.Exec(tc.query, nil))
			check("explicit transaction", got, err)
			if err := tx.Commit(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestYieldOfABuiltinProcedure is the statement of the report.
func TestYieldOfABuiltinProcedure(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	if err := finishShape(e.RunInTx(t.Context(), "CREATE INDEX ix FOR (n:A) ON (n.k)", nil)); err != nil {
		t.Fatal(err)
	}
	got, err := yieldRows(e.Run(t.Context(), "CALL db.indexes() YIELD name UNWIND [1, 2] AS x RETURN name, x", nil))
	if want := []string{"ix 1", "ix 2"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
}
