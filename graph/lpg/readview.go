package lpg

// readview.go — a graph bound to a read snapshot (rmp #2289, MVCC P4b).
//
// # Why a wrapper rather than threading a parameter
//
// The Cypher engine reaches the graph from about a hundred and twenty call
// sites, most of them inside closures the physical builder captures. Adding a
// snapshot argument to each is a hundred and twenty chances to pass the wrong
// one, or to miss one — and a missed one is not a compile error, it is a read
// that silently observes a later instant than the rest of its query.
//
// Binding the snapshot to the RECEIVER removes both failure modes. A call site
// reads `g.HasNodeLabel(n, "P")` before and after; only the TYPE of `g`
// changes. The compiler then does the work this design exists for: every read
// method the engine uses must appear here, so a read that has no versioned form
// FAILS TO BUILD instead of quietly reading the present.
//
// # nil is a valid snapshot and means "now"
//
// A view built with a nil snapshot reads the current stored value with no
// version walk, which is the only correct answer for a writer inside the
// visibility barrier: it applies eagerly and must see its own not-yet-published
// work. So the write path uses `g.ReadAt(nil)` and needs no second code path.
//
// # What is deliberately NOT here
//
// Anything that mutates. A ReadView cannot write, which is the second reason to
// have it: the read build cannot reach a mutator by accident. A caller holding
// one that genuinely needs the graph — the mapper, a registry, a config flag,
// or the write surface — asks for it explicitly with [ReadView.Raw], and that
// call is greppable.
//
// # What is here but not yet versioned
//
// The label bitmap index, the property indexes, the tombstone set, the node
// mapper and the count store answer WHICH objects a scan should consider, not
// what an object contains. They are not versioned, so the methods that expose
// them read the present. That is the candidate-set gap P4c (rmp #2290) closes;
// each is marked below so none is mistaken for a finished one.

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/internal/edgepropseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/inedgeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/reltypeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// ReadView is a [Graph] bound to a [Snapshot]: the same read surface, with
// every method already resolved as of that instant.
//
// The zero value is not usable; obtain one from [Graph.ReadAt].
//
// A view is LOGICALLY immutable: the graph and the snapshot it is bound to never
// change, so every read answers as of the same instant. It also carries an
// internal, bounded read cache: one slot index for the last high-degree source
// whose per-pair relationship-type reads built it (see edge_source_slots.go). The
// cache is swapped atomically, every cached index is immutable, and an index is
// used only after verifying it still describes the entry the view resolves, so
// the cache changes no answer — only the cost of finding a pair's slots.
//
// Safe for concurrent use, on the same terms as the underlying graph. Readers
// sharing one view share the cache; readers alternating between sources keep
// the uncached scan rather than rebuild the index per read.
//
// A view must not be copied after first use (it holds atomics).
type ReadView[N comparable, W any] struct {
	g    *Graph[N, W]
	snap *Snapshot

	// slots is the cached slot index; lastSrc is the source (plus one) of the
	// last uncached per-pair read and lastHits its consecutive read count; smallSrc is the last source (plus one) found
	// below the indexing floor. See [ReadView.cachedSlots].
	slots    atomic.Pointer[sourceSlots]
	lastSrc  atomic.Uint64
	lastHits atomic.Uint32
	smallSrc atomic.Uint64

	// inVisible is this view's snapshot verdict as the closure
	// [ReadView.anyInSource] and [ReadView.slotsTo] hand the adjacency
	// ([ReadView.visibleVerdict]), built on first use so a per-row existence
	// check does not allocate it per call.
	inVisible atomic.Pointer[func(*commitInfo, uint64) bool]

	// paged is the storage backend's view bound to snap ([Backend.PagedView]),
	// or nil for the in-memory engine ([ReadView.Paged]).
	paged any
}

// ReadAt binds g to snap, returning a view whose every read is resolved at that
// instant. A nil snapshot yields a view that reads the current stored value.
//
// It allocates: one small header per query, against a query that already
// allocates a physical operator tree. The alternative — a value type — would be
// copied at every call site that stores it in a struct.
func (g *Graph[N, W]) ReadAt(snap *Snapshot) *ReadView[N, W] {
	v := &ReadView[N, W]{g: g, snap: snap}
	if g.backend != nil {
		v.paged = g.backend.PagedView(snap)
	}
	return v
}

// Raw returns the underlying graph, unbound.
//
// It is the escape hatch for a caller that needs the mapper, a registry, a
// configuration flag, or the write surface. It is named to be greppable: a
// review looking for reads that escaped the snapshot looks for this.
func (v *ReadView[N, W]) Raw() *Graph[N, W] { return v.g }

// Snapshot returns the instant this view reads at, or nil for a view that reads
// the current value.
func (v *ReadView[N, W]) Snapshot() *Snapshot { return v.snap }

// At returns a view of the same graph bound to a different snapshot.
func (v *ReadView[N, W]) At(snap *Snapshot) *ReadView[N, W] { return v.g.ReadAt(snap) }

// ── node labels ──────────────────────────────────────────────────────────────

// HasNodeLabel reports whether n carried the named label at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasNodeLabel(n N, name string) bool {
	if v.g.bdata != nil {
		return slices.Contains(v.g.bLabels(v.snap, v.paged, n), name)
	}
	return v.g.HasNodeLabelAsOf(n, name, v.snap)
}

// HasNodeLabelByID is [ReadView.HasNodeLabel] keyed by NodeID.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasNodeLabelByID(id graph.NodeID, name string) bool {
	if v.g.bdata != nil {
		return slices.Contains(v.g.bLabelsByID(v.snap, v.paged, id), name)
	}
	return v.g.HasNodeLabelByIDAsOf(id, name, v.snap)
}

// NodeLabels returns n's label names at this view's instant, in unspecified
// order.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodeLabels(n N) []string {
	if v.g.bdata != nil {
		return v.g.bLabels(v.snap, v.paged, n)
	}
	return v.g.NodeLabelsAsOf(n, v.snap)
}

// NodeLabelsByID is [ReadView.NodeLabels] keyed by NodeID.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodeLabelsByID(id graph.NodeID) []string {
	if v.g.bdata != nil {
		return v.g.bLabelsByID(v.snap, v.paged, id)
	}
	return v.g.NodeLabelsByIDAsOf(id, v.snap)
}

