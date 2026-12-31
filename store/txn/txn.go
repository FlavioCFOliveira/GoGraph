// Package txn is the transactional surface of a paged store: a [Store] opens
// transactions ([Tx]) that buffer mutations as [Op] values, and Commit hands
// the buffer to a [PagedBackend], which applies it through one storage
// transaction of the paged engine and commits it there.
//
// # Responsibility
//
// The package owns:
//
//   - the op buffer: the mutators of [Tx] ([Tx.AddNode], [Tx.AddEdge],
//     [Tx.SetNodeProperty], [Tx.CreateIndex] and the rest) stage [Op] values
//     and check each field as it is staged, so a label, key or value too long
//     for the format is refused at the call ([ErrFieldTooLong],
//     [CheckSchemaField]);
//   - the per-transaction cap on buffered ops ([DefaultMaxTxnOps],
//     [MaxTxnOpsUnlimited]; [ErrTransactionTooLarge]), checked before the
//     backend is called;
//   - writer admission and the quiesce gate ([Store.BeginCtx],
//     [Store.RunUnderCommitLock]);
//   - the codecs that turn a node key and an edge weight into bytes
//     ([Codec], [WeightCodec]), which the paged engine takes from
//     [Options].
//
// # Boundaries
//
// The package has no write-ahead log, page, version or snapshot of its own;
// [NewPagedStore] is its only constructor. Durability, claims, write-write
// conflict detection (first updater wins), undo and visibility belong to the
// backend that implements [PagedBackend]: store/txn/pagedcommit over graph/lpg/paged (the
// backend lives in its own package because graph/lpg/paged imports this one).
// The page and log formats are docs/storage-format-v1.md's.
//
// # Commit and rollback
//
// [Tx.Commit] and [Tx.CommitCtx] call [PagedBackend.CommitOps] once, with the
// whole buffer. They return nil only once the transaction's COMMIT record is
// durable and the transaction is visible. On any error nothing of the
// transaction is visible; an error that wraps [graph/mvcc.ErrSerializationConflict]
// is retryable with a new transaction. A transaction with no buffered op
// commits without calling the backend. [Tx.Rollback] drops the buffer: a
// transaction touches no page before Commit. An op the paged record model
// cannot express is refused by the backend with an error wrapping
// [ErrNotSupportedByPagedStore].
//
// # Concurrency
//
// A [Store] is safe for concurrent use by any number of goroutines, and the
// [PagedBackend] must be too. A [Tx] belongs to the goroutine that opened it.
// [Store.BeginCtx] only registers the transaction as an admitted writer and
// excludes no other writer, so independent transactions commit concurrently
// and a write-write collision is detected by the backend, not prevented here.
// [Store.RunUnderCommitLock] is the one exclusion: it closes the admission
// gate, waits for every admitted writer to finish, runs its function, then
// reopens the gate.
//
// # Legacy log frames
//
// The constants of the removed user-key WAL format ([OpRecordV1],
// [OpRecordV2], [OpRecordV3], [OpCommit]) stay because the offline migration
// (internal/migrate/legacylog) reads old logs by them. No store writes that
// format any more.
package txn

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrTxFinished is returned by operations on a transaction that has
// already been committed or rolled back.
var ErrTxFinished = errors.New("txn: transaction already finished")

// ErrReadOnlyStore reports a commit refused because the store is read-only.
//
// Deprecated: no function of this package returns it any longer; it is kept so
// that existing errors.Is checks and [store.ErrReadOnlyStore] still compile.
var ErrReadOnlyStore = errors.New("txn: store is read-only; refusing to commit")

// ErrTransactionTooLarge is returned by [Tx.Commit] when the transaction has
// buffered more than the store's per-transaction op cap (see
// [DefaultMaxTxnOps] and the maxTxnOps argument of [NewPagedStore]). The check
// runs before the backend is called, so a rejected transaction writes nothing.
//
// The cap is the "bounded resources" guard on the size of one op buffer: the
// backend applies the whole buffer in one storage transaction.
var ErrTransactionTooLarge = errors.New("txn: transaction exceeds the per-transaction op cap")

// DefaultMaxTxnOps is the default upper bound on the number of ops a single
// transaction may buffer before [Tx.Commit] rejects it with
// [ErrTransactionTooLarge]. [NewPagedStore] applies it when its maxTxnOps
// argument is 0. It is set high enough that ordinary transactions, the
// openCypher TCK (tiny transactions) and bulk writes stay well below it (it
// matches the engine's sibling pipeline-breaker caps such as
// [DefaultMaxResultRows], with headroom above them); callers that need an
// unbounded transaction opt out with [MaxTxnOpsUnlimited].
const DefaultMaxTxnOps = 16_000_000

// MaxTxnOpsUnlimited is the explicit opt-out sentinel for the maxTxnOps
// argument of [NewPagedStore]: pass this value to disable the per-transaction
// op cap entirely. It is distinct from zero, which selects [DefaultMaxTxnOps].
// Use it only when the caller can bound transaction size by another means.
const MaxTxnOpsUnlimited = -1

// ErrCommittedNotApplied reports a transaction that was made durable while a
// later in-memory apply step failed.
//
// Deprecated: no function of this package returns it any longer. It is kept
// only so that existing errors.Is checks still compile; such a check is always
// false.
var ErrCommittedNotApplied = errors.New("txn: transaction committed durably but in-memory apply failed; recovery will reconcile")

// OpKind enumerates the mutation kinds supported by a transaction.
type OpKind uint8

