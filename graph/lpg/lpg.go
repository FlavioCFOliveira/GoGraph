package lpg

import (
	"context"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ApplyVersioned runs fn as one storage write transaction: the transaction
// commits when fn returns nil and is rolled back, leaving nothing, when fn
// returns an error, calls [WriteTx.Abandon], or panics (the panic then
// continues to the caller). fn's error is returned; otherwise the commit's
// error is returned. When fn returns nil after a write that failed half-way, the
// transaction is rolled back too and that write's error is returned
// ([WriteTx.Err]).
//
// fn writes through the [WriteTx] it is handed ([Graph.Writer]); a direct
// mutator called inside fn is not part of the transaction but an implicit
// transaction of its own.
//
// Safe for concurrent use from any number of goroutines.
func (g *Graph[N, W]) ApplyVersioned(fn func(WriteTx) error) error {
	defer metrics.Time("graph.lpg.ApplyVersioned").Stop()

	_, err := g.bApply(context.Background(), fn, nil)
	return err

}

// ApplyDurable runs apply as one storage write transaction, then durable,
// then commits the transaction only when both returned nil. It is the bracket
// of the durable store's commit
// ([github.com/FlavioCFOliveira/GoGraph/store/txn.Tx.Commit]).
//
// Outcomes:
//
//   - apply returned an error: the transaction is rolled back, durable is
//     not called, and apply's error is returned;
//   - apply returned nil after a write that failed half-way ([WriteTx.Err]): the
//     same, with the error of that write;
//   - apply abandoned the transaction ([WriteTx.Abandon]) and returned nil:
//     the transaction is rolled back, durable is not called, and nil is
//     returned;
//   - durable returned an error: the transaction is rolled back and durable's
//     error is returned;
//   - both returned nil: the transaction commits, durably through the store's
//     own log, and the commit's error is returned;
//   - apply or durable panicked: the transaction is rolled back and the panic
//     continues to the caller.
//
// apply runs once. ctx is checked on entry, when its error is returned and
// nothing runs, and bounds the opening and the commit of the transaction.
//
// Safe for concurrent use from any number of goroutines.
func (g *Graph[N, W]) ApplyDurable(ctx context.Context, apply func(WriteTx) error, durable func() error) error {
	defer metrics.Time("graph.lpg.ApplyDurable").Stop()

	_, err := g.bApply(ctx, apply, durable)
	return err

}

// BeginVersionedTx opens a storage write transaction that outlives a single
// statement, for a caller that runs several statements as one transaction
// (the Cypher engine's explicit transaction, cypher.Engine.BeginTx).
//
// Every write made through the returned value ([Graph.Writer],
// [Graph.ApplyInVersionedTx]) belongs to that transaction.
// [Graph.EndVersionedTx] commits it, or rolls it back when it was abandoned or
// doomed, so its writes become visible together or not at all. A failure to
// open the transaction is reported by [WriteTx.Err] and refuses every write
// through the returned value.
//
// The caller must end the returned transaction with exactly one call to
// [Graph.EndVersionedTx] on every exit path, a panic included: an open
// transaction holds its writes and its snapshot until it ends.
//
// Safe for concurrent use from any number of goroutines.
func (g *Graph[N, W]) BeginVersionedTx() WriteTx {

	return WriteTx{b: g.bBegin(context.Background())}

}

// ApplyInVersionedTx runs fn as tx, a transaction opened with
// [Graph.BeginVersionedTx]: it is the per-statement step of a multi-statement
// transaction. Nothing commits when fn returns; [Graph.EndVersionedTx] commits
// the transaction once. fn's error is returned and does not end tx: the writes that
// fn completed before it stay in tx, whose caller decides, unless a write failed
// half-way ([WriteTx.Err]).
//
// When ctx is already done, fn does not run and ctx's error is returned; tx
// remains open and usable.
//
// Safe for concurrent use; each goroutine must pass its own transaction.
func (g *Graph[N, W]) ApplyInVersionedTx(ctx context.Context, tx WriteTx, fn func(WriteTx) error) error {

	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(tx)

}

// endVersionedTxInstant is [Graph.EndVersionedTx] reporting the commit
// timestamp, or zero when the transaction committed nothing or failed. It
// exists for [Session], which records that instant as its read floor.
func (g *Graph[N, W]) endVersionedTxInstant(tx WriteTx) uint64 {

	// A commit failure is kept on tx.b and reported by WriteTx.Err.
	ts, _ := tx.b.bEnd(context.Background(), nil)
	return ts

}

// applyVersionedInstant is [Graph.ApplyVersionedCtx] reporting the commit
// timestamp, or zero when the transaction committed nothing or failed. It
// exists for [Session], which records that instant as its read floor.
func (g *Graph[N, W]) applyVersionedInstant(ctx context.Context, fn func(WriteTx) error) (ts uint64, err error) {
	defer metrics.Time("graph.lpg.ApplyVersionedCtx").Stop()

	return g.bApply(ctx, fn, nil)

}

// ApplyAtomicallyTx runs fn as one storage write transaction, exactly as
// [Graph.ApplyVersioned] does: it commits when fn returns nil and is rolled
// back, leaving nothing, otherwise.
//
// Safe for concurrent use from any number of goroutines.
func (g *Graph[N, W]) ApplyAtomicallyTx(fn func(WriteTx) error) error {

	_, err := g.bApply(context.Background(), fn, nil)
	return err

}

// ValidateNode enforces the installed validator's whole-node invariants
// against the current, complete label and property set of the node keyed n.
// It is the node-finalisation hook: a caller building a node (one
// [Graph.AddNode], then any number of [Graph.SetNodeLabel] and
// [Graph.SetNodeProperty] calls) invokes ValidateNode once the node is fully
// populated, to reject a node that violates a required-property constraint
// the per-value check of [Graph.SetNodeProperty] cannot detect.
//
// Per-property typing is checked when a property is written, because a single
// value can be judged in isolation; required-property existence cannot, since
// a node receives its label before the property the label requires (CREATE
// (:User {email:'a@b'}) sets the User label before the email property).
//
// ValidateNode returns nil when no validator is installed, when the installed
// validator does not implement [NodeValidator], or when the node satisfies
// every whole-node invariant. An absent node reads as no labels and no
// properties. It returns the store's read failures. It does not mutate the
// graph; on a non-nil return the caller rolls back or discards the node.
//
// ValidateNode is safe for concurrent use. The labels and the properties are
// two reads of the newest committed state, so a writer committing to the same
// node between them can make them disagree. Build a node to completion before
// finalising it.
func (g *Graph[N, W]) ValidateNode(n N) error {
	v := g.Validator()
	if v == nil {
		return nil
	}
	nv, ok := v.(NodeValidator)
	if !ok {
		return nil
	}

	// A storage-backed graph: the node lives in the store, not in the
	// in-memory mapper (which would answer "never interned" and skip the
	// check). An absent node reads as no labels and no properties, which
	// requires nothing (3476 FINDING: ValidateNode on a paged graph
	// reported every node clean).
	ctx := context.Background()
	labels, err := g.NodeLabelsCtx(ctx, n)
	if err != nil {
		return err
	}
	props, err := g.NodePropertiesCtx(ctx, n)
	if err != nil {
		return err
	}
	if props == nil {
		props = map[string]PropertyValue{}
	}
	return nv.ValidateNode(labels, props)

}

// AddNode creates the node keyed n when no node has that key; it is a no-op
// otherwise. It runs as one implicit storage transaction (see the package
// documentation) and returns the store's error; callers must propagate it.
func (g *Graph[N, W]) AddNode(n N) error {

	return g.backend.AddNode(n)

}

// Revive creates the node keyed n when no node has that key; it is a no-op
// otherwise. A node it creates has no labels and no properties.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. Revive is safe for concurrent use.
func (g *Graph[N, W]) Revive(n N) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := w.MergeNode(ctx, n)
		return err
	})

}

