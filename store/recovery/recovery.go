// Package recovery rebuilds the in-memory graph state from a
// snapshot (when present) plus the WAL tail, and exposes the harness
// used to fuzz crash semantics in tests.
//
// Recovery is the dual of [store/txn.Tx.Commit]: a Tx writes ops to
// the WAL, syncs, then applies them in memory. After a crash any
// op that reached the WAL is replayed during Open; ops that did not
// fsync are dropped — exactly the durability contract documented on
// Tx.Commit.
//
// # Concurrency
//
// Recovery is a one-shot bootstrap step run by a single goroutine before
// the graph is published for serving. [Open] / [OpenCtx] take no internal
// lock and are not meant to run concurrently with each other on the same
// directory. The [Options] passed in must be populated before the call
// and not mutated during it; the [Result] returned is read-only once Open
// returns, so it is safe for concurrent reads thereafter — but its
// embedded [Result.Graph] carries its own concurrency contract (see
// [lpg.Graph]).
package recovery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Result reports what Open found. It is populated once by [Open] /
// [OpenCtx] and then treated as read-only, so it is safe for concurrent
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
	//     fully recovered and [Open]/[OpenCtx] return a nil function error;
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
	// site, but [Open]/[OpenCtx] still return a nil error and the committed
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
	// Do not wire it by hand. [Result.NewStore] applies it for you; reporting it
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
	// handed straight back to [Result.NewStoreCapped]: a positive op count, or
	// [txn.MaxTxnOpsUnlimited] when the bound was disabled. It is never 0 on a
	// Result returned by [Open] / [OpenCtx] / [OpenFS] / [OpenCtxFS]; 0 means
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
	// [Result.NewStoreCapped] clamp the producer down to it, converting an
	// unopenable store into an ordinary [txn.ErrTransactionTooLarge] refusal at
	// commit time.
	//
	// Callers that construct the two sides independently — building a
	// [txn.Store] with [txn.NewStoreWithOptionsCapped] rather than through this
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
// IsClean is false for every case in which [Open] / [OpenCtx] return a non-nil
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

// NewStore binds this recovery's reconstructed graph to wlog and returns a
// [txn.Store] ready to append to it, with the recovered transaction sequence
// ALREADY RESUMED. It is the handoff from the recovering half of a reopen to
// the writing half, and it exists because that handoff must not be something an
// embedder can forget.
//
// # Why the library performs the handoff
//
// [Result.MaxTxnSeq] is the highest sequence the durable log actually spent. A
// store that does not resume from it mints 1 again on its next commit, so ONE
// WAL ends up holding two different transactions under one sequence number —
// and that number is precisely what recovery's TxnSeq-suffix atomicity filter
// tells transactions apart by. It survived only because frame contiguity plus
// equality happened to disambiguate, and it stops surviving the moment a reopen
// follows a torn tail.
//
// Recovery derived that value on every single open and every single embedder
// discarded it: before this method existed the only non-test assignment of
// [txn.Options.ResumeTxnSeq] in the whole module was the simulation harness
// (rmp #2469), while the shipped examples and commands each hand-wrote the
// reopen and each omitted it. A contract that every caller violates is
// mis-PLACED rather than universally mis-implemented. That is the same
// conclusion rmp #2309 reached one field over for the MVCC clock, which
// recovery now restores itself rather than reporting and hoping — see the
// comment at the RestoreMVCCClock call in openCodec.
//
// The reference engines place it the same way. InnoDB seeds its allocator
// inside startup (trx_sys.init_max_trx_id, at the end of the rollback-segment
// scan) rather than returning a value; Memgraph folds RecoveryInfo.next_timestamp
// into the storage constructor (timestamp_ = max(timestamp_, next_timestamp));
// PostgreSQL's StartupXLOG writes the shared next-XID directly and ratchets it
// per replayed record. None of them hands a recovered counter back to a caller
// as an obligation.
//
// # What the caller still owns, and why
//
// wlog. Recovery deliberately does not open the WAL for append: a directory
// whose [Result.IsClean] reports false must NEVER be appended to, and keeping
// the wal.Open call at the embedder keeps that gate visible where the decision
// is actually taken. Check IsClean FIRST — not the error alone, which since rmp
// #2794 is nil for the one not-clean-but-still-opens case
// ([ErrCommittedTxnCorruptOp]) — then open the WAL and call this:
//
//	res, err := recovery.Open[string, float64](dir, ropts)
//	if err != nil { return err }          // genuine corruption: do not append
//	if !res.IsClean() { return res.TailErr } // did not replay cleanly: do not append
//	w, err := wal.Open(filepath.Join(dir, "wal"))
//	if err != nil { return err }
//	st := res.NewStore(w, txn.Options[string, float64]{
//		Codec:       txn.NewStringCodec(),
//		WeightCodec: txn.NewFloat64WeightCodec(),
//	})
//
// opts supplies the codecs, exactly as [txn.NewStoreWithOptions] requires; its
// [txn.Options.ResumeTxnSeq] is RATCHETED rather than overwritten, so the store
// resumes from max(opts.ResumeTxnSeq, r.MaxTxnSeq). A floor a caller set for
// its own reasons is honoured, a missing one is filled in, and the value can
// only ever move UP — mirroring [lpg.Graph.RestoreMVCCClock] for the sibling
// counter, and PostgreSQL's AdvanceNextFullTransactionIdPastXid ratchet.
//
// The per-transaction op cap is likewise taken from the recovery rather than
// left to the caller: this method requests the default and
// [Result.NewStoreCapped] clamps it to [Result.MaxTxnOps], so a store reopened
// through the handoff can never commit a transaction its own replay would
// refuse. See [Result.NewStoreCapped] for what that costs when it is not done.
//
// r.Graph must be non-nil, which it is for any Result returned by a completed
// [Open] / [OpenCtx] / [OpenFS] — including one that reported corruption, whose
// graph holds the committed prefix for diagnostics but must not be appended to.
func (r Result[N, W]) NewStore(wlog *wal.Writer, opts txn.Options[N, W]) *txn.Store[N, W] {
	return r.NewStoreCapped(wlog, opts, 0)
}

// NewStoreCapped is [Result.NewStore] with an explicit per-transaction op cap.
// maxTxnOps follows the standard convention: 0 selects [txn.DefaultMaxTxnOps],
// [txn.MaxTxnOpsUnlimited] disables the cap, and any other positive value is
// the cap verbatim.
//
// # The producer bound is CLAMPED to this recovery's replay bound
//
// The producer cap must never exceed the replay cap. When it does, the
// oversized transaction is not rejected — it is acknowledged DURABLE by
// [txn.Tx.Commit], and the next reopen then refuses the WHOLE directory with
// [ErrTransactionTooLarge]: every transaction committed before it is stranded
// behind a fail-stop and every one committed after it is discarded. A caller
// who raises the producer bound for a bulk load, or disables it, while leaving
// recovery at its default converts a rejected write into an unopenable
// database.
//
// Documenting that invariant and trusting the caller is the placement rmp #2522
// already rejected once for [Result.MaxTxnSeq], so this method does not repeat
// it: the effective producer bound is lowered to [Result.MaxTxnOps] — the bound
// this recovery actually ran under — whenever the requested one is looser
// (including [txn.MaxTxnOpsUnlimited] against a finite replay bound). The
// mismatch is therefore inexpressible through this handoff, and what the caller
// gets instead of an unopenable store is an ordinary
// [txn.ErrTransactionTooLarge] at commit time, before any WAL frame is written.
// A clamp that fires is logged at warn level and counted as
// `store.recovery.NewStoreCapped.producerCapClamped`, because a bulk load that
// silently keeps the default bound is a surprise worth seeing.
//
// The clamp only ever lowers. A replay bound of [txn.MaxTxnOpsUnlimited] clamps
// nothing (nothing can exceed it), and a Result whose MaxTxnOps is 0 — one built
// by hand rather than returned by [Open] — carries no information and clamps
// nothing either.
//
// Callers that legitimately need the two sides configured independently build
// the store with [txn.NewStoreWithOptionsCapped] directly; they are outside this
// clamp and own the invariant themselves.
func (r Result[N, W]) NewStoreCapped(wlog *wal.Writer, opts txn.Options[N, W], maxTxnOps int) *txn.Store[N, W] {
	// Ratchet, never assign: raise-only is what makes it safe to apply on top of
	// a caller-supplied floor, and it is the same rule the MVCC clock follows.
	if r.MaxTxnSeq > opts.ResumeTxnSeq {
		opts.ResumeTxnSeq = r.MaxTxnSeq
	}
	producerCap := clampProducerCapToReplay(maxTxnOps, r.MaxTxnOps)
	if producerCap != maxTxnOps {
		metrics.IncCounter("store.recovery.NewStoreCapped.producerCapClamped", 1)
		slog.Default().Warn(
			"recovery: requested producer transaction op cap exceeds this recovery's replay cap; lowered to the replay cap so a committed transaction cannot become unreplayable",
			slog.Int("requested_producer_max_txn_ops", maxTxnOps),
			slog.Int("replay_max_txn_ops", r.MaxTxnOps),
			slog.Int("effective_producer_max_txn_ops", producerCap),
		)
	}
	return txn.NewStoreWithOptionsCapped(r.Graph, wlog, opts, producerCap)
}

