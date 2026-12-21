package concurrency

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// cypherSetup builds a fixed 120-node graph: every node is :P with id and
// age, even ids also :Q; NEXT chains consecutive ids, LINK joins i to 7i mod
// 120; a hash and a btree index back the seek rewrites.
var cypherSetup = []string{
	"UNWIND range(0, 119) AS i CREATE (:P {id: i, age: i % 23, name: 'n' + toString(i)})",
	"MATCH (n:P) WHERE n.id % 2 = 0 SET n:Q",
	"MATCH (a:P), (b:P) WHERE b.id = a.id + 1 CREATE (a)-[:NEXT]->(b)",
	"MATCH (a:P), (b:P) WHERE b.id = (a.id * 7) % 120 CREATE (a)-[:LINK {w: a.id % 5}]->(b)",
	"CREATE INDEX conc_name FOR (n:P) ON (n.name) OPTIONS {indexType:'hash'}",
	"CREATE INDEX conc_age FOR (n:P) ON (n.age) OPTIONS {indexType:'btree'}",
}

// cypherQueries are twelve distinct read-only query texts, far more than the
// plan cache of two entries holds, so concurrent readers evict each other's
// plans constantly.
var cypherQueries = []string{
	"MATCH (n:P) RETURN n.id",
	"MATCH (n:P) WHERE n.name = 'n17' RETURN n.id",
	"MATCH (n:P) WHERE n.age >= 10 AND n.age < 13 RETURN n.id",
	"MATCH (n:P:Q) RETURN n.id",
	"MATCH (a:P)-[:NEXT]->(b:Q) RETURN a.id, b.id",
	"MATCH (a:P)-[r:LINK]->(b) RETURN a.id, b.id, r.w",
	"MATCH (n:Q) RETURN n.age, count(*)",
	"MATCH (a:P)-[:NEXT*1..3]->(b) WHERE a.id < 15 RETURN a.id, b.id",
	"MATCH (n:P) WITH n ORDER BY n.id DESC LIMIT 10 RETURN n.id",
	"MATCH (n:P) RETURN DISTINCT n.age",
	"MATCH (n:P) WHERE n.id < 20 OPTIONAL MATCH (n)-[:LINK]->(m:Q) RETURN n.id, m.id",
	"MATCH ()-[r:LINK]->() WHERE r.w = 3 RETURN count(*)",
}

// queryBag runs a read query and returns its rows, rendered and sorted.
func queryBag(eng *cypher.Engine, q string) ([]string, error) {
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		return nil, fmt.Errorf("%q: %w", q, err)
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
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("%q: %w", q, err)
	}
	slices.Sort(bag)
	return bag, nil
}

// TestCypherReadersMatchSerial runs concurrent Engine.Run of read-only
// queries on one engine with a two-entry plan cache, under a drawn engine
// configuration, and requires each reader's results to equal its serial
// re-run, with no query error.
func TestCypherReadersMatchSerial(t *testing.T) {
	env := testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	ctx := context.Background()
	setup := cypher.NewEngine(g)
	for _, q := range cypherSetup {
		res, err := setup.RunInTx(ctx, q, nil)
		if err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("setup %q: close: %v", q, err)
		}
	}
	opts, choice := engcfg.New(t, env).Engine()
	opts.PlanCacheCapacity = 2
	env.AddNote("plancache=2 (forced)")
	eng := cypher.NewEngineWithOptions(g, opts)
	for _, level := range stress.Levels(env) {
		t.Run(fmt.Sprintf("level=%d", level), func(t *testing.T) {
			env := testfw.Begin(t)
			errs := make([]error, level) // part i writes only errs[i]
			stress.SameAsSerial(t, env, level, func(r *rand.Rand, part int) []string {
				var out []string
				for range testfw.IntBetween(r, 2, 4) {
					qi := r.IntN(len(cypherQueries))
					bag, err := queryBag(eng, cypherQueries[qi])
					if err != nil {
						errs[part] = err
						return nil
					}
					out = append(out, fmt.Sprintf("q%d", qi))
					out = append(out, bag...)
				}
				return out
			}, slices.Equal[[]string])
			for i, err := range errs {
				if err != nil {
					t.Fatalf("part %d, %s: %v", i, choice, err)
				}
			}
		})
	}
}
