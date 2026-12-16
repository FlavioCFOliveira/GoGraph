package cypher

// vle_prune_diff_test.go — rmp #2164: the endpoint-pruning variable-length
// expand fires exactly where paths, relationship lists, multiplicity and order
// are unobservable, and returns the result multiset the path enumeration
// returns.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// prunedVLECount reports how many variable-length expands of q's plan the
// collector admits.
func prunedVLECount(t *testing.T, q string) int {
	t.Helper()
	return len(collectPruneVLE(translateForTest(t, q)))
}

func TestCollectPruneVLE_AdmitsOnlyUnobservableShapes(t *testing.T) {
	t.Parallel()
	admit := []string{
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN DISTINCT b",
		"MATCH (a:N {i:0})-[:R*..4]-(b) RETURN DISTINCT b.i AS bi",
		"MATCH (a:N)<-[*0..2]-(b) RETURN DISTINCT a.i AS ai, b.i AS bi",
		"MATCH (a:N {i:0})-[r*1..3]->(b) RETURN DISTINCT b.i AS bi",
		"MATCH (a:N {i:0})-[*1..3]->(b) WHERE b.i > 2 RETURN DISTINCT b.i AS bi",
		"MATCH (a:N) WHERE a.i < 3 MATCH (a)-[*1..2]->(b) RETURN DISTINCT b.i AS bi",
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN count(DISTINCT b) AS c",
		"MATCH (a:N)-[*1..3]->(b) RETURN a.i AS ai, min(b.i) AS lo, max(b.i) AS hi",
		"MATCH (a:N {i:0})-[*1..3]->(b) WITH DISTINCT b RETURN b.i AS bi",
	}
	decline := []string{
		"MATCH p=(a:N {i:0})-[*1..3]->(b) RETURN DISTINCT b",
		"MATCH (a:N {i:0})-[r*1..3]->(b) RETURN DISTINCT b, size(r) AS n",
		"MATCH (a:N {i:0})-[*2..3]->(b) RETURN DISTINCT b",
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN b",
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN count(b) AS c",
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN sum(DISTINCT b.i) AS s",
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN DISTINCT b LIMIT 2",
		"MATCH (a:N {i:0})-[*1..3]->(b) WITH DISTINCT b RETURN collect(b.i) AS l",
		"MATCH (a:N {i:0})-[*1..3]->(b) RETURN DISTINCT b, rand() AS r",
		"MATCH (a:N {i:0})-[*1..3]->(b)-[:R]->(c) RETURN DISTINCT c",
		"MATCH (a:N {i:0})-[*1..3]->(b), (b)-[r:R]->(c) RETURN DISTINCT c",
		"MATCH (a:N {i:0})-[*1..3]->(b) WHERE (b)-->() RETURN DISTINCT b",
	}
	for _, q := range admit {
		if got := prunedVLECount(t, q); got != 1 {
			t.Errorf("admitted %d expands for %q, want 1", got, q)
		}
	}
	for _, q := range decline {
		if got := prunedVLECount(t, q); got != 0 {
			t.Errorf("admitted %d expands for %q, want 0: something downstream can observe the paths, "+
				"their multiplicity or their order", got, q)
		}
	}
}

// pruneDiffGraph builds a dense random multigraph of :N nodes with R and S
// relationships, self-loops and parallel relationships included, so cycles
// through a source of every small length occur.
func pruneDiffGraph(t *testing.T, seed uint64) *Engine {
	t.Helper()
	const n = 9
	stmts := []string{fmt.Sprintf("UNWIND range(0,%d) AS i CREATE (:N {i:i})", n-1)}
	rng := rand.New(rand.NewPCG(seed, seed+1)) //nolint:gosec // G404: reproducible fixture.
	for k := 0; k < 2*n+2; k++ {
		typ := "R"
		if rng.Uint64()%3 == 0 {
			typ = "S"
		}
		stmts = append(stmts, fmt.Sprintf("MATCH (x:N {i:%d}),(y:N {i:%d}) CREATE (x)-[:%s]->(y)",
			rng.Uint64()%n, rng.Uint64()%n, typ))
	}
	return NewEngine(buildAnchorGraph(t, stmts...))
}

