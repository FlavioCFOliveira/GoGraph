package cypher_test

// ungrouped_names_3881_test.go — what stands beside an aggregate reads grouping keys and
// its own variables only (rmp #3881). The table crosses the construct that reads a
// variable, what is grouped, and the clause.
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestUngroupedNames_3881(t *testing.T) {
	testfw.Begin(t).Parallel()
	// The node with k = 1 has two outgoing relationships, the one with k = 2 has one.
	eng := deletedRelEngine(t, "CREATE (a {k: 1, j: 5})-[:R]->(b {k: 2, j: 5}), (b)-[:S]->(a), (a)-[:S]->(b)")

	// wants are the values for the two nodes, one row each. The construct reads the node
	// a, or no more than its property k.
	type construct struct {
		text  string
		wants [2]string
		node  bool
	}
	constructs := []construct{
		{"COUNT { (a)-->() }", [2]string{"2", "1"}, true},
		{"COUNT { MATCH (a)-->(m) }", [2]string{"2", "1"}, true},
		{"COUNT { MATCH (a)-->(m) RETURN count(m) AS q }", [2]string{"1", "1"}, true},
		{"COUNT { MATCH (m) WHERE EXISTS { (a)-->(m) } }", [2]string{"1", "1"}, true},
		{"CASE WHEN EXISTS { (a)-[:R]->() } THEN 1 ELSE 0 END", [2]string{"1", "0"}, true},
		{"CASE WHEN exists((a)-[:R]->()) THEN 1 ELSE 0 END", [2]string{"1", "0"}, true},
		{"size(COLLECT { MATCH (a)-->(m) RETURN m.k })", [2]string{"2", "1"}, true},
		{"size([(a)-->(m) | m.k])", [2]string{"2", "1"}, true},
		{"[x IN [0] | COUNT { (a)-->() } + x][0]", [2]string{"2", "1"}, true},
		{"reduce(s = 0, x IN [a, a] | s + x.k)", [2]string{"2", "4"}, true},
		{"size([a][0..1])", [2]string{"1", "1"}, true},

		{"a.k", [2]string{"1", "2"}, false},
		{"[7, 8, 9][a.k]", [2]string{"8", "9"}, false},
		{"size([7, 8, 9][0..a.k])", [2]string{"1", "2"}, false},
		{"{m: a.k}.m", [2]string{"1", "2"}, false},
		{"[x IN [1] | x + a.k][0]", [2]string{"2", "3"}, false},
		{"size([x IN [1, 2] WHERE x <= a.k])", [2]string{"1", "2"}, false},
		{"reduce(s = 0, x IN [1, 1] | s + a.k)", [2]string{"2", "4"}, false},
		{"COUNT { MATCH (m) WHERE m.k <= a.k }", [2]string{"1", "2"}, false},
		{"COUNT { MATCH (m {k: a.k})-->() }", [2]string{"2", "1"}, false},
		{"[x IN [1] | COUNT { MATCH (m) WHERE m.k = a.k + x }][0]", [2]string{"1", "0"}, false},
		{"COLLECT { MATCH (m) WHERE m.k = a.k RETURN m.k + a.k }[0]", [2]string{"2", "4"}, false},
		{"size([(m)-->() WHERE m.k = a.k | m])", [2]string{"2", "1"}, false},
		{"CASE WHEN any(x IN [1] WHERE x = a.k) THEN 1 ELSE 0 END", [2]string{"1", "0"}, false},
	}
	const (
		groupsNode = iota
		groupsProperty
		groupsNothing
	)
	clauses := []struct {
		text   string // # is the construct
		groups int
	}{
		{"MATCH (a) RETURN a.k AS k, a, # + 10 * count(*) AS c ORDER BY k", groupsNode},
		{"MATCH (a) RETURN a.k AS k, a AS z, # + 10 * count(*) AS c ORDER BY k", groupsNode},
		{"MATCH (a) RETURN a.k AS k, a AS z, # + 10 * count(*) AS a ORDER BY k", groupsNode},
		{"MATCH (a) WITH a.k AS k, a AS z, # + 10 * count(*) AS c RETURN k, z, c ORDER BY k", groupsNode},
		{"MATCH (a) RETURN a.k AS k, 0 AS z, # + 10 * count(*) AS c ORDER BY k", groupsProperty},
		{"MATCH (a) RETURN a.k AS k, 0 AS a, # + 10 * count(*) AS c ORDER BY k", groupsProperty},
		{"MATCH (a) WITH a.k AS k, # + 10 * count(*) AS c RETURN k, 0 AS z, c ORDER BY k", groupsProperty},
		{"MATCH (a) RETURN # + 10 * count(*) AS c", groupsNothing},
		{"MATCH (a) RETURN a.j AS a, # + 10 * count(*) AS c", groupsNothing},
		{"MATCH (a) RETURN a.j AS k, # + 10 * count(*) AS c", groupsNothing},
		{"MATCH (a)-->(b) RETURN b AS a, # + 10 * count(*) AS c", groupsNothing},
		{"MATCH (a) WITH # + 10 * count(*) AS c RETURN c", groupsNothing},
		{"MATCH (a) RETURN a.j AS k, count(*) AS c ORDER BY # + count(*)", groupsNothing},
	}
	for _, cl := range clauses {
		t.Run(cl.text, func(t *testing.T) {
			t.Parallel()
			for _, c := range constructs {
				stmt := strings.Replace(cl.text, "#", c.text, 1)
				if cl.groups == groupsNothing || cl.groups == groupsProperty && c.node {
					checkUngrouped(t, stmt, func() (string, error) { return namedRows(eng, stmt, false) })
					continue
				}
				got, err := namedRows(eng, stmt, false)
				rows := strings.Split(got, " ; ")
				ok := err == nil && len(rows) == 2
				for i := range rows {
					ok = ok && strings.HasPrefix(rows[i], "Integer "+[]string{"1", "2"}[min(i, 1)]+"|") &&
						strings.HasSuffix(rows[i], "|Integer 1"+c.wants[min(i, 1)])
				}
				if !ok {
					t.Errorf("%s\n got %s, error %v\nwant values 10 + %v", stmt, got, err, c.wants)
				}
			}
		})
	}
}

