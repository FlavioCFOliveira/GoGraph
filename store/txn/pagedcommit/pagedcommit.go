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
//     while the node has relationships. Consecutive ops on one node are written as one
//     version of it where that gives the result of the single ops (noderun.go).
//   - An edge creation ([txn.OpAddEdge], [txn.OpAddEdgeWeighted],
//     [txn.OpAddEdgeH]) is held pending and folded with the label and property
//     ops on the same edge that follow it, so the relationship is written once
//     with its type and properties ([paged.Tx.CreateRel]); the relationship
//     type of the paged engine is fixed at creation.
//   - A handle names the relationship an [txn.OpAddEdgeH] earlier in the buffer
//     created, or else the record id of an existing relationship of the op's
//     (src, dst) pair; an id of another pair names nothing.
//   - A property op on a (src, dst) pair changes every relationship from src to
//     dst that the transaction sees, those it created included; [txn.OpRemoveEdge]
//     deletes one of them ([applier.removeFirst]). With no relationship, an op on a
//     pair is a no-op, as in the in-memory engine.
//   - A property value that is a list holding a list is refused with an error
//     wrapping [txn.ErrNestedPropertyList], as in the in-memory engine.
//   - A label op gives its type to the relationships without a type that the same
//     buffer creates: that of the handle, or all of the pair ([applier.planTypes]).
//     On an existing relationship it succeeds only when it names the type that the
//     relationship, or for a pair one of the relationships, has; [txn.OpRemoveEdgeInstanceByHandle] (metadata
//     without adjacency) and the schema-DDL ops are refused with an error
//     wrapping [txn.ErrNotSupportedByPagedStore]: the paged record model has
//     no form for them here (schema DDL is the paged schema API's).
package pagedcommit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/keyident"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeeditseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// errNilGraph reports a [New] call without a graph.
var errNilGraph = errors.New("pagedcommit: nil paged graph")

// errNoKeyCodec reports a graph that does not tell its key codec: a mistake in the module.
var errNoKeyCodec = errors.New("pagedcommit: the paged graph has no key codec")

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
	// codec encodes the keys to compare them, nil where == does ([keyident.Keys]).
	codec txn.Codec[N]
}

var _ txn.PagedBackend[string, float64] = (*Backend[string, float64])(nil)

