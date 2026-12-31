package cypher

// typed_constants.go — comparisons of a stored property with constants, on the bytes of the
// store (rmp #4217), and the part of a filter that the scan below it decides (rmp #4218).
//
// # No copy of a string
//
// The bytes of a stored string lie in private memory of the cursor that read the node, or of
// the chunk that a scan filled, and stay there during the comparison. They are compared where
// they are. A [storedOperand] holds them and never leaves the predicate; a value that does is
// decoded elsewhere ([inlineScalar]).
//
// # The test in the scan
//
// A scan holds the version of its node in memory. A filter above it that compares properties of
// that node with constants had the scan copy the version, box the id and emit a row, and then
// searched for the node, its snapshot and the name of each property again, for each row. A
// [scanTest] gives the comparisons to the scan, which decides them before it does any of that.
//
// The filter stays above the scan and decides each row that comes through. So the test may only
// reject, and it does so only when a comparison is certain not to be TRUE. What it cannot
// decide it leaves to the filter, with whatever error the predicate raises there.

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// storedOperand is a stored property value as a comparison with a constant reads it: the bytes
// of a string, or another scalar.
type storedOperand struct {
	text   []byte // aliases the memory of the entry
	isText bool
	scalar lpg.PropertyScalar
}

// operandOf returns the operand of an inline entry; ok is false for a value that must be read
// boxed ([inlineScalar]).
func operandOf(e record.PropEntry) (o storedOperand, ok bool) {
	if e.Kind == record.KindString {
		o.isText = true
		o.text, ok = e.Text()
		return o, ok
	}
	o.scalar, ok = inlineScalar(e)
	return o, ok
}

// compare is [compareStoredScalar] for o.
func (o *storedOperand) compare(op string, c expr.Value) (keep, decided bool) {
	if !o.isText {
		return compareStoredScalar(op, o.scalar, c)
	}
	s, isString := c.(expr.StringValue)
	if !isString {
		return false, false
	}
	return cmpKeepText(op, o.text, string(s)), true
}

// cmpKeepText is [cmpKeepOrdered], or the test of a prefix, for the bytes of a string. The
// conversions in it copy nothing: the compiler sees that the string is only compared.
func cmpKeepText(op string, a []byte, b string) bool {
	switch op {
	case "<":
		return string(a) < b
	case "<=":
		return string(a) <= b
	case ">":
		return string(a) > b
	case ">=":
		return string(a) >= b
	case "=":
		return string(a) == b
	case "<>":
		return string(a) != b
	case startsWithOp:
		return len(a) >= len(b) && string(a[:len(b)]) == b
	}
	return false
}

// holdsFor returns the verdict of tp, a comparison with a constant or an IN over constants,
// for the stored value o. `x IN list` is decided as a chain of `=`: TRUE for an equal element,
// else undecided when an element is, else FALSE.
func (tp *typedPred) holdsFor(o *storedOperand) triState {
	if tp.kind != typedPredIn {
		keep, decided := o.compare(tp.op, tp.cv)
		return verdictOf(keep, decided)
	}
	verdict := triFalse
	for _, c := range tp.vals {
		switch keep, decided := o.compare("=", c); {
		case !decided:
			verdict = triUndecided
		case keep:
			return triTrue
		}
	}
	return verdict
}

// verdictOf returns the truth value of a comparison of two values that are not null.
func verdictOf(keep, decided bool) triState {
	switch {
	case !decided:
		return triUndecided
	case keep:
		return triTrue
	}
	return triFalse
}

// comparesConstants reports whether tp is a leaf that [typedPred.holdsFor] decides.
func (tp *typedPred) comparesConstants() bool {
	return tp.kind == typedPredCompare || tp.kind == typedPredIn
}

