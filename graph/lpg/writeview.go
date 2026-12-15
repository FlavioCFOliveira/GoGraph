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

// NoteConstraintTouch records that this transaction made a write to n that could
// INTRODUCE a property-existence violation — a property removal, a label gain, a
// node creation — and reports the write-write conflict it hit, or nil.
//
// # Why an embedder must call this, and only sometimes
//
// Conflict detection here is per SUBSTORE, so two transactions writing DIFFERENT
// substores of one node never meet. A NOT NULL constraint binds a label to a
// property — two substores — so write skew across them committed a state violating
// the declared invariant while neither transaction violated it on its own snapshot
// (rmp #2353). This is the seam that makes such a pair collide: both halves stamp
// the same per-node slot, so the second one to arrive is refused.
//
// CALL IT ONLY FOR WRITES A DECLARED CONSTRAINT ACTUALLY COVERS. The stamp is
// node-granular — every reference engine's granularity for this, because
// PostgreSQL and InnoDB version the whole row and Memgraph the whole vertex — and
// node granularity conflicts more than substore granularity does. Applying it to
// every write would raise the conflict rate for the majority of workloads, which
// declare no constraint and cannot suffer the anomaly at all. cypher calls it
// only under a schema declaring an existence or uniqueness constraint, and there
// only for a node creation or for an effective write of a label or property key
// some constraint names (rmp #3008).
//
// The conflict is RECORDED on the transaction as well as returned, so a caller that
// cannot report one still dooms the transaction and commit refuses to publish it;
// see [WriteTx.Err]. A view carrying no transaction, or a key that was never
// interned, is a no-op returning nil.
func (wv WriteView[N, W]) NoteConstraintTouch(_ N) error {

	return nil // the store checks its constraints inside the transaction

}

// NoteConstraintTouchByID is [WriteView.NoteConstraintTouch] for a node named by
// its id. It exists for commit-time constraint validation, which knows the nodes a
// transaction touched by id (rmp #2936).
func (wv WriteView[N, W]) NoteConstraintTouchByID(_ graph.NodeID) error {

	return nil // the store checks its constraints inside the transaction

}

// AddNode is [Graph.AddNode] inside this view's transaction.
func (wv WriteView[N, W]) AddNode(n N) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := w.MergeNode(ctx, n)
		return err
	})

}

// RemoveNode is [Graph.RemoveNode] inside this view's transaction.
//
// It reports whether the removal was ADMITTED, as [WriteView.RemoveEdge],
// [WriteView.RemoveEdgeByHandle] and [WriteView.RemoveAllEdgesFrom] already do:
// FALSE means this transaction hit a write-write conflict on the node — its
// existence record, its properties, its labels or its adjacency — and the node
// was NOT retired.
//
// A caller that journals an inverse MUST gate the journal entry on it, and must
// gate any side-effect COUNTER on it too. An inverse recorded for a retirement
// that never happened revives a node the conflicting peer went on to delete for
// real, and the revival restores no labels and no properties — the peer's commit
// removed them — so what comes back is a BARE node that no transaction ever
// created, alive in the present with no life record (rmp #2726, the node mirror
// of rmp #2694 and rmp #2725). The counter must move with the journal entry
// because the inverse's DecrNodesRemoved is what reverses the increment.
//
// TRUE does not mean a node was taken out: a removal of an already-tombstoned or
// never-interned key is admitted and retires nothing, and reports true. The
// caller's own presence probe answers that; this answers only whether the write
// was ADMITTED — the same reading [WriteView.RemoveEdge] takes.
//
// The error is the refusal behind a FALSE, and nil with a TRUE. Inside a
// transaction it is the conflict the transaction recorded on itself
// ([WriteTx.Err]); the transaction is doomed whether or not the caller acts on
// it. Over the zero [WriteTx] it is the direct write's refusal, wrapping
// [ErrDirectWriteConflict] (rmp #2947), and the call changed nothing. The
// (bool, error) result is a breaking change: RemoveNode used to return only the
// bool.
func (wv WriteView[N, W]) RemoveNode(n N) (bool, error) {

	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error { return bwRemoveNode(ctx, w, n) })
	return err == nil, err

}

// Revive is [Graph.Revive] inside this view's transaction. It returns nil inside
// a transaction, whose refusal is recorded on the transaction ([WriteTx.Err]),
// and over the zero [WriteTx] the refusal of the direct write, wrapping
// [ErrDirectWriteConflict] (rmp #2947, audit F6). The error return is a breaking
// change: Revive used to return nothing.
func (wv WriteView[N, W]) Revive(n N) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := w.MergeNode(ctx, n)
		return err
	})

}

