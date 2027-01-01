package golden_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

func TestMain(m *testing.M) { testfw.Main(m) }

func manifest(t *testing.T) *golden.Manifest {
	t.Helper()
	m, err := golden.ReadManifest()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestGoldenCorpusDrift regenerates every manifest entry from its seed with the
// current generators and compares it with the graph and the parameters stored in
// the corpus and in the golden. A difference means that an oracle generator
// changed: regenerate the goldens (package documentation).
func TestGoldenCorpusDrift(t *testing.T) {
	testfw.Begin(t)
	m := manifest(t)
	for _, family := range golden.Families() {
		t.Run(family, func(t *testing.T) {
			stored, err := golden.ReadCorpus(family)
			if err != nil {
				t.Fatal(err)
			}
			now, err := m.GenerateFamily(family)
			if err != nil {
				t.Fatal(err)
			}
			if len(now.Entries) != len(stored.Entries) {
				t.Fatalf("the corpus has %d entries, the manifest %d", len(stored.Entries), len(now.Entries))
			}
			for i, want := range now.Entries {
				if a, b := inputOf(t, want), inputOf(t, stored.Entries[i]); a != b {
					t.Errorf("corpus entry %s drifted:\nstored    %s\ngenerated %s", want.ID(), b, a)
				}
				g, err := golden.Load(family, want.Name)
				if err != nil {
					t.Error(err)
					continue
				}
				if a, b := inputOf(t, want), inputOf(t, g); a != b {
					t.Errorf("golden %s drifted:\nstored    %s\ngenerated %s", want.ID(), b, a)
				}
			}
		})
	}
}

// inputOf renders the fields a golden shares with its corpus entry.
func inputOf(t *testing.T, f *golden.File) string {
	t.Helper()
	b, err := json.Marshal([]any{f.Schema, f.Family, f.Name, f.Seed, f.Input, f.Params})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestGoldens checks that every manifest entry has one golden and no golden is
// left over, that each was written by the current script with the pinned library
// versions, and that it holds exactly its family's values, all finite.
func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	script, err := os.ReadFile("gen/nx_goldens.py")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(script)
	want := map[string][]string{}
	for _, e := range manifest(t).Entries {
		want[e.Family] = append(want[e.Family], e.Name)
	}
	if len(want) != len(golden.Families()) {
		t.Errorf("the manifest has %d families, want %d", len(want), len(golden.Families()))
	}
	for _, family := range golden.Families() {
		t.Run(family, func(t *testing.T) {
			names, err := golden.Names(family)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(want[family])
			if !slices.Equal(names, want[family]) {
				t.Errorf("goldens %v, manifest entries %v", names, want[family])
			}
			if len(names) < 20 || len(names) > 60 {
				t.Errorf("%d goldens, want 20 to 60", len(names))
			}
			for _, f := range golden.LoadFamily(t, family) {
				if f.Schema != golden.SchemaVersion || f.NetworkX != golden.NetworkXVersion ||
					f.SciPy != golden.SciPyVersion || f.NumPy != golden.NumPyVersion {
					t.Errorf("%s: schema %d, networkx %s, scipy %s, numpy %s", f.ID(), f.Schema, f.NetworkX, f.SciPy, f.NumPy)
				}
				if f.GeneratorSHA256 != hex.EncodeToString(sum[:]) {
					t.Errorf("%s was written by another version of nx_goldens.py: regenerate", f.ID())
				}
				keys := slices.Clone(golden.Keys(family))
				slices.Sort(keys)
				got := make([]string, 0, len(f.Values))
				for k, raw := range f.Values {
					got = append(got, k)
					checkFinite(t, f.ID()+": "+k, raw)
				}
				slices.Sort(got)
				if !slices.Equal(got, keys) {
					t.Errorf("%s holds values %v, want %v", f.ID(), got, keys)
				}
			}
		})
	}
}

// checkFinite fails the test when a JSON value holds a string that is a
// non-finite or malformed floating-point number.
func checkFinite(t *testing.T, what string, raw json.RawMessage) {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case string:
			if v == "ok" || v == "negcycle" {
				return
			}
			one, err := json.Marshal(v)
			if err != nil {
				t.Errorf("%s: %v", what, err)
				return
			}
			if x := (golden.Values{"x": one}).Float(t, "x"); math.IsNaN(x) || math.IsInf(x, 0) {
				t.Errorf("%s: %s is not finite", what, v)
			}
		}
	}
	walk(v)
}

