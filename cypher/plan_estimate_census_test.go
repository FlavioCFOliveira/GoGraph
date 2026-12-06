package cypher

// plan_estimate_census_test.go — the Est.Rows coverage census of
// docs/explain-profile-honesty-audit-2026-09-05.md, kept as a durable instrument
// (rmp #2774, #2788).
//
// It replays the 31 recorded shapes over the two recorded fixtures, each before
// and after RefreshStatistics, builds every physical plan through the path
// Engine.Explain uses, and classifies each operator instance as carrying a figure,
// claimed with an empty estimate (estimator coverage), or never claimed (a mapping
// loss). The census is logged under -v; the audit document records its figures.
//
// The gate it holds is the mapping half: no instance of an operator a columnar
// chain builds may be UNCLAIMED, since each now has a logical node to claim it.
//
// Layer: short (about 120 small plan builds, nothing executed).

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// censusShapesA and censusShapesC are the audit's recorded shape lists, in order.
var (
	censusShapesA = []string{
		`MATCH (a:A) RETURN a`,
		`MATCH (a:A) RETURN a.k`,
		`MATCH (a:A) WHERE a.tag='rare' RETURN a`,
		`MATCH (a:A) WHERE a.tag='rare' RETURN a.k`,
		`MATCH (a:A) WHERE a.tag='rare' RETURN a.k, a.age`,
		`MATCH (a:A) WHERE a.age<30 RETURN a`,
		`MATCH (a:A) WHERE a.age<30 RETURN a.k`,
		`MATCH (a:A) WHERE a.tag='rare' RETURN count(a)`,
		`MATCH (a:A) RETURN count(a)`,
		`MATCH (n) RETURN n`,
		`MATCH (n) RETURN count(*)`,
		`MATCH (a:A)-[:L]->(b:B) RETURN b`,
		`MATCH (a:A)-[:L]->(b:B) RETURN b.k`,
		`MATCH (a:A)-[:L]->(b:B) WHERE b.v=0 RETURN b.k`,
		`MATCH (a:A)-[:L]->(b:B) WHERE a.tag='rare' RETURN b`,
		`MATCH (a:A), (b:B) WHERE a.age=b.v RETURN count(*)`,
		`MATCH (a:A) RETURN a.k ORDER BY a.k LIMIT 5`,
		`MATCH (a:A) WHERE a.tag='rare' RETURN a.k ORDER BY a.k`,
		`MATCH (b:B) RETURN b.v AS g, count(*) AS c`,
		`MATCH (a:A) WITH a.age AS x WHERE x>40 RETURN x`,
		`MATCH (a:A) WHERE a.tag='rare' OR a.age=3 RETURN a`,
		`MATCH (a:A) WHERE a.tag='rare' RETURN a.k SKIP 0 LIMIT 1`,
		`MATCH (a:A) OPTIONAL MATCH (a)-[:L]->(b:B) RETURN a, b`,
		`MATCH (a:A) WHERE NOT (a)-[:L]->() RETURN count(a)`,
		`UNWIND [1,2,3] AS x RETURN x`,
		`MATCH (a:A) WHERE a.k='a0' RETURN a`,
		`MATCH (a:A) WHERE a.k='a0' RETURN a.tag`,
		`MATCH (a:A) RETURN DISTINCT a.tag`,
	}
	censusShapesC = []string{
		`MATCH (a:N {i:0})-[*3..3]->(z) RETURN z`,
		`MATCH (a:N {i:0}), (b:N {i:59}) MATCH p = shortestPath((a)-[*]-(b)) RETURN p`,
		`MATCH (n:N) WHERE n.i>30 RETURN n.i`,
	}
)

// censusFixtureA is the audit's fixture A: 400 :A, 100 :B, 100 :L edges.
func censusFixtureA(t *testing.T) *Engine {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 400; i++ {
		k := fmt.Sprintf("a%d", i)
		tag := "common"
		if i == 0 {
			tag = "rare"
		}
		must(g.AddNode(k))
		must(g.SetNodeLabel(k, "A"))
		must(g.SetNodeProperty(k, "tag", lpg.StringValue(tag)))
		must(g.SetNodeProperty(k, "age", lpg.Int64Value(int64(i%80))))
		must(g.SetNodeProperty(k, "k", lpg.StringValue(k)))
	}
	for i := 0; i < 100; i++ {
		k := fmt.Sprintf("b%d", i)
		must(g.AddNode(k))
		must(g.SetNodeLabel(k, "B"))
		must(g.SetNodeProperty(k, "v", lpg.Int64Value(int64(i%4))))
		must(g.SetNodeProperty(k, "k", lpg.StringValue(k)))
		must(g.AddEdgeLabeled(fmt.Sprintf("a%d", i), k, 1, "L"))
	}
	e := NewEngine(g)
	t.Cleanup(func() { _ = e.Close() })
	return e
}

