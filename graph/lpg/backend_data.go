package lpg

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// ErrRelTypeImmutable is returned on a graph with a storage backend by the
// mutators that would change the type of an existing relationship
// ([Graph.SetEdgeLabel], [Graph.RemoveEdgeLabel], [Graph.SetEdgeLabelByHandle],
// [Graph.SetEdgeLabelByHandleID], [Graph.SetEdgeRelTypeAtSlotByID],
// [Graph.AddEdgeRelTypeOverflowByID] and their [WriteView] forms): the store
// fixes a relationship's type when it is created (D6b, D565). Re-asserting the
// type a relationship already has is not a change and succeeds.
var ErrRelTypeImmutable = errors.New("lpg: the type of an existing relationship cannot change on this storage backend")

// ErrBackendUnsupported is returned on a graph with a storage backend by a
// mutator whose addressing the store cannot express: the CREATE-ordinal forms
// ([Graph.SetEdgeLabelAt], [Graph.SetEdgePropertyAt], [Graph.RemoveEdgeInstance])
// and [Graph.AddEdgeHIfAbsent] with a handle no relationship of the pair has
// (the store assigns relationship ids itself). Nothing is written.
var ErrBackendUnsupported = errors.New("lpg: operation not supported by the graph's storage backend")

// NodeLabelsCtx returns the label names of the node keyed n, in unspecified
// order, nil when it has none or does not exist. On a graph with a storage
// backend it reads the newest committed state of the store and returns its
// read failures.
//
// Safe for concurrent use.
func (g *Graph[N, W]) NodeLabelsCtx(ctx context.Context, n N) ([]string, error) {
	if g.bdata == nil {
		return g.NodeLabels(n), nil
	}
	var out []string
	err := g.bdata.ReadData(ctx, nil, func(r BackendReader[N]) (err error) {
		out, err = bNodeLabels(ctx, r, n)
		return err
	})
	return out, err
}

// NodePropertiesCtx returns the properties of the node keyed n, nil when it
// has none or does not exist. Read failures as
// [Graph.NodeLabelsCtx].
//
// Safe for concurrent use.
func (g *Graph[N, W]) NodePropertiesCtx(ctx context.Context, n N) (map[string]PropertyValue, error) {
	if g.bdata == nil {
		return g.NodeProperties(n), nil
	}
	var out map[string]PropertyValue
	err := g.bdata.ReadData(ctx, nil, func(r BackendReader[N]) (err error) {
		out, err = bNodeProps(ctx, r, n)
		return err
	})
	return out, err
}

// NodePropertyCtx returns property key of the node keyed n and whether it is
// present. Read failures as [Graph.NodeLabelsCtx].
//
// Safe for concurrent use.
func (g *Graph[N, W]) NodePropertyCtx(ctx context.Context, n N, key string) (PropertyValue, bool, error) {
	if g.bdata == nil {
		v, ok := g.GetNodeProperty(n, key)
		return v, ok, nil
	}
	var (
		out PropertyValue
		ok  bool
	)
	err := g.bdata.ReadData(ctx, nil, func(r BackendReader[N]) (err error) {
		out, ok, err = bNodeProp(ctx, r, n, key)
		return err
	})
	return out, ok, err
}

// EdgePropertiesCtx returns the properties of the directed edge (src, dst),
// nil when it has none or does not exist; for parallel edges the union of
// their properties, a later relationship in traversal order winning a key: see
// [Graph.GetEdgeProperty] for that order.
// Read failures as [Graph.NodeLabelsCtx].
//
// Safe for concurrent use.
func (g *Graph[N, W]) EdgePropertiesCtx(ctx context.Context, src, dst N) (map[string]PropertyValue, error) {
	if g.bdata == nil {
		return g.EdgeProperties(src, dst), nil
	}
	var out map[string]PropertyValue
	err := g.bdata.ReadData(ctx, nil, func(r BackendReader[N]) error {
		s, d, ok, err := bPair(ctx, r, src, dst)
		if err != nil || !ok {
			return err
		}
		out, err = bPairProps(ctx, r, s, d)
		return err
	})
	return out, err
}

// EdgePropertyCtx returns property key of the directed edge (src, dst) as
// [Graph.EdgePropertiesCtx] coalesces it, and whether it is present.
//
// Safe for concurrent use.
func (g *Graph[N, W]) EdgePropertyCtx(ctx context.Context, src, dst N, key string) (PropertyValue, bool, error) {
	if g.bdata == nil {
		v, ok := g.GetEdgeProperty(src, dst, key)
		return v, ok, nil
	}
	m, err := g.EdgePropertiesCtx(ctx, src, dst)
	if err != nil {
		return PropertyValue{}, false, err
	}
	v, ok := m[key]
	return v, ok, nil
}

