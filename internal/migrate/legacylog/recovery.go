// Package legacylog reads the write-ahead log of the previous engine (frame
// versions 2-4, op markers V2-V4) for the offline migration
// (internal/migrate): [OpenTail] positions a log against its snapshot and
// [ScanTail] decodes each committed transaction of the tail into typed
// txn.Op values. It applies nothing and writes nothing: the previous
// engine's replay was retired with that engine (D641, D642).
//
// # Concurrency
//
// A [TailSource] is used by one goroutine; the functions hold no shared state.
package legacylog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Result reports what Open found. It is populated once by the deleted recovery.Open /
// the deleted recovery.OpenCtx and then treated as read-only, so it is safe for concurrent
// reads without external locking; its embedded [Result.Graph] follows the
// separate [lpg.Graph] concurrency contract.
type Result[N comparable, W any] struct {
	// TailErr reports why WAL replay stopped before the end of the file,
	// or nil when every frame was consumed at a clean EOF. Two outcomes
	// are possible:
	//
	//   - A benign torn tail ([wal.ErrTornFrame]) — the normal
	//     crash-after-the-last-fsync case, or a CRC-valid but unparseable
	//     trailing frame from an interrupted write. The committed prefix is
	//     fully recovered and the deleted recovery.Open/the deleted recovery.OpenCtx return a nil function error;
	//     [Result.IsClean] reports true.
	//   - Genuine corruption inside an already-durable frame
	//     ([wal.ErrCRCMismatch], [wal.ErrBadMagic],
	//     [wal.ErrUnsupportedVersion], [wal.ErrFrameTooLarge],
	//     [wal.ErrTornFrameMasksData], or [ErrUnsupportedRecordVersion]), and
	//     the over-cap in-flight transaction [ErrTransactionTooLarge]. The
	//     committed prefix up to the bad frame is still placed in Graph for
	//     diagnostics, but the same error is
	//     returned as the function error and [Result.IsClean] reports false, so
	//     a caller cannot accidentally append to a corrupt WAL.
	//     [wal.ErrTornFrameMasksData] is the case where a corrupt length field
	//     over-declared past EOF and swallowed the durable frames that followed
	//     it: it looks like a torn tail but is treated as corruption so those
	//     frames are never silently dropped.
	//
	// [ErrCommittedTxnCorruptOp] is the one outcome that falls between them: an
	// undecodable op inside an ALREADY-COMMITTED transaction. It is reported
	// not-clean ([Result.IsClean] false) and counted and logged at the detection
	// site, but the deleted recovery.Open/the deleted recovery.OpenCtx still return a nil error and the committed
	// prefix is usable — the discarded suffix is irrecoverable, so refusing the
	// open would buy no repair. See [tailErrIsCorruption] for the recorded
	// reasoning, and branch on [Result.IsClean] rather than on the error alone.
	TailErr error
	Graph   *lpg.Graph[N, W]
	// Constraints reports the durable schema constraints recovered for the
	// graph: the set declared in the snapshot's constraints.bin component
	// (the checkpoint-survival path) reconciled with the CREATE/DROP
	// CONSTRAINT ops replayed from the WAL tail (the post-snapshot path), so
	// the result is the constraint set as of the last durable commit. The
	// engine re-registers these on open and re-seeds each UNIQUE value-set by
	// scanning [Result.Graph]; constraint definitions are engine schema, not
	// graph topology, so they are surfaced here rather than applied to Graph.
	// The slice is deterministically ordered (kind, label, property, name).
	Constraints []ConstraintRecord
	// Indexes reports the durable index definitions recovered for the graph:
	// the set declared in the snapshot's indexdefs.bin component (the
	// checkpoint-survival path) reconciled with the [txn.OpCreateIndex] /
	// [txn.OpDropIndex] ops replayed from the WAL tail (last writer wins by
	// name), so the result is the index set as of the last durable commit.
	// The engine re-registers and re-backfills these on open so a
	// user-created index survives a crash
	// and a restart (Durability). Index definitions are engine schema, not
	// graph topology, so they are surfaced here rather than applied to Graph.
	// The slice is deterministically ordered (by name).
	Indexes []IndexRecord
	// SnapshotSchemaVersion is the on-disk manifest version of the
	// snapshot that was loaded: [snapshot.ManifestVersion] for every
	// directory this build writes, or 1 to 4 for a directory an older
	// build wrote. The version does not say which components the
	// snapshot carries. The field is 0 when no snapshot was found
	// (SnapshotHit == false).
	SnapshotSchemaVersion int
	// SnapshotLabels reports how many label records the snapshot
	// contributed back into the graph after WAL replay. v1
	// snapshots (CSR-only) leave this at 0; v2 snapshots that
	// include labels.bin populate it.
	SnapshotLabels int
	// SnapshotProperties reports how many typed property records the
	// snapshot contributed back into the graph after WAL replay. v1
	// snapshots and v2 snapshots without a properties.bin leave it
	// at 0; v2 snapshots that include properties.bin populate it.
	SnapshotProperties int
	// SnapshotIndexes reports how many of the snapshot's indexes/<name>.bin
	// payloads recovery CERTIFIED HYDRATABLE — the number of
	// [Result.SnapshotIndexPayloads] entries whose Err is nil.
	//
	// It is a count of payloads recovery is willing to hand out, NOT of indexes
	// it loaded: recovery loads none, because WAL replay cannot maintain a
	// registered index (see index_payloads.go for why). The engine decides per
	// index whether to hydrate from the payload or rebuild from the recovered
	// graph, and reports which it did through
	// `store.recovery.indexes.hydrated` / `store.recovery.indexes.rebuilt`.
	//
	// It was previously documented as "how many secondary indexes were
	// re-hydrated", which no execution could produce: the loader it counted was
	// reached only when the recovered graph already had an index.Manager
	// attached, and recovery constructs the graph itself and never attaches one,
	// so the value was provably always 0. rmp #2490 removed the dead loader and
	// redefined the field to something a caller can act on.
	SnapshotIndexes int
	// SnapshotIndexPayloads holds one entry per indexes/<name>.bin the
	// snapshot's manifest declared, carrying either the verified bytes or the
	// reason they must not be used. It is exported for reporting and assertion;
	// the supported lookup is [Result.IndexPayloadFor], which cannot be used
	// without observing the reason. Deterministically ordered, following the
	// manifest's own index order.
	SnapshotIndexPayloads []IndexPayload
	// WALTouchedNodeLabels is the sorted, de-duplicated set of node labels the
	// replayed WAL added or removed, and WALTouchedNodePropertyKeys the same for
	// node property keys written or deleted. Together they are the facts behind
	// [Result.WALSuffixTouchesNodeIndex], the per-index staleness test a caller
	// applies before hydrating an index payload. Both are nil when the WAL
	// touched no such facet — including when there was no WAL at all — which is
	// exactly the state in which a freshly checkpointed directory's payloads are
	// all usable.
	WALTouchedNodeLabels       []string
	WALTouchedNodePropertyKeys []string
	// SnapshotTombstones reports how many node tombstones were restored
	// from the snapshot's tombstones.bin component before WAL replay. It is
	// 0 for snapshots without the component (older snapshots, or any graph
	// that never removed a node) and for the non-self-sufficient (v2) path,
	// where tombstones are reconstructed by replaying OpRemoveNode instead.
	SnapshotTombstones int
	WALOps             int
	// MaxTxnSeq is the highest per-transaction sequence number observed in any
	// v3 frame replayed from the WAL, or 0 when the WAL held no v3 frame.
	//
	// It exists so a store reopened on this directory can RESUME its sequence
	// instead of restarting at 0 (rmp #2302, audit finding E5). txnSeq was
	// decoded here and never written back, so a reopened store minted 1 again
	// and the same sequence value could appear twice in one WAL — which
	// recovery's TxnSeq-suffix atomicity filter tolerated only because frame
	// contiguity plus equality happened to disambiguate it.
	//
	// It is DERIVED, not persisted, which is the same decision rmp #2309 takes
	// for the MVCC clock: the WAL already carries the sequence in every frame, so
	// a separate durable counter would be a second source of truth that can
	// disagree with the log after a torn tail.
	//
	// Do not wire it by hand. the deleted Result.NewStore applies it for you; reporting it
	// and trusting every embedder to feed it back to [txn.Options.ResumeTxnSeq]
	// is what rmp #2522 found had failed at every call site in the module. The
	// field stays exported because a scenario may want to ADJUDICATE the floor
	// against the durable record (the simulation harness does), not because a
	// reopen path should be reading it to configure itself.
	MaxTxnSeq uint64
	// MaxCommitTS is the highest MVCC commit timestamp any replayed [txn.OpCommit]
	// marker carried, or 0 when none carried one — a WAL written before rmp #2309,
	// or one written by a store with no MVCC clock.
	//
	// It is what restores the MVCC clock: the caller raises the clock to
	// MaxCommitTS+1, so the next instant minted exceeds every instant that was ever
	// made visible. Same DERIVE-don't-persist decision as [Result.MaxTxnSeq] above,
	// and the same one the prior art reached: InnoDB keeps TRX_SYS_TRX_ID_STORE only
	// for upgrades and folds a max over the rollback segments instead, Memgraph
	// derives max(delta_ts)+1 from the WAL, and PostgreSQL persists nextXid but
	// STILL ratchets it per record during replay.
	//
	// # It counts a timestamp that was durable but never visible, on purpose
	//
	// A crash between the fsync and the visibility publish leaves a durable
	// OpCommit carrying an instant no reader ever saw. That transaction IS
	// committed — the fsync returned — so recovery must treat its instant as spent
	// and the floor must sit ABOVE it. That is why the caller adds one rather than
	// resuming AT the maximum, and it is the same reasoning that makes MaxTxnSeq
	// count frames this replay goes on to discard.
	MaxCommitTS uint64
	// MaxTxnOps is the per-transaction replay bound this recovery actually ran
	// under, expressed in the caller-facing option convention so it can be
	// handed straight back to the deleted Result.NewStoreCapped: a positive op count, or
	// [txn.MaxTxnOpsUnlimited] when the bound was disabled. It is never 0 on a
	// Result returned by the deleted recovery.Open / the deleted recovery.OpenCtx / the deleted recovery.OpenFS / the deleted OpenCtxFS; 0 means
	// "no information" and is what a hand-built Result carries.
	//
	// It exists to make the producer-above-replay mismatch INEXPRESSIBLE on the
	// reopen path, which is the same placement argument rmp #2522 settled for
	// [Result.MaxTxnSeq]. The two caps are independently configurable, and when
	// the producer bound is the looser one the consequence is out of all
	// proportion to the mistake: the oversized transaction is acknowledged
	// DURABLE by [txn.Tx.Commit], and the next reopen then refuses the WHOLE
	// directory with [ErrTransactionTooLarge] — stranding every transaction
	// committed before it behind a fail-stop and discarding every one committed
	// after it. Carrying the replay bound through the handoff lets
	// the deleted Result.NewStoreCapped clamp the producer down to it, converting an
	// unopenable store into an ordinary [txn.ErrTransactionTooLarge] refusal at
	// commit time.
	//
	// Callers that construct the two sides independently — building a
	// [txn.Store] with the deleted txn.NewStoreWithOptionsCapped rather than through this
	// handoff — are outside the clamp and own the invariant themselves.
	MaxTxnOps int
	// WALEnd is the end of the valid log: for a segmented log the logical
	// position just past the last valid frame (E), for a legacy single-file
	// log the byte offset of the last durable frame boundary. It is 0 when the
	// directory has no WAL. WALTailSegment and WALTailSegmentOffset name the
	// segment holding that end and the file offset just past its last valid
	// frame (both 0 for a legacy log or a log with no retained frame), and
	// WALLastFramePos is the position of the last valid frame (-1 when none,
	// or for a legacy log). [wal.Open] discards a benign torn tail itself, so
	// a reopen needs none of these; they are diagnostics.
	WALEnd               int64
	WALTailSegment       uint64
	WALTailSegmentOffset int64
	WALLastFramePos      int64
	SnapshotHit          bool
	// SnapshotSelfSufficient reports that the loaded snapshot could reconstruct
	// the graph on its own: it carried a mapper.bin, so every node id was
	// RESTORED from the image rather than re-derived by WAL-replay interning, and
	// the snapshot's labels, properties, tombstones and edge handles were applied
	// BEFORE the WAL replay rather than after it.
	//
	// It is the first precondition for using an index payload. On the
	// mapper-less path the raw uint64 NodeIDs inside a payload name nothing:
	// ids are minted by interning during replay, [graph.Mapper] has no
	// un-intern, and one discarded transaction shifts every later id. It is
	// surfaced rather than inferred because a caller cannot derive it:
	// SnapshotSchemaVersion does not say whether a mapper was written, and
	// a written mapper is not proof that this open restored one.
	//
	// False for a directory with no snapshot at all.
	SnapshotSelfSufficient bool
}

