package wal

import (
	"encoding/binary"
	"math"
)

// Main data of the v5 record types (docs/storage-format-v1.md §14.5, §14.6).
// Encoders append to a caller buffer; decoders take the main data of a record
// decoded by [DecodeRecord], check its exact length and reserved fields, and
// return plain values or allocation-free views. Every function is pure and safe
// for concurrent use on distinct buffers.

// Fixed main-data sizes.
const (
	writeMainBytes        = 16
	txBeginMainBytes      = 16
	commitMainFixedBytes  = 24
	countDeltaBytes       = 32
	clrMainBytes          = 8
	endMainBytes          = 8
	undoPageInitMainBytes = 2
	smoMainBytes          = 5
	checkpointFixedBytes  = 24
	// checkpointHWBytes is one high-water entry of a CHECKPOINT record:
	// stream u16, high-water u64 (storage format §14.6, D556).
	checkpointHWBytes = 10
	attEntryBytes     = 40
	// maxUndoStreams is MaxUndoStreams of storage format §2.1: the checkpoint's
	// stream count never exceeds it.
	maxUndoStreams = 4096
)

// WriteMain is the main data of a WRITE record. It is a plain value, safe for
// concurrent reads.
type WriteMain struct {
	// UndoPtr is the PagePtr of the undo record this write appended.
	UndoPtr uint64
	// CID is the command id of the write inside its transaction.
	CID uint32
}

// AppendWriteMain appends m's encoding: cid u32, reserved u32, undoPtr u64.
func AppendWriteMain(dst []byte, m WriteMain) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, m.CID)
	dst = binary.LittleEndian.AppendUint32(dst, 0)
	return binary.LittleEndian.AppendUint64(dst, m.UndoPtr)
}

// DecodeWriteMain decodes a WRITE record's main data.
func DecodeWriteMain(main []byte) (WriteMain, error) {
	if len(main) != writeMainBytes || binary.LittleEndian.Uint32(main[4:8]) != 0 {
		return WriteMain{}, recordCorrupt("WRITE main data of %d bytes or reserved set", len(main))
	}
	return WriteMain{CID: binary.LittleEndian.Uint32(main[0:4]), UndoPtr: binary.LittleEndian.Uint64(main[8:16])}, nil
}

// TxBeginMain is the main data of a TX_BEGIN record. It is a plain value, safe
// for concurrent reads.
type TxBeginMain struct {
	// TxHdrPtr is the PagePtr of the transaction's TXHDR undo record.
	TxHdrPtr uint64
	// Stream is the undo stream the transaction writes.
	Stream uint16
}

// AppendTxBeginMain appends m's encoding: stream u16, 6 reserved bytes,
// txHdrPtr u64.
func AppendTxBeginMain(dst []byte, m TxBeginMain) []byte {
	dst = binary.LittleEndian.AppendUint16(dst, m.Stream)
	dst = append(dst, 0, 0, 0, 0, 0, 0)
	return binary.LittleEndian.AppendUint64(dst, m.TxHdrPtr)
}

// DecodeTxBeginMain decodes a TX_BEGIN record's main data.
func DecodeTxBeginMain(main []byte) (TxBeginMain, error) {
	if len(main) != txBeginMainBytes || !allZero(main[2:8]) {
		return TxBeginMain{}, recordCorrupt("TX_BEGIN main data of %d bytes or reserved set", len(main))
	}
	m := TxBeginMain{Stream: binary.LittleEndian.Uint16(main[0:2]), TxHdrPtr: binary.LittleEndian.Uint64(main[8:16])}
	if int(m.Stream) >= maxUndoStreams {
		return TxBeginMain{}, recordCorrupt("TX_BEGIN stream %d out of range", m.Stream)
	}
	return m, nil
}

// CountDelta is one count-store delta a COMMIT record carries: the counter key
// (storage format §12.7) and the signed change. It is a plain value, safe for
// concurrent reads.
type CountDelta struct {
	Key   [24]byte
	Delta int64
}

