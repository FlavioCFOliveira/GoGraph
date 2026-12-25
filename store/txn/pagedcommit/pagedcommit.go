// Package pagedcommit applies the op buffer of a store/txn transaction through
// one storage transaction of the paged engine (graph/lpg/paged) and commits it
// (task 3445). It is the [txn.PagedBackend] of a paged [txn.Store].
//
// # Responsibility and boundaries
//
// It owns only the translation of [txn.Op] values — keyed by user keys, edge
// handles and (src, dst) pairs — into the record-level writes of a
// [paged.Tx]. The storage transaction itself (claims, stamped writes, undo,
// page records logged at modification time, the commit sequence of format
// §15.4, abort via undo) belongs to graph/lpg/paged; the public transaction
// API and its op buffer belong to store/txn. It exists as its own package
// because store/txn cannot import graph/lpg/paged (graph/lpg/paged imports
// store/txn).
//
// # Op mapping
//
//   - Node ops resolve the key with [paged.Tx.MergeNode] when the op creates
//     the node in the in-memory engine ([txn.OpKind.NodeKeySlots]) and with
//     [paged.Tx.NodeID] otherwise; a removal of an absent node, label or
//     property is a no-op, as in the in-memory engine. [txn.OpRemoveNode]
//     deletes the node ([paged.Tx.DeleteNode]), which the paged engine refuses
//     while the node has relationships.
//   - An edge creation ([txn.OpAddEdge], [txn.OpAddEdgeWeighted],
//     [txn.OpAddEdgeH]) is held pending and folded with the label and property
//     ops on the same edge that follow it, so the relationship is written once
//     with its type and properties ([paged.Tx.CreateRel]); the relationship
//     type of the paged engine is fixed at creation.
//   - A handle names the relationship an [txn.OpAddEdgeH] earlier in the buffer
//     created, or else the record id of an existing relationship of the op's
//     (src, dst) pair; an id of another pair names nothing. A (src, dst) pair
//     names the first relationship from src to dst the transaction sees; a
//     label or property op on a pair with no relationship is a no-op, as in
//     the in-memory engine.
//   - A property value that is a list holding a list is refused with an error
//     wrapping [txn.ErrNestedPropertyList], as in the in-memory engine.
//   - A label op on an existing relationship succeeds only when it names the
//     relationship's type; [txn.OpRemoveEdgeInstanceByHandle] (metadata
//     without adjacency) and the schema-DDL ops are refused with an error
//     wrapping [txn.ErrNotSupportedByPagedStore]: the paged record model has
//     no form for them here (schema DDL is the paged schema API's).
package pagedcommit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// errNilGraph reports a [New] call without a graph.
var errNilGraph = errors.New("pagedcommit: nil paged graph")

// maxRetainedEntries bounds the map entries and pending properties a pooled
// applier keeps after a commit; larger ones are dropped so one large
// transaction does not pin its working memory.
const maxRetainedEntries = 4096

// Backend is the [txn.PagedBackend] over a paged graph.
//
// Backend is safe for concurrent use by any number of goroutines: each
// CommitOps call runs its own storage transaction with its own pooled working
// state.
type Backend[N comparable, W any] struct {
	g    *paged.Graph[N, W]
	pool sync.Pool // *applier[N, W]
}

var _ txn.PagedBackend[string, float64] = (*Backend[string, float64])(nil)

// New returns the backend that commits through g.
func New[N comparable, W any](g *paged.Graph[N, W]) (*Backend[N, W], error) {
	if g == nil {
		return nil, errNilGraph
	}
	return &Backend[N, W]{g: g}, nil
}

