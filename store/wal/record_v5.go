package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// WAL v5 record codec (docs/storage-format-v1.md §14). A v5 frame
// ([PagedVersion]) carries exactly one record: a 16-byte record header, one
// 24-byte block reference per page the record touches, then per block in order
// its full-page image and its op stream, then the record's main data. The
// payload length equals the sum exactly.
//
// The codec is pure: it holds no state, allocates nothing on decode, and every
// function is safe for concurrent use on distinct buffers. Decoders follow the
// decoder rules of storage format §1.4: each field is loaded once, every offset
// and length is checked overflow-safely before indexing, no allocation is sized
// by a decoded value, and every loop is bounded by a format constant.

// Format constants of WAL v5 (storage format §2).
const (
	// PageSize is the page size of the paged engine's data files, in bytes
	// (storage format §2.1, compile-time). A full-page image is PageSize bytes
	// minus its elided hole. It is pagefile.PageSize, so the WAL and the data
	// files can never disagree on it (task 3411).
	PageSize = pagefile.PageSize
	// RecordHeaderBytes is the size of a v5 record header.
	RecordHeaderBytes = 16
	// BlockRefBytes is the size of one block reference.
	BlockRefBytes = 24
	// MaxBlocks is the largest number of blocks one record may reference.
	MaxBlocks = math.MaxUint8
	// MaxWriteRecordBytes bounds a WRITE record: two image blocks plus the
	// dynamic page (storage format §14.7); it sizes the WAL credit a writer
	// takes before the data X latch.
	MaxWriteRecordBytes = 3*PageSize + 256
	// MaxSMORecordBytes bounds an SMO record (storage format §14.7).
	MaxSMORecordBytes = (3*maxTreeHeight+1)*(PageSize+24) + 1024

	// pageHeaderBytes is the common page header size (storage format §4.1); no
	// op writes below it except INIT, which zeroes the page first.
	pageHeaderBytes = 32
	// maxTreeHeight is MaxTreeHeight of storage format §2.1.
	maxTreeHeight = 16
	// maxFileKind is the largest file kind (storage format §3.1: 1 nodes …
	// 6 undo).
	maxFileKind = 6
	// maxPageNo bounds a page number: a PagePtr holds 48 bits of it (§1.6).
	maxPageNo = 1<<48 - 1
)

// RecordType is the type byte of a v5 record (storage format §14.5). It is a
// plain value, safe for concurrent use.
type RecordType uint8

// Record types.
const (
	// RecWrite is a data change of transaction T: the data page (and its
	// dynamic page) plus the undo tail page receiving the undo record.
	RecWrite RecordType = 0x01
	// RecTxBegin appends T's TXHDR to its undo stream.
	RecTxBegin RecordType = 0x02
	// RecCommit marks T committed and carries its count-store deltas.
	RecCommit RecordType = 0x03
	// RecCLR is a compensation record of a rollback, carrying undo-next.
	RecCLR RecordType = 0x04
	// RecEnd closes a rollback: recovery never undoes T again.
	RecEnd RecordType = 0x05
	// RecUndoPageInit links a new undo page into a stream.
	RecUndoPageInit RecordType = 0x06
	// RecSMO is one B+tree structure modification (redo-only).
	RecSMO RecordType = 0x07
	// RecSys is a system change: token creation, meta set, id take, count
	// fold, statistics, overflow write, page free.
	RecSys RecordType = 0x08
	// RecPurge is a purge action on behalf of a purged transaction.
	RecPurge RecordType = 0x09
	// RecCheckpoint is a fuzzy-checkpoint record; it references no page.
	RecCheckpoint RecordType = 0x0A
)

// Block flags of a block reference (storage format §14.2).
const (
	// BlockImage marks a block carrying a full-page image.
	BlockImage uint8 = 1 << 0
	// BlockWillInit marks a block whose ops start with INIT: redo does not
	// read the page.
	BlockWillInit uint8 = 1 << 1
	// BlockOps marks a block carrying an op stream.
	BlockOps uint8 = 1 << 2

	blockFlagsKnown = BlockImage | BlockWillInit | BlockOps
)

// Errors of the v5 record codec.
var (
	// ErrRecordCorrupt reports a v5 record, op stream or main data that
	// violates the format. It is a corruption error: recovery fail-stops
	// (storage format §17).
	ErrRecordCorrupt = errors.New("wal: corrupt v5 record")
	// ErrRecordInvalid reports an encoder argument that would produce a
	// record the format forbids; nothing is appended.
	ErrRecordInvalid = errors.New("wal: invalid v5 record")
)

