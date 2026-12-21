package datasets_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestCatalogueLayers pins every catalogue row to the layer task 3642
// states for it, and the catalogue to exactly these rows.
func TestCatalogueLayers(t *testing.T) {
	testfw.Begin(t)
	want := map[string]testfw.LayerKind{
		"example-directed": testfw.Short, "example-undirected": testfw.Short, "kgs": testfw.Soak,
		"dota-league": testfw.Nightly, "cit-Patents": testfw.Nightly,
		"cit-HepPh": testfw.Soak, "web-Google": testfw.Soak, "soc-LiveJournal1": testfw.Nightly,
		"graph500-rmat-6": testfw.Short, "graph500-rmat-14": testfw.Soak, "graph500-rmat-20": testfw.Nightly,
		"dimacs9-24k": testfw.Soak, "snb-tiny": testfw.Short, "snb-default": testfw.Soak,
		"ldbc-sf1": testfw.Nightly, "portalbase-tiny": testfw.Short, "portalbase-full": testfw.Nightly,
	}
	for _, gen := range []string{"rmat", "simple", "grid", "negdag", "dag", "euler"} {
		want["csrfix-"+gen+"-8"] = testfw.Short
		want["csrfix-"+gen+"-14"] = testfw.Soak
		want["csrfix-"+gen+"-20"] = testfw.Nightly
	}
	rows := datasets.Catalogue()
	if len(rows) != len(want) {
		t.Errorf("catalogue has %d rows, want %d", len(rows), len(want))
	}
	seen := map[string]bool{}
	for _, d := range rows {
		t.Run(d.Name, func(t *testing.T) {
			layer, ok := want[d.Name]
			switch {
			case !ok:
				t.Fatalf("unexpected row %q", d.Name)
			case seen[d.Name]:
				t.Fatalf("row %q listed twice", d.Name)
			case d.Layer != layer:
				t.Fatalf("layer %d, want %d", d.Layer, layer)
			}
			seen[d.Name] = true
			if got, ok := datasets.Lookup(d.Name); !ok || got.Name != d.Name {
				t.Fatalf("Lookup(%q) = %v, %t", d.Name, got.Name, ok)
			}
		})
	}
	if _, ok := datasets.Lookup("no-such-dataset"); ok {
		t.Error("Lookup accepted an unknown name")
	}
}

// TestShortRowsLoad loads every short-layer row: load checks the realised
// node and arc counts and the shape flags against the catalogue, and the CSR
// must hold every arc.
func TestShortRowsLoad(t *testing.T) {
	env := testfw.Begin(t)
	t.Setenv(datasets.EnvCache, env.TempDir())
	for _, d := range datasets.Catalogue() {
		if d.Layer != testfw.Short {
			continue
		}
		t.Run(d.Name, func(t *testing.T) {
			datasets.Require(t, env, d.Name)
			a, err := datasets.Arcs(t.Context(), env, d.Name)
			if err != nil {
				t.Fatal(err)
			}
			c, err := a.CSR()
			if err != nil {
				t.Fatal(err)
			}
			if int(c.Size()) != a.Len() || int(c.MaxNodeID()) != a.N {
				t.Fatalf("CSR size %d, MaxNodeID %d; arcs %d, N %d", c.Size(), c.MaxNodeID(), a.Len(), a.N)
			}
		})
	}
}

// graphalyticsRun is one algorithm run on a Graphalytics example, its output
// in the specification's form.
type graphalyticsRun struct {
	ints   []int64
	floats []float64
}

