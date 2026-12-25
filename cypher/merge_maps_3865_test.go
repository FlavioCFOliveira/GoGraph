package cypher_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The property maps of a MERGE are evaluated in the order of their references, whatever
// end the pattern is written from (rmp #3865).
func TestMergeMapsReadBothWays_3865(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, append([]scopeCase{
		{query: "MERGE (a:N {k: b.k})-[:T]->(b:N {k: 7})<-[:T]-(c:N {k: b.k}) RETURN [a.k, b.k, c.k]", want: "[7, 7, 7]"},
		{query: "MERGE p = (a:N {k: b.k})-[:T]->(b:N {k: 7})<-[:T]-(c:N {k: b.k}) RETURN [n IN nodes(p) | n.k]", want: "[7, 7, 7]"},
		{query: "MERGE (a:N {k: 1})-[:T]->(b:N {k: a.k + c.k})-[:T]->(c:N {k: 5}) RETURN b.k", want: "6"},
		{query: "MERGE (a:N {k: c.k})-[:T]->(b:N {k: a.k + 1})-[:T]->(c:N {k: 5}) RETURN [a.k, b.k, c.k]", want: "[5, 6, 5]"},
		{query: "MERGE (a:N {k: b.k, j: 1})-[:T]->(b:N {k: 7}) RETURN [a.k, a.j]", want: "[7, 1]"},
		{query: "MERGE (a:N)-[r:T {w: c.k}]->(b:N)-[s:T {w: a.k}]->(c:N {k: 5}) RETURN [r.w, s.w]", err: "null"},
		{query: "MERGE (a:N {k: 1})-[r:T {w: c.k}]->(b:N)-[s:T {w: a.k}]->(c:N {k: 5}) RETURN [r.w, s.w]", want: "[5, 1]"},
		{query: "UNWIND [1, 2] AS i MERGE (a:N {k: b.k})-[:T]->(b:N {k: i})<-[:T]-(c:N {k: b.k + i}) RETURN collect([a.k, b.k, c.k])", want: "[[1, 1, 2], [2, 2, 4]]"},
		{query: "MATCH (b:B) MERGE (a:N {k: b.k})-[:T]->(b)<-[:T]-(c:N {k: a.k}) RETURN [a.k, c.k]", want: "[2, 2]"},
		{query: "MERGE (a:N {k: b.k})-[:T]->(b:N {k: 7})-[:T]->(a) RETURN [a.k, b.k]", want: "[7, 7]"},
		{query: "MERGE (a:N {k: b.k})-[:T]-(b:N {k: 7})-[:T]-(c:N {k: b.k}) RETURN [a.k, c.k]", want: "[7, 7]"},
		// A cycle has no order.
		{query: "MERGE (a:N {k: b.k})-[:T]->(b:N {k: a.k}) RETURN a.k", err: "UndefinedVariable"},
		{query: "MERGE (a:N {k: b.k})-[:T]->(b:N {k: c.k})<-[:T]-(c:N {k: a.k}) RETURN a.k", err: "UndefinedVariable"},
		{query: "MERGE (a:N {k: a.k})-[:T]->(b:N {k: 7}) RETURN a.k", err: "UndefinedVariable"},
	}, bothOrders("9",
		"MERGE p = (a:N {k: b.k + 1})-[:T]->(b:N {k: c.k + 1})<-[:T]-(c:N {k: 7}) RETURN a.k",
		"MERGE p = (c:N {k: 7})-[:T]->(b:N {k: c.k + 1})<-[:T]-(a:N {k: b.k + 1}) RETURN a.k")...))
}

// The search applies every map: MERGE finds what it created, and only that.
func TestMergeMapsReadBothWaysSearch_3865(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct{ graph, merge, nodes string }{
		{"", "MERGE (a:N {k: b.k})-[:T]->(b:N {k: 7})<-[:T]-(c:N {k: b.k})", "3"},
		{"", "MERGE (a:N {k: 1})-[:T]->(b:N {k: a.k + c.k})-[:T]->(c:N {k: 5})", "3"},
		{"", "MERGE (a:N {k: 1})-[:T {w: c.k}]->(b:N)-[:T {w: a.k}]->(c:N {k: 5})", "3"},
		{"", "MERGE (a:N {k: b.k})-[:T]-(b:N {k: 7})-[:T]-(c:N {k: b.k})", "3"},
		{"CREATE (:N {k: 8})-[:T]->(:N {k: 7})<-[:T]-(:N {k: 7})", "MERGE (a:N {k: b.k})-[:T]->(b:N {k: 7})<-[:T]-(c:N {k: b.k})", "6"},
		{"CREATE (:N {k: 7})-[:T]->(:N {k: 7})<-[:T]-(:N {k: 8})", "MERGE (a:N {k: b.k})-[:T]->(b:N {k: 7})<-[:T]-(c:N {k: b.k})", "6"},
		{"CREATE (:N {k: 1})-[:T {w: 4}]->(:N)-[:T {w: 1}]->(:N {k: 5})", "MERGE (a:N {k: 1})-[:T {w: c.k}]->(b:N)-[:T {w: a.k}]->(c:N {k: 5})", "6"},
	} {
		t.Run(c.graph+" "+c.merge, func(t *testing.T) {
			eng := newEngine3040(t)
			if c.graph != "" {
				mustRun3040(t, eng, c.graph)
			}
			mustRun3040(t, eng, c.merge)
			mustRun3040(t, eng, c.merge)
			if got := singleValue3040(t, eng, "MATCH (n:N) RETURN count(n) AS c", "c"); got.String() != c.nodes {
				t.Errorf("%s nodes, want %s", got, c.nodes)
			}
		})
	}
}
