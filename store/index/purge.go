package index

import (
	"bytes"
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
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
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
// one of its indexed values — is stale unless a version that somebody may still
// need justifies it too: one from the head down to the newest version every
// reader sees. [Purger] collects V0's entries, walks those versions, and
// removes every entry none of them justifies, each in its own PURGE REMOVE
// record (txid T).
//
// Most writes leave most entries as they are, so an entry that V1, the version
// R's write produced, holds as well is no candidate: V1 is purged later, and its
// own purge looks at it. The bytes of the property in the two versions tell
// ([sameProp]), so a large value is not read for each version that names it
// (rmp #4064).
//
// The versions between that one and V0 are invisible to every snapshot as well.
// An entry they hold is removed now, or was removed before; their own purge
// finds nothing left to do. So the walk does not depend on how far purge is
// behind (rmp #4059), only on the versions a reader keeps, and those are read
// once for many purges (ahead.go). Whether the chain still leads to R is found
// at a constant cost, too (internal/versionpath).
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
// # Which versions somebody may need
//
// Both walks read only versions a snapshot may still need, and only undo
// records purge has not freed. They are bounded by M, the larger of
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
// reader too, and the walk ends there. The writer
// of a version read while it was in flight may be rolled back to its end since:
// the entity then has another head, and the walk begins again.

// chainCycle describes a version chain with more versions than there are undo records.
const chainCycle = "version chain longer than the undo history: a cycle"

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
	rb    undo.ReadBuffer
	paths versionpath.Paths
	ahead aheads
	// gathered are the hashes of the entries of the version read last.
	gathered []uint64
	v1       nextVersion
	// seen are the chains whose entries were computed in the walk that is on.
	seen    []seenChain
	gprops  []byte // the property block gather read from the chain gref
	gref    record.ChainRef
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

	visited, bits, entries, unreachable, walked, values atomic.Uint64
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
	// purged version.
	Visited, Bits, Entries, Unreachable uint64
	// Walked counts the undo records read to learn whether the chain reaches the
	// purged version and which entries the newer versions hold: a few for each purged
	// version, however long the chain is (rmp #3959, #4018, #4059).
	Walked uint64
	// Values counts the indexed values read from overflow chains: as many as there are
	// different values, however many versions name them (rmp #4064).
	Values uint64
}

// NewPurger returns the index purger of x; next applies the data-record side
// of purge (required: normally the store/record.SlotPurger chain).
func NewPurger(x *Indexes, next undo.RecordPurger) (*Purger, error) {
	if x == nil || next == nil {
		return nil, fmt.Errorf("%w: the index purger needs the indexes and the next record purger", ErrInvalidConfig)
	}
	return &Purger{x: x, next: next, seed: maphash.MakeSeed(), paths: versionpath.New(x.undo, x.status, func(h [undo.RecordHeaderWords]uint64) bool {
		return record.HeaderFromWords(h).Has(record.FlagInserted)
	})}, nil
}

