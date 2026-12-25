// Package relprop provides the relationship indexes of rmp #2166
// (docs/design-schema-indexes-376.md §6): a relationship-PROPERTY index over
// one (relationship type, property) pair, and a relationship-TYPE (LOOKUP)
// index over every relationship type.
//
// # What it owns
//
// It owns the index structure and its maintenance from the index.Manager change
// fan-out. It does not own how a relationship's type and property are read from
// the graph — the engine supplies that as a [Resolver], and at commit time as a
// [PairState] — nor the planner's use of the index, nor its durability, which is
// the index DEFINITION the engine persists (the structure is rebuilt from the
// graph on open, design D7).
//
// # The entry
//
// A relationship instance is identified by its stable, graph-global edge handle
// (0 is "no handle"), so parallel relationships
// between one pair are distinct entries. The handle is the posting id under the
// instance's key in an ordered tree (graph/index/btree, reused for its lock-free
// copy-on-write reads), and a handle → (start, end) table records the endpoints,
// because the graph has no reverse lookup from a handle (design §6.2; the same
// reason Memgraph 196c1cf2 stores from/to vertices in its edge index entries,
// src/storage/v2/inmemory/edge_type_property_index.hpp).
//
// # Maintenance: per-pair reconciliation
//
// Every relationship change names a stored (start, end) pair. The index answers
// it by re-reading EVERY instance of that pair from the state the change
// describes and reconciling its entries for the pair with the result. That is
// exact for parallel edges whatever the change was (a type, a property, a
// removal), and idempotent, so a replay or a duplicate change is harmless. The
// cost is the pair's multiplicity per change.
//
// An instance the index cannot attribute exactly — a slot with handle 0, or a
// handle with no per-handle type record — is UNRESOLVED: it is not indexed and
// is counted ([Index.Unresolved]). The planner declines the index while the
// count is non-zero (design D19), so such data can only cost a scan, never a
// wrong row.
//
// # Concurrency
//
// An Index is safe for concurrent use. Reads ([Index.SeekString], [Index.SeekStringRange],
// [Index.SeekType], [Index.Count], [Index.Unresolved]) take no lock: the trees
// publish immutable copy-on-write snapshots and the endpoint table is a
// sync.Map, whose reads of stable keys are lock-free. Writes serialise on one
// mutex per index. A multi-key read may mix entries from before and after a
// concurrent write; every caller in this module keeps the original predicate
// as a residual filter and reads under the manager's snapshot proof, exactly as
// for the node btree (graph/index/btree, "Concurrency").
package relprop

import (
	"math"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
)

// Kind is the flavour of a relationship index.
type Kind uint8

const (
	// KindHash is a property index served by equality seeks only.
	KindHash Kind = iota + 1
	// KindBTree is a property index served by equality and range seeks.
	KindBTree
	// KindLookup is the relationship-type index over every type.
	KindLookup
)

// Instance is one relationship instance as the graph holds it: its handle,
// its start and end node, its type(s) from the per-handle type record (empty
// when there is none), and its value of the indexed property.
type Instance struct {
	Value    any // the property value, in the representation [Binding.Project] accepts
	Types    []string
	Handle   uint64
	HasValue bool
}

// Resolver lists, through fn, every relationship instance stored from start to
// end, reading property when it is non-empty. The engine supplies one that
// reads a given view of the graph.
type Resolver func(start, end graph.NodeID, property string, fn func(Instance))

// PairState is implemented by the commit-time state an index.Manager fan-out
// carries (index.Manager.ApplyBatchInState): it resolves a pair as the
// committing transaction's commit produces it (rmp #2931). An index whose
// delivery carries no PairState falls back to its binding's live Resolver.
type PairState interface {
	RelationshipInstances(start, end graph.NodeID, property string, fn func(Instance))
}

// Binding ties an Index to the graph.
type Binding struct {
	// Project converts an instance's value to a key: a string key (str=true)
	// or a float64 key. ok is false for a value the index does not order
	// (booleans, lists, temporals, points), which the instance then carries
	// unindexed.
	Project func(v any) (s string, f float64, str bool, ok bool)
	// Resolve reads the present state; it maintains the index on a delivery
	// with no PairState and backs the engine's backfill.
	Resolve Resolver
	// Type is the indexed relationship type; empty for [KindLookup].
	Type string
	// Property is the indexed property key; empty for [KindLookup].
	Property string
	// TypeID and PropertyID are the interned ids behind Type and Property;
	// changes naming neither are not this index's concern (lookup: every
	// relationship change is).
	TypeID, PropertyID uint32
}