// CommitMain is the main data of a COMMIT record to encode.
//
// It borrows Deltas for the duration of [AppendCommitMain]; it is not safe for
// concurrent mutation.
type CommitMain struct {
	Deltas   []CountDelta
	CommitTS uint64
	TxHdrPtr uint64
}

// AppendCommitMain appends m's encoding: commitTS u64, txHdrPtr u64,
// deltaCount u32, reserved u32, then each delta as key (24 B) and delta i64. It
// returns an [ErrRecordInvalid] error, appending nothing, when the deltas do
// not fit a frame.
func AppendCommitMain(dst []byte, m CommitMain) ([]byte, error) {
	if len(m.Deltas) > (maxFrameSize-commitMainFixedBytes)/countDeltaBytes {
		return dst, recordInvalid("COMMIT with %d count deltas exceeds the frame cap", len(m.Deltas))
	}
	dst = growBytes(dst, commitMainFixedBytes+countDeltaBytes*len(m.Deltas))
	dst = binary.LittleEndian.AppendUint64(dst, m.CommitTS)
	dst = binary.LittleEndian.AppendUint64(dst, m.TxHdrPtr)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.Deltas))) //nolint:gosec // G115: bounded by the frame cap above
	dst = binary.LittleEndian.AppendUint32(dst, 0)
	for i := range m.Deltas {
		dst = append(dst, m.Deltas[i].Key[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(m.Deltas[i].Delta)) //nolint:gosec // G115: two's-complement bit copy of an i64 field
	}
	return dst, nil
}

// CommitView is a decoded COMMIT main data, aliasing the record.
//
// A CommitView is an immutable value: it is safe for concurrent reads.
type CommitView struct {
	main []byte
	n    int
}

// DecodeCommitMain decodes a COMMIT record's main data.
func DecodeCommitMain(main []byte) (CommitView, error) {
	if len(main) < commitMainFixedBytes || binary.LittleEndian.Uint32(main[20:24]) != 0 {
		return CommitView{}, recordCorrupt("COMMIT main data of %d bytes or reserved set", len(main))
	}
	n := binary.LittleEndian.Uint32(main[16:20])
	if int64(n)*countDeltaBytes != int64(len(main)-commitMainFixedBytes) {
		return CommitView{}, recordCorrupt("COMMIT declares %d deltas in %d bytes", n, len(main)-commitMainFixedBytes)
	}
	return CommitView{main: main, n: int(n)}, nil
}

// CommitTS returns the transaction's commit timestamp.
func (v CommitView) CommitTS() uint64 { return binary.LittleEndian.Uint64(v.main[0:8]) }

// TxHdrPtr returns the PagePtr of the transaction's TXHDR.
func (v CommitView) TxHdrPtr() uint64 { return binary.LittleEndian.Uint64(v.main[8:16]) }

// DeltaCount returns the number of count deltas.
func (v CommitView) DeltaCount() int { return v.n }

// Delta returns delta i (0 ≤ i < DeltaCount) and false when i is out of range.
func (v CommitView) Delta(i int) (CountDelta, bool) {
	if i < 0 || i >= v.n {
		return CountDelta{}, false
	}
	e := v.main[commitMainFixedBytes+countDeltaBytes*i:]
	var d CountDelta
	copy(d.Key[:], e[:24])
	d.Delta = int64(binary.LittleEndian.Uint64(e[24:32])) //nolint:gosec // G115: two's-complement bit copy of an i64 field
	return d, true
}

// AppendCLRMain appends a CLR record's main data: undoNxtPtr u64, the next undo
// record to undo (the TXHDR pointer when none remains).
func AppendCLRMain(dst []byte, undoNxtPtr uint64) []byte {
	return binary.LittleEndian.AppendUint64(dst, undoNxtPtr)
}

// DecodeCLRMain decodes a CLR record's main data into its undo-next pointer.
func DecodeCLRMain(main []byte) (uint64, error) {
	if len(main) != clrMainBytes {
		return 0, recordCorrupt("CLR main data of %d bytes", len(main))
	}
	return binary.LittleEndian.Uint64(main), nil
}

// AppendEndMain appends an END record's main data: txHdrPtr u64.
func AppendEndMain(dst []byte, txHdrPtr uint64) []byte {
	return binary.LittleEndian.AppendUint64(dst, txHdrPtr)
}

