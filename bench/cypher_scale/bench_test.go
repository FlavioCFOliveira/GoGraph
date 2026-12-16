// Package cypher_scale_test benchmarks the Cypher engine's scan, filter,
// project, aggregate, and 1-hop expand paths at a scale (>=100k nodes) large
// enough to expose the per-scanned-entity allocation cost that the
// 2026-07-02 production-readiness audit found (finding P1: expr.Value
// interface boxing on the scan/project path; finding P3: no benchmark
// exercised the Cypher engine above ~1k nodes, so that cost had no
// regression gate at a realistic scale).
//
// The seed graph (120 000 :Person nodes with firstName/age properties, each
// with 8 outgoing :KNOWS edges) is built once, on first use by a benchmark.
//
// Run with:
//
//	go test -bench=. -benchmem -count=5 ./bench/cypher_scale/...
package cypher_scale_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// seedSize is the node count of the shared benchmark graph — comfortably
// above the 100k threshold the audit's P1/P2 findings were measured at.
const seedSize = 120_000

// knowsOutDegree is the number of outgoing :KNOWS edges per node, giving a
// realistic 1-hop expand fan-out (~960k directed edges total).
const knowsOutDegree = 8

// mentorsEdgeCount is the number of :MENTORS edges seeded on top of the
// ~960k :KNOWS edges above — a deliberately rare relationship type (rmp
// #1871) reproducing the audit's own "8-row-selective query out of 960,000
// possible" measurement, which found a highly selective relationship-type
// filter cost the same as an unfiltered full scan.
const mentorsEdgeCount = 8

// benchGraphOnce builds the shared read-only benchmark graph on first use, so a
// run that executes no benchmark (the short test layer) never pays for it.
var (
	benchGraphOnce sync.Once
	benchGraphVal  *lpg.Graph[string, float64]
	benchGraphErr  error
)

// benchGraph returns the shared benchmark graph: seedGraph(seedSize), built once.
func benchGraph(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	benchGraphOnce.Do(func() { benchGraphVal, benchGraphErr = seedGraph(seedSize) })
	if benchGraphErr != nil {
		tb.Fatalf("seed benchmark graph: %v", benchGraphErr)
	}
	return benchGraphVal
}

// seedGraph builds the seed graph with n :Person nodes: each has a firstName
// and an age property and knowsOutDegree outgoing :KNOWS edges, and
// mentorsEdgeCount :MENTORS edges join the first 2*mentorsEdgeCount nodes. The
// benchmarks use n = seedSize; the short-layer test uses a smaller n, built by
// this same code. n must be at least 2*mentorsEdgeCount, and k*stride mod n must
// be distinct and non-zero for k in 1..knowsOutDegree, so every node's :KNOWS
// destinations are distinct and none is the node itself.
func seedGraph(n int) (g *lpg.Graph[string, float64], err error) {
	opened, err := fixture.NewSeedStringGraph(context.Background())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil { // close the graph this call opened; the result is nil on error
			err = errors.Join(err, opened.Close())
			g = nil
		}
	}()
	g = opened
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("n%d", i)
		if err := g.AddNode(key); err != nil {
			return nil, fmt.Errorf("seed AddNode: %w", err)
		}
		if err := g.SetNodeLabel(key, "Person"); err != nil {
			return nil, fmt.Errorf("seed SetNodeLabel: %w", err)
		}
		if err := g.SetNodeProperty(key, "firstName", lpg.StringValue(fmt.Sprintf("Person%d", i))); err != nil {
			return nil, fmt.Errorf("seed SetNodeProperty(firstName): %w", err)
		}
		if err := g.SetNodeProperty(key, "age", lpg.Int64Value(int64(18+i%65))); err != nil {
			return nil, fmt.Errorf("seed SetNodeProperty(age): %w", err)
		}
	}
	// A large odd stride spreads each node's neighbours across the id space
	// (rather than a dense contiguous run) without needing a real RNG —
	// deterministic seeding keeps benchmark runs byte-reproducible.
	const stride = 104729 // prime, coprime with seedSize's factors
	for i := 0; i < n; i++ {
		src := fmt.Sprintf("n%d", i)
		for k := 1; k <= knowsOutDegree; k++ {
			dst := fmt.Sprintf("n%d", (i+k*stride)%n)
			// The type is set at creation: a stored relationship's type is
			// immutable on the paged engine (D565).
			if err := g.AddEdgeLabeled(src, dst, 0, "KNOWS"); err != nil {
				return nil, fmt.Errorf("seed AddEdgeLabeled: %w", err)
			}
		}
	}
	// A handful of :MENTORS edges among the first mentorsEdgeCount*2 nodes —
	// a genuinely rare relationship type buried inside the ~960k :KNOWS
	// edges above, reproducing the audit's own highly-selective-filter
	// measurement (rmp #1871).
	for i := 0; i < mentorsEdgeCount; i++ {
		src := fmt.Sprintf("n%d", 2*i)
		dst := fmt.Sprintf("n%d", 2*i+1)
		if err := g.AddEdgeLabeled(src, dst, 0, "MENTORS"); err != nil {
			return nil, fmt.Errorf("seed AddEdgeLabeled (mentors): %w", err)
		}
	}
	return g, nil
}

