package pagefile

import "strconv"

// Format constants of docs/storage-format-v1.md §2.1. They are compile-time
// constants shared by every writer and reader (3392 R3, R7).
const (
	// PageSize is the size in bytes of every page of every data file.
	PageSize = 16384
	// PageHeaderBytes is the size of the common page header (§4.1).
	PageHeaderBytes = 32
	// PageFormatVersion is the value of the formatVersion header byte.
	PageFormatVersion = 1
)

// Header field offsets (§4.1). Every field lies inside one aligned 8-byte
// word (§1.2): word 0 = pageLSN; word 1 = crc32c | pageType | formatVersion |
// pageFlags; word 2 = owner; word 3 = lower | upper | itemCount | reserved.
const (
	offLSN       = 0
	offCRC       = 8
	offType      = 12
	offVersion   = 13
	offFlags     = 14
	offOwner     = 16
	offLower     = 24
	offUpper     = 26
	offItemCount = 28
	offReserved  = 30
)

// Structural capacities derived from §2.2, §5.3 and §8–§13. They bound header
// fields during validation only; the type codecs own the exact invariants.
const (
	// spaceMapGroupPages is G = (PageSize − 32)·4 (§6).
	spaceMapGroupPages = (PageSize - PageHeaderBytes) * 4
	// rootDirFirstPage..rootDirLastPage are index.bin's ROOT_DIRECTORY pages
	// (§5.3, §12.1).
	rootDirFirstPage = 3
	rootDirLastPage  = 7
	// undoDirFirstPage..undoDirLastPage are undo.bin's UNDO_DIRECTORY pages
	// (§5.3, §13.2).
	undoDirFirstPage = 3
	undoDirLastPage  = 11
	// spaceMapGroup0Page is the SPACE_MAP page of group 0 (§5.3, §6).
	spaceMapGroup0Page = 2

	nodeSlotsPerPage = (PageSize - PageHeaderBytes) / 128 // §8.1: 127
	relSlotsPerPage  = (PageSize - PageHeaderBytes) / 64  // §9.1: 255
	dynUnitsPerPage  = 255                                // §2.2, §10.1
	// undoMaxRecords: every undo record is at least header 8 + trailer 8
	// bytes, after the 64-byte undo page header (§13.1, §13.3).
	undoMaxRecords = (PageSize - 64) / 16
	// btreeMaxEntries: every B+tree entry occupies at least one 8-byte word
	// after the 64-byte node header (§11).
	btreeMaxEntries = (PageSize - 64) / 8
)

// FileKind identifies one of the six data files of a paged store (§3.1). It
// is mixed into every page CRC (§4.3), so a page written into the wrong file
// fails verification.
//
// FileKind is a plain value and safe for concurrent use.
type FileKind uint8

// The data-file kinds of §3.1.
const (
	// FileKindNodes is pages/nodes.bin: node records.
	FileKindNodes FileKind = 1
	// FileKindRels is pages/rels.bin: relationship records.
	FileKindRels FileKind = 2
	// FileKindProps is pages/props.bin: dynamic runs and overflow chains.
	FileKindProps FileKind = 3
	// FileKindDense is pages/dense.bin: dense adjacency trees.
	FileKindDense FileKind = 4
	// FileKindIndex is pages/index.bin: every other B+tree.
	FileKindIndex FileKind = 5
	// FileKindUndo is pages/undo.bin: undo streams.
	FileKindUndo FileKind = 6
)

// Valid reports whether k is one of the six kinds of §3.1.
func (k FileKind) Valid() bool { return k >= FileKindNodes && k <= FileKindUndo }

// String returns the data-file name of k, or a numeric form for an invalid
// kind.
func (k FileKind) String() string {
	switch k {
	case FileKindNodes:
		return "nodes.bin"
	case FileKindRels:
		return "rels.bin"
	case FileKindProps:
		return "props.bin"
	case FileKindDense:
		return "dense.bin"
	case FileKindIndex:
		return "index.bin"
	case FileKindUndo:
		return "undo.bin"
	}
	return "FileKind(" + strconv.Itoa(int(k)) + ")"
}

// hasSpaceMap reports whether files of kind k carry SPACE_MAP pages (§6).
func (k FileKind) hasSpaceMap() bool {
	return k == FileKindProps || k == FileKindDense || k == FileKindIndex || k == FileKindUndo
}

// PageType is the pageType byte of the common header (§4.2).
//
// PageType is a plain value and safe for concurrent use.
type PageType uint8

// The page types of §4.2.
const (
	// PageTypeNone is the type byte of an all-zero (never written) page only.
	PageTypeNone PageType = 0
	// PageTypeFileHeader is page 0 of every file (§5.1).
	PageTypeFileHeader PageType = 1
	// PageTypeMeta is page 1 of every file (§5.2).
	PageTypeMeta PageType = 2
	// PageTypeSpaceMap is a free-page map page (§6).
	PageTypeSpaceMap PageType = 3
	// PageTypeNodeRecords is a node record page (§8.1).
	PageTypeNodeRecords PageType = 4
	// PageTypeRelRecords is a relationship record page (§9.1).
	PageTypeRelRecords PageType = 5
	// PageTypeDynamic is a dynamic-run page (§10.1).
	PageTypeDynamic PageType = 6
	// PageTypeOverflow is an overflow-chain page (§10.3).
	PageTypeOverflow PageType = 7
	// PageTypeUndo is an undo page (§13.1).
	PageTypeUndo PageType = 8
	// PageTypeUndoDirectory is an undo stream-directory page (§13.2).
	PageTypeUndoDirectory PageType = 9
	// PageTypeRootDirectory is a B+tree root-directory page (§12.1).
	PageTypeRootDirectory PageType = 10
	// PageTypeBTreeLeaf is a B+tree leaf page (§11).
	PageTypeBTreeLeaf PageType = 11
	// PageTypeBTreeInternal is a B+tree internal page (§11).
	PageTypeBTreeInternal PageType = 12
)

