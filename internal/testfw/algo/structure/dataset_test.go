//go:build soak || nightly

package structure_test

import (
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/search"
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

// TestDatasetTriangles compares the local clustering coefficients of kgs with
// the Graphalytics reference. The count runs once, with 8 workers: a serial one
// takes minutes under the race detector.
func TestDatasetTriangles(t *testing.T) {
	env := testfw.Begin(t)
	const name = "kgs"
	datasets.Require(t, env, name)
	track(t, name)
	a, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	c, err := a.CSR()
	if err != nil {
		t.Fatal(err)
	}
	sym := c.BuildSymmetric()
	total, perNode, err := search.CountTrianglesParallelCtx(t.Context(), sym, 8)
	if err != nil {
		t.Fatal(err)
	}
	lcc, err := datasets.LCCValues(a, sym, perNode)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := datasets.Reference(name, datasets.AlgoLCC)
	if err != nil {
		t.Fatal(err)
	}
	worst, err := datasets.EpsilonMatch(lcc, ref.Floats)
	if err != nil {
		t.Error(err)
	}
	t.Logf("%d triangles, largest relative error %g", total, worst)
}

// TestDatasetTrianglesParallel compares every parallel count with the serial one
// on a subsample of kgs, which is dense: 5000 nodes hold several 10^5 edges.
func TestDatasetTrianglesParallel(t *testing.T) {
	env := testfw.Begin(t)
	const name = "kgs"
	datasets.Require(t, env, name)
	track(t, name)
	a, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if a, err = datasets.Subsample(env, a, 5_000); err != nil {
		t.Fatal(err)
	}
	c, err := a.CSR()
	if err != nil {
		t.Fatal(err)
	}
	sym := c.BuildSymmetric()
	total, perNode, err := search.CountTrianglesCtx(t.Context(), sym)
	if err != nil || total == 0 {
		t.Fatalf("%d triangles, error %v", total, err)
	}
	for _, nw := range []int{2, 8} {
		sum, per, err := search.CountTrianglesParallelCtx(t.Context(), sym, nw)
		if err != nil || sum != total || !slices.Equal(per, perNode) {
			t.Errorf("%d workers: %d triangles (error %v), serial %d; per node equal: %t", nw, sum, err, total, slices.Equal(per, perNode))
		}
	}
	t.Logf("%d nodes, %d edges, %d triangles", a.N, a.Len(), total)
}