func TestVLEPrune_Differential_IdenticalMultisets(t *testing.T) {
	t.Parallel()
	queries := []struct {
		q       string
		ordered bool
	}{
		{"MATCH (a:N)-[*1..3]->(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)-[*0..2]->(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)<-[:R*1..4]-(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)-[*1..2]-(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)-[*1..4]-(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)-[:S*1..3]-(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)-[r:R|S*1..3]-(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N)-[*1..3]-(b) WHERE a.i < b.i RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		{"MATCH (a:N) WHERE a.i < 6 MATCH (a)-[*1..3]-(b) RETURN DISTINCT b.i AS bi", false},
		{"MATCH (a:N)-[*1..3]-(b) RETURN a.i AS ai, count(DISTINCT b) AS c, min(b.i) AS lo, max(b.i) AS hi", false},
		{"MATCH (a:N)-[*1..3]->(b) WITH DISTINCT a, b RETURN a.i AS ai, b.i AS bi ORDER BY ai, bi", true},
		{"MATCH (a:N)-[*..6]->(b) RETURN DISTINCT a.i AS ai, b.i AS bi", false},
		// Declined shapes: the plans must be byte-identical, row order included.
		{"MATCH (a:N {i:0})-[*1..3]->(b) RETURN b.i AS bi", true},
		{"MATCH p=(a:N {i:1})-[*1..2]-(b) RETURN DISTINCT p", true},
		{"MATCH (a:N {i:2})-[*2..3]-(b) RETURN DISTINCT b.i AS bi", true},
	}
	for _, seed := range []uint64{3, 5, 8} {
		on := pruneDiffGraph(t, seed)
		off := NewEngineWithOptions(on.g, EngineOptions{DisableVarLengthPruning: true})
		for _, tc := range queries {
			gotOn, gotOff := drainRows(t, on, tc.q), drainRows(t, off, tc.q)
			if !tc.ordered {
				sort.Strings(gotOn)
				sort.Strings(gotOff)
			}
			if fmt.Sprint(gotOn) != fmt.Sprint(gotOff) {
				t.Fatalf("seed %d %q:\n pruned     %v\n enumerated %v", seed, tc.q, gotOn, gotOff)
			}
		}
	}
}

// TestVLEPrune_PlansThePruningTraversal proves a qualifying query runs the
// pruned operator, by PROFILE's measured relationship reads: on a graph whose
// paths far outnumber its nodes, the pruned plan reads at most every
// relationship slot once per source, the enumerating plan many times that.
func TestVLEPrune_PlansThePruningTraversal(t *testing.T) {
	t.Parallel()
	// A ladder: rung i has two nodes, each linked to both nodes of rung i+1, so
	// one source reaches 2k nodes along 2^k paths.
	const k = 10
	stmts := []string{fmt.Sprintf("UNWIND range(0,%d) AS i CREATE (:N {i:i})", 2*k+1)}
	for i := 0; i < k; i++ {
		stmts = append(stmts, fmt.Sprintf(
			"MATCH (a:N),(b:N) WHERE a.i IN [%d,%d] AND b.i IN [%d,%d] CREATE (a)-[:R]->(b)",
			2*i, 2*i+1, 2*i+2, 2*i+3))
	}
	g := buildAnchorGraph(t, stmts...)
	q := fmt.Sprintf("MATCH (a:N {i:0})-[:R*1..%d]->(b) RETURN DISTINCT b.i AS bi", k)
	hits := func(e *Engine) int {
		plan, err := e.Profile(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("Profile: %v", err)
		}
		n, err := strconv.Atoi(dbHitsCellOf(t, plan, "PagedVarLengthExpand"))
		if err != nil {
			t.Fatalf("PagedVarLengthExpand dbhits: %v\n%s", err, plan)
		}
		return n
	}
	pruned := hits(NewEngine(g))
	enumerated := hits(NewEngineWithOptions(g, EngineOptions{DisableVarLengthPruning: true}))
	edges := 4 * k
	if pruned > edges {
		t.Fatalf("pruned plan read %d relationship slots; it reads each of the %d at most once", pruned, edges)
	}
	if enumerated < 1<<k {
		t.Fatalf("enumerating plan read only %d slots; the ladder forces at least 2^%d, so this "+
			"comparison proves nothing", enumerated, k)
	}
}

// Compile-time check that the collector's map is keyed by the IR node the
// physical builder looks up.
var _ map[*ir.VarLengthExpand]bool = collectPruneVLE(nil)
