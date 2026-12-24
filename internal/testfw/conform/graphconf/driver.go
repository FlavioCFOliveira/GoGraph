package graphconf

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// writer is the write half shared by graph.Graph and graph.GraphV2.
type writer interface {
	AddNode(n int64) error
	AddEdge(src, dst int64, w float64) error
	RemoveEdge(src, dst int64) error
}

// reader is the read surface a check compares with the model.
type reader interface {
	order() (uint64, error)
	size() (uint64, error)
	hasEdge(s, d int64) (bool, error)
	// neighbours returns the out-arcs of n, sorted with cmpArc.
	neighbours(n int64) ([]arc, error)
}

// graphReader reads a graph.Graph.
type graphReader struct{ g graph.Graph[int64, float64] }

func (r graphReader) order() (uint64, error)           { return r.g.Order(), nil }
func (r graphReader) size() (uint64, error)            { return r.g.Size(), nil }
func (r graphReader) hasEdge(s, d int64) (bool, error) { return r.g.HasEdge(s, d), nil }
func (r graphReader) neighbours(n int64) ([]arc, error) {
	var as []arc
	for d, w := range r.g.Neighbours(n) {
		as = append(as, arc{d, w})
	}
	slices.SortFunc(as, cmpArc)
	return as, nil
}

// viewReader reads a graph.View.
type viewReader struct {
	v graph.View[int64, float64]
}

func (r viewReader) order() (uint64, error)           { return r.v.Order(context.Background()) }
func (r viewReader) size() (uint64, error)            { return r.v.Size(context.Background()) }
func (r viewReader) hasEdge(s, d int64) (bool, error) { return r.v.HasEdge(context.Background(), s, d) }
func (r viewReader) neighbours(n int64) ([]arc, error) {
	return collectNeighbours(context.Background(), r.v, n)
}

// collectNeighbours ranges over v.Neighbours(ctx, n) and returns the sorted
// arcs, or v.Err when the iteration stopped on an error.
func collectNeighbours(ctx context.Context, v graph.View[int64, float64], n int64) ([]arc, error) {
	var as []arc
	for d, w := range v.Neighbours(ctx, n) {
		as = append(as, arc{d, w})
	}
	if err := v.Err(); err != nil {
		return nil, fmt.Errorf("Neighbours(%d): View.Err: %w", n, err)
	}
	slices.SortFunc(as, cmpArc)
	return as, nil
}

// v2Reader reads a graph.GraphV2 through its point reads; neighbours goes
// through a view opened and closed for the call. Reads use a background
// context: cancellation is checked by the cancelled-context tests.
type v2Reader struct {
	g graph.GraphV2[int64, float64]
}

func (r v2Reader) order() (uint64, error)           { return r.g.Order(context.Background()) }
func (r v2Reader) size() (uint64, error)            { return r.g.Size(context.Background()) }
func (r v2Reader) hasEdge(s, d int64) (bool, error) { return r.g.HasEdge(context.Background(), s, d) }
func (r v2Reader) neighbours(n int64) ([]arc, error) {
	ctx := context.Background()
	v, err := r.g.View(ctx)
	if err != nil {
		return nil, fmt.Errorf("open view: %w", err)
	}
	defer v.Close()
	return collectNeighbours(ctx, v, n)
}

// opKind is the kind of one generated operation.
type opKind uint8

const (
	opAddNode opKind = iota
	opAddEdge
	opRemoveEdge
)

// op is one write a driver applies.
type op struct {
	kind opKind
	src  int64
	dst  int64
	w    float64
}

func (o op) String() string {
	switch o.kind {
	case opAddNode:
		return fmt.Sprintf("AddNode(%d)", o.src)
	case opAddEdge:
		return fmt.Sprintf("AddEdge(%d, %d, %v)", o.src, o.dst, o.w)
	default:
		return fmt.Sprintf("RemoveEdge(%d, %d)", o.src, o.dst)
	}
}

// logTail is the number of recent operations a failure message lists.
const logTail = 12

