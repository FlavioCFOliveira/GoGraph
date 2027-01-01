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
// The filter stays above the scan. It believes the test about a node of which every comparison
// was TRUE, when these are the whole predicate, and does not decide it again. What the test
// cannot decide it leaves to the filter, with whatever error the predicate raises there.

import (
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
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
func operandOf(e *record.PropEntry) (o storedOperand, ok bool) {
	if e.Kind == record.KindString {
		o.isText = true
		o.text, ok = e.Text()
		return o, ok
	}
	o.scalar, ok = inlineScalar(e)
	return o, ok
}

// compareEntry is [compareStoredScalar] for the value of e, read where it lies. inline is false for a
// value of the kind of c that lies in a chain and must be read boxed. Two values of different kinds are
// undecided wherever the stored one lies.
func compareEntry(op string, e *record.PropEntry, c expr.Value) (keep, decided, inline bool) {
	switch c := c.(type) {
	case expr.IntegerValue:
		if e.Kind == record.KindInt64 {
			a, ok := e.Int64()
			return ok && cmpKeepOrdered(op, a, int64(c)), ok, ok
		}
	case expr.StringValue:
		if e.Kind == record.KindString {
			a, ok := e.Text()
			return ok && cmpKeepText(op, a, string(c)), ok, ok
		}
	case expr.FloatValue:
		if e.Kind == record.KindFloat64 {
			a, ok := e.Float64()
			return ok && cmpKeepOrdered(op, a, float64(c)), ok, ok
		}
	case expr.BoolValue:
		if e.Kind == record.KindBool {
			a, ok := e.Bool()
			return ok && cmpKeepOrdered(op, boolToInt64(a), boolToInt64(bool(c))), ok, ok
		}
	}
	return false, false, true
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

// holdsInline is [typedPred.holdsFor] for the value of e; ok is false for one that must be read boxed.
func (tp *typedPred) holdsInline(e *record.PropEntry) (verdict triState, ok bool) {
	if tp.kind != typedPredIn {
		keep, decided, inline := compareEntry(tp.op, e, tp.cv)
		return verdictOf(keep, decided), inline
	}
	o, ok := operandOf(e)
	if !ok {
		return triUndecided, false
	}
	return tp.holdsFor(&o), true
}

// holdsFor returns the verdict of tp, a comparison with a constant or an IN over constants,
// for the stored value o. `x IN list` is decided as a chain of `=`: TRUE for an equal element,
// else undecided when an element is, else FALSE.
func (tp *typedPred) holdsFor(o *storedOperand) triState {
	if tp.kind != typedPredIn {
		keep, decided := o.compare(tp.op, tp.cv)
		return verdictOf(keep, decided)
	}
	if tp.set != nil {
		if verdict, ok := tp.set.verdict(o); ok {
			return verdict
		}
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

// manyConstants is the length from which the constants of an IN are put in a [constSet].
const manyConstants = 9

// constSet holds the integers and the strings among the constants of an IN, so that a stored
// value need not be compared with each of them. It is read-only once it is made.
type constSet struct {
	ints map[int64]struct{}
	strs map[string]struct{}
	n    int // of the constants, of every kind and with those that are there twice
	// intCount and strCount count the constants of the two kinds in the same way.
	intCount, strCount int
}

// newConstSet returns the set of vals, or nil when they are few.
func newConstSet(vals []expr.Value) *constSet {
	if len(vals) < manyConstants {
		return nil
	}
	s := &constSet{n: len(vals)}
	for _, v := range vals {
		switch c := v.(type) {
		case expr.IntegerValue:
			if s.ints == nil {
				s.ints = make(map[int64]struct{}, len(vals))
			}
			s.ints[int64(c)] = struct{}{}
			s.intCount++
		case expr.StringValue:
			if s.strs == nil {
				s.strs = make(map[string]struct{}, len(vals))
			}
			s.strs[string(c)] = struct{}{}
			s.strCount++
		}
	}
	return s
}

// verdict is the verdict of the comparisons of o with each constant ([typedPred.holdsFor]); ok is
// false for a value that is neither an integer nor a string.
func (s *constSet) verdict(o *storedOperand) (_ triState, ok bool) {
	var found bool
	var same int // constants of the kind of o; one of another kind is undecided
	if o.isText {
		_, found = s.strs[string(o.text)]
		same = s.strCount
	} else {
		i, isInt := o.scalar.Int64()
		if !isInt || o.scalar.Kind() != lpg.PropInt64 {
			return triUndecided, false
		}
		_, found = s.ints[i]
		same = s.intCount
	}
	switch {
	case found:
		return triTrue, true
	case same == s.n:
		return triFalse, true
	}
	return triUndecided, true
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
	e, _, err := r.findNodeProperty(pc, k, id, tp.prop, tp.key)
	if err != nil || e == nil {
		return triNull, err
	}
	verdict, err := tp.holdsForEntry(pc, e)
	if err != nil {
		return triNull, propertyReadError(tp.prop, id, err)
	}
	return verdict, nil
}

// holdsForEntry is [typedPred.holdsFor] for e, the entry that pc is on.
func (tp *typedPred) holdsForEntry(pc *kernel.PropertyCursor, e *record.PropEntry) (triState, error) {
	if verdict, ok := tp.holdsInline(e); ok {
		return verdict, nil
	}
	pv, err := pc.Value()
	if err != nil {
		return triNull, err
	}
	return tp.holdsFor(&storedOperand{scalar: lpg.ScalarOf(pv)}), nil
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
			if verdict, ok := tp.holdsInline(&e); ok {
				return verdict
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

// bindKeys gives the leaves of tp that compare with constants the positions of their properties
// in the tables of reads.
func (tp *typedPred) bindKeys(reads *nodeReads) {
	if tp.comparesConstants() {
		tp.key = reads.bindKey(tp.prop)
	}
	for i := range tp.kids {
		tp.kids[i].bindKeys(reads)
	}
}

// scanTest is the [nodeseam.Test] of the comparisons with constants in the filter over a scan.
type scanTest struct {
	leaves []*typedPred // of the predicate of the filter
	keys   []string     // the properties of leaves, each once
	key    []uint8      // the index in keys, for each leaf
	ps     exec.PagedSource
	reads  *nodeReads // of the build; nil for none

	// whole is that leaves are the whole predicate. holds is then set when every one of them is
	// TRUE for the node looked at last, and taken back by the filter, which gets the row of that
	// node next: a scan emits it at once, and nothing lies between the two ([scanTest.decided]).
	whole, holds bool
	// asked is that the scan has asked about a node since its initialisation. writes is what
	// [nodeReads.writesNow] gave then, and counted that it knew.
	asked, counted bool
	writes         uint64

	at  readseam.PropPlace // in the block of the node looked at
	ent record.PropEntry   // the property looked at, in that block
}

var _ nodeseam.Test = (*scanTest)(nil)

// newScanTest returns the test of the filter of rp over a scan of one node, whose id is column
// 0 of the row, or nil when there is nothing to test. The whole predicate must be a comparison
// with constants or a conjunction of those, in which label tests may stand too: these can
// raise no error, and the filter decides them for each row that the scan lets through.
func newScanTest(rp *rowTypedPredicate) *scanTest {
	t := &scanTest{ps: rp.ps, reads: rp.reads, whole: true}
	add := func(tp *typedPred) bool {
		if tp.col != 0 || tp.rel {
			return false
		}
		if !tp.comparesConstants() {
			t.whole = false
			return tp.kind == typedPredLabel
		}
		at := slices.Index(t.keys, tp.prop)
		if at < 0 {
			if at = len(t.keys); at == math.MaxUint8 {
				t.whole = false
				return true
			}
			t.keys = append(t.keys, tp.prop)
		}
		t.leaves, t.key = append(t.leaves, tp), append(t.key, uint8(at))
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
	t.asked, t.holds = false, false
	return t.keys
}

// Rejects implements [nodeseam.Test]: one comparison that is FALSE or NULL drops the row.
func (t *scanTest) Rejects(v *nodeseam.Version, toks []uint32) bool {
	if !t.asked {
		t.asked = true
		t.writes, t.counted = t.reads.writesNow()
	}
	t.at = readseam.PropPlace{}
	for i, tp := range t.leaves {
		verdict := triNull // of a property that the node does not hold
		if tok := toks[t.key[i]]; tok != 0 {
			found, err := findProp(v.Props, &t.at, tok, &t.ent)
			if err != nil {
				return false // the filter reads the node again and reports the damage
			}
			if found {
				var ok bool
				if verdict, ok = tp.holdsInline(&t.ent); !ok {
					return false // read boxed: the filter decides
				}
			}
		}
		switch verdict {
		case triUndecided:
			return false
		case triFalse, triNull:
			countNodeRead(t.ps, readNodeRejected)
			return true
		}
	}
	t.holds = t.whole && t.counted
	return false
}

// decided reports whether the test has found every comparison of the filter TRUE for the row that
// the filter has just got, as the filter itself would. The filter reads at the snapshot of the
// statement now, and the scan has read at that of its first row: a statement that has written
// since decides again.
func (t *scanTest) decided() bool {
	if t == nil || !t.holds {
		return false
	}
	t.holds = false
	writes, _ := t.reads.writesNow()
	return writes == t.writes
}

// writesNow counts what has moved the snapshot of the statement. known is false for a source of
// which only an answer tells.
func (n *nodeReads) writesNow() (count uint64, known bool) {
	switch {
	case n == nil:
		return 0, false
	case n.own.fixed:
		return 0, true
	}
	if src, ok := n.ps.(*pagedStmtSource); ok {
		return src.writes.Load(), true
	}
	if src, ok := n.ps.(*treeSource); ok {
		return src.uses.Load(), true
	}
	return 0, false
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
		rp.scan = t
	}
}