// bNodeLabels returns the labels of the node keyed n.
func bNodeLabels[N comparable](ctx context.Context, r BackendReader[N], n N) ([]string, error) {
	id, ok, err := r.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return nil, err
	}
	return r.NodeLabelsOf(ctx, id)
}

// bNodeProps returns the properties of the node keyed n.
func bNodeProps[N comparable](ctx context.Context, r BackendReader[N], n N) (map[string]PropertyValue, error) {
	id, ok, err := r.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return nil, err
	}
	return r.NodePropertiesOf(ctx, id)
}

// bNodeProp returns property key of the node keyed n.
func bNodeProp[N comparable](ctx context.Context, r BackendReader[N], n N, key string) (PropertyValue, bool, error) {
	id, ok, err := r.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return PropertyValue{}, false, err
	}
	return r.NodePropertyOf(ctx, id, key)
}

// bPair resolves both endpoint keys; ok is false when either is absent.
func bPair[N comparable](ctx context.Context, r BackendReader[N], src, dst N) (s, d graph.NodeID, ok bool, err error) {
	s, ok, err = r.NodeIDOf(ctx, src)
	if err != nil || !ok {
		return 0, 0, false, err
	}
	d, ok, err = r.NodeIDOf(ctx, dst)
	if err != nil || !ok {
		return 0, 0, false, err
	}
	return s, d, true, nil
}

// bPairLabels returns the distinct non-empty type names of the relationships
// from s to d, in first-seen order; nil when none.
func bPairLabels[N comparable](ctx context.Context, r BackendReader[N], s, d graph.NodeID) ([]string, error) {
	rels, err := r.RelsBetween(ctx, s, d)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rel := range rels {
		if rel.Type != "" && !slices.Contains(out, rel.Type) {
			out = append(out, rel.Type)
		}
	}
	return out, nil
}

// bPairProps returns the union of the properties of the relationships from s
// to d, a later relationship in traversal order winning a key; nil when none.
func bPairProps[N comparable](ctx context.Context, r BackendReader[N], s, d graph.NodeID) (map[string]PropertyValue, error) {
	rels, err := r.RelsBetween(ctx, s, d)
	if err != nil {
		return nil, err
	}
	var out map[string]PropertyValue
	for _, rel := range rels {
		m, err := r.RelPropertiesOf(ctx, rel.Handle)
		if err != nil {
			return nil, err
		}
		if len(m) == 0 {
			continue
		}
		if out == nil {
			out = make(map[string]PropertyValue, len(m))
		}
		for k, v := range m {
			out[k] = v
		}
	}
	return out, nil
}

// bRelByHandle returns the relationship handle from s to d.
func bRelByHandle[N comparable](ctx context.Context, r BackendReader[N], s, d graph.NodeID, handle uint64) (BackendRel, bool, error) {
	rels, err := r.RelsBetween(ctx, s, d)
	if err != nil {
		return BackendRel{}, false, err
	}
	for _, rel := range rels {
		if rel.Handle == handle {
			return rel, true, nil
		}
	}
	return BackendRel{}, false, nil
}

// bread runs fn on the backend reader for s: pv when it is one (a [ReadView]'s
// backend view), else the backend's reader of s. It returns fn's or the
// read's error; the lossy readers drop it.
func (g *Graph[N, W]) bread(s *Snapshot, pv any, fn func(ctx context.Context, r BackendReader[N]) error) error {
	ctx := context.Background()
	if r, ok := pv.(BackendReader[N]); ok {
		return fn(ctx, r)
	}
	return g.bdata.ReadData(ctx, s, func(r BackendReader[N]) error { return fn(ctx, r) })
}

// bInNeighbours returns the keys of the distinct nodes other than n holding a
// relationship into n, in traversal order.
func bInNeighbours[N comparable](ctx context.Context, r BackendReader[N], n N) ([]N, error) {
	id, ok, err := r.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return nil, err
	}
	rels, err := r.RelsTo(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []N
	seen := map[graph.NodeID]bool{id: true}
	for _, rel := range rels {
		if seen[rel.Source] {
			continue
		}
		seen[rel.Source] = true
		k, ok, err := r.NodeKeyOf(ctx, rel.Source)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, k)
		}
	}
	return out, nil
}