// Mutation kinds supported by a transaction. The values are stable
// identifiers: the old user-key WAL format wrote them to disk and
// internal/migrate/legacylog still reads them, so they never change.
const (
	// OpAddEdge buffers an AddEdge(src, dst, _) mutation without a weight
	// payload (the zero value of W). [Tx.AddEdge] buffers [OpAddEdgeH]; this
	// kind survives from the old log format.
	OpAddEdge OpKind = iota + 1
	// OpSetNodeLabel buffers a SetNodeLabel(node, label) mutation.
	OpSetNodeLabel
	// OpSetEdgeLabel buffers a SetEdgeLabel(src, dst, label) mutation.
	OpSetEdgeLabel
	// OpAddEdgeWeighted buffers an AddEdge(src, dst, w) mutation with a typed
	// weight payload, serialised by the store's [WeightCodec]. It survives from
	// the old log format; [Tx.AddEdge] buffers [OpAddEdgeH].
	OpAddEdgeWeighted

	// OpAddNode buffers an AddNode(key) mutation.
	OpAddNode
	// OpRemoveNode buffers the deletion of a node, see [Tx.RemoveNode]. In a log
	// of the previous engine it stripped the labels and properties.
	OpRemoveNode
	// OpRemoveNodeLabel buffers a RemoveNodeLabel(node, label) mutation.
	// The label is carried in the Label field of the Op.
	OpRemoveNodeLabel
	// OpSetNodeProperty buffers a SetNodeProperty(node, key, value) mutation.
	// Key is the property key; Value is the typed property value.
	OpSetNodeProperty
	// OpDelNodeProperty buffers a DelNodeProperty(node, key) mutation.
	// Key is the property key.
	OpDelNodeProperty
	// OpRemoveEdge buffers a RemoveEdge(src, dst) mutation.
	OpRemoveEdge
	// OpSetEdgeProperty buffers a SetEdgeProperty(src, dst, key, value) mutation.
	// Key is the property key; Value is the typed property value.
	OpSetEdgeProperty
	// OpDelEdgeProperty buffers a DelEdgeProperty(src, dst, key) mutation.
	// Key is the property key.
	OpDelEdgeProperty

	// OpCommit is a control record of the old user-key WAL format, not a
	// mutation: it marked the durable end of a transaction batch. No store
	// writes it any more and [Tx] never buffers it; the constant stays because
	// internal/migrate/legacylog reads old logs by it.
	OpCommit

	// Stage-2 stable-edge-handle op kinds. They are appended AFTER OpCommit
	// so every pre-existing OpKind value (and OpCommit itself) keeps its
	// stable wire identity; a WAL written by an older binary never carries
	// these kinds, and a reader that predates them surfaces them as unknown
	// kinds. They carry an 8-byte little-endian handle appended after the
	// body a same-kind handle-less op would carry (see the encode helpers).

	// OpAddEdgeH buffers an AddEdge(src, dst, w) mutation carrying a
	// transaction-local edge handle (see graph/lpg/edge_handle.go), which later
	// ops of the same buffer use to name the relationship. Emitted by
	// [Tx.AddEdge].
	OpAddEdgeH
	// OpSetEdgeLabelByHandle buffers a SetEdgeLabelByHandle(src, dst,
	// handle, label) mutation, persisting one parallel edge's per-CREATE
	// type so it survives recovery keyed to the stable handle rather than
	// collapsing into the per-pair union. The body is the edge-with-label
	// body followed by the 8-byte handle.
	OpSetEdgeLabelByHandle
	// OpSetEdgePropertyByHandle buffers a SetEdgePropertyByHandle(src, dst,
	// handle, key, value) mutation, persisting one parallel edge's
	// per-CREATE property. The body is the edge-property body followed by
	// the 8-byte handle.
	OpSetEdgePropertyByHandle
	// OpRemoveEdgeInstanceByHandle buffers a RemoveEdgeInstanceByHandle(src,
	// dst, handle) mutation, dropping one logical edge's per-handle metadata
	// on DELETE while leaving sibling handles untouched. The body is the
	// edge-no-tail body followed by the 8-byte handle.
	OpRemoveEdgeInstanceByHandle

	// Schema-DDL op kinds. [Tx.Commit] refuses them ([ErrNotSupportedByPagedStore]);
	// what follows describes them in a log of the previous engine, which the
	// migration reads. They are appended AFTER the Stage-2 handle ops so
	// every pre-existing OpKind value keeps its stable wire identity; a WAL
	// written by an older binary never carries these kinds, and a reader that
	// predates them surfaces them as unknown kinds. Unlike every mutation kind
	// above, a constraint op carries NO node-identifier endpoints — it is a
	// schema record, so its body is three length-prefixed strings (label,
	// property, name) preceded by a one-byte [ConstraintKind] tag, encoded
	// independently of the node [Codec]. The
	// recovery decoder returned the record beside the graph rather
	// than applying it to the graph, because constraint definitions are engine
	// schema, not graph topology.

	// OpCreateConstraint buffers a CREATE CONSTRAINT schema change: it records
	// that a UNIQUE or NOT NULL constraint named Name is declared on
	// (Label).Property. It is replayed on recovery to re-register the
	// constraint in the engine's registry. The op mutates no graph state.
	OpCreateConstraint
	// OpDropConstraint buffers a DROP CONSTRAINT schema change: it records that
	// the constraint on (Label).Property (kind ConstraintKind) named Name is
	// removed. It is replayed on recovery to suppress an earlier
	// OpCreateConstraint for the same key. The op mutates no graph state.
	OpDropConstraint
	// OpCreateIndex buffers a CREATE INDEX schema change: it records that a
	// secondary index named Name of the given IndexKind is built on
	// (Label).Property. It is replayed on recovery to re-register and re-backfill
	// the index in the index.Manager, so a user-created index survives a crash
	// and a restart (Durability + Consistency). The op mutates no graph state.
	OpCreateIndex
	// OpDropIndex buffers a DROP INDEX schema change: it records that the named
	// index is removed. It is replayed on recovery to suppress an earlier
	// OpCreateIndex for the same name. The op mutates no graph state.
	OpDropIndex

	// OpDelEdgePropertyByHandle buffers a DelEdgePropertyByHandle(src, dst,
	// handle, key) mutation, removing exactly one property key from one parallel
	// edge's per-instance property bag while leaving sibling handles untouched.
	// It is the single-key removal analogue of [OpSetEdgePropertyByHandle] and
	// the handle-keyed analogue of [OpDelEdgeProperty]: the body is the
	// edge-property body (NO value — the encoder
	// omitted it for any kind other than the two Set kinds)
	// followed by the 8-byte little-endian handle, byte-symmetric to how
	// [OpDelEdgeProperty] relates to [OpSetEdgeProperty]. It is appended after the
	// schema-DDL kinds so every pre-existing OpKind value keeps its stable wire
	// identity; a WAL written by an older binary never carries it, and a reader
	// that predates it surfaces it as an unknown kind. Emitted by the previous
	// engine's Cypher write path for REMOVE r.x / SET r.x = null on a bound
	// parallel relationship, so the per-instance removal survives recovery.
	OpDelEdgePropertyByHandle

	// OpRemoveEdgeByHandle buffers a RemoveEdgeByHandle(src, dst, handle)
	// mutation: it retires the single parallel edge instance identified by the
	// stable handle on the (src, dst) pair — its adjacency slot AND its
	// per-handle metadata — leaving sibling instances intact. It is the
	// instance-precise counterpart of [OpRemoveEdge] (which removes the FIRST
	// src→dst slot regardless of identity) and the adjacency-bearing companion
	// of [OpRemoveEdgeInstanceByHandle] (which drops only the per-handle
	// metadata): DELETE of a specifically-bound parallel relationship emits this
	// so the exact instance is gone after recovery, not the lowest-indexed one
	// (rmp #2018). The body is the edge-no-tail body ([Src, Dst, uint16=0])
	// followed by the 8-byte little-endian handle, byte-identical to
	// [OpRemoveEdgeInstanceByHandle] apart from the kind byte. It is appended
	// after every pre-existing OpKind so a WAL written by an older binary never
	// carries it, and a reader that predates it surfaces it as an unknown kind.
	OpRemoveEdgeByHandle

	// OpSetEdgePropertiesByHandle is a WAL record kind, never a buffered op: the
	// commit encoder writes a run of two or more consecutive
	// [OpSetEdgePropertyByHandle] ops of one transaction that name the same
	// (src, dst, handle) as one frame of this kind, so a relationship created
	// with n properties costs one frame instead of n (rmp #3154). Recovery
	// applies its entries in order, exactly as it would apply the n frames. The
	// body is the two codec-encoded endpoints, the 8-byte little-endian handle, a
	// uint16 entry count (at least 2), then per entry a uint16-length-prefixed
	// key and the encoded property value.
	// It is written only in WAL frame version 3, which every build that predates
	// it refuses.
	OpSetEdgePropertiesByHandle
)

// ConstraintKind is the wire tag distinguishing UNIQUE from NOT NULL in an
// [OpCreateConstraint] / [OpDropConstraint] body. The values are stable wire
// identifiers and must not be reordered or reused; they mirror the engine-side
// exec.ConstraintKind without importing that package (the store layer stays
// decoupled from the Cypher executor).
type ConstraintKind uint8

const (
	// ConstraintUnique tags a UNIQUE constraint.
	ConstraintUnique ConstraintKind = iota
	// ConstraintNotNull tags a NOT NULL constraint.
	ConstraintNotNull
	// ConstraintPropertyType tags a property-type constraint (rmp #2202). Its
	// [OpCreateConstraint] / [OpDropConstraint] body carries a fourth,
	// uint16-length-prefixed string after the name: the canonical type text
	// ([Op.PropertyType]). A frame carrying it is written with the
	// [OpRecordV4] marker so a build that predates it refuses the log instead
	// of misreading the kind as NOT NULL.
	ConstraintPropertyType
)

// IndexKind is the wire tag distinguishing hash from btree in an
// [OpCreateIndex] / [OpDropIndex] body. The values are stable wire identifiers
// and must not be reordered or reused; they mirror the IR-side ir.IndexType
// without importing that package (the store layer stays decoupled from the
// Cypher executor).
type IndexKind uint8

const (
	// IndexKindHash is a hash-based exact-match index.
	IndexKindHash IndexKind = iota
	// IndexKindBTree is a B-tree range index.
	IndexKindBTree
	// IndexKindRelHash is a relationship-property index served by equality
	// (rmp #2166). For it Label holds the relationship type.
	IndexKindRelHash
	// IndexKindRelBTree is a relationship-property index served by equality
	// and range (rmp #2166).
	IndexKindRelBTree
	// IndexKindRelLookup is the relationship-type (LOOKUP) index over every
	// relationship type (rmp #2166); Label and property are empty.
	IndexKindRelLookup
	// IndexKindBSI is a bit-sliced index over an INTEGER node property (rmp
	// #3200). Only its definition is durable; the structure is rebuilt from
	// the graph on open.
	IndexKindBSI
)