// driver applies operations to an implementation and to the model, and
// compares them.
type driver struct {
	r       *rand.Rand
	w       writer
	point   reader
	m       *model
	keys    []int64 // the node keys operations draw from
	unknown []int64 // keys never written: always absent
	// boundErr, when non-nil, is the error a refused AddEdge returns; the
	// driver then admits it and records the refusal.
	boundErr error
	refusals int
	n        int // operations applied
	log      []string
}

// newDriver returns a driver with a pool of 3 to 16 distinct biased keys and
// three keys outside it.
func newDriver(env *testfw.Env, w writer, point reader) *driver {
	r := env.Rand()
	k := testfw.IntBetween(r, 3, 16)
	seen := make(map[int64]struct{}, k+3)
	draw := func() int64 {
		for {
			v := randgen.Int64(r, math.MinInt64, math.MaxInt64)
			if _, dup := seen[v]; !dup {
				seen[v] = struct{}{}
				return v
			}
		}
	}
	d := &driver{r: r, w: w, point: point, m: newModel()}
	for range k {
		d.keys = append(d.keys, draw())
	}
	for range 3 {
		d.unknown = append(d.unknown, draw())
	}
	return d
}

// failf formats a failure: the operation count, the message and the most
// recent operations.
func (d *driver) failf(format string, args ...any) error {
	return fmt.Errorf("after %d operations: %s\nlast operations:\n  %s", d.n, fmt.Sprintf(format, args...), strings.Join(d.log, "\n  "))
}

func (d *driver) pick() int64 { return d.keys[d.r.IntN(len(d.keys))] }

// weight draws a biased finite weight.
func (d *driver) weight() float64 { return randgen.Float64(d.r, -1e6, 1e6) }

// next draws one operation: 12 % AddNode, 50 % AddEdge (10 % self-loops,
// 30 % parallel to an existing edge, a third of those with an existing
// weight), 38 % RemoveEdge (mostly of an existing edge, else of an absent
// pair, else with an unknown endpoint).
func (d *driver) next() op {
	r := d.r
	x := r.IntN(100)
	switch {
	case x < 12:
		return op{kind: opAddNode, src: d.pick()}
	case x < 62:
		s := d.pick()
		o := op{kind: opAddEdge, src: s, dst: d.pick(), w: d.weight()}
		switch y := r.IntN(10); {
		case y == 0:
			o.dst = s
		case y < 4 && len(d.m.out[s]) > 0:
			ds := d.m.destinations(s)
			o.dst = ds[r.IntN(len(ds))]
			if r.IntN(3) == 0 {
				ws := d.m.weights(s, o.dst)
				o.w = ws[r.IntN(len(ws))]
			}
		}
		return o
	default:
		srcs := d.m.sources()
		switch y := r.IntN(20); {
		case y < 15 && len(srcs) > 0:
			s := srcs[r.IntN(len(srcs))]
			ds := d.m.destinations(s)
			return op{kind: opRemoveEdge, src: s, dst: ds[r.IntN(len(ds))]}
		case y < 18:
			return op{kind: opRemoveEdge, src: d.pick(), dst: d.pick()}
		default:
			u := d.unknown[r.IntN(len(d.unknown))]
			if r.IntN(2) == 0 {
				return op{kind: opRemoveEdge, src: u, dst: d.pick()}
			}
			return op{kind: opRemoveEdge, src: d.pick(), dst: u}
		}
	}
}

// apply applies o to the implementation and the model and runs the
// per-operation checks: Order and Size, HasEdge of o's pair, and, for a
// RemoveEdge, the source's neighbours.
func (d *driver) apply(o op) error {
	d.n++
	d.log = append(d.log, fmt.Sprintf("#%d %s", d.n, o))
	if len(d.log) > logTail {
		d.log = d.log[len(d.log)-logTail:]
	}
	switch o.kind {
	case opAddNode:
		if err := d.w.AddNode(o.src); err != nil {
			return d.failf("%s: %v", o, err)
		}
		d.m.addNode(o.src)
	case opAddEdge:
		err := d.w.AddEdge(o.src, o.dst, o.w)
		switch {
		case err == nil:
			d.m.addEdge(o.src, o.dst, o.w)
		case d.boundErr != nil && errors.Is(err, d.boundErr):
			d.refusals++
			d.m.refused(o.src, o.dst)
			if err := d.checkSource(o.src, "a refused AddEdge must publish no edge"); err != nil {
				return err
			}
		default:
			return d.failf("%s: %v", o, err)
		}
	case opRemoveEdge:
		if err := d.w.RemoveEdge(o.src, o.dst); err != nil {
			return d.failf("%s: %v", o, err)
		}
		if err := d.resolveRemove(o.src, o.dst); err != nil {
			return err
		}
	}
	if err := d.checkCounts(); err != nil {
		return err
	}
	want := len(d.m.weights(o.src, o.dst)) > 0
	got, err := d.point.hasEdge(o.src, o.dst)
	switch {
	case err != nil:
		return d.failf("HasEdge(%d, %d): %v", o.src, o.dst, err)
	case got != want:
		return d.failf("HasEdge(%d, %d) = %v, want %v", o.src, o.dst, got, want)
	}
	return nil
}

