package legacylog

// tail.go — the streaming tail scan of an old store's write-ahead log, for the
// offline migration to the paged engine (rmp #3464, decision D26).
//
// The migration replays the WAL tail written after the old store's last
// snapshot into the paged store it built from that snapshot. Only this package
// knows the op-record layouts (frame versions 2-4, op markers V2/V3/V4), and
// the previous engine's replay applied them to an in-memory graph. The
// scan below walks the same frames with the same grouping and the same
// classification of every stop reason, but decodes each committed transaction
// into typed [txn.Op] values and hands it to a callback instead of applying it.
// Frames are decoded by [Decode]; op bodies by the same helpers the replay core
// walks them with. Nothing in the existing replay path changes.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// errNilTailCodec reports a [ScanTail] call without a node codec.
var errNilTailCodec = errors.New("recovery: tail scan needs a node codec")

// errTailSourceUsed reports a second [ScanTail] over one [TailSource].
var errTailSourceUsed = errors.New("recovery: tail source already scanned")

// tailCtxCheckEvery is how many frames the scan reads between two checks of
// its context, as in the replay core.
const tailCtxCheckEvery = 4096

// TailSource is an old store's write-ahead log, opened and positioned for one
// [ScanTail]: the frame source recovery would replay (the legacy single-file
// log and the segments, or the segments from the snapshot's redo position R),
// with the checks that need no frame already applied.
//
// A TailSource is read-only on disk and is not safe for concurrent use: one
// goroutine scans it once and then closes it.
type TailSource struct {
	log  *wal.Log
	plan walReplayPlan
	used bool
	// compat reports a history written before rmp #3138, whose replay needs
	// the compatibility rule of compat_replay.go.
	compat bool
	// segs are the segment files, ctl the control file of a segmented log.
	segs      []segment
	ctl       wal.Control
	walPath   string
	segmented bool
}

// OpenTail opens the write-ahead log at walPath for a tail scan against the
// snapshot whose manifest is m, read from snapDir (m nil: the store has no
// snapshot and the whole log is its history). It refuses, with the sentinels
// the deleted recovery.Open uses, a log that the snapshot does not reach ([ErrForeignSnapshot],
// [ErrSnapshotTooOld], [ErrMissingSnapshot]), a damaged segment set, and a log of which a
// part is certainly missing (whole.go: [wal.ErrSegmentGap], [wal.ErrMissingControl],
// [wal.ErrLegacyNotSealed]). The
// source is never written: no prefix marker or control file is created. Every read of the log, also
// a later one, ends with ctx.
func OpenTail(ctx context.Context, walPath, snapDir string, m *snapshot.Manifest) (*TailSource, error) {
	defer metrics.Time("store.recovery.OpenTail").Stop()
	haveManifest := m != nil
	if m == nil {
		m = &snapshot.Manifest{}
	}
	log, _, err := openWALChecked(osBackend{ctx: ctx}, walPath, snapDir, haveManifest, m)
	if err != nil {
		return nil, err
	}
	plan, err := planWALReplay(log, haveManifest, m)
	if err != nil {
		_ = log.Close() // read-only; the plan error is the one reported
		return nil, fmt.Errorf("recovery: open legacy WAL: %w", err)
	}
	ctl, segmented := log.Control()
	s := &TailSource{
		log:    log,
		plan:   plan,
		compat: isPreAStore(osBackend{ctx: ctx}, walPath, haveManifest, m.Version, ctl, segmented) || needsFormatFinish(haveManifest, m.Version, ctl, segmented),
	}
	if err := s.checkWhole(walPath, m); err != nil {
		_ = s.Close() // read-only; the refusal is the one reported
		return nil, err
	}
	return s, nil
}

// RedoPos returns the snapshot's redo position R the scan starts applying at,
// and false when the snapshot records none (or there is no snapshot).
func (s *TailSource) RedoPos() (int64, bool) { return s.plan.redo, s.plan.haveR }

