package paged

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// encodeWeight returns the stored form of w (record.RelRecord.Weight): the
// weight codec's encoding, or nothing for a weightless store. The bytes live
// in the transaction's scratch until its next encodeWeight; the record writes
// borrow them for one call.
func (t *Tx[N, W]) encodeWeight(w W) ([]byte, error) {
	if t.g.wcodec == nil {
		return nil, nil
	}
	b, err := t.g.wcodec.Encode(t.scratch.weight[:0], w)
	if err == nil {
		t.scratch.weight = b[:0]
	}
	return b, err
}

// CreateRel creates a relationship of type relType (created as a token when
// new) from node src to node dst with weight w and the given properties, and
// returns its id. Both endpoints must exist at the transaction's snapshot.
// The record is written first, then both endpoints' adjacency (claiming the
// endpoint records, D19), then the relationship-type token index; the count
// deltas E, D and T follow the endpoints' labels (§12.7).
func (t *Tx[N, W]) CreateRel(ctx context.Context, src, dst uint64, relType string, w W, props []Property) (_ uint64, err error) {
	defer t.endWrite(&err)
	if err := t.validateProps(ctx, props); err != nil {
		return 0, err
	}
	if err := t.ensureWriter(ctx); err != nil {
		return 0, err
	}
	srcL, ok, err := t.countLabelsOf(ctx, src, t.scratch.srcLbl[:0])
	t.scratch.srcLbl = srcL
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w: source %d", ErrNodeNotFound, src)
	}
	dstL, ok, err := t.countLabelsOf(ctx, dst, t.scratch.dstLbl[:0])
	t.scratch.dstLbl = dstL
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w: target %d", ErrNodeNotFound, dst)
	}
	tok, err := t.token(ctx, record.TokenRelType, relType)
	if err != nil {
		return 0, err
	}
	weight, err := t.encodeWeight(w)
	if err != nil {
		return 0, fmt.Errorf("paged: encode weight: %w", err)
	}
	id, err := t.g.c.RelIDs.Allocate(ctx, t.utx.Stream())
	if err != nil {
		return 0, err
	}
	nr := record.NewRel{Weight: weight, Src: src, Dst: dst, Type: tok}
	if len(props) > 0 {
		block, err := t.encodeProps(ctx, id, props)
		if err != nil {
			return 0, err
		}
		if record.NeedsBlockChain(len(block)) {
			if nr.PropsChain, err = t.writeBlockChain(ctx, id, block); err != nil {
				return 0, err
			}
		} else {
			nr.Props = block
		}
	}
	rc, charged := t.getRelChange()
	err = t.g.c.RelWriter.Create(ctx, rc, id, &nr)
	t.putRelChange(rc, charged)
	if err != nil {
		return 0, err
	}
	t.written.rels.add(id)
	if err := t.g.c.Indexes.RelTypes().Add(ctx, &t.iw, tok, id); err != nil {
		return 0, err
	}
	if len(props) > 0 {
		// encodeProps left the properties, sorted and deduplicated, in the
		// props scratch.
		types := [1]uint32{tok}
		if err := t.indexEntity(ctx, index.EntityRel, id, types[:], t.scratch.props); err != nil {
			return 0, err
		}
	}
	for k := range count.RelKeys(srcL, tok, dstL, true) {
		t.deltas.Add(k, 1)
	}
	return id, nil
}

// encodeProps encodes props as the property block of record owner, values
// too large to stay inline spilled to chains owned by owner.
func (t *Tx[N, W]) encodeProps(ctx context.Context, owner uint64, props []Property) ([]byte, error) {
	out, err := t.sortedProps(ctx, t.scratch.props[:0], props)
	if err != nil {
		return nil, err
	}
	b, err := record.EncodeProps(ctx, t.scratch.block[:0], out, t.spiller(owner, nil))
	if err != nil {
		return nil, err
	}
	// Keep the grown buffer; the block is consumed by the record write that
	// follows, before the next use of the scratch.
	t.scratch.block = b[:0]
	return b, nil
}

// sortedProps appends props to ps, which is of the props scratch, with the tokens of their
// keys, created when new, and returns the result strictly ascending in the scratch.
func (t *Tx[N, W]) sortedProps(ctx context.Context, ps []record.Prop, props []Property) ([]record.Prop, error) {
	for _, p := range props {
		if p.Value.Kind() == 0 {
			return nil, fmt.Errorf("%w: zero property value for key %q", record.ErrInvalidValue, p.Key)
		}
		k, err := t.token(ctx, record.TokenPropKey, p.Key)
		if err != nil {
			return nil, err
		}
		ps = append(ps, record.Prop{Key: k, Value: p.Value})
	}
	slices.SortStableFunc(ps, func(a, b record.Prop) int {
		switch {
		case a.Key < b.Key:
			return -1
		case a.Key > b.Key:
			return 1
		}
		return 0
	})
	// The last value of a repeated key wins, as with successive sets.
	out := ps[:0]
	for i := range ps {
		if len(out) > 0 && out[len(out)-1].Key == ps[i].Key {
			out[len(out)-1] = ps[i]
			continue
		}
		out = append(out, ps[i])
	}
	t.scratch.props = out
	return out, nil
}

