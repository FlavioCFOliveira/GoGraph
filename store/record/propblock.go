package record

import (
	"context"
	"encoding/binary"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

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
	e, n, err := parseEntry(it.block[it.off:])
	if err == nil && it.off > 0 && e.Key <= it.cur.Key {
		err = corrupt("property keys out of order")
	}
	if err != nil {
		it.err = err
		return false
	}
	it.cur = e
	it.off += n
	return true
}

// Entry returns the current entry. It is valid after Next returned true.
func (it *PropIter) Entry() PropEntry { return it.cur }

// Err returns the error that stopped the iteration, or nil at a clean end.
func (it *PropIter) Err() error { return it.err }

// parseEntry parses one entry at the head of b and returns it with its length.
func parseEntry(b []byte) (PropEntry, int, error) {
	key, off := binary.Uvarint(b)
	if off <= 0 || key > math.MaxUint32 {
		return PropEntry{}, 0, corrupt("malformed property key")
	}
	if off >= len(b) {
		return PropEntry{}, 0, corrupt("property entry without a value")
	}
	e := PropEntry{Key: uint32(key)}
	kb := b[off]
	off++
	e.Kind = Kind(kb &^ outOfLine)
	if !e.Kind.Valid() {
		return PropEntry{}, 0, corrupt("unknown value kind")
	}
	if kb&outOfLine != 0 {
		ref, err := DecodeChainRef(b[off:])
		if err != nil {
			return PropEntry{}, 0, err
		}
		// Only a value whose VE1 encoding (kind byte + value bytes) exceeds
		// BigValueBytes is stored out of line.
		if ref.Total < BigValueBytes {
			return PropEntry{}, 0, corrupt("out-of-line value below the big-value threshold")
		}
		e.Chain, e.OutOfLine = ref, true
		return e, off + ChainRefBytes, nil
	}
	n, err := valueLen(e.Kind, b[off:])
	if err != nil {
		return PropEntry{}, 0, err
	}
	end := off + n
	e.Data = b[off:end:end]
	return e, end, nil
}

// FindProp returns the entry of key in block. Entries are sorted, so the scan
// stops at the first larger key. It allocates nothing.
func FindProp(block []byte, key uint32) (PropEntry, bool, error) {
	it := NewPropIter(block)
	for it.Next() {
		e := it.Entry()
		if e.Key == key {
			return e, true, nil
		}
		if e.Key > key {
			return PropEntry{}, false, nil
		}
	}
	return PropEntry{}, false, it.Err()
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
