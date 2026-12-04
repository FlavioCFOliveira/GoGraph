// Package bsi provides a bit-sliced index over one integer node property
// (rmp #3200, docs/design-schema-indexes-376.md §5): range predicates and the
// sum, min, max and count aggregates answered by bitmap arithmetic over the
// value's bit planes, intersected with a candidate bitmap (a label) without
// visiting a node.
//
// # What it owns
//
// It owns the bit-sliced structure, its maintenance from the index.Manager
// change fan-out, and the arithmetic. It does not own how a node's value and
// eligibility are read (the engine supplies them through [Binding]), the
// planner's use of the index, or durability: only the index DEFINITION is
// durable, and the structure is rebuilt from the graph on open (design D7).
//
// # Prior art and the upstream gaps it closes
//
// The algorithms are the bit-sliced index of O'Neil and Quass ("Improved Query
// Performance with Variant Indexes", SIGMOD 1997) in the two's-complement form
// of github.com/RoaringBitmap/roaring/v2 v2.26.0 roaring64/bsi64.go
// (Apache-2.0, see THIRD_PARTY_NOTICES), reimplemented here rather than
// wrapped, because that type's planes are unexported and its gaps cannot be
// fixed from outside:
//
//   - Sum counted foundSet's cardinality, including candidates with no value;
//     here the count is the candidates that HAVE a value.
//   - Sum narrowed a big.Int and wrapped silently on int64 overflow, and each
//     plane term int64(card << j) overflowed before that; here the sum is
//     exact in 128 bits, split into its positive and negative parts ([Sums]),
//     and [Sums.Int64] reports [ErrSumOverflow] instead of wrapping.
//   - MinMax on an empty set returned a sentinel; here it reports ok=false.
//   - SumBigValues spawned one goroutine per bit plane on every call; here every
//     operation is a sequential plane loop with no goroutine.
//   - SetValue went through math/big; here a value is written as uint64 two's
//     complement bits, and the plane count grows by sign extension.
//   - BSI was documented as not safe for concurrent use; see Concurrency.
//
// Only INTEGER values are sliced. A node whose value is present but of another
// type is kept in an "others" set, so a caller can add it to a range superset
// or decline an aggregate it would change.
//
// # Structure
//
// The node-id space is cut into parts of 2^16 ids, the container size of a
// roaring bitmap. Each part is an independent bit-sliced index with its own
// plane count. A [View] is an immutable base (the parts) plus an immutable,
// bounded delta of the most recent per-node states, newest first. A write
// appends one delta entry in O(1). When the delta reaches [MaxDelta] entries the
// writer folds it into a new base, rebuilding only the parts the delta touches;
// the others are shared with the previous base.
//
// # Concurrency
//
// An [Index] is safe for concurrent use. A read loads one immutable [View] with
// a single atomic load and takes no lock; a View never changes, and every View
// method is safe for concurrent use. Writers are serialised by a mutex no reader
// takes, and publish a new View with one atomic store, so readers never block
// writers and writers never block readers.
package bsi

import (
	"errors"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
)

// MaxDelta bounds the delta a [View] carries; the write that reaches it folds
// the delta into a new base.
const MaxDelta = 4096

// partShift sets the part size: 2^16 node ids, one roaring container.
const partShift = 16

// ErrSumOverflow reports that an exact sum does not fit in int64.
var ErrSumOverflow = errors.New("bsi: sum exceeds the int64 range")

// Kind tags a node's state in the index.
type Kind uint8

const (
	// Absent means the node is not indexed: not live, not labelled, or no value.
	Absent Kind = iota
	// Int means the node holds an INTEGER value.
	Int
	// Other means the node holds a value of another type.
	Other
)

// State is one node's state in the index. V is meaningful only when Kind is
// [Int].
type State struct {
	V    int64
	Kind Kind
}

