//go:build soak || nightly

package sssp

import (
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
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

// checkTight is the shortest-path certificate of oracle.CheckSSSP in one pass
// over the arcs of c: no arc improves a distance or leaves the found set, and
// every found id but src hangs by a tight arc from its parent in a tree rooted at
// src. Both sides of the equality are the sum the search itself formed, so it is
// exact for any weights.
func checkTight(c *csr.CSR[float64], src graph.NodeID, dist []float64, parent []graph.NodeID, found []bool) error {
	verts, edges, weights := c.VerticesSlice(), c.EdgesSlice(), c.WeightsSlice()
	if !found[src] || dist[src] != 0 || parent[src] != src {
		return fmt.Errorf("source %d: distance %v, found %t, parent %d", src, dist[src], found[src], parent[src])
	}
	tight := make([]bool, len(dist))
	tight[src] = true
	for u := range dist {
		if !found[u] {
			continue
		}
		for k := verts[u]; k < verts[u+1]; k++ {
			v, d := edges[k], dist[u]+weights[k]
			if !found[v] || dist[v] > d {
				return fmt.Errorf("arc %d→%d of weight %v improves %v (found %t) from %v", u, v, weights[k], dist[v], found[v], dist[u])
			}
			if parent[v] == graph.NodeID(u) && dist[v] == d {
				tight[v] = true
			}
		}
	}
	// Every parent chain must end at src: rooted[v] is set once it is known to.
	rooted := make([]bool, len(dist))
	rooted[src] = true
	var chain []graph.NodeID
	for v := range dist {
		if !found[v] {
			continue
		}
		if !tight[v] {
			return fmt.Errorf("id %d: its parent %d has no tight arc to it", v, parent[v])
		}
		chain = chain[:0]
		for u := graph.NodeID(v); !rooted[u]; u = parent[u] {
			if len(chain) > len(dist) {
				return fmt.Errorf("id %d: its parents form a cycle", v)
			}
			chain = append(chain, u)
		}
		for _, u := range chain {
			rooted[u] = true
		}
	}
	return nil
}

// TestDatasetSSSP runs Dijkstra on weighted datasets and Bellman–Ford also on
// the DAGs with negative weights.
func TestDatasetSSSP(t *testing.T) {
	testfw.Begin(t)
	both := map[string]intoFunc[float64]{"DijkstraInto": search.DijkstraInto[float64], "BellmanFordInto": search.BellmanFordInto[float64]}
	signed := map[string]intoFunc[float64]{"BellmanFordInto": search.BellmanFordInto[float64]}
	dijkstra := map[string]intoFunc[float64]{"DijkstraInto": search.DijkstraInto[float64]}
	for _, row := range []struct {
		name    string
		entries map[string]intoFunc[float64]
	}{
		{"kgs", dijkstra}, {"dimacs9-24k", both}, {"csrfix-grid-14", both}, {"csrfix-negdag-14", signed},
		{"csrfix-grid-20", dijkstra}, {"csrfix-rmat-20", dijkstra}, {"csrfix-negdag-20", signed},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := testfw.Begin(t)
			d := datasets.Require(t, env, row.name)
			track(t, row.name)
			c, err := datasets.CSR(t.Context(), env, row.name)
			if err != nil {
				t.Fatal(err)
			}
			n := len(c.VerticesSlice()) - 1
			src := graph.NodeID(env.Rand().IntN(n))
			for c.VerticesSlice()[src] == c.VerticesSlice()[src+1] {
				src = graph.NodeID(env.Rand().IntN(n))
			}
			if d.Source == datasets.SourceGraphalytics {
				p, err := datasets.Params(row.name)
				if err != nil {
					t.Fatal(err)
				}
				if !p.HasSSSP {
					t.Fatal("the dataset has no SSSP parameters")
				}
				src = p.SSSPSource
				if !p.Directed {
					c = c.BuildSymmetric()
				}
			}
			for name, run := range row.entries {
				dist, parent, found := make([]float64, n), make([]graph.NodeID, n), make([]bool, n)
				if err := errors.Join(run(t.Context(), c, src, dist, parent, found), checkTight(c, src, dist, parent, found)); err != nil {
					t.Errorf("%s from %d: %v", name, src, err)
					continue
				}
				if d.Source != datasets.SourceGraphalytics {
					continue
				}
				ref, err := datasets.Reference(row.name, datasets.AlgoSSSP)
				if err != nil {
					t.Fatal(err)
				}
				worst, err := datasets.EpsilonMatch(datasets.SSSPDistances(dist, found), ref.Floats)
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
				t.Logf("%s: largest relative error %g", name, worst)
			}
		})
	}
}

// TestDatasetStore duels the Dijkstra entry points on a subsample of kgs, whose
// weights are not exact in binary, loaded into a paged store.
func TestDatasetStore(t *testing.T) {
	env := testfw.Begin(t)
	const name = "kgs"
	datasets.Require(t, env, name)
	track(t, name)
	arcs, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if arcs, err = datasets.Subsample(env, arcs, 300); err != nil {
		t.Fatal(err)
	}
	g := &oracle.Graph[float64]{N: arcs.N, Target: graph.NodeID(arcs.N - 1)}
	for i := range arcs.Src {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: arcs.Src[i], To: arcs.Dst[i], W: arcs.W[i]})
	}
	ls := oracle.LoadStore(t, env, g)
	t.Logf("%d nodes, %d relationships", g.N, len(g.Arcs))
	oracle.DuelStore(t, ls, search.ProjectOutgoing, search.DijkstraAPSPCtx[float64], search.DijkstraAPSPStore[float64])
	oracle.DuelStore(t, ls, search.ProjectOutgoing, search.FloydWarshallCtx[float64], search.FloydWarshallStore[float64])
}
