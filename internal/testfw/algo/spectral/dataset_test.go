//go:build soak || nightly

package spectral_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// track logs the wall time and the peak heap of a dataset run when it ends.
// HeapSys never shrinks, so it estimates the largest heap of the process so far.
func track(t *testing.T, name string) {
	t.Helper()
	start := time.Now()
	t.Cleanup(func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		t.Logf("dataset=%s wall=%.1fs peakheap=%dMiB", name, time.Since(start).Seconds(), m.HeapSys>>20)
	})
}

// checkFixedPoint verifies a converged PageRank vector in one pass over the arcs:
// no negative score, 0 at every id without an arc, a sum of 1, and a residual
// ‖x − F(x)‖₁ of at most d·tol, F being one application of the PageRank map.
// Sums of n terms are rounded by at most n·u relative to their value of 1, a few
// of them per check.
func checkFixedPoint(c *csr.CSR[float64], damping, tol float64, x []float64) error {
	verts, edges, mask := c.VerticesSlice(), c.EdgesSlice(), c.LiveMask()
	if len(x) != len(mask) {
		return fmt.Errorf("%d scores for %d ids", len(x), len(mask))
	}
	rounding := 8 * float64(len(x)) * oracle.U
	live, sum, dangling := 0, 0.0, 0.0
	for v, s := range x {
		if math.IsNaN(s) || s < 0 || (!mask[v] && s != 0) {
			return fmt.Errorf("id %d (live %t) scores %v", v, mask[v], s)
		}
		if mask[v] {
			live++
		}
		sum += s
		if verts[v] == verts[v+1] {
			dangling += s
		}
	}
	if math.Abs(sum-1) > rounding {
		return fmt.Errorf("the scores sum to %v", sum)
	}
	next := make([]float64, len(x))
	for v := range x {
		if mask[v] {
			next[v] = (1 - damping + damping*dangling) / float64(live)
		}
	}
	for u, s := range x {
		share := damping * s / float64(verts[u+1]-verts[u])
		for _, v := range edges[verts[u]:verts[u+1]] {
			next[v] += share
		}
	}
	if r := oracle.L1(x, next); r > damping*tol+rounding {
		return fmt.Errorf("residual %g, want at most %g", r, damping*tol+rounding)
	}
	return nil
}

// TestDatasetPageRank compares the fixed-iteration run with the Graphalytics
// references, and judges the converged run of every other dataset by its
// residual; the budgeted single worker and the parallel run must agree.
func TestDatasetPageRank(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"kgs", "cit-HepPh", "web-Google", "csrfix-rmat-14", "cit-Patents", "soc-LiveJournal1", "csrfix-rmat-20"} {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			d := datasets.Require(t, env, name)
			track(t, name)
			one, err := centrality.NewPageRankBudget(1)
			if err != nil {
				t.Fatal(err)
			}
			if d.Source == datasets.SourceGraphalytics {
				checkPageRankReference(t, env, name, one)
				return
			}
			c, err := datasets.CSR(t.Context(), env, name)
			if err != nil {
				t.Fatal(err)
			}
			opts := centrality.PageRankOptions{Damping: 0.85, MaxIterations: 1000, Tolerance: 1e-8}
			parallel, iterations, err := centrality.PageRankCtx(t.Context(), c, opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkFixedPoint(c, opts.Damping, opts.Tolerance, parallel); err != nil {
				t.Errorf("after %d iterations: %v", iterations, err)
			}
			opts.Budget = one
			serial, _, err := centrality.PageRankCtx(t.Context(), c, opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := oracle.WithinL1(serial, parallel, oracle.PageRankRestartTol(opts.Damping, opts.Tolerance)); err != nil {
				t.Errorf("parallel against one worker: %v", err)
			}
			t.Logf("%d ids, %d arcs, %d iterations", len(parallel), len(c.EdgesSlice()), iterations)
		})
	}
}

func checkPageRankReference(t *testing.T, env *testfw.Env, name string, one *centrality.PageRankBudget) {
	t.Helper()
	a, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	p, err := datasets.Params(name)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := datasets.PageRankOptions(&p, a)
	if err != nil {
		t.Fatal(err)
	}
	c, err := a.CSR()
	if err != nil {
		t.Fatal(err)
	}
	if !a.Directed {
		c = c.BuildSymmetric()
	}
	ref, err := datasets.Reference(name, datasets.AlgoPR)
	if err != nil {
		t.Fatal(err)
	}
	for _, budget := range []*centrality.PageRankBudget{nil, one} {
		opts.Budget = budget
		got, iterations, err := centrality.PageRankCtx(t.Context(), c, opts)
		if err != nil {
			t.Fatal(err)
		}
		worst, err := datasets.EpsilonMatch(got, ref.Floats)
		if err != nil || iterations != p.PRIterations {
			t.Errorf("one worker %t, %d iterations of %d: %v", budget != nil, iterations, p.PRIterations, err)
		}
		t.Logf("one worker %t: largest relative error %g", budget != nil, worst)
	}
}

// TestDatasetBetweenness compares serial and parallel Brandes on a subsample of
// web-Google; no reference exists at this size.
func TestDatasetBetweenness(t *testing.T) {
	env := testfw.Begin(t)
	const name = "web-Google"
	datasets.Require(t, env, name)
	track(t, name)
	a, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if a, err = datasets.Subsample(env, a, 10_000); err != nil {
		t.Fatal(err)
	}
	c, err := a.CSR()
	if err != nil {
		t.Fatal(err)
	}
	serial, err := centrality.BetweennessCtx(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	positive := 0
	for _, s := range serial {
		if s > 0 {
			positive++
		}
	}
	if positive == 0 {
		t.Error("no id lies on a shortest path")
	}
	for _, nw := range []int{2, 8} {
		got, err := centrality.BetweennessParallelCtx(t.Context(), c, nw)
		if err != nil {
			t.Fatal(err)
		}
		if err := oracle.WithinRel(serial, got, oracle.BrandesParallelTol(a.N)); err != nil {
			t.Errorf("%d workers against the serial algorithm: %v", nw, err)
		}
	}
	t.Logf("%d nodes, %d arcs, %d positive scores", a.N, a.Len(), positive)
}