// DecodeEndMain decodes an END record's main data into its TXHDR pointer.
func DecodeEndMain(main []byte) (uint64, error) {
	if len(main) != endMainBytes {
		return 0, recordCorrupt("END main data of %d bytes", len(main))
	}
	return binary.LittleEndian.Uint64(main), nil
}

// AppendUndoPageInitMain appends an UNDO_PAGE_INIT record's main data:
// stream u16.
func AppendUndoPageInitMain(dst []byte, stream uint16) []byte {
	return binary.LittleEndian.AppendUint16(dst, stream)
}

// DecodeUndoPageInitMain decodes an UNDO_PAGE_INIT record's main data into its
// stream.
func DecodeUndoPageInitMain(main []byte) (uint16, error) {
	if len(main) != undoPageInitMainBytes {
		return 0, recordCorrupt("UNDO_PAGE_INIT main data of %d bytes", len(main))
	}
	s := binary.LittleEndian.Uint16(main)
	if int(s) >= maxUndoStreams {
		return 0, recordCorrupt("UNDO_PAGE_INIT stream %d out of range", s)
	}
	return s, nil
}

// SMOKind is the kind of a B+tree structure modification (storage format
// §14.5). It is a plain value, safe for concurrent use.
type SMOKind uint8

// SMO kinds.
const (
	SMOSplit SMOKind = iota + 1
	SMOMerge
	SMORedistribute
	SMORootGrow
	SMORootShrink
	SMOSubTreeCreate
	SMOSubTreeDrop
)

// SMOMain is the main data of an SMO record. It is a plain value, safe for
// concurrent reads.
type SMOMain struct {
	TreeID uint32
	Kind   SMOKind
}

// AppendSMOMain appends m's encoding: treeID u32, smoKind u8.
func AppendSMOMain(dst []byte, m SMOMain) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, m.TreeID)
	return append(dst, uint8(m.Kind))
}

// DecodeSMOMain decodes an SMO record's main data.
func DecodeSMOMain(main []byte) (SMOMain, error) {
	if len(main) != smoMainBytes {
		return SMOMain{}, recordCorrupt("SMO main data of %d bytes", len(main))
	}
	m := SMOMain{TreeID: binary.LittleEndian.Uint32(main[0:4]), Kind: SMOKind(main[4])}
	if m.Kind < SMOSplit || m.Kind > SMOSubTreeDrop {
		return SMOMain{}, recordCorrupt("SMO kind %d out of range", m.Kind)
	}
	return m, nil
}

// SysKind is the kind of a SYS record (storage format §14.5). It is a plain
// value, safe for concurrent use.
type SysKind uint8

// SYS kinds.
const (
	SysTokenCreate SysKind = iota + 1
	SysMetaSet
	SysIDTake
	SysCountFold
	SysStatsPut
	SysOvfWrite
	SysPageFree
	// SysIDReturn returns never-used ids to a free-id tree (FREE_NODE_IDS,
	// FREE_REL_IDS): Close's unused extents and allocator returns (storage
	// format amendment, sprint 382 DECISION 542, task 3436). Its blocks are
	// the free-id leaf changes; its body is empty.
	SysIDReturn
	// SysPageRetire marks pages RETIRED (space-map code 3) ahead of a tree
	// release (DECISION 542, task 3436). Its blocks are SPACE_MAP pages with
	// MAP_SET ops; its body is empty.
	SysPageRetire
	// SysMapInit creates the SPACE_MAP page of a group: its blocks are the meta page
	// (META_SET of the group count) and the new page (INIT); its body is empty (rmp #3996).
	SysMapInit
)

// PurgeKind is the kind of a PURGE record (storage format §14.5). It is a plain
// value, safe for concurrent use.
type PurgeKind uint8

// PURGE kinds.
const (
	// PurgeRemove clears what a purged transaction left behind: slot, free-id
	// bit, run or chain, stale index entries.
	PurgeRemove PurgeKind = 1
	// PurgeAdvance advances an undo stream's directory entry and frees its
	// undo pages.
	PurgeAdvance PurgeKind = 2
)

