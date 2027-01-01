package record

import (
	"context"
	"encoding/binary"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
)

func init() { readseam.Register(readseam.PropFind, findProp) }

// Prop is one property of a record: a property-key token id and its value.
//
// Prop is a plain value; it is safe for concurrent reads under the
// [value.PropertyValue] rules (its slice-bearing values must not be mutated).
type Prop struct {
	Value value.PropertyValue
	Key   uint32
}

// Spiller stores the value bytes of an oversized property value in an
// overflow chain and returns its reference. [EncodeProps] calls it for every
// value whose VE1 encoding exceeds [BigValueBytes]. data aliases the caller's
// buffer and is valid only during the call.
//
// [ChainTx] is the production implementation.
type Spiller interface {
	SpillValue(ctx context.Context, data []byte) (ChainRef, error)
}

// ChainLoader reads the bytes of an overflow chain owned by record owner,
// appending them to dst. [*ChainStore] is the production implementation.
type ChainLoader interface {
	ReadChain(ctx context.Context, ref ChainRef, owner uint64, dst []byte) ([]byte, error)
}

// EncodeProps appends the property block of props (§8.4) to dst: per property,
// keyID as a uvarint and the value in VE1. props must be sorted by strictly
// ascending Key, else [ErrInvalidProps]. A value whose VE1 encoding exceeds
// [BigValueBytes] is written out of line through sp — the chain holds its value
// bytes without the kind byte — and the block keeps kind|0x80 followed by the
// 16-byte [ChainRef]; with a nil sp such a value fails with [ErrNoChainStore].
//
// The block is returned unpadded; the record codec pads it (§8.3) and decides,
// when its length exceeds [PropBlockMaxBytes], to store it whole in a chain
// (see [NeedsBlockChain]). On error dst is returned with its original length;
// chains already written for earlier values belong to the caller's transaction
// and are released by its rollback.
func EncodeProps(ctx context.Context, dst []byte, props []Prop, sp Spiller) ([]byte, error) {
	base := len(dst)
	var prev uint32
	for i := range props {
		p := &props[i]
		if i > 0 && p.Key <= prev {
			return dst[:base], ErrInvalidProps
		}
		prev = p.Key
		dst = binary.AppendUvarint(dst, uint64(p.Key))
		start := len(dst)
		var err error
		if dst, err = AppendValue(dst, p.Value); err != nil {
			return dst[:base], err
		}
		if len(dst)-start <= BigValueBytes {
			continue
		}
		if sp == nil {
			return dst[:base], ErrNoChainStore
		}
		k := dst[start]
		ref, err := sp.SpillValue(ctx, dst[start+1:])
		if err != nil {
			return dst[:base], err
		}
		dst = append(dst[:start], k|outOfLine)
		dst = AppendChainRef(dst, ref)
	}
	return dst, nil
}

// NeedsBlockChain reports whether a property block of n bytes must be stored
// whole in an overflow chain (PROPS_CHAIN, §8.3, §8.4).
func NeedsBlockChain(n int) bool { return n > PropBlockMaxBytes }

// PropEntry is one entry of a property block as [PropIter] reads it, without
// building the value. Data aliases the block.
//
// PropEntry is a plain value; it is safe for concurrent reads while the block
// it aliases is not modified.
type PropEntry struct {
	// Data is the inline value bytes (no kind byte); nil when OutOfLine.
	Data []byte
	// Chain references the value bytes when OutOfLine.
	Chain ChainRef
	// Key is the property-key token id.
	Key uint32
	// Kind is the value's kind.
	Kind Kind
	// OutOfLine reports a value stored in an overflow chain.
	OutOfLine bool
}

// Int64 returns the value of an inline KindInt64 entry.
func (e PropEntry) Int64() (int64, bool) {
	if e.Kind != KindInt64 || e.OutOfLine {
		return 0, false
	}
	i, n := binary.Varint(e.Data)
	return i, n > 0
}

// Float64 returns the value of an inline KindFloat64 entry.
func (e PropEntry) Float64() (float64, bool) {
	if e.Kind != KindFloat64 || e.OutOfLine || len(e.Data) < 8 {
		return 0, false
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(e.Data)), true
}

// Bool returns the value of an inline KindBool entry.
func (e PropEntry) Bool() (val, ok bool) {
	if e.Kind != KindBool || e.OutOfLine || len(e.Data) < 1 {
		return false, false
	}
	return e.Data[0] == 1, true
}