// runGraphalytics runs GoGraph's kernel for alg on a, as the bench's
// GraphalyticsCheck does, and returns its output or an error.
func runGraphalytics(t *testing.T, alg string, p *datasets.GraphalyticsParams, a *datasets.ArcSet, c *csr.CSR[float64]) (graphalyticsRun, error) {
	t.Helper()
	ctx := t.Context()
	view := c
	if !a.Directed {
		view = c.BuildSymmetric()
	}
	switch alg {
	case datasets.AlgoBFS:
		depth := make([]int64, a.N)
		for i := range depth {
			depth[i] = datasets.Infinity
		}
		search.BFS(view, p.BFSSource, func(v graph.NodeID, k int) bool {
			depth[v] = int64(k)
			return true
		})
		return graphalyticsRun{ints: depth}, nil
	case datasets.AlgoSSSP:
		n := int(view.MaxNodeID())
		dist, parent, found := make([]float64, n), make([]graph.NodeID, n), make([]bool, n)
		if err := search.DijkstraInto(ctx, view, p.SSSPSource, dist, parent, found); err != nil {
			return graphalyticsRun{}, err
		}
		return graphalyticsRun{floats: datasets.SSSPDistances(dist, found)}, nil
	case datasets.AlgoWCC:
		comp, _, err := search.WCC(c)
		return graphalyticsRun{ints: datasets.ComponentLabels(comp, a.N)}, err
	case datasets.AlgoPR:
		opts, err := datasets.PageRankOptions(p, a)
		if err != nil {
			return graphalyticsRun{}, err
		}
		ranks, _, err := centrality.PageRankCtx(ctx, view, opts)
		return graphalyticsRun{floats: ranks}, err
	case datasets.AlgoCDLP:
		opts, err := datasets.CDLPOptions(p, a)
		if err != nil {
			return graphalyticsRun{}, err
		}
		labels, err := community.LabelPropagationLabelsCtx(ctx, c.BuildSymmetric(), opts)
		return graphalyticsRun{ints: datasets.CDLPLabels(labels, a)}, err
	default:
		sym := c.BuildSymmetric()
		_, tri, err := search.CountTrianglesCtx(ctx, sym)
		if err != nil {
			return graphalyticsRun{}, err
		}
		lcc, err := datasets.LCCValues(a, sym, tri)
		return graphalyticsRun{floats: lcc}, err
	}
}

