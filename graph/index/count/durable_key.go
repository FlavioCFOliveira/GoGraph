package count

import "encoding/binary"

// CounterKind is the kind of a durable counter, bits 56–63 of a [Key]'s first
// word (docs/storage-format-v1.md §12.7). It is a plain value, safe for
// concurrent use.
type CounterKind uint8

// Counter kinds (§12.7).
const (
	// CounterNodes counts every node.
	CounterNodes CounterKind = 1
	// CounterNodesByLabel counts the nodes carrying a label.
	CounterNodesByLabel CounterKind = 2
	// CounterEdges is E(type): the relationships of a type.
	CounterEdges CounterKind = 3
	// CounterDegreeSum was D(label, type, dir), the relationship ends of a type and
	// direction at the nodes with a label. It is retired ([Key.Retired]).
	CounterDegreeSum CounterKind = 4
	// CounterTriple was T(labelA, type, labelB), the relationships
	// (:labelA)-[:type]->(:labelB). It is retired ([Key.Retired]).
	CounterTriple CounterKind = 5
	// CounterDegree is DEGREE(node, type, dir): the relationships of one dense
	// node, per type and direction code.
	CounterDegree CounterKind = 6
	// CounterWide is WIDE(label): the nodes carrying a label and more than
	// [WideLabels] labels.
	CounterWide CounterKind = 7
)

// KeyDir is the direction code of a [Key], bits 0–7 of its first word
// (§12.7). It is a plain value, safe for concurrent use.
type KeyDir uint8

// Direction codes (§12.7, §12.10).
const (
	// DirOut: outgoing, the node is the source.
	DirOut KeyDir = 0
	// DirLoop: a self-loop (DEGREE only).
	DirLoop KeyDir = 1
	// DirIn: incoming, the node is the target.
	DirIn KeyDir = 2
)

// Wildcards of a [Key] (§12.7: "ANY = all ones").
const (
	// AnyType is the relationship type id that stands for every type.
	AnyType uint32 = 0xFFFFFFFF
	// AnyLabel is the label id that stands for every label; it is stored as a
	// word of all ones.
	AnyLabel uint32 = 0xFFFFFFFF
)

// KeyBytes is the width of an encoded [Key]: the COUNTS tree's keyWidth.
const KeyBytes = 24

const (
	keyKindShift = 56
	keyTypeShift = 24
	keyTypeMask  = 0xFFFFFFFF
	keyResMask   = 0xFFFF << 8
	keyDirMask   = 0xFF
)

// Key identifies one durable counter: the three little-endian words of a
// COUNTS tree key (§12.7). w0 = kind<<56 | type<<24 | dir; w1 = label id,
// label A or node id; w2 = label B. The zero Key is not a valid counter.
//
// A Key is a comparable plain value, safe for concurrent use.
type Key [3]uint64

// labelWord widens a label id; AnyLabel becomes all ones.
func labelWord(label uint32) uint64 {
	if label == AnyLabel {
		return ^uint64(0)
	}
	return uint64(label)
}

func keyW0(kind CounterKind, rt uint32, dir KeyDir) uint64 {
	return uint64(kind)<<keyKindShift | uint64(rt)<<keyTypeShift | uint64(dir)
}

// NodesKey returns the key of the total node count.
func NodesKey() Key { return Key{keyW0(CounterNodes, 0, 0), 0, 0} }

// NodesByLabelKey returns the key of the node count of label.
func NodesByLabelKey(label uint32) Key {
	return Key{keyW0(CounterNodesByLabel, 0, 0), labelWord(label), 0}
}

// EdgesKey returns the key of E(rt); rt may be AnyType.
func EdgesKey(rt uint32) Key { return Key{keyW0(CounterEdges, rt, 0), 0, 0} }

// WideKey returns the key of WIDE(label); label may be AnyLabel, for all wide
// nodes.
func WideKey(label uint32) Key {
	return Key{keyW0(CounterWide, 0, 0), labelWord(label), 0}
}

// DegreeKey returns the key of DEGREE(node, rt, dir) of a dense node; dir is
// DirOut, DirLoop or DirIn. degree(OUT) = OUT + LOOP, degree(IN) = IN + LOOP,
// degree(BOTH) = OUT + LOOP + IN (§12.7).
func DegreeKey(node uint64, rt uint32, dir KeyDir) Key {
	return Key{keyW0(CounterDegree, rt, dir), node, 0}
}

// Kind returns the key's counter kind.
func (k Key) Kind() CounterKind { return CounterKind(k[0] >> keyKindShift) }

// Retired reports whether k is a D or a T counter, which counted relationships by the
// labels of their ends. Nothing writes one any more (rmp #4247). A store of an earlier
// revision holds them in its COUNTS tree and in its COMMIT records, where they are stale from
// the first commit of this revision on: they are never read, folded or replayed.
func (k Key) Retired() bool {
	return k.Kind() == CounterDegreeSum || k.Kind() == CounterTriple
}

// Type returns the key's relationship type id (0 when the kind has none).
func (k Key) Type() uint32 { return uint32(k[0] >> keyTypeShift & keyTypeMask) }

// Dir returns the key's direction code.
func (k Key) Dir() KeyDir { return KeyDir(k[0] & keyDirMask) }

// Valid reports whether k follows §12.7: a known kind, zero reserved bits,
// a direction code the kind admits, and zero in every operand the kind does
// not use. Keys decoded from a page or a WAL record are checked with it.
func (k Key) Valid() bool {
	if k[0]&keyResMask != 0 {
		return false
	}
	dir, rt := k.Dir(), k.Type()
	switch k.Kind() {
	case CounterNodes:
		return rt == 0 && dir == 0 && k[1] == 0 && k[2] == 0
	case CounterNodesByLabel, CounterWide:
		return rt == 0 && dir == 0 && k[2] == 0
	case CounterEdges:
		return dir == 0 && k[1] == 0 && k[2] == 0
	case CounterDegreeSum:
		return (dir == DirOut || dir == DirIn) && k[2] == 0
	case CounterTriple:
		return dir == 0
	case CounterDegree:
		return dir <= DirIn && k[2] == 0
	default:
		return false
	}
}

// Bytes returns the 24-byte COUNTS tree key of k: three little-endian words
// (keyFormat WORDS, §11.4), the form a COMMIT record carries (§14.5).
func (k Key) Bytes() [KeyBytes]byte {
	var b [KeyBytes]byte
	binary.LittleEndian.PutUint64(b[0:8], k[0])
	binary.LittleEndian.PutUint64(b[8:16], k[1])
	binary.LittleEndian.PutUint64(b[16:24], k[2])
	return b
}

// KeyFromBytes decodes a 24-byte COUNTS tree key. It does not validate the
// result; see [Key.Valid].
func KeyFromBytes(b [KeyBytes]byte) Key {
	return Key{
		binary.LittleEndian.Uint64(b[0:8]),
		binary.LittleEndian.Uint64(b[8:16]),
		binary.LittleEndian.Uint64(b[16:24]),
	}
}
