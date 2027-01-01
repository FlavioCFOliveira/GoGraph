package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Writer returns g's write surface bound to transaction tx.
//
// It allocates nothing.
func (g *Graph[N, W]) Writer(tx WriteTx) WriteView[N, W] {
	return WriteView[N, W]{g: g, b: tx.b}
}

// Tx returns the transaction this view carries.
func (wv WriteView[N, W]) Tx() WriteTx { return WriteTx{b: wv.b} }

// NoteConstraintTouch records that this transaction made a write to the node
// keyed n that a declared constraint covers. The store checks its constraints
// inside the transaction, so it records nothing and always returns nil.
func (wv WriteView[N, W]) NoteConstraintTouch(_ N) error {

	return nil // the store checks its constraints inside the transaction

}

// NoteConstraintTouchByID is [WriteView.NoteConstraintTouch] for a node given
// by id: it records nothing and always returns nil.
func (wv WriteView[N, W]) NoteConstraintTouchByID(_ graph.NodeID) error {

	return nil // the store checks its constraints inside the transaction

}

// AddNode is [Graph.AddNode] inside this view's transaction, or as one implicit
// storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) AddNode(n N) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := w.MergeNode(ctx, n)
		return err
	})

}

// AddNodeWith creates the node keyed n with labels and props when no node has that key, inside this
// view's transaction, or as one implicit storage transaction over the zero [WriteTx]. It reports
// whether it created the node. When a node has the key it does what [WriteView.AddNode] does: it
// changes nothing, neither the labels nor the properties of that node, and reports false with a nil error.
//
// The node is written once. [WriteView.AddNode] followed by [WriteView.SetNodeLabel] and
// [WriteView.SetNodeProperty] gives the same node, but writes it again in each call. A repeated label
// counts once, and a repeated property key keeps its last value.
//
// These errors are returned before anything is written, and leave the transaction usable: an error
// wrapping [ErrTokenTooLong] for a long label or property key, one wrapping [ErrTooManyLabels] for more
// than [MaxNodeLabels] labels, the refusal of a value that cannot be stored, and that of the
// [SchemaValidator] of the graph. A value that another node holds under a UNIQUE constraint is an
// *index.ConstraintError. It is found when part of the node is written, so inside a transaction it dooms
// the transaction, as does a failure of the storage: every later write is refused and the end rolls it back.
// NOT NULL and property-type constraints are checked by the commit.
//
// labels and props are read during the call only. AddNodeWith follows the concurrency contract of
// WriteView: calls on one transaction are made by one goroutine, and with the zero [WriteTx] it is safe
// for concurrent use.
func (wv WriteView[N, W]) AddNodeWith(n N, labels []string, props []Property) (bool, error) {

	var created bool
	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		created, err = bwAddNodeWith(ctx, w, n, labels, props)
		return err
	})
	return created && err == nil, err

}

// RemoveNode is [Graph.RemoveNode] inside this view's transaction, or as one
// implicit storage transaction over the zero [WriteTx]. It reports true with a
// nil error when the write succeeded, which includes the no-op on an absent
// node, and false with the write's error otherwise.
func (wv WriteView[N, W]) RemoveNode(n N) (bool, error) {

	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error { return bwRemoveNode(ctx, w, n) })
	return err == nil, err

}

// Revive is [Graph.Revive] inside this view's transaction, or as one implicit
// storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) Revive(n N) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := w.MergeNode(ctx, n)
		return err
	})

}

// SetNodeLabel is [Graph.SetNodeLabel] inside this view's transaction, or as
// one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) SetNodeLabel(n N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeLabel(ctx, w, n, name)
	})

}

// RemoveNodeLabel is [Graph.RemoveNodeLabel] inside this view's transaction, or
// as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) RemoveNodeLabel(n N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveNodeLabel(ctx, w, n, name)
	})

}

// SetNodeProperty is [Graph.SetNodeProperty] inside this view's transaction, or
// as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) SetNodeProperty(n N, key string, value PropertyValue) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeProperty(ctx, w, n, key, value)
	})

}

// DelNodeProperty is [Graph.DelNodeProperty] inside this view's transaction, or
// as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) DelNodeProperty(n N, key string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelNodeProperty(ctx, w, n, key)
	})

}

// AddEdge creates the nodes keyed src and dst when missing and an untyped
// relationship from src to dst with weight w, inside this view's transaction,
// or as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) AddEdge(src, dst N, w W) error {

	wt := w
	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwAddEdge(ctx, w, src, dst, wt, "", nil)
		return err
	})

}

// AddEdgeLabeledWithProperty is [Graph.AddEdgeLabeledWithProperty] inside this
// view's transaction, or as one implicit storage transaction over the zero
// [WriteTx].
func (wv WriteView[N, W]) AddEdgeLabeledWithProperty(src, dst N, w W, relType, key string, value PropertyValue) error {

	wt := w
	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwAddEdge(ctx, w, src, dst, wt, relType, []BackendProp{{Key: key, Value: value}})
		return err
	})

}

// AddEdgeH is [Graph.AddEdgeH] inside this view's transaction, or as one
// implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) AddEdgeH(src, dst N, w W) (uint64, error) {

	wt := w
	var h uint64
	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		h, err = bwAddEdge(ctx, w, src, dst, wt, "", nil)
		return err
	})
	if err != nil {
		return 0, err
	}
	return h, nil

}

