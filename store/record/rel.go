package record

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Relationship store layout (docs/storage-format-v1.md §5.3, §9.1, §9.2).
//
//	word 0–2  record header (§7.1)
//	word 3    src   source node id
//	word 4    dst   destination node id (= src for a loop)
//	word 5    bits 0–31 type, 32–47 propBytes, 48–55 relFlags, 56–63 weightBytes
//	word 6–7  tail (16 B)
//
// Tail of a record held wholly in its slot (HAS_DYN = 0): the fixed weight at
// [0, pad8(weightBytes)), then the property block; for a codec weight the
// property area starts with the weight as uvarint length + bytes. Every byte
// after the property block is zero.
//
// Tail of a record with a body in a dynamic run (HAS_DYN = 1): word 6 = dynRef;
// word 7 = the fixed weight when its width is at most 8, else zero. A wider
// fixed weight or a codec weight is at the start of the body (W_IN_BODY) as
// uvarint length + bytes; the property block follows it. propBytes is 0.
//
// PROPS_CHAIN (relFlags bit 1; storage format amendment, sprint 382 DECISION
// 542, task 3423): a property block longer than PropBlockMaxBytes is stored
// whole in an overflow chain exactly as a node's (§8.4), and the property area
// — inline (propBytes = 16) or after the weight in the run — holds its
// chainRef u64 + totalBytes u64 instead of the block.
const (
	// RelSlotBytes is the size of a relationship slot (§9.1).
	RelSlotBytes = pagefile.RelSlotBytes
	// RelSlotWords is the size of a relationship slot in 8-byte words.
	RelSlotWords = RelSlotBytes / 8
	// RelSlotsPerPage is the number of relationship slots of a record page
	// (§2.2).
	RelSlotsPerPage = (pagefile.PageSize - pagefile.PageHeaderBytes) / RelSlotBytes
	// RelFirstPage is the first record page of rels.bin (§5.3).
	RelFirstPage = 2
	// RelTailBytes is the size of the slot tail (§9.1).
	RelTailBytes = 16
	// MaxRelBodyBytes is the largest relationship body held in a dynamic
	// run: one run never exceeds the largest record image (§2.2, §10.1).
	MaxRelBodyBytes = MaxRunPayloadBytes
	// MaxRelWeightBytes is the largest codec weight: its uvarint length
	// prefix (2 bytes at this size), its bytes and the largest unchained
	// property block (PropBlockMaxBytes) fill one run, so every relationship
	// whose weight is within it has a body that fits (a longer block is
	// chained, PROPS_CHAIN).
	MaxRelWeightBytes = MaxRelBodyBytes - 2 - PropBlockMaxBytes
	// MaxRelID is the largest relationship id whose record page lies in the
	// 48-bit page range (§1.6, §5.3); it equals pagefile.IDRel.MaxID().
	MaxRelID = (maxPageNo-RelFirstPage+1)*RelSlotsPerPage - 1

	relSrcWord  = RecordHeaderWords     // word 3
	relDstWord  = RecordHeaderWords + 1 // word 4
	relInfoWord = RecordHeaderWords + 2 // word 5
	relTailWord = RecordHeaderWords + 3 // word 6

	// relImageBytes is the before-image of an in-use relationship version
	// (§13.3 "bytes 24–63"): src, dst, info word and tail.
	relImageBytes = RelSlotBytes - RecordHeaderBytes
	// relSlotWeightBytes is the widest fixed weight kept in slot word 7 of a
	// record whose body is in a run.
	relSlotWeightBytes = 8
)

// The derived constants of §2.2 at 16 KiB pages; the largest codec weight
// stays below 2^14, so its uvarint length is 2 bytes.
var (
	_ = [1]struct{}{}[RelSlotsPerPage-255]
	_ = [1]struct{}{}[relImageBytes-40]
	_ = [1]struct{}{}[MaxRelWeightBytes>>14]
)

// relUvarint decodes the uvarint length prefix at the head of b and returns
// the length l and the prefix size k; k <= 0 when the prefix is malformed or
// the l bytes after it do not fit b.
func relUvarint(b []byte) (l, k int) {
	x, n := binary.Uvarint(b)
	if n <= 0 || x > uint64(len(b)-n) { //nolint:gosec // G115: n > 0 and n <= len(b), so len(b)-n >= 0
		return 0, 0
	}
	return int(x), n //nolint:gosec // G115: x <= len(b)-n, an int
}

