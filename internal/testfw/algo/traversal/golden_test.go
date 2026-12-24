package traversal

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func depthsOf(t *testing.T, n int, w walk) []int {
	t.Helper()
	got, err := record(w)
	if err != nil {
		t.Errorf("%s: %v", w.name, err)
	}
	return oracle.Depths(n, got)
}

func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	checks := map[string]func(t *testing.T, f *golden.File){
		"bfs": func(t *testing.T, f *golden.File) {
			g := f.Graph(t)
			c := g.CSR(t)
			dist := f.Values.Hops(t, "dist")
			if err := oracle.Identical(dist, depthsOf(t, g.N, bfsWalks(c, g.Source)[1])); err != nil {
				t.Errorf("BFS: %v", err)
			}
			for _, w := range directionOptWalks(c.BuildSymmetric(), g.Source) {
				if err := oracle.Identical(f.Values.Hops(t, "dist_sym"), depthsOf(t, g.N, w)); err != nil {
					t.Errorf("%s: %v", w.name, err)
				}
			}
			for v, depth := range depthsOf(t, g.N, dfsWalks(c, g.Source)[1]) {
				if (depth >= 0) != (dist[v] >= 0) {
					t.Errorf("DFS visits id %d: %t, reachable: %t", v, depth >= 0, dist[v] >= 0)
				}
			}
			for v, want := range dist {
				path, err := search.BiBFS(c, g.Source, graph.NodeID(v))
				if verr := judgeHopPath(oracle.Convert[int64](g), g.Source, graph.NodeID(v), want, path, err); verr != nil {
					t.Errorf("BiBFS: %v", verr)
				}
			}
		},
		"topo": func(t *testing.T, f *golden.File) {
			_, err := search.TopologicalSort(f.Graph(t).CSR(t))
			if dag := f.Values.Bool(t, "is_dag"); dag != (err == nil) || (!dag && !errors.Is(err, search.ErrCycle)) {
				t.Errorf("error %v for is_dag %t", err, dag)
			}
		},
		"scc": func(t *testing.T, f *golden.File) {
			if err := oracle.SameClasses(f.Values.Classes(t, "components"), search.TarjanSCC(f.Graph(t).CSR(t))); err != nil {
				t.Error(err)
			}
		},
		"wcc": func(t *testing.T, f *golden.File) {
			g := f.Graph(t)
			classes := f.Values.Classes(t, "components")
			want, err := oracle.LabelsOf(g.N, classes)
			if err != nil {
				t.Fatal(err)
			}
			got, k, err := search.WCC(g.CSR(t))
			// Components are listed by smallest id: GoGraph's numbering.
			if err := errors.Join(err, oracle.Identical(want, got)); err != nil || k != len(classes) {
				t.Errorf("%d components, want %d: %v", k, len(classes), err)
			}
		},
		"closure": func(t *testing.T, f *golden.File) {
			g := f.Graph(t)
			tc := search.TransitiveClosure(g.CSR(t))
			for u, below := range f.Values.Classes(t, "descendants") {
				want := make([]bool, g.N)
				want[u] = true
				for _, v := range below {
					want[v] = true
				}
				for v := range want {
					if got := tc.Reachable(graph.NodeID(u), graph.NodeID(v)); got != want[v] {
						t.Errorf("Reachable(%d, %d) = %t, want %t", u, v, got, want[v])
					}
				}
			}
		},
	}
	for family, check := range checks {
		files := golden.LoadFamily(t, family)
		for _, f := range files {
			t.Run(f.ID(), func(t *testing.T) { testfw.Begin(t); check(t, f) })
		}
		t.Logf("%s: %d goldens compared", family, len(files))
	}
}

// TestGraphalytics compares BFS and WCC with the reference outputs of the two
// LDBC Graphalytics example datasets.
func TestGraphalytics(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"example-directed", "example-undirected"} {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			datasets.Require(t, env, name)
			arcs, err := datasets.Arcs(t.Context(), env, name)
			if err != nil {
				t.Fatal(err)
			}
			params, err := datasets.Params(name)
			if err != nil {
				t.Fatal(err)
			}
			c, err := arcs.CSR()
			if err != nil {
				t.Fatal(err)
			}
			walks := bfsWalks(c, params.BFSSource)
			if !arcs.Directed {
				c = c.BuildSymmetric()
				walks = append(bfsWalks(c, params.BFSSource), directionOptWalks(c, params.BFSSource)...)
			}
			for _, w := range walks {
				depths := make([]int64, arcs.N)
				for v, d := range depthsOf(t, arcs.N, w) {
					depths[v] = int64(d)
					if d < 0 {
						depths[v] = datasets.Infinity
					}
				}
				if err := datasets.ExactMatch(depths, reference(t, name, datasets.AlgoBFS)); err != nil {
					t.Errorf("%s: %v", w.name, err)
				}
			}
			checkWCCReference(t, name, arcs.N, c)
		})
	}
}

func checkWCCReference(t *testing.T, name string, n int, c *csr.CSR[float64]) {
	t.Helper()
	labels, _, err := search.WCC(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := datasets.EquivalenceMatch(datasets.ComponentLabels(labels, n), reference(t, name, datasets.AlgoWCC)); err != nil {
		t.Errorf("WCC: %v", err)
	}
}

func reference(t *testing.T, name, alg string) []int64 {
	t.Helper()
	ref, err := datasets.Reference(name, alg)
	if err != nil {
		t.Fatal(err)
	}
	return ref.Ints
}
