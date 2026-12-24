package indexconf

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// The interned ids and names of the model's schema. The bound pair of every
// node index is (LabelA, PropX); every relationship index is bound to
// (TypeR, PropX). The other ids produce changes an index must ignore.
const (
	labelA uint32 = 1
	labelB uint32 = 2
	labelC uint32 = 3
	propX  uint32 = 1
	propY  uint32 = 2
	typeR  uint32 = 1
	typeS  uint32 = 2

	nameA = "A"
	nameX = "x"
	nameR = "R"
	nameS = "S"
)

// allLabels returns the label ids of the model.
func allLabels() []uint32 { return []uint32{labelA, labelB, labelC} }

// node is one live node of the model: a label bit set (bit l for label id l)
// and its property values.
type node struct {
	props  map[uint32]value.PropertyValue
	labels uint8
}

func (n *node) has(l uint32) bool { return n.labels&(1<<l) != 0 }

// inst is one relationship instance stored from a pair's start to its end.
type inst struct {
	val    value.PropertyValue
	types  []string
	handle uint64
	hasVal bool
}

// pair is a stored (start, end) orientation.
type pair struct{ start, end graph.NodeID }

// state is the model: the live nodes and the relationship instances per
// stored pair. It is owned by one goroutine.
type state struct {
	nodes map[graph.NodeID]*node
	edges map[pair][]inst
}

func newState() *state {
	return &state{nodes: map[graph.NodeID]*node{}, edges: map[pair][]inst{}}
}

// clone returns a deep copy of s.
func (s *state) clone() *state {
	c := newState()
	for id, n := range s.nodes {
		c.nodes[id] = &node{labels: n.labels, props: maps.Clone(n.props)}
	}
	for p, ins := range s.edges {
		cp := make([]inst, len(ins))
		for i, in := range ins {
			cp[i] = in
			cp[i].types = slices.Clone(in.types)
		}
		c.edges[p] = cp
	}
	return c
}

// opKind is the kind of one model operation.
type opKind uint8

const (
	opCreateNode opKind = iota + 1
	opDeleteNode
	opSetProp
	opDelProp
	opAddLabel
	opRemoveLabel
	opCreateEdge
	opSetEdgeProp
	opDelEdgeProp
	opRemoveEdge
)

// op is one model operation. A transaction is a slice of ops applied in order.
type op struct {
	val      value.PropertyValue
	props    map[uint32]value.PropertyValue
	types    []string
	id       graph.NodeID
	dst      graph.NodeID
	handle   uint64
	prop     uint32
	label    uint32
	labels   uint8
	kind     opKind
	hasVal   bool
	propsFst bool
}

func (o op) String() string {
	switch o.kind {
	case opCreateNode:
		return fmt.Sprintf("CreateNode(%d, labels=%03b, props=%v)", o.id, o.labels>>1, fmtProps(o.props))
	case opDeleteNode:
		return fmt.Sprintf("DeleteNode(%d)", o.id)
	case opSetProp:
		return fmt.Sprintf("SetProp(%d, p%d, %s)", o.id, o.prop, fmtVal(o.val))
	case opDelProp:
		return fmt.Sprintf("DelProp(%d, p%d)", o.id, o.prop)
	case opAddLabel:
		return fmt.Sprintf("AddLabel(%d, l%d)", o.id, o.label)
	case opRemoveLabel:
		return fmt.Sprintf("RemoveLabel(%d, l%d)", o.id, o.label)
	case opCreateEdge:
		return fmt.Sprintf("CreateEdge(%d->%d, h%d, %v, %s)", o.id, o.dst, o.handle, o.types, fmtOptVal(o.val, o.hasVal))
	case opSetEdgeProp:
		return fmt.Sprintf("SetEdgeProp(%d->%d, h%d, %s)", o.id, o.dst, o.handle, fmtVal(o.val))
	case opDelEdgeProp:
		return fmt.Sprintf("DelEdgeProp(%d->%d, h%d)", o.id, o.dst, o.handle)
	default:
		return fmt.Sprintf("RemoveEdge(%d->%d, h%d)", o.id, o.dst, o.handle)
	}
}

func fmtProps(m map[uint32]value.PropertyValue) string {
	keys := slices.Sorted(maps.Keys(m))
	s := "{"
	for i, k := range keys {
		if i > 0 {
			s += " "
		}
		s += fmt.Sprintf("p%d:%s", k, fmtVal(m[k]))
	}
	return s + "}"
}

func fmtOptVal(v value.PropertyValue, ok bool) string {
	if !ok {
		return "novalue"
	}
	return fmtVal(v)
}

