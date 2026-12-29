package cypher_test

// projection_isolation_3738_test.go — rmp #3738: a WITH, RETURN or UNWIND that
// reads a property, a label or a whole entity written by an earlier clause of
// the same statement sees the graph as that clause left it after ALL its rows.
//
// Layer: short.
//
// Every expected result is derived from the clause-at-a-time semantics
// (openCypher CIP2015-10-27 "State visibility between clauses"; TCK Create3
// [3]; Neo4j's Eager between a write and a conflicting read), not observed:
// the SET runs for every row before the projection reads. With two :P nodes
// and `UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x`, the last row that writes
// each node writes 3, so every later read of a.c is 3. A row-at-a-time
// projection reads a.c = x instead; each case names that streaming answer.

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// projectionRows runs stmt in its own transaction and returns its rows, each
// rendered as its "|"-joined columns, in result order.
func projectionRows(t testing.TB, eng *cypher.Engine, stmt string) []string {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), stmt, nil)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	var out []string
	for res.Next() {
		cols := make([]string, len(res.Columns()))
		for i := range cols {
			cols[i] = res.ValueAt(i).String()
		}
		out = append(out, strings.Join(cols, "|"))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: drain: %v", stmt, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: close: %v", stmt, err)
	}
	return out
}

func TestProjectionIsolation_3738(t *testing.T) {
	testfw.Begin(t).Parallel()
	cases := []struct {
		name    string
		stmt    string
		want    []string
		ordered bool // compare in result order (the statement has a total ORDER BY)
	}{
		{
			// Streaming: c = x on every row.
			name: "RETURN reads a property after every row of the SET",
			stmt: "UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x RETURN x, a.c AS c",
			want: []string{"1|3", "1|3", "2|3", "2|3", "3|3", "3|3"},
		},
		{
			// Every a.c is 3, so the second key orders: 1, 1, 2, 2, 3, 3.
			// Streaming: a.c = x DESC gives 3, 3, 2, 2, 1, 1.
			name:    "ORDER BY reads a property after every row of the SET",
			stmt:    "UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x RETURN x ORDER BY a.c DESC, x",
			want:    []string{"1", "1", "2", "2", "3", "3"},
			ordered: true,
		},
		{
			// 6 rows x 3. Streaming: (1 + 2 + 3) x 2 = 12.
			name: "aggregation reads a property after every row of the SET",
			stmt: "UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x RETURN sum(a.c) AS s",
			want: []string{"18"},
		},
		{
			// Streaming: c = x.
			name: "WITH reads a property after every row of the SET",
			stmt: "UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x WITH x, a.c AS c RETURN x, c",
			want: []string{"1|3", "1|3", "2|3", "2|3", "3|3", "3|3"},
		},
		{
			// The WITH carries the whole entity; the UNWIND after it reads
			// a.l = [2, 2] on every row. Streaming: y = 1 on the x = 1 rows.
			name: "WITH of a whole entity, then UNWIND of its property",
			stmt: "UNWIND [1, 2] AS x MATCH (a:P) SET a.l = [x, x] WITH x, a UNWIND a.l AS y RETURN x, y",
			want: []string{"1|2", "1|2", "1|2", "1|2", "2|2", "2|2", "2|2", "2|2"},
		},
		{
			// The x = 2 rows label every :P node :Q, so every row reads true.
			// Streaming: the x = 1 rows read false.
			name: "RETURN reads a label after every row of the FOREACH",
			stmt: "UNWIND [1, 2] AS x MATCH (a:P) FOREACH (i IN CASE WHEN x = 2 THEN [1] ELSE [] END | SET a:Q) RETURN x, a:Q AS q",
			want: []string{"1|true", "1|true", "2|true", "2|true"},
		},
		{
			// properties(a) reads every key of the entity. Streaming: c = x.
			name: "properties() reads after every row of the SET",
			stmt: "UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x RETURN x, properties(a).c AS c",
			want: []string{"1|3", "1|3", "2|3", "2|3", "3|3", "3|3"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _ := storelessEngineWithGraph(t)
			autocommit(t, eng, "CREATE (:P {k: 1}), (:P {k: 2})")
			got := projectionRows(t, eng, tc.stmt)
			if !tc.ordered {
				slices.Sort(got)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("%s\nreturned %v\nwant     %v", tc.stmt, got, tc.want)
			}
		})
	}
}