// recordCorrupt wraps [ErrRecordCorrupt] with a reason.
func recordCorrupt(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRecordCorrupt}, args...)...)
}

// recordInvalid wraps [ErrRecordInvalid] with a reason.
func recordInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRecordInvalid}, args...)...)
}

// txidRule is the txid constraint of a record type: 0 for system records,
// non-zero for transactional ones, either for SYS (storage format §14.5).
type txidRule uint8

const (
	txidZero txidRule = iota
	txidNonZero
	txidAny
)

// recordTxidRule returns the txid rule of t and false for an unknown type.
func recordTxidRule(t RecordType) (txidRule, bool) {
	switch t {
	case RecWrite, RecTxBegin, RecCommit, RecCLR, RecEnd, RecUndoPageInit, RecPurge:
		return txidNonZero, true
	case RecSMO, RecCheckpoint:
		return txidZero, true
	case RecSys:
		return txidAny, true
	default:
		return 0, false
	}
}

// checkRecordHead validates a record's type, txid and block count.
func checkRecordHead(t RecordType, txid uint64, blocks int) error {
	rule, ok := recordTxidRule(t)
	switch {
	case !ok:
		return fmt.Errorf("unknown record type 0x%02x", uint8(t))
	case rule == txidZero && txid != 0:
		return fmt.Errorf("record type 0x%02x carries txid %d, want 0", uint8(t), txid)
	case rule == txidNonZero && txid == 0:
		return fmt.Errorf("record type 0x%02x carries txid 0", uint8(t))
	case t == RecCheckpoint && blocks != 0:
		return fmt.Errorf("checkpoint record references %d blocks, want 0", blocks)
	}
	return nil
}

// checkBlockRef validates the fields of one block reference that do not depend
// on the payload: file kind, page number, flags, hole and ops presence. It is
// shared by the encoder and the decoder so both enforce the same rules.
func checkBlockRef(fileKind, flags uint8, holeOff, holeBytes uint16, pageNo uint64, opsBytes uint32) error {
	switch {
	case fileKind == 0 || fileKind > maxFileKind:
		return fmt.Errorf("file kind %d out of range 1..%d", fileKind, maxFileKind)
	case pageNo == 0 || pageNo > maxPageNo:
		return fmt.Errorf("page number %d out of range 1..2^48-1", pageNo)
	case flags&^blockFlagsKnown != 0:
		return fmt.Errorf("unknown block flags 0x%02x", flags)
	}
	image := flags&BlockImage != 0
	ops := flags&BlockOps != 0
	if image {
		if ops || flags&BlockWillInit != 0 {
			return fmt.Errorf("image block of page %d also carries ops or WILL_INIT", pageNo)
		}
		if err := checkHole(holeOff, holeBytes); err != nil {
			return err
		}
	} else if holeOff != 0 || holeBytes != 0 {
		return fmt.Errorf("block of page %d has a hole but no image", pageNo)
	}
	switch {
	case ops && opsBytes == 0:
		return fmt.Errorf("block of page %d sets OPS with no op bytes", pageNo)
	case !ops && opsBytes != 0:
		return fmt.Errorf("block of page %d has %d op bytes without OPS", pageNo, opsBytes)
	case flags&BlockWillInit != 0 && !ops:
		return fmt.Errorf("WILL_INIT block of page %d has no ops", pageNo)
	}
	return nil
}

// checkHole validates an image hole: empty (0, 0), or 8-aligned bounds inside
// the page body (storage format §4.1, §4.4).
func checkHole(off, n uint16) error {
	if n == 0 {
		if off != 0 {
			return fmt.Errorf("empty hole at offset %d, want 0", off)
		}
		return nil
	}
	if off < pageHeaderBytes || off%8 != 0 || n%8 != 0 || int(n) > PageSize-int(off) {
		return fmt.Errorf("hole [%d, %d+%d) outside the page body or not 8-aligned", off, off, n)
	}
	return nil
}

// Block is one page reference of a [Record] to encode.
//
// A Block borrows its slices for the duration of [EncodeRecord]; it carries no
// synchronisation and is not safe for concurrent mutation.
type Block struct {
	// FileKind is the data file (storage format §3.1, 1–6).
	FileKind uint8
	// PageNo is the page within the file (≥ 1, < 2^48).
	PageNo uint64
	// Image, when non-nil, is logged as a full-page image (BlockImage): the
	// whole page after the change, exactly [PageSize] bytes, with the hole
	// [HoleOffset, HoleOffset+HoleBytes) elided. An image block carries no ops.
	Image []byte
	// HoleOffset and HoleBytes delimit the elided hole of Image (the page's
	// [lower, upper)); both 0 for no hole or no image. The hole must be zero.
	HoleOffset uint16
	HoleBytes  uint16
	// WillInit marks a block whose Ops start with an INIT op (BlockWillInit).
	WillInit bool
	// Ops is the block's op stream, built with an [OpBuffer]; empty for an
	// image block.
	Ops []byte
}