// New returns the backend that commits through g.
func New[N comparable, W any](g *paged.Graph[N, W]) (*Backend[N, W], error) {
	if g == nil {
		return nil, errNilGraph
	}
	b := &Backend[N, W]{g: g}
	if !keyident.Exact[N]() {
		c, ok := nodeeditseam.KeyCodec(g).(txn.Codec[N])
		if !ok {
			return nil, errNoKeyCodec
		}
		b.codec = c
	}
	return b, nil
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

// newApplier returns the working state of a commit.
func (b *Backend[N, W]) newApplier() *applier[N, W] {
	k := keyident.New(b.codec)
	return &applier[N, W]{g: b.g, keys: k, ids: keyident.NewMap[N, uint64](k)}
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
		a = b.newApplier()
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
		a = b.newApplier()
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
//
// When ops that were written together are refused, the ops are applied again one by one, for
// the error of the first one that fails (noderun.go).
func (b *Backend[N, W]) update(ctx context.Context, a *applier[N, W], ops []txn.Op[N, W]) error {
	apply := func(tx *paged.Tx[N, W]) error { return a.apply(ctx, tx, ops) }
	err := b.g.Update(ctx, apply)
	if err != nil && a.repeatable(ctx, err) {
		a.single = true
		err = b.g.Update(ctx, apply)
	}
	return err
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
	g    *paged.Graph[N, W]
	tx   *paged.Tx[N, W]
	keys *keyident.Keys[N]

	// ids caches the node id of every key the attempt resolved to a live
	// node; a removed node's key is dropped.
	ids *keyident.Map[N, uint64]
	// handles maps the handles of the attempt's created relationships to
	// their record ids.
	handles map[uint64]uint64
	pending pendingEdge[N, W]
	// made lists the relationships the attempt created, in their order, and madeAt is the
	// place of each of the first len(madeAt) of them ([applier.own]).
	made   []madeRel
	madeAt map[uint64]int
	// pair is the pair that an op without a handle named last.
	pair pairRels[N]
	// types is the type that a later label op gives to the creation of an op, by the
	// place of that op in the buffer ([applier.planTypes]).
	types map[int]string
	plan  typePlan[N]
	// grouping writes consecutive property ops on one entity as one version of it
	// ([Backend.CommitOpsCreated]).
	grouping bool
	group    propGroup[N]
	// fold is the working memory of [applier.applyRun], refused the error of a fold in the
	// last attempt. single applies the ops one by one.
	fold    nodeFold
	refused error
	single  bool
}

// madeRel is a relationship the attempt created.
type madeRel struct{ id, handle uint64 }

// pairRels is what the attempt knows of the stored relationships of one pair. The pending
// creation is not among them.
type pairRels[N comparable] struct {
	valid    bool
	src, dst N
	snap     uint64 // the snapshot it was read at
	// rels are in the order in which [txn.OpRemoveEdge] takes them: those that were there
	// before the attempt by their ids, then those it created.
	rels []typedRel
	// types counts the relationships of each type.
	types map[string]int
}

// typedRel is a stored relationship with its type.
type typedRel struct {
	id  uint64
	typ string
}

// typePlan is the working state of [applier.planTypes]: the creations without a type so far.
type typePlan[N comparable] struct {
	pairs   *keyident.Map[[2]N, []int]
	handles map[uint64]int
}

// trim drops oversized working memory before the applier is pooled.
func (a *applier[N, W]) trim() {
	a.tx, a.grouping, a.single = nil, false, false
	a.dropGroup()
	if a.fold.large() {
		a.fold = nodeFold{}
	}
	if a.ids.Len() > maxRetainedEntries {
		a.ids = keyident.NewMap[N, uint64](a.keys)
	}
	if len(a.handles) > maxRetainedEntries {
		a.handles = nil
	}
	if cap(a.pending.props) > maxRetainedEntries {
		a.pending.props = nil
	}
	if cap(a.made) > maxRetainedEntries {
		a.made, a.madeAt = nil, nil
	}
	if len(a.types) > maxRetainedEntries {
		a.types, a.plan = nil, typePlan[N]{}
	}
	if cap(a.pair.rels) > maxRetainedEntries {
		a.pair = pairRels[N]{}
	}
	a.clear()
}

// clear empties the working memory of an attempt and keeps it for the next one.
func (a *applier[N, W]) clear() {
	a.refused = nil
	a.fold.reset()
	a.ids.Clear()
	clear(a.handles)
	clear(a.pending.props)
	a.pending = pendingEdge[N, W]{props: a.pending.props[:0]}
	a.made = a.made[:0]
	clear(a.madeAt)
	clear(a.types)
	clear(a.pair.types)
	clear(a.pair.rels)
	a.pair = pairRels[N]{rels: a.pair.rels[:0], types: a.pair.types}
}

// reset prepares the applier for one attempt on tx: Update may rerun the
// attempt on a fresh transaction, so nothing of an earlier attempt is kept.
func (a *applier[N, W]) reset(tx *paged.Tx[N, W]) {
	a.tx = tx
	a.dropGroup()
	if a.handles == nil {
		a.handles = make(map[uint64]uint64)
	}
	a.clear()
}

// apply writes ops, in order, through tx. Each op is a statement at the
// latest published commit (sprint decision D574): before it, the transaction's
// snapshot advances ([paged.Tx.AdvanceSnapshot]), so a commit that lands
// between two ops is read by the next one instead of refusing its writes, and
// a write still refuses a version committed after the op began (snapshot
// isolation within the op). Nothing read by an earlier op is written after the
// snapshot moved: the key-to-id cache is dropped, and a pending edge resolves
// its endpoints again ([applier.flush]). Ops written together are one statement.
func (a *applier[N, W]) apply(ctx context.Context, tx *paged.Tx[N, W], ops []txn.Op[N, W]) error {
	a.reset(tx)
	a.planTypes(ops)
	run, begun := 0, false // the ops from i on that change one node, and whether a part is written
	for i := 0; i < len(ops); i++ {
		moved, err := tx.AdvanceSnapshot()
		if err != nil {
			return err
		}
		if moved {
			a.ids.Clear()
		}
		if run == 0 && !a.grouping && !a.single {
			run, begun = a.nodeRun(ops[i:]), false
		}
		if run > 0 {
			n, folded, err := a.applyRun(ctx, ops[i:i+run], begun)
			if err != nil {
				if folded {
					a.refused = err
				}
				return fmt.Errorf("pagedcommit: op %d (kind %d): %w", i+n, ops[i+n].Kind, err)
			}
			run, begun = run-n, true
			i += n - 1
			continue
		}
		if err := a.applyOp(ctx, &ops[i]); err != nil {
			return fmt.Errorf("pagedcommit: op %d (kind %d): %w", i, ops[i].Kind, err)
		}
		if t, ok := a.types[i]; ok { // op i holds its creation pending
			a.pending.relType, a.pending.typed = t, true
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
		return a.typePair(ctx, op)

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
		pending, rels, err := a.pairTarget(ctx, op)
		if err != nil {
			return err
		}
		for _, rel := range rels.rels {
			if err := a.tx.SetRelProperty(ctx, rel.id, op.Key, op.Value); err != nil {
				return err
			}
		}
		if pending {
			a.setPendingProp(op.Key, op.Value)
		}
		return nil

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
		pending, rels, err := a.pairTarget(ctx, op)
		if err != nil {
			return err
		}
		for _, rel := range rels.rels {
			if _, err := a.tx.RemoveRelProperty(ctx, rel.id, op.Key); err != nil {
				return err
			}
		}
		if pending {
			a.delPendingProp(op.Key)
		}
		return nil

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
		a.pair.valid = false
		return nil
	case txn.OpRemoveEdge:
		if err := a.flush(ctx); err != nil {
			return err
		}
		return a.removeFirst(ctx, op.Src, op.Dst)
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
		a.ids.Delete(op.Src)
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
	if id, ok := a.ids.Get(key); ok {
		return id, nil
	}
	id, _, err := a.tx.MergeNode(ctx, key)
	if err != nil {
		return 0, err
	}
	a.ids.Set(key, id)
	return id, nil
}

// lookup returns the id of the live node keyed key, without creating it.
func (a *applier[N, W]) lookup(ctx context.Context, key N) (uint64, bool, error) {
	if id, ok := a.ids.Get(key); ok {
		return id, true, nil
	}
	id, ok, err := a.tx.NodeID(ctx, key)
	if err != nil || !ok {
		return 0, false, err
	}
	a.ids.Set(key, id)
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
	return a.pending.active && a.keys.Same(a.pending.srcKey, src) && a.keys.Same(a.pending.dstKey, dst)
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
		if !g.active || !g.node || !a.keys.Same(g.key, op.Src) {
			if err := a.flush(ctx); err != nil {
				return true, err
			}
			g.active, g.node, g.key = true, true, op.Src
		}
	case txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle:
		if a.pendingHandle(op) {
			return false, nil
		}
		if !g.active || g.node || g.handle != op.Handle || !a.keys.Same(g.key, op.Src) || !a.keys.Same(g.dst, op.Dst) {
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
	a.made = append(a.made, madeRel{id: id, handle: p.handle})
	if q := &a.pair; q.valid && a.keys.Same(q.src, p.srcKey) && a.keys.Same(q.dst, p.dstKey) {
		q.add(id, p.relType)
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
	v, done, err := b.view(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return joins(ctx, b.g, v.Snapshot(), id, src, dst, func(ctx context.Context, key N) (uint64, bool, error) {
		id, ok, err := v.NodeIDOf(ctx, key)
		return uint64(id), ok, err
	})
}

// RelRef is a relationship and its type: a plain value, safe for concurrent reads.
type RelRef struct {
	Type string
	ID   uint64
}

// RelsOfPair returns the relationships from the node keyed src to the one keyed dst at the
// newest committed state, in traversal order, which is not that of their creation.
//
// Safe for concurrent use.
func (b *Backend[N, W]) RelsOfPair(ctx context.Context, src, dst N) ([]RelRef, error) {
	v, done, err := b.view(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	s, ok, err := v.NodeIDOf(ctx, src)
	if err != nil || !ok {
		return nil, err
	}
	d, ok, err := v.NodeIDOf(ctx, dst)
	if err != nil || !ok {
		return nil, err
	}
	rels, err := v.RelsBetween(ctx, s, d)
	if err != nil {
		return nil, err
	}
	out := make([]RelRef, len(rels))
	for i, r := range rels {
		out[i] = RelRef{Type: r.Type, ID: r.Handle}
	}
	return out, nil
}

// RelType returns the type of relationship id at the newest committed state, and whether it
// exists.
//
// Safe for concurrent use.
func (b *Backend[N, W]) RelType(ctx context.Context, id uint64) (string, bool, error) {
	v, done, err := b.view(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	cur := b.g.Kernel().RelCursor()
	defer cur.Close()
	ok, err := cur.Single(ctx, v.Snapshot(), id)
	if err != nil || !ok {
		return "", false, err
	}
	name, _, err := b.g.Tokens().Resolve(ctx, record.TokenRelType, cur.Type())
	return name, true, err
}

// Retype replaces relationship id by one of type typ with the same nodes, weight and
// properties, in one transaction, and returns the id of the new one. A type is fixed at the
// creation, so a caller that keeps ids has to follow. It exists for the offline migration,
// whose log can type a relationship after its creation.
//
// Safe for concurrent use.
func (b *Backend[N, W]) Retype(ctx context.Context, id uint64, typ string) (created uint64, err error) {
	err = b.g.Update(ctx, func(tx *paged.Tx[N, W]) error {
		cur := b.g.Kernel().RelCursor()
		ok, err := cur.Single(ctx, tx.Snapshot(), id)
		if err != nil || !ok {
			cur.Close()
			if err == nil {
				err = fmt.Errorf("%w: %d", paged.ErrRelNotFound, id)
			}
			return err
		}
		src, dst := cur.Source(), cur.Target()
		var w W
		if c := b.g.WeightCodec(); c != nil {
			if raw := cur.Weight(); len(raw) > 0 {
				w, _, err = c.Decode(raw)
			}
		}
		cur.Close()
		if err != nil {
			return fmt.Errorf("pagedcommit: weight of relationship %d: %w", id, err)
		}
		vals, err := tx.View().RelPropertiesOf(ctx, id)
		if err != nil {
			return err
		}
		props := make([]paged.Property, 0, len(vals))
		for k, v := range vals {
			props = append(props, paged.Property{Key: k, Value: v})
		}
		if err := tx.DeleteRel(ctx, id); err != nil {
			return err
		}
		created, err = tx.CreateRel(ctx, src, dst, typ, w, props)
		return err
	})
	if err != nil {
		return 0, err
	}
	return created, nil
}

// view opens a read view at the newest committed state; done closes it.
func (b *Backend[N, W]) view(ctx context.Context) (v *paged.ReadView[N, W], done func(), err error) {
	view, err := b.g.View(ctx)
	if err != nil {
		return nil, nil, err
	}
	v, ok := view.(*paged.ReadView[N, W])
	if !ok {
		view.Close()
		return nil, nil, fmt.Errorf("pagedcommit: unexpected view %T", view)
	}
	return v, view.Close, nil
}

// pairTarget returns the stored relationships of the pair of op, and whether the pending
// creation is one of the pair too; a pending creation of another pair is written first.
func (a *applier[N, W]) pairTarget(ctx context.Context, op *txn.Op[N, W]) (pending bool, rels *pairRels[N], err error) {
	if pending = a.pendingPair(op.Src, op.Dst); !pending {
		if err := a.flush(ctx); err != nil {
			return false, nil, err
		}
	}
	rels, err = a.relsOfPair(ctx, op.Src, op.Dst)
	return pending, rels, err
}

// relsOfPair returns the stored relationships from srcKey to dstKey that the transaction
// sees. It reads them once for the ops that name the same pair at one snapshot.
func (a *applier[N, W]) relsOfPair(ctx context.Context, srcKey, dstKey N) (*pairRels[N], error) {
	q := &a.pair
	if q.valid && q.snap == a.tx.StartTS() && a.keys.Same(q.src, srcKey) && a.keys.Same(q.dst, dstKey) {
		return q, nil
	}
	clear(q.types)
	*q = pairRels[N]{src: srcKey, dst: dstKey, snap: a.tx.StartTS(), rels: q.rels[:0], types: q.types}
	src, ok, err := a.lookup(ctx, srcKey)
	if err != nil {
		return nil, err
	}
	var dst uint64
	if ok {
		if dst, ok, err = a.lookup(ctx, dstKey); err != nil {
			return nil, err
		}
	}
	if !ok {
		q.valid = true
		return q, nil
	}
	cur := a.g.Kernel().RelTraversalCursor()
	defer cur.Close()
	last, name := uint32(0), "" // relationships that follow one another mostly have one type
	own := false
	for cur.InitInto(ctx, a.tx.Snapshot(), src, record.Outgoing, nil, dst); cur.Next(); {
		if t := cur.Type(); t != last || len(q.rels) == 0 {
			if name, _, err = a.g.Tokens().Resolve(ctx, record.TokenRelType, t); err != nil {
				return nil, err
			}
			last = t
		}
		q.add(cur.RelID(), name)
		if !own && len(a.made) > 0 {
			own = a.own(cur.RelID()) > 0
		}
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	if own {
		slices.SortStableFunc(q.rels, func(x, y typedRel) int { return cmp.Compare(a.own(x.id), a.own(y.id)) })
	}
	q.valid = true
	return q, nil
}

// add appends relationship id of type typ.
func (q *pairRels[N]) add(id uint64, typ string) {
	q.rels = append(q.rels, typedRel{id: id, typ: typ})
	if q.types == nil {
		q.types = make(map[string]int)
	}
	q.types[typ]++
}

// own returns the place of relationship id among those the attempt created, from 1 on, and
// 0 for another one.
func (a *applier[N, W]) own(id uint64) int {
	if a.madeAt == nil {
		a.madeAt = make(map[uint64]int, len(a.made))
	}
	for i := len(a.madeAt); i < len(a.made); i++ {
		a.madeAt[a.made[i].id] = i + 1
	}
	return a.madeAt[id]
}

// removeFirst deletes one relationship from srcKey to dstKey: of those that were there
// before the attempt the one with the smallest id, which need not be the oldest, or else the
// first one that the attempt created.
func (a *applier[N, W]) removeFirst(ctx context.Context, srcKey, dstKey N) error {
	rels, err := a.relsOfPair(ctx, srcKey, dstKey)
	if err != nil || len(rels.rels) == 0 {
		return err
	}
	first := rels.rels[0]
	if err := a.tx.DeleteRel(ctx, first.id); err != nil {
		return err
	}
	rels.rels = rels.rels[1:]
	rels.types[first.typ]--
	if i := a.own(first.id); i > 0 {
		delete(a.handles, a.made[i-1].handle)
	}
	return nil
}

// typePair writes a label op on a pair. The previous engine gave the type to every
// relationship of the pair without one; when all had one, it did nothing if one of them had
// this type, and gave a second type to the pair otherwise. The relationships the buffer
// creates got their type at the creation ([applier.planTypes]). A relationship has one type,
// fixed at its creation, so the op fails, and changes nothing, where the previous engine
// would have changed the type of a relationship that exists.
func (a *applier[N, W]) typePair(ctx context.Context, op *txn.Op[N, W]) error {
	pending, rels, err := a.pairTarget(ctx, op)
	if err != nil {
		return err
	}
	untyped := rels.types[paged.DefaultRelType]
	if untyped > 0 && op.Label != paged.DefaultRelType {
		return fmt.Errorf("%w: changing the type of %d relationships without a type to %q", txn.ErrNotSupportedByPagedStore, untyped, op.Label)
	}
	if pending && !a.pending.typed {
		return a.typePending(op.Label)
	}
	if rels.types[op.Label] > 0 || pending && a.pending.relType == op.Label || !pending && len(rels.rels) == 0 {
		return nil
	}
	return fmt.Errorf("%w: a second relationship type %q on a pair whose relationships have other types", txn.ErrNotSupportedByPagedStore, op.Label)
}

// planTypes finds the type that the label ops of the buffer give to each relationship it
// creates: a type is fixed at the creation, which may come well before the label op. A
// buffer whose only creation is followed at once by its label op needs no plan.
func (a *applier[N, W]) planTypes(ops []txn.Op[N, W]) {
	creations, labels := 0, 0
	for i := range ops {
		switch ops[i].Kind {
		case txn.OpAddEdge, txn.OpAddEdgeWeighted, txn.OpAddEdgeH:
			creations++
		case txn.OpSetEdgeLabel, txn.OpSetEdgeLabelByHandle:
			labels++
			if creations == 1 && labels == 1 {
				if k := ops[i-1].Kind; k == txn.OpAddEdge || k == txn.OpAddEdgeWeighted || k == txn.OpAddEdgeH {
					labels = 0
				}
			}
		}
	}
	if creations == 0 || labels == 0 {
		return
	}
	if a.types == nil {
		a.types = make(map[int]string)
	}
	pl := &a.plan
	if pl.pairs == nil {
		pl.pairs, pl.handles = keyident.NewPairMap[N, []int](a.keys), make(map[uint64]int)
	}
	defer func() {
		pl.pairs.Clear()
		clear(pl.handles)
	}()
	for i := range ops {
		op := &ops[i]
		switch op.Kind {
		case txn.OpAddEdge, txn.OpAddEdgeWeighted, txn.OpAddEdgeH:
			pair := [2]N{op.Src, op.Dst}
			at, _ := pl.pairs.Get(pair)
			pl.pairs.Set(pair, append(at, i))
			if op.Handle != 0 {
				pl.handles[op.Handle] = i
			}
		case txn.OpSetEdgeLabelByHandle:
			if at, ok := pl.handles[op.Handle]; ok {
				if _, typed := a.types[at]; !typed {
					a.types[at] = op.Label
				}
			}
		case txn.OpSetEdgeLabel:
			pair := [2]N{op.Src, op.Dst}
			places, _ := pl.pairs.Get(pair)
			for _, at := range places {
				if _, typed := a.types[at]; !typed {
					a.types[at] = op.Label
				}
			}
			pl.pairs.Delete(pair)
		}
	}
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
