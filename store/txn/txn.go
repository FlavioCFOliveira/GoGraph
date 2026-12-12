// Package txn provides the transactional surface (Begin / Commit /
// Rollback) layered over an [lpg.Graph] and a [wal.Writer].
//
// A transaction buffers mutations in a per-Tx slice. Commit applies them to
// the in-memory graph as one uncommitted transaction, which claims every
// object it writes; appends each mutation as a WAL frame, then a single
// [OpCommit] marker frame; fsyncs the WAL once; and only then makes the
// transaction visible. A refusal therefore comes before anything is durable,
// and a durable transaction is never refused. A process crash after the fsync
// is recoverable by replaying the WAL into a fresh graph; see [Tx.Commit].
//
// # Atomicity
//
// Every store writes each op as a v3 ([OpRecordV3]) frame carrying a
// per-Store transaction sequence, followed by an [OpCommit] marker frame
// for the same sequence; recovery buffers a transaction's ops and applies
// them only on reading the durable marker. A crash that tears the batch at
// any point therefore recovers all of the transaction or none of it —
// never a partial node or edge. This is the Atomicity guarantee (see
// docs/acid-audit.md, gap F1).
//
// The legacy v1 (untagged, fmt.Sprintf-based) frame format is no longer
// produced; the v1 constructor has been removed and recovery rejects any
// v1 frame found on disk (see [store/recovery.ErrUnsupportedRecordVersion]).
//
// # Concurrency
//
// Independent write transactions run CONCURRENTLY. The store is safe for
// concurrent use by any number of goroutines, and reads on the underlying
// graph remain lock-free in the lpg / adjlist contracts.
//
// This is a change of contract. Until rmp #2306 a capacity-one semaphore
// acquired in Begin and released in Commit or Rollback made the store
// single-writer. That semaphore is retired: [Store.Begin] and [Store.BeginCtx]
// now only REGISTER the transaction as an admitted writer, and the
// registration excludes no other writer — see [Store.enterWriter], which takes
// its mutex solely to increment an in-flight count and blocks only while a
// quiesce ([Store.RunUnderCommitLock]) is draining.
//
// A write-write collision is therefore DETECTED rather than prevented: MVCC
// applies first-updater-wins on the version chain and the loser receives an
// error wrapping [graph/mvcc.ErrSerializationConflict], which is retriable.
// Callers that require two writers to be serialised must arrange that
// themselves; the store does not.
//
// Retiring the semaphore was measured throughput-neutral — it was released
// after the WAL append and never covered the coalesced fsync that dominates a
// durable commit. See docs/benchmarks/store-semaphore-retirement-2026-08-04.md.
//
// # Constructor matrix
//
// The package exposes two constructors that differ only in whether edge
// weights are made durable:
//
//   - [NewStoreWithCodec] — typed N codec, no weight codec; emits only
//     [OpAddEdge]. [Tx.AddEdge] with a non-zero weight returns
//     [ErrNoWeightCodec]; zero-weight calls buffer an [OpAddEdge] record.
//   - [NewStoreWithOptions] — typed N codec plus typed W codec; emits
//     [OpAddEdgeWeighted] for every [Tx.AddEdge] call (the weight payload
//     is written even when the caller passes the zero value of W, so the
//     wire shape stays unambiguous).
//
// # Paged store
//
// [NewPagedStore] builds a Store over the paged storage engine (D16a): the same
// Begin / mutator / Commit / Rollback surface, but Commit applies the buffer
// through one storage transaction of a [PagedBackend] and commits it there;
// [Tx.CommitWALOnly] is refused with [ErrNotSupportedByPagedStore].
package txn

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ErrTxFinished is returned by operations on a transaction that has
// already been committed or rolled back.
var ErrTxFinished = errors.New("txn: transaction already finished")

// ErrReadOnlyStore is returned by [Tx.Commit], [Tx.CommitCtx] and
// [Tx.CommitWALOnly] on a transaction of a store built by [NewReadOnlyStore]
// that buffered at least one op. Nothing is applied and nothing is written.
var ErrReadOnlyStore = errors.New("txn: store is read-only; refusing to commit")

// ErrTransactionTooLarge is returned by [Tx.Commit] / [Tx.CommitWALOnly]
// when the transaction has buffered more than the store's per-transaction
// op cap (see [DefaultMaxTxnOps] and the maxTxnOps argument of
// [NewStoreWithCodecCapped] / [NewStoreWithOptionsCapped]). The check runs
// in the commit/append path BEFORE any WAL frame is written, so a
// rejected transaction is never made durable — nothing partial reaches
// disk and the caller's in-memory rollback (the Cypher write path's undo
// log, #1282) restores the pre-transaction state.
//
// The cap exists for ACID Durability and the "bounded resources" mandate:
// recovery buffers an entire transaction's ops in memory before applying
// them on the [OpCommit] marker, so a producer that could durably commit
// an arbitrarily large transaction could write a WAL that recovery cannot
// replay without unbounded allocation. The producer cap is therefore
// always <= the recovery cap (both default to [DefaultMaxTxnOps]) so any
// transaction that commits durably is guaranteed to replay; see
// [store/recovery.ErrTransactionTooLarge] for the recovery-side bound.
var ErrTransactionTooLarge = errors.New("txn: transaction exceeds the per-transaction op cap")

// DefaultMaxTxnOps is the default upper bound on the number of ops a single
// transaction may buffer before [Tx.Commit] / [Tx.CommitWALOnly] rejects it
// with [ErrTransactionTooLarge]. It is applied by [NewStoreWithCodec] and
// [NewStoreWithOptions] (the uncapped constructors pass it implicitly), and
// is the same value [store/recovery] uses as its default recovery-side cap,
// so the producer and recovery agree: any transaction the producer commits
// durably is guaranteed to fit within the recovery buffer and replay.
//
// The bound caps the worst case — a single transaction whose op frames
// recovery must buffer in memory before the [OpCommit] marker, or a
// crafted/corrupt marker-less run of valid frames — so neither the producer
// nor recovery allocates proportionally to an unbounded op count. It is set
// high enough that ordinary transactions, the openCypher TCK (tiny
// transactions), and every example stay well below it (it matches the
// engine's sibling pipeline-breaker caps such as [DefaultMaxResultRows],
// with headroom above them so a result-row-capped write still replays);
// callers that genuinely need an unbounded transaction must opt out
// explicitly with [MaxTxnOpsUnlimited].
//
// # The producer bound must never exceed the replay bound
//
// The two bounds are independently configurable — this one via
// [NewStoreWithCodecCapped] / [NewStoreWithOptionsCapped], the replay one via
// [store/recovery.Options.MaxTxnOps] — and by default both resolve to this
// constant, so out of the box there is no exposure. Configure the producer
// LOOSER than the replayer, though, and the failure is not the symmetrical one
// a reader expects: the oversized transaction is not rejected, it is
// acknowledged DURABLE, and the next reopen then refuses the WHOLE directory
// with [store/recovery.ErrTransactionTooLarge]. Every transaction committed
// before the oversized one is stranded behind that fail-stop, and every one
// committed after it is discarded unreplayed. Raising this bound for a bulk
// load, or disabling it with [MaxTxnOpsUnlimited], while leaving recovery at
// its default converts a rejected write into a database that will not open.
//
// On the reopen path the library enforces the invariant instead of trusting the
// caller: [store/recovery.Result.NewStoreCapped] clamps the producer bound down
// to the bound its own replay ran under. Callers that construct the producer
// store independently of that handoff own the invariant themselves.
const DefaultMaxTxnOps = 16_000_000

// MaxTxnOpsUnlimited is the explicit opt-out sentinel for the maxTxnOps
// argument of [NewStoreWithCodecCapped] / [NewStoreWithOptionsCapped]: pass
// this value to disable the per-transaction op cap entirely. It is distinct
// from zero, which selects [DefaultMaxTxnOps]. Use it only when the caller
// can bound transaction size by another means, because an unbounded
// transaction then forces recovery to buffer every op frame in memory
// before applying the batch on its [OpCommit] marker.
//
// Disabling the PRODUCER bound alone is the sharpest form of the
// producer-above-replay hazard described on [DefaultMaxTxnOps]: recovery still
// applies its own finite bound, so the store will happily acknowledge a
// transaction durable that its own reopen then refuses, and the whole directory
// stops opening. Disable this bound only together with the replay bound (pass
// this same sentinel to [store/recovery.Options.MaxTxnOps]), or reopen through
// [store/recovery.Result.NewStoreCapped], which clamps the producer to the
// replay bound for you.
const MaxTxnOpsUnlimited = -1

// ErrCommittedNotApplied reports a transaction that was made durable (its op
// frames and [OpCommit] marker were written and fsynced) while a later
// in-memory apply step failed.
//
// Deprecated: no function of this package returns it any longer; see below.
// It is kept only so that existing errors.Is checks still compile, and such a
// check is now always false.
//
// [Tx.Commit] no longer returns it. Commit applies the transaction in memory,
// holding its claims, BEFORE it writes the WAL record, so every refusal the
// apply can raise — a conflict, a validator's refusal, [adjlist.ErrShardFull]
// under a [adjlist.Config.MaxShardCapacity] cap — is returned with nothing
// durable, and a durable record can no longer be refused. Until then Commit
// returned this error after the fsync; the sentinel is kept so a caller that
// matches it still compiles, and the contract below describes what such an
// error meant.
//
// The transaction IS durably committed: it carries a complete commit
// marker, so recovery — which rebuilds the graph without a shard-capacity
// cap — replays it in full and atomically. Callers must therefore treat
// this as "committed; the in-memory view is temporarily behind and will be
// consistent after the next recovery", NOT as a rollback: retrying the
// transaction would commit it a second time. The underlying apply error is
// wrapped and recoverable with [errors.Is]/[errors.Unwrap]. This sentinel
// exists so a durable commit is never reported as a plain, ambiguous
// failure (audit gap F5, see docs/acid-audit.md).
var ErrCommittedNotApplied = errors.New("txn: transaction committed durably but in-memory apply failed; recovery will reconcile")

// OpKind enumerates the mutation kinds supported by a transaction.
type OpKind uint8

