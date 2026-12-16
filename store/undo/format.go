package undo

import (
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Byte layouts of docs/storage-format-v1.md §13 (undo store), §1.6 (PagePtr)
// and §2 (constants). Every function here is pure and safe for concurrent use
// on distinct buffers. Decoders follow §1.4: each field is loaded once, every
// offset and length is checked overflow-safely before use, nothing is
// allocated, and every loop is bounded by a format constant.

// Format constants (§2.1, §2.2, §13).
const (
	// PageHeaderBytes is the undo page header: the common header (32 B) plus
	// pageSeq, prevPage, nextPage, streamID and firstTxHdrOff (§13.1).
	PageHeaderBytes = 64
	// PayloadBytes is the record space of one undo page (§2.2).
	PayloadBytes = pagefile.PageSize - PageHeaderBytes
	// FrameBytes is the fixed frame of every undo record: an 8-byte header
	// and an 8-byte trailer (§13.3).
	FrameBytes = 16
	// TxHdrBytes is the size of a TXHDR record.
	TxHdrBytes = 48
	// UpdateFixedBytes is the size of an UPDATE record without its key and
	// before-image.
	UpdateFixedBytes = 72
	// IndexInsertFixedBytes is the size of an IDXINS record without its key.
	IndexInsertFixedBytes = 32
	// IndexBitBytes is the size of an IDXBIT record.
	IndexBitBytes = 48
	// ChainAllocBytes is the size of a CHAINALLOC record.
	ChainAllocBytes = 40
	// MaxImageBytes is the largest before-image an UPDATE record holds: the
	// largest record image (§2.2 MaxRecordImageBytes).
	MaxImageBytes = pagefile.MaxRecordImageBytes
	// MaxRecordBytes is MaxUndoRecordBytes of §2.2: every undo record fits
	// one undo page (§13.4).
	MaxRecordBytes = MaxImageBytes + UpdateFixedBytes
	// MaxUserKeyBytes bounds the key of a user-key UPDATE (§13.3, §2.2
	// MaxIndexValueBytes).
	MaxUserKeyBytes = 4056
	// MaxIndexKeyBytes bounds the key of an IDXINS record: the largest
	// SLOTTED B+tree entry (§2.2 BTreeMaxEntryBytes).
	MaxIndexKeyBytes = 4072
	// DenseKeyBytes and SchemaKeyBytes are the fixed key sizes of dense-entry
	// and schema UPDATE records (§13.3).
	DenseKeyBytes  = 24
	SchemaKeyBytes = 4
	// RecordHeaderWords is the size, in 8-byte words, of the record header of
	// §7.1 that an UPDATE record keeps as its prevHeader.
	RecordHeaderWords = 3

	// DirFirstPage and DirLastPage bound the UNDO_DIRECTORY pages (§5.3,
	// §13.2).
	DirFirstPage = 3
	DirLastPage  = 11
	// DirEntryBytes is the size of one stream-directory entry (§13.2).
	DirEntryBytes = 32
	// MaxStreams is the capacity of the stream directory (§2.1
	// MaxUndoStreams).
	MaxStreams = pagefile.MaxUndoStreams

	// DefaultUndoSpaceLimit is the default bound on live undo space (§2.1,
	// UNMEASURED); its enforcement ladder belongs to task 3429.
	DefaultUndoSpaceLimit int64 = 8 << 30
	// DefaultMaxTxUndoBytes is the default bound on one transaction's undo
	// bytes (§2.1: UndoSpaceLimit / 4, UNMEASURED).
	DefaultMaxTxUndoBytes = DefaultUndoSpaceLimit / 4

	// dirEntriesPerPage is the number of directory entries per directory
	// page: (PageSize − 32) / 32.
	dirEntriesPerPage = (pagefile.PageSize - pagefile.PageHeaderBytes) / DirEntryBytes
	// maxRecordsPerPage bounds the records of one undo page.
	maxRecordsPerPage = PayloadBytes / FrameBytes
	// maxTreeID bounds a B+tree id (§2.1 MaxTrees: ids 1–4 095).
	maxTreeID = pagefile.MaxTrees - 1
	// indexBitCount is the number of bits of a token-index bitset (§2.1
	// TokenRangeIDs).
	indexBitCount = 64
	// maxPageNo is the largest page number a Ptr carries (§1.6).
	maxPageNo = 1<<48 - 1
	// offFirstTxHdr is the byte offset of firstTxHdrOff in an undo page.
	offFirstTxHdr = 60
	// offNextPage is the byte offset of nextPage in an undo page.
	offNextPage = 48
)

// Compile-time checks of the derived constants (§2.2, §13.4).
var (
	_ [PayloadBytes - MaxRecordBytes]struct{}                               // every record fits one page
	_ [(DirLastPage-DirFirstPage+1)*dirEntriesPerPage - MaxStreams]struct{} // the directory holds every stream
	_ [-(MaxRecordBytes % 8)]struct{}                                       // MaxRecordBytes is whole words
)

// Ptr is an undo pointer: page number (48 bits) << 16 | byte offset (16 bits)
// into undo.bin; 0 is null (format §1.6). A Ptr read from a page is untrusted
// until [Store.Read] (or [Store.Prev]/[Store.Next]) has validated it.
//
// Ptr is a plain value and safe for concurrent use.
type Ptr uint64

// MakePtr returns the pointer to byte off of page. page must not exceed 2^48−1.
func MakePtr(page uint64, off uint16) Ptr { return Ptr(page<<16 | uint64(off)) }

// Page returns the page number of p.
func (p Ptr) Page() uint64 { return uint64(p) >> 16 }

// Offset returns the byte offset of p within its page.
func (p Ptr) Offset() uint16 { return uint16(p) } //nolint:gosec // G115: the low 16 bits are the offset by definition (§1.6).

// IsNull reports whether p is the null pointer.
func (p Ptr) IsNull() bool { return p == 0 }

// shapeOK reports whether p could address an undo record: non-null, its
// offset inside the record area, 8-aligned, with room for a record frame. It
// does not check the page number against reserved positions or the extent.
func (p Ptr) shapeOK() bool {
	off := int(p.Offset())
	return p != 0 && off >= PageHeaderBytes && off%8 == 0 && off <= pagefile.PageSize-FrameBytes
}

// Kind is the kind byte of an undo record (§13.3).
//
// Kind is a plain value and safe for concurrent use.
type Kind uint8

// Undo record kinds.
const (
	// KindTxHdr is a transaction header: the first record of a transaction
	// and its history-list link.
	KindTxHdr Kind = 1
	// KindUpdate holds the before-image of one record write.
	KindUpdate Kind = 2
	// KindIndexInsert records an index entry that did not exist before.
	KindIndexInsert Kind = 3
	// KindIndexBit records a token-index bit flipped from 0 to 1.
	KindIndexBit Kind = 4
	// KindChainAlloc records an overflow chain allocated by the transaction.
	KindChainAlloc Kind = 5
)

// String returns the §13.3 name of k.
func (k Kind) String() string {
	switch k {
	case KindTxHdr:
		return "TXHDR"
	case KindUpdate:
		return "UPDATE"
	case KindIndexInsert:
		return "IDXINS"
	case KindIndexBit:
		return "IDXBIT"
	case KindChainAlloc:
		return "CHAINALLOC"
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Flags is the flags byte of an UPDATE record (§13.3). Other record kinds
// carry no flags.
//
// Flags is a plain value and safe for concurrent use.
type Flags uint8

// UPDATE flags.
const (
	// FlagPurgeAction: purge must visit the target (delete stamp, stale index
	// entry, overflow chain to free, id to release).
	FlagPurgeAction Flags = 1 << 0
	// FlagInserted: the write created the record; its predecessor is absent
	// and the before-image is empty, except for a SCHEMA target whose created
	// definition names a backing tree: its image is then the created value
	// from offset 24, which purge of a rolled-back CREATE reads to release the
	// tree (§12.3, §13.3; sprint 382 DECISION 548, task 3436).
	FlagInserted Flags = 1 << 1
	// FlagDelete: the write is a delete stamp.
	FlagDelete Flags = 1 << 2
	// FlagNewRun: the write moved the body to a new run; rollback frees the
	// run named by the current record.
	FlagNewRun Flags = 1 << 3

	updateFlagsKnown = FlagPurgeAction | FlagInserted | FlagDelete | FlagNewRun
)

// TargetKind names the kind of record an UPDATE record restores (§13.3).
//
// TargetKind is a plain value and safe for concurrent use.
type TargetKind uint8

// UPDATE target kinds.
const (
	// TargetNode is a node record; TargetID is the node id; no key.
	TargetNode TargetKind = 1
	// TargetRel is a relationship record; TargetID is the relationship id;
	// no key.
	TargetRel TargetKind = 2
	// TargetDense is a dense-adjacency entry; TargetID is the owning node id;
	// the key is the 24-byte dense key.
	TargetDense TargetKind = 3
	// TargetSchema is a schema record; the key is the 4-byte schema id.
	TargetSchema TargetKind = 4
	// TargetUserKey is a user-key entry; the key is the user key.
	TargetUserKey TargetKind = 5
)

// keyRange returns the permitted key sizes of t, and false for an unknown
// kind.
func (t TargetKind) keyRange() (lo, hi int, ok bool) {
	switch t {
	case TargetNode, TargetRel:
		return 0, 0, true
	case TargetDense:
		return DenseKeyBytes, DenseKeyBytes, true
	case TargetSchema:
		return SchemaKeyBytes, SchemaKeyBytes, true
	case TargetUserKey:
		return 1, MaxUserKeyBytes, true
	}
	return 0, 0, false
}

// TxState is the state byte of a TXHDR record (§13.3).
//
// TxState is a plain value and safe for concurrent use.
type TxState uint8

// TXHDR states.
const (
	// TxActive: the transaction has not committed or finished rolling back.
	TxActive TxState = 1
	// TxCommitted: the COMMIT record set the commit timestamp.
	TxCommitted TxState = 2
	// TxRolledBack: the END record closed the rollback.
	TxRolledBack TxState = 3
)

// TxFlagHasPurgeWork is TXHDR txFlags bit 0: at least one UPDATE record of the
// transaction carries [FlagPurgeAction].
const TxFlagHasPurgeWork uint8 = 1 << 0

// pad8 rounds n up to a multiple of 8.
func pad8(n int) int { return (n + 7) &^ 7 }

// UpdateBytes returns the size of an UPDATE record with a key of keyBytes and
// a before-image of imageBytes. Callers pass it (or a bound of it) to
// [Tx.Reserve].
func UpdateBytes(keyBytes, imageBytes int) int {
	return UpdateFixedBytes + pad8(keyBytes) + pad8(imageBytes)
}

// IndexInsertBytes returns the size of an IDXINS record with a key of
// keyBytes.
func IndexInsertBytes(keyBytes int) int { return IndexInsertFixedBytes + pad8(keyBytes) }

// frameWord returns the header word of a record: kind u8 | flags u8 |
// reserved u16 | bytes u32.
func frameWord(k Kind, f Flags, n int) uint64 {
	return uint64(k) | uint64(f)<<8 | uint64(n)<<32 //nolint:gosec // G115: n <= MaxRecordBytes, checked by every encoder.
}

// le64 appends v little-endian to dst.
func le64(dst []byte, v uint64) []byte { return binary.LittleEndian.AppendUint64(dst, v) }

// zeroPad appends zero bytes until len(dst) is a multiple of 8.
func zeroPad(dst []byte) []byte {
	for len(dst)%8 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

// encodeTxHdr appends a TXHDR record to dst.
func encodeTxHdr(dst []byte, txid, commitTS uint64, prev Ptr, state TxState, txFlags uint8) []byte {
	dst = le64(dst, frameWord(KindTxHdr, 0, TxHdrBytes))
	dst = le64(dst, txid)
	dst = le64(dst, commitTS)
	dst = le64(dst, uint64(prev))
	dst = le64(dst, uint64(state)|uint64(txFlags)<<8)
	return le64(dst, TxHdrBytes)
}

// Update is the content of an UPDATE record to append with
// [Tx.PrepareUpdate].
//
// An Update is a plain value borrowed by the call; it is not safe for
// concurrent mutation.
type Update struct {
	// Key is the target key: empty for node and relationship targets, the
	// 24-byte dense key, the 4-byte schema id, or the user key (§13.3).
	Key []byte
	// Image is the before-image: the whole previous record without its
	// header (§13.3); empty when Flags has FlagInserted, except for a SCHEMA
	// CREATE naming a backing tree (the created value, see [FlagInserted]).
	Image []byte
	// PrevHeader is the record header (§7.1) of the version being replaced,
	// as its three little-endian 8-byte words. Its layout belongs to
	// store/record; undo stores it verbatim.
	PrevHeader [RecordHeaderWords]uint64
	// TargetID is the node or relationship id, or the owning node id of a
	// dense entry; 0 for schema and user-key targets.
	TargetID uint64
	// CID is the write sequence of this write inside its transaction.
	CID uint32
	// TargetKind names the record kind to restore.
	TargetKind TargetKind
	// Flags is a subset of the UPDATE flags.
	Flags Flags
}

// checkUpdate validates u and returns the encoded size.
func checkUpdate(u *Update) (int, error) {
	lo, hi, ok := u.TargetKind.keyRange()
	switch {
	case !ok:
		return 0, fmt.Errorf("%w: UPDATE target kind %d", ErrInvalidRecord, u.TargetKind)
	case u.Flags&^updateFlagsKnown != 0:
		return 0, fmt.Errorf("%w: UPDATE flags %#x", ErrInvalidRecord, uint8(u.Flags))
	case len(u.Key) < lo || len(u.Key) > hi:
		return 0, fmt.Errorf("%w: UPDATE key of %d bytes for target kind %d", ErrInvalidRecord, len(u.Key), u.TargetKind)
	case len(u.Image) > MaxImageBytes:
		return 0, fmt.Errorf("%w: UPDATE before-image of %d bytes", ErrInvalidRecord, len(u.Image))
	case u.Flags&FlagInserted != 0 && len(u.Image) != 0 && u.TargetKind != TargetSchema:
		return 0, fmt.Errorf("%w: INSERTED UPDATE carries a before-image", ErrInvalidRecord)
	case (u.TargetKind == TargetSchema || u.TargetKind == TargetUserKey) && u.TargetID != 0:
		return 0, fmt.Errorf("%w: UPDATE target id %d for target kind %d", ErrInvalidRecord, u.TargetID, u.TargetKind)
	}
	n := UpdateBytes(len(u.Key), len(u.Image))
	if n > MaxRecordBytes {
		return 0, fmt.Errorf("%w: UPDATE of %d bytes exceeds %d", ErrInvalidRecord, n, MaxRecordBytes)
	}
	return n, nil
}

// encodeUpdate appends u as an UPDATE record of txid to dst; n is its size
// from checkUpdate.
func encodeUpdate(dst []byte, txid uint64, u *Update, n int) []byte {
	dst = le64(dst, frameWord(KindUpdate, u.Flags, n))
	dst = le64(dst, txid)
	dst = le64(dst, uint64(u.CID)|uint64(u.TargetKind)<<32|uint64(len(u.Key))<<48)
	dst = le64(dst, u.TargetID)
	for _, w := range u.PrevHeader {
		dst = le64(dst, w)
	}
	dst = le64(dst, uint64(len(u.Image)))
	dst = zeroPad(append(dst, u.Key...))
	dst = zeroPad(append(dst, u.Image...))
	return le64(dst, uint64(n)) //nolint:gosec // G115: n <= MaxRecordBytes.
}

// checkIndexInsert validates an IDXINS record and returns its size.
func checkIndexInsert(treeID uint32, key []byte) (int, error) {
	if treeID == 0 || treeID > maxTreeID || len(key) == 0 || len(key) > MaxIndexKeyBytes {
		return 0, fmt.Errorf("%w: IDXINS tree %d key of %d bytes", ErrInvalidRecord, treeID, len(key))
	}
	return IndexInsertBytes(len(key)), nil
}

// encodeIndexInsert appends an IDXINS record of txid to dst.
func encodeIndexInsert(dst []byte, txid uint64, treeID uint32, key []byte, n int) []byte {
	dst = le64(dst, frameWord(KindIndexInsert, 0, n))
	dst = le64(dst, txid)
	dst = le64(dst, uint64(treeID)|uint64(len(key))<<32)
	dst = zeroPad(append(dst, key...))
	return le64(dst, uint64(n)) //nolint:gosec // G115: n <= MaxRecordBytes.
}

// checkIndexBit validates an IDXBIT record.
func checkIndexBit(treeID uint32, bit uint8) error {
	if treeID == 0 || treeID > maxTreeID || bit >= indexBitCount {
		return fmt.Errorf("%w: IDXBIT tree %d bit %d", ErrInvalidRecord, treeID, bit)
	}
	return nil
}

// encodeIndexBit appends an IDXBIT record of txid to dst.
func encodeIndexBit(dst []byte, txid uint64, treeID uint32, bit uint8, w0, w1 uint64) []byte {
	dst = le64(dst, frameWord(KindIndexBit, 0, IndexBitBytes))
	dst = le64(dst, txid)
	dst = le64(dst, uint64(treeID)|uint64(bit)<<32)
	dst = le64(dst, w0)
	dst = le64(dst, w1)
	return le64(dst, IndexBitBytes)
}

// checkChainAlloc validates a CHAINALLOC record.
func checkChainAlloc(first uint64, pages uint32) error {
	if first == 0 || pages == 0 {
		return fmt.Errorf("%w: CHAINALLOC first %#x pages %d", ErrInvalidRecord, first, pages)
	}
	return nil
}

// encodeChainAlloc appends a CHAINALLOC record of txid to dst. first is the
// PagePtr (§1.6, props.bin) of the chain's first page.
func encodeChainAlloc(dst []byte, txid, first uint64, pages uint32) []byte {
	dst = le64(dst, frameWord(KindChainAlloc, 0, ChainAllocBytes))
	dst = le64(dst, txid)
	dst = le64(dst, first)
	dst = le64(dst, uint64(pages))
	return le64(dst, ChainAllocBytes)
}

// Record is a decoded undo record. Only the fields of its Kind are set; Key and
// Image alias the [ReadBuffer] the record was read into and stay valid until
// that buffer's next use.
//
// A Record is a plain value; it is safe for concurrent reads while its buffer
// is not reused.
type Record struct {
	// Key is the UPDATE target key or the IDXINS index key.
	Key []byte
	// Image is the UPDATE before-image (empty when the predecessor is
	// absent, except for a SCHEMA CREATE naming a backing tree: the created
	// value, see [FlagInserted]).
	Image []byte
	// PrevHeader is the UPDATE prevHeader: the replaced version's record
	// header (§7.1) as three little-endian words.
	PrevHeader [RecordHeaderWords]uint64
	// KeyWords are the IDXBIT key words w0, w1.
	KeyWords [2]uint64
	// Ptr is where the record was read.
	Ptr Ptr
	// PageSeq is the sequence of the undo page the record was read from
	// (§13.1 pageSeq), set by [Store.Read]: (PageSeq, Ptr.Offset) strictly
	// increases along a stream in append order, whereas Ptr does not (purge
	// frees undo pages and the allocator reuses them at lower page numbers).
	PageSeq uint64
	// TxID is the owning transaction (every kind).
	TxID uint64
	// CommitTS is the TXHDR commit timestamp (0 until COMMIT).
	CommitTS uint64
	// PrevTxHdr is the TXHDR history-list link to the previous TXHDR of the
	// stream; it may name a TXHDR already purged and is never followed past
	// the stream's head.
	PrevTxHdr Ptr
	// TargetID is the UPDATE target id.
	TargetID uint64
	// ChainFirst is the CHAINALLOC first chain page (a props.bin PagePtr).
	ChainFirst uint64
	// Bytes is the record's total size, frame included.
	Bytes int
	// CID is the UPDATE write sequence.
	CID uint32
	// TreeID is the IDXINS or IDXBIT tree id.
	TreeID uint32
	// ChainPages is the CHAINALLOC page count.
	ChainPages uint32
	// Kind is the record kind.
	Kind Kind
	// Flags are the UPDATE flags.
	Flags Flags
	// TargetKind is the UPDATE target kind.
	TargetKind TargetKind
	// State is the TXHDR state.
	State TxState
	// TxFlags are the TXHDR txFlags.
	TxFlags uint8
	// Bit is the IDXBIT bit index.
	Bit uint8
}

// decodeRecord decodes the record b (exactly its bytes, frame included) read
// at p from a page of stream. It is side-effect free and checks every field
// (§1.4, §13.3).
func decodeRecord(b []byte, p Ptr, stream uint32) (Record, error) {
	n := len(b)
	if n < FrameBytes || n%8 != 0 || n > MaxRecordBytes {
		return Record{}, corruptPtr(p, "undo record size out of range")
	}
	w0 := binary.LittleEndian.Uint64(b[0:8])
	tr := binary.LittleEndian.Uint64(b[n-8:])
	kind, flags := Kind(w0), Flags(w0>>8) //nolint:gosec // G115: field extraction by design (§13.3 frame word).
	if (w0>>16)&0xFFFF != 0 || int(w0>>32) != n || tr != uint64(n) {
		return Record{}, corruptPtr(p, "undo record frame header or trailer mismatch")
	}
	if n < 16+8 {
		return Record{}, corruptPtr(p, "undo record too short for its owner")
	}
	r := Record{Ptr: p, Kind: kind, Flags: flags, Bytes: n, TxID: binary.LittleEndian.Uint64(b[8:16])}
	if r.TxID < mvcc.TxIDBase || mvcc.TxIDStream(r.TxID) != int(stream) {
		return Record{}, corruptPtr(p, "undo record owner is not a transaction of the page's stream")
	}
	if kind != KindUpdate && flags != 0 {
		return Record{}, corruptPtr(p, "flags set on an undo record kind without flags")
	}
	var err error
	switch kind {
	case KindTxHdr:
		err = decodeTxHdr(b, &r)
	case KindUpdate:
		err = decodeUpdate(b, &r)
	case KindIndexInsert:
		err = decodeIndexInsert(b, &r)
	case KindIndexBit:
		err = decodeIndexBit(b, &r)
	case KindChainAlloc:
		err = decodeChainAlloc(b, &r)
	default:
		err = corruptPtr(p, "unknown undo record kind")
	}
	if err != nil {
		return Record{}, err
	}
	return r, nil
}

func decodeTxHdr(b []byte, r *Record) error {
	if len(b) != TxHdrBytes {
		return corruptPtr(r.Ptr, "TXHDR size")
	}
	r.CommitTS = binary.LittleEndian.Uint64(b[16:24])
	r.PrevTxHdr = Ptr(binary.LittleEndian.Uint64(b[24:32]))
	w4 := binary.LittleEndian.Uint64(b[32:40])
	r.State, r.TxFlags = TxState(w4), uint8(w4>>8) //nolint:gosec // G115: field extraction by design.
	switch {
	case w4>>16 != 0 || r.TxFlags&^TxFlagHasPurgeWork != 0:
		return corruptPtr(r.Ptr, "TXHDR reserved bits set")
	case r.State < TxActive || r.State > TxRolledBack:
		return corruptPtr(r.Ptr, "TXHDR state out of range")
	case r.State == TxCommitted && (r.CommitTS == 0 || r.CommitTS >= mvcc.TxIDBase):
		return corruptPtr(r.Ptr, "committed TXHDR without a valid commit timestamp")
	case r.State != TxCommitted && r.CommitTS != 0:
		return corruptPtr(r.Ptr, "uncommitted TXHDR carries a commit timestamp")
	case r.PrevTxHdr != 0 && !r.PrevTxHdr.shapeOK():
		return corruptPtr(r.Ptr, "TXHDR history link out of range")
	}
	return nil
}

func decodeUpdate(b []byte, r *Record) error {
	n := len(b)
	if n < UpdateFixedBytes {
		return corruptPtr(r.Ptr, "UPDATE shorter than its fixed part")
	}
	if r.Flags&^updateFlagsKnown != 0 {
		return corruptPtr(r.Ptr, "UPDATE unknown flags")
	}
	w2 := binary.LittleEndian.Uint64(b[16:24])
	r.CID = uint32(w2)                  //nolint:gosec // G115: field extraction by design.
	r.TargetKind = TargetKind(w2 >> 32) //nolint:gosec // G115: field extraction by design.
	keyBytes := int(w2 >> 48)
	if (w2>>40)&0xFF != 0 {
		return corruptPtr(r.Ptr, "UPDATE reserved byte set")
	}
	lo, hi, ok := r.TargetKind.keyRange()
	if !ok || keyBytes < lo || keyBytes > hi {
		return corruptPtr(r.Ptr, "UPDATE target kind or key size out of range")
	}
	r.TargetID = binary.LittleEndian.Uint64(b[24:32])
	if r.TargetID != 0 && (r.TargetKind == TargetSchema || r.TargetKind == TargetUserKey) {
		return corruptPtr(r.Ptr, "UPDATE target id set for a schema or user-key target")
	}
	for i := range r.PrevHeader {
		r.PrevHeader[i] = binary.LittleEndian.Uint64(b[32+8*i:])
	}
	w7 := binary.LittleEndian.Uint64(b[56:64])
	imageBytes := w7 & 0xFFFFFFFF
	if w7>>32 != 0 || imageBytes > MaxImageBytes {
		return corruptPtr(r.Ptr, "UPDATE before-image size out of range")
	}
	if r.Flags&FlagInserted != 0 && imageBytes != 0 && r.TargetKind != TargetSchema {
		return corruptPtr(r.Ptr, "INSERTED UPDATE carries a before-image")
	}
	if UpdateBytes(keyBytes, int(imageBytes)) != n {
		return corruptPtr(r.Ptr, "UPDATE size does not match its key and image")
	}
	keyOff := UpdateFixedBytes - 8
	imgOff := keyOff + pad8(keyBytes)
	if !zeroPadding(b[keyOff+keyBytes:imgOff]) || !zeroPadding(b[imgOff+int(imageBytes):n-8]) {
		return corruptPtr(r.Ptr, "UPDATE padding not zero")
	}
	r.Key = b[keyOff : keyOff+keyBytes : keyOff+keyBytes]
	r.Image = b[imgOff : imgOff+int(imageBytes) : imgOff+int(imageBytes)]
	return nil
}

func decodeIndexInsert(b []byte, r *Record) error {
	n := len(b)
	if n < IndexInsertFixedBytes {
		return corruptPtr(r.Ptr, "IDXINS shorter than its fixed part")
	}
	w2 := binary.LittleEndian.Uint64(b[16:24])
	r.TreeID = uint32(w2) //nolint:gosec // G115: field extraction by design.
	keyBytes := int((w2 >> 32) & 0xFFFF)
	switch {
	case w2>>48 != 0:
		return corruptPtr(r.Ptr, "IDXINS reserved bits set")
	case r.TreeID == 0 || r.TreeID > maxTreeID:
		return corruptPtr(r.Ptr, "IDXINS tree id out of range")
	case keyBytes == 0 || keyBytes > MaxIndexKeyBytes || IndexInsertBytes(keyBytes) != n:
		return corruptPtr(r.Ptr, "IDXINS key size out of range")
	}
	if !zeroPadding(b[24+keyBytes : n-8]) {
		return corruptPtr(r.Ptr, "IDXINS padding not zero")
	}
	r.Key = b[24 : 24+keyBytes : 24+keyBytes]
	return nil
}

// zeroPadding reports whether every byte of the padding b is zero (§1.1: all
// padding bytes are zero), so an accepted record is exactly the bytes its
// encoder writes.
func zeroPadding(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func decodeIndexBit(b []byte, r *Record) error {
	if len(b) != IndexBitBytes {
		return corruptPtr(r.Ptr, "IDXBIT size")
	}
	w2 := binary.LittleEndian.Uint64(b[16:24])
	r.TreeID = uint32(w2)   //nolint:gosec // G115: field extraction by design.
	r.Bit = uint8(w2 >> 32) //nolint:gosec // G115: field extraction by design.
	if w2>>40 != 0 || r.TreeID == 0 || r.TreeID > maxTreeID || r.Bit >= indexBitCount {
		return corruptPtr(r.Ptr, "IDXBIT tree, bit or reserved bits out of range")
	}
	r.KeyWords[0] = binary.LittleEndian.Uint64(b[24:32])
	r.KeyWords[1] = binary.LittleEndian.Uint64(b[32:40])
	return nil
}

func decodeChainAlloc(b []byte, r *Record) error {
	if len(b) != ChainAllocBytes {
		return corruptPtr(r.Ptr, "CHAINALLOC size")
	}
	r.ChainFirst = binary.LittleEndian.Uint64(b[16:24])
	w3 := binary.LittleEndian.Uint64(b[24:32])
	r.ChainPages = uint32(w3) //nolint:gosec // G115: field extraction by design.
	if w3>>32 != 0 || r.ChainFirst == 0 || r.ChainPages == 0 {
		return corruptPtr(r.Ptr, "CHAINALLOC fields out of range")
	}
	return nil
}

// PageInfo is the decoded header of an undo page (§13.1).
//
// A PageInfo is a plain value and safe for concurrent use.
type PageInfo struct {
	// Header is the common page header (§4.1).
	Header pagefile.PageHeader
	// Seq is the page's monotonic sequence within its stream.
	Seq uint64
	// Prev is the previous page of the stream; 0 = none.
	Prev uint64
	// Next is the next page of the stream; 0 = the stream's tail.
	Next uint64
	// Stream is the owning stream.
	Stream uint32
	// FirstTxHdrOff is the offset of the page's first TXHDR record; 0 = none.
	FirstTxHdrOff uint16
}

// DecodePageInfo decodes an undo page header from its first eight
// little-endian words, as an optimistic section copies them (§1.3). It does
// not validate; see [PageInfo.Validate].
//
//nolint:gosec // G115: narrow fields are extracted from their words by design (§1.2).
func DecodePageInfo(w *[8]uint64) PageInfo {
	return PageInfo{
		Header:        pagefile.HeaderFromWords([4]uint64{w[0], w[1], w[2], w[3]}),
		Seq:           w[4],
		Prev:          w[5],
		Next:          w[6],
		Stream:        uint32(w[7]),
		FirstTxHdrOff: uint16(w[7] >> 32),
	}
}

// Validate checks the undo-page invariants of §4.4 and §13.1 for page page of
// undo.bin: page type UNDO, format version 1, owner = streamID < MaxStreams,
// lower in [64, PageSize] and 8-aligned, upper = PageSize, itemCount within
// capacity, firstTxHdrOff 0 or a record offset below lower, reserved fields
// zero, and links that are page numbers other than the page itself. It
// returns a *[CorruptError].
func (pi *PageInfo) Validate(page uint64) error {
	h := &pi.Header
	switch {
	case h.Type != pagefile.PageTypeUndo || h.FormatVersion != pagefile.PageFormatVersion:
		return corruptPage(page, "not an undo page")
	case h.Flags != 0 || h.Reserved != 0:
		return corruptPage(page, "undo page reserved header field set")
	case h.Owner >= MaxStreams || h.Owner != uint64(pi.Stream):
		return corruptPage(page, "undo page owner is not its stream")
	case h.Lower < PageHeaderBytes || h.Lower%8 != 0 || h.Upper != pagefile.PageSize:
		return corruptPage(page, "undo page free-space bounds out of range")
	case int(h.ItemCount) > maxRecordsPerPage || (h.ItemCount == 0) != (h.Lower == PageHeaderBytes):
		return corruptPage(page, "undo page record count inconsistent with its free offset")
	case pi.FirstTxHdrOff != 0 && (pi.FirstTxHdrOff < PageHeaderBytes || pi.FirstTxHdrOff%8 != 0 || pi.FirstTxHdrOff >= h.Lower):
		return corruptPage(page, "undo page first TXHDR offset out of range")
	case pi.Seq == 0 || pi.Prev > maxPageNo || pi.Next > maxPageNo || pi.Prev == page || pi.Next == page:
		return corruptPage(page, "undo page sequence or links out of range")
	}
	return nil
}

// pageWords returns header words 1–7 of a freshly initialised undo page of
// stream with sequence seq whose previous page is prev (word 0, the page LSN,
// is set by the WAL record).
func pageWords(stream uint32, seq, prev uint64) [8]uint64 {
	h := pagefile.PageHeader{
		Type:          pagefile.PageTypeUndo,
		FormatVersion: pagefile.PageFormatVersion,
		Owner:         uint64(stream),
		Lower:         PageHeaderBytes,
		Upper:         pagefile.PageSize,
	}.Words()
	return [8]uint64{0, h[1], h[2], h[3], seq, prev, 0, uint64(stream)}
}

// DirEntry is one stream-directory entry (§13.2).
//
// A DirEntry is a plain value and safe for concurrent use.
type DirEntry struct {
	// Head is the oldest unpurged TXHDR of the stream, or the position where
	// the next TXHDR will be appended once every earlier transaction is
	// purged; 0 for a stream that never had a page.
	Head Ptr
	// TailPage is the stream's tail page; 0 = the stream never had a page.
	TailPage uint64
	// HeadPageSeq is the page sequence of Head's page.
	HeadPageSeq uint64
	// FreeFrom is the oldest page of the stream not yet freed by purge: Head's
	// page when every page before it is free, an earlier page of the stream
	// while purge still has pages to free (§13.2, D614), a later page when
	// Head's transaction is purged, its advance is deferred and purge freed
	// pages past Head's page (D646; Head's page is then free). 0 in an entry
	// written before the field existed: the pages to free are then found by
	// the walk back from Head's page ([Purger.Start]).
	FreeFrom uint64
}

// DirLocation returns the UNDO_DIRECTORY page holding stream's entry and the
// entry's byte offset in that page (§13.2). stream must be below MaxStreams.
func DirLocation(stream int) (page uint64, off int) {
	return DirFirstPage + uint64(stream/dirEntriesPerPage), //nolint:gosec // G115: stream < MaxStreams.
		pagefile.PageHeaderBytes + (stream%dirEntriesPerPage)*DirEntryBytes
}

// DecodeDirEntry decodes a directory entry from its four little-endian words
// and checks its shape: an empty stream entirely zero, a non-empty stream with
// a shaped head, a non-zero head sequence and a free-from page that is 0
// (written before the field existed) or a page number in range. It returns a
// *[CorruptError] naming dirPage.
func DecodeDirEntry(w [4]uint64, dirPage uint64) (DirEntry, error) {
	e := DirEntry{Head: Ptr(w[0]), TailPage: w[1], HeadPageSeq: w[2], FreeFrom: w[3]}
	switch {
	case e.TailPage == 0 && (e.Head != 0 || e.HeadPageSeq != 0 || e.FreeFrom != 0):
		return DirEntry{}, corruptPage(dirPage, "directory entry of an empty stream is not zero")
	case e.TailPage != 0 && (!e.Head.shapeOK() || e.HeadPageSeq == 0 || e.TailPage > maxPageNo || e.FreeFrom > maxPageNo):
		return DirEntry{}, corruptPage(dirPage, "directory entry head, tail or free-from page out of range")
	}
	return e, nil
}

// dirHeaderWords returns header words 1–3 of directory page page.
func dirHeaderWords(page uint64) [4]uint64 {
	return pagefile.PageHeader{
		Type:          pagefile.PageTypeUndoDirectory,
		FormatVersion: pagefile.PageFormatVersion,
		Owner:         page - DirFirstPage,
	}.Words()
}