// IsClean reports whether recovery completed without encountering genuine
// on-disk corruption. It is true when [Result.TailErr] is nil or a benign
// torn tail ([wal.ErrTornFrame]) — the states from which it is safe to
// reopen the WAL for append — and false when TailErr is a
// genuine-corruption sentinel ([wal.ErrCRCMismatch], [wal.ErrBadMagic],
// [wal.ErrUnsupportedVersion], [wal.ErrFrameTooLarge],
// [wal.ErrTornFrameMasksData], [ErrUnsupportedRecordVersion],
// [ErrTransactionTooLarge], [ErrCommittedTxnCorruptOp], or a WAL v2 container
// or snapshot-reaches-WAL sentinel such as [wal.ErrFramePosition] or
// [ErrSnapshotTooOld]).
//
// # IsClean is the STRONGER signal; the function error is not equivalent
//
// IsClean is false for every case in which the deleted recovery.Open / the deleted recovery.OpenCtx return a non-nil
// error, and for one case in which they return NIL: an undecodable op inside an
// already-committed transaction ([ErrCommittedTxnCorruptOp]). That directory
// opens — the committed prefix is intact and the discarded suffix is
// irrecoverable, so refusing the open would buy no repair — but it did NOT
// replay cleanly, and the WAL must not be appended to. The trade-off is a
// recorded decision, argued in full on [tailErrIsCorruption]; before rmp #2794
// that case reported IsClean true, which is what let a whole WAL suffix of
// acknowledged transactions disappear in silence.
//
// So a recover-then-append caller must branch on IsClean, NOT on the returned
// error alone. Appending to a WAL that did not replay cleanly would permanently
// embed the damage and silently drop every committed op that followed the bad
// frame.
func (r Result[N, W]) IsClean() bool {
	return !tailErrIsCorruption(r.TailErr)
}