// Mutation kinds supported by a transaction. The values are stable
// wire identifiers: legacy unweighted commits stay on [OpAddEdge] so
// pre-T8 readers continue to walk them, and new weighted commits use
// [OpAddEdgeWeighted] so the weight payload sits between the codec-
// encoded endpoints and the trailing label.
const (
	// OpAddEdge buffers an AddEdge(src, dst, _) mutation. The applied
	// weight on the in-memory graph is the zero value of W. This kind
	// is emitted by stores constructed without a weight codec (see
	// [NewStore] and [NewStoreWithCodec]) and by [NewStoreWithOptions]
	// stores when the caller passes the zero W value.
	OpAddEdge OpKind = iota + 1
	// OpSetNodeLabel buffers a SetNodeLabel(node, label) mutation.
	OpSetNodeLabel
	// OpSetEdgeLabel buffers a SetEdgeLabel(src, dst, label) mutation.
	OpSetEdgeLabel
	// OpAddEdgeWeighted buffers an AddEdge(src, dst, w) mutation with
	// a typed weight payload. Only emitted by stores constructed via
	// [NewStoreWithOptions] (which carries a [WeightCodec]). Recovery
	// readers that do not know about [OpAddEdgeWeighted] surface the
	// frame as an unknown kind; readers that do know it walk the
	// weight payload via the registered [WeightCodec] before reading
	// the trailing label.
	OpAddEdgeWeighted

	// OpAddNode buffers an AddNode(key) mutation.
	OpAddNode
	// OpRemoveNode buffers a logical node removal (strips labels and
	// properties; the mapper entry is permanent).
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

	// OpCommit is a control record, not a graph mutation. It marks the
	// durable end of a transaction batch in the v3 ([OpRecordV3]) WAL
	// envelope: a commit writes one OpCommit frame, carrying the
	// transaction's sequence number, after all of the transaction's op
	// frames and immediately before the single fsync. Recovery treats it
	// as a no-op against the graph; its sole effect is on the replay state
	// machine, which applies a buffered transaction's ops only when it
	// reads the matching OpCommit. A torn write that loses the OpCommit
	// (or any preceding op frame) causes recovery to discard the whole
	// transaction, giving all-or-nothing atomicity (audit gap F1, see
	// docs/acid-audit.md). OpCommit never appears in a v1/v2 frame.
	OpCommit

	// Stage-2 stable-edge-handle op kinds. They are appended AFTER OpCommit
	// so every pre-existing OpKind value (and OpCommit itself) keeps its
	// stable wire identity; a WAL written by an older binary never carries
	// these kinds, and a reader that predates them surfaces them as unknown
	// kinds. They carry an 8-byte little-endian handle appended after the
	// body a same-kind handle-less op would carry (see the encode helpers).

	// OpAddEdgeH buffers an AddEdge(src, dst, w) mutation carrying a durable
	// stable per-edge handle (see graph/lpg/edge_handle.go). It is the
	// handle-bearing successor of [OpAddEdgeWeighted]: the body is the
	// weighted-edge body followed by the 8-byte handle. The handle is
	// allocated from the graph's monotone handle counter when the op is
	// buffered (so the value is stable in the WAL frame) and is replayed via
	// [lpg.Graph.AddEdgeHIfAbsent] so a snapshot + full-WAL recovery does
	// not double the edge. Emitted by [Tx.AddEdge] on a weight-codec store.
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

	// Schema-DDL op kinds. They are appended AFTER the Stage-2 handle ops so
	// every pre-existing OpKind value keeps its stable wire identity; a WAL
	// written by an older binary never carries these kinds, and a reader that
	// predates them surfaces them as unknown kinds. Unlike every mutation kind
	// above, a constraint op carries NO node-identifier endpoints — it is a
	// schema record, so its body is three length-prefixed strings (label,
	// property, name) preceded by a one-byte [ConstraintKind] tag, encoded
	// independently of the node [Codec] (see [appendOpConstraintBody]). The
	// recovery decoder surfaces the record via [store/recovery.Result] rather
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
	// edge-property body (NO value — the value-append guard in
	// [encodeOpEdgeProperty] omits it for any kind other than the two Set kinds)
	// followed by the 8-byte little-endian handle, byte-symmetric to how
	// [OpDelEdgeProperty] relates to [OpSetEdgeProperty]. It is appended after the
	// schema-DDL kinds so every pre-existing OpKind value keeps its stable wire
	// identity; a WAL written by an older binary never carries it, and a reader
	// that predates it surfaces it as an unknown kind. Emitted by the Cypher
	// write path (walMutatorAdapter) for REMOVE r.x / SET r.x = null on a bound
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
	// key and the encoded property value (see [encodeEdgePropertiesByHandleInto]).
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
	// on disk is rejected on read by [store/recovery.Decode] with
	// [store/recovery.ErrUnsupportedRecordVersion]. The constant is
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

// Options carries the codecs used by [NewStoreWithOptions]. Both
// fields are required: Codec serialises endpoint identifiers and
// WeightCodec serialises edge weights for [OpAddEdgeWeighted] records.
//
// A nil WeightCodec is rejected by [NewStoreWithOptions]; callers that
// do not need durable weights should use [NewStoreWithCodec] instead.
type Options[N comparable, W any] struct {
	// Codec serialises endpoint identifiers. Must not be nil.
	Codec Codec[N]
	// WeightCodec serialises edge weights. Must not be nil.
	WeightCodec WeightCodec[W]
	// ResumeTxnSeq is the transaction sequence this store continues FROM: the
	// first transaction it commits is assigned ResumeTxnSeq+1.
	//
	// # Why it is needed (rmp #2302, audit finding E5)
	//
	// The sequence groups a transaction's frames so recovery can apply them
	// atomically, and recovery decoded it while nothing ever wrote it back. A
	// store reopened on a non-empty WAL therefore restarted at 0 and minted 1
	// again, so ONE WAL could hold two different transactions under one sequence
	// number. Recovery's TxnSeq-suffix filter tolerated that only because frame
	// contiguity plus equality happened to disambiguate it — an accident, not a
	// guarantee, and one that stops holding the moment a reopen follows a torn
	// tail.
	//
	// # Do not set this field by hand
	//
	// Build the store with [store/recovery.Result.NewStore] instead: it is the
	// same constructor with the recovered sequence already applied, and it is the
	// supported way to reopen a store on a non-empty WAL. Leaving the value for
	// the embedder to plug in is what rmp #2522 found had failed at EVERY call
	// site in the module — the shipped examples, the commands, and the store
	// composition all hand-wrote the reopen and all omitted it, so the sequence
	// restarted at 0 on every reopen while transactions carrying those same
	// numbers were still present in the WAL being appended to.
	//
	// The field remains exported for the wiring [store/recovery.Result.NewStore]
	// itself performs, for a caller with an exotic reopen that reconstructs the
	// graph some other way, and for the simulation harness's sensitivity seam,
	// which sets it to 0 DELIBERATELY to prove its oracles can fail.
	//
	// # Why it is DERIVED and not persisted
	//
	// The value is [store/recovery.Result.MaxTxnSeq], the highest sequence any
	// replayed v3 frame carried. The WAL already records the sequence in every
	// frame, so a separate durable counter would be a second source of truth that
	// can disagree with the log — the same reasoning rmp #2309 applies to the
	// MVCC clock. Zero, the value every fresh store carries, starts at 1 as
	// before.
	ResumeTxnSeq uint64
}

// Store bundles an [lpg.Graph] with a [wal.Writer] and the single-
// writer lock that serialises transactions.
//
// Concurrency: any number of goroutines may call Begin/BeginCtx;
// transactions no longer serialise on a semaphore, so more than one Tx is
// active at any moment. Reads on the underlying lpg.Graph remain
// concurrent and lock-free per the lpg/adjlist contracts.
// [Store.RunUnderCommitLock] is the one thing that DOES exclude writers: it
// closes the admission gate and drains the admitted writers to zero, so a
// background checkpointer can quiesce the store while it snapshots and
// truncates the WAL.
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

	// applyWaiters maps a transaction sequence to the parking slot of the one
	// committer waiting to apply it. Guarded by applyMu.
	//
	// The apply gate is a strictly sequential chain — the committer holding
	// sequence seq waits for appliedSeq == seq-1 — so a completing transaction
	// has exactly ONE possible successor, seq+1. Waking that successor directly
	// makes [Tx.advanceApply] O(1).
	//
	// It replaces a sync.Cond whose Broadcast woke EVERY parked committer on
	// every single commit; all but one immediately re-checked appliedSeq and
	// parked again, so the gate cost O(N) wakeups per commit and O(N^2) over a
	// concurrent batch. A CPU profile of 60 000 commits across 1024 concurrent
	// writers attributed 77% of all samples to sync.(*Cond).Wait beneath
	// waitApplyTurn, and throughput collapsed 3.9x from its peak at 256 writers
	// (28 400 -> 7 275 commits/s) because the woken-and-re-parked herd starved
	// the append path that fills the next group-commit batch.
	//
	// The entry count is bounded by the number of in-flight committers, which the
	// admission accounting already bounds; each entry
	// is removed by the successor's wake or consumed by its own fast path.
	applyWaiters map[uint64]chan struct{}

	g   *lpg.Graph[N, W]
	wal *wal.Writer // nil when readOnly or paged

	// paged is the paged storage engine the store commits through
	// ([NewPagedStore], task 3445); nil for an in-memory store. Fixed at
	// construction, so it is read without synchronisation.
	paged PagedBackend[N, W]

	// ids records the graph mapper's node id reservations in the WAL (WAL v2
	// step 4, idreserve.go). nil for a store without a WAL or a graph.
	ids *idReserver[N]

	// readOnly is set by [NewReadOnlyStore]: the store has no WAL, and every
	// commit that buffered an op is refused with [ErrReadOnlyStore]. Fixed at
	// construction, so it is read without synchronisation.
	readOnly bool

	// recordCountCap overrides [maxSnapshotPerRecordCount] for this store; 0,
	// the value every constructor leaves, selects the constant. Only tests set
	// it, once, before the store is shared, so the boundary tests can run at a
	// small cap instead of staging a million ops (rmp #3169). Read without
	// synchronisation, like readOnly.
	recordCountCap int

	// valueCap overrides [maxSnapshotValueLen] for this store on the same terms
	// as recordCountCap: 0 selects the constant, and only tests set it, once,
	// before the store is shared (rmp #3169).
	valueCap int64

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

	// maxTxnOps is the per-transaction op cap enforced in the commit/append
	// path: a transaction buffering more than this many ops is rejected with
	// [ErrTransactionTooLarge] BEFORE any WAL frame is written, so it is
	// never made durable. The value is normalised at construction time
	// ([resolveMaxTxnOps]): 0 (the uncapped constructors' implicit value)
	// becomes [DefaultMaxTxnOps], and [MaxTxnOpsUnlimited] becomes 0 here,
	// meaning "no cap". It is set once in the constructor and read-only
	// thereafter, so it needs no synchronisation. Keeping the producer cap
	// <= the recovery cap guarantees every durably-committed transaction
	// replays within recovery's buffer (audit gap: bounded resources).
	maxTxnOps int

	// appliedSeq is the highest transaction sequence whose in-memory
	// publication has completed (or been skipped, for a transaction that did not
	// become durable or whose path performs no apply). A committer holding
	// sequence seq waits until appliedSeq == seq-1 before publishing, then sets
	// appliedSeq = seq. It is advanced for EVERY consumed sequence — including a
	// transaction whose append or fsync failed — so a failed transaction never
	// wedges the chain behind it.
	appliedSeq uint64

	// txnSeq is the last assigned transaction sequence number. A
	// Commit/CommitWALOnly increments it once and stamps the
	// value into every v3 op frame and the trailing [OpCommit] marker, so
	// recovery can group a transaction's frames and apply them atomically.
	// Concurrent committers increment it at the same time since rmp #2306, so the
	// atomic type carries genuine contended access and is no longer merely for
	// safe publication. Add is what makes the sequence space dense and unique
	// without any lock, which is the property the apply gate needs
	// ([Tx.waitApplyTurn]).
	txnSeq atomic.Uint64

	// inflight counts ADMITTED WRITERS: incremented in [Store.enterWriter] when a
	// transaction is admitted at Begin, decremented in [Store.exitWriter] when its
	// Commit / CommitWALOnly / Rollback has entirely finished (past SyncGroup and
	// the apply gate). It therefore covers a transaction's WHOLE lifetime.
	//
	// That is one window, where there used to be two abutting ones: the semaphore
	// covered Begin through the append, and this counter covered the append through
	// the end of the commit. A quiesce needed both, and needed them to abut
	// exactly. Merging them removes the seam rather than reasoning about it.
	inflight int

	// --- group-commit apply gate (#1507) ---
	//
	// Committers overlap freely and the fsync is coalesced across them by
	// [wal.Writer.SyncGroup]. [Tx.Commit] applies its ops BEFORE its WAL record,
	// as an uncommitted transaction whose versions claim what it writes
	// ([lpg.Graph.ApplyDurable]), so two transactions writing one object can no
	// longer both be past the apply: the second is refused, or waits, until the
	// first has published or aborted. What the gate still orders is
	// PUBLICATION: a committer waits until appliedSeq == its seq-1, publishes,
	// then advances appliedSeq and wakes the next committer, so the in-memory
	// view becomes visible in WAL order WITHOUT serialising the commit path
	// around the fsync. No committer waits at the gate for another's claims:
	// each mints its sequence only after its own apply holds all of them.
	// rmp #2306 measured that the post-fsync apply could not run without the
	// gate; see [TestApplyGate_ADurableCommitIsNeverRefusedByConflictDetection].
	//
	// applyMu guards appliedSeq and applyWaiters.
	applyMu sync.Mutex

	// --- quiesce boundary (#1507, reshaped by rmp #2306) ---
	//
	// A committer's fsync ([wal.Writer.SyncGroup]) and its sequence-ordered apply
	// run after the WAL append, and [Store.RunUnderCommitLock] — the seam
	// [store.DB] and a checkpointer use to exclude the commit path while they
	// close or truncate the WAL — must exclude all of it, not just the append.
	//
	// It does that with the admission gate (quiesceDone) and the admitted-writer
	// count (inflight), both guarded by inflightMu: close the gate so no new
	// writer is admitted, then drain the count to zero so every admitted one has
	// finished. Until rmp #2306 the first half was the capacity-one semaphore,
	// which excluded new writers only as a side effect of serialising every
	// write.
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

// NewStoreWithCodec returns a Store wrapping g and wal that encodes
// node identifiers via the supplied typed [Codec]. Each transaction is
// emitted as v3-tagged frames: a one-byte version tag ([OpRecordV3]),
// the [OpKind], the per-transaction sequence, then the codec-encoded
// src and dst values inline, then a uint16 little-endian label length
// and the label bytes — one frame per op, followed by an [OpCommit]
// marker so recovery applies the transaction atomically. The body is
// the dual of the v3 branch in [store/recovery.Decode], which detects
// the version tag and walks the body back through the same codec.
//
// codec must not be nil.
//
// The returned store has no [WeightCodec]; [Tx.AddEdge] called with a
// non-zero weight returns [ErrNoWeightCodec]. Callers that need
// durable weighted edges should use [NewStoreWithOptions].
func NewStoreWithCodec[N comparable, W any](g *lpg.Graph[N, W], wlog *wal.Writer, codec Codec[N]) *Store[N, W] {
	defer metrics.Time("store.txn.NewStoreWithCodec").Stop()
	return NewStoreWithCodecCapped(g, wlog, codec, 0)
}

// NewStoreWithCodecCapped is [NewStoreWithCodec] with an explicit
// per-transaction op cap. maxTxnOps follows the standard convention: 0
// selects [DefaultMaxTxnOps], [MaxTxnOpsUnlimited] disables the cap, and any
// other positive value is the cap verbatim. A transaction buffering more
// than the resolved cap is rejected by [Tx.Commit] / [Tx.CommitWALOnly] with
// [ErrTransactionTooLarge] before any WAL frame is written.
//
// maxTxnOps MUST NOT resolve looser than the recovery-side bound
// ([store/recovery.Options.MaxTxnOps]). A transaction that is over the replay
// bound but under this one is not rejected: it is acknowledged DURABLE, and the
// next reopen then fails with [store/recovery.ErrTransactionTooLarge] for the
// WHOLE directory — stranding every earlier committed transaction behind that
// fail-stop and discarding every later one. Reopening through
// [store/recovery.Result.NewStoreCapped] enforces this for you by clamping the
// producer bound to the replay bound; a caller wiring the two sides
// independently owns the invariant. See [DefaultMaxTxnOps].
//
// codec must not be nil. The returned store has no [WeightCodec]; see
// [NewStoreWithCodec] for the weight-handling contract.
func NewStoreWithCodecCapped[N comparable, W any](g *lpg.Graph[N, W], wlog *wal.Writer, codec Codec[N], maxTxnOps int) *Store[N, W] {
	defer metrics.Time("store.txn.NewStoreWithCodecCapped").Stop()
	s := &Store[N, W]{
		g:         g,
		wal:       wlog,
		codec:     codec,
		maxTxnOps: resolveMaxTxnOps(maxTxnOps),
	}
	s.applyWaiters = make(map[uint64]chan struct{}, 64)
	s.inflightCond = sync.NewCond(&s.inflightMu)
	s.installIDReserver()
	return s
}

// NewStoreWithOptions returns a Store wrapping g and wal that encodes
// node identifiers via opts.Codec and edge weights via opts.WeightCodec.
// Each WAL payload is emitted in the v2 format. Weighted [Tx.AddEdge]
// calls produce [OpAddEdgeWeighted] frames whose body is laid out as:
//
//	uint8  version  ([OpRecordV2])
//	uint8  kind     ([OpAddEdgeWeighted])
//	codec  src
//	codec  dst
//	wcodec w
//	uint16 labelLen (always 0 for AddEdge)
//
// Calls to [Tx.AddEdge] that pass the zero value of W still buffer an
// [OpAddEdge] record (without a weight payload), which preserves
// backwards-compatible replay under readers that predate
// [OpAddEdgeWeighted].
//
// opts.Codec must not be nil; opts.WeightCodec must not be nil.
// Passing the legacy fmt codec via opts.Codec is undefined behaviour.
func NewStoreWithOptions[N comparable, W any](g *lpg.Graph[N, W], wlog *wal.Writer, opts Options[N, W]) *Store[N, W] {
	defer metrics.Time("store.txn.NewStoreWithOptions").Stop()
	return NewStoreWithOptionsCapped(g, wlog, opts, 0)
}

// NewStoreWithOptionsCapped is [NewStoreWithOptions] with an explicit
// per-transaction op cap. maxTxnOps follows the standard convention: 0
// selects [DefaultMaxTxnOps], [MaxTxnOpsUnlimited] disables the cap, and any
// other positive value is the cap verbatim. A transaction buffering more
// than the resolved cap is rejected by [Tx.Commit] / [Tx.CommitWALOnly] with
// [ErrTransactionTooLarge] before any WAL frame is written.
//
// maxTxnOps MUST NOT resolve looser than the recovery-side bound
// ([store/recovery.Options.MaxTxnOps]). A transaction that is over the replay
// bound but under this one is not rejected: it is acknowledged DURABLE, and the
// next reopen then fails with [store/recovery.ErrTransactionTooLarge] for the
// WHOLE directory — stranding every earlier committed transaction behind that
// fail-stop and discarding every later one. Reopening through
// [store/recovery.Result.NewStoreCapped] enforces this for you by clamping the
// producer bound to the replay bound; a caller wiring the two sides
// independently owns the invariant. See [DefaultMaxTxnOps].
//
// opts.Codec and opts.WeightCodec must not be nil.
func NewStoreWithOptionsCapped[N comparable, W any](g *lpg.Graph[N, W], wlog *wal.Writer, opts Options[N, W], maxTxnOps int) *Store[N, W] {
	defer metrics.Time("store.txn.NewStoreWithOptionsCapped").Stop()
	s := &Store[N, W]{
		g:         g,
		wal:       wlog,
		codec:     opts.Codec,
		wcodec:    opts.WeightCodec,
		maxTxnOps: resolveMaxTxnOps(maxTxnOps),
	}
	// Resume rather than restart, so a sequence already spent in this WAL is
	// never minted a second time. See [Options.ResumeTxnSeq].
	//
	// The apply gate has to be seeded TOO, and the reason is a deadlock this test
	// found rather than a tidiness argument: waitApplyTurn parks until
	// appliedSeq == seq-1, and the predecessor of a resumed store's FIRST
	// transaction was applied by the previous store instance, which no longer
	// exists to advance anything. Left at zero, the first commit after a resume
	// waits for a sequence nobody will ever complete. Seeding both makes the
	// resumed store's first transaction its own chain head, exactly as sequence 1
	// is for a fresh store.
	s.txnSeq.Store(opts.ResumeTxnSeq)
	s.appliedSeq = opts.ResumeTxnSeq
	s.applyWaiters = make(map[uint64]chan struct{}, 64)
	s.inflightCond = sync.NewCond(&s.inflightMu)
	s.installIDReserver()
	return s
}

// installIDReserver installs the store's id reserver on its graph's mapper when
// the store has both a WAL and a graph (WAL v2 step 4). From then on every new
// node id the mapper issues is covered by a ReserveIDs record logged ahead of any
// transaction that can use it.
func (s *Store[N, W]) installIDReserver() {
	if s.wal == nil || s.g == nil {
		return
	}
	m := s.g.AdjList().Mapper()
	s.ids = newIDReserver(m, s.wal)
	m.SetIDReserver(s.ids)
}

// Close records the end of the store's node id reservations (WAL v2 step 4): it
// appends the mapper's exact per-shard high-water marks (a NextIDsExact record)
// to the WAL, once, so the next recovery resumes at those marks and a clean
// restart wastes no id. It owns no goroutine and stops none: every reservation
// is appended synchronously by the transaction that needs it. It does not close
// the WAL and does not refuse later transactions: a node created after Close
// still reserves as before, and its reservation is logged after the exact marks.
//
// Call it with writers quiesced, before the WAL is closed — [store.Opened]'s
// close does so inside [Store.RunUnderCommitLock]. Without a call the next
// recovery falls back to the logged reservations and wastes at most one batch
// per shard. Close is idempotent; it returns the WAL's append error, if any. A
// store without a WAL has nothing to close.
//
// Concurrency: safe for concurrent use with every other Store method.
func (s *Store[N, W]) Close() error {
	if s.ids == nil {
		return nil
	}
	return s.ids.close()
}

// NewReadOnlyStore returns a Store over g that has no WAL and refuses every
// write: a transaction may be begun and may buffer ops, but [Tx.Commit],
// [Tx.CommitCtx] and [Tx.CommitWALOnly] return [ErrReadOnlyStore] for any
// transaction that buffered at least one op, before a sequence is minted and
// before anything is applied. A transaction that buffered nothing commits as a
// no-op, so a read-only statement that opens and closes a transaction still
// succeeds. Rollback behaves as on any store.
//
// It exists for a directory whose recovery did not complete cleanly and that
// the caller has chosen to open for reading (store.Options.AllowUnclean):
// appending to such a WAL would be discarded by every later recovery, so no
// WAL writer is opened at all.
//
// opts.Codec must not be nil; opts.WeightCodec may be nil.
// opts.ResumeTxnSeq is ignored, because no sequence is ever minted.
//
// Concurrency: as for any [Store]; [Store.ReadOnly] is safe from any
// goroutine.
func NewReadOnlyStore[N comparable, W any](g *lpg.Graph[N, W], opts Options[N, W]) *Store[N, W] {
	defer metrics.Time("store.txn.NewReadOnlyStore").Stop()
	s := NewStoreWithOptionsCapped(g, nil, Options[N, W]{Codec: opts.Codec, WeightCodec: opts.WeightCodec}, 0)
	s.readOnly = true
	return s
}

// ReadOnly reports whether the store was built by [NewReadOnlyStore] and
// therefore refuses every commit that would write.
func (s *Store[N, W]) ReadOnly() bool { return s.readOnly }

// Codec returns the [Codec] installed on the Store. The returned value
// is the same one passed to [NewStoreWithCodec] or [NewStoreWithOptions].
// Callers should treat the return as read-only.
func (s *Store[N, W]) Codec() Codec[N] { return s.codec }

// WeightCodec returns the [WeightCodec] installed on the Store, or nil
// if the store was constructed without one. Callers should treat the
// return as read-only.
func (s *Store[N, W]) WeightCodec() WeightCodec[W] { return s.wcodec }

// MaxTxnOps returns the resolved per-transaction op cap enforced by
// [Tx.Commit] / [Tx.CommitWALOnly], or 0 when the cap is disabled
// ([MaxTxnOpsUnlimited]). The uncapped constructors resolve to
// [DefaultMaxTxnOps]. A transaction buffering more than a non-zero cap is
// rejected with [ErrTransactionTooLarge] before any WAL frame is written.
func (s *Store[N, W]) MaxTxnOps() int { return s.maxTxnOps }

// Graph returns the underlying mutable graph.
//
// Reads through the returned [lpg.Graph] are partial-transaction-free and
// cross-substructure-consistent ONLY when performed through an MVCC SNAPSHOT
// ([lpg.Graph.BeginRead] plus [lpg.Graph.ReadAt], released with
// [lpg.Graph.EndRead]).
// A direct accessor call made outside a snapshot (HasNodeLabel, NodeProperties,
// AdjList().Neighbours, NodeIndex().Scan, and the like) remains per-operation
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
// While fn runs no transaction can be between Begin and its commit/rollback:
// neither a new in-memory apply (the [lpg.Graph.ApplyVersioned] window opened
// inside a transaction) nor a new WAL frame append can race fn. Since rmp #2320
// that exclusion rests on the admission gate plus the in-flight drain and no
// longer on visMu, because an ordinary write holds visMu shared.
//
// The drain itself is uncancellable, as the semaphore acquire it replaces was.
//
// This is the serialisation seam a background checkpointer needs to take a
// consistent snapshot and truncate the WAL atomically against the commit
// path: the store lock is otherwise private, so an external checkpointer
// wired only with its own mutex would never exclude the engine's eager
// write+commit window (see store/checkpoint and docs/acid-audit.md F3.5).
//
// The acquire is uncancellable (it uses a background context), matching the
// previous mutex semantics: a checkpointer that takes this lock blocks until
// the active writer releases. fn must not call [Store.Begin]/[Store.BeginCtx]
// or open a transaction on this store (the lock is not re-entrant — that
// would deadlock). fn MAY read the graph — the checkpointer does exactly that,
// pinning a snapshot with [lpg.Graph.BeginRead] inside this window. A read takes
// no barrier since rmp #2344 removed lpg.Graph.View, so it cannot invert a lock
// order; when fn instead takes the write barrier the order is store-lock → visMu,
// which matches the engine's own order (Begin acquires the store lock, then
// ApplyVersioned acquires visMu shared), so no new deadlock is introduced. fn's
// error is returned unwrapped.
//
// Concurrency: safe to call from any goroutine; it serialises against every
// transaction on the store.
func (s *Store[N, W]) RunUnderCommitLock(fn func() error) error {
	defer metrics.Time("store.txn.RunUnderCommitLock").Stop()
	s.inflightMu.Lock()
	// Two quiesces must not overlap: fn is a store-wide operation (wal.Close,
	// wal.Truncate, a snapshot capture) and running two concurrently is exactly
	// what the old capacity-one semaphore prevented as a side effect of
	// serialising everything. Wait for any in-progress quiesce to finish and then
	// re-check, because another waiter may win the gate first.
	for s.quiesceDone != nil {
		waitFor := s.quiesceDone
		s.inflightMu.Unlock()
		<-waitFor
		s.inflightMu.Lock()
	}
	// CLOSE THE GATE, then drain — both under the one mutex that guards them, so
	// no writer can be admitted between the two. Closing the gate stops NEW
	// writers; draining to zero waits out the ones already admitted, including
	// every committer inside a SyncGroup flush+fsync. Only then can fn touch the
	// WAL. The drain is uncancellable, as the semaphore acquire it replaces was.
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
	return &Tx[N, W]{store: s}, nil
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
	// noEffect marks an op the latest in-memory apply of [Tx.Commit] found to
	// change nothing, so the durable step leaves it out of the WAL (rmp #2965,
	// round 5). It occupies the struct's existing tail padding, so an op costs
	// no more memory for it, and neither does the [Tx].
	noEffect bool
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
	// applyGateSeq is the dense store sequence [Tx.appendOnly] minted for this
	// transaction. It is valid only while applyGateMinted is true.
	//
	// The sequence lives on the Tx rather than only in appendOnly's return
	// values because the OBLIGATION it creates outlives the call that mints it:
	// once minted, the sequence must take its turn in the apply gate and advance
	// it, on every exit from the commit — return, error, and PANIC. The commit
	// entry points therefore register [Tx.finishCommit] BEFORE calling
	// appendOnly, and that deferred call can only find the sequence here (rmp
	// #2727). Every field below is written and read by the single goroutine that
	// owns the Tx, exactly like finished, so none needs synchronisation.
	applyGateSeq uint64
	// applyGateMinted records that a sequence was minted, so the apply-gate
	// obligation exists. False for an empty commit and for the cap rejection,
	// which mint nothing.
	applyGateMinted bool
	// applyGateTaken records that [Tx.waitApplyTurn] has returned for
	// applyGateSeq, so the turn is held and must not be waited for twice.
	applyGateTaken bool
	// applyGateDone records that [Tx.advanceApply] has run for applyGateSeq, so
	// the gate is discharged and must not be advanced twice.
	applyGateDone bool
	// writerReleased records that this transaction's admitted-writer
	// registration has been handed back, so [Store.exitWriter] runs exactly once
	// per Tx no matter which of the three terminal paths gets there first.
	writerReleased bool
	finished       bool
	// wtx is the lpg write transaction that applied the ops, when known: set by
	// [Tx.Commit] from its final apply attempt, or by [Tx.AttachWriteTx]. Its
	// created ids become the commit marker's id annex (WAL v2 step 3).
	wtx         lpg.WriteTx
	wtxAttached bool
	// localHandles counts the edge handles minted by this transaction of a
	// paged store ([Tx.nextEdgeHandle]).
	localHandles uint64
}

// takeApplyTurn blocks until this transaction's minted sequence is next in the
// apply chain, at most once per transaction. It is a no-op when no sequence was
// minted (an empty commit or the cap rejection) or when the turn is already
// held.
//
// The turn is ALWAYS taken before the gate is advanced — that is what
// [Tx.closeApplyGate] guarantees on the paths that never reach here — so the
// gate can never publish a sequence out of order.
func (t *Tx[N, W]) takeApplyTurn() {
	if !t.applyGateMinted || t.applyGateTaken {
		return
	}
	t.applyGateTaken = true
	t.waitApplyTurn(t.applyGateSeq)
}

// closeApplyGate discharges the apply-gate obligation a minted sequence creates,
// exactly once, and is safe to call from a defer on every exit path — including
// a panic unwinding out of [Tx.appendOnly] itself.
//
// # Why the wait is inside it, and why a bare advance would be a correctness bug
//
// Sequences are dense and the gate's whole job is to order the in-memory apply
// by them. Advancing without first taking the turn would set appliedSeq = seq
// while a LOWER sequence had not applied, which both lets seq+1 apply out of
// order and drives appliedSeq BACKWARDS when the true predecessor advances
// afterwards — a wedge on top of an ordering violation. So the repair does
// exactly what the success path does, in the same order: wait, then advance.
// The only difference is that nothing is applied in between, which is correct
// because a transaction that panicked out of its commit must not apply — the
// same decision the append-error and fsync-error branches already make.
//
// The wait cannot deadlock. Every minted sequence now advances from this defer,
// so the predecessor a repair waits on is itself guaranteed to advance; before
// rmp #2727 that was exactly what did not hold, and a single panicking committer
// parked every later committer on the store for ever.
func (t *Tx[N, W]) closeApplyGate() {
	if !t.applyGateMinted || t.applyGateDone {
		return
	}
	t.takeApplyTurn()
	t.applyGateDone = true
	t.advanceApply(t.applyGateSeq)
}

// releaseWriter hands this transaction's admitted-writer registration back to
// the store, exactly once per Tx.
//
// The registration is taken once, in [Store.BeginCtx], and three terminal paths
// can reach its release: [Tx.Commit], [Tx.CommitWALOnly], and [Tx.Rollback] —
// and, on a panic, a containment boundary that calls Rollback after the commit's
// own deferred release has already run (cypher's recoverFinishPanic, rmp #2707).
// The guard is what lets the commit paths defer the release from BEFORE the
// sequence is minted without any risk of a second decrement: an unpaired
// exitWriter would drive [Store.inflight] negative, and drainInflight waits for
// exactly zero, so it would never return.
func (t *Tx[N, W]) releaseWriter() {
	if t.writerReleased {
		return
	}
	t.writerReleased = true
	t.store.exitWriter()
}

// finishCommit is the single deferred finaliser both durable commit entry points
// register BEFORE minting a sequence, so no exit from the commit — return,
// error, or panic — can leave either obligation outstanding (rmp #2707, #2727).
//
// The order is the historical one and is load-bearing in one direction only: the
// apply gate is advanced FIRST, then the writer registration is released, so a
// quiesce ([Store.RunUnderCommitLock], the seam the checkpointer and
// store.DB.Close take) that observes inflight reach zero can never be observing
// a store that still owes an apply-gate advance.
func (t *Tx[N, W]) finishCommit() {
	t.closeApplyGate()
	t.releaseWriter()
}

// AddEdge buffers an AddEdge(src, dst, w) operation on the graph.
//
// The operation is always recorded as a handle-bearing [OpAddEdgeH]
// frame, so the edge keeps a stable per-edge identity across recovery
// and replays idempotently over a snapshot that already restored it
// (no doubled parallel edge on a multigraph). If the store was
// constructed with a [WeightCodec] (via [NewStoreWithOptions]) the
// frame carries w; a store without a weight codec (built with
// [NewStoreWithCodec]) accepts only a zero-value w — the frame omits
// the weight bytes and replay produces a zero-weight edge — and AddEdge
// returns [ErrNoWeightCodec] for any non-zero w. Callers needing
// durable weighted edges must use [NewStoreWithOptions].
func (t *Tx[N, W]) AddEdge(src, dst N, w W) error {
	if t.finished {
		return ErrTxFinished
	}
	// The handle is minted now, from the graph's monotone counter, so the
	// value is fixed in the WAL frame before the commit fsync; replay
	// re-inserts it via AddEdgeHIfAbsent (idempotent against a snapshot
	// that already loaded it).
	//
	// # Handle order does NOT track WAL order, and nothing needs it to
	//
	// Audit finding E19 (docs/audit-mvcc-sole-cc-2026-08-02.md), resolved by
	// rmp #2304 as a documented non-dependency rather than by moving the mint.
	//
	// Handles are minted at BUFFER time, here, while the transaction's WAL
	// sequence is minted later, in [Tx.appendOnly]. With one writer at a time the
	// two agreed; with concurrent writers they do not —
	// a transaction can buffer a higher handle and take a lower sequence. The
	// question the finding raises is whether anything reads that correspondence.
	// Nothing does, and the two reasons are structural rather than incidental:
	//
	//   - the handle travels IN the frame ([Op.Handle]), so recovery and snapshot
	//     replay use the RECORDED value and never re-mint one. Frame order cannot
	//     change which handle an edge gets.
	//   - restoring the counter is a HIGH-WATER operation
	//     ([lpg.Graph.SeedEdgeHandle] CASes upward and returns early if the
	//     counter is already past the target), and every caller passes
	//     handle+1 — store/recovery/recovery.go, store/snapshot/apply.go and
	//     store/snapshot/edgehandles.go. A maximum is order-independent.
	//
	// What the handle contract actually promises is uniqueness and monotonicity of
	// ISSUE (edge_handle.go), and both survive: the counter is an
	// atomic.Uint64.Add, so two concurrent minters cannot collide. It never
	// promised a correlation with commit order, and no code compares two handles
	// to order them.
	//
	// So the mint stays here. Moving it under the semaphore would buy the
	// correspondence at the cost of holding the semaphore across the buffering
	// loop — which is the opposite of what rmp #2306 needs — for a property with
	// no reader.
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

// SetNodeLabel buffers a SetNodeLabel(node, label) operation.
//
// It returns an error wrapping [ErrFieldTooLong] when label does not fit the
// uint16 length prefix its WAL frame reserves, and buffers nothing in that
// case. This is the anchor for the shape every uint16-prefixed mutator on [Tx]
// follows — REJECT AT THE API, BACKSTOP AT THE ENCODER (rmp #2747):
//
//   - the mutator that stages the field refuses it as it is staged, so the
//     error names the call that carried the offending string and the caller can
//     abandon the work before doing any of it;
//   - the encoder ([checkWALSchemaString], reached from [Tx.Commit] and
//     [Tx.CommitWALOnly]) checks again, because it is the one point every
//     writer passes and it must hold for any future op kind whose mutator
//     forgets. Nothing rmp #2742 added is removed.
//
// Two engines that face the same problem both put the refusal at the staging
// API rather than at serialisation, and both were read at a pinned version
// before this was adopted:
//
//   - PostgreSQL REL_17_2, src/backend/access/transam/xloginsert.c,
//     XLogRegisterBufData: it rejects at registration when the data would
//     overflow the uint16 XLogRecordBlockHeader.data_length
//     ("regbuf->rdata_len + len > UINT16_MAX || len > UINT16_MAX" →
//     ereport(ERROR)). Its assembler, XLogRecordAssemble, keeps only an
//     Assert before narrowing to uint16 — a backstop compiled out of a
//     production build.
//   - RocksDB v9.7.3, db/write_batch.cc, WriteBatchInternal::Put: it calls
//     CheckSlicePartsLength first thing and returns Status::InvalidArgument
//     before a byte is appended to the batch.
//
// GoGraph departs from PostgreSQL on ONE point, deliberately. ereport(ERROR)
// longjmps, so a PostgreSQL caller structurally cannot discard the refusal,
// which is what lets that assembler settle for an assertion. A Go caller can
// discard an error — the Cypher adapter discarded these at eighteen sites, and
// that is precisely why rmp #2742 could not put the check here in the first
// place. So the encoder guard stays a real runtime refusal, not an assertion.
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

// RemoveNode buffers a logical node removal: strips all labels and properties
// from key. The mapper entry is permanent; this op records the intent so WAL
// replay can reproduce the stripped state.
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
// one, where walMutatorAdapter.SetNodeProperty has always validated before
// buffering its WAL op.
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
// It exists for the Cypher engine's walMutatorAdapter, which performs the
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

// RemoveEdge buffers a RemoveEdge(src, dst) operation.
func (t *Tx[N, W]) RemoveEdge(src, dst N) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveEdge, Src: src, Dst: dst})
	return nil
}