// relUvarintLen returns the encoded length of v as a uvarint.
func relUvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// ErrInvalidRel reports a relationship record or change the format refuses:
// an id above [MaxRelID], endpoints above [MaxNodeID], a weight that does not
// match the store's weight encoding, a change of an existing record's
// endpoints or type, a write over a delete stamp, or an update a [RelPlan] may
// not make.
var ErrInvalidRel = errors.New("record: invalid relationship record")

// ErrRelBodyTooLarge reports a codec weight above [MaxRelWeightBytes]: the
// only part of a relationship body that cannot be chained. A property block
// of any size fits, chained (PROPS_CHAIN) above [PropBlockMaxBytes].
var ErrRelBodyTooLarge = errors.New("record: relationship body exceeds the record image cap")

// ErrWeightEncoding reports a weight codec that cannot be mapped to a weight
// encoding of §9.2, or a weight-copy request the encoding does not allow.
var ErrWeightEncoding = errors.New("record: invalid relationship weight encoding")

// RelLocation returns the record page of relationship id and its slot index
// (§5.3: page = 2 + id / 255, slot = id mod 255). ok is false for an id above
// [MaxRelID].
func RelLocation(id uint64) (page uint64, slot int, ok bool) {
	if id > MaxRelID {
		return 0, 0, false
	}
	return RelFirstPage + id/RelSlotsPerPage, int(id % RelSlotsPerPage), true
}

// RelSlotOffset returns the byte offset of slot within its record page.
func RelSlotOffset(slot int) int { return pagefile.PageHeaderBytes + slot*RelSlotBytes }

// relSlotWord returns the index of the first word of slot.
func relSlotWord(slot int) int { return RelSlotOffset(slot) / 8 }

// RelFlags is the relFlags byte of a relationship slot (§9.1).
//
// RelFlags is a plain value and safe for concurrent use.
type RelFlags uint8

// Relationship flags (§9.1). Bits 2–7 are reserved and zero.
const (
	// RelWeightInBody (W_IN_BODY): the weight is at the start of the body
	// in the run, as uvarint length + bytes.
	RelWeightInBody RelFlags = 1 << 0
	// RelPropsChain (PROPS_CHAIN): the property area holds the 16-byte
	// reference of a property block stored whole in an overflow chain
	// (§8.4; DECISION 542, task 3423).
	RelPropsChain RelFlags = 1 << 1

	relFlagsKnown = RelWeightInBody | RelPropsChain
)

// weightInBody reports whether a record of encoding we whose body is in a run
// keeps its weight in the body (§9.1): a codec weight, or a fixed weight wider
// than 8 bytes.
func weightInBody(we pagefile.WeightEncoding) bool {
	return we.Kind == pagefile.WeightCodec || (we.Kind == pagefile.WeightFixed && we.Width > relSlotWeightBytes)
}

// checkWeight validates the encoded weight w against encoding we: empty for
// none, exactly Width bytes for fixed, at most [MaxRelWeightBytes] for codec.
func checkWeight(we pagefile.WeightEncoding, w []byte) error {
	switch we.Kind {
	case pagefile.WeightNone:
		if len(w) != 0 {
			return fmt.Errorf("%w: a weight on a weightless store", ErrInvalidRel)
		}
	case pagefile.WeightFixed:
		if len(w) != int(we.Width) {
			return fmt.Errorf("%w: weight of %d bytes, store width %d", ErrInvalidRel, len(w), we.Width)
		}
	case pagefile.WeightCodec:
		if len(w) > MaxRelWeightBytes {
			return fmt.Errorf("%w: codec weight of %d bytes above %d", ErrRelBodyTooLarge, len(w), MaxRelWeightBytes)
		}
	default:
		return fmt.Errorf("%w: weight kind %d", ErrInvalidConfig, we.Kind)
	}
	return nil
}

// CopiedWeight returns the weight copy word of the encoded fixed weight w
// (width at most 8): its bytes zero-padded to 8 and read little-endian, the
// form adjacency entries carry under the D18 copy (§8.5, §12.10). It returns
// 0 for a weight wider than 8 bytes, which is never copied (§9.2).
func CopiedWeight(w []byte) uint64 {
	if len(w) > relSlotWeightBytes {
		return 0
	}
	var t [8]byte
	copy(t[:], w)
	return binary.LittleEndian.Uint64(t[:])
}

// WeightEncoder is the encoding side of a weight codec; txn.WeightCodec[W]
// satisfies it. [DetectWeightEncoding] calls Encode once, from the calling
// goroutine; implementations need not be safe for concurrent use for it.
type WeightEncoder[W any] interface {
	Encode(buf []byte, w W) ([]byte, error)
}