// bwPairRelsR is [bwPairRels] for a reader: the relationships from the node
// keyed src to the node keyed dst.
func bwPairRelsR[N comparable](ctx context.Context, r BackendReader[N], src, dst N) ([]BackendRel, error) {
	s, d, ok, err := bPair[N](ctx, r, src, dst)
	if err != nil || !ok {
		return nil, err
	}
	return r.RelsBetween(ctx, s, d)
}

// bLabels is the lossy label read of the node keyed n.
func (g *Graph[N, W]) bLabels(s *Snapshot, pv any, n N) []string {
	var out []string
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = bNodeLabels(ctx, r, n)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bLabelsByID is the lossy label read of node id.
func (g *Graph[N, W]) bLabelsByID(s *Snapshot, pv any, id graph.NodeID) []string {
	var out []string
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = r.NodeLabelsOf(ctx, id)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bProps is the lossy property read of the node keyed n.
func (g *Graph[N, W]) bProps(s *Snapshot, pv any, n N) map[string]PropertyValue {
	var out map[string]PropertyValue
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = bNodeProps(ctx, r, n)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bPropsByID is the lossy property read of node id.
func (g *Graph[N, W]) bPropsByID(s *Snapshot, pv any, id graph.NodeID) map[string]PropertyValue {
	var out map[string]PropertyValue
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = r.NodePropertiesOf(ctx, id)
		return err
	}) != nil {
		return nil
	}
	return out
}

// readerOf returns the backend reader for s without a call of the backend: pv when it is one, else
// the view that s, opened by BeginRead, holds. It returns false for any other s, which
// [Graph.bread] serves.
func readerOf[N comparable](s *Snapshot, pv any) (BackendReader[N], bool) {
	if pv == nil {
		if st, ok := s.BackendState().(interface{ SnapshotReader() any }); ok {
			pv = st.SnapshotReader()
		}
	}
	r, ok := pv.(BackendReader[N])
	return r, ok
}

// bProp is the lossy read of property key of the node keyed n.
func (g *Graph[N, W]) bProp(s *Snapshot, pv any, n N, key string) (PropertyValue, bool) {
	if r, isReader := readerOf[N](s, pv); isReader {
		// A view is at hand: no closure, and so nothing of this frame on the heap.
		v, found, err := bNodeProp(context.Background(), r, n, key)
		if err != nil {
			return PropertyValue{}, false
		}
		return v, found
	}
	var (
		out PropertyValue
		ok  bool
	)
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, ok, err = bNodeProp(ctx, r, n, key)
		return err
	}) != nil {
		return PropertyValue{}, false
	}
	return out, ok
}

// bPropByID is the lossy read of property key of node id.
func (g *Graph[N, W]) bPropByID(s *Snapshot, pv any, id graph.NodeID, key string) (PropertyValue, bool) {
	if r, isReader := readerOf[N](s, pv); isReader {
		v, found, err := r.NodePropertyOf(context.Background(), id, key)
		if err != nil {
			return PropertyValue{}, false
		}
		return v, found
	}
	var (
		out PropertyValue
		ok  bool
	)
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, ok, err = r.NodePropertyOf(ctx, id, key)
		return err
	}) != nil {
		return PropertyValue{}, false
	}
	return out, ok
}

// bVisitProps calls visit for each property of m.
func bVisitProps(m map[string]PropertyValue, visit func(name string, pv PropertyValue)) {
	for k, v := range m {
		visit(k, v)
	}
}

// bVisitLabels calls visit for each name of l.
func bVisitLabels(l []string, visit func(name string)) {
	for _, n := range l {
		visit(n)
	}
}