// NewStore returns a paged [txn.Store] over g, whose backend must be a
// *paged.Graph: [txn.NewPagedStore] with g, a [Backend] over that paged graph
// and opts. maxTxnOps is [txn.DefaultMaxTxnOps] for 0, no cap for
// [txn.MaxTxnOpsUnlimited], and the cap otherwise.
func NewStore[N comparable, W any](g *lpg.Graph[N, W], opts txn.Options[N, W], maxTxnOps int) (*txn.Store[N, W], error) {
	if g == nil {
		return nil, errNilGraph
	}
	pg, ok := g.Backend().(*paged.Graph[N, W])
	if !ok {
		return nil, fmt.Errorf("pagedcommit: graph backend %T is not a paged graph", g.Backend())
	}
	b, err := New(pg)
	if err != nil {
		return nil, err
	}
	return txn.NewPagedStore(g, b, opts, maxTxnOps)
}

// CommitOps implements [txn.PagedBackend]: it applies ops in one bounded
// storage transaction of the paged graph ([paged.Graph.Update], which waits
// out and reruns a first-updater-wins conflict with another bounded writer)
// and commits it ([paged.Tx.Commit]); an attempt refused by a version
// committed after its snapshot is re-run on a fresh snapshot, within
// [mvcc.DefaultWaitBudget]. Any error rolls the transaction back
// ([paged.Tx.Rollback]); nothing of it is then visible.
func (b *Backend[N, W]) CommitOps(ctx context.Context, ops []txn.Op[N, W]) error {
	if len(ops) == 0 {
		return nil
	}
	a, ok := b.pool.Get().(*applier[N, W])
	if !ok {
		a = &applier[N, W]{g: b.g}
	}
	err := b.update(ctx, a, ops)
	a.trim()
	b.pool.Put(a)
	return err
}

// CommitOpsCreated is [Backend.CommitOps] that also reports, once the
// transaction has committed, the record id of every relationship an
// [txn.OpAddEdgeH] in ops created and the transaction did not delete again:
// created is called once per such relationship with the op's handle and the
// id, from the calling goroutine, before CommitOpsCreated returns. Nothing is
// reported when the commit fails. A nil created makes it CommitOps.
//
// It exists for the offline migration (internal/migrate, task 3464), whose
// later transactions name a relationship created by an earlier one by the
// handle the old store gave it. It writes the property ops that follow one another on one
// node or relationship as one version of it, so many of them cost no more than their
// values; a value that a later one of them replaces is not checked against the constraints
// (rmp #4068).
func (b *Backend[N, W]) CommitOpsCreated(ctx context.Context, ops []txn.Op[N, W], created func(handle, id uint64)) error {
	if len(ops) == 0 {
		return nil
	}
	a, ok := b.pool.Get().(*applier[N, W])
	if !ok {
		a = &applier[N, W]{g: b.g}
	}
	a.grouping = true
	err := b.update(ctx, a, ops)
	if err == nil && created != nil {
		// a.handles holds the creations of the attempt that committed: Update
		// reruns apply on a fresh transaction, and reset clears the map.
		for h, id := range a.handles {
			created(h, id)
		}
	}
	a.trim()
	b.pool.Put(a)
	return err
}

// update applies ops in one bounded storage transaction and commits it
// ([paged.Graph.Update]). Update waits out a transaction still writing
// what the attempt writes, and re-runs at once an attempt refused because a
// version it overwrites was committed after its snapshot (first-committer-
// wins), keeping its place ahead of later writers (tasks 3550, 3553), until
// it commits, fails otherwise, ctx ends, or graph/mvcc.DefaultWaitBudget has
// passed — then an error wrapping graph/mvcc.ErrWaitBudgetExceeded is
// returned.
// The re-run is safe because an op buffer reads nothing: each op names its
// target by user key, handle or record id, so a re-run applies the same ops
// to the newest committed state, as the in-memory engine's commit re-runs
// its apply (txn.Tx.CommitCtx; sprint decision 557). A committed attempt is
// never re-run, and an error never stands for a committed one, whenever ctx ends.
func (b *Backend[N, W]) update(ctx context.Context, a *applier[N, W], ops []txn.Op[N, W]) error {
	return b.g.Update(ctx, func(tx *paged.Tx[N, W]) error { return a.apply(ctx, tx, ops) })
}