// NeedsCompat reports a history written before rmp #3138 (a pre-A store, or one
// whose format migration did not finish): its replay needs the compatibility
// rule, which only the in-memory recovery implements.
func (s *TailSource) NeedsCompat() bool { return s.compat }

// Close releases the legacy reader. It is read-only and idempotent.
func (s *TailSource) Close() error {
	s.plan.close()
	s.plan.legacy = nil
	return s.log.Close()
}

// TailTxn is one committed transaction of the scanned tail, decoded.
//
// Ops are the transaction's ops in log order as typed [txn.Op] values: node
// keys decoded with the codec, weights with the weight codec, property values
// decoded (a temporal tagged string of a frame older than WAL version 3
// upgraded with value.UpgradeLegacyTagged), handles and labels as written. An
// [txn.OpSetEdgePropertiesByHandle] frame is expanded into one
// [txn.OpSetEdgePropertyByHandle] op per entry. Schema-DDL ops are included
// with their schema fields (Label, Key, ConstraintName, ConstraintKind,
// IndexKind, PropertyType); they are also folded into [TailResult].
//
// A TailTxn is borrowed: Ops is valid only until the callback that receives it
// returns, and the callback must not retain it. It is not safe for concurrent
// use.
type TailTxn[N comparable, W any] struct {
	Ops []txn.Op[N, W]
	// TxnSeq is the transaction sequence of a v3 transaction, 0 for a v2
	// frame (one frame, one transaction).
	TxnSeq uint64
	// CommitTS is the MVCC commit timestamp its commit marker carries, when
	// HasCommitTS reports one (absent before rmp #2309, and on a v2 frame).
	CommitTS    uint64
	HasCommitTS bool
	// Frame is the 1-based ordinal of the frame that committed it.
	Frame int
}

// TailOptions configures [ScanTail]. Codec is required; WeightCodec mirrors the
// producer store (nil for a codec-only store); MaxTxnOps follows the
// [Options.MaxTxnOps] convention (0 = [txn.DefaultMaxTxnOps],
// [txn.MaxTxnOpsUnlimited] = no cap). Constraints and Indexes seed the schema
// accumulation with the snapshot's sets. A TailOptions is a plain value.
type TailOptions[N comparable, W any] struct {
	Codec       txn.Codec[N]
	WeightCodec txn.WeightCodec[W]
	Constraints []ConstraintRecord
	Indexes     []IndexRecord
	MaxTxnOps   int
}

// TailResult is the outcome of a [ScanTail].
//
// TailErr is why the scan stopped: nil at the end of the log, [wal.ErrTornFrame] when it
// ends inside a frame, or what is wrong with it. Tear, which may be set with either of the
// first two, says that the log may lack its last records. Frames counts the whole frames
// read. End is the end of the last valid frame (a log position for a segmented log).
// Constraints and Indexes are the schema after the tail: the seeds with every
// CREATE/DROP the scan saw applied, ordered as [Result.Constraints] and
// [Result.Indexes]. MaxTxnSeq and MaxCommitTS are the highest sequence and
// commit timestamp any v3 frame carried, discarded frames included, as in
// [ReplayResult]. A TailResult is a plain value.
type TailResult struct {
	TailErr     error
	Tear        *Tear
	Constraints []ConstraintRecord
	Indexes     []IndexRecord
	End         int64
	Frames      int
	Txns        int
	Ops         int
	MaxTxnSeq   uint64
	MaxCommitTS uint64
}