// Record is one v5 record to encode with [EncodeRecord].
//
// A Record borrows its slices for the duration of [EncodeRecord]; it carries no
// synchronisation and is not safe for concurrent mutation.
type Record struct {
	Type   RecordType
	TxID   uint64
	Blocks []Block
	// Main is the record's main data, built with the main-data encoders
	// (for example [AppendWriteMain] or [AppendCheckpointMain]).
	Main []byte
}

// blockFlags returns the flags b encodes to.
func (b *Block) blockFlags() uint8 {
	var f uint8
	if b.Image != nil {
		f |= BlockImage
	}
	if b.WillInit {
		f |= BlockWillInit
	}
	if len(b.Ops) > 0 {
		f |= BlockOps
	}
	return f
}

// RecordSize returns the encoded size of r in bytes after validating it, or an
// [ErrRecordInvalid] error. It is the frame payload length [EncodeRecord]
// produces.
func RecordSize(r *Record) (int, error) {
	if len(r.Blocks) > MaxBlocks {
		return 0, recordInvalid("%d blocks, at most %d", len(r.Blocks), MaxBlocks)
	}
	if err := checkRecordHead(r.Type, r.TxID, len(r.Blocks)); err != nil {
		return 0, recordInvalid("%v", err)
	}
	if len(r.Main) > maxFrameSize {
		return 0, recordInvalid("main data of %d bytes exceeds the frame cap", len(r.Main))
	}
	size := RecordHeaderBytes + BlockRefBytes*len(r.Blocks) + len(r.Main)
	for i := range r.Blocks {
		b := &r.Blocks[i]
		if len(b.Ops) > maxFrameSize {
			return 0, recordInvalid("block %d: %d op bytes exceed the frame cap", i, len(b.Ops))
		}
		//nolint:gosec // G115: len(b.Ops) <= maxFrameSize (1<<30) checked above
		if err := checkBlockRef(b.FileKind, b.blockFlags(), b.HoleOffset, b.HoleBytes, b.PageNo, uint32(len(b.Ops))); err != nil {
			return 0, recordInvalid("block %d: %v", i, err)
		}
		if b.Image != nil {
			if len(b.Image) != PageSize {
				return 0, recordInvalid("block %d: image of %d bytes, want %d", i, len(b.Image), PageSize)
			}
			if !allZero(b.Image[b.HoleOffset : int(b.HoleOffset)+int(b.HoleBytes)]) {
				return 0, recordInvalid("block %d: image hole [%d, +%d) is not zero", i, b.HoleOffset, b.HoleBytes)
			}
			size += PageSize - int(b.HoleBytes)
		}
		if b.WillInit && OpCode(b.Ops[0]) != OpInit {
			return 0, recordInvalid("block %d: WILL_INIT ops start with 0x%02x, want INIT", i, b.Ops[0])
		}
		size += len(b.Ops)
	}
	// Checked after the blocks so a record without blocks — main data alone,
	// up to the cap, plus its header — is bounded too. size cannot overflow:
	// at most MaxBlocks blocks of a page image and a capped op stream each.
	if size > maxFrameSize {
		return 0, recordInvalid("record of %d bytes exceeds the frame cap of %d bytes", size, maxFrameSize)
	}
	return size, nil
}

