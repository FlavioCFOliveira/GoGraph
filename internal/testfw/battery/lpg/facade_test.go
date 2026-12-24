package lpg_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// The workload's vocabularies: small, so operations collide on keys,
// labels, properties and pairs.
var (
	duelKeys     = []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9"}
	duelLabels   = []string{"A", "B", "C"}
	duelProps    = []string{"p", "q", "r"}
	duelRelTypes = []string{"R", "S"}
)

// opKind enumerates the facade mutators the workload drives.
type opKind uint8

const (
	opAddNode opKind = iota
	opSetLabel
	opRemoveLabel
	opSetProp
	opDelProp
	opAddEdge
	opSetEdgeProp
	opDelEdgeProp
	opRemoveEdge
	opRemoveNode
	numOpKinds
)

// op is one facade mutation.
type op struct {
	kind     opKind
	src, dst string
	name     string // label, property key or relationship type
	key      string // opAddEdge: the property set at creation, "" for none
	val      lpg.PropertyValue
	w        float64
}

func (o op) String() string {
	return fmt.Sprintf("op%d(%s,%s,%s,%s,%v)", o.kind, o.src, o.dst, o.name, render(o.val), o.w)
}

// modelNode is a node of the model.
type modelNode struct {
	labels map[string]bool
	props  map[string]lpg.PropertyValue
}

// modelEdge is the one relationship of a pair the workload allows.
type modelEdge struct {
	typ   string
	w     float64
	props map[string]lpg.PropertyValue
}

// model is the reference state of the facade workload.
type model struct {
	nodes map[string]*modelNode
	edges map[[2]string]*modelEdge
}

func newModel() *model {
	return &model{nodes: map[string]*modelNode{}, edges: map[[2]string]*modelEdge{}}
}

// clone returns a deep copy of m (values are immutable and shared).
func (m *model) clone() *model {
	c := newModel()
	for k, n := range m.nodes {
		c.nodes[k] = &modelNode{labels: maps.Clone(n.labels), props: maps.Clone(n.props)}
	}
	for k, e := range m.edges {
		c.edges[k] = &modelEdge{typ: e.typ, w: e.w, props: maps.Clone(e.props)}
	}
	return c
}

// node returns the node keyed k, creating it when absent.
func (m *model) node(k string) *modelNode {
	n, ok := m.nodes[k]
	if !ok {
		n = &modelNode{labels: map[string]bool{}, props: map[string]lpg.PropertyValue{}}
		m.nodes[k] = n
	}
	return n
}

// hasRels reports whether a relationship starts or ends at k.
func (m *model) hasRels(k string) bool {
	for p := range m.edges {
		if p[0] == k || p[1] == k {
			return true
		}
	}
	return false
}

// errHasRels is the model's expectation of a refused RemoveNode.
var errHasRels = paged.ErrNodeHasRelationships

// apply applies o to m and returns the error the graph must return: nil or
// paged.ErrNodeHasRelationships.
func (m *model) apply(o *op) error {
	switch o.kind {
	case opAddNode:
		m.node(o.src)
	case opSetLabel:
		m.node(o.src).labels[o.name] = true
	case opRemoveLabel:
		delete(m.nodes[o.src].labels, o.name)
	case opSetProp:
		m.node(o.src).props[o.name] = o.val
	case opDelProp:
		delete(m.nodes[o.src].props, o.name)
	case opAddEdge:
		m.node(o.src)
		m.node(o.dst)
		e := &modelEdge{typ: o.name, w: o.w, props: map[string]lpg.PropertyValue{}}
		if o.key != "" {
			e.props[o.key] = o.val
		}
		m.edges[[2]string{o.src, o.dst}] = e
	case opSetEdgeProp:
		if e, ok := m.edges[[2]string{o.src, o.dst}]; ok {
			e.props[o.name] = o.val
		}
	case opDelEdgeProp:
		delete(m.edges[[2]string{o.src, o.dst}].props, o.name)
	case opRemoveEdge:
		delete(m.edges, [2]string{o.src, o.dst})
	case opRemoveNode:
		if _, ok := m.nodes[o.src]; !ok {
			return nil
		}
		if m.hasRels(o.src) {
			return errHasRels
		}
		delete(m.nodes, o.src)
	}
	return nil
}

