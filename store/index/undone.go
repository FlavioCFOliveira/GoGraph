package index

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/maphash"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Entries that only an undone version justified (rmp #3972).
//
// Purge keeps an entry that the version of an uncommitted writer justifies
// ([Purger]). When the writer rolls back, purge must check the entry again, and
// finds it through the no-flip record the writer logs when it adds an entry that is
// already present (rmp #3739). The writer logs it after the record version. When it
// fails, or the process ends, between the two, the version has justified an entry
// that no record of the transaction names.
//
// So the rollback of a version logs the record that is missing, in the undo stream
// of the transaction, before it replaces the version: the slot still shows it. The
// entry is not removed here: an older version may still need it, or the purge that
// kept it may still run. Purge of the transaction comes after both.
//
// The entries of a version are read from its values, so its overflow chains must still
// exist. A write that changes a version in place allocates its chain after the undo
// record of the version, and rollback frees that chain first. The records are therefore
// logged before the head of such a chain is freed: the head is allocated last, so the
// whole version can still be read then.
//
// A record needs undo space. undo.bin keeps pages for it that no writer gets, so a disk that
// is full refuses it only when they are used up (rmp #4091). The rollback then goes on, and
// the entry may stay for good: every reader rejects it, and the check of a store reports it
// as harmless.

// undoneLog is the working memory of one [Indexes.LogUndone].
type undoneLog struct {
	p  Purger // only its version decoding and its scratch are used
	w  Writer
	rb undo.ReadBuffer
}

// LogUndone implements [record.UndoneIndexer]: rec is the UPDATE undo record of a
// node or relationship whose rollback is about to replace the version it produced.
// It logs a no-flip record for each index entry and token bit of that version which
// is present and which the version to be restored does not justify. An entry that
// the transaction added itself is gone by then: its undo record is newer than rec.
// An entry whose no-flip record the write did log gets a second one, which only makes
// purge look twice.
//
// When the disk is full and the record needs a new undo page, the rollback goes on
// without it: the entry may then stay, as a candidate every reader rejects, and the
// counter index.undone.unrecorded counts it. A lack of page frames is another matter, also
// when a full disk causes it: it passes, and the caller repeats the rollback. So does the
// end of ctx during a wait for a frame, whose error names the disk alone.
func (x *Indexes) LogUndone(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	if rec.Flags&(undo.FlagInserted|undo.FlagDelete) != 0 {
		// Nothing but this transaction has written entries of a new id, and a
		// delete stamp justifies none.
		return nil
	}
	u := x.takeUndone()
	defer x.putUndone(u)
	return x.logUndone(ctx, u, rec, lg)
}

func (x *Indexes) takeUndone() *undoneLog {
	if u, ok := x.undone.Get().(*undoneLog); ok {
		u.p.forgetSeen() // chains may have been freed since
		return u
	}
	return &undoneLog{p: Purger{x: x, seed: maphash.MakeSeed()}}
}

func (x *Indexes) putUndone(u *undoneLog) {
	u.p.trim()
	u.w.Tx = nil
	x.undone.Put(u)
}

// LogUndoneChain implements [record.UndoneIndexer]: rec is a CHAINALLOC undo record
// whose rollback is about to free a page or head run. When the version of a node that
// the transaction wrote still names it as the start of a chain, it does the work of
// [Indexes.LogUndone] for that version. In every other case the version is undone
// already, or the page is not the first of its chain. A relationship needs no such
// care: a relationship store never changes a version in place to one that names a
// chain.
func (x *Indexes) LogUndoneChain(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	first := record.PagePtr(rec.ChainFirst)
	id, ok, err := x.chains.AllocOwner(ctx, first)
	if err != nil || !ok || id > record.MaxNodeID { // the owner of another kind of chain
		return err
	}
	u := x.takeUndone()
	defer x.putUndone(u)
	nr, err := x.nodes.Read(ctx, id, &u.p.headNB)
	if err != nil || nr.Slot.Header.Stamp != rec.TxID {
		return err
	}
	if names, err := x.namesChain(id, nr, first); err != nil || !names {
		return err
	}
	want := undo.Expect{TxID: rec.TxID, Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: id}
	up, err := x.undo.Read(ctx, nr.Slot.Header.UndoPtr, want, &u.rb)
	if err != nil || up.Flags&(undo.FlagInserted|undo.FlagDelete) != 0 {
		return err
	}
	return x.logUndone(ctx, u, &up, lg)
}

// namesChain reports whether the labels, the property block or a property of nr is the
// chain that starts at first; with first 0, whether nr has a chain at all.
func (x *Indexes) namesChain(id uint64, nr *record.NodeRecord, first record.PagePtr) (bool, error) {
	b, err := record.ParseNodeBody(nr.Slot.Desc, nr.Body, x.nodes.EntryBytes(), id)
	if err != nil {
		return false, err
	}
	is := func(r record.ChainRef) bool { return first.IsNull() || r.Ptr == first }
	if r, ok := b.LabelChain(); ok && is(r) {
		return true, nil
	}
	if r, ok := b.PropsChain(); ok {
		return is(r), nil
	}
	it := record.NewPropIter(b.PropBlock())
	for it.Next() {
		if e := it.Entry(); e.OutOfLine && is(e.Chain) {
			return true, nil
		}
	}
	return false, it.Err()
}

