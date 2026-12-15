package lpg

import (
	"context"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ApplyVersioned runs fn as one write transaction WITHOUT excluding other
// writers: it holds the schema barrier in SHARED mode, so concurrent
// ApplyVersioned brackets overlap and are serialised only by the per-object
// latches that guard each version-chain head (rmp #2304).
//
// This is the ordinary write path — the Cypher engine's autocommit statement and
// the durable store's in-memory apply. [Graph.ApplyAtomically] remains the
// EXCLUSIVE bracket, and what is left inside it is catalog work: index and
// constraint registration, and the checkpointer's capture. See the visMu field
// comment for the division and for the prior art it follows.
//
// # What delivers atomic visibility now that a lock does not
//
// The guarantee is unchanged and its mechanism is different. Every version fn
// creates points at ONE commit record, and [Graph.endWrite] publishes that
// record's commit timestamp with a single atomic store, so a concurrent reader
// resolving through [mvcc.Visible] observes either every version of the
// transaction or none of them — however many stores they span, and whether or
// not any other writer is mid-apply. Exclusion made the same promise by making
// the interleaving impossible; versioning makes it by making the interleaving
// unobservable. That substitution is only sound because A1-A5 and B1 landed
// first: out-of-order commit publication (rmp #2298), a writer snapshot with a
// real transaction id (#2299), per-object write-write conflict detection
// (#2300), per-transaction commit state (#2301), WAL frame contiguity (#2302)
// and a publication order for the derived structures (#2303).
//
// # What the shared hold is still for
//
// Not writers — DDL. A schema change must see a graph in which no write is
// half-applied, and it has no snapshot to read that from because the catalog it
// mutates is not versioned. Holding this shared for the whole bracket, including
// the transaction's publication, is what lets [Graph.ApplyAtomically] wait for
// every in-flight write to become visible before it registers an index or
// validates a constraint. Memgraph draws the line in the same place — an
// ordinary write takes `main_lock_` with a `std::shared_lock` and only the
// index/constraint and durability transitions take it uniquely
// (memgraph/memgraph, branch master, read 2026-08-02;
// src/storage/v2/inmemory/storage.cpp) — and PostgreSQL expresses it through the
// conflict matrix, where an ordinary write's RowExclusiveLock does not conflict
// with itself and CREATE INDEX's ShareLock does (src/backend/storage/lmgr/lock.c,
// LockConflicts).
//
// # An error from fn does not abort the transaction
//
// fn's error is returned to the caller unchanged, but it does NOT abort the
// write: every version fn created before returning is published. The
// transaction is aborted only when a write conflict dooms it or the caller
// calls [WriteTx.Abandon] inside fn. A caller that needs all-or-nothing on its
// own failure must therefore abandon the transaction, use [Graph.ApplyDurable]
// (which abandons it when apply or durable fails), or undo its own writes
// inside fn from an undo log, as the Cypher engine does. For an abandoned
// transaction that kept no undo log, the adjacency entries it wrote are
// restored by [adjlist.AdjList.WithdrawTx].
//
// fn must not call [Graph.ApplyAtomically] or ApplyVersioned: the
// hold is shared, and Go's [sync.RWMutex] prefers a queued writer, so a nested
// shared acquisition deadlocks the instant one queues. Enforced by the same
// re-entrancy guard, under -race or -tags gograph_debug.
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend ([BackendData]) fn runs in ONE storage
// transaction that commits when fn returns nil and is rolled back — leaving
// nothing — when fn returns an error, abandons it, or panics (D565).
func (g *Graph[N, W]) ApplyVersioned(fn func(WriteTx) error) error {
	defer metrics.Time("graph.lpg.ApplyVersioned").Stop()

	_, err := g.bApply(context.Background(), fn, nil)
	return err

}

// ApplyDurable runs apply as one write transaction and, while every version it
// wrote is still UNCOMMITTED, runs durable — the caller's step that makes the
// transaction durable, a WAL append and fsync — and publishes the transaction
// only when both returned nil. It is the bracket of the durable store's commit
// ([github.com/FlavioCFOliveira/GoGraph/store/txn.Tx.Commit]).
//
// # Claims before the commit record
//
// A version a transaction has written and not committed is its CLAIM on what it
// wrote: every other writer's conflict test refuses it, and every reader steps
// back over it — a snapshot read, and every direct present-state accessor
// ([Graph.GetNodeProperty], [Graph.HasNodeLabel], [adjlist.AdjList.HasEdge] and
// the rest; see [Graph.latestCommitted]) except the eagerly maintained
// tombstone, label-index and count readers. Running apply first therefore takes
// the transaction's claims on every object it will write before durable logs
// anything, so a conflict refuses
// the transaction while nothing is durable, and once durable has returned nil
// nothing can refuse it: the publication that follows tests nothing. This is the
// order PostgreSQL and InnoDB keep — row locks are taken by the statements,
// before the commit record is written and flushed — and the order the Cypher
// engine's durable path already keeps (it applies, fsyncs inside its bracket,
// then publishes).
//
// # Outcomes
//
//   - apply returned an error, or a conflict doomed the transaction: it is
//     ABORTED, every version it wrote is withdrawn, durable is not called, and
//     the error is returned.
//   - durable returned an error: the transaction is aborted the same way and
//     durable's error is returned. durable must leave no durable record behind
//     on that path.
//   - both returned nil: the transaction publishes at one instant.
//   - apply or durable panicked: the transaction is aborted and the panic
//     continues to the caller.
//
// # Waiting instead of refusing
//
// The transaction's id carries [mvcc.BoundedTxBit]: it runs no caller code
// between its first write and its end, so a direct write that meets one of its
// versions waits for it instead of being refused ([Graph.direct]). In the other
// direction, an attempt refused by another bounded transaction is aborted and
// then PARKS on that transaction's end, in arrival order, and runs again from
// the start when it is woken; one refused by an implicit transaction or by an
// aborted version that is being withdrawn reruns after the short backoff a
// direct write uses. Both stay within the same budget, so a stalled fsync times
// its waiters out with the retryable refusal. It never waits holding a lock or
// a version, so two attempts cannot wait for each other. See txwait.go
// (rmp #2965, round 5) for the queue and its properties.
//
// Writes to one object serialise across this transaction's durable step: its
// versions are claims held until it is durable. That is inherent; the queue
// decides only who goes next. A refusal by an explicit transaction, which may be
// held open across client round-trips, is returned at once, and so is the last
// refusal once the budget is spent. apply must therefore be re-runnable; durable
// runs at most once.
//
// The transaction reads the latest committed state, as an implicit transaction
// does: it replays buffered operations, so it has no earlier snapshot to be
// stale against, and it conflicts with exactly the versions no transaction has
// committed.
//
// On a graph whose versioning substrate is disarmed (tests only) there is no
// version to claim with: durable runs first and apply after it.
//
// apply and durable must not call [Graph.ApplyAtomically] or
// [Graph.ApplyVersioned], for the reason given on ApplyVersioned.
//
// # Cancellation
//
// ctx bounds the WAITS only: the call returns ctx's error, wrapping
// [context.Canceled] or [context.DeadlineExceeded], when ctx is already done on
// entry or finishes while an attempt waits for the visibility gate behind a
// strong holder (rmp #2985), is parked behind another bounded transaction, or is
// backing off. Every such return happens before an attempt runs apply, so
// the transaction is aborted, holds nothing, has not run durable, and has handed
// on any waiters it inherited. ctx does NOT interrupt a running attempt: once
// apply has run, durable is called and the attempt ends as it decides, so a
// cancellation never leaves a durable record that was not published. An
// uncancellable ctx such as [context.Background] costs nothing extra.
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend ([BackendData]) apply runs in one storage
// transaction, durable runs after it, and the transaction commits — durably,
// through the store's own log — only when both returned nil; otherwise it is
// rolled back and leaves nothing (D565). apply runs once.
func (g *Graph[N, W]) ApplyDurable(ctx context.Context, apply func(WriteTx) error, durable func() error) error {
	defer metrics.Time("graph.lpg.ApplyDurable").Stop()

	_, err := g.bApply(ctx, apply, durable)
	return err

}

// BeginVersionedTx opens a write transaction that OUTLIVES a single statement, for
// a caller that runs several statements as one transaction — the Cypher engine's
// explicit transaction ([cypher.Engine.BeginTx]).
//
// # What it deliberately does NOT do — rmp #2305
//
// It takes NO LOCK. Until rmp #2305 an explicit write transaction acquired the
// schema barrier EXCLUSIVELY at BEGIN and held it until COMMIT or ROLLBACK, across
// client network round-trips and think-time. Over Bolt that meant one client which
// sent BEGIN and then stopped talking blocked EVERY other writer in the process for
// as long as its transaction stayed open. The audit called it the most consequential
// single fact in it, and the reason is structural: no MVCC engine behaves this way,
// because an open transaction is supposed to hold VERSIONS, not the engine.
//
// So the lock is not held across the transaction at all. Each statement takes the
// barrier SHARED for its own duration through [Graph.ApplyInVersionedTx], and
// between statements nothing is held.
//
// # What the transaction is, then
//
// It is the commit record. Every version the transaction's statements write is
// stamped with it, and [Graph.EndVersionedTx] publishes it ONCE — which is what
// makes a multi-statement transaction become visible at a single instant, and what
// makes a rolled-back one leave no trace. Atomicity comes from the record, not from
// exclusion; that is the whole point of doing this with MVCC.
//
// # Contract
//
// The caller MUST close the returned transaction with exactly one call to
// [Graph.EndVersionedTx], on every exit path including a panic, or its horizon slot
// stays pinned and no version it could reach is ever reclaimed. The returned value
// MUST be threaded into every write the transaction makes (via [Graph.Writer] or
// [Graph.ApplyInVersionedTx]) and never resolved from the graph's ambient slot: two
// concurrent explicit transactions overwrite that slot, and reading it would attribute
// one transaction's writes to the other (rmp #2320's defect class).
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend ([BackendData]) it opens one storage
// transaction; a failure to open it is reported by [WriteTx.Err] and refuses
// every write through the returned value. [Graph.EndVersionedTx] commits it,
// or rolls it back when it was abandoned (D565).
func (g *Graph[N, W]) BeginVersionedTx() WriteTx {

	return WriteTx{b: g.bBegin(context.Background())}

}

// ApplyInVersionedTx runs fn AS tx, holding the schema barrier SHARED for the
// duration of fn and nothing longer. It is the per-statement bracket of a
// multi-statement transaction opened with [Graph.BeginVersionedTx].
//
// The shared hold is what a statement genuinely needs: a catalog — the declared
// indexes and constraints, and the structures a DDL transition rebuilds — that does
// not change underneath it. It does not exclude another writer, and it must not:
// concurrent statements from different transactions overlap, and a collision
// between them is arbitrated by the version chain, not by this lock.
//
// It differs from [Graph.ApplyVersioned] in exactly one way, and it is the
// important one: ApplyVersioned opens and closes a transaction around fn, so each
// call is its own atomic unit, whereas this runs fn inside a transaction the caller
// already owns. Nothing is published when fn returns; publication happens once, in
// [Graph.EndVersionedTx].
//
// It also differs from [Graph.ApplyInsideLockedTx], which resolves the transaction
// from the graph's AMBIENT slot and is therefore only correct while a caller holds
// the barrier exclusively. This takes the transaction as a parameter for the reason
// rmp #2320 established: with concurrent writers the ambient slot names whichever
// transaction published last.
//
// The acquisition is bounded by ctx, so a caller with a deadline is not held by a
// concurrent DDL for longer than it agreed to wait (rmp #2174). When ctx finishes
// first, fn does NOT run, nothing is held, and ctx's error is returned — the
// caller's transaction remains open and usable.
//
// fn must not call [Graph.ApplyAtomically] or [Graph.ApplyVersioned]:
// the hold is shared, and Go's [sync.RWMutex] prefers a queued writer, so a nested
// shared acquisition deadlocks the instant one queues. Enforced by the re-entrancy
// guard under -race or -tags gograph_debug.
//
// Safe for concurrent use; each goroutine must pass its own transaction.
func (g *Graph[N, W]) ApplyInVersionedTx(ctx context.Context, tx WriteTx, fn func(WriteTx) error) error {

	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(tx)

}

// endVersionedTxInstant is [Graph.EndVersionedTx] reporting the instant the
// transaction published at, or zero when it published none. It exists for [Session],
// which records that instant as its read floor (rmp #2328).
func (g *Graph[N, W]) endVersionedTxInstant(tx WriteTx) uint64 {

	// A commit failure is kept on tx.b and reported by WriteTx.Err.
	ts, _ := tx.b.bEnd(context.Background(), nil)
	return ts

}

// applyVersionedInstant is [Graph.ApplyVersionedCtx] reporting the instant the
// transaction published at, or zero when it published none.
//
// It exists for [Session], which must record that instant as its read floor. The
// exported form does not return it because a caller that is not tracking a session
// has no use for it and would have to discard it at every call site.
// The results are NAMED on purpose: the instant is filled by the deferred finish,
// which runs after the return statement has evaluated its values. Returning a local
// would return the zero it held at that moment — which is exactly the bug the first
// draft of this function had.
func (g *Graph[N, W]) applyVersionedInstant(ctx context.Context, fn func(WriteTx) error) (ts uint64, err error) {
	defer metrics.Time("graph.lpg.ApplyVersionedCtx").Stop()

	return g.bApply(ctx, fn, nil)

}

// ApplyAtomicallyTx is [Graph.ApplyAtomically] for a caller that needs the
// transaction handle its bracket opened — the same exclusive bracket, with the
// handle passed in rather than left to be looked up.
//
// It is THE exclusive bracket for writes (rmp #2947): fn writes through
// [Graph.Writer] over the transaction it is handed, so every write shares one
// commit record, becomes visible at one instant, and is withdrawn whole if the
// bracket is doomed. A direct mutator called inside fn is NOT part of the
// bracket: it is an implicit transaction of its own, and the bracket's own
// uncommitted writes refuse it with [ErrDirectWriteConflict].
//
// It also lets the Cypher engine thread one shape of apply function over
// both the exclusive and the shared bracket ([Graph.ApplyVersioned]) and over
// [Graph.ApplyInsideLockedTx], instead of resolving the writer's transaction off
// the graph in three different places.
//
// On a graph with a storage backend ([BackendData]) fn runs in one storage
// transaction, committed when fn returns nil and rolled back — leaving
// nothing — otherwise (D565); the in-memory barrier is not taken.
func (g *Graph[N, W]) ApplyAtomicallyTx(fn func(WriteTx) error) error {

	_, err := g.bApply(context.Background(), fn, nil)
	return err

}

// ValidateNode enforces the installed validator's whole-node invariants
// against the current, complete label and property set of the node interned
// under n. It is the node-finalisation hook: a caller building a node (one
// [Graph.AddNode], then any number of [Graph.SetNodeLabel] and
// [Graph.SetNodeProperty] calls) invokes ValidateNode once the node is fully
// populated to reject it when it violates a required-property/existence
// constraint that the per-value [Graph.SetNodeProperty] check cannot detect.
//
// Enforcement is deliberately split from the mutation point. Per-property
// typing is checked eagerly inside [Graph.SetNodeProperty] because a single
// value can be judged in isolation; required-property existence cannot, since
// a legitimate node receives its label before the property that the label
// requires (for example CREATE (:User {email:'a@b'}) sets the User label
// before the email property). Validating existence at the mutation point would
// reject such a node mid-construction, so existence is enforced here instead,
// once the node is finalised.
//
// ValidateNode returns nil when no validator is installed, when the installed
// validator does not implement [NodeValidator], or when the node satisfies
// every whole-node invariant. It does not mutate the graph; on a non-nil
// return the caller is responsible for rolling back or discarding the
// half-built node.
//
// ValidateNode is safe for concurrent use, under the same per-operation
// snapshot contract as [Graph.NodeLabels] and [Graph.NodeProperties]: it reads
// a consistent label set and a consistent property bag, but a writer mutating
// the same node concurrently may change the node between the two reads. Build
// a node to completion before finalising it.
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

// AddNode inserts n if not already present. The error contract
// matches the underlying [adjlist.AdjList.AddNode]: callers must
// propagate [adjlist.ErrShardFull] when the responsible shard is at
// [adjlist.Config.MaxShardCapacity].
//
// AddNode also clears any tombstone on n: re-creating a node that was
// previously removed via [Graph.RemoveNode] brings it back to life under
// the same stable NodeID (resurrection). This is the single node-
// materialising entry point through which a delete→recreate cycle flows —
// in-process, on WAL replay, and on snapshot apply — so it is the one
// place that must revive. [Graph.SetNodeLabel] does not revive: a
// tombstoned node is never matched by a read clause, so a label can only
// reach a removed key after AddNode has already revived it.
//
// Index maintenance: AddNode delivers no change to the secondary indexes (see
// [ErrIndexedRawWrite]). Creating a new node changes no indexed state, so it is
// always admitted; REVIVING a removed node restores whatever labels and
// properties it kept, so while an index is registered a revival is refused with
// [ErrIndexedRawWrite] and changes nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an error
// wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the existence of the node it would
// create or revive. The refusal is retryable. See [ErrDirectWriteConflict].
func (g *Graph[N, W]) AddNode(n N) error {

	return g.backend.AddNode(n)

}

// Revive clears any tombstone on the node interned under key n, marking it
// live again. It is the exported, key-addressed inverse of [Graph.RemoveNode]
// used by the Cypher executor's transaction-undo path to restore a node that a
// failed write query had tombstoned. No-op when n was never interned or is not
// currently tombstoned. The clear is taken under the same lock as
// [Graph.IsTombstoned]/[Graph.LiveOrder], so it is atomic against those
// readers.
//
// Index maintenance: Revive delivers no change to the secondary indexes, so
// while an index is registered it is refused with [ErrIndexedRawWrite] and
// changes nothing. The engine's undo path revives through [WriteView.Revive].
//
// Revive is safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an error
// wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's existence. The refusal is
// retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) Revive(n N) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := w.MergeNode(ctx, n)
		return err
	})

}

