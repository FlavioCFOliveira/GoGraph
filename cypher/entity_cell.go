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
// A cell is valid only until the next Next: the projection rewrites it.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/edgepropseam"
)

// entityCell is one RETURN column's current entity. It implements expr.Value so
// it can travel in a row; it never leaves the Result unboxed except through
// [Entity].
type entityCell struct {
	g *lpg.ReadView[string, float64]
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
	if _, resolved := c.g.AdjList().Mapper().Resolve(graph.NodeID(iv)); !resolved {
		return v
	}
	c.rel, c.id = false, uint64(iv)
	return c
}

// setRel points the cell at a relationship resolved by the projection.
func (c *entityCell) setRel(id, start, end uint64, typ, propSrc, propDst string, resolved bool) *entityCell {
	c.rel, c.id, c.start, c.end, c.typ = true, id, start, end, typ
	c.propSrc, c.propDst, c.resolved = propSrc, propDst, resolved
	return c
}

// box returns the eager value the projection used to emit.
func (c *entityCell) box() expr.Value {
	if !c.rel {
		id := graph.NodeID(c.id)
		return expr.NodeValue{ID: c.id, Labels: c.g.NodeLabelsByID(id), Properties: nodePropsToExprMap(c.g, id)}
	}
	var props expr.MapValue
	if c.resolved {
		props = buildEdgeProps(c.g, c.propSrc, c.propDst, c.id, false, nil)
	}
	return expr.RelationshipValue{ID: c.id, StartID: c.start, EndID: c.end, Type: c.typ, Properties: props}
}

// Kind implements expr.Value.
func (c *entityCell) Kind() expr.Kind {
	if c.rel {
		return expr.KindRelationship
	}
	return expr.KindNode
}

// Equal implements expr.Value on entity identity, like the boxed forms.
func (c *entityCell) Equal(other expr.Value) expr.Value { return c.box().Equal(other) }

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
func (e Entity) Labels() []string {
	if e.c.rel {
		return nil
	}
	labels := e.c.g.NodeLabelsByID(graph.NodeID(e.c.id))
	for _, l := range labels {
		e.c.charge(int64(len(l)))
	}
	return labels
}

// Properties calls visit for every property of the entity, with the value as
// stored. A relationship may visit a key more than once; the last visit wins,
// as it does in RelationshipValue.Properties. Convert a value with
// [PropertyToValue] to obtain what the boxed form holds.
func (e Entity) Properties(visit func(key string, v lpg.PropertyValue)) {
	c := e.c
	sized := func(key string, v lpg.PropertyValue) {
		c.charge(int64(len(key)) + estimatePropertySize(v))
		visit(key, v)
	}
	if !c.rel {
		c.g.NodePropertiesByIDFunc(graph.NodeID(c.id), sized)
		return
	}
	if c.resolved {
		forEachRelProperty(c.g, c.propSrc, c.propDst, c.id, sized)
	}
}

// PropertyToValue converts a stored property value to the Cypher value the
// engine reports for it: what [Entity.Properties] visits, as NodeValue and
// RelationshipValue properties hold it.
func PropertyToValue(v lpg.PropertyValue) expr.Value { return lpgPropToExpr(v) }

// estimatePropertySize is [estimateValueSize] of [lpgPropToExpr](v), computed
// without converting v.
func estimatePropertySize(v lpg.PropertyValue) int64 {
	switch v.Kind() {
	case lpg.PropString:
		if s, ok := v.String(); ok {
			return perValueOverhead + int64(len(s))
		}
	case lpg.PropList:
		if elems, ok := v.List(); ok {
			total := perValueOverhead
			for _, el := range elems {
				total += estimatePropertySize(el)
			}
			return total
		}
	}
	return perValueOverhead
}

// forEachRelProperty visits the properties of the relationship with handle
// between stKey and enKey along the routing [buildEdgeProps] applies: the bound
// edge's own slot when a slot carries its handle, the per-pair store otherwise.
func forEachRelProperty(g *lpg.ReadView[string, float64], stKey, enKey string, handle uint64, visit func(string, lpg.PropertyValue)) {
	if handle != 0 {
		m := g.AdjList().Mapper()
		srcID, ok1 := m.Lookup(stKey)
		dstID, ok2 := m.Lookup(enKey)
		if ok1 && ok2 && edgepropseam.ForEachEdgePropertyByHandle(g, srcID, dstID, handle, visit) {
			return
		}
	}
	g.ForEachEdgeProperty(stKey, enKey, visit)
}
