package graphconf

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// GraphV2Factory returns a fresh, empty graph for one contract test. It is
// called on the subtest's goroutine with the subtest's t and Env, and must
// release what it allocates through t.Cleanup or env.CloseAfter; the suite
// closes every view it opens before the test's cleanups run.
type GraphV2Factory func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64]

// v2Ops is the base number of random operations of RunGraphV2's
// random-operations test (scaled by testfw.AtLeast).
const v2Ops = 120

// RunGraphV2 runs the graph.GraphV2 conformance suite against the graphs
// factory returns, one subtest per contract test:
//
//   - random-ops, empty-and-unknown, scenarios/<name>: as in RunGraph, with
//     Order, Size and HasEdge read through the point reads and Neighbours
//     through views, each full check also comparing one pinned view;
//   - view-pinned: a view opened after a random prefix keeps answering as of
//     its instant while further writes (new nodes, parallel edges, removals)
//     commit, a view opened afterwards sees them, and each view is closed
//     exactly once;
//   - cancelled-context: Order and Size return the context's error, matched
//     with errors.Is, for a cancelled and for an expired context.
//
// RunGraphV2 must be called on the test goroutine.
func RunGraphV2(t *testing.T, factory GraphV2Factory) {
	t.Helper()
	t.Run("random-ops", func(t *testing.T) {
		env := testfw.Begin(t)
		g := factory(t, env)
		d := newDriver(env, g, v2Reader{g})
		d.run(t, testfw.AtLeast(env.Rand(), v2Ops), v2Full(t, g))
	})
	t.Run("empty-and-unknown", func(t *testing.T) {
		env := testfw.Begin(t)
		g := factory(t, env)
		d := newDriver(env, g, v2Reader{g})
		d.fullCheck(t, v2Full(t, g))
		for _, o := range []op{
			{kind: opRemoveEdge, src: d.unknown[0], dst: d.unknown[1]},
			{kind: opRemoveEdge, src: d.unknown[2], dst: d.unknown[2]},
			{kind: opAddNode, src: d.keys[0]},
			{kind: opRemoveEdge, src: d.keys[0], dst: d.unknown[0]},
		} {
			if err := d.apply(o); err != nil {
				t.Fatal(err)
			}
		}
		d.fullCheck(t, v2Full(t, g))
	})
	t.Run("scenarios", func(t *testing.T) {
		testfw.Begin(t)
		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				env := testfw.Begin(t)
				g := factory(t, env)
				d := newDriver(env, g, v2Reader{g})
				d.runScenario(t, sc, v2Full(t, g))
			})
		}
	})
	t.Run("view-pinned", func(t *testing.T) {
		env := testfw.Begin(t)
		g := factory(t, env)
		pinnedAcrossWrites(t, env, g)
	})
	t.Run("cancelled-context", func(t *testing.T) {
		env := testfw.Begin(t)
		g := factory(t, env)
		d := newDriver(env, g, v2Reader{g})
		for range testfw.IntBetween(env.Rand(), 1, 8) {
			if err := d.apply(d.next()); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range deadContexts(t) {
			if _, err := g.Order(c.ctx); !errors.Is(err, c.want) {
				t.Errorf("Order with a %s context: error %v, want %v", c.name, err, c.want)
			}
			if _, err := g.Size(c.ctx); !errors.Is(err, c.want) {
				t.Errorf("Size with a %s context: error %v, want %v", c.name, err, c.want)
			}
		}
	})
}

// deadContext is a context that is already done and the error it reports.
type deadContext struct {
	name string
	ctx  context.Context //nolint:containedctx // a table row of an already-done context, never stored beyond the test
	want error
}

// deadContexts returns a cancelled and an expired context.
func deadContexts(t *testing.T) []deadContext {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancel2 := context.WithDeadline(t.Context(), time.Unix(0, 0))
	t.Cleanup(cancel2)
	return []deadContext{
		{"cancelled", cancelled, context.Canceled},
		{"expired", expired, context.DeadlineExceeded},
	}
}

// ownedView is a view the suite opened: Close forwards to the implementation
// exactly once, and a cleanup closes the view if a failure stopped the test
// first. It is used by one goroutine at a time, except reads in RunView's
// concurrent-readers test, which do not touch closed.
type ownedView struct {
	graph.View[int64, float64]
	closed bool
}

// Close closes the underlying view on the first call only.
func (v *ownedView) Close() {
	if !v.closed {
		v.closed = true
		v.View.Close()
	}
}

// openView opens a view of g with ctx and registers its Close with t.Cleanup.
func openView(t *testing.T, g graph.GraphV2[int64, float64]) *ownedView {
	t.Helper()
	v, err := g.View(t.Context())
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if v == nil {
		t.Fatal("View returned a nil view and a nil error")
	}
	ov := &ownedView{View: v}
	t.Cleanup(ov.Close)
	return ov
}

// v2Full returns the full-check reader factory of a GraphV2: point reads for
// counts and HasEdge, per-call views for neighbours, then the same checks on
// one pinned view (run by fullCheck through the combined reader).
func v2Full(t *testing.T, g graph.GraphV2[int64, float64]) func() (reader, func()) {
	return func() (reader, func()) {
		v := openView(t, g)
		return bothReader{v2Reader{g}, viewReader{v}}, v.Close
	}
}

// bothReader answers every read from a and from b and fails when they
// disagree, so one full check covers the point reads and a pinned view.
type bothReader struct {
	a v2Reader
	b viewReader
}

func (r bothReader) order() (uint64, error) {
	return agree("Order", r.a.order, r.b.order)
}

func (r bothReader) size() (uint64, error) {
	return agree("Size", r.a.size, r.b.size)
}

func (r bothReader) hasEdge(s, d int64) (bool, error) {
	x, err := r.a.hasEdge(s, d)
	if err != nil {
		return false, err
	}
	y, err := r.b.hasEdge(s, d)
	if err != nil {
		return false, &readerErr{"View.HasEdge", err}
	}
	if x != y {
		return false, &disagreeErr{"HasEdge", x, y}
	}
	return x, nil
}

func (r bothReader) neighbours(n int64) ([]arc, error) {
	// Point-read neighbours go through a fresh view, which answers at the
	// same instant as the pinned one while no write runs.
	x, err := r.a.neighbours(n)
	if err != nil {
		return nil, err
	}
	y, err := r.b.neighbours(n)
	if err != nil {
		return nil, &readerErr{"pinned view", err}
	}
	if diff := diffArcs(x, y); diff != "" {
		return nil, &disagreeErr{"Neighbours", arcsString(x), arcsString(y)}
	}
	return x, nil
}

// agree reads a value through the point read and the view and requires
// them to be equal.
func agree(what string, a, b func() (uint64, error)) (uint64, error) {
	x, err := a()
	if err != nil {
		return 0, err
	}
	y, err := b()
	if err != nil {
		return 0, &readerErr{"View." + what, err}
	}
	if x != y {
		return 0, &disagreeErr{what, x, y}
	}
	return x, nil
}

// readerErr is a read error of one of the two readers of a bothReader.
type readerErr struct {
	who string
	err error
}

func (e *readerErr) Error() string { return e.who + ": " + e.err.Error() }
func (e *readerErr) Unwrap() error { return e.err }

// disagreeErr reports that the point read and a view taken at the same
// instant answered differently.
type disagreeErr struct {
	what  string
	point any
	view  any
}

func (e *disagreeErr) Error() string {
	return fmt.Sprintf("point read and a view at the same instant disagree on %s: point %v, view %v", e.what, e.point, e.view)
}
