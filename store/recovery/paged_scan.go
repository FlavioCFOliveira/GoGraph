package recovery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Analysis of the paged WAL tail (storage format §14.5, §14.6, §15.7 step 3).
//
// The active-transaction table is rebuilt without buffering the log. A stream
// holds at most one transaction at a time, from its TX_BEGIN to its COMMIT or
// END, so for each of the 4 096 streams the scan keeps only the last terminal
// event (TX_BEGIN, COMMIT, END) and the newest undo append and CLR after it,
// each with its record position. Once the scan ends, each stream resolves
// against its shard's capture position: an event at or above it is newer than
// the CHECKPOINT capture and overrides the captured entry; an event below it is
// already in the entry. The tables are fixed arrays: their size does not
// depend on the length of the log tail or of the checkpoint window.

// Charges of the recovery-time tables against PagedConfig.Acct: fixed tables
// are charged at their array sizes.
const (
	streamTrackBytes = 10*8 + 8
	attEntryBytes    = 40
	scratchBytes     = 2 * pagefile.PageSize
	ctxCheckEvery    = 256
)

// Terminal event kinds of a stream.
const (
	termNone uint8 = iota
	termBegin
	termEnd
)

// appendState reports what a record's undo blocks appended.
type appendState uint8

const (
	appendNone appendState = iota
	appendKnown
	appendUnknown
	appendImage
)

// streamTrack is the analysis state of one undo stream.
type streamTrack struct {
	termPos, termTx, termHdr uint64
	appPos, appTx, appPtr    uint64
	clrPos, clrTx, clrNxt    uint64
	maxSeq                   uint64
	termKind                 uint8
	hasApp, hasClr           bool
}

// pagedScan is the state of one RecoverPaged run. It is owned by the recovery
// goroutine.
type pagedScan struct {
	cfg       *PagedConfig
	tailErr   error
	streams   []streamTrack  // indexed by stream
	captured  []wal.ATTEntry // the checkpoint's ATT, indexed by stream
	ckptHW    []uint64       // the checkpoint's per-stream high-waters
	capPos    []uint64       // the checkpoint's per-shard capture positions
	undoLower map[uint64]uint16
	// deltaCommits counts the COMMIT records that carry count deltas (replayCounts).
	deltaCommits uint64
	rd           *redoer
	stats        PagedStats

	p0, end     uint64
	maxCommitTS uint64
	charged     int64
	ckptFound   bool
	// lastIsCkpt reports whether the last record scanned is the CHECKPOINT
	// record whose redo LSN is p0 (PagedOutcome.EndsAtCheckpoint).
	lastIsCkpt bool
}

// newPagedScan allocates the fixed tables, charging them to cfg.Acct.
func newPagedScan(cfg *PagedConfig, p0 uint64) (*pagedScan, error) {
	sc := &pagedScan{cfg: cfg, p0: p0}
	fixed := int64(mvcc.MaxUndoStreams) * (streamTrackBytes + attEntryBytes + 8)
	if !hostLittleEndian {
		fixed += scratchBytes
	}
	if err := sc.charge(fixed); err != nil {
		return nil, err
	}
	sc.streams = make([]streamTrack, mvcc.MaxUndoStreams)
	sc.captured = make([]wal.ATTEntry, mvcc.MaxUndoStreams)
	sc.ckptHW = make([]uint64, mvcc.MaxUndoStreams)
	sc.undoLower = make(map[uint64]uint16)
	sc.rd = &redoer{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, stats: &sc.stats, copies: !hostLittleEndian}
	return sc, nil
}

// The budget that was enough before a crash has to be enough after it, so what recovery
// charges must not grow with the log (rmp #4057). It charges the fixed tables, which every
// open needs. undoLower grows, by some 32 bytes for each undo page of 16 KiB in the log
// tail, and is not charged; the count deltas are read from the log a second time instead
// of being kept (replayCounts).

