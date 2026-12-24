package cypherfuncs_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/goldens"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// explainSetup builds the fixed graph of the EXPLAIN goldens: 12 :Person
// nodes in 3 cities, KNOWS between consecutive people, LIVES_IN to a city,
// and a hash and a btree index.
var explainSetup = []string{
	"UNWIND range(0, 11) AS i CREATE (:Person {id: i, name: 'p' + toString(i), age: 20 + i % 7})",
	"UNWIND range(0, 2) AS i CREATE (:City {id: i, name: 'c' + toString(i)})",
	"MATCH (a:Person), (b:Person) WHERE b.id = a.id + 1 CREATE (a)-[:KNOWS {since: a.id}]->(b)",
	"MATCH (p:Person), (c:City) WHERE c.id = p.id % 3 CREATE (p)-[:LIVES_IN]->(c)",
	"CREATE INDEX person_name FOR (n:Person) ON (n.name)",
	"CREATE INDEX person_age FOR (n:Person) ON (n.age) OPTIONS {indexType: 'btree'}",
}

// explainQueries are the ten fixed statements whose plans are pinned.
var explainQueries = []string{
	"MATCH (n:Person) RETURN n.name",
	"MATCH (n:Person {name: 'p3'}) RETURN n.id",
	"MATCH (n:Person) WHERE n.age >= 22 AND n.age < 24 RETURN n.id",
	"MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN a.id, b.id",
	"MATCH (a:Person)-[:KNOWS*1..3]->(b) RETURN DISTINCT b.id",
	"MATCH (p:Person)-[:LIVES_IN]->(c:City) RETURN c.name, count(*) AS n ORDER BY n DESC, c.name",
	"MATCH (p:Person) OPTIONAL MATCH (p)-[:KNOWS]->(q) RETURN p.id, q.id",
	"MATCH (p:Person) WITH p ORDER BY p.age DESC LIMIT 3 RETURN p.name",
	"MATCH (a:Person) RETURN a.id AS x UNION MATCH (c:City) RETURN c.id AS x",
	"MATCH (a:Person), (c:City) WHERE a.id = c.id RETURN a.name, c.name",
}

func explainEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	for _, s := range explainSetup {
		mustRun(t, eng, s, nil)
	}
	return eng
}

// TestExplainGoldens pins the plan table (FormatPlanTable, through
// Engine.ExplainTable) and the logical tree (TextTree, through
// Engine.ExplainLogical) of ten fixed statements, and requires both to render
// identically on a second call and on a second engine over an identical graph.
func TestExplainGoldens(t *testing.T) {
	testfw.Begin(t)
	eng, twin := explainEngine(t), explainEngine(t)
	for i, stmt := range explainQueries {
		t.Run(fmt.Sprintf("q%02d", i), func(t *testing.T) {
			testfw.Begin(t)
			render := func(e *cypher.Engine) string {
				table, err := e.ExplainTable(stmt, nil)
				if err != nil {
					t.Fatalf("ExplainTable %q: %v", stmt, err)
				}
				tree, err := e.ExplainLogical(stmt, nil)
				if err != nil {
					t.Fatalf("ExplainLogical %q: %v", stmt, err)
				}
				return "-- " + stmt + "\n-- ExplainTable\n" + table + "\n-- ExplainLogical\n" + tree + "\n"
			}
			first := render(eng)
			if again := render(eng); again != first {
				t.Fatalf("second rendering differs:\n%s\n---\n%s", first, again)
			}
			if other := render(twin); other != first {
				t.Fatalf("another engine over an identical graph renders differently:\n%s\n---\n%s", first, other)
			}
			goldens.Assert(t, fmt.Sprintf("testdata/explain_q%02d.golden", i), []byte(first))
		})
	}
}

// TestProfileRowCounts requires a PROFILE's measured row count of the root
// operator to equal the rows the statement produced, for every fixed
// statement.
func TestProfileRowCounts(t *testing.T) {
	testfw.Begin(t)
	eng := explainEngine(t)
	for _, stmt := range explainQueries {
		res, err := eng.RunAny(context.Background(), "PROFILE "+stmt, nil)
		if err != nil {
			t.Fatalf("PROFILE %q: %v", stmt, err)
		}
		rows := 0
		for res.Next() {
			rows++
		}
		if err := res.Err(); err != nil {
			t.Fatalf("PROFILE %q: %v", stmt, err)
		}
		plan := res.Profile()
		if err := res.Close(); err != nil {
			t.Fatalf("PROFILE %q: close: %v", stmt, err)
		}
		if plan == nil || !plan.Profiled {
			t.Fatalf("PROFILE %q captured no measured plan", stmt)
		}
		if plan.Rows != int64(rows) {
			t.Errorf("PROFILE %q: root %s reports %d rows, the statement produced %d\n%s", stmt, plan.Name, plan.Rows, rows, exec.RenderPlanNode(plan))
		}
	}
}