// AddEdge inserts a directed edge from src to dst with weight w. The error
// contract matches the underlying [adjlist.AdjList.AddEdge]: callers must
// propagate [adjlist.ErrShardFull] when the responsible shard is at
// [adjlist.Config.MaxShardCapacity].
//
// AddEdge does NOT revive a tombstoned endpoint: only [Graph.AddNode]
// clears a tombstone. The contract is that callers materialise node
// patterns via AddNode before linking them, so a live edge is never
// created onto a logically-removed node. The query executor upholds
// this (CREATE routes every endpoint through the mutator's AddNode).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on either endpoint's existence or
// adjacency. The refusal is retryable. See [ErrDirectWriteConflict].
func (g *Graph[N, W]) AddEdge(src, dst N, w W) error {

	return g.backend.AddEdge(src, dst, w)

}

// AddEdgeLabeled inserts a directed edge from src to dst with weight w and tags
// it with the relationship-type name in a SINGLE adjacency operation: the type is interned
// and written into the edge's inline label slot AT insertion time, instead of
// the two-step [Graph.AddEdge] + [Graph.SetEdgeLabel] which copies the whole
// label column after the append. For a bulk labelled build this restores
// O(degree) amortised cost per source (the fused append is O(1) amortised),
// versus the O(degree²) a per-edge column copy-on-write would cost.
//
// AddEdgeLabeled is the labelled-build fast path. For the simple single-label
// case its observable result is identical to AddEdge followed by SetEdgeLabel:
// the type lands in the first dst-matching inline slot, so [Graph.EdgeLabels],
// [Graph.HasEdgeLabel], the per-slot label scan, and the TCK read path all see
// exactly the same derived label set. To ADD A SECOND distinct type to an
// already-labelled pair, or to (re)label a PRE-EXISTING edge, use
// [Graph.SetEdgeLabel]; that path keeps its general copy-on-write semantics and
// the overflow spill for multi-label pairs.
//
// The coarse src-keyed edge-label index (g.edgeIdx) is updated exactly as
// SetEdgeLabel updates it, so index-driven candidate enumeration is unaffected.
//
// AddEdgeLabeled honours the same error and revival contract as [Graph.AddEdge]:
// it propagates [adjlist.ErrShardFull] and does NOT revive a tombstoned
// endpoint. A repeated (src, dst) appends a parallel edge carrying the supplied
// type; callers that re-label an existing edge use SetEdgeLabel.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.AddEdge] (rmp #2947).
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeLabeled(src, dst N, w W, relType string) error {

	wt := w
	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		_, err := bwAddEdge(ctx, w, src, dst, wt, relType, nil)
		return err
	})

}