// Text returns the content of an inline KindString or KindBytes entry,
// aliasing the block, without allocating.
func (e PropEntry) Text() ([]byte, bool) {
	if (e.Kind != KindString && e.Kind != KindBytes) || e.OutOfLine {
		return nil, false
	}
	body, _, err := lengthPrefixed(e.Data)
	return body, err == nil
}

// DateDays returns the day count of an inline KindTemporal entry holding a
// Date, without allocating. It accepts exactly the encodings [DecodeValue]
// accepts for a Date, and reports false for any other entry.
func (e PropEntry) DateDays() (int64, bool) {
	if e.Kind != KindTemporal || e.OutOfLine {
		return 0, false
	}
	body, _, err := lengthPrefixed(e.Data)
	if err != nil || len(body) == 0 || value.TemporalKind(body[0]) != value.TemporalDate {
		return 0, false
	}
	var t value.Temporal
	if err := t.UnmarshalBinary(body); err != nil {
		return 0, false
	}
	return t.Days, true
}

// Value builds the entry's value. An out-of-line value is read through cl from
// the chain owned by record owner; a nil cl then fails with [ErrNoChainStore].
func (e PropEntry) Value(ctx context.Context, owner uint64, cl ChainLoader) (value.PropertyValue, error) {
	if !e.OutOfLine {
		return DecodeValue(e.Kind, e.Data)
	}
	if cl == nil {
		return value.PropertyValue{}, ErrNoChainStore
	}
	data, err := cl.ReadChain(ctx, e.Chain, owner, nil)
	if err != nil {
		return value.PropertyValue{}, err
	}
	return DecodeValue(e.Kind, data)
}

// PropIter walks the entries of a property block in key order, validating each
// entry's structure as it goes. It allocates nothing. Usage:
//
//	it := NewPropIter(block)
//	for it.Next() {
//		e := it.Entry()
//		...
//	}
//	if err := it.Err(); err != nil { ... }
//
// A PropIter is owned by one goroutine; it is not safe for concurrent use.
type PropIter struct {
	err   error
	block []byte
	cur   PropEntry
	off   int
}

// NewPropIter returns an iterator over block, which the caller keeps unchanged
// while iterating (normally a goroutine-local copy, §1.3).
func NewPropIter(block []byte) PropIter { return PropIter{block: block} }

// Next advances to the next entry and reports whether there is one. It returns
// false at the end of the block and on the first malformed entry; Err tells
// the two apart.
func (it *PropIter) Next() bool {
	if it.err != nil || it.off >= len(it.block) {
		return false
	}
	prev := it.cur.Key
	n, err := parseEntry(it.block[it.off:], &it.cur)
	if err == nil && it.off > 0 && it.cur.Key <= prev {
		err = corrupt("property keys out of order")
	}
	if err != nil {
		it.err = err
		return false
	}
	it.off += n
	return true
}

// Entry returns the current entry. It is valid after Next returned true.
func (it *PropIter) Entry() PropEntry { return it.cur }

// Err returns the error that stopped the iteration, or nil at a clean end.
func (it *PropIter) Err() error { return it.err }

// parseEntry parses the entry at the head of b into e and returns its length. After an error e
// holds nothing of use. It fills the memory of its caller: an entry is written field by field, and
// a copy of it in wide words right after that waits until each field has left the store buffer.
func parseEntry(b []byte, e *PropEntry) (int, error) {
	key, off := uvarint(b)
	if off <= 0 || key > math.MaxUint32 {
		return 0, corrupt("malformed property key")
	}
	if off >= len(b) {
		return 0, corrupt("property entry without a value")
	}
	kb := b[off]
	off++
	e.Key, e.Kind = uint32(key), Kind(kb&^outOfLine)
	if !e.Kind.Valid() {
		return 0, corrupt("unknown value kind")
	}
	if kb&outOfLine != 0 {
		ref, err := DecodeChainRef(b[off:])
		if err != nil {
			return 0, err
		}
		// Only a value whose VE1 encoding (kind byte + value bytes) exceeds
		// BigValueBytes is stored out of line.
		if ref.Total < BigValueBytes {
			return 0, corrupt("out-of-line value below the big-value threshold")
		}
		e.Data, e.Chain, e.OutOfLine = nil, ref, true
		return off + ChainRefBytes, nil
	}
	n, err := valueLen(e.Kind, b[off:])
	if err != nil {
		return 0, err
	}
	end := off + n
	e.Data, e.Chain, e.OutOfLine = b[off:end:end], ChainRef{}, false
	return end, nil
}

