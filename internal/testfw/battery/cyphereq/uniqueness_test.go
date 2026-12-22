package cyphereq_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRelationshipUniquenessEveryPlan checks relationship uniqueness across the
// comma-separated paths of a MATCH (openCypher 9, Uniqueness; rmp #3778) on every
// join the planner builds between them: nested loop, hash join, index seek in an
// arm, the join of a USING JOIN hint. The duel compares configurations with each
// other, which a defect common to all of them passes; here the counts are known.
func TestRelationshipUniquenessEveryPlan(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	// 70 disjoint pairs, above the hash join's 64-row floor, and a hub with two
	// parallel relationships and a third.
	const pairs = 70
	// The first engine loads the graph and stays open: closing it stops the store.
	configs := make([]engine, 0, 2+len(toggles))
	configs = append(configs,
		engine{name: "baseline", eng: cypher.NewEngineWithOptions(g, baselineOptions())},
		engine{name: "all-on", eng: cypher.NewEngineWithOptions(g, allOnOptions())})
	for _, q := range []string{
		"UNWIND range(1, 70) AS i CREATE (:P {k: i})-[:T {k: i}]->(:Q {k: i})",
		"CREATE (h:H)-[:S]->(a:X), (h)-[:S]->(a), (h)-[:S]->(:Y)",
		"CREATE INDEX ixp FOR (n:P) ON (n.k)",
	} {
		if _, err := runFixed(configs[0].eng, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	statements := []struct {
		q    string
		want int64
	}{
		{"MATCH (a:P)-[r1:T]->(b), (c:P)-[r2:T]->(d) RETURN count(*)", pairs * (pairs - 1)},
		{"MATCH (a:P)-[r1:T]->(b), (c:P)-[r2:T]->(d) WHERE a.k = c.k RETURN count(*)", 0},
		{"MATCH (a:P)-[r1:T]->(b), (c:P)-[r2:T]->(d) WHERE a.k = c.k + 1 RETURN count(*)", pairs - 1},
		{"MATCH (a:P)-[r1:T]->(b), (c:P)-[r2:T]->(b) RETURN count(*)", 0},
		{"MATCH (a:P)-[:T]->(b), (c:P)-[:T*1..2]->(d) WHERE a.k = c.k RETURN count(*)", 0},
		{"MATCH (a:P)-[:T*1..2]->(b), (c:P)-[:T*1..2]->(d) WHERE b.k = d.k RETURN count(*)", 0},
		{"MATCH (a:P {k: 3})-[r1:T]->(b), (c:P {k: 3})-[r2:T]->(d) RETURN count(*)", 0},
		{"MATCH (a:P {k: 3})-[r1:T]->(b), (c:P)-[r2:T {k: 3}]->(d) RETURN count(*)", 0},
		{"MATCH (a:P)-[r1:T]->(b) MATCH (c:P)-[r2:T]->(d) WHERE a.k = c.k RETURN count(*)", pairs},
		// r1 and r2 are the parallel pair in either order, so r3 is the third.
		{"MATCH (z:H)-[r1:S]->(a:X), (a)<-[r2:S]-(v:H)-[r3:S]->(b) RETURN count(*)", 2},
		{"MATCH (z:H)-[r1:S]->(a:X), (a)<-[r2:S]-(v:H)-[r3:S]->(b) USING JOIN ON v RETURN count(*)", 2},
	}
	for _, tg := range toggles {
		o := baselineOptions()
		for _, dep := range tg.deps {
			toggleNamed(dep).set(&o, true)
		}
		tg.set(&o, true)
		configs = append(configs, engine{name: tg.name, eng: cypher.NewEngineWithOptions(g, o)})
	}
	t.Cleanup(func() {
		for _, c := range configs {
			if err := c.eng.Close(); err != nil {
				t.Errorf("engine %s close: %v", c.name, err)
			}
		}
	})
	for _, c := range configs {
		for _, s := range statements {
			rows, err := runFixed(c.eng, s.q)
			if err != nil {
				t.Errorf("%s: %s: %v", c.name, s.q, err)
				continue
			}
			if len(rows) != 1 || rows[0][0] != s.want {
				t.Errorf("%s: %s = %v, want %d", c.name, s.q, rows, s.want)
			}
		}
	}
}

// runFixed runs q in its own transaction and returns its rows.
func runFixed(eng *cypher.Engine, q string) ([][]any, error) {
	_, rows, err := collect(eng.RunInTxAny(context.Background(), q, nil))
	return rows, err
}