// fmtVal renders a property value compactly for failure messages.
func fmtVal(v value.PropertyValue) string {
	switch v.Kind() {
	case value.PropString:
		s, _ := v.String()
		if len(s) > 24 {
			return fmt.Sprintf("%q…(%dB)", s[:24], len(s))
		}
		return fmt.Sprintf("%q", s)
	case value.PropInt64:
		i, _ := v.Int64()
		return fmt.Sprintf("int(%d)", i)
	case value.PropFloat64:
		f, _ := v.Float64()
		return fmt.Sprintf("float(%v)", f)
	default:
		return fmt.Sprintf("kind%d", v.Kind())
	}
}

// apply applies tx to s and returns the index changes it produces, in
// mutation order, each OldValue being the value before that very operation.
// Absent payloads are untyped nil.
func (s *state) apply(tx []op) []index.Change {
	var cs []index.Change
	for _, o := range tx {
		switch o.kind {
		case opCreateNode:
			n := &node{labels: o.labels, props: maps.Clone(o.props)}
			s.nodes[o.id] = n
			labels := func() {
				for _, l := range allLabels() {
					if n.has(l) {
						cs = append(cs, index.Change{Op: index.OpAddNodeLabel, Node: o.id, Label: l})
					}
				}
			}
			props := func() {
				for _, p := range slices.Sorted(maps.Keys(n.props)) {
					cs = append(cs, index.Change{Op: index.OpSetNodeProperty, Node: o.id, Property: p, NewValue: n.props[p]})
				}
			}
			if o.propsFst {
				props()
				labels()
			} else {
				labels()
				props()
			}
		case opDeleteNode:
			n := s.nodes[o.id]
			delete(s.nodes, o.id)
			for _, l := range allLabels() {
				if n.has(l) {
					cs = append(cs, index.Change{Op: index.OpRemoveNodeLabel, Node: o.id, Label: l})
				}
			}
			for _, p := range slices.Sorted(maps.Keys(n.props)) {
				cs = append(cs, index.Change{Op: index.OpDelNodeProperty, Node: o.id, Property: p, OldValue: n.props[p]})
			}
		case opSetProp:
			n := s.nodes[o.id]
			var old any
			if v, ok := n.props[o.prop]; ok {
				old = v
			}
			n.props[o.prop] = o.val
			cs = append(cs, index.Change{Op: index.OpSetNodeProperty, Node: o.id, Property: o.prop, OldValue: old, NewValue: o.val})
		case opDelProp:
			n := s.nodes[o.id]
			old := n.props[o.prop]
			delete(n.props, o.prop)
			cs = append(cs, index.Change{Op: index.OpDelNodeProperty, Node: o.id, Property: o.prop, OldValue: old})
		case opAddLabel:
			s.nodes[o.id].labels |= 1 << o.label
			cs = append(cs, index.Change{Op: index.OpAddNodeLabel, Node: o.id, Label: o.label})
		case opRemoveLabel:
			s.nodes[o.id].labels &^= 1 << o.label
			cs = append(cs, index.Change{Op: index.OpRemoveNodeLabel, Node: o.id, Label: o.label})
		case opCreateEdge:
			p := pair{o.id, o.dst}
			s.edges[p] = append(s.edges[p], inst{handle: o.handle, types: slices.Clone(o.types), val: o.val, hasVal: o.hasVal})
			types := o.types
			if len(types) == 0 || o.handle == 0 {
				// An unresolved instance (no handle or no type record) is
				// legacy data the engine never creates through a change; the
				// model creates it with a change naming the bound type, so
				// that every relationship index reconciles the pair and can
				// count it as unresolved.
				types = []string{nameR}
			}
			for _, t := range types {
				id := typeR
				if t == nameS {
					id = typeS
				}
				cs = append(cs, index.Change{Op: index.OpAddEdgeLabel, Node: o.id, Dst: o.dst, Label: id})
			}
			if o.hasVal {
				cs = append(cs, index.Change{Op: index.OpSetEdgeProperty, Node: o.id, Dst: o.dst, Property: propX, NewValue: o.val})
			}
		case opSetEdgeProp, opDelEdgeProp:
			p := pair{o.id, o.dst}
			ins := s.edges[p]
			for i := range ins {
				if ins[i].handle != o.handle {
					continue
				}
				var old any
				if ins[i].hasVal {
					old = ins[i].val
				}
				if o.kind == opSetEdgeProp {
					ins[i].val, ins[i].hasVal = o.val, true
					cs = append(cs, index.Change{Op: index.OpSetEdgeProperty, Node: o.id, Dst: o.dst, Property: propX, OldValue: old, NewValue: o.val})
				} else {
					ins[i].val, ins[i].hasVal = value.PropertyValue{}, false
					cs = append(cs, index.Change{Op: index.OpDelEdgeProperty, Node: o.id, Dst: o.dst, Property: propX, OldValue: old})
				}
				break
			}
		case opRemoveEdge:
			p := pair{o.id, o.dst}
			ins := s.edges[p]
			for i := range ins {
				if ins[i].handle == o.handle {
					ins = slices.Delete(ins, i, i+1)
					break
				}
			}
			if len(ins) == 0 {
				delete(s.edges, p)
			} else {
				s.edges[p] = ins
			}
			cs = append(cs, index.Change{Op: index.OpRemoveEdge, Node: o.id, Dst: o.dst})
		}
	}
	return cs
}