// AddEdge creates the nodes keyed src and dst when missing and a relationship
// of the engine's default type (paged.DefaultRelType) from src to dst with
// weight w. A repeated (src, dst) creates a parallel relationship. It runs as
// one implicit storage transaction (see the package documentation) and
// returns the store's error; callers must propagate it.
func (g *Graph[N, W]) AddEdge(src, dst N, w W) error {

	return g.backend.AddEdge(src, dst, w)

}

// AddEdgeLabeled creates the nodes keyed src and dst when missing and a
// relationship of type relType from src to dst with weight w. A repeated
// (src, dst) creates a parallel relationship. The type is fixed at creation:
// [Graph.SetEdgeLabel] cannot change it.
//
// A relationship type longer than [MaxTokenLen] bytes is refused with an
// error wrapping [ErrTokenTooLong], and nothing is written.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. AddEdgeLabeled is safe for concurrent use.
func (g *Graph[N, W]) AddEdgeLabeled(src, dst N, w W, relType string) error {

	wt := w
	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwAddEdge(ctx, w, src, dst, wt, relType, nil)
		return err
	})

}

// AddEdgeLabeledWithProperty is [Graph.AddEdgeLabeled] that also sets
// property key to value on the new relationship, in the same implicit storage
// transaction. If the installed [SchemaValidator] rejects the value, the
// error is returned and nothing is written.
//
// AddEdgeLabeledWithProperty is safe for concurrent use.
func (g *Graph[N, W]) AddEdgeLabeledWithProperty(src, dst N, w W, relType, key string, value PropertyValue) error {

	return g.addEdgePropBackend(src, dst, w, relType, key, value)

}

