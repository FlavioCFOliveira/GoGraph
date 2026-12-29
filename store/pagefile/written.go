package pagefile

// Rule Z (docs/storage-format-v1.md §1.8): a page that some structure can reach is never
// all-zero on disk after a checkpoint, except while its INIT or its image is still in the
// log. A page of zeros in such a place was therefore lost, and is not a page that was
// never written.
//
// One meta slot per file bounds the pages for which the position alone tells: the id
// high-water of a record file, and the number of space-map groups of any other file. The
// record that raises the slot also initialises the pages it covers. Every other page is
// reached through a pointer or through its space-map code, and its reader checks it.

// BoundSlot returns the meta slot that bounds the pages of a file of kind k that must
// have been written (see [MustBeWritten]).
func BoundSlot(k FileKind) int {
	if k.HasSpaceMap() {
		return MetaSlotMapGroups
	}
	return MetaSlotIDHighWater
}

// RecordPagesEnd returns the page after the last record page that holds an id below
// highWater, in a file of kind k ([FileKindNodes] or [FileKindRels]).
func RecordPagesEnd(k FileKind, highWater uint64) uint64 {
	perPage := uint64(nodeSlotsPerPage)
	if k == FileKindRels {
		perPage = relSlotsPerPage
	}
	return recordFirstPage + (highWater+perPage-1)/perPage
}

// MustBeWritten reports whether page pageNo of a file of kind k must hold an initialised
// page, given the value of its bound slot ([BoundSlot]).
func MustBeWritten(k FileKind, pageNo, bound uint64) bool {
	t, fixed := fixedPageType(k, pageNo)
	switch {
	case fixed && t == PageTypeSpaceMap:
		return pageNo/spaceMapGroupPages < bound
	case fixed:
		return true
	case k == FileKindNodes || k == FileKindRels:
		return pageNo < RecordPagesEnd(k, bound)
	}
	return false
}

// initialPages returns the number of pages a new file of kind k is created with: every
// fixed position of §5.3 up to the first page that is not.
func initialPages(k FileKind) uint64 {
	n := uint64(MetaPageNo + 1)
	for {
		if _, fixed := fixedPageType(k, n); !fixed {
			return n
		}
		n++
	}
}

// encodeInitial writes page pageNo of a new file of kind k into page: a page of a fixed
// position after the meta page, with nothing but its header.
func encodeInitial(page *[PageSize]byte, k FileKind, pageNo uint64, seed Seed) error {
	t, _ := fixedPageType(k, pageNo)
	h := PageHeader{Type: t, FormatVersion: PageFormatVersion}
	switch t {
	case PageTypeRootDirectory:
		h.Owner = pageNo - rootDirFirstPage
	case PageTypeUndoDirectory:
		h.Owner = pageNo - undoDirFirstPage
	}
	clear(page[:])
	if err := EncodeHeader(h, page[:]); err != nil {
		return err
	}
	SetCRC(page, pageNo, k, seed)
	return nil
}
