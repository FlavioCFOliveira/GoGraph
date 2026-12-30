package paged

import (
	"context"
	"errors"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// indexmaint.go — property-index maintenance of the storage transaction
// (sprint 382 task 3444; docs/storage-format-v1.md §12.6, §15.1, §15.6;
// decisions D9a, D10a).
//
// # Protocol
//
// Index entries are unversioned candidates (D9a): a writer adds the entry of
// every indexed value its new record version holds and never removes one;
// purge removes an entry once no version a snapshot may read justifies it,
// and the rollback of the insert removes it with the transaction. So the
// maintenance of a record write is, in this order:
//
//  1. the record version is written (write-before-index, store/index doc.go);
//  2. holding no page latch, the entry of each indexed value the version holds
//     is inserted as a write of the transaction — through
//     index.Constraints.InsertUnique for the backing tree of a UNIQUE
//     constraint (the value stripe makes the check exact only for the inserts
//     that take it), through index.PropIndex.Insert for every other tree;
//  3. a version that drops an indexed value — a label or relationship whose
//     index covers the property removed, the property replaced or removed —
//     is written with undo.FlagPurgeAction, so purge visits its undo record
//     and removes the stale entry ([Tx.keyIndexed]); a label removal and a
//     delete already carry it. An index whose build has begun counts as
//     indexed before it is registered (indexbuild.go), so the entries its
//     bulk load takes from versions replaced meanwhile are purged too.
//
// Inserting an entry already present writes an undo-only no-flip IDXINS record (rmp #3739), so a
// rollback never removes an entry another version needs. Populating indexes
// (store/index populate.go) are maintained like any other: their build
// relies on it.
//
// The entries are WAL v5 WRITE records of the committing transaction, logged
// when each insert happens, before its COMMIT record (task text: "inside the
// committing storage transaction"); an aborted or crashed transaction's
// entries are undone by the CLRs of its IDXINS records.
//
// # Call sites
//
// The record writers of tx*.go call, after their record write:
// [Tx.indexEntity] for a created or revived node (its labels and initial
// properties) and a created relationship (its type and properties);
// [Tx.indexValue] for a property set on a node (its labels) or relationship
// (its type); [Tx.indexLabelAdded] for a label added to a node; and, while
// they build the version, [Tx.keyIndexed] for the FlagPurgeAction of a
// property replaced or removed.

// indexEntity maintains the property indexes after a version of entity id
// of kind e was written carrying tokens (labels, or the one relationship
// type) and holding props (sorted by key, one entry per key: encodeProps's
// output; one of a zero value is a property removed). It inserts, as writes of t, the entry of every value an index on
// one of tokens covers.
func (t *Tx[N, W]) indexEntity(ctx context.Context, e index.Entity, id uint64, tokens []uint32, props []record.Prop) error {
	if len(props) == 0 {
		return nil
	}
	x := t.g.c.Indexes
	for _, tok := range tokens {
		for _, p := range x.Indexed(e, tok) {
			key := p.Def().PropKey
			i, found := slices.BinarySearchFunc(props, key, func(a record.Prop, k uint32) int {
				switch {
				case a.Key < k:
					return -1
				case a.Key > k:
					return 1
				}
				return 0
			})
			if !found || props[i].Value.Kind() == 0 {
				continue
			}
			if err := t.insertEntry(ctx, p, props[i].Value, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// indexValue maintains the property indexes after a version of entity id of
// kind e was written carrying tokens and holding property key = v: it
// inserts (v, id) into every index on one of tokens over key.
func (t *Tx[N, W]) indexValue(ctx context.Context, e index.Entity, id uint64, tokens []uint32, key uint32, v value.PropertyValue) error {
	x := t.g.c.Indexes
	for _, tok := range tokens {
		for _, p := range x.Indexed(e, tok) {
			if p.Def().PropKey != key {
				continue
			}
			if err := t.insertEntry(ctx, p, v, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// indexLabelAdded maintains the property indexes after a version of node id
// that gained label was written: it reads the node as the transaction sees it
// (every own write) and inserts the entry of each value an index on label
// covers.
func (t *Tx[N, W]) indexLabelAdded(ctx context.Context, id uint64, label uint32) error {
	idx := t.g.c.Indexes.Indexed(index.EntityNode, label)
	if len(idx) == 0 {
		return nil
	}
	pc := t.g.c.Kernel.PropertyCursor()
	defer pc.Close()
	ok, err := pc.InitNode(ctx, t.Snapshot(), id)
	if err != nil || !ok {
		return err
	}
	for _, p := range idx {
		found, err := pc.Find(p.Def().PropKey)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		v, err := pc.Value()
		if err != nil {
			return err
		}
		if err := t.insertEntry(ctx, p, v, id); err != nil {
			return err
		}
	}
	return nil
}

// keyIndexed reports whether property key of an entity of kind e carrying
// tokens is covered by a registered property index, or by one whose build has
// begun and that is not yet registered ([Graph.PopulateIndex]'s building
// set): a version that replaces or removes the property leaves an entry purge
// must remove, so it is written with undo.FlagPurgeAction. One load of the
// building set and one registry load per token, no allocation.
//
// The building set is loaded first. A build registers its index and then takes
// it out of the set, so an index that is not in the set any more is found in the
// registry; in the other order it could be missed in both.
func (t *Tx[N, W]) keyIndexed(e index.Entity, tokens []uint32, key uint32) bool {
	b := t.g.building.Load()
	x := t.g.c.Indexes
	for _, tok := range tokens {
		for _, p := range x.Indexed(e, tok) {
			if p.Def().PropKey == key {
				return true
			}
		}
	}
	if b != nil {
		for _, d := range *b {
			if d.Entity == e && d.PropKey == key && slices.Contains(tokens, d.Token) {
				return true
			}
		}
	}
	return false
}

// editIndexed is [Tx.keyIndexed] for the keys of an edit that replaced or removed values:
// those of list, or key without one. For an edit that removes what it does not name it
// reports true: purge then looks for entries.
func (t *Tx[N, W]) editIndexed(e index.Entity, tokens []uint32, key uint32, list *propsEdit) bool {
	if list == nil {
		return t.keyIndexed(e, tokens, key)
	}
	return list.replace && list.removed > 0 ||
		slices.ContainsFunc(list.set, func(p record.Prop) bool { return t.keyIndexed(e, tokens, p.Key) })
}

// buildEntry is [Tx.insertEntry] as a write of its own for an index build, which adds
// the entry of a version another transaction wrote. settled is false, and nothing is
// written, when the entry is there but a transaction in flight may still take it away
// ([index.ErrEntryUnsettled]): it is to be added again once that transaction has ended.
//
// So it is when another entity holds v by a version that the snapshot of t does not see. v is the value
// of id at that snapshot, so the two need never have been there together: they may have exchanged their
// values. Only a holder in the snapshot is a violation (rmp #4160).
//
// The entry is looked for before t becomes a writer: the bulk phase of the build has written
// nearly all of them, and a batch that adds none has nothing to log or to sync (rmp #4019). A
// UNIQUE constraint has no bulk phase, and its insert looks for more than the entry.
func (t *Tx[N, W]) buildEntry(ctx context.Context, p *index.PropIndex, v value.PropertyValue, id uint64) (settled bool, err error) {
	defer t.endWrite(&err)
	t.iw.Build = true
	defer func() { t.iw.Build = false }()
	if err := t.checkUsable(ctx); err != nil {
		return false, err
	}
	if _, unique := t.g.c.Constraints.UniqueByTree(p.Def().TreeID); !unique {
		settled, err = p.Present(ctx, &t.iw, v, id)
	}
	if err == nil && !settled {
		err = t.insertEntry(ctx, p, v, id)
	}
	if errors.Is(err, index.ErrEntryUnsettled) {
		return false, nil
	}
	if double := (*index.ConstraintError)(nil); errors.As(err, &double) && double.Reason == index.ReasonDuplicate {
		seen, serr := t.g.c.Constraints.NewestSeenAt(ctx, p.Def().Entity, double.Holder, t.Snapshot())
		if serr != nil || !seen {
			return false, serr
		}
	}
	return err == nil, err
}

// insertEntry inserts (v, id) into p as a write of t: through the UNIQUE
// insert when p backs a UNIQUE constraint, through p.Insert otherwise. The
// caller has written the record version that holds v and holds no latch.
func (t *Tx[N, W]) insertEntry(ctx context.Context, p *index.PropIndex, v value.PropertyValue, id uint64) error {
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	c := t.g.c
	if k, ok := c.Constraints.UniqueByTree(p.Def().TreeID); ok {
		return t.withKeys(ctx, c.Constraints.InsertUnique(ctx, k, &t.iw, &t.claimant, v, id))
	}
	return p.Insert(ctx, &t.iw, v, id)
}