// charge reserves n bytes on the account, when one is configured.
func (sc *pagedScan) charge(n int64) error {
	if sc.cfg.Acct == nil || n <= 0 {
		return nil
	}
	if err := sc.cfg.Acct.Reserve(n); err != nil {
		return fmt.Errorf("recovery: paged recovery tables: %w", err)
	}
	sc.charged += n
	return nil
}

// release returns every reservation.
func (sc *pagedScan) release() {
	if sc.cfg.Acct != nil && sc.charged > 0 {
		sc.cfg.Acct.Release(sc.charged)
		sc.charged = 0
	}
}

// run scans the log from P0, redoing and analysing every record, and
// classifies the end of the log.
func (sc *pagedScan) run(ctx context.Context, log *wal.Log) error {
	first := true
	var n uint64
	for f := range log.Frames() {
		if f.Pos < sc.p0 {
			continue // no frame lies at the redo point: the reader began before it
		}
		if first {
			if f.Pos != sc.p0 {
				return pagedCorrupt(f.Pos, fmt.Sprintf("no frame starts at the redo position %d", sc.p0), nil)
			}
			first = false
		}
		if n%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		n++
		if err := sc.record(ctx, f); err != nil {
			return err
		}
	}
	sc.stats.Records = n
	tail := log.TailError()
	switch {
	case tail == nil, errors.Is(tail, wal.ErrTornFrame):
		sc.tailErr = tail
	case isUncleanTail(tail):
		sc.tailErr = tail
	case isContainerCorruption(tail):
		return fmt.Errorf("%w: WAL: %w", ErrPagedCorrupt, tail)
	default:
		return fmt.Errorf("recovery: read paged WAL: %w", tail)
	}
	end := log.TailOffset()
	if end < 0 || uint64(end) < sc.p0 {
		return pagedCorrupt(sc.p0, fmt.Sprintf("the log ends at %d, below the redo position", end), nil)
	}
	sc.end = uint64(end)
	if !sc.ckptFound && sc.p0 != 0 {
		return pagedCorrupt(sc.p0, "no CHECKPOINT record carries the control file's redo position", nil)
	}
	return nil
}