// drawOp draws an operation valid for the current state of m: the
// workload creates at most one relationship per pair, and deletes labels and
// properties only of nodes and relationships that exist. A relationship
// created in a batch always carries a property at creation, since
// WriteView creates a typed relationship only with one.
func drawOp(r *rand.Rand, m *model, inBatch bool) op {
	for {
		o := op{
			kind: opKind(r.IntN(int(numOpKinds))),
			src:  testfw.Pick(r, duelKeys),
			dst:  testfw.Pick(r, duelKeys),
		}
		pair := [2]string{o.src, o.dst}
		_, srcExists := m.nodes[o.src]
		_, pairExists := m.edges[pair]
		switch o.kind {
		case opSetLabel, opRemoveLabel:
			o.name = testfw.Pick(r, duelLabels)
		case opSetProp, opDelProp, opSetEdgeProp, opDelEdgeProp:
			o.name = testfw.Pick(r, duelProps)
			o.val = randgen.PropertyValue(r, nil, 64)
		case opAddEdge:
			o.name = testfw.Pick(r, duelRelTypes)
			o.w = randgen.Float64(r, -1e6, 1e6)
			if inBatch || r.IntN(2) == 0 {
				o.key = testfw.Pick(r, duelProps)
				o.val = randgen.PropertyValue(r, nil, 64)
			}
		}
		switch {
		case (o.kind == opRemoveLabel || o.kind == opDelProp) && !srcExists,
			o.kind == opAddEdge && pairExists,
			o.kind == opDelEdgeProp && !pairExists:
			continue
		}
		return o
	}
}

// applyDirect runs o as one implicit transaction through g's direct mutators.
func applyDirect(g *lpg.Graph[string, float64], o *op) error {
	switch o.kind {
	case opAddNode:
		return g.AddNode(o.src)
	case opSetLabel:
		return g.SetNodeLabel(o.src, o.name)
	case opRemoveLabel:
		return g.RemoveNodeLabel(o.src, o.name)
	case opSetProp:
		return g.SetNodeProperty(o.src, o.name, o.val)
	case opDelProp:
		return g.DelNodeProperty(o.src, o.name)
	case opAddEdge:
		if o.key != "" {
			return g.AddEdgeLabeledWithProperty(o.src, o.dst, o.w, o.name, o.key, o.val)
		}
		return g.AddEdgeLabeled(o.src, o.dst, o.w, o.name)
	case opSetEdgeProp:
		return g.SetEdgeProperty(o.src, o.dst, o.name, o.val)
	case opDelEdgeProp:
		return g.DelEdgeProperty(o.src, o.dst, o.name)
	case opRemoveEdge:
		return g.RemoveEdge(o.src, o.dst)
	case opRemoveNode:
		return g.RemoveNode(o.src)
	}
	return fmt.Errorf("unknown op %d", o.kind)
}

// applyWriter runs o inside the transaction of wv.
func applyWriter(wv lpg.WriteView[string, float64], o *op) error {
	switch o.kind {
	case opAddNode:
		return wv.AddNode(o.src)
	case opSetLabel:
		return wv.SetNodeLabel(o.src, o.name)
	case opRemoveLabel:
		return wv.RemoveNodeLabel(o.src, o.name)
	case opSetProp:
		return wv.SetNodeProperty(o.src, o.name, o.val)
	case opDelProp:
		return wv.DelNodeProperty(o.src, o.name)
	case opAddEdge:
		return wv.AddEdgeLabeledWithProperty(o.src, o.dst, o.w, o.name, o.key, o.val)
	case opSetEdgeProp:
		return wv.SetEdgeProperty(o.src, o.dst, o.name, o.val)
	case opDelEdgeProp:
		return wv.DelEdgeProperty(o.src, o.dst, o.name)
	case opRemoveEdge:
		wv.RemoveEdge(o.src, o.dst)
		return nil
	case opRemoveNode:
		_, err := wv.RemoveNode(o.src)
		return err
	}
	return fmt.Errorf("unknown op %d", o.kind)
}

// errRollback is the error a batch returns to roll itself back.
var errRollback = errors.New("battery: roll the batch back")

// batch is a run of operations in one ApplyVersioned transaction; rollback
// makes the closure return errRollback after the last one.
type batch struct {
	ops      []op
	rollback bool
}

// expect applies b to a clone of m and returns the model after b and the
// error class ApplyVersioned must return: the first refusal, errRollback, or
// nil. A refused or rolled-back batch leaves m.
func (b batch) expect(m *model) (*model, error) {
	c := m.clone()
	for _, o := range b.ops {
		if err := c.apply(&o); err != nil {
			return m, err
		}
	}
	if b.rollback {
		return m, errRollback
	}
	return c, nil
}