// ForEachNodeLabelByID streams id's label names at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) ForEachNodeLabelByID(id graph.NodeID, visit func(name string)) {
	if v.g.bdata != nil {
		bVisitLabels(v.g.bLabelsByID(v.snap, v.paged, id), visit)
		return
	}
	v.g.ForEachNodeLabelByIDAsOf(id, v.snap, visit)
}

// ── node properties ──────────────────────────────────────────────────────────

// NodeProperties returns n's properties at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodeProperties(n N) map[string]PropertyValue {
	if v.g.bdata != nil {
		return v.g.bProps(v.snap, v.paged, n)
	}
	return v.g.NodePropertiesAsOf(n, v.snap)
}

// GetNodeProperty returns the value n carried under key at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) GetNodeProperty(n N, key string) (PropertyValue, bool) {
	if v.g.bdata != nil {
		return v.g.bProp(v.snap, v.paged, n, key)
	}
	return v.g.GetNodePropertyAsOf(n, key, v.snap)
}

// NodePropertyByID is [ReadView.GetNodeProperty] keyed by NodeID.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyByID(id graph.NodeID, key string) (PropertyValue, bool) {
	if v.g.bdata != nil {
		return v.g.bPropByID(v.snap, v.paged, id, key)
	}
	return v.g.NodePropertyByIDAsOf(id, key, v.snap)
}

// NodePropertyScalarByID is [Graph.NodePropertyScalarByIDAsOf] at this view's
// instant: [ReadView.NodePropertyByID] without boxing a scalar value.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyScalarByID(id graph.NodeID, key string) (PropertyScalar, bool) {
	if v.g.bdata != nil {
		pv, ok := v.g.bPropByID(v.snap, v.paged, id, key)
		if !ok {
			return PropertyScalar{}, false
		}
		return scalarOf(pv), true
	}
	return v.g.NodePropertyScalarByIDAsOf(id, key, v.snap)
}

// NodePropertyScalarsByID is [Graph.NodePropertyScalarsByIDAsOf] at this view's
// instant: several properties of id in one call, each exactly what
// [ReadView.NodePropertyScalarByID] returns for it.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyScalarsByID(id graph.NodeID, keys []string, out []PropertyScalar, present []bool) {
	if v.g.bdata != nil {
		v.g.bScalars(v.snap, v.paged, id, keys, out, present)
		return
	}
	v.g.NodePropertyScalarsByIDAsOf(id, keys, v.snap, out, present)
}

// hintedScalarsReader is satisfied by every instantiation of *ReadView and by
// nothing outside this package, because its methods are unexported.
type hintedScalarsReader interface {
	nodePropertyScalarsHinted(id graph.NodeID, keys []string, h *scalarseam.Hint, out []PropertyScalar, present []bool)
	nodePropertyScalarHinted(id graph.NodeID, keys []string, h *scalarseam.Hint) (PropertyScalar, bool)
}

// init registers the memoised multi-key and single-key reads with
// internal/scalarseam, the module-private route by which the Cypher engine's
// reads reach [ReadView.nodePropertyScalarsHinted] (rmp #3342) and
// [ReadView.nodePropertyScalarHinted] (rmp #3346).
func init() {
	scalarseam.RegisterNodeScalars(nodePropertyScalarsHintedAny)
	scalarseam.RegisterNodeScalar(nodePropertyScalarHintedAny)
}

// nodePropertyScalarHintedAny is the registered form of
// [ReadView.nodePropertyScalarHinted]: view is an *lpg.ReadView of any
// instantiation.
func nodePropertyScalarHintedAny(view any, id uint64, keys []string, h *scalarseam.Hint) (PropertyScalar, bool) {
	r, ok := view.(hintedScalarsReader)
	if !ok {
		panic(fmt.Sprintf("lpg: memoised single-key read on %T, want *lpg.ReadView", view))
	}
	return r.nodePropertyScalarHinted(graph.NodeID(id), keys, h)
}

// nodePropertyScalarHinted is [ReadView.NodePropertyScalarByID] for keys[0]
// through the caller-owned position memo h, which is bound to this view (rmp
// #3346): see [Graph.nodePropertyScalarHintedAsOf].
func (v *ReadView[N, W]) nodePropertyScalarHinted(id graph.NodeID, keys []string, h *scalarseam.Hint) (PropertyScalar, bool) {
	if v.g.bdata != nil {
		pv, ok := v.g.bPropByID(v.snap, v.paged, id, keys[0])
		if !ok {
			return PropertyScalar{}, false
		}
		return scalarOf(pv), true
	}
	return v.g.nodePropertyScalarHintedAsOf(v, id, keys, v.snap, h)
}

// nodePropertyScalarsHintedAny is the registered form of
// [ReadView.nodePropertyScalarsHinted]: view is an *lpg.ReadView of any
// instantiation.
func nodePropertyScalarsHintedAny(view any, id uint64, keys []string, h *scalarseam.Hint, out []PropertyScalar, present []bool) {
	r, ok := view.(hintedScalarsReader)
	if !ok {
		panic(fmt.Sprintf("lpg: memoised multi-key read on %T, want *lpg.ReadView", view))
	}
	r.nodePropertyScalarsHinted(graph.NodeID(id), keys, h, out, present)
}

// nodePropertyScalarsHinted is [ReadView.NodePropertyScalarsByID] through the
// caller-owned position memo h, which is bound to this view (rmp #3342): see
// [Graph.nodePropertyScalarsHintedAsOf].
func (v *ReadView[N, W]) nodePropertyScalarsHinted(id graph.NodeID, keys []string, h *scalarseam.Hint, out []PropertyScalar, present []bool) {
	if v.g.bdata != nil {
		v.g.bScalars(v.snap, v.paged, id, keys, out, present)
		return
	}
	v.g.nodePropertyScalarsHintedAsOf(v, id, keys, v.snap, h, out, present)
}

// NodePropertyStringIDByID is [Graph.NodePropertyStringIDAsOf] at this view's
// instant: the string value id carries under the interned key pid, without
// allocating.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyStringIDByID(id graph.NodeID, pid PropertyKeyID) (s string, isString, ok bool) {
	if v.g.bdata != nil {
		key, known := v.g.pkeys.Resolve(pid)
		if !known {
			return "", false, false
		}
		return bStringOf(v.g.bPropByID(v.snap, v.paged, id, key))
	}
	return v.g.NodePropertyStringIDAsOf(id, pid, v.snap)
}

