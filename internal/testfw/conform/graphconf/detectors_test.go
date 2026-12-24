package graphconf_test

import (
	"context"
	"errors"
	"iter"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/graphconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a child process runs in TestHelperMutant.
const mutantEnv = "GOGRAPH_GRAPHCONF_MUTANT"

// closeTimeout bounds the Close of a test engine.
const closeTimeout = 60 * time.Second

// errBound is the bounded-resource error of the bound-publishes mutant.
var errBound = errors.New("mutant: bound exhausted")

// mutants are deliberately broken implementations; each must make its suite
// fail in a child process with the output TestDetectorsFire lists.
var mutants = map[string]func(t *testing.T){
	// Size counts distinct (src, dst) pairs instead of edges.
	"graph/size-ignores-parallel": func(t *testing.T) {
		graphconf.RunGraph(t, func(*testing.T, *testfw.Env) graph.Graph[int64, float64] {
			return &distinctSize{adjlist.New[int64, float64](adjlist.Config{})}
		}, graphconf.GraphCaps{})
	},
	// Every fifth AddEdge reports success and stores nothing.
	"graph/drops-edge": func(t *testing.T) {
		graphconf.RunGraph(t, func(*testing.T, *testfw.Env) graph.Graph[int64, float64] {
			return &dropsEdge{AdjList: adjlist.New[int64, float64](adjlist.Config{})}
		}, graphconf.GraphCaps{})
	},
	// A refused AddEdge still publishes its edge.
	"graph/bound-publishes": func(t *testing.T) {
		unbounded := func(*testing.T, *testfw.Env) graph.Graph[int64, float64] {
			return adjlist.New[int64, float64](adjlist.Config{})
		}
		graphconf.RunGraph(t, unbounded, graphconf.GraphCaps{
			Bounded: func(*testing.T, *testfw.Env) graph.Graph[int64, float64] {
				return &boundPublishes{AdjList: adjlist.New[int64, float64](adjlist.Config{})}
			},
			BoundErr: errBound,
		})
	},
	// View reads the newest state instead of its instant.
	"v2/stale-view": func(t *testing.T) {
		graphconf.RunGraphV2(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
			return liveViewGraph{openPaged(t, env)}
		})
	},
	// Order and Size ignore their context.
	"v2/ignores-ctx": func(t *testing.T) {
		graphconf.RunGraphV2(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
			return ignoresCtx{openPaged(t, env)}
		})
	},
	// RemoveEdge removes every parallel edge of the pair.
	"v2/remove-all-parallel": func(t *testing.T) {
		graphconf.RunGraphV2(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
			return removeAll{openPaged(t, env)}
		})
	},
	// Nodes yields in descending NodeID order.
	"view/nodes-unordered": func(t *testing.T) {
		graphconf.RunView(t, viewMutant(func(v graph.View[int64, float64], _ *testing.T) graph.View[int64, float64] {
			return reversedNodes{v}
		}), graphconf.ViewCaps{})
	},
	// Close leaves the view readable.
	"view/close-noop": func(t *testing.T) {
		graphconf.RunView(t, viewMutant(func(v graph.View[int64, float64], t *testing.T) graph.View[int64, float64] {
			t.Cleanup(v.Close)
			return closeNoop{v}
		}), graphconf.ViewCaps{})
	},
	// Neighbours yields each destination once, merging parallel edges.
	"view/merges-parallel": func(t *testing.T) {
		graphconf.RunView(t, viewMutant(func(v graph.View[int64, float64], _ *testing.T) graph.View[int64, float64] {
			return mergedNeighbours{v}
		}), graphconf.ViewCaps{})
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_GRAPHCONF_MUTANT when TestDetectorsFire re-executes the binary.
func TestHelperMutant(t *testing.T) {
	name := os.Getenv(mutantEnv)
	if name == "" {
		t.Skip("helper process for TestDetectorsFire; runs only in a child process")
	}
	testfw.Begin(t)
	m, ok := mutants[name]
	if !ok {
		t.Fatalf("unknown mutant %q", name)
	}
	m(t)
}

// TestDetectorsFire runs each mutant in a child process and requires the
// child to fail with the detector's message and the reproduce line.
func TestDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		mutant string
		want   []string
	}{
		{"graph/size-ignores-parallel", []string{"Size = ", "parallel edges count separately"}},
		{"graph/drops-edge", []string{"last operations:", "AddEdge("}},
		{"graph/bound-publishes", []string{"--- FAIL: TestHelperMutant/bounded-resource", "a refused AddEdge must publish no edge"}},
		{"v2/stale-view", []string{"--- FAIL: TestHelperMutant/view-pinned", "changed under later writes"}},
		{"v2/ignores-ctx", []string{"Order with a cancelled context: error <nil>, want context canceled", "Size with a expired context"}},
		{"v2/remove-all-parallel", []string{"must remove exactly one"}},
		{"view/nodes-unordered", []string{"ids must be strictly ascending"}},
		{"view/close-noop", []string{"Order after Close: error <nil>, want graph: view closed"}},
		{"view/merges-parallel", []string{"Neighbours(", "missing"}},
	}
	if len(cases) != len(mutants) {
		t.Fatalf("%d cases for %d mutants", len(cases), len(mutants))
	}
	for _, tc := range cases {
		t.Run(strings.ReplaceAll(tc.mutant, "/", "-"), func(t *testing.T) {
			testfw.Begin(t)
			out, err := runChild(t, tc.mutant)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", tc.mutant, err, out)
			}
			for _, w := range append(tc.want, "--- FAIL: TestHelperMutant", "REPRODUCE: GOGRAPH_TEST_SEED=") {
				if !strings.Contains(out, w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// runChild re-executes the test binary on TestHelperMutant with the mutant
// selected, and returns its combined output and exit error.
func runChild(t *testing.T, mutant string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary with fixed arguments
	cmd.Env = childEnv(mutantEnv + "=" + mutant)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// childEnv is the parent's environment plus extra, with atexit_sleep_ms=0
// appended to GORACE so that a -race child does not sleep at exit.
func childEnv(extra ...string) []string {
	goRace := "atexit_sleep_ms=0"
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if k == mutantEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GORACE="+goRace), extra...)
}

// openPaged opens an in-memory paged graph with engcfg options and closes it
// when the test ends.
func openPaged(t *testing.T, env *testfw.Env) *paged.Graph[int64, float64] {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	g, err := paged.OpenInMemory[int64, float64](t.Context(), paged.Config[int64, float64]{
		Codec: codec.Int64(), WeightCodec: codec.Float64Weight(),
	}, &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	return g
}

// distinctSize is an AdjList whose Size counts distinct (src, dst) pairs.
type distinctSize struct {
	*adjlist.AdjList[int64, float64]
}

func (g *distinctSize) Size() uint64 {
	var n uint64
	g.Mapper().Walk(func(_ graph.NodeID, k int64) bool {
		seen := map[int64]bool{}
		for d := range g.Neighbours(k) {
			if !seen[d] {
				seen[d] = true
				n++
			}
		}
		return true
	})
	return n
}

// dropsEdge is an AdjList that silently drops every fifth AddEdge.
type dropsEdge struct {
	*adjlist.AdjList[int64, float64]
	calls int
}

func (g *dropsEdge) AddEdge(src, dst int64, w float64) error {
	g.calls++
	if g.calls%5 == 0 {
		return nil
	}
	return g.AdjList.AddEdge(src, dst, w)
}

// boundPublishes is an AdjList that reports every third AddEdge as refused
// after storing it.
type boundPublishes struct {
	*adjlist.AdjList[int64, float64]
	calls int
}

func (g *boundPublishes) AddEdge(src, dst int64, w float64) error {
	err := g.AdjList.AddEdge(src, dst, w)
	g.calls++
	if err == nil && g.calls%3 == 0 {
		return errBound
	}
	return err
}

// liveViewGraph is a paged.Graph whose views read the newest state.
type liveViewGraph struct{ *paged.Graph[int64, float64] }

func (g liveViewGraph) View(context.Context) (graph.View[int64, float64], error) {
	return &liveView{g: g.Graph}, nil
}

// liveView answers every read from a view opened for that read.
type liveView struct {
	g   *paged.Graph[int64, float64]
	err error
}

func (v *liveView) Order(ctx context.Context) (uint64, error) { return v.g.Order(ctx) }
func (v *liveView) Size(ctx context.Context) (uint64, error)  { return v.g.Size(ctx) }
func (v *liveView) HasEdge(ctx context.Context, s, d int64) (bool, error) {
	return v.g.HasEdge(ctx, s, d)
}
func (v *liveView) Err() error { return v.err }
func (v *liveView) Close()     {}

func (v *liveView) Neighbours(ctx context.Context, n int64) iter.Seq2[int64, float64] {
	return func(yield func(int64, float64) bool) {
		in, err := v.g.View(ctx)
		if err != nil {
			v.err = err
			return
		}
		defer in.Close()
		for d, w := range in.Neighbours(ctx, n) {
			if !yield(d, w) {
				return
			}
		}
	}
}

func (v *liveView) Nodes(ctx context.Context) iter.Seq2[graph.NodeID, int64] {
	return func(yield func(graph.NodeID, int64) bool) {
		in, err := v.g.View(ctx)
		if err != nil {
			v.err = err
			return
		}
		defer in.Close()
		for id, k := range in.Nodes(ctx) {
			if !yield(id, k) {
				return
			}
		}
	}
}

// ignoresCtx is a paged.Graph whose Order and Size ignore their context.
type ignoresCtx struct{ *paged.Graph[int64, float64] }

func (g ignoresCtx) Order(context.Context) (uint64, error) {
	return g.Graph.Order(context.Background())
}

func (g ignoresCtx) Size(context.Context) (uint64, error) {
	return g.Graph.Size(context.Background())
}

// removeAll is a paged.Graph whose RemoveEdge removes every parallel edge.
type removeAll struct{ *paged.Graph[int64, float64] }

func (g removeAll) RemoveEdge(src, dst int64) error {
	for {
		ok, err := g.HasEdge(context.Background(), src, dst)
		if err != nil || !ok {
			return err
		}
		if err := g.Graph.RemoveEdge(src, dst); err != nil {
			return err
		}
	}
}

// viewMutant returns a factory of paged graphs whose views wrap returns.
func viewMutant(wrap func(graph.View[int64, float64], *testing.T) graph.View[int64, float64]) graphconf.GraphV2Factory {
	return func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
		return wrappedViews{openPaged(t, env), t, wrap}
	}
}

// wrappedViews is a paged.Graph whose views pass through wrap.
type wrappedViews struct {
	*paged.Graph[int64, float64]
	t    *testing.T
	wrap func(graph.View[int64, float64], *testing.T) graph.View[int64, float64]
}

func (g wrappedViews) View(ctx context.Context) (graph.View[int64, float64], error) {
	v, err := g.Graph.View(ctx)
	if err != nil {
		return nil, err
	}
	return g.wrap(v, g.t), nil
}

// reversedNodes yields Nodes in descending NodeID order.
type reversedNodes struct{ graph.View[int64, float64] }

func (v reversedNodes) Nodes(ctx context.Context) iter.Seq2[graph.NodeID, int64] {
	return func(yield func(graph.NodeID, int64) bool) {
		type pair struct {
			id graph.NodeID
			k  int64
		}
		var ps []pair
		for id, k := range v.View.Nodes(ctx) {
			ps = append(ps, pair{id, k})
		}
		slices.Reverse(ps)
		for _, p := range ps {
			if !yield(p.id, p.k) {
				return
			}
		}
	}
}

// closeNoop ignores Close; the inner view is closed at test end.
type closeNoop struct{ graph.View[int64, float64] }

func (closeNoop) Close() {}

// mergedNeighbours yields each destination once.
type mergedNeighbours struct{ graph.View[int64, float64] }

func (v mergedNeighbours) Neighbours(ctx context.Context, n int64) iter.Seq2[int64, float64] {
	return func(yield func(int64, float64) bool) {
		seen := map[int64]bool{}
		for d, w := range v.View.Neighbours(ctx, n) {
			if seen[d] {
				continue
			}
			seen[d] = true
			if !yield(d, w) {
				return
			}
		}
	}
}
