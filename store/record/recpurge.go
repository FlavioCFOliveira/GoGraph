package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/versionpath"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The data-record side of purge for id-addressed records (sprint 382 task
// 3436; docs/storage-format-v1.md §7.5, §10.1, §10.3, §12.9, §14.5 PURGE
// REMOVE, §15.6; decision D5b; 3428 NOTE 4557).
//
// For one UPDATE undo record R of a purged transaction T on a node or
// relationship, [SlotPurger] logs at most one PURGE REMOVE record (txid T)
// holding, in latch order (§15.1): the free-id leaf (index.bin) when an id is
// released, the record page, the dynamic page of every run it frees, and the
// props.bin SPACE_MAP pages of every page it frees.
//
//   - Committed T, R a delete (FlagDelete): the slot is zeroed except its
//     epoch (§7.5), the runs and overflow chains of the tombstone and of the
//     before-image are freed, and the id's free bit is set (§12.9), unless the
//     epochs of the node id are used up (see "Ids are not used for ever"). A
//     relationship's dense entries are removed first, in their own PURGE
//     REMOVE records, so the id is released last (DECISION 4636,
//     [idReleaseGate]).
//   - Committed T, R an overwrite (FlagPurgeAction without FlagDelete): the
//     head's undo pointer is set to 0 — the version chain is cut below T's
//     version, which no snapshot needs once T.commitTS <= horizon — and the
//     run and chains of the before-image that the head does not reference are
//     freed (§10.1: a moved body's old run; §10.3: a replaced big value).
//   - Rolled-back T, R an insert (FlagInserted): rollback cleared the slot;
//     the id's free bit is set and, in the same record, the free slot's epoch
//     is bumped (sprint decision D558).
//
// # Guard and idempotency
//
// The work of a committed T is done only while the head is T's version:
// in use and its undo pointer names R — undo positions are unique while R's
// page is live, and R's page is freed only after T's purge — with a stamp
// that is T's txid, T's commit timestamp, or FrozenTS (a hint of a previous
// incarnation, §7.4); any other stamp with that pointer is corruption. The
// PURGE REMOVE record changes the head (slot zeroed, or undo pointer 0), so a
// re-run after a crash finds the guard false and changes nothing. A rolled-
// back insert is guarded by "slot free with the epoch rollback left": the
// inserted version's epoch, [NextEpoch] of the free slot's epoch the undo
// record's prevHeader holds. Its PURGE REMOVE record sets the free bit and
// bumps that epoch together, so the epoch is the marker (D558): a re-walk of
// the transaction after a restart — when the record was durable and the
// stream head's ADVANCE was not — finds a different epoch and changes
// nothing, even when an allocator already took the id again (ID_TAKE
// cleared the bit) and has not yet written the slot. The free bit alone
// cannot be the marker: it is clear again once the id is taken.
//
// # Ids are not used for ever (rmp #4246)
//
// The key of a node without a stored one is made of its id and the epoch of its record
// (derivedkeys.go), so no two lives of a node id may have the same epoch. An epoch has 24 bits.
// A node id whose slot is left free with [MaxEpoch], the last one, is therefore not released: its
// record is written as always, but without the free-id leaf. No later purge comes back to it. The
// store loses one slot of 128 B after 16 777 215 lives in it.
//
// # Superseded versions (DECISION 542, FINDING 4596)
//
// When the head is no longer T's version — a later writer overwrote it before
// T was purged, or T wrote the record more than once (only its last UPDATE
// record matches the head) — purge walks the version chain from the head to
// the UPDATE record R2 whose prevHeader.undoPtr names R (R2 replaced the
// version V1 that R's write produced). It frees what R's before-image V0
// references and V1 does not, and cuts R2's back-link (prevHeader.undoPtr :=
// 0, [undo.Store.CutBackLink]) in the same PURGE REMOVE record, which holds the
// dynamic pages, R2's undo page and the space-map pages (§15.1 order). While
// R2's writer is uncommitted purge also holds the record page, latched first,
// and starts again when the head is no longer that writer's: a rollback restores R2's back-link
// into the slot, and would bring back the link the cut removes (rmp #3942). The cut
// is the idempotency marker: a re-run finds no record naming R. Purge runs in
// commit order, so every version above V1 belongs to a transaction not yet
// purged and the walk reads only live undo records. It has no other bound: a chain
// that was skipped would keep what the version references for ever (rmp #4057).
//
// # Large versions (rmp #4057)
//
// A version may reference any number of chains of any length, and one WAL record holds a
// bounded number of blocks. When the chain pages to be freed are more than
// maxPurgeChainPages, or lie on more than maxPurgeMapPages space-map pages, they are
// marked RETIRED first, the record above then changes the slot, or cuts the back-link,
// and frees the runs only, and the pages are freed last (retire.go). The set of pages
// depends only on versions that nothing changes any more, so purge finds the same set
// when a crash or an error makes it start again; a page already RETIRED counts as done.
// What a crash leaves RETIRED after the reference is gone, the next open finds in the
// space maps. The reclaimer frees it only when purge has passed every transaction that
// was committed at the open ([PageReclaimer.Recover]): until then a version that purge
// has yet to finish may still name it.
// The memory for it is one reference per chain, and the pages of one batch of whole
// chains: maxPurgeChainPages and one chain (2 MiB of page numbers for a value of 4 GiB).
//
// # Empty dynamic pages (DECISION 542, FINDING 4596)
//
// A dynamic page whose last run purge frees is retired in the same record:
// DYN_RETIRE on the page (under its exclusive latch, the W7 rule) and MAP_SET
// FREE on its space-map page (dynretire.go). Under churn every emptied page
// returns to the allocator.

// Purge bounds.
const (
	// maxPurgeChainPages is the most chain pages one PURGE REMOVE record frees
	// (64 MiB of chain payload); the pages of a larger version are freed in steps
	// (see "Large versions" above).
	maxPurgeChainPages = 4096
	// maxPurgeRuns is the most runs one record frees: the tombstone's and the
	// before-image's bodies, and the head runs of the packed chains of both
	// versions (§10.5: at most MaxPackedChains each).
	maxPurgeRuns = 2 + 2*MaxPackedChains
	// maxPurgeMapPages is the most space-map pages, of 1 GiB of props.bin each, on
	// which the chain pages of one record lie. With maxPurgeRuns run pages, as many map
	// pages for them, the leaf and the record page, a record has at most 102 blocks of
	// the 255 the WAL allows, and fits in half of the smallest WAL buffer.
	maxPurgeMapPages = 32
	// purgeBlockCredits is the WAL credit of one block: a full-page image or
	// an op stream of a page, plus its reference.
	purgeBlockCredits = pagefile.PageSize + 64 + wal.BlockRefBytes
	// mapSetOpBytes bounds one MAP_SET op (code, pageInGroup u32, code u8).
	mapSetOpBytes = 8
	// maxPurgeAttempts bounds the re-reads of a record that changed between
	// its read and its latch.
	maxPurgeAttempts = 64
)

// Errors of record purge.
var (
	// ErrPurgeUnsupported reports an undo record of a target kind no
	// configured purger handles.
	ErrPurgeUnsupported = errors.New("record: no purger for the undo record's target kind")
)

// PurgeVersion is one version of an id-addressed record as purge sees it:
// its slot words and the out-of-line storage it references.
//
// A PurgeVersion is owned by one goroutine; it is not safe for concurrent
// use. Chains keeps its capacity across uses.
type PurgeVersion struct {
	// Slot holds the slot words (header first, §7.1); Words of them are used
	// (16 for a node, 8 for a relationship).
	Slot  [NodeSlotWords]uint64
	Words int
	// Header is the decoded record header.
	Header Header
	// Run is the dynamic run holding the body; 0 when inline.
	Run PagePtr
	// Chains are the overflow chains the version references: chained label
	// lists and property blocks, and every out-of-line value, nested ones
	// included.
	Chains []ChainRef
}

