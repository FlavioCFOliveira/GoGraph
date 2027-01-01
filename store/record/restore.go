package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Rollback of the record layer (docs/storage-format-v1.md §13.3, §14.5 CLR,
// §15.5; sprint 382 task 3427). Each function here undoes the data side of
// one undo record and logs it as one CLR record through the rollback's
// [undo.CLRLogger], holding every page latch of the record in the order of
// §15.1 (record page, its dynamic page, then the space-map page). None of them
// allocates a page, writes undo or waits for WAL space under a latch: the
// record's WAL credits are taken before the first latch, by [RollbackRouter]
// for the restores that take no lock of their own, and by the restore itself
// right after its lock for those that do (FINDING/NOTE 4708 on task 3436: a
// credit holder must never wait for a stripe).

// The undo store's chain-allocation recorder implements this package's
// ChainUndo contract.
var _ ChainUndo = (*undo.ChainUndo)(nil)

// IndexRestorer is the index side of rollback: the removal of an entry an
// IDXINS record names and the clearing of a bit an IDXBIT record names
// (store/index *Indexes implements it). Each logs its leaf change through lg,
// the rollback's CLR logger, and reports whether anything changed.
//
// Implementations are safe for concurrent use by any number of goroutines.
type IndexRestorer interface {
	UndoInsert(ctx context.Context, rec *undo.Record, lg btree.Logger) (bool, error)
	UndoBit(ctx context.Context, rec *undo.Record, lg btree.Logger) (bool, error)
}

// UndoneIndexer is told of the rollback of a node or relationship version before
// the version is replaced (store/index *Indexes implements it): it logs what purge
// needs to remove the index entries that only the undone version justified
// (rmp #3972). It is called holding no latch and before the step takes its WAL
// credits; it must be repeatable, since a step that fails runs again.
//
// Implementations are safe for concurrent use by any number of goroutines.
type UndoneIndexer interface {
	LogUndone(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error
	// LogUndoneChain is told the same before the rollback of the CHAINALLOC record
	// rec. A write that changes a version of its own statement in place (sprint
	// decision D570) allocates its chain after the UPDATE record of the version, so
	// rollback frees the chain first, while the version still names it.
	LogUndoneChain(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error
}

// RollbackRouter implements [undo.Restorer]: it routes each undo record of a
// rollback to the store that owns its target — node and relationship records,
// dense entries, schema records, user keys, overflow chains, and the indexes.
// A nil store refuses its records with an error wrapping [ErrInvalidConfig].
//
// A RollbackRouter is a plain value of shared pointers; it is safe for
// concurrent use by any number of goroutines once built, because every store
// it names is.
type RollbackRouter struct {
	Nodes    *NodeStore
	Rels     *RelStore
	Dense    *DenseStore
	Schema   *SchemaStore
	UserKeys *UserKeyStore
	Chains   *ChainStore
	Index    IndexRestorer
	Undone   UndoneIndexer // optional
}

var _ undo.Restorer = (*RollbackRouter)(nil)

// Restore implements [undo.Restorer].
func (r *RollbackRouter) Restore(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	switch rec.Kind {
	case undo.KindIndexInsert, undo.KindIndexBit:
		if r.Index == nil {
			return fmt.Errorf("%w: rollback of %s without an index restorer", ErrInvalidConfig, rec.Kind)
		}
		// The index restores take their entity stripe, then the credits
		// (undo.CreditTaker): never credits first.
		var err error
		if rec.Kind == undo.KindIndexInsert {
			_, err = r.Index.UndoInsert(ctx, rec, lg)
		} else {
			_, err = r.Index.UndoBit(ctx, rec, lg)
		}
		return err
	case undo.KindChainAlloc:
		if r.Chains == nil {
			return fmt.Errorf("%w: rollback of CHAINALLOC without a chain store", ErrInvalidConfig)
		}
		if r.Undone != nil {
			if err := r.Undone.LogUndoneChain(ctx, rec, lg); err != nil {
				return err
			}
		}
		if err := lg.TakeCredits(ctx); err != nil {
			return err
		}
		return r.Chains.RollbackAlloc(ctx, rec, lg)
	case undo.KindUpdate:
	default:
		return corrupt("rollback met an undo record kind it cannot undo")
	}
	if r.Undone != nil && (rec.TargetKind == undo.TargetNode || rec.TargetKind == undo.TargetRel) {
		if err := r.Undone.LogUndone(ctx, rec, lg); err != nil {
			return err
		}
	}
	switch rec.TargetKind {
	case undo.TargetNode:
		if r.Nodes == nil {
			break
		}
		if err := lg.TakeCredits(ctx); err != nil {
			return err
		}
		return r.Nodes.Restore(ctx, rec, lg)
	case undo.TargetRel:
		if r.Rels == nil {
			break
		}
		if err := r.dropUnusedSubtrees(ctx, rec); err != nil {
			return err
		}
		if err := lg.TakeCredits(ctx); err != nil {
			return err
		}
		return r.Rels.Restore(ctx, rec, lg)
	case undo.TargetDense:
		if r.Dense == nil {
			break
		}
		if err := lg.TakeCredits(ctx); err != nil {
			return err
		}
		return r.Dense.Restore(ctx, rec, lg)
	case undo.TargetSchema:
		if r.Schema == nil {
			break
		}
		return r.Schema.Restore(ctx, rec, lg) // credits after its semaphore
	case undo.TargetUserKey:
		if r.UserKeys == nil {
			break
		}
		return r.UserKeys.Restore(ctx, rec, lg) // credits after its key stripe
	default:
		return corrupt("rollback met an UPDATE target kind it cannot undo")
	}
	return fmt.Errorf("%w: rollback of target kind %d without its store", ErrInvalidConfig, rec.TargetKind)
}

// dropUnusedSubtrees drops the empty dense sub-trees of the end nodes of the
// relationship that rec, an INSERTED record, created, when it is the first such
// record this rollback undoes: the last relationship of the transaction. The
// transaction may have created a sub-tree for it and ended before it logged an
// entry there, and no other undo record names the node then (rmp #3967). For
// every earlier relationship the entries are logged, because a transaction whose
// relationship change fails half-way must roll back ([ErrRelIncomplete]), and
// purge drops the sub-trees those entries name ([DensePurger]).
//
// Rollback undoes the record of a relationship after everything the transaction
// wrote for its adjacency, so its slot still names both nodes. The drop comes
// before the CLR of the slot, and the transaction is remembered after the drop:
// a rollback that stops in between, by a crash too, repeats it. The drop takes
// WAL credits itself, so none are held here.
func (r *RollbackRouter) dropUnusedSubtrees(ctx context.Context, rec *undo.Record) error {
	if r.Dense == nil || rec.Flags&undo.FlagInserted == 0 || rec.TargetID > MaxRelID {
		return nil
	}
	checked := &r.Dense.rolledBack[mvcc.TxIDStream(rec.TxID)%len(r.Dense.rolledBack)]
	if checked.Load() == rec.TxID {
		return nil
	}
	var w [RelSlotWords]uint64
	rel, err := r.Rels.ReadSlot(ctx, rec.TargetID, &w)
	if err != nil {
		return err
	}
	if rel.Header.Stamp != rec.TxID {
		return nil // not the version the record created: the restore reports it
	}
	for _, node := range [...]uint64{rel.Src, rel.Dst} {
		if _, err := r.Dense.forest.DropEmpty(ctx, node); err != nil {
			return fmt.Errorf("record: drop unused dense sub-tree of node %d: %w", node, err)
		}
	}
	checked.Store(rec.TxID)
	return nil
}

// takeCLRCredits takes the WAL credits of lg's record when lg is a rollback
// CLR logger ([undo.CreditTaker]). A restore that takes a lock calls it right
// after the lock and before any page latch, so no goroutine waits for the lock
// while holding credits.
func takeCLRCredits(ctx context.Context, lg btree.Logger) error {
	if ct, ok := lg.(undo.CreditTaker); ok {
		return ct.TakeCredits(ctx)
	}
	return nil
}

// restoreScratch is the working memory of one slot restore.
type restoreScratch struct {
	ops       [3]wal.OpBuffer
	changes   [3]pagecache.PageChange
	cur       [NodeSlotWords]uint64
	next      [NodeSlotWords]uint64
	now       [NodeSlotWords]uint64
	slotBytes [NodeSlotBytes]byte
	run       runScratch
}

// restoreScratch takes a scratch from the dynamic store's pool.
func (s *DynStore) restoreScratch() *restoreScratch {
	if sc, ok := s.restores.Get().(*restoreScratch); ok {
		return sc
	}
	return new(restoreScratch)
}

// slotRestore is one latched slot restore: the record page and slot, the
// expected current words, the words to store, and the run work on the body's
// dynamic page.
type slotRestore struct {
	rec         *undo.Record // the UPDATE record undone
	rewriteBody []byte
	kind        pagefile.FileKind
	pageType    pagefile.PageType
	page        uint64
	owner       uint64
	firstWord   int
	words       int
	freeRun     PagePtr // run to free (NEW_RUN); 0 = none
	rewriteRun  PagePtr // run to rewrite with rewriteBody (in-place write); 0 = none
	ownerKind   OwnerKind
}

// errAfterChange marks an error returned after frames changed: the caller
// fail-stops its store.
type errAfterChange struct{ err error }

func (e *errAfterChange) Error() string { return e.err.Error() }
func (e *errAfterChange) Unwrap() error { return e.err }

// restoreSlot applies sp under its latches and logs it as one CLR through lg:
// the record page (whose slot must still hold sc.cur), then the run's dynamic
// page, then the space-map page when freeing the run changes the page's class.
// The undo pointer it restores is the back-link the undo record holds under the
// record page's latch, 0 when purge has cut it since the record was copied out.
// It returns errRetry when the slot changed since sc.cur was copied, and an
// *errAfterChange when logging failed after the frames changed.
func (s *DynStore) restoreSlot(ctx context.Context, sp *slotRestore, sc *restoreScratch, lg *undo.CLRLogger) error {
	s.at(stepRestore, sp.owner)
	io := &s.io
	run := sp.freeRun
	if run.IsNull() {
		run = sp.rewriteRun
	}
	// Make the pages resident holding nothing (§15.1).
	if !run.IsNull() {
		if _, err := io.pager.Fault(ctx, pagefile.FileKindProps, run.Page()); err != nil {
			return err
		}
		if !sp.freeRun.IsNull() {
			_, mapPage, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, run.Page())
			if !ok {
				return dynCorrupt(run.Page(), "page outside the space map")
			}
			if _, err := io.pager.Fault(ctx, pagefile.FileKindProps, mapPage); err != nil {
				return err
			}
		}
	}
	rf, err := io.latchX(ctx, sp.kind, sp.page)
	if err != nil {
		return err
	}
	df, mf := pagecache.UnmappedFrame, pagecache.UnmappedFrame
	defer func() {
		if mf != pagecache.UnmappedFrame {
			io.frames.ExclusiveRelease(mf)
		}
		if df != pagecache.UnmappedFrame {
			io.frames.ExclusiveRelease(df)
		}
		io.frames.ExclusiveRelease(rf)
	}()
	now := sc.now[:sp.words]
	io.arena.CopyWords(rf, sp.firstWord, now)
	if !slices.Equal(now, sc.cur[:sp.words]) {
		return errRetry
	}
	var hw [4]uint64
	io.arena.CopyWords(rf, 0, hw[:])
	if pagefile.HeaderFromWords(hw).Type != sp.pageType {
		return &pagefile.CorruptError{File: sp.kind, Page: sp.page, Reason: "record page to restore has another page type"}
	}
	for i := range sc.ops {
		s.logger.ResetOps(&sc.ops[i])
	}

	// The dynamic page, after the record page; every check before any change.
	var dh dynHead
	var rh runHeader
	if !run.IsNull() {
		df, dh, rh, err = s.latchRun(ctx, run, sp.owner, sp.ownerKind)
		if err != nil {
			df = pagecache.UnmappedFrame
			return err
		}
	}
	if !sp.rewriteRun.IsNull() && RunUnits(len(sp.rewriteBody)) > rh.units {
		return dynCorrupt(run.Page(), "before-image body does not fit the run it was written in")
	}
	link, err := lg.CurrentBackLink(ctx, sp.rec)
	if err != nil {
		return err
	}
	if link.IsNull() {
		sc.next[1] = 0 // the header's undo pointer (§7.1)
	}
	if !sp.freeRun.IsNull() {
		want := SpaceClass(dh.bm.freeUnits() + rh.units)
		var changed bool
		mf, changed, err = s.SetSpaceClass(ctx, run.Page(), want, false, &sc.ops[2])
		if err != nil {
			mf = pagecache.UnmappedFrame
			return err
		}
		if !changed {
			mf = pagecache.UnmappedFrame
		}
	}

	// Apply: run, slot. Nothing below fails before the record is logged
	// except an op encoder refusal, which is fail-stop.
	changes := sc.changes[:0]
	slotOps := &sc.ops[0]
	s.logger.BeginChange(rf)
	io.arena.StoreWords(rf, sp.firstWord, sc.next[:sp.words])
	slotOps.Put(uint16(sp.firstWord*8), wordsToBytes(sc.slotBytes[:0], sc.next[:sp.words], sp.words*8)) //nolint:gosec // G115: slot offset < PageSize
	ob, oerr := slotOps.Bytes()
	changes = append(changes, pagecache.PageChange{Frame: rf, Ops: ob})
	if df != pagecache.UnmappedFrame {
		s.logger.BeginChange(df)
		if !sp.freeRun.IsNull() {
			if _, err := s.FreeRun(df, run, sp.owner, sp.ownerKind, &sc.ops[1]); err != nil {
				return &errAfterChange{err: err}
			}
		} else {
			_, unit, _ := runLocation(run)
			s.applyRewrite(df, unit, rh, sp.rewriteBody, &sc.run, &sc.ops[1])
		}
		dynOps, err := sc.ops[1].Bytes()
		oerr = errors.Join(oerr, err)
		changes = append(changes, pagecache.PageChange{Frame: df, Ops: dynOps})
	}
	if mf != pagecache.UnmappedFrame {
		mapOps, err := sc.ops[2].Bytes()
		oerr = errors.Join(oerr, err)
		changes = append(changes, pagecache.PageChange{Frame: mf, Ops: mapOps})
	}
	if oerr != nil {
		return &errAfterChange{err: oerr}
	}
	if err := lg.LogChanges(changes); err != nil {
		return &errAfterChange{err: err}
	}
	return nil
}

// freeSlotWords stores in w the words of a free slot keeping epoch (§7.5:
// a cleared slot keeps its epoch; the next insert takes the next one).
func freeSlotWords(w []uint64, epoch uint32) {
	clear(w)
	hw := Header{Epoch: epoch}.Words()
	copy(w, hw[:])
}

// Restore undoes the node write recorded by rec, an UPDATE undo record of
// target kind NODE read by rollback or recovery (§15.5), and logs it as one
// CLR through lg, which holds the record's WAL credits ([RollbackRouter]
// takes them; the node store takes no lock). The slot's newest version must
// be the one rec's write produced (stamp rec.TxID, undo pointer rec.Ptr);
// anything else is corruption.
//
//   - A version the write created (FlagInserted) is cleared: the slot becomes
//     free and keeps its epoch (§7.5); the id's free bit is set later by purge
//     of the rolled-back transaction ([undo.RecordPurger]).
//   - Any other version is replaced by the one rec holds: prevHeader and the
//     before-image's descriptor, inline body or dynRef. A body the write
//     rewrote in its run (the image carries the old body) is written back
//     into that run.
//   - A body the write placed in a new run (FlagNewRun) has that run freed,
//     with the page's space class updated in the same record.
//
// Restore never allocates and never writes undo. It returns ctx's error and
// the page cache's errors while nothing changed, an error wrapping
// [ErrCorrupt] for a mismatch, and the store's fail-stop error when logging
// failed after a frame changed.
func (s *NodeStore) Restore(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	if rec == nil || rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetNode || len(rec.Key) != 0 {
		return fmt.Errorf("%w: not a node UPDATE undo record", ErrInvalidNode)
	}
	if err := s.Err(); err != nil {
		return err
	}
	id := rec.TargetID
	page, slot, ok := NodeLocation(id)
	if !ok {
		return corrupt("node undo record names an id above the node id range")
	}
	prev := HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return err
	}
	inserted := rec.Flags&undo.FlagInserted != 0
	var img NodeImage
	if inserted {
		if prev.InUse() || len(rec.Image) != 0 {
			return corrupt("node insert undo record carries a predecessor")
		}
	} else {
		if !prev.InUse() {
			return corrupt("node update undo record has a free predecessor")
		}
		var err error
		if img, err = DecodeNodeImage(prev, rec.Image); err != nil {
			return err
		}
	}
	sc := s.dyn.restoreScratch()
	defer s.dyn.restores.Put(sc)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.io.copyWords(ctx, pagefile.FileKindNodes, page, nil, slotWord(slot), sc.cur[:]); err != nil {
			return err
		}
		cur, err := DecodeNodeSlot(&sc.cur)
		if err != nil {
			return err
		}
		h := cur.Header
		if !h.InUse() || h.Stamp != rec.TxID || h.UndoPtr != rec.Ptr {
			return corrupt("node version to restore is not the one its undo record produced")
		}
		curDyn := h.Flags&FlagHasDyn != 0
		sp := slotRestore{
			kind: pagefile.FileKindNodes, pageType: pagefile.PageTypeNodeRecords, page: page,
			rec: rec, owner: id, ownerKind: OwnerNode, firstWord: slotWord(slot), words: NodeSlotWords,
		}
		switch {
		case rec.Flags&undo.FlagNewRun != 0:
			if !curDyn || !inserted && prev.Flags&FlagHasDyn != 0 && img.Slot.DynRef == cur.DynRef {
				return corrupt("node NEW_RUN undo record without a new run")
			}
			sp.freeRun = cur.DynRef
		case curDyn:
			// The write rewrote its run in place: the image carries the
			// old body of the same run.
			if inserted || prev.Flags&FlagHasDyn == 0 || !img.HasBody || img.Slot.DynRef != cur.DynRef {
				return corrupt("node run written without NEW_RUN and without its old body")
			}
			sp.rewriteRun, sp.rewriteBody = cur.DynRef, img.Body
		}
		if inserted {
			freeSlotWords(sc.next[:], h.Epoch)
		} else {
			encodeNodeSlot(&sc.next, prev, img.Slot.Desc, img.Body, img.Slot.DynRef)
		}
		err = s.dyn.restoreSlot(ctx, &sp, sc, lg)
		if errors.Is(err, errRetry) {
			continue
		}
		var ac *errAfterChange
		if errors.As(err, &ac) {
			return s.fail(ac.err)
		}
		return err
	}
}