// resolveRemove applies a successful RemoveEdge(s, d) to the model. When the
// s→d edges carry different weights, which one goes is implementation-defined,
// so the choice is read back: the observed s→d weights must be the model's
// minus exactly one.
func (d *driver) resolveRemove(s, dst int64) error {
	ws := d.m.weights(s, dst)
	switch {
	case len(ws) == 0:
		return nil
	case !d.m.distinctWeights(s, dst):
		d.m.removeWeight(s, dst, ws[0])
		return nil
	}
	got, err := d.point.neighbours(s)
	if err != nil {
		return d.failf("Neighbours(%d): %v", s, err)
	}
	want := d.m.neighbours(s)
	// The removed arc is the first arc of want with no counterpart in got.
	i, j := 0, 0
	for i < len(want) && j < len(got) && cmpArc(want[i], got[j]) == 0 {
		i++
		j++
	}
	if i == len(want) || want[i].dst != dst {
		return d.failf("RemoveEdge(%d, %d) removed no %d→%d edge: Neighbours(%d) %s", s, dst, s, dst, s, diffArcs(want, got))
	}
	d.m.removeWeight(s, dst, want[i].w)
	if diff := diffArcs(d.m.neighbours(s), got); diff != "" {
		return d.failf("RemoveEdge(%d, %d) must remove exactly one %d→%d edge: Neighbours(%d) %s", s, dst, s, dst, s, diff)
	}
	return nil
}

// checkCounts compares Order and Size with the model.
func (d *driver) checkCounts() error {
	return checkCounts(d.point, d.m, d.failf)
}

// checkSource compares the neighbours of s with the model.
func (d *driver) checkSource(s int64, why string) error {
	got, err := d.point.neighbours(s)
	if err != nil {
		return d.failf("Neighbours(%d): %v", s, err)
	}
	if diff := diffArcs(d.m.neighbours(s), got); diff != "" {
		return d.failf("%s: Neighbours(%d) %s", why, s, diff)
	}
	return nil
}

// checkCounts compares r's Order and Size with m, reporting through failf.
func checkCounts(r reader, m *model, failf func(string, ...any) error) error {
	n, err := r.order()
	if err != nil {
		return failf("Order: %v", err)
	}
	if lo, hi := m.orderRange(); n < lo || n > hi {
		if lo == hi {
			return failf("Order = %d, want %d", n, lo)
		}
		return failf("Order = %d, want within [%d, %d]", n, lo, hi)
	}
	e, err := r.size()
	if err != nil {
		return failf("Size: %v", err)
	}
	if e != m.size {
		return failf("Size = %d, want %d (parallel edges count separately)", e, m.size)
	}
	return nil
}

// checkState compares every read of r with m: Order, Size, HasEdge of every
// ordered pair over keys and unknown, and Neighbours of every key and unknown
// key.
func checkState(r reader, m *model, keys, unknown []int64, failf func(string, ...any) error) error {
	if err := checkCounts(r, m, failf); err != nil {
		return err
	}
	all := slices.Concat(keys, unknown)
	for _, s := range all {
		for _, t := range all {
			want := len(m.weights(s, t)) > 0
			got, err := r.hasEdge(s, t)
			if err != nil {
				return failf("HasEdge(%d, %d): %v", s, t, err)
			}
			if got != want {
				return failf("HasEdge(%d, %d) = %v, want %v", s, t, got, want)
			}
		}
		got, err := r.neighbours(s)
		if err != nil {
			return failf("Neighbours(%d): %v", s, err)
		}
		if diff := diffArcs(m.neighbours(s), got); diff != "" {
			what := ""
			if slices.Contains(unknown, s) {
				what = " (unknown node: must yield nothing)"
			}
			return failf("Neighbours(%d)%s: %s", s, what, diff)
		}
	}
	return nil
}