// ScanTail reads src from its start to the end of the valid log and calls fn
// once per committed transaction at or above the snapshot's redo position, in
// log order. It is the decode-only dual of the replay core: the same frames,
// the same per-TxnSeq grouping until the [txn.OpCommit] marker, the same
// orphan rule (a marker commits only the ops carrying its own sequence), the
// same per-transaction cap, and the same stop reasons in
// [TailResult.TailErr]. Unlike it, the scan stops at an op of an unknown kind
// ([ErrCommittedTxnCorruptOp]) and judges whether the log is whole (whole.go). Ops of an un-marked trailing transaction are never
// delivered. A transaction whose op cannot be decoded stops the scan with
// [ErrCommittedTxnCorruptOp] before fn sees it. The commit marker's id annex is
// decoded and a corrupt one stops the scan with [ErrCommitAnnexCorrupt]; the
// strict binding rule ([ErrUnboundNodeKey]) needs the old graph's mapper and
// is not checked.
//
// Memory is bounded by one transaction: the buffered ops of the transaction in
// flight (at most the op cap) and the decoded ops handed to fn. The context is
// checked every 4096 frames; its error, or the first error fn returns, ends the
// scan and is returned as the function error with the partial result. src is
// consumed: a second scan of it is refused.
func ScanTail[N comparable, W any](
	ctx context.Context,
	src *TailSource,
	opts TailOptions[N, W],
	fn func(ctx context.Context, t *TailTxn[N, W]) error,
) (TailResult, error) {
	defer metrics.Time("store.recovery.ScanTail").Stop()
	if opts.Codec == nil {
		return TailResult{}, errNilTailCodec
	}
	if src.used {
		return TailResult{}, errTailSourceUsed
	}
	src.used = true
	cAcc, iAcc := newConstraintSet(), newIndexSet()
	for _, c := range opts.Constraints {
		cAcc.applyCreate(c)
	}
	for _, i := range opts.Indexes {
		iAcc.applyCreate(i)
	}
	sc := tailScan[N, W]{
		opts: opts, fn: fn, cAcc: cAcc, iAcc: iAcc,
		maxTxnOps: resolveRecoveryMaxTxnOps(opts.MaxTxnOps),
		redo:      src.plan.redo, schemaBelowRedo: src.plan.schemaBelowRedo,
	}
	var err error
	if src.plan.src != nil {
		err = sc.run(ctx, src.plan.src)
		sc.res.TailErr = src.plan.checkReachesEnd(sc.res.TailErr, sc.res.End)
		switch redo := src.ctl.CheckpointRedoPos; {
		case err != nil || (sc.res.TailErr != nil && !errors.Is(sc.res.TailErr, wal.ErrTornFrame)):
		case sc.sealed && !src.segmented:
			sc.res.TailErr = fmt.Errorf("%w: %s is sealed, so a segmented log followed it", wal.ErrMissingControl, src.walPath)
		case src.segmented && sc.res.End < int64(redo): //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			sc.res.TailErr = fmt.Errorf("%w: the log ends at position %d, and a checkpoint has read it to %d", wal.ErrSegmentGap, sc.res.End, redo)
		default:
			sc.res.Tear = src.tear(&sc.res, sc.unfinished)
		}
	}
	sc.res.Constraints = cAcc.snapshot()
	sc.res.Indexes = iAcc.snapshot()
	return sc.res, err
}

// tailScan is the state of one [ScanTail]; it is owned by its goroutine.
type tailScan[N comparable, W any] struct {
	opts            TailOptions[N, W]
	fn              func(ctx context.Context, t *TailTxn[N, W]) error
	cAcc            *constraintSet
	iAcc            *indexSet
	res             TailResult
	pending         []Op
	out             TailTxn[N, W]
	maxTxnOps       int
	redo            int64
	schemaBelowRedo bool
	// sealed reports that the last frame sealed the legacy file; unfinished counts the ops
	// above the redo position that no commit marker followed; closed is how many of the
	// pending ops lie before the record of a clean close: that close, or the open before
	// it, had recovered the log, so they are the rest of a crash already dealt with.
	sealed     bool
	unfinished int
	closed     int
}

