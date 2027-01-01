package record

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Purge of user-key entries (sprint 382 task 3424; docs/storage-format-v1.md
// §12.4, §14.5 PURGE REMOVE, §15.6; undo design §4.2 step 3; user decisions
// of 2026-12-11).
//
// The only user-key UPDATE records with FlagPurgeAction are the delete stamps
// [UserKeyStore.Delete] writes. For such a record R of a committed
// transaction T, naming tree key K and node id X (its before-image), purge
// logs one or more PURGE REMOVE records (txid T). Each holds, in latch order
// (§15.1): the KEY_BY_ID leaf (tree 4), the ID_BY_KEY leaf (tree 5) when it
// changes, and the props.bin SPACE_MAP pages of the chain pages it frees.
//
//   - Record 1, guarded by "the ID_BY_KEY head of K is still T's delete"
//     ([VersionGuard]): removes K's ID_BY_KEY entry and, for an inline key,
//     KEY_BY_ID(X). For a chained key it frees the first batch of chain pages
//     and either removes KEY_BY_ID(X) (chain exhausted) or replaces its value
//     by a purge cursor: VAL_CHAIN, 24 B = chainRef u64 of the first unfreed
//     page, remainingBytes u64, purgeTxID u64 = T.
//   - Records 2…n, guarded by "KEY_BY_ID(X) is a purge cursor of T": free the
//     next batch and advance the cursor; the last removes KEY_BY_ID(X).
//
// A batch holds at most [userKeyPurgeBatchPages] chain pages and
// [userKeyPurgeBatchMaps] space-map pages, so a key of any length (up to
// MaxUserKeyBytes) is freed by records of bounded size.
//
// # Guard and idempotency
//
// Every record changes the state its successor's guard reads, so a re-run —
// after a crash, a ctx cancellation or a failure between records — continues
// from the last logged record and changes nothing once the purge is complete.
// When K's head is not T's delete — revived by a later Intern (same id, user
// decision 2026-12-11) or deleted again by a later transaction — and
// KEY_BY_ID(X) is not T's cursor, T's purge changes nothing: KEY_BY_ID(X) and
// its chain belong to the newer version, which keeps X allocated (below).
// Another transaction's cursor is left to that transaction's purge.
//
// The node-delete path writes the key's delete stamp before the node's, and
// purge walks T's records forward and completes every batch of R before
// returning, so KEY_BY_ID(X) is removed before node purge (W13's SlotPurger)
// releases X: a reused X never meets a stale KEY_BY_ID entry.
//
// # A revived key keeps its node id (task 3708)
//
// A revival is two writes of one transaction: Intern's ID_BY_KEY version,
// then the node revival over the delete stamp. Purge of T may run between
// them: R then changes nothing (K's head is the revival), while the node
// head is still T's delete stamp, so node purge's [VersionGuard] alone would
// release X under the revived key. The same holds when the reviver rolls back
// after Intern: its rollback restores K's delete stamp, which then names X.
// So [UserKeyStore.PurgeRecord] withholds the committed delete of node X from
// the rest of the chain while KEY_BY_ID(X) holds a key (inline or chained):
// it is present at that point only when R changed nothing, i.e. a newer
// version of K owns X. X stays allocated and its slot keeps the delete stamp
// the revival writes over, exactly as when the revival is written before
// purge. Nothing is logged, so a re-walk after a crash rules again on the
// recovered trees. The rule is stable: KEY_BY_ID(X) is inserted only for a
// newly allocated id and removed only by purge, which runs on one goroutine.
// A cursor at that point is another transaction's (T's own is completed
// before the walk reaches T's node record), whose delete of K is newer than
// T's, so the node head is not T's version and node purge skips it anyway.
//
// # Wiring (task 3424 NOTE)
//
// [UserKeyStore] implements [undo.RecordPurger] for target kind user key and
// delegates every other record to its configured Next. The engine places it
// ahead of the record purger: the index purger's Next is the user-key store,
// whose Next is the dense purger, whose Next is SlotPurger
// (graph/lpg/paged/assemble.go), so every node record passes it first.

// Purge batch bounds (UNMEASURED; task 3424 DECISION 4664).
const (
	// userKeyPurgeBatchPages bounds the chain pages one PURGE REMOVE record
	// frees (16 MiB of key).
	userKeyPurgeBatchPages = 1024
	// userKeyPurgeBatchMaps bounds the props.bin SPACE_MAP pages one record
	// holds, hence its blocks: two leaves plus this many maps.
	userKeyPurgeBatchMaps = 16
)

// ukMap is one props.bin SPACE_MAP page of a user-key PURGE REMOVE record:
// the chain pages it frees.
type ukMap struct {
	page  uint64
	group uint64
	first int // index into the scratch's pages
	n     int
	frame uint32
}

// ukPurgeBlockCredits is the WAL credit of one block of a purge record: a
// full-page image or an op stream of a page, plus its reference.
const ukPurgeBlockCredits = pagefile.PageSize + 64 + wal.BlockRefBytes

// PurgeRecord implements [undo.RecordPurger]: it purges the committed delete
// stamps of user-key entries (see userkeypurge.go) and hands every record of
// another target kind to the configured Next (ErrPurgeUnsupported without
// one), except the committed delete of a node whose id a revived key still
// names, which it withholds (task 3708, see userkeypurge.go). It returns no
// released id: node purge releases the node id.
//
// A chained key is freed by several PURGE REMOVE records. An error after the
// first of them leaves a purge cursor that the retried call continues from:
// ctx's error (purge retries the record at its next pass) is safe at every
// point.
func (s *UserKeyStore) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	if rec == nil {
		return undo.ReleasedID{}, fmt.Errorf("%w: nil undo record", ErrInvalidConfig)
	}
	if rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetUserKey {
		if held, err := s.keyHoldsDeletedNode(ctx, tx, rec); err != nil || held {
			return undo.ReleasedID{}, err
		}
		if s.next == nil {
			return undo.ReleasedID{}, fmt.Errorf("%w: target kind %d", ErrPurgeUnsupported, rec.TargetKind)
		}
		return s.next.PurgeRecord(ctx, tx, rec)
	}
	if tx.State != undo.TxCommitted || rec.Flags&undo.FlagPurgeAction == 0 {
		return undo.ReleasedID{}, nil
	}
	long, err := checkUserTreeKey(rec.Key)
	if err != nil || rec.Flags&undo.FlagDelete == 0 || rec.TargetID != 0 {
		return undo.ReleasedID{}, corrupt("user-key purge action on a record that is not a delete stamp")
	}
	id, err := decodeUserKeyImage(rec.Image)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if long && binary.BigEndian.Uint64(rec.Key[userKeyStripeBytes:]) != id {
		return undo.ReleasedID{}, corrupt("user-key delete stamp whose D21 key names another node id")
	}
	if err := s.Err(); err != nil {
		return undo.ReleasedID{}, err
	}
	st := s.stripe(rec.Key)
	if err := ukLock(ctx, st); err != nil {
		return undo.ReleasedID{}, err
	}
	defer func() { <-st }()
	sc := s.scratch()
	defer s.bufs.Put(sc)

	for step := 0; ; step++ {
		if err := ctx.Err(); err != nil {
			return undo.ReleasedID{}, err
		}
		done, logged, err := s.purgeStep(ctx, tx, rec, id, long, sc)
		if err != nil {
			return undo.ReleasedID{}, err
		}
		if step == 0 && !logged {
			s.purgeSkipped.Add(1)
		}
		if done {
			return undo.ReleasedID{}, nil
		}
	}
}

