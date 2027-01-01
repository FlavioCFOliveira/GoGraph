package cypher_test

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBoundRelListStarts_3911 checks a path over a bound list of relationships by where
// the list stands in the path, what the path starts at, and the clause the path is in.
// Each is compared with the same path whose start is restricted in WHERE, and with that
// path over a list of its own, compared with the bound one in WHERE.
//
// A map of the first node that read the row was checked where the row is not visible,
// and nothing matched, when the path did not start with the list.
func TestBoundRelListStarts_3911(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// Every combination runs in the soak layer. The short one takes a random third, in
	// which every start still meets every position and every clause.
	every := 3
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	const setup = "CREATE (a:A {i: 0, j: 0}), (b:B {i: 1, j: 0}), (c:B {i: 2, j: 1})," +
		" (a)-[:R {i: 1}]->(b), (b)-[:S {i: 2}]->(c), (c)-[:R {i: 3}]->(a), (a)-[:R {i: 4}]->(c), (b)-[:R {i: 5}]->(b)"
	// Every row has the node a, the lists p and s, and the values v and m.
	const row = "MATCH (a)-[p*1..2]->()-[s:R*1..1]->(e:A) WITH a, e, p, s, a.i AS v, {k: a.i} AS m "

	// The rest of the path after its first node; @ and # stand for the two lists.
	positions := []string{
		"-[@]-(y)",
		"-[@]->()-[]-(y)",
		"-[]-()-[@]-(y)",
		"-[]->(z)-[@]->(y)",
		"-[]-()-[@]-()-[]-(y)",
		"-[*1..2]->()-[@]-(y)",
		"-[]-()-[]-()-[@]->(y)",
		"-[@]->()-[#]-(y)",
		"-[]-()-[@]-()-[#]-(y)",
		"-[]-(:B {j: 0})-[@]-(y {i: a.i})",
		"-[]-(e)-[@]-(y)",
		"-[]-(y)-[@]-(e)",
	}
	starts := [][3]string{ // a clause before, the first node, the same as a condition on x
		{"", "()", "true"},
		{"", "(x)", "true"},
		{"", "(x:B)", "x:B"},
		{"", "(x {i: 1})", "x.i = 1"},
		{"", "({i: a.i})", "x.i = a.i"},
		{"", "(x:B {i: a.i})", "x:B AND x.i = a.i"},
		{"", "(x {j: 0, i: a.i})", "x.j = 0 AND x.i = a.i"},
		{"", "(x {i: v})", "x.i = v"},
		{"", "(x {i: m.k + 1})", "x.i = m.k + 1"},
		{"", "(x {i: p[0].i})", "x.i = p[0].i"},
		{"", "(x {i: size(p)})", "x.i = size(p)"},
		{"", "(x {i: y.i})", "x.i = y.i"},
		{"UNWIND [0, 2] AS u ", "(x {i: u})", "x.i = u"},
		{"", "(a)", "x = a"},
		{"", "(a:B {i: v})", "x = a AND x:B"},
		{"MATCH (n:B {j: 1}) ", "(n)", "x = n"},
	}
	clauses := [][2]string{ // of a path and its condition; the second reads it
		{"MATCH % WHERE $", "RETURN count(*) AS n, sum(y.i) AS s"},
		{"OPTIONAL MATCH % WHERE $", "RETURN count(*) AS n, sum(y.i) AS s"},
		{"MATCH q = % WHERE $", "RETURN count(*) AS n, sum(length(q)) AS s"},
		{"MATCH (o:A), % WHERE $", "RETURN count(*) AS n, sum(y.i) AS s"},
		{"MATCH (o:A) OPTIONAL MATCH (o)-[:R]->(w), % WHERE $", "RETURN count(*) AS n, sum(y.i + w.i) AS s"},
		{"", "RETURN sum(COUNT { MATCH % WHERE $ }) AS n, 0 AS s"},
		{"", "RETURN count(CASE WHEN EXISTS { MATCH % WHERE $ } THEN 1 END) AS n, 0 AS s"},
		{"WITH *, [% WHERE $ | y.i] AS l", "RETURN sum(size(l)) AS n, sum(reduce(t = 0, i IN l | t + i)) AS s"},
		{"CALL { WITH ~ MATCH % WHERE $ RETURN y }", "RETURN count(*) AS n, sum(y.i) AS s"},
	}
	eng := deletedRelEngine(t, setup)
	run := func(t *testing.T, stmt string) string {
		got, err := namedRows(eng, stmt, false)
		if err != nil {
			t.Errorf("%s\n\terror %v", stmt, err)
		}
		return got
	}
	var matched atomic.Int64
	t.Cleanup(func() { // after the parallel subtests
		if matched.Load() == 0 {
			t.Error("no path matched, so nothing was compared")
		}
	})
	for k, start := range starts {
		names := "a, e, p, s, v, m" // of the row
		if _, more, ok := strings.Cut(start[0], " AS "); ok {
			names += ", " + more
		} else if start[0] != "" {
			names += ", n"
		}
		t.Run(start[0]+start[1], func(t *testing.T) {
			t.Parallel()
			for i, position := range positions {
				for _, bounds := range []string{"*", "*0.."} {
					for j, clause := range clauses {
						if bounds != "*" && (i+j)%4 != 0 {
							continue // the form that may match an empty list: a sample
						}
						if (i+j+k+shift)%every != 0 {
							continue
						}
						statement := func(first, cond, p, s string) string {
							path := first + strings.NewReplacer("@", p+bounds, "#", s+bounds).Replace(position)
							return row + start[0] + strings.NewReplacer("%", path, "$", cond, "~", names).Replace(clause[0]+" "+clause[1])
						}
						stmt := statement(start[1], "true", "p", "s")
						got := run(t, stmt)
						where := start[2]
						if !strings.HasPrefix(got, "Integer 0|") {
							matched.Add(1)
						}
						if want := run(t, statement("(x)", where, "p", "s")); got != want {
							t.Errorf("%s\n\tgot            %s\n\twith WHERE %s  %s", stmt, got, where, want)
						}
						if (i+2*j)%3 != 0 {
							continue // a sample
						}
						where += " AND p = p2"
						if strings.Contains(position, "#") {
							where += " AND s = s2"
						}
						if want := run(t, statement("(x)", where, "p2", "s2")); got != want {
							t.Errorf("%s\n\tgot            %s\n\twith WHERE %s  %s", stmt, got, where, want)
						}
					}
				}
			}
		})
	}
}
