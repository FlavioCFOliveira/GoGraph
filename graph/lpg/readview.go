package lpg

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// HasNodeLabel reports whether n carried the named label at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasNodeLabel(n N, name string) bool {

	return slices.Contains(v.g.bLabels(v.snap, v.paged, n), name)

}

// HasNodeLabelByID is [ReadView.HasNodeLabel] keyed by NodeID.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasNodeLabelByID(id graph.NodeID, name string) bool {

	return slices.Contains(v.g.bLabelsByID(v.snap, v.paged, id), name)

}

// NodeLabels returns n's label names at this view's instant, in unspecified
// order.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodeLabels(n N) []string {

	return v.g.bLabels(v.snap, v.paged, n)

}

// NodeLabelsByID is [ReadView.NodeLabels] keyed by NodeID.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodeLabelsByID(id graph.NodeID) []string {

	return v.g.bLabelsByID(v.snap, v.paged, id)

}

// ForEachNodeLabelByID streams id's label names at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) ForEachNodeLabelByID(id graph.NodeID, visit func(name string)) {

	bVisitLabels(v.g.bLabelsByID(v.snap, v.paged, id), visit)

}

// NodeProperties returns n's properties at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodeProperties(n N) map[string]PropertyValue {

	return v.g.bProps(v.snap, v.paged, n)

}

// GetNodeProperty returns the value n carried under key at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) GetNodeProperty(n N, key string) (PropertyValue, bool) {

	return v.g.bProp(v.snap, v.paged, n, key)

}

// NodePropertyByID is [ReadView.GetNodeProperty] keyed by NodeID.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyByID(id graph.NodeID, key string) (PropertyValue, bool) {

	return v.g.bPropByID(v.snap, v.paged, id, key)

}

// NodePropertyScalarByID is [Graph.NodePropertyScalarByIDAsOf] at this view's
// instant: [ReadView.NodePropertyByID] without boxing a scalar value.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyScalarByID(id graph.NodeID, key string) (PropertyScalar, bool) {

	pv, ok := v.g.bPropByID(v.snap, v.paged, id, key)
	if !ok {
		return PropertyScalar{}, false
	}
	return ScalarOf(pv), true

}

// NodePropertyScalarsByID is [Graph.NodePropertyScalarsByIDAsOf] at this view's
// instant: several properties of id in one call, each exactly what
// [ReadView.NodePropertyScalarByID] returns for it.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertyScalarsByID(id graph.NodeID, keys []string, out []PropertyScalar, present []bool) {

	v.g.bScalars(v.snap, v.paged, id, keys, out, present)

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
func (v *ReadView[N, W]) nodePropertyScalarHinted(id graph.NodeID, keys []string, _ *scalarseam.Hint) (PropertyScalar, bool) {

	pv, ok := v.g.bPropByID(v.snap, v.paged, id, keys[0])
	if !ok {
		return PropertyScalar{}, false
	}
	return ScalarOf(pv), true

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
func (v *ReadView[N, W]) nodePropertyScalarsHinted(id graph.NodeID, keys []string, _ *scalarseam.Hint, out []PropertyScalar, present []bool) {

	v.g.bScalars(v.snap, v.paged, id, keys, out, present)

}

// NodePropertiesByIDFunc streams id's properties at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) NodePropertiesByIDFunc(id graph.NodeID, visit func(name string, pv PropertyValue)) {

	bVisitProps(v.g.bPropsByID(v.snap, v.paged, id), visit)

}

// EdgeLabels returns the pair's derived relationship-type union at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabels(src, dst N) []string {

	return v.g.bEdgeLabels(v.snap, v.paged, src, dst)

}

// EdgeLabelsByID is [ReadView.EdgeLabels] keyed by NodeIDs.
//
// For a high-degree source the pair's slots are found through the view's slot
// index instead of a scan of every slot; the answer is identical.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsByID(srcID, dstID graph.NodeID) []string {

	return v.g.bEdgeLabelsByID(v.snap, v.paged, srcID, dstID)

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

	bVisitLabels(v.g.bEdgeLabelsByID(v.snap, v.paged, srcID, dstID), visit)

}

