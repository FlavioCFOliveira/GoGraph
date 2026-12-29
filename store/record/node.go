package record

import (
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Node store layout (docs/storage-format-v1.md §5.3, §8.1–§8.3).
const (
	// NodeSlotBytes is the size of a node slot (§8.2).
	NodeSlotBytes = pagefile.NodeSlotBytes
	// NodeSlotWords is the size of a node slot in 8-byte words.
	NodeSlotWords = NodeSlotBytes / 8
	// NodeSlotsPerPage is the number of node slots of a record page (§2.2).
	NodeSlotsPerPage = (pagefile.PageSize - pagefile.PageHeaderBytes) / NodeSlotBytes
	// NodeFirstPage is the first record page of nodes.bin (§5.3).
	NodeFirstPage = 2
	// NodeInlineBodyBytes is the largest body stored inside the slot (§2.1).
	NodeInlineBodyBytes = NodeSlotBytes - RecordHeaderBytes - nodeDescBytes
	// MaxNodeBodyBytes is the largest node body: one dynamic run never exceeds
	// the largest record image (§2.2, §8.2).
	MaxNodeBodyBytes = pagefile.MaxRecordImageBytes
	// NodeBodyHeaderBytes is the size of the body header (§8.3).
	NodeBodyHeaderBytes = 8
	// LabelInlineMaxBytes is the largest inline label list (§2.1).
	LabelInlineMaxBytes = 1024
	// MaxInlineLabels is the largest number of labels held inline.
	MaxInlineLabels = LabelInlineMaxBytes / 4
	// MaxDenseTypes is the largest dense-type list (§2.1
	// DenseTypeListMaxBytes / 4); a node with more dense types sets
	// DENSE_ALL.
	MaxDenseTypes = 1024 / 4
	// MaxNodeID is the largest node id whose record page lies in the 48-bit
	// page range (§1.6, §5.3).
	MaxNodeID = (maxPageNo-NodeFirstPage+1)*NodeSlotsPerPage - 1

	nodeDescBytes = 8
	nodeDescWord  = RecordHeaderWords     // word 3: labelCount, bodyBytes, bodyFlags
	nodeBodyWord  = RecordHeaderWords + 1 // word 4: body or dynRef
	nodeBodyOff   = nodeBodyWord * 8
)

// The derived constants of §2.2 at 16 KiB pages.
var (
	_ = [1]struct{}{}[NodeSlotsPerPage-127]
	_ = [1]struct{}{}[NodeInlineBodyBytes-96]
)

// NodeLocation returns the record page of node id and its slot index (§5.3:
// page = 2 + id / 127, slot = id mod 127). ok is false for an id above
// [MaxNodeID].
func NodeLocation(id uint64) (page uint64, slot int, ok bool) {
	if id > MaxNodeID {
		return 0, 0, false
	}
	return NodeFirstPage + id/NodeSlotsPerPage, int(id % NodeSlotsPerPage), true
}

// NodeSlotOffset returns the byte offset of slot within its record page.
func NodeSlotOffset(slot int) int { return pagefile.PageHeaderBytes + slot*NodeSlotBytes }

// BodyFlags are the bodyFlags of a node descriptor (§8.2).
//
// BodyFlags is a plain value and safe for concurrent use.
type BodyFlags uint16

// Node body flags (§8.2).
const (
	// BodyLabelsChain: the label list is in an overflow chain.
	BodyLabelsChain BodyFlags = 1 << 0
	// BodyPropsChain: the property block is in an overflow chain.
	BodyPropsChain BodyFlags = 1 << 1
	// BodyDenseAll: the node has more than [MaxDenseTypes] dense types; the
	// dense tree is consulted for every type.
	BodyDenseAll BodyFlags = 1 << 2

	bodyFlagsKnown = BodyLabelsChain | BodyPropsChain | BodyDenseAll
)

// NodeDescriptor is the 8-byte node descriptor that follows the record header
// (§8.2): labelCount u16, bodyBytes u16, bodyFlags u16, reserved u16.
//
// NodeDescriptor is a plain value and safe for concurrent use.
type NodeDescriptor struct {
	// LabelCount is the number of labels.
	LabelCount uint16
	// BodyBytes is the body length, inline or in the run.
	BodyBytes uint16
	// Flags are the body flags.
	Flags BodyFlags
}

// word encodes d.
func (d NodeDescriptor) word() uint64 {
	return uint64(d.LabelCount) | uint64(d.BodyBytes)<<16 | uint64(d.Flags)<<32
}

// descriptorFromWord decodes the descriptor word, rejecting reserved bits.
func descriptorFromWord(w uint64) (NodeDescriptor, error) {
	d := NodeDescriptor{
		LabelCount: uint16(w),          //nolint:gosec // G115: bits 0–15 by definition (§8.2)
		BodyBytes:  uint16(w >> 16),    //nolint:gosec // G115: bits 16–31
		Flags:      BodyFlags(w >> 32), //nolint:gosec // G115: bits 32–47
	}
	if w>>48 != 0 || d.Flags&^bodyFlagsKnown != 0 {
		return NodeDescriptor{}, corrupt("node descriptor reserved bits set")
	}
	return d, nil
}

// NodeSlot is a decoded node slot (§8.2): the record header, the descriptor
// and, for a body in a dynamic run, the run reference.
//
// NodeSlot is a plain value and safe for concurrent use.
type NodeSlot struct {
	Header Header
	Desc   NodeDescriptor
	// DynRef is the run holding the body when the header has [FlagHasDyn].
	DynRef PagePtr
}

// DecodeNodeSlot decodes and validates the 16 words of a node slot copied from
// its page (§1.3). A free slot (no [FlagInUse]) must be zero except its epoch.
// An in-use slot has a body of [NodeBodyHeaderBytes] to [MaxNodeBodyBytes]
// bytes, inline (at most [NodeInlineBodyBytes], zero beyond it) or in the run
// named by a well-formed dynRef (zero beyond it). A failed check returns an
// error wrapping [ErrCorrupt].
func DecodeNodeSlot(w *[NodeSlotWords]uint64) (NodeSlot, error) {
	var s NodeSlot
	if err := decodeNodeSlotTo(w, &s); err != nil {
		return NodeSlot{}, err
	}
	return s, nil
}

// decodeNodeSlotTo is [DecodeNodeSlot] writing the decoded slot into *s,
// which holds a partial value when it fails. The probes call it with a
// caller-owned NodeSlot: a 48-byte result returned by value through the stack
// is written in pieces and read back 16 bytes at a time, which stalls on store
// forwarding at every probe (task 3604).
func decodeNodeSlotTo(w *[NodeSlotWords]uint64, s *NodeSlot) error {
	h := HeaderFromWords([RecordHeaderWords]uint64(w[:RecordHeaderWords]))
	if err := h.Validate(); err != nil {
		return err
	}
	s.Header, s.Desc, s.DynRef = h, NodeDescriptor{}, 0
	if !h.InUse() {
		for _, v := range w[nodeDescWord:] {
			if v != 0 {
				return corrupt("free node slot is not zero")
			}
		}
		return nil
	}
	d, err := descriptorFromWord(w[nodeDescWord])
	if err != nil {
		return err
	}
	n := int(d.BodyBytes)
	if n < NodeBodyHeaderBytes || n > MaxNodeBodyBytes {
		return corrupt("node body length out of range")
	}
	s.Desc = d
	if h.Flags&FlagHasDyn != 0 {
		s.DynRef = PagePtr(w[nodeBodyWord])
		if _, _, ok := runLocation(s.DynRef); !ok {
			return corrupt("node dynRef malformed")
		}
		// The 11 words after the dynRef OR-ed with no branch per word: every
		// existence probe decodes a slot (task 3610; layout pinned below).
		if w[5]|w[6]|w[7]|w[8]|w[9]|w[10]|w[11]|w[12]|w[13]|w[14]|w[15] != 0 {
			return corrupt("node slot padding not zero")
		}
		return nil
	}
	if n > NodeInlineBodyBytes {
		return corrupt("inline node body exceeds the slot")
	}
	full := n / 8
	if rem := n % 8; rem != 0 {
		if w[nodeBodyWord+full]>>(8*rem) != 0 {
			return corrupt("inline node body padding not zero")
		}
		full++
	}
	for _, v := range w[nodeBodyWord+full:] {
		if v != 0 {
			return corrupt("node slot padding not zero")
		}
	}
	return nil
}

// The padding check of a dynamic-run slot in decodeNodeSlotTo spells out the
// words after the dynRef: it is word 4 of 16, or this fails to compile.
var _ = [1]struct{}{}[(nodeBodyWord-4)|(NodeSlotWords-16)]

// encodeNodeSlot builds the slot words of an in-use node: header, descriptor,
// and either the inline body (len(body) <= NodeInlineBodyBytes, HasDyn clear)
// or the dynRef (HasDyn set).
func encodeNodeSlot(w *[NodeSlotWords]uint64, h Header, d NodeDescriptor, body []byte, dynRef PagePtr) {
	*w = [NodeSlotWords]uint64{}
	hw := h.Words()
	copy(w[:RecordHeaderWords], hw[:])
	w[nodeDescWord] = d.word()
	if h.Flags&FlagHasDyn != 0 {
		w[nodeBodyWord] = uint64(dynRef)
		return
	}
	bytesToWords(w[nodeBodyWord:], body)
}

// bytesToWords stores b little-endian into dst, zero-padding the last word.
// dst must hold ceil(len(b)/8) words.
func bytesToWords(dst []uint64, b []byte) {
	full := len(b) / 8
	for i := range full {
		dst[i] = binary.LittleEndian.Uint64(b[8*i:])
	}
	if rem := len(b) % 8; rem != 0 {
		var t [8]byte
		copy(t[:], b[8*full:])
		dst[full] = binary.LittleEndian.Uint64(t[:])
	}
}

// wordsToBytes appends the n first bytes of the little-endian words w to dst.
func wordsToBytes(dst []byte, w []uint64, n int) []byte {
	full := n / 8
	for _, v := range w[:full] {
		dst = binary.LittleEndian.AppendUint64(dst, v)
	}
	if rem := n % 8; rem != 0 {
		var t [8]byte
		binary.LittleEndian.PutUint64(t[:], w[full])
		dst = append(dst, t[:rem]...)
	}
	return dst
}

// pad8 rounds n up to a multiple of 8.
func pad8(n int) int { return (n + 7) &^ 7 }

// appendPad appends zero bytes until len(dst) is a multiple of 8.
func appendPad(dst []byte) []byte {
	for len(dst)%8 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

// NodeBodySpec describes the body of a node record to encode with
// [AppendNodeBody] (§8.3). Its slices are borrowed for the call.
//
// A NodeBodySpec is a plain value; it is not safe for concurrent mutation.
type NodeBodySpec struct {
	// Labels are the label token ids, strictly ascending, held inline
	// (at most [MaxInlineLabels]). Empty when LabelChain is set.
	Labels []uint32
	// LabelChain references a chained label list (LABELS_CHAIN): the chain
	// holds LabelCount little-endian u32 ids, strictly ascending
	// ([AppendLabelList]). Its Ptr is 0 when the labels are inline.
	LabelChain ChainRef
	// LabelCount is the number of chained labels (more than
	// [MaxInlineLabels]); ignored for inline labels.
	LabelCount int
	// DenseTypes are the relationship types held dense, strictly ascending,
	// at most [MaxDenseTypes]; ignored when DenseAll.
	DenseTypes []uint32
	// DenseAll sets DENSE_ALL: every type is looked up in the dense tree.
	DenseAll bool
	// Props is the property block ([EncodeProps]), at most
	// [PropBlockMaxBytes]. Empty when PropsChain is set.
	Props []byte
	// PropsChain references a property block stored whole in a chain
	// (PROPS_CHAIN). Its Ptr is 0 when the block is inline.
	PropsChain ChainRef
	// Adjacency is the inline adjacency section.
	Adjacency AdjBlock
}

// AppendLabelList appends labels as the payload of a label chain: each id as a
// little-endian u32. The caller writes it with [ChainStore.WriteChain] when
// [NeedsLabelChain] reports true.
func AppendLabelList(dst []byte, labels []uint32) []byte {
	for _, l := range labels {
		dst = binary.LittleEndian.AppendUint32(dst, l)
	}
	return dst
}

// NeedsLabelChain reports whether n labels exceed the inline label list
// (LABELS_CHAIN, §8.3).
func NeedsLabelChain(n int) bool { return n > MaxInlineLabels }

// AppendNodeBody appends the body of spec (§8.3) to dst and returns it with
// the node descriptor that describes it. dst must not alias any slice of spec.
//
// It fails, returning dst unchanged in length, with [ErrInvalidNode] for
// labels or dense types that are not strictly ascending or exceed their inline
// caps, a chained list or block below its chaining threshold, a property block
// above [PropBlockMaxBytes], or an adjacency block whose groups name a dense
// type; and with [ErrBodyTooLarge] when the body exceeds
// [MaxNodeBodyBytes] (the page-fit guard of §8.6 then moves the largest inline
// group to the dense tree, [AdjBlock.LargestGroup]).
func AppendNodeBody(dst []byte, s *NodeBodySpec) ([]byte, NodeDescriptor, error) {
	base := len(dst)
	var d NodeDescriptor
	labelChained := !s.LabelChain.Ptr.IsNull()
	propsChained := !s.PropsChain.Ptr.IsNull()
	switch {
	case labelChained && (len(s.Labels) != 0 || !NeedsLabelChain(s.LabelCount) || s.LabelCount > 0xFFFF ||
		s.LabelChain.Total != uint64(s.LabelCount)*4): //nolint:gosec // G115: LabelCount in (256, 0xFFFF] by the checks before it
		return dst, d, fmt.Errorf("%w: chained label list does not match its count", ErrInvalidNode)
	case !labelChained && len(s.Labels) > MaxInlineLabels:
		return dst, d, fmt.Errorf("%w: %d inline labels", ErrInvalidNode, len(s.Labels))
	case !labelChained && !ascending(s.Labels):
		return dst, d, fmt.Errorf("%w: labels not strictly ascending", ErrInvalidNode)
	case !s.DenseAll && (len(s.DenseTypes) > MaxDenseTypes || !ascending(s.DenseTypes)):
		return dst, d, fmt.Errorf("%w: dense types not strictly ascending or above %d", ErrInvalidNode, MaxDenseTypes)
	case s.DenseAll && s.Adjacency.groups > 0:
		return dst, d, fmt.Errorf("%w: %d inline groups in a node whose types are all dense", ErrInvalidNode, s.Adjacency.groups)
	case propsChained && (len(s.Props) != 0 || s.PropsChain.Total <= PropBlockMaxBytes):
		return dst, d, fmt.Errorf("%w: chained property block below the chaining threshold", ErrInvalidNode)
	case !propsChained && len(s.Props) > PropBlockMaxBytes:
		return dst, d, fmt.Errorf("%w: property block of %d bytes must be chained", ErrInvalidNode, len(s.Props))
	case s.Adjacency.groups > 0xFFFF:
		return dst, d, fmt.Errorf("%w: %d adjacency groups", ErrInvalidNode, s.Adjacency.groups)
	}
	if labelChained {
		if err := s.LabelChain.check(); err != nil {
			return dst, d, fmt.Errorf("%w: label chain reference", ErrInvalidNode)
		}
	}
	if propsChained {
		if err := s.PropsChain.check(); err != nil {
			return dst, d, fmt.Errorf("%w: property chain reference", ErrInvalidNode)
		}
	}
	if !s.DenseAll && len(s.DenseTypes) > 0 {
		off := 0
		for range s.Adjacency.groups {
			g, next := s.Adjacency.groupAt(off)
			if containsSorted(s.DenseTypes, g.Type()) {
				return dst, d, fmt.Errorf("%w: type %d is both dense and inline", ErrInvalidNode, g.Type())
			}
			off = next
		}
	}

	propBytes := len(s.Props)
	if propsChained {
		propBytes = ChainRefBytes
	}
	denseCount := len(s.DenseTypes)
	if s.DenseAll {
		denseCount = 0
	}
	dst = binary.LittleEndian.AppendUint32(dst, uint32(propBytes))
	dst = binary.LittleEndian.AppendUint16(dst, uint16(s.Adjacency.groups)) //nolint:gosec // G115: checked above
	dst = binary.LittleEndian.AppendUint16(dst, uint16(denseCount))
	if labelChained {
		dst = AppendChainRef(dst, s.LabelChain)
		d.LabelCount = uint16(s.LabelCount) //nolint:gosec // G115: checked above
		d.Flags |= BodyLabelsChain
	} else {
		dst = appendPad(AppendLabelList(dst, s.Labels))
		d.LabelCount = uint16(len(s.Labels)) //nolint:gosec // G115: <= MaxInlineLabels
	}
	if s.DenseAll {
		d.Flags |= BodyDenseAll
	} else {
		dst = appendPad(AppendLabelList(dst, s.DenseTypes))
	}
	if propsChained {
		dst = AppendChainRef(dst, s.PropsChain)
		d.Flags |= BodyPropsChain
	} else {
		dst = appendPad(append(dst, s.Props...))
	}
	dst = append(dst, s.Adjacency.b...)
	n := len(dst) - base
	if n > MaxNodeBodyBytes {
		return dst[:base], NodeDescriptor{}, ErrBodyTooLarge
	}
	d.BodyBytes = uint16(n) //nolint:gosec // G115: <= MaxNodeBodyBytes
	return dst, d, nil
}

// ascending reports whether ids are strictly ascending.
func ascending(ids []uint32) bool {
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			return false
		}
	}
	return true
}