// clampProducerCapToReplay returns the producer op cap to build the reopened
// store with: the requested value, unless it resolves looser than the replay
// bound, in which case the replay bound wins. Both arguments are in the
// caller-facing option convention (0 -> default, [txn.MaxTxnOpsUnlimited] -> no
// cap, positive verbatim); the return value is too, and is always a value the
// producer constructor resolves to a bound no looser than replay's.
//
// Lowering is the only safe direction. A producer bound above the replay bound
// turns a transaction that should have been REFUSED into one that is
// acknowledged durable and then makes the whole directory unopenable; a producer
// bound below it merely refuses at commit time, which is what the cap is for.
func clampProducerCapToReplay(producer, replay int) int {
	if replay == 0 {
		// A hand-built Result: no information about the replay bound, so there is
		// nothing to clamp against. Open always populates it.
		return producer
	}
	replayResolved := resolveRecoveryMaxTxnOps(replay)
	if replayResolved == 0 {
		return producer // replay is unbounded; no producer bound can exceed it.
	}
	// The producer side resolves the option the same way (txn.resolveMaxTxnOps is
	// this function's mirror), so one resolver serves both.
	producerResolved := resolveRecoveryMaxTxnOps(producer)
	if producerResolved == 0 || producerResolved > replayResolved {
		return replayResolved // positive: taken verbatim by the producer constructor.
	}
	return producer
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

// tailErrIsOpenFatal reports whether a [Result.TailErr] must be surfaced as the
// FUNCTION error by [Open] / [OpenCtx] / [OpenFS], so the directory does not
// open at all.
//
// It is [tailErrIsCorruption] minus [ErrCommittedTxnCorruptOp]. The two
// predicates were one until rmp #2794, and splitting them is what lets the
// not-clean report and the fail-stop refusal be decided separately: the
// corrupt-op-inside-a-committed-transaction case is not-clean (the loss is real,
// the WAL must not be appended to) yet still opens (the loss is irrecoverable,
// so refusing buys no repair). The full reasoning, and the instruction to treat
// any change here as a decision rather than a tidy-up, is on
// [tailErrIsCorruption].
func tailErrIsOpenFatal(err error) bool {
	return tailErrIsCorruption(err) && !errors.Is(err, ErrCommittedTxnCorruptOp)
}

// Options carries the codecs used by [Open] and [OpenCtx] plus the
// per-transaction op cap. Codec (endpoint identifiers) is required and must
// not be nil; WeightCodec (edge weights for [txn.OpAddEdgeWeighted] and
// weighted [txn.OpAddEdgeH] records) mirrors the producer store — nil for a
// codec-only store ([txn.NewStoreWithCodec]), non-nil for a weight-codec
// store ([txn.NewStoreWithOptions]); MaxTxnOps is optional and defaults to a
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
// [Open] / [OpenCtx]. It is safe for concurrent read use once constructed;
// do not mutate it while a recovery call that received it is in flight.
type Options[N comparable, W any] struct {
	// Codec serialises endpoint identifiers. Must not be nil.
	Codec txn.Codec[N]
	// WeightCodec serialises edge weights. It must mirror the producer
	// store's configuration: nil for a codec-only store
	// ([txn.NewStoreWithCodec], whose frames carry no weight bytes and
	// replay with the zero value of W), non-nil for a weight-codec store
	// ([txn.NewStoreWithOptions]).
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
	// ([txn.NewStoreWithOptionsCapped] / [txn.NewStoreWithCodecCapped]) are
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
	// [Result.NewStoreCapped] clamps the producer down to it. Callers that build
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

// ErrTransactionTooLarge is returned by [Open] / [OpenCtx] when a v3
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
// be appended to — but [Open] / [OpenCtx] still return a NIL error and the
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

// ErrMissingSnapshot is returned by [Open], [OpenCtx] and [OpenFS] (and is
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

// Open opens the store at dir for graphs keyed by N values and
// weighted by W values, using opts.Codec for endpoint identifiers
// and opts.WeightCodec for [txn.OpAddEdgeWeighted] frames. It is the
// canonical recovery entry point.
//
// Open loads any snapshot under dir/snapshot (v1 or v2; CSR-only or
// CSR + labels + properties + indexes), then replays the WAL at
// dir/wal applying each op into the live graph. For a segmented WAL (a control
// file at dir/wal.control, segments under dir/wal.d) it first checks that the
// snapshot reaches the log — same store id ([ErrForeignSnapshot]), redo
// position not below the oldest retained position ([ErrSnapshotTooOld]) and
// not beyond the end of the log ([ErrSnapshotAheadOfWAL]) — validates every
// frame's position, prev-link and store id ([wal.ErrFramePosition],
// [wal.ErrPrevLink], [wal.ErrForeignStore]), and applies only the frames at or
// above the snapshot's redo position. The legacy single-file log is replayed
// when no snapshot records a redo position. Labels, properties,
// and registered indexes carried by a v2 snapshot are reconstructed
// into the returned [Result.Graph] when the LPG has a Manager wired
// before the call returns (see [TestRecovery_IndexesSurviveRestart_WiredEarly]
// for the recommended startup ordering).
//
// opts.Codec must be non-nil. opts.WeightCodec mirrors the producer
// store: nil for a codec-only store ([txn.NewStoreWithCodec]), non-nil
// for a weight-codec store ([txn.NewStoreWithOptions]). Pre-T8 WALs
// that contain only [txn.OpAddEdge] frames replay identically under
// either setting: the apply phase writes the zero value of W for
// each unweighted record. Mixed WALs preserve weights for
// [txn.OpAddEdgeWeighted] frames and apply zero for the unweighted
// ones — the forward-compatibility contract documented at
// [txn.NewStoreWithOptions].
//
// Open is safe to call on a dir that contains only a snapshot, only
// a WAL, both, or neither: missing components are tolerated and the
// returned [Result.Graph] is a fresh empty graph when neither exists.
// The one exception is a WAL whose prefix a checkpoint truncated (recorded in
// the control file, or by [wal.PrefixTruncatedMarkerPath] for a legacy log)
// with no snapshot: Open returns [ErrMissingSnapshot] and replays nothing,
// because the WAL alone is not the store's history.
//
// The first CLEAN recovery that loads a self-sufficient snapshot of a legacy
// store without that marker (a store created before the marker existed) writes it
// durably, so a later loss of the snapshot is refused (rmp #3002). That
// recovery therefore needs write access to dir: on a read-only directory it
// fails with the write error. An unclean recovery writes nothing. [OpenCtx]
// and [OpenFS] behave identically.
//
// A store written before every graph became a directed multigraph, whose
// snapshot manifest declares an undirected or simple graph, is MIGRATED (rmp
// #3072): the WAL above the snapshot is replayed with the old semantics — an
// undirected graph with both directions of every edge stored, duplicate
// insertions into a simple graph skipped with their edge handles reserved —
// then each undirected edge is folded to one relationship, oriented from the
// lower node id to the higher; and the first CLEAN recovery then REWRITES dir
// before it returns — it publishes a snapshot
// in the current format and folds the WAL under it, as a checkpoint does. That
// recovery therefore needs write access to dir, the operating-system
// filesystem ([ErrLegacyMigrationUnsupportedFS] otherwise) and a non-nil
// opts.Codec ([ErrLegacyMigrationNeedsCodec] otherwise). An edge whose two
// directions hold different values in the undirected store is not migrated:
// Open returns an error wrapping [ErrLegacyMirrorConflict] that names
// the conflicting relationships, and dir is left as it was found. A crash
// during the rewrite leaves the legacy store, which the next Open migrates
// again, or the migrated one.
//
// A torn or truncated WAL tail — the normal state after a crash between
// two fsyncs — is benign: Open recovers the committed prefix, returns a
// nil error, and records the cut via [Result.TailErr] / [Result.IsClean].
// Genuine corruption inside an already-durable frame ([wal.ErrCRCMismatch],
// [wal.ErrBadMagic], [wal.ErrUnsupportedVersion], [wal.ErrFrameTooLarge], or
// a legacy/garbage record version surfaced as [ErrUnsupportedRecordVersion])
// is fail-stop: Open returns that error (the committed prefix is still
// placed in [Result.Graph] for diagnostics) and [Result.IsClean] reports
// false.
//
// One outcome is not-clean WITHOUT being fail-stop: an undecodable op inside an
// already-committed transaction ([ErrCommittedTxnCorruptOp]). Open returns nil
// and the committed prefix is usable, but [Result.IsClean] reports false, a
// counter is incremented, and a structured warning naming the frame and the
// transaction is logged — because that transaction and every one after it are
// discarded, irrecoverably. See [tailErrIsCorruption] for why the open is still
// allowed to succeed.
//
// So callers that recover-then-append must branch on [Result.IsClean], not on
// the returned error alone, and refuse to append onto a WAL that did not replay
// cleanly — which would otherwise permanently embed the damage and drop every
// committed op past the bad frame.
func Open[N comparable, W any](dir string, opts Options[N, W]) (Result[N, W], error) {
	defer metrics.Time("store.recovery.Open").Stop()
	res, err := OpenCtx[N, W](context.Background(), dir, opts)
	if err != nil {
		metrics.IncCounter("store.recovery.Open.errors", 1)
	}
	return res, err
}

// OpenCtx is the context-aware variant of [Open]. ctx.Err() is
// checked at the snapshot-load boundary and at every 4096 WAL frames
// replayed; on cancellation the function returns the partially-
// recovered Result paired with the wrapped ctx.Err.
//
// Like [Open], its first clean recovery of a store without the WAL prefix
// marker writes the marker, and so needs write access to dir (rmp #3002).
func OpenCtx[N comparable, W any](ctx context.Context, dir string, opts Options[N, W]) (Result[N, W], error) {
	defer metrics.Time("store.recovery.OpenCtx").Stop()
	if opts.Codec == nil {
		metrics.IncCounter("store.recovery.OpenCtx.errors", 1)
		return Result[N, W]{}, errors.New("recovery: nil codec")
	}
	replayCap := resolveRecoveryMaxTxnOps(opts.MaxTxnOps)
	res, err := openCodec[N, W](ctx, osBackend{}, dir, opts.Codec, opts.WeightCodec, replayCap)
	// Report the bound this replay actually ran under so [Result.NewStoreCapped]
	// can clamp the producer to it. Set on EVERY returned Result, including the
	// error ones, so the field never silently reads as "no information".
	res.MaxTxnOps = recoveryCapOption(replayCap)
	if err != nil {
		metrics.IncCounter("store.recovery.OpenCtx.errors", 1)
	}
	return res, err
}

// OpenFS is [Open] over a caller-supplied filesystem backend. It exists for
// the deterministic-simulation harness (internal/sim), which passes an
// in-memory backend so it can recover a snapshot + WAL image from its
// in-memory disk and crash across the snapshot-promote boundary. The backend
// parameter type is unexported (mirroring
// [github.com/FlavioCFOliveira/GoGraph/store/wal.OpenWith]); production code
// calls [Open], which supplies the OS backend. Passing the OS backend here is
// behaviourally equivalent to [Open], including the WAL prefix marker write
// on the first clean recovery of a store without it, made through fsys
// (rmp #3002).
func OpenFS[N comparable, W any](fsys recoveryFS, dir string, opts Options[N, W]) (Result[N, W], error) {
	return OpenCtxFS[N, W](context.Background(), fsys, dir, opts)
}

// OpenCtxFS is the context-aware variant of [OpenFS].
func OpenCtxFS[N comparable, W any](ctx context.Context, fsys recoveryFS, dir string, opts Options[N, W]) (Result[N, W], error) {
	defer metrics.Time("store.recovery.OpenCtxFS").Stop()
	if opts.Codec == nil {
		metrics.IncCounter("store.recovery.OpenCtxFS.errors", 1)
		return Result[N, W]{}, errors.New("recovery: nil codec")
	}
	replayCap := resolveRecoveryMaxTxnOps(opts.MaxTxnOps)
	res, err := openCodec[N, W](ctx, fsys, dir, opts.Codec, opts.WeightCodec, replayCap)
	// Report the bound this replay actually ran under so [Result.NewStoreCapped]
	// can clamp the producer to it. Set on EVERY returned Result, including the
	// error ones, so the field never silently reads as "no information".
	res.MaxTxnOps = recoveryCapOption(replayCap)
	if err != nil {
		metrics.IncCounter("store.recovery.OpenCtxFS.errors", 1)
	}
	return res, err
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

// recoveryCapOption is the inverse of [resolveRecoveryMaxTxnOps]: it maps an
// already-resolved replay bound (0 meaning "no cap") back onto the
// caller-facing option convention, so [Result.MaxTxnOps] can be handed straight
// back to [Result.NewStoreCapped] or to a second [Options]. It never returns 0,
// which is what lets 0 mean "no information" on a hand-built Result.
func recoveryCapOption(resolved int) int {
	if resolved == 0 {
		return txn.MaxTxnOpsUnlimited
	}
	return resolved
}

// defaultRecoveryConfig is the adjacency-list configuration used to
// reconstruct a graph when no persisted shape is available: no snapshot,
// a snapshot-load failure (diagnostic graph only), or a snapshot whose
// manifest predates the persisted config field. Every graph is a directed
// multigraph, matching openCypher's property-graph model (CREATE of a
// relationship is additive), so the default is the zero [adjlist.Config].
func defaultRecoveryConfig() adjlist.Config {
	return adjlist.Config{}
}

// recoveryGraphConfig resolves the adjacency-list configuration to
// reconstruct a graph from a snapshot manifest's persisted graph config
// (pass [snapshot.Manifest.GraphConfig]). When gc is non-nil (every NEW
// full snapshot carries it), its weightless flag is honoured exactly. A
// manifest written before every graph became a directed multigraph may also
// carry "multigraph" and "directed": a simple graph is already a valid
// multigraph and is recovered unchanged, and an undirected one has been
// migrated by the snapshot loader. When gc is nil (an older snapshot, or one
// written by the CSR-only legacy writer) [defaultRecoveryConfig] is used.
//
// MaxShardCapacity is never restored from the manifest: it is a runtime
// growth bound, not a property of the stored graph, and re-imposing it
// could make recovery itself fail with [adjlist.ErrShardFull] while
// replaying data that legitimately exceeds the cap. The recovered graph
// is always unbounded.
func recoveryGraphConfig(gc *snapshot.GraphConfig) adjlist.Config {
	if gc == nil {
		return defaultRecoveryConfig()
	}
	return adjlist.Config{Weightless: gc.Weightless}
}

// openCodec is the shared core of [Open] and [OpenCtx]. wcodec is nil
// for the codec-only path; when non-nil the function honours
// [txn.OpAddEdgeWeighted] records by decoding the typed weight payload
// before applying.
//
// maxTxnOps is the resolved recovery op cap (0 means "no cap"): when a v3
// transaction buffers more than maxTxnOps ops before its OpCommit marker,
// replay stops with [ErrTransactionTooLarge] rather than buffering an
// unbounded marker-less run.
//
// recovery: snapshot probe + labels load + WAL open + per-frame decode + per-frame apply + ctx ticks + labels apply
func openCodec[N comparable, W any](
	ctx context.Context,
	fsys recoveryFS,
	dir string,
	codec txn.Codec[N],
	wcodec txn.WeightCodec[W],
	maxTxnOps int,
) (Result[N, W], error) {
	if err := ctx.Err(); err != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		// No snapshot has been loaded yet, so the diagnostic graph uses the
		// default reconstruction config (see recoveryGraphConfig).
		return Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())}, err
	}
	snapDir := filepath.Join(dir, "snapshot")

	// Interrupted-publish repair. The snapshot writers publish via a
	// crash-atomic three-step swap — archive(live -> live+".bak"), then
	// rename(staging -> live), then drop the backup (see store/snapshot).
	// A crash inside that window leaves the live directory absent and the
	// previous snapshot stranded at snapshot.bak; the WAL holds only the
	// deltas committed after that snapshot, so WITHOUT promotion every
	// checkpointed transaction would be silently lost. Promote the backup
	// before probing for the manifest below. The stale staging directory
	// is always safe to drop: it is rewritten from scratch on every
	// checkpoint and only ever duplicates state that is fully
	// reconstructable from the (promoted) snapshot plus the WAL.
	snapBak := snapDir + ".bak"
	_ = fsys.RemoveAll(snapDir + ".tmp") // best-effort: stale staging cleanup
	if _, statErr := fsys.Stat(filepath.Join(snapDir, "manifest.json")); errors.Is(statErr, os.ErrNotExist) {
		if _, bakErr := fsys.Stat(filepath.Join(snapBak, "manifest.json")); bakErr == nil {
			if renErr := fsys.Rename(snapBak, snapDir); renErr != nil {
				// Fail-stop, never fail-silent: the backup is the only
				// surviving copy of the checkpointed state; proceeding
				// without it would silently recover an empty graph.
				metrics.IncCounter("store.recovery.openCodec.errors", 1)
				return Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())},
					fmt.Errorf("recovery: promote snapshot backup: %w", renErr)
			}
			// Crash-injection point sitting between the promotion rename and
			// the parent-dir fsync below. A second crash here (after the
			// rename, before the fsync) is the exact window the fsync exists
			// to close; the crash battery drives it via this breakpoint and
			// asserts recovery is idempotent and loses nothing across it.
			// Compiled out (no-op) in every released binary.
			crashpoint.Breakpoint("recovery.snapshot-promote-post-rename-pre-fsync")
			// Make the promotion rename durable: fsync the parent directory
			// so the promoted snapshot's directory entry survives a crash
			// within the kernel writeback window. The checkpoint that
			// produced this stranded backup has already truncated the WAL
			// prefix, so the snapshot is the only durable copy of the
			// pre-checkpoint state — losing the rename's dirent would
			// silently discard every checkpointed transaction. This mirrors
			// the parent-dir fsync the snapshot publish path issues after
			// its own publish rename. No-op on platforms without a
			// directory-fsync primitive (Windows).
			if fsErr := fsys.ParentDirSync(snapDir); fsErr != nil {
				// Fail-stop: the promotion is not durable, so continuing
				// risks the silent-total-loss outcome on a subsequent crash.
				metrics.IncCounter("store.recovery.openCodec.errors", 1)
				return Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())},
					fmt.Errorf("recovery: fsync promoted snapshot parent dir: %w", fsErr)
			}
			metrics.IncCounter("store.recovery.snapshot.promoteParentFsync", 1)
			// Promoted and made durable; the normal snapshot load below
			// proceeds as if the publish had never been interrupted.
		}
	}

	var snapLabels snapshot.LabelsReadback
	var snapIndexes []snapshot.IndexReadback
	var haveSnapLabels bool
	// snapshotSideAppliedEarly records that the snapshot's labels and
	// properties were applied BEFORE WAL replay (the self-sufficient path);
	// the deferred after-WAL apply below is then skipped for them.
	var snapshotSideAppliedEarly bool

	// cAcc accumulates schema constraints. It is seeded from the snapshot's
	// constraints.bin component below (the checkpoint-survival source) and
	// then reconciled with the CREATE/DROP CONSTRAINT ops the WAL replay loop
	// feeds it, so the result is the constraint set as of the last durable
	// commit even when a checkpoint truncated the WAL prefix that first
	// declared a constraint.
	cAcc := newConstraintSet()

	// iAcc accumulates durable index definitions. It is seeded from the
	// snapshot's indexdefs.bin component below (the checkpoint-survival source,
	// #1755) and then reconciled with the CREATE/DROP INDEX ops the WAL replay
	// feeds it, exactly as cAcc is for constraints. The engine re-registers each
	// one on open, hydrating it from the snapshot payload or rebuilding it from
	// the recovered graph.
	iAcc := newIndexSet()

	// touched accumulates the node labels and node property keys the WAL replay
	// below writes, so recovery can report which secondary indexes the replayed
	// suffix could have invalidated (rmp #2490). Declared here, beside the other
	// accumulators, and read after the replay.
	touched := newTouchSet()

	// Load the snapshot manifest BEFORE constructing the live graph so the
	// graph is reconstructed with the weightless shape the originating graph
	// was created with. A manifest that predates the persisted config (or the
	// CSR-only legacy writer, which has no graph to read) leaves
	// Manifest.GraphConfig nil; recoveryGraphConfig then returns the default.
	var loaded snapshot.LoadedSnapshot
	haveManifest := false
	if _, err := fsys.Stat(filepath.Join(snapDir, "manifest.json")); err == nil {
		loaded, err = fsys.LoadSnapshot(snapDir)
		if err != nil {
			metrics.IncCounter("store.recovery.openCodec.errors", 1)
			// On a snapshot-load failure no config is available; build the
			// diagnostic graph with the default reconstruction config.
			return Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())},
				fmt.Errorf("recovery: snapshot open: %w", err)
		}
		haveManifest = true
	}

	// MIGRATE A LEGACY STORE (rmp #3072). Every graph is a directed multigraph;
	// a snapshot of an undirected or simple graph declares so in its manifest.
	// The WAL above it is replayed with the old semantics (see legacyReplay),
	// an undirected graph is folded to one relationship per edge once it is
	// (foldLegacyUndirected), and the store is checkpointed before this
	// function returns.
	legacy := legacyReplayOf(&loaded)

	// A WAL whose prefix a checkpoint truncated is a SUFFIX of the history, and
	// only the snapshot that folded the prefix makes it whole (rmp #2990). The
	// WAL cannot say so itself — frames carry no position — so the writer makes
	// a marker durable before its first truncation, and recovery refuses a
	// directory that holds the marker but no snapshot. Replaying the suffix onto
	// an empty graph would open a shorter history and report it clean: every
	// commit the snapshot folded lost in silence. The refusal happens before any
	// replay, so the diagnostic graph is empty.
	//
	// A segmented log (WAL v2) carries that record in its control file, and its
	// frames carry positions, so recovery also checks that the snapshot reaches
	// the log (docs/design-wal-v2.md §4.3 and §4.6, rmp #3014): same store, and a
	// redo position R inside the retained log, F <= R. These refusals happen before
	// any replay too.
	walPath := filepath.Join(dir, "wal")
	wlog, refused, lerr := openWALChecked(fsys, walPath, snapDir, haveManifest, &loaded.Manifest)
	if lerr != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		res := Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())}
		if refused {
			res.TailErr = lerr
		}
		return res, lerr
	}
	defer func() { _ = wlog.Close() }()
	ctl, segmented := wlog.Control()

	// MIGRATE A STORE WRITTEN BEFORE rmp #3138 (see compat_replay.go). Its WAL
	// is replayed with the compatibility rule, its snapshot restored with the v1
	// rule, and the store is checkpointed and its control file rewritten before
	// this function returns. A current manifest beside a version-1 control file
	// is such a migration that died after publishing its snapshot: only the
	// control file is left to rewrite.
	preA := isPreAStore(fsys, walPath, haveManifest, loaded.Manifest.Version, ctl, segmented)
	finishFormat := needsFormatFinish(haveManifest, loaded.Manifest.Version, ctl, segmented)
	if preA {
		if legacy == nil {
			legacy = &legacyReplay{}
		}
		legacy.compat = newCompatReplay(legacy.undirected, haveManifest)
		metrics.IncCounter("store.recovery.preAMigration.started", 1)
	}

	// Reconstruct the graph with the persisted shape (or the default when no
	// manifest / no persisted config). The config is fixed for the lifetime
	// of the recovered graph.
	g := lpg.New[N, W](recoveryGraphConfig(loaded.Manifest.GraphConfig))
	res := Result[N, W]{Graph: g}

	if haveManifest {
		res.SnapshotHit = true
		res.SnapshotSchemaVersion = loaded.Manifest.Version
		// Seed the derived MVCC clock floor from the instant the image was captured
		// at (rmp #2309, MVCC C3d). The WAL replay below then RAISES it further if
		// the log carries anything newer, which is the whole derivation: the
		// maximum over everything durable, from both sources.
		//
		// This is the half that matters in a checkpointed directory. A snapshot
		// truncates the WAL prefix, so the instants of everything it folded are no
		// longer in the log at all — deriving from the WAL alone would restore a
		// clock below data the image already holds and then re-mint instants that
		// are durably in it. Absent (an older manifest, or a graph with no clock) it
		// is zero and contributes nothing.
		res.MaxCommitTS = loaded.Manifest.CommitTS
		snapLabels = loaded.Labels
		snapIndexes = loaded.Indexes
		// Seed the constraint accumulator with the snapshot's durable
		// constraint set so a checkpoint that truncated the WAL prefix does
		// not lose constraints; WAL ops replayed below layer on top.
		for _, c := range loaded.Constraints.Specs {
			cAcc.applyCreate(ConstraintRecord{
				Kind:         txn.ConstraintKind(c.Kind),
				Label:        c.Label,
				Property:     c.Property,
				Name:         c.Name,
				PropertyType: c.PropertyType,
			})
		}
		// Seed the index accumulator with the snapshot's durable index-definition
		// set so a checkpoint that truncated the WAL prefix which first declared
		// an index does not lose it; WAL ops replayed below layer on top
		// (last-writer-wins by name) — the index analogue of the constraint seed
		// (#1755). Until this change indexes had no snapshot component, so the set
		// came WAL-only; now the snapshot carries it across a WAL truncate.
		for _, d := range loaded.IndexDefs.Specs {
			iAcc.applyCreate(IndexRecord{
				Kind:     txn.IndexKind(d.Kind),
				Name:     d.Name,
				Label:    d.Label,
				Property: d.Property,
			})
		}
		haveSnapLabels = len(loaded.Labels.NodeLabels) > 0 || len(loaded.Labels.EdgeLabels) > 0

		// v3 snapshot: the mapper.bin payload re-seeds the in-memory
		// interning table BEFORE WAL replay so the rest of the load
		// chain (CSR apply, labels apply, properties apply, WAL apply)
		// finds every NodeID already resolved. A version-1 (string)
		// mapper.bin lands in Pairs; a version-2 (codec) mapper.bin lands
		// in RawPairs and is decoded through the supplied codec. v2
		// snapshots without a mapper produce an empty readback here and
		// the original WAL-replay-only reconstruction path applies.
		haveMapper := mapperPresent(loaded.Mapper)
		if haveMapper {
			if len(loaded.Mapper.RawPairs) > 0 {
				if err := snapshot.ApplyMapperToGraphWithCodec(g, loaded.Mapper, codec); err != nil {
					metrics.IncCounter("store.recovery.openCodec.errors", 1)
					return res, fmt.Errorf("recovery: apply snapshot mapper: %w", err)
				}
			} else if err := snapshot.ApplyMapperToGraph(g, loaded.Mapper); err != nil {
				metrics.IncCounter("store.recovery.openCodec.errors", 1)
				return res, fmt.Errorf("recovery: apply snapshot mapper: %w", err)
			}
			// With the mapper restored, the CSR adjacency can be
			// applied directly — no WAL prefix needed. AddEdge is
			// idempotent against a freshly-restored mapper because each
			// (src, dst) appears at most once in the CSR snapshot.
			// Bracket the CSR apply in ONE adjacency commit window, exactly as
			// WAL replay already brackets itself (task #1526; see
			// replayFrames). Outside a window every AddEdge takes the
			// first-touch path in adjlist.storeEntry and clones the touched
			// shard's ENTIRE slot array, so applying a snapshot cost
			// O(edges x shard size) instead of O(shards touched). The
			// preconditions are the same ones that license the replay window:
			// recovery is single-threaded, the graph has not yet been returned
			// to the caller, so there is no concurrent reader and no
			// PinSnapshot. EndCommit freezes the builders immediately, before
			// the labels/properties/handles applies and long before the caller
			// sees the graph, so no in-place write can outlive the window.
			//
			// The window changes cost, not content: within it a shard is cloned
			// once and then mutated in place, which is the same published state
			// the per-op clone produced. Measured at 50k nodes / 500k edges:
			// 147.45 ms to 73.57 ms and 737.6 MiB to 113.6 MiB allocated, with a
			// byte-identical recovered graph (rmp #2170,
			// snapshot_apply_window_test.go).
			//
			// The close is a plain statement rather than a defer, and the three
			// lines carry no branch and no error return between them, so there
			// is no path that opens the window and fails to close it. That
			// matters because a LEAKED window is the one way this change could
			// do harm — builders would never be frozen, and a later write would
			// mutate an already-published slot array under a concurrent reader.
			// Making the leak unreachable is worth more here than detecting it,
			// since a leak is not observable through the public API and so
			// cannot be regression-tested from outside graph/adjlist.
			g.AdjList().BeginExclusiveBuild()
			// wcodec is threaded in so a snapshot whose weights column is
			// codec-encoded (rmp #2526 — any weight type without a fixed
			// width) decodes to the committed values instead of being refused.
			// It is the same codec WAL replay already uses below, so an edge
			// recovered from the snapshot and one recovered from the WAL are
			// decoded by one authority.
			csrErr := snapshot.ApplyCSRToGraphWithWeightCodec(g, &loaded.CSR, wcodec)
			g.AdjList().EndExclusiveBuild()
			if csrErr != nil {
				metrics.IncCounter("store.recovery.openCodec.errors", 1)
				return res, fmt.Errorf("recovery: apply snapshot CSR: %w", csrErr)
			}
			// Restore the snapshot tombstone set now that every snapshot
			// node is interned (mapper) and materialised (CSR), and BEFORE
			// the WAL is replayed: a WAL re-create (OpAddNode) for a
			// tombstoned id then revives it chronologically, and a WAL
			// delete re-tombstones idempotently. Only the self-sufficient
			// path applies snapshot tombstones — on the WAL-authoritative
			// v2 path (WAL never truncated) the deletions are reconstructed
			// by replaying OpRemoveNode, so applying a possibly-stale
			// snapshot set there could wrongly re-tombstone a re-created
			// node.
			if err := snapshot.ApplyTombstonesToGraph(g, loaded.Tombstones); err != nil {
				return res, fmt.Errorf("recovery: apply snapshot tombstones: %w", err)
			}
			res.SnapshotTombstones = len(loaded.Tombstones.IDs)

			// Self-sufficient path: the mapper is fully restored, so every
			// snapshot node is already interned. Apply the snapshot's labels
			// and properties NOW — BEFORE WAL replay — so the WAL tail's
			// mutations win chronologically. The snapshot is the committed
			// state at checkpoint time; the WAL holds the deltas that came
			// after. If the WAL tail deleted a node and re-created it with
			// different labels/properties, applying the snapshot state first
			// (then the WAL on top) yields the re-created state, whereas the
			// old after-WAL order re-added the stale snapshot labels and
			// clobbered the re-created properties (#1266). The mapper-less
			// (v2) path below keeps applying these after WAL replay, where
			// the WAL is what interns the nodes the snapshot records.
			if haveSnapLabels {
				if err := snapshot.ApplyLabelsToGraph(g, loaded.Labels); err != nil {
					metrics.IncCounter("store.recovery.openCodec.errors", 1)
					return res, fmt.Errorf("recovery: apply snapshot labels: %w", err)
				}
				res.SnapshotLabels = len(loaded.Labels.NodeLabels) + len(loaded.Labels.EdgeLabels)
			}
			// Properties, then per-handle edge metadata: each parallel edge's
			// per-CREATE type and properties keyed to the stable handle the CSR
			// component already re-stamped onto the adjacency slot. Applied
			// BEFORE WAL replay (self-sufficient path) so the WAL tail's
			// per-handle mutations win chronologically, and seeded with the
			// handle high-water counter so post-recovery edge creation never
			// re-mints a live handle (invariant I5). Both are streamed from the
			// snapshot directory; see restoreSnapshotStreams.
			n, err := restoreSnapshotStreams(g, &loaded, legacy)
			if err != nil {
				metrics.IncCounter("store.recovery.openCodec.errors", 1)
				return Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())}, err
			}
			res.SnapshotProperties = n
			snapshotSideAppliedEarly = true
		}
	}

	plan, perr := planWALReplay(wlog, haveManifest, &loaded.Manifest)
	if perr != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		return res, perr
	}
	defer plan.close()
	if plan.src != nil {
		walRes, walErr := replayWALInto(ctx, plan.src, g, codec, wcodec, maxTxnOps, cAcc, iAcc, touched, plan.redo, plan.schemaBelowRedo, loaded.Mapper.Next, legacy)
		// The node facets the SUFFIX touched. In a checkpointed directory the WAL
		// replayed IS the suffix above the redo position, so this is exactly what
		// a caller needs to decide whether a snapshot index payload still
		// describes the graph. Where the whole log is replayed it only WIDENS the
		// sets and so makes the hydration test more conservative, never wrong.
		res.WALTouchedNodeLabels = touched.sortedLabels()
		res.WALTouchedNodePropertyKeys = touched.sortedKeys()
		res.WALOps = walRes.WALOps
		res.TailErr = walRes.TailErr
		res.WALEnd, res.WALLastFramePos = walRes.WALTailOffset, -1
		if segmented {
			res.WALTailSegment, res.WALTailSegmentOffset = wlog.TailSegment()
			res.WALLastFramePos = wlog.LastFramePos()
			res.TailErr = plan.checkReachesEnd(res.TailErr, res.WALEnd)
		}
		res.MaxTxnSeq = walRes.MaxTxnSeq
		// MAXIMUM, not assignment: the snapshot's captured instant was already
		// seeded above, and the derived floor is the maximum over EVERYTHING
		// durable. Assigning here would discard the image's instant whenever the
		// surviving WAL suffix is older than the snapshot — which is the ordinary
		// state of a freshly checkpointed directory, where the suffix is empty.
		if walRes.MaxCommitTS > res.MaxCommitTS {
			res.MaxCommitTS = walRes.MaxCommitTS
		}
		if walErr != nil {
			// The only non-nil walErr is a ctx cancellation surfaced mid-replay;
			// it is returned with the partially-recovered Result, exactly as the
			// inline loop did before the extraction.
			metrics.IncCounter("store.recovery.openCodec.errors", 1)
			return res, walErr
		}
	}

	// Finalise the recovered constraint set: the snapshot's durable
	// constraints reconciled with the WAL-replayed CREATE/DROP CONSTRAINT ops.
	// Runs whether or not a WAL was present so a snapshot-only directory still
	// surfaces its constraints.
	res.Constraints = cAcc.snapshot()

	// Re-seed the graph's store-direct constraint count from the recovered set
	// so a txn.Store-direct embedder (one that never wires a cypher engine, so
	// nothing calls SetActiveConstraintCount) keeps Graph.HasConstraints true
	// across the restart. Without this, the first checkpoint after a
	// store-direct restart would judge its snapshot self-sufficient and discard
	// the constraint frames a second time (#1756). The engine path overwrites
	// its own constraintActive on open via syncConstraintCount, and the two
	// counters are independent, so this is safe whether or not an engine is
	// later wired in.
	for i := range res.Constraints {
		g.AddStoreConstraintTyped(uint8(res.Constraints[i].Kind), res.Constraints[i].Label, res.Constraints[i].Property, res.Constraints[i].PropertyType)
	}

	// Finalise the recovered index definitions: the snapshot's durable index
	// defs reconciled with the WAL-replayed CREATE/DROP INDEX ops.
	res.Indexes = iAcc.snapshot()

	// Re-seed the graph's store-direct index count from the recovered set so a
	// txn.Store-direct embedder (one that never wires a cypher engine, so
	// nothing calls SetActiveIndexCount) keeps Graph.HasIndexes true across the
	// restart. Without this, the first checkpoint after a store-direct restart
	// would judge its snapshot self-sufficient and discard the index frames a
	// second time (#1755). The engine path overwrites its own indexActive on
	// open via syncIndexCount and clears this store-direct count via
	// ClearStoreIndexes, and the two counters are independent, so this is safe
	// whether or not an engine is later wired in. It mirrors the constraint
	// re-seed above.
	for i := range res.Indexes {
		g.AddStoreIndex(res.Indexes[i].Name)
	}

	// RESTORE THE MVCC CLOCK (rmp #2309). The clock is process-local and starts at
	// zero on every open, so without this a reopened graph re-mints instants a
	// previous process already published AND made durable — the next commit would
	// land at 1, at or below timestamps already in the file, and a reader could
	// find a version that is simultaneously in its past and its future.
	//
	// It is DERIVED from what the durable record actually says, and RATCHETED
	// rather than trusted: no counter is persisted, which is what InnoDB and
	// Memgraph both concluded after removing theirs. +1 because a timestamp that
	// reached the file is SPENT even if the crash landed between its fsync and its
	// visibility publish — that transaction is committed, since the fsync returned,
	// so the floor must sit ABOVE it and never re-mint it.
	//
	// Done HERE rather than left to the embedder, deliberately. [Options.ResumeTxnSeq]
	// is the same shape one layer down and NO production caller wires it — it is set
	// only in its own tests. A restoration that every reopen path must remember is
	// one some reopen path will forget, and the failure is silent: writes keep
	// succeeding at instants that collide with durable ones.
	//
	// The snapshot's own instant is C4's (rmp #2310) to fold in; this covers what
	// the WAL carries, which is every transaction since the last checkpoint.
	if res.MaxCommitTS > 0 {
		g.RestoreMVCCClock(res.MaxCommitTS + 1)
	}

	// Mapper-less (v2) path only: apply snapshot-side labels after the WAL
	// is fully applied so the mapper has every node interned that the WAL
	// referenced. Snapshot label records whose NodeIDs the mapper cannot
	// resolve are dropped (with metric) by ApplyLabelsToGraph, not surfaced
	// as an error: this keeps recovery resilient against snapshot-without-
	// WAL flows. The self-sufficient path applied these BEFORE WAL replay
	// (snapshotSideAppliedEarly), so it is skipped here.
	if haveSnapLabels && !snapshotSideAppliedEarly {
		if err := snapshot.ApplyLabelsToGraph(g, snapLabels); err != nil {
			metrics.IncCounter("store.recovery.openCodec.errors", 1)
			return res, fmt.Errorf("recovery: apply snapshot labels: %w", err)
		}
		res.SnapshotLabels = len(snapLabels.NodeLabels) + len(snapLabels.EdgeLabels)
	}
	// Apply snapshot-side properties after labels for symmetry with
	// the write order. Resilient skip-on-unresolved semantics mirror
	// the labels apply path.
	//
	// Per-handle edge metadata on the mapper-less (v2) path: applied after the
	// WAL replay so the mapper has interned every node the snapshot records.
	// The handle-keyed stores are NodeID-keyed and do not require the edge to
	// be present, so this is safe even when the v2 CSR carried no handle
	// column. The self-sufficient path applied both before WAL replay
	// (snapshotSideAppliedEarly), so they are skipped here.
	if haveManifest && !snapshotSideAppliedEarly {
		n, err := restoreSnapshotStreams(g, &loaded, legacy)
		if err != nil {
			metrics.IncCounter("store.recovery.openCodec.errors", 1)
			return Result[N, W]{Graph: lpg.New[N, W](defaultRecoveryConfig())}, err
		}
		res.SnapshotProperties = n
	}
	// SECONDARY INDEXES ARE REPORTED, NEVER LOADED (rmp #2490).
	//
	// What stood here called a loader that fed each payload into
	// g.IndexManager(). It could not work and never did: recovery constructs g
	// itself (lpg.New above) and nothing in this package calls SetIndexManager,
	// so g.IndexManager() was always nil and the loader returned 0 at its first
	// guard. Result.SnapshotIndexes was therefore provably always 0.
	//
	// It could not be repaired in place either, because WAL replay cannot
	// maintain a registered index — see index_payloads.go for the full argument
	// — so an index registered here would be frozen at the snapshot instant
	// while remaining seekable by the planner: silent wrong answers rather than a
	// missed optimisation. Keeping a dead call that would be WRONG if it ever
	// fired is worse than removing it.
	//
	// So classify the payloads and let the engine, which owns the index bindings
	// and the name-to-(label, property) mapping, decide per index whether to
	// hydrate or rebuild.
	res.SnapshotSelfSufficient = snapshotSideAppliedEarly
	if len(snapIndexes) > 0 {
		res.SnapshotIndexPayloads, res.SnapshotIndexes =
			classifyIndexPayloads(snapIndexes, indexImageReason(
				snapshotSideAppliedEarly, loaded.Manifest.IndexesCommitTS, loaded.Manifest.IndexBuilderEpoch))
	}
	// Fail-stop on genuine corruption: a CRC mismatch, bad magic,
	// unsupported frame/record version, or oversized length inside an
	// already-durable frame means the WAL is damaged, not merely
	// crash-truncated. Surface it as the function error (the committed
	// prefix stays in res.Graph for diagnostics) so no caller can silently
	// append onto the corruption and drop every op past the bad frame. A
	// benign torn tail ([wal.ErrTornFrame]) and a CRC-valid-but-unparseable
	// trailing frame are NOT corruption and return success — the normal
	// crash-after-fsync recovery case (see [tailErrIsCorruption]).
	//
	// The gate is [tailErrIsOpenFatal], NOT tailErrIsCorruption: since rmp #2794
	// the two differ by exactly one sentinel. [ErrCommittedTxnCorruptOp] is
	// classified not-clean — res.IsClean() is false and the detection site
	// already counted and logged the loss — but still opens, because the
	// discarded suffix is irrecoverable and refusing the open would buy no
	// repair. That trade-off is a recorded decision; it is argued in full on
	// [tailErrIsCorruption].
	if tailErrIsOpenFatal(res.TailErr) {
		metrics.IncCounter("store.recovery.openCodec.corruptTail", 1)
		return res, res.TailErr
	}
	// FOLD A LEGACY UNDIRECTED GRAPH (rmp #3072), replayed with both directions
	// of every edge intact, to one relationship per edge — before anything is
	// written to dir, so a refusal leaves the store exactly as it was found.
	if err := foldLegacyStore(g, legacy); err != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		return res, fmt.Errorf("recovery: legacy store migration: %w", err)
	}
	// GIVE A PRE-MARKER STORE ITS CONTROL RECORD (rmp #3002). A store whose WAL
	// prefix was truncated before the marker existed has no marker, so losing
	// its snapshot later would be indistinguishable from a store that never
	// checkpointed. A self-sufficient snapshot is what a truncation requires and
	// what a checkpoint publishes before truncating, so the first recovery that
	// loads one writes the marker if it is absent; from then on the store's
	// history requires a snapshot, as PostgreSQL's pg_control names the
	// checkpoint recovery must find. The accepted consequence is that such a
	// store whose WAL happens to be complete is also refused if the snapshot is
	// lost. Written only on a CLEAN recovery, so a refused directory, and one
	// opened read-only after an unclean recovery (store.Options.AllowUnclean),
	// is left byte-for-byte as recovery found it; a failure to write it fails the
	// open, because the record is what makes a later snapshot loss detectable.
	//
	// A segmented store records the same fact in its control file, so it never
	// needs the marker.
	if err := ensurePrefixMarker(fsys, walPath, !segmented && res.SnapshotSelfSufficient && res.IsClean()); err != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		return res, err
	}
	// CHECKPOINT A MIGRATED LEGACY STORE (rmp #3072) before any caller can write
	// to it, so no transaction under the new semantics ever lands in a WAL above
	// a legacy snapshot. A failure fails the open and leaves the legacy state as
	// it was, so the next open repeats the migration.
	if err := migrateLegacyStore(fsys, dir, legacy, res.IsClean(), legacyCheckpoint[N, W]{
		g: g, codec: codec, wcodec: wcodec, constraints: res.Constraints, indexes: res.Indexes,
	}); err != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		return res, err
	}
	// FINISH AN INTERRUPTED EDGE-PROPERTY FORMAT MIGRATION (rmp #3138): a
	// current-format snapshot beside a version-1 control file.
	if err := finishFormatMigration(fsys, dir, finishFormat, res.IsClean()); err != nil {
		metrics.IncCounter("store.recovery.openCodec.errors", 1)
		return res, err
	}
	return res, nil
}