// AddEdgeLabeledWithProperty inserts a directed edge from src to dst with weight
// w, tags it with the relationship-type name, AND records one property (key, value) on it — all in a SINGLE adjacency
// operation. Both the type and the property value are written into the new edge's
// inline slot AT insertion time, instead of the three-step [Graph.AddEdgeLabeled]
// + [Graph.SetEdgeProperty] whose final step copies the whole per-source property
// column. For a bulk property-carrying build this restores O(degree) amortised
// cost per source (the fused append is O(1) amortised), versus the O(degree²) the
// per-edge column copy-on-write of [Graph.SetEdgeProperty] costs.
//
// AddEdgeLabeledWithProperty is the property-carrying labelled-build fast path.
// Its observable result is identical to AddEdgeLabeled followed by
// SetEdgeProperty for the simple single-edge-per-pair case the bulk builders use:
// the type lands in the first dst-matching inline slot and the value lands on the
// new slot's columnar block, so [Graph.EdgeProperties], [Graph.GetEdgeProperty],
// the per-pair coalesce, and the TCK read path all see exactly the same derived
// state. To set a SECOND property on the edge, or to mutate a PRE-EXISTING edge,
// use [Graph.SetEdgeProperty]; that path keeps its general copy-on-write
// semantics.
//
// If the installed [SchemaValidator] rejects the value the edge is NOT inserted
// and the error is returned (validation runs before any mutation), so the
// fused write keeps the same all-or-nothing contract as a validated
// SetEdgeProperty. AddEdgeLabeledWithProperty otherwise honours the same error
// and revival contract as [Graph.AddEdge]: it propagates [adjlist.ErrShardFull]
// and does NOT revive a tombstoned endpoint. A repeated (src, dst) appends a
// parallel edge carrying its own type and property.
//
// A date-shaped string value (a Cypher Date delivered as a SOH-tagged canonical
// string) is folded into the int32 epoch-day column exactly as SetEdgeProperty
// folds it, so it round-trips to a native Date through the Cypher read path.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.AddEdge] (rmp #2947).
//
// AddEdgeLabeledWithProperty is safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeLabeledWithProperty(src, dst N, w W, relType, key string, value PropertyValue) error {

	return g.addEdgePropBackend(src, dst, w, relType, key, value)

}