// tailErrIsCorruption classifies a [Result.TailErr] value as genuine
// on-disk corruption (true) versus a benign / absent stop condition
// (false). It mirrors [wal.Reader.Replay], which surfaces every WAL-reader
// error except [wal.ErrTornFrame] as a hard error, and additionally treats
// recovery's own [ErrUnsupportedRecordVersion], [ErrTransactionTooLarge],
// [ErrMissingSnapshot] and [ErrCommittedTxnCorruptOp] as corruption.
//
// A nil error, a torn tail, and the CRC-valid-but-unparseable trailing-frame
// markers raised by the codec apply path (a truncated v2 body, a missing
// trailing label/key length) are all benign: each represents an interrupted
// final write whose committed prefix is intact, identical to the durability
// contract documented on [store/txn.Tx.Commit].
//
// # ErrCommittedTxnCorruptOp is a DELIBERATE, RECORDED departure from the letter of fail-stop
//
// Every other member of the true set above is also fail-stop: [openCodec]
// returns it as the function error, so the store does not open. This one does
// not — see [tailErrIsOpenFatal], which is the predicate the open path uses.
//
// The departure was decided deliberately, on rmp #2794, and is recorded here so
// it is not re-litigated as an oversight. CLAUDE.md's "fail-stop, never
// fail-silent" mandate, read to the letter, says refuse the open. But the ops in
// the discarded suffix are IRRECOVERABLE: rmp #2783 measured that the bytes are
// gone, so there is nothing left to repair after failing. Refusing the open
// would therefore convert an affected store from "opens, and reports that it
// lost a suffix" into "does not open, ever, with no repair path" — trading
// silent data loss for total loss of service and buying nothing back.
//
// What the mandate actually forbids is the SILENCE, and that is what rmp #2794
// removed: the state is classified not-clean here, a counter is incremented, and
// a structured warning naming the frame and the transaction is logged at the
// detection site in [replayWALInto]. The loss is now countable, logged, and
// visible to every caller that checks [Result.IsClean] — which is every shipped
// example and both simulator reopen paths.
//
// If this trade-off is ever revisited, revisit it as a decision: move the
// sentinel into [tailErrIsOpenFatal] and accept that affected directories stop
// opening.
func tailErrIsCorruption(err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, wal.ErrTornFrameMasksData):
		// A corrupt length field over-declared past EOF and swallowed durable
		// frames that follow it. This masquerades as a torn tail but is genuine
		// mid-stream corruption: the swallowed frames would be silently lost.
		// Checked BEFORE the benign ErrTornFrame case. (The sentinel is
		// distinct and does not wrap ErrTornFrame, so the ordering is
		// belt-and-braces, not load-bearing.)
		return true
	case errors.Is(err, wal.ErrTornFrame):
		return false
	case errors.Is(err, wal.ErrCRCMismatch),
		errors.Is(err, wal.ErrBadMagic),
		errors.Is(err, wal.ErrUnsupportedVersion),
		errors.Is(err, wal.ErrFrameTooLarge),
		errors.Is(err, ErrUnsupportedRecordVersion),
		errors.Is(err, ErrTransactionTooLarge),
		errors.Is(err, ErrMissingSnapshot),
		errors.Is(err, ErrUnboundNodeKey),
		errors.Is(err, ErrCommitAnnexCorrupt),
		errors.Is(err, graph.ErrNodeIDMismatch),
		errors.Is(err, ErrIDBeyondReservation),
		errors.Is(err, ErrIDRecordCorrupt),
		errors.Is(err, ErrCommittedTxnCorruptOp),
		isWALV2Corruption(err):
		// ErrCommittedTxnCorruptOp is not-clean but not fail-stop; see the
		// recorded-departure section above and [tailErrIsOpenFatal]. The WAL v2
		// container and snapshot-reaches-WAL sentinels are fail-stop.
		return true
	default:
		// CRC-valid-but-unparseable trailing frame (truncated v2 body,
		// missing label/key length, short payload): benign, same as a torn
		// tail — the committed prefix is intact.
		return false
	}
}

// Options carries the codecs used by the deleted recovery.Open and the deleted recovery.OpenCtx plus the
// per-transaction op cap. Codec (endpoint identifiers) is required and must
// not be nil; WeightCodec (edge weights for [txn.OpAddEdgeWeighted] and
// weighted [txn.OpAddEdgeH] records) mirrors the producer store — nil for a
// codec-only store (the deleted txn.NewStoreWithCodec), non-nil for a weight-codec
// store (the deleted txn.NewStoreWithOptions); MaxTxnOps is optional and defaults to a
// finite bound.
//
// Keeping the recovery-argument type local to the recovery package spares
// callers the awkward cross-package import of `txn.Options` purely to feed
// the open path. Codec and WeightCodec mirror [txn.Options] field-for-field,
// so a caller holding a [txn.Options] can build a recovery [Options] from it
// with [OptionsFromTxn] (or the equivalent literal); MaxTxnOps is
// recovery-specific and has no [txn.Options] counterpart (the producer cap is
// set on the [txn.Store] at construction, not via [txn.Options]).
//
// Options is a plain configuration value: populate it once and pass it to
// the deleted recovery.Open / the deleted recovery.OpenCtx. It is safe for concurrent read use once constructed;
// do not mutate it while a recovery call that received it is in flight.
type Options[N comparable, W any] struct {
	// Codec serialises endpoint identifiers. Must not be nil.
	Codec txn.Codec[N]
	// WeightCodec serialises edge weights. It must mirror the producer
	// store's configuration: nil for a codec-only store
	// (the deleted txn.NewStoreWithCodec, whose frames carry no weight bytes and
	// replay with the zero value of W), non-nil for a weight-codec store
	// (the deleted txn.NewStoreWithOptions).
	WeightCodec txn.WeightCodec[W]
	// MaxTxnOps bounds the number of ops recovery buffers for a single v3
	// transaction before its [txn.OpCommit] marker. A transaction whose
	// buffered op count exceeds the resolved cap fails recovery with
	// [ErrTransactionTooLarge] rather than allocating proportionally to an
	// unbounded marker-less run (a legitimately huge transaction OR a
	// crafted/corrupt WAL tail).
	//
	// The value follows the standard convention: 0 (the zero value every
	// existing caller carries) selects [txn.DefaultMaxTxnOps], the same
	// default the producer uses, so producer and recovery agree; a negative
	// value ([txn.MaxTxnOpsUnlimited]) disables the cap; any other positive
	// value is the cap verbatim.
	//
	// # It must be >= the producer cap, and the cost of getting that wrong is
	// an unopenable store
	//
	// This bound and the producer bound
	// (the deleted txn.NewStoreWithOptionsCapped / the deleted txn.NewStoreWithCodecCapped) are
	// independently configurable. By default both resolve to
	// [txn.DefaultMaxTxnOps], so out of the box there is no exposure. Set this
	// one BELOW the producer's, however, and the consequence is out of all
	// proportion to the mistake: the producer does not refuse the oversized
	// transaction, it acknowledges it DURABLE, and the next reopen then fails
	// with [ErrTransactionTooLarge] for the WHOLE directory — every transaction
	// committed before the oversized one is stranded behind that fail-stop, and
	// every one committed after it is discarded unreplayed. Lowering this bound
	// for a security-hardened deployment, or raising the producer's for a bulk
	// load, converts a rejected write into a database that will not open.
	//
	// On the reopen path the library enforces this rather than trusting the
	// caller: [Result.MaxTxnOps] reports the bound the replay ran under and
	// the deleted Result.NewStoreCapped clamps the producer down to it. Callers that build
	// the producer store independently of that handoff own the invariant
	// themselves.
	MaxTxnOps int
}

// OptionsFromTxn builds a recovery [Options] from a [txn.Options], copying the
// two codecs and leaving [Options.MaxTxnOps] at its zero value (which resolves
// to [txn.DefaultMaxTxnOps], the producer's default, so producer and recovery
// agree). It replaces the direct `Options(opts)` struct conversion that worked
// while the two types were field-for-field identical; that conversion no
// longer compiles now that recovery [Options] carries the recovery-specific
// MaxTxnOps field. Callers that need a non-default recovery cap set MaxTxnOps
// on the returned value.
func OptionsFromTxn[N comparable, W any](opts txn.Options[N, W]) Options[N, W] {
	return Options[N, W]{Codec: opts.Codec, WeightCodec: opts.WeightCodec}
}

// Op is the decoded form of a transaction-encoded WAL payload,
// mirroring the encoder in [store/txn].
//
// Only the typed, tagged record shapes are decodable; the legacy v1
// (untagged, fmt.Sprintf-based) frame written by the removed v1 store
// constructor is no longer produced and is rejected at [Decode] (see
// [ErrUnsupportedRecordVersion]).
//
//   - For a v2 (typed, tagged) frame, [Op.Version] is [txn.OpRecordV2] and
//     [Op.Body] carries the opaque codec-encoded endpoints (src then
//     dst, back-to-back, self-delimiting per the installed [txn.Codec]).
//     The caller walks them out of [Op.Body] via the codec.
//   - For a v3 (typed, tagged, transaction-grouped) frame, [Op.Version]
//     is [txn.OpRecordV3], [Op.TxnSeq] carries the per-transaction
//     sequence, and [Op.Body] is byte-identical to the v2 body for the
//     same kind.
//
// [Op.Kind] and [Op.Label] are populated for both decodable versions.
type Op struct {
	Label string
	Body  []byte
	// TxnSeq is the transaction sequence carried by a v3
	// ([txn.OpRecordV3]) frame, grouping the frames of one atomically-
	// committed transaction. It is 0 for v2 frames.
	TxnSeq  uint64
	Kind    txn.OpKind
	Version uint8
	// LegacyTags reports that the op came from a WAL frame older than
	// [walTemporalKindVersion], whose property strings may be tagged temporals
	// (rmp #3186). [Decode] leaves it false; the replay sets it from the frame.
	LegacyTags bool
}