// TestGoldensAgreeWithReferences compares every golden with the independent
// reference of package oracle: two implementations written apart, so agreement
// proves the alignment conventions of the script.
func TestGoldensAgreeWithReferences(t *testing.T) {
	testfw.Begin(t)
	checks := referenceChecks()
	euler := map[bool]int{}
	for _, family := range golden.Families() {
		t.Run(family, func(t *testing.T) {
			check, ok := checks[family]
			if !ok {
				t.Fatalf("family %s has no reference check", family)
			}
			for _, f := range golden.LoadFamily(t, family) {
				if err := check(t, f); err != nil {
					t.Errorf("%s: %v", f.ID(), err)
				}
				if family == "euler" {
					euler[f.Values.Bool(t, "directed_trail")]++
				}
			}
		})
	}
	if euler[true] < 5 || euler[false] < 5 {
		t.Errorf("euler verdicts %v: want at least 5 of each", euler)
	}
}

func referenceChecks() map[string]func(t *testing.T, f *golden.File) error {
	equal := func(got, want any) error { return oracle.Identical(want, got) }
	scores := func(tol float64, ref func(t *testing.T, f *golden.File) ([]float64, error)) func(*testing.T, *golden.File) error {
		return func(t *testing.T, f *golden.File) error {
			want, err := ref(t, f)
			return errors.Join(err, oracle.WithinAbs(want, f.Values.Floats(t, "score"), tol))
		}
	}
	betweenness := func(weighted bool) func(*testing.T, *golden.File) error {
		return func(t *testing.T, f *golden.File) error {
			ref := oracle.Betweenness[float64]
			if weighted {
				ref = oracle.WeightedBetweenness[float64]
			}
			g := f.Graph(t)
			sym := f.Values.Floats(t, "undirected")
			for i := range sym {
				sym[i] *= golden.UndirectedFactor
			}
			return errors.Join(oracle.WithinRat(ref(g), f.Values.Floats(t, "directed"), 1e-12),
				oracle.WithinRat(ref(g.Symmetric()), sym, 1e-12))
		}
	}
	return map[string]func(t *testing.T, f *golden.File) error{
		"bfs": func(t *testing.T, f *golden.File) error {
			g := f.Graph(t)
			return errors.Join(equal(f.Values.Hops(t, "dist"), oracle.Hops(g, g.Source)),
				equal(f.Values.Hops(t, "dist_sym"), oracle.Hops(g.Symmetric(), g.Source)))
		},
		"sssp": func(t *testing.T, f *golden.File) error {
			g := f.Graph(t)
			dist, found := f.Values.Dists(t, "dist")
			ref, _ := oracle.BellmanFord(g, g.Source)
			return errors.Join(oracle.CheckSSSP(g, g.Source, dist, nil, found), oracle.WithinAbs(ref.Dist, dist, 0))
		},
		"bellmanford": func(t *testing.T, f *golden.File) error {
			g := f.Graph(t)
			ref, ok := oracle.BellmanFord(g, g.Source)
			if err := equal(f.Values.String(t, "verdict") == "ok", ok); err != nil || !ok {
				return err
			}
			dist, found := f.Values.Dists(t, "dist")
			return errors.Join(equal(found, ref.Reached), oracle.WithinAbs(ref.Dist, dist, 0))
		},
		"apsp": func(t *testing.T, f *golden.File) error {
			ref, ok := oracle.FloydWarshall(f.Graph(t))
			if err := equal(f.Values.String(t, "verdict") == "ok", ok); err != nil || !ok {
				return err
			}
			dist, found := f.Values.DistMatrix(t, "matrix")
			return oracle.SameMatrix(ref, func(i, j graph.NodeID) (float64, bool) { return dist[i][j], found[i][j] })
		},
		"yen": func(t *testing.T, f *golden.File) error {
			g := f.Graph(t)
			all, complete := oracle.SimplePaths(g.MinCollapse(), g.Source, g.Target, 1_000_000)
			if !complete {
				t.Fatalf("%s has too many paths", f.ID())
			}
			return equal(f.Values.Floats(t, "costs"), oracle.Costs(all, f.Params.Int(t, "k")))
		},
		"topo": func(t *testing.T, f *golden.File) error {
			return equal(f.Values.Bool(t, "is_dag"), oracle.IsAcyclic(f.Graph(t)))
		},
		"scc": func(t *testing.T, f *golden.File) error {
			return oracle.CheckSCC(f.Graph(t), f.Values.Classes(t, "components"))
		},
		"wcc": func(t *testing.T, f *golden.File) error {
			want, _ := oracle.WCC(f.Graph(t))
			got, err := oracle.LabelsOf(f.Input.N, f.Values.Classes(t, "components"))
			return errors.Join(err, oracle.SamePartition(want, got))
		},
		"closure": func(t *testing.T, f *golden.File) error {
			sets := f.Values.Classes(t, "descendants")
			return oracle.CheckClosure(f.Graph(t), func(u, v graph.NodeID) bool {
				n := graph.NodeID(f.Input.N)
				return u < n && v < n && (u == v || slices.Contains(sets[u], v))
			})
		},
		"bcc": func(t *testing.T, f *golden.File) error {
			return oracle.CheckBlocks(f.Graph(t), f.Values.Classes(t, "blocks"), f.Values.Pairs(t, "bridges"), f.Values.Nodes(t, "articulation"))
		},
		"euler": func(t *testing.T, f *golden.File) error {
			d, u := oracle.DirectedEuler(f.Graph(t)), oracle.UndirectedEuler(f.Graph(t))
			return equal([]bool{
				f.Values.Bool(t, "directed_circuit"), f.Values.Bool(t, "directed_trail"),
				f.Values.Bool(t, "undirected_circuit"), f.Values.Bool(t, "undirected_trail"),
			}, []bool{d.Circuit, d.Trail, u.Circuit, u.Trail})
		},
		"kcore": func(t *testing.T, f *golden.File) error {
			return equal(f.Values.Ints(t, "coreness"), oracle.Coreness(f.Graph(t)))
		},
		"triangles": func(t *testing.T, f *golden.File) error {
			total, per := oracle.Triangles(f.Graph(t))
			got := f.Values.Ints(t, "per_node")
			for i := range per {
				if int64(got[i]) != per[i] {
					t.Errorf("%s: id %d in %d triangles, want %d", f.ID(), i, got[i], per[i])
				}
			}
			return equal(f.Values.Int(t, "total"), int(total))
		},
		"diameter": func(t *testing.T, f *golden.File) error {
			return equal(f.Values.Int(t, "diameter"), oracle.Diameter(f.Graph(t)))
		},
		"mst": func(t *testing.T, f *golden.File) error {
			ref := oracle.MinimumForest(f.Graph(t))
			return errors.Join(equal(f.Values.Int(t, "edges"), ref.Edges),
				oracle.WithinAbs([]float64{ref.Total}, []float64{f.Values.Float(t, "total")}, 0))
		},
		"matching": func(t *testing.T, f *golden.File) error {
			return equal(f.Values.Int(t, "size"), oracle.MaxMatching(f.Graph(t), f.Input.NLeft))
		},
		"assignment": func(t *testing.T, f *golden.File) error {
			m := f.CostMatrix(t)
			if m.N > 6 {
				return nil // the exhaustive reference is factorial
			}
			return oracle.WithinAbs([]float64{oracle.BestAssignment(m)}, []float64{f.Values.Float(t, "total")}, 0)
		},
		"betweenness":          betweenness(false),
		"betweenness_weighted": betweenness(true),
		"closeness": scores(1e-14, func(t *testing.T, f *golden.File) ([]float64, error) {
			return oracle.Closeness(f.Graph(t)), nil
		}),
		"harmonic": scores(1e-14, func(t *testing.T, f *golden.File) ([]float64, error) {
			return oracle.Harmonic(f.Graph(t)), nil
		}),
		"eigenvector": func(t *testing.T, f *golden.File) error {
			return oracle.CheckEigenvector(f.Graph(t), 1e-10, f.Values.Floats(t, "score"))
		},
		"katz": scores(1e-12, func(t *testing.T, f *golden.File) ([]float64, error) {
			return oracle.Katz(f.Graph(t), f.Params.Float(t, "alpha"), 1)
		}),
		"pagerank": scores(1e-12, func(t *testing.T, f *golden.File) ([]float64, error) {
			return oracle.PageRank(f.Graph(t), f.Params.Float(t, "damping"))
		}),
		"ppr": scores(1e-12, func(t *testing.T, f *golden.File) ([]float64, error) {
			g := f.Graph(t)
			return oracle.PersonalisedPageRank(g, f.Params.Float(t, "damping"), g.Source)
		}),
		"maxflow": func(t *testing.T, f *golden.File) error {
			value, _ := oracle.MaxFlow(f.Network())
			return equal(f.Values.Int(t, "value"), value)
		},
		"mincostflow": func(t *testing.T, f *golden.File) error {
			value, cost, _ := oracle.MinCostFlow(f.Network())
			return equal([]int{f.Values.Int(t, "value"), f.Values.Int(t, "cost")}, []int{value, cost})
		},
		"mincut": func(t *testing.T, f *golden.File) error {
			w := oracle.WeightMatrix(f.Graph(t))
			return equal(f.Values.Int(t, "weight"), oracle.GlobalMinCutByFlow(w, f.Input.N))
		},
		"modularity": func(t *testing.T, f *golden.File) error {
			g := f.Graph(t)
			return oracle.WithinAbs([]float64{oracle.Modularity(g, f.Params.Ints(t, "labels"), 1)},
				[]float64{f.Values.Float(t, "q")}, 1e-12)
		},
	}
}

