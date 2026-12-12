package index

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Purge of stale index entries (D9a; docs/storage-format-v1.md §14.5 PURGE
// REMOVE, §15.6; 3428 NOTE 4577).
//
// When purge reaches an UPDATE undo record R of a committed transaction T on
// a node or relationship, the version V0 that R's before-image holds is
// invisible to every snapshot (T.commitTS <= horizon). An entry V0 justified
// — a token bit for one of its labels or its type, a property-index entry for
// one of its indexed values — is stale unless some version from the head down
// to V1, the version R's write produced, justifies it too. [Purger] collects
// V0's entries, walks those versions (the head, then the before-images of the
// undo chain until the version whose undo pointer is R), and removes every
// entry none of them justifies, each in its own PURGE REMOVE record (txid T).
//
// It runs under the stripe of the entity, before the record purger it wraps
// (store/record.SlotPurger) clears the slot or cuts the chain below T's
// version and before any id is released: an entry keyed by an id is removed
// before the id can be reused (as dense entries are, 3436 DECISION 4636).
// When the chain from the head does not reach R — the slot was cleared or the
// chain cut by an earlier run that crashed after logging, or an unpurged later
// transaction's purge already cut it — nothing is read of V0 and nothing is
// removed: the cut freed V0's out-of-line storage, which may since belong to
// another record. A re-run is idempotent and a missed removal only leaves a
// candidate the recheck rejects.

// Purger implements [undo.RecordPurger]: it removes the stale index entries of
// the node and relationship versions purge retires, then passes every record
// to Next. Plug it in as undo.PurgeConfig.Actions in front of the record
// purger chain.
//
// Purger is called by one goroutine at a time, as undo.RecordPurger
// requires; its scratch memory is not safe for concurrent use. Stats may be
// read from any goroutine.
type Purger struct {
	x    *Indexes
	next undo.RecordPurger

	// Scratch of the purge goroutine.
	rb      undo.ReadBuffer
	nb      record.NodeBuffer
	relb    record.RelBuffer
	headNB  record.NodeBuffer // the head version, read before V0 is decoded
	headRB  record.RelBuffer
	cands   []cand
	lbls    []uint32
	arena   []byte
	chain   []byte
	props   []byte
	val     []byte
	enc     []byte
	key     []byte
	lg      btree.RecordLogger
	credits wal.Credits

	visited, bits, entries, unreachable, walkLimit atomic.Uint64
}

// cand is one index entry a retired version justified.
type cand struct {
	// p is the property index; nil for a token bit.
	p *PropIndex
	// off, n locate the entry key's value part in the arena.
	off, n int
	token  uint32
	// over reports a key in the oversize form (D21).
	over bool
	live bool
}

// PurgerStats is a point-in-time view of a [Purger]. It is a plain value.
type PurgerStats struct {
	// Visited counts the node and relationship records examined; Bits the
	// token bits cleared; Entries the property-index entries removed;
	// Unreachable the records whose version chain no longer reached the
	// purged version; WalkLimit the records skipped because their chain
	// exceeded record.MaxSupersedeWalk versions.
	Visited, Bits, Entries, Unreachable, WalkLimit uint64
}

// NewPurger returns the index purger of x; next applies the data-record side
// of purge (required: normally the store/record.SlotPurger chain).
func NewPurger(x *Indexes, next undo.RecordPurger) (*Purger, error) {
	if x == nil || next == nil {
		return nil, fmt.Errorf("%w: the index purger needs the indexes and the next record purger", ErrInvalidConfig)
	}
	return &Purger{x: x, next: next}, nil
}

// Stats returns the counters of p. It takes no lock.
func (p *Purger) Stats() PurgerStats {
	return PurgerStats{
		Visited: p.visited.Load(), Bits: p.bits.Load(), Entries: p.entries.Load(),
		Unreachable: p.unreachable.Load(), WalkLimit: p.walkLimit.Load(),
	}
}

// PurgeRecord implements [undo.RecordPurger].
func (p *Purger) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	if tx.State == undo.TxCommitted && rec.Kind == undo.KindUpdate && rec.Flags&undo.FlagInserted == 0 {
		var e Entity
		switch rec.TargetKind {
		case undo.TargetNode:
			e = EntityNode
		case undo.TargetRel:
			e = EntityRel
		}
		if e != 0 {
			if err := p.purgeEntity(ctx, tx, rec, e); err != nil {
				return undo.ReleasedID{}, err
			}
		}
	}
	return p.next.PurgeRecord(ctx, tx, rec)
}

