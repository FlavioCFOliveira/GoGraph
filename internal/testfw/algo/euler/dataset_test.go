//go:build soak || nightly

package euler_test

import (
	"cmp"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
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

// TestDatasetTrail verifies the Euler circuits of the generated Eulerian
// digraphs: the consecutive pairs of the trail, sorted, are the arcs of the
// graph, sorted, so each is used exactly once.
func TestDatasetTrail(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"csrfix-euler-14", "csrfix-euler-20"} {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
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
			trail, err := search.HierholzerCtx(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			if len(trail) != a.Len()+1 || trail[0] != trail[len(trail)-1] {
				t.Fatalf("trail of %d ids from %d to %d, want a circuit of %d arcs", len(trail), trail[0], trail[len(trail)-1], a.Len())
			}
			arcs, used := make([][2]graph.NodeID, a.Len()), make([][2]graph.NodeID, a.Len())
			for i := range arcs {
				arcs[i], used[i] = [2]graph.NodeID{a.Src[i], a.Dst[i]}, [2]graph.NodeID{trail[i], trail[i+1]}
			}
			order := func(x, y [2]graph.NodeID) int { return cmp.Or(cmp.Compare(x[0], y[0]), cmp.Compare(x[1], y[1])) }
			slices.SortFunc(arcs, order)
			slices.SortFunc(used, order)
			for i := range arcs {
				if arcs[i] != used[i] {
					t.Fatalf("the trail uses %v where the graph has %v", used[i], arcs[i])
				}
			}
			t.Logf("%d arcs", a.Len())
		})
	}
}