// SetEdgeProperty buffers a SetEdgeProperty(src, dst, propKey, value) operation.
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

// DelEdgeProperty buffers a DelEdgeProperty(src, dst, propKey) operation.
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
// be a value the caller minted from the graph's [lpg.Graph.NextEdgeHandle]
// counter (or replayed from a durable record); it is written verbatim into
// the WAL frame and re-inserted on recovery via
// [lpg.Graph.AddEdgeHIfAbsent]. Used by the Cypher write path
// (walMutatorAdapter) so a parallel CREATE's handle is durable; the direct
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
func (t *Tx[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpRemoveEdgeByHandle, Src: src, Dst: dst, Handle: handle})
	return nil
}

// CreateConstraint buffers an [OpCreateConstraint] schema change recording that
// a constraint of the given kind, named name, is declared on (label).property.
// The op carries no node endpoints and mutates no graph state on
// [Tx.Commit]; its sole effect is the durable WAL record that
// [store/recovery.Open] replays to re-register the constraint in the engine's
// registry, so a constraint created before a crash survives recovery
// (Durability + Consistency).
func (t *Tx[N, W]) CreateConstraint(kind ConstraintKind, label, property, name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpCreateConstraint, ConstraintKind: kind, Label: label, Key: property, ConstraintName: name})
	return nil
}

// CreatePropertyTypeConstraint buffers an [OpCreateConstraint] of kind
// [ConstraintPropertyType] (rmp #2202): a property-type constraint named name
// on (label).property requiring the canonical type propertyType. Like
// [Tx.CreateConstraint] it mutates no graph state; its effect is the durable
// record recovery replays. propertyType is stored verbatim; validating and
// normalising it is the caller's job (the Cypher engine does).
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

// DropConstraint buffers an [OpDropConstraint] schema change recording that the
// constraint of the given kind, named name, on (label).property is removed. On
// recovery the record suppresses an earlier [OpCreateConstraint] for the same
// key. The op carries no node endpoints and mutates no graph state.
func (t *Tx[N, W]) DropConstraint(kind ConstraintKind, label, property, name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDropConstraint, ConstraintKind: kind, Label: label, Key: property, ConstraintName: name})
	return nil
}

// CreateIndex buffers an [OpCreateIndex] schema change recording that a
// secondary index named name of the given kind is declared on
// (label).property. The op carries no node endpoints and mutates no graph
// state on [Tx.Commit]; its sole effect is the durable WAL record that
// [store/recovery.Open] surfaces as a recovered index DEFINITION, from which the
// engine re-registers the index on reopen — so a user-created index survives a
// crash and a restart.
//
// How the re-registered index is POPULATED is the engine's decision, not this
// record's: it hydrates the index from the snapshot's indexes/<name>.bin payload
// when recovery certified that payload still describes the recovered graph, and
// otherwise re-backfills it by scanning. Either way the definition, and the
// resulting contents, are the same.
func (t *Tx[N, W]) CreateIndex(kind IndexKind, label, property, name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpCreateIndex, IndexKind: kind, Label: label, Key: property, ConstraintName: name})
	return nil
}

// DropIndex buffers an [OpDropIndex] schema change recording that the named
// index is removed. On recovery the record suppresses an earlier
// [OpCreateIndex] for the same name. The op carries no node endpoints and
// mutates no graph state.
func (t *Tx[N, W]) DropIndex(name string) error {
	if t.finished {
		return ErrTxFinished
	}
	t.ops = append(t.ops, Op[N, W]{Kind: OpDropIndex, ConstraintName: name})
	return nil
}

// Commit applies every buffered op to the in-memory graph as one UNCOMMITTED
// transaction, durably appends the ops to the WAL, and only then makes the
// transaction visible.
//
// # Refused before the WAL, never refused after it
//
// The in-memory apply runs first, and the versions it writes are the
// transaction's claims on every object it changes: while they are uncommitted
// every other writer is refused by them and every reader steps back over them:
// a snapshot read, and every direct present-state accessor of the graph —
// properties, labels, edges, degrees, neighbours (rmp #2965, round 5; see
// [lpg.Graph.GetNodeProperty]). The exceptions are the eagerly maintained
// structures with no versioned form: the tombstone readers
// ([lpg.Graph.IsTombstoned]), the label index ([lpg.Graph.NodeIndex]) and the
// aggregate counts. The WAL record is appended and fsynced only once the apply has taken every
// claim, and the transaction becomes visible only after that fsync
// ([lpg.Graph.ApplyDurable]). Therefore:
//
//   - A refusal by the in-memory apply — a write-write conflict with another
//     transaction's uncommitted write, an installed validator's refusal,
//     [adjlist.ErrShardFull] under a shard-capacity cap — returns that error
//     having written NOTHING to the WAL and left nothing visible. A conflict
//     wraps [graph/mvcc.ErrSerializationConflict] and is retryable with a new
//     transaction. A conflict with a direct write or with another store commit
//     is first waited out: the attempt is aborted and parks, in arrival order,
//     until the other commit ends, then reruns (a direct write's claim is
//     waited out by a short backoff); one with an explicit transaction is
//     returned at once. Commits of one object serialise across the fsync, which
//     is inherent to claiming before the commit record.
//   - Once the record is durable, nothing can refuse the transaction: it
//     publishes, and Commit returns nil. A durable commit is therefore never
//     reported as an error, and [ErrCommittedNotApplied] is not returned.
//   - A WAL append or fsync failure returns that error with the in-memory
//     apply aborted: the transaction is neither durable nor visible.
//
// Visibility follows WAL order: the transaction sequence is minted inside the
// WAL writer's append critical section ([wal.Writer.AppendRun]), so sequence
// order IS the order of the records in the file, and a transaction publishes
// only after every lower-sequence transaction has published or been skipped.
//
// # The WAL records effects, not requests
//
// Only the ops the in-memory apply found to take effect are written to the WAL.
// An op that changes nothing — [Tx.AddNode] of a live node, [Tx.SetNodeLabel]
// of a label already present, [Tx.SetNodeProperty] to the value already held,
// a removal of something absent, an [OpAddEdgeH] whose handle is already
// present — writes no version, so it holds no claim, and another commit may
// change the same object and log before this one. Replaying such an op at its
// WAL position would evaluate it against that later state, where it is no
// longer a no-op, and recovery would rebuild a graph that never existed in
// memory. Dropping it makes replay equal memory by construction: every logged
// op wrote a version, and a version is a claim held until the transaction
// publishes, so no commit that logs before it can have changed what it
// changed. The decision is made per op by sampling [lpg.WriteTx.Versions]
// around it. A commit in which no op took effect writes nothing to the WAL and
// mints no sequence.
//
// The four schema-DDL ops ([OpCreateConstraint], [OpDropConstraint],
// [OpCreateIndex], [OpDropIndex]) are ALWAYS logged, and that cannot let memory
// and replay diverge. Their only in-memory effect is a set update on the
// graph's store-direct schema slots, which writes no version and so cannot be
// sampled; it is applied in [Tx.commitDurable] after the fsync, while the
// transaction holds its apply-gate turn — that is, strictly in sequence order.
// Replay applies the same frames with the same set semantics in WAL order, and
// sequence order IS WAL order (the sequence is minted inside the append). So
// both sides apply the same idempotent operations in the same order, and a
// re-asserted create or a drop of something absent is a no-op on both. Logging
// only the ones that change the set would need the set as of every
// lower-sequence commit at the moment of the append, which is known only after
// their fsyncs; dropping a frame on a stale answer could lose a definition once
// a checkpoint has truncated the frame that created it.
//
// Prior art, read as structure and never as code. Memgraph encodes its WAL
// from the transaction's deltas — the changes it made — and writes it under
// engine_lock_ with the commit timestamp, and its SetProperty skips the delta
// for an identical value, so such a write never reaches the log
// (memgraph/memgraph commit 3f2d6f8ed27ef6610933a218403f05f7a51a4d81;
// src/storage/v2/inmemory/storage.cpp, the commit path's AppendDelta loop;
// src/storage/v2/vertex_accessor.cpp, VertexAccessor::SetProperty).
// PostgreSQL's heap_update builds its WAL record in log_heap_update from the
// tuple it actually changed, after the change (postgres/postgres commit
// 50d6e533e4d9a0f70d798c534254007c83c0d428;
// src/backend/access/heap/heapam.c).
//
// The claims are versions, so they are released on every path — published on
// success, withdrawn by the abort on every refusal, error and panic. No
// committer waits while holding them for another transaction's claims, so the
// order cannot deadlock, and the wait is bounded in time.
//
// For a typed store the whole batch is committed atomically: every op is
// written as a v3 frame carrying one transaction sequence, followed by an
// [OpCommit] marker frame, then a single fsync. Recovery applies the
// transaction only on reading the durable marker, so a crash that tears
// the batch at any point recovers all of the transaction or none of it
// (audit gap F1, see docs/acid-audit.md).
//
// # Refusals
//
// Commit returns [ErrFieldTooLong], having made nothing durable and applied
// nothing, when any buffered op carries a string too long for the length prefix
// its WAL frame reserves: 65535 bytes for a label, a property key, or a schema
// identifier; 4 GiB for a property value. The transaction consumes a sequence,
// applies nothing, and leaves the store usable for the next one.
//
// Commit also returns [ErrFieldTooLong], again having made nothing durable and
// applied nothing, when the transaction would leave an edge handle carrying
// more than 1 Mi labels, or more than 1 Mi properties — a record store/snapshot
// cannot capture, and so one that would block every checkpoint from then on
// while the WAL grew without bound (rmp #2784). That bound is on the resulting
// GRAPH rather than on any single op, so unlike the two above it is checked
// once for the whole transaction; see [Tx.checkFoldableHandleRecords].
//
// Reaching Commit is now the BACKSTOP, not the primary refusal. Every mutator
// that stages a uint16-prefixed field checks it as it is staged, so the caller
// normally learns at the call that carried the offending string (rmp #2747);
// this guard still stands behind them because the encoder is the one point
// every writer passes, including a future op kind whose mutator forgets to
// check. Until rmp #2747 the encoder was the ONLY guard, because the Cypher
// engine's adapter discarded the mutators' return value at eighteen sites and a
// refusal raised there would have been swallowed (rmp #2742); those sites either
// propagate now or carry a verified statement of what their callee can return.
//
// Commit is [Tx.CommitCtx] with [context.Background]: its waits behind other
// store commits are bounded only by the in-memory layer's budget. Like every
// method of Tx it must be called by the goroutine that owns the transaction.
func (t *Tx[N, W]) Commit() error {
	return t.CommitCtx(context.Background())
}