// AddEdgeH inserts a directed edge exactly like [Graph.AddEdge] but first
// allocates a stable per-edge handle for it and stamps that handle onto
// the adjacency slot (via [adjlist.AdjList.AddEdgeH]). It returns the
// handle so the caller can key per-instance edge metadata
// (SetEdgeLabelByHandle / SetEdgePropertyByHandle) by an identity that
// survives sibling-edge deletion, instead of the positional CREATE index
// that the old read path re-derived from CSR slot order.
//
// The returned handle is always non-zero and names the slot the call
// appended. See edge_handle.go.
//
// AddEdgeH honours the same error, revival and refusal contract as
// [Graph.AddEdge].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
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

// RemoveEdge removes one edge (src, dst) from the adjacency layer. When this leaves
// the endpoint pair with NO remaining edge — the last parallel edge between
// them is gone — RemoveEdge also strips the per-pair edge labels and edge
// properties, so re-creating an edge between the same endpoints later does
// not resurrect the removed edge's labels or properties (the edge analogue
// of node-tombstone hygiene). While any parallel edge between the pair
// survives, the shared per-pair label and property surfaces are left intact.
//
// RemoveEdge is the edge-deletion entry point used by the Cypher executor
// and WAL replay, so the in-memory state and the recovered state agree.
// Callers that operate purely on adjacency (e.g. search algorithms) may keep
// using [adjlist.AdjList.RemoveEdge] directly; that path does not touch
// labels or properties.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on either endpoint, either adjacency
// entry the removal replaces, or any per-edge record of the pair. The refusal is
// retryable. See [ErrDirectWriteConflict].
func (g *Graph[N, W]) RemoveEdge(src, dst N) error {

	return g.backend.RemoveEdge(src, dst)

}