// bEdgeLabels is the lossy type read of the pair (src, dst).
func (g *Graph[N, W]) bEdgeLabels(s *Snapshot, pv any, src, dst N) []string {
	var out []string
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) error {
		sID, dID, ok, err := bPair(ctx, r, src, dst)
		if err != nil || !ok {
			return err
		}
		out, err = bPairLabels(ctx, r, sID, dID)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bEdgeLabelsByID is the lossy type read of the pair (srcID, dstID).
func (g *Graph[N, W]) bEdgeLabelsByID(s *Snapshot, pv any, srcID, dstID graph.NodeID) []string {
	var out []string
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = bPairLabels(ctx, r, srcID, dstID)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bEdgeProps is the lossy property read of the pair (src, dst).
func (g *Graph[N, W]) bEdgeProps(s *Snapshot, pv any, src, dst N) map[string]PropertyValue {
	var out map[string]PropertyValue
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) error {
		sID, dID, ok, err := bPair(ctx, r, src, dst)
		if err != nil || !ok {
			return err
		}
		out, err = bPairProps(ctx, r, sID, dID)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bEdgePropsByID is the lossy property read of the pair (srcID, dstID).
func (g *Graph[N, W]) bEdgePropsByID(s *Snapshot, pv any, srcID, dstID graph.NodeID) map[string]PropertyValue {
	var out map[string]PropertyValue
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		out, err = bPairProps(ctx, r, srcID, dstID)
		return err
	}) != nil {
		return nil
	}
	return out
}

// bRel is the lossy read of relationship handle between srcID and dstID, with
// its properties when withProps is set.
func (g *Graph[N, W]) bRel(s *Snapshot, pv any, srcID, dstID graph.NodeID, handle uint64, withProps bool) (BackendRel, map[string]PropertyValue, bool) {
	var (
		rel   BackendRel
		props map[string]PropertyValue
		found bool
	)
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) (err error) {
		rel, found, err = bRelByHandle(ctx, r, srcID, dstID, handle)
		if err != nil || !found || !withProps {
			return err
		}
		props, err = r.RelPropertiesOf(ctx, handle)
		return err
	}) != nil {
		return BackendRel{}, nil, false
	}
	return rel, props, found
}

// bRelKeyed is [Graph.bRel] for endpoints given by key.
func (g *Graph[N, W]) bRelKeyed(s *Snapshot, pv any, src, dst N, handle uint64, withProps bool) (BackendRel, map[string]PropertyValue, bool) {
	var (
		rel   BackendRel
		props map[string]PropertyValue
		found bool
	)
	if g.bread(s, pv, func(ctx context.Context, r BackendReader[N]) error {
		sID, dID, ok, err := bPair(ctx, r, src, dst)
		if err != nil || !ok {
			return err
		}
		rel, found, err = bRelByHandle(ctx, r, sID, dID, handle)
		if err != nil || !found || !withProps {
			return err
		}
		props, err = r.RelPropertiesOf(ctx, handle)
		return err
	}) != nil {
		return BackendRel{}, nil, false
	}
	return rel, props, found
}

// relLabels returns the label view of a relationship: its type, when it has
// one.
func relLabels(rel BackendRel, found bool) []string {
	if !found || rel.Type == "" {
		return nil
	}
	return []string{rel.Type}
}

// bw runs op as one implicit storage transaction of a direct mutator.
func (g *Graph[N, W]) bw(op func(ctx context.Context, w BackendWriter[N, W]) error) error {
	ctx := context.Background()
	return g.bdata.WriteImplicit(ctx, func(w BackendWriter[N, W]) error { return op(ctx, w) })
}

// edgePropOp is the operation of [Graph.AddEdgeLabeledWithProperty] on a
// backend. It is pooled per graph (Graph.edgeOps) and its fn is bound to run
// once, when the op is created, so a call passes a long-lived func value and
// a one-element property array to [BackendData.WriteImplicit] instead of
// allocating two closures and a []BackendProp (task 3530). An op belongs to
// one call between get and put; WriteImplicit may run fn more than once
// within that call, which run supports because it only reads the op.
type edgePropOp[N comparable, W any] struct {
	src, dst N
	w        W
	relType  string
	props    [1]BackendProp
	fn       func(BackendWriter[N, W]) error
}

// run creates the relationship the op describes.
func (o *edgePropOp[N, W]) run(w BackendWriter[N, W]) error {
	_, err := bwAddEdge(context.Background(), w, o.src, o.dst, o.w, o.relType, o.props[:])
	return err
}

// addEdgePropBackend is [Graph.AddEdgeLabeledWithProperty] on a backend: one
// implicit storage transaction creating the relationship with its property.
// [BackendWriter.CreateRel] reads the property slice during the call only, so
// the op is reused after WriteImplicit returns.
func (g *Graph[N, W]) addEdgePropBackend(src, dst N, w W, relType, key string, v PropertyValue) error {
	o, _ := g.edgeOps.Get().(*edgePropOp[N, W])
	if o == nil {
		o = new(edgePropOp[N, W])
		o.fn = o.run
	}
	o.src, o.dst, o.w, o.relType = src, dst, w, relType
	o.props[0] = BackendProp{Key: key, Value: v}
	err := g.bdata.WriteImplicit(context.Background(), o.fn)
	// Drop the references the op holds before pooling it: keys, weight and
	// property value belong to the caller.
	fn := o.fn
	*o = edgePropOp[N, W]{fn: fn}
	g.edgeOps.Put(o)
	return err
}

