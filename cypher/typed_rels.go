package cypher

// typed_rels.go — comparisons of a property of a relationship with constants, without the value of
// the relationship (rmp #4235).
//
// `WHERE r.since = 9` built, for each row, a relationship with a map of the properties that the
// expression names, to read one of them. The comparison now finds the property in the record of the
// relationship and is decided on the bytes there, like that of a node (typed_constants.go).
//
// A row that the boxed path would not bind to the relationship of the store is undecided: a null, a
// value that a projection has made, and a relationship that is not there at the snapshot, which the
// statement may have deleted itself.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

// scratchRel is the relationship that the leaves of a predicate read of one row. Its cursor goes
// back to the kernel with the row.
type scratchRel struct {
	pc           kernel.PropertyCursor
	id           uint64
	open, exists bool
}

// closeRel ends the reads of a row.
func (sc *typedScratch) closeRel() {
	if sc.rel.open {
		sc.rel.pc.Close()
		sc.rel = scratchRel{}
	}
}

// testRel returns the verdict of tp, a comparison of a property of a relationship with constants.
func (c *rowEval) testRel(tp *typedPred) triState {
	id, ok := c.relID(&c.vars[tp.walkIdx])
	if !ok || c.sc == nil {
		return triUndecided
	}
	if c.err != nil {
		return triNull
	}
	verdict, err := c.rd.testRelProperty(id, tp, c.sc)
	if err != nil {
		c.err = c.rd.fail(fmt.Errorf("cypher: paged property %q of relationship %d: %w", tp.prop, id, err))
		return triNull
	}
	return verdict
}

// relID returns the relationship in the row that [populateRowCtx] would read of the store for b.
func (c *rowEval) relID(b *boundVar) (uint64, bool) {
	if b.kind&bindEntityKinds != bindEdge || c.rp.bp.gated && b.kind&bindScalarUsed == 0 {
		return 0, false
	}
	at := b.meta.edge.edgeCol
	if at != b.col || at >= len(c.row) {
		return 0, false
	}
	id, ok := c.row[at].(expr.IntegerValue)
	return uint64(id), ok && id >= 0
}

// testRelProperty is [pagedRead.testNodeProperty] for relationship id, read into sc.
func (r pagedRead) testRelProperty(id uint64, tp *typedPred, sc *typedScratch) (triState, error) {
	k := &sc.rel
	if !k.open || k.id != id {
		if !k.open {
			k.pc, k.open = *r.ps.PagedKernel().PropertyCursor(), true
		}
		var err error
		if k.exists, err = k.pc.InitRel(r.ctx, r.ps.PagedSnapshot(), id); err != nil {
			return triNull, err
		}
		k.id = id
	}
	if !k.exists {
		return triUndecided, nil
	}
	tok := &sc.leaves[tp.leaf].token
	if *tok == 0 {
		found, ok, err := r.propKey(tp.prop)
		if err != nil || !ok {
			return triNull, err // no relationship has the property
		}
		*tok = found // it stays that of the name
	}
	e, err := propFound(&k.pc, *tok)
	if err != nil || e == nil {
		return triNull, err
	}
	return tp.holdsForEntry(&k.pc, e)
}