// run applies b to g as one ApplyVersioned transaction.
func (b batch) run(g *lpg.Graph[string, float64]) error {
	return g.ApplyVersioned(func(tx lpg.WriteTx) error {
		wv := g.Writer(tx)
		for _, o := range b.ops {
			if err := applyWriter(wv, &o); err != nil {
				return err
			}
		}
		if b.rollback {
			return errRollback
		}
		return nil
	})
}

// drawBatch draws 2..6 operations valid in sequence from m.
func drawBatch(r *rand.Rand, m *model) batch {
	c := m.clone()
	b := batch{rollback: r.IntN(5) == 0}
	for range testfw.IntBetween(r, 2, 6) {
		o := drawOp(r, c, true)
		b.ops = append(b.ops, o)
		if c.apply(&o) != nil {
			break // the batch stops at its refusal
		}
	}
	return b
}

// sameClass reports whether err matches the expected error class want (nil,
// errRollback or paged.ErrNodeHasRelationships).
func sameClass(err, want error) bool {
	if want == nil {
		return err == nil
	}
	return errors.Is(err, want)
}

// requireModel fails t when g's newest state differs from m: the node set,
// each node's labels and properties, each node's out-relationships (target and
// weight), each relationship's type and properties, and the size.
func requireModel(ctx context.Context, t *testing.T, name string, g *lpg.Graph[string, float64], m *model) {
	t.Helper()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatalf("%s: View: %v", name, err)
	}
	defer v.Close()
	var keys []string
	for _, k := range v.Nodes(ctx) {
		keys = append(keys, k)
	}
	if err := v.Err(); err != nil {
		t.Fatalf("%s: Nodes: %v", name, err)
	}
	slices.Sort(keys)
	want := slices.Sorted(maps.Keys(m.nodes))
	if !slices.Equal(keys, want) {
		t.Fatalf("%s: nodes %v, model %v", name, keys, want)
	}
	for _, k := range want {
		n := m.nodes[k]
		labels, err := g.NodeLabelsCtx(ctx, k)
		if err != nil {
			t.Fatalf("%s: labels of %s: %v", name, k, err)
		}
		slices.Sort(labels)
		if wl := slices.Sorted(maps.Keys(n.labels)); !slices.Equal(labels, wl) {
			t.Fatalf("%s: labels of %s %v, model %v", name, k, labels, wl)
		}
		props, err := g.NodePropertiesCtx(ctx, k)
		if err != nil {
			t.Fatalf("%s: properties of %s: %v", name, k, err)
		}
		if !sameProps(props, n.props) {
			t.Fatalf("%s: properties of %s {%s}, model {%s}", name, k, renderProps(props), renderProps(n.props))
		}
		var out []string
		for dst, w := range v.Neighbours(ctx, k) {
			out = append(out, fmt.Sprintf("%s/%s", dst, render(lpg.Float64Value(w))))
		}
		if err := v.Err(); err != nil {
			t.Fatalf("%s: neighbours of %s: %v", name, k, err)
		}
		var wantOut []string
		for p, e := range m.edges {
			if p[0] == k {
				wantOut = append(wantOut, fmt.Sprintf("%s/%s", p[1], render(lpg.Float64Value(e.w))))
			}
		}
		slices.Sort(out)
		slices.Sort(wantOut)
		if !slices.Equal(out, wantOut) {
			t.Fatalf("%s: out-relationships of %s %v, model %v", name, k, out, wantOut)
		}
	}
	size, err := v.Size(ctx)
	if err != nil || size != uint64(len(m.edges)) {
		t.Fatalf("%s: size %d (%v), model %d", name, size, err, len(m.edges))
	}
	for p, e := range m.edges {
		if typs := g.EdgeLabels(p[0], p[1]); !slices.Equal(typs, []string{e.typ}) {
			t.Fatalf("%s: type of %s->%s %v, model %s", name, p[0], p[1], typs, e.typ)
		}
		props, err := g.EdgePropertiesCtx(ctx, p[0], p[1])
		if err != nil {
			t.Fatalf("%s: properties of %s->%s: %v", name, p[0], p[1], err)
		}
		if !sameProps(props, e.props) {
			t.Fatalf("%s: properties of %s->%s {%s}, model {%s}", name, p[0], p[1], renderProps(props), renderProps(e.props))
		}
	}
}

