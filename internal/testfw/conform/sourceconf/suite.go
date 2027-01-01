package sourceconf

import (
	"context"
	"errors"
	"iter"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// Fixture is one source under test and the model it must serve.
type Fixture[W comparable] struct {
	// Source is the implementation under test.
	Source search.AdjacencySource[W]
	// Nodes are the nodes Has must report.
	Nodes []graph.NodeID
	// Absent are ids Has must not report; they have no arcs.
	Absent []graph.NodeID
	// Out and In are each node's arcs in the implementation's documented
	// order; a node without an entry has none.
	Out, In map[graph.NodeID][]search.Arc[W]
	// Revoke, required with Caps.Revoke, revokes the source's snapshot: every
	// later read must fail with an error wrapping mvcc.ErrSnapshotTooOld.
	Revoke func()
}

// Factory returns a fresh fixture for one contract test, on the subtest's t
// and Env; it releases what it allocates through t.Cleanup.
type Factory[W comparable] func(t *testing.T, env *testfw.Env) *Fixture[W]

// Caps declares the optional behaviour of an implementation that Run
// exercises. The zero value declares none.
type Caps struct {
	// Cancel declares that ctx bounds the source's reads: an iteration
	// started with a cancelled context ends with an Err wrapping it.
	Cancel bool
	// Revoke declares that the source validates its snapshot
	// (Fixture.Revoke).
	Revoke bool
}

// Run runs the AdjacencySource conformance suite against the fixtures
// factory returns, one subtest per contract test (the package documentation
// lists them). Run must be called on the test goroutine.
func Run[W comparable](t *testing.T, factory Factory[W], caps Caps) {
	t.Helper()
	t.Run("arcs", func(t *testing.T) {
		env := testfw.Begin(t)
		f := factory(t, env)
		ctx := t.Context()
		for _, n := range append(slices.Clone(f.Nodes), f.Absent...) {
			checkArcs(t, "Out", n, collect(ctx, t, f.Source, true, n), f.Out[n])
			checkArcs(t, "In", n, collect(ctx, t, f.Source, false, n), f.In[n])
		}
	})
	t.Run("has", func(t *testing.T) {
		env := testfw.Begin(t)
		f := factory(t, env)
		for _, n := range f.Nodes {
			if ok, err := f.Source.Has(t.Context(), n); err != nil || !ok {
				t.Errorf("sourceconf: Has(%d) = %t, %v; want true (a model node)", n, ok, err)
			}
		}
		for _, n := range f.Absent {
			if ok, err := f.Source.Has(t.Context(), n); err != nil || ok {
				t.Errorf("sourceconf: Has(%d) = %t, %v; want false (absent)", n, ok, err)
			}
		}
	})
	t.Run("busy", func(t *testing.T) {
		env := testfw.Begin(t)
		f := factory(t, env)
		runBusy(t, env, f)
	})
	t.Run("kept", func(t *testing.T) {
		env := testfw.Begin(t)
		f := factory(t, env)
		runKept(t, env, f)
	})
	t.Run("break-reset", func(t *testing.T) {
		env := testfw.Begin(t)
		f := factory(t, env)
		runBreakReset(t, env, f)
	})
	if caps.Cancel {
		t.Run("cancel", func(t *testing.T) {
			env := testfw.Begin(t)
			f := factory(t, env)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			for _, out := range []bool{true, false} {
				n := busiest(f, out)
				seq := f.Source.In(ctx, n)
				if out {
					seq = f.Source.Out(ctx, n)
				}
				for range seq { // drain: a cancelled read may yield before it notices
				}
				if err := f.Source.Err(); !errors.Is(err, context.Canceled) {
					t.Errorf("sourceconf: %s(%d) under a cancelled context: Err = %v, want an error wrapping context.Canceled", opName(out), n, err)
				}
			}
		})
	}
	if caps.Revoke {
		t.Run("revoke", func(t *testing.T) {
			env := testfw.Begin(t)
			f := factory(t, env)
			if f.Revoke == nil {
				t.Fatal("sourceconf: Caps.Revoke is set but Fixture.Revoke is nil")
			}
			n := busiest(f, true)
			f.Revoke()
			if _, err := f.Source.Has(t.Context(), n); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
				t.Errorf("sourceconf: Has(%d) after Revoke: error %v, want one wrapping mvcc.ErrSnapshotTooOld", n, err)
			}
			got := 0
			for range f.Source.Out(t.Context(), n) {
				got++
			}
			if err := f.Source.Err(); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
				t.Errorf("sourceconf: Out(%d) after Revoke yielded %d arcs, Err %v; want an error wrapping mvcc.ErrSnapshotTooOld", n, got, err)
			}
		})
	}
}