// CommitTS returns the MVCC commit timestamp carried by a [txn.OpCommit] marker,
// and reports whether one was present.
//
// # Why "present" is a separate answer from "zero" (rmp #2309)
//
// Recovery DERIVES the MVCC clock's floor as one past the largest commit timestamp
// it observes, rather than reading a persisted counter — the shape InnoDB and
// Memgraph both settled on after removing theirs. A marker with no timestamp must
// therefore contribute NOTHING to that maximum, and a marker whose timestamp
// genuinely is zero must contribute zero. Collapsing the two into a bare uint64
// would make an absent timestamp indistinguishable from the smallest real one.
//
// Absence is the pre-#2309 on-disk shape: the marker's body was empty. That is the
// whole of the compatibility policy — no version negotiation, because the frame
// header carries no per-record shape and an older reader ignored this body anyway.
// A body that is present but too short is treated as absent rather than as an
// error: a torn tail is the recovery replay loop's concern, and a marker that got
// that far has already passed its frame CRC.
func (o Op) CommitTS() (uint64, bool) {
	if o.Kind != txn.OpCommit || len(o.Body) < 8 {
		return 0, false
	}
	return binary.LittleEndian.Uint64(o.Body[:8]), true
}

// ErrUnsupportedRecordVersion is returned by [Decode] for a WAL record
// whose leading version byte is neither [txn.OpRecordV2] nor
// [txn.OpRecordV3]. In practice this is a legacy v1 ([txn.OpRecordV1])
// untagged frame: such frames are no longer produced by the module
// (the v1 store constructor was removed) and the fmt.Sprintf-derived
// endpoints they carried have no inverse through a typed codec, so they
// are rejected explicitly rather than silently mis-decoded. The recovery
// replay loop surfaces the wrapped error via [Result.TailErr] and stops
// at the offending frame.
var ErrUnsupportedRecordVersion = errors.New("recovery: unsupported WAL record version")

// ErrTransactionTooLarge is returned by the deleted recovery.Open / the deleted recovery.OpenCtx when a v3
// transaction buffers more than the recovery op cap (see [Options.MaxTxnOps]
// and [txn.DefaultMaxTxnOps]) before its [txn.OpCommit] marker is read.
//
// Recovery buffers an in-flight transaction's ops in memory and applies
// them only on the durable [txn.OpCommit] marker, so an unbounded
// marker-less run of valid-CRC v3 frames — a legitimately huge transaction
// OR a crafted/corrupt WAL tail — would otherwise force recovery to
// allocate proportionally to the run before discarding it (an
// OOM-on-restart / decompression-bomb-class hazard). The cap stops the run
// the instant the buffered op count exceeds it, so recovery never allocates
// past the bound. It is the recovery-side dual of
// [store/txn.ErrTransactionTooLarge]; the producer cap is <= the recovery
// cap, so any transaction a producer commits durably is guaranteed to fit
// and replay — this sentinel only fires on an over-cap transaction that was
// never legitimately produced (corruption or an out-of-band WAL).
//
// Like the other genuine-corruption sentinels it is fail-stop: it is
// surfaced as the function error, classified by [Result.IsClean] as not
// clean, and the committed prefix that pre-dates the run stays in
// [Result.Graph] for diagnostics.
var ErrTransactionTooLarge = errors.New("recovery: v3 transaction exceeds the per-transaction op cap")

// ErrCommittedTxnCorruptOp is reported via [Result.TailErr] /
// [ReplayResult.TailErr] when an op INSIDE an already-durable, already-committed
// v3 transaction cannot be decoded and applied — a frame that passed its CRC and
// sits before a written [txn.OpCommit] marker, but whose body cannot be walked
// through the codec (or whose apply the graph refuses; see [applyOpCodec]).
//
// Replay cannot continue past it. The transaction carrying the op is not
// applicable as a unit, so applying its other ops would publish a state no
// committed transaction ever produced; and every transaction AFTER it is
// discarded too, because replay stops at the frame. The ops in that discarded
// suffix were acknowledged to their callers and are irrecoverable.
//
// # This sentinel is classified not-clean but is NOT fail-stop
//
// [Result.IsClean] reports false for it — the loss is real and the WAL must not
// be appended to — but the deleted recovery.Open / the deleted recovery.OpenCtx still return a NIL error and the
// committed prefix in [Result.Graph] is usable. It is the one member of the
// not-clean set that behaves this way; the departure is recorded and reasoned at
// [tailErrIsCorruption], and a caller that must distinguish "opened, but lost a
// suffix" from a clean open branches on [Result.IsClean] (or on errors.Is
// against this sentinel), never on the function error alone.
//
// It exists as a sentinel rather than a plain error because a plain
// errors.New is exactly what made the loss invisible: the classifier fell to
// its default arm, called the state benign, and reported it clean while two
// acknowledged transactions were gone (rmp #2794).
var ErrCommittedTxnCorruptOp = errors.New("recovery: corrupt op inside a committed v3 transaction")

// ErrMissingSnapshot is returned by the deleted recovery.Open, the deleted recovery.OpenCtx and the deleted recovery.OpenFS (and is
// [Result.TailErr]) when the directory's WAL is a suffix whose prefix a
// checkpoint truncated, and no snapshot covers that prefix (rmp #2990).
//
// For a segmented log the store's durable record that its history requires a
// snapshot is the WAL control file: its prefix-truncated flag, set by every
// checkpoint whose snapshot stands alone before any segment is unlinked, and an
// oldest retained position above 0. For a legacy single-file log it is the
// marker [wal.PrefixTruncatedMarkerPath], which recovery writes the first time
// it loads a self-sufficient snapshot of a legacy store that lacks it
// (rmp #3002), and which a segmented store also honours. A directory with such
// a record but no snapshot manifest has lost the only copy of every commit a
// checkpoint may have folded, and is refused even when its WAL happens to be
// complete.
// Recovery refuses it rather than replaying the suffix onto an empty graph and
// reporting a shorter history as clean. [Result.IsClean] is false and no WAL
// frame is replayed, so the returned graph is empty.
//
// It is a fail-stop condition with no automatic repair: restore the snapshot
// directory from a backup. Removing the record opens the WAL suffix alone, which
// discards the folded commits.
var ErrMissingSnapshot = errors.New("recovery: WAL prefix was truncated by a checkpoint but no snapshot covers it")

// Decode parses one payload back into an [Op]. The parser peeks the
// first byte to select the decoder:
//
//   - 0xFD ([txn.OpRecordV3]) introduces a v3 (tagged, transaction-
//     grouped) record; the body after the txnSeq word is copied into
//     [Op.Body] verbatim for the typed open path.
//   - 0xFB ([txn.OpRecordV4]) is a v3 record under a marker older builds
//     refuse (rmp #2202); it is decoded exactly as v3 and reported with
//     [Op.Version] = [txn.OpRecordV3].
//   - 0xFE ([txn.OpRecordV2]) introduces a v2 (tagged) record; the
//     remainder up to the uint16-length-prefixed trailing label is
//     copied into [Op.Body] verbatim for the typed open path.
//   - Any other first byte is a legacy v1 ([txn.OpRecordV1]) untagged
//     frame, which the module no longer produces; [Decode] rejects it
//     with [ErrUnsupportedRecordVersion] rather than mis-decoding the
//     non-invertible fmt.Sprintf layout.
func Decode(payload []byte) (Op, error) {
	defer metrics.Time("store.recovery.Decode").Stop()
	if len(payload) < 1 {
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, errors.New("recovery: short payload")
	}
	return decodeWith(payload, true)
}

// checkIndexKind refuses a CREATE INDEX record whose kind this build does not
// know (audit F6 of rmp #2166). The refusal is [ErrUnsupportedRecordVersion],
// fail-stop on open: an unknown kind must never be read as some other index.
func checkIndexKind(op Op, err error) (Op, error) {
	if err != nil || op.Kind != txn.OpCreateIndex || len(op.Body) == 0 {
		return op, err
	}
	if k := txn.IndexKind(op.Body[0]); k > txn.IndexKindBSI {
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, fmt.Errorf("%w: unknown index kind %d", ErrUnsupportedRecordVersion, k)
	}
	return op, nil
}