// TestFacadeDuel replays one random workload of direct mutations and
// ApplyVersioned batches (some refused, some rolled back) on an lpg.New graph,
// on the lpg.Graph of a storetest store and on the model: each operation
// returns the same error class on both graphs as the model predicts, and both
// graphs equal the model every 20 steps and at the end.
func TestFacadeDuel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := ctxFor(t)
	mem := newMemGraph(t)
	s := storetest.Open[string, float64](t, env)
	defer func() {
		if err := s.Close(ctx); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	dur := s.Opened().Graph()
	m := newModel()
	steps := testfw.AtLeast(r, 120)
	for i := range steps {
		if r.IntN(4) == 0 {
			b := drawBatch(r, m)
			next, want := b.expect(m)
			for name, g := range map[string]*lpg.Graph[string, float64]{"in-memory": mem, "store": dur} {
				if err := b.run(g); !sameClass(err, want) {
					t.Fatalf("step %d: %s batch %v (rollback %v): %v, want %v", i, name, b.ops, b.rollback, err, want)
				}
			}
			m = next
		} else {
			o := drawOp(r, m, false)
			want := m.apply(&o)
			for name, g := range map[string]*lpg.Graph[string, float64]{"in-memory": mem, "store": dur} {
				if err := applyDirect(g, &o); !sameClass(err, want) {
					t.Fatalf("step %d: %s %v: %v, want %v", i, name, o, err, want)
				}
			}
		}
		if i%20 == 19 || i == steps-1 {
			requireModel(ctx, t, fmt.Sprintf("step %d in-memory", i), mem, m)
			requireModel(ctx, t, fmt.Sprintf("step %d store", i), dur, m)
		}
	}
}

// dumpAsOf renders everything the AsOf readers of g return at snap over the
// workload's key universe: each key's labels and properties, and each pair's
// relationship types and properties.
func dumpAsOf(g *lpg.Graph[string, float64], snap *lpg.Snapshot) string {
	var b strings.Builder
	for _, k := range duelKeys {
		labels := g.NodeLabelsAsOf(k, snap)
		slices.Sort(labels)
		fmt.Fprintf(&b, "%s%v{%s}\n", k, labels, renderProps(g.NodePropertiesAsOf(k, snap)))
		for _, d := range duelKeys {
			if typs := g.EdgeLabelsAsOf(k, d, snap); typs != nil {
				fmt.Fprintf(&b, "  ->%s%v{%s}\n", d, typs, renderProps(g.EdgePropertiesAsOf(k, d, snap)))
			}
		}
	}
	return b.String()
}

// TestSnapshotStableUnderCommits: a snapshot taken after a random prefix of the
// workload reads the same through every AsOf reader while another goroutine
// commits a random stream of ApplyVersioned batches; after that goroutine
// ends the snapshot still reads the same, and the newest state equals the
// goroutine's model.
func TestSnapshotStableUnderCommits(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := ctxFor(t)
	s := storetest.Open[string, float64](t, env)
	defer func() {
		if err := s.Close(ctx); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	g := s.Opened().Graph()
	m := newModel()
	for range testfw.AtLeast(r, 40) {
		o := drawOp(r, m, false)
		want := m.apply(&o)
		if err := applyDirect(g, &o); !sameClass(err, want) {
			t.Fatalf("prefix %v: %v, want %v", o, err, want)
		}
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	base := dumpAsOf(g, snap)

	wr := env.Fork()
	commits := testfw.AtLeast(r, 30)
	var (
		wg     sync.WaitGroup
		werr   error
		wmodel = m.clone()
		done   = make(chan struct{})
	)
	wg.Go(func() {
		defer close(done)
		for i := range commits {
			b := drawBatch(wr, wmodel)
			next, want := b.expect(wmodel)
			if err := b.run(g); !sameClass(err, want) {
				werr = fmt.Errorf("commit %d %v: %w, want class %s", i, b.ops, err, fmt.Sprint(want))
				return
			}
			wmodel = next
		}
	})
	reads := 0
	for running := true; running; reads++ {
		select {
		case <-done:
			running = false
		default:
		}
		if got := dumpAsOf(g, snap); got != base {
			wg.Wait()
			t.Fatalf("read %d of the snapshot changed while commits ran:\nbefore:\n%s\nnow:\n%s", reads, base, got)
		}
	}
	wg.Wait()
	if werr != nil {
		t.Fatal(werr)
	}
	if got := dumpAsOf(g, snap); got != base {
		t.Fatalf("the snapshot changed after the commits:\nbefore:\n%s\nnow:\n%s", base, got)
	}
	requireModel(ctx, t, "after the commits", g, wmodel)
	t.Logf("%d snapshot reads during %d commits", reads, commits)
}