// censusFixtureC is the audit's fixture C: a 60-node :N chain over :NEXT.
func censusFixtureC(t *testing.T) *Engine {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < 60; i++ {
		k := fmt.Sprintf("n%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(k, "N"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(k, "i", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if err := g.AddEdgeLabeled(fmt.Sprintf("n%d", i-1), k, 1, "NEXT"); err != nil {
				t.Fatal(err)
			}
		}
	}
	e := NewEngine(g)
	t.Cleanup(func() { _ = e.Close() })
	return e
}

// censusTally is the classification of every operator instance observed.
type censusTally struct {
	instances, figure, empty, unmapped int
	unmappedBy                         map[string]int
}

// censusRun builds q's physical plan as Engine.Explain does and classifies
// every operator in it.
func censusRun(t *testing.T, e *Engine, q string, tally *censusTally) {
	t.Helper()
	entry, autoParams, err := e.parseAndAnalyse(q)
	if err != nil {
		t.Fatalf("parseAndAnalyse(%q): %v", q, err)
	}
	params := mergeAutoParams(nil, autoParams)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	sink := planEstimatesFor(entry.plan)
	op, _, err := e.buildReadPhysical(context.Background(), entry, entry.plan, params,
		newNowAwareRegistry(e.reg, time.Now()), nil, snap, sink)
	if err != nil {
		t.Fatalf("buildReadPhysical(%q): %v", q, err)
	}
	defer func() { _ = op.Close() }()
	var walk func(exec.Operator)
	walk = func(o exec.Operator) {
		inner := exec.UnwrapProfiled(o)
		tally.instances++
		est, claimed := sink.est[inner]
		switch {
		case !claimed:
			tally.unmapped++
			name := fmt.Sprintf("%T", inner)
			if i := strings.LastIndex(name, "."); i >= 0 {
				name = name[i+1:]
			}
			tally.unmappedBy[name]++
		case est.Source.Known():
			tally.figure++
		default:
			tally.empty++
		}
		if kids, ok := inner.(exec.PlanChildren); ok {
			for _, c := range kids.PlanChildren() {
				if c != nil {
					walk(c)
				}
			}
		}
	}
	walk(op)
}

// TestPlanEstimateCensus replays the audit's census and gates the columnar mapping.
func TestPlanEstimateCensus(t *testing.T) {
	tally := censusTally{unmappedBy: map[string]int{}}
	for _, fx := range []struct {
		build  func(*testing.T) *Engine
		shapes []string
	}{{censusFixtureA, censusShapesA}, {censusFixtureC, censusShapesC}} {
		e := fx.build(t)
		for pass := 0; pass < 2; pass++ {
			if pass == 1 {
				if err := e.RefreshStatistics(context.Background()); err != nil {
					t.Fatalf("RefreshStatistics: %v", err)
				}
			}
			for _, q := range fx.shapes {
				censusRun(t, e, q, &tally)
			}
		}
	}
	names := make([]string, 0, len(tally.unmappedBy))
	for n := range tally.unmappedBy {
		names = append(names, n)
	}
	sort.Strings(names)
	var by strings.Builder
	for _, n := range names {
		fmt.Fprintf(&by, " %s=%d", n, tally.unmappedBy[n])
	}
	t.Logf("census: %d shapes, %d shape-runs, %d instances: figure=%d dash=%d "+
		"(claimed-empty=%d unmapped=%d) unmapped-by:%s",
		len(censusShapesA)+len(censusShapesC), 2*(len(censusShapesA)+len(censusShapesC)),
		tally.instances, tally.figure, tally.empty+tally.unmapped, tally.empty, tally.unmapped, by.String())
	for _, op := range []string{"ColumnarFilter", "columnarExpand"} {
		if n := tally.unmappedBy[op]; n != 0 {
			t.Errorf("%d %s instances are claimed by no logical node; every columnar chain "+
				"claims its filter and expand for the node it fused (rmp #2788, #2774)", n, op)
		}
	}
}