// decodeWith is [Decode] with the [txn.OpRecordV4] marker optionally refused.
// acceptV4=false reproduces the dispatch of every build that predates the
// marker (rmp #2202), which refuses it through the default branch below; the
// tests use it to prove such a build refuses a store holding a v4 frame
// rather than misreading it (see [replayAcceptsV4]).
func decodeWith(payload []byte, acceptV4 bool) (Op, error) {
	if len(payload) < 1 {
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, errors.New("recovery: short payload")
	}
	if payload[0] == txn.OpRecordV4 && acceptV4 {
		// Byte-identical to v3 apart from the marker, so it is decoded AS v3:
		// every consumer downstream sees an ordinary v3 op. The marker exists
		// only to make older builds refuse the frame.
		return checkIndexKind(decodeV3(payload))
	}
	switch payload[0] {
	case txn.OpRecordV3:
		return checkIndexKind(decodeV3(payload))
	case txn.OpRecordV2:
		return decodeV2(payload)
	case wal.ControlRecordTag:
		// A WAL control record (docs/design-wal-v2.md §1.2). This build knows
		// only the legacy seal, which ends the legacy single-file log and is
		// not an op; any other kind is refused like an unknown record.
		if _, ok := wal.DecodeLegacySeal(payload); ok {
			return Op{Version: wal.ControlRecordTag, Kind: txn.OpKind(wal.CtlLegacySeal)}, nil
		}
		// The id records of WAL v2 step 4. Body is the payload, so the replay
		// decodes it with the wal decoders.
		if _, _, ok, err := wal.DecodeReserveIDs(payload); ok {
			if err != nil {
				metrics.IncCounter("store.recovery.Decode.errors", 1)
				return Op{}, fmt.Errorf("%w: %w", ErrIDRecordCorrupt, err)
			}
			return Op{Version: wal.ControlRecordTag, Kind: txn.OpKind(wal.CtlReserveIDs), Body: payload}, nil
		}
		if _, ok, err := wal.DecodeNextIDsExact(payload); ok {
			if err != nil {
				metrics.IncCounter("store.recovery.Decode.errors", 1)
				return Op{}, fmt.Errorf("%w: %w", ErrIDRecordCorrupt, err)
			}
			return Op{Version: wal.ControlRecordTag, Kind: txn.OpKind(wal.CtlNextIDsExact), Body: payload}, nil
		}
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, fmt.Errorf("%w: unknown WAL control record", ErrUnsupportedRecordVersion)
	default:
		// A v1 (txn.OpRecordV1) untagged frame, or any unknown version
		// tag. v1 frames are no longer written and are not invertible
		// through a typed codec; reject explicitly.
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, fmt.Errorf("%w: leading byte 0x%02x (legacy %s = 0x%02x is rejected)",
			ErrUnsupportedRecordVersion, payload[0], "txn.OpRecordV1", txn.OpRecordV1)
	}
}

// decodeV3 parses a typed v3 tagged record. Layout:
//
//	uint8  version (txn.OpRecordV3)
//	uint8  kind
//	uint64 txnSeq  (little-endian)
//	...    body, byte-identical to the v2 body for this kind...
//
// The body (everything after the txnSeq word) matches the v2 layout, so it
// is copied verbatim into [Op.Body] and walked by the same typed apply
// path ([applyOpCodec]). The recovery replay loop reads an [txn.OpCommit]
// marker to apply the buffered transaction.
//
// An [txn.OpCommit] body carries the 8-byte MVCC commit timestamp since rmp #2309,
// and is EMPTY in a file written before it. Both are valid; see [CommitTS].
func decodeV3(payload []byte) (Op, error) {
	if len(payload) < 10 { // version + kind + uint64 txnSeq
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, errors.New("recovery: short v3 payload")
	}
	return Op{
		Version: txn.OpRecordV3,
		Kind:    txn.OpKind(payload[1]),
		TxnSeq:  binary.LittleEndian.Uint64(payload[2:10]),
		Body:    append([]byte(nil), payload[10:]...),
	}, nil
}

// decodeV2 parses a typed tagged record. The codec-encoded endpoints,
// optional weight payload, and trailing label are opaque to this
// layer: locating the boundaries between them requires walking the
// codec (and the weight codec for [txn.OpAddEdgeWeighted]), so
// [Decode] returns the entire post-header region in [Op.Body] and
// leaves [Op.Label] empty. The typed apply path ([applyOpCodec]) is
// responsible for invoking the codec on [Op.Body] to extract src, dst,
// the optional weight, then reading the uint16 label length prefix and
// label bytes from the remaining tail.
func decodeV2(payload []byte) (Op, error) {
	// version + kind = 2 bytes minimum. The body may be empty for
	// hypothetical zero-byte-codec endpoints, so we do not enforce a
	// lower bound beyond the header here; downstream codec.Decode will
	// fail loudly on a truncated body.
	if len(payload) < 2 {
		metrics.IncCounter("store.recovery.Decode.errors", 1)
		return Op{}, errors.New("recovery: short v2 payload")
	}
	op := Op{
		Version: txn.OpRecordV2,
		Kind:    txn.OpKind(payload[1]),
		Body:    append([]byte(nil), payload[2:]...),
	}
	return op, nil
}

// ConstraintRecord is one durable schema-constraint definition recovered from
// the WAL ([txn.OpCreateConstraint]) or the snapshot's constraints.bin
// component. It mirrors [txn.Op]'s constraint fields without the
// graph-mutation payload. The engine maps it back to its own constraint
// registry on open.
type ConstraintRecord struct {
	// Label is the constrained node label.
	Label string
	// Property is the constrained property key.
	Property string
	// Name is the user-defined constraint name.
	Name string
	// PropertyType is the canonical type text of a property-type constraint
	// (rmp #2202), and the empty string for every other kind.
	PropertyType string
	// Kind selects UNIQUE, NOT NULL or PROPERTY TYPE.
	Kind txn.ConstraintKind
}

// decodeConstraintBody parses the body of an [txn.OpCreateConstraint] /
// [txn.OpDropConstraint] frame produced by [txn.appendOpConstraintBody]:
//
//	uint8  constraintKind
//	uint16 labelLen || label
//	uint16 propLen  || property
//	uint16 nameLen  || name
//
// It returns the decoded record and ok=false when the body is truncated or
// the trailing length prefixes overflow the buffer (a torn final write); the
// replay loop treats a constraint op whose body cannot be walked the same way
// it treats any other undecodable trailing op — a benign cut, not corruption.
func decodeConstraintBody(kind txn.OpKind, body []byte) (ConstraintRecord, bool) {
	if len(body) < 1 {
		return ConstraintRecord{}, false
	}
	ck := txn.ConstraintKind(body[0])
	rest := body[1:]
	label, rest, ok := readU16String(rest)
	if !ok {
		return ConstraintRecord{}, false
	}
	prop, rest, ok := readU16String(rest)
	if !ok {
		return ConstraintRecord{}, false
	}
	name, rest, ok := readU16String(rest)
	if !ok {
		return ConstraintRecord{}, false
	}
	var ptype string
	if ck == txn.ConstraintPropertyType {
		// The canonical type text follows the name for this kind (rmp #2202).
		if ptype, _, ok = readU16String(rest); !ok {
			return ConstraintRecord{}, false
		}
	}
	_ = kind // kind is implied by the caller; the body tag is authoritative.
	return ConstraintRecord{Kind: ck, Label: label, Property: prop, Name: name, PropertyType: ptype}, true
}

// readU16String reads a uint16 little-endian length prefix followed by that
// many bytes from the head of buf, returning the string, the unread tail, and
// ok=false when the prefix or the body runs past the end of buf.
func readU16String(buf []byte) (s string, rest []byte, ok bool) {
	if len(buf) < 2 {
		return "", buf, false
	}
	n := int(binary.LittleEndian.Uint16(buf))
	buf = buf[2:]
	if len(buf) < n {
		return "", buf, false
	}
	return string(buf[:n]), buf[n:], true
}