// EncodeRecord appends the encoding of r to dst and returns the extended slice,
// the payload of one [PagedVersion] frame ([Writer.AppendRecord]). It validates
// r first ([RecordSize]) and appends nothing on an [ErrRecordInvalid] error. It
// grows dst at most once.
func EncodeRecord(dst []byte, r *Record) ([]byte, error) {
	size, err := RecordSize(r)
	if err != nil {
		return dst, err
	}
	dst = growBytes(dst, size)
	var h [RecordHeaderBytes]byte
	h[0] = uint8(r.Type)
	h[2] = uint8(len(r.Blocks)) //nolint:gosec // G115: len(r.Blocks) <= MaxBlocks checked by RecordSize
	//nolint:gosec // G115: len(r.Main) <= maxFrameSize checked by RecordSize
	binary.LittleEndian.PutUint32(h[4:8], uint32(len(r.Main)))
	binary.LittleEndian.PutUint64(h[8:16], r.TxID)
	dst = append(dst, h[:]...)
	for i := range r.Blocks {
		b := &r.Blocks[i]
		var ref [BlockRefBytes]byte
		ref[0] = b.FileKind
		ref[1] = b.blockFlags()
		binary.LittleEndian.PutUint16(ref[2:4], b.HoleOffset)
		binary.LittleEndian.PutUint16(ref[4:6], b.HoleBytes)
		binary.LittleEndian.PutUint64(ref[8:16], b.PageNo)
		//nolint:gosec // G115: len(b.Ops) <= maxFrameSize checked by RecordSize
		binary.LittleEndian.PutUint32(ref[16:20], uint32(len(b.Ops)))
		dst = append(dst, ref[:]...)
	}
	for i := range r.Blocks {
		b := &r.Blocks[i]
		if b.Image != nil {
			end := int(b.HoleOffset) + int(b.HoleBytes)
			dst = append(dst, b.Image[:b.HoleOffset]...)
			dst = append(dst, b.Image[end:]...)
		}
		dst = append(dst, b.Ops...)
	}
	return append(dst, r.Main...), nil
}

// growBytes returns dst with capacity for n more bytes, reallocating at most
// once.
func growBytes(dst []byte, n int) []byte {
	if cap(dst)-len(dst) >= n {
		return dst
	}
	out := make([]byte, len(dst), len(dst)+n)
	copy(out, dst)
	return out
}