// CommitCtx is [Tx.Commit] with its waits bounded by ctx; everything Commit's
// documentation states holds for it.
//
// # Cancellation
//
// ctx bounds only the time the in-memory apply spends waiting for another
// store commit or direct write that holds a conflicting uncommitted version
// ([lpg.Graph.ApplyDurable]). When ctx is done before the apply has taken its
// claims, CommitCtx returns an error wrapping ctx's error — [context.Canceled]
// or [context.DeadlineExceeded], matched with [errors.Is] — and the
// transaction is finished with NOTHING durable and nothing applied: no WAL
// record was written, and a new transaction may retry the same ops. Once the
// apply holds its claims, ctx is no longer consulted: the WAL append, the
// fsync and the publication run to their own end, so a cancellation can never
// leave a durable record that was not published, nor report a durable commit
// as cancelled.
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
	// Registered BEFORE the sequence is minted, so NO exit from this function —
	// return, error, or panic — can leave a hole in the dense sequence chain or
	// the store's writer registration leaked (rmp #2727). It advances the apply
	// gate and then pairs the in-flight registration [Store.BeginCtx] made, in
	// that order, so a draining RunUnderCommitLock never observes a zero
	// in-flight count while a commit still owes the gate an advance.
	defer t.finishCommit()

	if t.store.readOnly {
		// No WAL exists: refuse a commit that would write, before anything is
		// minted or applied; an empty one is a no-op.
		t.markFinished()
		if len(t.ops) == 0 {
			return nil
		}
		metrics.IncCounter("store.txn.Commit.errors", 1)
		return ErrReadOnlyStore
	}

	if t.store.paged != nil {
		// A paged store applies and commits through its backend (task 3445);
		// no sequence is minted and no WAL frame of this package is written.
		if err := t.commitPaged(ctx); err != nil {
			metrics.IncCounter("store.txn.Commit.errors", 1)
			return err
		}
		return nil
	}

	if len(t.ops) == 0 {
		// Empty commit: no sequence is minted and nothing is applied. It still
		// flushes any prior buffered tail. SyncBuffered, not SyncGroup: this
		// commit appended nothing, so it has no watermark of its own to
		// acknowledge — only a courtesy flush of whatever tail another committer
		// left buffered.
		t.markFinished()
		if syncErr := t.store.wal.SyncBuffered(); syncErr != nil {
			metrics.IncCounter("store.txn.Commit.errors", 1)
			return syncErr
		}
		return nil
	}
	// The cap and the foldable-record bound refuse before anything is applied:
	// they need no claim and cost nothing to undo.
	if err := t.precheckCommit(); err != nil {
		metrics.IncCounter("store.txn.Commit.errors", 1)
		return err
	}

	// CLAIMS BEFORE THE COMMIT RECORD. [lpg.Graph.ApplyDurable] runs the apply
	// first, as one write transaction whose versions stay UNCOMMITTED: each is
	// this transaction's claim on what it writes, so every other writer is
	// refused by it and every reader steps back over it. Only with every claim
	// held does the durable step append and fsync the WAL; only after the fsync
	// does the transaction publish. A conflict, or any other refusal by the
	// in-memory apply, therefore refuses the commit while NOTHING is durable,
	// and a commit whose record is durable can no longer be refused. Until the
	// ACID audit of rmp #2965 the order was the reverse — fsync, then apply —
	// and a concurrent writer's claim refused 161 of 493 durable commits with
	// [ErrCommittedNotApplied].
	//
	// The apply may run more than once: an attempt refused by a direct write or
	// by another store commit is aborted and rerun from the top, bounded; see
	// [lpg.Graph.ApplyDurable]. applyOp is a pure function of the buffered op and
	// the graph, so a rerun applies the same ops to the latest committed state,
	// which is what the post-fsync apply used to see. The store-direct schema
	// counts are not versioned, so they are applied once, in the durable step,
	// after the fsync.
	//
	// EFFECTS, NOT REQUESTS. Each op's version count is sampled around its
	// apply; an op that wrote none changed nothing and is marked, so the durable
	// step leaves it out of the WAL. The mark is rewritten by every attempt, because
	// a rerun applies the ops to a newer state, where a no-op may take effect.
	err := t.store.g.ApplyDurable(ctx, func(wtx lpg.WriteTx) error {
		// The FINAL attempt's transaction is the one commitDurable sees; its
		// created ids are the commit marker's id annex (WAL v2 step 3).
		t.AttachWriteTx(wtx)
		wv := t.store.g.Writer(wtx)
		for i := 0; i < len(t.ops); i++ {
			op := &t.ops[i]
			before, counted := wtx.Versions()
			if i+1 < len(t.ops) && fusesTypedEdge(op, &t.ops[i+1]) {
				// The relationship's type lands in its slot's cell in the
				// append that creates the slot (rmp #3305). Both ops keep
				// their own WAL frame; neither is left out unless the pair
				// changed nothing.
				next := &t.ops[i+1]
				if _, aerr := lpgrestore.TypedAppenderOf[N, W](wv).AddEdgeHTyped(op.Src, op.Dst, op.Weight, op.Handle, next.Label); aerr != nil {
					return aerr
				}
				after, _ := wtx.Versions()
				op.noEffect = counted && after == before
				next.noEffect = op.noEffect
				i++
				continue
			}
			if aerr := applyOp(wv, *op); aerr != nil {
				return aerr
			}
			after, _ := wtx.Versions()
			op.noEffect = counted && !isSchemaCountOp(op.Kind) && after == before
		}
		return nil
	}, t.commitDurable)
	// Every outcome ends the transaction, as every other Commit error does: a
	// refused commit is retried by beginning a new one.
	t.markFinished()
	if err != nil {
		metrics.IncCounter("store.txn.Commit.errors", 1)
		return err
	}
	return nil
}

// commitDurable is the durable step of [Tx.Commit], run by
// [lpg.Graph.ApplyDurable] once the in-memory apply holds every claim: append
// the transaction's frames and [OpCommit] marker, wait for the coalesced fsync
// that covers them, and take the apply-gate turn, so transactions publish in
// sequence order. A nil return means the transaction is durable; an error means
// it is not, and the caller aborts the in-memory apply.
//
// The gate turn is taken on every path once a sequence is minted, and the
// matching advance is the caller's deferred [Tx.finishCommit], so a failure or
// a panic here cannot leave a hole in the dense sequence chain.
func (t *Tx[N, W]) commitDurable() error {
	// Drop the ops the apply found to take no effect (see [Tx.Commit]). The
	// durable step runs once, after the attempt whose apply succeeded, so the
	// marks describe exactly the ops that attempt applied.
	if t.dropNoEffectOps() {
		if len(t.ops) == 0 {
			// Nothing took effect: there is nothing to make durable and no
			// sequence to mint, exactly as for an empty commit.
			return t.store.wal.SyncBuffered()
		}
	}
	// Group-commit phase 1 — APPEND. Contiguity of a transaction's frames is
	// enforced by [wal.Writer.AppendRun], which holds the writer's own mutex for
	// the framing only (rmp #2306). commitTS is 0 — "no MVCC timestamp"
	// (rmp #2309): this path mints no commit instant before the fsync, and
	// recovery treats a zero timestamp as contributing nothing to the derived
	// clock floor. The MVCC path is [Tx.CommitWALOnly].
	_, mark, appendErr := t.appendChecked(0)
	// Group-commit phase 2 — DURABILITY: one coalesced fsync covers this
	// marker and every other concurrently-buffered committer's frames, and
	// fails the whole group on a sync error (poison fails all). If the append
	// itself failed SyncGroup still runs, so a poisoned writer surfaces its
	// sticky error to this committer too.
	syncErr := t.store.wal.SyncGroup(mark)
	// Group-commit phase 3 — ORDER. Wait until every lower-sequence transaction
	// has published (or been skipped), so transactions become visible in WAL
	// order. No lower-sequence committer waits for this one's claims: each
	// minted its sequence only after its own apply had taken all of its claims.
	t.takeApplyTurn()
	if appendErr != nil {
		// No durable, fully-marked transaction exists: recovery discards frames
		// that no durable marker follows.
		return appendErr
	}
	if syncErr != nil {
		// The shared fsync failed: the writer discarded this transaction's
		// frames, so it is NOT durable.
		return syncErr
	}
	// Durable. The store-direct schema counts the apply skipped are applied
	// now; they cannot fail.
	for _, op := range t.ops {
		if isSchemaCountOp(op.Kind) {
			applySchemaCountOp(t.store.g, op)
		}
	}
	return nil
}

// dropNoEffectOps compacts t.ops in place to the ops the apply did not mark
// noEffect, preserving their order, and clears the vacated tail so the dropped
// values are not retained. It reports whether it dropped anything.
func (t *Tx[N, W]) dropNoEffectOps() bool {
	j := 0
	for i := range t.ops {
		if t.ops[i].noEffect {
			continue
		}
		t.ops[j] = t.ops[i]
		j++
	}
	if j == len(t.ops) {
		return false
	}
	clear(t.ops[j:])
	t.ops = t.ops[:j]
	return true
}

// isSchemaCountOp reports whether kind is a schema-DDL op, whose only in-memory
// effect is the graph's unversioned store-direct constraint or index count.
// These ops are always logged; see "The WAL records effects" on [Tx.Commit]
// for why memory and replay still cannot diverge.
func isSchemaCountOp(kind OpKind) bool {
	switch kind {
	case OpCreateConstraint, OpDropConstraint, OpCreateIndex, OpDropIndex:
		return true
	}
	return false
}

// applySchemaCountOp applies the in-memory effect of a schema-DDL op — see the
// matching cases of [applyOp] for why each count exists. It is unversioned, so
// [Tx.Commit] applies it only once the transaction is durable.
func applySchemaCountOp[N comparable, W any](g *lpg.Graph[N, W], op Op[N, W]) {
	switch op.Kind {
	case OpCreateConstraint:
		// The store keeps no constraint registry of its own (constraint
		// enforcement lives in the cypher engine), so the only in-memory effect
		// is to drive the graph's store-direct constraint count. That count
		// makes Graph.HasConstraints true for a txn.Store-direct embedder that
		// never goes through the engine's SetActiveConstraintCount, so a
		// WAL-truncating checkpoint correctly judges its snapshot NOT
		// self-sufficient and retains the OpCreateConstraint frame (#1756).
		g.AddStoreConstraintTyped(uint8(op.ConstraintKind), op.Label, op.Key, op.PropertyType)
	case OpDropConstraint:
		// Mirror the create: drop the store-direct constraint slot so the count
		// falls back to zero once the last constraint is removed.
		g.RemoveStoreConstraint(uint8(op.ConstraintKind), op.Label, op.Key)
	case OpCreateIndex:
		// As with constraints, the store keeps no index registry of its own
		// (index maintenance lives in the cypher engine), so the only in-memory
		// effect is to drive the graph's store-direct index count. That count
		// makes Graph.HasIndexes true for a txn.Store-direct embedder that never
		// goes through the engine's index-def registry, so a WAL-truncating
		// checkpoint correctly judges its snapshot NOT self-sufficient and
		// retains the OpCreateIndex frame (#1755). ConstraintName carries the
		// index name for the index ops (see Tx.CreateIndex / Tx.DropIndex).
		g.AddStoreIndex(op.ConstraintName)
	case OpDropIndex:
		// Mirror the create: drop the store-direct index slot so the count falls
		// back to zero once the last index is removed.
		g.RemoveStoreIndex(op.ConstraintName)
	}
}

// CommitWALOnly durably appends every buffered op to the WAL but does NOT
// apply the ops to the in-memory graph. Use this when the caller has
// already applied mutations eagerly (e.g. [walMutatorAdapter]) and only
// needs WAL durability without a second in-memory pass. It uses the same
// atomic v3 framing as [Tx.Commit] for typed stores.
//
// It performs no in-memory apply of its own, but it STILL advances the
// sequence-ordered apply gate for the sequence it mints. The gate tracks the
// dense per-store transaction sequence shared by [Tx.Commit] and CommitWALOnly;
// if CommitWALOnly minted a sequence without advancing the gate, a later
// [Tx.Commit] on the same store would wait on appliedSeq forever. Taking the
// turn and advancing it (applying nothing) keeps the chain dense whether or not
// the two commit paths are mixed on one store — and both halves happen on EVERY
// exit, panic included, because the advance is deferred through
// [Tx.finishCommit] before the sequence is minted (rmp #2727). The caller (the
// Cypher engine's commitUnderBarrier, #1281) has already applied the mutations
// eagerly inside the visibility barrier, and CommitWALOnly returning only after
// the covering fsync preserves durable-before-visible.
//
// It refuses an unencodable field exactly as [Tx.Commit] does, with
// [ErrFieldTooLong], and for the same reason is now the backstop rather than
// the primary refusal. An eager caller must still undo its in-memory writes on
// that error; the Cypher engine's commitUnderBarrier already does, through
// rollbackUnderBarrier, so an over-long label rejects the whole statement
// atomically rather than leaving visible a label the WAL never recorded
// (rmp #2742). Since rmp #2747 that adapter also refuses the field BEFORE the
// in-memory write, so the undo path is no longer the first line of defence for
// a field the caller supplied.
func (t *Tx[N, W]) CommitWALOnly(commitTS uint64) error {
	defer metrics.Time("store.txn.CommitWALOnly").Stop()
	if t.finished {
		metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
		return ErrTxFinished
	}

	// See [Tx.Commit] for why this is registered before the mint.
	defer t.finishCommit()

	if t.store.readOnly {
		// See the same guard in [Tx.CommitCtx].
		t.markFinished()
		if len(t.ops) == 0 {
			return nil
		}
		metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
		return ErrReadOnlyStore
	}

	if t.store.paged != nil {
		// The paged engine logs page records at modification time and has no
		// WAL-only commit of an eagerly applied buffer. An empty one is a no-op.
		t.markFinished()
		if len(t.ops) == 0 {
			return nil
		}
		metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
		return ErrNotSupportedByPagedStore
	}

	hasSeq, mark, appendErr := t.appendOnly(commitTS)
	if !hasSeq {
		if appendErr != nil {
			metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
			return appendErr
		}
		// Nothing of our own to acknowledge; see the same branch in [Tx.Commit].
		if err := t.store.wal.SyncBuffered(); err != nil {
			metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
			return err
		}
		return nil
	}
	syncErr := t.store.wal.SyncGroup(mark)
	// A sequence was minted: take its apply-gate turn, applying nothing, so the
	// dense chain stays intact for any Commit on this store. The advance is
	// [Tx.finishCommit]'s, deferred above.
	t.takeApplyTurn()
	if appendErr != nil {
		metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
		return appendErr
	}
	if syncErr != nil {
		metrics.IncCounter("store.txn.CommitWALOnly.errors", 1)
		return syncErr
	}
	return nil
}

// waitApplyTurn blocks until the in-memory apply of every transaction with a
// lower sequence than seq has completed (appliedSeq == seq-1), so this
// transaction applies in WAL/sequence order. Sequences are dense because they
// come from a single atomic increment ([Store.txnSeq]) — never because a lock
// serialised the minting — so the predecessor is always exactly seq-1 whether or
// not committers overlap. See the apply-gate fields on [Store].
func (t *Tx[N, W]) waitApplyTurn(seq uint64) {
	s := t.store
	s.applyMu.Lock()
	if s.appliedSeq == seq-1 {
		// Our predecessor has already applied: take the turn without parking.
		// This is the whole path at low concurrency (a single writer never
		// parks), so the gate adds no channel and no allocation there.
		s.applyMu.Unlock()
		return
	}
	// Register our own parking slot under seq, then park. Registering under
	// applyMu after the check above is what rules out a lost wakeup: a
	// predecessor that advances to seq-1 before we register cannot have missed
	// us, because it would have to hold applyMu to do so, and once it has we
	// observe appliedSeq == seq-1 on the fast path instead of parking.
	ch := acquireApplySlot()
	s.applyWaiters[seq] = ch
	s.applyMu.Unlock()

	<-ch
	releaseApplySlot(ch)
}

// advanceApply marks seq's apply step complete and wakes the committer waiting
// on seq+1. It must be called exactly once for every sequence whose turn was
// taken via [Tx.waitApplyTurn], in every outcome (success, apply error, or
// fsync failure) — otherwise a failed transaction would wedge the apply chain
// behind it.
//
// It wakes EXACTLY ONE committer — the holder of seq+1, the only sequence this
// advance can unblock — so its cost is constant in the number of parked
// committers rather than linear in it. See [Store.applyWaiters].
func (t *Tx[N, W]) advanceApply(seq uint64) {
	s := t.store
	s.applyMu.Lock()
	s.appliedSeq = seq
	successor, parked := s.applyWaiters[seq+1]
	if parked {
		delete(s.applyWaiters, seq+1)
	}
	s.applyMu.Unlock()
	if parked {
		// Buffered with capacity one and sent to exactly once (the slot was
		// removed from the map above, so no other advance can reach it), so this
		// never blocks.
		successor <- struct{}{}
	}
}

// applySlotPool recycles apply-gate parking slots so a parked committer
// allocates no channel per transaction. A slot is returned to the pool only
// after its single value has been received, so a pooled channel is always
// empty.
var applySlotPool = sync.Pool{
	New: func() any {
		metrics.IncCounter("store.pool.apply_slot.new", 1)
		return make(chan struct{}, 1)
	},
}

func acquireApplySlot() chan struct{} {
	metrics.IncCounter("store.pool.apply_slot.get", 1)
	//nolint:forcetypeassert // applySlotPool is an unexported package-level sync.Pool whose New returns chan struct{}, and every Put in this package passes chan struct{}
	return applySlotPool.Get().(chan struct{})
}

func releaseApplySlot(ch chan struct{}) {
	metrics.IncCounter("store.pool.apply_slot.put", 1)
	applySlotPool.Put(ch)
}

// appendOnly performs group-commit phase 1: it encodes and appends every
// buffered op to the WAL (without fsyncing), leaving the fsync to a separate,
// coalesced step ([wal.Writer.SyncGroup]) so one fsync amortises across every
// transaction that appended while it was pending. It is the append half of the
// old appendAndSync.
//
// It releases no writer lock, because since rmp #2306 there is none to release:
// concurrent appenders are admitted freely and the WAL writer serialises the
// appends themselves. Before that, this function's release of the capacity-one
// semaphore is what let the next transaction append while this one fsynced —
// which is why group commit was already reachable here, and why retiring the
// semaphore measured throughput-neutral.
//
// Every op is encoded as a v3 frame carrying a fresh per-transaction sequence
// ([Store.txnSeq]), and an [OpCommit] marker frame
// for the same sequence is appended after the last op. The on-disk frame order
// is therefore unchanged from the per-commit path — each transaction's ops are
// contiguous in sequence order, followed by its marker — so recovery's
// all-or-nothing replay is unaffected.
//
// The minted sequence is NOT returned. It is recorded on the Tx
// ([Tx.applyGateSeq]) at the instant of the mint, because the obligation it
// creates outlives this call: the caller's deferred [Tx.finishCommit], which is
// registered before this function is entered, is what discharges it, and on a
// panic unwinding out of here there are no return values for it to read (rmp
// #2727).
//
// The return values:
//   - hasSeq is true once a sequence has been MINTED (txnSeq.Add, inside the WAL
//     writer's append critical section) — true for any non-empty transaction
//     whose run the writer began, even one whose encode/append then failed. A
//     minted sequence MUST take its turn in the apply gate and advance it, or a
//     gap in the dense sequence chain would wedge every higher-sequence
//     committer; the caller therefore enters the gate whenever hasSeq is true
//     and decides whether to apply based on err and the SyncGroup result.
//     hasSeq is false for an empty commit, for the cap-check rejection, and for
//     a run the writer refused before it began (closed or poisoned writer),
//     none of which mints a sequence.
//   - watermark is the run's own durability watermark, to be handed to
//     [wal.Writer.SyncGroup]; it is returned even on error, for the reason that
//     function documents.
//   - err is non-nil when the cap check, encoding, or append failed.
//
// The Tx is marked finished on every path out of this function, so a second
// Commit / CommitWALOnly / Rollback is rejected with [ErrTxFinished].
//
// The store's admitted-writer registration is NOT touched here. It is taken in
// [Store.BeginCtx] and released by [Tx.releaseWriter], which the caller's
// deferred [Tx.finishCommit] runs after the apply gate has been advanced — so a
// draining [Store.RunUnderCommitLock] (#1507 quiesce boundary) observes the
// count reach zero only once every commit it was waiting for has finished both
// its fsync and its gate turn.
func (t *Tx[N, W]) appendOnly(commitTS uint64) (hasSeq bool, watermark int64, err error) {
	if len(t.ops) == 0 {
		// Empty commit: mint no sequence and write no marker. The caller still
		// runs SyncGroup to flush any prior buffered tail (the historical
		// no-op-with-Sync behaviour), then applies nothing.
		t.markFinished()
		return false, 0, nil
	}
	// Bounded resources / Durability: reject an over-cap transaction BEFORE
	// minting a sequence or writing any frame, so a transaction recovery could
	// not replay without unbounded buffering is never made durable and never
	// consumes a sequence slot. The producer cap is <= the recovery cap, so
	// every transaction that passes here is guaranteed to fit recovery's buffer
	// (see [ErrTransactionTooLarge], [DefaultMaxTxnOps]).
	//
	// Bounded resources / Durability: reject, on the same terms and for the same
	// reason, a transaction that would leave an edge handle carrying more labels
	// or properties than store/snapshot can capture — a record that commits and
	// then blocks every checkpoint for ever while the WAL grows without bound
	// (rmp #2784). Like the cap check above it runs BEFORE a sequence is minted
	// and before any frame is written, so a refusal costs nothing durable. See
	// [Tx.checkFoldableHandleRecords] for why this bound cannot be enforced by
	// the encoder the way rmp #2750's value bound is.
	if err := t.precheckCommit(); err != nil {
		return false, 0, err
	}
	return t.appendChecked(commitTS)
}