// Binding ties an [Index] to one (label, property) pair of a live graph. The
// shape mirrors btree.Binding so the engine builds both from the same reads.
type Binding struct {
	// Project classifies a change payload or a NodeState value: an INTEGER, a
	// present value of another type, or no value (nil).
	Project func(v any) State
	// Eligible reports whether the node is live and carries the label, read from
	// the graph's present. It serves deliveries that carry no committed state.
	Eligible func(node graph.NodeID) bool
	// Current returns the node's present value of the property, classified. It
	// serves label changes, which carry no property payload.
	Current func(node graph.NodeID) State
	// Label and Property name the bound pair for the planner's coverage match.
	Label, Property string
	// LabelID and PropertyID are the interned ids the change filter matches.
	LabelID, PropertyID uint32
}

// errBindingIncomplete is returned by [New] for a Binding missing a field.
var errBindingIncomplete = errors.New("bsi: incomplete index binding")

// Index is a bit-sliced index over one integer node property. See the package
// documentation for its structure and concurrency contract.
type Index struct {
	view atomic.Pointer[View]
	// memo is the last planner range result, so the planner's selectivity count
	// and the scan that follows it in the same statement evaluate the range once.
	memo atomic.Pointer[rangeMemo]
	mu   sync.Mutex // serialises writers; readers never take it
	b    Binding
}

// rangeMemo is one immutable planner range result. bm is never mutated; callers
// receive clones.
type rangeMemo struct {
	view   *View
	bm     *roaring64.Bitmap
	lo, hi float64
}

var (
	_ index.Subscriber      = (*Index)(nil)
	_ index.StateApplier    = (*Index)(nil)
	_ index.ChangeFilter    = (*Index)(nil)
	_ index.ResolvedApplier = (*Index)(nil)
)

// New returns an empty Index bound by b. It returns an error when b lacks a
// label, a property, or any of its three functions.
func New(b Binding) (*Index, error) {
	if b.Label == "" || b.Property == "" || b.Project == nil || b.Eligible == nil || b.Current == nil {
		return nil, errBindingIncomplete
	}
	x := &Index{b: b}
	x.view.Store(&View{b: &base{}})
	return x, nil
}

// Kind returns "bsi"; it implements index.Subscriber.
func (*Index) Kind() string { return "bsi" }

// BoundNode returns the (label, property) pair the index covers.
func (x *Index) BoundNode() (label, property string, ok bool) {
	return x.b.Label, x.b.Property, true
}

// View returns the current immutable view.
func (x *Index) View() *View { return x.view.Load() }

// Concerns reports whether c could modify the index; it implements
// index.ChangeFilter and reads only the immutable binding.
func (x *Index) Concerns(c index.Change) bool {
	switch c.Op {
	case index.OpSetNodeProperty, index.OpDelNodeProperty:
		return c.Property == x.b.PropertyID
	case index.OpAddNodeLabel, index.OpRemoveNodeLabel:
		return c.Label == x.b.LabelID
	default:
		return false
	}
}

// Apply maintains the index from one change, reading the graph's present; it
// implements index.Subscriber.
func (x *Index) Apply(c index.Change) {
	if !x.Concerns(c) {
		return
	}
	x.apply(c, x.b.Eligible, func() State { return x.b.Current(c.Node) })
}

// ApplyInState maintains the index from one change, reading the node from the
// state the committing transaction produces (rmp #2931); it implements
// index.StateApplier.
func (x *Index) ApplyInState(c index.Change, st index.NodeState) {
	if !x.Concerns(c) {
		return
	}
	x.apply(c,
		func(id graph.NodeID) bool { return st.NodeEligible(id, x.b.LabelID) },
		func() State {
			v, ok := st.NodeValue(c.Node, x.b.PropertyID)
			if !ok {
				return State{}
			}
			return x.b.Project(v)
		})
}

// ApplyResolved maintains the index from one change replayed from a build log,
// with the node's value and eligibility as captured at fan-out time; it
// implements index.ResolvedApplier.
func (x *Index) ApplyResolved(c index.Change, current any, eligible bool) {
	if !x.Concerns(c) {
		return
	}
	x.apply(c,
		func(graph.NodeID) bool { return eligible },
		func() State { return x.b.Project(current) })
}

