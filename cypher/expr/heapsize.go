package expr

import (
	"math"
	"math/bits"
	"time"
)

// heapsize.go — the memory a value takes (rmp #4123). Every account of the memory of a
// statement, of one evaluation and of a result counts with [HeapSize], so they agree on
// what a value costs. The numbers are what the Go runtime allocates on a 64-bit host;
// TestHeapSize compares them with the live heap for every kind of value.

const (
	valueSlotBytes  = 16 // an interface, the slot of a value in a row, a list or a map
	listHeaderBytes = 24 // a boxed slice header
	nodeBytes       = 48 // a NodeValue without its labels and properties
	relBytes        = 56 // a RelationshipValue without its properties
	mapHeaderBytes  = 48
	mapGroupBytes   = 288 // the only group of a map of at most 8 entries, rounded up
	mapSlotBytes    = 38  // a slot of a larger map: 33 bytes, and what its groups are rounded up
	fixedZoneBytes  = 176 // the time.Location of an offset, which belongs to one value
)

// HeapSize returns the bytes v takes in memory: the slot that holds it, and everything
// behind the slot. Nodes, maps and strings that several values share count in each, and
// the names of labels, types and keys, which belong to the graph or to the text of the
// statement, in none.
//
// It allocates nothing, and is safe for concurrent use.
func HeapSize(v Value) int64 { return valueSlotBytes + heapBehind(v, math.MaxInt64) }

// MapHeapSize returns the bytes that a map of n entries takes, without what is behind the
// slots of its values.
func MapHeapSize(n int) int64 { return mapBytes(n) }

// heapBehind returns what v takes besides its slot. It stops adding up at limit, so a
// caller that needs no more pays for no more.
func heapBehind(v Value, limit int64) int64 {
	switch x := v.(type) {
	case IntegerValue:
		if uint64(x) < 256 { // the runtime has these boxed
			return 0
		}
		return 8
	case FloatValue, LocalTimeValue:
		return 8
	case StringValue:
		return stringBytes(len(x))
	case ListValue:
		n := listBytes(cap(x))
		for i := 0; i < len(x) && n < limit; i++ {
			if e, ok := x[i].(IntegerValue); ok { // most lists are long for their integers
				if uint64(e) >= 256 {
					n += 8
				}
				continue
			}
			n += heapBehind(x[i], limit-n)
		}
		return n
	case MapValue:
		return mapBehind(x, limit)
	case NodeValue:
		return nodeBehind(&x, limit)
	case RelationshipValue:
		return 8 + relBehind(&x, limit) // the box is rounded up
	case PathValue:
		n := int64(2 * listHeaderBytes)
		for i := 0; i < len(x.Nodes) && n < limit; i++ {
			n += nodeBehind(&x.Nodes[i], limit-n)
		}
		for i := 0; i < len(x.Relationships) && n < limit; i++ {
			n += relBehind(&x.Relationships[i], limit-n)
		}
		return n
	case DateValue, LocalDateTimeValue, *LazyNodeValue:
		return 24
	case DateTimeValue:
		if loc := x.T.Location(); loc == time.UTC || loc == time.Local || len(loc.String()) > len("+00:00:00") {
			return 24 // a name longer than an offset is of the database, whose zones are shared
		}
		return 24 + fixedZoneBytes
	case TimeValue:
		return 16
	case DurationValue, PointValue:
		return 32
	case *LazyRelationshipValue:
		return 96
	}
	return 0 // null, a Boolean, and what the engine puts in a row in place of a value
}

func nodeBehind(n *NodeValue, limit int64) int64 {
	b := nodeBytes + valueSlotBytes*int64(cap(n.Labels))
	if n.Properties != nil {
		b += mapBehind(n.Properties, limit-b)
	}
	return b
}

func relBehind(r *RelationshipValue, limit int64) int64 {
	if r.Properties == nil {
		return relBytes
	}
	return relBytes + mapBehind(r.Properties, limit-relBytes)
}

func mapBehind(m MapValue, limit int64) int64 {
	n := mapBytes(len(m))
	if n >= limit {
		return n
	}
	for _, e := range m {
		if n += heapBehind(e, limit-n); n >= limit {
			break
		}
	}
	return n
}

// stringBytes is a boxed string of n bytes.
func stringBytes(n int) int64 {
	if n == 0 {
		return 0
	}
	return valueSlotBytes + (int64(n)+7)&^7
}

// listBytes is a list with room for n elements, without what is behind them.
func listBytes(n int) int64 { return listHeaderBytes + valueSlotBytes*int64(n) }

// mapBytes is a map of n entries, without what is behind them. A Go map has groups of 8
// slots, whose number is a power of two and which are at most 7/8 full, except that a map
// of one group fills it.
func mapBytes(n int) int64 {
	switch {
	case n == 0:
		return mapHeaderBytes
	case n <= 8:
		return mapHeaderBytes + mapGroupBytes
	}
	slots := int64(1) << bits.Len64(uint64((n*8+6)/7-1))
	return 2*mapHeaderBytes + slots*mapSlotBytes
}