// precheckCommit is the refusal half of [Tx.appendOnly] for a transaction with
// at least one op: the op cap and the foldable-handle-record bound, checked
// before anything is applied, minted or written. A refusal marks the
// transaction finished and returns the same error appendOnly would.
func (t *Tx[N, W]) precheckCommit() error {
	if t.store.maxTxnOps > 0 && len(t.ops) > t.store.maxTxnOps {
		metrics.IncCounter("store.txn.appendOnly.txnTooLarge", 1)
		t.markFinished()
		return fmt.Errorf("%w: %d ops > cap %d", ErrTransactionTooLarge, len(t.ops), t.store.maxTxnOps)
	}
	if err := t.checkFoldableHandleRecords(); err != nil {
		metrics.IncCounter("store.txn.appendOnly.handleRecordTooLarge", 1)
		t.markFinished()
		return err
	}
	return nil
}

// appendChecked is the minting half of [Tx.appendOnly], for a transaction with
// at least one op that has passed [Tx.precheckCommit]. hasSeq reports whether a
// sequence was minted: true on every return except a run the WAL writer refused
// before it began (closed or poisoned), which mints nothing and owes nothing.
func (t *Tx[N, W]) appendChecked(commitTS uint64) (hasSeq bool, watermark int64, err error) {
	// One scratch buffer, borrowed from the pool, is reused for every op frame
	// and the trailing OpCommit marker. wal.Append copies each encoded payload
	// into its bufio buffer synchronously, so the scratch is safe to reset and
	// reuse for the next op (see encodeScratchPool). The buffer is returned to
	// the pool on every exit path, including encode/append failures.
	scratch := getEncodeScratch()
	defer putEncodeScratch(scratch)
	// The id annex (WAL v2 step 3) is resolved and encoded BEFORE the run, so the
	// WAL writer's critical section does no mapper lookups. A failure here writes
	// nothing and mints nothing.
	annex, anErr := t.resolveAnnex()
	var annexBytes []byte
	if anErr == nil {
		annexBuf := getEncodeScratch()
		defer putEncodeScratch(annexBuf)
		// Encoded here with refs by op index, so a key the codec refuses fails
		// the commit before a sequence is minted; the run re-encodes it with
		// frame indices only when it coalesced a run of ops (rmp #3154).
		annexBytes, anErr = t.appendAnnex((*annexBuf)[:0], annex, nil)
		*annexBuf = annexBytes
	}
	if anErr != nil {
		t.markFinished()
		return false, 0, anErr
	}
	frames := getOpFrames()
	defer putOpFrames(frames)
	// ONE contiguous run, not a loop of independent appends (rmp #2302, audit
	// finding E5). Recovery commits the ops carrying a marker's own TxnSeq and
	// discards the buffered prefix as orphaned, which is correct only while a
	// transaction's frames cannot interleave with another's. That property used to
	// rest on the store semaphore that used to be held here; it now rests on the
	// WAL writer itself, which is the component that owns the file. See
	// [wal.Writer.AppendRun] and docs/design-wal-transaction-contiguity.md.
	//
	// The per-op encoding happens INSIDE the run, so the pooled scratch buffer is
	// still reused for every frame and the commit allocates no more than before.
	valueLimit := t.store.snapshotValueCap()
	mark, aerr := t.store.wal.AppendRun(func(emit func([]byte) error) error {
		// MINT THE SEQUENCE INSIDE THE APPEND CRITICAL SECTION (rmp #2965,
		// round 5). The WAL writer holds its mutex for the whole run, so a
		// sequence minted here is ordered exactly as the records are in the file:
		// sequence order, which is the apply gate's publication order, IS WAL
		// order. Minted before the run, two committers could take sequences in
		// one order and append in the other. PostgreSQL reserves a record's
		// position the same way — inside the WAL insertion lock, in
		// ReserveXLogInsertLocation called from XLogInsertRecord, so position
		// order is byte order in the log (postgres/postgres commit
		// 50d6e533e4d9a0f70d798c534254007c83c0d428; src/backend/access/transam/xlog.c).
		//
		// RECORDED ON THE Tx in the same step: from here the sequence is consumed,
		// so the apply gate must be advanced past it even if an append below fails
		// (a gap would deadlock the dense sequence chain). A partial append is
		// harmless on disk — recovery discards frames no durable matching OpCommit
		// marker follows. The caller's deferred [Tx.finishCommit] can only
		// discharge an obligation it can SEE, which is what makes a panic between
		// the mint and the apply-gate turn survivable (rmp #2727).
		seq := t.store.txnSeq.Add(1)
		t.applyGateSeq, t.applyGateMinted = seq, true
		for i := 0; i < len(t.ops); {
			// A run of by-handle property sets on one relationship is written as
			// one OpSetEdgePropertiesByHandle frame (rmp #3154); n reports how
			// many ops it carries, 0 when the run is a single op or its first two
			// entries do not fit one frame, which are then written one per frame.
			payload, n, enErr := encodeEdgePropertiesRunV3Into((*scratch)[:0], t.ops[i:], seq, t.store.codec, valueLimit)
			if enErr != nil {
				return enErr
			}
			if n == 0 {
				payload, enErr = encodeOpTypedV3Into((*scratch)[:0], t.ops[i], seq, t.store.codec, t.store.wcodec, valueLimit)
				if enErr != nil {
					return enErr
				}
				n = 1
			}
			*scratch = payload // retain the (possibly grown) backing array for reuse
			if err := emit(payload); err != nil {
				return err
			}
			if n > 1 {
				frames.add(uint64(i), n)
			}
			i += n
		}
		marker := encodeCommitV3Into((*scratch)[:0], seq, commitTS)
		if len(frames.starts) == 0 {
			marker = append(marker, annexBytes...)
		} else {
			var err error
			if marker, err = t.appendAnnex(marker, annex, frames); err != nil {
				return err
			}
		}
		*scratch = marker
		return emit(marker)
	})
	t.markFinished()
	return t.applyGateMinted, mark, aerr
}

// Rollback discards buffered ops without touching the WAL or graph.
func (t *Tx[N, W]) Rollback() error {
	defer metrics.Time("store.txn.Rollback").Stop()
	if t.finished {
		metrics.IncCounter("store.txn.Rollback.errors", 1)
		return ErrTxFinished
	}
	t.markFinished()
	t.releaseWriter()
	return nil
}

// markFinished marks the transaction as having consumed its lifecycle, exactly
// once, so a second Commit / CommitWALOnly / Rollback is rejected with
// [ErrTxFinished] rather than acting twice.
//
// It no longer releases anything. Until rmp #2306 this was releaseAfterAppend and
// it freed the single-writer semaphore here — mid-commit, right after the append
// — so that the coalesced fsync did not hold the writer lock. With the semaphore
// retired there is nothing to free at this point: the writer's registration spans
// the whole transaction and is cleared by [Store.exitWriter] when the commit has
// entirely finished. Rollback, which does no commit, calls both.
func (t *Tx[N, W]) markFinished() {
	t.finished = true
}

// encodeOpTyped serialises one op to a v2 (tagged) WAL payload using
// the supplied codecs.
//
// Layout for [OpAddEdge], [OpSetNodeLabel], [OpSetEdgeLabel]:
//
//	uint8  version  (always [OpRecordV2])
//	uint8  kind
//	codec  src
//	codec  dst
//	uint16 labelLen
//	[labelLen]byte label
//
// Layout for [OpAddEdgeWeighted]:
//
//	uint8  version  ([OpRecordV2])
//	uint8  kind     ([OpAddEdgeWeighted])
//	codec  src
//	codec  dst
//	wcodec w
//	uint16 labelLen (always 0 for AddEdge)
//
// Layout for single-endpoint node ops ([OpAddNode], [OpRemoveNode],
// [OpRemoveNodeLabel]):
//
//	uint8  version  ([OpRecordV2])
//	uint8  kind
//	codec  src        (the node key)
//	codec  dst-zero   (zero value; included so the recovery decoder
//	                   can walk both endpoint slots uniformly)
//	uint16 labelLen
//	[labelLen]byte label   (empty for OpAddNode/OpRemoveNode; the label
//	                        for OpRemoveNodeLabel)
//
// Layout for property ops ([OpSetNodeProperty], [OpDelNodeProperty],
// [OpSetEdgeProperty], [OpDelEdgeProperty]):
//
//	uint8  version  ([OpRecordV2])
//	uint8  kind
//	codec  src
//	codec  dst        (zero for node ops; dst key for edge ops)
//	uint16 keyLen
//	[keyLen]byte key
//	[propValue]       (only for Set ops: uint8 kind tag + value bytes)
//
// Layout for [OpRemoveEdge]:
//
//	uint8  version  ([OpRecordV2])
//	uint8  kind
//	codec  src
//	codec  dst
//	uint16 = 0      (empty label)
func encodeOpTyped[N comparable, W any](op Op[N, W], codec Codec[N], wcodec WeightCodec[W]) ([]byte, error) {
	const headroom = 2 + 2 // version + kind + uint16 labelLen
	buf := make([]byte, 0, headroom+len(op.Label)+32)
	buf = append(buf, OpRecordV2, byte(op.Kind))
	return appendOpBodyTyped(buf, op, codec, wcodec, maxSnapshotValueLen)
}

// encodeScratchPool recycles the byte buffers used to serialise WAL op
// payloads on the commit hot path. Each [Tx.appendOnly] op borrows a buffer,
// the codec encoders append the payload into it, [wal.Writer.Append] copies
// that payload into its bufio buffer SYNCHRONOUSLY (bufio.Writer.Write copies
// into its internal buffer before returning), and the buffer is then reset to
// length 0 (its capacity retained) and returned to the pool for the next op.
//
// Reuse is safe precisely because Append's copy completes before the borrow
// returns: no reference to the buffer's backing array survives the Append call,
// so the next op's encode cannot observe or corrupt a frame already handed to
// the WAL. This mirrors RocksDB's reused WriteBatch rep buffer — one scratch
// buffer amortised across a transaction's ops and across transactions — and
// removes the per-op `make([]byte, …)` that the txn layer previously paid for
// every frame (#1509).
//
// The pool holds *[]byte (not []byte) so a Put stores no allocation: a []byte
// placed in a sync.Pool directly would box the slice header on every Put.
var encodeScratchPool = sync.Pool{
	New: func() any {
		// 256 bytes covers the overwhelming majority of op frames (version +
		// kind + txnSeq + endpoints + a short label/property) without a grow,
		// matching the historical `headroom + len(label) + 32` sizing. Larger
		// payloads grow the buffer once and that larger capacity is retained
		// in the pool, so the steady state is allocation-free.
		metrics.IncCounter("store.pool.encode_scratch.new", 1)
		b := make([]byte, 0, 256)
		return &b
	},
}

// getEncodeScratch borrows a zero-length, capacity-retaining scratch buffer.
func getEncodeScratch() *[]byte {
	metrics.IncCounter("store.pool.encode_scratch.get", 1)
	//nolint:forcetypeassert // encodeScratchPool is an unexported package-level sync.Pool whose New returns *[]byte, and every Put in this package passes *[]byte
	return encodeScratchPool.Get().(*[]byte)
}

// putEncodeScratch resets the buffer to length 0 (retaining its grown
// capacity) and returns it to the pool. The caller must hold no live reference
// to the buffer's contents — true on the commit path because [wal.Writer.Append]
// has already copied the payload synchronously before this is called.
func putEncodeScratch(b *[]byte) {
	*b = (*b)[:0]
	metrics.IncCounter("store.pool.encode_scratch.put", 1)
	encodeScratchPool.Put(b)
}

// encodeOpTypedV3Into serialises one op to a v3 ([OpRecordV3]) WAL payload,
// appending into the supplied buffer (which must be length 0) and returning the
// extended slice. It is the pool-aware sibling of [encodeOpTypedV3]: the byte
// layout produced is identical (version + kind + 8-byte txnSeq + v2 body), so
// the on-disk frame is byte-for-byte the same regardless of which encoder built
// the payload.
func encodeOpTypedV3Into[N comparable, W any](buf []byte, op Op[N, W], seq uint64, codec Codec[N], wcodec WeightCodec[W], valueLimit int64) ([]byte, error) {
	buf = append(buf, opRecordMarker(&op), byte(op.Kind))
	buf = binary.LittleEndian.AppendUint64(buf, seq)
	return appendOpBodyTyped(buf, op, codec, wcodec, valueLimit)
}

// encodeCommitV3Into serialises the [OpCommit] marker into the supplied buffer
// (which must be length 0), returning the extended slice. Pool-aware sibling of
// [encodeCommitV3]; the bytes produced are identical.
//
// # The commit timestamp, and why it needs no format bump (rmp #2309)
//
// commitTS is the MVCC instant at which this transaction becomes visible, or zero
// for a writer with no MVCC clock (the store's own [Tx.Commit] path). It is
// appended to the [OpCommit] body, which was previously empty, so that recovery can
// DERIVE the clock's floor from the WAL instead of trusting a persisted counter —
// the shape InnoDB and Memgraph both settled on, and the reason no separate counter
// record exists. See docs/design-mvcc-clock-recovery.md.
//
// This is deliberately NOT a format bump, and that was verified against the code
// rather than assumed. The WAL frame header is magic + version + length + crc32c
// (store/wal/format.go), so it carries no per-record shape. Inside the frame,
// recovery's decodeV3 copies everything after the txnSeq word verbatim into
// Op.Body, and [OpCommit]'s body was ignored by the replay state machine. So:
//
//   - an OLDER reader ignores the extra 8 bytes entirely;
//   - a NEWER reader on an OLDER file sees an empty body and contributes nothing to
//     the derived maximum, falling back to the floor.
//
// The compatibility policy is therefore "absent body means no timestamp", which is
// a test obligation rather than a version negotiation. Neither [CurrentVersion] nor
// [OpRecordV3] changes.
//
// Since WAL v2 step 3 the caller appends the id annex after the timestamp (see
// annex.go): the exact node ids the transaction created. The same policy applies —
// a body that ends after the timestamp is a marker written before the annex
// existed, and recovery replays it as it always did.
func encodeCommitV3Into(buf []byte, seq, commitTS uint64) []byte {
	buf = append(buf, OpRecordV3, byte(OpCommit))
	buf = binary.LittleEndian.AppendUint64(buf, seq)
	return binary.LittleEndian.AppendUint64(buf, commitTS)
}

// encodeOpTypedV3 serialises one op to a v3 ([OpRecordV3]) WAL payload:
// the v2 header (version + kind) plus an 8-byte little-endian transaction
// sequence, followed by the byte-identical v2 body for that kind. The
// sequence groups a transaction's frames so recovery can apply them
// atomically (see [OpRecordV3] and [OpCommit]).
//
// It is the allocating convenience form of [encodeOpTypedV3Into]: it mints a
// fresh, exactly-sized buffer and delegates, so the bytes it returns are
// identical to the pooled commit path's. The commit hot path uses the Into
// form against a pooled buffer (#1509); this form remains the canonical,
// self-contained reference encoder (it is exercised by the byte-identity test).
func encodeOpTypedV3[N comparable, W any](op Op[N, W], seq uint64, codec Codec[N], wcodec WeightCodec[W]) ([]byte, error) {
	const headroom = 2 + 8 + 2 // version + kind + txnSeq + uint16 labelLen
	buf := make([]byte, 0, headroom+len(op.Label)+32)
	return encodeOpTypedV3Into(buf, op, seq, codec, wcodec, maxSnapshotValueLen)
}

// encodeCommitV3 serialises the [OpCommit] marker for a v3 transaction:
// version + kind + the transaction sequence + the MVCC commit timestamp. Recovery
// applies the buffered ops carrying the same sequence when it reads this
// frame; a torn write that loses it discards the whole transaction.
//
// Allocating convenience form of [encodeCommitV3Into]; the bytes are identical.
func encodeCommitV3(seq, commitTS uint64) []byte {
	buf := make([]byte, 0, 2+8+8)
	return encodeCommitV3Into(buf, seq, commitTS)
}

// appendOpBodyTyped appends the codec-encoded body for op to buf (which
// already holds the version + kind, and for v3 the txnSeq). The body
// layout is shared verbatim by the v2 and v3 encoders.
//
// valueLimit is the snapshot fold bound on a property value:
// [maxSnapshotValueLen] in production (rmp #3169).
func appendOpBodyTyped[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N], wcodec WeightCodec[W], valueLimit int64) ([]byte, error) {
	switch op.Kind {
	case OpAddNode, OpRemoveNode, OpRemoveNodeLabel:
		return encodeOpNodeOnly(buf, op, codec)
	case OpSetNodeProperty, OpDelNodeProperty:
		return encodeOpNodeProperty(buf, op, codec, valueLimit)
	case OpRemoveEdge:
		return encodeOpEdgeNoTail(buf, op, codec)
	case OpSetEdgeProperty, OpDelEdgeProperty:
		return encodeOpEdgeProperty(buf, op, codec, valueLimit)
	case OpAddEdgeWeighted:
		return encodeOpEdgeWeighted(buf, op, codec, wcodec)
	case OpAddEdgeH:
		// Weighted-edge body followed by the 8-byte stable handle.
		var err error
		if buf, err = encodeOpEdgeWeighted(buf, op, codec, wcodec); err != nil {
			return nil, err
		}
		return binary.LittleEndian.AppendUint64(buf, op.Handle), nil
	case OpSetEdgeLabelByHandle:
		// Edge-with-label body followed by the 8-byte stable handle.
		var err error
		if buf, err = encodeOpEdgeWithLabel(buf, op, codec); err != nil {
			return nil, err
		}
		return binary.LittleEndian.AppendUint64(buf, op.Handle), nil
	case OpSetEdgePropertyByHandle, OpDelEdgePropertyByHandle:
		// Edge-property body followed by the 8-byte stable handle. The value is
		// appended only for the Set kind (the guard inside encodeOpEdgeProperty
		// omits it for OpDelEdgePropertyByHandle), so the Del frame is
		// byte-symmetric to OpDelEdgeProperty plus the trailing handle.
		var err error
		if buf, err = encodeOpEdgeProperty(buf, op, codec, valueLimit); err != nil {
			return nil, err
		}
		return binary.LittleEndian.AppendUint64(buf, op.Handle), nil
	case OpRemoveEdgeInstanceByHandle, OpRemoveEdgeByHandle:
		// Edge-no-tail body ([Src, Dst, uint16=0]) followed by the 8-byte stable
		// handle. OpRemoveEdgeByHandle is byte-identical to
		// OpRemoveEdgeInstanceByHandle apart from the kind byte.
		var err error
		if buf, err = encodeOpEdgeNoTail(buf, op, codec); err != nil {
			return nil, err
		}
		return binary.LittleEndian.AppendUint64(buf, op.Handle), nil
	case OpCreateConstraint, OpDropConstraint:
		// Schema record: a one-byte constraint-kind tag followed by three
		// length-prefixed strings (label, property, name). No node codec is
		// involved — a constraint carries no endpoints.
		return appendOpConstraintBody(buf, op)
	case OpCreateIndex, OpDropIndex:
		// Index schema record: a one-byte index-kind tag followed by three
		// length-prefixed strings (name, label, property). No node codec is
		// involved — an index definition carries no endpoints.
		return appendOpIndexBody(buf, op)
	default: // OpAddEdge, OpSetNodeLabel, OpSetEdgeLabel
		return encodeOpEdgeWithLabel(buf, op, codec)
	}
}