// SetNodeLabel is [Graph.SetNodeLabel] inside this view's transaction.
func (wv WriteView[N, W]) SetNodeLabel(n N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeLabel(ctx, w, n, name)
	})

}

// RemoveNodeLabel is [Graph.RemoveNodeLabel] inside this view's transaction. It refuses an over-long token
// with [ErrTokenTooLong] and changes nothing (rmp #2748); the error return is a
// breaking change.
func (wv WriteView[N, W]) RemoveNodeLabel(n N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveNodeLabel(ctx, w, n, name)
	})

}

// SetNodeProperty is [Graph.SetNodeProperty] inside this view's transaction.
func (wv WriteView[N, W]) SetNodeProperty(n N, key string, value PropertyValue) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeProperty(ctx, w, n, key, value)
	})

}

// DelNodeProperty is [Graph.DelNodeProperty] inside this view's transaction. It refuses an over-long token
// with [ErrTokenTooLong] and changes nothing (rmp #2748); the error return is a
// breaking change.
func (wv WriteView[N, W]) DelNodeProperty(n N, key string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelNodeProperty(ctx, w, n, key)
	})

}

// AddEdge is [Graph.AddEdge] inside this view's transaction.
func (wv WriteView[N, W]) AddEdge(src, dst N, w W) error {

	wt := w
	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwAddEdge(ctx, w, src, dst, wt, "", nil)
		return err
	})

}

// AddEdgeLabeledWithProperty is [Graph.AddEdgeLabeledWithProperty] inside this
// view's transaction.
func (wv WriteView[N, W]) AddEdgeLabeledWithProperty(src, dst N, w W, relType, key string, value PropertyValue) error {

	wt := w
	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwAddEdge(ctx, w, src, dst, wt, relType, []BackendProp{{Key: key, Value: value}})
		return err
	})

}

// AddEdgeH is [Graph.AddEdgeH] inside this view's transaction.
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

// AddEdgeHIfAbsent is [Graph.AddEdgeHIfAbsent] inside this view's transaction.
func (wv WriteView[N, W]) AddEdgeHIfAbsent(src, dst N, w W, handle uint64) (bool, error) {

	wt := w
	var ins bool
	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		ins, err = bwAddEdgeHIfAbsent(ctx, w, src, dst, wt, handle)
		return err
	})
	return ins && err == nil, err

}

// RemoveEdge is [Graph.RemoveEdge] inside this view's transaction.
//
// It reports whether the removal was APPLIED, as
// [WriteView.RemoveAllEdgesFrom] and [WriteView.RemoveEdgeByHandle] already do:
// FALSE means this transaction hit a write-write conflict and nothing was
// mutated. A caller that journals an inverse MUST gate the journal entry on it —
// an inverse recorded for a removal that never happened re-adds an arc the
// conflicting peer still owns, and once that peer has rolled its own arc back the
// inverse leaves an arc no transaction ever created (rmp #2725, the per-edge
// mirror of rmp #2694).
//
// TRUE does not mean an arc was taken out: a removal of an absent edge applies
// and removes nothing, and reports true. The caller's presence probe answers
// that; this answers only whether the write was ADMITTED. The two siblings
// differ here — both fold "nothing to remove" into their false — so a caller
// switching between them must read each contract rather than assume it.
//
// A view over the zero [WriteTx] reports FALSE when the removal was refused with
// [ErrDirectWriteConflict] (rmp #2947), in which case it changed nothing.
func (wv WriteView[N, W]) RemoveEdge(src, dst N) bool {

	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwRemoveEdgeByHandle(ctx, w, src, dst, 0)
		return err
	})
	wv.b.doom(err)
	return err == nil

}

// RemoveEdgeByHandle is [Graph.RemoveEdgeByHandle] inside this view's
// transaction.
//
// A view over the zero [WriteTx] reports FALSE for a direct-write refusal, as
// [WriteView.RemoveEdge] does.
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
// transaction.
//
// It reports whether the removal was APPLIED, exactly as
// [WriteView.RemoveEdgeByHandle] does: FALSE means this transaction hit a
// write-write conflict and nothing was mutated. A caller that journals an inverse
// MUST gate the journal entry on it — an inverse recorded for a removal that
// never happened re-creates an arc the conflicting peer still owns (rmp #2694).
//
// A view over the zero [WriteTx] reports FALSE for a direct-write refusal, as
// [WriteView.RemoveEdge] does.
func (wv WriteView[N, W]) RemoveAllEdgesFrom(src N) bool {

	err := wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error { return bwRemoveAllEdgesFrom(ctx, w, src) })
	wv.b.doom(err)
	return err == nil

}