// RemoveEdgeByHandle removes the single parallel edge instance identified by
// the stable handle on the (src, dst) pair — its adjacency slot (via
// [adjlist.AdjList.RemoveEdgeByHandle]) AND its per-handle label/property
// metadata (via [Graph.RemoveEdgeInstanceByHandle]) — leaving every sibling
// instance's slot, handle, and metadata intact. It returns true when a slot
// carrying handle was removed and false when none matched (already removed,
// wrong handle, or unknown endpoint).
//
// It is the instance-precise analogue of [Graph.RemoveEdge] (which removes the
// FIRST src→dst slot regardless of identity): a Cypher DELETE of a
// specifically-bound parallel-edge instance must retire the EXACT instance,
// not the lowest-indexed one (rmp #2018). Like RemoveEdge it applies edge
// tombstone hygiene on the per-pair coalesced surfaces: the shared per-pair
// labels and properties are captured before the adjacency removal and
// re-asserted onto the survivors when a sibling remains, and cleared when the
// removal leaves the pair fully disconnected (so a later re-add between the
// same endpoints does not resurrect stale labels/properties).
//
// A handle of 0 has no stable identity, so it falls back to [Graph.RemoveEdge]
// (first-match) and returns whether an edge was present — a caller that lost
// the handle still removes one edge rather than silently no-opping.
//
// RemoveEdgeByHandle is the by-handle edge-deletion entry point used by the
// Cypher executor and WAL replay, so the in-memory state and the recovered
// state agree.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.RemoveEdge] (rmp #2947), reporting false together with the refusal;
// a refused removal changed nothing.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) (bool, error) {

	var removed bool
	err := g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		removed, err = bwRemoveEdgeByHandle(ctx, w, src, dst, handle)
		return err
	})
	return removed && err == nil, err

}

