package exec_test

// paged_shortest_path_tree_bench_test.go — the reduced reproduction of
// portalbase Q087 (rmp #3584): one buyer's shortestPath to every Entity, which
// the paged operator answered with one BFS per Entity before the source tree.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// q087 is portalbase Q087 verbatim (bench/perf/tasks/portalbase/questions_f.go).
const q087 = `MATCH (b:Entity {key: $buyer})
MATCH p = shortestPath((b)-[:AWARDED_BY|AWARDED_TO*..6]-(x:Entity))
WHERE x <> b
RETURN length(p) / 2 AS contractHops, count(x) AS entities
ORDER BY contractHops`

// q087Engine builds entities Entity nodes and contracts Contract nodes; contract
// c is AWARDED_BY buyer c mod buyers and AWARDED_TO supplier
// buyers + (c·7919 mod (entities-buyers)). With entities-buyers a prime not
// dividing buyers the two residues are independent, so buyers share suppliers
// and the graph is one component.
func q087Engine(tb testing.TB, entities, contracts, buyers int) *cypher.Engine {
	tb.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(tb))
	tb.Cleanup(func() { _ = eng.Close() })
	ctx := context.Background()
	for _, q := range []string{
		`CREATE INDEX FOR (e:Entity) ON (e.key)`,
		fmt.Sprintf(`UNWIND range(0, %d) AS i CREATE (:Entity {key: i})`, entities-1),
		fmt.Sprintf(`UNWIND range(0, %d) AS c
MATCH (b:Entity {key: c %% %d}), (s:Entity {key: %d + (c * 7919) %% %d})
CREATE (k:Contract)-[:AWARDED_BY]->(b), (k)-[:AWARDED_TO]->(s)`,
			contracts-1, buyers, buyers, entities-buyers),
	} {
		res, err := eng.RunAny(ctx, q, nil)
		if err != nil {
			tb.Fatalf("%s: %v", q, err)
		}
		if err := res.Close(); err != nil {
			tb.Fatalf("%s: close: %v", q, err)
		}
	}
	return eng
}

// runQ087 runs Q087 for buyer and returns its rows rendered as text.
func runQ087(tb testing.TB, eng *cypher.Engine, buyer int64) string {
	tb.Helper()
	res, err := eng.Run(context.Background(), q087, map[string]expr.Value{"buyer": expr.IntegerValue(buyer)})
	if err != nil {
		tb.Fatalf("Q087: %v", err)
	}
	var sb strings.Builder
	for res.Next() {
		fmt.Fprintf(&sb, "%v;", res.Record())
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("Q087 rows: %v", err)
	}
	if err := res.Close(); err != nil {
		tb.Fatalf("Q087 close: %v", err)
	}
	return sb.String()
}

// BenchmarkPagedShortestPathQ087 runs Q087 over 1,003 entities (50 buyers,
// 953 suppliers) and 6,000 contracts: 1,003 shortestPath rows sharing one
// source.
func BenchmarkPagedShortestPathQ087(b *testing.B) {
	eng := q087Engine(b, 1003, 6000, 50)
	b.Logf("Q087 rows: %s", runQ087(b, eng, 7))
	b.ReportAllocs()
	for b.Loop() {
		runQ087(b, eng, 7)
	}
}