// TestProjectionIsolationPlacement_3738 pins where the projection barrier goes:
// only where a projection reads what a pending write of an earlier clause can
// change. A read of the entity the row itself wrote — the leaf scan's node, a
// node the row created — needs none, so bulk `SET … RETURN n` keeps streaming.
func TestProjectionIsolationPlacement_3738(t *testing.T) {
	testfw.Begin(t).Parallel()
	cases := []struct {
		stmt  string
		eager bool
	}{
		{"UNWIND [1, 2] AS x MATCH (a:P) SET a.c = x RETURN a.c", true},
		{"MATCH (a:P), (b:P) SET b:Q RETURN a:Q AS q", true},
		{"MATCH (a:P), (b:P) SET b.c = 1 WITH a RETURN a", true},
		{"MATCH (a:P)-[:R]->(b) SET a.c = 1 RETURN a.c", true},
		// The row reads only the entity it wrote.
		{"MATCH (n:P) SET n.c = 1 RETURN n.c", false},
		{"MATCH (n:P) SET n.c = 1 RETURN n", false},
		{"MATCH (n:P) WHERE n.k = 1 SET n:Q RETURN n:Q AS q", false},
		{"CREATE (n:X) SET n.c = 1 RETURN n.c", false},
		{"MATCH (n:P) DETACH DELETE n RETURN count(*) AS c", false},
		// The projection reads nothing the write changes.
		{"UNWIND [1, 2] AS x MATCH (a:P) SET a.c = x RETURN a.k", false},
		{"MATCH (a:P), (b:P) SET b.c = 1 RETURN id(a) AS i", false},
	}
	eng, _ := storelessEngineWithGraph(t)
	for _, tc := range cases {
		plan, err := eng.ExplainLogical(tc.stmt, nil)
		if err != nil {
			t.Fatalf("explain %q: %v", tc.stmt, err)
		}
		if got := eagerLine.MatchString(plan); got != tc.eager {
			t.Errorf("%s\nEager planned = %v, want %v:\n%s", tc.stmt, got, tc.eager, plan)
		}
	}
}

// statementError runs stmt in its own transaction and returns the error it
// fails with, from RunInTx or from draining its result.
func statementError(t *testing.T, eng *cypher.Engine, stmt string) error {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), stmt, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close() // the statement's error is the one under test
		return err
	}
	return res.Close()
}

// rootError returns the innermost error of err's Unwrap chain.
func rootError(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// TestProjectionIsolationErrorTransparency_3738 requires an Eager the
// planner inserts for clause isolation to be transparent to errors: a
// UNIQUE violation raised below it fails the statement with the same text
// and the same error identity as the same violation in a plan without an
// Eager (no operator prefix, errors.Is/As intact).
func TestProjectionIsolationErrorTransparency_3738(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		// RETURN reads a.c after the SET: an Eager goes above the CREATE.
		withEager = "UNWIND [1, 2] AS x MATCH (a:P) SET a.c = x CREATE (:U {k: 1}) RETURN a.c AS c"
		// No projection: no Eager.
		withoutEager = "UNWIND [1, 2] AS x MATCH (a:P) SET a.c = x CREATE (:U {k: 1})"
	)
	eng, _ := storelessEngineWithGraph(t)
	autocommit(t, eng, "CREATE CONSTRAINT u_k FOR (n:U) REQUIRE n.k IS UNIQUE")
	autocommit(t, eng, "CREATE (:P {k: 1}), (:U {k: 1})")
	for stmt, eager := range map[string]bool{withEager: true, withoutEager: false} {
		plan, err := eng.ExplainLogical(stmt, nil)
		if err != nil {
			t.Fatalf("explain %q: %v", stmt, err)
		}
		if got := eagerLine.MatchString(plan); got != eager {
			t.Fatalf("%s\nEager planned = %v, want %v:\n%s", stmt, got, eager, plan)
		}
	}
	got, want := statementError(t, eng, withEager), statementError(t, eng, withoutEager)
	if got == nil || want == nil {
		t.Fatalf("both statements must violate the constraint: with Eager %v, without %v", got, want)
	}
	if got.Error() != want.Error() {
		t.Errorf("error text differs with an Eager:\n with    %q\n without %q", got.Error(), want.Error())
	}
	if gr, wr := rootError(got), rootError(want); reflect.TypeOf(gr) != reflect.TypeOf(wr) || gr.Error() != wr.Error() {
		t.Errorf("error identity differs with an Eager: with %T %q, without %T %q", gr, gr, wr, wr)
	}
}