// apply is the single copy of the maintenance rules, shared by Apply,
// ApplyInState and ApplyResolved so they cannot drift. It mirrors the bound
// btree's rules: a property write takes the change's new value, a label change
// the node's current value, and either is recorded only while the node is
// eligible. A node's state is replaced, never accumulated, so applying a change
// twice is harmless.
func (x *Index) apply(c index.Change, eligible func(graph.NodeID) bool, current func() State) {
	var st State
	switch c.Op {
	case index.OpSetNodeProperty:
		if eligible(c.Node) {
			st = x.b.Project(c.NewValue)
		}
	case index.OpAddNodeLabel:
		if eligible(c.Node) {
			st = current()
		}
	default:
		// OpDelNodeProperty and OpRemoveNodeLabel: the node leaves the index.
	}
	x.Set(c.Node, st)
}

// Set records node id's state and publishes a new view. Writers are serialised;
// readers holding an earlier view are unaffected.
func (x *Index) Set(id graph.NodeID, st State) {
	x.mu.Lock()
	defer x.mu.Unlock()
	v := x.view.Load()
	n := 1
	if v.delta != nil {
		n = v.delta.n + 1
	}
	next := &View{b: v.b, delta: &deltaNode{next: v.delta, id: uint64(id), st: st, n: n}}
	if n >= MaxDelta {
		next = &View{b: v.b.fold(next.resolve().entries)}
	}
	x.view.Store(next)
}

// Load replaces the index's content with ids[i] → states[i], built plane by
// plane. It is the backfill of a new index; ids must be distinct.
func (x *Index) Load(ids []graph.NodeID, states []State) {
	entries := make([]entry, 0, len(ids))
	for i, id := range ids {
		if states[i].Kind != Absent {
			entries = append(entries, entry{id: uint64(id), st: states[i]})
		}
	}
	b := (&base{}).fold(entries)
	x.mu.Lock()
	x.view.Store(&View{b: b})
	x.mu.Unlock()
}

// part is one 2^16-id slice of the base: an independent bit-sliced index.
// planes[i] holds the integer-valued nodes whose value has bit i set in
// len(planes)-bit two's complement; sign holds the negative ones; ints is the
// existence bitmap of integer values; others holds the nodes whose value is
// present but not an integer. A part is immutable once published.
type part struct {
	planes []*roaring64.Bitmap
	sign   *roaring64.Bitmap
	ints   *roaring64.Bitmap
	others *roaring64.Bitmap
	key    uint64 // node id >> partShift
}

// base is the immutable set of parts, sorted by key.
type base struct {
	parts []*part
}

// entry is one node's newest state in a delta.
type entry struct {
	id uint64
	st State
}

// deltaNode is one element of the immutable delta list, newest first.
type deltaNode struct {
	next *deltaNode
	id   uint64
	st   State
	n    int // number of elements from this node to the end
}

// resolved is the delta reduced to each node's newest state, computed once
// per view.
type resolved struct {
	keys    *roaring64.Bitmap // the nodes the delta overrides
	entries []entry
}

// View is one immutable state of the index. Every method is a pure read and
// safe for concurrent use. A nil candidate bitmap means every node.
type View struct {
	b     *base
	delta *deltaNode
	once  sync.Once
	res   resolved
}

// resolve returns the delta reduced to newest states.
func (v *View) resolve() *resolved {
	v.once.Do(func() {
		if v.delta == nil {
			return
		}
		keys := roaring64.New()
		entries := make([]entry, 0, v.delta.n)
		for d := v.delta; d != nil; d = d.next {
			if keys.CheckedAdd(d.id) {
				entries = append(entries, entry{id: d.id, st: d.st})
			}
		}
		v.res = resolved{keys: keys, entries: entries}
	})
	return &v.res
}