// FixedWidther is the optional capability of a weight codec whose type W is
// pointer-free and fixed-size: FixedWidth returns the exact byte length of
// every encoding. A txn.WeightCodec[W] that implements it may be stored with
// the fixed encoding of §9.2. FixedWidth must be a pure function of the
// codec, safe to call from any goroutine.
type FixedWidther interface {
	FixedWidth() int
}

// WeightCopy selects the D18 weight copy into adjacency entries (§9.2) when a
// store is created.
//
// WeightCopy is a plain value and safe for concurrent use.
type WeightCopy uint8

// Weight-copy modes.
const (
	// WeightCopyDefault copies the weight when the encoding is fixed and at
	// most 8 bytes wide (for example float64), and does not otherwise
	// (sprint 382 DECISION 543: on by default for fixed-width weights of at
	// most 8 bytes).
	WeightCopyDefault WeightCopy = iota
	// WeightCopyOn requires the copy; an encoding that does not allow it is
	// refused.
	WeightCopyOn
	// WeightCopyOff never copies.
	WeightCopyOff
)

// DetectWeightEncoding returns the weight encoding a store created for codec
// records in its file headers (§5.1 bytes 72–74, §9.2):
//
//   - a nil codec: none;
//   - a codec implementing [FixedWidther] whose width is 1–16 and equals the
//     length of its first encoding (of W's zero value): fixed(width);
//   - any other codec: codec (length-prefixed bytes).
//
// mode selects the D18 weight copy into adjacency entries, which is allowed
// only for a fixed encoding of at most 8 bytes: [WeightCopyDefault] turns it
// on exactly then. It fails with an error wrapping [ErrWeightEncoding] for
// [WeightCopyOn] on an encoding that does not allow the copy, an unknown mode,
// or a codec whose declared width disagrees with its encoding, and returns the
// codec's encoding error unchanged. Reopening a store with another encoding
// is refused by pagefile.OpenDataFiles (OpenOptions.Weight).
func DetectWeightEncoding[W any](codec WeightEncoder[W], mode WeightCopy) (pagefile.WeightEncoding, error) {
	if mode > WeightCopyOff {
		return pagefile.WeightEncoding{}, fmt.Errorf("%w: weight-copy mode %d", ErrWeightEncoding, mode)
	}
	if codec == nil {
		if mode == WeightCopyOn {
			return pagefile.WeightEncoding{}, fmt.Errorf("%w: weight copy without a weight codec", ErrWeightEncoding)
		}
		return pagefile.WeightEncoding{Kind: pagefile.WeightNone}, nil
	}
	var zero W
	var scratch [pagefile.MaxWeightWidth]byte
	enc, err := codec.Encode(scratch[:0], zero)
	if err != nil {
		return pagefile.WeightEncoding{}, err
	}
	we := pagefile.WeightEncoding{Kind: pagefile.WeightCodec}
	if fw, ok := codec.(FixedWidther); ok {
		width := fw.FixedWidth()
		switch {
		case width != len(enc):
			return pagefile.WeightEncoding{}, fmt.Errorf("%w: codec declares width %d but encodes %d bytes", ErrWeightEncoding, width, len(enc))
		case width >= 1 && width <= pagefile.MaxWeightWidth:
			we = pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: uint8(width)}
		}
	}
	switch mode {
	case WeightCopyOn:
		we.Copy = true
	case WeightCopyDefault:
		we.Copy = we.Kind == pagefile.WeightFixed && we.Width <= pagefile.MaxCopiedWeightWidth
	}
	if !we.Valid() {
		return pagefile.WeightEncoding{}, fmt.Errorf("%w: weight copy needs a fixed weight of at most %d bytes", ErrWeightEncoding, pagefile.MaxCopiedWeightWidth)
	}
	return we, nil
}

// RelSlot is a decoded relationship slot (§9.1).
//
// RelSlot is a plain value and safe for concurrent use.
type RelSlot struct {
	// Header is the record header.
	Header Header
	// Src is the source node id.
	Src uint64
	// Dst is the destination node id; equal to Src for a loop.
	Dst uint64
	// DynRef is the run holding the body when the header has [FlagHasDyn].
	DynRef PagePtr
	// Type is the relationship type token id.
	Type uint32
	// PropBytes is the inline property-block length; 0 when HAS_DYN.
	PropBytes uint16
	// Flags are the relationship flags.
	Flags RelFlags
	// WeightBytes is the stored fixed weight width; 0 for none and codec.
	WeightBytes uint8
	// Tail is the slot tail (bytes 48–63) as stored.
	Tail [RelTailBytes]byte
	// wOff, wLen and pOff locate the weight and the property block inside
	// Tail: the inline record, or the slot-held fixed weight of a record
	// whose body is in a run.
	wOff, wLen, pOff uint8
}