type endpoints struct{ start, end graph.NodeID }

type pairKey struct{ start, end graph.NodeID }

// entry is one indexed instance of a pair: its handle and its key.
type entry struct {
	s      string
	f      float64
	handle uint64
	str    bool
}

type pairEntries struct {
	entries    []entry
	unresolved int
}

// Index is a relationship index. See the package documentation.
type Index struct {
	strs *btree.Index[string]
	nums *btree.Index[float64]
	ends sync.Map // uint64 handle → endpoints

	mu    sync.Mutex // serialises writers; readers never take it
	pairs map[pairKey]*pairEntries

	b    Binding
	kind Kind

	count      atomic.Int64
	unresolved atomic.Int64
}

var (
	_ index.Subscriber      = (*Index)(nil)
	_ index.StateApplier    = (*Index)(nil)
	_ index.ChangeFilter    = (*Index)(nil)
	_ index.ResolvedApplier = (*Index)(nil)
	_ index.EdgeConsumer    = (*Index)(nil)
)

// New returns an empty Index of kind bound by b.
func New(kind Kind, b Binding) *Index {
	return &Index{
		kind:  kind,
		b:     b,
		strs:  btree.New[string](),
		nums:  btree.New[float64](),
		pairs: make(map[pairKey]*pairEntries),
	}
}

// Kind implements index.Subscriber: "hash", "btree" or "lookup", the type
// SHOW INDEXES reports.
func (x *Index) Kind() string {
	switch x.kind {
	case KindHash:
		return "hash"
	case KindBTree:
		return "btree"
	default:
		return "lookup"
	}
}

// IndexKind returns the flavour of x.
func (x *Index) IndexKind() Kind { return x.kind }

// BoundRelationship returns the bound relationship type and property ("" for
// a lookup index).
func (x *Index) BoundRelationship() (relType, property string) { return x.b.Type, x.b.Property }

// Concerns implements index.ChangeFilter.
func (x *Index) Concerns(c index.Change) bool {
	if !c.IsEdgeChange() {
		return false
	}
	if x.kind == KindLookup || c.Op == index.OpRemoveEdge {
		return true
	}
	switch c.Op {
	case index.OpAddEdgeLabel, index.OpRemoveEdgeLabel:
		return c.Label == x.b.TypeID
	default:
		return c.Property == x.b.PropertyID
	}
}

// Apply implements index.Subscriber by reconciling the change's pair, in both
// stored orientations, against the present state.
func (x *Index) Apply(c index.Change) {
	if !x.Concerns(c) {
		return
	}
	x.reconcileBoth(c, x.b.Resolve)
}

// ApplyInState implements index.StateApplier: the pair is read from st when it
// is a [PairState], the committed state of the delivering commit.
func (x *Index) ApplyInState(c index.Change, st index.NodeState) {
	if !x.Concerns(c) {
		return
	}
	if ps, ok := st.(PairState); ok {
		x.reconcileBoth(c, ps.RelationshipInstances)
		return
	}
	x.reconcileBoth(c, x.b.Resolve)
}

// ConsumesEdgeChanges implements index.EdgeConsumer: a relationship index is
// maintained from relationship changes, so the graph's raw edge mutators must
// refuse while it is registered (audit F4).
func (x *Index) ConsumesEdgeChanges() bool { return true }

// capture is what [Index.Capture] records for a build log: the instances of
// both orientations of a change's pair, read from the delivering commit's
// committed state.
type capture struct {
	fwd, rev []Instance
}

// presentCapture is what [Index.Capture] records for a concerning change whose
// delivery carried no [PairState]: its replay reconciles the pair from the
// binding's live Resolver, as [Index.Apply] would have.
type presentCapture struct{}

