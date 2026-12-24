package index

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// fold.go — the one form of equal values, and the search of all their forms (rmp #4025).
//
// The encoding of §12.6 is one key for each value as it is written. openCypher holds some
// values that are written in different ways to be equal:
//
//   - an integer and the float that is the same number;
//   - two DateTime, or two Time, of one instant with different offsets or zones.
//
// Their encodings differ in one place each, which this file calls a choice point: the
// number has a counterpart of the same length in the other numeric class, and the offset
// and the zone name follow the instant. The encoding is on disk and does not change; the
// folded form drops the difference. A number that has a counterpart takes its Int64 form,
// and a zoned temporal ends after its instant.
//
// Two values are equal exactly when their folded forms are the same bytes (two NaN count
// as equal, which is the rule of UNIQUE and DISTINCT, not that of =). Equal values give
// equal bytes by construction. Different ones give different bytes: folding maps each
// encoding to a class byte and a payload whose length the class byte and the payload give,
// a list ends with 0x00, which is no class byte, and so the form is read back one way
// only: to the number, to the instant, or to the value itself.

const (
	// temporalTimeEnc and temporalDateTimeEnc are the lengths of the encodings of a Time
	// and of a DateTime up to their instant, the class byte included.
	temporalTimeEnc     = 1 + 8
	temporalDateTimeEnc = 1 + 8 + 8
	// offsetEnc is the length of an encoded offset; a zone name and its terminator follow
	// that of a DateTime.
	offsetEnc = 4
	// minZoneEnc and maxZoneEnc are the shortest and the longest encoded zone name.
	minZoneEnc = 2
	maxZoneEnc = 2*math.MaxUint8 + 2

	classZonedTime     = classTemporal + byte(value.TemporalTime)
	classZonedDateTime = classTemporal + byte(value.TemporalDateTime)
)

// choicePoint is a place where the encodings of equal values differ.
type choicePoint struct {
	off int               // offset of the class byte in the encoding
	n   int               // bytes from off that all forms share: 0 for a number, up to the instant
	end int               // where the encoding goes on after the element
	alt [numEncBytes]byte // the counterpart of a number
}

// encLen returns the length of the encoding of one element at the head of b, false when b
// is not one.
func encLen(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var n int
	switch c := b[0]; c {
	case classBool:
		n = 2
	case classInt, classFloat, classTime:
		n = numEncBytes
	case classString, classBytes:
		return terminated(b, 1)
	case classTemporal + byte(value.TemporalDate), classTemporal + byte(value.TemporalLocalTime):
		n = 1 + 8
	case classTemporal + byte(value.TemporalLocalDateTime):
		n = 1 + 8 + 8
	case classTemporal + byte(value.TemporalDuration):
		n = 1 + 4*8
	case classZonedTime:
		n = temporalTimeEnc + offsetEnc
	case classZonedDateTime:
		return terminated(b, temporalDateTimeEnc+offsetEnc)
	case classPoint:
		if len(b) < 1+8 {
			return 0, false
		}
		// The SRID gives the number of coordinates, as in the stored form.
		p := value.Point{SRID: int64(binary.BigEndian.Uint64(b[1:]) ^ signBit64)} //nolint:gosec // G115: reverses appendSigned
		var buf [point3DBytes]byte
		stored, err := p.AppendBinary(buf[:0])
		if err != nil {
			return 0, false
		}
		n = 1 + len(stored)
	default:
		return 0, false
	}
	return n, n <= len(b)
}

// terminated returns the length of an element whose escaped string (appendEscaped) begins
// at off: up to and with its terminator 0x00 0x01.
func terminated(b []byte, off int) (int, bool) {
	for off < len(b) {
		i := bytes.IndexByte(b[off:], 0)
		if i < 0 || off+i+1 >= len(b) {
			return 0, false
		}
		off += i + 2
		if b[off-1] == 0x01 {
			return off, true
		}
	}
	return 0, false
}

// eachElement calls f for the elements of the encoding enc: those of a list, or the value
// itself, each with its offset and its encoding. It fails for bytes that are no encoding.
func eachElement(enc []byte, f func(off int, e []byte)) error {
	off, end := 0, len(enc)
	if end > 0 && enc[0] == classList {
		off, end = 1, end-1
		if end == 0 || enc[end] != 0 {
			return corrupt("list encoding without its terminator")
		}
	}
	for {
		if off == end {
			return nil
		}
		n, ok := encLen(enc[off:end])
		if !ok {
			return corrupt("property-index encoding of the wrong shape")
		}
		f(off, enc[off:off+n])
		off += n
	}
}