// restrict returns src ∩ cand \ excl as a fresh bitmap; a nil cand or excl is
// no restriction.
func restrict(src, cand, excl *roaring64.Bitmap) *roaring64.Bitmap {
	var c *roaring64.Bitmap
	if cand == nil {
		c = src.Clone()
	} else {
		c = roaring64.And(cand, src)
	}
	if excl != nil && !c.IsEmpty() {
		c.AndNot(excl)
	}
	return c
}

// inCand reports whether id is a candidate.
func inCand(cand *roaring64.Bitmap, id uint64) bool { return cand == nil || cand.Contains(id) }

// Range returns the integer-valued candidates whose value lies in [lo, hi]. An
// empty interval yields an empty bitmap.
func (v *View) Range(cand *roaring64.Bitmap, lo, hi int64) *roaring64.Bitmap {
	out := roaring64.New()
	if lo > hi {
		return out
	}
	r := v.resolve()
	for _, p := range v.b.parts {
		c := restrict(p.ints, cand, r.keys)
		if c.IsEmpty() {
			continue
		}
		out.Or(p.rangeOf(c, lo, hi))
	}
	for _, e := range r.entries {
		if e.st.Kind == Int && e.st.V >= lo && e.st.V <= hi && inCand(cand, e.id) {
			out.Add(e.id)
		}
	}
	return out
}

// Others returns the candidates whose value is present but not an integer.
func (v *View) Others(cand *roaring64.Bitmap) *roaring64.Bitmap {
	out := roaring64.New()
	r := v.resolve()
	for _, p := range v.b.parts {
		out.Or(restrict(p.others, cand, r.keys))
	}
	for _, e := range r.entries {
		if e.st.Kind == Other && inCand(cand, e.id) {
			out.Add(e.id)
		}
	}
	return out
}

// HasOthers reports whether any candidate holds a non-integer value.
func (v *View) HasOthers(cand *roaring64.Bitmap) bool {
	r := v.resolve()
	for _, e := range r.entries {
		if e.st.Kind == Other && inCand(cand, e.id) {
			return true
		}
	}
	for _, p := range v.b.parts {
		if !restrict(p.others, cand, r.keys).IsEmpty() {
			return true
		}
	}
	return false
}

// U128 is an unsigned 128-bit integer.
type U128 struct{ Hi, Lo uint64 }

func (a U128) add(b U128) U128 {
	lo, carry := bits.Add64(a.Lo, b.Lo, 0)
	hi, _ := bits.Add64(a.Hi, b.Hi, carry)
	return U128{Hi: hi, Lo: lo}
}

func (a U128) sub(b U128) U128 {
	lo, borrow := bits.Sub64(a.Lo, b.Lo, 0)
	hi, _ := bits.Sub64(a.Hi, b.Hi, borrow)
	return U128{Hi: hi, Lo: lo}
}

// shl returns n·2^shift for shift < 64.
func shl(n uint64, shift int) U128 {
	if shift == 0 {
		return U128{Lo: n}
	}
	return U128{Hi: n >> uint(64-shift), Lo: n << uint(shift)}
}

// LE reports a <= b.
func (a U128) LE(b U128) bool { return a.Hi < b.Hi || (a.Hi == b.Hi && a.Lo <= b.Lo) }

// Sums is the exact sum of a set of integer values, split into parts: Pos is
// the sum of the non-negative values, Neg the magnitude of the sum of the
// negative values, and Count the number of values. Both parts are exact.
//
// Every partial sum of the values, in any order, lies in [-Neg, Pos]; that is
// what lets a caller decide whether a sequential int64 or float64 accumulation
// of the same values could overflow or round ([Sums.NoPartialOverflow],
// [Sums.FloatExact]).
type Sums struct {
	Pos   U128
	Neg   U128
	Count uint64
}

var (
	maxInt64U   = U128{Lo: math.MaxInt64}
	minInt64Mag = U128{Lo: 1 << 63}
	float53     = U128{Lo: 1 << 53}
)