// runQuery executes query against the shared benchmark graph for b.N
// iterations, draining every row (so projection/materialisation cost is
// measured, not skipped).
func runQuery(b *testing.B, query string) {
	b.Helper()
	engine := cypher.NewEngine(benchGraph(b))
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := engine.Run(ctx, query, nil)
		if err != nil {
			b.Fatalf("Run: %v", err)
		}
		for res.Next() {
		}
		if e := res.Err(); e != nil {
			b.Fatalf("result.Err: %v", e)
		}
		if err := res.Close(); err != nil {
			b.Fatalf("result.Close: %v", err)
		}
	}
}

// runQueryColdEngine executes query against the shared benchmark graph for
// b.N iterations, constructing a FRESH Engine (and therefore a fresh, empty
// edge-type-filter cache) on every iteration. This isolates the
// [edgeTypeFilterFor] cold-miss cost — the residual, halved-but-still-O(V+E)
// rebuild — from the steady-state amortised cost runQuery measures with one
// shared, warming Engine (rmp #1871).
func runQueryColdEngine(b *testing.B, query string) {
	b.Helper()
	ctx := context.Background()
	g := benchGraph(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		engine := cypher.NewEngine(g)
		res, err := engine.Run(ctx, query, nil)
		if err != nil {
			b.Fatalf("Run: %v", err)
		}
		for res.Next() {
		}
		if e := res.Err(); e != nil {
			b.Fatalf("result.Err: %v", e)
		}
		if err := res.Close(); err != nil {
			b.Fatalf("result.Close: %v", err)
		}
	}
}

// BenchmarkCountAllPersons is a pure scan+aggregate: the scan leaf boxes one
// expr.Value per scanned node (finding P1) even though the result is a
// single integer.
func BenchmarkCountAllPersons(b *testing.B) {
	runQuery(b, `MATCH (p:Person) RETURN count(p) AS c`)
}

// BenchmarkFilterProject is a scan+filter+project: one boxed scalar per
// scanned node for the WHERE predicate, plus two boxed scalars per matching
// row for the projected columns.
func BenchmarkFilterProject(b *testing.B) {
	runQuery(b, `MATCH (p:Person) WHERE p.age > 47 RETURN p.firstName, p.age`)
}

// BenchmarkReturnWholeNode returns the bound node itself rather than any of its
// properties. It is the shape that carries the final result projection with no
// columnar path to absorb it, so it measures what the projection layer costs per
// row on the plainest read a user can write — the shape rmp #2239 found running
// through TWO stacked Project operators, each copying the other's output cell
// for cell.
func BenchmarkReturnWholeNode(b *testing.B) {
	runQuery(b, `MATCH (p:Person) RETURN p`)
}

