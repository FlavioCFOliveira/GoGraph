package sourceconf_test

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
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/sourceconf"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a child process runs in TestHelperMutant.
const mutantEnv = "GOGRAPH_SOURCECONF_MUTANT"

// fixedArcs is a small multigraph over ids [0, 5): parallel arcs, a
// self-loop, a node without out-arcs (4) and one without in-arcs (0).
var fixedArcs = [][3]int64{{0, 1, 3}, {0, 1, 4}, {0, 2, -1}, {1, 2, 2}, {2, 2, 5}, {2, 3, 1}, {3, 4, 0}, {1, 4, 7}}

// fixedFixture returns the fixture of fixedArcs over a CSRSource, its source
// replaced by wrap.
func fixedFixture(wrap func(*search.CSRSource[int64], *csr.CSR[int64]) search.AdjacencySource[int64]) sourceconf.Factory[int64] {
	return func(*testing.T, *testfw.Env) *sourceconf.Fixture[int64] {
		const n = 5
		f := &sourceconf.Fixture[int64]{Out: map[graph.NodeID][]search.Arc[int64]{}, In: map[graph.NodeID][]search.Arc[int64]{}}
		for i := range n {
			f.Nodes = append(f.Nodes, graph.NodeID(i))
		}
		f.Absent = []graph.NodeID{n, n + 1}
		for _, a := range fixedArcs {
			s, d := graph.NodeID(a[0]), graph.NodeID(a[1])
			f.Out[s] = append(f.Out[s], search.Arc[int64]{To: d, Weight: a[2]})
			f.In[d] = append(f.In[d], search.Arc[int64]{To: s, Weight: a[2]})
		}
		fwd, rev := arcsCSR(n, f.Out), arcsCSR(n, f.In)
		f.Source = wrap(search.NewCSRSource(fwd, rev), fwd)
		return f
	}
}

func arcsCSR(n int, arcs map[graph.NodeID][]search.Arc[int64]) *csr.CSR[int64] {
	vertices := make([]uint64, n+1)
	var edges []graph.NodeID
	var weights []int64
	for i := range n {
		for _, a := range arcs[graph.NodeID(i)] {
			edges, weights = append(edges, a.To), append(weights, a.Weight)
		}
		vertices[i+1] = uint64(len(edges))
	}
	return csr.FromArrays(vertices, edges, weights, uint64(n), uint64(len(edges)))
}

// TestCSRSourceFixed runs the suite over the fixed graph: the suite passes on
// a conforming source.
func TestCSRSourceFixed(t *testing.T) {
	testfw.Begin(t)
	sourceconf.Run(t, fixedFixture(func(s *search.CSRSource[int64], _ *csr.CSR[int64]) search.AdjacencySource[int64] {
		return s
	}), sourceconf.Caps{})
}

// TestAssertingCounts: the asserting wrapper counts the Out, In and Has calls
// and the arcs of a scripted traversal, records a nested start as
// misuse, but not a kept sequence, and cancels its context after k arcs.
func TestAssertingCounts(t *testing.T) {
	env := testfw.Begin(t)
	f := fixedFixture(func(s *search.CSRSource[int64], _ *csr.CSR[int64]) search.AdjacencySource[int64] { return s })(t, env)
	a := sourceconf.Asserting(f.Source)
	ctx := t.Context()
	wantArcs := 0
	for _, n := range f.Nodes { // every out-arc
		for range a.Out(ctx, n) { // counted by the wrapper
		}
		wantArcs += len(f.Out[n])
	}
	for range a.In(ctx, 2) { // one in-arc, then break
		break
	}
	wantArcs++
	if _, err := a.Has(ctx, 3); err != nil {
		t.Fatal(err)
	}
	out, in, has, arcs := a.Counts()
	if out != len(f.Nodes) || in != 1 || has != 1 || arcs != wantArcs {
		t.Fatalf("Counts() = out %d, in %d, has %d, arcs %d; want %d, 1, 1, %d", out, in, has, arcs, len(f.Nodes), wantArcs)
	}
	if m := a.Misuse(); len(m) != 0 {
		t.Fatalf("misuse recorded on a correct traversal: %v", m)
	}

	kept := a.Out(ctx, 0)
	for range a.Out(ctx, 1) {
		for range a.In(ctx, 2) { // nested start: misuse
		}
		break
	}
	for range kept { // a sequence belongs to its node: no misuse
	}
	m := a.Misuse()
	if len(m) != 1 || !strings.Contains(m[0], "In(2) started while an iteration is open") {
		t.Fatalf("Misuse() = %q, want the nested In(2)", m)
	}

	b := sourceconf.Asserting(f.Source)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.CancelAfter(2, cancel)
	got := 0
	for range b.Out(cctx, 0) {
		got++
	}
	if got != len(f.Out[0]) || !errors.Is(cctx.Err(), context.Canceled) {
		t.Fatalf("CancelAfter(2): %d arcs, ctx.Err %v; want %d arcs and a cancelled context", got, cctx.Err(), len(f.Out[0]))
	}
}