// keyHoldsDeletedNode reports whether rec is the committed delete of a node
// whose KEY_BY_ID entry still holds a key — a newer version of that key owns
// the id, so the delete must not be purged (task 3708, see userkeypurge.go).
// It counts such a record as a skipped purge.
func (s *UserKeyStore) keyHoldsDeletedNode(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (bool, error) {
	if tx.State != undo.TxCommitted || rec.TargetKind != undo.TargetNode || rec.Flags&undo.FlagDelete == 0 || rec.TargetID > MaxNodeID {
		return false, nil
	}
	if err := s.Err(); err != nil {
		return false, err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	e, err := s.readKeyByID(ctx, rec.TargetID, sc)
	if err != nil {
		return false, err
	}
	if e.form != keyByIDInline && e.form != keyByIDChain {
		return false, nil
	}
	s.purgeSkipped.Add(1)
	return true, nil
}

// purgeStep logs the next PURGE REMOVE record of the purge of delete stamp
// rec (node id, key form long), if its guard holds. done reports that nothing
// is left to do; logged that a record was logged. Every step that is not done
// frees at least one chain page, so the loop of PurgeRecord ends after at
// most ChainPages(MaxUserKeyBytes) steps.
func (s *UserKeyStore) purgeStep(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, id uint64, long bool, sc *ukScratch) (done, logged bool, err error) {
	kbi, err := s.readKeyByID(ctx, id, sc)
	if err != nil {
		return false, false, err
	}
	v, flags, efound, err := s.byKey.Get(ctx, rec.Key, sc.val[:0])
	sc.val = v[:0]
	if err != nil {
		return false, false, err
	}
	delEntry := false
	if efound {
		if err := checkEntryForm(flags, long); err != nil {
			return false, false, err
		}
		h, eid, err := decodeUserKeyValue(v)
		if err != nil {
			return false, false, err
		}
		if delEntry, err = VersionGuard(h, tx, rec.Ptr); err != nil {
			return false, false, err
		}
		if delEntry && (eid != id || !h.Has(FlagDeleted)) {
			return false, false, corrupt("user-key delete undo record whose head is not that delete stamp")
		}
	}

	var pos ukChainPos
	switch {
	case delEntry:
		switch kbi.form {
		case keyByIDInline:
			tk, _ := userTreeKey(sc.tkey[:0], kbi.inline, id)
			sc.tkey = tk
			if !bytes.Equal(tk, rec.Key) {
				return false, false, corrupt("KEY_BY_ID entry does not hold the key of its ID_BY_KEY delete stamp")
			}
		case keyByIDChain:
			if !long {
				return false, false, corrupt("short ID_BY_KEY key whose KEY_BY_ID entry is a chain")
			}
			pos = chainStart(kbi.ref)
		default:
			return false, false, corrupt("ID_BY_KEY delete stamp whose KEY_BY_ID entry is absent or a purge cursor")
		}
	case kbi.form == keyByIDCursor && kbi.txid == tx.TxID:
		if !long {
			return false, false, corrupt("KEY_BY_ID purge cursor of a short key")
		}
		pos = ukChainPos{page: kbi.ref.Page(), remaining: kbi.ref.Total}
	default:
		// Revived, deleted again, another transaction's cursor, or done.
		return true, false, nil
	}

	sc.pages = sc.pages[:0]
	sc.maps = sc.maps[:0]
	if pos.remaining > 0 {
		if err := s.collectBatch(ctx, &pos, id, sc); err != nil {
			return false, false, err
		}
	}
	last := pos.remaining == 0

	blocks := 1 + len(sc.maps)
	if delEntry {
		blocks++
	}
	n := int64(blocks)*ukPurgeBlockCredits + int64(len(sc.pages))*8 + wal.RecordHeaderBytes + 16 + wal.PagedHeaderSize
	credited := true
	if err := s.env.wal.AcquireCredits(ctx, &sc.credits, n); err != nil {
		if !errors.Is(err, wal.ErrCreditsTooLarge) {
			return false, false, fmt.Errorf("record: user-key purge record credits: %w", err)
		}
		credited = false // appended without credits (§15.1 allows the wait)
	}
	defer s.env.wal.ReleaseCredits(&sc.credits)

	k := keyByIDKey(id)
	outer := ukPurgeOuter{s: s, ctx: ctx, sc: sc, tx: tx, key: rec.Key, delEntry: delEntry, credited: credited}
	if last {
		removed, derr := s.byID.Delete(ctx, k[:], &outer)
		if derr == nil && !removed {
			return false, false, corrupt("KEY_BY_ID entry vanished under its key stripe")
		}
		err = derr
	} else {
		ptr, ok := MakePagePtr(pos.page, 0)
		if !ok || ptr.IsNull() {
			return false, false, chainCorrupt(pos.page, "chain link outside the PagePtr range")
		}
		sc.ref = AppendChainRef(sc.ref[:0], ChainRef{Ptr: ptr, Total: pos.remaining})
		sc.ref = binary.LittleEndian.AppendUint64(sc.ref, tx.TxID)
		err = s.byID.Update(ctx, btree.Entry{Key: k[:], Value: sc.ref, Flags: btree.FlagValueChain}, &outer)
		if errors.Is(err, btree.ErrKeyNotFound) {
			return false, false, corrupt("KEY_BY_ID entry vanished under its key stripe")
		}
	}
	if err != nil && !outer.logged {
		return false, false, err
	}
	// The record is logged; a merge or split error of either tree is
	// reported after it.
	s.purged.Add(1)
	s.chainFreed.Add(uint64(len(sc.pages)))
	if err != nil {
		return false, true, err
	}
	if outer.mergeErr != nil {
		return false, true, outer.mergeErr
	}
	return last, true, nil
}

// collectBatch walks the chain of node id from pos, holding no latch, for at
// most userKeyPurgeBatchPages pages on at most userKeyPurgeBatchMaps
// space-map pages; it advances pos past them, collects them ascending in
// sc.pages and groups them by props.bin space-map page in sc.maps. It
// collects at least one page.
func (s *UserKeyStore) collectBatch(ctx context.Context, pos *ukChainPos, id uint64, sc *ukScratch) error {
	n, err := s.checkChainBound(pos)
	if err != nil {
		return err
	}
	pg := sc.page()
	var mapPages [userKeyPurgeBatchMaps]uint64
	nm := 0
	for range min(n, userKeyPurgeBatchPages) {
		if err := s.checkChainLink(pos); err != nil {
			return err
		}
		_, mp, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, pos.page)
		if !ok {
			return chainCorrupt(pos.page, "chain page outside the space-map range")
		}
		if !slices.Contains(mapPages[:nm], mp) {
			if nm == len(mapPages) {
				break
			}
			mapPages[nm] = mp
			nm++
		}
		page, _, err := s.chainStep(ctx, pos, id, pg)
		if err != nil {
			return err
		}
		sc.pages = append(sc.pages, page)
	}
	slices.Sort(sc.pages)
	for i, p := range sc.pages {
		if i > 0 && p == sc.pages[i-1] {
			return chainCorrupt(p, "chain page listed twice")
		}
		g, mp, _, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, p)
		if len(sc.maps) == 0 || sc.maps[len(sc.maps)-1].page != mp {
			sc.maps = append(sc.maps, ukMap{page: mp, group: g, first: i, frame: pagecache.UnmappedFrame})
		}
		sc.maps[len(sc.maps)-1].n++
	}
	return nil
}