// record redoes and analyses the record of frame f.
func (sc *pagedScan) record(ctx context.Context, f wal.Frame) error {
	pos := f.Pos
	sc.lastIsCkpt = false
	rv, err := wal.DecodeRecord(f.Payload)
	if err != nil {
		return pagedCorrupt(pos, "v5 record", err)
	}
	lsn := pos + wal.PagedHeaderSize + uint64(len(f.Payload))
	txid := rv.TxID()
	stream := -1
	if txid != 0 {
		if txid < mvcc.TxIDBase || txid == mvcc.AbortedTS {
			return pagedCorrupt(pos, fmt.Sprintf("txid %#x outside the txid range", txid), nil)
		}
		stream = mvcc.TxIDStream(txid)
		st := &sc.streams[stream]
		st.maxSeq = max(st.maxSeq, mvcc.TxIDSeq(txid))
	}

	// Redo, and the undo pages' append positions.
	var (
		ptr   uint64
		state = appendNone
	)
	bc := rv.Blocks()
	for b, ok := bc.Next(); ok; b, ok = bc.Next() {
		if err := sc.rd.block(ctx, b, pos, lsn); err != nil {
			return err
		}
		if pagefile.FileKind(b.FileKind) != pagefile.FileKindUndo {
			continue
		}
		p, s, err := sc.trackUndo(b, txid, pos)
		if err != nil {
			return err
		}
		if s != appendNone {
			ptr, state = p, s
		}
	}

	// Analysis.
	main := rv.Main()
	switch rv.Type() {
	case wal.RecTxBegin:
		m, err := wal.DecodeTxBeginMain(main)
		if err != nil {
			return pagedCorrupt(pos, "TX_BEGIN main data", err)
		}
		if int(m.Stream) != stream {
			return pagedCorrupt(pos, fmt.Sprintf("TX_BEGIN of %#x names stream %d", txid, m.Stream), nil)
		}
		if state == appendKnown && ptr != m.TxHdrPtr {
			return pagedCorrupt(pos, "TX_BEGIN TXHDR pointer disagrees with its undo append", nil)
		}
		return sc.begin(stream, txid, m.TxHdrPtr, pos)
	case wal.RecWrite:
		m, err := wal.DecodeWriteMain(main)
		if err != nil {
			return pagedCorrupt(pos, "WRITE main data", err)
		}
		if state == appendKnown && ptr != m.UndoPtr {
			return pagedCorrupt(pos, "WRITE undo pointer disagrees with its undo append", nil)
		}
		return sc.appendUndo(stream, txid, m.UndoPtr, pos)
	case wal.RecCLR:
		nxt, err := wal.DecodeCLRMain(main)
		if err != nil {
			return pagedCorrupt(pos, "CLR main data", err)
		}
		return sc.clr(stream, txid, nxt, pos)
	case wal.RecCommit:
		v, err := wal.DecodeCommitMain(main)
		if err != nil {
			return pagedCorrupt(pos, "COMMIT main data", err)
		}
		sc.stats.Commits++
		sc.maxCommitTS = max(sc.maxCommitTS, v.CommitTS())
		if v.DeltaCount() > 0 {
			sc.deltaCommits++
		}
		return sc.endTx(stream, txid, pos)
	case wal.RecEnd:
		if _, err := wal.DecodeEndMain(main); err != nil {
			return pagedCorrupt(pos, "END main data", err)
		}
		return sc.endTx(stream, txid, pos)
	case wal.RecUndoPageInit:
		s, err := wal.DecodeUndoPageInitMain(main)
		if err != nil {
			return pagedCorrupt(pos, "UNDO_PAGE_INIT main data", err)
		}
		if int(s) != stream {
			return pagedCorrupt(pos, fmt.Sprintf("UNDO_PAGE_INIT of %#x names stream %d", txid, s), nil)
		}
	case wal.RecSMO:
		if _, err := wal.DecodeSMOMain(main); err != nil {
			return pagedCorrupt(pos, "SMO main data", err)
		}
	case wal.RecSys:
		if _, _, err := wal.DecodeSysMain(main); err != nil {
			return pagedCorrupt(pos, "SYS main data", err)
		}
		// A transactional SYS record that appends an undo record (an
		// overflow write carrying its CHAINALLOC) moves the chain head. Its main
		// data does not name the undo record, as that of a WRITE does: under an
		// image of the undo page it is the last one of the page (rmp #3970).
		if txid != 0 {
			switch state {
			case appendKnown, appendImage:
				return sc.appendUndo(stream, txid, ptr, pos)
			case appendUnknown:
				return pagedCorrupt(pos, "transactional SYS record whose undo record is not on its undo page, or on one with no image or INIT since the redo position", nil)
			}
		}
	case wal.RecPurge:
		if _, _, err := wal.DecodePurgeMain(main); err != nil {
			return pagedCorrupt(pos, "PURGE main data", err)
		}
	case wal.RecCheckpoint:
		v, err := wal.DecodeCheckpointMain(main)
		if err != nil {
			return pagedCorrupt(pos, "CHECKPOINT main data", err)
		}
		return sc.checkpoint(v, pos)
	}
	return nil
}