// NodePropertiesByIDFunc streams id's properties at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertiesByIDFunc(id graph.NodeID, visit func(name string, pv PropertyValue)) {
	if v.g.bdata != nil {
		bVisitProps(v.g.bPropsByID(v.snap, v.paged, id), visit)
		return
	}
	v.g.NodePropertiesByIDFuncAsOf(id, v.snap, visit)
}

// ── edge types ───────────────────────────────────────────────────────────────

// EdgeLabels returns the pair's derived relationship-type union at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabels(src, dst N) []string {
	if v.g.bdata != nil {
		return v.g.bEdgeLabels(v.snap, v.paged, src, dst)
	}
	srcID, dstID, ok := v.pairIDs(src, dst)
	if !ok {
		return nil
	}
	return v.EdgeLabelsByID(srcID, dstID)
}

// EdgeLabelsByID is [ReadView.EdgeLabels] keyed by NodeIDs.
//
// For a high-degree source the pair's slots are found through the view's slot
// index instead of a scan of every slot; the answer is identical.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsByID(srcID, dstID graph.NodeID) []string {
	if v.g.bdata != nil {
		return v.g.bEdgeLabelsByID(v.snap, v.paged, srcID, dstID)
	}
	if s := v.cachedSlots(srcID); s != nil {
		if out, ok := v.edgeLabelsBySlots(s, dstID); ok {
			return out
		}
	}
	return v.g.EdgeLabelsByIDAsOf(srcID, dstID, v.snap)
}

// ForEachEdgeLabelByID streams the pair's derived type union at this view's
// instant: the names [ReadView.EdgeLabelsByID] returns, in the same order,
// without building the result slice. Like EdgeLabelsByID it finds a
// high-degree source's pair through the view's slot index; the answer is
// identical.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) ForEachEdgeLabelByID(srcID, dstID graph.NodeID, visit func(name string)) {
	if v.g.bdata != nil {
		bVisitLabels(v.g.bEdgeLabelsByID(v.snap, v.paged, srcID, dstID), visit)
		return
	}
	if s := v.cachedSlots(srcID); s != nil && v.forEachEdgeLabelBySlots(s, dstID, visit) {
		return
	}
	v.g.ForEachEdgeLabelByIDAsOf(srcID, dstID, v.snap, visit)
}

// ForEachSlotRelTypeByID streams ONE column-typed slot's relationship types at
// this view's instant.
func (v *ReadView[N, W]) ForEachSlotRelTypeByID(srcID, dstID graph.NodeID, encoded uint32, visit func(name string)) {
	v.g.ForEachSlotRelTypeByIDAsOf(srcID, dstID, encoded, v.snap, visit)
}

// HasEdgeLabel reports whether the pair carried the named type at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasEdgeLabel(src, dst N, name string) bool {
	if v.g.bdata != nil {
		return slices.Contains(v.g.bEdgeLabels(v.snap, v.paged, src, dst), name)
	}
	return v.g.HasEdgeLabelAsOf(src, dst, name, v.snap)
}

// EdgeLabelsAt returns the by-ordinal instance's types at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsAt(src, dst N, idx int64) []string {
	if v.g.bdata != nil {
		return nil
	}
	return v.g.EdgeLabelsAtAsOf(src, dst, idx, v.snap)
}

// EdgeLabelsByHandle returns the by-handle instance's types at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsByHandle(src, dst N, handle uint64) []string {
	if v.g.bdata != nil {
		rel, _, found := v.g.bRelKeyed(v.snap, v.paged, src, dst, handle, false)
		return relLabels(rel, found)
	}
	return v.g.EdgeLabelsByHandleAsOf(src, dst, handle, v.snap)
}

// EdgeLabelsByHandleID is [ReadView.EdgeLabelsByHandle] keyed by NodeIDs.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsByHandleID(srcID, dstID graph.NodeID, handle uint64) []string {
	if v.g.bdata != nil {
		rel, _, found := v.g.bRel(v.snap, v.paged, srcID, dstID, handle, false)
		return relLabels(rel, found)
	}
	return v.g.EdgeLabelsByHandleIDAsOf(srcID, dstID, handle, v.snap)
}

// HasEdgeHandleLabelRecordByID reports whether a handle-keyed type record
// existed for the slot at this view's instant, which is the precedence question
// that decides whether a slot is handle-typed or column-typed.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasEdgeHandleLabelRecordByID(srcID, dstID graph.NodeID, handle uint64) bool {
	if v.g.bdata != nil {
		rel, _, found := v.g.bRel(v.snap, v.paged, srcID, dstID, handle, false)
		return found && rel.Type != ""
	}
	return v.g.HasEdgeHandleLabelRecordByIDAsOf(srcID, dstID, handle, v.snap)
}

// ── edge properties ──────────────────────────────────────────────────────────

// EdgeProperties returns the pair's coalesced properties at this view's
// instant.
//
// Like every per-pair property read below, it finds a high-degree source's pair
// slots through the view's slot index when the source's type reads
// ([ReadView.EdgeLabelsByID]) have built one, instead of a scan; the answer is
// identical. A property read never builds an index itself.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeProperties(src, dst N) map[string]PropertyValue {
	if v.g.bdata != nil {
		return v.g.bEdgeProps(v.snap, v.paged, src, dst)
	}
	var out map[string]PropertyValue
	v.ForEachEdgeProperty(src, dst, func(name string, pv PropertyValue) {
		if out == nil {
			out = make(map[string]PropertyValue, 2)
		}
		out[name] = pv // latest dst-matching slot wins
	})
	return out
}

// ForEachEdgeProperty streams the pair's coalesced properties at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) ForEachEdgeProperty(src, dst N, visit func(name string, pv PropertyValue)) {
	if v.g.bdata != nil {
		bVisitProps(v.g.bEdgeProps(v.snap, v.paged, src, dst), visit)
		return
	}
	srcID, dstID, ok := v.pairIDs(src, dst)
	if !ok {
		return
	}
	if s := v.indexedSlots(srcID); s != nil && v.forEachEdgePropertyBySlots(s, dstID, visit) {
		return
	}
	v.g.ForEachEdgePropertyByIDAsOf(srcID, dstID, v.snap, visit)
}