// BenchmarkReturnWholeNodeLimited pairs with BenchmarkReturnWholeNode to cover
// the elision walking PAST a row-shape-preserving operator: Limit re-emits its
// input row untouched, so the projection beneath it already produces the result
// columns. Keeping both shapes measured stops a future change from restoring the
// stacked pair on only one of them.
func BenchmarkReturnWholeNodeLimited(b *testing.B) {
	runQuery(b, `MATCH (p:Person) RETURN p LIMIT 1000`)
}

// BenchmarkExpand1Hop is a 1-hop relationship-type-filtered expand: the
// heaviest read shape (finding P2 — re-materialised edge-label slices per
// candidate edge for the :KNOWS type filter, on top of per-row boxing).
func BenchmarkExpand1Hop(b *testing.B) {
	runQuery(b, `MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN a.firstName, b.age`)
}

// BenchmarkExpand1HopSelective_Warm reproduces the audit's own "8-row-
// selective query out of 960,000 possible" measurement (rmp #1871): the
// :MENTORS filter matches exactly mentorsEdgeCount rows out of ~960k total
// edges. Uses one shared, warming Engine across b.N iterations (the same
// pattern runQuery already uses for every other benchmark in this file), so
// after the first iteration every subsequent one hits
// [edgeTypeFilterFor]'s cache instead of rebuilding — the realistic
// steady-state cost for a read-mostly workload repeating a query against an
// unchanged graph.
func BenchmarkExpand1HopSelective_Warm(b *testing.B) {
	runQuery(b, `MATCH (a:Person)-[:MENTORS]->(b:Person) RETURN a.firstName, b.age`)
}

// BenchmarkExpand1HopSelective_Cold isolates the cold-cache cost of the
// identical selective query: a fresh Engine (and therefore an empty
// edge-type-filter cache) every iteration, so this always pays the full
// (halved by the redundant-CSR-build removal, but still O(V+E)) rebuild
// cost. Compare against BenchmarkExpand1HopSelective_Warm to see the
// amortisation the cache buys; compare against a pre-#1871 revision to see
// the redundant-build removal's own halving on this same cold path — the
// cache alone does not change this benchmark's per-op cost, since a fresh
// Engine never has a warm entry to hit.
func BenchmarkExpand1HopSelective_Cold(b *testing.B) {
	runQueryColdEngine(b, `MATCH (a:Person)-[:MENTORS]->(b:Person) RETURN a.firstName, b.age`)
}

// smallSeedSize is the node count of the short-layer seed graph. It keeps
// 104729*k mod n distinct and non-zero for k in 1..knowsOutDegree, as seedGraph
// requires.
//
// Every query shape runs the same physical plan on seedGraph(smallSeedSize) as
// on seedGraph(seedSize), measured with Engine.Profile on 2026-11-26:
// LabelCountScan for the count; NodeByLabelScan, ColumnarFilter and
// ColumnarProject for the filter; and the same with columnarExpand beneath the
// filter for both expands. No morsel-parallel plan engages at either size.
const smallSeedSize = 6000

// TestCypherScale_QueriesRun is a short-layer smoke test verifying the
// benchmark query shapes execute correctly against the seed graph — always
// run (no -bench flag required), so a broken query shape fails CI rather
// than only being caught by a benchmark nobody runs by default.
//
// It runs on seedGraph(smallSeedSize), built by the code that builds the
// benchmark graph. The same checks on the benchmark graph itself are
// TestCypherScale_QueriesRunAtBenchmarkSize, soak layer.
func TestCypherScale_QueriesRun(t *testing.T) {
	g, err := seedGraph(smallSeedSize)
	if err != nil {
		t.Fatalf("seedGraph(%d): %v", smallSeedSize, err)
	}
	fixture.CloseAtCleanup(t, g)
	checkSeedQueries(t, cypher.NewEngine(g), smallSeedSize)
}