// HasEdgeLabel reports whether the pair carried the named type at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasEdgeLabel(src, dst N, name string) bool {

	return slices.Contains(v.g.bEdgeLabels(v.snap, v.paged, src, dst), name)

}

// EdgeLabelsAt returns the by-ordinal instance's types at this view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsAt(_, _ N, _ int64) []string {

	return nil

}

// EdgeLabelsByHandle returns the by-handle instance's types at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsByHandle(src, dst N, handle uint64) []string {

	rel, _, found := v.g.bRelKeyed(v.snap, v.paged, src, dst, handle, false)
	return relLabels(rel, found)

}

// EdgeLabelsByHandleID is [ReadView.EdgeLabelsByHandle] keyed by NodeIDs.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeLabelsByHandleID(srcID, dstID graph.NodeID, handle uint64) []string {

	rel, _, found := v.g.bRel(v.snap, v.paged, srcID, dstID, handle, false)
	return relLabels(rel, found)

}

// HasEdgeHandleLabelRecordByID reports whether a handle-keyed type record
// existed for the slot at this view's instant, which is the precedence question
// that decides whether a slot is handle-typed or column-typed.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) HasEdgeHandleLabelRecordByID(srcID, dstID graph.NodeID, handle uint64) bool {

	rel, _, found := v.g.bRel(v.snap, v.paged, srcID, dstID, handle, false)
	return found && rel.Type != ""

}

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

	return v.g.bEdgeProps(v.snap, v.paged, src, dst)

}

// ForEachEdgeProperty streams the pair's coalesced properties at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) ForEachEdgeProperty(src, dst N, visit func(name string, pv PropertyValue)) {

	bVisitProps(v.g.bEdgeProps(v.snap, v.paged, src, dst), visit)

}

// GetEdgeProperty returns the pair's coalesced value under key at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) GetEdgeProperty(src, dst N, key string) (PropertyValue, bool) {

	pv, ok := v.g.bEdgeProps(v.snap, v.paged, src, dst)[key]
	return pv, ok

}

// EdgeHasProperty reports storage presence of a non-null-mapping value at this
// view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgeHasProperty(src, dst N, key string) bool {

	_, ok := v.g.bEdgeProps(v.snap, v.paged, src, dst)[key]
	return ok

}

// EdgePropertiesAt returns the by-ordinal instance's properties at this view's
// instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertiesAt(_, _ N, _ int64) map[string]PropertyValue {

	return nil

}

// EdgePropertiesByHandle returns the by-handle instance's properties at this
// view's instant.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertiesByHandle(src, dst N, handle uint64) map[string]PropertyValue {

	_, props, _ := v.g.bRelKeyed(v.snap, v.paged, src, dst, handle, true)
	return props

}

// EdgePropertyByHandle returns the by-handle instance's value under key at this
// view's instant, without materialising the instance's whole property map.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertyByHandle(src, dst N, handle uint64, key string) (PropertyValue, bool) {

	_, props, _ := v.g.bRelKeyed(v.snap, v.paged, src, dst, handle, true)
	pv, ok := props[key]
	return pv, ok

}

// EdgePropertiesByHandleID is [ReadView.EdgePropertiesByHandle] keyed by
// NodeIDs.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (v *ReadView[N, W]) EdgePropertiesByHandleID(srcID, dstID graph.NodeID, handle uint64) map[string]PropertyValue {

	_, props, _ := v.g.bRel(v.snap, v.paged, srcID, dstID, handle, true)
	return props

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

	return true // the store may hold relationship properties; never skip the read

}

// EntryView returns every column of id's adjacency entry at this view's
// instant, resolved from ONE entry so the columns are mutually consistent.
//
// On a graph with a storage backend it returns the zero EntryView: the store
// keeps no adjacency entry of that shape ([ErrBackendUnsupported] class, D567);
// read relationships through the backend reader ([ReadView.Paged]).
func (v *ReadView[N, W]) EntryView(_ graph.NodeID) adjlist.EntryView[W] {

	return adjlist.EntryView[W]{}

}