// reset empties v, keeping its chain capacity.
func (v *PurgeVersion) reset() {
	*v = PurgeVersion{Chains: v.Chains[:0]}
}

// PurgeTarget is an id-addressed record store as purge sees it. The node
// store's target is built in; the relationship store (task 3420) implements
// it for relationships.
//
// Implementations are safe for use by one goroutine at a time (purge calls
// them from its worker only).
type PurgeTarget interface {
	// PurgeKinds returns the data file of the records, their id space and
	// the owner kind of their runs.
	PurgeKinds() (pagefile.FileKind, pagefile.IDKind, OwnerKind)
	// PurgeSlot returns the record page of id, the first word of its slot
	// and the slot's word count; ok is false for an id out of range.
	PurgeSlot(id uint64) (page uint64, word, words int, ok bool)
	// PurgeHead copies the newest version of id into v, holding no latch:
	// the slot words as one consistent image, and — when own reports true for
	// its header — the references of the body as it belonged to that slot
	// version. own reports whether purge may free what the version references,
	// which it does only for a version of the purged, committed transaction. The
	// chains of another transaction's version are not read: its rollback may
	// free them meanwhile (rmp #3945). A nil own reports false.
	PurgeHead(ctx context.Context, id uint64, own func(Header) (bool, error), v *PurgeVersion) error
	// PurgeImage fills v with the version an UPDATE record of id describes:
	// prev is its prevHeader, image its before-image. A run the image keeps
	// (the write moved the body) is read to find its references.
	PurgeImage(ctx context.Context, id uint64, prev Header, image []byte, v *PurgeVersion) error
}

// idReleaseGate is implemented by a [PurgeTarget] whose records are named by
// entries of other structures keyed by the record id (relationships: their
// dense adjacency entries). Purge of a committed delete calls
// beforeIDRelease, after the guard holds and before the PURGE REMOVE record
// that releases the id, so the id is released only after those entries are
// removed and is never reused while one remains (3436 DECISION 4636). It
// returns the number of entries removed; it must be idempotent, since a
// retry or a re-run after a crash calls it again.
type idReleaseGate interface {
	beforeIDRelease(ctx context.Context, tx undo.PurgeTx, id uint64) (uint64, error)
}

// SlotPurgerConfig configures [NewSlotPurger].
//
// A SlotPurgerConfig is a plain value; NewSlotPurger keeps the pointers.
type SlotPurgerConfig struct {
	// Nodes is the node store; required.
	Nodes *NodeStore
	// Chains is the props.bin chain store; required. Its allocator frees
	// chain pages.
	Chains *ChainStore
	// Free is the free-id tree access; required.
	Free *FreeIDs
	// Undo is the undo store: purge reads the version chain of a superseded
	// version and cuts its back-link through it; required.
	Undo *undo.Store
	// Rels is the relationship store's purge target; nil refuses
	// relationship records with ErrPurgeUnsupported.
	Rels PurgeTarget
	// Next purges undo records of the other target kinds (dense entries,
	// schema records, user keys: tasks 3425, 3438); nil refuses them with
	// ErrPurgeUnsupported.
	Next undo.RecordPurger
	// Status, optional, is the commit-status table. When set, an overwrite
	// purge that already holds the record page's exclusive latch hints the
	// head's stamp (txid → commit timestamp or FrozenTS, §7.4, [HintStamp]);
	// nil applies no hint, which changes no answer of any reader.
	Status *mvcc.CommitStatus
	// Reclaim is the page reclaimer, which holds RETIRED pages it found at the open;
	// nil when none was given to recovery.
	Reclaim *PageReclaimer
}

// PurgeStats is a point-in-time view of a [SlotPurger]. It is a plain
// value.
type PurgeStats struct {
	// Removed counts PURGE REMOVE records; Skipped guarded records that
	// changed nothing (re-runs and superseded versions).
	Removed, Skipped uint64
	// Slots counts slots cleared; Released ids returned; Runs runs freed;
	// ChainPages chain pages freed; Retired empty dynamic pages returned to
	// FREE; Cuts back-links cut for superseded versions;
	// DenseRemoved dense entries of deleted relationships removed before
	// their ids were released.
	Slots, Released, Runs, ChainPages, Retired, Cuts, DenseRemoved uint64
	// Hinted counts head stamps rewritten by the §7.4 hint.
	Hinted uint64
	// Walked counts the undo records read to find what replaced a version. It
	// grows by a few for each version purged, however long the chain is (rmp #3959).
	Walked uint64
}

// SlotPurger implements [undo.RecordPurger] for node and relationship
// records (see recpurge.go) and delegates the other target kinds.
//
// SlotPurger is called by one goroutine at a time, as undo.RecordPurger
// requires; its scratch memory is not safe for concurrent use. Stats may be
// read from any goroutine.
type SlotPurger struct {
	nodes  *NodeStore
	chains *ChainStore
	free   *FreeIDs
	undo   *undo.Store
	node   nodeTarget
	rels   PurgeTarget
	next   undo.RecordPurger
	status *mvcc.CommitStatus // nil: no stamp hint

	// Scratch, owned by the calling goroutine.
	head, prev PurgeVersion
	freeChains []ChainRef
	chainPages []uint64 // freed by the PURGE REMOVE record
	inSteps    bool     // the version is large: the pages of freeChains are RETIRED, not in chainPages
	stepsFor   undo.Ptr // the undo record whose purge inSteps is about, 0 for none
	// toFree are chains, owned by toFreeOwner, whose pages are RETIRED and named by
	// nothing; unfreed are such pages of chains taken off toFree.
	toFree      []ChainRef
	toFreeOwner uint64
	unfreed     []uint64
	free1       freeScratch
	reclaim     *PageReclaimer // nil: no page is held for an open
	runs        [maxPurgeRuns]purgeRun
	nruns       int
	maps        []purgeMap
	ops         []wal.OpBuffer
	changes     []pagecache.PageChange
	frames      []uint32
	log         pagecache.LogBuffer
	main        []byte
	credits     wal.Credits
	rb          undo.ReadBuffer
	paths       versionpath.Paths
	cut         undo.BackLinkCut
	retiredPgs  [maxPurgeRuns]uint64
	nretired    int

	removed, skipped, slots, released, runsFreed, chainFreed atomic.Uint64
	retiredN, cuts, denseRemoved, hinted, walked             atomic.Uint64
}

// purgeRun is one run a PURGE REMOVE record frees: a record body (the
// target's owner kind) or a packed chain's head run (OwnerChain).
type purgeRun struct {
	ref  PagePtr
	kind OwnerKind
}

// purgeMap is one props.bin SPACE_MAP page of a PURGE REMOVE record: the
// chain pages it frees and the dynamic pages whose class it may change.
type purgeMap struct {
	page  uint64
	group uint64
	first int // index into chainPages
	n     int // chain pages on this map page
	frame uint32
}

// NewSlotPurger returns the record purger over cfg. It fails with an error
// wrapping [ErrInvalidConfig] for a missing required field.
func NewSlotPurger(cfg SlotPurgerConfig) (*SlotPurger, error) { //nolint:gocritic // hugeParam: published signature, called once per store open
	if cfg.Nodes == nil || cfg.Chains == nil || cfg.Free == nil || cfg.Undo == nil {
		return nil, fmt.Errorf("%w: record purger needs the node store, chain store, free-id trees and undo store", ErrInvalidConfig)
	}
	p := &SlotPurger{nodes: cfg.Nodes, chains: cfg.Chains, free: cfg.Free, undo: cfg.Undo, rels: cfg.Rels, next: cfg.Next, status: cfg.Status,
		reclaim: cfg.Reclaim}
	var status versionpath.Status
	if cfg.Status != nil {
		status = cfg.Status
	}
	p.paths = versionpath.New(cfg.Undo, status, func(h [undo.RecordHeaderWords]uint64) bool { return HeaderFromWords(h).Has(FlagInserted) })
	p.node = nodeTarget{s: cfg.Nodes, cs: cfg.Chains, buf: new(NodeBuffer)}
	return p, nil
}

