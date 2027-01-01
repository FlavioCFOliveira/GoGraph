package btree

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Format constants of B+tree pages (docs/storage-format-v1.md §2, §11).
const (
	// PageSize is the page size of the data files (§2.1).
	PageSize = pagefile.PageSize
	// HeaderBytes is BTreeHeaderBytes: the common 32-byte header followed by
	// the 32-byte node header (§11.1).
	HeaderBytes = 64
	// MaxTreeHeight is the largest number of levels of a tree (§2.1).
	MaxTreeHeight = 16
	// MaxEntryBytes is BTreeMaxEntryBytes: the largest SLOTTED entry, header
	// and padding included (§2.2); at least four entries fit every page.
	MaxEntryBytes = ((PageSize-HeaderBytes)/4 - 2) / 8 * 8
	// MaxKeyBytes is the largest SLOTTED key: MaxIndexValueBytes of §2.2,
	// which is also the largest key whose separator still fits an internal
	// entry (8-byte header + key + 8-byte child).
	MaxKeyBytes = MaxEntryBytes - 16
	// MaxTrees is the number of tree ids of the root directory (§12.1); ids
	// 1 to MaxTrees-1 are valid, 0 is invalid.
	MaxTrees = pagefile.MaxTrees
	// RootLayerOwner is the owner field of every root-layer page of dense.bin
	// (§4.2, §12.10).
	RootLayerOwner = ^uint64(0)

	// bodyBytes is the page area below the B+tree header.
	bodyBytes = PageSize - HeaderBytes
	// pageWords is the page size in 8-byte words.
	pageWords = PageSize / 8
	// entryHeaderBytes is the SLOTTED entry header (§11.3).
	entryHeaderBytes = 8
	// childBytes is an internal entry's child page number.
	childBytes = 8
	// maxSlotted bounds the slot count of a SLOTTED page: every entry is at
	// least one 8-byte header plus its 2-byte slot.
	maxSlotted = bodyBytes / (entryHeaderBytes + 2)
	// pageFormatVersion is the formatVersion header byte (§4.1).
	pageFormatVersion = pagefile.PageFormatVersion
)

// Root directory geometry (§12.1): tree id i has its 16-byte entry on page
// rootDirFirstPage + 16·i/(PageSize−32) at offset 32 + 16·i mod (PageSize−32).
const (
	rootDirFirstPage  = 3
	rootDirPages      = 5
	rootDirEntryBytes = 16
	rootDirBody       = PageSize - pagefile.PageHeaderBytes
)

// Tree ids of the system trees of index.bin (§12.1).
const (
	TreeTokens       uint32 = 1
	TreeTokenNames   uint32 = 2
	TreeSchema       uint32 = 3
	TreeKeyByID      uint32 = 4
	TreeIDByKey      uint32 = 5
	TreeLabelIndex   uint32 = 6
	TreeRelTypeIndex uint32 = 7
	TreeCounts       uint32 = 8
	TreeStats        uint32 = 9
	TreeFreeNodeIDs  uint32 = 10
	TreeFreeRelIDs   uint32 = 11
	// FirstUserTree is the first user index tree id (§5.2 meta slot 4, §12.1).
	FirstUserTree uint32 = pagefile.FirstUserTreeID
)

// Layout is the page layout of a tree (§11.1 byte 49). It is a plain value,
// safe for concurrent use.
type Layout uint8

// Layouts.
const (
	// LayoutFixed: fixed-width entries, contiguous from offset 64 (§11.2).
	LayoutFixed Layout = 1
	// LayoutSlotted: a slot array and variable-length entries (§11.3).
	LayoutSlotted Layout = 2
)

// KeyFormat is the key comparison rule of a tree (§11.4). It is a plain value,
// safe for concurrent use.
type KeyFormat uint8

// Key formats.
const (
	// KeyWords: keyWidth/8 little-endian u64 words compared lexicographically
	// as unsigned integers.
	KeyWords KeyFormat = 1
	// KeyBytes: memcmp; on an equal prefix the shorter key is lower.
	KeyBytes KeyFormat = 2
)

// EntryFlags is the entryFlags field of a SLOTTED entry (§11.3). It is a plain
// value, safe for concurrent use.
type EntryFlags uint16

// Entry flags.
const (
	// FlagOversize marks a key in the D21 prefix-and-hash form (§12.6).
	FlagOversize EntryFlags = 1 << 0
	// FlagValueChain marks a value that is chainRef u64 + totalBytes u64.
	FlagValueChain EntryFlags = 1 << 1

	entryFlagsMask = FlagOversize | FlagValueChain
)

