package exec

// kept_props.go — the node properties a paged scan hands on with its rows.
//
// A paged node scan reads the version of each node that its snapshot sees. A
// filter or a projection above it needs properties of the same version, and used
// to read the node again for each of them (rmp #4019). A scan that was told which
// properties are read ([KeepNodeProperties]) copies their stored bytes beside the
// chunk rows it emits, and a reader takes them from there
// ([Chunk.KeptNodeProperty]).
//
// What a scan keeps is a copy, never the only source: for a cell that is not
// kept — a value too long or stored outside the node, no room left, a row that
// came another way, another snapshot — the answer is [KeptUnknown], and the
// caller reads the store as before.

import (
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The bounds of what one chunk keeps: the number of properties, the bytes of one
// value and the bytes of all of them. A chunk of [DefaultChunkCapacity] rows then
// holds at most 256 KiB of values and 16 KiB of offsets for each property.
const (
	maxKeptKeys  = 16
	maxKeptValue = 128
	maxKeptBytes = 256 << 10
)

// KeptState says what a chunk knows of one property of the node of a row.
type KeptState uint8

const (
	// KeptUnknown is nothing: the store must be read.
	KeptUnknown KeptState = iota
	// KeptAbsent is that the node exists at the snapshot and does not hold the
	// property.
	KeptAbsent
	// KeptValue is the stored value, in the entry.
	KeptValue
)

// keptPlan is what one initialisation of a scan keeps: the properties, in
// ascending token order, and the snapshot they are read at. It is immutable.
type keptPlan struct {
	keys []string
	toks []uint32
	snap mvcc.Snapshot
}

// keptProps holds the kept cells of the first rows() rows of a chunk whose column
// 0 a paged scan filled, row by row and in the order of the plan.
//
// It is owned by its chunk, thus by one goroutine.
type keptProps struct {
	plan *keptPlan
	// cells has, for each cell, the end of its bytes in data shifted left by 2, with
	// its [KeptState] in the low bits. A cell starts where the one before it ends.
	cells []uint32
	data  []byte // per value: its kind byte, then its inline bytes
	n     int    // rows
	// at and ent are the place in the block of the row that is appended, and the entry there.
	at  readseam.PropPlace
	ent record.PropEntry
}

// findProp is [record.FindProp] into the memory of its caller, from where the last search of the
// block stopped: the properties of a plan, in the order of their tokens, read a block once.
var findProp = readseam.Func[func([]byte, *readseam.PropPlace, uint32, *record.PropEntry) (bool, error)](readseam.PropFind)

var keptPropsPool sync.Pool

func newKeptProps() *keptProps {
	if p, ok := keptPropsPool.Get().(*keptProps); ok {
		return p
	}
	return new(keptProps)
}

// reset empties p. The arrays stay: both are bounded.
func (p *keptProps) reset() {
	p.plan, p.cells, p.data, p.n, p.ent = nil, p.cells[:0], p.data[:0], 0, record.PropEntry{}
}

// accepts reports whether the cells of row, read by plan, can be appended. They cannot once a
// row was appended without its cells or by another plan; the chunk then keeps nothing more
// until it is emptied.
func (p *keptProps) accepts(row int, plan *keptPlan) bool {
	if p.n == 0 {
		p.plan = plan
	}
	return p.n == row && p.plan == plan
}

// add appends one cell.
func (p *keptProps) add(kind byte, value []byte, st KeptState) {
	if st == KeptValue {
		if len(value) > maxKeptValue || len(p.data)+1+len(value) > maxKeptBytes {
			st = KeptUnknown
		} else {
			p.data = append(append(p.data, kind), value...)
		}
	}
	p.cells = append(p.cells, uint32(len(p.data))<<2|uint32(st))
}

// addBlock appends the cells of row from block, the property block of its node; whole is
// false when the block is not at hand.
func (p *keptProps) addBlock(row int, plan *keptPlan, block []byte, whole bool) {
	if !p.accepts(row, plan) {
		return
	}
	p.n++
	p.at = readseam.PropPlace{}
	for _, tok := range plan.toks {
		if !whole {
			p.add(0, nil, KeptUnknown)
			continue
		}
		found, err := findProp(block, &p.at, tok, &p.ent)
		switch {
		case err != nil:
			whole = false // the read of the store reports a malformed block
			p.add(0, nil, KeptUnknown)
		case !found:
			p.add(0, nil, KeptAbsent)
		case p.ent.OutOfLine:
			p.add(0, nil, KeptUnknown)
		default:
			p.add(byte(p.ent.Kind), p.ent.Data, KeptValue)
		}
	}
}

// addRow appends the cells of row from row srcRow of src.
func (p *keptProps) addRow(row int, src *keptProps, srcRow int) {
	if srcRow >= src.n || !p.accepts(row, src.plan) {
		return
	}
	p.n++
	for i := range src.plan.toks {
		b, st := src.cell(srcRow, i)
		if st == KeptValue {
			p.add(b[0], b[1:], st)
		} else {
			p.add(0, nil, st)
		}
	}
}

// cell returns the bytes and the state of cell i of row, which is below n.
func (p *keptProps) cell(row, i int) ([]byte, KeptState) {
	at := row*len(p.plan.toks) + i
	c, from := p.cells[at], uint32(0)
	if at > 0 {
		from = p.cells[at-1] >> 2
	}
	return p.data[from : c>>2 : c>>2], KeptState(c & 3)
}

// KeepsNodeProperties reports whether [Chunk.KeptNodeProperty] can know anything.
func (c *Chunk) KeepsNodeProperties() bool { return c.kept != nil }

// KeptNodeProperty returns what the scan that filled column 0 of c read of property key of the
// node of row at snapshot s. The entry is set for [KeptValue] only, never out of line, and its
// bytes are valid until c is reset. It answers [KeptUnknown] for any other column's node, for a
// snapshot other than the scan's, and once the reader of s has ended.
func (c *Chunk) KeptNodeProperty(row int, key string, s mvcc.Snapshot) (record.PropEntry, KeptState) {
	p := c.kept
	if p == nil || row >= p.n || p.plan.snap != s || s.Ended() {
		return record.PropEntry{}, KeptUnknown
	}
	i := slices.Index(p.plan.keys, key)
	if i < 0 {
		return record.PropEntry{}, KeptUnknown
	}
	b, st := p.cell(row, i)
	if st != KeptValue {
		return record.PropEntry{}, st
	}
	return record.PropEntry{Key: p.plan.toks[i], Kind: record.Kind(b[0]), Data: b[1:]}, st
}

// dropKept makes c keep no properties, for a consumer that reads none.
func (c *Chunk) dropKept() {
	if c.kept != nil {
		c.kept.reset()
		keptPropsPool.Put(c.kept)
		c.kept = nil
	}
}

// KeepNodeProperties tells the paged node scan at the bottom of op — op itself or below
// [ColumnarFilter]s — that a reader of op's chunks reads these properties of the scanned node.
// It does nothing for any other operator. Call it before Init.
func KeepNodeProperties(op Operator, keys ...string) {
	for {
		switch o := UnwrapProfiled(op).(type) {
		case *ColumnarFilter:
			op = o.scanChild
		case *PagedNodeScan:
			if len(keys) == 0 {
				return
			}
			if o.keep == nil {
				o.keep = new([]string)
			}
			for _, k := range keys {
				if len(*o.keep) < maxKeptKeys && !slices.Contains(*o.keep, k) {
					*o.keep = append(*o.keep, k)
				}
			}
			return
		default:
			return
		}
	}
}