// InNeighbours returns the keys of the distinct nodes holding an edge into n at
// this view's instant, excluding n itself, in [graph.Mapper.Walk] order. Keys
// the Mapper can no longer resolve are skipped. See [Graph.InNeighbourIDsAsOf].
//
// On a graph with a storage backend it reads the store, in traversal order,
// and is lossy: a storage failure yields the empty result (D564).
func (v *ReadView[N, W]) InNeighbours(n N) []N {

	var out []N
	if v.g.bread(v.snap, v.paged, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = bInNeighbours(ctx, r, n)
		return err
	}) != nil {
		return nil
	}
	return out

}

// HasInNeighbour reports whether any node held an edge into n at this view's
// instant, n itself excluded. See [Graph.HasInNeighbourAsOf]. On a graph with
// a storage backend it reads the store and is lossy (D564).
func (v *ReadView[N, W]) HasInNeighbour(n N) bool {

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

// OutDegree returns how many outgoing edge slots n had at this view's instant,
// counting parallel edges and self-loops, or zero when n is unknown. On a
// graph with a storage backend it counts n's outgoing relationships in the
// store and is lossy (D564).
func (v *ReadView[N, W]) OutDegree(n N) int {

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

// HasEdge reports whether a directed edge existed at this view's instant. On a
// graph with a storage backend it reads the store and is lossy (D564).
func (v *ReadView[N, W]) HasEdge(src, dst N) bool {

	_, ok := v.bFirstRel(func(ctx context.Context, r BackendReader[N]) ([]BackendRel, error) {
		return bwPairRelsR(ctx, r, src, dst)
	})
	return ok

}

// HasEdgeByID is [ReadView.HasEdge] keyed by NodeIDs.
func (v *ReadView[N, W]) HasEdgeByID(srcID, dstID graph.NodeID) bool {

	_, ok := v.bFirstRel(func(ctx context.Context, r BackendReader[N]) ([]BackendRel, error) {
		return r.RelsBetween(ctx, srcID, dstID)
	})
	return ok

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
func (v *ReadView[N, W]) EdgeWeight(_, _ N) (W, bool) {

	var zero W
	return zero, false

}

// FirstEdgeHandle returns the first matching slot's stable handle at this
// view's instant.
//
// On a graph with a storage backend the handle is the first relationship id
// from src to dst in the store (lossy, D564).
func (v *ReadView[N, W]) FirstEdgeHandle(src, dst N) (uint64, bool) {

	rel, ok := v.bFirstRel(func(ctx context.Context, r BackendReader[N]) ([]BackendRel, error) {
		return bwPairRelsR(ctx, r, src, dst)
	})
	return rel.Handle, ok

}

// OutDegreeBoundedByID counts id's live out-edges at this view's instant,
// capped at limit.
//
// On a graph with a storage backend it counts id's outgoing relationships in
// the store, capped at limit; ok is false when id does not exist or the read
// failed (lossy, D564).
func (v *ReadView[N, W]) OutDegreeBoundedByID(id graph.NodeID, limit int) (int, bool) {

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

// OutDegreeByTypeBoundedByID counts id's live typed out-edges at this view's
// instant, capped at limit.
//
// On a graph with a storage backend it returns 0 and false: relType is a
// label-registry id, which the store does not use
// ([ErrBackendUnsupported] class, D567).
func (v *ReadView[N, W]) OutDegreeByTypeBoundedByID(_ graph.NodeID, _ LabelID, _ int) (int, bool) {

	return 0, false

}

// OutDegreeMatchingBoundedByID counts id's live out-edges whose far endpoint
// satisfies farOK at this view's instant, capped at limit.
func (v *ReadView[N, W]) OutDegreeMatchingBoundedByID(
	_ graph.NodeID, _ LabelID, _ bool, _ int, _ func(graph.NodeID) bool,
) (int, bool) {

	return 0, false // relType is an in-memory registry id (D567), as OutDegreeByTypeBoundedByID

}

// Exists is [ReadView.IsTombstoned] the way round the question is usually
// asked.
func (v *ReadView[N, W]) Exists(id graph.NodeID) bool {

	return v.bExists(id)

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

	return v.bExists

}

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

	return 0, false

}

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