// Op-record version markers. The marker is a single byte written at
// offset zero of every v2 WAL payload. v1 records have no marker —
// their first byte is the [OpKind] value (always 1..3 today, with
// room to grow into the low region of the byte space). We pick a v2
// marker far outside the [OpKind] range so a v1-vs-v2 reader can
// disambiguate by peeking the first byte: any payload that starts
// with OpRecordV2 is necessarily a v2 frame because no legitimate
// OpKind value reaches 0xFE.
//
// 0xFE is chosen specifically because it leaves 0x00..0x0F free for
// future OpKind growth, is not a printable ASCII character (so
// hex-dumped logs are visually unambiguous), and is one less than the
// universally-recognised "all bits set" sentinel 0xFF — leaving room
// for at least one further version bump (e.g. OpRecordV3 = 0xFD) in
// the same disambiguation scheme.
const (
	// OpRecordV1 is the reserved logical version of the legacy untagged
	// record format. This format is no longer produced — the v1 store
	// constructor and its encoder were removed — and any v1 frame found
	// on disk is rejected on read by the migration (internal/migrate/legacylog). The constant is
	// retained (value 0) as a RESERVED sentinel so the rejection path and
	// its tests can name the version they refuse; it is never written to
	// disk and must not be reused for a new record version.
	OpRecordV1 uint8 = 0
	// OpRecordV2 is the magic byte that marks the start of a v2-tagged
	// op record. See the package doc above for the rationale.
	OpRecordV2 uint8 = 0xFE
	// OpRecordV3 is the magic byte that marks the start of a v3-tagged
	// op record. A v3 payload is laid out as:
	//
	//	uint8  version (OpRecordV3 = 0xFD)
	//	uint8  kind    (an [OpKind], or [OpCommit] for the commit marker)
	//	uint64 txnSeq  little-endian per-Store transaction sequence
	//	...    the same body bytes a v2 record of this kind carries...
	//
	// v3 adds the txnSeq word and the [OpCommit] marker so a multi-op
	// transaction is recovered atomically: recovery buffers a v3
	// transaction's ops and applies them only on reading the matching
	// OpCommit. The body after the txnSeq word is byte-identical to the
	// v2 body for the same kind, so the recovery decoder reuses the v2
	// body walk. 0xFD is the value reserved for OpRecordV3 in the
	// disambiguation scheme documented above; a v1/v2/v3 reader peeks the
	// first byte to select the decoder.
	OpRecordV3 uint8 = 0xFD
	// OpRecordV4 is the marker of a v4-tagged op record (rmp #2202, design
	// docs/design-schema-indexes-376.md §2.1). Its layout is byte-identical to
	// a v3 record; only the marker differs. It is written for exactly the
	// frames that carry a schema record an older build would misread — today a
	// property-type constraint — and for nothing else, so a store that holds no
	// such record stays readable by every older build. A build that predates
	// it rejects the frame with recovery.ErrUnsupportedRecordVersion, which is
	// fail-stop on open: it refuses the store instead of replaying the record
	// as something else. 0xFB is the next value of the disambiguation scheme
	// documented above that no payload uses: 0xFC is taken by the WAL's
	// control records (store/wal.ControlRecordTag).
	OpRecordV4 uint8 = 0xFB
)

// codecHolder is the type-erased view of [Codec] used by Store so the
// Store struct itself carries the codec without re-parameterising on the
// concrete codec implementation. Methods on the holder are called from
// the Commit fast path; the indirection is a single interface dispatch
// per op.
type codecHolder[N comparable] interface {
	Codec[N]
}

// Options carries the codecs of a [Store] built by [NewPagedStore]. Codec is
// required; a nil WeightCodec makes [Tx.AddEdge] refuse a non-zero weight with
// [ErrNoWeightCodec].
type Options[N comparable, W any] struct {
	// Codec serialises endpoint identifiers. Must not be nil.
	Codec Codec[N]
	// WeightCodec serialises edge weights. May be nil.
	WeightCodec WeightCodec[W]
}

// Store opens transactions over a paged storage engine. It holds the
// [lpg.Graph] the engine reports through ([Store.Graph]), the codecs, the
// per-transaction op cap and the [PagedBackend] every commit goes through. It
// has no write-ahead log of its own: durability is the backend's.
//
// Concurrency: a Store is safe for concurrent use. Any number of goroutines may
// call Begin/BeginCtx; transactions do not serialise on a semaphore, so more
// than one Tx is active at any moment. [Store.RunUnderCommitLock] is the one
// thing that DOES exclude writers: it closes the admission gate and drains the
// admitted writers to zero, so the store's owner can quiesce it.
//
// Admission is cancellable, which is the property a deadline-bearing caller
// needs: [Store.BeginCtx] waits on the current quiesce against ctx.Done() and
// returns the context error without blocking for the quiesce's full
// duration. A [sync.Mutex] cannot honour a deadline while it is contended;
// waiting on the quiesce channel can, which is what makes the engine write
// path ([cypher.Engine.RunInTx]) respect a caller's deadline.
//
// There is no longer any mutual exclusion between writers to preserve. A
// write-write collision is DETECTED by MVCC first-updater-wins on the version
// chain and reported as a retriable error wrapping
// [graph/mvcc.ErrSerializationConflict], rather than prevented by admission.
type Store[N comparable, W any] struct {
	codec  codecHolder[N]
	wcodec WeightCodec[W]

	g *lpg.Graph[N, W]

	// paged is the paged storage engine the store commits through
	// ([NewPagedStore], task 3445); nil for an in-memory store. Fixed at
	// construction, so it is read without synchronisation.
	paged PagedBackend[N, W]

	// opLists holds the buffers of ended transactions (*[]Op[N, W], oplist.go).
	opLists sync.Pool

	inflightCond *sync.Cond

	// quiesceDone is the WRITER-ADMISSION GATE, and it is the whole of what
	// replaced the single-writer semaphore (rmp #2306).
	//
	// nil is the steady state: writers are admitted freely and concurrently, so
	// nothing here serialises independent transactions. It is non-nil only while a
	// quiesce ([Store.RunUnderCommitLock]) is in progress, and is closed when that
	// quiesce ends, which wakes every writer parked in [Store.enterWriter].
	//
	// The distinction from the semaphore it replaced matters. That semaphore did
	// two unrelated jobs with one primitive: it serialised writers (concurrency
	// control, which MVCC now owns outright) and it doubled as the quiesce
	// boundary. Keeping only the second job makes this a genuine quiesce
	// primitive — a barrier that is closed only when somebody actually needs the
	// store still — and it costs an admitted writer nothing beyond the in-flight
	// registration it already performed.
	//
	// Guarded by inflightMu, which also guards inflight, so closing the gate and
	// reading the in-flight count are one atomic step: that is what makes the
	// drain sound.
	quiesceDone chan struct{}

	// maxTxnOps is the per-transaction op cap enforced at commit: a
	// transaction buffering more than this many ops is rejected with
	// [ErrTransactionTooLarge] before the backend is called. The value is
	// normalised at construction time ([resolveMaxTxnOps]): 0 becomes
	// [DefaultMaxTxnOps], and [MaxTxnOpsUnlimited] becomes 0 here, meaning "no
	// cap". It is set once in the constructor and read-only thereafter, so it
	// needs no synchronisation.
	maxTxnOps int

	// inflight counts ADMITTED WRITERS: incremented in [Store.enterWriter] when a
	// transaction is admitted at Begin, decremented in [Store.exitWriter] when its
	// Commit / Rollback has entirely finished. It therefore covers a
	// transaction's WHOLE lifetime.
	//
	// That is one window, where there used to be two abutting ones: the semaphore
	// covered Begin through the append, and this counter covered the append through
	// the end of the commit. A quiesce needed both, and needed them to abut
	// exactly. Merging them removes the seam rather than reasoning about it.
	inflight int

	// --- quiesce boundary (#1507, reshaped by rmp #2306) ---
	//
	// [Store.RunUnderCommitLock] — the seam the store's owner uses to exclude
	// the commit path while it closes the engine — must exclude every admitted
	// writer from Begin to the end of its Commit or Rollback.
	//
	// It does that with the admission gate (quiesceDone) and the admitted-writer
	// count (inflight), both guarded by inflightMu: close the gate so no new
	// writer is admitted, then drain the count to zero so every admitted one has
	// finished.
	inflightMu sync.Mutex
}