// writeChecker is the optional capability of a [BackendWriter] to refuse the name or the
// property of a write without writing. A mutator that creates a node before the write that
// names them asks it first, so that a simple refusal changes nothing (rmp #4102).
type writeChecker interface {
	CheckLabel(name string) error
	CheckRelType(name string) error
	CheckProperty(ctx context.Context, key string, v PropertyValue) error
}

// bwSetNodeLabel adds label name to the node keyed n, creating the node.
func bwSetNodeLabel[N comparable, W any](ctx context.Context, w BackendWriter[N, W], n N, name string) error {
	if c, ok := w.(writeChecker); ok {
		if err := c.CheckLabel(name); err != nil {
			return err
		}
	}
	id, err := w.MergeNode(ctx, n)
	if err != nil {
		return err
	}
	return w.AddLabel(ctx, id, name)
}

// bwAddNodeWith creates the node keyed n with labels and props and reports whether it did; false when
// a node has the key.
func bwAddNodeWith[N comparable, W any](ctx context.Context, w BackendWriter[N, W], n N, labels []string, props []Property) (bool, error) {
	if len(labels) > MaxNodeLabels {
		distinct := make(map[string]struct{}, len(labels))
		for _, l := range labels {
			distinct[l] = struct{}{}
		}
		if err := value.CheckLabelCount(len(distinct)); err != nil {
			return false, err
		}
	}
	if c, ok := w.(writeChecker); ok {
		for _, l := range labels {
			if err := c.CheckLabel(l); err != nil {
				return false, err
			}
		}
		for i := range props {
			if err := c.CheckProperty(ctx, props[i].Key, props[i].Value); err != nil {
				return false, err
			}
		}
	}
	_, created, err := w.CreateNode(ctx, n, labels, props)
	return created && err == nil, err
}

// bwRemoveNodeLabel removes label name from the node keyed n; a no-op when
// the node is absent.
func bwRemoveNodeLabel[N comparable, W any](ctx context.Context, w BackendWriter[N, W], n N, name string) error {
	id, ok, err := w.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return err
	}
	return w.RemoveLabel(ctx, id, name)
}

// bwSetNodeProperty sets property key of the node keyed n, creating the node.
func bwSetNodeProperty[N comparable, W any](ctx context.Context, w BackendWriter[N, W], n N, key string, v PropertyValue) error {
	if c, ok := w.(writeChecker); ok {
		if err := c.CheckProperty(ctx, key, v); err != nil {
			return err
		}
	}
	id, err := w.MergeNode(ctx, n)
	if err != nil {
		return err
	}
	return w.SetNodeProperty(ctx, id, key, v)
}

// bwDelNodeProperty removes property key of the node keyed n; a no-op when
// the node is absent.
func bwDelNodeProperty[N comparable, W any](ctx context.Context, w BackendWriter[N, W], n N, key string) error {
	id, ok, err := w.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return err
	}
	return w.RemoveNodeProperty(ctx, id, key)
}

// bwRemoveNode deletes the node keyed n; a no-op when it is absent.
func bwRemoveNode[N comparable, W any](ctx context.Context, w BackendWriter[N, W], n N) error {
	id, ok, err := w.NodeIDOf(ctx, n)
	if err != nil || !ok {
		return err
	}
	return w.DeleteNode(ctx, id)
}

// bwPairRels returns the relationships from src to dst; none when either
// endpoint is absent.
func bwPairRels[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N) ([]BackendRel, error) {
	s, d, ok, err := bPair[N](ctx, w, src, dst)
	if err != nil || !ok {
		return nil, err
	}
	return w.RelsBetween(ctx, s, d)
}

// bwSetEdgeProperty sets property key on every relationship from src to dst;
// a no-op when there is none.
func bwSetEdgeProperty[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, key string, v PropertyValue) error {
	rels, err := bwPairRels(ctx, w, src, dst)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if err := w.SetRelProperty(ctx, rel.Handle, key, v); err != nil {
			return err
		}
	}
	return nil
}

// bwDelEdgeProperty removes property key from every relationship from src to
// dst.
func bwDelEdgeProperty[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, key string) error {
	rels, err := bwPairRels(ctx, w, src, dst)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if err := w.RemoveRelProperty(ctx, rel.Handle, key); err != nil {
			return err
		}
	}
	return nil
}

