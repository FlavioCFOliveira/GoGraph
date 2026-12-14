package audit352_test

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// buildRelGraphN builds an n-node fixture with exactly one outgoing :R
// relationship per node. Out-degree is held at 1 for EVERY n, so the work an
// honest implementation has to do per outer row is constant and total work is
// O(n). Any growth faster than linear is the implementation's, not the
// workload's — this is what makes the sweep able to distinguish "a large
// constant factor" from "a worse complexity class".
//
// It writes through the lpg API rather than Cypher. The Cypher form it replaced
// (one CREATE per node, then one `MATCH (a:P {sid:…}), (b:P {sid:…}) CREATE …`
// per relationship) scanned every :P node per relationship, Θ(n²) fixture work
// that cost ~20 s under -race and is no part of what the sweep measures. The
// graph is the same: label P, an int64 sid of 100000+i on node i, and one
// :R {w: 500000+i} relationship from node i to node (i+7) mod n.
func buildRelGraphN(tb testing.TB, n int) *lpg.Graph[string, float64] {
	g := fixture.TestStringGraph(tb)
	key := func(i int) string { return "p" + strconv.Itoa(i) }
	for i := 0; i < n; i++ {
		k := key(i)
		must(g.AddNode(k))
		must(g.SetNodeLabel(k, "P"))
		must(g.SetNodeProperty(k, "sid", lpg.Int64Value(int64(100000+i))))
	}
	for i := 0; i < n; i++ {
		src, dst := key(i), key((i+7)%n)
		must(g.AddEdgeLabeled(src, dst, 0, "R"))
		must(g.SetEdgeProperty(src, dst, "w", lpg.Int64Value(int64(500000+i))))
	}
	return g
}

// scalingShapes are the subquery shapes the scaling sweep runs. Each ships
// exactly one row per :P node on a buildRelGraphN fixture.
var scalingShapes = []struct{ name, query string }{
	{"optional_match", `MATCH (a:P) OPTIONAL MATCH (a)-[:R]->(b:P) RETURN a.sid, b.sid`},
	{"exists_subquery", `MATCH (a:P) WHERE EXISTS { MATCH (a)-[:R]->(:P) } RETURN a.sid`},
	{"count_subquery", `MATCH (a:P) RETURN a.sid AS sid, COUNT { MATCH (a)-[:R]->(:P) } AS c`},
	{"pattern_predicate", `MATCH (a:P) WHERE (a)-[:R]->(:P) RETURN a.sid`},
	{"plain_match", `MATCH (a:P) RETURN a.sid`},
}

// scalingSizes are the fixture sizes of the sweep. Small sizes:
// count_subquery is already seconds per query at n=4000.
var scalingSizes = []int{250, 500, 1000, 2000}

// TestScaling_SubqueryRowCounts is the short-layer value gate of the scaling
// sweep (rmp #2667): every shape must ship exactly n rows at every size, which
// catches a cardinality regression in OPTIONAL MATCH, EXISTS {}, COUNT {} and
// the pattern predicate. It runs each (shape, n) cell once; the timed sweep and
// its complexity fit are TestScaling_SubqueryComplexity, soak layer.
func TestScaling_SubqueryRowCounts(t *testing.T) {
	if testing.Short() {
		t.Skip("scaling sweep is skipped under -short; it is a short-LAYER test but not a -short one")
	}
	runScalingSweep(t, 1)
}

