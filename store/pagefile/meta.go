package pagefile

import "encoding/binary"

// Meta page layout (docs/storage-format-v1.md §5.2): page 1 of every data
// file. Bytes 32–63 are reserved zero, bytes [64, 576) hold MetaSlots u64
// slots, bytes [576, PageSize) are reserved zero.
//
// Slots change only through META_SET ops inside WAL records, applied under the
// page's exclusive latch with the page-LSN guard and the full-page-image rule
// (§5.2, §14.4). There is no second copy of the page (bbolt double buffering
// rejected, [c4278]): a torn meta page is repaired by redo from its full-page
// image, so the meta page is never validated outside a page-cache fill.
const (
	// MetaPageNo is the page number of the meta page in every file.
	MetaPageNo = 1
	// MetaSlots is the number of u64 slots of a meta page.
	MetaSlots = 64
	// metaSlotsOff is the byte offset of slot 0.
	metaSlotsOff = 64
	// metaSlotsEnd is the end of the slot area.
	metaSlotsEnd = metaSlotsOff + 8*MetaSlots
)

// Meta slot assignments (§5.2). A slot number is meaningful only in the file
// it is defined for; every slot is 0 at creation.
const (
	// MetaSlotIDHighWater (nodes.bin, rels.bin): every id at or above it was
	// never allocated.
	MetaSlotIDHighWater = 0
	// MetaSlotDenseRootLayer (dense.bin): root-layer tree root page; 0 = no
	// dense node yet.
	MetaSlotDenseRootLayer = 0
	// MetaSlotLabelTokenHighWater (index.bin): label token id high-water.
	MetaSlotLabelTokenHighWater = 0
	// MetaSlotRelTypeTokenHighWater (index.bin): relationship-type token id
	// high-water.
	MetaSlotRelTypeTokenHighWater = 1
	// MetaSlotPropKeyTokenHighWater (index.bin): property-key token id
	// high-water.
	MetaSlotPropKeyTokenHighWater = 2
	// MetaSlotSchemaHighWater (index.bin): schema id high-water.
	MetaSlotSchemaHighWater = 3
	// MetaSlotUserTreeHighWater (index.bin): user tree id high-water.
	MetaSlotUserTreeHighWater = 4
	// MetaSlotMapGroups (props.bin, dense.bin, index.bin, undo.bin): the number of
	// space-map groups whose SPACE_MAP page has been written (rmp #3996, format §6).
	MetaSlotMapGroups = 8
	// MetaSlotSynthKeyHighWater (index.bin): the largest synthetic node-key
	// value the store may have handed out; 0 = none (D585, task 3488).
	MetaSlotSynthKeyHighWater = 6
	// MetaSlotBulkAnchorFirst (index.bin) is the first of MetaBulkAnchorSlots
	// slots, each naming the anchor page of one B+tree bulk load in progress
	// (the first page of the highest level built so far); 0 = free (rmp
	// #3744). Open retires the pages of every load a slot still names.
	MetaSlotBulkAnchorFirst = 16
	// MetaBulkAnchorSlots is the number of bulk-load anchor slots of
	// index.bin: the bound on concurrent bulk loads of its trees.
	MetaBulkAnchorSlots = 8
	// FirstUserTreeID is the first user tree id (§5.2).
	FirstUserTreeID = 16
)

// MetaSlotWord returns the index of the 8-byte word that holds meta slot
// slot, for a writer that publishes it with sync/atomic stores or a reader
// that copies it with sync/atomic loads (§1.2, §1.3). ok is false for a slot
// outside [0, MetaSlots).
func MetaSlotWord(slot int) (word int, ok bool) {
	if slot < 0 || slot >= MetaSlots {
		return 0, false
	}
	return metaSlotsOff/8 + slot, true
}

// MetaPage is a decoded meta page. It is a plain value and safe for
// concurrent use.
type MetaPage struct {
	// LSN is the page LSN.
	LSN uint64
	// Slots holds the 64 meta slots.
	Slots [MetaSlots]uint64
}

// EncodeEmptyMeta writes the meta page of a new file of kind k into page: pageType META,
// page LSN 0, the first space-map group counted in a file that has a space map, every
// other slot 0, checksum set (§3.2 step 1).
func EncodeEmptyMeta(page *[PageSize]byte, k FileKind, seed Seed) error {
	if !k.Valid() {
		return errInvalidFileKind
	}
	clear(page[:])
	if err := EncodeHeader(PageHeader{Type: PageTypeMeta, FormatVersion: PageFormatVersion}, page[:]); err != nil {
		return err
	}
	if k.HasSpaceMap() {
		binary.LittleEndian.PutUint64(page[metaSlotsOff+8*MetaSlotMapGroups:], 1)
	}
	SetCRC(page, MetaPageNo, k, seed)
	return nil
}

// DecodeMeta verifies and decodes the meta page of a file of kind k. It runs
// the checksum, the §4.4 structural checks and the §5.2 reserved-zero checks,
// and fails with a *[CorruptError] on any of them or on an all-zero page
// (creation always writes the meta page). Callers use it on a stable image: a
// page-cache fill under the exclusive latch, or a private copy.
func DecodeMeta(page *[PageSize]byte, k FileKind, seed Seed) (MetaPage, error) {
	if !k.Valid() {
		return MetaPage{}, errInvalidFileKind
	}
	empty, err := VerifyCRC(page, MetaPageNo, k, seed)
	if err != nil {
		return MetaPage{}, err
	}
	if empty {
		return MetaPage{}, corrupt(k, MetaPageNo, "meta page is empty")
	}
	h, err := DecodeHeader(page[:])
	if err != nil {
		return MetaPage{}, err
	}
	if err := h.Validate(k, MetaPageNo); err != nil {
		return MetaPage{}, err
	}
	if !zeroBytes(page[PageHeaderBytes:metaSlotsOff]) || !zeroBytes(page[metaSlotsEnd:]) {
		return MetaPage{}, corrupt(k, MetaPageNo, "reserved meta bytes are not zero")
	}
	m := MetaPage{LSN: h.LSN}
	for i := range m.Slots {
		off := metaSlotsOff + 8*i
		m.Slots[i] = binary.LittleEndian.Uint64(page[off : off+8])
	}
	return m, nil
}

// zeroBytes reports whether every byte of b is zero.
func zeroBytes(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
