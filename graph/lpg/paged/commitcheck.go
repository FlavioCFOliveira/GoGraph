package paged

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// commitcheck.go — the schema constraints at the commit of a transaction (rmp #4080).
//
// NOT NULL and property-type constraints hold for what a transaction leaves, not for what it
// passes through, so only its commit can check them. The record writers note what they write,
// and [Tx.CommitTS] checks it: every write path ends there, so none goes round the check.

// writtenSet is what a transaction wrote that a constraint can refuse.
type writtenSet struct {
	// gen is the generation of the constraint catalogue when the transaction started.
	gen         uint64
	nodes, rels idList
}

// reset prepares w for a transaction that starts at catalogue generation gen.
func (w *writtenSet) reset(gen uint64) {
	w.gen = gen
	w.nodes.ids, w.rels.ids = w.nodes.ids[:0], w.rels.ids[:0]
}

// release empties w when the transaction ends, and drops lists too large to stay with the
// pooled working memory.
func (w *writtenSet) release() {
	w.reset(0)
	if (cap(w.nodes.ids)+cap(w.rels.ids))*8 > maxRetainedScratch {
		w.nodes.ids, w.rels.ids = nil, nil
	}
}

// idList is a list of ids in which some are repeated. It has at most about twice as many
// places as there are different ids, however often they are written.
type idList struct{ ids []uint64 }

// add notes id.
func (l *idList) add(id uint64) {
	n := len(l.ids)
	if n > 0 && l.ids[n-1] == id {
		return
	}
	if n == cap(l.ids) && n >= 1024 {
		l.sort()
		if len(l.ids) > n/2 {
			l.ids = slices.Grow(l.ids, n)
		}
	}
	l.ids = append(l.ids, id)
}

// sort sorts the list and drops the repetitions.
func (l *idList) sort() {
	slices.Sort(l.ids)
	l.ids = slices.Compact(l.ids)
}

// checkConstraints checks what the transaction wrote against the constraints in force. A
// UNIQUE constraint added since the transaction started is applied first: the index
// maintenance of the earlier writes did not know it. Then every NOT NULL and property-type
// constraint is checked on the final state ([index.Constraints.CheckEntity]).
//
// It returns the first violation, an [index.ConstraintError], or a *mvcc.Conflict of a UNIQUE
// insert, which [Graph.Update] may wait out. A constraint that comes into force after it has
// run is not missed: its CREATE waits for this transaction to end and checks what it left
// ([Graph.CreateConstraint]).
func (t *Tx[N, W]) checkConstraints(ctx context.Context) error {
	c, w := t.g.c.Constraints, &t.written
	if !c.Any() || len(w.nodes.ids)+len(w.rels.ids) == 0 {
		return nil
	}
	w.nodes.sort()
	w.rels.sort()
	s := t.Snapshot()
	if c.Generation() != w.gen {
		for _, con := range c.Since(w.gen, nil) {
			if con.Kind != index.ConstraintUnique {
				continue
			}
			ids := w.nodes.ids
			if con.Entity == index.EntityRel {
				ids = w.rels.ids
			}
			for _, id := range ids {
				v, has, err := t.constrainedValue(ctx, s, con, id)
				if err == nil && has {
					err = t.InsertUnique(ctx, con, v, id)
				}
				if err != nil {
					return err
				}
			}
		}
	}
	if !c.AnyChecked() {
		return nil
	}
	for _, id := range w.nodes.ids {
		if err := c.CheckEntity(ctx, index.EntityNode, id, s); err != nil {
			return t.withKeys(ctx, err)
		}
	}
	for _, id := range w.rels.ids {
		if err := c.CheckEntity(ctx, index.EntityRel, id, s); err != nil {
			return err
		}
	}
	return nil
}

// constrainedValue returns the value of con's property on entity id at s when
// the entity carries con's token (label or relationship type); has is false
// otherwise.
func (t *Tx[N, W]) constrainedValue(ctx context.Context, s mvcc.Snapshot, con *index.Constraint, id uint64) (v value.PropertyValue, has bool, err error) {
	k := t.g.c.Kernel
	if con.Entity == index.EntityRel {
		rc := k.RelCursor()
		ok, err := rc.Single(ctx, s, id)
		carries := err == nil && ok && rc.Type() == con.Token
		rc.Close()
		if !carries {
			return v, false, err
		}
	} else {
		nc := k.NodeCursor()
		ok, err := nc.Single(ctx, s, id)
		var labels []uint32
		if err == nil && ok {
			labels, err = nc.Labels(nil)
		}
		nc.Close()
		if err != nil || !ok || !slices.Contains(labels, con.Token) {
			return v, false, err
		}
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	var exists bool
	if con.Entity == index.EntityRel {
		exists, err = pc.InitRel(ctx, s, id)
	} else {
		exists, err = pc.InitNode(ctx, s, id)
	}
	if err != nil || !exists {
		return v, false, err
	}
	found, err := pc.Find(con.PropKey)
	if err != nil || !found {
		return v, false, err
	}
	v, err = pc.Value()
	return v, err == nil, err
}

// withKeys gives a constraint violation of a node the keys of the nodes in it. The caller has
// just received err, and nobody else has it.
func (t *Tx[N, W]) withKeys(ctx context.Context, err error) error {
	var ce *index.ConstraintError
	if !errors.As(err, &ce) || ce.Constraint == nil || ce.Constraint.Entity != index.EntityNode {
		return err
	}
	ce.EntityKey = t.printKey(ctx, ce.EntityID)
	if ce.Reason == index.ReasonDuplicate {
		ce.HolderKey = t.printKey(ctx, ce.Holder)
	}
	return err
}

// printKey returns the key of node id for an error, cut when it is long, or "" for a node
// without one or whose key cannot be read: the violation is what the caller must hear of.
func (t *Tx[N, W]) printKey(ctx context.Context, id uint64) string {
	const most = 64
	key, ok, err := t.g.keys.KeyOf(ctx, id)
	if err != nil || !ok {
		return ""
	}
	s := fmt.Sprint(key)
	if len(s) > most {
		return fmt.Sprintf("%q... (%d bytes)", s[:most], len(s))
	}
	return fmt.Sprintf("%q", s)
}
