package record

import (
	"encoding/binary"
	"fmt"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Inline adjacency of a node body (docs/storage-format-v1.md §8.5, §8.6;
// spike 3391 DECISION 4246; 3386 DECISIONs 4232, 4233).
//
// The adjacency section is a sequence of groups, one per relationship type held
// inline, sorted by type id ascending. A group is an 8-byte header followed by
// its entries in three segments, OUT, LOOP and IN, each sorted by (nbr, relID)
// ascending:
//
//	header u64  type u32 | nOut u10 | nLoop u10 | nIn u10 | 2 reserved bits
//	entry       nbr u64, relID u64 [, weight 8 B when the store copies weights]
//
// A self-loop is one LOOP entry whose nbr is the owning node. The block is
// versioned as a whole through the node header (D8b; D19: no per-slot stamps):
// a change builds a new block, which the node write stores as the new body.

// Dir is the direction code of an adjacency entry, shared with the dense key
// (§8.5, §12.10).
//
// Dir is a plain value and safe for concurrent use.
type Dir uint8

// Direction codes (3391 change 1).
const (
	// DirOut is an outgoing relationship: nbr is its target.
	DirOut Dir = 0
	// DirLoop is a self-loop: nbr is the owning node; it is stored once.
	DirLoop Dir = 1
	// DirIn is an incoming relationship: nbr is its source.
	DirIn Dir = 2
)

// Valid reports whether d is one of the three direction codes.
func (d Dir) Valid() bool { return d <= DirIn }

// Direction selects the segments a traversal reads (§8.5): directed cursors
// return LOOP entries for both OUT and IN; Both returns each entry once.
//
// Direction is a plain value and safe for concurrent use.
type Direction uint8

// Traversal directions.
const (
	// Outgoing reads OUT then LOOP.
	Outgoing Direction = iota
	// Incoming reads LOOP then IN.
	Incoming
	// Both reads OUT, LOOP, IN.
	Both
)

// segments returns the first and last segment a direction reads; segments
// are read in canonical order (type, dir, nbr, relID).
func (d Direction) segments() (first, last Dir, ok bool) {
	switch d {
	case Outgoing:
		return DirOut, DirLoop, true
	case Incoming:
		return DirLoop, DirIn, true
	case Both:
		return DirOut, DirIn, true
	}
	return 0, 0, false
}

// Inline adjacency constants (§2.1, §8.5, §8.6).
const (
	// GroupHeaderBytes is the size of a group header.
	GroupHeaderBytes = 8
	// InlineEntryBytes is the size of an inline entry without a weight copy.
	InlineEntryBytes = 16
	// InlineEntryBytesWeighted is the size of an inline entry that carries
	// the D18 weight copy.
	InlineEntryBytesWeighted = 24
	// InlineAdjBudgetBytes is the byte budget of one inline group (§8.6).
	InlineAdjBudgetBytes = pagefile.InlineAdjBudgetBytes
	// maxSegment is the largest count a 10-bit segment field holds.
	maxSegment = 1<<10 - 1
	// linearScanMax is the segment length below which lookups scan linearly
	// (§8.5).
	linearScanMax = 16

	grpOutShift  = 32
	grpLoopShift = 42
	grpInShift   = 52
	grpCountMask = maxSegment
	grpReserved  = uint64(3) << 62
)

// Threshold returns T(t) of §8.6 for entries of entryBytes: the largest number
// of entries one inline group holds (255 for 16-byte entries, 170 for 24-byte
// entries). A group whose entry count would exceed it moves to the dense tree.
func Threshold(entryBytes int) int {
	if entryBytes != InlineEntryBytes && entryBytes != InlineEntryBytesWeighted {
		return 0
	}
	return (InlineAdjBudgetBytes - GroupHeaderBytes) / entryBytes
}

// EntryBytesFor returns the inline entry size of a store created with weight
// encoding w: 24 bytes when the D18 weight copy is on (§9.2), else 16.
func EntryBytesFor(w pagefile.WeightEncoding) int {
	if w.Copy {
		return InlineEntryBytesWeighted
	}
	return InlineEntryBytes
}

// GroupHeader is a decoded inline group header (§8.5).
//
// GroupHeader is a plain value and safe for concurrent use.
type GroupHeader struct {
	// Type is the relationship type id.
	Type uint32
	// NOut, NLoop and NIn are the segment lengths.
	NOut, NLoop, NIn uint16
}

// Count returns the group's entry count (a loop counted once), the number
// compared with T(t).
func (g GroupHeader) Count() int { return int(g.NOut) + int(g.NLoop) + int(g.NIn) }

// seg returns the length of segment d.
func (g GroupHeader) seg(d Dir) int {
	switch d {
	case DirOut:
		return int(g.NOut)
	case DirLoop:
		return int(g.NLoop)
	}
	return int(g.NIn)
}

// segStart returns the index of the first entry of segment d.
func (g GroupHeader) segStart(d Dir) int {
	switch d {
	case DirOut:
		return 0
	case DirLoop:
		return int(g.NOut)
	}
	return int(g.NOut) + int(g.NLoop)
}

// word encodes g.
func (g GroupHeader) word() uint64 {
	return uint64(g.Type) | uint64(g.NOut)<<grpOutShift | uint64(g.NLoop)<<grpLoopShift | uint64(g.NIn)<<grpInShift
}

// groupHeaderFromWord decodes a group header word, rejecting reserved bits.
func groupHeaderFromWord(w uint64) (GroupHeader, error) {
	if w&grpReserved != 0 {
		return GroupHeader{}, corrupt("adjacency group header reserved bits set")
	}
	return GroupHeader{
		Type:  uint32(w), //nolint:gosec // G115: low 32 bits by definition (§8.5)
		NOut:  uint16((w >> grpOutShift) & grpCountMask),
		NLoop: uint16((w >> grpLoopShift) & grpCountMask),
		NIn:   uint16((w >> grpInShift) & grpCountMask),
	}, nil
}

// checkNext validates g as group gi of a section, which follows a group of type
// prev when gi > 0: types strictly ascending, and one to T(t) entries.
func (g GroupHeader) checkNext(gi int, prev uint32, entryBytes int) error {
	if gi > 0 && g.Type <= prev {
		return corrupt("adjacency groups not in type order")
	}
	if n := g.Count(); n == 0 || n > Threshold(entryBytes) {
		return corrupt("adjacency group entry count out of range")
	}
	return nil
}

// AdjEntry is one inline adjacency entry.
//
// AdjEntry is a plain value and safe for concurrent use.
type AdjEntry struct {
	// Nbr is the other endpoint (the owning node for a LOOP entry).
	Nbr uint64
	// RelID is the relationship id.
	RelID uint64
	// Weight is the copied weight word (the fixed-width encoding zero-padded
	// to 8 bytes, little-endian); 0 when the store does not copy weights.
	Weight uint64
}

// less reports whether e sorts before (nbr, relID) in a segment.
func (e AdjEntry) less(nbr, relID uint64) bool {
	return e.Nbr < nbr || (e.Nbr == nbr && e.RelID < relID)
}

// AdjBlock is a validated view of the adjacency section of a node body: its
// bytes, its group count and its entry width. It aliases the bytes it was
// parsed from or built in.
//
// An AdjBlock is a read-only view; it is safe for concurrent reads while the
// bytes it aliases are not modified.
type AdjBlock struct {
	b          []byte
	groups     int
	entryBytes int
}

// EmptyAdjBlock returns an adjacency block with no group for entries of
// entryBytes.
func EmptyAdjBlock(entryBytes int) AdjBlock { return AdjBlock{entryBytes: entryBytes} }

// Bytes returns the block's encoding.
func (a AdjBlock) Bytes() []byte { return a.b }

// GroupCount returns the number of groups.
func (a AdjBlock) GroupCount() int { return a.groups }

// EntryBytes returns the entry width of the block.
func (a AdjBlock) EntryBytes() int { return a.entryBytes }

// ParseAdjBlock validates b as groups inline adjacency groups of entryBytes
// entries owned by node owner, consuming b exactly (§8.5): group types strictly
// ascending; reserved header bits zero; every group non-empty with at most
// T(t) entries; each segment strictly ascending by (nbr, relID); every LOOP
// entry's nbr equal to owner. The loop is bounded by the length of b. It does
// not allocate; a failed check returns an error wrapping [ErrCorrupt].
func ParseAdjBlock(b []byte, groups, entryBytes int, owner uint64) (AdjBlock, error) {
	if Threshold(entryBytes) == 0 {
		return AdjBlock{}, fmt.Errorf("%w: inline entry width %d", ErrInvalidNode, entryBytes)
	}
	off := 0
	var prevType uint32
	for gi := range groups {
		if GroupHeaderBytes > len(b)-off {
			return AdjBlock{}, corrupt("adjacency group header beyond the body")
		}
		g, err := groupHeaderFromWord(binary.LittleEndian.Uint64(b[off:]))
		if err != nil {
			return AdjBlock{}, err
		}
		if err := g.checkNext(gi, prevType, entryBytes); err != nil {
			return AdjBlock{}, err
		}
		prevType = g.Type
		n := g.Count()
		off += GroupHeaderBytes
		if n*entryBytes > len(b)-off {
			return AdjBlock{}, corrupt("adjacency group entries beyond the body")
		}
		grp := AdjGroup{hdr: g, b: b[off : off+n*entryBytes], entryBytes: entryBytes}
		if err := grp.check(owner); err != nil {
			return AdjBlock{}, err
		}
		off += n * entryBytes
	}
	if off != len(b) {
		return AdjBlock{}, corrupt("adjacency section length does not match its groups")
	}
	return AdjBlock{b: b, groups: groups, entryBytes: entryBytes}, nil
}

// AdjGroup is a view of one inline group: its header and entries.
//
// An AdjGroup is a read-only view; it is safe for concurrent reads while the
// bytes it aliases are not modified.
type AdjGroup struct {
	b          []byte
	entryBytes int
	hdr        GroupHeader
}

// Header returns the group header.
func (g AdjGroup) Header() GroupHeader { return g.hdr }

// Type returns the group's relationship type id.
func (g AdjGroup) Type() uint32 { return g.hdr.Type }

// Len returns the number of entries of segment d.
func (g AdjGroup) Len(d Dir) int { return g.hdr.seg(d) }

// at returns the i-th entry of the group (all segments).
func (g AdjGroup) at(i int) AdjEntry {
	e := g.b[i*g.entryBytes:]
	ent := AdjEntry{Nbr: binary.LittleEndian.Uint64(e), RelID: binary.LittleEndian.Uint64(e[8:])}
	if g.entryBytes == InlineEntryBytesWeighted {
		ent.Weight = binary.LittleEndian.Uint64(e[16:])
	}
	return ent
}

// Entry returns the i-th entry of segment d; i must be below Len(d).
func (g AdjGroup) Entry(d Dir, i int) AdjEntry { return g.at(g.hdr.segStart(d) + i) }

// check validates segment order and LOOP neighbours.
func (g AdjGroup) check(owner uint64) error {
	for d := DirOut; d <= DirIn; d++ {
		start, n := g.hdr.segStart(d), g.hdr.seg(d)
		for i := range n {
			e := g.at(start + i)
			if d == DirLoop && e.Nbr != owner {
				return corrupt("adjacency LOOP entry names another node")
			}
			if i > 0 && !g.at(start+i-1).less(e.Nbr, e.RelID) {
				return corrupt("adjacency segment not in (nbr, relID) order")
			}
		}
	}
	return nil
}

// search returns the first index in segment d whose entry is not less than
// (nbr, relID): a linear scan below 16 entries, a binary search above (§8.5).
func (g AdjGroup) search(d Dir, nbr, relID uint64) int {
	start, n := g.hdr.segStart(d), g.hdr.seg(d)
	if n < linearScanMax {
		i := 0
		for i < n && g.at(start+i).less(nbr, relID) {
			i++
		}
		return i
	}
	lo, hi := 0, n
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if g.at(start+m).less(nbr, relID) {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo
}

// Find returns the index range [lo, hi) of segment d holding the entries whose
// nbr equals nbr (parallel relationships), in relID order.
func (g AdjGroup) Find(d Dir, nbr uint64) (lo, hi int) {
	lo = g.search(d, nbr, 0)
	hi = lo
	start, n := g.hdr.segStart(d), g.hdr.seg(d)
	for hi < n && g.at(start+hi).Nbr == nbr {
		hi++
	}
	return lo, hi
}

// Lookup returns the entry (nbr, relID) of segment d.
func (g AdjGroup) Lookup(d Dir, nbr, relID uint64) (AdjEntry, bool) {
	i := g.search(d, nbr, relID)
	if i < g.hdr.seg(d) {
		if e := g.Entry(d, i); e.Nbr == nbr && e.RelID == relID {
			return e, true
		}
	}
	return AdjEntry{}, false
}

// Entries returns the group's entries for traversal direction dir in canonical
// order (dir code, nbr, relID), each with its direction code. A cursor that
// must not allocate indexes the segments with [AdjGroup.Len] and
// [AdjGroup.Entry] instead.
func (g AdjGroup) Entries(dir Direction) iter.Seq2[Dir, AdjEntry] {
	return func(yield func(Dir, AdjEntry) bool) {
		first, last, ok := dir.segments()
		if !ok {
			return
		}
		for d := first; d <= last; d++ {
			start, n := g.hdr.segStart(d), g.hdr.seg(d)
			for i := range n {
				if !yield(d, g.at(start+i)) {
					return
				}
			}
		}
	}
}

// Groups returns the block's groups in type order.
func (a AdjBlock) Groups() iter.Seq[AdjGroup] {
	return func(yield func(AdjGroup) bool) {
		off := 0
		for range a.groups {
			g, next := a.groupAt(off)
			if !yield(g) {
				return
			}
			off = next
		}
	}
}

// groupAt returns the group whose header is at off and the offset after it.
// The block was validated, so the header is well formed.
func (a AdjBlock) groupAt(off int) (AdjGroup, int) {
	w := binary.LittleEndian.Uint64(a.b[off:])
	g := GroupHeader{
		Type:  uint32(w), //nolint:gosec // G115: low 32 bits by definition (§8.5)
		NOut:  uint16((w >> grpOutShift) & grpCountMask),
		NLoop: uint16((w >> grpLoopShift) & grpCountMask),
		NIn:   uint16((w >> grpInShift) & grpCountMask),
	}
	start := off + GroupHeaderBytes
	end := start + g.Count()*a.entryBytes
	return AdjGroup{hdr: g, b: a.b[start:end:end], entryBytes: a.entryBytes}, end
}

// find returns the group of type t, the offset of its header, and whether it
// exists; when it does not, off is where it would be inserted.
func (a AdjBlock) find(t uint32) (g AdjGroup, off int, ok bool) {
	for range a.groups {
		grp, next := a.groupAt(off)
		if grp.hdr.Type == t {
			return grp, off, true
		}
		if grp.hdr.Type > t {
			return AdjGroup{}, off, false
		}
		off = next
	}
	return AdjGroup{}, off, false
}

// typeIn reports whether any group's type is in the strictly ascending u32
// list sec.
func (a AdjBlock) typeIn(sec []byte) bool {
	off := 0
	for range a.groups {
		g, next := a.groupAt(off)
		if searchIDs(sec, g.hdr.Type) {
			return true
		}
		off = next
	}
	return false
}

// Group returns the group of relationship type t.
func (a AdjBlock) Group(t uint32) (AdjGroup, bool) {
	g, _, ok := a.find(t)
	return g, ok
}

// LargestGroup returns the type and entry count of the group with the most
// entries (the lowest type on a tie): the group the page-fit guard of §8.6
// moves to the dense tree first.
func (a AdjBlock) LargestGroup() (t uint32, count int, ok bool) {
	off := 0
	for range a.groups {
		g, next := a.groupAt(off)
		if n := g.hdr.Count(); n > count {
			t, count, ok = g.hdr.Type, n, true
		}
		off = next
	}
	return t, count, ok
}

// checkMutation validates the arguments shared by the mutators.
func (a AdjBlock) checkMutation(d Dir) error {
	if Threshold(a.entryBytes) == 0 {
		return fmt.Errorf("%w: inline entry width %d", ErrInvalidNode, a.entryBytes)
	}
	if !d.Valid() {
		return fmt.Errorf("%w: direction code %d", ErrInvalidNode, d)
	}
	return nil
}

// appendEntry appends e in the block's entry width.
func (a AdjBlock) appendEntry(dst []byte, e AdjEntry) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, e.Nbr)
	dst = binary.LittleEndian.AppendUint64(dst, e.RelID)
	if a.entryBytes == InlineEntryBytesWeighted {
		dst = binary.LittleEndian.AppendUint64(dst, e.Weight)
	}
	return dst
}

// InsertAdjEntry builds in dst[:0] the block a with entry e added to segment d
// of the group of type t, creating the group in type order when absent, and
// returns the new block, which aliases dst. dst must not alias a.
//
// It fails with [ErrGroupFull] when the group already holds T(t) entries (the
// caller moves the group to the dense tree, §8.6), with [ErrDuplicateEntry]
// when (d, e.Nbr, e.RelID) is present, and with [ErrInvalidNode] for a bad
// direction, a LOOP entry whose nbr is not owner, or a weight on a block
// without weight copies.
func InsertAdjEntry(dst []byte, a AdjBlock, owner uint64, t uint32, d Dir, e AdjEntry) (AdjBlock, error) {
	if err := a.checkMutation(d); err != nil {
		return AdjBlock{}, err
	}
	if d == DirLoop && e.Nbr != owner {
		return AdjBlock{}, fmt.Errorf("%w: LOOP entry must name its own node", ErrInvalidNode)
	}
	if e.Weight != 0 && a.entryBytes != InlineEntryBytesWeighted {
		return AdjBlock{}, fmt.Errorf("%w: weight on a block without weight copies", ErrInvalidNode)
	}
	g, off, ok := a.find(t)
	dst = append(dst[:0], a.b[:off]...)
	groups := a.groups
	if !ok {
		h := GroupHeader{Type: t}
		setSeg(&h, d, 1)
		dst = binary.LittleEndian.AppendUint64(dst, h.word())
		dst = a.appendEntry(dst, e)
		dst = append(dst, a.b[off:]...)
		return AdjBlock{b: dst, groups: groups + 1, entryBytes: a.entryBytes}, nil
	}
	if g.hdr.Count() >= Threshold(a.entryBytes) {
		return AdjBlock{}, ErrGroupFull
	}
	if g.hdr.seg(d) >= maxSegment {
		return AdjBlock{}, ErrGroupFull
	}
	i := g.search(d, e.Nbr, e.RelID)
	if i < g.hdr.seg(d) {
		if cur := g.Entry(d, i); cur.Nbr == e.Nbr && cur.RelID == e.RelID {
			return AdjBlock{}, ErrDuplicateEntry
		}
	}
	h := g.hdr
	setSeg(&h, d, g.hdr.seg(d)+1)
	dst = binary.LittleEndian.AppendUint64(dst, h.word())
	at := (g.hdr.segStart(d) + i) * a.entryBytes
	dst = append(dst, g.b[:at]...)
	dst = a.appendEntry(dst, e)
	dst = append(dst, g.b[at:]...)
	end := off + GroupHeaderBytes + len(g.b)
	dst = append(dst, a.b[end:]...)
	return AdjBlock{b: dst, groups: groups, entryBytes: a.entryBytes}, nil
}

// RemoveAdjEntry builds in dst[:0] the block a without entry (nbr, relID) of
// segment d of the group of type t, dropping the group when it becomes empty,
// and returns the new block (aliasing dst) and whether the entry existed. When
// it did not, the returned block is a itself and dst is untouched. dst must
// not alias a.
func RemoveAdjEntry(dst []byte, a AdjBlock, t uint32, d Dir, nbr, relID uint64) (AdjBlock, bool, error) {
	if err := a.checkMutation(d); err != nil {
		return AdjBlock{}, false, err
	}
	g, off, ok := a.find(t)
	if !ok {
		return a, false, nil
	}
	i := g.search(d, nbr, relID)
	if i >= g.hdr.seg(d) {
		return a, false, nil
	}
	if cur := g.Entry(d, i); cur.Nbr != nbr || cur.RelID != relID {
		return a, false, nil
	}
	end := off + GroupHeaderBytes + len(g.b)
	dst = append(dst[:0], a.b[:off]...)
	if g.hdr.Count() == 1 {
		dst = append(dst, a.b[end:]...)
		return AdjBlock{b: dst, groups: a.groups - 1, entryBytes: a.entryBytes}, true, nil
	}
	h := g.hdr
	setSeg(&h, d, g.hdr.seg(d)-1)
	dst = binary.LittleEndian.AppendUint64(dst, h.word())
	at := (g.hdr.segStart(d) + i) * a.entryBytes
	dst = append(dst, g.b[:at]...)
	dst = append(dst, g.b[at+a.entryBytes:]...)
	dst = append(dst, a.b[end:]...)
	return AdjBlock{b: dst, groups: a.groups, entryBytes: a.entryBytes}, true, nil
}

// RemoveAdjGroup builds in dst[:0] the block a without the group of type t —
// the inline half of an inline → dense move (§12.10), whose entries the caller
// reads from the group first — and returns the new block (aliasing dst) and
// whether the group existed. When it did not, the returned block is a itself.
// dst must not alias a.
func RemoveAdjGroup(dst []byte, a AdjBlock, t uint32) (AdjBlock, bool, error) {
	if err := a.checkMutation(DirOut); err != nil {
		return AdjBlock{}, false, err
	}
	g, off, ok := a.find(t)
	if !ok {
		return a, false, nil
	}
	end := off + GroupHeaderBytes + len(g.b)
	dst = append(dst[:0], a.b[:off]...)
	dst = append(dst, a.b[end:]...)
	return AdjBlock{b: dst, groups: a.groups - 1, entryBytes: a.entryBytes}, true, nil
}

// SetAdjWeight builds in dst[:0] the block a with the weight copy of entry
// (nbr, relID) of segment d of the group of type t set to weight (a weight
// change rewrites both endpoints' entries, §9.2), and returns the new block
// (aliasing dst) and whether the entry existed. It fails with [ErrInvalidNode]
// on a block without weight copies. dst must not alias a.
func SetAdjWeight(dst []byte, a AdjBlock, t uint32, d Dir, nbr, relID, weight uint64) (AdjBlock, bool, error) {
	if err := a.checkMutation(d); err != nil {
		return AdjBlock{}, false, err
	}
	if a.entryBytes != InlineEntryBytesWeighted {
		return AdjBlock{}, false, fmt.Errorf("%w: weight on a block without weight copies", ErrInvalidNode)
	}
	g, off, ok := a.find(t)
	if !ok {
		return a, false, nil
	}
	i := g.search(d, nbr, relID)
	if i >= g.hdr.seg(d) {
		return a, false, nil
	}
	if cur := g.Entry(d, i); cur.Nbr != nbr || cur.RelID != relID {
		return a, false, nil
	}
	dst = append(dst[:0], a.b...)
	at := off + GroupHeaderBytes + (g.hdr.segStart(d)+i)*a.entryBytes + 16
	binary.LittleEndian.PutUint64(dst[at:], weight)
	return AdjBlock{b: dst, groups: a.groups, entryBytes: a.entryBytes}, true, nil
}

// setSeg sets the length of segment d of h.
func setSeg(h *GroupHeader, d Dir, n int) {
	v := uint16(n) //nolint:gosec // G115: n <= maxSegment, checked by the callers
	switch d {
	case DirOut:
		h.NOut = v
	case DirLoop:
		h.NLoop = v
	default:
		h.NIn = v
	}
}