// bwSetEdgeLabel re-asserts type name on the relationships from src to dst: a
// no-op when there is none, or when one has type name and none is without a
// type; [ErrRelTypeImmutable] otherwise, where the type would have to change.
func bwSetEdgeLabel[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, name string) error {
	rels, err := bwPairRels(ctx, w, src, dst)
	if err != nil {
		return err
	}
	has := len(rels) == 0
	for _, rel := range rels {
		switch rel.Type {
		case name:
			has = true
		case "":
			return fmt.Errorf("%w: relationship %d has no type, not %q", ErrRelTypeImmutable, rel.Handle, name)
		}
	}
	if !has {
		return fmt.Errorf("%w: none of the %d relationships of the pair has type %q", ErrRelTypeImmutable, len(rels), name)
	}
	return nil
}

// bwRemoveEdgeLabel refuses with [ErrRelTypeImmutable] when a relationship
// from src to dst has type name; a no-op otherwise.
func bwRemoveEdgeLabel[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, name string) error {
	rels, err := bwPairRels(ctx, w, src, dst)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if rel.Type == name {
			return fmt.Errorf("%w: relationship %d has type %q", ErrRelTypeImmutable, rel.Handle, name)
		}
	}
	return nil
}

// bwRelByHandleKeyed returns relationship handle from src to dst.
func bwRelByHandleKeyed[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, handle uint64) (BackendRel, bool, error) {
	s, d, ok, err := bPair[N](ctx, w, src, dst)
	if err != nil || !ok {
		return BackendRel{}, false, err
	}
	return bRelByHandle[N](ctx, w, s, d, handle)
}

// bwHandle returns relationship handle from src to dst, or an error wrapping
// [ErrEdgeHandleNotFound] when the pair has none (handle 0 included), as the
// in-memory by-handle writes refuse.
func bwHandle[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, handle uint64) (BackendRel, error) {
	rel, found, err := bwRelByHandleKeyed(ctx, w, src, dst, handle)
	if err != nil {
		return BackendRel{}, err
	}
	if !found || handle == 0 {
		return BackendRel{}, fmt.Errorf("%w: handle %d", ErrEdgeHandleNotFound, handle)
	}
	return rel, nil
}

// bwHandleID is [bwHandle] for endpoints given by id.
func bwHandleID[N comparable, W any](ctx context.Context, w BackendWriter[N, W], srcID, dstID graph.NodeID, handle uint64) (BackendRel, error) {
	rel, found, err := bRelByHandle[N](ctx, w, srcID, dstID, handle)
	if err != nil {
		return BackendRel{}, err
	}
	if !found || handle == 0 {
		return BackendRel{}, fmt.Errorf("%w: handle %d", ErrEdgeHandleNotFound, handle)
	}
	return rel, nil
}

// bwSetRelLabel re-asserts type name on rel: [ErrRelTypeImmutable] when it has
// another; a no-op when rel was not found.
func bwSetRelLabel(rel BackendRel, found bool, name string) error {
	if found && rel.Type != name {
		return fmt.Errorf("%w: relationship %d has type %q, not %q", ErrRelTypeImmutable, rel.Handle, rel.Type, name)
	}
	return nil
}

// bwAddEdge creates both endpoints when missing and a relationship of relType
// from src to dst with props, and returns its handle.
func bwAddEdge[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, wt W, relType string, props []BackendProp) (uint64, error) {
	if c, ok := w.(writeChecker); ok {
		if err := c.CheckRelType(relType); err != nil {
			return 0, err
		}
		for i := range props {
			if err := c.CheckProperty(ctx, props[i].Key, props[i].Value); err != nil {
				return 0, err
			}
		}
	}
	s, err := w.MergeNode(ctx, src)
	if err != nil {
		return 0, err
	}
	d, err := w.MergeNode(ctx, dst)
	if err != nil {
		return 0, err
	}
	return w.CreateRel(ctx, s, d, wt, relType, props)
}

// bwAddEdgeHIfAbsent is [Graph.AddEdgeHIfAbsent] on a backend: handle 0 adds
// an edge; a handle the pair already has is a no-op; any other handle cannot
// be chosen by the caller ([ErrBackendUnsupported]).
func bwAddEdgeHIfAbsent[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, wt W, handle uint64) (bool, error) {
	if handle == 0 {
		_, err := bwAddEdge(ctx, w, src, dst, wt, "", nil)
		return err == nil, err
	}
	_, found, err := bwRelByHandleKeyed(ctx, w, src, dst, handle)
	if err != nil {
		return false, err
	}
	if found {
		return false, nil
	}
	return false, fmt.Errorf("%w: AddEdgeHIfAbsent with handle %d (the store assigns relationship ids)", ErrBackendUnsupported, handle)
}