// purgeEntity removes the entries of the version rec retired that no newer
// version justifies, under the entity's stripe.
func (p *Purger) purgeEntity(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, e Entity) error {
	id := rec.TargetID
	mu := p.x.lockEntity(e, id)
	defer mu.Unlock()
	defer p.trim()
	p.visited.Add(1)
	p.cands, p.arena = p.cands[:0], p.arena[:0]
	prev := record.HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return err
	}
	if !prev.InUse() || prev.Has(record.FlagDeleted) {
		return nil // V0 carried nothing
	}
	// Reachability first: once the record purger of an earlier run cut the
	// chain below R (or cleared the slot), it has also freed the out-of-line
	// storage of R's before-image V0 in the same record, and that storage may
	// since belong to another record. V0 is decoded only while R is reachable
	// (task 3480 FINDING 5299: a restart re-walk read a freed, reused run).
	head, reached, err := p.reach(ctx, rec, e, id)
	if err != nil || !reached {
		return err
	}
	if e == EntityNode {
		err = p.nodeVersion(ctx, id, prev, rec.Image, true)
	} else {
		err = p.relVersion(ctx, id, prev, rec.Image, true)
	}
	if err != nil || len(p.cands) == 0 {
		return err
	}
	reached, err = p.walk(ctx, rec, e, id, head)
	if err != nil || !reached {
		return err
	}
	return p.remove(ctx, tx, e, id)
}

// headVersion is the head of an entity as [Purger.reach] read it, into the
// purger's head buffers: its header and, for a live head, its record.
type headVersion struct {
	nr *record.NodeRecord
	rr *record.RelRecord
	h  record.Header
}

// reach reads the head of entity id and reports whether its version chain
// still names rec: the head's undo pointer, or a back-link of the UPDATE
// records below it (read from the undo log, which holds them while T is
// unpurged), is rec.Ptr. It decodes no before-image. An unreachable rec — the
// slot cleared or the chain cut by an earlier run, an insert or a null pointer
// reached first, or the walk bound hit — is counted and reported false.
func (p *Purger) reach(ctx context.Context, rec *undo.Record, e Entity, id uint64) (headVersion, bool, error) {
	var hv headVersion
	target := undo.TargetNode
	if e == EntityNode {
		nr, err := p.x.nodes.Read(ctx, id, &p.headNB)
		if err != nil {
			return hv, false, err
		}
		hv.nr, hv.h = nr, nr.Slot.Header
	} else {
		target = undo.TargetRel
		rr, err := p.x.rels.Read(ctx, id, &p.headRB)
		if err != nil {
			return hv, false, err
		}
		hv.rr, hv.h = rr, rr.Slot.Header
	}
	h := hv.h
	for steps := 0; ; steps++ {
		switch {
		case !h.InUse():
			p.unreachable.Add(1)
			return hv, false, nil
		case h.UndoPtr == rec.Ptr:
			return hv, true, nil
		case h.Has(record.FlagInserted) || h.UndoPtr.IsNull():
			p.unreachable.Add(1)
			return hv, false, nil
		case steps >= record.MaxSupersedeWalk:
			p.walkLimit.Add(1)
			return hv, false, nil
		}
		if err := ctx.Err(); err != nil {
			return hv, false, err
		}
		want := undo.Expect{Kind: undo.KindUpdate, TargetKind: target, TargetID: id}
		if h.Uncommitted() {
			want.TxID = h.Stamp
		}
		u, err := p.x.undo.Read(ctx, h.UndoPtr, want, &p.rb)
		if err != nil {
			return hv, false, err
		}
		if u.Flags&undo.FlagInserted != 0 {
			return hv, false, corrupt("insert undo record named by a version that is not INSERTED")
		}
		h = record.HeaderFromWords(u.PrevHeader)
		if err := h.Validate(); err != nil {
			return hv, false, err
		}
	}
}

// trim drops scratch that grew past maxRetainedBytes.
func (p *Purger) trim() {
	for _, b := range []*[]byte{&p.arena, &p.chain, &p.props, &p.val, &p.enc, &p.key} {
		if cap(*b) > maxRetainedBytes {
			*b = nil
		}
	}
}

