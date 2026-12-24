package pagefile

import (
	"encoding/binary"
	"fmt"
	"strconv"
)

// Store-wide decoding parameters repeated in every file header
// (docs/storage-format-v1.md §2.1, §5.1). Open compares each file against
// these compiled values.
const (
	// FileMagic is the 4-byte magic at offset 32 of every file header.
	FileMagic = "GGPF"
	// FormatMajor and FormatMinor are the data-file format version (§2.1).
	FormatMajor = 2
	// FormatMinor counts the development revisions of format 2.0, and Open
	// requires equality. The release sets it to 0; from then on a minor version
	// is information only (§5.1).
	FormatMinor = 5
	// ChecksumCRC32C is the checksumAlgo code of CRC32C, the only one defined
	// (§5.1). It covers pages, checkpoint stamps and the WAL.
	ChecksumCRC32C = 0
	// HeaderBlockBytes is the size of the first block of page 0: the file header,
	// which nothing writes after the creation, with its own checksum (§5.1).
	HeaderBlockBytes = 4096
	// MaxCodecNameBytes is the longest codec name (§5.1).
	MaxCodecNameBytes = 64
	// NodeSlotBytes is the node record slot size (§8.2).
	NodeSlotBytes = 128
	// RelSlotBytes is the relationship record slot size (§9.1).
	RelSlotBytes = 64
	// DynUnitBytes is the dynamic-page unit size (§10.1).
	DynUnitBytes = 64
	// InlineAdjBudgetBytes is the inline adjacency budget of a node (§8.5).
	InlineAdjBudgetBytes = 4096
	// TxStreamBits is the stream-id width of a txid (§7.3).
	TxStreamBits = 12
	// MaxUndoStreams is the number of undo streams (§13.2).
	MaxUndoStreams = 4096
	// MaxTrees is the number of B+tree ids (§12.1).
	MaxTrees = 4096
	// MaxRecordImageBytes is the largest record image (§2.2).
	MaxRecordImageBytes = PageSize - 256
	// BigValueBytes is the threshold above which a value goes to an overflow
	// chain (§10.4).
	BigValueBytes = 1024
	// PropBlockMaxBytes is the largest property block (§8.4).
	PropBlockMaxBytes = 2048
	// IndexPrefixBytes is the indexed key prefix length (§12.6).
	IndexPrefixBytes = 256
	// IndexHashBytes is the length of the truncated key hash (§12.6).
	IndexHashBytes = 16
	// IndexHashSHA256 is the indexHashAlgo code of SHA-256 (§5.1).
	IndexHashSHA256 = 1
	// FileGrowthBytes is the data-file extension chunk (§6).
	FileGrowthBytes = 8 << 20
	// MaxWeightWidth is the largest fixed weight width (§9.2).
	MaxWeightWidth = 16
	// MaxCopiedWeightWidth is the largest fixed weight width that may be
	// copied into adjacency entries (§9.2, D18).
	MaxCopiedWeightWidth = 8
	// maxPageNo is the largest page number a PagePtr or binding word carries
	// (§1.6: 48 bits).
	maxPageNo = uint64(1)<<48 - 1
)

// File-header field offsets (§5.1).
const (
	fhMagic          = 32
	fhFormatMajor    = 36
	fhFormatMinor    = 38
	fhPageSize       = 40
	fhFileKind       = 44
	fhReserved45     = 45
	fhStoreID        = 48
	fhCreated        = 56
	fhNodeSlotBytes  = 64
	fhRelSlotBytes   = 66
	fhDynUnitBytes   = 68
	fhInlineAdj      = 70
	fhWeightKind     = 72
	fhWeightWidth    = 73
	fhWeightCopy     = 74
	fhTxStreamBits   = 75
	fhMaxUndoStreams = 76
	fhMaxTrees       = 78
	fhMaxRecordImage = 80
	fhBigValue       = 84
	fhPropBlockMax   = 88
	fhIndexPrefix    = 92
	fhIndexHashBytes = 94
	fhIndexHashAlgo  = 95
	fhKeyCodecLen    = 96
	fhWeightCodecLen = 97
	fhChecksumAlgo   = 98
	fhReserved99     = 99
	fhKeyCodec       = 128
	fhWeightCodec    = fhKeyCodec + MaxCodecNameBytes
	fhEnd            = fhWeightCodec + MaxCodecNameBytes
)

// WeightKind is the weightKind byte of the file header (§5.1, §9.2).
//
// WeightKind is a plain value and safe for concurrent use.
type WeightKind uint8

// The weight encodings of §9.2.
const (
	// WeightNone: relationships carry no weight.
	WeightNone WeightKind = 0
	// WeightFixed: a pointer-free, fixed-size weight of Width bytes.
	WeightFixed WeightKind = 1
	// WeightCodec: the weight is stored as codec bytes.
	WeightCodec WeightKind = 2
)

// String returns the name of k.
func (k WeightKind) String() string {
	switch k {
	case WeightNone:
		return "none"
	case WeightFixed:
		return "fixed"
	case WeightCodec:
		return "codec"
	}
	return "WeightKind(" + strconv.Itoa(int(k)) + ")"
}