// GetEdgeProperty returns the pair's coalesced value under key at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) GetEdgeProperty(src, dst N, key string) (PropertyValue, bool) {
	if v.g.bdata != nil {
		v, ok := v.g.bEdgeProps(v.snap, v.paged, src, dst)[key]
		return v, ok
	}
	srcID, dstID, ok := v.pairIDs(src, dst)
	if !ok {
		return PropertyValue{}, false
	}
	keyID, ok := v.g.pkeys.Lookup(key)
	if !ok {
		return PropertyValue{}, false
	}
	if s := v.indexedSlots(srcID); s != nil {
		if pv, found, current := v.edgePropertyBySlots(s, dstID, keyID); current {
			return pv, found
		}
	}
	return v.g.GetEdgePropertyAsOf(src, dst, key, v.snap)
}

// EdgeHasProperty reports storage presence of a non-null-mapping value at this
// view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeHasProperty(src, dst N, key string) bool {
	if v.g.bdata != nil {
		_, ok := v.g.bEdgeProps(v.snap, v.paged, src, dst)[key]
		return ok
	}
	srcID, dstID, ok := v.pairIDs(src, dst)
	if !ok {
		return false
	}
	keyID, ok := v.g.pkeys.Lookup(key)
	if !ok {
		return false
	}
	if s := v.indexedSlots(srcID); s != nil {
		if has, current := v.edgeHasPropertyBySlots(s, dstID, keyID); current {
			return has
		}
	}
	return v.g.EdgeHasPropertyAsOf(src, dst, key, v.snap)
}

// EdgePropertiesAt returns the by-ordinal instance's properties at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertiesAt(src, dst N, idx int64) map[string]PropertyValue {
	if v.g.bdata != nil {
		return nil
	}
	return v.g.EdgePropertiesAtAsOf(src, dst, idx, v.snap)
}

// EdgePropertiesByHandle returns the by-handle instance's properties at this
// view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertiesByHandle(src, dst N, handle uint64) map[string]PropertyValue {
	if v.g.bdata != nil {
		_, props, _ := v.g.bRelKeyed(v.snap, v.paged, src, dst, handle, true)
		return props
	}
	return v.g.EdgePropertiesByHandleAsOf(src, dst, handle, v.snap)
}

// EdgePropertyByHandle returns the by-handle instance's value under key at this
// view's instant, without materialising the instance's whole property map.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertyByHandle(src, dst N, handle uint64, key string) (PropertyValue, bool) {
	if v.g.bdata != nil {
		_, props, _ := v.g.bRelKeyed(v.snap, v.paged, src, dst, handle, true)
		v, ok := props[key]
		return v, ok
	}
	return v.g.EdgePropertyByHandleAsOf(src, dst, handle, key, v.snap)
}

// EdgePropertiesByHandleID is [ReadView.EdgePropertiesByHandle] keyed by
// NodeIDs.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertiesByHandleID(srcID, dstID graph.NodeID, handle uint64) map[string]PropertyValue {
	if v.g.bdata != nil {
		_, props, _ := v.g.bRel(v.snap, v.paged, srcID, dstID, handle, true)
		return props
	}
	return v.g.EdgePropertiesByHandleIDAsOf(srcID, dstID, handle, v.snap)
}

// AnyEdgeHandlePropertyEverWritten forwards
// [Graph.AnyEdgeHandlePropertyEverWritten]. It deliberately does NOT consult
// this view's snapshot: the latch is a whole-graph, monotonic, never-cleared
// fact about whether the by-handle property store was ever written, so it is
// the same answer at every instant and is safe to read through a view. False
// proves that [ReadView.EdgePropertiesByHandle] must return empty; true proves
// nothing beyond "the read is worth making".
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) AnyEdgeHandlePropertyEverWritten() bool {
	if v.g.bdata != nil {
		return true // the store may hold relationship properties; never skip the read
	}
	return v.g.AnyEdgeHandlePropertyEverWritten()
}

// ── topology ─────────────────────────────────────────────────────────────────

// EntryView returns every column of id's adjacency entry at this view's
// instant, resolved from ONE entry so the columns are mutually consistent.
//
// On a graph with a storage backend it returns the zero EntryView: the store
// keeps no adjacency entry of that shape ([ErrBackendUnsupported] class, D567);
// read relationships through the backend reader ([ReadView.Paged]).
func (v *ReadView[N, W]) EntryView(id graph.NodeID) adjlist.EntryView[W] {
	if v.g.bdata != nil {
		return adjlist.EntryView[W]{}
	}
	return v.g.EntryViewAsOf(id, v.snap)
}

// InNeighbours returns the keys of the distinct nodes holding an edge into n at
// this view's instant, excluding n itself, in [graph.Mapper.Walk] order. Keys
// the Mapper can no longer resolve are skipped. See [Graph.InNeighbourIDsAsOf].
//
// On a graph with a storage backend it reads the store, in traversal order,
// and is lossy: a storage failure yields the empty result (D564).
func (v *ReadView[N, W]) InNeighbours(n N) []N {
	if v.g.bdata != nil {
		var out []N
		if v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) (err error) {
			out, err = bInNeighbours(ctx, r, n)
			return err
		}) != nil {
			return nil
		}
		return out
	}
	m := v.g.adj.Mapper()
	id, ok := m.Lookup(n)
	if !ok {
		return nil
	}
	ids := v.g.InNeighbourIDsAsOf(id, v.snap)
	if len(ids) == 0 {
		return nil
	}
	out := make([]N, 0, len(ids))
	for _, src := range ids {
		if key, ok := m.Resolve(src); ok {
			out = append(out, key)
		}
	}
	return out
}

// HasInNeighbour reports whether any node held an edge into n at this view's
// instant, n itself excluded. See [Graph.HasInNeighbourAsOf]. On a graph with
// a storage backend it reads the store and is lossy (D564).
func (v *ReadView[N, W]) HasInNeighbour(n N) bool {
	if v.g.bdata != nil {
		has := false
		_ = v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) error {
			id, ok, err := r.NodeIDOf(ctx, n)
			if err != nil || !ok {
				return err
			}
			rels, err := r.RelsTo(ctx, id)
			for _, rel := range rels {
				if rel.Source != id {
					has = true
					break
				}
			}
			return err
		}) // lossy by contract: a failed read reports false
		return has
	}
	id, ok := v.g.adj.Mapper().Lookup(n)
	if !ok {
		return false
	}
	return v.g.HasInNeighbourAsOf(id, v.snap)
}