// AddEdgeH creates the nodes keyed src and dst when missing and an untyped
// relationship from src to dst with weight w, and returns its handle: the
// relationship id the store assigned, non-zero. The handle names the
// relationship in the by-handle methods ([Graph.SetEdgePropertyByHandle],
// [Graph.RemoveEdgeByHandle]) independently of its parallel siblings.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error, with a zero handle.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) AddEdgeH(src, dst N, w W) (handle uint64, err error) {

	wt := w
	err = g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		handle, err = bwAddEdge(ctx, w, src, dst, wt, "", nil)
		return err
	})
	if err != nil {
		return 0, err
	}
	return handle, nil

}

// RemoveEdge deletes one relationship from src to dst, the first in traversal
// order; it is a no-op when there is none.
//
// That order is fixed within a snapshot, and is not the order of creation: v0.19.0 deleted the
// oldest of several relationships. The one it deletes is not the one whose value
// [Graph.GetEdgeProperty] prefers, which is the last. To delete a certain one use
// [Graph.RemoveEdgeByHandle].
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) RemoveEdge(src, dst N) error {

	return g.backend.RemoveEdge(src, dst)

}

// RemoveEdgeByHandle deletes the relationship from src to dst whose handle is
// handle, leaving its parallel siblings intact, and reports whether one was
// deleted. A handle of 0 deletes the first relationship from src to dst in
// traversal order. It reports false when none matched: an absent endpoint, a
// handle the pair does not have, or a relationship already deleted.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
//
// It runs as one implicit storage transaction (see the package documentation);
// on an error it reports false and nothing was deleted.
func (g *Graph[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) (bool, error) {

	var removed bool
	err := g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		removed, err = bwRemoveEdgeByHandle(ctx, w, src, dst, handle)
		return err
	})
	return removed && err == nil, err

}

// RemoveAllEdgesFrom deletes every outgoing relationship of the node keyed
// src; it is a no-op when src is absent. It runs as one implicit storage
// transaction (see the package documentation), so either every relationship
// is deleted or none is, and returns the store's error.
//
// RemoveAllEdgesFrom is safe for concurrent use.
func (g *Graph[N, W]) RemoveAllEdgesFrom(src N) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveAllEdgesFrom(ctx, w, src)
	})

}

// SetNodeLabel adds label name to the node keyed n, creating the node when it
// is absent. A label longer than [MaxTokenLen] bytes is refused with an error
// wrapping [ErrTokenTooLong], and nothing is written.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) SetNodeLabel(n N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeLabel(ctx, w, n, name)
	})

}

// RemoveNode deletes the node keyed n; it is a no-op when n is absent. The
// store refuses to delete a node that still has relationships
// (paged.ErrNodeHasRelationships), and that refusal is returned.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) RemoveNode(n N) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveNode(ctx, w, n)
	})

}

// RemoveNodeLabel removes label name from the node keyed n; it is a no-op
// when the node is absent or does not carry the label.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) RemoveNodeLabel(n N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveNodeLabel(ctx, w, n, name)
	})

}

// HasNodeLabel reports whether the node keyed n carries label name at the
// newest committed state. A transaction reads its own writes through
// [Graph.WriterViewOf].
//
// It is lossy: a storage failure reads as false (see the package
// documentation).
func (g *Graph[N, W]) HasNodeLabel(n N, name string) bool {

	return slices.Contains(g.bLabels(nil, nil, n), name)

}

// NodeLabels returns the label names of the node keyed n at the newest
// committed state, in unspecified order; nil when it has none or is absent.
//
// It is lossy: a storage failure reads as nil (see the package documentation).
// [Graph.NodeLabelsCtx] returns the failure.
func (g *Graph[N, W]) NodeLabels(n N) []string {

	return g.bLabels(nil, nil, n)

}