func opName(out bool) string {
	if out {
		return "Out"
	}
	return "In"
}

// collect ranges Out (out) or In of n through an AssertingSource, failing on
// a read error or a recorded misuse.
func collect[W comparable](ctx context.Context, t *testing.T, s search.AdjacencySource[W], out bool, n graph.NodeID) []search.Arc[W] {
	t.Helper()
	a := Asserting(s)
	seq := a.In(ctx, n)
	if out {
		seq = a.Out(ctx, n)
	}
	var got []search.Arc[W]
	for arc := range seq {
		got = append(got, arc)
	}
	if err := a.Err(); err != nil {
		t.Fatalf("sourceconf: %s(%d): Err = %v", opName(out), n, err)
	}
	if m := a.Misuse(); len(m) > 0 {
		t.Fatalf("sourceconf: %s(%d): protocol misuse %v", opName(out), n, m)
	}
	return got
}

// checkArcs compares an iteration with the model: as multisets first, then
// in the documented order.
func checkArcs[W comparable](t *testing.T, op string, n graph.NodeID, got, want []search.Arc[W]) {
	t.Helper()
	count := map[search.Arc[W]]int{}
	for _, a := range want {
		count[a]++
	}
	for _, a := range got {
		count[a]--
	}
	for a, c := range count {
		if c > 0 {
			t.Errorf("sourceconf: %s(%d) is missing %d × %+v (model arcs %v, source arcs %v)", op, n, c, a, want, got)
			return
		}
		if c < 0 {
			t.Errorf("sourceconf: %s(%d) yields %d × %+v the model does not hold (model arcs %v, source arcs %v)", op, n, -c, a, want, got)
			return
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("sourceconf: %s(%d) yields the model's arcs out of the documented order: got %v, want %v", op, n, got, want)
	}
}

// busiest returns the node with the most arcs in the direction asked (out:
// Out), the first model node when none has any.
func busiest[W comparable](f *Fixture[W], out bool) graph.NodeID {
	m := f.In
	if out {
		m = f.Out
	}
	best := f.Nodes[0]
	for _, n := range f.Nodes {
		if len(m[n]) > len(m[best]) {
			best = n
		}
	}
	return best
}

// withArcs returns the nodes with an arc in the direction asked (out: Out).
func withArcs[W comparable](f *Fixture[W], out bool) []graph.NodeID {
	m := f.In
	if out {
		m = f.Out
	}
	var nodes []graph.NodeID
	for _, n := range f.Nodes {
		if len(m[n]) > 0 {
			nodes = append(nodes, n)
		}
	}
	return nodes
}

// runBusy is the busy row: nested Out and In calls inside an open iteration, on
// nodes with arcs, of which a source that ignores the rule yields some.
func runBusy[W comparable](t *testing.T, env *testfw.Env, f *Fixture[W]) {
	ctx := t.Context()
	r := env.Rand()
	for _, outerOut := range []bool{true, false} {
		n := busiest(f, outerOut)
		want := f.In[n]
		outer := f.Source.In(ctx, n)
		if outerOut {
			want, outer = f.Out[n], f.Source.Out(ctx, n)
		}
		if len(want) == 0 {
			t.Fatalf("sourceconf: the fixture has no node with %s-arcs; the busy row needs one", opName(outerOut))
		}
		at := r.IntN(len(want))
		var got []search.Arc[W]
		for arc := range outer {
			if len(got) == at {
				innerOut := r.IntN(2) == 0
				other := testfw.Pick(r, withArcs(f, innerOut))
				inner := f.Source.In(ctx, other)
				if innerOut {
					inner = f.Source.Out(ctx, other)
				}
				for a := range inner {
					t.Errorf("sourceconf: %s(%d) started inside an open %s(%d) yielded %+v; a busy source must yield nothing", opName(innerOut), other, opName(outerOut), n, a)
				}
			}
			got = append(got, arc)
		}
		if !slices.Equal(got, want) {
			t.Errorf("sourceconf: the open %s(%d) changed after a refused nested call: got %v, want %v", opName(outerOut), n, got, want)
		}
		if err := f.Source.Err(); !errors.Is(err, search.ErrSourceBusy) {
			t.Errorf("sourceconf: Err after a nested call inside %s(%d) = %v, want search.ErrSourceBusy", opName(outerOut), n, err)
		}
	}
}

// runKept is the kept row (rmp #4103).
func runKept[W comparable](t *testing.T, env *testfw.Env, f *Fixture[W]) {
	ctx := t.Context()
	r := env.Rand()
	type kept struct {
		op   string
		node graph.NodeID
		seq  iter.Seq[search.Arc[W]]
		want []search.Arc[W]
	}
	take := func(out bool, n graph.NodeID) kept {
		if out {
			return kept{"Out", n, f.Source.Out(ctx, n), f.Out[n]}
		}
		return kept{"In", n, f.Source.In(ctx, n), f.In[n]}
	}
	check := func(when string, k kept) {
		t.Helper()
		got := slices.Collect(k.seq)
		if err := f.Source.Err(); err != nil || !slices.Equal(got, k.want) {
			t.Errorf("sourceconf: a kept %s(%d), %s, yields %v, Err %v; want the arcs of its node, %v", k.op, k.node, when, got, err, k.want)
		}
	}
	all := make([]kept, 0, 12)
	for range 6 {
		out := r.IntN(2) == 0
		all = append(all, take(out, testfw.Pick(r, withArcs(f, out))), take(!out, testfw.Pick(r, f.Nodes)))
	}
	for _, i := range r.Perm(len(all)) {
		check("after calls for other nodes", all[i])
	}
	for _, i := range r.Perm(len(all)) {
		check("ranged over again", all[i])
	}
	// The busiest node has an arc, so the loop runs.
	for range f.Source.Out(ctx, busiest(f, true)) {
		for a := range all[0].seq {
			t.Errorf("sourceconf: a kept %s(%d) ranged over inside an open iteration yields %+v; a busy source must yield nothing", all[0].op, all[0].node, a)
		}
		if err := f.Source.Err(); !errors.Is(err, search.ErrSourceBusy) {
			t.Errorf("sourceconf: Err after that = %v, want search.ErrSourceBusy", err)
		}
		break
	}
	check("after it was refused", all[0])
}

// runBreakReset is the break-reset row.
func runBreakReset[W comparable](t *testing.T, env *testfw.Env, f *Fixture[W]) {
	ctx := t.Context()
	r := env.Rand()
	for range 4 {
		out := r.IntN(2) == 0
		n := testfw.Pick(r, f.Nodes)
		want := f.In[n]
		seq := func() func(func(search.Arc[W]) bool) { return f.Source.In(ctx, n) }
		if out {
			want = f.Out[n]
			seq = func() func(func(search.Arc[W]) bool) { return f.Source.Out(ctx, n) }
		}
		stop := 0
		if len(want) > 0 {
			stop = r.IntN(len(want))
		}
		i := 0
		for range seq() {
			if i == stop {
				break
			}
			i++
		}
		// A nested refused call leaves ErrSourceBusy for the reset check.
		for range seq() {
			for range f.Source.Out(ctx, n) { // refused: yields nothing
			}
			break
		}
		if len(want) > 0 && !errors.Is(f.Source.Err(), search.ErrSourceBusy) {
			t.Fatalf("sourceconf: setup: Err = %v, want search.ErrSourceBusy", f.Source.Err())
		}
		var got []search.Arc[W]
		for a := range seq() {
			got = append(got, a)
		}
		if !slices.Equal(got, want) {
			t.Errorf("sourceconf: %s(%d) after an iteration broken at arc %d = %v, want %v", opName(out), n, stop, got, want)
		}
		if err := f.Source.Err(); err != nil {
			t.Errorf("sourceconf: Err after a new %s(%d) = %v, want nil (a new iteration resets Err)", opName(out), n, err)
		}
	}
}