// uvarint is [binary.Uvarint] with a short way for one byte, the length of most keys.
func uvarint(b []byte) (uint64, int) {
	if len(b) > 0 && b[0] < 0x80 {
		return uint64(b[0]), 1
	}
	return binary.Uvarint(b)
}

// skipValue returns the length of the value that starts at the kind byte b[0]
// and is passed over. It reads what gives the length and checks that the value
// ends within b; it decodes nothing else.
func skipValue(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, corrupt("property entry without a value")
	}
	n := 1
	if b[0]&outOfLine != 0 {
		n += ChainRefBytes
		if n > len(b) {
			return 0, corrupt("chain reference beyond the property block")
		}
		return n, nil
	}
	switch Kind(b[0]) {
	case KindString, KindBytes, KindTemporal, KindPoint:
		_, l, err := lengthPrefixed(b[1:])
		return n + l, err
	case KindInt64, KindTime:
		_, l := binary.Uvarint(b[1:]) // a varint has the length of a uvarint
		if l <= 0 {
			return 0, corrupt("malformed integer")
		}
		return n + l, nil
	case KindFloat64:
		n += 8
	case KindBool:
		n++
	case KindList:
		return skipList(b)
	default:
		return 0, corrupt("unknown value kind")
	}
	if n > len(b) {
		return 0, corrupt("property value beyond its block")
	}
	return n, nil
}

// skipList is [skipValue] for the list at b: it reads the count and the length
// of each element.
func skipList(b []byte) (int, error) {
	count, l := binary.Uvarint(b[1:])
	if l <= 0 {
		return 0, corrupt("malformed list count")
	}
	n := 1 + l
	if count > uint64(len(b[n:]))/minListElemBytes {
		return 0, corrupt("list count overruns its buffer")
	}
	for range count {
		if n >= len(b) {
			return 0, corrupt("list element overruns its buffer")
		}
		_, l, err := lengthPrefixed(b[n+1:])
		if err != nil {
			return 0, err
		}
		n += 1 + l
	}
	return n, nil
}

// FindProp returns the entry of key in block. Entries are sorted, so the scan
// stops at the first larger key. It allocates nothing.
//
// Only the entry of key is decoded. Of the entries before it FindProp reads the
// key, whose order it checks, and the length, which must stay within the block:
// a malformed one is an error wrapping [ErrCorrupt]. Damage inside a value it
// passes over is not seen here, but by a read of that property, by [PropIter]
// and by the store check.
func FindProp(block []byte, key uint32) (PropEntry, bool, error) {
	var at readseam.PropPlace
	var e PropEntry
	found, err := findProp(block, &at, key, &e)
	if !found {
		return PropEntry{}, false, err
	}
	return e, true, nil
}

// findProp is [FindProp] into e, which it changes only when it reports true or an error. It
// begins at the place at, where an earlier search of the same block stopped, when key does not lie
// before it, and leaves at where it stopped itself. So searches in the order of the keys read the
// block once together, and every answer, damage included, is that of a search from the start.
func findProp(block []byte, at *readseam.PropPlace, key uint32, e *PropEntry) (bool, error) {
	off := 0
	if key >= at.Key {
		off = int(at.Off)
	}
	from, prev := off, uint64(0)
	for off < len(block) {
		k, n := uvarint(block[off:])
		switch {
		case n <= 0 || k > math.MaxUint32:
			return false, corrupt("malformed property key")
		case off > from && k <= prev:
			return false, corrupt("property keys out of order")
		case k >= uint64(key):
			if off <= math.MaxUint32 {
				at.Off, at.Key = uint32(off), uint32(k)
			}
			if k > uint64(key) {
				return false, nil
			}
			_, err := parseEntry(block[off:], e)
			return err == nil, err
		}
		l, err := skipValue(block[off+n:])
		if err != nil {
			return false, err
		}
		off, prev = off+n+l, k
	}
	return false, nil
}

// DecodeProps decodes every property of block and appends it to dst, in key
// order. Out-of-line values are read through cl from chains owned by record
// owner. A malformed block returns an error wrapping [ErrCorrupt].
func DecodeProps(ctx context.Context, block []byte, owner uint64, cl ChainLoader, dst []Prop) ([]Prop, error) {
	base := len(dst)
	it := NewPropIter(block)
	for it.Next() {
		e := it.Entry()
		v, err := e.Value(ctx, owner, cl)
		if err != nil {
			return dst[:base], err
		}
		dst = append(dst, Prop{Key: e.Key, Value: v})
	}
	if err := it.Err(); err != nil {
		return dst[:base], err
	}
	return dst, nil
}
