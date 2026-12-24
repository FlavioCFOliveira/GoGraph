package engcfg

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// smokeSetup builds the fixed 200-node graph of the smoke test: every node is
// :P with id, name, age and city; even ids are also :Q; NEXT chains
// consecutive ids and LINK joins i to 7i mod 200 with weight i mod 5; hash,
// btree and relationship indexes back the seek rewrites.
func smokeSetup() []string {
	return []string{
		"UNWIND range(0, 199) AS i CREATE (:P {id: i, name: 'n' + toString(i), age: i % 37, city: 'c' + toString(i % 10)})",
		"MATCH (n:P) WHERE n.id % 2 = 0 SET n:Q",
		"MATCH (a:P), (b:P) WHERE b.id = a.id + 1 CREATE (a)-[:NEXT]->(b)",
		"MATCH (a:P), (b:P) WHERE b.id = (a.id * 7) % 200 CREATE (a)-[:LINK {w: a.id % 5}]->(b)",
		"CREATE INDEX smoke_name FOR (n:P) ON (n.name) OPTIONS {indexType:'hash'}",
		"CREATE INDEX smoke_age FOR (n:P) ON (n.age) OPTIONS {indexType:'btree'}",
		"CREATE INDEX smoke_city FOR (n:P) ON (n.city) OPTIONS {indexType:'btree'}",
		"CREATE INDEX smoke_w FOR ()-[r:LINK]-() ON (r.w)",
	}
}

// smokeQueries are 20 fixed read queries whose plans the drawn planner
// toggles can change; each returns at least one row on the smoke graph.
func smokeQueries() []string {
	return []string{
		"MATCH (n:P) RETURN n.id",
		"MATCH (n:P) WHERE n.name = 'n17' RETURN n.id",
		"MATCH (n:P) WHERE n.age >= 10 AND n.age < 13 RETURN n.id",
		"MATCH (n:P) WHERE n.city STARTS WITH 'c1' RETURN n.id",
		"MATCH (n:P:Q) RETURN n.id",
		"MATCH (a:P)-[:NEXT]->(b:Q) RETURN a.id, b.id",
		"MATCH (a:P)-[r:LINK]->(b) RETURN a.id, b.id, r.w",
		"MATCH (a:P), (b:Q) WHERE a.age = b.id RETURN a.id, b.id",
		"MATCH (a:P)-[:NEXT*1..3]->(b) WHERE a.id < 20 RETURN a.id, b.id",
		"MATCH (n:P) RETURN count(n)",
		"MATCH (n:Q) RETURN n.city, count(*)",
		"MATCH (a)-[:NEXT]->(b)-[:NEXT]->(c), (c)-[:LINK]->(a) RETURN a.id, c.id",
		"MATCH (a:P)-[:LINK]->(b:P) WHERE (a)-[:NEXT*1..10]->(b) RETURN a.id, b.id",
		"MATCH (n:P) WHERE n.age IN [1, 2, 3] RETURN n.id",
		"MATCH (n:P) RETURN n.id, size([(n)-->() | 1])",
		"MATCH (n:P) WHERE n.id < 30 OPTIONAL MATCH (n)-[:LINK]->(m:Q) RETURN n.id, m.id",
		"MATCH (n:P) WITH n ORDER BY n.id DESC LIMIT 10 RETURN n.id",
		"MATCH (n:P) RETURN DISTINCT n.age",
		"MATCH ()-[r:LINK]->() WHERE r.w = 3 RETURN r.w, count(*)",
		"MATCH (a:P {id: 0}), (b:P {id: 30}) MATCH p = shortestPath((a)-[:NEXT*]->(b)) RETURN length(p)",
	}
}

// runBag runs a read query and returns its rows as a sorted bag of rendered
// rows; it fails t on any error.
func runBag(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	cols := len(res.Columns())
	var bag []string
	for res.Next() {
		row := make([]string, cols)
		for i := range cols {
			row[i] = res.ValueAt(i).String()
		}
		bag = append(bag, strings.Join(row, "|"))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%q: close: %v", q, err)
	}
	slices.Sort(bag)
	return bag
}

// TestEngineSmokeNeutrality requires 50 drawn engine configurations to answer
// 20 fixed read queries over a fixed 200-node graph with the result bags of
// the default configuration (the full duel is task F46).
func TestEngineSmokeNeutrality(t *testing.T) {
	env := testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	base := cypher.NewEngine(g)
	ctx := context.Background()
	for _, q := range smokeSetup() {
		res, err := base.RunInTx(ctx, q, nil)
		if err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("setup %q: close: %v", q, err)
		}
	}
	queries := smokeQueries()
	want := make([][]string, len(queries))
	for i, q := range queries {
		if want[i] = runBag(t, base, q); len(want[i]) == 0 {
			t.Fatalf("baseline %q returned no row: the comparison would be vacuous", q)
		}
	}
	d := New(t, env)
	const configs = 50
	for k := range configs {
		opts, c := d.Engine()
		eng := cypher.NewEngineWithOptions(g, opts)
		for i, q := range queries {
			if got := runBag(t, eng, q); !slices.Equal(got, want[i]) {
				t.Fatalf("config %d %s: %q returned %d rows, default %d\ngot  %v\nwant %v", k, c, q, len(got), len(want[i]), got, want[i])
			}
		}
	}
}
