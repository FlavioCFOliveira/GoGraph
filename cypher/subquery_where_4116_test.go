package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWrongConditionIsRefused_4116: a condition with a wrong name in it is refused wherever a
// condition can stand. In COUNT { pattern WHERE … } nothing read it: the name was null, the
// count 0, and `WHERE COUNT { … } = 0 DELETE n` deleted every node. Nor was a missing parameter
// seen there, or in reduce().
func TestWrongConditionIsRefused_4116(t *testing.T) {
	testfw.Begin(t)
	eng := deletedRelEngine(t, "CREATE (:A {v: 1})-[:R {i: 1}]->(:B {v: 2})-[:R {i: 2}]->(:C {v: 3})")
	forms := []string{
		"MATCH (n)-->(m) WHERE # RETURN n",
		"MATCH (n) OPTIONAL MATCH (n)-->(m) WHERE # RETURN n",
		"MATCH (n)-->(m) WITH n, m WHERE # RETURN n",
		"MATCH (n) RETURN COUNT { (n)-->(m) WHERE # } AS x",
		"MATCH (n) RETURN COUNT { MATCH (n)-->(m) WHERE # } AS x",
		"MATCH (n) RETURN EXISTS { (n)-->(m) WHERE # } AS x",
		"MATCH (n) RETURN EXISTS { MATCH (n)-->(m) WHERE # } AS x",
		"MATCH (n) RETURN COLLECT { MATCH (n)-->(m) WHERE # RETURN m.v } AS x",
		"MATCH (n) RETURN [(n)-->(m) WHERE # | m.v] AS x",
		"MATCH (n) RETURN [m IN [n] WHERE # | m.v] AS x",
		"MATCH (n) RETURN any(m IN [n] WHERE #) AS x",
		"MATCH (n) CALL { WITH n MATCH (n)-->(m) WHERE # RETURN count(m) AS c } RETURN c",
		"MATCH p = shortestPath((n:A)-[*]->(m:C)) WHERE # AND length(p) > 0 RETURN n",
		"MATCH (n)-->(m) WHERE COUNT { (m)-->(o) WHERE # } = 0 DETACH DELETE n",
		"MATCH (n)-->(m) RETURN reduce(s = 0, x IN [m] | CASE WHEN # THEN 1 ELSE 0 END) AS x",
	}
	for _, c := range [][2]string{
		{"zz.v = 2", "UndefinedVariable"},
		{"m.v = 2 OR zz IS NULL", "UndefinedVariable"},
		{"m.v = $nope", "nope"},
		{"nofunction(m.v)", "UnknownFunction"},
		{"max(m.v) = 1", "InvalidAggregation"},
	} {
		for _, form := range forms {
			stmt := strings.Replace(form, "#", c[0], 1)
			if msg, rows := evalErrorOf(t, eng, stmt); !strings.Contains(msg, c[1]) {
				t.Errorf("%s: error %q, rows %v, want %s", stmt, msg, rows, c[1])
			}
		}
	}
	if msg, rows := evalErrorOf(t, eng, "MATCH (n) RETURN count(n)"); msg != "" || len(rows) != 1 || rows[0] != "3" {
		t.Errorf("after the refused statements: error %q, count %v, want 3", msg, rows)
	}
}
