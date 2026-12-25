package cypher

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWalkGaps_4118 pins the answers that were wrong because a walk left out a kind of
// expression. want is the rows, or a part of the error.
func TestWalkGaps_4118(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	for _, stmt := range []string{
		"CREATE (:N {v: 1}), (:N {v: 2}), (:N {v: 3}), (:N {v: 4})",
		"UNWIND range(1, 100) AS i CREATE (:A {v: i})-[:R]->(:B {v: i})",
		"UNWIND range(1, 3) AS i CREATE (:X {v: i})-[:S]->(:Y {v: i})-[:T]->(:Z {v: i})",
	} {
		if err := drainAll(e.RunInTx(t.Context(), stmt, nil)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ stmt, want string }{
		// The aggregate below a label test.
		{"MATCH (a:N {v: 1}) MATCH (m:N) RETURN a.v AS k, a, [a, a, a, null][count(m) - 1]:N AS x", "[1|(node#1)|null|]"},
		{"MATCH (n:N) RETURN head(collect(n)):N AS x", "[true|]"},
		// The aggregate in an aggregate, the call of rand() in an aggregate.
		{"MATCH (n:N) RETURN [x IN collect(count(n)) | x] AS x", "NestedAggregation"},
		{"MATCH (n:N) RETURN any(x IN collect(count(n)) WHERE x > 3) AS x", "NestedAggregation"},
		{"MATCH (n:N) RETURN count([x IN [1] | rand()]) AS x", "inside an aggregate function"},
		{"MATCH (n:N) RETURN count(n {.v, r: rand()}) AS x", "inside an aggregate function"},
		// The variable where there is no row, and the names that are no such variable.
		{"MATCH (n:N) RETURN n.v AS v LIMIT CASE WHEN n.v IS NOT NULL THEN 1 ELSE 3 END", "InvalidArgumentType"},
		{"MATCH (n:N) RETURN n.v AS v SKIP size([x IN [1, 2] WHERE n.v IS NULL])", "InvalidArgumentType"},
		{"MATCH (n:N) RETURN n.v AS v LIMIT COUNT { (n)-->() }", "InvalidArgumentType"},
		{"MATCH (n:N) RETURN n.v AS v ORDER BY v LIMIT size([n IN [1, 2] WHERE n > 1])", "[1|]"},
		{"MATCH (n:N) RETURN n.v AS v ORDER BY v LIMIT {n: 2}.n", "[1| 2|]"},
		{"MATCH (n:N) RETURN n.v AS v ORDER BY v SKIP toInteger({r: rand()}.r) LIMIT 1", "[1|]"},
		{"MATCH (n:N) WITH n, 0.0 AS p RETURN percentileDisc(n.v, CASE WHEN p = 0.0 THEN 0.0 ELSE 1.0 END) AS x", "NumberOutOfRange"},
		{"MATCH (n:N) RETURN percentileDisc(n.v, [n IN [0.0] | n][0]) AS x", "[1|]"},
		// The sides of a join, of which one reads both arms.
		{"MATCH (a:A), (b:B) WHERE a.v + b.v = b.v * 2 RETURN count(*) AS x", "[100|]"},
		{"MATCH (a:A), (b:B) WHERE a.v + [b.v][0] = b.v * 2 RETURN count(*) AS x", "[100|]"},
		{"MATCH (a:A), (b:B) WHERE a.v + {k: b.v}.k = b.v * 2 RETURN count(*) AS x", "[100|]"},
		{"MATCH (a:A), (b:B) WHERE a.v + COUNT { (b)<--() } = b.v + 1 RETURN count(*) AS x", "[100|]"},
		{"MATCH (a:A), (b:B) WHERE a.v + size([(b)<--(z) | z]) = b.v + 1 RETURN count(*) AS x", "[100|]"},
		{"MATCH (a:A), (b:B) WHERE (a.v > 0 AND (a)-->(b)) = (b.v > 0) RETURN count(*) AS x", "[100|]"},
		// The filters that a hint moves.
		{"MATCH (a:X)-[:S]->(b:Y)-[:T]->(c:Z) USING JOIN ON b WHERE c.v = COUNT { (a)-->() } RETURN c.v AS x", "[1|]"},
		{"MATCH (a:X)-[:S]->(b:Y)-[:T]->(c:Z) USING JOIN ON b WHERE c.v > 0 AND c.v + size([(a)-[:S]->(q) | q]) = 2 RETURN c.v AS x", "[1|]"},
		{"MATCH (a:X)-[:S]->(b:Y)-[:T]->(c:Z) USING SCAN c:Z WHERE c.v = COUNT { (a)-->() } RETURN c.v AS x", "[1|]"},
	} {
		rows, err := answerOf(t, e, c.stmt)
		if got := fmt.Sprint(rows); err == nil && got != c.want || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s\n gives %v, %v; want %s", c.stmt, rows, err, c.want)
		}
	}
}