// bwRemoveEdgeByHandle deletes relationship handle from src to dst (the first
// one for handle 0) and reports whether one was deleted.
func bwRemoveEdgeByHandle[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src, dst N, handle uint64) (bool, error) {
	rels, err := bwPairRels(ctx, w, src, dst)
	if err != nil {
		return false, err
	}
	for _, rel := range rels {
		if handle == 0 || rel.Handle == handle {
			return true, w.DeleteRel(ctx, rel.Handle)
		}
	}
	return false, nil
}

// bwRemoveAllEdgesFrom deletes every outgoing relationship of src.
func bwRemoveAllEdgesFrom[N comparable, W any](ctx context.Context, w BackendWriter[N, W], src N) error {
	id, ok, err := w.NodeIDOf(ctx, src)
	if err != nil || !ok {
		return err
	}
	rels, err := w.RelsFrom(ctx, id)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if err := w.DeleteRel(ctx, rel.Handle); err != nil {
			return err
		}
	}
	return nil
}

// bwClearRelProperties removes every property of relationship rel — the
// per-instance metadata [Graph.RemoveEdgeInstanceByHandle] discards.
func bwClearRelProperties[N comparable, W any](ctx context.Context, w BackendWriter[N, W], rel uint64) error {
	m, err := w.RelPropertiesOf(ctx, rel)
	if err != nil {
		return err
	}
	for k := range m {
		if err := w.RemoveRelProperty(ctx, rel, k); err != nil {
			return err
		}
	}
	return nil
}

// unsupportedAt is the refusal of the CREATE-ordinal forms on a backend.
func unsupportedAt(op string) error {
	return fmt.Errorf("%w: %s addresses an edge by CREATE ordinal", ErrBackendUnsupported, op)
}

// backendWriteTx is the storage transaction a [WriteTx] carries on a graph
// with a storage backend. tx is the [BackendTx]; err is the failure that
// opened, doomed ([backendWriteTx.doom]) or ended it, reported by
// [WriteTx.Err]. It is driven by one goroutine, like the WriteTx.
type backendWriteTx struct {
	tx      BackendTxInfo
	err     error
	abandon bool
	ended   bool
}

// doom records err, after which the transaction can only roll back: every
// later write through it and its end are refused with err, the end rolls it
// back, and [WriteTx.Err] reports err. Two failures of a write do so:
//
//   - one that left a part of the write in the transaction ([Graph.bwTx]): the
//     part must not commit, whether or not the caller handled the error
//     (docs/isolation-design.md §8.1, rmp #4102);
//   - any one of a [WriteView] primitive that reports a bool and so cannot
//     return it (RemoveEdge, RemoveEdgeByHandle, RemoveAllEdgesFrom): otherwise
//     the transaction would commit without the write, unreported (rmp #2354;
//     task 3488).
//
// A nil b (a direct write, its own transaction) or a nil err records nothing;
// the first failure is kept.
func (b *backendWriteTx) doom(err error) {
	if b != nil && err != nil && b.err == nil && !b.ended {
		b.err = err
	}
}

// writer returns the BackendTx of b, or nil when b has none.
func writerOf[N comparable, W any](b *backendWriteTx) BackendTx[N, W] {
	if b == nil || b.tx == nil {
		return nil
	}
	t, _ := b.tx.(BackendTx[N, W])
	return t
}

// bwTx runs op on the transaction of b, or as one implicit transaction when b
// is nil (the zero [WriteTx]). A transaction that failed to open, is doomed, or
// has ended, refuses with its error.
//
// op is one write of the caller and can be several writes of the storage
// transaction, each whole or refused for itself. When op fails, or panics, after
// the first change of them, its part of a write dooms the transaction
// ([backendWriteTx.doom]) with an error wrapping [paged.ErrWriteFailed] and that of
// op, as one storage write that stops half-way does. One refused before any change leaves it usable.
func (g *Graph[N, W]) bwTx(b *backendWriteTx, op func(ctx context.Context, w BackendWriter[N, W]) error) error {
	if b == nil {
		return g.bw(op)
	}
	if b.err != nil {
		return b.err
	}
	t := writerOf[N, W](b)
	if b.ended || t == nil {
		return errBackendTxEnded
	}
	c, counts := t.(changeCounter)
	var before uint64
	if counts {
		before = c.Writes()
	}
	failed := errWritePanic // the outcome unless op returns
	defer func() {
		// A backend that does not count its changes may hold some.
		if failed != nil && (!counts || c.Writes() != before) {
			b.doom(fmt.Errorf("%w: %w", paged.ErrWriteFailed, failed))
		}
	}()
	failed = op(context.Background(), t)
	return failed
}