// resolveMaxTxnOps normalises the maxTxnOps constructor argument to the
// internal convention used by [Store.maxTxnOps]: 0 (the implicit value the
// uncapped constructors pass) selects [DefaultMaxTxnOps]; [MaxTxnOpsUnlimited]
// (-1) selects 0, meaning "no cap"; any other positive value is taken
// verbatim. This mirrors the engine's sibling pipeline-breaker cap
// resolvers (e.g. cypher.resolveMaxResultRows).
func resolveMaxTxnOps(maxTxnOps int) int {
	switch maxTxnOps {
	case 0:
		return DefaultMaxTxnOps
	case MaxTxnOpsUnlimited:
		return 0
	default:
		return maxTxnOps
	}
}

// Close releases nothing and returns nil: a paged store owns no resource of
// its own (the graph and its engine are closed by their owner). It exists so
// the store's owner can close it unconditionally. Safe for concurrent use.
func (s *Store[N, W]) Close() error { return nil }

// Codec returns the [Codec] installed on the Store. The returned value
// is the same one passed to [NewPagedStore] in [Options].
// Callers should treat the return as read-only.
func (s *Store[N, W]) Codec() Codec[N] { return s.codec }

// WeightCodec returns the [WeightCodec] installed on the Store, or nil
// if the store was constructed without one. Callers should treat the
// return as read-only.
func (s *Store[N, W]) WeightCodec() WeightCodec[W] { return s.wcodec }

// MaxTxnOps returns the resolved per-transaction op cap enforced by
// [Tx.Commit], or 0 when the cap is disabled ([MaxTxnOpsUnlimited]). A
// transaction buffering more than a non-zero cap is rejected with
// [ErrTransactionTooLarge] before the backend is called.
func (s *Store[N, W]) MaxTxnOps() int { return s.maxTxnOps }

// Graph returns the underlying mutable graph.
//
// Reads through the returned [lpg.Graph] are partial-transaction-free and
// cross-substructure-consistent ONLY when performed through an MVCC SNAPSHOT
// ([lpg.Graph.BeginRead] plus [lpg.Graph.ReadAt], released with
// [lpg.Graph.EndRead]).
// A direct accessor call made outside a snapshot (HasNodeLabel, NodeProperties,
// AdjList().Neighbours, and the like) remains per-operation
// atomic, but may observe a multi-operation transaction half-applied — for
// example the edge of an edge-plus-labels write before its endpoint labels.
// An embedding application that reads this graph concurrently with committing
// transactions must therefore take a snapshot for its reads; writes go through
// the [Tx] API, which applies them under [lpg.Graph.ApplyVersioned] and publishes
// each transaction with one atomic store into its shared commit record.
//
// The cross-substructure half of that guarantee is measured, not assumed: rmp
// #2378 found that a snapshot re-evaluated visibility per substructure against a
// mutable commit timestamp and so could straddle a commit, and fixed it in commit
// 509929e2 by pinning the verdict per commit record — zero tears in 300 runs
// against a pre-fix 2 to 5 per 100.
//
// (This paragraph used to say the guarantee held only inside lpg.Graph.View, and
// then that lpg.Graph.View did not provide it either since rmp #2320. rmp #2344
// removed that method outright; the snapshot is the only reader now.)
//
// See the lpg package documentation and docs/isolation-design.md for the full
// contract.
//
// (This used to end "and the tracked lock-free per-shard snapshot that will make every
// read transaction-consistent without the barrier". That work is not tracked and will
// not happen: rmp #2051's single atomically-published root was closed as SUPERSEDED in
// sprint 334 — per-object version chains deliver the same guarantee and are what both
// reference engines do. Every read IS transaction-consistent without the barrier
// already, by carrying an instant. rmp #2314.)
func (s *Store[N, W]) Graph() *lpg.Graph[N, W] { return s.g }

// enterWriter admits a writer and registers it as in-flight, honouring ctx.
//
// In the steady state — no quiesce in progress — it does NOT block: any number of
// writers are admitted concurrently, which is the point of retiring the
// single-writer semaphore (rmp #2306). It blocks only while a
// [Store.RunUnderCommitLock] has the admission gate closed, and it honours the
// caller's deadline throughout, which is the property the old cancellable
// semaphore acquire existed to provide (rmp #2174).
//
// The wait costs no goroutine: a parked writer selects on the current quiesce's
// done channel against ctx.Done(). The loop re-checks under the mutex after each
// wake because a second quiesce may have started in between; closing the gate is
// not the same as holding it.
//
// A nil return means the writer is registered and the caller MUST call
// [Store.exitWriter] exactly once.
func (s *Store[N, W]) enterWriter(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.inflightMu.Lock()
		if s.quiesceDone == nil {
			s.inflight++
			s.inflightMu.Unlock()
			return nil
		}
		done := s.quiesceDone
		s.inflightMu.Unlock()
		metrics.IncCounter("store.txn.enterWriter.blocked", 1)
		select {
		case <-done:
		case <-ctx.Done():
			metrics.IncCounter("store.txn.enterWriter.errors", 1)
			return ctx.Err()
		}
	}
}

// exitWriter deregisters an admitted writer, waking a draining quiesce when the
// count reaches zero. It must be called exactly once for every successful
// [Store.enterWriter]; an unpaired call would let a quiesce believe the store is
// still while a transaction is running.
func (s *Store[N, W]) exitWriter() {
	s.inflightMu.Lock()
	s.inflight--
	if s.inflight == 0 {
		s.inflightCond.Broadcast()
	}
	s.inflightMu.Unlock()
}

// RunUnderCommitLock runs fn with the store QUIESCED: it closes the admission
// gate so no further writer is admitted, then drains the already-admitted
// writers to zero, and only then runs fn. Both steps happen under one mutex, so
// a writer cannot slip in between them.
//
// It does NOT borrow a single-writer semaphore — there is none since rmp #2306.
// Two quiesces exclude each other explicitly (a second waits for the first to
// finish) rather than as a side effect of serialising every writer, which is
// what the retired semaphore did incidentally.
//
// While fn runs no transaction is between Begin and its Commit or Rollback, so
// fn is a store-wide operation (for example closing the engine) that no write
// can race.
//
// The drain is uncancellable. fn must not call [Store.Begin]/[Store.BeginCtx]
// or open a transaction on this store (the lock is not re-entrant — that
// would deadlock). fn MAY read the graph. fn's error is returned unwrapped.
//
// Concurrency: safe to call from any goroutine; it serialises against every
// transaction on the store.
func (s *Store[N, W]) RunUnderCommitLock(fn func() error) error {
	defer metrics.Time("store.txn.RunUnderCommitLock").Stop()
	s.inflightMu.Lock()
	// Two quiesces must not overlap: fn is a store-wide operation and running
	// two concurrently is unsafe. Wait for any in-progress quiesce to finish and
	// then re-check, because another waiter may win the gate first.
	for s.quiesceDone != nil {
		waitFor := s.quiesceDone
		s.inflightMu.Unlock()
		<-waitFor
		s.inflightMu.Lock()
	}
	// CLOSE THE GATE, then drain — both under the one mutex that guards them, so
	// no writer can be admitted between the two. Closing the gate stops NEW
	// writers; draining to zero waits out the ones already admitted, including
	// every committer inside its backend commit. Only then can fn run. The drain
	// is uncancellable.
	done := make(chan struct{})
	s.quiesceDone = done
	s.drainInflight()
	s.inflightMu.Unlock()

	err := fn()

	// Reopen the gate BEFORE waking the parked writers. In the other order a woken
	// writer re-checks, still sees a non-nil gate, and parks again on a channel
	// that is already closed — a busy spin instead of an admission.
	s.inflightMu.Lock()
	s.quiesceDone = nil
	s.inflightMu.Unlock()
	close(done)
	return err
}

// drainInflight blocks until no admitted writer remains. The caller must hold
// inflightMu AND have already closed the admission gate (quiesceDone != nil), or
// a newly admitted writer would make the count rise again after it reached zero
// and the drain would prove nothing. The wait is uncancellable.
func (s *Store[N, W]) drainInflight() {
	for s.inflight != 0 {
		s.inflightCond.Wait()
	}
}