// String returns the §4.2 name of t, or a numeric form for an unknown type.
func (t PageType) String() string {
	switch t {
	case PageTypeNone:
		return "NONE"
	case PageTypeFileHeader:
		return "FILE_HEADER"
	case PageTypeMeta:
		return "META"
	case PageTypeSpaceMap:
		return "SPACE_MAP"
	case PageTypeNodeRecords:
		return "NODE_RECORDS"
	case PageTypeRelRecords:
		return "REL_RECORDS"
	case PageTypeDynamic:
		return "DYNAMIC"
	case PageTypeOverflow:
		return "OVERFLOW"
	case PageTypeUndo:
		return "UNDO"
	case PageTypeUndoDirectory:
		return "UNDO_DIRECTORY"
	case PageTypeRootDirectory:
		return "ROOT_DIRECTORY"
	case PageTypeBTreeLeaf:
		return "BTREE_LEAF"
	case PageTypeBTreeInternal:
		return "BTREE_INTERNAL"
	}
	return "PageType(" + strconv.Itoa(int(t)) + ")"
}

// allowedIn reports whether a page of type t may appear in a file of kind k
// (the Files column of §4.2). PageTypeNone is never allowed: an all-zero page
// is recognised by [IsZeroPage] before its header is decoded.
func (t PageType) allowedIn(k FileKind) bool {
	switch t {
	case PageTypeFileHeader, PageTypeMeta:
		return true
	case PageTypeSpaceMap:
		return k.hasSpaceMap()
	case PageTypeNodeRecords:
		return k == FileKindNodes
	case PageTypeRelRecords:
		return k == FileKindRels
	case PageTypeDynamic, PageTypeOverflow:
		return k == FileKindProps
	case PageTypeUndo, PageTypeUndoDirectory:
		return k == FileKindUndo
	case PageTypeRootDirectory:
		return k == FileKindIndex
	case PageTypeBTreeLeaf, PageTypeBTreeInternal:
		return k == FileKindDense || k == FileKindIndex
	}
	return false
}

// positional reports whether t occupies only the fixed positions of §5.3.
func (t PageType) positional() bool {
	switch t {
	case PageTypeFileHeader, PageTypeMeta, PageTypeSpaceMap, PageTypeUndoDirectory, PageTypeRootDirectory:
		return true
	}
	return false
}

// fixedPageType returns the type §5.3 reserves for page pageNo of a file of
// kind k, and false when the position is not reserved.
func fixedPageType(k FileKind, pageNo uint64) (PageType, bool) {
	switch pageNo {
	case 0:
		return PageTypeFileHeader, true
	case 1:
		return PageTypeMeta, true
	}
	if k.hasSpaceMap() && (pageNo == spaceMapGroup0Page || pageNo%spaceMapGroupPages == 0) {
		return PageTypeSpaceMap, true
	}
	switch k {
	case FileKindIndex:
		if pageNo >= rootDirFirstPage && pageNo <= rootDirLastPage {
			return PageTypeRootDirectory, true
		}
	case FileKindUndo:
		if pageNo >= undoDirFirstPage && pageNo <= undoDirLastPage {
			return PageTypeUndoDirectory, true
		}
	}
	return PageTypeNone, false
}

// typeLayout describes the header-field rules of one page type: whether it
// has a free hole, the first offset a hole may start at, the maximum
// itemCount, and how its owner is fixed.
type typeLayout struct {
	minLower  uint16
	maxItems  uint16
	hasHole   bool
	ownerZero bool
}

// layoutOf returns the header-field rules of t (§4.2, §8–§13).
func layoutOf(t PageType) typeLayout {
	switch t {
	case PageTypeNodeRecords:
		return typeLayout{maxItems: nodeSlotsPerPage, ownerZero: true}
	case PageTypeRelRecords:
		return typeLayout{maxItems: relSlotsPerPage, ownerZero: true}
	case PageTypeDynamic:
		return typeLayout{maxItems: dynUnitsPerPage, ownerZero: true}
	case PageTypeOverflow:
		return typeLayout{hasHole: true, minLower: 48}
	case PageTypeUndo:
		return typeLayout{hasHole: true, minLower: 64, maxItems: undoMaxRecords}
	case PageTypeBTreeLeaf, PageTypeBTreeInternal:
		return typeLayout{hasHole: true, minLower: 64, maxItems: btreeMaxEntries}
	case PageTypeFileHeader, PageTypeMeta:
		return typeLayout{ownerZero: true}
	}
	// SPACE_MAP, UNDO_DIRECTORY, ROOT_DIRECTORY: owner derived from the
	// position (checked separately), no hole, no items.
	return typeLayout{}
}
