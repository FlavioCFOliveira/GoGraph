package centrality

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// warmStartGraphs builds a random directed graph of n nodes and 4n edges,
// snapshots it, then adds `extra` further random edges and snapshots it
// again: the "incrementally changed graph" of rmp #2198. Node values map to
// the same NodeIDs in both snapshots because the AdjList's mapper is shared.
func warmStartGraphs(t testing.TB, n, extra int) (before, after *csr.CSR[int64]) {
	t.Helper()
	a := adjlist.New[int, int64](adjlist.Config{})
	r := rand.New(rand.NewPCG(2198, uint64(n))) //nolint:gosec // deterministic test RNG
	for i := 0; i < 4*n; i++ {
		if err := a.AddEdge(r.IntN(n), r.IntN(n), 1); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
	}
	before = csr.BuildFromAdjList(a)
	for i := 0; i < extra; i++ {
		if err := a.AddEdge(r.IntN(n), r.IntN(n), 1); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
	}
	after = csr.BuildFromAdjList(a)
	return before, after
}

func l1Distance(a, b []float64) float64 {
	var d float64
	for i := range a {
		d += math.Abs(a[i] - b[i])
	}
	return d
}

// TestPageRanker_RunFrom_ConvergesToColdResult is the differential test of
// rmp #2198 AC1 and AC2. On an incrementally changed graph, RunFrom seeded
// with the previous snapshot's ranks must (1) land within the convergence
// bound of the cold run — both iterates are within d/(1-d)·tol of the same
// fixed point, so they are within 2·d/(1-d)·tol of each other in L1 — and
// (2) take fewer iterations. Both the serial push path (below the parallel
// threshold) and the parallel pull path are covered.
func TestPageRanker_RunFrom_ConvergesToColdResult(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Log("GOMAXPROCS < 2: the large case runs the serial path too")
	}
	opts := PageRankOptions{Damping: 0.85, MaxIterations: 1000, Tolerance: 1e-10}
	bound := 2 * opts.Damping / (1 - opts.Damping) * opts.Tolerance
	for _, tc := range []struct {
		name     string
		n, extra int
	}{
		{"serial", 400, 4},
		{"parallel", 3 * pageRankParallelThreshold, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := warmStartGraphs(t, tc.n, tc.extra)
			prior, _, err := NewPageRanker(before).Run(context.Background(), opts)
			if err != nil {
				t.Fatalf("prior Run: %v", err)
			}
			prior = append([]float64(nil), prior...)

			cold, coldIters, err := NewPageRanker(after).Run(context.Background(), opts)
			if err != nil {
				t.Fatalf("cold Run: %v", err)
			}
			cold = append([]float64(nil), cold...)

			warm, warmIters, err := NewPageRanker(after).RunFrom(context.Background(), opts, prior)
			if err != nil {
				t.Fatalf("RunFrom: %v", err)
			}
			if len(warm) != len(cold) {
				t.Fatalf("len(warm) = %d, len(cold) = %d", len(warm), len(cold))
			}
			if d := l1Distance(warm, cold); d > bound {
				t.Fatalf("L1(warm, cold) = %g, exceeds the convergence bound %g", d, bound)
			}
			if warmIters >= coldIters {
				t.Fatalf("warm start took %d iterations, cold %d: no acceleration", warmIters, coldIters)
			}
			t.Logf("n=%d extra=%d: cold %d iterations, warm %d", tc.n, tc.extra, coldIters, warmIters)
		})
	}
}