// allZero reports whether every byte of b is zero.
func allZero(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// RecordView is a validated, decoded v5 record. It aliases the payload it was
// decoded from and allocates nothing; it is valid while that payload is not
// modified.
//
// A RecordView is an immutable value: it is safe for concurrent reads.
type RecordView struct {
	payload []byte
	// dataOff is the offset of the first block's data (after the refs);
	// mainOff the offset of the main data.
	dataOff int
	mainOff int
}

// DecodeRecord validates payload as one v5 record and returns a view of it. It
// checks the header, every block reference, the image and op lengths, that a
// WILL_INIT block's ops start with INIT, and that the payload length equals the
// sum exactly; any violation is an [ErrRecordCorrupt] error. It does not
// validate op streams beyond their first op code — a FIXED op needs the page's
// entry width — so the redo applier calls [ValidateOps] on each block's ops
// with the page's width before applying any of them.
func DecodeRecord(payload []byte) (RecordView, error) {
	if len(payload) < RecordHeaderBytes {
		return RecordView{}, recordCorrupt("payload of %d bytes is shorter than a record header", len(payload))
	}
	t := RecordType(payload[0])
	recFlags := payload[1]
	blocks := int(payload[2])
	reserved := payload[3]
	mainBytes := binary.LittleEndian.Uint32(payload[4:8])
	txid := binary.LittleEndian.Uint64(payload[8:16])
	if recFlags != 0 || reserved != 0 {
		return RecordView{}, recordCorrupt("record header reserved bits set (flags 0x%02x, reserved 0x%02x)", recFlags, reserved)
	}
	if err := checkRecordHead(t, txid, blocks); err != nil {
		return RecordView{}, recordCorrupt("%v", err)
	}
	refsEnd := RecordHeaderBytes + BlockRefBytes*blocks
	if refsEnd > len(payload) {
		return RecordView{}, recordCorrupt("%d block references overrun a %d-byte payload", blocks, len(payload))
	}
	// data is the cursor through the per-block data; it never exceeds
	// len(payload), which is at most maxFrameSize, so int arithmetic below
	// cannot overflow once each length is checked against the remainder.
	data := refsEnd
	for i := range blocks {
		ref := payload[RecordHeaderBytes+BlockRefBytes*i : RecordHeaderBytes+BlockRefBytes*(i+1)]
		fileKind, flags := ref[0], ref[1]
		holeOff := binary.LittleEndian.Uint16(ref[2:4])
		holeBytes := binary.LittleEndian.Uint16(ref[4:6])
		res1 := binary.LittleEndian.Uint16(ref[6:8])
		pageNo := binary.LittleEndian.Uint64(ref[8:16])
		opsBytes := binary.LittleEndian.Uint32(ref[16:20])
		res2 := binary.LittleEndian.Uint32(ref[20:24])
		if res1 != 0 || res2 != 0 {
			return RecordView{}, recordCorrupt("block %d: reserved bytes set", i)
		}
		if err := checkBlockRef(fileKind, flags, holeOff, holeBytes, pageNo, opsBytes); err != nil {
			return RecordView{}, recordCorrupt("block %d: %v", i, err)
		}
		if flags&BlockImage != 0 {
			img := PageSize - int(holeBytes)
			if img > len(payload)-data {
				return RecordView{}, recordCorrupt("block %d: image of %d bytes overruns the payload", i, img)
			}
			data += img
		}
		if int64(opsBytes) > int64(len(payload)-data) {
			return RecordView{}, recordCorrupt("block %d: %d op bytes overrun the payload", i, opsBytes)
		}
		if flags&BlockWillInit != 0 && OpCode(payload[data]) != OpInit {
			return RecordView{}, recordCorrupt("block %d: WILL_INIT ops start with 0x%02x, want INIT", i, payload[data])
		}
		data += int(opsBytes)
	}
	if int64(mainBytes) != int64(len(payload)-data) {
		return RecordView{}, recordCorrupt("main data of %d bytes, payload holds %d after the blocks", mainBytes, len(payload)-data)
	}
	return RecordView{payload: payload, dataOff: refsEnd, mainOff: data}, nil
}

// Type returns the record type.
func (r RecordView) Type() RecordType { return RecordType(r.payload[0]) }

// TxID returns the record's txid (0 for a system record).
func (r RecordView) TxID() uint64 { return binary.LittleEndian.Uint64(r.payload[8:16]) }

// BlockCount returns the number of blocks the record references.
func (r RecordView) BlockCount() int { return int(r.payload[2]) }

// Main returns the record's main data, aliasing the payload.
func (r RecordView) Main() []byte { return r.payload[r.mainOff:] }

// Blocks returns a cursor over the record's blocks in order.
func (r RecordView) Blocks() BlockCursor {
	return BlockCursor{payload: r.payload, n: r.BlockCount(), data: r.dataOff}
}

// BlockCursor walks the blocks of a [RecordView] in order without allocating.
//
// A BlockCursor is a small mutable value owned by one goroutine; it is not safe
// for concurrent use.
type BlockCursor struct {
	payload []byte
	i, n    int
	data    int
}

// Next returns the next block and true, or a zero BlockView and false after the
// last one. The record was validated by [DecodeRecord], so Next cannot fail.
func (c *BlockCursor) Next() (BlockView, bool) {
	if c.i >= c.n {
		return BlockView{}, false
	}
	ref := c.payload[RecordHeaderBytes+BlockRefBytes*c.i : RecordHeaderBytes+BlockRefBytes*(c.i+1)]
	b := BlockView{
		FileKind:   ref[0],
		Flags:      ref[1],
		HoleOffset: binary.LittleEndian.Uint16(ref[2:4]),
		HoleBytes:  binary.LittleEndian.Uint16(ref[4:6]),
		PageNo:     binary.LittleEndian.Uint64(ref[8:16]),
	}
	if b.Flags&BlockImage != 0 {
		n := PageSize - int(b.HoleBytes)
		b.Image = c.payload[c.data : c.data+n : c.data+n]
		c.data += n
	}
	ops := int(binary.LittleEndian.Uint32(ref[16:20]))
	if ops > 0 {
		b.Ops = c.payload[c.data : c.data+ops : c.data+ops]
		c.data += ops
	}
	c.i++
	return b, true
}

// BlockView is one decoded block reference with its image and ops, aliasing the
// record payload.
//
// A BlockView is an immutable value: it is safe for concurrent reads.
type BlockView struct {
	PageNo     uint64
	Image      []byte // PageSize − HoleBytes bytes when Flags has BlockImage
	Ops        []byte // the op stream when Flags has BlockOps
	HoleOffset uint16
	HoleBytes  uint16
	FileKind   uint8
	Flags      uint8
}

// RestoreImage writes the block's full-page image into page (exactly
// [PageSize] bytes) with the hole zero-filled (storage format §14.3). The
// caller then sets the page LSN to the record's LSN. It returns an
// [ErrRecordInvalid] error, writing nothing, when the block has no image or
// page has the wrong size.
func (b BlockView) RestoreImage(page []byte) error {
	if b.Flags&BlockImage == 0 || len(b.Image) != PageSize-int(b.HoleBytes) {
		return recordInvalid("block of page %d carries no image", b.PageNo)
	}
	if len(page) != PageSize {
		return recordInvalid("restore target of %d bytes, want %d", len(page), PageSize)
	}
	off, end := int(b.HoleOffset), int(b.HoleOffset)+int(b.HoleBytes)
	copy(page[:off], b.Image[:off])
	clear(page[off:end])
	copy(page[end:], b.Image[off:])
	return nil
}
