package paged

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeeditseam"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func init() {
	nodeeditseam.Register(func(ctx context.Context, tx any, id uint64, e *nodeeditseam.Edit) error {
		t, ok := tx.(interface {
			editNode(context.Context, uint64, *nodeeditseam.Edit) error
		})
		if !ok {
			return fmt.Errorf("%w: %T is not a paged transaction", ErrInvalidConfig, tx)
		}
		return t.editNode(ctx, id, e)
	}, func(g any) any {
		c, ok := g.(interface{ userKeyCodec() any })
		if !ok {
			return nil
		}
		return c.userKeyCodec()
	})
}

// userKeyCodec returns the codec of the user keys for [nodeeditseam.KeyCodec].
func (g *Graph[N, W]) userKeyCodec() any { return g.kcodec }

// editNode applies e to node id as one record version ([nodeeditseam.Apply]).
func (t *Tx[N, W]) editNode(ctx context.Context, id uint64, e *nodeeditseam.Edit) (err error) {
	defer t.endWrite(&err)
	for i := range e.SetProps {
		if err := t.validateProp(ctx, e.SetProps[i].Key, e.SetProps[i].Value); err != nil {
			return err
		}
	}
	if err := t.prepareWrite(ctx); err != nil {
		return err
	}
	ne := nodeEdit{op: opEdit}
	for _, l := range e.RemoveLabels {
		tok, ok, err := t.g.c.Tokens.Lookup(ctx, record.TokenLabel, l)
		if err != nil {
			return err
		}
		if ok { // a label without a token is on no node
			ne.removeLabels = append(ne.removeLabels, tok)
		}
	}
	if len(e.RemoveProps)+len(e.SetProps) > 0 {
		pe := PropEdit{Remove: e.RemoveProps, Set: t.scratch.lprops[:0]}
		for _, p := range e.SetProps {
			pe.Set = append(pe.Set, Property(p))
		}
		ne.list, err = t.propsEditOf(ctx, &pe)
		clear(pe.Set)
		t.scratch.lprops = pe.Set[:0]
		if err != nil {
			return err
		}
	}
	if len(e.AddLabels) > 0 {
		if ne.addLabels, err = t.labelTokens(ctx, e.AddLabels); err != nil {
			return err
		}
	}
	store := mvcc.StoreNodeProperties
	if e.LabelFirst {
		store = mvcc.StoreNodeLabels
	}
	changed, err := t.writeNode(ctx, id, store, &ne)
	if err != nil || !changed {
		return err
	}
	// The steps below use the scratch that the labels are in.
	kept := slices.Clone(t.scratch.newLbl)
	var added []uint32
	if !slices.Equal(t.scratch.oldLbl, t.scratch.newLbl) {
		oldL := slices.Clone(t.scratch.oldLbl)
		kept = slices.DeleteFunc(kept, func(l uint32) bool {
			_, had := slices.BinarySearch(oldL, l)
			if !had {
				added = append(added, l)
			}
			return !had
		})
		if err := t.relabelCounts(ctx, id); err != nil {
			return err
		}
	}
	// A value that is new under a label the node had, then every value under a new label: each
	// index entry once.
	if ne.list != nil {
		if err := t.indexEntity(ctx, index.EntityNode, id, kept, ne.list.set); err != nil {
			return err
		}
	}
	for _, l := range added {
		if err := t.g.c.Indexes.Labels().Add(ctx, &t.iw, l, id); err != nil {
			return err
		}
		if err := t.indexLabelAdded(ctx, id, l); err != nil {
			return err
		}
	}
	return nil
}

// addRelabelledEnd adds delta to the D and T counters of one relationship of type rt that
// name a label of changed: labels that a node, one end of it, gained or lost. other are the
// labels of the other end, and out reports that the node is the source. A relationship from the
// node to itself is for [Tx.addRelabelledLoop].
func (t *Tx[N, W]) addRelabelledEnd(changed, other []uint32, rt uint32, out bool, delta int64) {
	dir := count.DirIn
	if out {
		dir = count.DirOut
	}
	for _, typ := range [2]uint32{rt, count.AnyType} {
		for _, a := range changed {
			t.deltas.Add(count.DegreeSumKey(a, typ, dir), delta)
			for _, b := range other {
				if out {
					t.deltas.Add(count.TripleKey(a, typ, b), delta)
				} else {
					t.deltas.Add(count.TripleKey(b, typ, a), delta)
				}
			}
		}
	}
}

// addRelabelledLoop is addRelabelledEnd for a relationship from the node to itself, whose two
// ends change together. labels are all labels of the node on the side of the change that delta
// counts, and changed those the other side does not have, both ascending.
func (t *Tx[N, W]) addRelabelledLoop(changed, labels []uint32, rt uint32, delta int64) {
	for _, typ := range [2]uint32{rt, count.AnyType} {
		for _, a := range changed {
			t.deltas.Add(count.DegreeSumKey(a, typ, count.DirOut), delta)
			t.deltas.Add(count.DegreeSumKey(a, typ, count.DirIn), delta)
			for _, b := range labels {
				t.deltas.Add(count.TripleKey(a, typ, b), delta)
				if _, both := slices.BinarySearch(changed, b); !both { // else b has its own turn
					t.deltas.Add(count.TripleKey(b, typ, a), delta)
				}
			}
		}
	}
}

// labelsOnlyIn returns the labels of a that b does not hold; both are ascending.
func labelsOnlyIn(a, b []uint32) []uint32 {
	var out []uint32
	for _, l := range a {
		if _, found := slices.BinarySearch(b, l); !found {
			out = append(out, l)
		}
	}
	return out
}