// AppendSysMain appends a SYS record's main data: sysKind u8 followed by body,
// whose layout belongs to the kind's owner (the page changes themselves are
// the record's blocks).
func AppendSysMain(dst []byte, kind SysKind, body []byte) []byte {
	return append(append(dst, uint8(kind)), body...)
}

// DecodeSysMain decodes a SYS record's main data into its kind and body (which
// aliases main).
func DecodeSysMain(main []byte) (SysKind, []byte, error) {
	if len(main) < 1 || SysKind(main[0]) < SysTokenCreate || SysKind(main[0]) > SysMapInit {
		return 0, nil, recordCorrupt("SYS main data without a valid kind")
	}
	return SysKind(main[0]), main[1:], nil
}

// AppendPurgeMain appends a PURGE record's main data: purgeKind u8 followed by
// body, whose layout belongs to the purge component.
func AppendPurgeMain(dst []byte, kind PurgeKind, body []byte) []byte {
	return append(append(dst, uint8(kind)), body...)
}

// DecodePurgeMain decodes a PURGE record's main data into its kind and body
// (which aliases main).
func DecodePurgeMain(main []byte) (PurgeKind, []byte, error) {
	if len(main) < 1 || (PurgeKind(main[0]) != PurgeRemove && PurgeKind(main[0]) != PurgeAdvance) {
		return 0, nil, recordCorrupt("PURGE main data without a valid kind")
	}
	return PurgeKind(main[0]), main[1:], nil
}

// ATTState is the state of an active-transaction-table entry. It is a plain
// value, safe for concurrent use.
type ATTState uint8

// ATT states.
const (
	ATTActive   ATTState = 1
	ATTAborting ATTState = 2
)

// ATTEntry is one active-transaction-table entry of a CHECKPOINT record: a
// transaction that had begun and not ended when its shard was captured, with
// its undo chain head. It is a plain value, safe for concurrent reads.
type ATTEntry struct {
	TxID        uint64
	TxHdrPtr    uint64
	LastUndoPtr uint64 // the transaction's newest undo record (undo chain head)
	UndoNxtPtr  uint64 // next record to undo after the last CLR; 0 = none
	Shard       uint16
	State       ATTState
}

// CheckpointMain is the main data of a CHECKPOINT record to encode (storage
// format §14.6).
//
// It borrows its slices for the duration of [AppendCheckpointMain]; it is not
// safe for concurrent mutation.
type CheckpointMain struct {
	// StreamHighWater holds, per undo stream, the txid sequence high-water
	// (invariant I5), indexed by stream; its length is at most 4 096, and a
	// stream past its end has high-water 0. Only the non-zero high-waters are
	// encoded (§14.6, D556).
	StreamHighWater []uint64
	// CapturePos holds, per ATT shard, the log position its capture covers
	// (each ≥ RedoLSN).
	CapturePos []uint64
	// ATT is the active-transaction table.
	ATT []ATTEntry
	// RedoLSN is P0, the redo start point.
	RedoLSN uint64
	// MaxCommitTS is the largest commit timestamp allocated before the
	// checkpoint.
	MaxCommitTS uint64
}

// checkpointSize returns the encoded size of a checkpoint with the given
// counts — hws non-zero stream high-waters — or false when it exceeds the
// frame cap.
func checkpointSize(hws, shards, entries int64) (int, bool) {
	n := checkpointFixedBytes + checkpointHWBytes*hws + 8*shards + attEntryBytes*entries
	if n > maxFrameSize {
		return 0, false
	}
	return int(n), true
}