// Stats returns the counters of p. It takes no lock.
func (p *SlotPurger) Stats() PurgeStats {
	return PurgeStats{
		Removed: p.removed.Load(), Skipped: p.skipped.Load(), Slots: p.slots.Load(),
		Released: p.released.Load(), Runs: p.runsFreed.Load(), ChainPages: p.chainFreed.Load(),
		Retired: p.retiredN.Load(), Cuts: p.cuts.Load(),
		DenseRemoved: p.denseRemoved.Load(), Hinted: p.hinted.Load(), Walked: p.walked.Load(),
	}
}

// PurgeRecord implements [undo.RecordPurger].
func (p *SlotPurger) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	p.inSteps, p.stepsFor = false, 0
	if err := p.freeDropped(ctx); err != nil { // what an earlier call left
		return undo.ReleasedID{}, err
	}
	var t PurgeTarget
	switch rec.TargetKind {
	case undo.TargetNode:
		t = &p.node
	case undo.TargetRel:
		t = p.rels
	default:
		if p.next == nil {
			return undo.ReleasedID{}, fmt.Errorf("%w: target kind %d", ErrPurgeUnsupported, rec.TargetKind)
		}
		return p.next.PurgeRecord(ctx, tx, rec)
	}
	if t == nil {
		return undo.ReleasedID{}, fmt.Errorf("%w: target kind %d", ErrPurgeUnsupported, rec.TargetKind)
	}
	switch tx.State {
	case undo.TxCommitted:
		return p.purgeCommitted(ctx, t, tx, rec)
	case undo.TxRolledBack:
		if rec.Flags&undo.FlagInserted == 0 {
			return undo.ReleasedID{}, nil
		}
		return p.purgeRolledBackInsert(ctx, t, tx, rec)
	}
	return undo.ReleasedID{}, fmt.Errorf("%w: purge of a transaction in state %d", ErrInvalidConfig, tx.State)
}

// headIsTx reports whether h is the version T wrote with undo record ptr: the
// purge version guard, [VersionGuard] (one rule for every purger).
func headIsTx(h Header, tx undo.PurgeTx, ptr undo.Ptr) (bool, error) {
	return VersionGuard(h, tx, ptr)
}

// errPurgeSkip is the internal signal of a guarded purge whose guard failed
// under the latches: nothing changed.
var errPurgeSkip = errors.New("record: purge guard failed under the latches")

// applyMode is the slot change of one PURGE REMOVE record.
type applyMode uint8

const (
	// applyOverwrite cuts the head's undo pointer (T's version is the head).
	applyOverwrite applyMode = iota
	// applyDelete zeroes the slot except its epoch.
	applyDelete
	// applySuperseded changes no slot: it cuts the back-link of the undo
	// record that superseded T's version.
	applySuperseded
	// applyReleaseInsert bumps the epoch of the free slot a rolled-back
	// insert left (D558); the slot stays free.
	applyReleaseInsert
)

// cutSpec names the back-link a superseded purge cuts: the UPDATE record at
// ptr, of transaction txid, whose prevHeader.undoPtr is want. inFlight reports
// that the transaction was not seen committed: its rollback restores want into
// the slot, so the cut is made under the record page's latch while the head is
// still a version of the transaction ([undo.CLRLogger.CurrentBackLink]; rmp
// #3942).
type cutSpec struct {
	ptr, want undo.Ptr
	txid      uint64
	kind      undo.TargetKind
	inFlight  bool
}

// purgeCommitted runs the delete or overwrite work of a committed T.
func (p *SlotPurger) purgeCommitted(ctx context.Context, t PurgeTarget, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	_, idKind, _ := t.PurgeKinds()
	id := rec.TargetID
	own := func(h Header) (bool, error) { return headIsTx(h, tx, rec.Ptr) }
	for attempt := 0; attempt < maxPurgeAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return undo.ReleasedID{}, err
		}
		p.head.reset()
		if err := t.PurgeHead(ctx, id, own, &p.head); err != nil {
			return undo.ReleasedID{}, err
		}
		ok, err := own(p.head.Header)
		if err != nil {
			return undo.ReleasedID{}, err
		}
		deleting := rec.Flags&undo.FlagDelete != 0
		if !ok {
			if deleting {
				// A delete stamp is never overwritten: the slot was already
				// cleared by an earlier run of this purge.
				p.skipped.Add(1)
				return undo.ReleasedID{}, nil
			}
			err := p.purgeSuperseded(ctx, t, tx, rec)
			switch {
			case errors.Is(err, errRetry):
				continue
			case errors.Is(err, errPurgeSkip):
				p.skipped.Add(1)
				return undo.ReleasedID{}, nil
			}
			return undo.ReleasedID{}, err
		}
		if deleting && !p.head.Header.Has(FlagDeleted) {
			return undo.ReleasedID{}, corrupt("delete undo record whose head is not a delete stamp")
		}
		if g, ok := t.(idReleaseGate); ok && deleting {
			// The id is released last (DECISION 4636): the entries naming it
			// go first, each in its own PURGE REMOVE record of tx.
			n, err := g.beforeIDRelease(ctx, tx, id)
			p.denseRemoved.Add(n)
			if err != nil {
				return undo.ReleasedID{}, err
			}
		}
		p.prev.reset()
		if err := t.PurgeImage(ctx, id, HeaderFromWords(rec.PrevHeader), rec.Image, &p.prev); err != nil {
			return undo.ReleasedID{}, err
		}
		if err := p.collect(ctx, t, rec, deleting); err != nil {
			return undo.ReleasedID{}, err
		}
		if !deleting && p.nothingToFree() {
			// Nothing of this layer to free: the version chain is left as it
			// is (readers never follow it below the horizon).
			p.skipped.Add(1)
			return undo.ReleasedID{}, nil
		}
		blocks := 1 + p.distinctRunPages() + len(p.maps)
		release := deleting && !lastLife(idKind, p.head.Header.Epoch)
		if release {
			blocks++
		}
		if err := p.takeCredits(ctx, blocks); err != nil {
			return undo.ReleasedID{}, err
		}
		switch {
		case release:
			lg := purgeLeafLogger{p: p, ctx: ctx, t: t, tx: tx, id: id, mode: applyDelete}
			err = p.free.releaseNested(ctx, idKind, id, &lg)
			if errors.Is(err, errNoFreeBit) {
				p.wal().ReleaseCredits(&p.credits)
				return undo.ReleasedID{}, corrupt("deleted record's id is already free")
			}
		case deleting:
			err = p.apply(ctx, t, tx, id, applyDelete, nil, nil)
		default:
			err = p.apply(ctx, t, tx, id, applyOverwrite, nil, nil)
		}
		p.wal().ReleaseCredits(&p.credits)
		switch {
		case errors.Is(err, errRetry):
			continue
		case err != nil:
			return undo.ReleasedID{}, err
		}
		var released undo.ReleasedID
		if release {
			p.released.Add(1)
			released = undo.ReleasedID{Kind: idKind, ID: id}
		}
		return released, p.dropped(ctx, id)
	}
	return undo.ReleasedID{}, errKeepsChanging(id)
}

// errKeepsChanging reports that writers changed record id at every attempt to purge a
// version of it. The pass ends as at a busy latch, and the next one tries again: it is no
// reason to stop purge (rmp #4057).
func errKeepsChanging(id uint64) error {
	return fmt.Errorf("record: purge of %d: the record kept changing: %w", id, pagecache.ErrWouldBlock)
}