// view is the committed state of the model as an index.NodeState and a
// relprop.PairState: what a commit-time delivery resolves against.
type view struct{ s *state }

var (
	_ index.NodeState   = view{}
	_ relprop.PairState = view{}
)

func (v view) NodeValue(id graph.NodeID, p uint32) (any, bool) {
	return v.NodeValueRetained(id, p)
}

func (v view) NodeValueRetained(id graph.NodeID, p uint32) (any, bool) {
	n, ok := v.s.nodes[id]
	if !ok {
		return nil, false
	}
	pv, ok := n.props[p]
	if !ok {
		return nil, false
	}
	return pv, true
}

func (v view) NodeEligible(id graph.NodeID, l uint32) bool {
	n, ok := v.s.nodes[id]
	return ok && n.has(l)
}

func (v view) RelationshipInstances(start, end graph.NodeID, _ string, fn func(relprop.Instance)) {
	for _, in := range v.s.edges[pair{start, end}] {
		ri := relprop.Instance{Handle: in.handle, Types: slices.Clone(in.types), HasValue: in.hasVal}
		if in.hasVal {
			ri.Value = in.val
		}
		fn(ri)
	}
}

// family selects the operations a generator draws.
type family uint8

const (
	nodeOps family = iota + 1
	edgeOps
)

// gen draws transactions valid against a planning state it advances itself.
type gen struct {
	plan   *state
	pool   []value.PropertyValue
	ids    []graph.NodeID
	fam    family
	handle uint64
}

// newGen returns a generator over a fresh planning state. The value pool
// mixes every property kind (randgen, biased to extremes) with a bias to
// strings and integers and repeats values, so that a key carries several
// nodes. Node ids span several 2^16 parts.
func newGen(r *rand.Rand, fam family, nodes uint64) *gen {
	g := &gen{plan: newState(), fam: fam}
	for range 6 + r.IntN(10) {
		var kinds []value.PropertyKind
		switch r.IntN(6) {
		case 0, 1:
			kinds = []value.PropertyKind{value.PropString}
		case 2, 3:
			kinds = []value.PropertyKind{value.PropInt64}
		case 4:
			kinds = []value.PropertyKind{value.PropFloat64}
		}
		g.pool = append(g.pool, randgen.PropertyValue(r, kinds, 24))
	}
	// Every key domain is represented, so each projection indexes something.
	for _, k := range []value.PropertyKind{value.PropString, value.PropString, value.PropInt64, value.PropInt64, value.PropFloat64} {
		g.pool = append(g.pool, randgen.PropertyValue(r, []value.PropertyKind{k}, 24))
	}
	seen := map[graph.NodeID]bool{}
	for uint64(len(g.ids)) < nodes {
		var id graph.NodeID
		switch r.IntN(4) {
		case 0:
			id = graph.NodeID(1<<16 + r.Uint64N(64))
		case 1:
			id = graph.NodeID(3<<20 + r.Uint64N(64))
		default:
			id = graph.NodeID(r.Uint64N(nodes * 2))
		}
		if !seen[id] {
			seen[id] = true
			g.ids = append(g.ids, id)
		}
	}
	return g
}

// value draws a property value: usually from the pool, rarely fresh.
func (g *gen) value(r *rand.Rand) value.PropertyValue {
	if testfw.Rarely(r) {
		return randgen.PropertyValue(r, nil, 24)
	}
	return testfw.Pick(r, g.pool)
}

// labels draws a label bit set over allLabels().
func (g *gen) labels(r *rand.Rand) uint8 {
	var b uint8
	for _, l := range allLabels() {
		if r.IntN(2) == 0 {
			b |= 1 << l
		}
	}
	return b
}

// tx draws one transaction of 1..maxOps operations, applies it to the
// planning state and returns it with the changes it produced.
func (g *gen) tx(r *rand.Rand, maxOps int) ([]op, []index.Change) {
	n := 1 + r.IntN(maxOps)
	tx := make([]op, 0, n)
	cs := make([]index.Change, 0, 4*n)
	for range n {
		var o op
		if g.fam == edgeOps {
			o = g.edgeOp(r)
		} else {
			o = g.nodeOp(r)
		}
		tx = append(tx, o)
		cs = append(cs, g.plan.apply([]op{o})...)
	}
	return tx, cs
}