// restoreSnapshotStreams applies the snapshot's properties and then its
// per-handle edge metadata to g, streaming properties.bin and edgehandles.bin
// from the snapshot directory when loaded came from the streamed loader
// (internal/snaprestore, rmp #3134), and returns the number of property
// records applied. A snapshot without either component applies nothing.
//
// A streamed component's CRC32C is known only after its last record has been
// applied, so on ANY error g holds a partial, possibly corrupt restore: the
// caller must discard g and return the empty diagnostic graph, never res.Graph,
// so the open fails with nothing returned or published — the outcome
// snapshot.LoadSnapshotFull gave by rejecting the file before any apply. A
// corrupt component is reported as a snapshot-open failure wrapping
// snapshot.ErrCorrupted, as that loader reported it; so is a listed component
// that cannot be opened (snaprestore.ErrOpen).
//
// A version-6 snapshot restores its edge records onto the handle-less slots
// only (rmp #3138). For a store written before that task (legacy.compat
// non-nil) the restore seeds the compatibility replay's record bits from
// edgehandles.bin, feeds the per-pair shadow of a legacy undirected store, and
// counts the pairs that mix slots with and without a record (condition C4 of
// the design); [migrateLegacyStore] logs the counts once the migration is
// durable.
func restoreSnapshotStreams[N comparable, W any](g *lpg.Graph[N, W], loaded *snapshot.LoadedSnapshot, legacy *legacyReplay) (int, error) {
	popts := snaprestore.PropertyRestoreOptions{
		HandlelessEdges: loaded.Manifest.Version >= snapshot.ManifestVersionSlotProps,
		MintedAbove:     maxHandleOf(loaded.CSR.Handles),
	}
	var hopts snaprestore.EdgeHandleRestoreOptions
	c := legacy.compatState()
	if c != nil {
		hopts.CountMixedPairs = true
		hopts.ObserveHandle = func(src, _ graph.NodeID, handle uint64) { c.set(src, handle) }
		if c.pairProps != nil {
			popts.ObserveEdge = c.observePairProperty
		}
	}
	n, err := snaprestore.RestoreProperties(g, loaded, popts)
	if err != nil {
		if snapshotOpenFailure(err) {
			return 0, fmt.Errorf("recovery: snapshot open: %w", err)
		}
		return 0, fmt.Errorf("recovery: apply snapshot properties: %w", err)
	}
	stats, err := snaprestore.RestoreEdgeHandles(g, loaded, hopts)
	if c != nil {
		c.mixedPairs, c.slotMissing = stats.MixedPairs, stats.SlotMissing
		if stats.MixedPairs > 0 {
			metrics.IncCounter("store.recovery.preAMigration.mixedPairs", uint64(stats.MixedPairs))
		}
	}
	if err != nil {
		if snapshotOpenFailure(err) {
			return 0, fmt.Errorf("recovery: snapshot open: %w", err)
		}
		return 0, fmt.Errorf("recovery: apply snapshot edge handles: %w", err)
	}
	return n, nil
}