// trackUndo follows the free offset of undo page b.PageNo through block b and
// returns the pointer of the last undo record the block appended, with
// appendKnown, appendUnknown when the page's offset is not known (no image or
// INIT since P0), or appendNone. A block that is an image of the page holds no
// append, whatever the record did to the page. It returns appendImage when the last
// undo record of the page is a CHAINALLOC of txid, and appendUnknown otherwise: a
// record of any other kind names its undo record in its main data.
func (sc *pagedScan) trackUndo(b wal.BlockView, txid, pos uint64) (uint64, appendState, error) {
	page := b.PageNo
	lower, known := sc.undoLower[page]
	had := known
	if b.Flags&wal.BlockImage != 0 {
		// The image keeps the 32-byte header whole: the hole starts at or
		// after offset 32 (wal checkHole).
		if pagefile.PageType(b.Image[offPageType]) == pagefile.PageTypeUndo {
			lower := binary.LittleEndian.Uint16(b.Image[offLower:])
			ptr, ok := chainAllocOfImage(b, lower, txid)
			state := appendImage
			if !ok {
				state = appendUnknown
			}
			sc.undoLower[page] = lower
			return ptr, state, nil
		}
		delete(sc.undoLower, page)
		return 0, appendNone, nil
	}
	if b.Flags&wal.BlockOps == 0 {
		return 0, appendNone, nil
	}
	var (
		ptr   uint64
		state = appendNone
	)
	c := wal.NewOpCursor(b.Ops, 0)
	for {
		op, ok, err := c.Next()
		if err != nil {
			return 0, appendNone, pagedCorrupt(pos, fmt.Sprintf("ops of undo.bin page %d", page), err)
		}
		if !ok {
			break
		}
		switch op.Code {
		case wal.OpInit:
			known, lower = pagefile.PageType(op.PageType) == pagefile.PageTypeUndo, 0
		case wal.OpHdr:
			lower = op.Lower
		case wal.OpAppend:
			if !known {
				ptr, state = 0, appendUnknown
				continue
			}
			if len(op.Data) > pagefile.PageSize-int(lower) {
				return 0, appendNone, pagedCorrupt(pos, fmt.Sprintf("undo append overruns undo page %d", page), nil)
			}
			ptr, state = uint64(undo.MakePtr(page, lower)), appendKnown
			lower += uint16(len(op.Data)) //nolint:gosec // G115: len(op.Data) <= PageSize-lower, checked above
		}
	}
	if !known {
		if had {
			delete(sc.undoLower, page)
		}
		return ptr, state, nil
	}
	sc.undoLower[page] = lower
	return ptr, state, nil
}

// chainAllocOfImage returns the last undo record of the undo page image in b, whose
// records end at lower; ok is false when it is no CHAINALLOC of txid. The logger
// takes the image under the exclusive latch of the page that covers the append, so
// the record a WAL record appended is the last one of its image. The size of an
// undo record is in its trailer (§13.3).
func chainAllocOfImage(b wal.BlockView, lower uint16, txid uint64) (ptr uint64, ok bool) {
	off := int(lower) - undo.ChainAllocBytes
	if off < undo.PageHeaderBytes || int(lower) > pagefile.PageSize || off%8 != 0 ||
		b.HoleBytes > 0 && b.HoleOffset < lower {
		return 0, false
	}
	rec := b.Image[off:lower]
	if undo.Kind(rec[0]) != undo.KindChainAlloc || binary.LittleEndian.Uint64(rec[8:]) != txid ||
		binary.LittleEndian.Uint64(rec[undo.ChainAllocBytes-8:]) != undo.ChainAllocBytes {
		return 0, false
	}
	return uint64(undo.MakePtr(b.PageNo, uint16(off))), true
}

// checkpoint loads the CHECKPOINT record whose redo LSN is P0. Every
// CHECKPOINT record scanned raises the commit-timestamp floor and the stream
// high-waters: both only need to be at or above what was allocated.
func (sc *pagedScan) checkpoint(v wal.CheckpointView, pos uint64) error {
	sc.maxCommitTS = max(sc.maxCommitTS, v.MaxCommitTS())
	for i := range v.HighWaterCount() {
		if s, hw := v.HighWater(i); s < len(sc.ckptHW) {
			sc.ckptHW[s] = max(sc.ckptHW[s], hw)
		}
	}
	if v.RedoLSN() != sc.p0 || sc.ckptFound {
		return nil
	}
	shards := v.ShardCount()
	if shards == 0 && v.ATTCount() != 0 {
		return pagedCorrupt(pos, "CHECKPOINT carries ATT entries without shards", nil)
	}
	if err := sc.charge(int64(shards) * 8); err != nil {
		return err
	}
	sc.capPos = make([]uint64, shards)
	for i := range shards {
		sc.capPos[i] = v.CapturePos(i)
	}
	for i := range v.ATTCount() {
		e, _ := v.ATT(i)
		if e.TxID < mvcc.TxIDBase || e.TxID == mvcc.AbortedTS {
			return pagedCorrupt(pos, fmt.Sprintf("CHECKPOINT ATT entry %#x is not a txid", e.TxID), nil)
		}
		s := mvcc.TxIDStream(e.TxID)
		if int(e.Shard) != s%shards {
			return pagedCorrupt(pos, fmt.Sprintf("CHECKPOINT ATT entry %#x in shard %d, its stream maps to %d", e.TxID, e.Shard, s%shards), nil)
		}
		if sc.captured[s].TxID != 0 {
			return pagedCorrupt(pos, fmt.Sprintf("CHECKPOINT ATT holds two transactions on stream %d", s), nil)
		}
		sc.captured[s] = e
	}
	sc.ckptFound = true
	sc.lastIsCkpt = true
	return nil
}

