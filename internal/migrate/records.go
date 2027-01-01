package migrate

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// records.go — the byte layout of the migration's sort records.
//
// Every sort orders its records by bytes.Compare over the whole record, so
// each record starts with its sort key in big-endian fixed-width fields and a
// sequence number where file order must survive the sort; the payload
// (uvarint-length-prefixed strings, VE1 property values of store/record)
// follows and never decides the order of two records with distinct keys.
// The records are written and read back by this package only, through its
// own scratch files; every read is still bounds-checked and a malformed
// record fails the migration with [ErrScratchCorrupt].

// Node-fact tags (the node sort, keyed oldID ‖ tag ‖ seq).
const (
	tagNodeKey       byte = 0
	tagNodeTombstone byte = 1
	tagNodeLabel     byte = 2
	tagNodeProp      byte = 3
)

// Relationship-fact classes and kinds (the pair sort, keyed
// a ‖ b ‖ class ‖ …, where (a, b) is the directed pair (src, dst), or, for a
// legacy undirected store being folded, the unordered pair (lo, hi) with the
// direction in the record). Class classPair sorts before class classHandle,
// so a pair's aggregates are complete before its first slot.
const (
	classPair   byte = 0
	classHandle byte = 1

	// Pair kinds (a ‖ b ‖ classPair ‖ kind ‖ dir ‖ seq ‖ payload).
	kindOverflow  byte = 0 // a type of the pair's overflow list
	kindUnion     byte = 1 // a type of one of the pair's slot cells
	kindPairProp  byte = 2 // a properties.bin edge record
	kindPairLabel byte = 3 // a labels.bin version-1 pair type (SetEdgeLabel)

	// Handle kinds (a ‖ b ‖ classHandle ‖ handle ‖ kind ‖ dir ‖ seq|pos ‖
	// payload): every record of a handle before its slots.
	kindRecord byte = 0 // an edgehandles.bin record
	kindSlot   byte = 1 // a csr.bin slot
)

// Directions of a folded pair's records: dirFwd is lo→hi (and every record of
// a store that is not folded), dirRev is hi→lo.
const (
	dirFwd byte = 0
	dirRev byte = 1
)

// pairKeyLen is the length of the src ‖ dst prefix of a pair-keyed record.
const pairKeyLen = 16

// compareRecords is the comparator of every sort of this package.
func compareRecords(a, b []byte) int { return bytes.Compare(a, b) }

// appendU64 appends v big-endian.
func appendU64(b []byte, v uint64) []byte { return binary.BigEndian.AppendUint64(b, v) }

// appendU32 appends v big-endian.
func appendU32(b []byte, v uint32) []byte { return binary.BigEndian.AppendUint32(b, v) }

// appendStr appends s with a uvarint length prefix.
func appendStr(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

// appendBlob appends p with a uvarint length prefix.
func appendBlob(b, p []byte) []byte {
	b = binary.AppendUvarint(b, uint64(len(p)))
	return append(b, p...)
}

// appendProp appends one property: its key, then its VE1 value.
func appendProp(b []byte, key string, v lpg.PropertyValue) ([]byte, error) {
	b = appendStr(b, key)
	out, err := record.AppendValue(b, v)
	if err != nil {
		return b, fmt.Errorf("%w: property %q: %w", ErrSourceInvalid, key, err)
	}
	return out, nil
}

// recReader decodes one record. The first decode failure is kept in err and
// every later read returns a zero value.
type recReader struct {
	err error
	b   []byte
}

// fail records a malformed record.
func (r *recReader) fail(what string) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: truncated %s", ErrScratchCorrupt, what)
	}
	r.b = nil
}

// u8 reads one byte.
func (r *recReader) u8() byte {
	if len(r.b) < 1 {
		r.fail("byte")
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

// u64 reads a big-endian uint64.
func (r *recReader) u64() uint64 {
	if len(r.b) < 8 {
		r.fail("uint64")
		return 0
	}
	v := binary.BigEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}

// blob reads a uvarint-length-prefixed byte string, aliasing the record.
func (r *recReader) blob() []byte {
	n, k := binary.Uvarint(r.b)
	if k <= 0 || n > uint64(len(r.b)-k) { //nolint:gosec // G115: len(r.b)-k >= 0 once k > 0
		r.fail("byte string")
		return nil
	}
	v := r.b[k : k+int(n)] //nolint:gosec // G115: n <= len(r.b)-k, checked above
	r.b = r.b[k+int(n):]   //nolint:gosec // G115: as above
	return v
}

// str reads a uvarint-length-prefixed string (a copy).
func (r *recReader) str() string { return string(r.blob()) }

// value reads one VE1 property value.
func (r *recReader) value() lpg.PropertyValue {
	if r.err != nil {
		return lpg.PropertyValue{}
	}
	v, n, err := record.DecodeValuePrefix(r.b)
	if err != nil {
		r.err = fmt.Errorf("%w: property value: %w", ErrScratchCorrupt, err)
		r.b = nil
		return lpg.PropertyValue{}
	}
	r.b = r.b[n:]
	return v
}

// rest returns the unread bytes, aliasing the record.
func (r *recReader) rest() []byte {
	v := r.b
	r.b = nil
	return v
}