// RemoveAllEdgesFrom removes all edges incident from src in O(d) time for a
// degree-d hub, rather than the O(d²) cost of d sequential [Graph.RemoveEdge]
// calls. After clearing the adjacency layer it also clears the per-pair edge
// state (labels, properties, handles, instance records, CREATE counters) for
// every endpoint pair that src was involved in, exactly as [Graph.RemoveEdge]
// does for each individual edge.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src, any neighbour, any adjacency
// entry the removal replaces, or any per-edge record of a pair it retires. The
// refusal is retryable.
//
// RemoveAllEdgesFrom is safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveAllEdgesFrom(src N) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveAllEdgesFrom(ctx, w, src)
	})

}

// SetNodeLabel attaches label to n, inserting n if needed. Returns
// the error from the underlying [adjlist.AdjList.AddNode] when the responsible
// shard is at [adjlist.Config.MaxShardCapacity], or [ErrIndexedRawWrite].
//
// Index maintenance: SetNodeLabel writes the graph directly and delivers no
// change to the secondary indexes, which only the engine's write path maintains.
// While any index is registered on, or being built for, [Graph.IndexManager] it
// is refused with [ErrIndexedRawWrite] and changes nothing; label an indexed
// graph through the engine, or before its first index is created.
//
// It refuses a label longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's labels or existence. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetNodeLabel(n N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeLabel(ctx, w, n, name)
	})

}