// run is the frame loop of [ScanTail]; it mirrors the previous engine's replay
// frame by frame, with decode-and-deliver in place of apply.
func (s *tailScan[N, W]) run(ctx context.Context, r wal.FrameSource) error {
	crossed, belowPending := s.redo < 0, 0
	frameIdx := 0
	for f := range r.Frames() {
		frameIdx++
		if frameIdx%tailCtxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if !crossed && f.Version >= wal.PositionedVersion && int64(f.Pos) >= s.redo { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			if int64(f.Pos) > s.redo { //nolint:gosec // G115: as above
				s.res.TailErr = fmt.Errorf("%w: redo position %d, next frame at %d", ErrRedoPointNotFrameBoundary, s.redo, f.Pos)
				break
			}
			crossed, belowPending = true, len(s.pending)
		}
		op, derr := Decode(f.Payload)
		if derr != nil {
			s.res.TailErr = derr
			break
		}
		op.LegacyTags = f.Version < walTemporalKindVersion
		if op.Version == wal.ControlRecordTag {
			// Node-id reservations bind ids of the old mapper; the paged
			// engine allocates its own, so they carry nothing to migrate. The
			// legacy seal ends the legacy file: ops still buffered are orphans.
			if s.sealed = byte(op.Kind) == wal.CtlLegacySeal; s.sealed {
				s.pending, belowPending = s.pending[:0], 0
			}
			if byte(op.Kind) == wal.CtlNextIDsExact {
				s.closed = len(s.pending)
			}
			continue
		}
		s.sealed = false
		if op.Version == txn.OpRecordV3 {
			stop, err := s.v3(ctx, &op, frameIdx, crossed, &belowPending)
			if err != nil {
				return err
			}
			if stop {
				break
			}
			continue
		}
		stop, err := s.v2(ctx, &op, frameIdx, crossed)
		if err != nil {
			return err
		}
		if stop {
			break
		}
	}
	if tErr := r.TailError(); tErr != nil {
		s.res.TailErr = tErr
	}
	s.res.End, s.res.Frames = r.TailOffset(), frameIdx
	if crossed {
		s.unfinished = len(s.pending) - max(belowPending, min(s.closed, len(s.pending)))
	}
	return nil
}

// v3 handles one v3 frame. stop reports that the scan ends with
// s.res.TailErr set; err is a callback or context error.
func (s *tailScan[N, W]) v3(ctx context.Context, op *Op, frameIdx int, crossed bool, belowPending *int) (stop bool, err error) {
	if op.TxnSeq > s.res.MaxTxnSeq {
		s.res.MaxTxnSeq = op.TxnSeq
	}
	ts, hasTS := op.CommitTS()
	if hasTS && ts > s.res.MaxCommitTS {
		s.res.MaxCommitTS = ts
	}
	if op.Kind != txn.OpCommit {
		if s.maxTxnOps > 0 && len(s.pending) >= s.maxTxnOps {
			metrics.IncCounter("store.recovery.ScanTail.txnTooLarge", 1)
			s.res.TailErr = fmt.Errorf("%w: buffered %d ops with no commit marker (cap %d)",
				ErrTransactionTooLarge, len(s.pending), s.maxTxnOps)
			return true, nil
		}
		s.pending = append(s.pending, *op)
		return false, nil
	}
	commitSeq := op.TxnSeq
	start := 0
	for start < len(s.pending) && s.pending[start].TxnSeq != commitSeq {
		start++
	}
	if start > 0 {
		metrics.IncCounter("store.recovery.ScanTail.orphanedOps", uint64(start))
	}
	committed := s.pending[start:]
	defer func() { s.pending, s.closed = s.pending[:0], 0 }()
	if !crossed {
		if s.schemaBelowRedo && !accumulateSchemaOnly(committed, s.cAcc, s.iAcc) {
			s.res.TailErr = fmt.Errorf("%w: txn seq %d below the snapshot redo position at WAL frame %d",
				ErrCommittedTxnCorruptOp, commitSeq, frameIdx)
			return true, nil
		}
		return false, nil
	}
	if start < *belowPending {
		s.res.TailErr = fmt.Errorf("%w: txn seq %d at WAL frame %d", ErrRedoPointMidTransaction, commitSeq, frameIdx)
		return true, nil
	}
	*belowPending = 0
	if annex, ok := commitAnnex(op.Body); ok {
		if _, _, aerr := decodeAnnex(committed, annex, s.opts.Codec); aerr != nil {
			metrics.IncCounter("store.recovery.ScanTail.commitAnnex", 1)
			s.res.TailErr = fmt.Errorf("%w (txn seq %d, WAL frame %d)", aerr, commitSeq, frameIdx)
			return true, nil
		}
	}
	ops := s.out.Ops[:0]
	for i := range committed {
		var ok bool
		if ops, ok = s.decodeOp(ops, &committed[i]); !ok {
			s.res.TailErr = fmt.Errorf(
				"%w: txn seq %d, op %d of %d (kind %d) at WAL frame %d; this transaction and every transaction after it are discarded",
				ErrCommittedTxnCorruptOp, commitSeq, i+1, len(committed), committed[i].Kind, frameIdx)
			metrics.IncCounter("store.recovery.ScanTail.committedTxnCorruptOp", 1)
			clear(ops)
			s.out.Ops = ops[:0]
			return true, nil
		}
	}
	s.out = TailTxn[N, W]{Ops: ops, TxnSeq: commitSeq, CommitTS: ts, HasCommitTS: hasTS, Frame: frameIdx}
	return false, s.deliver(ctx, len(committed))
}