// nodeFlagRoot is bit 0 of nodeFlags: the page is its tree's root (§11.1).
const nodeFlagRoot = 1

// Descriptor is the shape of a tree: its layout, key format and, for FIXED
// trees, its key and leaf entry widths. It repeats in every page header and in
// the root-directory entry (§11.1, §12.1). It is a plain value, safe for
// concurrent use.
type Descriptor struct {
	Layout    Layout
	KeyFormat KeyFormat
	// KeyWidth is the key width in bytes (FIXED only; 0 for SLOTTED).
	KeyWidth uint16
	// EntryWidth is the leaf entry width W in bytes, key included (FIXED
	// only; 0 for SLOTTED). Internal entries are KeyWidth + 8 bytes.
	EntryWidth uint16
}

// Validate reports whether d is a shape this package implements: FIXED with
// WORDS keys of a positive multiple of 8 bytes and an 8-aligned leaf entry
// width that leaves room for at least four leaf and four internal entries,
// or SLOTTED with BYTES keys and zero widths.
func (d Descriptor) Validate() error {
	switch d.Layout {
	case LayoutFixed:
		switch {
		case d.KeyFormat != KeyWords:
			return fmt.Errorf("%w: FIXED trees use WORDS keys", ErrInvalidDescriptor)
		case d.KeyWidth == 0 || d.KeyWidth%8 != 0:
			return fmt.Errorf("%w: key width %d is not a positive multiple of 8", ErrInvalidDescriptor, d.KeyWidth)
		case d.EntryWidth < d.KeyWidth || d.EntryWidth%8 != 0:
			return fmt.Errorf("%w: entry width %d for key width %d", ErrInvalidDescriptor, d.EntryWidth, d.KeyWidth)
		case int(d.EntryWidth) > bodyBytes/4 || int(d.KeyWidth)+childBytes > bodyBytes/4:
			return fmt.Errorf("%w: entry width %d leaves fewer than four entries per page", ErrInvalidDescriptor, d.EntryWidth)
		}
		return nil
	case LayoutSlotted:
		if d.KeyFormat != KeyBytes || d.KeyWidth != 0 || d.EntryWidth != 0 {
			return fmt.Errorf("%w: SLOTTED trees use BYTES keys and no widths", ErrInvalidDescriptor)
		}
		return nil
	default:
		return fmt.Errorf("%w: layout %d", ErrInvalidDescriptor, d.Layout)
	}
}

// SystemDescriptor returns the shape of system tree id (§12.1) and true, or
// false when id is not a system tree. User trees (ids FirstUserTree and up)
// are SLOTTED BYTES.
func SystemDescriptor(id uint32) (Descriptor, bool) {
	slotted := Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
	switch id {
	case TreeTokens, TreeTokenNames, TreeSchema, TreeKeyByID, TreeIDByKey, TreeStats:
		return slotted, true
	case TreeLabelIndex, TreeRelTypeIndex:
		return Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 16, EntryWidth: 24}, true
	case TreeCounts:
		return Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 24, EntryWidth: 40}, true
	case TreeFreeNodeIDs, TreeFreeRelIDs:
		return Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 8, EntryWidth: 16}, true
	}
	return Descriptor{}, false
}

// RootLayerDescriptor returns the shape of the dense.bin root layer: key
// nodeID (one word), value sub-tree root page (§12.10).
func RootLayerDescriptor() Descriptor {
	return Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 8, EntryWidth: 16}
}

// DenseDescriptor returns the shape of a dense adjacency sub-tree: key
// (type<<2|dir, nbr, relID), then the 24-byte record header, then the
// weight copy when the store was created with it (§12.10).
func DenseDescriptor(weightCopy bool) Descriptor {
	w := uint16(48)
	if weightCopy {
		w = 56
	}
	return Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 24, EntryWidth: w}
}

// leafWidth and innerWidth return the FIXED entry width of level-0 and
// higher pages.
func (d Descriptor) leafWidth() int  { return int(d.EntryWidth) }
func (d Descriptor) innerWidth() int { return int(d.KeyWidth) + childBytes }

// widthAt returns the FIXED entry width of a page of level lvl.
func (d Descriptor) widthAt(lvl uint8) int {
	if lvl == 0 {
		return d.leafWidth()
	}
	return d.innerWidth()
}

