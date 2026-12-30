package cypher

// entity_cell.go — lazy entity cells of a streamed Result (rmp #1825).
//
// The RETURN projection of a streamed read does not box a node or a
// relationship into expr.NodeValue / expr.RelationshipValue. It writes the
// entity's identity into a per-column cell, reused row after row, and emits a
// pointer to it. The cell reads the entity's labels, type and properties from the
// statement's pinned snapshot only when they are asked for:
//
//   - by default the Result boxes every cell of a row in Next, BEFORE it
//     validates the snapshot, so its rows are exactly what they were before;
//   - a consumer that opted in with [Result.ReadEntitiesDirectly] (the Bolt
//     server) reads the cells through [Result.EntityAt] and encodes them straight
//     from the snapshot, then calls [Result.CheckRow] before it uses the row, so
//     the per-row box and its maps are never built.
//
// A cell is valid only until the next Next: the projection rewrites it. So no operator that
// compares, hashes or keeps a row may stand between the projection and the Result; the plan
// builder gives cells only to a projection for which that holds ([buildPlanEngine], rmp #4098).

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// entityCell is one RETURN column's current entity. It implements expr.Value so
// it can travel in a row; it never leaves the Result unboxed except through
// [Entity].
type entityCell struct {
	g *lpg.ReadView[string, float64]
	// reads are the node reads of the build, and bound is that an integer in the column
	// is known to name a node ([nodeReads.bindsNode]).
	reads *nodeReads
	bound bool
	// rel is false for a node.
	rel bool
	// id is the node id, or the relationship handle.
	id uint64
	// start and end are the relationship's storage endpoints.
	start, end uint64
	// typ is the relationship type the eager projection would report.
	typ string
	// propSrc and propDst are the storage pair whose properties the
	// relationship reads; resolved is false when its endpoints did not resolve,
	// in which case it has no properties, as in the eager projection.
	propSrc, propDst string
	resolved         bool
	// labels are those of node id at labelSnap, read together with its properties by
	// [entityCell.visitNode] and not yet given out; labelled is that they are there.
	labels    []string
	labelSnap mvcc.Snapshot
	labelled  bool
	// bytes, when non-nil, accumulates the estimated size of what a direct
	// reader read, for the Result's byte cap ([Result.CheckRow]).
	bytes *int64
}

// setNode points the cell at v when v is the id of a node the snapshot knows,
// and returns the cell; it returns v unchanged otherwise, exactly as
// [upgradeNodeIDToValue] does.
func (c *entityCell) setNode(v expr.Value) expr.Value {
	iv, ok := v.(expr.IntegerValue)
	if !ok || c.g == nil {
		return v
	}
	// The node must exist at the snapshot (task 3456).
	if iv < 0 || !c.bound && !c.reads.reader(pagedOf(c.g)).checkNode(uint64(iv)) {
		return v
	}
	c.rel, c.id, c.labels, c.labelled = false, uint64(iv), nil, false
	return c
}

// setRel points the cell at a relationship resolved by the projection.
//
// On the paged engine id is the relationship-record id (D6b): the stored
// endpoints and the type are read from the record, so the projection's
// orientation and type recovery is not needed, and resolved reports whether
// the record exists at the snapshot. A record that does not exist keeps the
// projection's values and has no properties, as in the eager projection.
func (c *entityCell) setRel(id, start, end uint64, typ, propSrc, propDst string, resolved bool) *entityCell {
	c.rel, c.id, c.start, c.end, c.typ = true, id, start, end, typ
	c.propSrc, c.propDst, c.resolved = propSrc, propDst, resolved
	if ps := pagedOf(c.g); ps != nil {
		r := pagedReader(ps)
		rv, ok, err := r.rel(id, propsNone, nil)
		if err != nil {
			_ = r.fail(err) // recorded on the view, which fails the statement
		}
		c.resolved = err == nil && ok
		if c.resolved {
			c.start, c.end = rv.StartID, rv.EndID
			if rv.Type != "" {
				c.typ = rv.Type
			}
		}
	}
	return c
}

// box returns the eager value the projection used to emit.
func (c *entityCell) box() expr.Value {
	ps := pagedOf(c.g)
	return c.pagedBox(ps)
}

