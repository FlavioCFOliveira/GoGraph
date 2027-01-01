package graphconf

import (
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// GraphFactory returns a fresh, empty graph for one contract test. It is
// called on the subtest's goroutine with the subtest's t and Env, and must
// release what it allocates through t.Cleanup or env.CloseAfter.
type GraphFactory func(t *testing.T, env *testfw.Env) graph.Graph[int64, float64]

// GraphCaps declares the optional behaviour of a graph.Graph implementation
// that RunGraph exercises. The zero value declares none.
type GraphCaps struct {
	// Bounded, when non-nil, returns a fresh, empty graph whose bounded
	// resource a few hundred AddEdge calls over distinct sources exhaust
	// (for example adjlist.Config.MaxShardCapacity = 1).
	Bounded GraphFactory
	// BoundErr is the error, matched with errors.Is, that Bounded's graph
	// returns from AddEdge when the resource is exhausted. Required when
	// Bounded is set.
	BoundErr error
}

// graphOps is the base number of random operations of RunGraph's
// random-operations test (scaled by testfw.AtLeast).
const graphOps = 200

// boundedOps is the number of operations of the bounded-resource test.
const boundedOps = 400

// RunGraph runs the graph.Graph conformance suite against the graphs factory
// returns, one subtest per contract test:
//
//   - random-ops: a random sequence of AddNode, AddEdge and RemoveEdge with
//     parallel edges and self-loops; Order and Size after every operation,
//     every HasEdge and Neighbours (as multisets, weights bit-exact, unknown
//     nodes yielding nothing) every 8 to 24 operations;
//   - empty-and-unknown: an empty graph reads empty, and a RemoveEdge naming
//     unknown nodes creates none;
//   - scenarios/<name>: fixed sequences (parallel edges, self-loops,
//     reciprocal pairs, removal of one of several parallel edges);
//   - bounded-resource, when caps.Bounded is set: an AddEdge refused with
//     caps.BoundErr publishes no edge and leaves Size unchanged, and at least
//     one refusal occurs.
//
// RunGraph must be called on the test goroutine.
func RunGraph(t *testing.T, factory GraphFactory, caps GraphCaps) {
	t.Helper()
	t.Run("random-ops", func(t *testing.T) {
		env := testfw.Begin(t)
		g := factory(t, env)
		d := newDriver(env, g, graphReader{g})
		d.run(t, testfw.AtLeast(env.Rand(), graphOps), graphFull(g))
	})
	t.Run("empty-and-unknown", func(t *testing.T) {
		env := testfw.Begin(t)
		g := factory(t, env)
		d := newDriver(env, g, graphReader{g})
		d.fullCheck(t, graphFull(g))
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
		d.fullCheck(t, graphFull(g))
	})
	t.Run("scenarios", func(t *testing.T) {
		testfw.Begin(t)
		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				env := testfw.Begin(t)
				g := factory(t, env)
				d := newDriver(env, g, graphReader{g})
				d.runScenario(t, sc, graphFull(g))
			})
		}
	})
	if caps.Bounded == nil {
		return
	}
	t.Run("bounded-resource", func(t *testing.T) {
		env := testfw.Begin(t)
		if caps.BoundErr == nil {
			t.Fatal("graphconf: GraphCaps.Bounded is set but BoundErr is nil")
		}
		g := caps.Bounded(t, env)
		d := newDriver(env, g, graphReader{g})
		d.boundErr = caps.BoundErr
		r := env.Rand()
		// Fresh sources exhaust per-source resources; the driver's mixed
		// operations on the key pool keep removals and parallel edges in play.
		for i := range boundedOps {
			o := d.next()
			if o.kind == opAddEdge && r.IntN(2) == 0 {
				o.src = d.freshKey()
			}
			if err := d.apply(o); err != nil {
				t.Fatal(err)
			}
			if (i+1)%50 == 0 {
				d.fullCheck(t, graphFull(g))
			}
		}
		d.fullCheck(t, graphFull(g))
		if d.refusals == 0 {
			t.Fatalf("graphconf: %d operations never exhausted the bounded resource (no AddEdge returned %v); GraphCaps.Bounded must build a graph a short sequence exhausts", boundedOps, caps.BoundErr)
		}
		env.AddNote("refusals=" + strconv.Itoa(d.refusals))
	})
}

// graphFull returns the full-check reader factory of a graph.Graph.
func graphFull(g graph.Graph[int64, float64]) func() (reader, func()) {
	return func() (reader, func()) { return graphReader{g}, func() {} }
}

// freshKey returns a key outside the pool, the unknown keys and every key
// drawn before.
func (d *driver) freshKey() int64 {
	for {
		k := d.r.Int64()
		if _, ok := d.m.nodes[k]; ok {
			continue
		}
		if _, ok := d.m.maybe[k]; ok {
			continue
		}
		known := false
		for _, u := range d.unknown {
			known = known || u == k
		}
		for _, u := range d.keys {
			known = known || u == k
		}
		if !known {
			return k
		}
	}
}
