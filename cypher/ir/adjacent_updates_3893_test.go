package ir_test

import (
	"regexp"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// An Eager separates two updating clauses when they can meet on one entity, and only
// then: a statement that writes many rows without a conflict keeps streaming (rmp #3893).
func TestEagerBetweenUpdates_3893(t *testing.T) {
	testfw.Begin(t)
	eager := regexp.MustCompile(`\bEager\b`)
	for _, c := range []struct {
		query string
		want  int
	}{
		// No conflict.
		{"MATCH (v)-->(u) SET v.a = 1 SET u.b = 2", 0},
		{"MATCH (v)-->(u) SET v:X SET u:Y", 0},
		{"MATCH (v)-->(u) SET v.a = 1 SET v.a = 2", 0},
		{"MATCH (v)-->(u) SET v.a = 1 REMOVE v.a", 0},
		{"MATCH (v)-[r]->(u) SET v.a = 1 SET r.a = 2", 0},
		{"MATCH (n:P) SET n.a = 1 SET n.b = n.a SET n.a = 3", 0},
		{"MATCH (n:P) SET n += {a: 1} SET n = {b: 2} SET n.c = n.b", 0},
		{"MATCH (n:P) SET n.a = 1 DETACH DELETE n", 0},
		{"UNWIND range(1, 9) AS i CREATE (n:P {k: i}) SET n.a = i SET n.b = n.a SET n:Q", 0},
		{"UNWIND $rows AS row CREATE (n:P) SET n += row SET n:Q", 0},
		{"UNWIND $rows AS row MATCH (n:P {k: row.k}) SET n.a = row.a CREATE (:Log {a: row.a})", 0},
		{"UNWIND $rows AS row MATCH (n:P {k: row.k}) SET n.a = row.a SET n.b = row.a", 0},
		{"UNWIND $rows AS row WITH row.k AS k, row MATCH (n:P {k: k}) SET n.a = row.a SET n.b = k + row.a", 0},
		{"UNWIND $rows AS row MATCH (v:P {k: row.a}), (u:P {k: row.b}) CREATE (v)-[r:R]->(u) SET r.x = row.c SET r.y = row.d", 0},
		{"MATCH (v)-[r]->(u) DELETE r CREATE (v)-[:NEW]->(u)", 0},
		{"MATCH (v)-[r]->(u) CREATE (v)-[:NEW]->(u) DELETE r", 0},
		{"MATCH (v)-[r]->(u) DELETE r SET v.a = 1", 0},
		{"CREATE (v)-[:R]->(u) SET v.a = 1 SET u.a = 2 DETACH DELETE v", 0},
		{"MATCH (v)-->(u) WITH v, u LIMIT 1 SET v.a = 1 SET u.a = 2", 0},
		{"MATCH (v)-->(u) FOREACH (x IN [v, u] | SET x.a = 1 SET v.a = 2)", 0},
		// A new name for the same variable, and an old one for another.
		{"MATCH (n:P) SET n.a = 1 WITH n AS m SET m.a = 2 SET m.b = m.a", 0},
		{"MATCH (v)-[r]->(u) WITH r AS v, u AS r SET v.a = 1 SET r.a = 2", 0},
		{"UNWIND $rows AS row CREATE (c) WITH c AS d, row SET d.a = row.x SET d.b = d.a", 0},
		{"MATCH (v)-[r]->(u) WITH v AS r, u SET r.a = 1 SET u.a = 2", 1},
		{"MATCH (n:P)-->(m) WITH m AS n SET n.a = 1 SET n.b = n.a", 1},
		// A conflict.
		{"MATCH (v)-->(u) SET v.a = 1 SET u.a = 2", 1},
		{"MATCH (v)-->(u) SET v.a = 1 SET u.a = 2 SET v.a = 3", 2},
		{"MATCH (v)-->(u) SET v:X REMOVE u:X", 1},
		{"MATCH (v)-->(u) SET v += {a: 1} SET u.b = 2", 1},
		{"MATCH (v)-->(u) SET v.a = 1 SET v += u.m", 1},
		{"MATCH (v)-->(u) SET v.a = 1 SET u.b = v.a", 1},
		{"MATCH (v)-->(u) SET v.a = 1 CREATE (:Q {k: u.a})", 1},
		{"MATCH (v)-->(u) SET v.a = 1 DETACH DELETE u", 1},
		{"MATCH (v)-->(u) CREATE (v)-[:NEW]->(:Q) DETACH DELETE u", 1},
		{"MATCH (v)-[r]->(u) DETACH DELETE v SET r.a = 1", 1},
		{"MATCH (v)-->(u) FOREACH (x IN [v] | SET x.a = 1) SET u.a = 2", 1},
		{"MATCH (v)-->(u) SET v.a = 1 FOREACH (x IN [u] | SET x.a = 2)", 1},
		{"MATCH (v)-->(u) CALL { WITH v SET v.a = 1 } SET u.a = 2", 1},
		{"UNWIND $rows AS row MATCH (v:P {k: row.x}), (u:P {k: row.y}) SET v.a = 1 SET u.a = 2", 1},
	} {
		q, err := parser.Parse(c.query)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		plan, err := ir.FromAST(q)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		if got := len(eager.FindAllString(ir.Explain(plan), -1)); got != c.want {
			t.Errorf("%s: %d Eager, want %d\n%s", c.query, got, c.want, ir.Explain(plan))
		}
	}
}