// RemoveNode marks the node n as removed. Subsequent reads through
// IsTombstoned / LiveOrder / TombstonedIDs treat n as absent. The underlying
// Mapper retains the slot (NodeID stability is a hard contract), but
// label, property, and adjacency reads on the tombstoned id remain
// safe; callers should also strip labels / properties / incident
// edges before calling RemoveNode so the tombstone reflects the
// fully-deleted node state. No-op when n was never interned or is
// already tombstoned.
//
// Index maintenance: RemoveNode delivers no change to the secondary indexes,
// which only the engine's write path maintains, so a node it retired stayed
// reachable through an index seek. While any index is registered on, or being
// built for, [Graph.IndexManager] it is refused with [ErrIndexedRawWrite] and
// changes nothing; delete from an indexed graph through the engine.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's existence, properties or labels, or on an arc
// touching it. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveNode(n N) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveNode(ctx, w, n)
	})

}

// RemoveNodeLabel detaches name from n. No-op if absent.
//
// Index maintenance: RemoveNodeLabel delivers no change to the secondary
// indexes, which only the engine's write path maintains. While any index is
// registered on, or being built for, [Graph.IndexManager] it is refused with
// [ErrIndexedRawWrite] and changes nothing.
//
// It refuses a label longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such label can exist,
// and the WAL-backed store refuses the same call.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's labels or existence. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveNodeLabel(n N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveNodeLabel(ctx, w, n, name)
	})

}

// HasNodeLabel reports whether n carries the named label.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabel(n N, name string) bool {

	return slices.Contains(g.bLabels(nil, nil, n), name)

}

// NodeLabels returns the names of every label attached to n in
// unspecified order.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabels(n N) []string {

	return g.bLabels(nil, nil, n)

}

// NodeLabelsByID is the NodeID-keyed counterpart of [Graph.NodeLabels]. It
// skips the external-key → NodeID Mapper lookup for callers that already hold
// the NodeID (the Cypher result-materialisation path), returning the label
// names in unspecified order, or nil when id carries no labels.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsByID(id graph.NodeID) []string {

	return g.bLabelsByID(nil, nil, id)

}

// ForEachNodeLabelByID streams the labels of the node identified by id, invoking
// visit once per resolved label name without materialising the []string that
// [Graph.NodeLabelsByID] returns. It is the allocation-fusing counterpart of
// NodeLabelsByID — the label analogue of [Graph.NodePropertiesByIDFunc] —
// chiefly for the snapshot writer, which re-keys every label into its own
// string table and would otherwise allocate a throwaway slice per node.
//
// Concurrency: visit runs while the node-label shard's read lock is held, so it
// observes a consistent snapshot of the node's labels relative to any concurrent
// writer holding the shard write lock — identical to [Graph.NodeLabelsByID].
// visit therefore MUST NOT call back into any Graph method that takes a
// node-label-shard lock (it would deadlock); copying the name string out is safe.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachNodeLabelByID(id graph.NodeID, visit func(name string)) {

	bVisitLabels(g.bLabelsByID(nil, nil, id), visit)

}

// ForEachNodeLabelByIDAsOf is [Graph.ForEachNodeLabelByID] as the node stood at
// snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// The bag is resolved BEFORE visit runs and no shard lock is held across it,
// which the plain form could not offer: a reconstructed version is a private
// copy, so there is nothing left to protect.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachNodeLabelByIDAsOf(id graph.NodeID, snap *Snapshot, visit func(name string)) {

	bVisitLabels(g.bLabelsByID(snap, nil, id), visit)

}

// HasNodeLabelByID is the NodeID-keyed, allocation-free counterpart of
// [Graph.HasNodeLabel]: it reports whether the node identified by id carries
// the named label without the external-key → NodeID Mapper lookup and without
// materialising the node's label slice (which [NodeLabelsByID] would).
//
// It backs the lazy `n:Label` predicate fast path in the Cypher engine, which
// holds the NodeID already and only needs a membership test. An unknown label
// name (never interned) is a definite "absent" answer, mirroring
// [Graph.HasNodeLabel].
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabelByID(id graph.NodeID, name string) bool {

	return slices.Contains(g.bLabelsByID(nil, nil, id), name)

}

// SetEdgeLabel attaches label to the directed edge (src, dst). The
// edge must already exist in the underlying adjacency list; otherwise
// the call is a no-op. The label is associated with the source
// NodeID's row in the edge index.
//
// The first relationship type of a pair is stored inline in the adjacency
// slot's label column; a second distinct type spills to the per-shard
// overflow store. The two together form the pair's derived label set
// returned by [Graph.EdgeLabels]. The whole update runs under the pair's
// edge-label shard write lock so the slot and overflow halves transition
// together with respect to a concurrent reader.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error
// wrapping [ErrTokenTooLong], before changing any state (rmp #2748). The error
// return is a breaking change: SetEdgeLabel used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src's adjacency or the pair's
// overflow relationship types. The refusal is retryable.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgeLabel(src, dst N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeLabel(ctx, w, src, dst, name)
	})

}