// TestValuesReject checks that the accessors fail a test on a missing or
// mistyped value, and that a corrupted golden is detected by the reference of
// its family.
func TestValuesReject(t *testing.T) {
	testfw.Begin(t)
	v := golden.Values{"n": json.RawMessage(`"0x1p+0"`)}
	for name, get := range map[string]func(tb testing.TB){
		"missing":  func(tb testing.TB) { v.Int(tb, "absent") },
		"mistyped": func(tb testing.TB) { v.Int(tb, "n") },
		"no float": func(tb testing.TB) { golden.Values{"x": json.RawMessage(`"one"`)}.Float(tb, "x") },
	} {
		if !fails(t, get) {
			t.Errorf("%s: the accessor succeeds", name)
		}
	}
	names, err := golden.Names("maxflow")
	if err != nil {
		t.Fatal(err)
	}
	f, err := golden.Load("maxflow", names[0])
	if err != nil {
		t.Fatal(err)
	}
	f.Values["value"] = json.RawMessage(`-1`)
	if referenceChecks()["maxflow"](t, f) == nil {
		t.Error("a corrupted golden is accepted")
	}
	if _, err := golden.Load("maxflow", "absent"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("loading an absent golden: %v, want os.ErrNotExist", err)
	}
}

// failing is a testing.TB whose Fatalf panics with itself.
type failing struct{ testing.TB }

func (f *failing) Helper()               {}
func (f *failing) Fatalf(string, ...any) { panic(f) }

// fails reports whether get calls Fatalf.
func fails(t *testing.T, get func(tb testing.TB)) (failed bool) {
	t.Helper()
	f := &failing{TB: t}
	defer func() {
		if p := recover(); p != nil {
			if p != any(f) {
				panic(p)
			}
			failed = true
		}
	}()
	get(f)
	return false
}