// begin records TX_BEGIN of txid on stream s.
func (sc *pagedScan) begin(s int, txid, hdr, pos uint64) error {
	st := &sc.streams[s]
	if st.termKind == termBegin && st.termTx != txid {
		return pagedCorrupt(pos, fmt.Sprintf("TX_BEGIN of %#x on stream %d held by %#x", txid, s, st.termTx), nil)
	}
	st.termKind, st.termTx, st.termHdr, st.termPos = termBegin, txid, hdr, pos
	st.hasApp, st.hasClr = false, false
	return nil
}

// owns checks that txid may act on stream s after its last terminal event.
func (st *streamTrack) owns(s int, txid, pos uint64, what string) error {
	switch {
	case st.termKind == termBegin && st.termTx != txid:
		return pagedCorrupt(pos, fmt.Sprintf("%s of %#x on stream %d held by %#x", what, txid, s, st.termTx), nil)
	case st.termKind == termEnd:
		return pagedCorrupt(pos, fmt.Sprintf("%s of %#x on stream %d after its last transaction ended", what, txid, s), nil)
	}
	return nil
}

// appendUndo records a new undo chain head of txid.
func (sc *pagedScan) appendUndo(s int, txid, ptr, pos uint64) error {
	st := &sc.streams[s]
	if err := st.owns(s, txid, pos, "undo append"); err != nil {
		return err
	}
	st.hasApp, st.appTx, st.appPtr, st.appPos = true, txid, ptr, pos
	return nil
}

// clr records a CLR of txid: its rollback resumes at nxt.
func (sc *pagedScan) clr(s int, txid, nxt, pos uint64) error {
	st := &sc.streams[s]
	if err := st.owns(s, txid, pos, "CLR"); err != nil {
		return err
	}
	st.hasClr, st.clrTx, st.clrNxt, st.clrPos = true, txid, nxt, pos
	return nil
}

// endTx records COMMIT or END of txid: it never needs undo again.
func (sc *pagedScan) endTx(s int, txid, pos uint64) error {
	st := &sc.streams[s]
	if st.termKind == termBegin && st.termTx != txid {
		return pagedCorrupt(pos, fmt.Sprintf("end of %#x on stream %d held by %#x", txid, s, st.termTx), nil)
	}
	st.termKind, st.termTx, st.termHdr, st.termPos = termEnd, txid, 0, pos
	st.hasApp, st.hasClr = false, false
	return nil
}

// capture returns the capture position of stream s's shard: the position from
// which records override the checkpoint's entry.
func (sc *pagedScan) capture(s int) uint64 {
	if len(sc.capPos) == 0 {
		return sc.p0
	}
	return sc.capPos[s%len(sc.capPos)]
}