// constraintSet accumulates the recovered constraint definitions, reconciling
// the snapshot-loaded set with the WAL-replayed CREATE/DROP CONSTRAINT ops by
// (kind, label, property) key with last-writer-wins semantics: a later DROP
// removes an earlier CREATE, and a later CREATE replaces an earlier one
// (re-declaring with a new name). It is keyed so a UNIQUE and a NOT NULL
// constraint on the same (label, property) are tracked independently, matching
// the engine registry, which keys UNIQUE and NOT NULL in separate maps.
type constraintSet struct {
	byKey map[constraintSetKey]ConstraintRecord
}

// constraintSetKey identifies one constraint slot. Name is deliberately
// excluded: re-declaring a constraint on the same (kind, label, property) with
// a different name replaces the prior record rather than adding a second.
type constraintSetKey struct {
	label    string
	property string
	kind     txn.ConstraintKind
}

func newConstraintSet() *constraintSet {
	return &constraintSet{byKey: make(map[constraintSetKey]ConstraintRecord)}
}

// applyCreate records a CREATE CONSTRAINT.
func (s *constraintSet) applyCreate(rec ConstraintRecord) {
	s.byKey[constraintSetKey{label: rec.Label, property: rec.Property, kind: rec.Kind}] = rec
}

// applyDrop removes a constraint by its (kind, label, property) key.
func (s *constraintSet) applyDrop(rec ConstraintRecord) {
	delete(s.byKey, constraintSetKey{label: rec.Label, property: rec.Property, kind: rec.Kind})
}

// snapshot returns the accumulated constraints in deterministic order
// (kind, label, property, name).
func (s *constraintSet) snapshot() []ConstraintRecord {
	if len(s.byKey) == 0 {
		return nil
	}
	out := make([]ConstraintRecord, 0, len(s.byKey))
	for _, rec := range s.byKey {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		if a.Property != b.Property {
			return a.Property < b.Property
		}
		return a.Name < b.Name
	})
	return out
}

// accumulateConstraintOp routes a decoded constraint op into cs. It returns
// (true, true) when op is a constraint op that decoded cleanly, (true, false)
// when op is a constraint op whose body is torn/undecodable (the caller treats
// this like any other undecodable trailing op — a benign cut), and
// (false, false) when op is not a constraint op at all (the caller applies it
// to the graph as usual).
func accumulateConstraintOp(cs *constraintSet, op *Op) (isConstraint, ok bool) {
	switch op.Kind {
	case txn.OpCreateConstraint:
		rec, decoded := decodeConstraintBody(op.Kind, op.Body)
		if !decoded {
			return true, false
		}
		cs.applyCreate(rec)
		return true, true
	case txn.OpDropConstraint:
		rec, decoded := decodeConstraintBody(op.Kind, op.Body)
		if !decoded {
			return true, false
		}
		cs.applyDrop(rec)
		return true, true
	default:
		return false, false
	}
}

// IndexRecord is one durable index definition recovered from the WAL
// ([txn.OpCreateIndex]). It mirrors [txn.Op]'s index fields without the
// graph-mutation payload. The engine re-registers and re-backfills these on
// open so user-created indexes survive a crash and restart.
type IndexRecord struct {
	// Name is the user-defined index name.
	Name string
	// Label is the indexed node label.
	Label string
	// Property is the indexed property key.
	Property string
	// Kind selects hash vs btree.
	Kind txn.IndexKind
}

// decodeIndexBody parses the body of an [txn.OpCreateIndex] /
// [txn.OpDropIndex] frame produced by [txn.appendOpIndexBody]:
//
//	uint8  indexKind ([txn.IndexKind])
//	uint16 nameLen  || name
//	uint16 labelLen || label
//	uint16 propLen  || property
//
// It returns the decoded record and ok=false when the body is truncated
// (a torn final write — treated as a benign cut, not corruption).
func decodeIndexBody(body []byte) (IndexRecord, bool) {
	if len(body) < 1 {
		return IndexRecord{}, false
	}
	ik := txn.IndexKind(body[0])
	rest := body[1:]
	name, rest, ok := readU16String(rest)
	if !ok {
		return IndexRecord{}, false
	}
	label, rest, ok := readU16String(rest)
	if !ok {
		return IndexRecord{}, false
	}
	prop, _, ok := readU16String(rest)
	if !ok {
		return IndexRecord{}, false
	}
	return IndexRecord{Kind: ik, Name: name, Label: label, Property: prop}, true
}

// indexSet accumulates recovered index definitions, reconciling CREATE/DROP ops
// by name with last-writer-wins semantics: a DROP removes a CREATE of the same
// name, and a later CREATE replaces an earlier one.
type indexSet struct {
	byName map[string]IndexRecord
}

func newIndexSet() *indexSet {
	return &indexSet{byName: make(map[string]IndexRecord)}
}

func (s *indexSet) applyCreate(rec IndexRecord) {
	s.byName[rec.Name] = rec
}

func (s *indexSet) applyDrop(name string) {
	delete(s.byName, name)
}