// snapshotOpenFailure reports whether err from a streamed restore is a failure
// of the snapshot itself — a corrupt component, or one the manifest lists that
// cannot be opened (rmp #3143 F5) — rather than the graph refusing a write.
func snapshotOpenFailure(err error) bool {
	return errors.Is(err, snapshot.ErrCorrupted) || errors.Is(err, snaprestore.ErrOpen)
}

// ensurePrefixMarker makes the WAL prefix marker for walPath durable when due
// (a clean recovery that loaded a self-sufficient snapshot) and absent, and
// does nothing otherwise (rmp #3002). See the call site in [openCodec] for why
// recovery writes it.
func ensurePrefixMarker(fsys recoveryFS, walPath string, due bool) error {
	if !due {
		return nil
	}
	_, err := fsys.Stat(wal.PrefixTruncatedMarkerPath(walPath))
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("recovery: probe WAL prefix marker: %w", err)
	}
	if err := fsys.WritePrefixMarker(walPath); err != nil {
		return fmt.Errorf("recovery: write WAL prefix marker: %w", err)
	}
	metrics.IncCounter("store.recovery.openCodec.prefixMarkerWritten", 1)
	return nil
}

// ReplayResult reports what a single WAL-replay pass consumed and recovered. It
// is the [ReplayWAL] analogue of the WAL-tail fields on [Result]: WALOps counts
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
// [ReplayWAL] never returns a corruption stop reason as its function error — the
// only non-nil error it reports is a ctx cancellation — so on this core IsClean
// is the ONLY signal that replay did not complete. That is what makes it the
// path rmp #2794 was filed against: the corrupt-op-inside-a-committed-transaction
// case reported clean, so a caller checking both the error and IsClean saw
// nothing at all.
func (r *ReplayResult) IsClean() bool { return !tailErrIsCorruption(r.TailErr) }