// Loop reports whether the relationship is a self-loop.
func (s *RelSlot) Loop() bool { return s.Src == s.Dst }

// relInfo encodes word 5.
func relInfo(t uint32, propBytes uint16, f RelFlags, weightBytes uint8) uint64 {
	return uint64(t) | uint64(propBytes)<<32 | uint64(f)<<48 | uint64(weightBytes)<<56
}

// DecodeRelSlot decodes and validates the 8 words of a relationship slot
// copied from its page (§1.3), for a store of weight encoding we. A free slot
// (no [FlagInUse]) must be zero except its epoch. An in-use slot carries
// endpoints within [MaxNodeID], weightBytes equal to the fixed width (0
// otherwise), no reserved relFlags bit, and either an inline tail whose weight
// and property block fit and whose remaining bytes are zero, or a well-formed
// dynRef with W_IN_BODY set exactly when the encoding keeps the weight in the
// body. A failed check returns an error wrapping [ErrCorrupt].
func DecodeRelSlot(w *[RelSlotWords]uint64, we pagefile.WeightEncoding) (RelSlot, error) {
	h := HeaderFromWords([RecordHeaderWords]uint64(w[:RecordHeaderWords]))
	if err := h.Validate(); err != nil {
		return RelSlot{}, err
	}
	if !h.InUse() {
		for _, v := range w[relSrcWord:] {
			if v != 0 {
				return RelSlot{}, corrupt("free relationship slot is not zero")
			}
		}
		return RelSlot{Header: h}, nil
	}
	if h.Flags&FlagHasDense != 0 {
		return RelSlot{}, corrupt("relationship header has the dense flag")
	}
	info := w[relInfoWord]
	s := RelSlot{
		Header:      h,
		Src:         w[relSrcWord],
		Dst:         w[relDstWord],
		Type:        uint32(info),         //nolint:gosec // G115: bits 0–31 by definition (§9.1)
		PropBytes:   uint16(info >> 32),   //nolint:gosec // G115: bits 32–47
		Flags:       RelFlags(info >> 48), //nolint:gosec // G115: bits 48–55
		WeightBytes: uint8(info >> 56),
	}
	binary.LittleEndian.PutUint64(s.Tail[:8], w[relTailWord])
	binary.LittleEndian.PutUint64(s.Tail[8:], w[relTailWord+1])
	if err := s.check(we); err != nil {
		return RelSlot{}, err
	}
	return s, nil
}

// check validates the in-use slot s (all fields but the header decoded) and
// sets its tail positions.
func (s *RelSlot) check(we pagefile.WeightEncoding) error {
	switch {
	case s.Src > MaxNodeID || s.Dst > MaxNodeID:
		return corrupt("relationship endpoint above the node id range")
	case s.Flags&^relFlagsKnown != 0:
		return corrupt("relationship flags reserved bits set")
	case we.Kind == pagefile.WeightFixed && s.WeightBytes != we.Width,
		we.Kind != pagefile.WeightFixed && s.WeightBytes != 0:
		return corrupt("relationship weight width does not match the store")
	}
	if s.Header.Flags&FlagHasDyn != 0 {
		return s.checkDyn(we)
	}
	if s.Flags&RelWeightInBody != 0 {
		return corrupt("inline relationship has W_IN_BODY")
	}
	off := 0
	switch we.Kind {
	case pagefile.WeightFixed:
		n := int(we.Width)
		if !allZero(s.Tail[n:pad8(n)]) {
			return corrupt("relationship weight padding not zero")
		}
		s.wLen, off = uint8(n), pad8(n) //nolint:gosec // G115: n <= 16
	case pagefile.WeightCodec:
		l, k := relUvarint(s.Tail[:])
		if k <= 0 {
			return corrupt("inline relationship codec weight beyond the slot")
		}
		s.wOff, s.wLen = uint8(k), uint8(l) //nolint:gosec // G115: both <= 16
		off = k + l
	case pagefile.WeightNone:
	default:
		return corrupt("relationship store weight kind unknown")
	}
	p := int(s.PropBytes)
	if p > RelTailBytes-off {
		return corrupt("inline relationship property block beyond the slot")
	}
	if s.Flags&RelPropsChain != 0 && p != ChainRefBytes {
		return corrupt("chained relationship property area is not a chain reference")
	}
	if !allZero(s.Tail[off+p:]) {
		return corrupt("relationship slot padding not zero")
	}
	s.pOff = uint8(off)
	return nil
}