// lastLife reports whether an id of kind has no life left when its slot is free with epoch free:
// the next life would take epoch 0, and those after it the epochs of earlier lives. Only node ids
// end so: nothing outside the store is named by the epoch of a relationship.
func lastLife(kind pagefile.IDKind, free uint32) bool {
	return kind == pagefile.IDNode && free == MaxEpoch
}

// purgeRolledBackInsert sets the free bit of an id whose insert was rolled
// back, when its slot is free with the epoch rollback left, and bumps that
// epoch in the same PURGE REMOVE record (D558; see the file comment).
func (p *SlotPurger) purgeRolledBackInsert(ctx context.Context, t PurgeTarget, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	_, idKind, _ := t.PurgeKinds()
	id := rec.TargetID
	// The insert took the free slot of epoch prev.Epoch and wrote NextEpoch of
	// it; rollback cleared the slot keeping that epoch (§7.5).
	left := NextEpoch(HeaderFromWords(rec.PrevHeader).Epoch)
	for attempt := 0; attempt < maxPurgeAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return undo.ReleasedID{}, err
		}
		p.head.reset()
		if err := t.PurgeHead(ctx, id, nil, &p.head); err != nil {
			return undo.ReleasedID{}, err
		}
		if p.head.Header.InUse() {
			if p.head.Header.Stamp == tx.TxID {
				return undo.ReleasedID{}, corrupt("rolled-back insert still holds its slot")
			}
			p.skipped.Add(1)
			return undo.ReleasedID{}, nil
		}
		if p.head.Header.Epoch != left {
			// An earlier run released the id and bumped the epoch: a re-walk
			// changes nothing, whoever holds the id now.
			p.skipped.Add(1)
			return undo.ReleasedID{}, nil
		}
		// Nothing of the record's storage is freed: the record is the free-id
		// leaf and the record page.
		p.nruns, p.chainPages, p.maps = 0, p.chainPages[:0], p.maps[:0]
		if err := p.takeCredits(ctx, 2); err != nil {
			return undo.ReleasedID{}, err
		}
		// The bump may reach the last epoch, or pass it when rollback left the last one.
		release := !lastLife(idKind, left) && !lastLife(idKind, NextEpoch(left))
		var err error
		if release {
			lg := purgeLeafLogger{p: p, ctx: ctx, t: t, tx: tx, id: id, mode: applyReleaseInsert}
			err = p.free.releaseNested(ctx, idKind, id, &lg)
		} else {
			err = p.apply(ctx, t, tx, id, applyReleaseInsert, nil, nil)
		}
		p.wal().ReleaseCredits(&p.credits)
		switch {
		case errors.Is(err, errRetry):
			continue
		case errors.Is(err, errNoFreeBit):
			// The bit is set although the epoch was never bumped: an id
			// returned free by another path; nothing to release.
			p.skipped.Add(1)
			return undo.ReleasedID{}, nil
		case err != nil:
			return undo.ReleasedID{}, err
		case !release:
			return undo.ReleasedID{}, nil
		}
		p.released.Add(1)
		return undo.ReleasedID{Kind: idKind, ID: id}, nil
	}
	return undo.ReleasedID{}, errKeepsChanging(id)
}

// wal returns the WAL writer of the records.
func (p *SlotPurger) wal() *wal.Writer { return p.nodes.wal }

// takeCredits takes the WAL credits of one PURGE REMOVE record of blocks
// blocks, holding no latch. A record larger than the pre-acquirable share
// of the WAL buffer is appended without credits (the append may then wait
// while purge holds its latches; such records are rare by the bounds above).
func (p *SlotPurger) takeCredits(ctx context.Context, blocks int) error {
	n := int64(blocks)*purgeBlockCredits + int64(len(p.chainPages))*mapSetOpBytes +
		wal.RecordHeaderBytes + 16 + wal.PagedHeaderSize
	err := p.wal().AcquireCredits(ctx, &p.credits, n)
	if errors.Is(err, wal.ErrCreditsTooLarge) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record: purge record credits: %w", err)
	}
	return nil
}

// collect computes the runs and chain pages the record frees: for a delete
// everything the head and the before-image reference; for an overwrite what
// the before-image references and the head does not. Chain pages are walked
// holding no latch and grouped by space-map page; the pages of a large version
// are only marked RETIRED, and p.inSteps is set.
func (p *SlotPurger) collect(ctx context.Context, t PurgeTarget, rec *undo.Record, deleting bool) error {
	if p.inSteps && p.stepsFor == rec.Ptr {
		// The slot changed while the large version was retired. What rec's version names
		// alone is the same, whatever the head is now.
		_, err := p.groupMaps()
		return err
	}
	id := rec.TargetID
	p.nruns = 0
	_, _, bodyKind := t.PurgeKinds()
	var rerr error
	addRun := func(r PagePtr, kind OwnerKind) {
		if r.IsNull() {
			return
		}
		for i := range p.nruns {
			if p.runs[i].ref == r {
				return
			}
		}
		if p.nruns == maxPurgeRuns {
			rerr = corrupt("record versions with more packed chains than a version may have")
			return
		}
		p.runs[p.nruns] = purgeRun{ref: r, kind: kind}
		p.nruns++
	}
	p.freeChains, p.inSteps = p.freeChains[:0], false
	if deleting {
		addRun(p.head.Run, bodyKind)
		addRun(p.prev.Run, bodyKind)
		p.freeChains = appendChainSet(p.freeChains, p.head.Chains, nil)
		p.freeChains = appendChainSet(p.freeChains, p.prev.Chains, nil)
	} else {
		if p.prev.Run != p.head.Run {
			addRun(p.prev.Run, bodyKind)
		}
		p.freeChains = appendChainSet(p.freeChains, p.prev.Chains, p.head.Chains)
	}
	for _, c := range p.freeChains {
		if c.Packed() {
			addRun(c.Ptr, OwnerChain)
		}
	}
	if rerr != nil {
		return rerr
	}
	slices.SortFunc(p.runs[:p.nruns], func(a, b purgeRun) int { return cmpU64(uint64(a.ref), uint64(b.ref)) })

	most, _ := p.oneRecord()
	p.chainPages = p.chainPages[:0]
	for _, c := range p.freeChains {
		if err := p.chains.WalkChain(ctx, c, id, func(page uint64) bool {
			p.chainPages = append(p.chainPages, page)
			return true
		}); err != nil {
			return err
		}
		if len(p.chainPages) > most {
			p.inSteps = true
			if err := p.retireBatch(ctx); err != nil {
				return err
			}
		}
	}
	if !p.inSteps {
		if err := p.sortChainPages(); err != nil {
			return err
		}
		if fits, err := p.groupMaps(); fits || err != nil {
			return err
		}
		p.inSteps = true // too many space-map pages
	}
	if err := p.retireBatch(ctx); err != nil {
		return err
	}
	// The pages are walked once more when the head runs are gone.
	kept := p.freeChains[:0]
	for _, c := range p.freeChains {
		pages, ok, err := p.chains.wholePages(ctx, c, id)
		if err != nil {
			return err
		}
		if ok {
			kept = append(kept, pages)
		}
	}
	p.freeChains, p.stepsFor = kept, rec.Ptr
	_, err := p.groupMaps() // the runs alone always fit
	return err
}