// ReplayWAL replays the v2/v3 transaction-encoded frames of r into g and reports
// the outcome in a [ReplayResult]. It is the single, reusable durability-replay
// core: [Open] / [OpenCtx] drive it through the in-package [openCodec] path
// (over the OS WAL file), and the deterministic simulation harness drives the
// identical logic over an in-memory WAL byte image, so production and simulation
// share ONE code path for the durability-critical replay semantics (atomicity
// TxnSeq-suffix filter, per-transaction op cap, corruption fail-stop).
//
// r is an already-positioned [wal.Reader] (built by [wal.OpenReader] over an OS
// file, or by [wal.NewReader] over any [io.Reader] — e.g. an in-memory handle);
// ReplayWAL neither opens nor closes it. codec decodes endpoint identifiers and
// must be non-nil; wcodec mirrors the producer store (nil for a codec-only
// store, non-nil for a weight-codec store). maxTxnOps follows the [Options]
// convention as already resolved by [resolveRecoveryMaxTxnOps]: 0 means "no
// cap", any positive value is the verbatim per-transaction op cap.
//
// The replay is the exact dual of [store/txn.Tx.Commit]: every op that reached a
// durable [txn.OpCommit] marker is applied as an atomic unit; an un-marked tail
// (an interrupted final transaction) and the orphaned prefix of a prior
// transaction whose marker was never written are both discarded. A benign torn
// or CRC-valid-but-unparseable tail leaves [ReplayResult.TailErr] benign and
// [ReplayResult.IsClean] true; genuine corruption inside an already-durable
// frame is surfaced via TailErr and reported not-clean. A ctx cancellation
// observed mid-replay (checked every 4096 ops) is returned as the function error
// alongside the partial [ReplayResult].
//
// "Reported not-clean" includes the case an op inside an ALREADY-COMMITTED
// transaction cannot be decoded and applied: TailErr wraps
// [ErrCommittedTxnCorruptOp], IsClean is false, the
// store.recovery.openCodec.committedTxnCorruptOp counter is incremented, and a
// structured warning naming the frame and the transaction is logged. That
// transaction, and every transaction after it, are discarded irrecoverably even
// though each commit was acknowledged — so the report is the only trace the loss
// leaves, and it must not be ignored. Until rmp #2794 the stop reason was a
// plain error that the classifier read as benign, so this exact case reported
// CLEAN.
//
// ReplayWAL does NOT apply the snapshot side (labels, properties, mapper,
// tombstones, indexes) — that orchestration is [openCodec]'s job. A caller that
// only needs WAL-tail recovery (the simulator's WAL-only path) constructs the
// graph itself, calls ReplayWAL, and re-registers [ReplayResult.Constraints] /
// [ReplayResult.Indexes] as it sees fit.
func ReplayWAL[N comparable, W any](
	ctx context.Context,
	r wal.FrameSource,
	g *lpg.Graph[N, W],
	codec txn.Codec[N],
	wcodec txn.WeightCodec[W],
	maxTxnOps int,
) (ReplayResult, error) {
	cAcc := newConstraintSet()
	iAcc := newIndexSet()
	touched := newTouchSet()
	var res ReplayResult
	var err error
	if log, ok := r.(*wal.Log); ok {
		res, err = replayLogWithoutSnapshot(ctx, log, g, codec, wcodec, maxTxnOps, cAcc, iAcc, touched)
	} else {
		res, err = replayWALInto(ctx, r, g, codec, wcodec, maxTxnOps, cAcc, iAcc, touched, -1, false, nil, nil)
	}
	res.Constraints = cAcc.snapshot()
	res.Indexes = iAcc.snapshot()
	res.WALTouchedNodeLabels = touched.sortedLabels()
	res.WALTouchedNodePropertyKeys = touched.sortedKeys()
	// RESTORE THE MVCC CLOCK, exactly as the snapshot+WAL core does (rmp #2309;
	// see the RestoreMVCCClock call in openCodec for the full reasoning). This
	// core reconstructs a graph from a WAL alone, so it owns the same obligation:
	// the clock is process-local and starts at zero, and a graph handed back
	// without the floor re-mints instants a previous process already published
	// AND made durable.
	//
	// It is done HERE and not left to the caller for the reason rmp #2522
	// established for the sibling sequence counter: a restoration every reopen
	// path must remember is one some reopen path will forget, and the failure is
	// silent. The one caller that had it right — the simulation harness — was
	// carrying a hand-copied duplicate of this exact three lines.
	//
	// Unconditional on err: the only non-nil err is a ctx cancellation observed
	// mid-replay, and the instants already replayed are spent whether or not the
	// pass finished. RestoreMVCCClock RAISES ONLY, so applying it to a partial
	// replay can never lower a floor another path established.
	if res.MaxCommitTS > 0 {
		g.RestoreMVCCClock(res.MaxCommitTS + 1)
	}
	return res, err
}

// replayWALInto is the shared core driven both by [openCodec] (which supplies
// its own snapshot-seeded accumulators so a checkpoint-truncated constraint
// survives) and by [ReplayWAL] (which supplies fresh accumulators). It is a
// pure extraction of the loop that previously lived inline in [openCodec]: the
// per-frame decode, the v3 in-flight buffering with the per-transaction op cap,
// the TxnSeq-suffix atomicity filter, the v2 self-committing apply, and the
// tail-offset / tail-error capture are all byte-for-byte the prior behaviour.
//
// It populates only the WAL-tail fields of the returned [ReplayResult]
// (WALOps / TailErr / WALTailOffset); the Constraints / Indexes slices are left
// nil here because openCodec reads them off its own accumulators after the
// snapshot reconciliation and ReplayWAL snapshots the fresh ones it owns. The
// returned error is non-nil only for a ctx cancellation observed mid-replay.
//
// redo is the snapshot's redo position R, or -1 for none. A [wal.PositionedVersion]-or-later
// frame below R is validated but not applied: its sequence and commit timestamp
// still count, but no graph op below R is applied, because the snapshot already
// holds its effect. When schemaBelowRedo is set the schema DDL of a transaction
// committed below R is still accumulated, for a snapshot that may lack
// constraints.bin or indexdefs.bin and so still relies on those frames.
// No frame starting at R while the log goes past it is
// [ErrRedoPointNotFrameBoundary]; a transaction with ops below R and its marker
// at or above R is [ErrRedoPointMidTransaction].
func replayWALInto[N comparable, W any](
	ctx context.Context,
	r wal.FrameSource,
	g *lpg.Graph[N, W],
	codec txn.Codec[N],
	wcodec txn.WeightCodec[W],
	maxTxnOps int,
	cAcc *constraintSet,
	iAcc *indexSet,
	touched *touchSet,
	redo int64,
	schemaBelowRedo bool,
	idBase *[graph.MapperShards]uint64,
	legacy *legacyReplay,
) (ReplayResult, error) {
	acceptV4 := replayAcceptsV4(ctx)
	var res ReplayResult
	// WAL v2 step 4: the node id marks the log's reservations and clean-close
	// records name, applied to the mapper once the replay ends, whatever ends it.
	ids := newIDReplay(g.AdjList().Mapper(), idBase)
	defer ids.apply(g.AdjList().Mapper())
	// crossed reports that a frame at or above redo has been read; belowPending
	// counts the buffered ops read below redo at that moment.
	crossed, belowPending := redo < 0, 0
	// Bracket the whole replay in ONE adjacency commit window (task #1526): WAL
	// recovery is single-threaded with no concurrent reader and no concurrent
	// PinSnapshot, so it is the sanctioned exclusive-build mode. Within the
	// window each shard's slot array is cloned once on first touch and mutated
	// in place thereafter, restoring the pre-COW write cost (O(shards touched)
	// instead of O(ops)) for the dominant bulk-rebuild path. EndCommit freezes
	// the builders before the graph is returned to the caller.
	g.AdjList().BeginExclusiveBuild()
	defer g.AdjList().EndExclusiveBuild()
	// pending buffers the ops of an in-flight v3 transaction until its
	// OpCommit marker is read. The store serialises commits (single
	// writer), so a transaction's frames are contiguous and never
	// interleave with another's; an un-marked tail at end of input is
	// an incomplete transaction and is discarded for atomicity (F1).
	// The buffer may also hold the orphaned ops of a PRIOR transaction
	// whose OpCommit was never written (its commit failed between the
	// data frames and the marker, and the WAL kept growing); those are
	// discarded on the next marker by the TxnSeq suffix filter below,
	// never merged into the committed transaction.
	var pending []Op
	// frameIdx is the 1-based ordinal of the frame currently being processed. It
	// exists only so the rmp #2794 diagnostic can NAME the frame replay stopped
	// at: a byte offset is not available mid-iteration (the reader publishes
	// [wal.Reader.TailOffset] when iteration ends), and an ordinal is what a WAL
	// dump counts, so it is the coordinate an operator can act on.
	frameIdx := 0
	for f := range r.Frames() {
		frameIdx++
		if res.WALOps&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return res, err
			}
		}
		if !crossed && f.Version >= wal.PositionedVersion && int64(f.Pos) >= redo { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			if int64(f.Pos) > redo { //nolint:gosec // G115: as above
				res.TailErr = fmt.Errorf("%w: redo position %d, next frame at %d", ErrRedoPointNotFrameBoundary, redo, f.Pos)
				break
			}
			crossed, belowPending = true, len(pending)
		}
		op, derr := decodeWith(f.Payload, acceptV4)
		if derr != nil {
			res.TailErr = derr
			break
		}
		op.LegacyTags = f.Version < walTemporalKindVersion
		if op.Version == wal.ControlRecordTag {
			switch byte(op.Kind) {
			case wal.CtlReserveIDs:
				shard, limit, _, _ := wal.DecodeReserveIDs(op.Body)
				ids.reserve(int(shard), limit)
			case wal.CtlNextIDsExact:
				next, _, _ := wal.DecodeNextIDsExact(op.Body)
				ids.exact(&next, crossed)
			default:
				// The legacy seal: no op follows it in the legacy file, so ops
				// still buffered are orphans of a transaction that never committed.
				pending, belowPending = pending[:0], 0
			}
			continue
		}
		if op.Version == txn.OpRecordV3 {
			// Track the highest sequence any v3 frame carries, INCLUDING frames
			// this replay goes on to discard as orphaned and frames of an
			// incomplete tail transaction. A sequence that was minted is spent:
			// re-minting it after a reopen would put two different transactions
			// under one number in one WAL, which is exactly the ambiguity
			// [Result.MaxTxnSeq] exists to prevent. See rmp #2302.
			if op.TxnSeq > res.MaxTxnSeq {
				res.MaxTxnSeq = op.TxnSeq
			}
			// The MVCC instant, tracked for the same reason and with the same
			// breadth: a timestamp that reached the file is SPENT, whether or not
			// this replay goes on to apply the transaction carrying it, and whether
			// or not it was ever made visible before the crash (rmp #2309).
			if ts, ok := op.CommitTS(); ok && ts > res.MaxCommitTS {
				res.MaxCommitTS = ts
			}
			if op.Kind != txn.OpCommit {
				// Bound the in-flight transaction buffer: stop the instant
				// the buffered op count would exceed the cap, BEFORE
				// appending (and before copying another op body), so a
				// marker-less run — a legitimately huge transaction OR a
				// crafted/corrupt valid-CRC tail — can never drive recovery
				// to allocate proportionally to the run. Fail-stop, like the
				// other genuine-corruption sentinels (tailErrIsCorruption).
				if maxTxnOps > 0 && len(pending) >= maxTxnOps {
					metrics.IncCounter("store.recovery.openCodec.txnTooLarge", 1)
					res.TailErr = fmt.Errorf("%w: buffered %d ops with no commit marker (cap %d)",
						ErrTransactionTooLarge, len(pending), maxTxnOps)
					break
				}
				pending = append(pending, op)
				continue
			}
			// Durable transaction boundary: apply the buffered ops as a
			// unit. A crash that tore the batch never reaches a marker
			// with a partial set — the marker is the last frame written.
			//
			// Atomicity guard: a marker commits ONLY the ops carrying
			// its own TxnSeq. The buffer may still hold ops from a prior
			// transaction whose marker was never written (commit failed
			// after the data frames, before the OpCommit); flushing them
			// here would resurrect an aborted transaction fused into
			// this one. Commits are serialised, so the committed ops are
			// a contiguous suffix of the buffer: discard the orphaned
			// prefix whose TxnSeq does not match the marker's.
			commitSeq := op.TxnSeq
			start := 0
			for start < len(pending) && pending[start].TxnSeq != commitSeq {
				start++
			}
			if start > 0 {
				metrics.IncCounter("store.recovery.openCodec.orphanedOps", uint64(start))
			}
			committed := pending[start:]
			if !crossed {
				// Below the redo position: the snapshot holds this transaction's
				// graph effect; only its schema DDL is accumulated.
				if schemaBelowRedo && !accumulateSchemaOnly(committed, cAcc, iAcc) {
					res.TailErr = fmt.Errorf("%w: txn seq %d below the snapshot redo position at WAL frame %d",
						ErrCommittedTxnCorruptOp, commitSeq, frameIdx)
					pending = pending[:0]
					break
				}
				pending = pending[:0]
				continue
			}
			if start < belowPending {
				res.TailErr = fmt.Errorf("%w: txn seq %d at WAL frame %d", ErrRedoPointMidTransaction, commitSeq, frameIdx)
				pending = pending[:0]
				break
			}
			belowPending = 0
			// WAL v2 step 3: a marker that carries an id annex binds every created
			// key to its exact id before the ops replay, under the strict rule.
			annexed, annexErr := replayCommitAnnex(g, committed, op.Body, codec, ids.check)
			if annexErr != nil {
				metrics.IncCounter("store.recovery.openCodec.commitAnnex", 1)
				res.TailErr = fmt.Errorf("%w (txn seq %d, WAL frame %d)", annexErr, commitSeq, frameIdx)
				pending = pending[:0]
				break
			}
			failedIdx := -1
			for i := 0; i < len(committed); i++ {
				if i+1 < len(committed) {
					// An OpAddEdgeH and the OpSetEdgeLabelByHandle of the
					// same relationship replay as one typed append (rmp #3305).
					if fused, ok := applyFusedTypedEdge(g, &committed[i], &committed[i+1], codec, wcodec, legacy); fused {
						if !ok {
							failedIdx = i
							break
						}
						res.WALOps += 2
						i++
						continue
					}
				}
				if !applyOrAccumulate(g, &committed[i], codec, wcodec, cAcc, iAcc, touched, legacy) {
					failedIdx = i
					break
				}
				res.WALOps++
			}
			// Read what the diagnostic needs BEFORE the buffer is reset: the
			// truncation below only changes pending's length, but reading through
			// a slice whose header has already been rewound is the kind of aliasing
			// a later edit breaks silently.
			txnOps := len(committed)
			var failedKind txn.OpKind
			if failedIdx >= 0 {
				failedKind = committed[failedIdx].Kind
			}
			if failedIdx < 0 {
				annexed.settle(g)
			} else {
				withdrawAnnex(g, annexed, committed[:failedIdx], codec)
			}
			pending = pending[:0]
			if failedIdx >= 0 {
				// An op inside an ALREADY-COMMITTED transaction cannot be applied.
				// Replay stops here, so this transaction and every transaction
				// after it are discarded even though each commit was
				// acknowledged, and those ops are irrecoverable.
				//
				// Until rmp #2794 this was a plain errors.New: [tailErrIsCorruption]
				// fell to its default arm, called the state benign, and let
				// [Result.IsClean] report TRUE while a whole WAL suffix of
				// acknowledged transactions was gone — no counter, no log line, no
				// error. The store still opens (the recorded decision; see
				// [tailErrIsCorruption]), but the loss is now classified not-clean,
				// counted, and named in the log so it is diagnosable in production.
				res.TailErr = fmt.Errorf(
					"%w: txn seq %d, op %d of %d (kind %d) at WAL frame %d; this transaction and every transaction after it are discarded",
					ErrCommittedTxnCorruptOp, commitSeq, failedIdx+1, txnOps, failedKind, frameIdx)
				metrics.IncCounter("store.recovery.openCodec.committedTxnCorruptOp", 1)
				// frameIdx names the OpCommit marker — the frame replay stopped
				// at; the offending data frame is the (failedIdx+1)-th frame of
				// this transaction, which txn_op_index gives. op_kind is the
				// on-disk [txn.OpKind] tag, as a WAL dump shows it.
				slog.Default().Warn(
					"recovery: undecodable op inside an already-committed transaction; this transaction and every transaction after it were discarded",
					slog.Uint64("txn_seq", commitSeq),
					slog.Int("wal_frame", frameIdx),
					slog.Int("txn_op_index", failedIdx+1),
					slog.Int("txn_ops", txnOps),
					slog.Uint64("op_kind", uint64(failedKind)),
					slog.Int("wal_ops_applied", res.WALOps),
					slog.Any("reason", res.TailErr),
				)
				break
			}
			continue
		}
		// v2 frame: self-committing (one frame is one transaction). v1
		// frames never reach here — Decode rejects them upstream with
		// ErrUnsupportedRecordVersion.
		if !crossed {
			if schemaBelowRedo && !accumulateSchemaOnly([]Op{op}, cAcc, iAcc) {
				res.TailErr = errors.New("recovery: v2 frame is not decodable through the supplied codec")
				break
			}
			continue
		}
		if !applyOrAccumulate(g, &op, codec, wcodec, cAcc, iAcc, touched, legacy) {
			// A malformed v2 body (truncated endpoints, missing or
			// overflowing trailing label/key length) failed to decode
			// through the codec; stop replay so callers see the cut-off
			// boundary deterministically.
			res.TailErr = errors.New("recovery: v2 frame is not decodable through the supplied codec")
			break
		}
		res.WALOps++
	}
	if tErr := r.TailError(); tErr != nil {
		res.TailErr = tErr
	}
	res.WALTailOffset = r.TailOffset()
	return res, nil
}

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