// containsSorted reports whether the strictly ascending ids hold v.
func containsSorted(ids []uint32, v uint32) bool {
	lo, hi := 0, len(ids)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if ids[m] < v {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo < len(ids) && ids[lo] == v
}

// NodeBody is a validated, allocation-free view of a node body (§8.3). It
// aliases the body bytes it was parsed from.
//
// A NodeBody is a read-only view; it is safe for concurrent reads while the
// bytes it aliases are not modified.
type NodeBody struct {
	labels     []byte
	denseTypes []byte
	props      []byte
	adj        AdjBlock
	labelChain ChainRef
	propsChain ChainRef
	labelCount int
	flags      BodyFlags
}

// ParseNodeBody validates body against its descriptor d and returns its view
// (§8.3). entryBytes is the store's inline entry width ([EntryBytesFor]);
// owner is the node id (LOOP entries must name it). Every section is
// bounds-checked before use: labels and dense types strictly ascending with
// zero padding, a chained list or block at or above its threshold, a property
// block within [PropBlockMaxBytes], and the adjacency section exactly
// consuming the rest ([ParseAdjBlock]). Property entries are validated when
// read ([PropIter]). It does not allocate; a failed check returns an error
// wrapping [ErrCorrupt].
func ParseNodeBody(d NodeDescriptor, body []byte, entryBytes int, owner uint64) (NodeBody, error) {
	if len(body) != int(d.BodyBytes) || len(body) < NodeBodyHeaderBytes {
		return NodeBody{}, corrupt("node body length does not match its descriptor")
	}
	propBytes := int(binary.LittleEndian.Uint32(body))
	groups := int(binary.LittleEndian.Uint16(body[4:]))
	denseCount := int(binary.LittleEndian.Uint16(body[6:]))
	labels, off, err := labelSection(d, body)
	if err != nil {
		return NodeBody{}, err
	}
	v := NodeBody{flags: d.Flags, labelCount: labels.count, labels: labels.ids, labelChain: labels.chain}

	if d.Flags&BodyDenseAll != 0 {
		if denseCount != 0 {
			return NodeBody{}, corrupt("DENSE_ALL node lists dense types")
		}
	} else {
		if denseCount > MaxDenseTypes {
			return NodeBody{}, corrupt("dense type count above the cap")
		}
		sec, next, err := idSection(body, off, denseCount)
		if err != nil {
			return NodeBody{}, err
		}
		v.denseTypes, off = sec, next
	}

	if d.Flags&BodyPropsChain != 0 {
		if propBytes != ChainRefBytes {
			return NodeBody{}, corrupt("chained property block length is not a chain reference")
		}
		ref, err := DecodeChainRef(body[off:])
		if err != nil {
			return NodeBody{}, err
		}
		if ref.Total <= PropBlockMaxBytes {
			return NodeBody{}, corrupt("chained property block below the chaining threshold")
		}
		v.propsChain = ref
		off += ChainRefBytes
	} else {
		if propBytes > PropBlockMaxBytes || propBytes > len(body)-off {
			return NodeBody{}, corrupt("property block beyond the body")
		}
		v.props = body[off : off+propBytes : off+propBytes]
		end := off + pad8(propBytes)
		if end > len(body) {
			return NodeBody{}, corrupt("property block padding beyond the body")
		}
		if !allZero(body[off+propBytes : end]) {
			return NodeBody{}, corrupt("property block padding not zero")
		}
		off = end
	}

	adj, err := ParseAdjBlock(body[off:], groups, entryBytes, owner)
	if err != nil {
		return NodeBody{}, err
	}
	if d.Flags&BodyDenseAll == 0 && len(v.denseTypes) > 0 && adj.typeIn(v.denseTypes) {
		return NodeBody{}, corrupt("relationship type both dense and inline")
	}
	v.adj = adj
	return v, nil
}

// labelSection validates the label section of body, a node body of
// descriptor d or a prefix of one (§8.3: it follows the body header), and
// returns its view and the offset after it. The checks are the ones
// [ParseNodeBody] applies to the section: a chained list's reference matches
// the label count and the count needs a chain; an inline list is within
// [MaxInlineLabels], strictly ascending and zero-padded.
func labelSection(d NodeDescriptor, body []byte) (NodeLabels, int, error) {
	l := NodeLabels{count: int(d.LabelCount), chained: d.Flags&BodyLabelsChain != 0}
	off := NodeBodyHeaderBytes
	if l.chained {
		if len(body)-off < ChainRefBytes {
			return NodeLabels{}, 0, corrupt("label chain reference beyond the body")
		}
		ref, err := DecodeChainRef(body[off:])
		if err != nil {
			return NodeLabels{}, 0, err
		}
		if !NeedsLabelChain(l.count) || ref.Total != uint64(l.count)*4 { //nolint:gosec // G115: labelCount is a u16
			return NodeLabels{}, 0, corrupt("label chain does not match the label count")
		}
		l.chain = ref
		return l, off + ChainRefBytes, nil
	}
	if l.count > MaxInlineLabels {
		return NodeLabels{}, 0, corrupt("inline label count above the cap")
	}
	sec, next, err := idSection(body, off, l.count)
	if err != nil {
		return NodeLabels{}, 0, err
	}
	l.ids = sec
	return l, next, nil
}

// labelPrefixBytes returns the length of the body prefix that holds the label
// section of a body of descriptor d: the body header and the inline label ids
// with their padding, or the chain reference. It fails with an error wrapping
// [ErrCorrupt] when that prefix does not fit the body length d declares.
func labelPrefixBytes(d NodeDescriptor) (int, error) {
	n := NodeBodyHeaderBytes + ChainRefBytes
	if d.Flags&BodyLabelsChain == 0 {
		if int(d.LabelCount) > MaxInlineLabels {
			return 0, corrupt("inline label count above the cap")
		}
		n = NodeBodyHeaderBytes + pad8(4*int(d.LabelCount))
	}
	if n > int(d.BodyBytes) {
		return 0, corrupt("label section beyond the body")
	}
	return n, nil
}

// NodeLabels is the label list of a node version (§8.3): the inline label ids,
// or the reference of the overflow chain that holds them (LABELS_CHAIN).
// [Visibility.NodeLabels] reads it without the rest of the body;
// [NodeBody.Labels] returns it from a parsed body.
//
// A NodeLabels is a read-only view; it is safe for concurrent reads while the
// bytes it aliases are not modified.
type NodeLabels struct {
	ids     []byte
	chain   ChainRef
	count   int
	chained bool
}

// Count returns the number of labels, inline or chained.
func (l *NodeLabels) Count() int { return l.count }

// Chain returns the label chain reference when the labels are chained.
func (l *NodeLabels) Chain() (ChainRef, bool) { return l.chain, l.chained }

// Has reports whether label is among the inline labels (binary search). For
// chained labels it reports false and chained true: the caller reads the chain.
func (l *NodeLabels) Has(label uint32) (has, chained bool) {
	if l.chained {
		return false, true
	}
	return searchIDs(l.ids, label), false
}

// Labels returns the label list of b.
func (b *NodeBody) Labels() NodeLabels {
	return NodeLabels{ids: b.labels, chain: b.labelChain, count: b.labelCount, chained: b.flags&BodyLabelsChain != 0}
}

// idSection validates n strictly ascending u32 ids at off of body, padded to
// 8 bytes with zeros, and returns them and the offset after the padding.
func idSection(body []byte, off, n int) ([]byte, int, error) {
	size := 4 * n
	end := off + pad8(size)
	if pad8(size) > len(body)-off {
		return nil, 0, corrupt("id list beyond the body")
	}
	sec := body[off : off+size : off+size]
	for i := 1; i < n; i++ {
		if binary.LittleEndian.Uint32(sec[4*i:]) <= binary.LittleEndian.Uint32(sec[4*(i-1):]) {
			return nil, 0, corrupt("id list not strictly ascending")
		}
	}
	if !allZero(body[off+size : end]) {
		return nil, 0, corrupt("id list padding not zero")
	}
	return sec, end, nil
}

// allZero reports whether every byte of b is zero.
func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// LabelCount returns the number of labels, inline or chained.
func (b *NodeBody) LabelCount() int { return b.labelCount }

// LabelChain returns the label chain reference when the labels are chained.
func (b *NodeBody) LabelChain() (ChainRef, bool) { return b.labelChain, b.flags&BodyLabelsChain != 0 }

// Label returns the i-th inline label; i must be below LabelCount and the
// labels must be inline.
func (b *NodeBody) Label(i int) uint32 { return binary.LittleEndian.Uint32(b.labels[4*i:]) }

// HasLabel reports whether label l is among the inline labels (binary
// search). For chained labels it reports false and chained true: the caller
// reads the chain.
func (b *NodeBody) HasLabel(l uint32) (has, chained bool) {
	if b.flags&BodyLabelsChain != 0 {
		return false, true
	}
	return searchIDs(b.labels, l), false
}

// AppendLabels appends the inline labels to dst. It appends nothing for
// chained labels.
func (b *NodeBody) AppendLabels(dst []uint32) []uint32 {
	for i := 0; i+4 <= len(b.labels); i += 4 {
		dst = append(dst, binary.LittleEndian.Uint32(b.labels[i:]))
	}
	return dst
}

// DenseAll reports whether every type must be looked up in the dense tree.
func (b *NodeBody) DenseAll() bool { return b.flags&BodyDenseAll != 0 }

// DenseTypeCount returns the length of the dense-type list.
func (b *NodeBody) DenseTypeCount() int { return len(b.denseTypes) / 4 }

// DenseType returns the i-th dense type.
func (b *NodeBody) DenseType(i int) uint32 { return binary.LittleEndian.Uint32(b.denseTypes[4*i:]) }

// IsDenseType reports whether relationship type t is held dense: listed, or
// every type under DENSE_ALL.
func (b *NodeBody) IsDenseType(t uint32) bool {
	return b.flags&BodyDenseAll != 0 || searchIDs(b.denseTypes, t)
}

// PropBlock returns the inline property block; empty when chained.
func (b *NodeBody) PropBlock() []byte { return b.props }

// PropsChain returns the property chain reference when the block is chained.
func (b *NodeBody) PropsChain() (ChainRef, bool) { return b.propsChain, b.flags&BodyPropsChain != 0 }

// Adjacency returns the inline adjacency section.
func (b *NodeBody) Adjacency() AdjBlock { return b.adj }

// Spec returns the spec that re-encodes b, aliasing b's bytes for the inline
// labels and the property block; Labels and DenseTypes are decoded into
// labels and dense, which are returned extended. A caller changes one section
// and encodes the result with [AppendNodeBody] into a buffer that aliases
// neither b nor the scratch slices.
func (b *NodeBody) Spec(labels, dense []uint32) NodeBodySpec {
	s := NodeBodySpec{
		Labels:     b.AppendLabels(labels[:0]),
		LabelChain: b.labelChain,
		DenseAll:   b.DenseAll(),
		Props:      b.props,
		PropsChain: b.propsChain,
		Adjacency:  b.adj,
	}
	if b.flags&BodyLabelsChain != 0 {
		s.Labels = nil
		s.LabelCount = b.labelCount
	}
	for i := range b.DenseTypeCount() {
		dense = append(dense, b.DenseType(i))
	}
	s.DenseTypes = dense
	return s
}

// searchIDs binary-searches the u32 list sec for v.
func searchIDs(sec []byte, v uint32) bool {
	lo, hi := 0, len(sec)/4
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if binary.LittleEndian.Uint32(sec[4*m:]) < v {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo < len(sec)/4 && binary.LittleEndian.Uint32(sec[4*lo:]) == v
}

// Node before-image (§13.3 "descriptor + body + dynRef"), the image an UPDATE
// undo record keeps for a node version:
//
//	inline body           descriptor (8) ‖ body, padded to 8
//	body in a run, kept   descriptor (8) ‖ dynRef (8)          — the run is left untouched
//	body in a run, reused descriptor (8) ‖ dynRef (8) ‖ body, padded to 8
//
// "kept": the write moved the body elsewhere (a new run, or inline), so the old
// run still holds it until purge. "reused": the write rewrote the run in place,
// so the image carries the old body. The forms are told apart by the header's
// FlagHasDyn and the image length.
const (
	// nodeImageRunBytes is the image of a version whose run is kept.
	nodeImageRunBytes = nodeDescBytes + 8
)

// AppendNodeImage appends the before-image of the in-use version (h, s, body)
// to dst. withRunBody selects the "reused" form for a body in a run; it is
// ignored for an inline body.
func AppendNodeImage(dst []byte, s NodeSlot, body []byte, withRunBody bool) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, s.Desc.word())
	if s.Header.Flags&FlagHasDyn == 0 {
		return appendPad(append(dst, body...))
	}
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.DynRef))
	if withRunBody {
		dst = appendPad(append(dst, body...))
	}
	return dst
}

