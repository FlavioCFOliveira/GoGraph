package sssp

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	for family, check := range map[string]func(t *testing.T, f *golden.File){
		"sssp": goldenSSSP, "bellmanford": goldenBellmanFord, "apsp": goldenAPSP,
	} {
		files := golden.LoadFamily(t, family)
		for _, f := range files {
			t.Run(f.ID(), func(t *testing.T) { testfw.Begin(t); check(t, f) })
		}
		t.Logf("%s: %d goldens compared", family, len(files))
	}
}

// sameDists compares a single-source answer with a golden distance vector.
func sameDists(t *testing.T, name string, f *golden.File, d *search.Distances[float64], err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	want, found := f.Values.Dists(t, "dist")
	got := read(d, len(want))
	if err := oracle.Identical(answer[float64]{Dist: want, Found: found}, answer[float64]{Dist: got.Dist, Found: got.Found}); err != nil {
		t.Errorf("%s: %v", name, err)
	}
}

func goldenSSSP(t *testing.T, f *golden.File) {
	g := f.Graph(t)
	c := g.CSR(t)
	d, err := search.Dijkstra(c, g.Source)
	sameDists(t, "Dijkstra", f, d, err)
	d, err = search.BellmanFord(c, g.Source)
	sameDists(t, "BellmanFord", f, d, err)
	want, found := f.Values.Dists(t, "dist")
	zero := func(graph.NodeID) float64 { return 0 }
	for v := range want {
		dst := graph.NodeID(v)
		got, err := wrap(search.AStar(c, g.Source, dst, zero))
		if err := judgeRoute(g, g.Source, dst, want[v], found[v], false, got, err); err != nil {
			t.Errorf("AStar: %v", err)
		}
		got, err = wrap(search.BidirectionalDijkstra(c, g.Source, dst))
		if err := judgeRoute(g, g.Source, dst, want[v], found[v], false, got, err); err != nil {
			t.Errorf("BidirectionalDijkstra: %v", err)
		}
	}
}

func goldenBellmanFord(t *testing.T, f *golden.File) {
	g := f.Graph(t)
	d, err := search.BellmanFord(g.CSR(t), g.Source)
	if f.Values.String(t, "verdict") == "negcycle" {
		if !errors.Is(err, search.ErrNegativeCycle) {
			t.Errorf("error %v, want ErrNegativeCycle", err)
		}
		return
	}
	sameDists(t, "BellmanFord", f, d, err)
}

func goldenAPSP(t *testing.T, f *golden.File) {
	g := f.Graph(t)
	c := g.CSR(t)
	negative := false
	for _, a := range g.Arcs {
		negative = negative || a.W < 0
	}
	entries := signedEntries[float64]()
	if !negative {
		entries = append(entries, dijkstraEntries[float64]()...)
	}
	cyclic := f.Values.String(t, "verdict") == "negcycle"
	ref := &oracle.Matrix[float64]{N: g.N}
	if !cyclic {
		dist, found := f.Values.DistMatrix(t, "matrix")
		for u := range dist {
			ref.Dist = append(ref.Dist, dist[u]...)
			ref.Found = append(ref.Found, found[u]...)
		}
	}
	for _, e := range entries {
		m, err := e.run(t.Context(), c)
		if cyclic {
			err = refused(e, m, err, search.ErrNegativeCycle)
		} else {
			err = judgeMatrix(g, ref, m, err)
		}
		if err != nil {
			t.Errorf("%s: %v", e.name, err)
		}
	}
}

// TestGraphalytics compares Dijkstra with the SSSP reference outputs of the two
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
			if !params.HasSSSP {
				t.Fatal("the dataset has no SSSP parameters")
			}
			c, err := arcs.CSR()
			if err != nil {
				t.Fatal(err)
			}
			if !arcs.Directed {
				c = c.BuildSymmetric()
			}
			ref, err := datasets.Reference(name, datasets.AlgoSSSP)
			if err != nil {
				t.Fatal(err)
			}
			for entry, run := range map[string]intoFunc[float64]{
				"DijkstraInto": search.DijkstraInto[float64], "BellmanFordInto": search.BellmanFordInto[float64],
			} {
				dist, found := make([]float64, arcs.N), make([]bool, arcs.N)
				if err := run(t.Context(), c, params.SSSPSource, dist, make([]graph.NodeID, arcs.N), found); err != nil {
					t.Fatal(err)
				}
				if _, err := datasets.EpsilonMatch(datasets.SSSPDistances(dist, found), ref.Floats); err != nil {
					t.Errorf("%s: %v", entry, err)
				}
			}
		})
	}
}