// DeleteRel deletes relationship id: its delete stamp, then the removal of
// both endpoints' adjacency entries; the count deltas follow the endpoints'
// labels.
func (t *Tx[N, W]) DeleteRel(ctx context.Context, id uint64) (err error) {
	defer t.endWrite(&err)
	return t.deleteRel(ctx, id)
}

// deleteRel is the body of [Tx.DeleteRel], also run by [Tx.DetachDeleteNode].
func (t *Tx[N, W]) deleteRel(ctx context.Context, id uint64) error {
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	cur := t.g.c.Kernel.RelCursor()
	found, err := cur.Single(ctx, t.Snapshot(), id)
	var src, dst uint64
	var rt uint32
	if found { // otherwise the cursor has no position to read (rmp #3764)
		src, dst, rt = cur.Source(), cur.Target(), cur.Type()
	}
	cur.Close()
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %d", ErrRelNotFound, id)
	}
	srcL, _, err := t.countLabelsOf(ctx, src, t.scratch.srcLbl[:0])
	t.scratch.srcLbl = srcL
	if err != nil {
		return err
	}
	dstL, _, err := t.countLabelsOf(ctx, dst, t.scratch.dstLbl[:0])
	t.scratch.dstLbl = dstL
	if err != nil {
		return err
	}
	rc, charged := t.getRelChange()
	err = t.g.c.RelWriter.Delete(ctx, rc, id)
	t.putRelChange(rc, charged)
	if err != nil {
		return err
	}
	for k := range count.RelKeys(srcL, rt, dstL, true) {
		t.deltas.Add(k, -1)
	}
	return nil
}

// SetRelWeight replaces the weight of relationship id (and its D18 copies in
// both endpoints' adjacency entries).
func (t *Tx[N, W]) SetRelWeight(ctx context.Context, id uint64, w W) (err error) {
	defer t.endWrite(&err)
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	weight, err := t.encodeWeight(w)
	if err != nil {
		return fmt.Errorf("paged: encode weight: %w", err)
	}
	rc, charged := t.getRelChange()
	defer t.putRelChange(rc, charged)
	return t.g.c.RelWriter.SetWeight(ctx, rc, id, weight)
}

// SetRelProperty sets property key of relationship id to v. The installed
// schema validator (validate.go) runs before anything is written.
func (t *Tx[N, W]) SetRelProperty(ctx context.Context, id uint64, key string, v value.PropertyValue) (err error) {
	defer t.endWrite(&err)
	if v.Kind() == 0 {
		return fmt.Errorf("%w: zero property value for key %q", record.ErrInvalidValue, key)
	}
	if err := t.validateProp(ctx, key, v); err != nil {
		return err
	}
	if err := t.prepareWrite(ctx); err != nil {
		return err
	}
	tok, err := t.token(ctx, record.TokenPropKey, key)
	if err != nil {
		return err
	}
	_, err = t.writeRelProps(ctx, id, tok, v, true, nil)
	return err
}

// SetRelProperties is [Tx.SetNodeProperties] for relationship id.
func (t *Tx[N, W]) SetRelProperties(ctx context.Context, id uint64, props []Property) error {
	_, _, err := t.EditRelProperties(ctx, id, PropEdit{Set: props})
	return err
}

// EditRelProperties is [Tx.EditNodeProperties] for relationship id.
func (t *Tx[N, W]) EditRelProperties(ctx context.Context, id uint64, e PropEdit) (had, removed int, err error) {
	defer t.endWrite(&err)
	if err := t.validateProps(ctx, e.Set); err != nil {
		return 0, 0, err
	}
	if err := t.prepareWrite(ctx); err != nil {
		return 0, 0, err
	}
	list, err := t.propsEditOf(ctx, &e)
	if err != nil {
		return 0, 0, err
	}
	_, err = t.writeRelProps(ctx, id, 0, value.PropertyValue{}, true, list)
	return list.had, list.removed, err
}