// checkDyn validates the tail of an in-use slot whose body is in a run.
func (s *RelSlot) checkDyn(we pagefile.WeightEncoding) error {
	if s.PropBytes != 0 {
		return corrupt("relationship with a run has an inline property length")
	}
	if (s.Flags&RelWeightInBody != 0) != weightInBody(we) {
		return corrupt("relationship W_IN_BODY does not match the store")
	}
	s.DynRef = PagePtr(binary.LittleEndian.Uint64(s.Tail[:8]))
	if _, _, ok := runLocation(s.DynRef); !ok {
		return corrupt("relationship dynRef malformed")
	}
	n := 0
	if we.Kind == pagefile.WeightFixed && we.Width <= relSlotWeightBytes {
		n = int(we.Width)
	}
	if !allZero(s.Tail[8+n:]) {
		return corrupt("relationship slot weight padding not zero")
	}
	s.wOff, s.wLen, s.pOff = 8, uint8(n), RelTailBytes
	return nil
}

// relSplit returns the weight and the property block of the in-use version
// whose validated slot is s and whose run body (empty for an inline record) is
// body; for PROPS_CHAIN, props is empty and chain references the block. The
// slices alias s.Tail or body. A malformed body or chain reference returns an
// error wrapping [ErrCorrupt].
func relSplit(s *RelSlot, body []byte, we pagefile.WeightEncoding) (weight, props []byte, chain ChainRef, err error) {
	if s.Header.Flags&FlagHasDyn == 0 {
		weight = s.Tail[s.wOff : s.wOff+s.wLen : s.wOff+s.wLen]
		props = s.Tail[s.pOff : int(s.pOff)+int(s.PropBytes) : int(s.pOff)+int(s.PropBytes)]
	} else {
		if len(body) == 0 || len(body) > MaxRelBodyBytes {
			return nil, nil, ChainRef{}, corrupt("relationship body length out of range")
		}
		weight = s.Tail[s.wOff : s.wOff+s.wLen : s.wOff+s.wLen]
		if s.Flags&RelWeightInBody != 0 {
			l, k := relUvarint(body)
			if k <= 0 {
				return nil, nil, ChainRef{}, corrupt("relationship body weight beyond the body")
			}
			if we.Kind == pagefile.WeightFixed && l != int(we.Width) {
				return nil, nil, ChainRef{}, corrupt("relationship body weight width does not match the store")
			}
			end := k + l
			weight, body = body[k:end:end], body[end:]
		}
		props = body[:len(body):len(body)]
	}
	if s.Flags&RelPropsChain == 0 {
		if len(props) > PropBlockMaxBytes {
			return nil, nil, ChainRef{}, corrupt("unchained relationship property block above the chaining threshold")
		}
		return weight, props, ChainRef{}, nil
	}
	if len(props) != ChainRefBytes {
		return nil, nil, ChainRef{}, corrupt("chained relationship property area is not a chain reference")
	}
	chain, err = DecodeChainRef(props)
	if err != nil {
		return nil, nil, ChainRef{}, err
	}
	if chain.Total <= PropBlockMaxBytes {
		return nil, nil, ChainRef{}, corrupt("chained relationship property block below the chaining threshold")
	}
	return weight, nil, chain, nil
}

// relEncoded is the slot form of a new relationship version, computed before
// any latch: word 5, the tail words (word 6 is completed with the dynRef of a
// new run) and the run body.
type relEncoded struct {
	body  []byte
	tail  [2]uint64
	info  uint64
	inRun bool
}