// WeightEncoding is the store-creation weight option (§5.1 bytes 72–74,
// §9.2, D18). It is a plain value and safe for concurrent use.
type WeightEncoding struct {
	// Kind is the encoding.
	Kind WeightKind
	// Width is the fixed width in bytes (1–16) when Kind is WeightFixed,
	// else 0.
	Width uint8
	// Copy requests the D18 copy of the weight into both endpoints'
	// adjacency entries; allowed only for WeightFixed with Width ≤ 8.
	Copy bool
}

// Valid reports whether w satisfies §9.2.
func (w WeightEncoding) Valid() bool {
	switch w.Kind {
	case WeightNone, WeightCodec:
		return w.Width == 0 && !w.Copy
	case WeightFixed:
		return w.Width >= 1 && w.Width <= MaxWeightWidth && (!w.Copy || w.Width <= MaxCopiedWeightWidth)
	}
	return false
}

// FileHeader is the decoded page 0 of a data file (§5.1): the immutable,
// store-wide parameters written once before the creation commit point. The
// compiled constants (page size, slot sizes, caps) are not carried: decoding
// verifies that the page holds exactly those values.
//
// A FileHeader is a plain value and safe for concurrent use.
type FileHeader struct {
	// Kind is the data file the header belongs to.
	Kind FileKind
	// StoreID equals the WAL control file's store id; never 0.
	StoreID uint64
	// CreatedUnixNano is the creation time (diagnostic only).
	CreatedUnixNano int64
	// Weight is the store's weight encoding.
	Weight WeightEncoding
	// Codecs are the names of the codecs the store was created with.
	Codecs CodecNames
}

// EncodeFileHeader writes h as page 0 of a file of kind h.Kind into page:
// the whole page is overwritten (common header with pageType FILE_HEADER and
// pageLSN 0, the §5.1 fields, zero reserved bytes, both checkpoint stamps
// empty) and the checksum of the header block is set. It fails, writing nothing,
// when h.Kind is not a data-file kind, StoreID is 0, the weight encoding violates
// §9.2, or a codec name is not valid ([CodecNames.Validate]).
func EncodeFileHeader(h FileHeader, page *[PageSize]byte) error {
	if !h.Kind.Valid() {
		return errInvalidFileKind
	}
	if h.StoreID == 0 {
		return formatMismatch(h.Kind, "store id is zero")
	}
	if !h.Weight.Valid() {
		return formatMismatch(h.Kind, "invalid weight encoding")
	}
	if err := h.Codecs.Validate(); err != nil {
		return err
	}
	clear(page[:])
	if err := EncodeHeader(PageHeader{Type: PageTypeFileHeader, FormatVersion: PageFormatVersion}, page[:]); err != nil {
		return err
	}
	le := binary.LittleEndian
	copy(page[fhMagic:fhMagic+4], FileMagic)
	le.PutUint16(page[fhFormatMajor:], FormatMajor)
	le.PutUint16(page[fhFormatMinor:], FormatMinor)
	le.PutUint32(page[fhPageSize:], PageSize)
	page[fhFileKind] = byte(h.Kind)
	le.PutUint64(page[fhStoreID:], h.StoreID)
	le.PutUint64(page[fhCreated:], uint64(h.CreatedUnixNano)) //nolint:gosec // G115: i64 field stored as its two's-complement bits (§5.1).
	le.PutUint16(page[fhNodeSlotBytes:], NodeSlotBytes)
	le.PutUint16(page[fhRelSlotBytes:], RelSlotBytes)
	le.PutUint16(page[fhDynUnitBytes:], DynUnitBytes)
	le.PutUint16(page[fhInlineAdj:], InlineAdjBudgetBytes)
	page[fhWeightKind] = byte(h.Weight.Kind)
	page[fhWeightWidth] = h.Weight.Width
	if h.Weight.Copy {
		page[fhWeightCopy] = 1
	}
	page[fhTxStreamBits] = TxStreamBits
	le.PutUint16(page[fhMaxUndoStreams:], MaxUndoStreams)
	le.PutUint16(page[fhMaxTrees:], MaxTrees)
	le.PutUint32(page[fhMaxRecordImage:], MaxRecordImageBytes)
	le.PutUint32(page[fhBigValue:], BigValueBytes)
	le.PutUint32(page[fhPropBlockMax:], PropBlockMaxBytes)
	le.PutUint16(page[fhIndexPrefix:], IndexPrefixBytes)
	page[fhIndexHashBytes] = IndexHashBytes
	page[fhIndexHashAlgo] = IndexHashSHA256
	page[fhKeyCodecLen] = byte(copy(page[fhKeyCodec:], h.Codecs.Key))          //nolint:gosec // G115: at most MaxCodecNameBytes, checked above
	page[fhWeightCodecLen] = byte(copy(page[fhWeightCodec:], h.Codecs.Weight)) //nolint:gosec // G115: as above
	page[fhChecksumAlgo] = ChecksumCRC32C
	SetCRC(page, 0, h.Kind, 0)
	return nil
}