// Int64 returns the exact sum, or [ErrSumOverflow] when it leaves int64.
func (s Sums) Int64() (int64, error) {
	if s.Neg.LE(s.Pos) {
		d := s.Pos.sub(s.Neg)
		if !d.LE(maxInt64U) {
			return 0, ErrSumOverflow
		}
		return int64(d.Lo), nil
	}
	d := s.Neg.sub(s.Pos)
	if !d.LE(minInt64Mag) {
		return 0, ErrSumOverflow
	}
	return int64(-d.Lo), nil
}

// NoPartialOverflow reports that no partial sum of the values, in any order,
// leaves int64: Pos <= MaxInt64 and -Neg >= MinInt64.
func (s Sums) NoPartialOverflow() bool { return s.Pos.LE(maxInt64U) && s.Neg.LE(minInt64Mag) }

// FloatExact reports that every value and every partial sum, in any order, lies
// within ±2^53, so a float64 accumulation of the values is exact.
func (s Sums) FloatExact() bool { return s.Pos.LE(float53) && s.Neg.LE(float53) }

// Sum returns the exact sums of the integer-valued candidates.
func (v *View) Sum(cand *roaring64.Bitmap) Sums {
	var s Sums
	r := v.resolve()
	for _, p := range v.b.parts {
		c := restrict(p.ints, cand, r.keys)
		if c.IsEmpty() {
			continue
		}
		p.sumInto(c, &s)
	}
	for _, e := range r.entries {
		if e.st.Kind == Int && inCand(cand, e.id) {
			s.addValue(e.st.V)
		}
	}
	return s
}

func (s *Sums) addValue(x int64) {
	s.Count++
	if x >= 0 {
		s.Pos = s.Pos.add(U128{Lo: uint64(x)})
		return
	}
	s.Neg = s.Neg.add(U128{Lo: uint64(-(x + 1)) + 1})
}

// MinMax returns the least and greatest integer value among the candidates; ok
// is false when no candidate holds an integer.
func (v *View) MinMax(cand *roaring64.Bitmap) (lo, hi int64, ok bool) {
	r := v.resolve()
	merge := func(a, b int64) {
		if !ok {
			lo, hi, ok = a, b, true
			return
		}
		lo, hi = min(lo, a), max(hi, b)
	}
	for _, p := range v.b.parts {
		c := restrict(p.ints, cand, r.keys)
		if c.IsEmpty() {
			continue
		}
		a, b := p.minMax(c)
		merge(a, b)
	}
	for _, e := range r.entries {
		if e.st.Kind == Int && inCand(cand, e.id) {
			merge(e.st.V, e.st.V)
		}
	}
	return lo, hi, ok
}

// Count returns the number of candidates holding a value of any type.
func (v *View) Count(cand *roaring64.Bitmap) uint64 {
	r := v.resolve()
	var n uint64
	for _, p := range v.b.parts {
		n += restrict(p.ints, cand, r.keys).GetCardinality()
		n += restrict(p.others, cand, r.keys).GetCardinality()
	}
	for _, e := range r.entries {
		if e.st.Kind != Absent && inCand(cand, e.id) {
			n++
		}
	}
	return n
}

// ── per-part arithmetic ──────────────────────────────────────────────────────

// bounds returns the least and greatest value len(p.planes)-bit two's
// complement holds. For 63 planes the shifts wrap to exactly MinInt64 and
// MaxInt64.
func (p *part) bounds() (lo, hi int64) {
	k := uint(len(p.planes))
	return -(int64(1) << k), int64(1)<<k - 1
}

// lowBits returns t's low len(p.planes) bits.
func (p *part) lowBits(t int64) uint64 {
	return uint64(t) & (uint64(1)<<uint(len(p.planes)) - 1)
}

// rangeOf returns the nodes of c (a subset of p.ints) with value in [lo, hi].
func (p *part) rangeOf(c *roaring64.Bitmap, lo, hi int64) *roaring64.Bitmap {
	ge := p.ge(c, lo)
	if ge.IsEmpty() {
		return ge
	}
	return p.le(ge, hi)
}