// Kind implements expr.Value.
func (c *entityCell) Kind() expr.Kind {
	if c.rel {
		return expr.KindRelationship
	}
	return expr.KindNode
}

// Equal implements expr.Value on entity identity, like the boxed forms.
func (c *entityCell) Equal(other expr.Value) expr.Value {
	if o, ok := other.(*entityCell); ok {
		other = o.box()
	}
	return c.box().Equal(other)
}

// Hash implements expr.Value, matching the boxed forms.
func (c *entityCell) Hash() uint64 { return c.id ^ (c.id >> 32) }

// String implements expr.Value, matching the boxed forms.
func (c *entityCell) String() string {
	if c.rel {
		return fmt.Sprintf("-[rel#%d:%s]->", c.id, c.typ)
	}
	return fmt.Sprintf("(node#%d)", c.id)
}

// charge adds n to the direct reader's size estimate.
func (c *entityCell) charge(n int64) {
	if c.bytes != nil {
		*c.bytes += n
	}
}

// Entity is a node or relationship in the current row of a streamed Result,
// read from the Result's snapshot when its accessors are called. It is valid
// until the Result's next call to Next. Obtain one with [Result.EntityAt].
//
// Entity is NOT safe for concurrent use.
type Entity struct{ c *entityCell }

// IsRelationship reports whether e is a relationship; otherwise it is a node.
func (e Entity) IsRelationship() bool { return e.c.rel }

// ID returns the node id or the relationship handle, as NodeValue.ID and
// RelationshipValue.ID report them.
func (e Entity) ID() uint64 { return e.c.id }

// StartID returns a relationship's start node id; zero for a node.
func (e Entity) StartID() uint64 { return e.c.start }

// EndID returns a relationship's end node id; zero for a node.
func (e Entity) EndID() uint64 { return e.c.end }

// Type returns a relationship's type; "" for a node.
func (e Entity) Type() string { return e.c.typ }

// Labels returns a node's labels, in the order NodeValue.Labels reports them;
// nil for a relationship.
//
// On the paged engine a read failure is recorded on the statement's view,
// which fails the statement, and nil is returned.
func (e Entity) Labels() []string {
	if e.c.rel {
		return nil
	}
	ps := pagedOf(e.c.g)
	labels := e.c.labels
	if e.c.labelled && e.c.labelSnap == ps.PagedSnapshot() {
		e.c.labels, e.c.labelled = nil, false // the caller owns them now
	} else {
		r := e.c.reads.reader(ps)
		nv, _, err := r.node(e.c.id, true, propsNone, nil)
		if err != nil {
			_ = r.fail(err) // recorded on the view, which fails the statement
			return nil
		}
		labels = nv.Labels
	}
	for _, l := range labels {
		e.c.charge(int64(len(l)))
	}
	return labels
}

// Properties calls visit for every property of the entity, with the value as
// stored. A relationship may visit a key more than once; the last visit wins,
// as it does in RelationshipValue.Properties. Convert a value with
// [PropertyToValue] to obtain what the boxed form holds.
//
// The error is a storage read failure of the paged engine (I/O, corruption,
// cancellation, a revoked snapshot), wrapped; it is also recorded on the
// statement's view, which fails the statement and forbids its transaction's
// commit. The properties visited before it are not a complete map. On the
// old engine Properties never fails.
func (e Entity) Properties(visit func(key string, v lpg.PropertyValue)) error {
	c := e.c
	sized := func(key string, v lpg.PropertyValue) {
		c.charge(int64(len(key)) + streamedPropertySize(v))
		visit(key, v)
	}
	ps := pagedOf(c.g)
	if c.rel && !c.resolved {
		return nil
	}
	var err error
	if c.rel {
		err = c.visitRel(ps, sized)
	} else {
		err = c.visitNode(ps, sized)
	}
	if err != nil {
		ps.PagedReadFailed(err)
		return storeerr.Map(err)
	}
	return nil
}

// pagedBox is [entityCell.box] on the paged engine: the whole node, or the
// relationship's record with its properties; an entity absent at the
// snapshot boxes as the eager projection does.
func (c *entityCell) pagedBox(ps exec.PagedSource) expr.Value {
	if !c.rel {
		return c.reads.reader(ps).nodeValue(graph.NodeID(c.id))
	}
	if !c.resolved {
		return expr.RelationshipValue{ID: c.id, StartID: c.start, EndID: c.end, Type: c.typ}
	}
	r := pagedReader(ps)
	rv, ok, err := r.rel(c.id, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
	}
	if err != nil || !ok {
		return expr.RelationshipValue{ID: c.id, StartID: c.start, EndID: c.end, Type: c.typ}
	}
	return rv
}