// OutDegree returns how many outgoing edge slots n had at this view's instant,
// counting parallel edges and self-loops, or zero when n is unknown. On a
// graph with a storage backend it counts n's outgoing relationships in the
// store and is lossy (D564).
func (v *ReadView[N, W]) OutDegree(n N) int {
	if v.g.bdata != nil {
		deg := 0
		_ = v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) error {
			id, ok, err := r.NodeIDOf(ctx, n)
			if err != nil || !ok {
				return err
			}
			rels, err := r.RelsFrom(ctx, id)
			deg = len(rels)
			return err
		}) // lossy by contract
		return deg
	}
	id, ok := v.g.adj.Mapper().Lookup(n)
	if !ok {
		return 0
	}
	return len(v.g.EntryViewAsOf(id, v.snap).Neighbours)
}

// HasEdge reports whether a directed edge existed at this view's instant. On a
// graph with a storage backend it reads the store and is lossy (D564).
func (v *ReadView[N, W]) HasEdge(src, dst N) bool {
	if v.g.bdata != nil {
		_, ok := v.bFirstRel(func(ctx context.Context, r BackendReader[N]) ([]BackendRel, error) {
			return bwPairRelsR(ctx, r, src, dst)
		})
		return ok
	}
	return v.g.HasEdgeAsOf(src, dst, v.snap)
}

// HasEdgeByID is [ReadView.HasEdge] keyed by NodeIDs.
func (v *ReadView[N, W]) HasEdgeByID(srcID, dstID graph.NodeID) bool {
	if v.g.bdata != nil {
		_, ok := v.bFirstRel(func(ctx context.Context, r BackendReader[N]) ([]BackendRel, error) {
			return r.RelsBetween(ctx, srcID, dstID)
		})
		return ok
	}
	return v.g.HasEdgeByIDAsOf(srcID, dstID, v.snap)
}

// bFirstRel returns the first relationship rels reads through the view's
// backend reader; ok is false when there is none or the read failed (lossy,
// D564).
func (v *ReadView[N, W]) bFirstRel(rels func(context.Context, BackendReader[N]) ([]BackendRel, error)) (BackendRel, bool) {
	var first BackendRel
	found := false
	_ = v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) error {
		rs, err := rels(ctx, r)
		if err == nil && len(rs) > 0 {
			first, found = rs[0], true
		}
		return err
	}) // lossy by contract
	return first, found
}

// EdgeWeight returns the first matching edge's weight at this view's instant.
//
// On a graph with a storage backend it returns the zero weight and false: the
// backend reader does not carry weights ([ErrBackendUnsupported] class, D567);
// read weights through [Graph.View] instead.
func (v *ReadView[N, W]) EdgeWeight(src, dst N) (W, bool) {
	if v.g.bdata != nil {
		var zero W
		return zero, false
	}
	return v.g.EdgeWeightAsOf(src, dst, v.snap)
}

// FirstEdgeHandle returns the first matching slot's stable handle at this
// view's instant.
//
// On a graph with a storage backend the handle is the first relationship id
// from src to dst in the store (lossy, D564).
func (v *ReadView[N, W]) FirstEdgeHandle(src, dst N) (uint64, bool) {
	if v.g.bdata != nil {
		rel, ok := v.bFirstRel(func(ctx context.Context, r BackendReader[N]) ([]BackendRel, error) {
			return bwPairRelsR(ctx, r, src, dst)
		})
		return rel.Handle, ok
	}
	return v.g.FirstEdgeHandleAsOf(src, dst, v.snap)
}

// OutDegreeBoundedByID counts id's live out-edges at this view's instant,
// capped at limit.
//
// On a graph with a storage backend it counts id's outgoing relationships in
// the store, capped at limit; ok is false when id does not exist or the read
// failed (lossy, D564).
func (v *ReadView[N, W]) OutDegreeBoundedByID(id graph.NodeID, limit int) (int, bool) {
	if v.g.bdata != nil {
		n, ok := 0, false
		_ = v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) error {
			exists, err := r.NodeExists(ctx, id)
			if err != nil || !exists {
				return err
			}
			rels, err := r.RelsFrom(ctx, id)
			if err != nil {
				return err
			}
			n, ok = min(len(rels), max(limit, 0)), true
			return nil
		}) // lossy by contract
		return n, ok
	}
	return v.g.OutDegreeBoundedByIDAsOf(id, limit, v.snap)
}

// OutDegreeByTypeBoundedByID counts id's live typed out-edges at this view's
// instant, capped at limit.
//
// On a graph with a storage backend it returns 0 and false: relType is an id
// of the in-memory engine's label registry, which the store does not use
// ([ErrBackendUnsupported] class, D567).
func (v *ReadView[N, W]) OutDegreeByTypeBoundedByID(id graph.NodeID, relType LabelID, limit int) (int, bool) {
	if v.g.bdata != nil {
		return 0, false
	}
	return v.g.OutDegreeByTypeBoundedByIDAsOf(id, relType, limit, v.snap)
}

// OutDegreeMatchingBoundedByID counts id's live out-edges whose far endpoint
// satisfies farOK at this view's instant, capped at limit.
func (v *ReadView[N, W]) OutDegreeMatchingBoundedByID(
	id graph.NodeID, relType LabelID, typed bool, limit int, farOK func(graph.NodeID) bool,
) (int, bool) {
	if v.g.bdata != nil {
		return 0, false // relType is an in-memory registry id (D567), as OutDegreeByTypeBoundedByID
	}
	return v.g.OutDegreeMatchingBoundedByIDAsOf(id, relType, typed, limit, farOK, v.snap)
}

// ── candidate structures: NOT yet versioned (rmp #2290, MVCC P4c) ────────────
//
// Each of these answers which objects a scan should consider, not what an
// object contains, and each reads the PRESENT. They are listed together, and
// separately from everything above, so the gap is a visible property of the
// type rather than something a reader has to reconstruct.