// pendingEdge is an edge creation held back so the label and property ops
// that follow it on the same edge are written with it.
type pendingEdge[N comparable, W any] struct {
	active   bool
	srcKey   N
	dstKey   N
	src, dst uint64
	w        W
	handle   uint64 // 0 for a handle-less creation
	snap     uint64 // the transaction's snapshot when the edge began
	relType  string
	typed    bool
	props    []paged.Property
	at       map[string]int // the place of each key in props, once there are many
}

// manyProps is the number of pending properties from which their places are kept in a map.
const manyProps = 32

// propGroup holds back the property ops that follow one another on one existing node or
// relationship, so that they are written as one version of it.
type propGroup[N comparable] struct {
	active bool
	node   bool
	set    bool   // it sets a value: an absent node is created
	key    N      // of the node, or of the source of the relationship
	dst    N      // the target of the relationship
	handle uint64 // the relationship ([applier.relOfHandle])
	// props are the ops in their order; the zero value stands for a removal.
	props   []paged.Property
	removes bool // there is a removal
}

// applier is the working state of one CommitOps attempt. It is owned by one
// goroutine at a time (pooled by [Backend]).
type applier[N comparable, W any] struct {
	g  *paged.Graph[N, W]
	tx *paged.Tx[N, W]

	// ids caches the node id of every key the attempt resolved to a live
	// node; a removed node's key is dropped.
	ids map[N]uint64
	// handles maps the handles of the attempt's created relationships to
	// their record ids.
	handles map[uint64]uint64
	pending pendingEdge[N, W]
	// grouping writes consecutive property ops on one entity as one version of it
	// ([Backend.CommitOpsCreated]).
	grouping bool
	group    propGroup[N]
}

// trim drops oversized working memory before the applier is pooled.
func (a *applier[N, W]) trim() {
	a.tx, a.grouping = nil, false
	a.dropGroup()
	if len(a.ids) > maxRetainedEntries {
		a.ids = nil
	}
	if len(a.handles) > maxRetainedEntries {
		a.handles = nil
	}
	if cap(a.pending.props) > maxRetainedEntries {
		a.pending.props = nil
	}
	clear(a.ids)
	clear(a.handles)
	clear(a.pending.props)
	a.pending = pendingEdge[N, W]{props: a.pending.props[:0]}
}

// reset prepares the applier for one attempt on tx: Update may rerun the
// attempt on a fresh transaction, so nothing of an earlier attempt is kept.
func (a *applier[N, W]) reset(tx *paged.Tx[N, W]) {
	a.tx = tx
	a.dropGroup()
	if a.ids == nil {
		a.ids = make(map[N]uint64)
	}
	if a.handles == nil {
		a.handles = make(map[uint64]uint64)
	}
	clear(a.ids)
	clear(a.handles)
	clear(a.pending.props)
	a.pending = pendingEdge[N, W]{props: a.pending.props[:0]}
}

// apply writes ops, in order, through tx. Each op is a statement at the
// latest published commit (sprint decision D574): before it, the transaction's
// snapshot advances ([paged.Tx.AdvanceSnapshot]), so a commit that lands
// between two ops is read by the next one instead of refusing its writes, and
// a write still refuses a version committed after the op began (snapshot
// isolation within the op). Nothing read by an earlier op is written after the
// snapshot moved: the key-to-id cache is dropped, and a pending edge resolves
// its endpoints again ([applier.flush]).
func (a *applier[N, W]) apply(ctx context.Context, tx *paged.Tx[N, W], ops []txn.Op[N, W]) error {
	a.reset(tx)
	for i := range ops {
		moved, err := tx.AdvanceSnapshot()
		if err != nil {
			return err
		}
		if moved {
			clear(a.ids)
		}
		if err := a.applyOp(ctx, &ops[i]); err != nil {
			return fmt.Errorf("pagedcommit: op %d (kind %d): %w", i, ops[i].Kind, err)
		}
	}
	if _, err := tx.AdvanceSnapshot(); err != nil {
		return err
	}
	return a.flush(ctx)
}