// applyOrAccumulate routes a decoded op either to the constraint accumulator
// cs (when it is a schema-DDL op, which mutates no graph state) or to the
// graph via [applyOpCodec] (every mutation op). It returns true when the op
// was handled and false only when the op's body is torn/undecodable, so the
// caller surfaces the same cut-off boundary it would for any other undecodable
// trailing op. Constraint ops are surfaced via [Result.Constraints] rather than
// applied to g because a constraint definition is engine schema, not graph
// topology.
func applyOrAccumulate[N comparable, W any](
	g *lpg.Graph[N, W],
	op *Op,
	codec txn.Codec[N],
	wcodec txn.WeightCodec[W],
	cs *constraintSet,
	is *indexSet,
	touched *touchSet,
	legacy *legacyReplay,
) bool {
	if isConstraint, ok := accumulateConstraintOp(cs, op); isConstraint {
		return ok
	}
	if isIdx, ok := accumulateIndexOp(is, op); isIdx {
		return ok
	}
	return applyOpCodec(g, op, codec, wcodec, touched, legacy)
}

// applyOpCodec applies a decoded op into g via codec. It returns
// true if the op was applied. It returns false for any op whose
// [Op.Version] is not a typed tag ([txn.OpRecordV2] / [txn.OpRecordV3])
// and for a typed frame whose codec-encoded body cannot be walked
// (truncated endpoints, missing or overflowing trailing label/key
// length); the surrounding replay loop surfaces such a frame as a tail
// error so callers see the cut-off boundary deterministically. Legacy
// v1 frames never reach here — [Decode] rejects them with
// [ErrUnsupportedRecordVersion] before apply.
//
// When wcodec is non-nil and the op is [txn.OpAddEdgeWeighted], the
// typed weight payload between codec.dst and the trailing label is
// decoded and applied to the graph. When wcodec is nil and the op is
// [txn.OpAddEdgeWeighted], the weight payload cannot be decoded: the
// op is NOT applied, the `store.recovery.applyOp.fallbackZeroWeight`
// counter is incremented (the name predates this behaviour; no zero
// weight is applied), and false is returned. Inside a committed v3
// transaction the replay loop then raises [ErrCommittedTxnCorruptOp]
// and stops, so that transaction and every transaction after it in the
// WAL are discarded; [Open] still returns a nil error and
// [Result.IsClean] reports false.
//
// It also returns false when the graph REFUSES a decoded op — every mutation
// whose lpg.Graph primitive can fail (node add, node label, node property, edge
// add, and the edge-property ops, by pair and by handle) is checked, a
// per-op `store.recovery.applyOp.*Errors` counter is incremented, and replay
// fail-stops. A refusal is not a torn frame: it means an already-durable,
// already-acknowledged write cannot be reconstructed (a caller-installed
// [lpg.Graph.SetValidator] rejecting it is the reachable case, since ReplayWAL
// takes a caller-supplied graph), and applying the rest of the transaction on
// top of the missing write would publish a state no committed transaction ever
// produced. Silently dropping it instead is the rmp #2707 defect.
//
// touched, when non-nil, accumulates the NODE labels and NODE property keys this
// op writes, so recovery can report which secondary indexes the replayed WAL
// could have invalidated (rmp #2490). A nil touched disables the accounting
// entirely and is what a caller that only wants the graph state passes; see
// [touchSet] for which op kinds contribute and why the rest are index-neutral.
//
// The Op is taken by pointer to keep the inner recovery loop
// allocation-free; the function does not mutate op.
//
// recovery: per-frame walk through codec, optional weight codec, trailing label/key, and property value
func applyOpCodec[N comparable, W any](
	g *lpg.Graph[N, W],
	op *Op,
	codec txn.Codec[N],
	wcodec txn.WeightCodec[W],
	touched *touchSet,
	legacy *legacyReplay,
) bool {
	// v2 and v3 frames share the same codec-encoded body; v3 differs only
	// in the envelope header (txnSeq) which Decode already stripped into
	// Op.Body. Any other version (e.g. a zero-value Op) is not invertible
	// through a typed codec and is rejected defensively; legacy v1 frames
	// are already rejected upstream by Decode.
	if op.Version != txn.OpRecordV2 && op.Version != txn.OpRecordV3 {
		return false
	}
	src, dst, rest, skip, err := decodeEndpoints(g, op, codec, legacy)
	if err != nil {
		return false
	}
	if skip {
		// The legacy simple-graph engine ignored this insertion, but it had
		// already drawn the edge handle.
		return reserveSkippedHandle(g, op.Kind, rest)
	}
	var removing []uint64
	mirror := legacy != nil && legacy.undirected
	if mirror && op.Kind == txn.OpRemoveEdge {
		removing = g.AppendEdgeHandles(src, dst, nil)
	}
	c := legacy.compatState()
	if c != nil {
		if done, ok := compatBefore(c, g, op.Kind, src, dst, rest, op.LegacyTags); done {
			return ok
		}
	}
	if !applyDecodedOp(g, op, src, dst, rest, wcodec, touched) {
		return false
	}
	ok := true
	if mirror {
		ok = mirrorLegacyEdgeOp(g, op.Kind, src, dst, rest, removing)
	}
	if c != nil && ok {
		compatAfter(c, g, op.Kind, src, dst, rest)
	}
	return ok
}

