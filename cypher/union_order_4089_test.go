package cypher

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// branches4089 are the branches of the unions: each returns one column x. The second half writes.
var branches4089 = []string{
	"MATCH (n:N) RETURN n.x AS x",
	"MATCH (n:N) RETURN count(n) AS x",
	"MATCH (n:N) RETURN sum(n.x) AS x",
	"MATCH (n:N) WHERE n.x > 8 RETURN n.i AS x",
	"MATCH (n:N)-[:R]->(m) RETURN m.x AS x",
	"OPTIONAL MATCH (n:M) RETURN n.x AS x",
	"MATCH (n:N) RETURN n.x AS x ORDER BY x DESC LIMIT 1",
	"MATCH (n:N {i: 1}) RETURN COUNT { (n)--() } AS x",
	"MATCH (n:N) RETURN DISTINCT n.x AS x",
	"MATCH (n:N) SET n.x = n.x + 1 RETURN n.x AS x",
	"MATCH (n:N) SET n.x = 9 RETURN sum(n.x) AS x",
	"CREATE (n:N {i: 9, x: 20}) RETURN n.x AS x",
	"MATCH (n:N) CREATE (:N {i: n.i + 10, x: n.x}) RETURN n.x AS x",
	"MATCH (n:N {i: 2}) DETACH DELETE n RETURN 0 AS x",
	"MATCH (n:N) SET n:M RETURN n.i AS x ORDER BY x LIMIT 1",
	"MATCH (n:N) REMOVE n.x RETURN 1 AS x",
	"MERGE (n:N {i: 1}) ON MATCH SET n.x = 50 RETURN n.x AS x",
	"MATCH (a:N), (b:N) WHERE a.i < b.i CREATE (a)-[:R]->(b) RETURN count(*) AS x",
}

// run4089 returns the values of the first column of q.
func run4089(t *testing.T, e *Engine, q string, params map[string]expr.Value) []expr.Value {
	t.Helper()
	r, err := e.RunInTx(t.Context(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = r.Close() }()
	var out []expr.Value
	for r.Next() {
		out = append(out, r.ValueAt(0))
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// sameRows4089 reports whether got has the rows of want, or limit of them when it is not negative.
// The order is free: a transaction can use an id that an earlier one gave up, and a scan goes by id.
func sameRows4089(got, want []expr.Value, limit int) bool {
	left := map[string]int{}
	for _, v := range want {
		left[v.String()]++
	}
	for _, v := range got {
		left[v.String()]--
		if left[v.String()] < 0 {
			return false
		}
	}
	return len(got) == len(want) || limit >= 0 && len(got) == min(limit, len(want))
}

func graph4089(t *testing.T, e *Engine) string {
	t.Helper()
	return fmt.Sprint(run4089(t, e, "MATCH (n) WITH labels(n) AS l, n.i AS i, n.x AS x, COUNT { (n)--() } AS d ORDER BY toString(i), toString(x), size(l), l[0], d RETURN [l, i, x, d]", nil))
}

// forms4089 are the ways to run a union; # is the union.
var forms4089 = []struct {
	name, query string
	runs        int                                  // how many times the union runs
	limit       int                                  // rows kept, -1 for all
	outer       string                               // what the statement writes for the rows $l
	rows        func(rows []expr.Value) []expr.Value // the result of these rows, nil for themselves
}{
	{name: "alone", query: "#", runs: 1, limit: -1},
	{name: "in a call", query: "CALL { # } RETURN x", runs: 1, limit: -1},
	{name: "for each row", query: "UNWIND [1, 2] AS k CALL { WITH k # } RETURN x", runs: 2, limit: -1},
	{name: "in transactions", query: "UNWIND [1, 2] AS k CALL { WITH k # } IN TRANSACTIONS OF 1 ROWS RETURN x", runs: 2, limit: -1},
	{name: "limit", query: "CALL { # } RETURN x LIMIT 1", runs: 1, limit: 1},
	{name: "limit 0", query: "CALL { # } RETURN x LIMIT 0", runs: 1, limit: 0},
	{name: "limit in a with", query: "CALL { # } WITH x LIMIT 1 RETURN x", runs: 1, limit: 1},
	{name: "count", query: "CALL { # } RETURN count(*) AS c", runs: 1, limit: -1,
		rows: func(rows []expr.Value) []expr.Value { return []expr.Value{expr.IntegerValue(len(rows))} }},
	{name: "read again", query: "CALL { # } CALL { WITH x RETURN x AS y } RETURN y", runs: 1, limit: -1},
	{name: "written nodes", query: "CALL { # } CREATE (:N {i: 77, x: x}) RETURN x", runs: 1, limit: -1, outer: "UNWIND $l AS x CREATE (:N {i: 77, x: x})"},
	{name: "written properties", query: "CALL { # } WITH x MATCH (m:N {i: 3}) SET m.x = 100 RETURN x", runs: 1, limit: -1, outer: "MATCH (m:N {i: 3}) WHERE size($l) > 0 SET m.x = 100"},
}

// TestUnionRunsItsBranchesInOrder_4089: a UNION of reading and writing branches, alone or in a
// CALL, gives the rows and the graph of its branches run one after the other as statements.
func TestUnionRunsItsBranchesInOrder_4089(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	const seed = "CREATE (a:N {i: 1, x: 8}), (b:N {i: 2, x: 8}), (:N {i: 3, x: 7}), (a)-[:R]->(b)"
	check := func(form, distinct int, branches []int) {
		f, kw := forms4089[form], []string{" UNION ALL ", " UNION "}[distinct]
		part := NewScope(t)
		defer part.End()
		union, e := "", NewEngine(lpgtest.StringFloat64(part))
		run4089(t, e, seed, nil)
		var want []expr.Value
		for range f.runs {
			var rows []expr.Value
			for _, b := range branches {
				rows = append(rows, run4089(t, e, branches4089[b], nil)...)
			}
			if distinct == 1 {
				seen := map[string]bool{}
				rows = slices.DeleteFunc(rows, func(v expr.Value) bool { k := v.String(); d := seen[k]; seen[k] = true; return d })
			}
			want = append(want, rows...)
		}
		if f.outer != "" {
			run4089(t, e, f.outer, map[string]expr.Value{"l": expr.ListValue(want)})
		}
		if f.rows != nil {
			want = f.rows(want)
		}
		wantGraph := graph4089(t, e)

		for i, b := range branches {
			if i > 0 {
				union += kw
				if strings.Contains(f.query, "WITH k #") {
					union += "WITH k "
				}
			}
			union += branches4089[b]
		}
		q := strings.Replace(f.query, "#", union, 1)
		e = NewEngine(lpgtest.StringFloat64(part))
		run4089(t, e, seed, nil)
		got := run4089(t, e, q, nil)
		if !sameRows4089(got, want, f.limit) {
			t.Errorf("ROWS, %s: %v, want %v, limit %d\n%s", f.name, got, want, f.limit, q)
		}
		if got := graph4089(t, e); got != wantGraph {
			t.Errorf("GRAPH, %s: %s, want %s\n%s", f.name, got, wantGraph, q)
		}
	}
	for form := range forms4089 {
		check(form, 0, []int{0, 9}) // the case of the report: 8, 8, and then 9, 9
		check(form, 1, []int{2, 10})
		check(form, 0, []int{9, 0})
	}
	for range testfw.AtLeast(rnd, 60) {
		branches := make([]int, 2+rnd.IntN(2))
		for i := range branches {
			branches[i] = rnd.IntN(len(branches4089))
		}
		check(rnd.IntN(len(forms4089)), rnd.IntN(2), branches)
	}
}