// appendChoices appends the choice points of enc to dst, in ascending order.
func appendChoices(dst []choicePoint, enc []byte) ([]choicePoint, error) {
	err := eachElement(enc, func(off int, e []byte) {
		p := choicePoint{off: off, end: off + len(e)}
		switch e[0] {
		case classInt, classFloat:
			var ok bool
			if p.alt, ok = numericTwin(e); !ok {
				return
			}
		case classZonedTime:
			p.n = temporalTimeEnc
		case classZonedDateTime:
			p.n = temporalDateTimeEnc
		default:
			return
		}
		dst = append(dst, p)
	})
	return dst, err
}

// appendFolded appends the folded form of enc, whose choice points are ch, to dst.
func appendFolded(dst, enc []byte, ch []choicePoint) []byte {
	prev := 0
	for i := range ch {
		p := &ch[i]
		dst = append(dst, enc[prev:p.off]...)
		switch {
		case p.n != 0:
			dst = append(dst, enc[p.off:p.off+p.n]...)
		case enc[p.off] == classFloat:
			dst = append(dst, p.alt[:]...)
		default:
			dst = append(dst, enc[p.off:p.end]...)
		}
		prev = p.end
	}
	return append(dst, enc[prev:]...)
}

// numericTwin returns the encoding of the number in the other numeric class that equals
// the one e encodes, when there is one: an integer that a float holds exactly, or a float
// that is an integer in the int64 range. NaN and the infinities have none.
func numericTwin(e []byte) ([numEncBytes]byte, bool) {
	var alt [numEncBytes]byte
	w := binary.BigEndian.Uint64(e[1:])
	if e[0] == classInt {
		i := int64(w ^ signBit64) //nolint:gosec // G115: reverses appendSigned
		f := float64(i)
		if f >= twoTo63 || int64(f) != i {
			return alt, false
		}
		alt[0] = classFloat
		binary.BigEndian.PutUint64(alt[1:], floatKey(f))
		return alt, true
	}
	if w&signBit64 != 0 {
		w ^= signBit64
	} else {
		w = ^w
	}
	f := math.Float64frombits(w)
	if math.IsNaN(f) || f != math.Trunc(f) || f < -twoTo63 || f >= twoTo63 {
		return alt, false
	}
	alt[0] = classInt
	binary.BigEndian.PutUint64(alt[1:], uint64(int64(f))^signBit64) //nolint:gosec // G115: two's-complement reinterpretation by design (§12.6)
	return alt, true
}

// gather fills sc.cands with the ids of the entries of p that may hold a value equal to
// that of sc.enc, sorted and without duplicates: every entry that does is among them.
//
// An entry holds one of the forms of the value: each choice point (sc.ch) may differ. The
// search builds the forms from the left and goes on only where the tree has an entry that
// begins with what it has built, so it visits at most (choice points x candidates)
// prefixes, never the product of all choices. At a number it tries both encodings. At a
// zoned temporal it reads the offset and the zone from the next entry of the instant, goes
// on with them, and seeks past them for the next ones.
//
// A long form is stored as its first PrefixBytes and a hash (D21). It is found by that
// prefix, and the record decides. The zone names of a DateTime have different lengths, so
// one form of a list may be stored whole and another as prefix and hash: the search runs
// for each of the two that some form can have.
func (c *Constraints) gather(ctx context.Context, p *PropIndex, sc *uniqueScratch) error {
	sc.cands = sc.cands[:0]
	shortest, longest := len(sc.enc), len(sc.enc)
	for i := range sc.ch {
		if ch := &sc.ch[i]; ch.n == temporalDateTimeEnc {
			rest := ch.end - ch.off - ch.n - offsetEnc
			shortest -= rest - minZoneEnc
			longest += maxZoneEnc - rest
		}
	}
	for _, over := range []bool{false, true} {
		if !over && shortest > MaxInlineValueBytes || over && longest <= MaxInlineValueBytes {
			continue
		}
		s := formSearch{c: c, ctx: ctx, p: p, sc: sc, over: over}
		sc.pre = sc.pre[:0]
		if err := s.from(0, 0); err != nil {
			return err
		}
	}
	slices.Sort(sc.cands)
	sc.cands = slices.Compact(sc.cands)
	return nil
}

// formSearch is one search of [Constraints.gather]. sc.pre holds the prefix built so far.
type formSearch struct {
	c    *Constraints
	ctx  context.Context //nolint:containedctx // the insert's, for the search it owns
	p    *PropIndex
	sc   *uniqueScratch
	over bool // among the entries stored as prefix and hash
}

