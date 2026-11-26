package audit352_test

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// TestLogPlans records the physical plan of every shape this harness
// measures. Attribution of a benchmark delta to an operator is only valid
// if the operator is actually in the plan, so the plans are captured in the
// same session and the same binary as the numbers.
func TestLogPlans(t *testing.T) {
	engine := cypher.NewEngine(benchGraph)
	log := func(name, q string) {
		p, err := engine.Explain(q, nil)
		if err != nil {
			t.Fatalf("Explain(%q): %v", q, err)
		}
		t.Logf("--- %s\n%s\n%s", name, q, p)
	}
	for _, pct := range selectivityPcts {
		log("sweep_largeint", shipQuery(pct, "p.salary"))
	}
	for _, s := range projectionShapes {
		log("shape_"+s.name, s.query)
	}
}

// profileShapeQueries are the headline shapes whose PROFILE output
// TestProfileShapes captures.
var profileShapeQueries = []string{
	`MATCH (p:Person) RETURN count(*) AS c`,
	`MATCH (p:Person) RETURN p.salary`,
	`MATCH (p:Person) RETURN p`,
	`MATCH (p:Person) RETURN p.firstName, p.age, p.salary, p.bucket`,
	`MATCH (p:Person) WHERE p.bucket < 5 RETURN p.salary`,
	`MATCH (p:Person) WHERE p.bucket < 100 RETURN p.salary`,
	`MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN count(*) AS c`,
	`MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN b.salary`,
	`MATCH (p:Person) RETURN p.firstName ORDER BY p.salary LIMIT 10`,
	`MATCH (p:Person) RETURN p.firstName ORDER BY p.salary SKIP 0 LIMIT 10`,
}

// TestProfileShapes captures the engine's own per-operator PROFILE output
// for the headline shapes. This is instrumented attribution (it has its own
// observer overhead) and is used only to form hypotheses that a pprof
// profile then confirms independently.
//
// Layer: soak. It logs and asserts nothing beyond what
// TestProfileShapesSucceed checks in the short layer.
func TestProfileShapes(t *testing.T) {
	testlayers.RequireSoak(t)
	engine := cypher.NewEngine(benchGraph)
	for _, q := range profileShapeQueries {
		s, err := engine.Profile(t.Context(), q, nil)
		if err != nil {
			t.Fatalf("Profile(%q): %v", q, err)
		}
		t.Logf("--- %s\n%s", q, s)
	}
}

// TestProfileShapesSucceed is the correctness check TestProfileShapes
// carries, on a graph of the fixture's shape small enough for the short
// layer: PROFILE of every headline shape returns without error.
func TestProfileShapesSucceed(t *testing.T) {
	engine := cypher.NewEngine(smallPersonGraph(smallShapeNodes))
	for _, q := range profileShapeQueries {
		if _, err := engine.Profile(t.Context(), q, nil); err != nil {
			t.Fatalf("Profile(%q): %v", q, err)
		}
	}
}

// smallShapeNodes is the node count of the short-layer shape graph.
const smallShapeNodes = 64

// TestHeadlineShapesRunOnSmallGraph is the short-layer execution check of the
// projection, pagination and expand shapes: each must run to completion without
// error on a graph of the fixture's shape. The row-count reports over the
// 120 000-node fixture (TestProjectionShapeRowCounts, TestPaginationRowCounts,
// TestExpandShapeRowCounts) are soak-layer.
func TestHeadlineShapesRunOnSmallGraph(t *testing.T) {
	engine := cypher.NewEngine(smallPersonGraph(smallShapeNodes))
	queries := make([]string, 0, len(projectionShapes)+len(paginationShapes)+len(expandShapes))
	for _, s := range projectionShapes {
		queries = append(queries, s.query)
	}
	for _, s := range paginationShapes {
		queries = append(queries, s.query)
	}
	for _, s := range expandShapes {
		queries = append(queries, s.query)
	}
	for _, q := range queries {
		countRows(t, engine, q)
	}
}

// smallPersonGraph builds an n-node graph of the benchmark fixture's shape:
// :Person nodes carrying firstName, age, salary and bucket, and a :KNOWS ring.
func smallPersonGraph(n int) *lpg.Graph[string, float64] {
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("n%d", i)
		must(g.AddNode(key))
		must(g.SetNodeLabel(key, "Person"))
		must(g.SetNodeProperty(key, "firstName", lpg.StringValue(fmt.Sprintf("Person%d", i))))
		must(g.SetNodeProperty(key, "age", lpg.Int64Value(int64(18+i%65))))
		must(g.SetNodeProperty(key, "salary", lpg.Int64Value(int64(100_000+i))))
		must(g.SetNodeProperty(key, "bucket", lpg.Int64Value(int64(i%100))))
	}
	for i := 0; i < n; i++ {
		src, dst := fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", (i+1)%n)
		must(g.AddEdge(src, dst, 0))
		must(g.SetEdgeLabel(src, dst, "KNOWS"))
	}
	return g
}