// AddEdgeHIfAbsent is [Graph.AddEdgeHIfAbsent] inside this view's transaction,
// or as one implicit storage transaction over the zero [WriteTx].
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (wv WriteView[N, W]) AddEdgeHIfAbsent(src, dst N, w W, handle uint64) (bool, error) {

	wt := w
	var ins bool
	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		ins, err = bwAddEdgeHIfAbsent(ctx, w, src, dst, wt, handle)
		return err
	})
	return ins && err == nil, err

}

// RemoveEdge is [Graph.RemoveEdge] inside this view's transaction, or as one
// implicit storage transaction over the zero [WriteTx]. It reports whether the
// write succeeded. On a failure inside a transaction the failure dooms the
// transaction: every later write through it is refused, its end rolls it back,
// and [WriteTx.Err] reports the failure. Over the zero [WriteTx] the failed
// implicit write changed nothing. True includes the no-op when the pair has no
// relationship.
func (wv WriteView[N, W]) RemoveEdge(src, dst N) bool {

	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwRemoveEdgeByHandle(ctx, w, src, dst, 0)
		return err
	})
	wv.b.doom(err)
	return err == nil

}

// RemoveEdgeByHandle is [Graph.RemoveEdgeByHandle] inside this view's
// transaction, or as one implicit storage transaction over the zero [WriteTx].
// It reports true only when a relationship was deleted. A failure is handled as
// [WriteView.RemoveEdge] handles it.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (wv WriteView[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) bool {

	var removed bool
	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		removed, err = bwRemoveEdgeByHandle(ctx, w, src, dst, handle)
		return err
	})
	wv.b.doom(err)
	return err == nil && removed

}

// RemoveAllEdgesFrom is [Graph.RemoveAllEdgesFrom] inside this view's
// transaction, or as one implicit storage transaction over the zero [WriteTx].
// It reports whether the write succeeded. On a failure inside a transaction the
// failure dooms the transaction: every later write through it is refused, its
// end rolls it back, and [WriteTx.Err] reports the failure. Over the zero
// [WriteTx] the failed implicit write changed nothing.
func (wv WriteView[N, W]) RemoveAllEdgesFrom(src N) bool {

	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error { return bwRemoveAllEdgesFrom(ctx, w, src) })
	wv.b.doom(err)
	return err == nil

}

// SetEdgeLabel is [Graph.SetEdgeLabel] inside this view's transaction, or as
// one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) SetEdgeLabel(src, dst N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeLabel(ctx, w, src, dst, name)
	})

}

// RemoveEdgeLabel is [Graph.RemoveEdgeLabel] inside this view's transaction, or
// as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) RemoveEdgeLabel(src, dst N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveEdgeLabel(ctx, w, src, dst, name)
	})

}

// SetEdgeProperty is [Graph.SetEdgeProperty] inside this view's transaction, or
// as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) SetEdgeProperty(src, dst N, key string, value PropertyValue) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeProperty(ctx, w, src, dst, key, value)
	})

}

// DelEdgeProperty is [Graph.DelEdgeProperty] inside this view's transaction, or
// as one implicit storage transaction over the zero [WriteTx].
func (wv WriteView[N, W]) DelEdgeProperty(src, dst N, key string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelEdgeProperty(ctx, w, src, dst, key)
	})

}

// SetEdgeLabelAt is [Graph.SetEdgeLabelAt]: it returns an error wrapping
// [ErrBackendUnsupported] and changes nothing.
func (wv WriteView[N, W]) SetEdgeLabelAt(_, _ N, _ int64, _ string) error {

	return unsupportedAt("SetEdgeLabelAt")

}

// SetEdgePropertyAt is [Graph.SetEdgePropertyAt]: it returns an error wrapping
// [ErrBackendUnsupported] and changes nothing.
func (wv WriteView[N, W]) SetEdgePropertyAt(_, _ N, _ int64, _ string, _ PropertyValue) error {

	return unsupportedAt("SetEdgePropertyAt")

}

// RemoveEdgeInstance is [Graph.RemoveEdgeInstance]: it returns an error
// wrapping [ErrBackendUnsupported] and changes nothing.
func (wv WriteView[N, W]) RemoveEdgeInstance(_, _ N, _ int64) error {

	return unsupportedAt("RemoveEdgeInstance")

}

// SetEdgeLabelByHandle is [Graph.SetEdgeLabelByHandle] inside this view's
// transaction, or as one implicit storage transaction over the zero [WriteTx].
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (wv WriteView[N, W]) SetEdgeLabelByHandle(src, dst N, handle uint64, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		rel, err := bwHandle(ctx, w, src, dst, handle)
		if err != nil {
			return err
		}
		return bwSetRelLabel(rel, true, name)
	})

}

// SetEdgePropertyByHandle is [Graph.SetEdgePropertyByHandle] inside this view's
// transaction, or as one implicit storage transaction over the zero [WriteTx].
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (wv WriteView[N, W]) SetEdgePropertyByHandle(src, dst N, handle uint64, key string, value PropertyValue) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.SetRelProperty(ctx, handle, key, value)
	})

}

// DelEdgePropertyByHandle is [Graph.DelEdgePropertyByHandle] inside this view's
// transaction, or as one implicit storage transaction over the zero [WriteTx].
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (wv WriteView[N, W]) DelEdgePropertyByHandle(src, dst N, handle uint64, key string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.RemoveRelProperty(ctx, handle, key)
	})

}

// RemoveEdgeInstanceByHandle is [Graph.RemoveEdgeInstanceByHandle] inside this
// view's transaction, or as one implicit storage transaction over the zero
// [WriteTx].
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (wv WriteView[N, W]) RemoveEdgeInstanceByHandle(src, dst N, handle uint64) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return bwClearRelProperties(ctx, w, handle)
	})

}