// groupMaps builds p.maps: the distinct props.bin SPACE_MAP pages of the
// chain pages and of the dynamic pages of the freed runs, ascending. fits is
// false when the chain pages lie on too many of them for one record.
func (p *SlotPurger) groupMaps() (fits bool, err error) {
	errMany := errors.New("record: too many space-map pages")
	_, most := p.oneRecord()
	p.maps = p.maps[:0]
	add := func(page uint64, chainIdx int) error {
		g, mp, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, page)
		if !ok {
			return chainCorrupt(page, "page outside the space map")
		}
		for i := range p.maps {
			if p.maps[i].page == mp {
				if chainIdx >= 0 {
					if p.maps[i].n == 0 {
						p.maps[i].first = chainIdx
					}
					p.maps[i].n++
				}
				return nil
			}
		}
		if chainIdx >= 0 && len(p.maps) == most {
			return errMany
		}
		m := purgeMap{page: mp, group: g, frame: pagecache.UnmappedFrame}
		if chainIdx >= 0 {
			m.first, m.n = chainIdx, 1
		}
		p.maps = append(p.maps, m)
		return nil
	}
	// Chain pages are sorted, so the pages of one map page are contiguous.
	for i, page := range p.chainPages {
		if err := add(page, i); errors.Is(err, errMany) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	for i := range p.nruns {
		if err := add(p.runs[i].ref.Page(), -1); err != nil {
			return false, err
		}
	}
	slices.SortFunc(p.maps, func(a, b purgeMap) int { return cmpU64(a.page, b.page) })
	return true, nil
}

// distinctRunPages returns the number of distinct dynamic pages of p.runs.
func (p *SlotPurger) distinctRunPages() int {
	n := 0
	for i := range p.nruns {
		// p.runs is sorted by reference, so the runs of a page are adjacent.
		if i == 0 || p.runs[i].ref.Page() != p.runs[i-1].ref.Page() {
			n++
		}
	}
	return n
}

// purgeLeafLogger is the btree.Logger of a free-id leaf change that leads a
// PURGE REMOVE record: LogLeaf latches the rest of the record and logs it.
type purgeLeafLogger struct {
	p    *SlotPurger
	ctx  context.Context //nolint:containedctx // scoped to one PurgeRecord call
	t    PurgeTarget
	tx   undo.PurgeTx
	id   uint64
	mode applyMode
}

// HeldCredits implements btree.CreditHolder: a split of the free-id tree
// before the leaf change yields the record's credits (FINDING 4652 on task
// 3436).
func (l *purgeLeafLogger) HeldCredits() *wal.Credits { return &l.p.credits }

// LogLeaf implements btree.Logger.
func (l *purgeLeafLogger) LogLeaf(change pagecache.PageChange) error {
	return l.p.apply(l.ctx, l.t, l.tx, l.id, l.mode, &change, nil)
}

// purgeSuperseded frees what the before-image of rec (version V0) references
// and the version V1 that rec's write produced does not, when V1 is no longer
// the head: it finds the UPDATE record R2 that replaced V1 by walking the
// version chain from the head, or in the path of an earlier walk
// (internal/versionpath), and logs the frees with the cut of R2's
// back-link in one PURGE REMOVE record (see recpurge.go). It returns
// errPurgeSkip when nothing links to rec (already cut) or nothing is to be
// freed, errRetry when the record changed under the latches.
func (p *SlotPurger) purgeSuperseded(ctx context.Context, t PurgeTarget, tx undo.PurgeTx, rec *undo.Record) error {
	id := rec.TargetID
	if !p.head.Header.InUse() {
		return errPurgeSkip
	}
	reads := p.paths.Reads
	r2, found, err := p.paths.Find(ctx, tx, rec, p.head.Header.UndoPtr, p.head.Header.Stamp, 0, &p.rb)
	p.walked.Add(p.paths.Reads - reads)
	switch {
	case errors.Is(err, versionpath.ErrCycle):
		return fmt.Errorf("%w: %w", corrupt("record purge"), err)
	case err != nil:
		return err
	case !found:
		return errPurgeSkip
	}
	// V1: the version r2 replaced (its prevHeader and before-image, which
	// alias p.rb); then V0, rec's before-image (purge's own buffer).
	headHdr := p.head.Header
	p.head.reset()
	verr := t.PurgeImage(ctx, id, HeaderFromWords(r2.PrevHeader), r2.Image, &p.head)
	inFlight := headHdr.Uncommitted() && mvcc.SameTx(headHdr.Stamp, r2.TxID)
	if inFlight {
		// r2's writer may be in flight. Its rollback makes V1 the head again,
		// and a later write may rewrite V1's run in place before the run is
		// read above ([NodeStore.VersionBody]): the references then found are
		// not V1's, and a chain V1 still uses would be freed (rmp #3940).
		// Its new writes do not matter ([NodeStore.headStampedBy]).
		fk, _, _ := t.PurgeKinds()
		page, word, _, ok := t.PurgeSlot(id)
		if !ok {
			return fmt.Errorf("%w: slot of id %d", ErrInvalidConfig, id)
		}
		stands, err := p.nodes.io.stampedBy(ctx, fk, page, word, r2.TxID)
		if err != nil {
			return err
		}
		if !stands {
			return errRetry
		}
	}
	if verr != nil {
		return verr
	}
	cut := cutSpec{ptr: r2.Ptr, want: rec.Ptr, txid: r2.TxID, kind: r2.TargetKind, inFlight: inFlight}
	p.prev.reset()
	if err := t.PurgeImage(ctx, id, HeaderFromWords(rec.PrevHeader), rec.Image, &p.prev); err != nil {
		return err
	}
	if err := p.collect(ctx, t, rec, false); err != nil {
		return err
	}
	if p.nothingToFree() {
		return errPurgeSkip
	}
	if err := p.takeCredits(ctx, 1+p.distinctRunPages()+len(p.maps)); err != nil {
		return err
	}
	defer p.wal().ReleaseCredits(&p.credits)
	if err := p.apply(ctx, t, tx, id, applySuperseded, nil, &cut); err != nil {
		return err
	}
	return p.dropped(ctx, id)
}

// oneRecord returns the most chain pages, and space-map pages of them, that one PURGE
// REMOVE record frees: maxPurgeChainPages and maxPurgeMapPages, or less in a test.
func (p *SlotPurger) oneRecord() (pages, maps int) {
	if l := p.nodes.dyn.purgeLimits.Load(); l != nil {
		return l[0], l[1]
	}
	return maxPurgeChainPages, maxPurgeMapPages
}

// nothingToFree reports whether collect found neither runs nor chain pages.
func (p *SlotPurger) nothingToFree() bool {
	return p.nruns == 0 && len(p.chainPages) == 0 && !p.inSteps
}

// retireBatch marks p.chainPages RETIRED, sorted, and forgets them: the first step of a
// large version (see recpurge.go).
func (p *SlotPurger) retireBatch(ctx context.Context) error {
	io := &p.nodes.io
	env := sysEnv{pager: io.pager, frames: io.frames, arena: io.arena, logger: p.nodes.logger, wal: p.wal()}
	if err := p.sortChainPages(); err != nil {
		return err
	}
	if _, err := eachMapGroup(p.chainPages, func(mapPage uint64, group []uint64) error {
		p.nodes.dyn.at(stepRetire, 0)
		return env.retireGroup(ctx, mapPage, group)
	}); err != nil {
		return err
	}
	p.chainPages = p.chainPages[:0]
	return nil
}

// sortChainPages sorts p.chainPages. A page in two chains is corruption.
func (p *SlotPurger) sortChainPages() error {
	slices.Sort(p.chainPages)
	for i := 1; i < len(p.chainPages); i++ {
		if p.chainPages[i] == p.chainPages[i-1] {
			return chainCorrupt(p.chainPages[i], "chain page shared by two chains")
		}
	}
	return nil
}

// dropped takes the chains of a large version over for freeing, once the record that
// drops the last reference to them is logged, and frees them.
func (p *SlotPurger) dropped(ctx context.Context, id uint64) error {
	if !p.inSteps {
		return nil
	}
	p.inSteps = false
	p.toFree, p.freeChains = p.freeChains, p.toFree[:0]
	p.toFreeOwner = id
	return p.freeDropped(ctx)
}