// TestGraphalyticsExamples runs every Graphalytics algorithm on both example
// datasets and compares with the reference under the specification's rule
// (exact for BFS and CDLP, equivalence for WCC, epsilon for PR, SSSP, LCC),
// then perturbs one value of the output and requires the comparator to fail.
// LCC on the directed example is refused with ErrUnsupported.
func TestGraphalyticsExamples(t *testing.T) {
	env := testfw.Begin(t)
	for _, name := range []string{"example-directed", "example-undirected"} {
		t.Run(name, func(t *testing.T) {
			datasets.Require(t, env, name)
			p, err := datasets.Params(name)
			if err != nil {
				t.Fatal(err)
			}
			a, err := datasets.Arcs(t.Context(), env, name)
			if err != nil {
				t.Fatal(err)
			}
			c, err := a.CSR()
			if err != nil {
				t.Fatal(err)
			}
			for _, alg := range []string{datasets.AlgoBFS, datasets.AlgoSSSP, datasets.AlgoWCC, datasets.AlgoPR, datasets.AlgoCDLP, datasets.AlgoLCC} {
				t.Run(alg, func(t *testing.T) {
					out, err := runGraphalytics(t, alg, &p, a, c)
					if alg == datasets.AlgoLCC && a.Directed {
						if !errors.Is(err, datasets.ErrUnsupported) {
							t.Fatalf("LCC on a directed dataset: %v, want ErrUnsupported", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					ref, err := datasets.Reference(name, alg)
					if err != nil {
						t.Fatal(err)
					}
					checkAndPerturb(t, env, alg, out, ref)
				})
			}
		})
	}
}

// checkAndPerturb compares out with ref under alg's rule, then changes one
// value and requires the comparison to fail with ErrMismatch.
func checkAndPerturb(t *testing.T, env *testfw.Env, alg string, out graphalyticsRun, ref *datasets.ReferenceOutput) {
	t.Helper()
	compare := func(o graphalyticsRun) error {
		switch alg {
		case datasets.AlgoBFS, datasets.AlgoCDLP:
			return datasets.ExactMatch(o.ints, ref.Ints)
		case datasets.AlgoWCC:
			return datasets.EquivalenceMatch(o.ints, ref.Ints)
		default:
			_, err := datasets.EpsilonMatch(o.floats, ref.Floats)
			return err
		}
	}
	if err := compare(out); err != nil {
		t.Fatal(err)
	}
	bad := graphalyticsRun{ints: slices.Clone(out.ints), floats: slices.Clone(out.floats)}
	if bad.ints != nil {
		i := env.Rand().IntN(len(bad.ints))
		// A label no vertex carries: breaks exact equality and, for a vertex
		// sharing its component, the equivalence bijection.
		if alg == datasets.AlgoWCC {
			i = sharedLabel(bad.ints)
		}
		bad.ints[i] = math.MinInt64
	} else {
		i := env.Rand().IntN(len(bad.floats))
		if math.IsInf(bad.floats[i], 0) {
			bad.floats[i] = 0
		} else {
			bad.floats[i] = bad.floats[i]*(1+10*datasets.Epsilon) + 1
		}
	}
	if err := compare(bad); !errors.Is(err, datasets.ErrMismatch) {
		t.Fatalf("perturbed %s output: %v, want ErrMismatch", alg, err)
	}
}

// sharedLabel returns the index of a vertex whose label another vertex also
// carries.
func sharedLabel(labels []int64) int {
	for i := range labels {
		for j := range labels {
			if i != j && labels[i] == labels[j] {
				return i
			}
		}
	}
	return 0
}

// TestCSRCache loads a cached dataset twice: the first load writes the
// cache file, the second reads it (counted) and equals the first.
func TestCSRCache(t *testing.T) {
	env := testfw.Begin(t)
	const name = "example-directed"
	datasets.Require(t, env, name)
	dir := env.TempDir()
	t.Setenv(datasets.EnvCache, dir)
	before := datasets.CacheReads()
	first, err := datasets.CSR(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if got := datasets.CacheReads() - before; got != 0 {
		t.Fatalf("first load read the cache %d times", got)
	}
	files, err := filepath.Glob(filepath.Join(dir, name+"-v*.csr"))
	if err != nil || len(files) != 1 {
		t.Fatalf("cache files %v, %v; want one", files, err)
	}
	second, err := datasets.CSR(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if got := datasets.CacheReads() - before; got != 1 {
		t.Fatalf("second load read the cache %d times, want 1", got)
	}
	if !slices.Equal(first.VerticesSlice(), second.VerticesSlice()) || !slices.Equal(first.EdgesSlice(), second.EdgesSlice()) ||
		!slices.Equal(first.WeightsSlice(), second.WeightsSlice()) || first.Order() != second.Order() || first.Size() != second.Size() {
		t.Fatal("cached CSR differs from the loaded one")
	}
	// A cache file that cannot be read is an error, never replaced.
	if err := os.WriteFile(files[0], []byte("not a csrfile"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := datasets.CSR(t.Context(), env, name); err == nil {
		t.Fatal("a corrupt cache file was accepted")
	}
}

// innerEnv selects TestInnerRequire; it runs only in a child process.
const (
	innerEnv     = "GOGRAPH_DATASETS_INNER"
	innerNameEnv = "GOGRAPH_DATASETS_INNER_NAME"
)

// TestInnerRequire calls Require in a child process of TestRequireGates.
func TestInnerRequire(t *testing.T) {
	if os.Getenv(innerEnv) != "1" {
		t.Skip("inner test: runs only as a child process of TestRequireGates")
	}
	env := testfw.Begin(t)
	datasets.Require(t, env, os.Getenv(innerNameEnv))
	t.Log("INNER-ADMITTED")
}

// TestRequireGates runs Require in child processes: offline with an empty
// download cache skips naming the variable, require fails, an invalid mode
// fails naming the variable, a soak row skips in the short layer, and an
// available row is admitted.
func TestRequireGates(t *testing.T) {
	env := testfw.Begin(t)
	empty := env.TempDir()
	cases := []struct {
		name, dataset, mode string
		emptyCache          bool
		want                []string
	}{
		{"offline-missing", "example-directed", "offline", true, []string{"--- SKIP: TestInnerRequire", "dataset example-directed not cached at " + empty, "set GOGRAPH_TEST_DATASETS=fetch"}},
		{"default-missing", "example-directed", "", true, []string{"--- SKIP: TestInnerRequire", "set GOGRAPH_TEST_DATASETS=fetch"}},
		{"require-missing", "example-directed", "require", true, []string{"--- FAIL: TestInnerRequire", "not cached", "GOGRAPH_TEST_DATASETS=require"}},
		{"invalid-mode", "example-directed", "sometimes", true, []string{"--- FAIL: TestInnerRequire", "GOGRAPH_TEST_DATASETS"}},
		{"soak-row", "kgs", "offline", false, []string{"--- SKIP: TestInnerRequire"}},
		{"synthetic-admitted", "csrfix-grid-8", "offline", true, []string{"INNER-ADMITTED", "--- PASS: TestInnerRequire"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]string{innerNameEnv: tc.dataset, datasets.EnvMode: tc.mode}
			if tc.emptyCache {
				extra["GOGRAPH_GRAPHALYTICS_DIR"] = empty
			}
			out := runChild(t, env.TempDir(), extra)
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// runChild runs TestInnerRequire in a child of this test binary with the
// layer and framework variables removed and extra added; it returns the
// combined output.
func runChild(t *testing.T, tmp string, extra map[string]string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInnerRequire$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GOGRAPH_TEST_") || k == "SOAK_FULL" || k == "GOGRAPH_NIGHTLY" || k == "TMPDIR" || k == "GORACE" ||
			k == "GOGRAPH_GRAPHALYTICS_DIR" || k == innerEnv {
			continue
		}
		env = append(env, kv)
	}
	// A passing -race child otherwise sleeps 1 s at exit (TSAN
	// atexit_sleep_ms); race reports still fail it.
	env = append(env, innerEnv+"=1", "TMPDIR="+tmp, "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("run child: %v\n%s", err, buf.String())
	}
	return buf.String()
}

// TestSubsample checks the induced subsample on a two-component graph: the
// budget is met (continuing past an exhausted component), kept nodes keep
// their order and ids, every arc between kept nodes and no other is kept.
func TestSubsample(t *testing.T) {
	env := testfw.Begin(t)
	// Component A: path 0-1-2-3 (arcs 0→1, 1→2, 3→2); component B: 4→5, 5→6.
	a := &datasets.ArcSet{N: 7, Directed: true, Weighted: true,
		Src: []graph.NodeID{0, 1, 3, 4, 5}, Dst: []graph.NodeID{1, 2, 2, 5, 6}, W: []float64{1, 2, 3, 4, 5},
		IDs: []int64{10, 11, 12, 13, 14, 15, 16}}
	for _, budget := range []int{1, 3, 5, 7, 9} {
		t.Run("", func(t *testing.T) {
			s, err := datasets.Subsample(env, a, budget)
			if err != nil {
				t.Fatal(err)
			}
			if want := min(budget, a.N); s.N != want || len(s.IDs) != want {
				t.Fatalf("N=%d, %d ids; want %d", s.N, len(s.IDs), want)
			}
			if !slices.IsSorted(s.IDs) {
				t.Fatalf("ids %v not in dense-id order", s.IDs)
			}
			kept := map[int64]graph.NodeID{}
			for i, id := range s.IDs {
				kept[id] = graph.NodeID(i)
			}
			var want int
			for k := range a.Src {
				su, sok := kept[a.IDs[a.Src[k]]]
				sv, dok := kept[a.IDs[a.Dst[k]]]
				if !sok || !dok {
					continue
				}
				if want >= s.Len() || s.Src[want] != su || s.Dst[want] != sv || s.W[want] != a.W[k] {
					t.Fatalf("induced arc %d (%d→%d) missing or out of order in %+v", k, a.Src[k], a.Dst[k], s)
				}
				want++
			}
			if want != s.Len() {
				t.Fatalf("%d arcs kept, %d induced", s.Len(), want)
			}
			if _, err := s.CSR(); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := datasets.Subsample(env, a, 0); err == nil {
		t.Error("budget 0 accepted")
	}
}

// TestSubsampleConnected: within one component the subsample is the BFS
// ball from the root, so it is connected.
func TestSubsampleConnected(t *testing.T) {
	env := testfw.Begin(t)
	a, err := datasets.Arcs(t.Context(), env, "csrfix-grid-8")
	if err != nil {
		t.Fatal(err)
	}
	s, err := datasets.Subsample(env, a, 40)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.CSR()
	if err != nil {
		t.Fatal(err)
	}
	_, k, err := search.WCC(c)
	if err != nil || k != 1 || s.N != 40 {
		t.Fatalf("subsample of a connected grid: N=%d, %d components, %v", s.N, k, err)
	}
}

// TestBuildStore builds a topology store and an SNB store, reopens each and
// checks node and relationship counts.
func TestBuildStore(t *testing.T) {
	env := testfw.Begin(t)
	for _, name := range []string{"csrfix-rmat-8", "snb-tiny"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			a, err := datasets.Arcs(ctx, env, name)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(env.TempDir(), "store")
			if err := datasets.BuildStore(ctx, env, name, dir); err != nil {
				t.Fatal(err)
			}
			o, err := store.OpenCtx(ctx, dir, fixture.StoreOptions(nil))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := o.Close(); err != nil {
					t.Error(err)
				}
			}()
			nodes, err1 := o.Graph().Order(ctx)
			rels, err2 := o.Graph().Size(ctx)
			if err := errors.Join(err1, err2); err != nil {
				t.Fatal(err)
			}
			if int(nodes) != a.N || int(rels) != a.Len() {
				t.Fatalf("store holds %d nodes, %d relationships; dataset %d, %d", nodes, rels, a.N, a.Len())
			}
		})
	}
}

// TestComparatorEdges covers the comparators' boundary cases.
func TestComparatorEdges(t *testing.T) {
	testfw.Begin(t)
	inf := math.Inf(1)
	cases := []struct {
		name string
		err  error
	}{
		{"exact-length", datasets.ExactMatch([]int64{1}, []int64{1, 2})},
		{"equivalence-length", datasets.EquivalenceMatch(nil, []int64{1})},
		{"equivalence-merge", datasets.EquivalenceMatch([]int64{7, 7}, []int64{1, 2})},
		{"epsilon-length", second(datasets.EpsilonMatch([]float64{1}, nil))},
		{"epsilon-nan", second(datasets.EpsilonMatch([]float64{math.NaN()}, []float64{1}))},
		{"epsilon-inf", second(datasets.EpsilonMatch([]float64{1}, []float64{inf}))},
		{"epsilon-zero", second(datasets.EpsilonMatch([]float64{1e-300}, []float64{0}))},
	}
	for _, tc := range cases {
		if !errors.Is(tc.err, datasets.ErrMismatch) {
			t.Errorf("%s: %v, want ErrMismatch", tc.name, tc.err)
		}
	}
	if err := datasets.EquivalenceMatch([]int64{5, 5, 9}, []int64{1, 1, 2}); err != nil {
		t.Errorf("relabelled partition: %v", err)
	}
	if worst, err := datasets.EpsilonMatch([]float64{inf, 1 + 5e-5}, []float64{inf, 1}); err != nil || worst <= 0 {
		t.Errorf("within tolerance: %v, worst %g", err, worst)
	}
	bad := &datasets.ArcSet{N: 2, Src: []graph.NodeID{0}, Dst: []graph.NodeID{2}, W: []float64{1}}
	if _, err := bad.CSR(); err == nil {
		t.Error("an arc outside [0, N) was accepted")
	}
}

func second(_ float64, err error) error { return err }
