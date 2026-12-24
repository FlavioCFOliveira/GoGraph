package index

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/versionpath"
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
// The versions between are read once, however many records retire a version below
// them: history.go keeps what a walk learnt and proves the removal.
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
//
// # Rolled-back no-flip records (rmp #3739)
//
// A writer that adds a bit or entry already present logs a no-flip IDXBIT or
// IDXINS record (index.go), whose rollback changes nothing. Purge hands the
// index records of a ROLLED_BACK transaction to the purger, which re-checks
// the entry of every no-flip record under the entity's stripe: it walks the
// entity's versions from the head and removes the entry, in a PURGE REMOVE
// record of the rolled-back transaction, when none justifies it. That covers
// the removal whose purge ran while the rolled-back version was the
// uncommitted head: the walk above justified the entry by that version, and
// nothing else would visit the entry again.
//
// The walk reads only versions a snapshot may still need, and only undo
// records purge has not freed. It is bounded by M, the larger of
// undo.PurgeTx.Horizon — the highest horizon a purge pass of this process
// has used, at least the visible frontier when purge started — and the
// horizon sampled now (mvcc.Horizon.Oldest after the clock's frontier, which
// reads 0 while a reader slot is being claimed; the maximum discards that).
// Two facts hold for M: no live snapshot starts below it (each term bounds
// every reader present when it was taken and every later one), and no
// writer committed above it has been purged (purge reaches a committed writer
// only once its commit timestamp is at or below the horizon of its pass, and
// that horizon is at most PurgeTx.Horizon). So a version whose writer
// committed at or before M is visible to every reader: it is the last version
// the walk justifies with, and its undo record is never read. A writer in
// flight or rolling back, or committed above M, is unpurged; purge runs on
// this goroutine, so its undo record stays live for the whole walk and is
// read to reach the version below. A writer the commit-status table no longer
// knows was purged or ran before the restart: its version is visible to every
// reader too, and the walk ends there. A version of a writer whose rollback
// has ended, which no chain should hold, ends the walk keeping the entry, as
// does a chain longer than record.MaxSupersedeWalk: a kept entry is a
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
	paths   versionpath.Paths
	hist    histories
	g       gathering
	seed    maphash.Seed
	hashBuf []byte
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

	visited, bits, entries, unreachable, walkLimit, walked atomic.Uint64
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
	// Walked counts the undo records read to learn whether the chain reaches the
	// purged version and which entries the newer versions hold: a few for each purged
	// version, however long the chain is (rmp #3959, #4018).
	Walked uint64
}

// NewPurger returns the index purger of x; next applies the data-record side
// of purge (required: normally the store/record.SlotPurger chain).
func NewPurger(x *Indexes, next undo.RecordPurger) (*Purger, error) {
	if x == nil || next == nil {
		return nil, fmt.Errorf("%w: the index purger needs the indexes and the next record purger", ErrInvalidConfig)
	}
	return &Purger{x: x, next: next, seed: maphash.MakeSeed()}, nil
}

// Stats returns the counters of p. It takes no lock.
func (p *Purger) Stats() PurgerStats {
	return PurgerStats{
		Visited: p.visited.Load(), Bits: p.bits.Load(), Entries: p.entries.Load(),
		Unreachable: p.unreachable.Load(), WalkLimit: p.walkLimit.Load(), Walked: p.walked.Load(),
	}
}

// PurgeRecord implements [undo.RecordPurger]. The index records of a
// rolled-back transaction end here: no record purger after it handles them.
func (p *Purger) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	if rec.Kind == undo.KindIndexBit || rec.Kind == undo.KindIndexInsert {
		if tx.State != undo.TxRolledBack {
			return undo.ReleasedID{}, nil
		}
		return undo.ReleasedID{}, p.recheck(ctx, tx, rec)
	}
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
	mu := p.x.lockEntity(e, rec.TargetID)
	defer mu.Unlock()
	defer p.trim()
	p.visited.Add(1)
	for {
		if err := p.purgeEntityOnce(ctx, tx, rec, e); !errors.Is(err, errHeadMoved) {
			return err
		}
	}
}