// testNodeProperty returns the verdict of tp, which compares a property with constants, for node
// id. A property that is absent is NULL.
func (r pagedRead) testNodeProperty(id uint64, tp *typedPred) (triState, error) {
	pc, k := r.propertyCursor(id)
	defer r.doneWith(pc, k)
	e, found, _, err := r.findNodeProperty(pc, k, id, tp.prop, tp.cell)
	if err != nil || !found {
		return triNull, err
	}
	o, ok := operandOf(e)
	if !ok {
		pv, verr := propEntryValue(pc, e)
		if verr != nil {
			return triNull, propertyReadError(tp.prop, id, verr)
		}
		o = storedOperand{scalar: lpg.ScalarOf(pv)}
	}
	return tp.holdsFor(&o), nil
}

// test is [pagedRead.testNodeProperty] for a node that [rowEval.nodeID] returned, through the
// kept nodes of the build. After a failed read nothing is read.
func (c *rowEval) test(id graph.NodeID, tp *typedPred) triState {
	if c.err != nil {
		return triNull
	}
	verdict, err := c.rd.testNodeProperty(uint64(id), tp)
	if err != nil {
		c.err = c.rd.fail(err)
	}
	return verdict
}

// testChunk is [pagedRead.testNodeProperty] for node id of row row of src: on what the scan
// that filled src handed on with the row, and through reads when that is not known.
func (tp *typedPred) testChunk(src *exec.Chunk, row int, g *lpg.ReadView[string, float64], ps exec.PagedSource, reads *nodeReads, id graph.NodeID) triState {
	if ps == nil {
		sv, found := g.NodePropertyScalarByID(id, tp.prop)
		if !found {
			return triNull
		}
		return tp.holdsFor(&storedOperand{scalar: sv})
	}
	if tp.col == 0 && src.KeepsNodeProperties() {
		switch e, st := src.KeptNodeProperty(row, tp.prop, reads.snapshotNow(ps)); st {
		case exec.KeptAbsent:
			return triNull
		case exec.KeptValue:
			if o, ok := operandOf(e); ok {
				return tp.holdsFor(&o)
			}
		}
	}
	rd := reads.reader(ps)
	verdict, err := rd.testNodeProperty(uint64(id), tp)
	if err != nil {
		_ = rd.fail(err) // recorded on the view, which fails the statement
	}
	return verdict
}

// bindCells gives the leaves of tp that compare with constants the positions of their properties
// among the cells of reads.
func (tp *typedPred) bindCells(reads *nodeReads) {
	if tp.comparesConstants() {
		tp.cell = reads.bindCell(tp.prop)
	}
	for i := range tp.kids {
		tp.kids[i].bindCells(reads)
	}
}

// scanTest is the [nodeseam.Test] of the comparisons with constants in the filter over a scan.
//
// It looks for its properties in the one pass over the block that the kept node goes on with
// (node_cells.go), when the build keeps nodes; so it uses the table of the build then.
type scanTest struct {
	leaves []*typedPred // of the predicate of the filter
	keys   []string     // the properties of leaves, each once
	key    []uint8      // the index in keys, for each leaf
	ps     exec.PagedSource
	reads  *nodeReads // of the build; nil for none

	// table is what the test looks for in this initialisation of the scan, and rank the place of
	// each of keys in it, -1 for a name without a token. shared is the table of the build, nil
	// for none, and own the last one that the test made for itself.
	table, shared, own *cellTable
	rank               [readseam.MaxPropCells]int8
	cells              readseam.PropCells // of the node looked at last
}

var _ nodeseam.Test = (*scanTest)(nil)

// newScanTest returns the test of the filter of rp over a scan of one node, whose id is column
// 0 of the row, or nil when there is nothing to test. The whole predicate must be a comparison
// with constants or a conjunction of those, in which label tests may stand too: these can
// raise no error, and the filter decides them for each row that the scan lets through. A
// comparison of one property more than the test can look for is left to the filter.
func newScanTest(rp *rowTypedPredicate) *scanTest {
	t := &scanTest{ps: rp.ps, reads: rp.reads}
	add := func(tp *typedPred) bool {
		if tp.col != 0 {
			return false
		}
		if !tp.comparesConstants() {
			return tp.kind == typedPredLabel
		}
		at := slices.Index(t.keys, tp.prop)
		if at < 0 {
			if at = len(t.keys); at == readseam.MaxPropCells {
				return true
			}
			t.keys = append(t.keys, tp.prop)
		}
		t.leaves, t.key = append(t.leaves, tp), append(t.key, uint8(at)) //nolint:gosec // G115: below readseam.MaxPropCells
		return true
	}
	if rp.tp.kind != typedPredAnd {
		if !add(&rp.tp) {
			return nil
		}
	} else {
		for i := range rp.tp.kids {
			if !add(&rp.tp.kids[i]) {
				return nil
			}
		}
	}
	if len(t.leaves) == 0 {
		return nil
	}
	return t
}