// Errors.
var (
	// ErrInvalidDescriptor reports a tree shape this package does not
	// implement (see [Descriptor.Validate]).
	ErrInvalidDescriptor = errors.New("btree: invalid tree descriptor")
	// ErrEntryTooLarge reports a key or entry above the format's maximum
	// (MaxKeyBytes, MaxEntryBytes, or the FIXED widths). Nothing is changed.
	ErrEntryTooLarge = errors.New("btree: entry too large")
	// ErrInvalidKey reports a key of the wrong width for a FIXED tree, an
	// empty key to store in a SLOTTED tree, or a value of the wrong width.
	ErrInvalidKey = errors.New("btree: invalid key or value width")
	// ErrKeyExists reports an insert of a key already present.
	ErrKeyExists = errors.New("btree: key already present")
	// ErrKeyNotFound reports an update of a key that is absent.
	ErrKeyNotFound = errors.New("btree: key not found")
	// ErrUniqueViolation reports an InsertUnique whose check found a
	// conflicting live entry. Nothing is changed.
	ErrUniqueViolation = errors.New("btree: unique constraint violated")
	// ErrUniqueWait reports an InsertUnique whose check asked to wait for
	// the owner of a conflicting entry. Nothing is changed and no latch is
	// held: the caller waits, then retries.
	ErrUniqueWait = errors.New("btree: unique check must wait")
	// ErrTreeNotFound reports a tree id that is not in use, or a dense node
	// without a sub-tree.
	ErrTreeNotFound = errors.New("btree: tree not found")
	// ErrTreeExists reports the creation of a tree id or sub-tree already in
	// use.
	ErrTreeExists = errors.New("btree: tree already exists")
	// ErrTreeDropped reports an operation on a dropped tree.
	ErrTreeDropped = errors.New("btree: tree dropped")
	// ErrTooTall reports a split that would make a tree taller than
	// MaxTreeHeight.
	ErrTooTall = errors.New("btree: tree height limit reached")
	// ErrNotEmpty reports a bulk load into a tree that already has a root.
	ErrNotEmpty = errors.New("btree: bulk load into a non-empty tree")
	// ErrNoAnchorSlot reports a bulk load of an index.bin tree that found
	// every bulk-load anchor slot lost to failed aborts whose pages still
	// cannot be retired (anchor.go); it wraps the last retirement error.
	// Nothing is changed; a reopen retires the pages and frees the slots.
	ErrNoAnchorSlot = errors.New("btree: no bulk-load anchor slot")
	// ErrUnsorted reports bulk-load input that is not strictly ascending.
	ErrUnsorted = errors.New("btree: bulk-load keys not strictly ascending")
	// ErrInvalidOp reports an op that does not apply to a B+tree page: a
	// redo-time format violation, wrapped as corruption by [ApplyOp].
	ErrInvalidOp = errors.New("btree: op does not apply to the page")
)

// corrupt returns the typed corruption error of page in file k.
func corrupt(k pagefile.FileKind, page uint64, reason string) error {
	return &pagefile.CorruptError{Reason: reason, Page: page, File: k}
}

// Header word layout (§1.2, §4.1, §11.1): the common header is words 0–3, the
// node header words 4–7.
const (
	wLSN      = 0
	wTypeWord = 1 // crc u32 | pageType << 32 | formatVersion << 40 | pageFlags << 48
	wOwner    = 2
	wHole     = 3 // lower u16 | upper << 16 | itemCount << 32 | reserved << 48
	wRight    = 4
	wLeft     = 5
	wShape    = 6 // level | layout << 8 | keyFormat << 16 | nodeFlags << 24 | keyWidth << 32 | entryWidth << 48
	wLeftmost = 7
)

// node is the decoded header of a B+tree page: words 1–7. It is a plain value.
type node struct {
	owner      uint64
	right      uint64
	left       uint64
	leftmost   uint64
	typ        pagefile.PageType
	fmtVersion uint8
	pageFlags  uint16
	lower      uint16
	upper      uint16
	count      uint16
	reserved   uint16
	level      uint8
	layout     Layout
	keyFormat  KeyFormat
	flags      uint8
	keyWidth   uint16
	entryWidth uint16
}

// decodeNode decodes header words w[1..7] into n (w[0], the page LSN, is ignored). It fills the
// memory of its caller: a header returned by value is copied in wide words right after its narrow
// fields were written, and the processor waits there until each of them has left the store
// buffer. A descent does this for each level.
func decodeNode(w *[8]uint64, n *node) {
	n.typ = pagefile.PageType(lo8(w[wTypeWord] >> 32))
	n.fmtVersion = lo8(w[wTypeWord] >> 40)
	n.pageFlags = uint16(w[wTypeWord] >> 48)
	n.owner = w[wOwner]
	n.lower = lo16(w[wHole])
	n.upper = lo16(w[wHole] >> 16)
	n.count = lo16(w[wHole] >> 32)
	n.reserved = uint16(w[wHole] >> 48)
	n.right = w[wRight]
	n.left = w[wLeft]
	n.level = lo8(w[wShape])
	n.layout = Layout(lo8(w[wShape] >> 8))
	n.keyFormat = KeyFormat(lo8(w[wShape] >> 16))
	n.flags = lo8(w[wShape] >> 24)
	n.keyWidth = lo16(w[wShape] >> 32)
	n.entryWidth = uint16(w[wShape] >> 48)
	n.leftmost = w[wLeftmost]
}