// NodeLabelsByID is [Graph.NodeLabels] for a node given by id, for callers
// that already hold the id (the Cypher result-materialisation path).
//
// It is lossy: a storage failure reads as nil (see the package documentation).
//
// # How long an id is valid
//
// An id is valid only while its node exists: some time after the deletion of the node a new
// one gets the same id, and a call with the old id then reads or changes the new node,
// without an error. So use an id only as long as the snapshot or the transaction that gave
// it, and find a node again later by its key or by a property with a UNIQUE constraint.
func (g *Graph[N, W]) NodeLabelsByID(id graph.NodeID) []string {

	return g.bLabelsByID(nil, nil, id)

}

// ForEachNodeLabelByID calls visit once for each label name of the node id at
// the newest committed state. The labels are read before visit runs, so visit
// may call any method of g.
//
// It is lossy: a storage failure visits nothing (see the package
// documentation).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) ForEachNodeLabelByID(id graph.NodeID, visit func(name string)) {

	bVisitLabels(g.bLabelsByID(nil, nil, id), visit)

}

// ForEachNodeLabelByIDAsOf is [Graph.ForEachNodeLabelByID] at snap. A nil
// snap reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing.
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) ForEachNodeLabelByIDAsOf(id graph.NodeID, snap *Snapshot, visit func(name string)) {

	bVisitLabels(g.bLabelsByID(snap, nil, id), visit)

}

// HasNodeLabelByID is [Graph.HasNodeLabel] for a node given by id. It backs
// the `n:Label` predicate of the Cypher engine, which holds the id already.
//
// It is lossy: a storage failure reads as false (see the package
// documentation).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) HasNodeLabelByID(id graph.NodeID, name string) bool {

	return slices.Contains(g.bLabelsByID(nil, nil, id), name)

}

// SetEdgeLabel re-asserts type name on the relationships from src to dst. It
// is a no-op when there is none, or when one has type name and none is without a
// type. A relationship's type is fixed at creation, so the call refuses with an
// error wrapping [ErrRelTypeImmutable] in every other case, where v0.19.0 typed the
// relationships without a type, or gave the pair a second one.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) SetEdgeLabel(src, dst N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeLabel(ctx, w, src, dst, name)
	})

}

// HasEdgeLabel reports whether a relationship from src to dst has type name at
// the newest committed state. A transaction reads its own writes through
// [Graph.WriterViewOf].
//
// It is lossy: a storage failure reads as false (see the package
// documentation).
func (g *Graph[N, W]) HasEdgeLabel(src, dst N, name string) bool {

	return slices.Contains(g.bEdgeLabels(nil, nil, src, dst), name)

}

// HasEdgeLabelAsOf is [Graph.HasEdgeLabel] at snap. A nil snap reads the
// newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as false.
func (g *Graph[N, W]) HasEdgeLabelAsOf(src, dst N, name string, snap *Snapshot) bool {

	return slices.Contains(g.bEdgeLabels(snap, nil, src, dst), name)

}

// RemoveEdgeLabel would remove type name from the relationships from src to
// dst. A relationship's type is fixed at creation, so the call refuses with an
// error wrapping [ErrRelTypeImmutable] when one of them has type name, and is
// a no-op otherwise.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. RemoveEdgeLabel is safe for concurrent use.
func (g *Graph[N, W]) RemoveEdgeLabel(src, dst N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveEdgeLabel(ctx, w, src, dst, name)
	})

}

// EndVersionedTx ends a transaction opened with [Graph.BeginVersionedTx]: it
// commits the transaction, making every write it made visible together, or
// rolls it back, leaving nothing, when it was abandoned ([WriteTx.Abandon]) or
// doomed by a failed write ([WriteTx.Err]). A commit failure is reported by
// [WriteTx.Err] on tx afterwards; the transaction then left nothing.
//
// A second call, and a call on the zero value, do nothing. Calling it exactly
// once per [Graph.BeginVersionedTx] is the caller's obligation.
func (g *Graph[N, W]) EndVersionedTx(tx WriteTx) {
	defer metrics.Time("graph.lpg.EndVersionedTx").Stop()
	_ = g.endVersionedTxInstant(tx)
}

// ApplyVersionedCtx is [Graph.ApplyVersioned] with ctx: when ctx is done on
// entry, fn does not run, no transaction is opened, and ctx's error is
// returned. ctx also bounds the opening and the commit of the transaction.
//
// Safe for concurrent use from any number of goroutines.
func (g *Graph[N, W]) ApplyVersionedCtx(ctx context.Context, fn func(WriteTx) error) error {
	_, err := g.applyVersionedInstant(ctx, fn)
	return err
}