// TestPageRanker_RunFrom_SeedSemantics pins the documented seeding rules:
// nil and massless priors are exactly Run (bit-identical), a prior may
// alias the previous result, a short prior seeds the missing NodeIDs 0,
// and an invalid prior is rejected without disturbing the state.
func TestPageRanker_RunFrom_SeedSemantics(t *testing.T) {
	ctx := context.Background()
	opts := DefaultPageRankOptions()
	_, c := warmStartGraphs(t, 300, 0)
	pr := NewPageRanker(c)
	ref, refIters, err := pr.Run(ctx, opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	ref = append([]float64(nil), ref...)

	sameAsRun := func(t *testing.T, got []float64, iters int) {
		t.Helper()
		if iters != refIters {
			t.Fatalf("iterations = %d, want %d", iters, refIters)
		}
		for i := range ref {
			if math.Float64bits(got[i]) != math.Float64bits(ref[i]) {
				t.Fatalf("rank[%d] = %v, want bit-identical %v", i, got[i], ref[i])
			}
		}
	}

	t.Run("nil prior is Run", func(t *testing.T) {
		got, iters, err := pr.RunFrom(ctx, opts, nil)
		if err != nil {
			t.Fatalf("RunFrom: %v", err)
		}
		sameAsRun(t, got, iters)
	})
	t.Run("massless prior falls back to the cold seed", func(t *testing.T) {
		for _, prior := range [][]float64{{}, make([]float64, len(ref))} {
			got, iters, err := pr.RunFrom(ctx, opts, prior)
			if err != nil {
				t.Fatalf("RunFrom: %v", err)
			}
			sameAsRun(t, got, iters)
		}
	})
	t.Run("prior aliasing the previous result", func(t *testing.T) {
		prev, _, err := pr.Run(ctx, opts)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		got, iters, err := pr.RunFrom(ctx, opts, prev)
		if err != nil {
			t.Fatalf("RunFrom: %v", err)
		}
		// Seeded with the converged vector, the first iteration already
		// moves less than the tolerance.
		if iters > 2 {
			t.Fatalf("RunFrom(converged result) took %d iterations, want <= 2", iters)
		}
		if d := l1Distance(got, ref); d > 2*opts.Damping/(1-opts.Damping)*opts.Tolerance {
			t.Fatalf("L1(got, ref) = %g", d)
		}
	})
	t.Run("short prior seeds missing NodeIDs 0", func(t *testing.T) {
		got, _, err := pr.RunFrom(ctx, opts, ref[:len(ref)/2])
		if err != nil {
			t.Fatalf("RunFrom: %v", err)
		}
		if d := l1Distance(got, ref); d > 2*opts.Damping/(1-opts.Damping)*opts.Tolerance {
			t.Fatalf("L1(got, ref) = %g", d)
		}
	})
	t.Run("invalid prior is rejected", func(t *testing.T) {
		for _, bad := range []float64{-1, math.NaN(), math.Inf(1)} {
			prior := append([]float64(nil), ref...)
			prior[len(prior)-1] = bad
			if _, _, err := pr.RunFrom(ctx, opts, prior); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("RunFrom(prior with %v) err = %v, want ErrInvalidInput", bad, err)
			}
		}
		got, iters, err := pr.Run(ctx, opts)
		if err != nil {
			t.Fatalf("Run after rejected priors: %v", err)
		}
		sameAsRun(t, got, iters)
	})
}

// TestPageRanker_BitPin_PullPath pins the PageRanker's parallel path to the
// same digest as the one-shot (rmp #2880): the PageRanker caches its two
// contribution vectors across runs, so the second run also proves that a
// reused vector is re-seeded rather than read stale.
func TestPageRanker_BitPin_PullPath(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("the parallel pull path needs GOMAXPROCS > 1")
	}
	pr := NewPageRanker(pageRankPinGraph(t))
	opts := PageRankOptions{Damping: 0.85, MaxIterations: pageRankPinIterations, Tolerance: 1e-300}
	for run := 0; run < 2; run++ {
		ranks, iters, err := pr.Run(context.Background(), opts)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if iters != pageRankPinIterations {
			t.Fatalf("run %d: iterations = %d, want %d", run, iters, pageRankPinIterations)
		}
		if got := pageRankBitsDigest(ranks); got != pageRankPinDigest {
			t.Fatalf("run %d: digest = %#016x, want %#016x", run, got, pageRankPinDigest)
		}
	}
}

// BenchmarkPageRanker_RunFrom_Incremental records the warm-start gain of
// rmp #2198 on an incrementally changed graph above the parallel threshold:
// "cold" is Run on the changed snapshot, "warm" is RunFrom seeded with the
// previous snapshot's ranks. iters/op is the iteration count per run.
func BenchmarkPageRanker_RunFrom_Incremental(b *testing.B) {
	before, after := warmStartGraphs(b, 16*pageRankParallelThreshold, 100)
	opts := PageRankOptions{Damping: 0.85, MaxIterations: 1000, Tolerance: 1e-9}
	prior, _, err := NewPageRanker(before).Run(context.Background(), opts)
	if err != nil {
		b.Fatalf("prior: %v", err)
	}
	prior = append([]float64(nil), prior...)
	for _, warm := range []bool{false, true} {
		name := "cold"
		if warm {
			name = "warm"
		}
		b.Run(name, func(b *testing.B) {
			pr := NewPageRanker(after)
			var iters int
			b.ReportAllocs()
			for b.Loop() {
				if warm {
					_, iters, err = pr.RunFrom(context.Background(), opts, prior)
				} else {
					_, iters, err = pr.Run(context.Background(), opts)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(iters), "iters/op")
		})
	}
}