// HasEdgeLabel reports whether the directed edge (src, dst) carries
// name as a label.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasEdgeLabel(src, dst N, name string) bool {

	return slices.Contains(g.bEdgeLabels(nil, nil, src, dst), name)

}

// HasEdgeLabelAsOf is [Graph.HasEdgeLabel] as the edge stood at snap. A nil
// snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasEdgeLabelAsOf(src, dst N, name string, snap *Snapshot) bool {

	return slices.Contains(g.bEdgeLabels(snap, nil, src, dst), name)

}

// RemoveEdgeLabel detaches name from the directed edge (src, dst). It is the
// exported inverse of [Graph.SetEdgeLabel] used by the Cypher executor's
// transaction-undo path to strip a label a failed write query had attached.
// No-op when either endpoint is unknown, name was never interned, or the label
// is not present on the pair. Unlike [Graph.SetEdgeLabel] it does not require
// the edge to still exist in the adjacency, so it can also undo a label that
// was set on an edge later removed within the same failed statement.
//
// Like [Graph.clearPairSides], the coarse src-keyed edge label index
// (g.edgeIdx) is intentionally left untouched: it is read only as an
// over-approximation the executor verifies against the authoritative per-pair
// labels, so a stale entry can cost at most a filtered-out candidate, never a
// wrong result.
//
// RemoveEdgeLabel is safe for concurrent use.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error
// wrapping [ErrTokenTooLong] and changes nothing (rmp #2748). The error return
// is a breaking change: RemoveEdgeLabel used to return nothing.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.SetEdgeLabel] (rmp #2947).
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveEdgeLabel(src, dst N, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwRemoveEdgeLabel(ctx, w, src, dst, name)
	})

}

// EndVersionedTx closes a transaction opened with [Graph.BeginVersionedTx]: it
// publishes the transaction's commit record — making every version its statements
// wrote visible at ONE instant — or, if the transaction was doomed, marks the record
// aborted so none of them ever becomes visible. It then returns the transaction's
// horizon slot and recycles its state.
//
// It is idempotent for the zero value and for a graph whose versioning substrate is
// disarmed, so a caller may invoke it unconditionally on its teardown path.
//
// The publish runs under a SHARED hold on the schema barrier, matching every other
// write bracket, so a commit cannot land in the middle of a DDL transition. The hold
// is uncancellable: once a transaction's statements have applied, abandoning the
// publish would leave the record neither published nor aborted, which stalls the
// contiguous commit frontier permanently.
//
// Calling it exactly once per [Graph.BeginVersionedTx] is the caller's obligation.
// Twice would return an already-returned horizon slot and corrupt the reclamation
// watermark for every other transaction; never at all pins the slot forever.
//
// On a graph with a storage backend it commits the storage transaction, or
// rolls it back when it was abandoned; a commit failure is reported by
// [WriteTx.Err] on tx afterwards, and the transaction then left nothing. A
// second call does nothing.
func (g *Graph[N, W]) EndVersionedTx(tx WriteTx) {
	defer metrics.Time("graph.lpg.EndVersionedTx").Stop()
	_ = g.endVersionedTxInstant(tx)
}

// ApplyVersionedCtx is [Graph.ApplyVersioned] with the barrier acquisition bounded
// by ctx. It returns ctx's error — wrapping [context.Canceled] or
// [context.DeadlineExceeded] — without running fn if ctx finishes first, in which case
// NOTHING is held and no transaction was opened.
//
// # Why a writer still needs a deadline (rmp #2306)
//
// The shared hold is uncontended against other ordinary writes, which is the point of
// rmp #2320. It is NOT uncontended against the exclusive holders: a DDL statement, and
// an explicit multi-statement transaction that holds the barrier from BEGIN to COMMIT
// across client think-time. A writer arriving behind one of those waits for its whole
// tenure.
//
// Before this, that wait ignored the caller's context entirely, and the measurement is
// the reason this exists: with one explicit transaction open, an autocommit write
// carrying a 200 ms deadline blocked for TEN MINUTES and returned only when the test
// harness killed it. Retiring [Engine.writeMu] did not fix that — it moved the same
// unbounded wait from the writer mutex onto this barrier, which is exactly the shape
// rmp #2174 fixed for [Graph.LockBarrierCtx] and left unfixed here.
//
// rmp #2305 removes the transaction-lifetime hold and with it most of the reason to
// wait at all. The bound is still owed: a DDL statement legitimately excludes writers
// for as long as it runs, and a caller with a deadline is entitled to hear about it.
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend it is [Graph.ApplyVersioned]'s storage
// transaction, refused with ctx's error when ctx is done on entry.
func (g *Graph[N, W]) ApplyVersionedCtx(ctx context.Context, fn func(WriteTx) error) error {
	_, err := g.applyVersionedInstant(ctx, fn)
	return err
}