// logUndone is [Indexes.LogUndone] for an UPDATE record that replaced a version.
func (x *Indexes) logUndone(ctx context.Context, u *undoneLog, rec *undo.Record, lg *undo.CLRLogger) error {
	e, err := u.p.collectUndone(ctx, rec)
	if err != nil || !u.p.anyLive() {
		return err
	}
	for i := range u.p.cands {
		c := &u.p.cands[i]
		if !c.live {
			continue
		}
		if err := x.logUndoneEntry(ctx, u, e, rec.TargetID, c, lg); ctx.Err() == nil && errors.Is(err, pagefile.ErrDiskFull) && !errors.Is(err, pagecache.ErrCacheExhausted) {
			metrics.IncCounter("index.undone.unrecorded", 1)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// collectUndone collects the entries of the version rec produced that the version it
// replaced does not justify. It collects none when the slot no longer shows the
// version: rec is undone already.
func (p *Purger) collectUndone(ctx context.Context, rec *undo.Record) (Entity, error) {
	p.cands, p.arena = p.cands[:0], p.arena[:0]
	id, prev := rec.TargetID, record.HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return 0, err
	}
	if rec.TargetKind == undo.TargetNode {
		nr, err := p.x.nodes.Read(ctx, id, &p.headNB)
		if err != nil || nr.Slot.Header.UndoPtr != rec.Ptr || nr.Slot.Header.Stamp != rec.TxID {
			return EntityNode, err
		}
		if err := p.collectNode(ctx, id, nr.Slot.Desc, nr.Body); err != nil {
			return EntityNode, p.chainFreed(id, nr, err)
		}
		return EntityNode, p.nodeVersion(ctx, id, prev, rec.Image, false)
	}
	rr, err := p.x.rels.Read(ctx, id, &p.headRB)
	if err != nil || rr.Slot.Header.UndoPtr != rec.Ptr || rr.Slot.Header.Stamp != rec.TxID {
		return EntityRel, err
	}
	if err := p.collectRel(ctx, rr); err != nil {
		return EntityRel, err
	}
	return EntityRel, p.relVersion(ctx, id, prev, rec.Image, false)
}

// chainFreed returns nil, leaving no candidate, when err says that a chain of the
// version nr cannot be read: this rollback freed it, after [Indexes.LogUndoneChain]
// logged the records of the version. A page that fails its checksum is not hidden by
// this: the pager has stopped the store.
func (p *Purger) chainFreed(id uint64, nr *record.NodeRecord, err error) error {
	if !errors.Is(err, pagefile.ErrCorrupt) {
		return err
	}
	if chained, perr := p.x.namesChain(id, nr, 0); perr != nil || !chained {
		return err
	}
	p.cands = p.cands[:0]
	return nil
}

// logUndoneEntry logs the no-flip record of entry c of entity id, if it is present.
// Only the transaction being rolled back adds entries of id, so an entry that is
// absent stays absent; purge may remove one meanwhile, and its record is then
// checked for nothing.
func (x *Indexes) logUndoneEntry(ctx context.Context, u *undoneLog, e Entity, id uint64, c *cand, lg *undo.CLRLogger) error {
	w := &u.w
	need := undo.IndexBitBytes
	if c.p == nil {
		tok := &x.labels
		if e == EntityRel {
			tok = &x.types
		}
		cur, _, err := tok.bitset(ctx, TokenKey(&w.tok, c.token, id), &w.val)
		if err != nil || cur&(1<<(id&63)) == 0 {
			return err
		}
	} else {
		w.key = binary.BigEndian.AppendUint64(append(w.key[:0], u.p.arena[c.off:c.off+c.n]...), id)
		_, _, found, err := c.p.tree.Get(ctx, w.key, u.p.val[:0])
		if treeGone(err) {
			return nil
		}
		if err != nil || !found {
			return err
		}
		need = insertReserve(len(w.key))
	}
	tx, err := lg.Tx(ctx)
	if err != nil {
		return err
	}
	w.Tx = tx
	if err := w.begin(ctx, need); err != nil {
		return err
	}
	defer w.end(x)
	mu := x.lockEntity(e, id)
	defer mu.Unlock()
	if err := w.takeCredits(ctx, x); err != nil {
		return err
	}
	if c.p != nil {
		return w.logNoFlipInsert(ctx, c.p.def.TreeID, w.key)
	}
	tree := btree.TreeLabelIndex
	if e == EntityRel {
		tree = btree.TreeRelTypeIndex
	}
	return w.logNoFlipBit(ctx, uint32(tree), uint8(id&63), tokenWord(c.token), id>>6)
}

var _ record.UndoneIndexer = (*Indexes)(nil)