// Capture resolves c's pair, in both orientations, from st when it is a
// [PairState]; it is the resolveInState of index.Manager.BeginEdgeBuild, run
// at fan-out time so the build's catch-up replays the committed state of each
// logged commit rather than the present (rmp #2931).
//
// It returns nil EXACTLY when c does not concern x ([Index.Concerns]), which
// the build log reads as "do not record": recording such a change in place of
// the pair's earlier one would lose that one (rmp #3720). A concerning change
// whose st carries no PairState is captured as a marker whose replay reads the
// present.
func (x *Index) Capture(c index.Change, st index.NodeState) any {
	if !x.Concerns(c) {
		return nil
	}
	ps, ok := st.(PairState)
	if !ok {
		return presentCapture{}
	}
	var cp capture
	ps.RelationshipInstances(c.Node, c.Dst, x.b.Property, func(in Instance) { cp.fwd = append(cp.fwd, in) })
	if c.Node != c.Dst {
		ps.RelationshipInstances(c.Dst, c.Node, x.b.Property, func(in Instance) { cp.rev = append(cp.rev, in) })
	}
	return &cp
}

// ApplyResolved implements index.ResolvedApplier for a build-log replay: a
// change recorded with a [Index.Capture] of a [PairState] reconciles its pair
// from the captured committed state; any other (a delivery that carried no
// state) falls back to [Index.Apply].
func (x *Index) ApplyResolved(c index.Change, current any, _ bool) {
	cp, ok := current.(*capture)
	if !ok || cp == nil {
		x.Apply(c)
		return
	}
	x.Reconcile(c.Node, c.Dst, replay(cp.fwd))
	if c.Node != c.Dst {
		x.Reconcile(c.Dst, c.Node, replay(cp.rev))
	}
}

// replay is a Resolver that yields a captured instance list.
func replay(ins []Instance) Resolver {
	return func(_, _ graph.NodeID, _ string, fn func(Instance)) {
		for _, in := range ins {
			fn(in)
		}
	}
}

func (x *Index) reconcileBoth(c index.Change, resolve Resolver) {
	if resolve == nil {
		return
	}
	x.Reconcile(c.Node, c.Dst, resolve)
	if c.Node != c.Dst {
		x.Reconcile(c.Dst, c.Node, resolve)
	}
}

// Reconcile re-reads every instance stored from start to end through resolve
// and makes the index's entries for that pair equal to what it reads. It is
// the single write path: the fan-out and the engine's backfill both use it.
func (x *Index) Reconcile(start, end graph.NodeID, resolve Resolver) {
	var fresh []entry
	unresolved := 0
	resolve(start, end, x.b.Property, func(in Instance) {
		if in.Handle == 0 || len(in.Types) == 0 {
			unresolved++
			return
		}
		if x.kind == KindLookup {
			for _, t := range in.Types {
				fresh = append(fresh, entry{handle: in.Handle, s: t, str: true})
			}
			return
		}
		if !hasType(in.Types, x.b.Type) || !in.HasValue || x.b.Project == nil {
			return
		}
		s, f, str, ok := x.b.Project(in.Value)
		if !ok {
			return
		}
		fresh = append(fresh, entry{handle: in.Handle, s: s, f: f, str: str})
	})

	k := pairKey{start, end}
	x.mu.Lock()
	defer x.mu.Unlock()
	old := x.pairs[k]
	var oldEntries []entry
	oldUnresolved := 0
	if old != nil {
		oldEntries, oldUnresolved = old.entries, old.unresolved
	}
	for _, e := range oldEntries {
		if !containsEntry(fresh, e) {
			x.remove(e)
		}
	}
	for _, e := range fresh {
		if !containsEntry(oldEntries, e) {
			x.insert(e, start, end)
		}
	}
	// Handles no longer present under this pair leave the endpoint table; a
	// handle that moved to another pair is re-stored by that pair's insert.
	for _, e := range oldEntries {
		if !containsHandle(fresh, e.handle) {
			if v, ok := x.ends.Load(e.handle); ok && v == (endpoints{start, end}) {
				x.ends.Delete(e.handle)
			}
		}
	}
	x.count.Add(int64(len(fresh) - len(oldEntries)))
	x.unresolved.Add(int64(unresolved - oldUnresolved))
	if len(fresh) == 0 && unresolved == 0 {
		delete(x.pairs, k)
		return
	}
	x.pairs[k] = &pairEntries{entries: fresh, unresolved: unresolved}
}