// ukPurgeOuter is the [btree.Logger] of the KEY_BY_ID leaf change that leads
// a user-key PURGE REMOVE record. With delEntry it removes the ID_BY_KEY
// entry from inside LogLeaf (trees entered in ascending id order), whose own
// logger completes and logs the record.
type ukPurgeOuter struct {
	s        *UserKeyStore
	ctx      context.Context //nolint:containedctx // scoped to one purge step
	sc       *ukScratch
	key      []byte
	mergeErr error
	tx       undo.PurgeTx
	delEntry bool
	credited bool
	logged   bool
}

// HeldCredits implements [btree.CreditHolder]: a split or merge of KEY_BY_ID
// around the leaf change yields the record's credits (FINDING 4652 on task
// 3436). The nested ID_BY_KEY change (ukPurgeInner) reports none.
func (l *ukPurgeOuter) HeldCredits() *wal.Credits {
	if !l.credited {
		return nil
	}
	return &l.sc.credits
}

// LogLeaf implements [btree.Logger].
func (l *ukPurgeOuter) LogLeaf(c pagecache.PageChange) error {
	if !l.delEntry {
		if err := l.s.finishPurge(l.ctx, l.sc, l.tx, l.credited, c, nil); err != nil {
			return err
		}
		l.logged = true
		return nil
	}
	inner := ukPurgeInner{outer: l, change: c}
	found, err := l.s.byKey.Delete(l.ctx, l.key, &inner)
	if inner.logged {
		// The record holds this change: report a merge error afterwards.
		l.logged = true
		l.mergeErr = err
		return nil
	}
	if err != nil {
		return err
	}
	if !found {
		return corrupt("ID_BY_KEY entry vanished under its key stripe")
	}
	return corrupt("ID_BY_KEY delete returned without logging its leaf")
}