func (g *gen) nodeOp(r *rand.Rand) op {
	id := testfw.Pick(r, g.ids)
	n, live := g.plan.nodes[id]
	if !live {
		props := map[uint32]value.PropertyValue{}
		for _, p := range []uint32{propX, propY} {
			if r.IntN(4) != 0 {
				props[p] = g.value(r)
			}
		}
		return op{kind: opCreateNode, id: id, labels: g.labels(r), props: props, propsFst: r.IntN(2) == 0}
	}
	p := propX
	if r.IntN(4) == 0 {
		p = propY
	}
	l := testfw.Pick(r, allLabels())
	switch r.IntN(10) {
	case 0:
		return op{kind: opDeleteNode, id: id}
	case 1, 2:
		if _, ok := n.props[p]; ok {
			return op{kind: opDelProp, id: id, prop: p}
		}
		return op{kind: opSetProp, id: id, prop: p, val: g.value(r)}
	case 3, 4:
		if n.has(l) {
			return op{kind: opRemoveLabel, id: id, label: l}
		}
		return op{kind: opAddLabel, id: id, label: l}
	default:
		return op{kind: opSetProp, id: id, prop: p, val: g.value(r)}
	}
}

func (g *gen) edgeOp(r *rand.Rand) op {
	pairs := slices.SortedFunc(maps.Keys(g.plan.edges), func(a, b pair) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	if len(pairs) == 0 || r.IntN(3) == 0 {
		start := testfw.Pick(r, g.ids)
		end := testfw.Pick(r, g.ids)
		if r.IntN(8) == 0 {
			end = start // self-loop
		}
		if len(pairs) > 0 && r.IntN(3) == 0 {
			p := testfw.Pick(r, pairs) // parallel instance on a known pair
			start, end = p.start, p.end
		}
		g.handle++
		h := g.handle
		var types []string
		switch {
		case testfw.Rarely(r):
			// no type record: unresolved
		case r.IntN(3) == 0:
			types = []string{nameS}
		default:
			types = []string{nameR}
		}
		if testfw.Rarely(r) {
			h = 0 // no handle: unresolved
		}
		o := op{kind: opCreateEdge, id: start, dst: end, handle: h, types: types}
		if r.IntN(4) != 0 {
			o.val, o.hasVal = g.value(r), true
		}
		return o
	}
	p := testfw.Pick(r, pairs)
	in := testfw.Pick(r, g.plan.edges[p])
	switch r.IntN(4) {
	case 0:
		return op{kind: opRemoveEdge, id: p.start, dst: p.end, handle: in.handle}
	case 1:
		if in.hasVal {
			return op{kind: opDelEdgeProp, id: p.start, dst: p.end, handle: in.handle}
		}
		fallthrough
	default:
		return op{kind: opSetEdgeProp, id: p.start, dst: p.end, handle: in.handle, val: g.value(r)}
	}
}

// world is a Manager over the model: commits apply a transaction to the
// committed state and deliver its changes as the engine's commit path does
// (EnterCommit, ApplyBatchInState, publish, FinishApplied, ExitCommit).
// Only the writer goroutine touches st; readers touch only the indexes, the
// manager and frontier.
type world struct {
	m        *index.Manager
	st       *state
	frontier atomic.Uint64
	ts       uint64
}

func newWorld() *world {
	w := &world{m: index.NewManager(), st: newState()}
	w.m.SetFrontierSource(w.frontier.Load)
	return w
}

// commit applies tx to the committed state and delivers its changes, unless
// the manager reports that they concern no index (the engine drops such a
// batch). It returns the commit timestamp.
func (w *world) commit(tx []op) uint64 {
	t := w.m.EnterCommit()
	defer w.m.ExitCommit(t)
	cs := w.st.apply(tx)
	deliver := w.m.Concerns(cs)
	if deliver {
		w.m.ApplyBatchInState(cs, view{w.st})
	}
	w.ts++
	w.frontier.Store(w.ts)
	if deliver {
		w.m.FinishApplied(w.ts)
	}
	return w.ts
}

// eligible and current read the committed state for a binding.
func (w *world) eligible(id graph.NodeID) bool { return view{w.st}.NodeEligible(id, labelA) }

func (w *world) current(id graph.NodeID) (any, bool) { return view{w.st}.NodeValue(id, propX) }

// resolver is the BuildResolver of a bound build over the committed state.
func (w *world) resolver(c index.Change) (any, bool) {
	cur, _ := w.current(c.Node)
	return cur, w.eligible(c.Node)
}