// encodeRel builds the slot form of a version with weight and props — or,
// when chain is not null, the reference of a property block stored whole in a
// chain (PROPS_CHAIN) — for a store of encoding we: inline when the weight and
// the property area fit the tail, else a run body appended to bodyBuf[:0]. It
// fails with [ErrInvalidRel] for an unchained block above
// [PropBlockMaxBytes] or a chain below it, and with [ErrRelBodyTooLarge] when
// the body exceeds [MaxRelBodyBytes].
func encodeRel(we pagefile.WeightEncoding, t uint32, weight, props []byte, chain ChainRef, bodyBuf []byte, e *relEncoded) error {
	var tail [RelTailBytes]byte
	*e = relEncoded{}
	var pf RelFlags
	var refBuf [ChainRefBytes]byte
	switch {
	case !chain.Ptr.IsNull():
		if len(props) != 0 || chain.Total <= PropBlockMaxBytes || chain.check() != nil {
			return fmt.Errorf("%w: chained property block below the chaining threshold or malformed", ErrInvalidRel)
		}
		props = AppendChainRef(refBuf[:0], chain)
		pf = RelPropsChain
	case len(props) > PropBlockMaxBytes:
		return fmt.Errorf("%w: property block of %d bytes must be chained", ErrInvalidRel, len(props))
	}
	wb := uint8(0)
	if we.Kind == pagefile.WeightFixed {
		wb = we.Width
	}
	off := 0
	var fits bool
	switch we.Kind {
	case pagefile.WeightFixed:
		off = pad8(len(weight))
		fits = off+len(props) <= RelTailBytes
		if fits {
			copy(tail[:], weight)
		}
	case pagefile.WeightCodec:
		off = relUvarintLen(uint64(len(weight))) + len(weight)
		fits = off+len(props) <= RelTailBytes
		if fits {
			k := binary.PutUvarint(tail[:], uint64(len(weight)))
			copy(tail[k:], weight)
		}
	default:
		fits = len(props) <= RelTailBytes
	}
	if fits {
		copy(tail[off:], props)
		e.info = relInfo(t, uint16(len(props)), pf, wb) //nolint:gosec // G115: <= 16
		e.tail[0] = binary.LittleEndian.Uint64(tail[:8])
		e.tail[1] = binary.LittleEndian.Uint64(tail[8:])
		return nil
	}
	body := bodyBuf[:0]
	f := pf
	if weightInBody(we) {
		f |= RelWeightInBody // keeps PROPS_CHAIN (pf): a chained block may follow a body weight
		body = binary.AppendUvarint(body, uint64(len(weight)))
		body = append(body, weight...)
	} else {
		e.tail[1] = CopiedWeight(weight)
	}
	if len(props) > MaxRelBodyBytes-len(body) {
		return fmt.Errorf("%w: weight of %d and property block of %d bytes", ErrRelBodyTooLarge, len(weight), len(props))
	}
	body = append(body, props...)
	e.body = body
	e.inRun = true
	e.info = relInfo(t, 0, f, wb)
	return nil
}

// RelImage is a decoded relationship before-image (§13.3 UPDATE, "bytes
// 24–63"): the slot of the replaced version. A version whose body was in a
// run keeps that run until purge (a write never rewrites a relationship run in
// place), so the image never carries the body; [RelStore.ReadVersion] reads
// it from Slot.DynRef.
//
// RelImage is a plain value and safe for concurrent use.
type RelImage struct {
	// Slot is the version's slot: prevHeader, endpoints, type, tail.
	Slot RelSlot
}

// AppendRelImage appends the before-image of the in-use slot words w (bytes
// 24–63 of the slot) to dst.
func AppendRelImage(dst []byte, w *[RelSlotWords]uint64) []byte {
	for _, v := range w[relSrcWord:] {
		dst = binary.LittleEndian.AppendUint64(dst, v)
	}
	return dst
}

// RelImageBytes returns the size of the before-image of a version whose
// header is prev: 40 bytes for an in-use version, 0 for a free slot.
func RelImageBytes(prev Header) int {
	if !prev.InUse() {
		return 0
	}
	return relImageBytes
}

// DecodeRelImage decodes the before-image img of the version whose header is
// prev (an UPDATE record's prevHeader) for a store of encoding we, validating
// the slot as [DecodeRelSlot] does. An empty image is valid only for a
// version that was not in use. A failed check returns an error wrapping
// [ErrCorrupt].
func DecodeRelImage(prev Header, img []byte, we pagefile.WeightEncoding) (RelImage, error) {
	if len(img) != RelImageBytes(prev) {
		return RelImage{}, corrupt("relationship image length does not match its header")
	}
	var w [RelSlotWords]uint64
	hw := prev.Words()
	copy(w[:], hw[:])
	for i := range relImageBytes / 8 {
		w[relSrcWord+i] = binary.LittleEndian.Uint64(img[8*i:])
	}
	s, err := DecodeRelSlot(&w, we)
	if err != nil {
		return RelImage{}, err
	}
	return RelImage{Slot: s}, nil
}