// v2 handles one v2 frame, a transaction of its own.
func (s *tailScan[N, W]) v2(ctx context.Context, op *Op, frameIdx int, crossed bool) (stop bool, err error) {
	if !crossed {
		if s.schemaBelowRedo && !accumulateSchemaOnly([]Op{*op}, s.cAcc, s.iAcc) {
			s.res.TailErr = errors.New("recovery: v2 frame is not decodable through the supplied codec")
			return true, nil
		}
		return false, nil
	}
	ops, ok := s.decodeOp(s.out.Ops[:0], op)
	if !ok {
		clear(ops)
		s.out.Ops = ops[:0]
		s.res.TailErr = errors.New("recovery: v2 frame is not decodable through the supplied codec")
		return true, nil
	}
	s.out = TailTxn[N, W]{Ops: ops, Frame: frameIdx}
	return false, s.deliver(ctx, 1)
}

// deliver hands s.out to the callback and then clears it, so no decoded value
// outlives the call.
func (s *tailScan[N, W]) deliver(ctx context.Context, frames int) error {
	err := s.fn(ctx, &s.out)
	if err == nil {
		s.res.Txns++
		s.res.Ops += frames
	}
	clear(s.out.Ops)
	s.out.Ops = s.out.Ops[:0]
	return err
}

// decodeOp appends the typed form of op to dst and folds a schema-DDL op into
// the accumulators. ok is false for a body the replay core would refuse.
func (s *tailScan[N, W]) decodeOp(dst []txn.Op[N, W], op *Op) ([]txn.Op[N, W], bool) {
	if op.Version != txn.OpRecordV2 && op.Version != txn.OpRecordV3 {
		return dst, false
	}
	switch op.Kind {
	case txn.OpCreateConstraint, txn.OpDropConstraint:
		rec, ok := decodeConstraintBody(op.Kind, op.Body)
		if !ok {
			return dst, false
		}
		if op.Kind == txn.OpCreateConstraint {
			s.cAcc.applyCreate(rec)
		} else {
			s.cAcc.applyDrop(rec)
		}
		return append(dst, txn.Op[N, W]{
			Kind: op.Kind, ConstraintKind: rec.Kind, Label: rec.Label, Key: rec.Property,
			ConstraintName: rec.Name, PropertyType: rec.PropertyType,
		}), true
	case txn.OpCreateIndex, txn.OpDropIndex:
		rec, ok := decodeIndexBody(op.Body)
		if !ok {
			return dst, false
		}
		if op.Kind == txn.OpCreateIndex {
			s.iAcc.applyCreate(rec)
		} else {
			s.iAcc.applyDrop(rec.Name)
		}
		return append(dst, txn.Op[N, W]{
			Kind: op.Kind, IndexKind: rec.Kind, Label: rec.Label, Key: rec.Property, ConstraintName: rec.Name,
		}), true
	}
	src, dstKey, rest, err := decodeEndpoints(op, s.opts.Codec)
	if err != nil {
		return dst, false
	}
	return decodeTypedBody(dst, op, src, dstKey, rest, s.opts.WeightCodec)
}