// TestCypherScale_QueriesRunAtBenchmarkSize runs the checks of
// TestCypherScale_QueriesRun on the benchmark graph itself, seedSize nodes on a
// default engine. Layer: soak (building the graph costs about 30 s under -race).
func TestCypherScale_QueriesRunAtBenchmarkSize(t *testing.T) {
	testlayers.RequireSoak(t)
	checkSeedQueries(t, cypher.NewEngine(benchGraph(t)), seedSize)
}

// checkSeedQueries runs the benchmark query shapes on engine, whose graph is
// seedGraph(n), and checks each result.
func checkSeedQueries(t *testing.T, engine *cypher.Engine, n int) {
	t.Helper()
	ctx := context.Background()

	t.Run("count", func(t *testing.T) {
		res, err := engine.Run(ctx, `MATCH (p:Person) RETURN count(p) AS c`, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		defer func() { _ = res.Close() }()
		if !res.Next() {
			t.Fatal("expected one row")
		}
		got, ok := res.Record()["c"].(expr.IntegerValue)
		if !ok {
			t.Fatalf("c: want IntegerValue, got %T", res.Record()["c"])
		}
		if int64(got) != int64(n) {
			t.Errorf("count(p) = %d, want %d", int64(got), n)
		}
	})

	t.Run("filter_project", func(t *testing.T) {
		res, err := engine.Run(ctx, `MATCH (p:Person) WHERE p.age > 47 RETURN p.firstName, p.age`, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		defer func() { _ = res.Close() }()
		rows := 0
		for res.Next() {
			rec := res.Record()
			if _, ok := rec["p.firstName"].(expr.StringValue); !ok {
				t.Fatalf("p.firstName: want StringValue, got %T", rec["p.firstName"])
			}
			age, ok := rec["p.age"].(expr.IntegerValue)
			if !ok {
				t.Fatalf("p.age: want IntegerValue, got %T", rec["p.age"])
			}
			if int64(age) <= 47 {
				t.Errorf("row with age %d should have been filtered out", int64(age))
			}
			rows++
		}
		if err := res.Err(); err != nil {
			t.Fatalf("result.Err: %v", err)
		}
		if rows == 0 {
			t.Error("filter_project matched zero rows, want > 0")
		}
	})

	t.Run("expand_1hop", func(t *testing.T) {
		res, err := engine.Run(ctx, `MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN a.firstName, b.age`, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		defer func() { _ = res.Close() }()
		rows := 0
		for res.Next() {
			rows++
		}
		if err := res.Err(); err != nil {
			t.Fatalf("result.Err: %v", err)
		}
		want := n * knowsOutDegree
		if rows != want {
			t.Errorf("expand_1hop rows = %d, want %d", rows, want)
		}
	})

	t.Run("expand_1hop_selective", func(t *testing.T) {
		res, err := engine.Run(ctx, `MATCH (a:Person)-[:MENTORS]->(b:Person) RETURN a.firstName, b.age`, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		defer func() { _ = res.Close() }()
		rows := 0
		for res.Next() {
			rows++
		}
		if err := res.Err(); err != nil {
			t.Fatalf("result.Err: %v", err)
		}
		if rows != mentorsEdgeCount {
			t.Errorf("expand_1hop_selective rows = %d, want %d", rows, mentorsEdgeCount)
		}
	})
}

// TestMain runs the package and then closes the shared benchmark graph, the
// paged engine's in-memory store: its goroutines stop and its directory is
// deleted.
func TestMain(m *testing.M) {
	code := m.Run()
	if benchGraphVal != nil {
		if err := benchGraphVal.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "close benchmark graph:", err)
			code = 1
		}
	}
	os.Exit(code)
}