// TestScaling_SubqueryComplexity fits log(time) against log(n) for each shape.
// The fitted exponent is the complexity class: ~1.0 is linear in the number of
// outer rows (correct for a fixed out-degree of 1), ~2.0 means every outer row
// is doing work proportional to the whole graph.
//
// Layer: soak (testlayers.RequireSoak). The fit is logged, never asserted, so
// its subject is a measurement: one untimed warm-up and three timed runs per
// cell. Its value assertion — every shape ships exactly n rows at every size —
// also runs in the short layer, once per cell, as TestScaling_SubqueryRowCounts.
//
//	go test -tags=soak -run '^TestScaling_SubqueryComplexity$' -v -timeout 40m ./bench/audit352/
func TestScaling_SubqueryComplexity(t *testing.T) {
	testlayers.RequireSoak(t)
	timings := runScalingSweep(t, 4)

	t.Logf("%-20s %12s %12s %12s %12s", "shape", "n=250", "n=500", "n=1000", "n=2000")
	for _, s := range scalingShapes {
		t.Logf("%-20s %11.3fms %11.3fms %11.3fms %11.3fms", s.name,
			timings[scalingKey{s.name, 250}]*1e3, timings[scalingKey{s.name, 500}]*1e3,
			timings[scalingKey{s.name, 1000}]*1e3, timings[scalingKey{s.name, 2000}]*1e3)
	}
	t.Logf("")
	t.Logf("%-20s %10s %10s   %s", "shape", "exponent", "r2", "verdict")
	for _, s := range scalingShapes {
		lx := make([]float64, 0, len(scalingSizes))
		ly := make([]float64, 0, len(scalingSizes))
		for _, n := range scalingSizes {
			lx = append(lx, math.Log(float64(n)))
			ly = append(ly, math.Log(timings[scalingKey{s.name, n}]))
		}
		a, b, r2 := olsFitXY(lx, ly)
		_ = a
		verdict := "sub-linear / linear"
		switch {
		case b > 1.7:
			verdict = "QUADRATIC — per-row work grows with graph size"
		case b > 1.3:
			verdict = "super-linear"
		}
		t.Logf("%-20s %10.3f %10.5f   %s", s.name, b, r2, verdict)
	}
}

// scalingKey indexes one cell of the scaling sweep.
type scalingKey struct {
	shape string
	n     int
}

// runScalingSweep builds the fixture at every scalingSizes n and runs every
// scalingShapes query reps times on it, failing the test unless every run ships
// exactly n rows. With reps > 1 the first run is an untimed warm-up and the
// result maps each cell to the median of the remaining runs, so a single
// scheduling hiccup cannot set the point; with reps == 1 the map holds that one
// run's time.
func runScalingSweep(t *testing.T, reps int) map[scalingKey]float64 {
	t.Helper()
	timings := map[scalingKey]float64{}
	for _, n := range scalingSizes {
		g := buildRelGraphN(t, n)
		engine := cypher.NewEngine(g)
		ctx := context.Background()
		for _, s := range scalingShapes {
			var samples []float64
			for rep := 0; rep < reps; rep++ {
				start := time.Now()
				res, err := engine.Run(ctx, s.query, nil)
				if err != nil {
					t.Fatalf("%s n=%d: %v", s.name, n, err)
				}
				rows := 0
				for res.Next() {
					rows++
				}
				if e := res.Err(); e != nil {
					t.Fatalf("%s n=%d: %v", s.name, n, e)
				}
				if err := res.Close(); err != nil {
					t.Fatalf("%s n=%d close: %v", s.name, n, err)
				}
				el := time.Since(start).Seconds()
				if rows != n {
					t.Fatalf("%s n=%d shipped %d rows, want %d", s.name, n, rows, n)
				}
				if rep > 0 || reps == 1 {
					samples = append(samples, el)
				}
			}
			timings[scalingKey{s.name, n}] = medianOf(samples)
		}
		t.Logf("n=%d fixture done", n)
	}
	return timings
}

// olsFitXY is olsFit over explicit x/y slices (the log-log fit needs floats
// for x, which fitPoint's integer k cannot carry).
func olsFitXY(xs, ys []float64) (a, b, r2 float64) {
	n := float64(len(xs))
	var sx, sy, sxx, sxy float64
	for i := range xs {
		sx += xs[i]
		sy += ys[i]
		sxx += xs[i] * xs[i]
		sxy += xs[i] * ys[i]
	}
	b = (n*sxy - sx*sy) / (n*sxx - sx*sx)
	a = (sy - b*sx) / n
	mean := sy / n
	var ssTot, ssRes float64
	for i := range xs {
		pred := a + b*xs[i]
		ssRes += (ys[i] - pred) * (ys[i] - pred)
		ssTot += (ys[i] - mean) * (ys[i] - mean)
	}
	if ssTot == 0 {
		return a, b, math.NaN()
	}
	return a, b, 1 - ssRes/ssTot
}