// losers resolves every stream against its capture position and returns the
// transactions that neither committed nor finished their rollback, in stream
// order, with their undo positions.
func (sc *pagedScan) losers() ([]wal.ATTEntry, error) {
	var out []wal.ATTEntry
	for s := range sc.streams {
		st := &sc.streams[s]
		cp := sc.capture(s)
		var e wal.ATTEntry
		if st.termKind != termNone && st.termPos >= cp {
			if st.termKind == termBegin {
				e = wal.ATTEntry{TxID: st.termTx, TxHdrPtr: st.termHdr, LastUndoPtr: st.termHdr, State: wal.ATTActive}
			}
		} else {
			e = sc.captured[s]
			// A terminal event below the capture position is in the
			// captured entry: a transaction begun there is captured, one
			// ended there is not.
			switch {
			case st.termKind == termBegin && e.TxID != st.termTx:
				return nil, pagedCorrupt(st.termPos, fmt.Sprintf("transaction %#x begun before the capture is absent from the checkpoint ATT", st.termTx), nil)
			case st.termKind == termEnd && e.TxID == st.termTx:
				return nil, pagedCorrupt(st.termPos, fmt.Sprintf("transaction %#x ended before the capture is in the checkpoint ATT", st.termTx), nil)
			}
		}
		if st.hasApp && st.appPos >= cp {
			if e.TxID != st.appTx {
				return nil, pagedCorrupt(st.appPos, fmt.Sprintf("undo append of %#x absent from the active-transaction table", st.appTx), nil)
			}
			e.LastUndoPtr = st.appPtr
		}
		if st.hasClr && st.clrPos >= cp {
			if e.TxID != st.clrTx {
				return nil, pagedCorrupt(st.clrPos, fmt.Sprintf("CLR of %#x absent from the active-transaction table", st.clrTx), nil)
			}
			e.UndoNxtPtr, e.State = st.clrNxt, wal.ATTAborting
		}
		if e.TxID == 0 {
			continue
		}
		if out == nil {
			out = make([]wal.ATTEntry, 0, 8)
		}
		out = append(out, e)
	}
	return out, nil
}

// highWaters returns, per stream, the larger of the checkpoint's high-water
// and the highest sequence the scan met.
func (sc *pagedScan) highWaters() []uint64 {
	hw := make([]uint64, len(sc.streams))
	for s := range sc.streams {
		hw[s] = max(sc.ckptHW[s], sc.streams[s].maxSeq)
	}
	return hw
}

// replayCounts replays the COMMIT deltas into counts, in log order (§15.7 step 6). It reads
// the log once more, from P0 to the end the scan found: nothing has been written to it since.
func (sc *pagedScan) replayCounts(ctx context.Context, counts *count.Counts, openLog func() (*wal.Log, error)) error {
	if sc.deltaCommits == 0 {
		return nil
	}
	log, err := openLog()
	if err != nil {
		return fmt.Errorf("recovery: read the log again: %w", err)
	}
	defer func() { _ = log.Close() }() // releases nothing (wal.Log.Close)
	var n, replayed uint64
	for f := range log.Frames() {
		if f.Pos < sc.p0 {
			continue
		}
		if f.Pos >= sc.end {
			break
		}
		n++
		if n%ctxCheckEvery == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			return pagedCorrupt(f.Pos, "v5 record", err)
		}
		if rv.Type() != wal.RecCommit {
			continue
		}
		v, err := wal.DecodeCommitMain(rv.Main())
		if err != nil {
			return pagedCorrupt(f.Pos, "COMMIT main data", err)
		}
		if v.DeltaCount() == 0 {
			continue
		}
		if err := counts.Replay(ctx, v); err != nil {
			return fmt.Errorf("recovery: replay count deltas of commit %d: %w", v.CommitTS(), err)
		}
		replayed++
		sc.stats.CountReplays++
	}
	if replayed != sc.deltaCommits {
		if tail := log.TailError(); tail != nil && !errors.Is(tail, wal.ErrTornFrame) && !isUncleanTail(tail) && !isContainerCorruption(tail) {
			return fmt.Errorf("recovery: read the log again: %w", tail) // an I/O error is no damage
		}
		return fmt.Errorf("recovery: read the log again: %d commits with count deltas, %d before: %w", replayed, sc.deltaCommits, errors.Join(log.TailError(), ErrPagedCorrupt))
	}
	return nil
}