// Begin opens a new transaction. The returned Tx holds the
// writer registration until Commit or Rollback runs. The admission is
// uncancellable; callers that need a deadline must use [Store.BeginCtx].
func (s *Store[N, W]) Begin() *Tx[N, W] {
	defer metrics.Time("store.txn.Begin").Stop()
	tx, _ := s.BeginCtx(context.Background())
	return tx
}

// BeginCtx is the context-aware variant of [Store.Begin].
//
// Admission does not wait for another writer: since rmp #2306 there is no
// single-writer lock to queue behind, so in the common case BeginCtx registers
// the writer and returns without blocking at all, however many writers are
// already in flight.
//
// It can still block for one reason — a quiesce
// ([Store.RunUnderCommitLock], used by store.DB.Close and the checkpointer) is
// draining the admitted writers to zero and admits nobody until it finishes.
// That wait is cancellable: BeginCtx selects against ctx.Done() and returns
// (nil, ctx.Err()) the instant ctx is cancelled or its deadline elapses, rather
// than blocking for the quiesce's full duration. This is what lets a
// deadline-bearing engine write ([cypher.Engine.RunInTx]) honour its deadline.
//
// On a nil error the returned Tx is a registered writer until Commit or
// Rollback runs; once admitted, further ctx checks happen at the caller's
// discretion. Registration is for quiesce accounting only — it excludes no
// other writer, and a collision with one is reported at commit as a retriable
// error wrapping [graph/mvcc.ErrSerializationConflict].
func (s *Store[N, W]) BeginCtx(ctx context.Context) (*Tx[N, W], error) {
	defer metrics.Time("store.txn.BeginCtx").Stop()
	if err := s.enterWriter(ctx); err != nil {
		metrics.IncCounter("store.txn.BeginCtx.errors", 1)
		return nil, err
	}
	t := &Tx[N, W]{store: s}
	t.takeOps()
	return t, nil
}

// Op is a single buffered mutation.
//
// The type carries the endpoint identifiers (Src, Dst), the edge weight
// (Weight), a string Label used by label ops, and Key / Value used by
// property ops. Fields are zero-valued for op kinds that do not require them.
type Op[N comparable, W any] struct {
	// Value is the typed property value for SetNodeProperty and SetEdgeProperty
	// ops. It is the zero PropertyValue for all other op kinds.
	Value    lpg.PropertyValue
	Src, Dst N
	Weight   W
	Label    string
	// Key is the property key for SetNodeProperty, DelNodeProperty,
	// SetEdgeProperty, and DelEdgeProperty ops.
	Key string
	// ConstraintName is the user-defined constraint name carried by the
	// schema-DDL op kinds ([OpCreateConstraint], [OpDropConstraint]). For
	// those kinds Label holds the constrained node label and Key holds the
	// constrained property; ConstraintKind selects UNIQUE vs NOT NULL. It is
	// the empty string for every other op kind.
	ConstraintName string
	// Handle is the stable per-edge handle carried by the Stage-2
	// handle-bearing op kinds ([OpAddEdgeH], [OpSetEdgeLabelByHandle],
	// [OpSetEdgePropertyByHandle], [OpRemoveEdgeInstanceByHandle]). It is 0
	// for every other op kind.
	Handle uint64
	Kind   OpKind
	// ConstraintKind selects UNIQUE vs NOT NULL for the schema-DDL op kinds.
	// It is the zero value ([ConstraintUnique]) and ignored for every other
	// op kind.
	ConstraintKind ConstraintKind
	// IndexKind selects hash vs btree for the index schema-DDL op kinds
	// ([OpCreateIndex], [OpDropIndex]). It is the zero value ([IndexKindHash])
	// and ignored for every other op kind.
	IndexKind IndexKind
	// PropertyType is the canonical type text of a [ConstraintPropertyType]
	// schema-DDL op (rmp #2202), e.g. "INTEGER | FLOAT". It is the empty
	// string for every other op.
	PropertyType string
}

// Tx is an in-progress transaction. It is registered as an admitted writer from
// [Store.Begin] / [Store.BeginCtx] until [Tx.Commit] or [Tx.Rollback] runs, and
// buffers its mutations in an unsynchronised slice. A Tx is therefore NOT safe
// for concurrent use: it is owned by the single goroutine that opened it, which
// must drive every operation and the terminal Commit/Rollback.
//
// DISTINCT transactions, by contrast, DO run concurrently. Until rmp #2306 they
// were serialised by a capacity-one semaphore; concurrency control is now MVCC
// alone, so two transactions overlap freely and a write-write conflict between
// them is detected and reported rather than prevented by exclusion.
type Tx[N comparable, W any] struct {
	store *Store[N, W]
	ops   []Op[N, W]
	list  *[]Op[N, W] // the box ops goes back to the store in; nil: none yet (oplist.go)
	// writerReleased records that this transaction's admitted-writer
	// registration has been handed back, so [Store.exitWriter] runs exactly once
	// per Tx no matter which of the three terminal paths gets there first.
	writerReleased bool
	finished       bool
	// localHandles counts the edge handles minted by this transaction of a
	// paged store ([Tx.nextEdgeHandle]).
	localHandles uint64
}

// releaseWriter hands this transaction's admitted-writer registration back to
// the store, exactly once per Tx.
//
// The registration is taken once, in [Store.BeginCtx], and two paths can reach
// its release: [Tx.Commit] and [Tx.Rollback] — and, on a panic, a containment
// boundary that calls Rollback after the commit's own deferred release has
// already run (rmp #2707). The guard keeps the
// decrement single: an unpaired exitWriter would drive the in-flight count
// negative, and drainInflight waits for exactly zero, so it would never return.
func (t *Tx[N, W]) releaseWriter() {
	if t.writerReleased {
		return
	}
	t.writerReleased = true
	t.store.exitWriter()
}

// SetNodeLabel buffers a SetNodeLabel(node, label) operation.
//
// It returns an error wrapping [ErrFieldTooLong] when label is longer than
// [lpg.MaxTokenLen], and buffers nothing in that case. This is the anchor for
// the shape every token-bearing mutator on [Tx] follows: the mutator that
// stages the field refuses it as it is staged, so the error names the call that
// carried the offending string and the caller can abandon the work before doing
// any of it (rmp #2747).
func (t *Tx[N, W]) SetNodeLabel(node N, label string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("node label", label); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetNodeLabel, Src: node, Label: label})
	return nil
}

// SetEdgeLabel buffers a SetEdgeLabel(src, dst, label) operation.
// The underlying edge must exist at apply time; otherwise the
// underlying SetEdgeLabel call is a documented no-op.
//
// It gives the type to every relationship from src to dst that this transaction created
// and that has no type. When none of the pair is without a type, it does nothing if one has
// this type. In every other case the type of a relationship that exists would have to change,
// and the commit fails with [ErrNotSupportedByPagedStore]: nothing is typed in part. v0.19.0
// typed such a relationship, or gave the pair a second type.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when label
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) SetEdgeLabel(src, dst N, label string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge label", label); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetEdgeLabel, Src: src, Dst: dst, Label: label})
	return nil
}

// AddNode buffers an AddNode(key) operation that interns key into the graph.
func (t *Tx[N, W]) AddNode(key N) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpAddNode, Src: key})
	return nil
}

// RemoveNode buffers the deletion of the node key, with its labels and properties.
// A key without a node is a no-op.
//
// The node must have no relationships by then: otherwise [Tx.Commit] fails with an
// error that wraps paged.ErrNodeHasRelationships, and nothing of the transaction is
// applied. Remove its relationships, those that end at it too, earlier in the same
// transaction or in one before. A node added later under the same key is a new one,
// without the labels and properties of the deleted node.
func (t *Tx[N, W]) RemoveNode(key N) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveNode, Src: key})
	return nil
}

// RemoveNodeLabel buffers a RemoveNodeLabel(node, label) operation.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when label
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) RemoveNodeLabel(node N, label string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("node label", label); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveNodeLabel, Src: node, Label: label})
	return nil
}

