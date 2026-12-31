package paged

import (
	"context"
	"fmt"
	"slices"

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
		t.deltas.AddRelabel(oldL, t.scratch.newLbl)
		t.reshaped = true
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