// visitRel calls visit with every property of the relationship of the cell at ps's
// snapshot, with the value as stored. One absent at the snapshot has none.
func (c *entityCell) visitRel(ps exec.PagedSource, visit func(string, lpg.PropertyValue)) error {
	ctx := pagedReadContext(ps)
	pc := ps.PagedKernel().PropertyCursor()
	defer pc.Close()
	exists, err := pc.InitRel(ctx, ps.PagedSnapshot(), c.id)
	if err != nil {
		return fmt.Errorf("cypher: paged properties of entity %d: %w", c.id, err)
	}
	if !exists {
		return nil
	}
	return pagedVisitCursor(ctx, ps.PagedTokens(), pc, c.id, visit)
}

// visitNode is [entityCell.visitRel] for a node. Whoever reads the properties of a node
// directly asks for its labels too, so unless the properties are at hand ([nodeReads]) one
// read serves both.
func (c *entityCell) visitNode(ps exec.PagedSource, visit func(string, lpg.PropertyValue)) error {
	r := c.reads.reader(ps)
	pc, k := r.propertyCursor()
	defer r.doneWith(pc, k)
	s := ps.PagedSnapshot()
	if r.answers(k, c.id, s) && !k.walked {
		k.walked = true
		if !k.exists {
			return nil
		}
		return pagedVisitCursor(r.ctx, ps.PagedTokens(), pc, c.id, visit)
	}
	k.drop()
	nc := ps.PagedKernel().NodeCursor()
	defer nc.Close()
	r.countRead(readWholeNode)
	exists, err := nc.Single(r.ctx, s, c.id)
	if err != nil {
		return fmt.Errorf("cypher: paged properties of entity %d: %w", c.id, err)
	}
	if !exists {
		return nil
	}
	if c.labels, err = r.labelNames(nc); err != nil {
		return err
	}
	c.labelled, c.labelSnap = true, s
	if err := nc.Properties(pc); err != nil {
		return fmt.Errorf("cypher: paged properties of entity %d: %w", c.id, err)
	}
	k.hold(c.id, s, true, true)
	return pagedVisitCursor(r.ctx, ps.PagedTokens(), pc, c.id, visit)
}

// pagedVisitCursor visits every property pc is positioned on, resolving each
// key token to its name; a token without a name is skipped, as the
// materialisers skip it.
func pagedVisitCursor(ctx context.Context, ts *record.TokenStore, pc *kernel.PropertyCursor, id uint64, visit func(string, lpg.PropertyValue)) error {
	for pc.Next() {
		name, ok, err := ts.Resolve(ctx, record.TokenPropKey, pc.Key())
		if err != nil {
			return fmt.Errorf("cypher: resolve property key token %d: %w", pc.Key(), err)
		}
		if !ok {
			continue
		}
		pv, err := pc.Value()
		if err != nil {
			return fmt.Errorf("cypher: paged property %q of entity %d: %w", name, id, err)
		}
		visit(name, pv)
	}
	if err := pc.Err(); err != nil {
		return fmt.Errorf("cypher: paged properties of entity %d: %w", id, err)
	}
	return nil
}

// PropertyToValue converts a stored property value to the Cypher value the
// engine reports for it: what [Entity.Properties] visits, as NodeValue and
// RelationshipValue properties hold it.
func PropertyToValue(v lpg.PropertyValue) expr.Value { return lpgPropToExpr(v) }

// streamedPropertySize is [streamedValueSize] of [lpgPropToExpr](v), computed without
// converting v.
func streamedPropertySize(v lpg.PropertyValue) int64 {
	switch v.Kind() {
	case lpg.PropString:
		if s, ok := v.String(); ok {
			return perValueOverhead + int64(len(s))
		}
	case lpg.PropList:
		if elems, ok := v.List(); ok {
			total := perValueOverhead
			for _, el := range elems {
				total += streamedPropertySize(el)
			}
			return total
		}
	}
	return perValueOverhead
}