// applyOp writes one op.
func (a *applier[N, W]) applyOp(ctx context.Context, op *txn.Op[N, W]) error {
	switch op.Kind {
	case txn.OpSetNodeProperty, txn.OpSetEdgeProperty, txn.OpSetEdgePropertyByHandle:
		if err := checkFlatList(op.Value); err != nil {
			return err
		}
	}
	if a.grouping {
		if done, err := a.groupOp(ctx, op); done || err != nil {
			return err
		}
	}
	if done, err := a.applyEdgeOp(ctx, op); done {
		return err
	}
	// Every op below is not an edge-metadata op: the pending edge is written
	// first, so the ops reach the store in buffer order.
	if err := a.flush(ctx); err != nil {
		return err
	}
	return a.applyNodeOp(ctx, op)
}

// applyEdgeOp writes one edge op; done is false for an op of another kind.
func (a *applier[N, W]) applyEdgeOp(ctx context.Context, op *txn.Op[N, W]) (done bool, err error) {
	switch op.Kind {
	case txn.OpAddEdge, txn.OpAddEdgeWeighted, txn.OpAddEdgeH,
		txn.OpSetEdgeLabelByHandle, txn.OpSetEdgeLabel,
		txn.OpSetEdgePropertyByHandle, txn.OpSetEdgeProperty,
		txn.OpDelEdgePropertyByHandle, txn.OpDelEdgeProperty,
		txn.OpRemoveEdgeByHandle, txn.OpRemoveEdge:
		return true, a.edgeOp(ctx, op)
	}
	return false, nil
}

