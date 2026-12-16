package cypher_test

// list_comprehension_null_source_3324_test.go — rmp #3324: a list
// comprehension over a null source returned [] instead of null.
//
// openCypher pins nodes(null) and relationships(null) to null (TCK
// expressions/path/Path1 [1], Path2 [3]); a comprehension over a null list is
// null-in/null-out, as in Neo4j's ExtractFunction and FilterFunction
// (NullInNullOutExpression). So [x IN nodes(p) | …] over the null path of an
// unmatched OPTIONAL MATCH is null, exactly as [x IN null | …] is.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func TestListComprehensionNullSource3324(t *testing.T) {
	t.Parallel()

	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (:A {k: 1})-[:R]->(:A {k: 2})")

	nullCases := []struct {
		name, query string
	}{
		{"bare", "RETURN [x IN null | x] AS v"},
		{"where", "RETURN [x IN null WHERE x > 0] AS v"},
		{"where and projection", "RETURN [x IN null WHERE x > 0 | x * 2] AS v"},
		{"projection only", "RETURN [x IN null | x * 2] AS v"},
		{"null path variable", "WITH null AS p RETURN [x IN nodes(p) | x] AS v"},
		{"optional path nodes",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:NOPE]->() RETURN [x IN nodes(p) | id(x)] AS v"},
		{"optional path relationships",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:NOPE]->() RETURN [x IN relationships(p) | type(x)] AS v"},
		{"optional var-length path nodes",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:NOPE*]->() RETURN [x IN nodes(p) WHERE x.k > 0 | x.k] AS v"},
		{"optional var-length relationship list",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH (a)-[r:NOPE*]->() RETURN [x IN r | type(x)] AS v"},
		{"optional shortest path nodes",
			"MATCH (a:A {k: 1}), (b:A {k: 2}) OPTIONAL MATCH p = shortestPath((a)-[:NOPE*]->(b)) RETURN [x IN nodes(p) | id(x)] AS v"},
		{"optional shortest path relationships",
			"MATCH (a:A {k: 1}), (b:A {k: 2}) OPTIONAL MATCH p = shortestPath((a)-[:NOPE*]->(b)) RETURN [x IN relationships(p) | type(x)] AS v"},
		{"nested in size", "RETURN size([x IN null | x]) AS v"},
		// A fixed-length path left unmatched for a bound anchor is null in
		// every expression, not its anchor node.
		{"optional path length",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:NOPE]->() RETURN length(p) AS v"},
		{"optional two-hop path second hop unmatched",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:R]->()-[:NOPE]->() RETURN [x IN nodes(p) | x.k] AS v"},
		{"optional path after WITH",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:NOPE]->() WITH p RETURN [x IN nodes(p) | x] AS v"},
	}
	for _, tc := range nullCases {
		t.Run(tc.name, func(t *testing.T) {
			if v := singleValue3040(t, eng, tc.query, "v"); !expr.IsNull(v) {
				t.Errorf("%s: got %v (%T), want null", tc.query, v, v)
			}
		})
	}

	// A non-null source keeps its list result: an empty list stays empty and a
	// matched OPTIONAL path yields its elements.
	listCases := []struct {
		name, query string
		want        int
	}{
		{"empty list", "RETURN [x IN [] | x] AS v", 0},
		{"filtered to empty", "RETURN [x IN [1, 2] WHERE x > 5] AS v", 0},
		{"matched optional path",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:R]->() RETURN [x IN nodes(p) | x.k] AS v", 2},
		{"matched optional relationship list",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH (a)-[r:R*]->() RETURN [x IN r | type(x)] AS v", 1},
		{"matched optional path relationships",
			"MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:R]->() RETURN [x IN relationships(p) | type(x)] AS v", 1},
	}
	for _, tc := range listCases {
		t.Run(tc.name, func(t *testing.T) {
			v := singleValue3040(t, eng, tc.query, "v")
			lv, ok := v.(expr.ListValue)
			if !ok || len(lv) != tc.want {
				t.Errorf("%s: got %v (%T), want a list of %d", tc.query, v, v, tc.want)
			}
		})
	}

	t.Run("unmatched optional path is null", func(t *testing.T) {
		q := "MATCH (a:A {k: 1}) OPTIONAL MATCH p = (a)-[:NOPE]->() RETURN p IS NULL AS v"
		if v := singleValue3040(t, eng, q, "v"); v != expr.BoolValue(true) {
			t.Errorf("%s: got %v (%T), want true", q, v, v)
		}
	})
}