// freeDropped frees the pages of p.toFree, which are RETIRED and named by nothing any
// more: the last step of a large version. It walks the chains again instead of keeping
// their pages, so it holds the pages of some whole chains at a time. What an error leaves
// is freed by the next call of PurgeRecord, or by the reclaimer after the next open.
func (p *SlotPurger) freeDropped(ctx context.Context) error {
	most, _ := p.oneRecord()
	for len(p.unfreed) > 0 || len(p.toFree) > 0 {
		for len(p.unfreed) < most && len(p.toFree) > 0 {
			n := len(p.unfreed)
			if err := p.chains.WalkChain(ctx, p.toFree[len(p.toFree)-1], p.toFreeOwner, func(page uint64) bool {
				p.unfreed = append(p.unfreed, page)
				return true
			}); err != nil {
				p.unfreed = p.unfreed[:n]
				return err
			}
			p.toFree = p.toFree[:len(p.toFree)-1]
		}
		slices.Sort(p.unfreed)
		if p.reclaim != nil {
			p.reclaim.forgetHeld(p.unfreed)
		}
		rest, err := eachMapGroup(p.unfreed, func(mapPage uint64, group []uint64) error {
			p.nodes.dyn.at(stepFree, 0)
			if err := freeRetiredGroup(ctx, &p.nodes.io, p.nodes.logger, p.wal(), p.chains.alloc, &p.free1, mapPage, group); err != nil {
				return err
			}
			p.chainFreed.Add(uint64(len(group)))
			return nil
		})
		p.unfreed = p.unfreed[:copy(p.unfreed, rest)]
		if err != nil {
			return err
		}
	}
	return nil
}

// purgeRunPage is one dynamic page of a PURGE REMOVE record: its latched
// frame, its free units after the record's run frees, and whether the record
// retires it (it becomes empty).
type purgeRunPage struct {
	frame     uint32
	page      uint64
	freeAfter int
	retire    bool
}

// apply latches the record page (for applySuperseded only when cut.inFlight is
// set) and re-checks that the slot is the version purge read or, for
// applySuperseded, one of the same transaction (errRetry when not), latches the
// dynamic pages of the freed runs, then — for applySuperseded — the undo page
// of the back-link cut (errPurgeSkip when the link is gone), then the
// space-map pages, checks every field before changing anything, then applies
// the slot change or the cut, the run frees (retiring a page they empty) and
// the page frees, and logs one PURGE REMOVE record, led by leaf when non-nil.
// Every latch it takes is released before it returns.
func (p *SlotPurger) apply(ctx context.Context, t PurgeTarget, tx undo.PurgeTx, id uint64, mode applyMode, leaf *pagecache.PageChange, cut *cutSpec) error {
	fk, _, _ := t.PurgeKinds()
	page, word, words, ok := t.PurgeSlot(id)
	if !ok || words > NodeSlotWords || (mode != applySuperseded && words != p.head.Words) {
		return fmt.Errorf("%w: slot of id %d", ErrInvalidConfig, id)
	}
	p.nodes.dyn.at(stepPurge, id)
	io := &p.nodes.io
	p.frames = p.frames[:0]
	p.nretired = 0
	defer p.releaseAll()

	// 1. The record page; the slot must be the version collect read.
	df := pagecache.UnmappedFrame
	if mode != applySuperseded || cut.inFlight {
		var err error
		df, err = io.latchX(ctx, fk, page)
		if err != nil {
			return err
		}
		p.frames = append(p.frames, df)
		var now [NodeSlotWords]uint64
		io.arena.CopyWords(df, word, now[:words])
		if mode == applySuperseded && !sameWriter(now[0], cut.txid) || mode != applySuperseded && now != p.head.Slot {
			return errRetry
		}
	}

	// 2. The dynamic pages of the freed runs, ascending; every run checked.
	var rpBuf [maxPurgeRuns]purgeRunPage
	rps, err := p.latchRunPages(ctx, id, rpBuf[:0])
	if err != nil {
		return err
	}

	// 2b. The undo page of the back-link cut (§15.1: after the data and
	// dynamic pages, before the space-map pages).
	if mode == applySuperseded {
		err := p.undo.CutBackLink(ctx, cut.ptr, cut.txid, cut.kind, id, cut.want, &p.cut)
		if errors.Is(err, undo.ErrBackLinkGone) {
			return errPurgeSkip
		}
		if err != nil {
			return err
		}
	}

	// 3. The space-map pages, ascending; every field checked.
	if err := p.latchMapPages(ctx, rps); err != nil {
		return err
	}

	// 4. Apply. Every check passed; a failure from here on leaves frames
	// changed and unlogged, which is fail-stop.
	nblocks := 1 + len(rps) + len(p.maps)
	if leaf != nil {
		nblocks++
	}
	for len(p.ops) < nblocks {
		p.ops = append(p.ops, wal.OpBuffer{})
	}
	p.changes = p.changes[:0]
	if leaf != nil {
		p.changes = append(p.changes, *leaf)
	}
	opi := 0
	if mode != applySuperseded {
		if err := p.applySlot(df, word, words, mode, &p.ops[opi]); err != nil {
			return err
		}
		opi++
	}
	for _, r := range rps {
		if err := p.applyRunPage(r, id, &p.ops[opi]); err != nil {
			return err
		}
		opi++
	}
	if mode == applySuperseded {
		p.cut.Apply(p.undo)
		p.changes = append(p.changes, p.cut.Change)
	}
	for mi := range p.maps {
		if err := p.applyMapPage(&p.maps[mi], rps, &p.ops[opi]); err != nil {
			return err
		}
		opi++
	}
	if err := p.logRecord(tx, p.changes); err != nil {
		return err
	}
	if mode == applySuperseded {
		p.cuts.Add(1)
	}
	for _, pg := range p.retiredPgs[:p.nretired] {
		p.nodes.dyn.dropHome(pg)
		p.retiredN.Add(1)
	}
	return nil
}

// releaseAll releases every latch an apply took, newest first.
func (p *SlotPurger) releaseAll() {
	io := &p.nodes.io
	p.cut.Release(p.undo)
	for i := len(p.frames) - 1; i >= 0; i-- {
		io.frames.ExclusiveRelease(p.frames[i])
	}
	p.frames = p.frames[:0]
	for i := range p.maps {
		p.maps[i].frame = pagecache.UnmappedFrame
	}
}

// latchRunPages latches the dynamic pages of p.runs, ascending, checks every
// run against record id and its owner kind (the record's body kind, or CHAIN
// for a packed chain's head run), and returns the pages with their free
// units after the frees; a page left empty is marked for retirement.
func (p *SlotPurger) latchRunPages(ctx context.Context, id uint64, rps []purgeRunPage) ([]purgeRunPage, error) {
	io := &p.nodes.io
	dyn := p.nodes.dyn
	for i := range p.nruns {
		ref, ownerKind := p.runs[i].ref, p.runs[i].kind
		rpage, unit, ok := runLocation(ref)
		if !ok {
			return rps, corrupt("run reference malformed")
		}
		if err := dyn.checkRunPage(rpage); err != nil {
			return rps, err
		}
		if len(rps) == 0 || rps[len(rps)-1].page != rpage {
			f, err := io.latchX(ctx, pagefile.FileKindProps, rpage)
			if err != nil {
				return rps, err
			}
			p.frames = append(p.frames, f)
			var head [dynHeadWords]uint64
			io.arena.CopyWords(f, 0, head[:])
			dh, err := decodeDynHead(&head, rpage, false)
			if err != nil {
				return rps, err
			}
			rps = append(rps, purgeRunPage{frame: f, page: rpage, freeAfter: dh.bm.freeUnits()})
		}
		cur := &rps[len(rps)-1]
		var head [dynHeadWords]uint64
		var rw [2]uint64
		io.arena.CopyWords(cur.frame, 0, head[:])
		io.arena.CopyWords(cur.frame, runWord(unit), rw[:])
		_, h, err := checkRun(&head, rpage, unit, rw[0], rw[1])
		if err != nil {
			return rps, err
		}
		if h.owner != id || h.kind != ownerKind {
			return rps, dynCorrupt(rpage, "run does not belong to the purged record")
		}
		cur.freeAfter += h.units
	}
	for i := range rps {
		rps[i].retire = rps[i].freeAfter == DynUnitsPerPage
	}
	return rps, nil
}