// snapshot returns the accumulated index definitions in deterministic order
// (by name).
func (s *indexSet) snapshot() []IndexRecord {
	if len(s.byName) == 0 {
		return nil
	}
	out := make([]IndexRecord, 0, len(s.byName))
	for _, rec := range s.byName {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// accumulateIndexOp routes a decoded index op into is. It returns
// (true, true) when op is an index op that decoded cleanly, (true, false) when
// the body is torn/undecodable (benign cut), and (false, false) when op is not
// an index op.
func accumulateIndexOp(is *indexSet, op *Op) (isIndex, ok bool) {
	switch op.Kind {
	case txn.OpCreateIndex:
		rec, decoded := decodeIndexBody(op.Body)
		if !decoded {
			return true, false
		}
		is.applyCreate(rec)
		return true, true
	case txn.OpDropIndex:
		rec, decoded := decodeIndexBody(op.Body)
		if !decoded {
			return true, false
		}
		is.applyDrop(rec.Name)
		return true, true
	default:
		return false, false
	}
}

// resolveRecoveryMaxTxnOps normalises the [Options.MaxTxnOps] field to the
// internal convention used by [openCodec]: 0 (the zero value every existing
// caller carries) selects [txn.DefaultMaxTxnOps] — matching the producer
// default so the two caps agree; [txn.MaxTxnOpsUnlimited] (-1) selects 0,
// meaning "no cap"; any other positive value is taken verbatim. It mirrors
// the producer-side txn.resolveMaxTxnOps so a recovery built from a
// [txn.Options]-shaped caller inherits the identical finite default.
func resolveRecoveryMaxTxnOps(maxTxnOps int) int {
	switch maxTxnOps {
	case 0:
		return txn.DefaultMaxTxnOps
	case txn.MaxTxnOpsUnlimited:
		return 0
	default:
		return maxTxnOps
	}
}

// ReplayResult reports what a single WAL-replay pass consumed and recovered. It
// is the deleted ReplayWAL analogue of the WAL-tail fields on [Result]: WALOps counts
// the ops applied to the graph, TailErr records why replay stopped (nil at a
// clean EOF, a benign torn tail, or a genuine-corruption sentinel — classified
// by [tailErrIsCorruption] / the [Result.IsClean] contract), and WALTailOffset
// is the end of the last valid frame: a byte offset for a single-file log, a
// log position for a segmented one (see [Result.WALEnd]).
//
// Constraints and Indexes hold the durable schema definitions accumulated from
// the CREATE/DROP CONSTRAINT and CREATE/DROP INDEX ops seen during this pass,
// deterministically ordered exactly as [Result.Constraints] / [Result.Indexes].
// They are surfaced rather than applied to the graph because a constraint or
// index definition is engine schema, not graph topology.
type ReplayResult struct {
	TailErr     error
	Constraints []ConstraintRecord
	Indexes     []IndexRecord
	// WALTouchedNodeLabels is the sorted, de-duplicated set of node labels this
	// pass added or removed, and WALTouchedNodePropertyKeys the same for node
	// property keys written or deleted. They exist so a caller that hydrates a
	// secondary index from a snapshot payload can tell whether this pass
	// invalidated it; see [Result.WALSuffixTouchesNodeIndex], which is the
	// predicate over the identical fields on [Result]. Both are nil when the pass
	// touched no such facet.
	WALTouchedNodeLabels       []string
	WALTouchedNodePropertyKeys []string
	WALOps                     int
	WALTailOffset              int64
	// MaxTxnSeq is the highest per-transaction sequence any replayed v3 frame
	// carried, or 0 when there was none. See [Result.MaxTxnSeq], which it feeds.
	MaxTxnSeq uint64
	// MaxCommitTS is the highest MVCC commit timestamp any replayed OpCommit marker
	// carried, or 0 when none did. See [Result.MaxCommitTS], which it feeds.
	MaxCommitTS uint64
}

// IsClean reports whether replay stopped at a state from which it is safe to
// reopen the WAL for append: a clean EOF or a benign torn tail. It mirrors
// [Result.IsClean] exactly (the complement of the genuine-corruption set,
// [ErrCommittedTxnCorruptOp] included). The pointer receiver avoids copying the
// result struct on the call; it does not mutate it.
//
// the deleted ReplayWAL never returns a corruption stop reason as its function error — the
// only non-nil error it reports is a ctx cancellation — so on this core IsClean
// is the ONLY signal that replay did not complete. That is what makes it the
// path rmp #2794 was filed against: the corrupt-op-inside-a-committed-transaction
// case reported clean, so a caller checking both the error and IsClean saw
// nothing at all.
func (r *ReplayResult) IsClean() bool { return !tailErrIsCorruption(r.TailErr) }

// accumulateSchemaOnly feeds the schema-DDL ops of a committed unit below the
// snapshot redo position to the accumulators and ignores every graph op. It
// returns false when a DDL op's body is undecodable.
func accumulateSchemaOnly(ops []Op, cs *constraintSet, is *indexSet) bool {
	for i := range ops {
		if isC, ok := accumulateConstraintOp(cs, &ops[i]); isC {
			if !ok {
				return false
			}
			continue
		}
		if isI, ok := accumulateIndexOp(is, &ops[i]); isI && !ok {
			return false
		}
	}
	return true
}

// trailingHandle reads the 8-byte little-endian stable edge handle that the
// Stage-2 handle-bearing op kinds append after their same-kind body. It
// returns (handle, true) when exactly 8 bytes remain at the head of rest,
// and (0, false) when the frame is truncated (no durable handle). The
// caller treats false as a corrupt frame and stops replay.
func trailingHandle(rest []byte) (uint64, bool) {
	if len(rest) < 8 {
		return 0, false
	}
	return binary.LittleEndian.Uint64(rest[:8]), true
}

// edgeHTail parses the mandatory tail of an [txn.OpAddEdgeH] body: a
// uint16-length-prefixed label followed by the 8-byte stable handle. The
// tail must consume rest exactly — an OpAddEdgeH body ends at the handle —
// which is what lets [applyAddEdgeH] discriminate the weighted layout from
// the weight-less codec-only layout deterministically.
func edgeHTail(rest []byte) (uint64, bool) {
	if len(rest) < 2 {
		return 0, false
	}
	n := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) != uint64(n)+8 {
		return 0, false
	}
	return trailingHandle(rest[n:])
}

// edgePropertiesEntry is one decoded entry of an
// [txn.OpSetEdgePropertiesByHandle] frame.
type edgePropertiesEntry struct {
	key string
	val value.PropertyValue
}

// decodeEdgePropertiesByHandle decodes the body of an
// [txn.OpSetEdgePropertiesByHandle] frame after its two endpoints: the 8-byte
// handle, a uint16 entry count, then count × (uint16-length-prefixed key,
// encoded property value). The whole body must be consumed and the count must be
// at least 2, the smallest run the encoder coalesces; any other body is refused
// before an entry is applied. entries is reused as storage.
func decodeEdgePropertiesByHandle(rest []byte, legacyTags bool, entries []edgePropertiesEntry) (uint64, []edgePropertiesEntry, bool) {
	if len(rest) < 10 {
		return 0, entries, false
	}
	handle := binary.LittleEndian.Uint64(rest)
	count := int(binary.LittleEndian.Uint16(rest[8:]))
	rest = rest[10:]
	// An entry is at least a 2-byte key length and a 1-byte value kind, so a
	// count the body cannot hold is refused before any entry is decoded.
	if count < 2 || count > len(rest)/3 {
		return 0, entries, false
	}
	entries = entries[:0]
	for range count {
		if len(rest) < 2 {
			return 0, entries, false
		}
		kLen := binary.LittleEndian.Uint16(rest)
		rest = rest[2:]
		if uint64(len(rest)) < uint64(kLen) {
			return 0, entries, false
		}
		key := string(rest[:kLen])
		val, after, err := decodeReplayPropertyValue(rest[kLen:], legacyTags)
		if err != nil {
			return 0, entries, false
		}
		rest = after
		entries = append(entries, edgePropertiesEntry{key: key, val: val})
	}
	if len(rest) != 0 {
		return 0, entries, false
	}
	return handle, entries, true
}

// walTemporalKindVersion is the first WAL frame version (rmp #3186) whose
// property strings are always strings; an older frame may carry a temporal as a
// tagged string. It is fixed at 3: later versions (4, rmp #2048, which adds
// value.PropPoint) keep that meaning, so the comparison is not against
// wal.CurrentVersion.
const walTemporalKindVersion uint16 = 3

// decodeReplayPropertyValue is [decodeRecoveryPropertyValue] for a value read
// from a WAL frame. legacyTags is the frame's [Op.LegacyTags]: a frame older than
// walTemporalKindVersion may carry a temporal as a tagged string, which is converted
// to the PropTemporal it encodes (rmp #3186); a current frame's strings are
// strings.
func decodeReplayPropertyValue(buf []byte, legacyTags bool) (value.PropertyValue, []byte, error) {
	v, rest, err := decodeRecoveryPropertyValueImpl(buf)
	if err == nil && legacyTags {
		v = value.UpgradeLegacyTagged(v)
	}
	return v, rest, err
}

func decodeRecoveryPropertyValueImpl(buf []byte) (value.PropertyValue, []byte, error) {
	if len(buf) < 1 {
		return value.PropertyValue{}, buf, errors.New("recovery: short property value (missing kind)")
	}
	kind := value.PropertyKind(buf[0])
	buf = buf[1:]
	switch kind {
	case value.PropString:
		return decodeRecoveryStringProp(buf)
	case value.PropInt64:
		return decodeRecoveryInt64Prop(buf)
	case value.PropFloat64:
		return decodeRecoveryFloat64Prop(buf)
	case value.PropBool:
		return decodeRecoveryBoolProp(buf)
	case value.PropTime:
		return decodeRecoveryTimeProp(buf)
	case value.PropBytes:
		return decodeRecoveryBytesProp(buf)
	case value.PropTemporal:
		body, rest, err := decodeRecoveryLengthPrefixed(buf, "temporal")
		if err != nil {
			return value.PropertyValue{}, rest, err
		}
		var t value.Temporal
		if err := t.UnmarshalBinary(body); err != nil {
			return value.PropertyValue{}, rest, fmt.Errorf("recovery: %w", err)
		}
		return value.TemporalValue(t), rest, nil
	case value.PropPoint:
		body, rest, err := decodeRecoveryLengthPrefixed(buf, "point")
		if err != nil {
			return value.PropertyValue{}, rest, err
		}
		var p value.Point
		if err := p.UnmarshalBinary(body); err != nil {
			return value.PropertyValue{}, rest, fmt.Errorf("recovery: %w", err)
		}
		return value.PointValue(p), rest, nil
	case value.PropList:
		return decodeRecoveryListProp(buf)
	default:
		return value.PropertyValue{}, buf, errors.New("recovery: unknown property kind")
	}
}

// recoveryListElemMinBytes is the smallest number of bytes one PropList
// element can occupy on the wire: a 1-byte kind plus a 4-byte
// payload-length prefix (the payload itself may be zero bytes). It bounds
// a list capacity hint against the remaining input.
const recoveryListElemMinBytes = 5

// recoveryListCapHintMax bounds the EAGER slice pre-reservation a single
// PropList decode may make, in elements. Clamping element count to
// remaining/[recoveryListElemMinBytes] alone is insufficient: each reserved
// [value.PropertyValue] slot is ~24 bytes, so remaining/5 elements is ~4.8× the
// remaining wire bytes — up to several GiB for a large frame with a hostile
// count. Capping the eager reservation at a modest constant keeps the up-front
// allocation small (~96 KiB) regardless of the untrusted count; append then
// grows the slice to the element count actually decoded, which the per-element
// loop bounds to remaining/5 (CWE-770 / CWE-789, audit 2026-07-13 R1).
const recoveryListCapHintMax = 4096

// recoveryListCapHint returns a safe capacity hint for a PropList decode
// buffer. count is the untrusted element count from the wire; remaining is the
// number of bytes left to parse. Each element consumes at least
// [recoveryListElemMinBytes] bytes, so at most remaining/5 elements can follow;
// the hint is min(count, remaining/5, [recoveryListCapHintMax]) so neither a
// hostile count NOR a large frame can drive a multi-gigabyte eager reservation
// (the earlier remaining/5 clamp bounded element COUNT but not the ~24×-larger
// reserved BYTES).
func recoveryListCapHint(count uint32, remaining int) int {
	maxElems := remaining / recoveryListElemMinBytes
	if int64(count) < int64(maxElems) {
		maxElems = int(count)
	}
	if maxElems > recoveryListCapHintMax {
		return recoveryListCapHintMax
	}
	return maxElems
}

// decodeRecoveryListProp parses a PropList value from buf (the kind byte has
// already been consumed by [decodeRecoveryPropertyValue]).
// Format matches [txn.encodeTxnListProp]:
//
//	uint32 LE element-count
//	element-count × ( uint8 elem-kind | uint32 elem-payload-len | [elem-payload-len]byte elem-payload )
func decodeRecoveryListProp(buf []byte) (value.PropertyValue, []byte, error) {
	if len(buf) < 4 {
		return value.PropertyValue{}, buf, errors.New("recovery: PropList: short element count")
	}
	count := binary.LittleEndian.Uint32(buf)
	buf = buf[4:]
	// count is an untrusted uint32 (up to ~4.3e9). recoveryListCapHint bounds
	// the EAGER pre-reservation to min(count, len(buf)/5, recoveryListCapHintMax)
	// elements, so neither a hostile count nor a large frame can drive a
	// multi-GB up-front allocation (each reserved slot is ~24 bytes); append
	// grows the slice to the element count actually decoded. The loop below
	// still validates and bounds every element.
	elems := make([]value.PropertyValue, 0, recoveryListCapHint(count, len(buf)))
	for i := uint32(0); i < count; i++ {
		if len(buf) < 5 { // kind(1) + payloadLen(4)
			return value.PropertyValue{}, buf,
				fmt.Errorf("recovery: PropList: truncated element header at index %d", i)
		}
		elemKind := value.PropertyKind(buf[0])
		payloadLen := binary.LittleEndian.Uint32(buf[1:5])
		buf = buf[5:]
		if uint64(len(buf)) < uint64(payloadLen) {
			return value.PropertyValue{}, buf,
				fmt.Errorf("recovery: PropList: truncated element body at index %d", i)
		}
		payload := buf[:payloadLen]
		buf = buf[payloadLen:]
		elem, err := decodeRecoveryListElement(elemKind, payload)
		if err != nil {
			return value.PropertyValue{}, buf,
				fmt.Errorf("recovery: PropList: element %d: %w", i, err)
		}
		elems = append(elems, elem)
	}
	return value.ListValue(elems), buf, nil
}

// decodeRecoveryListElement decodes a single list element from its raw payload.
// The kind byte has already been consumed and the payload extracted by
// [decodeRecoveryListProp].
func decodeRecoveryListElement(kind value.PropertyKind, payload []byte) (value.PropertyValue, error) {
	switch kind {
	case value.PropString:
		return value.StringValue(string(payload)), nil
	case value.PropInt64:
		i, n := binary.Varint(payload)
		if n <= 0 {
			return value.PropertyValue{}, errors.New("recovery: PropList element: varint decode failed")
		}
		return value.Int64Value(i), nil
	case value.PropFloat64:
		if len(payload) < 8 {
			return value.PropertyValue{}, errors.New("recovery: PropList element: short float64")
		}
		return value.Float64Value(math.Float64frombits(binary.LittleEndian.Uint64(payload))), nil
	case value.PropBool:
		if len(payload) < 1 {
			return value.PropertyValue{}, errors.New("recovery: PropList element: short bool")
		}
		return value.BoolValue(payload[0] != 0), nil
	case value.PropTime:
		ns, n := binary.Varint(payload)
		if n <= 0 {
			return value.PropertyValue{}, errors.New("recovery: PropList element: time varint decode failed")
		}
		return value.TimeValue(time.Unix(0, ns).UTC()), nil
	case value.PropBytes:
		cp := make([]byte, len(payload))
		copy(cp, payload)
		return value.BytesValue(cp), nil
	case value.PropTemporal:
		var t value.Temporal
		if err := t.UnmarshalBinary(payload); err != nil {
			return value.PropertyValue{}, fmt.Errorf("recovery: PropList element: %w", err)
		}
		return value.TemporalValue(t), nil
	case value.PropPoint:
		var p value.Point
		if err := p.UnmarshalBinary(payload); err != nil {
			return value.PropertyValue{}, fmt.Errorf("recovery: PropList element: %w", err)
		}
		return value.PointValue(p), nil
	default:
		return value.PropertyValue{}, fmt.Errorf("recovery: PropList element: unknown kind %d", kind)
	}
}

// decodeRecoveryLengthPrefixed reads a uint32 length followed by
// length bytes; returns the body and the remainder. shared by
// String and Bytes decoders. errTag is mixed into the diagnostic
// (e.g. "string" or "bytes") so the caller's typed error keeps its
// breadcrumb.
func decodeRecoveryLengthPrefixed(buf []byte, errTag string) (body, rest []byte, err error) {
	if len(buf) < 4 {
		return nil, buf, fmt.Errorf("recovery: short %s property (missing length)", errTag)
	}
	n := binary.LittleEndian.Uint32(buf)
	buf = buf[4:]
	if uint64(len(buf)) < uint64(n) {
		return nil, buf, fmt.Errorf("recovery: short %s property body", errTag)
	}
	return buf[:n], buf[n:], nil
}

func decodeRecoveryStringProp(buf []byte) (value.PropertyValue, []byte, error) {
	body, rest, err := decodeRecoveryLengthPrefixed(buf, "string")
	if err != nil {
		return value.PropertyValue{}, rest, err
	}
	return value.StringValue(string(body)), rest, nil
}

func decodeRecoveryBytesProp(buf []byte) (value.PropertyValue, []byte, error) {
	body, rest, err := decodeRecoveryLengthPrefixed(buf, "bytes")
	if err != nil {
		return value.PropertyValue{}, rest, err
	}
	bs := make([]byte, len(body))
	copy(bs, body)
	return value.BytesValue(bs), rest, nil
}

func decodeRecoveryInt64Prop(buf []byte) (value.PropertyValue, []byte, error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return value.PropertyValue{}, buf, errors.New("recovery: short int64 property")
	}
	return value.Int64Value(x), buf[n:], nil
}

func decodeRecoveryFloat64Prop(buf []byte) (value.PropertyValue, []byte, error) {
	if len(buf) < 8 {
		return value.PropertyValue{}, buf, errors.New("recovery: short float64 property")
	}
	bits := binary.LittleEndian.Uint64(buf[:8])
	return value.Float64Value(math.Float64frombits(bits)), buf[8:], nil
}

func decodeRecoveryBoolProp(buf []byte) (value.PropertyValue, []byte, error) {
	if len(buf) < 1 {
		return value.PropertyValue{}, buf, errors.New("recovery: short bool property")
	}
	return value.BoolValue(buf[0] != 0), buf[1:], nil
}

func decodeRecoveryTimeProp(buf []byte) (value.PropertyValue, []byte, error) {
	nanos, n := binary.Varint(buf)
	if n <= 0 {
		return value.PropertyValue{}, buf, errors.New("recovery: short time property")
	}
	return value.TimeValue(time.Unix(0, nanos).UTC()), buf[n:], nil
}