// Restore undoes the relationship write recorded by rec, an UPDATE undo
// record of target kind RELATIONSHIP read by rollback or recovery (§15.5),
// and logs it as one CLR through lg, which holds the record's WAL credits.
// The slot's newest version must be the one rec's write produced; anything
// else is corruption. A created version (FlagInserted) is cleared keeping the
// slot's epoch (§7.5); any other is replaced by prevHeader and the 40-byte
// before-image; a body the write placed in a new run (FlagNewRun: every
// relationship body in a run, a relationship run is never rewritten in place)
// has that run freed, with the page's space class, in the same record.
// Restore never allocates and never writes undo. Errors are those of
// [NodeStore.Restore].
func (s *RelStore) Restore(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	if rec == nil || rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetRel || len(rec.Key) != 0 {
		return fmt.Errorf("%w: not a relationship UPDATE undo record", ErrInvalidRel)
	}
	if err := s.Err(); err != nil {
		return err
	}
	id := rec.TargetID
	page, slot, ok := RelLocation(id)
	if !ok {
		return corrupt("relationship undo record names an id above the relationship id range")
	}
	prev := HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return err
	}
	inserted := rec.Flags&undo.FlagInserted != 0
	var img RelImage
	if inserted {
		if prev.InUse() || len(rec.Image) != 0 {
			return corrupt("relationship insert undo record carries a predecessor")
		}
	} else {
		if !prev.InUse() {
			return corrupt("relationship update undo record has a free predecessor")
		}
		var err error
		if img, err = DecodeRelImage(prev, rec.Image, s.weight); err != nil {
			return err
		}
	}
	sc := s.dyn.restoreScratch()
	defer s.dyn.restores.Put(sc)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		clear(sc.cur[:])
		cur := (*[RelSlotWords]uint64)(sc.cur[:RelSlotWords])
		if err := s.io.copyWords(ctx, pagefile.FileKindRels, page, nil, relSlotWord(slot), cur[:]); err != nil {
			return err
		}
		sl, err := DecodeRelSlot(cur, s.weight)
		if err != nil {
			return err
		}
		h := sl.Header
		if !h.InUse() || h.Stamp != rec.TxID || h.UndoPtr != rec.Ptr {
			return corrupt("relationship version to restore is not the one its undo record produced")
		}
		curDyn := h.Flags&FlagHasDyn != 0
		if curDyn != (rec.Flags&undo.FlagNewRun != 0) {
			return corrupt("relationship run does not match its undo record's NEW_RUN flag")
		}
		sp := slotRestore{
			kind: pagefile.FileKindRels, pageType: pagefile.PageTypeRelRecords, page: page,
			rec: rec, owner: id, ownerKind: OwnerRel, firstWord: relSlotWord(slot), words: RelSlotWords,
		}
		if curDyn {
			if !inserted && prev.Flags&FlagHasDyn != 0 && img.Slot.DynRef == sl.DynRef {
				return corrupt("relationship NEW_RUN undo record without a new run")
			}
			sp.freeRun = sl.DynRef
		}
		clear(sc.next[:])
		if inserted {
			freeSlotWords(sc.next[:RelSlotWords], h.Epoch)
		} else {
			hw := prev.Words()
			copy(sc.next[:], hw[:])
			for i := range relImageBytes / 8 {
				sc.next[relSrcWord+i] = binary.LittleEndian.Uint64(rec.Image[8*i:])
			}
		}
		err = s.dyn.restoreSlot(ctx, &sp, sc, lg)
		if errors.Is(err, errRetry) {
			continue
		}
		var ac *errAfterChange
		if errors.As(err, &ac) {
			return s.fail(ac.err)
		}
		return err
	}
}