// RemoveRelProperty removes property key of relationship id; it reports false
// when the relationship has none.
func (t *Tx[N, W]) RemoveRelProperty(ctx context.Context, id uint64, key string) (_ bool, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return false, err
	}
	tok, ok, err := t.g.c.Tokens.Lookup(ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		return false, err
	}
	return t.writeRelProps(ctx, id, tok, value.PropertyValue{}, false, nil)
}

// writeRelProps writes a version of relationship id with property key set
// to v (set) or removed, or edited by all when it is not nil, keeping its endpoints, type and weight. Like
// writeNode it reads and rules on the newest version holding no latch,
// prepares the new block (and any chain), and writes with a plan that accepts
// only that version.
func (t *Tx[N, W]) writeRelProps(ctx context.Context, id uint64, key uint32, v value.PropertyValue, set bool, all *propsEdit) (bool, error) {
	g := t.g
	rbuf, charged := g.work.relBufs.get()
	defer g.work.relBufs.put(rbuf, charged)
	rec, err := g.c.Rels.Read(ctx, id, rbuf)
	if err != nil {
		return false, err
	}
	if !rec.InUse() {
		return false, fmt.Errorf("%w: %d", ErrRelNotFound, id)
	}
	// The claim rules first, the delete stamp included (as writeNode): a
	// delete newer than the snapshot is a conflict, not a missing record.
	if err := t.claims.Rel(mvcc.StoreAdjacency, rec); err != nil {
		return false, err
	}
	if rec.Deleted() {
		return false, fmt.Errorf("%w: %d", ErrRelNotFound, id)
	}
	old, err := rec.PropBlock(ctx, g.c.Chains, t.scratch.chain[:0])
	if err != nil {
		return false, err
	}
	if rec.PropsChain.Ptr != 0 {
		t.scratch.chain = old
	}
	var (
		nb                         []byte
		changed, replaced, dropped bool
	)
	if all != nil {
		nb, changed, replaced, dropped, err = spliceProps(ctx, t.scratch.block[:0], old, all, t.spiller(id, old), &t.scratch.block)
	} else {
		nb, changed, replaced, dropped, err = spliceBlock(ctx, t.scratch.block[:0], old, key, v, set, t.spiller(id, old), &t.scratch.block)
	}
	if err != nil || !changed {
		return false, err
	}
	types := [1]uint32{rec.Slot.Type}
	var upd record.RelUpdate
	if record.NeedsBlockChain(len(nb)) {
		if upd.PropsChain, err = t.writeBlockChain(ctx, id, nb); err != nil {
			return false, err
		}
	} else {
		upd.Props = nb
	}
	// A dropped chain, or the entry of a replaced or removed indexed value
	// (indexmaint.go), is purge's.
	if dropped || rec.PropsChain.Ptr != 0 || (replaced && t.editIndexed(index.EntityRel, types[:], key, all)) {
		upd.UndoFlags = undo.FlagPurgeAction
	}
	if err := t.beginWriter(ctx); err != nil { // the plan rules on what came in between
		return false, err
	}
	want := rec.Slot.Header
	plan := func(cur *record.RelRecord, next *record.RelUpdate) error {
		h := cur.Slot.Header
		if !cur.InUse() || !sameHeadVersion(h, want) {
			if err := t.claims.Rel(mvcc.StoreAdjacency, cur); err != nil {
				return err
			}
			return t.claimant.Doom(mvcc.NewConflict(mvcc.StoreAdjacency, h.Stamp, t.startTS, t.txid.Load()))
		}
		*next = upd
		next.Weight, next.Src, next.Dst, next.Type = cur.Weight, cur.Slot.Src, cur.Slot.Dst, cur.Slot.Type
		return nil
	}
	rw, wcharged := g.work.relWrites.get()
	rw.Tx, rw.CID = t.utx, t.cid.Load()
	_, err = g.c.Rels.Write(ctx, rw, id, plan)
	rw.Tx = nil
	g.work.relWrites.put(rw, wcharged)
	if err != nil {
		return false, err
	}
	t.written.rels.add(id)
	if all != nil {
		return true, t.indexEntity(ctx, index.EntityRel, id, types[:], all.set)
	}
	if set {
		if err := t.indexValue(ctx, index.EntityRel, id, types[:], key, v); err != nil {
			return true, err
		}
	}
	return true, nil
}

// firstRel returns the first relationship from src to dst in traversal order
// as the transaction sees it.
func (t *Tx[N, W]) firstRel(ctx context.Context, src, dst uint64) (uint64, bool, error) {
	cur := t.g.c.Kernel.RelTraversalCursor()
	defer cur.Close()
	cur.InitInto(ctx, t.Snapshot(), src, record.Outgoing, nil, dst)
	if cur.Next() {
		return cur.RelID(), true, nil
	}
	return 0, false, cur.Err()
}