// validateProperty runs the graph's installed schema validator against a value
// about to be BUFFERED, so a refused write never reaches the write-ahead log.
//
// The ordering is the whole point (rmp #2602). Until the ACID audit of
// rmp #2965 [Tx.Commit] appended and fsynced every buffered op and only THEN
// applied them through lpg, which is where the graph's own validator hook
// lives — so before this guard existed, a value the schema refused was already
// durable when the rejection surfaced as [ErrCommittedNotApplied]. Commit now
// applies before the WAL, so the hook's refusal is returned with nothing
// durable even without this guard; refusing at staging still tells the caller
// at the call that carried the value. The live graph stayed clean, but recovery installs
// no validator, so replay materialised the refused value: MEASURED 2026-08-24,
// an `age` declared PropInt64 came back from a host crash as a STRING.
//
// That breaks the Consistency half of the ACID contract, which names
// label/property typing among the invariants a committed transaction must
// leave satisfied. Validating here also makes this path agree with the Cypher
// one, which has always validated before it buffered.
//
// The cost is deliberate and stated: the error now surfaces at BUFFER time
// rather than from Commit.
func (t *Tx[N, W]) validateProperty(propKey string, value lpg.PropertyValue) error {
	if t.store == nil || t.store.g == nil {
		return nil
	}
	return t.store.g.ValidateProperty(propKey, value)
}

// SetNodePropertyPreValidated buffers a SetNodeProperty op WITHOUT running the
// schema validator, for a caller that has ALREADY validated the value against
// the same graph.
//
// It was written for the Cypher engine, which performed the
// validated [lpg.WriteView] write and only then buffers the WAL op. Routing that
// caller through the validating [Tx.SetNodeProperty] would validate the same
// value TWICE, and a [lpg.SchemaValidator] is permitted to be stateful — a
// counting validator (reject the Nth write of this key) sees a different call
// sequence, which is not a hypothetical: it changed the outcome of
// cypher.TestByHandle_RollbackRevertsByHandle when rmp #2602 first added the
// buffer-time guard.
//
// USE ONLY when the value has already been validated. A caller that has not
// validated must use [Tx.SetNodeProperty], or a refused value reaches the WAL —
// which is the whole defect rmp #2602 closed.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) SetNodePropertyPreValidated(node N, propKey string, value lpg.PropertyValue) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("node property key", propKey); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetNodeProperty, Src: node, Key: propKey, Value: value})
	return nil
}

// SetEdgePropertyPreValidated is [Tx.SetNodePropertyPreValidated] for an edge
// property. The same contract and the same warning apply.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) SetEdgePropertyPreValidated(src, dst N, propKey string, value lpg.PropertyValue) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge property key", propKey); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetEdgeProperty, Src: src, Dst: dst, Key: propKey, Value: value})
	return nil
}

// SetEdgePropertyByHandlePreValidated is [Tx.SetNodePropertyPreValidated] for a
// per-instance edge property. The same contract and the same warning apply.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) SetEdgePropertyByHandlePreValidated(src, dst N, handle uint64, propKey string, value lpg.PropertyValue) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge property key", propKey); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetEdgePropertyByHandle, Src: src, Dst: dst, Handle: handle, Key: propKey, Value: value})
	return nil
}

// SetNodeProperty buffers a SetNodeProperty(node, propKey, value) operation.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) SetNodeProperty(node N, propKey string, value lpg.PropertyValue) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("node property key", propKey); err != nil {
		return err
	}
	if err := t.validateProperty(propKey, value); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetNodeProperty, Src: node, Key: propKey, Value: value})
	return nil
}

// DelNodeProperty buffers a DelNodeProperty(node, propKey) operation.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) DelNodeProperty(node N, propKey string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("node property key", propKey); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDelNodeProperty, Src: node, Key: propKey})
	return nil
}

// RemoveEdge buffers a RemoveEdge(src, dst) operation: it deletes one relationship from
// src to dst, and nothing when there is none.
//
// Of several relationships, do not rely on which one it deletes. v0.19.0 deleted the oldest;
// this store does not record their order. It takes the first in traversal order, as
// lpg.Graph.RemoveEdge does and always the same one within a snapshot, and one that this
// transaction created only when there is no other. It is not the one whose value the readers of
// the pair prefer, which is the last. To delete a certain one use [Tx.RemoveEdgeByHandle].
func (t *Tx[N, W]) RemoveEdge(src, dst N) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveEdge, Src: src, Dst: dst})
	return nil
}

// SetEdgeProperty buffers a SetEdgeProperty(src, dst, propKey, value) operation: it sets the
// property on every relationship from src to dst, those that this transaction created
// included, and does nothing when there is none. [Tx.SetEdgePropertyByHandle] sets it on one.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) SetEdgeProperty(src, dst N, propKey string, value lpg.PropertyValue) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge property key", propKey); err != nil {
		return err
	}
	if err := t.validateProperty(propKey, value); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetEdgeProperty, Src: src, Dst: dst, Key: propKey, Value: value})
	return nil
}

// DelEdgeProperty buffers a DelEdgeProperty(src, dst, propKey) operation: it removes the
// property from every relationship from src to dst. [Tx.DelEdgePropertyByHandle] removes it
// from one.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
func (t *Tx[N, W]) DelEdgeProperty(src, dst N, propKey string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge property key", propKey); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDelEdgeProperty, Src: src, Dst: dst, Key: propKey})
	return nil
}

// AddEdgeWithHandle buffers an [OpAddEdgeH] operation: an AddEdge(src, dst,
// w) carrying the supplied durable stable per-edge handle. The handle must
// be a value the caller minted from the graph's handle
// counter (or replayed from a durable record); it is written verbatim into
// the WAL frame and re-inserted on recovery via
// [lpg.Graph.AddEdgeHIfAbsent]. It exists so a parallel CREATE's handle is durable; the direct
// [Tx.AddEdge] path mints its own handle. Requires a weight codec.
func (t *Tx[N, W]) AddEdgeWithHandle(src, dst N, w W, handle uint64) error {
	if t.finished {
		return ErrTxFinished
	}
	if t.store.wcodec == nil {
		return ErrNoWeightCodec
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpAddEdgeH, Src: src, Dst: dst, Weight: w, Handle: handle})
	return nil
}

// SetEdgeLabelByHandle buffers an [OpSetEdgeLabelByHandle] operation,
// persisting `label` against one parallel edge's stable `handle` on the
// (src, dst) pair so the per-CREATE type survives recovery.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when label
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
//
// The handle is valid only while its relationship exists, and must be one of the pair: see
// [Tx.SetEdgePropertyByHandle].
func (t *Tx[N, W]) SetEdgeLabelByHandle(src, dst N, handle uint64, label string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge label", label); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetEdgeLabelByHandle, Src: src, Dst: dst, Handle: handle, Label: label})
	return nil
}

// SetEdgePropertyByHandle buffers an [OpSetEdgePropertyByHandle] operation,
// persisting key=value against one parallel edge's stable `handle` on the
// (src, dst) pair.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
//
// # How long a handle is valid
//
// The handle is one that [Tx.AddEdgeWithHandle] gave a relationship of this transaction, or the
// record id of an existing relationship. The latter is valid only while that relationship
// exists: some time after its deletion a new relationship gets the same id. When it is one of
// another pair, the commit fails with an error wrapping graph/lpg/paged.ErrRelNotFound. One of
// the SAME pair cannot be told from the old one, and is changed. This transaction reads nothing,
// so a handle that was read before it may be out of date: to change a relationship that others
// can delete, read and write it in one transaction of [lpg.Graph.ApplyVersioned], or in Cypher.
func (t *Tx[N, W]) SetEdgePropertyByHandle(src, dst N, handle uint64, propKey string, value lpg.PropertyValue) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge property key", propKey); err != nil {
		return err
	}
	if err := t.validateProperty(propKey, value); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpSetEdgePropertyByHandle, Src: src, Dst: dst, Handle: handle, Key: propKey, Value: value})
	return nil
}