// DecodeFileHeader verifies and decodes page 0 of a file of kind k (§5.1).
//
// A page that is all-zero, fails its checksum or fails the structural checks
// of §4.4 yields a *[CorruptError]. A page that is intact but records another
// format version, page size, file kind or compiled parameter, a zero store id,
// non-zero reserved bytes or an invalid weight encoding yields a
// *[FormatError]. A page of a development build before format 2.0 yields a
// *[FormatError] that also satisfies errors.Is(err, [ErrDevelopmentStore]). The
// checkpoint stamps are not read ([DecodeStamps]). It has no side effect.
func DecodeFileHeader(page *[PageSize]byte, k FileKind) (FileHeader, error) {
	if !k.Valid() {
		return FileHeader{}, errInvalidFileKind
	}
	if isDevelopmentHeader(page, k) {
		return FileHeader{}, &FormatError{File: k, Reason: "created by a development build before format 2.0", development: true}
	}
	empty, err := VerifyCRC(page, 0, k, 0)
	if err != nil {
		return FileHeader{}, err
	}
	if empty {
		return FileHeader{}, corrupt(k, 0, "file header page is empty")
	}
	h, err := DecodeHeader(page[:])
	if err != nil {
		return FileHeader{}, err
	}
	if err := h.Validate(k, 0); err != nil {
		return FileHeader{}, err
	}
	if h.LSN != 0 {
		return FileHeader{}, corrupt(k, 0, "file header page LSN is not zero")
	}
	le := binary.LittleEndian
	if string(page[fhMagic:fhMagic+4]) != FileMagic {
		return FileHeader{}, formatMismatch(k, "bad magic")
	}
	if major, minor := le.Uint16(page[fhFormatMajor:]), le.Uint16(page[fhFormatMinor:]); major != FormatMajor || minor != FormatMinor {
		return FileHeader{}, formatMismatch(k, fmt.Sprintf("format version %d.%d, this build reads %d.%d", major, minor, FormatMajor, FormatMinor))
	}
	if page[fhChecksumAlgo] != ChecksumCRC32C {
		return FileHeader{}, formatMismatch(k, "unknown checksum algorithm")
	}
	if le.Uint32(page[fhPageSize:]) != PageSize {
		return FileHeader{}, formatMismatch(k, "page size differs from the compiled page size")
	}
	if FileKind(page[fhFileKind]) != k {
		return FileHeader{}, formatMismatch(k, "file kind differs from the file name")
	}
	if page[fhReserved45] != 0 || page[fhReserved45+1] != 0 || page[fhReserved45+2] != 0 {
		return FileHeader{}, formatMismatch(k, "reserved header bytes are not zero")
	}
	if le.Uint16(page[fhNodeSlotBytes:]) != NodeSlotBytes ||
		le.Uint16(page[fhRelSlotBytes:]) != RelSlotBytes ||
		le.Uint16(page[fhDynUnitBytes:]) != DynUnitBytes ||
		le.Uint16(page[fhInlineAdj:]) != InlineAdjBudgetBytes ||
		page[fhTxStreamBits] != TxStreamBits ||
		le.Uint16(page[fhMaxUndoStreams:]) != MaxUndoStreams ||
		le.Uint16(page[fhMaxTrees:]) != MaxTrees ||
		le.Uint32(page[fhMaxRecordImage:]) != MaxRecordImageBytes ||
		le.Uint32(page[fhBigValue:]) != BigValueBytes ||
		le.Uint32(page[fhPropBlockMax:]) != PropBlockMaxBytes ||
		le.Uint16(page[fhIndexPrefix:]) != IndexPrefixBytes ||
		page[fhIndexHashBytes] != IndexHashBytes ||
		page[fhIndexHashAlgo] != IndexHashSHA256 {
		return FileHeader{}, formatMismatch(k, "store parameter differs from the compiled constants")
	}
	if !zeroBytes(page[fhReserved99:fhKeyCodec]) || !zeroBytes(page[fhEnd:HeaderBlockBytes]) || !zeroBytes(page[stampsEnd:]) {
		return FileHeader{}, formatMismatch(k, "reserved header bytes are not zero")
	}
	names, ok := decodeCodecNames(page)
	if !ok {
		return FileHeader{}, formatMismatch(k, "invalid codec name")
	}
	out := FileHeader{
		Kind:            k,
		StoreID:         le.Uint64(page[fhStoreID:]),
		CreatedUnixNano: int64(le.Uint64(page[fhCreated:])), //nolint:gosec // G115: i64 field decoded from its two's-complement bits (§5.1).
		Codecs:          names,
	}
	if out.StoreID == 0 {
		return FileHeader{}, formatMismatch(k, "store id is zero")
	}
	copyFlag := page[fhWeightCopy]
	if copyFlag > 1 {
		return FileHeader{}, formatMismatch(k, "invalid weight copy flag")
	}
	out.Weight = WeightEncoding{
		Kind:  WeightKind(page[fhWeightKind]),
		Width: page[fhWeightWidth],
		Copy:  copyFlag == 1,
	}
	if !out.Weight.Valid() {
		return FileHeader{}, formatMismatch(k, "invalid weight encoding")
	}
	return out, nil
}