// RollbackAlloc undoes a CHAINALLOC undo record read by rollback or recovery
// (§13.3, §15.5): the overflow chain page the transaction allocated returns
// to FREE in its space map, in one CLR record logged through lg, which holds
// the record's WAL credits. The chain page itself is not changed: no
// committed version references it, and a reader never follows the chain of a
// version whose stamp is not visible to it.
//
// Format v1 writers allocate one page per CHAINALLOC ([ChainStore.WriteChain]);
// a record with another page count, a firstPage that is neither the start of
// a page nor a run start, or a page whose space-map field is not ALLOCATED is
// corruption. A firstPage that names a run is the head run of a packed chain
// (§10.5): rollbackRun frees it.
// RollbackAlloc never allocates and never writes undo.
func (s *ChainStore) RollbackAlloc(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	if rec == nil || rec.Kind != undo.KindChainAlloc {
		return fmt.Errorf("%w: not a CHAINALLOC undo record", ErrInvalidConfig)
	}
	first := PagePtr(rec.ChainFirst)
	if rec.ChainPages == 1 && first.Offset() != 0 {
		return s.rollbackRun(ctx, first, lg)
	}
	if rec.ChainPages != 1 || first.IsNull() || first.Offset() != 0 {
		return corrupt("CHAINALLOC undo record does not name one chain page")
	}
	page := first.Page()
	_, mapPage, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, page)
	if !ok || pagefile.IsReservedPage(pagefile.FileKindProps, page) {
		return chainCorrupt(page, "CHAINALLOC page outside the chain pages of props.bin")
	}
	// Make the space-map page resident holding nothing (§15.1).
	if _, err := s.pager.Fault(ctx, pagefile.FileKindProps, mapPage); err != nil {
		return err
	}
	sc := s.scratch()
	defer s.pool.Put(sc)
	err := s.alloc.Free(page, func(a pagefile.Allocation) error {
		if a.MapPage != mapPage {
			return chainCorrupt(page, "space-map location changed")
		}
		word, shift, ok := pagefile.SpaceMapField(a.PageInGroup)
		if !ok {
			return chainCorrupt(mapPage, "space-map field out of range")
		}
		mf, err := s.latchExclusive(ctx, pagefile.FileKindProps, mapPage)
		if err != nil {
			return err
		}
		defer s.frames.ExclusiveRelease(mf)
		mw := s.arena.Words(mf)
		cur := atomic.LoadUint64(&mw[word])
		if pagefile.SpaceCodeAt(cur, shift) != pagefile.SpaceAllocated {
			return chainCorrupt(mapPage, "rolled-back chain page is not ALLOCATED in the space map")
		}
		ops := &sc.ops[0]
		s.logger.ResetOps(ops)
		ops.MapSet(a.PageInGroup, uint8(pagefile.SpaceFree))
		ob, err := ops.Bytes()
		if err != nil {
			return err
		}
		s.logger.BeginChange(mf)
		atomic.StoreUint64(&mw[word], pagefile.WithSpaceCode(cur, shift, pagefile.SpaceFree))
		sc.changes[0] = pagecache.PageChange{Frame: mf, Ops: ob}
		// A logging failure here has changed the map frame; the CLR logger
		// fail-stops the undo store, which stops every writer.
		return lg.LogChanges(sc.changes[:1])
	})
	sc.changes = [3]pagecache.PageChange{}
	return err
}