// AdjList returns the adjacency backend itself, UNBOUND from this view's
// instant.
//
// It is the escape hatch for the mapper, the configuration flags, and a bulk
// scan that needs the whole structure rather than one node — and every caller
// that reads TOPOLOGY through it owes the snapshot back by hand, using the
// adjacency's own as-of accessors ([adjlist.AdjList.EntryViewAsOf] and
// friends). Reading the current entry instead is not a stale answer, it is an
// isolation violation, and it is not hypothetical: the CSR pair build did
// exactly that and let a query observe an edge committed after its snapshot
// started, while filtering that same pair by liveness resolved AT the snapshot
// — so the pair belonged to no single instant at all (rmp #2293). It is now
// built with [csr.BuildFromAdjListAsOf], which resolves every entry at the
// reader's instant.
//
// Prefer the versioned single-node methods above whenever one node is enough;
// they cannot be got wrong this way.
func (v *ReadView[N, W]) AdjList() *adjlist.AdjList[N, W] { return v.g.AdjList() }

// IsTombstoned reports whether id was ABSENT at this view's instant.
//
// It is the negation of [Graph.NodeExistsAsOf], kept under the old name because
// every call site asks it that way round. It is versioned as of P4c
// (rmp #2290): a node created after this view started reads as absent, and one
// deleted after it reads as present — the tombstone bitmap alone can express
// neither.
//
// On a graph with a storage backend it reads the store; a failed read reports
// the node as tombstoned (lossy, D564).
func (v *ReadView[N, W]) IsTombstoned(id graph.NodeID) bool {
	return !v.Exists(id)
}

// Exists is [ReadView.IsTombstoned] the way round the question is usually
// asked.
func (v *ReadView[N, W]) Exists(id graph.NodeID) bool {
	if v.g.bdata != nil {
		return v.bExists(id)
	}
	return v.g.NodeExistsAsOf(id, v.snap)
}

// bExists is the lossy existence read of node id through the backend.
func (v *ReadView[N, W]) bExists(id graph.NodeID) bool {
	exists := false
	_ = v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) (err error) {
		exists, err = r.NodeExists(ctx, id)
		return err
	}) // lossy by contract
	return exists
}

// LiveNodeFilter returns the liveness predicate at this view's instant. On a
// graph with a storage backend the predicate reads the store (lossy, D564).
func (v *ReadView[N, W]) LiveNodeFilter() func(graph.NodeID) bool {
	if v.g.bdata != nil {
		return v.bExists
	}
	if v.snap == nil {
		return v.g.LiveNodeFilterStored()
	}
	snap := v.snap
	g := v.g
	return func(id graph.NodeID) bool { return g.NodeExistsAsOf(id, snap) }
}

// LiveOrder returns the CURRENT live node count.
//
// NOT versioned, and it is the one candidate structure that cannot simply be
// re-checked: it is a COUNT, so there is no object to verify it against. Its
// only uses are cardinality estimation, where an estimate is what is wanted,
// and the O(1) count pushdown — which [ReadView.LiveNodeCountExact] gates.
func (v *ReadView[N, W]) LiveOrder() uint64 { return v.g.LiveOrderStored() }

// LiveNodeCountExact returns the live node count and whether it is EXACT for
// this view's instant.
//
// It is exact when no node has been born or has died recently enough for this
// reader to disagree with the present, which is every read-only workload and
// every workload whose churn the reclaimer has caught up with. When it is not
// exact the caller must count by scanning, which is snapshot-correct because
// the scan itself is.
//
// Without this the O(1) count pushdown answers `MATCH (n) RETURN count(*)` from
// the present while every other clause of the same query answers from the
// snapshot.
//
// On a graph with a storage backend it returns 0 and false: the caller counts
// by scanning.
func (v *ReadView[N, W]) LiveNodeCountExact() (uint64, bool) {
	if v.g.bdata != nil {
		return 0, false
	}
	if !v.g.LiveCountExactAsOf(v.snap) {
		return 0, false
	}
	return v.g.LiveOrderStored(), true
}

// EdgeCreateCount returns the CURRENT per-pair CREATE multiplicity.
//
// IT IGNORES THIS VIEW'S INSTANT, and that is not an oversight: the counter is
// unversioned and belongs to no snapshot (rmp #2351). It is exposed here so a caller
// holding a view does not have to reach past it to the graph, NOT because the value
// is resolved at the view's instant. See [Graph.EdgeCreateCount] for what correlating
// it with anything costs. Not
// versioned.
func (v *ReadView[N, W]) EdgeCreateCount(src, dst N) int64 { return v.g.EdgeCreateCount(src, dst) }

// NodeIndex returns the label bitmap index, which is a candidate source read at
// the PRESENT and re-checked against the versioned label bags above.
func (v *ReadView[N, W]) NodeIndex() *label.Index { return v.g.NodeIndex() }

// IndexManager returns the secondary-index manager, a candidate source read at
// the PRESENT.
//
// # Its candidates are NOT re-checked against the property store
//
// This comment used to claim the opposite — that the candidates "ARE re-checked
// against the versioned property store, so a seek cannot return a node that did
// not match at the reader's instant" — and cited
// cypher.TestIndexSeek_SelfContradictionUnderConcurrentWrites as the measured
// evidence for it. The claim is false in BOTH directions, and the citation does
// not support it (rmp #2814).
//
// What the code actually does. A [github.com/FlavioCFOliveira/GoGraph/graph/index/hash.Index]
// takes no snapshot parameter and holds no per-version state; there is no
// property-side analogue of mvcc_index.go's label overlay. The only residual a
// property seek carries is the LABEL check that cypher's rewrite attaches
// (rmp #2423, exec.NewNodeByIndexSeekAdmitting) — the label half IS
// snapshot-correct, the property half is not re-checked at all. The single-key
// equality rewrite goes further and SUBSUMES the Selection it replaces, so the
// value predicate is dropped from the plan entirely; the range, prefix and
// intersection rewrites retain the original predicate as a residual Filter, which
// can remove a candidate the index over-reported but can never supply one it
// omitted.
//
// What that costs, measured at 5b7e930 with a hash index on (:L, s) over 512
// nodes, inside a transaction whose writes are applied to the graph but not yet
// to the index:
//
//	uncommitted SET moves s from "v7" to "zzz", seek the OLD key "v7":
//	    seek returns 1 — a row NO NODE CARRIES ANY MORE
//	the same, seek the NEW key "zzz":
//	    seek returns 0 — the row is LOST
//
// What the cited test does and does not establish. It seeks by an indexed
// property and then asserts the SAME property in a WHERE clause, so it can only
// ever catch a FABRICATED row — a self-contradiction has no way to notice a row
// that never arrived — and it drives every query through the read-only
// cypher.Engine.Run, never through an open write transaction. It therefore
// establishes that a COMMITTED concurrent write does not make a seek
// self-contradictory, which is a genuine and useful property. It establishes
// nothing about lost rows, and nothing about a transaction reading its own
// uncommitted writes.
//
// The mitigation in force is in the PLANNER, not here: cypher declines every
// property-index access path whose (label, property) the enclosing transaction
// has already dirtied (cypher.pendingIndexDelta), so such a read falls back to
// the scan+filter, which resolves through this view and is correct in both
// directions. Callers reaching the manager directly through this accessor get no
// such protection and must not assume one.
func (v *ReadView[N, W]) IndexManager() *index.Manager { return v.g.IndexManager() }