// changeCounter is the optional capability of a [BackendTx] to count the changes
// it has made: one refused write leaves the number as it was.
type changeCounter interface{ Writes() uint64 }

// errWritePanic dooms a transaction in which a write panicked half-way.
var errWritePanic = errors.New("lpg: a write of the transaction panicked")

// errBackendTxEnded refuses a write through a [WriteTx] whose storage
// transaction has ended.
var errBackendTxEnded = errors.New("lpg: the write transaction has ended")

// bBegin opens a storage transaction for a [WriteTx]; a failure is carried by
// the result and refuses every use of it.
func (g *Graph[N, W]) bBegin(ctx context.Context) *backendWriteTx {
	t, err := g.bdata.BeginWrite(ctx)
	if err != nil {
		return &backendWriteTx{err: err}
	}
	return &backendWriteTx{tx: t}
}

// bEnd ends b: it commits unless b was abandoned or doomed ([backendWriteTx.doom])
// or failErr is non-nil, and rolls back otherwise. It returns the commit timestamp and the first error.
// A second end does nothing.
func (b *backendWriteTx) bEnd(ctx context.Context, failErr error) (uint64, error) {
	if b == nil || b.ended || b.tx == nil {
		if b != nil {
			return 0, b.err
		}
		return 0, nil
	}
	b.ended = true
	if failErr == nil && b.err != nil {
		failErr = b.err // doomed by a void primitive's failure (doom)
	}
	if failErr != nil || b.abandon {
		if err := b.tx.Rollback(context.WithoutCancel(ctx)); err != nil {
			b.err = err
			return 0, errors.Join(failErr, err)
		}
		return 0, failErr
	}
	ts, err := b.tx.Commit(ctx)
	if err != nil {
		b.err = err
	}
	return ts, err
}

// bApply runs fn in one storage transaction and ends it: committed when fn
// returns nil and the transaction was not abandoned, rolled back otherwise —
// on a panic too, which then continues. durable, when non-nil, runs after fn
// and before the commit; its failure rolls the transaction back.
func (g *Graph[N, W]) bApply(ctx context.Context, fn func(WriteTx) error, durable func() error) (ts uint64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	b := g.bBegin(ctx)
	if b.err != nil {
		return 0, b.err
	}
	done := false
	defer func() {
		if !done {
			_, _ = b.bEnd(ctx, errImplicitPanic) // the panic in flight is the outcome
		}
	}()
	err = fn(WriteTx{b: b})
	if err == nil {
		err = b.err // doomed: there is nothing to make durable
	}
	if err == nil && durable != nil && !b.abandon {
		err = durable()
	}
	done = true
	if err != nil {
		_, rerr := b.bEnd(ctx, err)
		return 0, rerr
	}
	return b.bEnd(ctx, nil)
}

// bScalars is the lossy multi-key scalar read of node id: out[i] and
// present[i] receive keys[i]'s value.
func (g *Graph[N, W]) bScalars(s *Snapshot, pv any, id graph.NodeID, keys []string, out []PropertyScalar, present []bool) {
	m := g.bPropsByID(s, pv, id)
	for i, k := range keys {
		v, ok := m[k]
		if ok {
			out[i], present[i] = ScalarOf(v), true
		} else {
			out[i], present[i] = PropertyScalar{}, false
		}
	}
}

// bInUse is the lossy read of the labels (props false) or property keys
// (props true) in use at the newest committed state; non-nil, empty on a
// storage failure.
func (g *Graph[N, W]) bInUse(props bool) []string {
	var out []string
	err := g.bread(nil, nil, func(ctx context.Context, r BackendReader[N]) (err error) {
		if props {
			out, err = r.PropertyKeysInUse(ctx)
		} else {
			out, err = r.LabelsInUse(ctx)
		}
		return err
	})
	if err != nil || out == nil {
		return []string{}
	}
	return out
}

// errImplicitPanic reports an implicit storage write whose function panicked;
// the panic is re-raised after the transaction is rolled back.
var errImplicitPanic = errors.New("lpg: direct write panicked")
