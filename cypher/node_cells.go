package cypher

// node_cells.go — where the properties of a kept node lie in its block (rmp #4249,
// docs/design-property-cells.md).
//
// A property read of a kept node used to search the block from its first entry, after the name
// had been looked for among the names of the build. A kept node now has cells: for each property
// that the plan reads, the place of its entry. One pass over the block fills them, and goes only
// as far as the last property that was asked for ([readseam.PropCells]).
//
// A cell is a place and never a value. It counts for the block that the cursor of the kept node
// holds, and [keptNode.drop], which comes before every change of that block, empties the cells.
// Whether the kept node may answer at all is decided before a cell is looked at
// ([pagedRead.onNode]), so a cell can be stale only where the kept node is.

import (
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The functions of the packages below that have no name in their API.
var (
	walkProps      = readseam.Func[func([]byte, *readseam.PropCells, int) error](readseam.PropWalk)
	propBlock      = readseam.Func[func(*kernel.PropertyCursor) ([]byte, bool)](readseam.PropBlock)
	propEntryValue = readseam.Func[func(*kernel.PropertyCursor, record.PropEntry) (lpg.PropertyValue, error)](readseam.PropEntryValue)
)

// cellTable gives the properties of a plan their positions. It is immutable: a name or a token
// more makes another table, in which the names before it keep their positions.
type cellTable struct {
	names []string // by position, at most readseam.MaxPropCells
	// rank is the index in keys of the token of each name, -1 for a name without one.
	rank [readseam.MaxPropCells]int8
	keys []uint32 // the tokens, ascending
	// absent is that a name has no token. The names of a new plan have not been asked for yet.
	absent bool
}

// noCells is the table without a name.
var noCells = &cellTable{}

// unaskedCells returns the table of names before the token store was asked for any.
func unaskedCells(names []string) *cellTable {
	if len(names) == 0 {
		return noCells
	}
	return newCellTable(names, new([readseam.MaxPropCells]uint32))
}

// newCellTable returns the table of names, whose tokens are toks, 0 for none.
func newCellTable(names []string, toks *[readseam.MaxPropCells]uint32) *cellTable {
	t := &cellTable{names: names, keys: make([]uint32, 0, len(names))}
	for i := range names {
		if toks[i] != 0 {
			t.keys = append(t.keys, toks[i])
		}
	}
	slices.Sort(t.keys)
	for i := range names {
		t.rank[i] = -1
		if at, ok := slices.BinarySearch(t.keys, toks[i]); ok {
			t.rank[i] = int8(at) //nolint:gosec // G115: below readseam.MaxPropCells
		} else {
			t.absent = true
		}
	}
	return t
}

// token returns the token of the name at position i, 0 for none.
func (t *cellTable) token(i int) uint32 {
	if t.rank[i] < 0 {
		return 0
	}
	return t.keys[t.rank[i]]
}

// position returns the position of name, or -1. bound is what [nodeReads.bindCell] returned for
// it: the position is then known, and only checked.
func (t *cellTable) position(name string, bound uint8) int {
	if i := int(bound) - 1; i >= 0 && i < len(t.names) && t.names[i] == name {
		return i
	}
	return slices.Index(t.names, name)
}

// bindCell returns the position, plus one, that the property name has in every table of the
// build, or 0 when the plan does not give it one. A reader that knows its property when it is
// built keeps it. A nil receiver knows none.
func (n *nodeReads) bindCell(name string) uint8 {
	if n == nil || n.uses == nil {
		return 0
	}
	return uint8(slices.Index(n.uses.keys, name) + 1) //nolint:gosec // G115: at most readseam.MaxPropCells
}

// cellTable returns the table of the build for reads at s. The caller holds the kept nodes.
//
// A token stays that of its name for the life of the store. That a name has none counts for one
// snapshot: a key made later stands on no node that s sees, for a write of the statement itself
// moves its snapshot. So the names without a token are asked for once at each snapshot.
func (r pagedRead) cellTable(s mvcc.Snapshot) (*cellTable, error) {
	own := &r.reads.own
	t := own.table
	if !t.absent || own.absentAt == s {
		return t, nil
	}
	var toks [readseam.MaxPropCells]uint32
	found := false
	for i, name := range t.names {
		if toks[i] = t.token(i); toks[i] != 0 {
			continue
		}
		tok, ok, err := r.propKey(name)
		if err != nil {
			return nil, err
		}
		if ok {
			toks[i], found = tok, true
		}
	}
	own.absentAt = s
	if found {
		r.reads.setTable(newCellTable(t.names, &toks))
	}
	return own.table, nil
}

// setTable makes t the table of the build, and of the plan when the build began with the one
// that the plan still has.
func (n *nodeReads) setTable(t *cellTable) {
	if n.uses != nil {
		n.uses.cells.CompareAndSwap(n.own.table, t)
	}
	n.own.table = t
}

// learn gives a position to the property name, which t, the table for reads at s, does not have:
// the plan did not tell of it, or the build knows no plan. It returns -1 when the table is full.
// The plan keeps a name with a token only, or one odd name after the other would be asked for by
// every execution.
func (r pagedRead) learn(t *cellTable, name string, s mvcc.Snapshot) (*cellTable, int, error) {
	at := len(t.names)
	if at == readseam.MaxPropCells {
		return t, -1, nil
	}
	tok, ok, err := r.propKey(name)
	if err != nil {
		return nil, -1, err
	}
	var toks [readseam.MaxPropCells]uint32
	for i := range t.names {
		toks[i] = t.token(i)
	}
	more := newCellTable(append(slices.Clip(t.names), name), &toks)
	if ok {
		toks[at] = tok
		more = newCellTable(more.names, &toks)
		r.reads.setTable(more)
	} else {
		r.reads.own.table, r.reads.own.absentAt = more, s
	}
	return more, at, nil
}

// propKey returns the token of the property name key, or false when no property has had that
// name.
func (r pagedRead) propKey(key string) (uint32, bool, error) {
	r.countRead(readKeyName)
	tok, ok, err := r.ps.PagedTokens().Lookup(r.ctx, record.TokenPropKey, key)
	if err != nil {
		return 0, false, fmt.Errorf("cypher: resolve property key %q: %w", key, err)
	}
	return tok, ok, nil
}

// property returns the entry of property key of the node that pc, the cursor of k, is on, and
// whether the node holds it. Its bytes are valid until pc moves. bound is as in
// [cellTable.position]. Without a kept node the block is searched.
func (r pagedRead) property(pc *kernel.PropertyCursor, k *keptNode, key string, bound uint8) (record.PropEntry, bool, error) {
	if k == nil || !k.held {
		return r.searchProperty(pc, key)
	}
	t, err := r.cellTable(k.snap)
	if err != nil {
		return record.PropEntry{}, false, err
	}
	at := t.position(key, bound)
	if at < 0 {
		if t, at, err = r.learn(t, key, k.snap); err != nil {
			return record.PropEntry{}, false, err
		}
	}
	block, whole := propBlock(pc)
	if at < 0 || !whole {
		return r.searchProperty(pc, key)
	}
	rank := int(t.rank[at])
	if rank < 0 {
		return record.PropEntry{}, false, nil
	}
	if !k.cells.Looks(t.keys) {
		k.cells.Begin(t.keys)
		r.countRead(readPropPass)
	}
	return cellEntry(block, &k.cells, rank)
}

// cellEntry returns the entry of the property c.Keys[rank] in block, going on with the pass of c
// when it has not come that far, and whether block holds the property.
func cellEntry(block []byte, c *readseam.PropCells, rank int) (record.PropEntry, bool, error) {
	if rank >= int(c.Done) {
		if err := walkProps(block, c, rank); err != nil {
			return record.PropEntry{}, false, err
		}
	}
	at := c.At[rank]
	if at == 0 {
		return record.PropEntry{}, false, nil
	}
	return record.FindProp(block[at-1:], c.Keys[rank]) // the first entry of what it is given
}

// searchProperty is [pagedRead.property] by a search of the block.
func (r pagedRead) searchProperty(pc *kernel.PropertyCursor, key string) (record.PropEntry, bool, error) {
	tok, ok, err := r.propKey(key)
	if err != nil || !ok {
		return record.PropEntry{}, false, err
	}
	r.countRead(readPropSearch)
	found, err := pc.Find(tok)
	if err != nil || !found {
		return record.PropEntry{}, false, err
	}
	return pc.Entry(), true, nil
}