// NodeImageBytes returns the size of the before-image [AppendNodeImage]
// builds for a version with descriptor d and header flags f.
func NodeImageBytes(d NodeDescriptor, f Flags, withRunBody bool) int {
	switch {
	case f&FlagHasDyn == 0:
		return nodeDescBytes + pad8(int(d.BodyBytes))
	case withRunBody:
		return nodeImageRunBytes + pad8(int(d.BodyBytes))
	}
	return nodeImageRunBytes
}

// NodeImage is a decoded node before-image.
//
// NodeImage is a read-only view; it is safe for concurrent reads while the
// bytes it aliases are not modified.
type NodeImage struct {
	// Body is the version's body when the image carries it (inline, or a
	// reused run); empty for a kept run.
	Body []byte
	// Slot is the version's slot: prevHeader, descriptor and dynRef.
	Slot NodeSlot
	// HasBody reports whether Body holds the version's body; when false the
	// body is in the run Slot.DynRef names.
	HasBody bool
}

// DecodeNodeImage decodes the before-image img of the version whose header is
// prev (an UPDATE record's prevHeader). It validates the image form and the
// slot as [DecodeNodeSlot] would; img aliases the caller's undo read buffer.
// An empty image is valid only for a version that was not in use. A failed
// check returns an error wrapping [ErrCorrupt].
func DecodeNodeImage(prev Header, img []byte) (NodeImage, error) {
	if !prev.InUse() {
		if len(img) != 0 {
			return NodeImage{}, corrupt("node image of a free slot is not empty")
		}
		var w [NodeSlotWords]uint64
		hw := prev.Words()
		copy(w[:], hw[:])
		s, err := DecodeNodeSlot(&w)
		return NodeImage{Slot: s}, err
	}
	if len(img) < nodeDescBytes {
		return NodeImage{}, corrupt("node image shorter than its descriptor")
	}
	d, err := descriptorFromWord(binary.LittleEndian.Uint64(img))
	if err != nil {
		return NodeImage{}, err
	}
	n := int(d.BodyBytes)
	var w [NodeSlotWords]uint64
	hw := prev.Words()
	copy(w[:], hw[:])
	w[nodeDescWord] = d.word()
	out := NodeImage{}
	if prev.Flags&FlagHasDyn == 0 {
		if len(img) != nodeDescBytes+pad8(n) || n > NodeInlineBodyBytes {
			return NodeImage{}, corrupt("inline node image length does not match its descriptor")
		}
		out.Body, out.HasBody = img[nodeDescBytes:nodeDescBytes+n:nodeDescBytes+n], true //nolint:gosec // G602: len(img) is checked above, and n >= 0
		bytesToWords(w[nodeBodyWord:], out.Body)
	} else {
		if len(img) < nodeImageRunBytes {
			return NodeImage{}, corrupt("node image without its dynRef")
		}
		w[nodeBodyWord] = binary.LittleEndian.Uint64(img[nodeDescBytes:])
		switch len(img) {
		case nodeImageRunBytes:
		case nodeImageRunBytes + pad8(n):
			out.Body, out.HasBody = img[nodeImageRunBytes:nodeImageRunBytes+n:nodeImageRunBytes+n], true //nolint:gosec // G602: the case is the length of img
		default:
			return NodeImage{}, corrupt("run node image length does not match its descriptor")
		}
	}
	if out.HasBody && !allZero(img[len(img)-(pad8(n)-n):]) {
		return NodeImage{}, corrupt("node image padding not zero")
	}
	s, err := DecodeNodeSlot(&w)
	if err != nil {
		return NodeImage{}, err
	}
	out.Slot = s
	return out, nil
}