// ge returns the nodes of c with value >= t.
func (p *part) ge(c *roaring64.Bitmap, t int64) *roaring64.Bitmap {
	minV, maxV := p.bounds()
	switch {
	case t <= minV:
		return c.Clone()
	case t > maxV:
		return roaring64.New()
	case t >= 0:
		return p.unsignedGE(roaring64.AndNot(c, p.sign), p.lowBits(t))
	default:
		// Every non-negative value, and the negatives whose low bits are >= t's:
		// for two negatives, two's-complement order is the order of the low bits.
		out := p.unsignedGE(roaring64.And(c, p.sign), p.lowBits(t))
		out.Or(roaring64.AndNot(c, p.sign))
		return out
	}
}

// le returns the nodes of c with value <= t.
func (p *part) le(c *roaring64.Bitmap, t int64) *roaring64.Bitmap {
	minV, maxV := p.bounds()
	switch {
	case t >= maxV:
		return c.Clone()
	case t < minV:
		return roaring64.New()
	case t < 0:
		neg := roaring64.And(c, p.sign)
		neg.AndNot(p.unsignedGT(neg, p.lowBits(t)))
		return neg
	default:
		pos := roaring64.AndNot(c, p.sign)
		pos.AndNot(p.unsignedGT(pos, p.lowBits(t)))
		pos.Or(roaring64.And(c, p.sign))
		return pos
	}
}

func (p *part) unsignedGE(c *roaring64.Bitmap, u uint64) *roaring64.Bitmap {
	gt, eq := p.unsignedCmp(c, u)
	gt.Or(eq)
	return gt
}

func (p *part) unsignedGT(c *roaring64.Bitmap, u uint64) *roaring64.Bitmap {
	gt, _ := p.unsignedCmp(c, u)
	return gt
}

// unsignedCmp is the O'Neil–Quass comparison of the low bits of c's values
// against u, from the most significant plane down: gt collects the nodes that
// first differ from u with a 1 where u has a 0, eq keeps the nodes equal so far.
func (p *part) unsignedCmp(c *roaring64.Bitmap, u uint64) (gt, eq *roaring64.Bitmap) {
	gt, eq = roaring64.New(), c.Clone()
	for i := len(p.planes) - 1; i >= 0 && !eq.IsEmpty(); i-- {
		pl := p.planes[i]
		if u&(1<<uint(i)) != 0 {
			eq.And(pl)
			continue
		}
		gt.Or(roaring64.And(eq, pl))
		eq.AndNot(pl)
	}
	return gt, eq
}

// sumInto adds the exact sums of c's values (c a subset of p.ints) to s.
func (p *part) sumInto(c *roaring64.Bitmap, s *Sums) {
	neg := roaring64.And(c, p.sign)
	pos := roaring64.AndNot(c, p.sign)
	nNeg := neg.GetCardinality()
	var negLow U128
	for i, pl := range p.planes {
		s.Pos = s.Pos.add(shl(pos.AndCardinality(pl), i))
		if nNeg != 0 {
			negLow = negLow.add(shl(neg.AndCardinality(pl), i))
		}
	}
	// A negative value is low - 2^k, so the magnitude of their sum is
	// n·2^k - Σ low.
	s.Neg = s.Neg.add(shl(nNeg, len(p.planes)).sub(negLow))
	s.Count += nNeg + pos.GetCardinality()
}