// applyDecodedOp applies op, whose endpoints src and dst [applyOpCodec] has
// already decoded and rest is the body after them. It reports false for a body
// that does not decode or a write the graph refuses.
func applyDecodedOp[N comparable, W any](
	g *lpg.Graph[N, W],
	op *Op,
	src, dst N,
	rest []byte,
	wcodec txn.WeightCodec[W],
	touched *touchSet,
) bool {
	var err error
	switch op.Kind {
	case txn.OpAddEdgeWeighted:
		var weight W
		if wcodec != nil {
			weight, rest, err = wcodec.Decode(rest)
			if err != nil {
				return false
			}
		} else {
			metrics.IncCounter("store.recovery.applyOp.fallbackZeroWeight", 1)
			return false
		}
		// consume trailing uint16 label (always 0 for AddEdge)
		if len(rest) < 2 {
			return false
		}
		if err := g.AddEdge(src, dst, weight); err != nil {
			metrics.IncCounter("store.recovery.applyOp.addEdgeErrors", 1)
			return false
		}

	case txn.OpAddEdge:
		// Validate the trailing uint16 label-length prefix. AddEdge does not
		// use the label, but a malformed length (claiming more bytes than remain)
		// indicates a corrupted frame and must not be applied.
		if len(rest) < 2 {
			return false
		}
		n := binary.LittleEndian.Uint16(rest)
		rest = rest[2:]
		if uint64(len(rest)) < uint64(n) {
			return false
		}
		var zero W
		if err := g.AddEdge(src, dst, zero); err != nil {
			metrics.IncCounter("store.recovery.applyOp.addEdgeErrors", 1)
			return false
		}

	case txn.OpSetNodeLabel, txn.OpRemoveNodeLabel, txn.OpSetEdgeLabel,
		txn.OpAddNode, txn.OpRemoveNode, txn.OpRemoveEdge:
		// All of these have uint16 label length + label bytes at this point.
		if len(rest) < 2 {
			return false
		}
		n := binary.LittleEndian.Uint16(rest)
		rest = rest[2:]
		if uint64(len(rest)) < uint64(n) {
			return false
		}
		label := string(rest[:n])
		switch op.Kind {
		case txn.OpAddNode:
			if err := g.AddNode(src); err != nil {
				metrics.IncCounter("store.recovery.applyOp.addNodeErrors", 1)
				return false
			}
		case txn.OpRemoveNode:
			// The removal already enumerates both facets in order to strip them,
			// so recording them for the index-staleness report (rmp #2490) is
			// free. A node a snapshot index payload holds under (L, P)
			// necessarily still carries L and P here — unless an earlier op in
			// this same replay already stripped them, and that op recorded them
			// itself.
			for _, lbl := range g.NodeLabels(src) {
				touched.addLabel(lbl)
				if err := g.RemoveNodeLabel(src, lbl); err != nil {
					metrics.IncCounter("store.recovery.applyOp.removeNodeLabelErrors", 1)
					return false
				}
			}
			for k := range g.NodeProperties(src) {
				touched.addKey(k)
				if err := g.DelNodeProperty(src, k); err != nil {
					metrics.IncCounter("store.recovery.applyOp.delNodePropertyErrors", 1)
					return false
				}
			}
			// Reconstruct the tombstone so the node is logically deleted
			// after replay, not merely a label-stripped live node. Without
			// this the deletion is non-durable: a re-opened store would
			// resurrect the node as an undeletable ghost. A later OpAddNode
			// for the same key revives it (g.AddNode clears the tombstone),
			// so replay order is honoured.
			if err := g.RemoveNode(src); err != nil {
				metrics.IncCounter("store.recovery.applyOp.removeNodeErrors", 1)
				return false
			}
		case txn.OpRemoveNodeLabel:
			touched.addLabel(label)
			if err := g.RemoveNodeLabel(src, label); err != nil {
				metrics.IncCounter("store.recovery.applyOp.removeNodeLabelErrors", 1)
				return false
			}
		case txn.OpSetNodeLabel:
			touched.addLabel(label)
			if err := g.SetNodeLabel(src, label); err != nil {
				metrics.IncCounter("store.recovery.applyOp.setNodeLabelErrors", 1)
				return false
			}
		case txn.OpSetEdgeLabel:
			// A refusal here can only be the token bound, which no op the
			// uint16-prefixed WAL decoded can exceed: an undecodable op.
			if err := g.SetEdgeLabel(src, dst, label); err != nil {
				metrics.IncCounter("store.recovery.applyOp.setEdgeLabelErrors", 1)
				return false
			}
		case txn.OpRemoveEdge:
			// LPG edge removal: a fully-disconnected pair also sheds its
			// per-pair edge labels/properties, so a later OpAddEdge for the
			// same endpoints does not resurrect the removed edge's labels.
			return replayRemoveEdge(g, src, dst)
		}

	case txn.OpAddEdgeH:
		return applyAddEdgeH(g, src, dst, rest, wcodec)

	case txn.OpSetEdgeLabelByHandle:
		return applySetEdgeLabelByHandle(g, src, dst, rest)

	case txn.OpSetEdgePropertyByHandle:
		return applySetEdgePropertyByHandle(g, src, dst, rest, op.LegacyTags)

	case txn.OpSetEdgePropertiesByHandle:
		return applySetEdgePropertiesByHandle(g, src, dst, rest, op.LegacyTags)

	case txn.OpDelEdgePropertyByHandle:
		return applyDelEdgePropertyByHandle(g, src, dst, rest)

	case txn.OpRemoveEdgeInstanceByHandle:
		return applyRemoveEdgeInstanceByHandle(g, src, dst, rest)

	case txn.OpRemoveEdgeByHandle:
		return applyRemoveEdgeByHandle(g, src, dst, rest)

	case txn.OpSetNodeProperty, txn.OpDelNodeProperty,
		txn.OpSetEdgeProperty, txn.OpDelEdgeProperty:
		// uint16 key length + key bytes [+ property value for Set ops]
		if len(rest) < 2 {
			return false
		}
		kLen := binary.LittleEndian.Uint16(rest)
		rest = rest[2:]
		if uint64(len(rest)) < uint64(kLen) {
			return false
		}
		key := string(rest[:kLen])
		rest = rest[kLen:]
		switch op.Kind {
		case txn.OpSetNodeProperty:
			val, _, verr := decodeReplayPropertyValue(rest, op.LegacyTags)
			if verr != nil {
				return false
			}
			touched.addKey(key)
			if err := g.SetNodeProperty(src, key, val); err != nil {
				metrics.IncCounter("store.recovery.applyOp.setNodePropertyErrors", 1)
				return false
			}
		case txn.OpDelNodeProperty:
			touched.addKey(key)
			if err := g.DelNodeProperty(src, key); err != nil {
				metrics.IncCounter("store.recovery.applyOp.delNodePropertyErrors", 1)
				return false
			}
		case txn.OpSetEdgeProperty:
			val, _, verr := decodeReplayPropertyValue(rest, op.LegacyTags)
			if verr != nil {
				return false
			}
			if err := g.SetEdgeProperty(src, dst, key, val); err != nil {
				metrics.IncCounter("store.recovery.applyOp.setEdgePropertyErrors", 1)
				return false
			}
		case txn.OpDelEdgeProperty:
			if err := g.DelEdgeProperty(src, dst, key); err != nil {
				metrics.IncCounter("store.recovery.applyOp.delEdgePropertyErrors", 1)
				return false
			}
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

// applyAddEdgeH applies an [txn.OpAddEdgeH] frame. src and dst were already
// codec-decoded by the caller; rest is the body after them: an optional
// weight (present only when the producer store had a [txn.WeightCodec]),
// then a uint16-length-prefixed label (always empty for an edge add),
// then the 8-byte stable handle. The edge is inserted via
// [lpg.Graph.AddEdgeHIfAbsent] so a snapshot that already loaded this
// handle (and any earlier replayed frame) makes the replay idempotent —
// no doubled parallel edge. The handle high-water counter is re-seeded so
// a post-recovery edge creation never re-mints a live handle (invariant I5).
//
// A nil wcodec mirrors a codec-only producer ([txn.NewStoreWithCodec]):
// the frame carries no weight bytes and the edge replays with the zero
// value of W. A non-nil wcodec first tries the weighted layout; when that
// does not parse exactly — the frame was written by a codec-only store but
// is being recovered by a caller that passes a weight codec (every caller
// had to before nil was accepted) — it falls back to the weight-less
// layout. The two layouts cannot be confused: the exact-consume check in
// edgeHTail leaves a weight-less frame with fewer bytes after a weight
// decode than the mandatory label-prefix + handle tail requires.
func applyAddEdgeH[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte, wcodec txn.WeightCodec[W]) bool {
	if wcodec != nil {
		if weight, tail, err := wcodec.Decode(rest); err == nil {
			if handle, ok := edgeHTail(tail); ok {
				return insertEdgeH(g, src, dst, weight, handle)
			}
		}
		// Weighted layout rejected; fall through to the codec-only layout.
	}
	var zero W
	handle, ok := edgeHTail(rest)
	if !ok {
		return false
	}
	return insertEdgeH(g, src, dst, zero, handle)
}

// applyFusedTypedEdge applies the pair (add, label) as one typed append when
// add is an [txn.OpAddEdgeH] frame and label the [txn.OpSetEdgeLabelByHandle]
// frame of the same relationship — same endpoints, same handle — which is the
// shape every by-handle creation writes (bulk-style store/txn writers emit the
// two back to back). The relationship's type then lands in its slot's cell in
// the append that creates the slot, instead of a second rebuild of the
// source's label column per relationship (rmp #3305). The result is the state
// the two frames replayed one after the other leave: the append is idempotent
// as [applyAddEdgeH], and a type the append does not place is written by the
// same replay primitive [applySetEdgeLabelByHandle] uses.
//
// fused is false, and nothing is applied, when the pair does not have that
// shape or the replay is a legacy one (whose compatibility layer must see each
// frame); the caller then replays the frames one by one. ok reports whether the
// fused replay succeeded.
func applyFusedTypedEdge[N comparable, W any](
	g *lpg.Graph[N, W], add, label *Op, codec txn.Codec[N], wcodec txn.WeightCodec[W], legacy *legacyReplay,
) (fused, ok bool) {
	if legacy != nil || add.Kind != txn.OpAddEdgeH || label.Kind != txn.OpSetEdgeLabelByHandle {
		return false, false
	}
	if (add.Version != txn.OpRecordV2 && add.Version != txn.OpRecordV3) || label.Version != add.Version {
		return false, false
	}
	src, dst, rest, _, err := decodeEndpoints(g, add, codec, nil)
	if err != nil {
		return false, false
	}
	lsrc, ldst, lrest, _, err := decodeEndpoints(g, label, codec, nil)
	if err != nil || lsrc != src || ldst != dst || len(lrest) < 2 {
		return false, false
	}
	n := binary.LittleEndian.Uint16(lrest)
	lrest = lrest[2:]
	if uint64(len(lrest)) < uint64(n) {
		return false, false
	}
	relType := string(lrest[:n])
	lhandle, hok := trailingHandle(lrest[n:])
	if !hok {
		return false, false
	}
	var weight W
	handle, wok := uint64(0), false
	if wcodec != nil {
		if w, tail, derr := wcodec.Decode(rest); derr == nil {
			if h, ok := edgeHTail(tail); ok {
				weight, handle, wok = w, h, true
			}
		}
	}
	if !wok {
		if handle, wok = edgeHTail(rest); !wok {
			return false, false
		}
	}
	if handle != lhandle || handle == 0 {
		return false, false
	}
	if _, err := lpgrestore.TypedAppenderOf[N, W](g).AddEdgeHTyped(src, dst, weight, handle, relType); err != nil {
		metrics.IncCounter("store.recovery.applyOp.addEdgeErrors", 1)
		return true, false
	}
	g.SeedEdgeHandle(handle + 1)
	return true, true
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

// insertEdgeH performs the idempotent handle-stamped edge insert shared by
// both [applyAddEdgeH] layouts and re-seeds the handle high-water counter.
func insertEdgeH[N comparable, W any](g *lpg.Graph[N, W], src, dst N, w W, handle uint64) bool {
	if _, err := g.AddEdgeHIfAbsent(src, dst, w, handle); err != nil {
		metrics.IncCounter("store.recovery.applyOp.addEdgeErrors", 1)
		return false
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// applySetEdgeLabelByHandle applies an [txn.OpSetEdgeLabelByHandle] frame.
// rest is the body after the two decoded endpoints: a uint16-length-prefixed
// label followed by the 8-byte stable handle. It rebuilds one parallel
// edge's per-CREATE type keyed to its handle.
func applySetEdgeLabelByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte) bool {
	if len(rest) < 2 {
		return false
	}
	n := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) < uint64(n) {
		return false
	}
	label := string(rest[:n])
	rest = rest[n:]
	handle, ok := trailingHandle(rest)
	if !ok {
		return false
	}
	if err := replayEdgeLabelByHandle(g, src, dst, handle, label); err != nil {
		metrics.IncCounter("store.recovery.applyOp.setEdgeLabelErrors", 1)
		return false
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// replayEdgeLabelByHandle records label for handle on (src, dst) as the replay
// of an OpSetEdgeLabelByHandle frame. Unlike the live
// [lpg.Graph.SetEdgeLabelByHandle], it does not refuse a handle no slot carries
// with [lpg.ErrEdgeHandleNotFound]: a build that predates that refusal accepted
// such a write and logged it, and its replay must reproduce what that build
// held. An endpoint the mapper does not know is a no-op, as it was there.
func replayEdgeLabelByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, handle uint64, label string) error {
	m := g.AdjList().Mapper()
	srcID, okS := m.Lookup(src)
	dstID, okD := m.Lookup(dst)
	if !okS || !okD {
		return nil
	}
	return lpgrestore.ReplayEdgeLabelByHandle(g, srcID, dstID, handle, label)
}

// replayRemoveEdgeInstanceByHandle drops handle's types and properties on (src,
// dst) as the replay of an OpRemoveEdgeInstanceByHandle frame, without the live
// refusal of a handle no slot carries; see [replayEdgeLabelByHandle].
func replayRemoveEdgeInstanceByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, handle uint64) error {
	m := g.AdjList().Mapper()
	srcID, okS := m.Lookup(src)
	dstID, okD := m.Lookup(dst)
	if !okS || !okD {
		return nil
	}
	return lpgrestore.ReplayRemoveEdgeInstanceByHandle(g, srcID, dstID, handle)
}

// applySetEdgePropertyByHandle applies an [txn.OpSetEdgePropertyByHandle]
// frame. rest is the body after the two decoded endpoints: a
// uint16-length-prefixed key, the encoded property value, then the 8-byte
// stable handle. It rebuilds one parallel edge's per-CREATE property keyed
// to its handle.
func applySetEdgePropertyByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte, legacyTags bool) bool {
	if len(rest) < 2 {
		return false
	}
	kLen := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) < uint64(kLen) {
		return false
	}
	key := string(rest[:kLen])
	rest = rest[kLen:]
	val, rest, verr := decodeReplayPropertyValue(rest, legacyTags)
	if verr != nil {
		return false
	}
	handle, ok := trailingHandle(rest)
	if !ok {
		return false
	}
	if !byHandleSlotPresent(g, src, dst, handle) {
		return true
	}
	if err := g.SetEdgePropertyByHandle(src, dst, handle, key, val); err != nil {
		return false
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// edgePropertiesEntry is one decoded entry of an
// [txn.OpSetEdgePropertiesByHandle] frame.
type edgePropertiesEntry struct {
	key string
	val lpg.PropertyValue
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

// applySetEdgePropertiesByHandle applies an [txn.OpSetEdgePropertiesByHandle]
// frame (rmp #3154): the same effect, in the same order, as one
// [txn.OpSetEdgePropertyByHandle] frame per entry. The body is decoded whole
// before anything is applied, and a frame naming no slot is the counted no-op of
// [byHandleSlotPresent]. Replaying it twice sets the same values, so the replay
// is idempotent.
func applySetEdgePropertiesByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte, legacyTags bool) bool {
	var stack [16]edgePropertiesEntry
	handle, entries, ok := decodeEdgePropertiesByHandle(rest, legacyTags, stack[:0])
	if !ok {
		return false
	}
	if !byHandleSlotPresent(g, src, dst, handle) {
		return true
	}
	for i := range entries {
		if err := g.SetEdgePropertyByHandle(src, dst, handle, entries[i].key, entries[i].val); err != nil {
			return false
		}
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// maxHandleOf returns the largest stable handle of a csr.bin handle column, 0
// for none: the CSR apply mints every handle it gives a handle-less slot above
// it, which is how a version-6 per-pair edge record finds the slots it
// describes (rmp #3138).
func maxHandleOf(hs []uint64) uint64 {
	var m uint64
	for _, h := range hs {
		m = max(m, h)
	}
	return m
}

// byHandleSlotPresent reports whether a slot of src towards dst carries handle,
// the precondition of a by-handle property frame (condition C8 of
// docs/design-edge-property-dedup-2026-11.md, rmp #3138). A relationship's
// properties are the cells of its slot, so a frame naming no slot has nothing to
// write, and its replay is a COUNTED NO-OP: it is counted under
// `store.recovery.applyOp.byHandleSlotMissing` and replay continues, with the
// handle high-water counter still seeded past the handle the frame names.
//
// It is not a fail-stop because such a frame is a legitimate committed write: a
// build that predates rmp #3137 kept a relationship's by-handle properties in a
// bag keyed independently of the slot and accepted a by-handle write on a handle
// with no slot, and this build's in-memory by-handle write on a missing slot is
// itself a no-op, so replaying the frame as a no-op reproduces exactly what the
// writing process held. Refusing the open instead would make such a store
// unopenable for no repair.
func byHandleSlotPresent[N comparable, W any](g *lpg.Graph[N, W], src, dst N, handle uint64) bool {
	if g.HasEdgeHandle(src, dst, handle) {
		return true
	}
	metrics.IncCounter("store.recovery.applyOp.byHandleSlotMissing", 1)
	g.SeedEdgeHandle(handle + 1)
	return false
}

// applyDelEdgePropertyByHandle applies an [txn.OpDelEdgePropertyByHandle]
// frame. rest is the body after the two decoded endpoints: a
// uint16-length-prefixed key (NO property value — the Del op carries none)
// followed by the 8-byte stable handle. It removes exactly key from one
// parallel edge's per-instance property bag keyed to its handle, leaving
// sibling handles untouched.
//
// It uses the natural-key [lpg.Graph.DelEdgePropertyByHandle] because src and
// dst are codec-decoded natural keys at this point, mirroring
// [applySetEdgePropertyByHandle]. The handle high-water counter is re-seeded
// so a post-recovery edge creation never re-mints a handle this frame named —
// load-bearing for invariant I5 when the only durable frame referencing the
// handle is this removal (e.g. a snapshot that lacked the handle plus a WAL
// tail that only deletes a key on it).
func applyDelEdgePropertyByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte) bool {
	if len(rest) < 2 {
		return false
	}
	kLen := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) < uint64(kLen) {
		return false
	}
	key := string(rest[:kLen])
	rest = rest[kLen:]
	handle, ok := trailingHandle(rest)
	if !ok {
		return false
	}
	if !byHandleSlotPresent(g, src, dst, handle) {
		return true
	}
	if err := g.DelEdgePropertyByHandle(src, dst, handle, key); err != nil {
		metrics.IncCounter("store.recovery.applyOp.delEdgePropertyErrors", 1)
		return false
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// applyRemoveEdgeInstanceByHandle applies an
// [txn.OpRemoveEdgeInstanceByHandle] frame. rest is the body after the two
// decoded endpoints: a uint16 label length (always 0) followed by the
// 8-byte stable handle. It drops one logical edge's per-handle metadata.
func applyRemoveEdgeInstanceByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte) bool {
	if len(rest) < 2 {
		return false
	}
	n := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) < uint64(n) {
		return false
	}
	rest = rest[n:]
	handle, ok := trailingHandle(rest)
	if !ok {
		return false
	}
	if err := replayRemoveEdgeInstanceByHandle(g, src, dst, handle); err != nil {
		// Nothing can be pending during replay; a refusal is reported, never dropped.
		metrics.IncCounter("store.recovery.applyOp.removeEdgeErrors", 1)
		return false
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// applyRemoveEdgeByHandle applies an [txn.OpRemoveEdgeByHandle] frame. rest is
// the body after the two decoded endpoints: a uint16 label length (always 0)
// followed by the 8-byte stable handle, byte-identical to
// [applyRemoveEdgeInstanceByHandle]. It retires the single parallel edge
// instance carrying the handle — its adjacency slot AND its per-handle
// metadata — leaving sibling instances intact, so a recovered graph reflects
// the exact instance the DELETE removed rather than the first-match slot
// (rmp #2018).
//
// The handle high-water counter is re-seeded so a post-recovery edge creation
// never re-mints a handle this frame named (invariant I5), matching every
// other by-handle apply helper.
func applyRemoveEdgeByHandle[N comparable, W any](g *lpg.Graph[N, W], src, dst N, rest []byte) bool {
	if len(rest) < 2 {
		return false
	}
	n := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) < uint64(n) {
		return false
	}
	rest = rest[n:]
	handle, ok := trailingHandle(rest)
	if !ok {
		return false
	}
	if _, err := g.RemoveEdgeByHandle(src, dst, handle); err != nil {
		// See OpRemoveEdge: nothing can be pending during replay.
		metrics.IncCounter("store.recovery.applyOp.removeEdgeErrors", 1)
		return false
	}
	g.SeedEdgeHandle(handle + 1)
	return true
}

// walTemporalKindVersion is the first WAL frame version (rmp #3186) whose
// property strings are always strings; an older frame may carry a temporal as a
// tagged string. It is fixed at 3: later versions (4, rmp #2048, which adds
// lpg.PropPoint) keep that meaning, so the comparison is not against
// wal.CurrentVersion.
const walTemporalKindVersion uint16 = 3

// decodeRecoveryPropertyValue parses a [lpg.PropertyValue] from the head of
// buf using the same encoding written by txn.encodePropertyValue.
func decodeRecoveryPropertyValue(buf []byte) (lpg.PropertyValue, []byte, error) {
	return decodeRecoveryPropertyValueImpl(buf)
}

// decodeReplayPropertyValue is [decodeRecoveryPropertyValue] for a value read
// from a WAL frame. legacyTags is the frame's [Op.LegacyTags]: a frame older than
// walTemporalKindVersion may carry a temporal as a tagged string, which is converted
// to the PropTemporal it encodes (rmp #3186); a current frame's strings are
// strings.
func decodeReplayPropertyValue(buf []byte, legacyTags bool) (lpg.PropertyValue, []byte, error) {
	v, rest, err := decodeRecoveryPropertyValueImpl(buf)
	if err == nil && legacyTags {
		v = lpg.UpgradeLegacyTagged(v)
	}
	return v, rest, err
}

func decodeRecoveryPropertyValueImpl(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 1 {
		return lpg.PropertyValue{}, buf, errors.New("recovery: short property value (missing kind)")
	}
	kind := lpg.PropertyKind(buf[0])
	buf = buf[1:]
	switch kind {
	case lpg.PropString:
		return decodeRecoveryStringProp(buf)
	case lpg.PropInt64:
		return decodeRecoveryInt64Prop(buf)
	case lpg.PropFloat64:
		return decodeRecoveryFloat64Prop(buf)
	case lpg.PropBool:
		return decodeRecoveryBoolProp(buf)
	case lpg.PropTime:
		return decodeRecoveryTimeProp(buf)
	case lpg.PropBytes:
		return decodeRecoveryBytesProp(buf)
	case lpg.PropTemporal:
		body, rest, err := decodeRecoveryLengthPrefixed(buf, "temporal")
		if err != nil {
			return lpg.PropertyValue{}, rest, err
		}
		var t lpg.Temporal
		if err := t.UnmarshalBinary(body); err != nil {
			return lpg.PropertyValue{}, rest, fmt.Errorf("recovery: %w", err)
		}
		return lpg.TemporalValue(t), rest, nil
	case lpg.PropPoint:
		body, rest, err := decodeRecoveryLengthPrefixed(buf, "point")
		if err != nil {
			return lpg.PropertyValue{}, rest, err
		}
		var p lpg.Point
		if err := p.UnmarshalBinary(body); err != nil {
			return lpg.PropertyValue{}, rest, fmt.Errorf("recovery: %w", err)
		}
		return lpg.PointValue(p), rest, nil
	case lpg.PropList:
		return decodeRecoveryListProp(buf)
	default:
		return lpg.PropertyValue{}, buf, errors.New("recovery: unknown property kind")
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
// [lpg.PropertyValue] slot is ~24 bytes, so remaining/5 elements is ~4.8× the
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
func decodeRecoveryListProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 4 {
		return lpg.PropertyValue{}, buf, errors.New("recovery: PropList: short element count")
	}
	count := binary.LittleEndian.Uint32(buf)
	buf = buf[4:]
	// count is an untrusted uint32 (up to ~4.3e9). recoveryListCapHint bounds
	// the EAGER pre-reservation to min(count, len(buf)/5, recoveryListCapHintMax)
	// elements, so neither a hostile count nor a large frame can drive a
	// multi-GB up-front allocation (each reserved slot is ~24 bytes); append
	// grows the slice to the element count actually decoded. The loop below
	// still validates and bounds every element.
	elems := make([]lpg.PropertyValue, 0, recoveryListCapHint(count, len(buf)))
	for i := uint32(0); i < count; i++ {
		if len(buf) < 5 { // kind(1) + payloadLen(4)
			return lpg.PropertyValue{}, buf,
				fmt.Errorf("recovery: PropList: truncated element header at index %d", i)
		}
		elemKind := lpg.PropertyKind(buf[0])
		payloadLen := binary.LittleEndian.Uint32(buf[1:5])
		buf = buf[5:]
		if uint64(len(buf)) < uint64(payloadLen) {
			return lpg.PropertyValue{}, buf,
				fmt.Errorf("recovery: PropList: truncated element body at index %d", i)
		}
		payload := buf[:payloadLen]
		buf = buf[payloadLen:]
		elem, err := decodeRecoveryListElement(elemKind, payload)
		if err != nil {
			return lpg.PropertyValue{}, buf,
				fmt.Errorf("recovery: PropList: element %d: %w", i, err)
		}
		elems = append(elems, elem)
	}
	return lpg.ListValue(elems), buf, nil
}

// decodeRecoveryListElement decodes a single list element from its raw payload.
// The kind byte has already been consumed and the payload extracted by
// [decodeRecoveryListProp].
func decodeRecoveryListElement(kind lpg.PropertyKind, payload []byte) (lpg.PropertyValue, error) {
	switch kind {
	case lpg.PropString:
		return lpg.StringValue(string(payload)), nil
	case lpg.PropInt64:
		i, n := binary.Varint(payload)
		if n <= 0 {
			return lpg.PropertyValue{}, errors.New("recovery: PropList element: varint decode failed")
		}
		return lpg.Int64Value(i), nil
	case lpg.PropFloat64:
		if len(payload) < 8 {
			return lpg.PropertyValue{}, errors.New("recovery: PropList element: short float64")
		}
		return lpg.Float64Value(math.Float64frombits(binary.LittleEndian.Uint64(payload))), nil
	case lpg.PropBool:
		if len(payload) < 1 {
			return lpg.PropertyValue{}, errors.New("recovery: PropList element: short bool")
		}
		return lpg.BoolValue(payload[0] != 0), nil
	case lpg.PropTime:
		ns, n := binary.Varint(payload)
		if n <= 0 {
			return lpg.PropertyValue{}, errors.New("recovery: PropList element: time varint decode failed")
		}
		return lpg.TimeValue(time.Unix(0, ns).UTC()), nil
	case lpg.PropBytes:
		cp := make([]byte, len(payload))
		copy(cp, payload)
		return lpg.BytesValue(cp), nil
	case lpg.PropTemporal:
		var t lpg.Temporal
		if err := t.UnmarshalBinary(payload); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("recovery: PropList element: %w", err)
		}
		return lpg.TemporalValue(t), nil
	case lpg.PropPoint:
		var p lpg.Point
		if err := p.UnmarshalBinary(payload); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("recovery: PropList element: %w", err)
		}
		return lpg.PointValue(p), nil
	default:
		return lpg.PropertyValue{}, fmt.Errorf("recovery: PropList element: unknown kind %d", kind)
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

func decodeRecoveryStringProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	body, rest, err := decodeRecoveryLengthPrefixed(buf, "string")
	if err != nil {
		return lpg.PropertyValue{}, rest, err
	}
	return lpg.StringValue(string(body)), rest, nil
}

func decodeRecoveryBytesProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	body, rest, err := decodeRecoveryLengthPrefixed(buf, "bytes")
	if err != nil {
		return lpg.PropertyValue{}, rest, err
	}
	bs := make([]byte, len(body))
	copy(bs, body)
	return lpg.BytesValue(bs), rest, nil
}

func decodeRecoveryInt64Prop(buf []byte) (lpg.PropertyValue, []byte, error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return lpg.PropertyValue{}, buf, errors.New("recovery: short int64 property")
	}
	return lpg.Int64Value(x), buf[n:], nil
}

func decodeRecoveryFloat64Prop(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 8 {
		return lpg.PropertyValue{}, buf, errors.New("recovery: short float64 property")
	}
	bits := binary.LittleEndian.Uint64(buf[:8])
	return lpg.Float64Value(math.Float64frombits(bits)), buf[8:], nil
}

func decodeRecoveryBoolProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	if len(buf) < 1 {
		return lpg.PropertyValue{}, buf, errors.New("recovery: short bool property")
	}
	return lpg.BoolValue(buf[0] != 0), buf[1:], nil
}

func decodeRecoveryTimeProp(buf []byte) (lpg.PropertyValue, []byte, error) {
	nanos, n := binary.Varint(buf)
	if n <= 0 {
		return lpg.PropertyValue{}, buf, errors.New("recovery: short time property")
	}
	return lpg.TimeValue(time.Unix(0, nanos).UTC()), buf[n:], nil
}

// replayRemoveEdge applies a logged OpRemoveEdge. Replay runs before the store
// accepts any transaction, so no write can be pending and the direct-write
// refusal of rmp #2947 cannot occur; if it does, it is counted and reported as
// a failed op, never dropped.
func replayRemoveEdge[N comparable, W any](g *lpg.Graph[N, W], src, dst N) bool {
	if err := g.RemoveEdge(src, dst); err != nil {
		metrics.IncCounter("store.recovery.applyOp.removeEdgeErrors", 1)
		return false
	}
	return true
}

// mapperPresent reports whether a snapshot readback restores the interning table:
// it carries mapper pairs. An image with no pair (an empty graph, or one whose every
// assigned id is a hole) takes the WAL-replay path exactly as before WAL v2 step 1,
// without restoring its nodeids.bin marks; nothing on disk names a hole's id until
// the id annex of step 3, which revisits it.
func mapperPresent(rb snapshot.MapperReadback) bool {
	return len(rb.Pairs) > 0 || len(rb.RawPairs) > 0
}

// rejectOpRecordV4Key is the context key under which an in-package test asks a
// replay to decode as a build that predates [txn.OpRecordV4] (rmp #2202). It is
// unexported, so no caller outside this package can set it.
type rejectOpRecordV4Key struct{}

// replayAcceptsV4 reports whether a replay under ctx decodes the
// [txn.OpRecordV4] marker. It is read once per replay, never per frame.
func replayAcceptsV4(ctx context.Context) bool {
	return ctx.Value(rejectOpRecordV4Key{}) == nil
}