// SetEdgeLabel is [Graph.SetEdgeLabel] inside this view's transaction. The error return is a
// breaking change (rmp #2748).
func (wv WriteView[N, W]) SetEdgeLabel(src, dst N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeLabel(ctx, w, src, dst, name)
	})

}

// RemoveEdgeLabel is [Graph.RemoveEdgeLabel] inside this view's transaction. It refuses an over-long token
// with [ErrTokenTooLong] and changes nothing (rmp #2748); the error return is a
// breaking change.
func (wv WriteView[N, W]) RemoveEdgeLabel(src, dst N, name string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveEdgeLabel(ctx, w, src, dst, name)
	})

}

// SetEdgeProperty is [Graph.SetEdgeProperty] inside this view's transaction.
func (wv WriteView[N, W]) SetEdgeProperty(src, dst N, key string, value PropertyValue) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeProperty(ctx, w, src, dst, key, value)
	})

}

// DelEdgeProperty is [Graph.DelEdgeProperty] inside this view's transaction. It refuses an over-long token
// with [ErrTokenTooLong] and changes nothing (rmp #2748); the error return is a
// breaking change.
func (wv WriteView[N, W]) DelEdgeProperty(src, dst N, key string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelEdgeProperty(ctx, w, src, dst, key)
	})

}

// SetEdgeLabelAt is [Graph.SetEdgeLabelAt] inside this view's transaction. The error return is a
// breaking change (rmp #2748).
func (wv WriteView[N, W]) SetEdgeLabelAt(_, _ N, _ int64, _ string) error {

	return unsupportedAt("SetEdgeLabelAt")

}

// SetEdgePropertyAt is [Graph.SetEdgePropertyAt] inside this view's transaction.
func (wv WriteView[N, W]) SetEdgePropertyAt(_, _ N, _ int64, _ string, _ PropertyValue) error {

	return unsupportedAt("SetEdgePropertyAt")

}

// RemoveEdgeInstance is [Graph.RemoveEdgeInstance] inside this view's
// transaction.
//
// It returns nil inside a transaction, whose refusal is recorded on the
// transaction ([WriteTx.Err]), and over the zero [WriteTx] the refusal of the
// direct write, wrapping [ErrDirectWriteConflict] (rmp #2947). The error return
// is a breaking change: RemoveEdgeInstance used to return nothing.
func (wv WriteView[N, W]) RemoveEdgeInstance(_, _ N, _ int64) error {

	return unsupportedAt("RemoveEdgeInstance")

}

// SetEdgeLabelByHandle is [Graph.SetEdgeLabelByHandle] inside this view's
// transaction. The error return is a
// breaking change (rmp #2748).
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
// transaction.
func (wv WriteView[N, W]) SetEdgePropertyByHandle(src, dst N, handle uint64, key string, value PropertyValue) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.SetRelProperty(ctx, handle, key, value)
	})

}

// DelEdgePropertyByHandle is [Graph.DelEdgePropertyByHandle] inside this view's
// transaction. It refuses an over-long token
// with [ErrTokenTooLong] and changes nothing (rmp #2748); the error return is a
// breaking change. It refuses with an error wrapping [ErrEdgeHandleNotFound],
// changing nothing, when no slot of src towards dst carries handle.
func (wv WriteView[N, W]) DelEdgePropertyByHandle(src, dst N, handle uint64, key string) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.RemoveRelProperty(ctx, handle, key)
	})

}

// RemoveEdgeInstanceByHandle is [Graph.RemoveEdgeInstanceByHandle] inside this
// view's transaction.
//
// Inside a transaction a conflict refusal is recorded on the transaction
// ([WriteTx.Err]) and the call returns nil; over the zero [WriteTx] it returns
// the direct write's refusal, as [WriteView.RemoveEdgeInstance] does. Either
// way it refuses with an error wrapping [ErrEdgeHandleNotFound], changing
// nothing, when no slot of src towards dst carries handle. The error return is
// a breaking change: RemoveEdgeInstanceByHandle used to return nothing.
func (wv WriteView[N, W]) RemoveEdgeInstanceByHandle(src, dst N, handle uint64) error {

	return wv.g.bwTx(wv.b, func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return bwClearRelProperties(ctx, w, handle)
	})

}