func (x *Index) insert(e entry, start, end graph.NodeID) {
	x.ends.Store(e.handle, endpoints{start, end})
	if e.str {
		x.strs.Insert(e.s, graph.NodeID(e.handle))
	} else {
		x.nums.Insert(e.f, graph.NodeID(e.handle))
	}
}

func (x *Index) remove(e entry) {
	if e.str {
		x.strs.Delete(e.s, graph.NodeID(e.handle))
	} else {
		x.nums.Delete(e.f, graph.NodeID(e.handle))
	}
}

func hasType(types []string, t string) bool {
	for _, x := range types {
		if x == t {
			return true
		}
	}
	return false
}

func containsEntry(es []entry, e entry) bool {
	for i := range es {
		if es[i].handle == e.handle && es[i].str == e.str && es[i].s == e.s &&
			(es[i].f == e.f || (math.IsNaN(es[i].f) && math.IsNaN(e.f))) {
			return true
		}
	}
	return false
}

func containsHandle(es []entry, h uint64) bool {
	for i := range es {
		if es[i].handle == h {
			return true
		}
	}
	return false
}

// Hit is one index answer: an instance's handle and its stored endpoints.
type Hit struct {
	Handle     uint64
	Start, End graph.NodeID
}

// Count is the number of indexed entries.
func (x *Index) Count() int64 { return x.count.Load() }

// Unresolved is the number of instances the index could not attribute (see
// the package documentation); a planner must not use the index while it is
// non-zero.
func (x *Index) Unresolved() int64 { return x.unresolved.Load() }

// SeekString appends to dst the instances whose value is the string s.
func (x *Index) SeekString(s string, dst []Hit) []Hit { return x.hits(x.strs.Lookup(s), dst) }

// SeekNumber appends to dst the instances whose numeric value equals f under
// float64 comparison — a SUPERSET of the exact matches for an integer beyond
// 2^53, which a caller's residual predicate removes.
func (x *Index) SeekNumber(f float64, dst []Hit) []Hit { return x.hits(x.nums.Lookup(f), dst) }

// SeekType appends to dst every instance of relationship type t (lookup index).
func (x *Index) SeekType(t string, dst []Hit) []Hit { return x.SeekString(t, dst) }

// SeekStringRange appends to dst the instances whose string value lies in
// [lo, hi]; open reports an unbounded upper end.
func (x *Index) SeekStringRange(lo, hi string, open bool, dst []Hit) []Hit {
	if open {
		return x.hits(x.strs.RangeFrom(lo), dst)
	}
	return x.hits(x.strs.Range(lo, hi), dst)
}

// SeekNumberRange appends to dst the instances whose numeric value lies in
// [lo, hi] (pass ±Inf for an open end).
func (x *Index) SeekNumberRange(lo, hi float64, dst []Hit) []Hit {
	return x.hits(x.nums.Range(lo, hi), dst)
}

// CountNumberRange is btree.Index.RangeCount over the numeric keys.
func (x *Index) CountNumberRange(lo, hi float64, budget uint64) (uint64, bool) {
	return x.nums.RangeCount(lo, hi, budget)
}

// CountStringRange is btree.Index.RangeCount (or RangeCountFrom when open)
// over the string keys.
func (x *Index) CountStringRange(lo, hi string, open bool, budget uint64) (uint64, bool) {
	if open {
		return x.strs.RangeCountFrom(lo, budget)
	}
	return x.strs.RangeCount(lo, hi, budget)
}

func (x *Index) hits(bm *roaring64.Bitmap, dst []Hit) []Hit {
	if bm == nil {
		return dst
	}
	it := bm.Iterator()
	for it.HasNext() {
		h := it.Next()
		v, ok := x.ends.Load(h)
		if !ok {
			continue // removed concurrently: the residual and the proof decide
		}
		ep, ok := v.(endpoints)
		if !ok {
			continue
		}
		dst = append(dst, Hit{Handle: h, Start: ep.start, End: ep.end})
	}
	return dst
}