// AppendCheckpointMain appends m's encoding (storage format §14.6). It returns
// an [ErrRecordInvalid] error, appending nothing, when a count exceeds its
// field or the frame cap, a capture position is below RedoLSN, or an ATT entry
// is malformed.
func AppendCheckpointMain(dst []byte, m *CheckpointMain) ([]byte, error) {
	if len(m.StreamHighWater) > maxUndoStreams || len(m.CapturePos) > math.MaxUint16 || int64(len(m.ATT)) > math.MaxUint32 {
		return dst, recordInvalid("checkpoint with %d streams, %d shards, %d ATT entries", len(m.StreamHighWater), len(m.CapturePos), len(m.ATT))
	}
	hws := 0
	for _, v := range m.StreamHighWater {
		if v != 0 {
			hws++
		}
	}
	size, ok := checkpointSize(int64(hws), int64(len(m.CapturePos)), int64(len(m.ATT)))
	if !ok {
		return dst, recordInvalid("checkpoint exceeds the frame cap")
	}
	shards := len(m.CapturePos)
	for _, p := range m.CapturePos {
		if p < m.RedoLSN {
			return dst, recordInvalid("ATT capture position %d below the redo LSN %d", p, m.RedoLSN)
		}
	}
	for i := range m.ATT {
		e := &m.ATT[i]
		if e.TxID == 0 || (e.State != ATTActive && e.State != ATTAborting) || int(e.Shard) >= shards {
			return dst, recordInvalid("ATT entry %d: txid %d state %d shard %d", i, e.TxID, e.State, e.Shard)
		}
	}
	dst = growBytes(dst, size)
	dst = binary.LittleEndian.AppendUint64(dst, m.RedoLSN)
	dst = binary.LittleEndian.AppendUint64(dst, m.MaxCommitTS)
	dst = binary.LittleEndian.AppendUint16(dst, uint16(hws))        // hws <= len(StreamHighWater) <= maxUndoStreams, checked above
	dst = binary.LittleEndian.AppendUint16(dst, uint16(shards))     //nolint:gosec // G115: <= MaxUint16 checked above
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.ATT))) //nolint:gosec // G115: <= MaxUint32 checked above
	for s, v := range m.StreamHighWater {
		if v != 0 {
			dst = binary.LittleEndian.AppendUint16(dst, uint16(s)) // s < maxUndoStreams, checked above
			dst = binary.LittleEndian.AppendUint64(dst, v)
		}
	}
	for _, v := range m.CapturePos {
		dst = binary.LittleEndian.AppendUint64(dst, v)
	}
	for i := range m.ATT {
		e := &m.ATT[i]
		dst = binary.LittleEndian.AppendUint64(dst, e.TxID)
		dst = binary.LittleEndian.AppendUint64(dst, e.TxHdrPtr)
		dst = binary.LittleEndian.AppendUint64(dst, e.LastUndoPtr)
		dst = binary.LittleEndian.AppendUint64(dst, e.UndoNxtPtr)
		dst = append(dst, uint8(e.State), 0)
		dst = binary.LittleEndian.AppendUint16(dst, e.Shard)
		dst = binary.LittleEndian.AppendUint32(dst, 0)
	}
	return dst, nil
}

// CheckpointView is a validated CHECKPOINT main data, aliasing the record. Its
// accessors allocate nothing, so a checkpoint of any size is read without an
// allocation sized by a decoded count.
//
// A CheckpointView is an immutable value: it is safe for concurrent reads.
type CheckpointView struct {
	main    []byte
	hws     int
	shards  int
	entries int
}