// minMax returns the least and greatest value of c, a non-empty subset of
// p.ints.
func (p *part) minMax(c *roaring64.Bitmap) (lo, hi int64) {
	neg := roaring64.And(c, p.sign)
	pos := roaring64.AndNot(c, p.sign)
	k := len(p.planes)
	// The least value is a negative when one exists, then the least low bits.
	set, isNeg := pos, false
	if !neg.IsEmpty() {
		set, isNeg = neg, true
	}
	var low uint64
	for i := k - 1; i >= 0; i-- {
		if t := roaring64.AndNot(set, p.planes[i]); !t.IsEmpty() {
			set = t
			continue
		}
		low |= 1 << uint(i)
	}
	lo = decode(low, isNeg, k)
	// The greatest value is a non-negative when one exists, then the greatest
	// low bits.
	set, isNeg = pos, false
	if pos.IsEmpty() {
		set, isNeg = neg, true
	}
	low = 0
	for i := k - 1; i >= 0; i-- {
		if t := roaring64.And(set, p.planes[i]); !t.IsEmpty() {
			set = t
			low |= 1 << uint(i)
		}
	}
	return lo, decode(low, isNeg, k)
}

// decode returns the value whose k low bits are low and whose sign is neg.
func decode(low uint64, neg bool, k int) int64 {
	if !neg {
		return int64(low)
	}
	return int64(low) - int64(1)<<uint(k)
}

// width returns the number of low planes x needs in two's complement.
func width(x int64) int {
	if x < 0 {
		x = ^x
	}
	return bits.Len64(uint64(x))
}

// ── fold ─────────────────────────────────────────────────────────────────────

// fold returns a new base holding b with every entry applied. b is not
// modified: parts no entry touches are shared, touched parts are rebuilt.
func (b *base) fold(entries []entry) *base {
	if len(entries) == 0 {
		return b
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(x, y entry) int {
		switch {
		case x.id < y.id:
			return -1
		case x.id > y.id:
			return 1
		}
		return 0
	})
	out := make([]*part, 0, len(b.parts)+1)
	i := 0
	for lo := 0; lo < len(sorted); {
		key := sorted[lo].id >> partShift
		hi := lo
		for hi < len(sorted) && sorted[hi].id>>partShift == key {
			hi++
		}
		for i < len(b.parts) && b.parts[i].key < key {
			out = append(out, b.parts[i])
			i++
		}
		var old *part
		if i < len(b.parts) && b.parts[i].key == key {
			old = b.parts[i]
			i++
		}
		if np := rebuildPart(old, key, sorted[lo:hi]); np != nil {
			out = append(out, np)
		}
		lo = hi
	}
	out = append(out, b.parts[i:]...)
	return &base{parts: out}
}

// rebuildPart returns old (nil: empty) with entries applied, built plane by
// plane, or nil when the part ends up empty. entries are sorted by id.
func rebuildPart(old *part, key uint64, entries []entry) *part {
	ids := make([]uint64, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.id)
	}
	touched := roaring64.BitmapOf(ids...)
	k := 0
	np := &part{key: key}
	if old != nil {
		np.ints = roaring64.AndNot(old.ints, touched)
		np.others = roaring64.AndNot(old.others, touched)
		np.sign = roaring64.And(old.sign, np.ints)
		k = len(old.planes)
	} else {
		np.ints, np.others, np.sign = roaring64.New(), roaring64.New(), roaring64.New()
	}
	for _, e := range entries {
		if e.st.Kind == Int {
			k = max(k, width(e.st.V))
		}
	}
	np.planes = make([]*roaring64.Bitmap, k)
	for i := range np.planes {
		switch {
		case old != nil && i < len(old.planes):
			np.planes[i] = roaring64.And(old.planes[i], np.ints)
		default:
			// Sign extension: a kept negative value has every bit above its
			// width set.
			np.planes[i] = np.sign.Clone()
		}
	}
	planeAdds := make([][]uint64, k)
	var intAdds, otherAdds, signAdds []uint64
	for _, e := range entries {
		switch e.st.Kind {
		case Int:
			intAdds = append(intAdds, e.id)
			u := uint64(e.st.V)
			for i := range planeAdds {
				if u&(1<<uint(i)) != 0 {
					planeAdds[i] = append(planeAdds[i], e.id)
				}
			}
			if e.st.V < 0 {
				signAdds = append(signAdds, e.id)
			}
		case Other:
			otherAdds = append(otherAdds, e.id)
		case Absent:
		}
	}
	if len(intAdds) == 0 && len(otherAdds) == 0 && np.ints.IsEmpty() && np.others.IsEmpty() {
		return nil
	}
	np.ints.AddMany(intAdds)
	np.others.AddMany(otherAdds)
	np.sign.AddMany(signAdds)
	for i, adds := range planeAdds {
		np.planes[i].AddMany(adds)
	}
	for _, pl := range np.planes {
		pl.RunOptimize()
	}
	np.sign.RunOptimize()
	np.ints.RunOptimize()
	np.others.RunOptimize()
	return np
}