// appendOpConstraintBody appends the body of an [OpCreateConstraint] /
// [OpDropConstraint] frame to buf:
//
//	uint8  constraintKind ([ConstraintKind])
//	uint16 labelLen        || [labelLen]byte label
//	uint16 propLen         || [propLen]byte property
//	uint16 nameLen         || [nameLen]byte name
//
// The uint16 length prefixes match the label-encoding convention of the
// sibling body encoders. A schema identifier this long is rejected upstream at
// the DDL boundary (cypher/ir maxSchemaIdentifierLen, #1903); the encoder fails
// stop here as a last line of defence so a caller that bypasses that boundary
// (e.g. the embedded Go API) can never silently truncate a label, property, or
// name and corrupt the WAL — an ACID Consistency/Durability breach. The body is
// independent of the node [Codec] because a constraint has no endpoints.
func appendOpConstraintBody[N comparable, W any](buf []byte, op Op[N, W]) ([]byte, error) {
	if err := checkWALSchemaString("constraint label", op.Label); err != nil {
		return nil, err
	}
	if err := checkWALSchemaString("constraint property", op.Key); err != nil {
		return nil, err
	}
	if err := checkWALSchemaString("constraint name", op.ConstraintName); err != nil {
		return nil, err
	}
	buf = append(buf, byte(op.ConstraintKind))
	//nolint:gosec // G115: bounded by checkWALSchemaString("constraint label") at txn.go:2164, which fail-stops any identifier over maxWALSchemaStringLen (65535) before this prefix is written
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Label)))
	buf = append(buf, op.Label...)
	//nolint:gosec // G115: bounded by checkWALSchemaString("constraint property") at txn.go:2167, which fail-stops any identifier over maxWALSchemaStringLen (65535)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Key)))
	buf = append(buf, op.Key...)
	//nolint:gosec // G115: bounded by checkWALSchemaString("constraint name") at txn.go:2170, which fail-stops any identifier over maxWALSchemaStringLen (65535)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.ConstraintName)))
	buf = append(buf, op.ConstraintName...)
	if op.ConstraintKind == ConstraintPropertyType {
		// The canonical type text (rmp #2202), present only for this kind; the
		// frame carries the OpRecordV4 marker, so no older build reads it.
		if err := checkWALSchemaString("constraint property type", op.PropertyType); err != nil {
			return nil, err
		}
		//nolint:gosec // G115: bounded by checkWALSchemaString("constraint property type") on the line above
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.PropertyType)))
		buf = append(buf, op.PropertyType...)
	}
	return buf, nil
}

// opRecordMarker returns the op-record marker a frame of op carries:
// [OpRecordV4] for a schema record an older build would misread (rmp #2202,
// rmp #2166),
// [OpRecordV3] for everything else. See [OpRecordV4].
func opRecordMarker[N comparable, W any](op *Op[N, W]) uint8 {
	if (op.Kind == OpCreateConstraint || op.Kind == OpDropConstraint) && op.ConstraintKind == ConstraintPropertyType {
		return OpRecordV4
	}
	// An index kind above IndexKindBTree (rmp #2166) would read as a node btree
	// in an older build, whose IndexDefsFromRecovery maps every non-hash kind to
	// one.
	if op.Kind == OpCreateIndex && op.IndexKind > IndexKindBTree {
		return OpRecordV4
	}
	return OpRecordV3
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

// maxWALValueLen is the largest byte length a uint32 length prefix in the
// property-value encoders can represent without truncation. It bounds a
// property string, a property byte value, a list element payload, and a list
// element count.
//
// It is a STRUCTURAL bound of the WAL frame — what the prefix can express — and
// it is NOT the module's cap on a property value. That cap is
// [maxSnapshotValueLen] (1 GiB), which is tighter, is measured in the snapshot's
// encoding rather than this one, and is checked first in
// [encodePropertyValue]. This check stands behind it as the prefix backstop.
//
// The claim this comment used to make — that nothing upstream bounds a property
// value, so this is the only bound there is — was already false when it was
// written and is doubly false now: [wal.Encode] refuses an assembled op frame
// over its own 1 GiB maxFrameSize, which for a scalar value binds 17-odd bytes
// tighter than this prefix ever could (rmp #2750).
const maxWALValueLen = math.MaxUint32

// maxWALValueLenInt is [maxWALValueLen] as an int, clamped to what the
// platform's int can hold, so [checkWALValueLen] can compare a len() against it
// with NO conversion. The conversion is what has to go: gosec reports
// `uint64(n)` on an int parameter as a G115 overflow even though every caller
// passes a len(), which the language guarantees non-negative — and suppressing
// a report on a bounds check is precisely the pattern that hid rmp #2742.
//
// On a 64-bit platform the clamp is a no-op. On a 32-bit one an int cannot
// reach MaxUint32 at all, so the clamped bound is unreachable — which is the
// correct behaviour there, because no slice can be long enough to truncate the
// uint32 prefix in the first place.
const maxWALValueLenInt = maxWALValueLen & math.MaxInt

// ErrFieldTooLong is the sentinel every WAL length-prefix refusal wraps. A
// commit that would have to truncate a field's length prefix fails with it
// instead, so the caller sees a typed, testable error rather than an
// acknowledgement of a write recovery will read back wrong.
//
// It reaches the caller from every [Tx] mutator that stages a uint16-prefixed
// field, which refuses the string as it is staged and buffers nothing (rmp
// #2747), and — as the backstop for anything those checks do not cover — from
// [Tx.Commit] and [Tx.CommitWALOnly] (through [Tx.appendOnly]), where the
// offending transaction consumes a sequence and applies nothing. The store
// stays usable for the next transaction either way.
//
// The same sentinel carries the OTHER refusal a property value can earn at
// commit: a value whose snapshot encoding would exceed [maxSnapshotValueLen],
// which the WAL could hold but the checkpointer could never fold (rmp #2750).
//
// # Field kinds (rmp #2942)
//
// ErrFieldTooLong is the UMBRELLA. Every refusal also matches exactly one
// narrower sentinel or none, so a caller can tell WHAT was too long without
// parsing the message:
//
//   - [ErrTokenTooLong] — a label, a relationship type, a property key, or a
//     schema identifier (index or constraint name, label, property) over the
//     uint16 length prefix every WAL op body reserves for one: 65535 bytes.
//   - [ErrValueTooLong] — a property value over a durable format's cap: the
//     snapshot fold cap ([maxSnapshotValueLen], 1 GiB) or the WAL's uint32
//     prefix (a string or byte payload, a list element, a list element count).
//   - neither — a per-edge-handle label or property COUNT over the snapshot's
//     per-record cap (rmp #2784), which is neither a token nor a value.
//
// errors.Is(err, ErrFieldTooLong) holds for all three, so every caller that
// tested the umbrella before the split still matches.
var ErrFieldTooLong = errors.New("txn: field too long for its WAL length prefix")

// ErrTokenTooLong is the refusal for a TOKEN: a label, a relationship type, a
// property key, or a schema identifier longer than [lpg.MaxTokenLen] (65535
// bytes), the most the WAL's uint16 length prefix can carry. [CheckSchemaField]
// reports it before anything is staged.
//
// It is the same value as [lpg.ErrTokenTooLong] (rmp #2748), so a refusal from
// the in-memory engine and one from this layer match each other's name. A
// refusal raised by THIS package also matches the umbrella [ErrFieldTooLong]
// (rmp #2942); one raised by graph/lpg, which knows nothing of the WAL, does
// not.
var ErrTokenTooLong = lpg.ErrTokenTooLong

// ErrValueTooLong is the [ErrFieldTooLong] refusal for a property VALUE whose
// encoding exceeds what a durable format can carry: the snapshot fold cap
// (1 GiB) or the WAL's uint32 length prefix. errors.Is(err, ErrFieldTooLong) is
// also true for it (rmp #2942).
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
// SIBLING of [ErrFieldTooLong] and deliberately not the same sentinel: that one
// means "this field is too long for a durable format to carry" and names a
// length and a cap, whereas a nested list is refused for its SHAPE at any size,
// so folding the two would produce a refusal message with no length to report.
//
// # Why it is refused rather than supported (rmp #2783)
//
// Neither durable format can carry the value, and the WAL's failure was silent:
//
//   - store/txn's own list encoder has a case for every scalar element kind and
//     none for PropList, so a nested element was written as its kind byte, a
//     uint32 length of ZERO, and no payload. The inner list's contents never
//     reached the WAL at all. Measured on
//     [[1, 2], "tail"]: 07 02000000 | 07 00000000 | 01 04000000 "tail" — and a
//     three-level nest encodes to the same bytes as a two-level one, so the
//     depth is not even recoverable in principle.
//   - Both WAL decoders ([decodeTxnListElement] and store/recovery's
//     decodeRecoveryListElement) then refuse kind 7 as an unknown element kind.
//     That error is raised INSIDE an already-committed v3 transaction, so replay
//     stops there: the acknowledged transaction and every transaction committed
//     after it were dropped, while Open returned a nil error and reported the
//     tail clean. A durability breach that announced nothing.
//   - store/snapshot refuses the same value outright when the checkpointer folds
//     it ("nested PropList not supported", store/snapshot/properties.go), so
//     every checkpoint failed for as long as the value lived in the graph and
//     the WAL prefix was never truncated — the permanent-checkpoint block rmp
//     #2750 named.
//
// Supporting it in both formats would be a durable-format change, and the value
// is not a legitimate one to begin with: openCypher restricts a property to a
// primitive or a FLAT list of primitives and classifies a nested list as
// InvalidPropertyType. The Cypher write path has refused it since the
// 2026-07-13 security audit (F3) — see cypher/exec.ErrNestedPropertyValue and
// cypher.isStorableProperty, both of which cite this storage limitation as their
// reason. Until now the Go API was the one door left open, and it led to silent
// loss. This sentinel closes it, so all four layers now agree.
//
// It reaches the caller from [Tx.Commit] and [Tx.CommitWALOnly] (through
// [Tx.appendOnly] and [encodePropertyValue]), which is the choke point every
// property-bearing op passes: OpSetNodeProperty, OpSetEdgeProperty and
// OpSetEdgePropertyByHandle are the only three kinds that carry a value, and all
// three encode it there. The offending transaction consumes a sequence and
// applies nothing; the store stays usable for the next transaction.
var ErrNestedPropertyList = errors.New("txn: a nested list is not a valid property value")

// CheckSchemaField reports whether s fits the uint16 length prefix every WAL
// frame reserves for a schema string — a label, a property key, or a schema
// identifier — returning an error wrapping [ErrTokenTooLong] and
// [ErrFieldTooLong] when it does not. what names the field in that error
// ("node label", "edge property key", ...). The bound is [lpg.MaxTokenLen],
// 65535 bytes.
//
// It exists so a caller that stages work of its own BEFORE it reaches a [Tx]
// mutator can refuse an unencodable field at its own API boundary, against the
// ONE definition of the bound rather than a second copy of the number. The
// Cypher engine's WAL-backed adapter uses it exactly that way (rmp #2747): it
// refuses an over-long label before the in-memory write lands, so the refusal
// costs no mutation to undo and, in particular, leaves no entry in the
// process-lifetime [lpg.LabelRegistry], which a rollback does not reverse.
//
// A caller that has nothing to do before the mutator does not need it: every
// [Tx] mutator that stages a uint16-prefixed field checks its own argument.
func CheckSchemaField(what, s string) error { return checkWALSchemaString(what, s) }

// checkWALSchemaString rejects a string whose byte length would overflow the
// uint16 length prefix its frame reserves, converting silent truncation into a
// fail-stop commit error (#1903 for the schema encoders, rmp #2742 for the five
// mutation encoders the guard originally missed).
//
// It is called TWICE on a staged field, and deliberately: once by the mutator
// that stages it (reject at the API) and once by the encoder that writes it
// (backstop). See [Tx.SetNodeLabel] for why both.
func checkWALSchemaString(what, s string) error {
	if len(s) > maxWALSchemaStringLen {
		return errFieldTooLong(ErrTokenTooLong, what, len(s), maxWALSchemaStringLen)
	}
	return nil
}

// checkWALValueLen is [checkWALSchemaString] for a uint32-prefixed payload: a
// property value, a list element, or a list element count (rmp #2742).
func checkWALValueLen(what string, n int) error {
	if n > maxWALValueLenInt {
		return errFieldTooLong(ErrValueTooLong, what, n, maxWALValueLen)
	}
	return nil
}

// maxSnapshotValueLen is the module's cap on a single property value: 1 GiB,
// measured in the SNAPSHOT's encoding of that value.
//
// It is the same number as store/snapshot's maxValueLen (properties.go), which
// is the cap [github.com/FlavioCFOliveira/GoGraph/store/snapshot.ReadProperties]
// enforces and is therefore the largest value the checkpoint format can carry.
// The two are separate declarations of one number, because store/txn does not
// import store/snapshot; TestSnapshotValueCapAgreement_2750 pins each side to
// the literal and names the other, so neither can be moved alone.
//
// # Why the transaction layer enforces a CHECKPOINT bound (rmp #2750)
//
// A value the snapshot cannot encode is a value the checkpointer can never
// fold. Capture (phase 1) refuses it with snapshot.ErrFieldTooLong, the
// checkpoint fails before phase 3 truncates the WAL prefix, and the WAL is
// retained — correctly, since the data exists nowhere else. But the checkpoint
// then fails again on every later attempt, for as long as that value lives in
// the graph, and the WAL grows without bound. Accepting a write that can never
// be folded is a bounded-resources defect and a durability trap, so the refusal
// belongs at COMMIT, where the caller can still act on it.
//
// # Why it is not [maxWALValueLen], and why neither bound implies the other
//
// [maxWALValueLen] bounds what the WAL's own uint32 length prefix can express.
// This bounds what the checkpoint format can fold, and it is measured in a
// DIFFERENT encoding — which is precisely why the two numbers cannot be
// compared directly:
//
//   - For a SCALAR the snapshot encoding is the smaller one (a string is stored
//     raw, its kind and length living in the record header), so the WAL side
//     binds first and no scalar can reach this cap. [wal.Encode] refuses an op
//     frame over its own 1 GiB maxFrameSize, and that frame carries the value
//     plus at least 17 bytes of framing, so a 1 GiB string is already refused at
//     commit with [wal.ErrFrameTooLarge] before it is measured here.
//   - For a [lpg.PropList] the snapshot encoding is the LARGER one. Both formats
//     write (uint8 kind | uint32 len | payload) per element, but store/snapshot
//     gives a PropInt64 element a fixed 8 bytes and a PropTime element a fixed
//     16, where this package writes a varint. A list of small integers therefore
//     costs 13 bytes per element in the snapshot against 6 in the WAL. Measured,
//     not estimated: a list of 82_595_525 such elements assembles a
//     495_573_177-byte WAL frame (comfortably inside maxFrameSize) and a
//     1_073_741_829-byte snapshot value (5 bytes over this cap). Before this
//     guard that list committed durably and then made every checkpoint fail,
//     permanently.
//
// So the WAL's frame cap cannot stand in for this one, and this one cannot
// stand in for the WAL's. Both are enforced.
const maxSnapshotValueLen = 1 << 30

// snapshotEncodedValueLen reports, exactly, how many bytes store/snapshot's
// encodePropertyValue produces for v — the length its writeNodePropRecord /
// writeEdgePropRecord will put behind a uint32 prefix and test against the
// snapshot's own cap.
//
// It COMPUTES rather than encodes, so refusing an unfoldable value at commit
// costs one allocation-free walk instead of building the snapshot's copy of a
// value that is about to be rejected. TestSnapshotEncodedValueLen_Exact_2750
// pins the arithmetic against the real snapshot writer, for every kind and for
// a list mixing all of them, so the computation cannot drift from the encoder
// it models.
//
// The accumulator is an int64 and not an int: on a 32-bit platform a list of a
// few hundred million small integers sums past MaxInt32 in the snapshot's
// encoding, and a truncated sum would compare as SMALL and let the value
// through.
//
// # What it costs, measured
//
// This function does not inline (`go build -gcflags='-m' ./store/txn/` reports
// only checkSnapshotFoldableLen as inlinable), and for a PropString or PropBytes
// it repeats the type assertion [encodePropertyValue] is about to make. On an
// Apple M4, six interleaved benchstat pairs against the same tree with the guard
// call removed:
//
//	property value             +2.17ns/op   (3.224n -> 5.398n, +67%, p=0.002 n=6)
//	list element               +1.04ns/elem (127.2us -> 137.6us for 10k, p=0.002)
//	FULL COMMIT, one property  no significant difference (3.711m -> 3.696m, p=0.310)
//
// The end-to-end figure is the one that decides it: the encode is followed by a
// WAL append and an fsync that cost six orders of magnitude more. Buying those
// nanoseconds back means writing the snapshot's length arithmetic a second time,
// inline, next to the encoder — which is precisely the duplication that let the
// two formats disagree and opened rmp #2750. Correctness outranks speed.
func snapshotEncodedValueLen(v lpg.PropertyValue) int64 {
	if v.Kind() != lpg.PropList {
		return snapshotEncodedScalarLen(v)
	}
	elems, _ := v.List()
	// uint32 element count, then (uint8 kind | uint32 len | payload) per element.
	n := int64(4)
	for i := range elems {
		n += 5 + snapshotEncodedScalarLen(elems[i])
	}
	return n
}

// snapshotEncodedScalarLen is [snapshotEncodedValueLen] for a value that is not
// a list, mirroring store/snapshot's per-kind widths: 8 bytes for PropInt64 and
// PropFloat64 (its fixed64ValueSize), 16 for PropTime (timeValueSize), 1 for
// PropBool (boolValueSize), and the raw bytes for PropString and PropBytes.
//
// A [lpg.PropList] arriving here would be a NESTED list, and since rmp #2783 it
// cannot: [checkFlatPropertyList] refuses such a value in [encodePropertyValue]
// before this function is reached. It is still reported as zero for the same
// reason a kind neither format knows is — this function's contract is to model
// store/snapshot's widths, and store/snapshot does not size a nested element at
// all, it refuses the whole value. Zero is therefore the honest answer and never
// a load-bearing one: the value's fate was settled one check earlier.
//
// Before #2783 that deferral was the defect. The refusal this comment pointed at
// lived in store/snapshot and fired at CHECKPOINT time, long after the commit
// had been acknowledged, so the value was accepted here and lost on replay.
func snapshotEncodedScalarLen(v lpg.PropertyValue) int64 {
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		return int64(len(s))
	case lpg.PropBytes:
		b, _ := v.Bytes()
		return int64(len(b))
	case lpg.PropInt64, lpg.PropFloat64:
		return 8
	case lpg.PropTime:
		return 16
	case lpg.PropBool:
		return 1
	case lpg.PropTemporal:
		return temporalEncodedLen(v)
	case lpg.PropPoint:
		return pointEncodedLen(v)
	default:
		return 0
	}
}

// pointEncodedLen is the length of a PropPoint's binary encoding (24 or 32
// bytes; rmp #2048). An invalid value measures 0; [appendPropertyValue] refuses
// it.
func pointEncodedLen(v lpg.PropertyValue) int64 {
	p, _ := v.Point()
	var scratch [32]byte
	b, err := p.AppendBinary(scratch[:0])
	if err != nil {
		return 0
	}
	return int64(len(b))
}

// temporalEncodedLen is the length of a PropTemporal's binary encoding, the
// value bytes both this package and store/snapshot write for it (rmp #3186). An
// invalid value measures 0; [appendPropertyValue] refuses it.
func temporalEncodedLen(v lpg.PropertyValue) int64 {
	t, _ := v.Temporal()
	var scratch [320]byte
	b, err := t.AppendBinary(scratch[:0])
	if err != nil {
		return 0
	}
	return int64(len(b))
}