// rollbackRun undoes the CHAINALLOC of a packed chain's head run (§10.5,
// §15.5): it latches the run's dynamic page, checks that the run is a CHAIN
// run, latches the space-map page when the page's space class changes, frees
// the run and logs both in one CLR through lg. The run's units are zeroed, as
// purge's are; the page stays DYNAMIC even when it becomes empty (purge
// retires empty pages). No committed version references the run, and a reader
// never follows the chain of a version whose stamp it does not see.
func (s *ChainStore) rollbackRun(ctx context.Context, run PagePtr, lg *undo.CLRLogger) error {
	if s.dyn == nil {
		return fmt.Errorf("%w: rollback of a chain head run without a dynamic-run store", ErrInvalidConfig)
	}
	page, unit, ok := runLocation(run)
	if !ok {
		return corrupt("CHAINALLOC undo record names a malformed run")
	}
	if err := s.dyn.checkRunPage(page); err != nil {
		return err
	}
	io := &s.dyn.io
	df, err := io.latchX(ctx, pagefile.FileKindProps, page)
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(df)
	var head [dynHeadWords]uint64
	var rw [2]uint64
	io.arena.CopyWords(df, 0, head[:])
	io.arena.CopyWords(df, runWord(unit), rw[:])
	dh, h, err := checkRun(&head, page, unit, rw[0], rw[1])
	if err != nil {
		return err
	}
	if h.kind != OwnerChain {
		return dynCorrupt(page, "rolled-back chain head is not a CHAIN run")
	}
	sc := s.scratch()
	defer s.pool.Put(sc)
	ops := &sc.ops
	s.logger.ResetOps(&ops[0])
	s.logger.ResetOps(&ops[1])
	mf, changed, err := s.dyn.SetSpaceClass(ctx, page, SpaceClass(dh.bm.freeUnits()+h.units), false, &ops[1])
	if err != nil {
		return err
	}
	if changed {
		defer s.frames.ExclusiveRelease(mf)
	}
	// From here a failure leaves a frame changed without its record: the
	// CLR logger fail-stops the undo store.
	s.logger.BeginChange(df)
	if _, err := s.dyn.FreeRun(df, run, h.owner, OwnerChain, &ops[0]); err != nil {
		return err
	}
	dynOps, oerr := ops[0].Bytes()
	changes := sc.changes[:0]
	changes = append(changes, pagecache.PageChange{Frame: df, Ops: dynOps})
	if changed {
		mapOps, err := ops[1].Bytes()
		oerr = errors.Join(oerr, err)
		changes = append(changes, pagecache.PageChange{Frame: mf, Ops: mapOps})
	}
	if oerr != nil {
		return oerr
	}
	err = lg.LogChanges(changes)
	sc.changes = [3]pagecache.PageChange{}
	return err
}