// full reports whether the prefix is all that an entry shows of a long form, and cuts it to
// that.
func (s *formSearch) full() bool {
	if !s.over || len(s.sc.pre) < PrefixBytes {
		return false
	}
	s.sc.pre = s.sc.pre[:PrefixBytes]
	return true
}

// from goes on with choice point d and the bytes of the encoding from off on. It recurses
// once for each choice point within a key, some 450 at most.
func (s *formSearch) from(d, off int) error {
	sc := s.sc
	if d == len(sc.ch) {
		sc.pre = append(sc.pre, sc.enc[off:]...)
		s.full()
		return s.take()
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	ch := &sc.ch[d]
	sc.pre = append(sc.pre, sc.enc[off:ch.off]...)
	mark := len(sc.pre)
	if ch.n != 0 {
		sc.pre = append(sc.pre, sc.enc[ch.off:ch.off+ch.n]...)
		return s.zoned(d)
	}
	for _, form := range [][]byte{sc.enc[ch.off:ch.end], ch.alt[:]} {
		sc.pre = append(sc.pre[:mark], form...)
		if s.full() {
			if err := s.take(); err != nil {
				return err
			}
			continue
		}
		if len(sc.ch) > 1 { // with one, the entries are read next
			has, err := s.c.probe(s.ctx, s.p, sc, sc.pre)
			if err != nil {
				return err
			}
			if !has {
				continue
			}
		}
		if err := s.from(d+1, ch.end); err != nil {
			return err
		}
	}
	return nil
}

// zoned goes on after the instant of choice point d with each offset and zone that an entry
// has there.
func (s *formSearch) zoned(d int) error {
	if s.full() {
		return s.take()
	}
	sc := s.sc
	mark := len(sc.pre)
	lo := slices.Clone(sc.pre)
	hi, _ := prefixSuccessor(nil, lo) // the class byte is below 0xFF
	for {
		tail, err := s.nextTail(lo, hi, mark, sc.ch[d].n == temporalDateTimeEnc)
		if err != nil || tail == nil {
			return err
		}
		sc.pre = append(sc.pre[:mark], tail...)
		lo, _ = prefixSuccessor(lo[:0], sc.pre) // past the entries with this tail
		if s.full() {
			err = s.take()
		} else {
			err = s.from(d+1, sc.ch[d].end)
		}
		if err != nil {
			return err
		}
	}
}

// nextTail returns what follows the instant, which ends at mark, in the first entry of
// [lo, hi) that is stored as the search wants: the offset, and for a DateTime the zone. An
// entry that shows only a part of it returns that part, which ends at PrefixBytes. nil:
// no entry.
func (s *formSearch) nextTail(lo, hi []byte, mark int, zone bool) ([]byte, error) {
	cur := s.p.tree.Seek(s.ctx, lo, hi)
	defer cur.Close()
	for cur.Next() {
		f := cur.Flags()
		part, _, ok := splitEntryKey(cur.Key(), f)
		if !ok {
			return nil, corrupt("property-index entry key of the wrong shape")
		}
		if over := f&btree.FlagOversize != 0; over != s.over {
			continue
		}
		if s.over {
			part = part[:PrefixBytes]
		}
		part = part[mark:]
		n := offsetEnc
		if zone {
			if n, ok = terminated(part, offsetEnc); !ok {
				n = len(part) + 1
			}
		}
		if n > len(part) {
			if !s.over {
				return nil, corrupt("zoned temporal in a property-index entry key is cut")
			}
			n = len(part)
		}
		return slices.Clone(part[:n]), nil
	}
	return nil, cur.Err()
}

// take appends to sc.cands the ids of the entries that begin with the prefix: those stored
// whole whose value is the prefix, or those stored as prefix and hash.
func (s *formSearch) take() error {
	sc := s.sc
	hi, ok := prefixSuccessor(sc.succ[:0], sc.pre)
	sc.succ = hi
	if !ok {
		hi = nil
	}
	cur := s.p.tree.Seek(s.ctx, sc.pre, hi)
	defer cur.Close()
	for cur.Next() {
		f := cur.Flags()
		part, id, ok := splitEntryKey(cur.Key(), f)
		if !ok {
			return corrupt("property-index entry key of the wrong shape")
		}
		if over := f&btree.FlagOversize != 0; over != s.over || !over && len(part) != len(sc.pre) {
			continue
		}
		sc.cands = append(sc.cands, id)
	}
	return cur.Err()
}