// edgeOp writes one edge op of the kinds applyEdgeOp accepts.
func (a *applier[N, W]) edgeOp(ctx context.Context, op *txn.Op[N, W]) error {
	switch op.Kind {
	case txn.OpAddEdge:
		var zero W
		return a.beginEdge(ctx, op.Src, op.Dst, zero, 0)
	case txn.OpAddEdgeWeighted:
		return a.beginEdge(ctx, op.Src, op.Dst, op.Weight, 0)
	case txn.OpAddEdgeH:
		return a.beginEdge(ctx, op.Src, op.Dst, op.Weight, op.Handle)

	case txn.OpSetEdgeLabelByHandle:
		if a.pendingHandle(op) {
			return a.typePending(op.Label)
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, err := a.relOfHandle(ctx, op.Src, op.Dst, op.Handle)
		if err != nil {
			return err
		}
		return a.checkType(ctx, id, op.Label)
	case txn.OpSetEdgeLabel:
		if a.pendingPair(op.Src, op.Dst) {
			return a.typePending(op.Label)
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, ok, err := a.pairRel(ctx, op.Src, op.Dst)
		if err != nil || !ok {
			return err
		}
		return a.checkType(ctx, id, op.Label)

	case txn.OpSetEdgePropertyByHandle:
		if a.pendingHandle(op) {
			a.setPendingProp(op.Key, op.Value)
			return nil
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, err := a.relOfHandle(ctx, op.Src, op.Dst, op.Handle)
		if err != nil {
			return err
		}
		return a.tx.SetRelProperty(ctx, id, op.Key, op.Value)
	case txn.OpSetEdgeProperty:
		if a.pendingPair(op.Src, op.Dst) {
			a.setPendingProp(op.Key, op.Value)
			return nil
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, ok, err := a.pairRel(ctx, op.Src, op.Dst)
		if err != nil || !ok {
			return err
		}
		return a.tx.SetRelProperty(ctx, id, op.Key, op.Value)

	case txn.OpDelEdgePropertyByHandle:
		if a.pendingHandle(op) {
			a.delPendingProp(op.Key)
			return nil
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, err := a.relOfHandle(ctx, op.Src, op.Dst, op.Handle)
		if err != nil {
			return err
		}
		_, err = a.tx.RemoveRelProperty(ctx, id, op.Key)
		return err
	case txn.OpDelEdgeProperty:
		if a.pendingPair(op.Src, op.Dst) {
			a.delPendingProp(op.Key)
			return nil
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, ok, err := a.pairRel(ctx, op.Src, op.Dst)
		if err != nil || !ok {
			return err
		}
		_, err = a.tx.RemoveRelProperty(ctx, id, op.Key)
		return err

	case txn.OpRemoveEdgeByHandle:
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, err := a.relOfHandle(ctx, op.Src, op.Dst, op.Handle)
		if errors.Is(err, paged.ErrRelNotFound) {
			return nil // the pair has no such relationship, and another one keeps its handle
		}
		if err != nil {
			return err
		}
		if err := a.tx.DeleteRel(ctx, id); err != nil && !errors.Is(err, paged.ErrRelNotFound) {
			return err
		}
		delete(a.handles, op.Handle)
		return nil
	case txn.OpRemoveEdge:
		if err := a.flush(ctx); err != nil {
			return err
		}
		id, ok, err := a.pairRel(ctx, op.Src, op.Dst)
		if err != nil || !ok {
			return err
		}
		return a.tx.DeleteRel(ctx, id)
	}
	return nil
}

// applyNodeOp writes one op that is not an edge op.
func (a *applier[N, W]) applyNodeOp(ctx context.Context, op *txn.Op[N, W]) error {
	switch op.Kind {
	case txn.OpAddNode:
		_, err := a.merge(ctx, op.Src)
		return err
	case txn.OpSetNodeLabel:
		id, err := a.merge(ctx, op.Src)
		if err != nil {
			return err
		}
		_, err = a.tx.AddLabel(ctx, id, op.Label)
		return err
	case txn.OpRemoveNodeLabel:
		id, ok, err := a.lookup(ctx, op.Src)
		if err != nil || !ok {
			return err
		}
		_, err = a.tx.RemoveLabel(ctx, id, op.Label)
		return err
	case txn.OpSetNodeProperty:
		id, err := a.merge(ctx, op.Src)
		if err != nil {
			return err
		}
		return a.tx.SetNodeProperty(ctx, id, op.Key, op.Value)
	case txn.OpDelNodeProperty:
		id, ok, err := a.lookup(ctx, op.Src)
		if err != nil || !ok {
			return err
		}
		_, err = a.tx.RemoveNodeProperty(ctx, id, op.Key)
		return err
	case txn.OpRemoveNode:
		id, ok, err := a.lookup(ctx, op.Src)
		if err != nil || !ok {
			return err
		}
		delete(a.ids, op.Src)
		return a.tx.DeleteNode(ctx, id)
	case txn.OpRemoveEdgeInstanceByHandle:
		return fmt.Errorf("%w: removing a relationship's metadata without its adjacency", txn.ErrNotSupportedByPagedStore)
	case txn.OpCreateConstraint, txn.OpDropConstraint, txn.OpCreateIndex, txn.OpDropIndex:
		return fmt.Errorf("%w: schema DDL through the op buffer", txn.ErrNotSupportedByPagedStore)
	}
	return fmt.Errorf("%w: op kind %d is not a buffered mutation", txn.ErrNotSupportedByPagedStore, op.Kind)
}

// merge returns the id of the node keyed key, creating it when absent.
func (a *applier[N, W]) merge(ctx context.Context, key N) (uint64, error) {
	if id, ok := a.ids[key]; ok {
		return id, nil
	}
	id, _, err := a.tx.MergeNode(ctx, key)
	if err != nil {
		return 0, err
	}
	a.ids[key] = id
	return id, nil
}

// lookup returns the id of the live node keyed key, without creating it.
func (a *applier[N, W]) lookup(ctx context.Context, key N) (uint64, bool, error) {
	if id, ok := a.ids[key]; ok {
		return id, true, nil
	}
	id, ok, err := a.tx.NodeID(ctx, key)
	if err != nil || !ok {
		return 0, false, err
	}
	a.ids[key] = id
	return id, true, nil
}

// beginEdge writes any pending edge and holds a new creation from src to dst
// (both created when absent, as in the in-memory engine).
func (a *applier[N, W]) beginEdge(ctx context.Context, srcKey, dstKey N, w W, handle uint64) error {
	if err := a.flush(ctx); err != nil {
		return err
	}
	src, err := a.merge(ctx, srcKey)
	if err != nil {
		return err
	}
	dst, err := a.merge(ctx, dstKey)
	if err != nil {
		return err
	}
	props := a.pending.props[:0]
	a.pending = pendingEdge[N, W]{
		active: true, srcKey: srcKey, dstKey: dstKey, src: src, dst: dst,
		w: w, handle: handle, relType: paged.DefaultRelType, props: props,
		snap: a.tx.StartTS(),
	}
	return nil
}

// pendingHandle reports whether the handle and the pair of op name the pending creation.
func (a *applier[N, W]) pendingHandle(op *txn.Op[N, W]) bool {
	return op.Handle != 0 && a.pending.handle == op.Handle && a.pendingPair(op.Src, op.Dst)
}

// pendingPair reports whether (src, dst) names the pending creation.
func (a *applier[N, W]) pendingPair(src, dst N) bool {
	return a.pending.active && a.pending.srcKey == src && a.pending.dstKey == dst
}

// typePending sets the type of the pending creation; a second, different
// type is refused (a paged relationship has exactly one type).
func (a *applier[N, W]) typePending(label string) error {
	p := &a.pending
	if !p.typed {
		p.relType, p.typed = label, true
		return nil
	}
	if p.relType == label {
		return nil
	}
	return fmt.Errorf("%w: a second relationship type %q on a relationship of type %q", txn.ErrNotSupportedByPagedStore, label, p.relType)
}

// groupOp takes a property op on an existing entity into the group, after it has written the
// group of another entity. done is false for every other op, before which the group is
// written.
func (a *applier[N, W]) groupOp(ctx context.Context, op *txn.Op[N, W]) (done bool, err error) {
	g := &a.group
	switch op.Kind {
	case txn.OpSetNodeProperty, txn.OpDelNodeProperty:
		if !g.active || !g.node || g.key != op.Src {
			if err := a.flush(ctx); err != nil {
				return true, err
			}
			g.active, g.node, g.key = true, true, op.Src
		}
	case txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle:
		if a.pendingHandle(op) {
			return false, nil
		}
		if !g.active || g.node || g.handle != op.Handle || g.key != op.Src || g.dst != op.Dst {
			if err := a.flush(ctx); err != nil {
				return true, err
			}
			g.active, g.node, g.key, g.dst, g.handle = true, false, op.Src, op.Dst, op.Handle
		}
	default:
		return false, a.flushGroup(ctx)
	}
	p := paged.Property{Key: op.Key}
	switch op.Kind {
	case txn.OpSetNodeProperty, txn.OpSetEdgePropertyByHandle:
		if op.Value.Kind() == 0 {
			return true, fmt.Errorf("%w: zero property value for key %q", record.ErrInvalidValue, op.Key)
		}
		p.Value, g.set = op.Value, true
	default:
		g.removes = true
	}
	g.props = append(g.props, p)
	return true, nil
}

// flushGroup writes the group, if any.
func (a *applier[N, W]) flushGroup(ctx context.Context) error {
	g := &a.group
	if !g.active {
		return nil
	}
	defer a.dropGroup()
	if !g.node {
		// Resolved here and not when the ops came: the snapshot may have moved since.
		rel, err := a.relOfHandle(ctx, g.key, g.dst, g.handle)
		if err != nil {
			return err
		}
		_, _, err = a.tx.EditRelProperties(ctx, rel, g.edit())
		return err
	}
	var (
		id  uint64
		ok  = true
		err error
	)
	if g.set {
		id, err = a.merge(ctx, g.key)
	} else {
		id, ok, err = a.lookup(ctx, g.key)
	}
	if err != nil || !ok {
		return err
	}
	_, _, err = a.tx.EditNodeProperties(ctx, id, g.edit())
	return err
}

// edit returns the change that the ops of the group make together: the last op of a key
// counts.
func (g *propGroup[N]) edit() paged.PropEdit {
	if !g.removes {
		return paged.PropEdit{Set: g.props} // a repeated key keeps its last value
	}
	last := make(map[string]int, len(g.props))
	for i := range g.props {
		last[g.props[i].Key] = i
	}
	var e paged.PropEdit
	for i, p := range g.props {
		switch {
		case last[p.Key] != i:
		case p.Value.Kind() == 0:
			e.Remove = append(e.Remove, p.Key)
		default:
			e.Set = append(e.Set, p)
		}
	}
	return e
}

// dropGroup empties the group and keeps its buffer, unless it is large.
func (a *applier[N, W]) dropGroup() {
	props := a.group.props
	if cap(props) > maxRetainedEntries {
		props = nil
	}
	clear(props)
	a.group = propGroup[N]{props: props[:0]}
}

// pendingAt returns the place of key in the properties of the pending creation, or -1.
func (a *applier[N, W]) pendingAt(key string) int {
	p := &a.pending
	if len(p.props) < manyProps {
		return slices.IndexFunc(p.props, func(q paged.Property) bool { return q.Key == key })
	}
	if len(p.at) != len(p.props) {
		p.at = make(map[string]int, 2*len(p.props))
		for i := range p.props {
			p.at[p.props[i].Key] = i
		}
	}
	if i, ok := p.at[key]; ok {
		return i
	}
	return -1
}

// setPendingProp sets property key of the pending creation.
func (a *applier[N, W]) setPendingProp(key string, v lpg.PropertyValue) {
	p := &a.pending
	if i := a.pendingAt(key); i >= 0 {
		p.props[i].Value = v
		return
	}
	if len(p.props) >= manyProps {
		p.at[key] = len(p.props)
	}
	p.props = append(p.props, paged.Property{Key: key, Value: v})
}

// delPendingProp removes property key of the pending creation.
func (a *applier[N, W]) delPendingProp(key string) {
	p := &a.pending
	i := a.pendingAt(key)
	if i < 0 {
		return
	}
	// The order of the properties means nothing: the last one takes the free place.
	last := len(p.props) - 1
	p.props[i] = p.props[last]
	p.props[last] = paged.Property{}
	p.props = p.props[:last]
	if last < manyProps {
		p.at = nil
		return
	}
	delete(p.at, key)
	if i < last {
		p.at[p.props[i].Key] = i
	}
}

// flush writes the group, if any, and the pending creation, if any, with its type and
// properties. At most one of them is there.
func (a *applier[N, W]) flush(ctx context.Context) error {
	if err := a.flushGroup(ctx); err != nil {
		return err
	}
	p := &a.pending
	if !p.active {
		return nil
	}
	p.active = false
	if a.tx.StartTS() != p.snap {
		// The snapshot moved since the edge began: an endpoint resolved then
		// may have been deleted since. Resolve both again at this statement's
		// snapshot (an absent endpoint is created, as at the edge's start).
		var err error
		if p.src, err = a.merge(ctx, p.srcKey); err != nil {
			return err
		}
		if p.dst, err = a.merge(ctx, p.dstKey); err != nil {
			return err
		}
	}
	id, err := a.tx.CreateRel(ctx, p.src, p.dst, p.relType, p.w, p.props)
	clear(p.props)
	p.props, p.at = p.props[:0], nil
	if err != nil {
		return err
	}
	if p.handle != 0 {
		a.handles[p.handle] = id
	}
	return nil
}

// checkFlatList refuses a list property value with a list element, with an
// error wrapping [txn.ErrNestedPropertyList]. It inspects only the first level: any list element is refused.
func checkFlatList(v lpg.PropertyValue) error {
	if v.Kind() != lpg.PropList {
		return nil
	}
	elems, _ := v.List()
	for i := range elems {
		if elems[i].Kind() == lpg.PropList {
			return fmt.Errorf("%w: element %d of the list is itself a list", txn.ErrNestedPropertyList, i)
		}
	}
	return nil
}

// relOfHandle returns the relationship from srcKey to dstKey that handle names: one
// created by this attempt, or else the one whose record id is the handle. Record ids
// are used again after a deletion, so a handle the caller kept can have become that of
// another pair: that is an error wrapping [paged.ErrRelNotFound], as for a handle
// nothing has (rmp #4077). The answer holds until the attempt ends: its transaction
// keeps the id of a relationship it saw from being used again.
func (a *applier[N, W]) relOfHandle(ctx context.Context, srcKey, dstKey N, handle uint64) (uint64, error) {
	id, own := a.handles[handle]
	if !own {
		id = handle
	}
	ok, err := joins(ctx, a.g, a.tx.Snapshot(), id, srcKey, dstKey, a.lookup)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w: %d", paged.ErrRelNotFound, handle)
	}
	return id, nil
}

// joins reports whether relationship id exists at snap and goes from the node keyed
// srcKey to the one keyed dstKey, whose ids nodeID returns.
func joins[N comparable, W any](ctx context.Context, g *paged.Graph[N, W], snap mvcc.Snapshot, id uint64, srcKey, dstKey N, nodeID func(context.Context, N) (uint64, bool, error)) (bool, error) {
	cur := g.Kernel().RelCursor()
	found, err := cur.Single(ctx, snap, id)
	var from, to uint64
	if found {
		from, to = cur.Source(), cur.Target()
	}
	cur.Close()
	if err != nil || !found {
		return false, err
	}
	src, ok, err := nodeID(ctx, srcKey)
	if err != nil || !ok || src != from {
		return false, err
	}
	dst, ok, err := nodeID(ctx, dstKey)
	return ok && dst == to, err
}

// Joins reports whether relationship id exists at the newest committed state and goes
// from the node keyed src to the one keyed dst.
//
// Safe for concurrent use.
func (b *Backend[N, W]) Joins(ctx context.Context, src, dst N, id uint64) (bool, error) {
	view, err := b.g.View(ctx)
	if err != nil {
		return false, err
	}
	defer view.Close()
	v, isPaged := view.(*paged.ReadView[N, W])
	if !isPaged {
		return false, fmt.Errorf("pagedcommit: unexpected view %T", view)
	}
	return joins(ctx, b.g, v.Snapshot(), id, src, dst, func(ctx context.Context, key N) (uint64, bool, error) {
		id, ok, err := v.NodeIDOf(ctx, key)
		return uint64(id), ok, err
	})
}

// pairRel returns the first relationship from src to dst that the
// transaction sees; false when an endpoint or the relationship is absent.
func (a *applier[N, W]) pairRel(ctx context.Context, srcKey, dstKey N) (uint64, bool, error) {
	src, ok, err := a.lookup(ctx, srcKey)
	if err != nil || !ok {
		return 0, false, err
	}
	dst, ok, err := a.lookup(ctx, dstKey)
	if err != nil || !ok {
		return 0, false, err
	}
	cur := a.g.Kernel().RelTraversalCursor()
	defer cur.Close()
	cur.InitInto(ctx, a.tx.Snapshot(), src, record.Outgoing, nil, dst)
	if cur.Next() {
		return cur.RelID(), true, nil
	}
	return 0, false, cur.Err()
}

// checkType accepts a label op on existing relationship id only when it names
// the relationship's type.
func (a *applier[N, W]) checkType(ctx context.Context, id uint64, label string) error {
	cur := a.g.Kernel().RelCursor()
	found, err := cur.Single(ctx, a.tx.Snapshot(), id)
	var typ uint32
	if found { // otherwise the cursor has no position to read (rmp #3764)
		typ = cur.Type()
	}
	cur.Close()
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %d", paged.ErrRelNotFound, id)
	}
	tok, ok, err := a.g.Tokens().Lookup(ctx, record.TokenRelType, label)
	if err != nil {
		return err
	}
	if ok && tok == typ {
		return nil
	}
	return fmt.Errorf("%w: changing the type of relationship %d to %q", txn.ErrNotSupportedByPagedStore, id, label)
}