// DelEdgePropertyByHandle buffers an [OpDelEdgePropertyByHandle] operation,
// removing exactly propKey from one parallel edge's per-instance property bag
// keyed to its stable `handle` on the (src, dst) pair, leaving sibling handles
// untouched. The single-key removal analogue of
// [Tx.SetEdgePropertyByHandle]; emitted for REMOVE r.x / SET r.x = null on a
// bound parallel relationship.
//
// It returns an error wrapping [ErrFieldTooLong], buffering nothing, when propKey
// does not fit its uint16 WAL length prefix — reject at the API, backstop at
// the encoder; see [Tx.SetNodeLabel] (rmp #2747).
//
// The handle is valid only while its relationship exists, and must be one of the pair: see
// [Tx.SetEdgePropertyByHandle].
func (t *Tx[N, W]) DelEdgePropertyByHandle(src, dst N, handle uint64, propKey string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("edge property key", propKey); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDelEdgePropertyByHandle, Src: src, Dst: dst, Handle: handle, Key: propKey})
	return nil
}

// RemoveEdgeInstanceByHandle buffers an [OpRemoveEdgeInstanceByHandle]
// operation, dropping the per-handle label and property metadata for one
// logical edge on DELETE while leaving sibling handles untouched.
func (t *Tx[N, W]) RemoveEdgeInstanceByHandle(src, dst N, handle uint64) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveEdgeInstanceByHandle, Src: src, Dst: dst, Handle: handle})
	return nil
}

// RemoveEdgeByHandle buffers an [OpRemoveEdgeByHandle] operation, retiring the
// single parallel edge instance identified by the stable handle on the (src,
// dst) pair — its adjacency slot and its per-handle metadata — while leaving
// sibling instances untouched. It is the instance-precise counterpart of
// [Tx.RemoveEdge]; emitted for DELETE of a specifically-bound parallel
// relationship so the exact instance is gone after recovery (rmp #2018).
//
// The handle is valid only while its relationship exists, and must be one of the pair: see
// [Tx.SetEdgePropertyByHandle]. Of a handle the pair does not have, nothing is removed.
func (t *Tx[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveEdgeByHandle, Src: src, Dst: dst, Handle: handle})
	return nil
}

// CreateConstraint buffers an [OpCreateConstraint], which no store accepts:
// [Tx.Commit] fails with an error that wraps [ErrNotSupportedByPagedStore], and
// nothing of the transaction is applied. Declare a constraint with the Cypher
// statement CREATE CONSTRAINT.
func (t *Tx[N, W]) CreateConstraint(kind ConstraintKind, label, property, name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpCreateConstraint, ConstraintKind: kind, Label: label, Key: property, ConstraintName: name})
	return nil
}

// CreatePropertyTypeConstraint buffers an [OpCreateConstraint] of kind
// [ConstraintPropertyType]. [Tx.Commit] refuses it as it refuses
// [Tx.CreateConstraint].
func (t *Tx[N, W]) CreatePropertyTypeConstraint(label, property, name, propertyType string) error {
	if t.finished {
		return ErrTxFinished
	}
	if err := checkWALSchemaString("constraint property type", propertyType); err != nil {
		return err
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpCreateConstraint, ConstraintKind: ConstraintPropertyType, Label: label, Key: property, ConstraintName: name, PropertyType: propertyType})
	return nil
}

// DropConstraint buffers an [OpDropConstraint], which [Tx.Commit] refuses as it
// refuses [Tx.CreateConstraint]. Use the Cypher statement DROP CONSTRAINT.
func (t *Tx[N, W]) DropConstraint(kind ConstraintKind, label, property, name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDropConstraint, ConstraintKind: kind, Label: label, Key: property, ConstraintName: name})
	return nil
}

// CreateIndex buffers an [OpCreateIndex], which [Tx.Commit] refuses as it refuses
// [Tx.CreateConstraint]. Use the Cypher statement CREATE INDEX.
func (t *Tx[N, W]) CreateIndex(kind IndexKind, label, property, name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpCreateIndex, IndexKind: kind, Label: label, Key: property, ConstraintName: name})
	return nil
}

// DropIndex buffers an [OpDropIndex], which [Tx.Commit] refuses as it refuses
// [Tx.CreateConstraint]. Use the Cypher statement DROP INDEX.
func (t *Tx[N, W]) DropIndex(name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDropIndex, ConstraintName: name})
	return nil
}

// Commit hands the buffered ops to the store's [PagedBackend] in one call and
// returns once the backend has committed them as one storage transaction.
//
// It returns nil only when the transaction's COMMIT record is durable and the
// transaction is visible. On any error nothing of the transaction is visible
// and the transaction is finished; a new transaction may retry the same ops.
// An error wrapping [graph/mvcc.ErrSerializationConflict] is a write-write
// conflict the backend could not wait out; it is retryable.
//
// A transaction with no buffered op commits without calling the backend, and a
// buffer longer than the store's op cap is refused with
// [ErrTransactionTooLarge] before the backend is called. An op the backend
// cannot express is refused with an error wrapping [ErrNotSupportedByPagedStore].
//
// Commit is [Tx.CommitCtx] with [context.Background]. Like every method of Tx
// it must be called by the goroutine that owns the transaction.
func (t *Tx[N, W]) Commit() error {
	return t.CommitCtx(context.Background())
}

// CommitCtx is [Tx.Commit] with ctx passed to the backend, which bounds its waits
// behind other writers. When ctx ends before the transaction commits, CommitCtx
// returns an error wrapping ctx's error ([context.Canceled] or
// [context.DeadlineExceeded], matched with [errors.Is]) with nothing visible. A
// transaction that committed is reported as committed even if ctx ended while
// it waited to become visible.
//
// Like every method of Tx it must be called by the goroutine that owns the
// transaction; concurrent CommitCtx calls on different transactions of one
// [Store] are safe.
func (t *Tx[N, W]) CommitCtx(ctx context.Context) error {
	defer metrics.Time("store.txn.Commit").Stop()
	if t.finished {
		metrics.IncCounter("store.txn.Commit.errors", 1)
		return ErrTxFinished
	}
	// The writer registration of [Store.BeginCtx] is released on every exit,
	// panic included, so a draining [Store.RunUnderCommitLock] cannot wait on
	// a commit that is gone.
	defer t.releaseWriter()

	if err := t.commitPaged(ctx); err != nil {
		metrics.IncCounter("store.txn.Commit.errors", 1)
		return err
	}
	return nil
}

// Rollback discards the buffered ops. A transaction touches no page before
// Commit, so there is nothing to undo.
func (t *Tx[N, W]) Rollback() error {
	defer metrics.Time("store.txn.Rollback").Stop()
	if t.finished {
		metrics.IncCounter("store.txn.Rollback.errors", 1)
		return ErrTxFinished
	}
	t.markFinished()
	t.dropOps()
	t.releaseWriter()
	return nil
}

// markFinished marks the transaction as having consumed its lifecycle, exactly
// once, so a second Commit or Rollback is rejected with [ErrTxFinished] rather
// than acting twice. It releases nothing: the writer registration spans the
// whole transaction and is handed back by [Tx.releaseWriter].
func (t *Tx[N, W]) markFinished() {
	t.finished = true
}

// maxWALSchemaStringLen is the largest byte length a uint16 length prefix in
// the op-body encoders can represent without truncation. It bounds every
// uint16-prefixed string on the wire: the schema identifiers (constraint and
// index label, property and name) and the graph vocabulary the mutation frames
// carry (node and edge labels, property keys). Schema identifiers are capped far
// below this at the DDL boundary (cypher/ir maxSchemaIdentifierLen, #1903).
//
// It IS [lpg.MaxTokenLen] (rmp #2748): the one definition of the token limit
// lives in graph/lpg, which refuses an over-long label, relationship type or
// property key before any in-memory write, and this layer refuses the same
// names as they are staged. Taking the value from there means the two layers
// cannot disagree about what is durable.
const maxWALSchemaStringLen = lpg.MaxTokenLen

// ErrFieldTooLong is the umbrella sentinel of the refusals of a field too long
// for the format's length limits, so the caller sees a typed, testable error
// rather than a silent truncation.
//
// It reaches the caller from every [Tx] mutator that stages a token (a label,
// a relationship type, a property key or a schema identifier), which refuses
// the string as it is staged and buffers nothing (rmp #2747).
//
// # Field kinds (rmp #2942)
//
// Every refusal also matches at most one narrower sentinel, so a caller can
// tell WHAT was too long without parsing the message:
//
//   - [ErrTokenTooLong] — a label, a relationship type, a property key, or a
//     schema identifier over [lpg.MaxTokenLen]: 65535 bytes.
//   - [ErrValueTooLong] — a property value over a durable format's cap. No
//     function of this package returns it any longer; callers such as
//     bolt/server still classify errors by it.
//
// errors.Is(err, ErrFieldTooLong) holds for both.
var ErrFieldTooLong = errors.New("txn: field too long for its WAL length prefix")