// decodeTypedBody decodes the body of op after its two endpoints, following the
// layouts the previous engine wrote, and appends the
// typed op(s). A kind that no build of the previous engine wrote is refused.
func decodeTypedBody[N comparable, W any](dst []txn.Op[N, W], op *Op, src, dstKey N, rest []byte, wcodec txn.WeightCodec[W]) ([]txn.Op[N, W], bool) {
	base := txn.Op[N, W]{Kind: op.Kind, Src: src, Dst: dstKey}
	switch op.Kind {
	case txn.OpAddEdgeWeighted:
		if wcodec == nil {
			metrics.IncCounter("store.recovery.ScanTail.missingWeightCodec", 1)
			return dst, false
		}
		w, tail, err := wcodec.Decode(rest)
		if err != nil || len(tail) < 2 {
			return dst, false
		}
		base.Weight = w
		return append(dst, base), true

	case txn.OpAddEdge, txn.OpSetNodeLabel, txn.OpRemoveNodeLabel, txn.OpSetEdgeLabel,
		txn.OpAddNode, txn.OpRemoveNode, txn.OpRemoveEdge:
		label, _, ok := readU16String(rest)
		if !ok {
			return dst, false
		}
		if op.Kind != txn.OpAddEdge {
			base.Label = label
		}
		return append(dst, base), true

	case txn.OpAddEdgeH:
		if wcodec != nil {
			if w, tail, err := wcodec.Decode(rest); err == nil {
				if h, ok := edgeHTail(tail); ok {
					base.Weight, base.Handle = w, h
					return append(dst, base), true
				}
			}
		}
		h, ok := edgeHTail(rest)
		if !ok {
			return dst, false
		}
		base.Handle = h
		return append(dst, base), true

	case txn.OpSetEdgeLabelByHandle, txn.OpRemoveEdgeInstanceByHandle, txn.OpRemoveEdgeByHandle:
		label, tail, ok := readU16String(rest)
		if !ok {
			return dst, false
		}
		h, ok := trailingHandle(tail)
		if !ok {
			return dst, false
		}
		if op.Kind == txn.OpSetEdgeLabelByHandle {
			base.Label = label
		}
		base.Handle = h
		return append(dst, base), true

	case txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle:
		key, tail, ok := readU16String(rest)
		if !ok {
			return dst, false
		}
		base.Key = key
		if op.Kind == txn.OpSetEdgePropertyByHandle {
			v, after, err := decodeReplayPropertyValue(tail, op.LegacyTags)
			if err != nil {
				return dst, false
			}
			base.Value, tail = v, after
		}
		h, ok := trailingHandle(tail)
		if !ok {
			return dst, false
		}
		base.Handle = h
		return append(dst, base), true

	case txn.OpSetEdgePropertiesByHandle:
		var stack [16]edgePropertiesEntry
		h, entries, ok := decodeEdgePropertiesByHandle(rest, op.LegacyTags, stack[:0])
		if !ok {
			return dst, false
		}
		for i := range entries {
			dst = append(dst, txn.Op[N, W]{
				Kind: txn.OpSetEdgePropertyByHandle, Src: src, Dst: dstKey,
				Handle: h, Key: entries[i].key, Value: entries[i].val,
			})
		}
		return dst, true

	case txn.OpSetNodeProperty, txn.OpDelNodeProperty, txn.OpSetEdgeProperty, txn.OpDelEdgeProperty:
		key, tail, ok := readU16String(rest)
		if !ok {
			return dst, false
		}
		base.Key = key
		if op.Kind == txn.OpSetNodeProperty || op.Kind == txn.OpSetEdgeProperty {
			v, _, err := decodeReplayPropertyValue(tail, op.LegacyTags)
			if err != nil {
				return dst, false
			}
			base.Value = v
		}
		return append(dst, base), true
	}
	return dst, false
}