// latchMapPages latches the space-map pages of p.maps, ascending, and checks
// every field the record changes: chain pages ALLOCATED, or RETIRED by a purge
// that took steps and was interrupted; dynamic pages OPEN or ALLOCATED.
func (p *SlotPurger) latchMapPages(ctx context.Context, rps []purgeRunPage) error {
	io := &p.nodes.io
	ext := p.chains.alloc.Extent()
	retired := false
	for mi := range p.maps {
		m := &p.maps[mi]
		f, err := io.latchX(ctx, pagefile.FileKindProps, m.page)
		if err != nil {
			return err
		}
		p.frames = append(p.frames, f)
		m.frame = f
		w := io.arena.Words(f)
		if err := checkMapHeader(w, pagefile.FileKindProps, m.page, m.group); err != nil {
			return err
		}
		for _, cp := range p.chainPages[m.first : m.first+m.n] {
			if cp >= ext || pagefile.IsReservedPage(pagefile.FileKindProps, cp) {
				return chainCorrupt(cp, "chain page reserved or beyond props.bin")
			}
			_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, cp)
			fw, shift, _ := pagefile.SpaceMapField(idx)
			if c := pagefile.SpaceCodeAt(atomic.LoadUint64(&w[fw]), shift); c == pagefile.SpaceRetired {
				retired = true
			} else if c != pagefile.SpaceAllocated {
				return chainCorrupt(cp, "chain page is not ALLOCATED in the space map")
			}
		}
	}
	for _, r := range rps {
		m := p.mapOf(r.page)
		_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, r.page)
		fw, shift, _ := pagefile.SpaceMapField(idx)
		if c := pagefile.SpaceCodeAt(atomic.LoadUint64(&io.arena.Words(m.frame)[fw]), shift); c != pagefile.SpaceOpen && c != pagefile.SpaceAllocated {
			return dynCorrupt(r.page, "dynamic page with runs is not OPEN or ALLOCATED")
		}
	}
	if retired && p.reclaim != nil {
		p.reclaim.forgetHeld(p.chainPages)
	}
	return nil
}

// applySlot applies the slot change of mode to the latched record page frame
// df: the slot zeroed except its epoch (applyDelete), the free slot zeroed
// with its epoch bumped (applyReleaseInsert, D558), or the head's undo
// pointer cut (applyOverwrite).
func (p *SlotPurger) applySlot(df uint32, word, words int, mode applyMode, ops *wal.OpBuffer) error {
	io := &p.nodes.io
	p.nodes.logger.ResetOps(ops)
	p.nodes.logger.BeginChange(df)
	slotOff := uint16(word * 8) //nolint:gosec // G115: slot word < PageSize/8
	dw := io.arena.Words(df)
	if mode == applyDelete || mode == applyReleaseInsert {
		e := p.head.Header.Epoch
		if mode == applyReleaseInsert {
			e = NextEpoch(e)
		} else {
			p.slots.Add(1)
		}
		epoch := uint64(e&MaxEpoch) << hdrEpochShift
		for i := range words {
			atomic.StoreUint64(&dw[word+i], 0)
		}
		atomic.StoreUint64(&dw[word+2], epoch)
		ops.Zero(slotOff, uint16(words*8)) //nolint:gosec // G115: slot bytes <= 128
		if epoch != 0 {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], epoch)
			ops.Put(slotOff+16, b[:])
		}
	} else {
		atomic.StoreUint64(&dw[word+1], 0)
		ops.Zero(slotOff+8, 8)
		// §7.4: purge holds the page's exclusive latch for its own change,
		// so it may hint the head's stamp (T's txid; T is committed at or
		// below the horizon). The hint is not part of the op stream: both
		// stamp forms answer every snapshot alike, and the guard accepts
		// either on a re-run ([VersionGuard]).
		if p.status != nil && HintStamp(p.status, dw, word) {
			p.hinted.Add(1)
		}
	}
	return p.appendChange(df, ops)
}

// applyRunPage frees the runs of p.runs on dynamic page r and retires the
// page when they leave it empty (DYN_RETIRE).
func (p *SlotPurger) applyRunPage(r purgeRunPage, id uint64, ops *wal.OpBuffer) error {
	dyn := p.nodes.dyn
	p.nodes.logger.ResetOps(ops)
	p.nodes.logger.BeginChange(r.frame)
	for _, run := range p.runs[:p.nruns] {
		if run.ref.Page() != r.page {
			continue
		}
		if _, err := dyn.FreeRun(r.frame, run.ref, id, run.kind, ops); err != nil {
			return p.nodes.fail(err)
		}
		p.runsFreed.Add(1)
	}
	if r.retire {
		if err := dyn.retireFrame(r.frame, r.page, ops); err != nil {
			return p.nodes.fail(err)
		}
		p.retiredPgs[p.nretired] = r.page
		p.nretired++
	}
	return p.appendChange(r.frame, ops)
}

// applyMapPage applies the space-map changes on map page m: chain pages and
// retired dynamic pages to FREE (through the allocator, whose RAM hint learns
// them), and the space class of the other dynamic pages.
func (p *SlotPurger) applyMapPage(m *purgeMap, rps []purgeRunPage, ops *wal.OpBuffer) error {
	alloc := p.chains.alloc
	p.nodes.logger.ResetOps(ops)
	p.nodes.logger.BeginChange(m.frame)
	w := p.nodes.io.arena.Words(m.frame)
	free := func(pg uint64) error {
		return alloc.Free(pg, func(al pagefile.Allocation) error {
			if al.MapPage != m.page {
				return chainCorrupt(pg, "space-map location changed")
			}
			fw, shift, _ := pagefile.SpaceMapField(al.PageInGroup)
			atomic.StoreUint64(&w[fw], pagefile.WithSpaceCode(atomic.LoadUint64(&w[fw]), shift, pagefile.SpaceFree))
			ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceFree))
			return nil
		})
	}
	for _, cp := range p.chainPages[m.first : m.first+m.n] {
		if err := free(cp); err != nil {
			return p.nodes.fail(err)
		}
	}
	p.chainFreed.Add(uint64(m.n)) //nolint:gosec // G115: m.n is a count of pages
	for _, r := range rps {
		if p.mapOf(r.page) != m {
			continue
		}
		if r.retire {
			// The emptied page returns to FREE with its DYN_RETIRE.
			if err := free(r.page); err != nil {
				return p.nodes.fail(err)
			}
			continue
		}
		_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, r.page)
		fw, shift, _ := pagefile.SpaceMapField(idx)
		want := SpaceClass(r.freeAfter)
		if pagefile.SpaceCodeAt(atomic.LoadUint64(&w[fw]), shift) != want {
			atomic.StoreUint64(&w[fw], pagefile.WithSpaceCode(atomic.LoadUint64(&w[fw]), shift, want))
			ops.MapSet(idx, uint8(want))
		}
	}
	if ops.Len() == 0 {
		// A map page latched for a class that did not change: no block.
		return nil
	}
	return p.appendChange(m.frame, ops)
}

// appendChange adds frame f with ops to p.changes; an op the encoder refused
// is fail-stop (the frame already changed).
func (p *SlotPurger) appendChange(f uint32, ops *wal.OpBuffer) error {
	b, err := ops.Bytes()
	if err != nil {
		return p.nodes.fail(err)
	}
	p.changes = append(p.changes, pagecache.PageChange{Frame: f, Ops: b})
	return nil
}