// errHeadMoved reports a version walk that read a version while a rollback may
// have freed or changed its storage ([Purger.settle]); the entity is walked
// again.
var errHeadMoved = errors.New("index: the entity changed under purge")

// purgeEntityOnce is one attempt of purgeEntity; errHeadMoved when the entity
// changed under its walk, before anything was removed.
func (p *Purger) purgeEntityOnce(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, e Entity) error {
	id := rec.TargetID
	cat := p.x.cat.Load()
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
	reached, err = p.walk(ctx, rec, e, id, head, cat)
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
// unpurged), is rec.Ptr. The path of an earlier walk answers with one read
// (internal/versionpath). It decodes no before-image. An unreachable rec — the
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
	if h.InUse() && h.UndoPtr != rec.Ptr {
		if at, by, ok := p.paths.Superseder(rec); ok {
			p.walked.Add(1)
			u, err := p.x.undo.Read(ctx, at, undo.Expect{Kind: undo.KindUpdate, TargetKind: target, TargetID: id, TxID: by}, &p.rb)
			if err != nil {
				return hv, false, err
			}
			if u.BackLink() == rec.Ptr {
				return hv, true, nil
			}
		}
	}
	// A committed head does not roll back, whatever the form of its stamp.
	stamp := h.Stamp
	if st, _ := p.x.status.Resolve(stamp); h.Uncommitted() && st == mvcc.StatusCommitted {
		stamp = 0
	}
	p.paths.Start(stamp)
	for steps := 0; ; steps++ {
		switch {
		case !h.InUse():
			p.unreachable.Add(1)
			return hv, false, nil
		case h.UndoPtr == rec.Ptr:
			p.paths.Reached(rec)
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
		p.walked.Add(1)
		p.paths.Visit(&u)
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
// produced, and reports whether it reached that version. A kept history stands
// for the versions it holds (history.go); cat is the catalogue the candidates
// were collected under.
func (p *Purger) walk(ctx context.Context, rec *undo.Record, e Entity, id uint64, head headVersion, cat *catalog) (bool, error) {
	if err := p.justifyHead(ctx, e, id, head); err != nil {
		return false, err
	}
	if !p.anyLive() {
		// Every candidate is justified: nothing to remove whether or not the walk
		// reaches the version.
		return false, nil
	}
	k := entityKey{id: id, e: e}
	hist, at := p.hist.forPurge(k, cat, rec)
	if hist != nil {
		p.justifyKept(hist, at)
		if !p.anyLive() {
			return false, nil
		}
	}
	if err := p.startGathering(ctx, e, id, head, hist != nil || p.paths.Kept(rec)); err != nil {
		return false, err
	}
	h := head.h
	for steps := 0; ; steps++ {
		if !h.InUse() {
			p.unreachable.Add(1)
			return false, nil
		}
		if hist != nil && h.UndoPtr == hist.top().ptr || h.UndoPtr == rec.Ptr {
			break
		}
		if h.Has(record.FlagInserted) || h.UndoPtr.IsNull() {
			p.unreachable.Add(1)
			return false, nil
		}
		if steps >= record.MaxSupersedeWalk {
			p.walkLimit.Add(1)
			return false, nil
		}
		if !p.g.on && !p.anyLive() {
			return false, nil
		}
		var err error
		if h, err = p.older(ctx, e, id, head.h, h); err != nil {
			return false, err
		}
	}
	p.g.writer(rec)
	if err := p.keep(k, cat, hist, false); err != nil {
		return false, err
	}
	if hist != nil && hist.at == len(hist.vers)-1 {
		p.hist.drop(k) // purge has reached the newest version
	}
	return true, nil
}

// startGathering begins the gathering of a walk from head, with the head itself.
func (p *Purger) startGathering(ctx context.Context, e Entity, id uint64, head headVersion, on bool) error {
	var inFlight uint64
	if on {
		var err error
		if inFlight, err = p.inFlight(ctx, e, id, head.h); err != nil {
			return err
		}
	}
	p.g.start(on, inFlight)
	return p.gatherHead(ctx, e, id, head)
}

// keep adds what the walk that ended gathered to hist, the history of k, or makes one.
// It returns errHeadMoved when the registered indexes changed since the examination of
// the entity began: the versions may have been read under either catalogue.
func (p *Purger) keep(k entityKey, cat *catalog, hist *history, whole bool) error {
	if p.x.cat.Load() != cat {
		p.hist.drop(k)
		return errHeadMoved
	}
	if !p.g.on {
		if hist != nil {
			p.hist.drop(k)
		}
		return nil
	}
	if hist != nil {
		p.g.drop(hist.top().ptr)
	}
	p.hist.add(k, cat, hist, &p.g, whole)
	return nil
}

// older reads the version below h in a walk of entity id from the version head,
// justifies the candidates with it and gathers it, and returns its header.
func (p *Purger) older(ctx context.Context, e Entity, id uint64, head, h record.Header) (record.Header, error) {
	if err := ctx.Err(); err != nil {
		return h, err
	}
	want := undo.Expect{Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: id}
	if e == EntityRel {
		want.TargetKind = undo.TargetRel
	}
	if h.Uncommitted() {
		want.TxID = h.Stamp
	}
	p.walked.Add(1)
	u, err := p.x.undo.Read(ctx, h.UndoPtr, want, &p.rb)
	if err != nil {
		return h, err
	}
	if u.Flags&undo.FlagInserted != 0 {
		return h, corrupt("insert undo record named by a version that is not INSERTED")
	}
	p.g.writer(&u)
	prev := record.HeaderFromWords(u.PrevHeader)
	if err := prev.Validate(); err != nil {
		return h, err
	}
	return prev, p.justifyOlder(ctx, e, id, head, h, prev, u.Image)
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
// candidates (collect) or justifies the candidates with it and gathers it.
func (p *Purger) nodeVersion(ctx context.Context, id uint64, prev record.Header, img []byte, collect bool) error {
	gather := !collect && p.g.version(prev, p.x.status)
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
	if err := p.justifyNode(ctx, id, ni.Slot.Desc, body); err != nil || !gather {
		return err
	}
	return p.gatherNode(ctx, id, ni.Slot.Desc, body)
}

// justifyHead justifies the candidates with the newest version hv of entity id,
// unless it is a delete stamp or a free slot. A version of an uncommitted
// transaction may lose its value chains to a rollback while they are read;
// justifyHead then returns errHeadMoved instead of the read's error (rmp #3945).
func (p *Purger) justifyHead(ctx context.Context, e Entity, id uint64, hv headVersion) error {
	if !hv.h.InUse() || hv.h.Has(record.FlagDeleted) {
		return nil
	}
	var err error
	if e == EntityNode {
		err = p.justifyNode(ctx, id, hv.nr.Slot.Desc, hv.nr.Body)
	} else {
		err = p.justifyRel(ctx, hv.rr)
	}
	if err == nil || !hv.h.Uncommitted() {
		return err
	}
	return p.settle(ctx, e, id, hv.h, err)
}

// justifyOlder justifies the candidates with an older version of entity id
// during a walk from the version head: the version prev, img that the write of
// succ replaced. When succ is committed, only purge frees or changes what the
// version references. Otherwise succ is the head writer's, and its rollback may
// have freed or changed it before it was read ([Purger.settle]).
func (p *Purger) justifyOlder(ctx context.Context, e Entity, id uint64, head, succ, prev record.Header, img []byte) error {
	var err error
	if e == EntityNode {
		err = p.nodeVersion(ctx, id, prev, img, false)
	} else {
		err = p.relVersion(ctx, id, prev, img, false)
	}
	if !succ.Uncommitted() || succ.Stamp != head.Stamp {
		return err
	}
	return p.settle(ctx, e, id, head, err)
}

// settle rules on the read of a version of entity id that the uncommitted
// writer of head wrote or replaced; err is what the read returned. It returns
// errHeadMoved when the read may have met storage that the writer's rollback
// freed or that a later write rewrote, and err otherwise.
//
//   - The head is no longer a version of the writer: the version it replaced is,
//     or was, the head again, and a node's run may have been rewritten in place
//     ([record.NodeStore.VersionBody], rmp #3940). The read is not trusted even
//     when it succeeded: an entry the version justifies would be removed.
//   - The read failed and the head is another version of the writer: rollback
//     frees the storage of each version of the writer as it undoes it, before
//     the writer's stamp leaves the head (rmp #3945). A read that succeeded
//     stands, so new writes of the writer cause no retry (rmp #3944).
//
// A failure under an unchanged head is corruption.
func (p *Purger) settle(ctx context.Context, e Entity, id uint64, head record.Header, err error) error {
	now, herr := p.x.header(ctx, e, id)
	if herr != nil {
		return herr
	}
	if !now.Uncommitted() || !mvcc.SameTx(now.Stamp, head.Stamp) || err != nil && now != head {
		return errHeadMoved
	}
	return err
}

// relVersion is nodeVersion for a relationship.
func (p *Purger) relVersion(ctx context.Context, id uint64, prev record.Header, img []byte, collect bool) error {
	gather := !collect && p.g.version(prev, p.x.status)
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
	if err := p.justifyRel(ctx, rr); err != nil || !gather {
		return err
	}
	return p.gatherRel(ctx, rr)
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
// (§15.1, 3390 C8). An entry of an index whose tree was dropped or released is
// gone with it (rmp #3956); the engine unregisters an index before purge can
// release its tree. The caller holds the entity's stripe.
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
			if removed, err = c.p.tree.Delete(ctx, p.key, &p.lg); treeGone(err) {
				err = nil
			}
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

// recheck re-checks the entry a no-flip index record of rolled-back tx names
// and removes it when no version of its entity justifies it (see the file
// comment). A record that set the entry was undone by rollback, and an entry
// of an index dropped since is gone with its tree: both change nothing.
func (p *Purger) recheck(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) error {
	if f := p.x.seam.hook.Load(); f != nil {
		defer (*f)()()
	}
	p.cands, p.arena = p.cands[:0], p.arena[:0]
	defer p.trim()
	var (
		e  Entity
		id uint64
	)
	if rec.Kind == undo.KindIndexBit {
		noFlip, err := checkBitKey(rec.KeyWords[0], rec.KeyWords[1], rec.Bit)
		if err != nil || !noFlip {
			return err
		}
		switch rec.TreeID {
		case btree.TreeLabelIndex:
			e = EntityNode
		case btree.TreeRelTypeIndex:
			e = EntityRel
		default:
			return corrupt("IDXBIT undo record names a tree that is not a token index")
		}
		id = rec.KeyWords[1]<<6 | uint64(rec.Bit)
		p.addCand(nil, uint32(rec.KeyWords[0]>>32), nil, false)
	} else {
		if !isNoFlipKey(rec.Key) {
			return nil
		}
		ix, ok := p.x.Property(rec.TreeID)
		if !ok {
			return nil
		}
		key := rec.Key[1:]
		e, id = ix.def.Entity, binary.BigEndian.Uint64(key[len(key)-idBytes:])
		_, f, found, err := ix.tree.Get(ctx, key, p.val[:0])
		if err != nil || !found {
			if treeGone(err) {
				err = nil
			}
			return err
		}
		form, _, ok := splitEntryKey(key, f)
		if !ok {
			return corrupt("no-flip IDXINS undo record key does not match its entry")
		}
		p.addCand(ix, ix.def.Token, form, f&btree.FlagOversize != 0)
	}
	mu := p.x.lockEntity(e, id)
	defer mu.Unlock()
	p.visited.Add(1)
	p.x.seam.rechecks.Add(1)
	unjustified, err := p.walkAll(ctx, e, id, tx.Horizon)
	for errors.Is(err, errHeadMoved) {
		for i := range p.cands {
			p.cands[i].live = true
		}
		unjustified, err = p.walkAll(ctx, e, id, tx.Horizon)
	}
	if err != nil || !unjustified {
		return err
	}
	return p.remove(ctx, tx, e, id)
}

// walkAll justifies the candidates against the versions of entity id that a
// snapshot may still read (see the file comment; floor is
// undo.PurgeTx.Horizon) and reports whether one is still unjustified and the
// walk may conclude so. The caller holds the entity's stripe. errHeadMoved
// when the entity changed under the walk ([Purger.settle]).
func (p *Purger) walkAll(ctx context.Context, e Entity, id, floor uint64) (bool, error) {
	cat := p.x.cat.Load()
	// M: the frontier first, then the horizon capped by it
	// (mvcc.Horizon.Oldest), never below purge's high-water.
	oldest := max(p.x.horizon.Oldest(p.x.clock.ReadTS()), floor)
	var head headVersion
	if e == EntityNode {
		nr, err := p.x.nodes.Read(ctx, id, &p.headNB)
		if err != nil {
			return false, err
		}
		head.nr, head.h = nr, nr.Slot.Header
	} else {
		rr, err := p.x.rels.Read(ctx, id, &p.headRB)
		if err != nil {
			return false, err
		}
		head.rr, head.h = rr, rr.Slot.Header
	}
	if err := p.justifyHead(ctx, e, id, head); err != nil {
		return false, err
	}
	if !p.anyLive() {
		return false, nil
	}
	k := entityKey{id: id, e: e}
	hist, at := p.hist.forRecheck(k, cat, oldest)
	if hist != nil {
		p.justifyKept(hist, at)
		if !p.anyLive() {
			return false, nil
		}
	}
	if err := p.startGathering(ctx, e, id, head, hist != nil || p.hist.kept[k] == nil); err != nil {
		return false, err
	}
	h, whole := head.h, false
	for steps := 0; ; steps++ {
		if !p.g.on && !p.anyLive() {
			return false, nil
		}
		if hist != nil && h.InUse() && h.UndoPtr == hist.top().ptr {
			break
		}
		if !h.InUse() || h.Has(record.FlagInserted) || h.UndoPtr.IsNull() {
			whole = true // no older version
			break
		}
		follow, stale, err := p.below(h, oldest)
		if err != nil {
			return false, err
		}
		if !follow {
			if !stale {
				return false, nil
			}
			break
		}
		if steps >= record.MaxSupersedeWalk {
			p.walkLimit.Add(1)
			return false, nil
		}
		p.x.seam.reads.Add(1)
		if h, err = p.older(ctx, e, id, head.h, h); err != nil {
			return false, err
		}
	}
	if err := p.keep(k, cat, hist, whole); err != nil {
		return false, err
	}
	return p.anyLive(), nil
}

// below decides, for a version with header h in a re-check walk, whether
// the walk reads the version below it (follow) and, when it does not, whether
// the candidates still unjustified are stale (see the file comment); oldest
// is the oldest snapshot a reader may hold.
func (p *Purger) below(h record.Header, oldest uint64) (follow, stale bool, err error) {
	if !h.Uncommitted() {
		// A commit timestamp, or FrozenTS (§7.4 hint).
		return h.Stamp > oldest, h.Stamp <= oldest, nil
	}
	st, ts := p.x.status.Resolve(h.Stamp)
	switch st {
	case mvcc.StatusActive, mvcc.StatusAborting:
		return true, false, nil
	case mvcc.StatusCommitted:
		return ts > oldest, ts <= oldest, nil
	case mvcc.StatusAbsent:
		return false, true, nil
	case mvcc.StatusAborted:
		return false, false, nil
	}
	return false, false, corrupt("version stamp names a transaction never minted")
}

var _ undo.RecordPurger = (*Purger)(nil)