// checkSnapshotFoldableLen rejects a property value whose snapshot encoding
// would exceed [maxSnapshotValueLen] — a value that would commit durably and
// then make every checkpoint fail for as long as it lived (rmp #2750).
//
// It takes the length rather than the value so the bound can be pinned at its
// exact boundary without materialising a gigabyte, the way store/snapshot's own
// checkSnapshotValueLen is pinned.
//
// limit is [maxSnapshotValueLen] on every production path; only tests pass a
// smaller one, through [Store.snapshotValueCap] (rmp #3169).
func checkSnapshotFoldableLen(what string, n, limit int64) error {
	if n > limit {
		return errFieldTooLongN(ErrValueTooLong, what, n, uint64(limit)) //nolint:gosec // G115: limit is a positive cap (maxSnapshotValueLen or a smaller test cap)
	}
	return nil
}

// snapshotValueCap is the property-value fold bound this store enforces:
// [maxSnapshotValueLen] unless a test lowered it through valueCap (rmp #3169).
func (s *Store[N, W]) snapshotValueCap() int64 {
	if s.valueCap > 0 {
		return s.valueCap
	}
	return maxSnapshotValueLen
}

// checkFlatPropertyList refuses a [lpg.PropList] that contains a PropList
// element — a value the WAL encoder would write with a zero-length payload and
// no decoder could read back, and that store/snapshot refuses outright (rmp
// #2783; the full account is on [ErrNestedPropertyList]).
//
// A value that is not a list is flat by definition and returns immediately, so
// the walk is paid only where nesting is possible. It tests only the element's
// KIND and never descends: an element that is itself a list is refused whatever
// it holds, so there is nothing below the first level to inspect. That also
// means the check terminates in O(len(elems)) and cannot be driven into deep
// recursion by a pathological value.
//
// It is a separate walk from [snapshotEncodedValueLen] rather than a flag fused
// into that function's loop, because that function owns the ONE copy of the
// snapshot's length arithmetic and rmp #2750 was caused by exactly the
// duplication that fusing would invite.
//
// # What the extra walk costs, measured
//
// One Kind() read per element, over a slice [snapshotEncodedValueLen] then reads
// again. On an Apple M4 (loadavg 1.7-2.3 either side, so not an idle host), six
// interleaved benchstat pairs of [encodePropertyValue] against the same tree
// with the guard call removed:
//
//	flat list, 10 elements       150.2n -> 156.9n   +4.50% (p=0.002 n=6)
//	flat list, 100_000 elements  1.387m -> 1.419m   +2.32% (p=0.002 n=6)
//	scalar string                5.324n -> 5.644n   +6.01% (p=0.009 n=6)
//
// The noise floor, measured the same way with the same binary on both sides, is
// no significant difference on all three (p=0.485 / 0.394 / 0.370), so all three
// deltas are real rather than drift.
//
// The list figures are the walk itself, about 0.67ns per element. The scalar
// figure is 0.32ns on a path this function is never called from — [encodePropertyValue]
// routes only a PropList here — so it is most likely the extra arm in that
// function's kind switch rather than work; that attribution is argued from the
// diff, not established by measurement, and it was not worth the experiment to
// settle, because the quantity is 0.32ns against a commit that ends in an fsync.
// Buying it back would mean refusing the value after the encoder had already
// appended bytes for it. Correctness outranks speed.
func checkFlatPropertyList(v lpg.PropertyValue) error {
	if v.Kind() != lpg.PropList {
		return nil
	}
	elems, _ := v.List()
	for i := range elems {
		if elems[i].Kind() == lpg.PropList {
			return fmt.Errorf("%w: element %d of the list is itself a list", ErrNestedPropertyList, i)
		}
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
// which [checkSnapshotFoldableLen] needs because it sums a list's elements and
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

// appendOpIndexBody appends the body of an [OpCreateIndex] / [OpDropIndex]
// frame to buf:
//
//	uint8  indexKind  ([IndexKind])
//	uint16 nameLen    || [nameLen]byte  name
//	uint16 labelLen   || [labelLen]byte label
//	uint16 propLen    || [propLen]byte  property
//
// The body is independent of the node [Codec] because an index definition
// carries no endpoints. Like [appendOpConstraintBody] it fails stop on a schema
// string too long for the uint16 length prefix (#1903).
func appendOpIndexBody[N comparable, W any](buf []byte, op Op[N, W]) ([]byte, error) {
	if err := checkWALSchemaString("index name", op.ConstraintName); err != nil {
		return nil, err
	}
	if err := checkWALSchemaString("index label", op.Label); err != nil {
		return nil, err
	}
	if err := checkWALSchemaString("index property", op.Key); err != nil {
		return nil, err
	}
	buf = append(buf, byte(op.IndexKind))
	//nolint:gosec // G115: bounded by checkWALSchemaString("index name") at txn.go:2271, which fail-stops any identifier over maxWALSchemaStringLen (65535)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.ConstraintName)))
	buf = append(buf, op.ConstraintName...)
	//nolint:gosec // G115: bounded by checkWALSchemaString("index label") at txn.go:2274, which fail-stops any identifier over maxWALSchemaStringLen (65535)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Label)))
	buf = append(buf, op.Label...)
	//nolint:gosec // G115: bounded by checkWALSchemaString("index property") at txn.go:2277, which fail-stops any identifier over maxWALSchemaStringLen (65535)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Key)))
	buf = append(buf, op.Key...)
	return buf, nil
}

// encodeOpNodeOnly writes the [Src, zero, label] tail for OpKinds that
// operate on a single node (OpAddNode, OpRemoveNode, OpRemoveNodeLabel).
//
// The label is bounded first, before any byte is emitted, exactly as
// [appendOpConstraintBody] bounds a schema identifier. Until rmp #2742 it was
// not: a 65536-byte label recovered as 0 bytes and a 70000-byte one as a WRONG
// 4464 bytes, with every call — SetNodeLabel, Commit, wal.Close — returning nil.
func encodeOpNodeOnly[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N]) ([]byte, error) {
	if err := checkWALSchemaString("node label", op.Label); err != nil {
		return nil, err
	}
	var zero N
	var err error
	if buf, err = codec.Encode(buf, op.Src); err != nil {
		return nil, err
	}
	if buf, err = codec.Encode(buf, zero); err != nil {
		return nil, err
	}
	//nolint:gosec // G115: bounded by checkWALSchemaString("node label") at txn.go:2301, which fail-stops any label over maxWALSchemaStringLen (65535) before this prefix is written (rmp #2742)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Label)))
	buf = append(buf, op.Label...)
	return buf, nil
}

// encodeOpNodeProperty writes the [Src, zero, keyLen, key, (value)] tail
// for OpSetNodeProperty / OpDelNodeProperty.
//
// The key is uint16-prefixed and bounded here; the VALUE is uint32-prefixed and
// bounded inside [encodePropertyValue]. The two limits differ by design — a
// 70000-byte property value is legitimate and must keep working, a 70000-byte
// property key cannot be represented (rmp #2742).
func encodeOpNodeProperty[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N], valueLimit int64) ([]byte, error) {
	if err := checkWALSchemaString("node property key", op.Key); err != nil {
		return nil, err
	}
	if op.Kind == OpSetNodeProperty {
		if err := checkFoldablePropertyValue(op.Value, valueLimit); err != nil {
			return nil, err
		}
	}
	var zero N
	var err error
	if buf, err = codec.Encode(buf, op.Src); err != nil {
		return nil, err
	}
	if buf, err = codec.Encode(buf, zero); err != nil {
		return nil, err
	}
	//nolint:gosec // G115: bounded by checkWALSchemaString("node property key") at txn.go:2326, which fail-stops any key over maxWALSchemaStringLen (65535) before this prefix is written (rmp #2742)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Key)))
	buf = append(buf, op.Key...)
	if op.Kind == OpSetNodeProperty {
		if buf, err = appendPropertyValue(buf, op.Value); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// encodeOpEdgeNoTail writes [Src, Dst, 0] for OpRemoveEdge (the empty
// label tail keeps the OpRecord layout uniform).
func encodeOpEdgeNoTail[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N]) ([]byte, error) {
	var err error
	if buf, err = codec.Encode(buf, op.Src); err != nil {
		return nil, err
	}
	if buf, err = codec.Encode(buf, op.Dst); err != nil {
		return nil, err
	}
	buf = binary.LittleEndian.AppendUint16(buf, 0)
	return buf, nil
}

// encodeOpEdgeProperty writes [Src, Dst, keyLen, key, (value)] for
// OpSetEdgeProperty / OpDelEdgeProperty.
//
// Key and value are bounded exactly as in [encodeOpNodeProperty] (rmp #2742).
func encodeOpEdgeProperty[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N], valueLimit int64) ([]byte, error) {
	if err := checkWALSchemaString("edge property key", op.Key); err != nil {
		return nil, err
	}
	if op.Kind == OpSetEdgeProperty || op.Kind == OpSetEdgePropertyByHandle {
		if err := checkFoldablePropertyValue(op.Value, valueLimit); err != nil {
			return nil, err
		}
	}
	var err error
	if buf, err = codec.Encode(buf, op.Src); err != nil {
		return nil, err
	}
	if buf, err = codec.Encode(buf, op.Dst); err != nil {
		return nil, err
	}
	//nolint:gosec // G115: bounded by checkWALSchemaString("edge property key") at txn.go:2367, which fail-stops any key over maxWALSchemaStringLen (65535) before this prefix is written (rmp #2742)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Key)))
	buf = append(buf, op.Key...)
	if op.Kind == OpSetEdgeProperty || op.Kind == OpSetEdgePropertyByHandle {
		if buf, err = appendPropertyValue(buf, op.Value); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// encodeOpEdgeWeighted writes [Src, Dst, weight, labelLen, label] for
// OpAddEdgeWeighted. The weight bytes are omitted when wcodec is nil.
//
// The label is bounded as in [encodeOpNodeOnly] (rmp #2742). No current [Tx]
// method sets Op.Label on a kind routed here — [Tx.AddEdge] and
// [Tx.AddEdgeWithHandle] emit OpAddEdgeH with an empty label — so the guard is
// unreachable through today's public API; it bounds the wire kind, not the
// caller, and the wire kind is still decoded by recovery.
func encodeOpEdgeWeighted[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N], wcodec WeightCodec[W]) ([]byte, error) {
	if err := checkWALSchemaString("edge label", op.Label); err != nil {
		return nil, err
	}
	var err error
	if buf, err = codec.Encode(buf, op.Src); err != nil {
		return nil, err
	}
	if buf, err = codec.Encode(buf, op.Dst); err != nil {
		return nil, err
	}
	if wcodec != nil {
		if buf, err = wcodec.Encode(buf, op.Weight); err != nil {
			return nil, err
		}
	}
	//nolint:gosec // G115: bounded by checkWALSchemaString("edge label") at txn.go:2397, which fail-stops any label over maxWALSchemaStringLen (65535) before this prefix is written (rmp #2742)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Label)))
	buf = append(buf, op.Label...)
	return buf, nil
}

// encodeOpEdgeWithLabel writes [Src, Dst, labelLen, label] for the
// default group (OpAddEdge, OpSetNodeLabel, OpSetEdgeLabel).
//
// The label is bounded as in [encodeOpNodeOnly] (rmp #2742). This encoder
// serves both a node label (OpSetNodeLabel) and an edge label
// (OpAddEdge, OpSetEdgeLabel, and OpSetEdgeLabelByHandle through its caller),
// so the refusal names the field generically.
func encodeOpEdgeWithLabel[N comparable, W any](buf []byte, op Op[N, W], codec Codec[N]) ([]byte, error) {
	if err := checkWALSchemaString("label", op.Label); err != nil {
		return nil, err
	}
	var err error
	if buf, err = codec.Encode(buf, op.Src); err != nil {
		return nil, err
	}
	if buf, err = codec.Encode(buf, op.Dst); err != nil {
		return nil, err
	}
	//nolint:gosec // G115: bounded by checkWALSchemaString("label") at txn.go:2426, which fail-stops any label over maxWALSchemaStringLen (65535) before this prefix is written (rmp #2742)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Label)))
	buf = append(buf, op.Label...)
	return buf, nil
}

// encodePropertyValue appends the wire encoding of a [lpg.PropertyValue] to buf.
//
// It fails stop, buffering nothing, on a value either durable format could not
// carry:
//
//   - a [lpg.PropList] with a PropList element, which this format writes with a
//     zero-length payload (destroying it), no decoder can read back, and
//     store/snapshot refuses outright (rmp #2783) — see
//     [checkFlatPropertyList] and [ErrNestedPropertyList];
//   - a value whose SNAPSHOT encoding would exceed [maxSnapshotValueLen], which
//     would commit here and then block every checkpoint for ever (rmp #2750) —
//     see [checkSnapshotFoldableLen];
//   - a payload too long for the uint32 prefix that describes it in the WAL
//     (rmp #2742) — see [checkWALValueLen].
//
// Format:
//
//	uint8  kind tag  ([lpg.PropertyKind])
//	...value bytes...
//
// Kind tags map 1:1 to [lpg.PropString], [lpg.PropInt64], [lpg.PropFloat64],
// [lpg.PropBool], [lpg.PropTime], [lpg.PropBytes], [lpg.PropList],
// [lpg.PropTemporal], [lpg.PropPoint]. For [lpg.PropString], [lpg.PropBytes],
// [lpg.PropTemporal] and [lpg.PropPoint] the value is prefixed with a uint32 LE
// length; a PropTemporal's value is its [lpg.Temporal.AppendBinary] encoding and
// a PropPoint's its [lpg.Point.AppendBinary] encoding. For [lpg.PropInt64] the value is a signed varint. For [lpg.PropFloat64]
// the value is a uint64 LE IEEE-754 bit pattern. For [lpg.PropBool] the value is
// a single byte (0 or 1). For [lpg.PropTime] the value is the UTC Unix nanoseconds
// as a signed varint. For [lpg.PropList] the value is a uint32 LE element-count
// followed by element-count sub-records encoded as:
//
//	uint8  elem-kind
//	uint32 elem-payload-len
//	[elem-payload-len]byte elem-payload
//
// A list element is a scalar. A PropList element is refused with
// [ErrNestedPropertyList] before any byte is written, and no element kind other
// than the nine above can occur, so every payload this format emits is one a
// decoder can read back.
func encodePropertyValue(buf []byte, v lpg.PropertyValue) ([]byte, error) {
	if err := checkFoldablePropertyValue(v, maxSnapshotValueLen); err != nil {
		return nil, err
	}
	return appendPropertyValue(buf, v)
}

// checkFoldablePropertyValue is the admission half of [encodePropertyValue]:
// it refuses a value the checkpoint format could never fold, against
// valueLimit ([maxSnapshotValueLen] in production, a smaller cap only from a
// test store, rmp #3169). The op encoders call it BEFORE their codec calls, so
// valueLimit is consumed while it is still in a register and is not spilled
// across the codec's interface calls.
func checkFoldablePropertyValue(v lpg.PropertyValue, valueLimit int64) error {
	// Refuse a value the CHECKPOINT format could never fold, before a byte of it
	// reaches the WAL (rmp #2750). This is the TIGHTER of the two bounds this
	// function enforces, and is measured in the snapshot's encoding rather than
	// this one, so it is checked first and the per-field checkWALValueLen calls
	// below stand behind it as the uint32-prefix backstop — the same
	// reject-first/backstop-behind pairing rmp #2747 established for the
	// uint16-prefixed schema strings.
	//
	// The fixed-width kinds are skipped rather than tested. store/snapshot gives
	// each of them a constant width — 8 bytes for PropInt64 and PropFloat64, 1
	// for PropBool, 16 for PropTime — so a bound test on them is a comparison
	// that cannot fail, and this package treats such a check as waste, not as
	// defence. The switch is written as an exemption list and not as an
	// inclusion list on purpose: a property kind added later falls into default
	// and IS measured, so the fail-safe direction is the automatic one.
	// Measured: the exemption removes 2.15ns/op from a PropInt64 value, and the
	// walk it avoids costs nothing that could ever change the outcome.
	switch v.Kind() {
	case lpg.PropInt64, lpg.PropFloat64, lpg.PropBool, lpg.PropTime:
	case lpg.PropList:
		// SHAPE before SIZE. A nested list is refused at any size, and its
		// length is not a meaningful quantity to report: snapshotEncodedValueLen
		// sizes a nested element as zero bytes (which is what this package's
		// encoder used to write for it), so a nested list measures SMALL and
		// would sail through the fold bound. Refusing the shape first also keeps
		// the refusal message honest — it names the offending element rather
		// than a length and a cap (rmp #2783).
		if err := checkFlatPropertyList(v); err != nil {
			return err
		}
		if err := checkSnapshotFoldableLen("property value", snapshotEncodedValueLen(v), valueLimit); err != nil {
			return err
		}
	default:
		// PropString, PropBytes, and any kind added later. None of them can
		// contain a PropertyValue, so nesting is not reachable here and the
		// shape check is deliberately NOT called: measured, routing a scalar
		// through it cost 1.0ns/op for a call that could only ever return nil
		// (5.319n -> 6.316n on a string value, p=0.002 n=6), and this package
		// treats a check that cannot fail as waste rather than as defence.
		if err := checkSnapshotFoldableLen("property value", snapshotEncodedValueLen(v), valueLimit); err != nil {
			return err
		}
	}
	return nil
}

// appendPropertyValue appends v's WAL encoding to buf. The caller has already
// admitted v through [checkFoldablePropertyValue].
func appendPropertyValue(buf []byte, v lpg.PropertyValue) ([]byte, error) {
	buf = append(buf, byte(v.Kind()))
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		if err := checkWALValueLen("property string value", len(s)); err != nil {
			return nil, err
		}
		//nolint:gosec // G115: bounded by checkWALValueLen("property string value") at txn.go:2470, which fail-stops any value over maxWALValueLen (MaxUint32) before this prefix is written (rmp #2742)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(s)))
		buf = append(buf, s...)
	case lpg.PropInt64:
		i, _ := v.Int64()
		buf = binary.AppendVarint(buf, i)
	case lpg.PropFloat64:
		f, _ := v.Float64()
		buf = binary.LittleEndian.AppendUint64(buf, math.Float64bits(f))
	case lpg.PropBool:
		b, _ := v.Bool()
		if b {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
	case lpg.PropTime:
		t, _ := v.Time()
		buf = binary.AppendVarint(buf, t.UnixNano())
	case lpg.PropBytes:
		bs, _ := v.Bytes()
		if err := checkWALValueLen("property bytes value", len(bs)); err != nil {
			return nil, err
		}
		//nolint:gosec // G115: bounded by checkWALValueLen("property bytes value") at txn.go:2494, which fail-stops any value over maxWALValueLen (MaxUint32) before this prefix is written (rmp #2742)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(bs)))
		buf = append(buf, bs...)
	case lpg.PropTemporal:
		// uint32 length, then the lpg.Temporal binary encoding (rmp #3186). The
		// length is patched in after the encoding is appended, so the value is
		// encoded once, in place.
		t, _ := v.Temporal()
		at := len(buf)
		buf = append(buf, 0, 0, 0, 0)
		var err error
		if buf, err = t.AppendBinary(buf); err != nil {
			return nil, err
		}
		//nolint:gosec // G115: an encoded temporal is at most a few hundred bytes
		binary.LittleEndian.PutUint32(buf[at:], uint32(len(buf)-at-4))
	case lpg.PropPoint:
		// uint32 length, then the lpg.Point binary encoding (rmp #2048), patched
		// in place exactly as the temporal arm does.
		p, _ := v.Point()
		at := len(buf)
		buf = append(buf, 0, 0, 0, 0)
		var err error
		if buf, err = p.AppendBinary(buf); err != nil {
			return nil, err
		}
		//nolint:gosec // G115: an encoded point is 24 or 32 bytes
		binary.LittleEndian.PutUint32(buf[at:], uint32(len(buf)-at-4))
	case lpg.PropList:
		return encodeTxnListProp(buf, v)
	}
	return buf, nil
}

// encodeTxnListProp appends the list wire encoding to buf (without the leading
// kind byte, which the caller already wrote). Format:
//
//	uint32 LE element-count
//	element-count × ( uint8 elem-kind | uint32 elem-payload-len | [elem-payload-len]byte elem-payload )
//
// The element switch below covers every scalar kind and has NO PropList arm,
// which is why [encodePropertyValue] refuses a nested list before calling this
// function. Until rmp #2783 it did not: a PropList element fell through the
// switch with payload still nil and was written as (kind 7 | length 0), which
// destroyed the inner list and left a frame no decoder could replay. Adding a
// PropList arm here would be the other fix, and it is the wrong one — it would
// change a durable format store/snapshot cannot match.
func encodeTxnListProp(buf []byte, v lpg.PropertyValue) ([]byte, error) {
	elems, _ := v.List()
	if err := checkWALValueLen("property list element count", len(elems)); err != nil {
		return nil, err
	}
	//nolint:gosec // G115: bounded by checkWALValueLen("property list element count") at txn.go:2513, which fail-stops any count over maxWALValueLen (MaxUint32) before this prefix is written (rmp #2742)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(elems)))
	for _, elem := range elems {
		// Encode the element into a temporary buffer to measure its length.
		// The element kind byte is not included — we write it separately.
		var payload []byte
		switch elem.Kind() {
		case lpg.PropString:
			s, _ := elem.String()
			payload = append(payload, s...)
		case lpg.PropInt64:
			i, _ := elem.Int64()
			payload = binary.AppendVarint(payload, i)
		case lpg.PropFloat64:
			f, _ := elem.Float64()
			payload = binary.LittleEndian.AppendUint64(payload, math.Float64bits(f))
		case lpg.PropBool:
			b, _ := elem.Bool()
			if b {
				payload = append(payload, 1)
			} else {
				payload = append(payload, 0)
			}
		case lpg.PropTime:
			t, _ := elem.Time()
			payload = binary.AppendVarint(payload, t.UnixNano())
		case lpg.PropBytes:
			bs, _ := elem.Bytes()
			payload = append(payload, bs...)
		case lpg.PropTemporal:
			t, _ := elem.Temporal()
			var err error
			if payload, err = t.AppendBinary(payload); err != nil {
				return nil, err
			}
		case lpg.PropPoint:
			p, _ := elem.Point()
			var err error
			if payload, err = p.AppendBinary(payload); err != nil {
				return nil, err
			}
		}
		if err := checkWALValueLen("property list element payload", len(payload)); err != nil {
			return nil, err
		}
		buf = append(buf, byte(elem.Kind()))
		//nolint:gosec // G115: bounded by checkWALValueLen("property list element payload") at txn.go:2546, which fail-stops any element over maxWALValueLen (MaxUint32) before this prefix is written (rmp #2742)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(payload)))
		buf = append(buf, payload...)
	}
	return buf, nil
}

// decodePropertyValue parses a [lpg.PropertyValue] from the head of buf.
// Returns the decoded value, the remaining bytes, and any error.
func decodePropertyValue(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 1 {
		return lpg.PropertyValue{}, buf, errors.New("txn: short property value (missing kind)")
	}
	kind := lpg.PropertyKind(buf[0])
	buf = buf[1:]
	switch kind {
	case lpg.PropString:
		return decodeTxnStringProp(buf)
	case lpg.PropInt64:
		return decodeTxnInt64Prop(buf)
	case lpg.PropFloat64:
		return decodeTxnFloat64Prop(buf)
	case lpg.PropBool:
		return decodeTxnBoolProp(buf)
	case lpg.PropTime:
		return decodeTxnTimeProp(buf)
	case lpg.PropBytes:
		return decodeTxnBytesProp(buf)
	case lpg.PropTemporal:
		body, rest, err := decodeTxnLengthPrefixed(buf, "temporal")
		if err != nil {
			return lpg.PropertyValue{}, rest, err
		}
		var t lpg.Temporal
		if err := t.UnmarshalBinary(body); err != nil {
			return lpg.PropertyValue{}, rest, fmt.Errorf("txn: %w", err)
		}
		return lpg.TemporalValue(t), rest, nil
	case lpg.PropPoint:
		body, rest, err := decodeTxnLengthPrefixed(buf, "point")
		if err != nil {
			return lpg.PropertyValue{}, rest, err
		}
		var p lpg.Point
		if err := p.UnmarshalBinary(body); err != nil {
			return lpg.PropertyValue{}, rest, fmt.Errorf("txn: %w", err)
		}
		return lpg.PointValue(p), rest, nil
	case lpg.PropList:
		return decodeTxnListProp(buf)
	default:
		return lpg.PropertyValue{}, buf, errors.New("txn: unknown property kind")
	}
}

// txnListElemMinBytes is the smallest number of bytes one PropList element
// can occupy on the wire: a 1-byte kind plus a 4-byte payload-length prefix
// (the payload itself may be zero bytes). It is the divisor used to bound a
// list capacity hint against the remaining input.
const txnListElemMinBytes = 5

// txnListCapHint returns a safe capacity hint for a PropList decode buffer.
// count is the untrusted element count from the wire; remaining is the number
// of bytes left to parse. Because each element consumes at least
// txnListElemMinBytes bytes, no more than remaining/txnListElemMinBytes
// elements can follow, so the hint is min(count, remaining/txnListElemMinBytes).
// This prevents a hostile count (up to ~4.3e9) from triggering a multi-gigabyte
// eager reservation while still pre-sizing accurately for legitimate lists.
// Mirrors recovery.recoveryListCapHint and snapshot.listCapHint.
func txnListCapHint(count uint32, remaining int) int {
	maxElems := remaining / txnListElemMinBytes
	if int64(count) < int64(maxElems) {
		return int(count)
	}
	return maxElems
}

// decodeTxnListProp parses a PropList value from buf.
// Format (following the kind byte already consumed by the caller):
//
//	uint32 LE element-count
//	element-count × ( uint8 elem-kind | uint32 elem-payload-len | [elem-payload-len]byte elem-payload )
func decodeTxnListProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 4 {
		return lpg.PropertyValue{}, buf, errors.New("txn: PropList: short element count")
	}
	count := binary.LittleEndian.Uint32(buf)
	buf = buf[4:]
	// count is an untrusted uint32 (up to ~4.3e9). Each element needs at
	// least txnListElemMinBytes on the wire, so at most len(buf)/txnListElemMinBytes
	// elements can actually follow; clamp the capacity hint to that ceiling so a
	// hostile count cannot drive a multi-GB eager reservation
	// (lpg.PropertyValue is 24 B, so an unclamped count would reserve ~103 GiB).
	// The loop below still validates and bounds every element, so a
	// smaller-than-count capacity only costs a few re-grows for a genuinely large
	// legitimate list. Mirrors recovery.recoveryListCapHint and
	// snapshot.listCapHint so all three PropList decoders share one bound.
	elems := make([]lpg.PropertyValue, 0, txnListCapHint(count, len(buf)))
	for i := uint32(0); i < count; i++ {
		if len(buf) < 5 { // kind(1) + payloadLen(4)
			return lpg.PropertyValue{}, buf,
				fmt.Errorf("txn: PropList: truncated element header at index %d", i)
		}
		elemKind := lpg.PropertyKind(buf[0])
		payloadLen := binary.LittleEndian.Uint32(buf[1:5])
		buf = buf[5:]
		if uint64(len(buf)) < uint64(payloadLen) {
			return lpg.PropertyValue{}, buf,
				fmt.Errorf("txn: PropList: truncated element body at index %d", i)
		}
		payload := buf[:payloadLen]
		buf = buf[payloadLen:]
		elem, err := decodeTxnListElement(elemKind, payload)
		if err != nil {
			return lpg.PropertyValue{}, buf,
				fmt.Errorf("txn: PropList: element %d: %w", i, err)
		}
		elems = append(elems, elem)
	}
	return lpg.ListValue(elems), buf, nil
}