// logRecord appends changes as one PURGE REMOVE record of tx. A failure is
// fail-stop: the frames hold changes the log does not.
func (p *SlotPurger) logRecord(tx undo.PurgeTx, changes []pagecache.PageChange) error {
	p.main = wal.AppendPurgeMain(p.main[:0], wal.PurgeRemove, nil)
	rec := pagecache.PageRecord{Type: wal.RecPurge, TxID: tx.TxID, Main: p.main, Changes: changes}
	var c *wal.Credits
	if p.credits.Bytes() > 0 {
		c = &p.credits
	}
	if _, err := p.nodes.logger.LogWith(c, &p.log, &rec); err != nil {
		return p.nodes.fail(fmt.Errorf("log PURGE REMOVE of %#x: %w", tx.TxID, err))
	}
	p.removed.Add(1)
	return nil
}

// mapOf returns the map entry of dynamic page page.
func (p *SlotPurger) mapOf(page uint64) *purgeMap {
	_, mp, _, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, page)
	for i := range p.maps {
		if p.maps[i].page == mp {
			return &p.maps[i]
		}
	}
	return nil
}

// appendChainSet appends to dst every chain of add that is neither in dst
// nor in minus (compared by first page).
func appendChainSet(dst, add, minus []ChainRef) []ChainRef {
	if len(add)*(len(dst)+len(add)+len(minus)) > 1<<12 { // beyond some 64 chains a map is cheaper
		seen := make(map[PagePtr]struct{}, len(dst)+len(add)+len(minus))
		for _, have := range [...][]ChainRef{dst, minus} {
			for _, c := range have {
				seen[c.Ptr] = struct{}{}
			}
		}
		for _, c := range add {
			if _, ok := seen[c.Ptr]; !ok {
				seen[c.Ptr] = struct{}{}
				dst = append(dst, c)
			}
		}
		return dst
	}
	same := func(c ChainRef) func(ChainRef) bool {
		return func(o ChainRef) bool { return o.Ptr == c.Ptr }
	}
	for _, c := range add {
		if !slices.ContainsFunc(minus, same(c)) && !slices.ContainsFunc(dst, same(c)) {
			dst = append(dst, c)
		}
	}
	return dst
}

// cmpU64 orders two uint64.
func cmpU64(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// nodeTarget is the [PurgeTarget] of the node store.
type nodeTarget struct {
	s   *NodeStore
	cs  *ChainStore
	buf *NodeBuffer
}

// PurgeKinds implements [PurgeTarget].
func (*nodeTarget) PurgeKinds() (pagefile.FileKind, pagefile.IDKind, OwnerKind) {
	return pagefile.FileKindNodes, pagefile.IDNode, OwnerNode
}

// PurgeSlot implements [PurgeTarget].
func (*nodeTarget) PurgeSlot(id uint64) (uint64, int, int, bool) {
	page, slot, ok := NodeLocation(id)
	return page, slotWord(slot), NodeSlotWords, ok
}

// PurgeHead implements [PurgeTarget].
func (t *nodeTarget) PurgeHead(ctx context.Context, id uint64, own func(Header) (bool, error), v *PurgeVersion) error {
	rec, err := t.s.Read(ctx, id, t.buf)
	if err != nil {
		return err
	}
	v.Slot, v.Words, v.Header = rec.words, NodeSlotWords, rec.Slot.Header
	if !rec.InUse() {
		return nil
	}
	if rec.Slot.Header.Flags&FlagHasDyn != 0 {
		v.Run = rec.Slot.DynRef
	}
	if ok, err := owned(own, v.Header); err != nil || !ok {
		return err
	}
	return t.bodyChains(ctx, id, rec.Slot.Desc, rec.Body, v)
}

// PurgeImage implements [PurgeTarget].
func (t *nodeTarget) PurgeImage(ctx context.Context, id uint64, prev Header, image []byte, v *PurgeVersion) error {
	img, err := DecodeNodeImage(prev, image)
	if err != nil {
		return err
	}
	v.Header, v.Words = img.Slot.Header, NodeSlotWords
	if !img.Slot.Header.InUse() {
		return nil
	}
	if img.Slot.Header.Flags&FlagHasDyn != 0 {
		v.Run = img.Slot.DynRef
	}
	body, err := t.s.VersionBody(ctx, id, &img, t.buf)
	if err != nil {
		return err
	}
	return t.bodyChains(ctx, id, img.Slot.Desc, body, v)
}

// owned reports own(h), false for a nil own ([PurgeTarget.PurgeHead]).
func owned(own func(Header) (bool, error), h Header) (bool, error) {
	if own == nil {
		return false, nil
	}
	return own(h)
}

// bodyChains appends the chains a node body references: a chained label
// list, a chained property block (and the values it spills), and the
// out-of-line values of an inline block.
func (t *nodeTarget) bodyChains(ctx context.Context, id uint64, d NodeDescriptor, body []byte, v *PurgeVersion) error {
	nb, err := ParseNodeBody(d, body, t.s.entryBytes, id)
	if err != nil {
		return err
	}
	if c, ok := nb.LabelChain(); ok {
		v.Chains = append(v.Chains, c)
	}
	if c, ok := nb.PropsChain(); ok {
		v.Chains = append(v.Chains, c)
		v.Chains, err = t.cs.AppendChainedBlockChains(ctx, c, id, v.Chains)
		return err
	}
	v.Chains, err = AppendBlockChains(nb.PropBlock(), v.Chains)
	return err
}

// AppendBlockChains appends to dst the chain of every out-of-line value of
// the property block block (§8.4). A malformed
// entry returns an error wrapping [ErrCorrupt].
func AppendBlockChains(block []byte, dst []ChainRef) ([]ChainRef, error) {
	it := NewPropIter(block)
	for it.Next() {
		if e := it.Entry(); e.OutOfLine {
			dst = append(dst, e.Chain)
		}
	}
	return dst, it.Err()
}

// maxPropEntryBytes bounds one property-block entry: a key uvarint, the kind
// byte and the larger of an inline value (below BigValueBytes) and a chain
// reference.
const maxPropEntryBytes = 5 + 1 + BigValueBytes + ChainRefBytes

// AppendChainedBlockChains appends to dst the chain of every out-of-line
// value of the property block stored whole in the chain ref (PROPS_CHAIN,
// §8.3), owned by record owner. The block is parsed
// as a stream, one chain page at a time, through a window of one page plus
// one entry: memory does not grow with the block.
func (s *ChainStore) AppendChainedBlockChains(ctx context.Context, ref ChainRef, owner uint64, dst []ChainRef) ([]ChainRef, error) {
	sc := s.scratch()
	defer s.pool.Put(sc)
	var win [ChainPayloadBytes + maxPropEntryBytes]byte
	n, off := 0, 0
	var consumed uint64
	var perr error
	parse := func(final bool) bool {
		for off < n && (final || n-off >= maxPropEntryBytes) {
			var e PropEntry
			m, err := parseEntry(win[off:n], &e)
			if err != nil {
				perr = err
				return false
			}
			if e.OutOfLine {
				dst = append(dst, e.Chain)
			}
			off += m
		}
		n = copy(win[:], win[off:n])
		off = 0
		return true
	}
	err := s.walkParts(ctx, sc, ref, owner, func(head []byte) bool {
		n += copy(win[n:], head)
		consumed += uint64(len(head))
		return parse(consumed == ref.Total)
	}, func(_ uint64, used int) bool {
		var b [8]byte
		words := sc.words[ChainHeaderBytes/8:]
		for i := 0; i < used; i += 8 {
			binary.LittleEndian.PutUint64(b[:], words[i/8])
			n += copy(win[n:], b[:min(8, used-i)])
		}
		consumed += uint64(used) //nolint:gosec // G115: used <= ChainPayloadBytes
		return parse(consumed == ref.Total)
	})
	if err != nil {
		return dst, err
	}
	if perr != nil {
		return dst, perr
	}
	if n != 0 {
		return dst, chainCorrupt(ref.Page(), "chained property block ends inside an entry")
	}
	return dst, nil
}

var _ undo.RecordPurger = (*SlotPurger)(nil)