// walk justifies the candidates against every version from head, the head of
// entity id that [Purger.reach] read, down to the version rec's write
// produced, and reports whether it reached that version.
func (p *Purger) walk(ctx context.Context, rec *undo.Record, e Entity, id uint64, head headVersion) (bool, error) {
	target := undo.TargetNode
	if e == EntityRel {
		target = undo.TargetRel
	}
	h := head.h
	if h.InUse() && !h.Has(record.FlagDeleted) {
		var err error
		if e == EntityNode {
			err = p.justifyNode(ctx, id, head.nr.Slot.Desc, head.nr.Body)
		} else {
			err = p.justifyRel(ctx, head.rr)
		}
		if err != nil {
			return false, err
		}
	}
	for steps := 0; ; steps++ {
		if !h.InUse() {
			p.unreachable.Add(1)
			return false, nil
		}
		if h.UndoPtr == rec.Ptr {
			return true, nil
		}
		if h.Has(record.FlagInserted) || h.UndoPtr.IsNull() {
			p.unreachable.Add(1)
			return false, nil
		}
		if steps >= record.MaxSupersedeWalk {
			p.walkLimit.Add(1)
			return false, nil
		}
		if !p.anyLive() {
			// Every candidate is justified: nothing to remove whether or not
			// the walk reaches the version.
			return false, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		want := undo.Expect{Kind: undo.KindUpdate, TargetKind: target, TargetID: id}
		if h.Uncommitted() {
			want.TxID = h.Stamp
		}
		u, err := p.x.undo.Read(ctx, h.UndoPtr, want, &p.rb)
		if err != nil {
			return false, err
		}
		if u.Flags&undo.FlagInserted != 0 {
			return false, corrupt("insert undo record named by a version that is not INSERTED")
		}
		h = record.HeaderFromWords(u.PrevHeader)
		if err := h.Validate(); err != nil {
			return false, err
		}
		if e == EntityNode {
			err = p.nodeVersion(ctx, id, h, u.Image, false)
		} else {
			err = p.relVersion(ctx, id, h, u.Image, false)
		}
		if err != nil {
			return false, err
		}
	}
}

// anyLive reports whether a candidate is still unjustified.
func (p *Purger) anyLive() bool {
	for i := range p.cands {
		if p.cands[i].live {
			return true
		}
	}
	return false
}

// nodeVersion decodes the node version an UPDATE record describes (prev, its
// prevHeader; img, its before-image) and either collects its entries as
// candidates (collect) or justifies the candidates with it.
func (p *Purger) nodeVersion(ctx context.Context, id uint64, prev record.Header, img []byte, collect bool) error {
	if !prev.InUse() || prev.Has(record.FlagDeleted) {
		return nil
	}
	ni, err := record.DecodeNodeImage(prev, img)
	if err != nil {
		return err
	}
	body, err := p.x.nodes.VersionBody(ctx, id, &ni, &p.nb)
	if err != nil {
		return err
	}
	if collect {
		return p.collectNode(ctx, id, ni.Slot.Desc, body)
	}
	return p.justifyNode(ctx, id, ni.Slot.Desc, body)
}

// relVersion is nodeVersion for a relationship.
func (p *Purger) relVersion(ctx context.Context, id uint64, prev record.Header, img []byte, collect bool) error {
	if !prev.InUse() || prev.Has(record.FlagDeleted) {
		return nil
	}
	rr, err := p.x.rels.ReadVersion(ctx, id, prev, img, &p.relb)
	if err != nil {
		return err
	}
	if collect {
		return p.collectRel(ctx, rr)
	}
	return p.justifyRel(ctx, rr)
}

// labels returns the labels of body, reading a chained list into p.chain.
func (p *Purger) labels(ctx context.Context, b *record.NodeBody, id uint64, dst []uint32) ([]uint32, error) {
	ref, chained := b.LabelChain()
	if !chained {
		return b.AppendLabels(dst), nil
	}
	c, err := p.x.chains.ReadChain(ctx, ref, id, p.chain[:0])
	p.chain = c
	if err != nil {
		return dst, err
	}
	if len(c)%4 != 0 {
		return dst, corrupt("chained label list is not a whole number of label ids")
	}
	for i := 0; i < len(c); i += 4 {
		dst = append(dst, binary.LittleEndian.Uint32(c[i:]))
	}
	return dst, nil
}

// addCand appends a candidate whose key value part is form.
func (p *Purger) addCand(ix *PropIndex, token uint32, form []byte, over bool) {
	off := len(p.arena)
	p.arena = append(p.arena, form...)
	p.cands = append(p.cands, cand{p: ix, token: token, off: off, n: len(form), over: over, live: true})
}

// collectNode records the entries of the retired node version (desc, body).
func (p *Purger) collectNode(ctx context.Context, id uint64, desc record.NodeDescriptor, raw []byte) error {
	b, err := record.ParseNodeBody(desc, raw, p.x.nodes.EntryBytes(), id)
	if err != nil {
		return err
	}
	if p.lbls, err = p.labels(ctx, &b, id, p.lbls[:0]); err != nil {
		return err
	}
	var block []byte
	for _, l := range p.lbls {
		p.addCand(nil, l, nil, false)
		for _, ix := range p.x.Indexed(EntityNode, l) {
			if block == nil {
				if block, err = nodePropBlock(ctx, p.x.chains, &b, id, &p.props); err != nil {
					return err
				}
			}
			if err := p.collectProp(ctx, ix, block, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// collectRel records the entries of the retired relationship version rr.
func (p *Purger) collectRel(ctx context.Context, rr *record.RelRecord) error {
	t := rr.Slot.Type
	p.addCand(nil, t, nil, false)
	indexed := p.x.Indexed(EntityRel, t)
	if len(indexed) == 0 {
		return nil
	}
	block, err := relPropBlock(ctx, p.x.chains, rr, &p.props)
	if err != nil {
		return err
	}
	for _, ix := range indexed {
		if err := p.collectProp(ctx, ix, block, rr.ID); err != nil {
			return err
		}
	}
	return nil
}

// collectProp records the entry of ix for the value block holds, if any.
func (p *Purger) collectProp(ctx context.Context, ix *PropIndex, block []byte, id uint64) error {
	has, err := propEnc(ctx, p.x.chains, block, id, ix.def.PropKey, &p.val, &p.enc)
	if err != nil || !has {
		return err
	}
	var formBuf [oversizeValueBytes]byte
	if len(p.enc) <= MaxInlineValueBytes {
		p.addCand(ix, ix.def.Token, p.enc, false)
		return nil
	}
	form, _ := appendKeyForm(formBuf[:0], p.enc)
	p.addCand(ix, ix.def.Token, form, true)
	return nil
}

// justifyNode marks the candidates the node version (desc, body) justifies.
func (p *Purger) justifyNode(ctx context.Context, id uint64, desc record.NodeDescriptor, raw []byte) error {
	b, err := record.ParseNodeBody(desc, raw, p.x.nodes.EntryBytes(), id)
	if err != nil {
		return err
	}
	if p.lbls, err = p.labels(ctx, &b, id, p.lbls[:0]); err != nil {
		return err
	}
	var block []byte
	for i := range p.cands {
		c := &p.cands[i]
		if !c.live || !slices.Contains(p.lbls, c.token) {
			continue
		}
		if c.p == nil {
			c.live = false
			continue
		}
		if block == nil {
			if block, err = nodePropBlock(ctx, p.x.chains, &b, id, &p.props); err != nil {
				return err
			}
		}
		if err := p.justifyProp(ctx, c, block, id); err != nil {
			return err
		}
	}
	return nil
}

// justifyRel marks the candidates the relationship version rr justifies.
func (p *Purger) justifyRel(ctx context.Context, rr *record.RelRecord) error {
	var block []byte
	var err error
	for i := range p.cands {
		c := &p.cands[i]
		if !c.live || c.token != rr.Slot.Type {
			continue
		}
		if c.p == nil {
			c.live = false
			continue
		}
		if block == nil {
			if block, err = relPropBlock(ctx, p.x.chains, rr, &p.props); err != nil {
				return err
			}
		}
		if err := p.justifyProp(ctx, c, block, rr.ID); err != nil {
			return err
		}
	}
	return nil
}

// justifyProp clears c.live when block holds c's indexed property with a
// value whose key form is c's.
func (p *Purger) justifyProp(ctx context.Context, c *cand, block []byte, id uint64) error {
	has, err := propEnc(ctx, p.x.chains, block, id, c.p.def.PropKey, &p.val, &p.enc)
	if err != nil || !has {
		return err
	}
	f := btree.EntryFlags(0)
	if c.over {
		f = btree.FlagOversize
	}
	if formMatches(p.arena[c.off:c.off+c.n], f, p.enc) {
		c.live = false
	}
	return nil
}

// remove deletes every candidate still live, each in its own PURGE REMOVE
// record of tx, taking its WAL credits before the tree latches the leaf
// (§15.1, 3390 C8). The caller holds the entity's stripe.
func (p *Purger) remove(ctx context.Context, tx undo.PurgeTx, e Entity, id uint64) error {
	tok := &p.x.labels
	if e == EntityRel {
		tok = &p.x.types
	}
	for i := range p.cands {
		c := &p.cands[i]
		if !c.live {
			continue
		}
		if err := p.x.wal.AcquireCredits(ctx, &p.credits, recordCredits); err != nil {
			return err
		}
		p.x.purgeLog(&p.lg, &p.credits, tx.TxID)
		var removed bool
		var err error
		if c.p == nil {
			removed, err = tok.clearBit(ctx, c.token, id, &p.lg)
			if removed {
				p.bits.Add(1)
			}
		} else {
			p.key = binary.BigEndian.AppendUint64(append(p.key[:0], p.arena[c.off:c.off+c.n]...), id)
			removed, err = c.p.tree.Delete(ctx, p.key, &p.lg)
			if removed {
				p.entries.Add(1)
			}
		}
		p.x.wal.ReleaseCredits(&p.credits)
		if err != nil {
			return err
		}
		c.live = false
	}
	return nil
}

var _ undo.RecordPurger = (*Purger)(nil)