// ── immutable metadata ───────────────────────────────────────────────────────
//
// Registries and counters that are not per-object state and have no version.

// Registry returns the label registry.
func (v *ReadView[N, W]) Registry() *LabelRegistry { return v.g.Registry() }

// PropertyKeys returns the property-key registry.
func (v *ReadView[N, W]) PropertyKeys() *PropertyKeyRegistry { return v.g.PropertyKeys() }

// HasConstraints reports whether any schema constraint is registered.
func (v *ReadView[N, W]) HasConstraints() bool { return v.g.HasConstraints() }

// StoreConstraints returns the store-direct constraint declarations.
func (v *ReadView[N, W]) StoreConstraints() []StoreConstraint { return v.g.StoreConstraints() }

// TopoGeneration returns the topology epoch, which keys the derived caches.
func (v *ReadView[N, W]) TopoGeneration() uint64 { return v.g.TopoGeneration() }

// edgeHandlePropertyStreamer is satisfied by every instantiation of *ReadView
// and by nothing outside this package, because its method is unexported.
type edgeHandlePropertyStreamer interface {
	forEachEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, visit func(name string, v PropertyValue)) bool
}

// init registers the streaming by-handle read with internal/edgepropseam, the
// module-private route by which the Cypher engine reaches
// [ReadView.forEachEdgePropertyByHandleID] (rmp #2919).
func init() { edgepropseam.Register(forEachEdgePropertyByHandleAny) }

// slotRelTypeProber is satisfied by every instantiation of *ReadView and by
// nothing outside this package, because its method is unexported.
type slotRelTypeProber interface {
	slotCarriesRelType(srcID, dstID graph.NodeID, handle uint64, cell uint32, relType LabelID) bool
}

// inSourceReader is satisfied by every instantiation of *ReadView and by nothing
// outside this package, because its method is unexported.
type inSourceReader interface {
	anyInSource(dst graph.NodeID, sc *inedgeseam.Scratch, v inedgeseam.Visitor) bool
}

// init registers the in-edge source walk with internal/inedgeseam, the
// module-private route by which the Cypher engine's pattern evaluator reaches
// [ReadView.anyInSource] (rmp #3331).
func init() { inedgeseam.RegisterView(anyInSourceAny) }

// anyInSourceAny is the registered form of [ReadView.anyInSource]. view must be
// a *ReadView of any instantiation; anything else is a programming error and
// panics.
func anyInSourceAny(view any, dst graph.NodeID, sc *inedgeseam.Scratch, v inedgeseam.Visitor) bool {
	r, ok := view.(inSourceReader)
	if !ok {
		panic(fmt.Sprintf("lpg: anyInSource on %T, want *lpg.ReadView", view))
	}
	return r.anyInSource(dst, sc, v)
}

// anyInSource visits the distinct sources of the arcs into dst at this view's
// instant, excluding dst itself, until v stops the walk, and reports whether it
// did. The sources are exactly those [Graph.InNeighbourIDsAsOf] returns for this
// view's snapshot — the stored arcs for a nil snapshot, the snapshot's own view
// of the in-edge index otherwise — visited in no particular order and without
// building that list (rmp #3331).
//
// Safe for concurrent use with distinct sc values.
func (v *ReadView[N, W]) anyInSource(dst graph.NodeID, sc *inedgeseam.Scratch, vis inedgeseam.Visitor) bool {
	return inedgeseam.AnyInSourceAdj(v.g.adj, dst, v.visibleVerdict(), sc, vis)
}

// visibleVerdict returns this view's snapshot verdict for the adjacency's
// versioned reads, or nil when the view reads the stored state (a nil snapshot,
// or one that needs no walk), exactly as [Graph.EntryViewAsOf] and
// [Graph.InNeighbourIDsAsOf] decide. The closure is built once per view and
// cached ([ReadView.inVisible]), so a per-row read does not allocate it.
func (v *ReadView[N, W]) visibleVerdict() func(*commitInfo, uint64) bool {
	if _, _, walk := snapshotTimes(v.snap); !walk {
		return nil
	}
	visible := v.inVisible.Load()
	if visible == nil {
		// The times are read on every call, as [Graph.InNeighbourIDsAsOf] reads
		// them: a write context re-stamps the Snapshot its view points at.
		s := v.snap
		f := func(info *commitInfo, ts uint64) bool { return s.visible(info, ts, s.startTS, s.txID) }
		v.inVisible.CompareAndSwap(nil, &f)
		visible = v.inVisible.Load()
	}
	return *visible
}

// slotsToReader is satisfied by every instantiation of *ReadView and by nothing
// outside this package, because its method is unexported.
type slotsToReader interface {
	slotsTo(src, dst graph.NodeID, v inedgeseam.SlotVisitor) (bool, int)
}

// init registers the slot read with internal/inedgeseam, the module-private
// route by which the Cypher engine's pattern evaluator reaches
// [ReadView.slotsTo] (rmp #3340).
func init() { inedgeseam.RegisterViewSlots(slotsToAny) }

// slotsToAny is the registered form of [ReadView.slotsTo]. view must be a
// *ReadView of any instantiation; anything else is a programming error and
// panics.
func slotsToAny(view any, src, dst graph.NodeID, v inedgeseam.SlotVisitor) (bool, int) {
	r, ok := view.(slotsToReader)
	if !ok {
		panic(fmt.Sprintf("lpg: slotsTo on %T, want *lpg.ReadView", view))
	}
	return r.slotsTo(src, dst, v)
}