// Keys implements [nodeseam.Test]. The scan asks at each initialisation, before the first node.
func (t *scanTest) Keys() []string {
	t.table, t.shared = nil, t.reads.askedTable()
	return t.keys
}

// askedTable returns the table of the build with the tokens that its names have now, or nil when
// the build keeps no nodes or the tokens cannot be read, which the next reader of a property
// finds out. A nil receiver has none.
func (n *nodeReads) askedTable() *cellTable {
	if n == nil {
		return nil
	}
	ks := n.idle.Swap(nil)
	if ks == nil {
		return nil
	}
	defer n.idle.Store(ks)
	if !ks.table.absent {
		return ks.table
	}
	r := n.reader(n.ps)
	s, ok := n.current()
	if !ok {
		s = r.snapshot(true)
	}
	t, err := r.cellTable(s)
	if err != nil {
		return nil
	}
	return t
}

// look chooses the table for toks, the tokens of t.keys: the shared one when it has them all.
func (t *scanTest) look(toks []uint32) {
	if t.table = t.shared; t.table == nil || !t.finds(toks) {
		if t.table = t.own; t.table == nil || !t.finds(toks) {
			var by [readseam.MaxPropCells]uint32
			copy(by[:], toks)
			t.own = newCellTable(t.keys, &by)
			t.table = t.own
			t.finds(toks)
		}
	}
}

// finds sets the ranks of t.keys in t.table, and reports whether it has the tokens toks for them.
func (t *scanTest) finds(toks []uint32) bool {
	for i, name := range t.keys {
		at := t.table.position(name, 0)
		if at < 0 || t.table.token(at) != toks[i] {
			return false
		}
		t.rank[i] = t.table.rank[at]
	}
	return true
}

// Rejects implements [nodeseam.Test]: one comparison that is FALSE or NULL drops the row.
func (t *scanTest) Rejects(v *nodeseam.Version, toks []uint32) bool {
	if t.table == nil {
		t.look(toks)
	}
	t.cells.Begin(t.table.keys)
	countNodeRead(t.ps, readPropPass)
	for i, tp := range t.leaves {
		verdict := triNull // of a property that the node does not hold
		if rank := t.rank[t.key[i]]; rank >= 0 {
			e, found, err := cellEntry(v.Props, &t.cells, int(rank))
			if err != nil {
				return false // the filter reads the node again and reports the damage
			}
			if found {
				o, ok := operandOf(e)
				if !ok {
					break // read boxed: the filter decides
				}
				verdict = tp.holdsFor(&o)
			}
		}
		if verdict == triUndecided {
			break
		}
		if verdict != triTrue {
			countNodeRead(t.ps, readNodeRejected)
			return true
		}
	}
	v.Cells = &t.cells
	return false
}

// testInScan gives the scan child the comparisons of rp, the predicate of the filter over it. It
// does nothing for another operator, or for a nil rp, a predicate without a typed form.
func testInScan(child exec.Operator, rp *rowTypedPredicate, bopts *buildOpts) {
	if rp == nil || bopts != nil && bopts.keptNodesDisabled {
		return
	}
	scan, ok := exec.UnwrapProfiled(child).(*exec.PagedNodeScan)
	if !ok {
		return
	}
	if t := newScanTest(rp); t != nil {
		nodeseam.SetTest(scan, t)
	}
}