// ignoresBusy is a CSR-backed source that ignores the one-iteration rule:
// every Out and In walks at once, nested or not.
type ignoresBusy struct{ fwd *csr.CSR[int64] }

func (s ignoresBusy) Has(_ context.Context, n graph.NodeID) (bool, error) {
	return uint64(n) < uint64(s.fwd.MaxNodeID()), nil
}

func (s ignoresBusy) walk(c *csr.CSR[int64], n graph.NodeID) iter.Seq[search.Arc[int64]] {
	return func(yield func(search.Arc[int64]) bool) {
		v := c.VerticesSlice()
		if uint64(n)+1 >= uint64(len(v)) {
			return
		}
		for k := v[n]; k < v[n+1]; k++ {
			if !yield(search.Arc[int64]{To: c.EdgesSlice()[k], Weight: c.WeightsSlice()[k]}) {
				return
			}
		}
	}
}

func (s ignoresBusy) Out(_ context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	return s.walk(s.fwd, n)
}

func (s ignoresBusy) In(_ context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	return s.walk(s.fwd.BuildReverse(), n)
}

func (ignoresBusy) Err() error { return nil }

// reversedOut is a CSRSource whose Out yields each run backwards.
type reversedOut struct{ *search.CSRSource[int64] }

func (s reversedOut) Out(ctx context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	arcs := slices.Collect(s.CSRSource.Out(ctx, n))
	slices.Reverse(arcs)
	return slices.Values(arcs)
}

// sharesSequence is a CSRSource whose sequences all walk the node of the newest call.
type sharesSequence struct {
	*search.CSRSource[int64]
	newest iter.Seq[search.Arc[int64]]
}

func (s *sharesSequence) walk(yield func(search.Arc[int64]) bool) { s.newest(yield) }

func (s *sharesSequence) Out(ctx context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	s.newest = s.CSRSource.Out(ctx, n)
	return s.walk
}

func (s *sharesSequence) In(ctx context.Context, n graph.NodeID) iter.Seq[search.Arc[int64]] {
	s.newest = s.CSRSource.In(ctx, n)
	return s.walk
}

// mutants are deliberately broken sources; each must make the suite fail in
// a child process with the output TestDetectorsFire lists.
var mutants = map[string]func(t *testing.T){
	"ignores-busy": func(t *testing.T) {
		sourceconf.Run(t, fixedFixture(func(_ *search.CSRSource[int64], fwd *csr.CSR[int64]) search.AdjacencySource[int64] {
			return ignoresBusy{fwd}
		}), sourceconf.Caps{})
	},
	"shares-sequence": func(t *testing.T) {
		sourceconf.Run(t, fixedFixture(func(s *search.CSRSource[int64], _ *csr.CSR[int64]) search.AdjacencySource[int64] {
			return &sharesSequence{CSRSource: s}
		}), sourceconf.Caps{})
	},
	"reversed-order": func(t *testing.T) {
		sourceconf.Run(t, fixedFixture(func(s *search.CSRSource[int64], _ *csr.CSR[int64]) search.AdjacencySource[int64] {
			return reversedOut{s}
		}), sourceconf.Caps{})
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_SOURCECONF_MUTANT when TestDetectorsFire re-executes the binary.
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
		{"ignores-busy", []string{"--- FAIL: TestHelperMutant/busy", "a busy source must yield nothing", "want search.ErrSourceBusy"}},
		{"shares-sequence", []string{"--- FAIL: TestHelperMutant/kept", "want the arcs of its node"}},
		{"reversed-order", []string{"--- FAIL: TestHelperMutant/arcs", "out of the documented order"}},
	}
	if len(cases) != len(mutants) {
		t.Fatalf("%d cases for %d mutants", len(cases), len(mutants))
	}
	for _, tc := range cases {
		t.Run(tc.mutant, func(t *testing.T) {
			testfw.Begin(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary with fixed arguments
			cmd.Env = childEnv(mutantEnv + "=" + tc.mutant)
			b, err := cmd.CombinedOutput()
			out := string(b)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", tc.mutant, err, out)
			}
			for _, w := range append(tc.want, "REPRODUCE: GOGRAPH_TEST_SEED=") {
				if !strings.Contains(out, w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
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