// checkUngrouped fails unless run is refused for an ungrouped variable. In a sort key
// after an aggregation that variable is also undefined, and that violation is the one
// named (TCK WithOrderBy4 [13]), except in a subquery, where the name is a new variable.
func checkUngrouped(t *testing.T, stmt string, run func() (string, error)) {
	t.Helper()
	got, err := run()
	inSortKey := strings.Contains(stmt, "ORDER BY") && !strings.HasSuffix(stmt, "ORDER BY k")
	if err == nil || !strings.Contains(err.Error(), "AMBIGUOUS_AGGREGATION_EXPRESSION") &&
		(!inSortKey || !strings.Contains(err.Error(), "UNDEFINED_VAR")) {
		t.Errorf("%s\n got %s, error %v\nwant a refusal of the ungrouped variable", stmt, got, err)
	}
}

// TestOwnNamesBesideAggregate_3881 covers the variables that are no reference to the row:
// those the construct binds, and those inside the aggregate.
func TestOwnNamesBesideAggregate_3881(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	for _, c := range [][2]string{
		{"MATCH (a) RETURN size([a IN [1, 2] | a + 1]) + count(*) AS c", "Integer 4"},
		{"MATCH (a) RETURN reduce(a = 0, x IN [1] | a + x) + count(*) AS c", "Integer 3"},
		{"MATCH (a) RETURN reduce(s = 0, a IN [1] | s + a) + count(*) AS c", "Integer 3"},
		{"MATCH (a) RETURN COUNT { MATCH (m) WHERE m.k = 1 } + count(*) AS c", "Integer 3"},
		{"MATCH (a) RETURN COUNT { MATCH (m) RETURN count(m) AS q } + count(*) AS c", "Integer 3"},
		{"MATCH (a) RETURN size([(m)-[r:R]->(o) | r.w]) + count(a.k) AS c", "Integer 3"},
		{"MATCH (a) RETURN size([x IN collect(a.k) WHERE x > 0 | x]) + count(*) AS c", "Integer 4"},
		{"MATCH (a) RETURN reduce(s = 0, x IN collect(a.k) | s + x) + count(*) AS c", "Integer 5"},
		{"MATCH (a) RETURN 1 + count(CASE WHEN COUNT { (a)-->() } = 1 THEN 1 END) AS c", "Integer 3"},
		{"MATCH (a) RETURN a.k AS y, count(*) AS c ORDER BY y + count(*) DESC", "Integer 2|Integer 1 ; Integer 1|Integer 1"},
		{"MATCH (a) RETURN a, a {.k, c: count(*)} AS c ORDER BY a.k", namesA + "|{c=Integer 1,k=Integer 1} ; " + namesB + "|{c=Integer 1,k=Integer 2}"},
		{"MATCH (a) WITH a AS x, a {.k, n: 1 + count(*)} AS a RETURN x.k AS k, a ORDER BY k", "Integer 1|{k=Integer 1,n=Integer 2} ; Integer 2|{k=Integer 2,n=Integer 2}"},
		{"WITH {b: {c: 3, d: 4}, e: 5} AS a RETURN a.b.c AS x, a.e AS y, COUNT { MATCH (m) WHERE m.k < a.b.c AND a.e = 5 } + count(*) AS c", "Integer 3|Integer 5|Integer 3"},
		{"WITH {b: {c: 3, d: 4}} AS a RETURN a.b.c AS x, a.b AS y, COUNT { MATCH (m) WHERE m.k < a.b.d } + count(*) AS c", "Integer 3|{c=Integer 3,d=Integer 4}|Integer 3"},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			checkShapes(t, eng, c[0], c[1])
		})
	}
	for _, stmt := range []string{
		"MATCH (a) RETURN a {.k, c: count(*)} AS c",
		"MATCH (a) RETURN a:A AND count(*) > 0 AS c",
		"MATCH (a) RETURN a.k AS k, a.j + count(*) AS c",
		"MATCH (a)-->(b) RETURN a AS b, b.k + count(*) AS c",
		"MATCH (a) RETURN a.k AS k, COUNT { MATCH (m) WHERE m.k = a.k AND m.k = a.j } + count(*) AS c",
	} {
		t.Run(stmt, func(t *testing.T) {
			t.Parallel()
			checkUngrouped(t, stmt, func() (string, error) { return namedRows(eng, stmt, true) })
		})
	}
}
