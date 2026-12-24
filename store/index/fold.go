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
// search reads the entries in key order from the lowest form on and compares each with all
// forms at once ([uniqueScratch.compare]). An entry that is none tells the lowest key past it
// that can still be one, and the search goes on there. So it reads each entry at most once
// and seeks at most once for it, however many choice points the value has.
//
// A long form is stored as its first PrefixBytes and a hash (D21). It is found by that
// prefix, and the record decides. The hash puts it anywhere among the entries with that
// prefix, so a seek past the prefix would miss it: the search for these entries compares
// and seeks by PrefixBytes only, and is another one than that for the entries stored whole.
// The zone names of a DateTime have different lengths, so one form of a list may be stored
// whole and another as prefix and hash: both searches run when some form can have the length.
func (c *Constraints) gather(ctx context.Context, p *PropIndex, sc *uniqueScratch) error {
	sc.cands = sc.cands[:0]
	shortest, longest := len(sc.enc), len(sc.enc)
	for i := range sc.ch {
		if ch := &sc.ch[i]; ch.n == temporalDateTimeEnc {
			zone := ch.end - ch.off - ch.n - offsetEnc
			shortest -= zone - minZoneEnc
			longest += maxZoneEnc - zone
		}
	}
	for _, hashed := range []bool{false, true} {
		sc.limit = MaxInlineValueBytes
		if hashed {
			sc.limit = PrefixBytes
		}
		if !hashed && shortest > MaxInlineValueBytes || hashed && longest <= MaxInlineValueBytes {
			continue
		}
		sc.seekTo(nil, sc.lowest())
		for more := true; more; {
			var err error
			if more, err = c.gatherFrom(ctx, p, sc, hashed); err != nil {
				return err
			}
		}
	}
	slices.Sort(sc.cands)
	sc.cands = slices.Compact(sc.cands)
	return nil
}

// gatherFrom reads the entries of p from the key sc.next on, up to the first that is no form
// of the value, and sets sc.next to where the search goes on; false when it has ended.
// hashed says which entries are wanted: those stored as prefix and hash, or whole.
func (c *Constraints) gatherFrom(ctx context.Context, p *PropIndex, sc *uniqueScratch, hashed bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cur := p.tree.Seek(ctx, sc.next, nil)
	defer cur.Close()
	for cur.Next() {
		f := cur.Flags()
		part, id, ok := splitEntryKey(cur.Key(), f)
		if !ok {
			return false, corrupt("property-index entry key of the wrong shape")
		}
		over := f&btree.FlagOversize != 0
		cut := over || hashed && len(part) > PrefixBytes
		if cut {
			part = part[:PrefixBytes]
		}
		switch v, err := sc.compare(part, cut); {
		case err != nil:
			return false, err
		case v == formOther:
			return true, nil
		case v == formPast:
			return false, nil
		case over == hashed:
			sc.cands = append(sc.cands, id)
		}
	}
	return false, cur.Err()
}

// formVerdict is what [uniqueScratch.compare] finds for an entry.
type formVerdict uint8

const (
	formEqual formVerdict = iota // all that the entry shows agrees with a form
	formOther                    // no form; sc.next is the next key that can be one
	formPast                     // no form, and no key after it is one
)

// lowest returns the bytes that the lowest form begins with: up to the instant of the first
// zoned temporal, or with the first number in its Int64 form.
func (sc *uniqueScratch) lowest() []byte {
	if len(sc.ch) == 0 {
		return sc.enc
	}
	ch := &sc.ch[0]
	if ch.n != 0 {
		return sc.enc[:ch.off+ch.n]
	}
	low, _ := ch.numbers(sc.enc)
	return append(sc.enc[:ch.off:ch.off], low...)
}

// numbers returns the two encodings of a number, the lower one first.
func (p *choicePoint) numbers(enc []byte) (low, high []byte) {
	low, high = enc[p.off:p.end], p.alt[:]
	if low[0] > high[0] {
		low, high = high, low
	}
	return low, high
}

// seekTo sets sc.next to head and then tail, cut to sc.limit, the most that the search
// compares. The cut makes the key lower, so the search skips nothing.
func (sc *uniqueScratch) seekTo(head, tail []byte) {
	sc.next = append(append(sc.next[:0], head...), tail...)
	sc.next = sc.next[:min(len(sc.next), sc.limit)]
}

// compare compares part, the encoding in an entry key, with every form of sc.enc from the
// left. cut reports that part is only the beginning of the encoding. For an entry that is
// no form it sets sc.next to a key above the entry, at or below the next key that can be a
// form: where they first differ, the bytes the forms have there when these are higher, and
// the next choice at the last choice point before it when they are lower.
//
// An encoding is no prefix of another (keys.go), so a part that ends within a form, or goes
// on after one, is damage.
func (sc *uniqueScratch) compare(part []byte, cut bool) (formVerdict, error) {
	pos, from := 0, 0 // in part and in sc.enc
	// The last choice that has a higher one: the bytes before it, and what follows them, nil
	// for the next offset or zone.
	choice, higher := -1, []byte(nil)
	past := func() formVerdict {
		switch {
		case choice < 0:
			return formPast
		case higher != nil:
			sc.seekTo(part[:choice], higher)
		default:
			sc.next, _ = prefixSuccessor(sc.next[:0], part[:choice]) // the class byte is below 0xFF
		}
		return formOther
	}
	// fixed compares part at pos with bytes that all forms have there.
	fixed := func(want []byte) (v formVerdict, ended bool, err error) {
		got := part[pos:min(len(part), pos+len(want))]
		switch c := bytes.Compare(got, want[:len(got)]); {
		case c < 0:
			sc.seekTo(part[:pos], want)
			return formOther, true, nil
		case c > 0:
			return past(), true, nil
		case len(got) == len(want):
			pos += len(want)
			return formEqual, false, nil
		case cut:
			return formEqual, true, nil
		}
		return 0, true, corrupt("property-index entry key is cut")
	}
	for i := range sc.ch {
		ch := &sc.ch[i]
		if v, ended, err := fixed(sc.enc[from : ch.off+ch.n]); ended {
			return v, err
		}
		from = ch.end
		if ch.n == 0 {
			low, high := ch.numbers(sc.enc)
			if got := part[pos:min(len(part), pos+numEncBytes)]; bytes.Compare(got, low[:len(got)]) > 0 {
				low = high
			} else {
				choice, higher = pos, high
			}
			if v, ended, err := fixed(low); ended {
				return v, err
			}
			continue
		}
		n, ok := offsetEnc, len(part)-pos >= offsetEnc
		if ok && ch.n == temporalDateTimeEnc {
			n, ok = terminated(part[pos:], offsetEnc)
		}
		if !ok {
			if cut {
				return formEqual, nil
			}
			return 0, corrupt("zoned temporal in a property-index entry key is cut")
		}
		pos += n
		choice, higher = pos, nil
	}
	if v, ended, err := fixed(sc.enc[from:]); ended {
		return v, err
	}
	if pos != len(part) {
		return 0, corrupt("property-index entry key goes on after its value")
	}
	return formEqual, nil
}