// decodeTxnListElement decodes a single list element from a raw payload.
// The element payload does not include its kind byte (already consumed by
// [decodeTxnListProp]).
func decodeTxnListElement(kind lpg.PropertyKind, payload []byte) (lpg.PropertyValue, error) {
	switch kind {
	case lpg.PropString:
		return lpg.StringValue(string(payload)), nil
	case lpg.PropInt64:
		i, n := binary.Varint(payload)
		if n <= 0 {
			return lpg.PropertyValue{}, errors.New("txn: PropList element: varint decode failed")
		}
		return lpg.Int64Value(i), nil
	case lpg.PropFloat64:
		if len(payload) < 8 {
			return lpg.PropertyValue{}, errors.New("txn: PropList element: short float64")
		}
		return lpg.Float64Value(math.Float64frombits(binary.LittleEndian.Uint64(payload))), nil
	case lpg.PropBool:
		if len(payload) < 1 {
			return lpg.PropertyValue{}, errors.New("txn: PropList element: short bool")
		}
		return lpg.BoolValue(payload[0] != 0), nil
	case lpg.PropTime:
		ns, n := binary.Varint(payload)
		if n <= 0 {
			return lpg.PropertyValue{}, errors.New("txn: PropList element: time varint decode failed")
		}
		return lpg.TimeValue(time.Unix(0, ns).UTC()), nil
	case lpg.PropBytes:
		cp := make([]byte, len(payload))
		copy(cp, payload)
		return lpg.BytesValue(cp), nil
	case lpg.PropTemporal:
		var t lpg.Temporal
		if err := t.UnmarshalBinary(payload); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("txn: PropList element: %w", err)
		}
		return lpg.TemporalValue(t), nil
	case lpg.PropPoint:
		var p lpg.Point
		if err := p.UnmarshalBinary(payload); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("txn: PropList element: %w", err)
		}
		return lpg.PointValue(p), nil
	default:
		return lpg.PropertyValue{}, fmt.Errorf("txn: PropList element: unknown kind %d", kind)
	}
}

// decodeTxnLengthPrefixed reads a uint32 length followed by length
// bytes; returns the body and the remainder. Shared by the String
// and Bytes decoders. errTag is mixed into the diagnostic
// ("string" or "bytes") so the typed error carries its breadcrumb.
func decodeTxnLengthPrefixed(buf []byte, errTag string) (body, rest []byte, err error) {
	if len(buf) < 4 {
		return nil, buf, fmt.Errorf("txn: short %s property (missing length)", errTag)
	}
	n := binary.LittleEndian.Uint32(buf)
	buf = buf[4:]
	if uint64(len(buf)) < uint64(n) {
		return nil, buf, fmt.Errorf("txn: short %s property body", errTag)
	}
	return buf[:n], buf[n:], nil
}

func decodeTxnStringProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	body, rest, err := decodeTxnLengthPrefixed(buf, "string")
	if err != nil {
		return lpg.PropertyValue{}, rest, err
	}
	return lpg.StringValue(string(body)), rest, nil
}

func decodeTxnBytesProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	body, rest, err := decodeTxnLengthPrefixed(buf, "bytes")
	if err != nil {
		return lpg.PropertyValue{}, rest, err
	}
	bs := make([]byte, len(body))
	copy(bs, body)
	return lpg.BytesValue(bs), rest, nil
}

func decodeTxnInt64Prop(buf []byte) (lpg.PropertyValue, []byte, error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return lpg.PropertyValue{}, buf, errors.New("txn: short int64 property")
	}
	return lpg.Int64Value(x), buf[n:], nil
}

func decodeTxnFloat64Prop(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 8 {
		return lpg.PropertyValue{}, buf, errors.New("txn: short float64 property")
	}
	bits := binary.LittleEndian.Uint64(buf[:8])
	return lpg.Float64Value(math.Float64frombits(bits)), buf[8:], nil
}

func decodeTxnBoolProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 1 {
		return lpg.PropertyValue{}, buf, errors.New("txn: short bool property")
	}
	return lpg.BoolValue(buf[0] != 0), buf[1:], nil
}

func decodeTxnTimeProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	nanos, n := binary.Varint(buf)
	if n <= 0 {
		return lpg.PropertyValue{}, buf, errors.New("txn: short time property")
	}
	return lpg.TimeValue(time.Unix(0, nanos).UTC()), buf[n:], nil
}

// fusesTypedEdge reports whether add and label are an [OpAddEdgeH] and the
// [OpSetEdgeLabelByHandle] of the same relationship (same endpoints and handle),
// which [Tx.Commit] applies as one typed append (rmp #3305).
func fusesTypedEdge[N comparable, W any](add, label *Op[N, W]) bool {
	return add.Kind == OpAddEdgeH && label.Kind == OpSetEdgeLabelByHandle &&
		add.Handle != 0 && add.Handle == label.Handle && add.Src == label.Src && add.Dst == label.Dst
}

// applyOp dispatches one buffered Op against the in-memory LPG, inside the
// transaction [Tx.Commit] applies BEFORE its WAL record is written. It returns
// any error surfaced by the graph — a serialization conflict, an installed
// validator's refusal, [adjlist.ErrShardFull] under a
// [adjlist.Config.MaxShardCapacity] cap — and any such error refuses the
// commit with nothing durable. The schema-DDL ops change no versioned state and
// are applied by [applySchemaCountOp] once the transaction is durable.
func applyOp[N comparable, W any](wv lpg.WriteView[N, W], op Op[N, W]) error {
	switch op.Kind {
	case OpAddEdge:
		// rmp #1871: bump the cache-invalidation generation counter on
		// success. Unconditional (no "already existed" signal available from
		// plain AddEdge) rather than gated: an extra bump past a genuine
		// topology change is unobservable (any later reader sees the same
		// final counter value regardless), so unconditional is the safe
		// default here, never a source of a false cache hit.
		var zero W
		if err := wv.AddEdge(op.Src, op.Dst, zero); err != nil {
			return err
		}
		wv.Graph().BumpTopoGeneration()
	case OpAddEdgeWeighted:
		if err := wv.AddEdge(op.Src, op.Dst, op.Weight); err != nil {
			return err
		}
		wv.Graph().BumpTopoGeneration()
	case OpAddEdgeH:
		// Handle-bearing add: idempotent against a slot already carrying
		// this handle (the snapshot loaded it, or an earlier frame applied
		// it), so snapshot + full-WAL recovery does not double the edge.
		// Only bump on a genuine insert (rmp #1871): a Cypher-driven write
		// already applied this edge eagerly and bumped the generation once,
		// through the engine's own adapter, before ever reaching this
		// replay-time call — inserted is false here for that case, so this
		// does not double-bump (harmless either way, but pointless).
		inserted, err := wv.AddEdgeHIfAbsent(op.Src, op.Dst, op.Weight, op.Handle)
		if err != nil {
			return err
		}
		if inserted {
			wv.Graph().BumpTopoGeneration()
		}
	case OpSetEdgeLabelByHandle:
		if err := wv.SetEdgeLabelByHandle(op.Src, op.Dst, op.Handle, op.Label); err != nil {
			return err
		}
	case OpSetEdgePropertyByHandle:
		return wv.SetEdgePropertyByHandle(op.Src, op.Dst, op.Handle, op.Key, op.Value)
	case OpDelEdgePropertyByHandle:
		if err := wv.DelEdgePropertyByHandle(op.Src, op.Dst, op.Handle, op.Key); err != nil {
			return err
		}
	case OpRemoveEdgeInstanceByHandle:
		if err := wv.RemoveEdgeInstanceByHandle(op.Src, op.Dst, op.Handle); err != nil {
			return err
		}
		wv.Graph().BumpTopoGeneration() // rmp #1871; unconditional, see OpAddEdge above
	case OpRemoveEdgeByHandle:
		// Instance-precise removal: retire the exact parallel slot carrying the
		// handle plus its per-handle metadata (rmp #2018). Unconditional
		// generation bump mirrors OpRemoveEdge.
		wv.RemoveEdgeByHandle(op.Src, op.Dst, op.Handle)
		wv.Graph().BumpTopoGeneration()
	case OpSetNodeLabel:
		return wv.SetNodeLabel(op.Src, op.Label)
	case OpSetEdgeLabel:
		if err := wv.SetEdgeLabel(op.Src, op.Dst, op.Label); err != nil {
			return err
		}
	case OpAddNode:
		return wv.AddNode(op.Src)
	case OpRemoveNode:
		// Logical removal: the mapper entry is permanent, so removal is a
		// tombstone. Strip all labels and properties so the node is
		// unreachable via label/property queries, then tombstone it so it
		// is excluded from live scans and counts. Tombstoning here keeps
		// the in-memory state applied by a committed Tx identical to the
		// state reconstructed by WAL replay (recovery.applyOpCodec does the
		// same), so live and recovered graphs agree. A later OpAddNode for
		// the same key revives it (g.AddNode clears the tombstone).
		// Enumerated through the TRANSACTION'S OWN view (rmp #2320), not through
		// the present: this apply overlaps other writers' applies, so the present
		// carries their uncommitted labels and properties. Stripping those would
		// tear another transaction apart, and missing this transaction's own
		// earlier ops would leave the tombstoned node still label-reachable.
		//
		// The strip runs AGAIN after the removal (ACID audit round 6). The first
		// pass reads before this transaction holds any claim on the node, so a
		// label or property another transaction commits between that read and
		// the removal's claim is neither stripped nor refused, while replay,
		// which strips what the log holds at this op's position, strips it:
		// memory kept a label recovery did not. From the claim on, no other
		// transaction can commit a label or property on the node, so the second
		// pass sees every one committed before it.
		//
		// The second pass reads a FRESH latest-committed view, never rv (rmp
		// #3030). rv's snapshot pins the verdict of every version it first read
		// in flight, for repeatable reads: a peer write the first pass saw
		// uncommitted stays invisible to rv after the peer commits. The claim's
		// cross-check reads the head's stamp, sees that commit, and passes, so a
		// second pass through rv skipped a value replay strips. A view built
		// after the claim classifies the peer anew. Everything it sees committed
		// precedes this transaction in the log: a peer publishes only after its
		// sequence is minted, and this transaction mints its own after this apply.
		rv := wv.Read()
		strip := func() error {
			for _, lbl := range rv.NodeLabels(op.Src) {
				if err := wv.RemoveNodeLabel(op.Src, lbl); err != nil {
					return err
				}
			}
			for k := range rv.NodeProperties(op.Src) {
				if err := wv.DelNodeProperty(op.Src, k); err != nil {
					return err
				}
			}
			return nil
		}
		if err := strip(); err != nil {
			return err
		}
		if ok, err := wv.RemoveNode(op.Src); !ok {
			return err
		}
		rv = wv.Graph().LatestViewOf(wv.Tx(), true)
		if err := strip(); err != nil {
			return err
		}
	case OpRemoveNodeLabel:
		if err := wv.RemoveNodeLabel(op.Src, op.Label); err != nil {
			return err
		}
	case OpSetNodeProperty:
		return wv.SetNodeProperty(op.Src, op.Key, op.Value)
	case OpDelNodeProperty:
		if err := wv.DelNodeProperty(op.Src, op.Key); err != nil {
			return err
		}
	case OpRemoveEdge:
		// Use the LPG edge removal so a fully-disconnected pair also sheds
		// its per-pair edge labels/properties (matching recovery replay),
		// preventing a later re-add from resurrecting them.
		wv.RemoveEdge(op.Src, op.Dst)
		wv.Graph().BumpTopoGeneration() // rmp #1871; unconditional, see OpAddEdge above
	case OpSetEdgeProperty:
		return wv.SetEdgeProperty(op.Src, op.Dst, op.Key, op.Value)
	case OpDelEdgeProperty:
		if err := wv.DelEdgeProperty(op.Src, op.Dst, op.Key); err != nil {
			return err
		}
	}
	return nil
}

// isZero reports whether w equals the zero value of W. W is not
// constrained to be comparable (the type parameter is `any`), so the
// canonical equality test goes through reflect. The check is on the
// transaction-buffer path (one call per Tx.AddEdge) and not in the
// inner Commit loop, so the reflect cost is bounded and easily
// dominated by the WAL fsync that follows.
func isZero[W any](w W) bool {
	var zero W
	return reflect.DeepEqual(w, zero)
}