// shapeWord encodes word 6 of the node header.
func shapeWord(level uint8, d Descriptor, flags uint8) uint64 {
	kw, ew := uint64(0), uint64(0)
	if d.Layout == LayoutFixed {
		kw = uint64(d.KeyWidth)
		ew = uint64(d.widthAt(level)) //nolint:gosec // G115: widthAt <= bodyBytes/4 by Validate
	}
	return uint64(level) | uint64(d.Layout)<<8 | uint64(d.KeyFormat)<<16 | uint64(flags)<<24 | kw<<32 | ew<<48
}

// isLeaf reports whether n is a leaf page.
func (n *node) isLeaf() bool { return n.level == 0 }

// isRoot reports whether n carries the ROOT flag.
func (n *node) isRoot() bool { return n.flags&nodeFlagRoot != 0 }

// conforms checks the structural invariants of a page of tree shape d and
// owner owner at level lvl (lvl < 0: any level) on a header read from a page
// (§4.4, §11). It reports a constant reason when a check fails.
func (n *node) conforms(d Descriptor, owner uint64, lvl int) (string, bool) {
	wantType := pagefile.PageTypeBTreeInternal
	if n.level == 0 {
		wantType = pagefile.PageTypeBTreeLeaf
	}
	switch {
	case n.typ != wantType:
		return "B+tree page type does not match its level", false
	case n.fmtVersion != pageFormatVersion || n.pageFlags != 0 || n.reserved != 0:
		return "B+tree page header field invalid", false
	case n.owner != owner:
		return "B+tree page owner does not match its tree", false
	case lvl >= 0 && int(n.level) != lvl:
		return "B+tree page level does not match its parent", false
	case int(n.level) >= MaxTreeHeight:
		return "B+tree page level above the height limit", false
	case n.layout != d.Layout || n.keyFormat != d.KeyFormat:
		return "B+tree page shape does not match its tree", false
	case n.flags&^nodeFlagRoot != 0:
		return "B+tree node flags reserved bits set", false
	case n.isLeaf() && n.leftmost != 0:
		return "B+tree leaf carries a leftmost child", false
	case !n.isLeaf() && n.leftmost == 0:
		return "B+tree internal page has no leftmost child", false
	}
	if d.Layout == LayoutFixed {
		w := d.widthAt(n.level)
		switch {
		case n.keyWidth != d.KeyWidth || int(n.entryWidth) != w:
			return "B+tree FIXED widths do not match the tree", false
		case int(n.count) > bodyBytes/w:
			return "B+tree FIXED item count above capacity", false
		case int(n.lower) != HeaderBytes+int(n.count)*w || n.upper != PageSize:
			return "B+tree FIXED hole bounds invalid", false
		}
		return "", true
	}
	switch {
	case n.keyWidth != 0 || n.entryWidth != 0:
		return "B+tree SLOTTED widths not zero", false
	case int(n.count) > maxSlotted:
		return "B+tree SLOTTED item count above capacity", false
	case int(n.lower) != pad8(HeaderBytes+2*int(n.count)):
		return "B+tree SLOTTED lower bound invalid", false
	case n.upper < n.lower || n.upper > PageSize || n.upper%8 != 0:
		return "B+tree SLOTTED upper bound invalid", false
	}
	return "", true
}

// pad8 rounds x up to a multiple of 8.
func pad8(x int) int { return (x + 7) &^ 7 }

// slottedEntrySize returns the size of a SLOTTED entry with a key of k bytes
// and a value of v bytes: header, padded key, padded value (§11.3).
func slottedEntrySize(k, v int) int { return entryHeaderBytes + pad8(k) + pad8(v) }

// entryHeaderWord encodes a SLOTTED entry header.
func entryHeaderWord(k, v int, f EntryFlags) uint64 {
	return uint64(k) | uint64(v)<<16 | uint64(f)<<32 //nolint:gosec // G115: k, v <= MaxEntryBytes
}

// lo8 and lo16 extract the low 8 or 16 bits of a page word: the narrow fields
// of §1.2 are read by shift and truncation, which is intended.
func lo8(x uint64) uint8   { return uint8(x) }  //nolint:gosec // G115: field extraction, truncation intended
func lo16(x uint64) uint16 { return uint16(x) } //nolint:gosec // G115: field extraction, truncation intended