// ── planner access (the numeric range seek's interface) ──────────────────────

// IntRange converts a float64 bound pair to the integer interval it admits:
// [ceil(lo), floor(hi)]. An infinite bound is unbounded on its side. ok is
// false for a NaN bound or a finite bound of magnitude >= 2^53, where a float
// bound may not be the exact image of the integer the query wrote; empty is
// true when no integer lies in the interval.
func IntRange(lo, hi float64) (ilo, ihi int64, empty, ok bool) {
	const exact = 1 << 53
	if math.IsNaN(lo) || math.IsNaN(hi) {
		return 0, 0, false, false
	}
	if math.IsInf(lo, 1) || math.IsInf(hi, -1) || lo > hi {
		return 0, 0, true, true
	}
	if (!math.IsInf(lo, -1) && math.Abs(lo) >= exact) || (!math.IsInf(hi, 1) && math.Abs(hi) >= exact) {
		return 0, 0, false, false
	}
	ilo, ihi = math.MinInt64, math.MaxInt64
	if !math.IsInf(lo, -1) {
		ilo = int64(math.Ceil(lo))
	}
	if !math.IsInf(hi, 1) {
		ihi = int64(math.Floor(hi))
	}
	return ilo, ihi, ilo > ihi, true
}

// Range returns a SUPERSET of the indexed nodes whose value lies in the float
// interval [lo, hi]: the integer-valued nodes in the integer interval
// [IntRange] admits, plus every node holding a value of another type. The
// caller's residual predicate refines it. A bound [IntRange] cannot convert
// exactly yields every indexed node.
func (x *Index) Range(lo, hi float64) *roaring64.Bitmap {
	return x.rangeShared(lo, hi).Clone()
}

// rangeShared returns the planner range result for [lo, hi] at the current
// view, from the memo when it holds exactly that query. The result is shared and
// must not be mutated.
func (x *Index) rangeShared(lo, hi float64) *roaring64.Bitmap {
	v := x.View()
	if m := x.memo.Load(); m != nil && m.view == v && sameBound(m.lo, lo) && sameBound(m.hi, hi) {
		return m.bm
	}
	out := x.rangeAt(v, lo, hi)
	x.memo.Store(&rangeMemo{view: v, bm: out, lo: lo, hi: hi})
	return out
}

// sameBound reports whether two float bounds are the same query bound; a NaN
// bound never matches, so a NaN query is never served from the memo.
func sameBound(a, b float64) bool { return a == b }

// rangeAt evaluates [Index.Range] at view v.
func (x *Index) rangeAt(v *View, lo, hi float64) *roaring64.Bitmap {
	ilo, ihi, empty, ok := IntRange(lo, hi)
	var out *roaring64.Bitmap
	switch {
	case !ok:
		out = v.Range(nil, math.MinInt64, math.MaxInt64)
	case empty:
		out = roaring64.New()
	default:
		out = v.Range(nil, ilo, ihi)
	}
	out.Or(v.Others(nil))
	return out
}

// RangeCount returns the cardinality of [Index.Range](lo, hi), or
// (budget+1, false) when it exceeds budget.
func (x *Index) RangeCount(lo, hi float64, budget uint64) (uint64, bool) {
	n := x.rangeShared(lo, hi).GetCardinality()
	if n > budget {
		return budget + 1, false
	}
	return n, true
}