// run applies ops random operations, with a full check every 8 to 24
// operations and at the end. full returns the reader of one full check and a
// function releasing it.
func (d *driver) run(t *testing.T, ops int, full func() (reader, func())) {
	t.Helper()
	nextFull := testfw.IntBetween(d.r, 8, 24)
	for i := range ops {
		if err := d.apply(d.next()); err != nil {
			t.Fatal(err)
		}
		if i+1 == nextFull || i+1 == ops {
			d.fullCheck(t, full)
			nextFull += testfw.IntBetween(d.r, 8, 24)
		}
	}
}

// fullCheck runs checkState on the reader full returns.
func (d *driver) fullCheck(t *testing.T, full func() (reader, func())) {
	t.Helper()
	r, release := full()
	defer release()
	if err := checkState(r, d.m, d.keys, d.unknown, d.failf); err != nil {
		t.Fatal(err)
	}
}

// scenario is one table-driven sequence over symbolic keys 0..2 (mapped to
// the driver's keys) and 3 (mapped to an unknown key).
type scenario struct {
	name string
	ops  []op
}

// scenarios are the fixed sequences every Graph and GraphV2 runs: parallel
// edges, self-loops, reciprocal pairs, removals of one of several parallel
// edges, absent removals, and removals naming an unknown node.
var scenarios = []scenario{
	{"three-parallel", []op{{opAddEdge, 0, 1, 1}, {opAddEdge, 0, 1, 2}, {opAddEdge, 0, 1, 2}}},
	{"self-loop-twice", []op{{opAddEdge, 0, 0, 1}, {opAddEdge, 0, 0, 1}, {opAddNode, 0, 0, 0}}},
	{"reciprocal-pair", []op{{opAddEdge, 0, 1, 1}, {opAddEdge, 1, 0, 1}}},
	{"remove-one-of-parallel", []op{{opAddEdge, 0, 1, 5}, {opAddEdge, 0, 1, 5}, {opAddEdge, 0, 1, 7}, {opRemoveEdge, 0, 1, 0}, {opRemoveEdge, 0, 1, 0}}},
	{"remove-self-loop", []op{{opAddEdge, 2, 2, 3}, {opAddEdge, 2, 2, 4}, {opRemoveEdge, 2, 2, 0}}},
	{"remove-all-keeps-endpoints", []op{{opAddEdge, 0, 1, 1}, {opRemoveEdge, 0, 1, 0}, {opRemoveEdge, 0, 1, 0}}},
	{"remove-absent", []op{{opAddNode, 0, 0, 0}, {opRemoveEdge, 0, 1, 0}, {opRemoveEdge, 1, 0, 0}}},
	{"remove-unknown-endpoint", []op{{opAddEdge, 0, 1, 1}, {opRemoveEdge, 3, 0, 0}, {opRemoveEdge, 0, 3, 0}}},
	{"add-node-twice", []op{{opAddNode, 1, 0, 0}, {opAddNode, 1, 0, 0}}},
	{"signed-zero-weights", []op{{opAddEdge, 0, 1, math.Copysign(0, -1)}, {opAddEdge, 0, 1, 0}, {opRemoveEdge, 0, 1, 0}}},
}

// runScenario maps sc's symbolic keys onto d's keys, applies it, then runs a
// full check.
func (d *driver) runScenario(t *testing.T, sc scenario, full func() (reader, func())) {
	t.Helper()
	key := func(k int64) int64 {
		if k == 3 {
			return d.unknown[0]
		}
		return d.keys[k]
	}
	for _, o := range sc.ops {
		o.src, o.dst = key(o.src), key(o.dst)
		if err := d.apply(o); err != nil {
			t.Fatal(err)
		}
	}
	d.fullCheck(t, full)
}
