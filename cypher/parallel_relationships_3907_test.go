package cypher_test

// parallel_relationships_3907_test.go — a write names one relationship, not a pair of
// nodes (rmp #3907), and a whole-entity SET names an entity, not an integer (rmp #3908).
//
// Layer: short.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// twinRelSetup has two relationships from (:A) to (:B); twinRelMatch names each. The
// handles of the relationships are the ids of the nodes too.
const (
	twinRelSetup = "CREATE (a:A {i: 0, k: 1}), (b:B {i: 1, k: 2}), (a)-[:R {i: 1, k: 3}]->(b), (a)-[:R {i: 2, k: 4, q: 9}]->(b)"
	twinRelMatch = "MATCH (a:A)-[o:R {i: 1}]->(b:B), (a)-[c:R {i: 2}]->(b) "
)

// twinRelState returns the properties i, k, q and z of the nodes and of the relationships.
func twinRelState(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	nodes := projectionRows(t, eng, "MATCH (n) RETURN [n.i, n.k, n.q, n.z] AS p")
	rels := projectionRows(t, eng, "MATCH ()-[r]->() RETURN [r.i, r.k, r.q, r.z] AS p")
	slices.Sort(nodes)
	slices.Sort(rels)
	return strings.ReplaceAll(strings.Join(nodes, " ")+" / "+strings.Join(rels, " "), ", null", "")
}

// firstCells runs stmt with params and returns its rows, in order.
func firstCells(eng *cypher.Engine, stmt string, params map[string]any) (string, error) {
	res, err := eng.RunAny(context.Background(), stmt, params)
	if err != nil {
		return "", err
	}
	var rows []string
	for res.Next() {
		rows = append(rows, res.ValueAt(0).String())
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	slices.Sort(rows)
	return strings.Join(rows, " "), err
}

func TestWritesNameOneRelationship_3907(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		same    = "[0, 1] [1, 2] / [1, 3] [2, 4, 9]"
		copied  = "[0, 1] [2, 4, 9] / [1, 3] [2, 4, 9]" // b holds the properties of c
		created = "[0, 1] [1, 2] [2, 4, 9] / [1, 3] [2, 4, 9]"
		deleted = "[0, 1] [1, 2] / [1, 3]"

		access = "DeletedEntityAccess"
		noType = "TypeError: SET"
		noEnt  = "InvalidArgumentType: SET and REMOVE require"
	)
	for _, c := range [][3]string{ // statement, state after it, error
		// A relationship is copied from as itself.
		{"MERGE (m:M {i: 9}) ON CREATE SET m = c", created},
		{"MERGE (m:B {i: 1}) ON MATCH SET m = c", copied},
		{"MERGE (m:B {i: 1}) ON MATCH SET m += c", copied},
		{"MERGE (m:M {i: 9}) ON CREATE SET b = c, m += c", "[0, 1] [2, 4, 9] [2, 4, 9] / [1, 3] [2, 4, 9]"},
		{"MERGE (a)-[:R {i: 1}]->(m:B) ON MATCH SET m = c", copied},
		{"MERGE (a)-[m:R {i: 1}]->(b) ON MATCH SET b = c", copied},
		{"MERGE (a)-[m:R {i: 1}]->(b) ON MATCH SET m = c", "[0, 1] [1, 2] / [2, 4, 9] [2, 4, 9]"},
		{"MERGE (a)-[m:N]->(b) ON CREATE SET m += c", "[0, 1] [1, 2] / [1, 3] [2, 4, 9] [2, 4, 9]"},
		{"WITH b, c MERGE (m:B {i: 1}) ON MATCH SET m = c", copied},
		{"WITH b, [c] AS cs FOREACH (y IN cs | MERGE (m:B {i: 1}) ON MATCH SET m = y)", copied},
		{"SET b = c", copied},
		{"WITH b, [c] AS cs SET b = cs[0]", copied},
		{"MATCH (b)-[d:R {i: 2}]-(a) MERGE (m:B {i: 1}) ON MATCH SET m = d", copied},

		// A write to a deleted relationship reaches no other.
		{"DELETE c SET c.k = 100", deleted},
		{"DELETE c SET c.k = null", deleted},
		{"DELETE c SET c += {k: 100}", deleted},
		{"DELETE c SET c = {k: 100}", deleted},
		{"DELETE c SET c = {}", deleted},
		{"DELETE c REMOVE c.k", deleted},
		{"DELETE c WITH c SET c.k = 100", deleted},
		{"DELETE c FOREACH (y IN [c] | SET y.k = 100)", deleted},
		{"DELETE c MERGE (m:B {i: 1}) ON MATCH SET c.k = 100", deleted},
		{"DELETE c MERGE (m:B {i: 1}) ON MATCH SET c += {k: 100}", deleted},
		{"DELETE c MERGE (a)-[m:R {i: 1}]->(b) ON MATCH SET c.k = 100", deleted},

		// Nor is another copied from in its place.
		{"DELETE c SET b = c", same, access},
		{"DELETE c SET o += c", same, access},
		{"DELETE c WITH b, c SET b += c", same, access},
		{"DELETE c MERGE (m:B {i: 1}) ON MATCH SET m = c", same, access},
		{"DELETE c MERGE (a)-[m:R {i: 1}]->(b) ON MATCH SET m += c", same, access},

		// An integer is no entity, whatever node has it for an id.
		{"UNWIND [2] AS n SET a = n", same, noType},
		{"UNWIND [2] AS n SET o += n", same, noType},
		{"WITH a, 'x' AS n SET a = n", same, noType},
		{"WITH a, [1] AS n SET a = n", same, noType},
		{"FOREACH (n IN [2] | SET a = n)", same, noType},
		{"UNWIND [2] AS n MERGE (a)-[m:R {i: 1}]->(b) ON MATCH SET m = n", same, noType},
		{"UNWIND [2] AS n MERGE (m:B {i: 1}) ON MATCH SET n += {k: 100}", same, noEnt},
		{"UNWIND [2] AS n MERGE (m:B {i: 1}) ON MATCH SET n:X", same, noEnt},
		{"UNWIND [2] AS n MERGE (a)-[:R {i: 1}]->(m:B) ON MATCH SET n = {k: 100}", same, noEnt},
		{"WITH a.k + 1 AS n, count(*) AS s SET n += {k: 100}", same, noEnt},
		{"UNWIND [2] AS n MERGE (m:B {i: 1}) ON CREATE SET n += {k: 100}", same}, // does not run
		{"WITH collect(b) AS bs UNWIND bs AS n MERGE (m:A) ON MATCH SET n += {q: 1}, m.z = n.k", "[0, 1, 2] [1, 2, 1] / [1, 3] [2, 4, 9]"},
	} {
		part := cypher.NewScope(t)
		eng := deletedRelEngine(part, twinRelSetup)
		_, err := firstCells(eng, twinRelMatch+c[0], nil)
		if (err == nil) != (c[2] == "") || err != nil && !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%s\n\terror %v, want %q", c[0], err, c[2])
		}
		if got := twinRelState(t, eng); got != c[1] {
			t.Errorf("%s\n\tgot  %s\n\twant %s", c[0], got, c[1])
		}
		part.End()
	}
}