// Stats returns the counters of p. It takes no lock.
func (p *Purger) Stats() PurgerStats {
	return PurgerStats{
		Visited: p.visited.Load(), Bits: p.bits.Load(), Entries: p.entries.Load(),
		Unreachable: p.unreachable.Load(), Walked: p.walked.Load(), Values: p.values.Load(),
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
//
// Long readings of versions that nothing but purge can change run without the
// stripe, so the writers of the entity do not wait for them.
func (p *Purger) purgeEntity(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, e Entity) error {
	defer p.trim()
	p.visited.Add(1)
	k := entityKey{id: rec.TargetID, e: e}
	for {
		l, err := p.purgeEntityOnce(ctx, tx, rec, e)
		if errors.Is(err, errAhead) {
			err = p.lookAhead(ctx, k, l.cat, rec, l.from, l.oldest)
			if err == nil {
				continue
			}
		}
		if !errors.Is(err, errHeadMoved) && !errors.Is(err, versionpath.ErrMore) {
			return err
		}
	}
}

// long is what a walk that returns errAhead asks for ([Purger.lookAhead]).
type long struct {
	k      entityKey
	cat    *catalog
	from   record.Header
	oldest uint64
}

// stepsUnderStripe is the number of versions a search for the purged one reads before it lets
// writers of the entity go on.
const stepsUnderStripe = 2048

// errHeadMoved reports a version walk that read a version while a rollback may
// have freed or changed its storage ([Purger.settle]); the entity is walked
// again.
var errHeadMoved = errors.New("index: the entity changed under purge")

// purgeEntityOnce is one attempt of purgeEntity: errHeadMoved when the entity
// changed under its walk, errAhead and versionpath.ErrMore when there is more to
// read, each before anything was removed.
func (p *Purger) purgeEntityOnce(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, e Entity) (long, error) {
	id := rec.TargetID
	mu := p.x.lockEntity(e, id)
	defer mu.Unlock()
	cat := p.x.cat.Load()
	p.cands, p.arena, p.v1.on = p.cands[:0], p.arena[:0], false
	prev := record.HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return long{}, err
	}
	if !prev.InUse() || prev.Has(record.FlagDeleted) {
		return long{}, nil // V0 carried nothing
	}
	// Reachability first: once the record purger of an earlier run cut the
	// chain below R (or cleared the slot), it has also freed the out-of-line
	// storage of R's before-image V0 in the same record, and that storage may
	// since belong to another record. V0 is decoded only while R is reachable
	// (task 3480 FINDING 5299: a restart re-walk read a freed, reused run).
	reached, err := p.reach(ctx, tx, rec, e, id)
	if err != nil || !reached {
		return long{}, err
	}
	if e == EntityNode {
		err = p.nodeVersion(ctx, id, prev, rec.Image, true)
	} else {
		err = p.relVersion(ctx, id, prev, rec.Image, true)
	}
	if err != nil || len(p.cands) == 0 {
		return long{}, err
	}
	stale, l, err := p.walkAll(ctx, e, id, tx.Horizon, cat, false)
	if err != nil || !stale {
		return l, err
	}
	return long{}, p.remove(ctx, tx, e, id)
}

// headVersion is the head of an entity as [Purger.reach] read it, into the
// purger's head buffers: its header and, for a live head, its record.
type headVersion struct {
	nr *record.NodeRecord
	rr *record.RelRecord
	h  record.Header
}

// readHead reads the newest version of entity id into the head buffers.
func (p *Purger) readHead(ctx context.Context, e Entity, id uint64) (hv headVersion, err error) {
	if e == EntityNode {
		if hv.nr, err = p.x.nodes.Read(ctx, id, &p.headNB); err == nil {
			hv.h = hv.nr.Slot.Header
		}
		return hv, err
	}
	if hv.rr, err = p.x.rels.Read(ctx, id, &p.headRB); err == nil {
		hv.h = hv.rr.Slot.Header
	}
	return hv, err
}

// reach reports whether the version chain of entity id still names rec: the
// head's undo pointer, or a back-link of the UPDATE records below it (read from
// the undo log, which holds them while T is unpurged), is rec.Ptr. It decodes
// no before-image. An unreachable rec — the slot cleared or the chain cut by an
// earlier run, an insert or a null pointer reached first — is counted and
// reported false. It leaves the version the write of rec produced in p.v1.
func (p *Purger) reach(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, e Entity, id uint64) (bool, error) {
	h, err := p.x.header(ctx, e, id)
	if err != nil {
		return false, err
	}
	reached := false
	switch {
	case !h.InUse():
	case h.UndoPtr == rec.Ptr:
		return true, p.nextHead(ctx, e, id, rec)
	case h.Has(record.FlagInserted) || h.UndoPtr.IsNull():
	default:
		reads := p.paths.Reads
		var by undo.Record
		by, reached, err = p.paths.Find(ctx, tx, rec, h.UndoPtr, h.Stamp, stepsUnderStripe, &p.rb)
		p.walked.Add(p.paths.Reads - reads)
		if errors.Is(err, versionpath.ErrCycle) {
			return false, fmt.Errorf("%w: %w", corrupt("index purge"), err)
		}
		if err != nil {
			return false, err
		}
		if reached {
			return true, p.nextImage(ctx, e, id, h, &by)
		}
	}
	if !reached {
		p.unreachable.Add(1)
	}
	return reached, nil
}

// nextVersion is the version V1 that the write of the purged record produced: what
// [Purger.collectNode] and [Purger.collectRel] leave out.
type nextVersion struct {
	on     bool
	body   record.NodeBody // of a node
	rel    *record.RelRecord
	labels []uint32
	chain  []byte // scratch of labels
	props  []byte // scratch of block
	block  []byte
	read   bool // block is read
	nb     record.NodeBuffer
	rb     record.RelBuffer
}

// nextHead makes the head of entity id, which the write of rec produced, p.v1.
func (p *Purger) nextHead(ctx context.Context, e Entity, id uint64, rec *undo.Record) error {
	n := &p.v1
	if e == EntityRel {
		rr, err := p.x.rels.Read(ctx, id, &n.rb)
		if err == nil && rr.Slot.Header.UndoPtr == rec.Ptr {
			p.nextRel(rr.Slot.Header, rr)
		}
		return err
	}
	nr, err := p.x.nodes.Read(ctx, id, &n.nb)
	if err != nil || nr.Slot.Header.UndoPtr != rec.Ptr {
		return err
	}
	return p.nextNode(ctx, id, nr.Slot.Header, nr.Slot.Desc, nr.Body)
}

// nextImage makes the version that the write of by replaced p.v1; head is the head of the
// entity.
func (p *Purger) nextImage(ctx context.Context, e Entity, id uint64, head record.Header, by *undo.Record) error {
	n := &p.v1
	h := record.HeaderFromWords(by.PrevHeader)
	if err := h.Validate(); err != nil {
		return err
	}
	if !h.InUse() || h.Has(record.FlagDeleted) {
		return nil
	}
	err := func() error {
		if e == EntityRel {
			rr, err := p.x.rels.ReadVersion(ctx, id, h, by.Image, &n.rb)
			if err == nil {
				p.nextRel(h, rr)
			}
			return err
		}
		ni, err := record.DecodeNodeImage(h, by.Image)
		if err != nil {
			return err
		}
		body, err := p.x.nodes.VersionBody(ctx, id, &ni, &n.nb)
		if err != nil {
			return err
		}
		return p.nextNode(ctx, id, h, ni.Slot.Desc, body)
	}()
	if head.Uncommitted() && mvcc.SameTx(head.Stamp, by.TxID) {
		return p.settle(ctx, e, id, head, err) // the writer may be rolling back
	}
	return err
}

func (p *Purger) nextRel(h record.Header, rr *record.RelRecord) {
	if h.InUse() && !h.Has(record.FlagDeleted) {
		p.v1.on, p.v1.read, p.v1.rel = true, false, rr
	}
}

func (p *Purger) nextNode(ctx context.Context, id uint64, h record.Header, desc record.NodeDescriptor, raw []byte) (err error) {
	n := &p.v1
	if !h.InUse() || h.Has(record.FlagDeleted) {
		return nil
	}
	if n.body, err = record.ParseNodeBody(desc, raw, p.x.nodes.EntryBytes(), id); err != nil {
		return err
	}
	if n.labels, err = p.labelsInto(ctx, &n.body, id, n.labels[:0], &n.chain); err != nil {
		return err
	}
	n.on, n.read, n.rel = true, false, nil
	return nil
}

// nextHolds reports whether p.v1 has the property key of the same bytes as the version of
// entity id whose property block is block, which lies in the chain ref, if any.
//
// The same bytes are the same value. For a value in a chain they are the reference of the chain.
// Both versions are unpurged, and the pages of a chain are freed by the purge of the last version
// that names it, or by the rollback of the one that made it. So the chain of the older version
// has existed since it was written, no other chain of any entity can have got its place, and a
// chain is never changed. A value that moved from the block into a chain, or back, has other
// bytes: it is a candidate, and the walk compares the values.
func (p *Purger) nextHolds(ctx context.Context, id uint64, key uint32, block []byte, ref record.ChainRef) (bool, error) {
	n := &p.v1
	if !n.on {
		return false, nil
	}
	mine, chained := n.body.PropsChain()
	if n.rel != nil {
		mine, chained = n.rel.PropsChain, !n.rel.PropsChain.Ptr.IsNull()
	}
	if chained && mine == ref {
		return true, nil // the same block
	}
	if !n.read {
		var err error
		if n.rel != nil {
			n.block, err = relPropBlock(ctx, p.x.chains, n.rel, &n.props)
		} else {
			n.block, err = nodePropBlock(ctx, p.x.chains, &n.body, id, &n.props)
		}
		if err != nil {
			return false, err
		}
		n.read = true
	}
	a, ok, err := record.FindProp(block, key)
	if err != nil || !ok {
		return false, err
	}
	b, ok, err := record.FindProp(n.block, key)
	if err != nil || !ok {
		return false, err
	}
	return sameProp(&a, &b), nil
}

// sameProp reports whether a and b, properties of two versions of one entity that both are
// unpurged, have the same bytes (see [Purger.nextHolds]).
func sameProp(a, b *record.PropEntry) bool {
	if a.Kind != b.Kind || a.OutOfLine != b.OutOfLine {
		return false
	}
	if a.OutOfLine {
		return a.Chain == b.Chain
	}
	return bytes.Equal(a.Data, b.Data)
}

// trim drops scratch that grew past maxRetainedBytes.
func (p *Purger) trim() {
	for _, b := range []*[]byte{&p.arena, &p.chain, &p.props, &p.val, &p.enc, &p.key, &p.v1.chain, &p.v1.props, &p.gprops} {
		if cap(*b) > maxRetainedBytes {
			*b = nil
		}
	}
}

// older reads the version below h in a walk of entity id from the version head,
// justifies the candidates with it, gathers its entries when gather is set, and
// returns its header.
func (p *Purger) older(ctx context.Context, e Entity, id uint64, head, h record.Header, gather bool) (record.Header, error) {
	if err := ctx.Err(); err != nil {
		return h, err
	}
	want := undo.Expect{Kind: undo.KindUpdate, TargetKind: e.target(), TargetID: id}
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
	prev := record.HeaderFromWords(u.PrevHeader)
	if err := prev.Validate(); err != nil {
		return h, err
	}
	p.gathered = p.gathered[:0]
	err = p.justifyOlder(ctx, e, id, head, h, prev, u.Image)
	if err == nil && gather {
		err = p.gather(ctx, entityKey{id: id, e: e}, prev, u.Image)
		if h.Uncommitted() && h.Stamp == head.Stamp {
			err = p.settle(ctx, e, id, head, err)
		}
	}
	return prev, err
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
//
//   - The read failed and the head is another version of the writer: rollback
//     frees the storage of each version of the writer as it undoes it, before
//     the writer's stamp leaves the head (rmp #3945). A read that succeeded
//     stands, so new writes of the writer cause no retry (rmp #3944).
//
//   - The read failed, the head is unchanged and its writer is rolling back, or has ended a
//     rollback since: a write that changes a version in place allocates its chains after the
//     undo record of that version, so the rollback frees them while the head still names
//     them (rmp #4076). The rollback may wait for the stripe of the entity before it gets to
//     the head, so settle does not ask for a new walk under it: it returns
//     [pagecache.ErrWouldBlock], and purge examines the record again in its next pass.
//
// Any other failure under an unchanged head is corruption.
func (p *Purger) settle(ctx context.Context, e Entity, id uint64, head record.Header, err error) error {
	now, herr := p.x.header(ctx, e, id)
	if herr != nil {
		return herr
	}
	if !now.Uncommitted() || !mvcc.SameTx(now.Stamp, head.Stamp) || err != nil && now != head {
		return errHeadMoved
	}
	if err != nil {
		if st, _ := p.x.status.Resolve(head.Stamp); st == mvcc.StatusAborting || st == mvcc.StatusAborted {
			return fmt.Errorf("index: purge of an entity whose newest version is rolled back: %w", pagecache.ErrWouldBlock)
		}
	}
	return err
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
	return p.labelsInto(ctx, b, id, dst, &p.chain)
}

func (p *Purger) labelsInto(ctx context.Context, b *record.NodeBody, id uint64, dst []uint32, buf *[]byte) ([]uint32, error) {
	ref, chained := b.LabelChain()
	if !chained {
		return b.AppendLabels(dst), nil
	}
	c, err := p.x.chains.ReadChain(ctx, ref, id, (*buf)[:0])
	*buf = c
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
	ref, _ := b.PropsChain()
	for _, l := range p.lbls {
		stays := p.v1.on && slices.Contains(p.v1.labels, l)
		if !stays {
			p.addCand(nil, l, nil, false)
		}
		for _, ix := range p.x.Indexed(EntityNode, l) {
			if block == nil {
				if block, err = nodePropBlock(ctx, p.x.chains, &b, id, &p.props); err != nil {
					return err
				}
			}
			if stays {
				if same, err := p.nextHolds(ctx, id, ix.def.PropKey, block, ref); err != nil {
					return err
				} else if same {
					continue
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
	stays := p.v1.on && p.v1.rel.Slot.Type == t
	if !stays {
		p.addCand(nil, t, nil, false)
	}
	indexed := p.x.Indexed(EntityRel, t)
	if len(indexed) == 0 {
		return nil
	}
	block, err := relPropBlock(ctx, p.x.chains, rr, &p.props)
	if err != nil {
		return err
	}
	for _, ix := range indexed {
		if stays {
			if same, err := p.nextHolds(ctx, rr.ID, ix.def.PropKey, block, rr.PropsChain); err != nil {
				return err
			} else if same {
				continue
			}
		}
		if err := p.collectProp(ctx, ix, block, rr.ID); err != nil {
			return err
		}
	}
	return nil
}

// propEnc reads property key of block into p.enc ([propEnc]) and counts the chained ones.
func (p *Purger) propEnc(ctx context.Context, block []byte, id uint64, key uint32) (bool, error) {
	at, ok, err := record.FindProp(block, key)
	if err != nil || !ok {
		return false, err
	}
	if at.OutOfLine {
		p.values.Add(1)
	}
	return propEnc(ctx, p.x.chains, block, id, key, &p.val, &p.enc)
}

// collectProp records the entry of ix for the value block holds, if any.
func (p *Purger) collectProp(ctx context.Context, ix *PropIndex, block []byte, id uint64) error {
	has, err := p.propEnc(ctx, block, id, ix.def.PropKey)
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
	at, ok, err := record.FindProp(block, c.p.def.PropKey)
	if err != nil || !ok {
		return err
	}
	if at.OutOfLine {
		// The versions of one walk are all unpurged: a chain seen twice is the same.
		if h, ok := p.seenBefore(c.p, &at); ok {
			c.live = h != p.candHash(c)
			return nil
		}
	}
	has, err := p.propEnc(ctx, block, id, c.p.def.PropKey)
	if err != nil || !has {
		return err
	}
	if at.OutOfLine {
		var buf [oversizeValueBytes]byte
		p.sawChain(c.p, &at, buf[:0])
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
	p.visited.Add(1)
	p.x.seam.rechecks.Add(1)
	for {
		l, err := p.recheckOnce(ctx, tx, e, id)
		if errors.Is(err, errAhead) {
			if err = p.lookAhead(ctx, l.k, l.cat, nil, l.from, l.oldest); err == nil {
				err = errHeadMoved // again
			}
		}
		if !errors.Is(err, errHeadMoved) {
			return err
		}
		for i := range p.cands {
			p.cands[i].live = true
		}
	}
}

// recheckOnce is one attempt of recheck, under the stripe of the entity.
func (p *Purger) recheckOnce(ctx context.Context, tx undo.PurgeTx, e Entity, id uint64) (long, error) {
	mu := p.x.lockEntity(e, id)
	defer mu.Unlock()
	stale, l, err := p.walkAll(ctx, e, id, tx.Horizon, p.x.cat.Load(), true)
	if err != nil || !stale {
		return l, err
	}
	return long{}, p.remove(ctx, tx, e, id)
}

// walkAll justifies the candidates, collected under cat, against the versions
// of entity id that a snapshot may still read (see the file comment; floor is
// undo.PurgeTx.Horizon) and reports whether one is still unjustified and the
// walk may conclude so. The caller holds the entity's stripe. errHeadMoved
// when the entity changed under the walk ([Purger.settle]); errAhead when the
// caller has to read what the result names first.
func (p *Purger) walkAll(ctx context.Context, e Entity, id, floor uint64, cat *catalog, recheck bool) (bool, long, error) {
	// M: the frontier first, then the horizon capped by it
	// (mvcc.Horizon.Oldest), never below purge's high-water.
	oldest := max(p.x.horizon.Oldest(p.x.clock.ReadTS()), floor)
	p.forgetSeen()
	head, err := p.readHead(ctx, e, id)
	if err != nil {
		return false, long{}, err
	}
	if f := p.x.seam.head.Load(); f != nil {
		(*f)(id)
	}
	if err := p.justifyHead(ctx, e, id, head); err != nil {
		return false, long{}, err
	}
	k := entityKey{id: id, e: e}
	a := p.aheadOf(k, cat, oldest)
	if a != nil && recheck && !a.complete {
		k.recheck = true
		a = p.aheadOf(k, cat, oldest)
	}
	var (
		settled, flying int
		first           record.Header // the newest committed version
		flyTop          undo.Ptr      // the newest version of the writer in flight noted here
		jumped          bool
	)
	h := head.h
	for steps := int64(0); ; steps++ {
		if a == nil && !p.anyLive() {
			return false, long{}, nil
		}
		if !h.InUse() || h.Has(record.FlagInserted) || h.UndoPtr.IsNull() {
			break // no older version
		}
		follow, stale, err := p.below(h, oldest)
		if err != nil {
			return false, long{}, err
		}
		if !follow {
			if !stale {
				// The writer of h was in flight when the head was read and has been rolled back
				// since: its versions are gone, and the head is another one. To keep the
				// entries here would keep them for ever, as nothing asks about them again.
				now, err := p.x.header(ctx, e, id)
				if err == nil && now != head.h {
					err = errHeadMoved
				}
				return false, long{}, err
			}
			break
		}
		flies := p.inFlight(h.Stamp)
		if flies {
			if a != nil && mvcc.SameTx(a.fly, h.Stamp) && a.flyTop == h.UndoPtr {
				h, jumped = a.flyFirst, true // the versions between are known
			}
			flying++
			if a == nil && flying > aheadAfter {
				p.ahead.put(k, newAhead(cat)) // worth noting: begin again
				return false, long{}, errHeadMoved
			}
		} else {
			settled++
			if settled == 1 {
				first = h
			}
			if a != nil && !a.walking && !a.base.ptr.IsNull() && a.base.ptr == h.UndoPtr {
				break // the settled versions from here on are known
			}
			if settled > aheadAfter {
				return false, long{k: k, cat: cat, from: first, oldest: oldest}, errAhead
			}
		}
		if steps > p.x.undo.RecordBound() {
			return false, long{}, corrupt(chainCycle)
		}
		p.x.seam.reads.Add(1)
		succ := h
		if h, err = p.older(ctx, e, id, head.h, succ, a != nil && flies); err != nil {
			return false, long{}, err
		}
		if a == nil || !flies {
			continue
		}
		if h.Uncommitted() && mvcc.SameTx(h.Stamp, succ.Stamp) {
			if !p.note(k, a, 0, succ.Stamp) {
				return false, long{k: k, cat: cat, oldest: oldest}, errAhead // no room for all
			}
			if flyTop.IsNull() {
				flyTop = h.UndoPtr
			}
			continue
		}
		// h is the newest committed version: every one of the writer in flight is noted.
		if !jumped {
			a.flyFirst, a.flyTop = succ, 0
		}
		if a.fly = succ.Stamp; !flyTop.IsNull() {
			a.flyTop = flyTop
		}
	}
	if a != nil && !p.ask(a, oldest) {
		return false, long{k: k, cat: cat, oldest: oldest}, errAhead
	}
	if a != nil && a.fly == 0 && settled <= 1 && a.base.ptr.IsNull() && !a.walking {
		p.ahead.drop(k) // no longer needed
	}
	return p.anyLive(), long{}, nil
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