// slotsTo visits the slots of src's adjacency entry at this view's instant —
// the entry [ReadView.EntryView] returns — whose neighbour is dst, in ascending
// slot order, until vis stops, and reports whether it did and how many
// neighbour cells it read. A large entry is searched through its cached
// destination-ordered index rather than scanned (rmp #3340).
//
// Safe for concurrent use.
func (v *ReadView[N, W]) slotsTo(src, dst graph.NodeID, vis inedgeseam.SlotVisitor) (bool, int) {
	return inedgeseam.SlotsToAdj(v.g.adj, src, dst, v.visibleVerdict(), vis)
}

// init registers the per-slot type read with internal/reltypeseam, the
// module-private route by which the Cypher engine's pattern evaluator reaches
// [ReadView.slotCarriesRelType] (rmp #3310).
func init() { reltypeseam.Register(slotCarriesRelTypeAny) }

// slotCarriesRelTypeAny is the registered form of [ReadView.slotCarriesRelType].
// view must be a *ReadView of any instantiation; anything else is a programming
// error and panics.
func slotCarriesRelTypeAny(view any, srcID, dstID graph.NodeID, handle uint64, cell, relType uint32) bool {
	p, ok := view.(slotRelTypeProber)
	if !ok {
		panic(fmt.Sprintf("lpg: slotCarriesRelType on %T, want *lpg.ReadView", view))
	}
	return p.slotCarriesRelType(srcID, dstID, handle, cell, LabelID(relType))
}

// slotCarriesRelType reports whether the slot of srcID towards dstID whose
// stable handle is handle (0 for none) and whose label-column cell is cell —
// both read from one entry of srcID at this view's instant
// ([ReadView.EntryView]) — carries relType at this view's instant. It is
// [Graph.slotCarriesTypeAsOf], the rule MATCH's per-slot resolution and the
// typed-degree walk apply: the slot's by-handle record is authoritative, else
// its column, else the pair's overflow. It allocates nothing.
//
// Safe for concurrent use.
func (v *ReadView[N, W]) slotCarriesRelType(srcID, dstID graph.NodeID, handle uint64, cell uint32, relType LabelID) bool {
	return v.g.slotCarriesTypeAsOf(srcID, dstID, handle, cell, encodeSlotLabel(relType), relType, v.snap)
}

// init registers the per-handle cell read with internal/reltypeseam: the route
// by which the Cypher engine names the type of a relationship without a
// by-handle record from its own slot (rmp #3356).
func init() { reltypeseam.RegisterSlotCell(slotCellOfHandleAny) }

// slotCellReader is the per-handle cell read; *ReadView and *Graph implement
// it.
type slotCellReader interface {
	slotCellOfHandle(srcID, dstID graph.NodeID, handle uint64) (uint32, bool)
}

// slotCellOfHandleAny is the registered form of [ReadView.slotCellOfHandle] and
// [Graph.slotCellOfHandle]. view must be a *ReadView or a *Graph of any
// instantiation; anything else is a programming error and panics.
func slotCellOfHandleAny(view any, srcID, dstID graph.NodeID, handle uint64) (uint32, bool) {
	r, ok := view.(slotCellReader)
	if !ok {
		panic(fmt.Sprintf("lpg: slotCellOfHandle on %T, want *lpg.ReadView or *lpg.Graph", view))
	}
	return r.slotCellOfHandle(srcID, dstID, handle)
}

// slotCellOfHandle returns, at this view's instant, the label-column cell of
// the slot of srcID towards dstID carrying handle, and whether one does. It
// reuses the view's cached visibility verdict, so it allocates nothing.
//
// Safe for concurrent use.
func (v *ReadView[N, W]) slotCellOfHandle(srcID, dstID graph.NodeID, handle uint64) (uint32, bool) {
	if handle == 0 {
		return 0, false
	}
	if visible := v.visibleVerdict(); visible != nil {
		return v.g.adj.SlotLabelOfHandleVisible(srcID, dstID, handle, visible)
	}
	return v.g.adj.SlotLabelOfHandle(srcID, dstID, handle)
}

// slotCellOfHandle is [ReadView.slotCellOfHandle] on the stored state,
// uncommitted writes included, as the engine's write-path mutators read.
//
// Safe for concurrent use.
func (g *Graph[N, W]) slotCellOfHandle(srcID, dstID graph.NodeID, handle uint64) (uint32, bool) {
	return g.slotCellOfHandleAsOf(srcID, dstID, handle, nil)
}

// forEachEdgePropertyByHandleAny is the registered form of
// [ReadView.forEachEdgePropertyByHandleID]. view must be a *ReadView of any
// instantiation; anything else is a programming error and panics.
func forEachEdgePropertyByHandleAny(view any, srcID, dstID graph.NodeID, handle uint64, visit func(name string, v PropertyValue)) bool {
	s, ok := view.(edgeHandlePropertyStreamer)
	if !ok {
		panic(fmt.Sprintf("lpg: forEachEdgePropertyByHandleID on %T, want *lpg.ReadView", view))
	}
	return s.forEachEdgePropertyByHandleID(srcID, dstID, handle, visit)
}

// forEachEdgePropertyByHandleID invokes visit once per property of the
// relationship handle on (srcID, dstID) at this view's instant — the cells of
// its adjacency slot, by name — without building the map
// [ReadView.EdgePropertiesByHandleID] returns (rmp #2919). It reports whether a
// slot of srcID towards dstID carries handle; a nil visit only probes. A cell
// whose key id no longer resolves to a name is skipped, as the map form skips
// it. No lock is held across visit.
//
// Safe for concurrent use.
func (v *ReadView[N, W]) forEachEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, visit func(name string, v PropertyValue)) bool {
	ev := v.g.EntryViewAsOf(srcID, v.snap)
	if handle == 0 || len(ev.Handles) != len(ev.Neighbours) {
		return false
	}
	b := propsOf(ev.Aux)
	slot := slotOfHandle(b.hidxRef(), ev.Handles, handle)
	if slot < 0 || ev.Neighbours[slot] != dstID {
		return false
	}
	if visit == nil || b.none() || slot >= b.lenOrZero() {
		return true // found; no cell to visit
	}
	pk := v.g.pkeys
	b.forEachAt(slot, func(kid PropertyKeyID, pv PropertyValue) {
		if name, ok := pk.Resolve(kid); ok {
			visit(name, pv)
		}
	})
	return true
}