// ukPurgeInner is the [btree.Logger] of the ID_BY_KEY leaf change of a
// user-key PURGE REMOVE record.
type ukPurgeInner struct {
	outer  *ukPurgeOuter
	change pagecache.PageChange
	logged bool
}

// LogLeaf implements [btree.Logger].
func (l *ukPurgeInner) LogLeaf(c pagecache.PageChange) error {
	o := l.outer
	if err := o.s.finishPurge(o.ctx, o.sc, o.tx, o.credited, l.change, &c); err != nil {
		return err
	}
	l.logged = true
	return nil
}

// finishPurge latches the space-map pages of sc.maps ascending (after the
// B+tree leaves, §15.1), checks every chain page is ALLOCATED, frees them, and
// logs one PURGE REMOVE record of tx with the KEY_BY_ID change, the ID_BY_KEY
// change when non-nil, and the map changes. It releases every latch it takes.
// An error before any map change leaves nothing applied, so the trees restore
// their leaves; a failure after is fail-stop.
func (s *UserKeyStore) finishPurge(ctx context.Context, sc *ukScratch, tx undo.PurgeTx, credited bool, byID pagecache.PageChange, byKey *pagecache.PageChange) error {
	sc.frames = sc.frames[:0]
	defer func() {
		for i := len(sc.frames) - 1; i >= 0; i-- {
			s.env.frames.ExclusiveRelease(sc.frames[i])
		}
		sc.frames = sc.frames[:0]
	}()
	ext := s.props.Extent()
	// Purge is a background path: the map latches, taken while two leaf
	// latches are held, are try-acquired (format §15.1; task 3436 DECISION
	// 4660). The undo purge pass already runs under pagecache.TryOnly; this
	// keeps the rule whoever calls PurgeRecord. A busy map page returns
	// pagecache.ErrWouldBlock before any map change: the trees restore their
	// leaves and purge retries the record later.
	tctx := ctx
	if !pagecache.IsTryOnly(ctx) {
		tctx = pagecache.TryOnly(ctx)
	}
	for mi := range sc.maps {
		m := &sc.maps[mi]
		f, err := s.env.latchX(tctx, pagefile.FileKindProps, m.page)
		if err != nil {
			return err
		}
		sc.frames = append(sc.frames, f)
		m.frame = f
		w := s.env.arena.Words(f)
		var hw [4]uint64
		for i := range hw {
			hw[i] = atomic.LoadUint64(&w[i])
		}
		if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeSpaceMap || h.Owner != m.group {
			return &pagefile.CorruptError{File: pagefile.FileKindProps, Page: m.page, Reason: "space-map page has a wrong type or owner"}
		}
		for _, cp := range sc.pages[m.first : m.first+m.n] {
			if cp >= ext || pagefile.IsReservedPage(pagefile.FileKindProps, cp) {
				return chainCorrupt(cp, "chain page reserved or beyond props.bin")
			}
			_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, cp)
			fw, shift, ok := pagefile.SpaceMapField(idx)
			if !ok {
				return chainCorrupt(cp, "chain page outside its space-map group")
			}
			if pagefile.SpaceCodeAt(atomic.LoadUint64(&w[fw]), shift) != pagefile.SpaceAllocated {
				return chainCorrupt(cp, "chain page is not ALLOCATED in the space map")
			}
		}
	}

	// Every check passed: from here a failure is fail-stop.
	for len(sc.ops) < len(sc.maps) {
		sc.ops = append(sc.ops, wal.OpBuffer{})
	}
	sc.changes = append(sc.changes[:0], byID)
	if byKey != nil {
		sc.changes = append(sc.changes, *byKey)
	}
	for mi := range sc.maps {
		m := &sc.maps[mi]
		ops := &sc.ops[mi]
		s.env.logger.ResetOps(ops)
		s.env.logger.BeginChange(m.frame)
		w := s.env.arena.Words(m.frame)
		for _, cp := range sc.pages[m.first : m.first+m.n] {
			err := s.props.Free(cp, func(al pagefile.Allocation) error {
				if al.MapPage != m.page {
					return chainCorrupt(cp, "space-map location changed")
				}
				fw, shift, ok := pagefile.SpaceMapField(al.PageInGroup)
				if !ok {
					return chainCorrupt(cp, "chain page outside its space-map group")
				}
				atomic.StoreUint64(&w[fw], pagefile.WithSpaceCode(atomic.LoadUint64(&w[fw]), shift, pagefile.SpaceFree))
				ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceFree))
				return nil
			})
			if err != nil {
				return s.fail(err)
			}
		}
		b, err := ops.Bytes()
		if err != nil {
			return s.fail(err)
		}
		sc.changes = append(sc.changes, pagecache.PageChange{Frame: m.frame, Ops: b})
	}
	sc.main = wal.AppendPurgeMain(sc.main[:0], wal.PurgeRemove, nil)
	rec := pagecache.PageRecord{Type: wal.RecPurge, TxID: tx.TxID, Main: sc.main, Changes: sc.changes}
	var c *wal.Credits
	if credited {
		c = &sc.credits
	}
	_, err := s.env.logger.LogWith(c, &sc.log, &rec)
	sc.changes = sc.changes[:0]
	if err != nil {
		if len(sc.maps) == 0 {
			// Only the leaves changed; the trees restore them.
			return err
		}
		return s.fail(fmt.Errorf("log user-key PURGE REMOVE of %#x: %w", tx.TxID, err))
	}
	return nil
}

// Interface checks.
var (
	_ undo.RecordPurger = (*UserKeyStore)(nil)
	_ btree.Logger      = (*ukPurgeOuter)(nil)
	_ btree.Logger      = (*ukPurgeInner)(nil)
	_ btree.Logger      = (*ukWriteLog)(nil)
	_ btree.ValueFiller = (*ukWriteLog)(nil)
)