// ErrTokenTooLong is the refusal for a TOKEN: a label, a relationship type, a
// property key, or a schema identifier longer than [lpg.MaxTokenLen] (65535
// bytes). [CheckSchemaField] reports it before anything is staged.
//
// It is the same value as [lpg.ErrTokenTooLong] (rmp #2748), so a refusal from
// the engine and one from this layer match each other's name. A refusal raised
// by THIS package also matches the umbrella [ErrFieldTooLong] (rmp #2942); one
// raised by graph/lpg does not.
var ErrTokenTooLong = lpg.ErrTokenTooLong

// ErrValueTooLong is the [ErrFieldTooLong] refusal for a property VALUE whose
// encoding exceeds what a durable format can carry. errors.Is(err,
// ErrFieldTooLong) is also true for it (rmp #2942).
//
// Deprecated: no function of this package returns it any longer; it is kept so
// that existing errors.Is checks still compile.
var ErrValueTooLong error = &fieldTooLongKind{msg: "txn: property value too long for a durable format"}

// fieldTooLongKind is the type of the per-kind sentinel [ErrValueTooLong]. It
// is its own identity for errors.Is and ALSO matches the umbrella
// [ErrFieldTooLong], through the Is method below.
type fieldTooLongKind struct{ msg string }

func (k *fieldTooLongKind) Error() string { return k.msg }

// Is reports whether target is the umbrella [ErrFieldTooLong]; identity with
// the kind itself is decided by errors.Is before this method is consulted.
func (k *fieldTooLongKind) Is(target error) bool { return target == ErrFieldTooLong }

// ErrNestedPropertyList is the sentinel a commit fails with when a property
// value is a [lpg.PropList] one of whose elements is itself a PropList. It is a
// SIBLING of [ErrFieldTooLong]: a nested list is refused for its SHAPE at any
// size (rmp #2783).
//
// No durable format carries the value, and openCypher restricts a property to a
// primitive or a FLAT list of primitives, classifying a nested list as
// InvalidPropertyType. The Cypher write path refuses it too (see
// cypher/exec.ErrNestedPropertyValue and cypher.isStorableProperty).
//
// It reaches the caller from [Tx.Commit] through the [PagedBackend]
// (store/txn/pagedcommit), which applies the ops and checks each value; nothing
// is committed.
var ErrNestedPropertyList = errors.New("txn: a nested list is not a valid property value")

// CheckSchemaField reports whether s is within the length limit of a token
// string — a label, a property key, or a schema
// identifier — returning an error wrapping [ErrTokenTooLong] and
// [ErrFieldTooLong] when it does not. what names the field in that error
// ("node label", "edge property key", ...). The bound is [lpg.MaxTokenLen],
// 65535 bytes.
//
// It exists so a caller that stages work of its own BEFORE it reaches a [Tx]
// mutator can refuse an unencodable field at its own API boundary, against the
// ONE definition of the bound rather than a second copy of the number. The
// Cypher engine's write adapter uses it exactly that way (rmp #2747): it
// refuses an over-long label before the in-memory write lands, so the refusal
// costs no mutation to undo and, in particular, leaves no entry in the
// process-lifetime [lpg.LabelRegistry], which a rollback does not reverse.
//
// A caller that has nothing to do before the mutator does not need it: every
// [Tx] mutator that stages a uint16-prefixed field checks its own argument.
func CheckSchemaField(what, s string) error { return checkWALSchemaString(what, s) }

// checkWALSchemaString rejects a string longer than [lpg.MaxTokenLen] with an
// error wrapping [ErrTokenTooLong] and [ErrFieldTooLong]. It is called by the
// mutator that stages the field and by [CheckSchemaField].
func checkWALSchemaString(what, s string) error {
	if len(s) > maxWALSchemaStringLen {
		return errFieldTooLong(ErrTokenTooLong, what, len(s), maxWALSchemaStringLen)
	}
	return nil
}

// errFieldTooLong builds the refusal.
//
// It is a separate function, and not the body of the two checks above, so that
// those stay under the inliner's budget: they sit on the commit hot path (every
// label, key and value of every op) and must cost a compare and a
// well-predicted branch, not a call. Verified with
// `go build -gcflags='-m' ./store/txn/`, which reports both checks
// "can inline" and this one not.
//
// kind is the sentinel the refusal wraps: [ErrTokenTooLong], [ErrValueTooLong],
// or the umbrella [ErrFieldTooLong] itself for a refusal of neither kind.
func errFieldTooLong(kind error, what string, n int, maxLen uint64) error {
	return errFieldTooLongN(kind, what, int64(n), maxLen)
}

// errFieldTooLongN is [errFieldTooLong] for a length that is already an int64,
// for a sum of the lengths of a list's elements;
// that sum must not be truncated on a 32-bit platform. It holds the ONE format
// string, so the two refusal shapes cannot drift apart.
func errFieldTooLongN(kind error, what string, n int64, maxLen uint64) error {
	return &fieldTooLongError{
		kind: kind,
		msg:  fmt.Sprintf("%s: %s is %d bytes, maximum %d", kind, what, n, maxLen),
	}
}

// fieldTooLongError is every refusal this package raises for an over-long
// field. It matches its kind ([ErrTokenTooLong], [ErrValueTooLong], or the
// umbrella alone) AND the umbrella [ErrFieldTooLong]. The second is not
// automatic for a token: [ErrTokenTooLong] is graph/lpg's sentinel, which
// cannot know about this package's umbrella.
type fieldTooLongError struct {
	kind error
	msg  string
}

func (e *fieldTooLongError) Error() string { return e.msg }

// Unwrap exposes both the kind and the umbrella to errors.Is and errors.As.
func (e *fieldTooLongError) Unwrap() []error {
	if errors.Is(e.kind, ErrFieldTooLong) {
		// The umbrella itself, or a kind that already matches it.
		return []error{e.kind}
	}
	return []error{e.kind, ErrFieldTooLong}
}

// isZero reports whether w equals the zero value of W. W is not
// constrained to be comparable (the type parameter is `any`), so the
// canonical equality test goes through reflect. The check is on the
// transaction-buffer path (one call per Tx.AddEdge), so the reflect cost is
// bounded.
func isZero[W any](w W) bool {
	var zero W
	return reflect.DeepEqual(w, zero)
}

// AddEdge buffers an AddEdge(src, dst, w) operation on the graph.
//
// The operation is buffered as a handle-bearing [OpAddEdgeH] carrying a
// transaction-local handle ([Tx.nextEdgeHandle]), which later ops of the same
// transaction use to name the relationship; the backend maps it to the record
// id it assigns at commit. A store built without a [WeightCodec] accepts only a
// zero-value w and returns [ErrNoWeightCodec] for any non-zero w.
func (t *Tx[N, W]) AddEdge(src, dst N, w W) error {
	if t.finished {
		return ErrTxFinished
	}
	if t.store.wcodec == nil {
		if !isZero(w) {
			return ErrNoWeightCodec
		}
		handle := t.nextEdgeHandle()
		t.ops = append(t.ops, Op[N, W]{Kind: OpAddEdgeH, Src: src, Dst: dst, Handle: handle})
		return nil
	}
	handle := t.nextEdgeHandle()
	t.ops = append(t.ops, Op[N, W]{Kind: OpAddEdgeH, Src: src, Dst: dst, Weight: w, Handle: handle})
	return nil
}

// NodeKeySlots reports which key slots of an op of kind k can CREATE a node
// when applied — the op interns its key. Every op body begins with the src and
// dst keys (codec-encoded); only the kinds reported here intern them.
func (k OpKind) NodeKeySlots() (src, dst bool) {
	switch k {
	case OpAddNode, OpSetNodeLabel, OpSetNodeProperty:
		return true, false
	case OpAddEdge, OpAddEdgeWeighted, OpAddEdgeH:
		return true, true
	}
	return false, false
}
