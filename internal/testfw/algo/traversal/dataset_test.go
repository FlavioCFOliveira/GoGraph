//go:build soak || nightly

package traversal

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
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

// arcsOf calls yield for every arc of c until it returns an error.
func arcsOf(c *csr.CSR[float64], yield func(u, v graph.NodeID) error) error {
	verts, edges := c.VerticesSlice(), c.EdgesSlice()
	for u := range len(verts) - 1 {
		for k := verts[u]; k < verts[u+1]; k++ {
			if err := yield(graph.NodeID(u), edges[k]); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkLayers is the layer certificate of oracle.CheckBFS on a depth vector, in
// one pass over the arcs: no arc from a reached id to an unreached one or down
// more than one level, and for every reached id but src an arc from the level
// above. The oracle package builds one adjacency list per call, which these
// graphs are too large for.
func checkLayers(c *csr.CSR[float64], src graph.NodeID, depth []int) error {
	if depth[src] != 0 {
		return fmt.Errorf("depth of the source is %d", depth[src])
	}
	supported := make([]bool, len(depth))
	supported[src] = true
	if err := arcsOf(c, func(u, v graph.NodeID) error {
		if depth[u] >= 0 && (depth[v] < 0 || depth[v] > depth[u]+1) {
			return fmt.Errorf("arc %d→%d leads from depth %d to %d", u, v, depth[u], depth[v])
		}
		if depth[u] >= 0 && depth[v] == depth[u]+1 {
			supported[v] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for v, d := range depth {
		if d > 0 && !supported[v] || d == 0 && graph.NodeID(v) != src {
			return fmt.Errorf("id %d at depth %d has no arc from the level above", v, d)
		}
	}
	return nil
}

// unionFind is the reference of the component certificate.
type unionFind []int32

func newUnionFind(n int) unionFind {
	u := make(unionFind, n)
	for i := range u {
		u[i] = int32(i)
	}
	return u
}

func (u unionFind) find(x int32) int32 {
	for u[x] != x {
		u[x] = u[u[x]]
		x = u[x]
	}
	return x
}

// checkComponents verifies a weak-component labelling: no label at an id
// without an arc, equal labels along every arc, numbering by first occurrence,
// and as many labels as union-find leaves components, so none is merged.
func checkComponents(c *csr.CSR[float64], got components) error {
	n := len(c.VerticesSlice()) - 1
	if len(got.Labels) != n {
		return fmt.Errorf("%d labels for %d ids", len(got.Labels), n)
	}
	uf, live := newUnionFind(n), make([]bool, n)
	if err := arcsOf(c, func(u, v graph.NodeID) error {
		if got.Labels[u] != got.Labels[v] {
			return fmt.Errorf("arc %d→%d joins labels %d and %d", u, v, got.Labels[u], got.Labels[v])
		}
		live[u], live[v] = true, true
		uf[uf.find(int32(u))] = uf.find(int32(v))
		return nil
	}); err != nil {
		return err
	}
	roots, next := 0, 0
	for v, label := range got.Labels {
		switch {
		case live[v] != (label >= 0) || (!live[v] && label != oracle.GhostLabel):
			return fmt.Errorf("id %d: live %t, label %d", v, live[v], label)
		case label > next:
			return fmt.Errorf("id %d: label %d before label %d", v, label, next)
		case label == next:
			next++
		}
		if live[v] && uf.find(int32(v)) == int32(v) {
			roots++
		}
	}
	if next != got.K || roots != got.K {
		return fmt.Errorf("k = %d, %d labels, %d components", got.K, next, roots)
	}
	return nil
}

// checkStrong verifies strongly connected components in linear time: a partition
// of the live ids, each class reached from its first member both along and
// against the arcs inside it, and an acyclic condensation.
func checkStrong(c, rev *csr.CSR[float64], classes [][]graph.NodeID) error {
	n := len(c.VerticesSlice()) - 1
	label, err := oracle.LabelsOf(n, classes)
	if err != nil {
		return err
	}
	for v, live := range c.LiveMask() {
		if live != (label[v] >= 0) {
			return fmt.Errorf("id %d: live %t, class %d", v, live, label[v])
		}
	}
	for _, g := range []*csr.CSR[float64]{c, rev} {
		verts, edges, seen := g.VerticesSlice(), g.EdgesSlice(), make([]bool, n)
		var queue []graph.NodeID
		for i, class := range classes {
			queue = append(queue[:0], class[0])
			seen[class[0]] = true
			for q := 0; q < len(queue); q++ {
				for _, v := range edges[verts[queue[q]]:verts[queue[q]+1]] {
					if label[v] == i && !seen[v] {
						seen[v] = true
						queue = append(queue, v)
					}
				}
			}
			if len(queue) != len(class) {
				return fmt.Errorf("class %d: %d of %d members reached", i, len(queue), len(class))
			}
		}
	}
	// Kahn's algorithm over the arcs between classes.
	in := make([]int, len(classes))
	if err := arcsOf(c, func(u, v graph.NodeID) error {
		if label[u] != label[v] {
			in[label[v]]++
		}
		return nil
	}); err != nil {
		return err
	}
	var ready []int
	for i, d := range in {
		if d == 0 {
			ready = append(ready, i)
		}
	}
	verts, edges := c.VerticesSlice(), c.EdgesSlice()
	for q := 0; q < len(ready); q++ {
		for _, u := range classes[ready[q]] {
			for _, v := range edges[verts[u]:verts[u+1]] {
				if l := label[v]; l != ready[q] {
					in[l]--
					if in[l] == 0 {
						ready = append(ready, l)
					}
				}
			}
		}
	}
	if len(ready) != len(classes) {
		return fmt.Errorf("the condensation has a cycle through %d classes", len(classes)-len(ready))
	}
	return nil
}

// checkOrder verifies a topological order of the live ids.
func checkOrder(c *csr.CSR[float64], order []graph.NodeID) error {
	at := make([]int, len(c.VerticesSlice())-1)
	for i, v := range order {
		if at[v] != 0 {
			return fmt.Errorf("id %d appears twice", v)
		}
		at[v] = i + 1
	}
	for v, live := range c.LiveMask() {
		if live != (at[v] > 0) {
			return fmt.Errorf("id %d: live %t, position %d", v, live, at[v])
		}
	}
	return arcsOf(c, func(u, v graph.NodeID) error {
		if at[u] >= at[v] {
			return fmt.Errorf("arc %d→%d leads backwards", u, v)
		}
		return nil
	})
}

// liveID returns a random id with an out-arc.
func liveID(r *rand.Rand, c *csr.CSR[float64]) graph.NodeID {
	verts := c.VerticesSlice()
	for {
		if v := r.IntN(len(verts) - 1); verts[v+1] > verts[v] {
			return graph.NodeID(v)
		}
	}
}

// TestDatasetTraversal runs breadth-first and depth-first search, weak and
// strong components and topological sort on the benchmark datasets: Graphalytics
// references where they exist, linear certificates everywhere.
func TestDatasetTraversal(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{
		"kgs", "cit-HepPh", "web-Google", "csrfix-rmat-14", "csrfix-grid-14", "csrfix-dag-14",
		"cit-Patents", "soc-LiveJournal1", "csrfix-rmat-20", "csrfix-simple-20", "csrfix-grid-20", "csrfix-dag-20",
	} {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			d := datasets.Require(t, env, name)
			track(t, name)
			c, err := datasets.CSR(t.Context(), env, name)
			if err != nil {
				t.Fatal(err)
			}
			src, directed := liveID(env.Rand(), c), d.Directed
			referenced := d.Source == datasets.SourceGraphalytics
			if referenced {
				p, err := datasets.Params(name)
				if err != nil {
					t.Fatal(err)
				}
				src, directed = p.BFSSource, p.Directed
			}
			sym := c.BuildSymmetric()
			if !directed {
				c = sym
			}
			checkDatasetBFS(t, name, c, sym, src, referenced)
			checkDatasetWCC(t, name, c, referenced)
			if directed {
				classes := search.TarjanSCC(c)
				if err := checkStrong(c, c.BuildReverse(), classes); err != nil {
					t.Errorf("TarjanSCC: %v", err)
				}
				order, err := search.TopologicalSort(c)
				if acyclic := len(classes) == live(c) && !loops(c); !acyclic {
					if !errors.Is(err, search.ErrCycle) {
						t.Errorf("TopologicalSort of a cyclic graph: %v", err)
					}
				} else if err := errors.Join(err, checkOrder(c, order)); err != nil {
					t.Errorf("TopologicalSort: %v", err)
				}
				t.Logf("%d strong components, topological order: %t", len(classes), err == nil)
			}
		})
	}
}

func live(c *csr.CSR[float64]) int {
	n := 0
	for _, l := range c.LiveMask() {
		if l {
			n++
		}
	}
	return n
}

func loops(c *csr.CSR[float64]) bool {
	return arcsOf(c, func(u, v graph.NodeID) error {
		if u == v {
			return search.ErrCycle
		}
		return nil
	}) != nil
}

func checkDatasetBFS(t *testing.T, name string, c, sym *csr.CSR[float64], src graph.NodeID, referenced bool) {
	t.Helper()
	n := len(c.VerticesSlice()) - 1
	reached := 0
	for i, w := range append(bfsWalks(c, src), directionOptWalks(sym, src)...) {
		g := c
		if i >= 2 {
			g = sym
		}
		depth := depthsOf(t, n, w)
		if err := checkLayers(g, src, depth); err != nil {
			t.Errorf("%s: %v", w.name, err)
		}
		if i == 0 {
			for _, d := range depth {
				if d >= 0 {
					reached++
				}
			}
		}
		if referenced && (g == c) {
			want := make([]int64, n)
			for v, d := range depth {
				want[v] = int64(d)
				if d < 0 {
					want[v] = datasets.Infinity
				}
			}
			if err := datasets.ExactMatch(want, reference(t, name, datasets.AlgoBFS)); err != nil {
				t.Errorf("%s: %v", w.name, err)
			}
		}
	}
	visited, err := record(dfsWalks(c, src)[1])
	if err != nil || len(visited) != reached {
		t.Errorf("DFS visits %d ids (error %v), BFS %d", len(visited), err, reached)
	}
	t.Logf("%d ids, %d arcs, %d reached from %d", n, len(c.EdgesSlice()), reached, src)
}

func checkDatasetWCC(t *testing.T, name string, c *csr.CSR[float64], referenced bool) {
	t.Helper()
	got, err := wrapWCC(search.WCC(c))
	if err := errors.Join(err, checkComponents(c, got)); err != nil {
		t.Errorf("WCC: %v", err)
	}
	if referenced {
		if err := datasets.EquivalenceMatch(datasets.ComponentLabels(got.Labels, len(got.Labels)), reference(t, name, datasets.AlgoWCC)); err != nil {
			t.Errorf("WCC: %v", err)
		}
	}
	for _, nw := range []int{0, 2, 3, 8} {
		other, err := wrapWCC(search.WCCParallelCtx(t.Context(), c, nw))
		if err := errors.Join(err, oracle.Identical(got, other)); err != nil {
			t.Errorf("WCCParallelCtx with %d workers against WCC: %v", nw, err)
		}
	}
	t.Logf("%d weak components", got.K)
}

// TestDatasetStore duels the Source and Store entry points with the CSR ones on
// a subsample of kgs loaded into a paged store.
func TestDatasetStore(t *testing.T) {
	env := testfw.Begin(t)
	const name = "kgs"
	datasets.Require(t, env, name)
	track(t, name)
	arcs, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if arcs, err = datasets.Subsample(env, arcs, 2000); err != nil {
		t.Fatal(err)
	}
	g := &oracle.Graph[int64]{N: arcs.N, Target: graph.NodeID(arcs.N - 1)}
	for i := range arcs.Src {
		g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: arcs.Src[i], To: arcs.Dst[i], W: 1})
	}
	ls := oracle.LoadStore(t, env, g)
	t.Logf("%d nodes, %d relationships", g.N, len(g.Arcs))
	src := ls.Graph.Source
	oracle.DuelSources(t, ls.Sources(t), oracle.Variant[[]oracle.Visit]{Name: "BFSCtx", Run: func(context.Context) ([]oracle.Visit, error) {
		return record(bfsWalks(ls.Graph.CSR(t), src)[1])
	}}, sourceVisits(search.BFSSource[int64], src), nil, func(_, got []oracle.Visit) error { return judgeDepths(ls.Graph, src, got) })
	duelStores(t, ls)
}