// DecodeCheckpointMain validates a CHECKPOINT record's main data: exact length,
// high-water count ≤ 4 096 with streams strictly ascending, each below 4 096
// and with a non-zero high-water, every capture position ≥ the redo LSN, and
// every ATT entry's txid, state, shard and reserved bytes.
func DecodeCheckpointMain(main []byte) (CheckpointView, error) {
	if len(main) < checkpointFixedBytes {
		return CheckpointView{}, recordCorrupt("CHECKPOINT main data of %d bytes", len(main))
	}
	hws := int(binary.LittleEndian.Uint16(main[16:18]))
	shards := int(binary.LittleEndian.Uint16(main[18:20]))
	entries := int64(binary.LittleEndian.Uint32(main[20:24]))
	if hws > maxUndoStreams {
		return CheckpointView{}, recordCorrupt("CHECKPOINT high-water count %d exceeds %d", hws, maxUndoStreams)
	}
	size, ok := checkpointSize(int64(hws), int64(shards), entries)
	if !ok || size != len(main) {
		return CheckpointView{}, recordCorrupt("CHECKPOINT counts (%d, %d, %d) do not match %d bytes", hws, shards, entries, len(main))
	}
	// entries is bounded by the size check: entries*40 <= len(main).
	v := CheckpointView{main: main, hws: hws, shards: shards, entries: int(entries)}
	prev := -1
	for i := range hws {
		s, hw := v.HighWater(i)
		if s <= prev || s >= maxUndoStreams || hw == 0 {
			return CheckpointView{}, recordCorrupt("CHECKPOINT high-water entry %d (stream %d, %d) is malformed", i, s, hw)
		}
		prev = s
	}
	redo := v.RedoLSN()
	for i := range v.shards {
		if v.CapturePos(i) < redo {
			return CheckpointView{}, recordCorrupt("CHECKPOINT shard %d capture position below the redo LSN %d", i, redo)
		}
	}
	base := v.attBase()
	for i := range v.entries {
		e := main[base+attEntryBytes*i : base+attEntryBytes*(i+1)]
		st := ATTState(e[32])
		shard := binary.LittleEndian.Uint16(e[34:36])
		if binary.LittleEndian.Uint64(e[0:8]) == 0 || (st != ATTActive && st != ATTAborting) ||
			e[33] != 0 || binary.LittleEndian.Uint32(e[36:40]) != 0 || int(shard) >= v.shards {
			return CheckpointView{}, recordCorrupt("CHECKPOINT ATT entry %d is malformed", i)
		}
	}
	return v, nil
}

// RedoLSN returns P0, the redo start point.
func (v CheckpointView) RedoLSN() uint64 { return binary.LittleEndian.Uint64(v.main[0:8]) }

// MaxCommitTS returns the largest commit timestamp allocated before the
// checkpoint.
func (v CheckpointView) MaxCommitTS() uint64 { return binary.LittleEndian.Uint64(v.main[8:16]) }

// HighWaterCount returns the number of streams with a non-zero txid
// sequence high-water; every other stream's high-water is 0.
func (v CheckpointView) HighWaterCount() int { return v.hws }

// HighWater returns entry i: a stream and its non-zero txid sequence
// high-water, in strictly ascending stream order; (-1, 0) when i is out of
// range.
func (v CheckpointView) HighWater(i int) (stream int, hw uint64) {
	if i < 0 || i >= v.hws {
		return -1, 0
	}
	e := v.main[checkpointFixedBytes+checkpointHWBytes*i:]
	return int(binary.LittleEndian.Uint16(e[0:2])), binary.LittleEndian.Uint64(e[2:10])
}

// ShardCount returns the number of ATT shards.
func (v CheckpointView) ShardCount() int { return v.shards }

// CapturePos returns shard i's capture position; 0 when i is out of range.
func (v CheckpointView) CapturePos(i int) uint64 {
	if i < 0 || i >= v.shards {
		return 0
	}
	return binary.LittleEndian.Uint64(v.main[checkpointFixedBytes+checkpointHWBytes*v.hws+8*i:])
}

// ATTCount returns the number of active-transaction-table entries.
func (v CheckpointView) ATTCount() int { return v.entries }

// ATT returns entry i and true, or false when i is out of range.
func (v CheckpointView) ATT(i int) (ATTEntry, bool) {
	if i < 0 || i >= v.entries {
		return ATTEntry{}, false
	}
	e := v.main[v.attBase()+attEntryBytes*i:]
	return ATTEntry{
		TxID:        binary.LittleEndian.Uint64(e[0:8]),
		TxHdrPtr:    binary.LittleEndian.Uint64(e[8:16]),
		LastUndoPtr: binary.LittleEndian.Uint64(e[16:24]),
		UndoNxtPtr:  binary.LittleEndian.Uint64(e[24:32]),
		State:       ATTState(e[32]),
		Shard:       binary.LittleEndian.Uint16(e[34:36]),
	}, true
}

// attBase is the offset of the first ATT entry.
func (v CheckpointView) attBase() int {
	return checkpointFixedBytes + checkpointHWBytes*v.hws + 8*v.shards
}
